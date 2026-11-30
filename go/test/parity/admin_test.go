package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/web"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	"github.com/kaixin1995/AITool/go/plugins/auth"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// adminHarness 真实管理栈：认证 + 存储 + 元数据缓存 + admin core（真实 JWT 守卫）。
type adminHarness struct {
	Kernel *kernel.Kernel
	URL    string
	Client *http.Client
	Cache  *metadata.Cache
	Token  string
}

func newAdminHarness(t *testing.T) *adminHarness {
	t.Helper()
	dir := t.TempDir()
	backend, err := sqlite.Open(filepath.Join(dir, "admin.db"), logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	localAuth := crypto.NewLocalAuthSettings(filepath.Join(dir, "auth.json"))
	signingKey, err := localAuth.ResolveSigningKey("")
	if err != nil {
		t.Fatal(err)
	}
	jwtSvc, err := crypto.NewJWTService(crypto.JWTOptions{
		Issuer: "AITool", Audience: "AITool", SigningKey: signingKey,
		AccessTokenMinutes: 15, RefreshTokenDays: 7,
	}, backend.Writer())
	if err != nil {
		t.Fatal(err)
	}
	cache := metadata.NewCache(backend.Reader(), logging.Discard())
	ap := &auth.Plugin{Auth: localAuth, JWT: jwtSvc, Limiter: crypto.NewLoginRateLimitService(), Reader: backend.Reader()}
	k := kernel.New(kernel.Options{Logger: logging.Discard(), Guard: auth.JWTGuard(jwtSvc, kernel.ApiAuthWhitelist())})
	t.Cleanup(func() { k.Shutdown(context.Background()) })
	// 宿主装配同构：EventBus 元数据变更 → 缓存失效
	unsub := k.Events().Subscribe([]string{"metadata.changed"}, func(ctx context.Context, evt pluginsdk.Event) error {
		cache.Invalidate()
		return nil
	})
	t.Cleanup(unsub)
	core := admincore.New(admincore.Deps{Reader: backend.Reader(), Writer: backend.Writer(), Cache: cache})
	if err := k.Register(ap); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(core); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer((&web.Server{Kernel: k, WWWRoot: t.TempDir()}).Handler())
	t.Cleanup(ts.Close)

	bootstrap, err := localAuth.GetBootstrapToken()
	if err != nil {
		t.Fatal(err)
	}
	code, body := DoJSON(t, ts.Client(), "POST", ts.URL+"/api/auth/setup",
		[]byte(`{"password":"admin-pass-1","confirmPassword":"admin-pass-1","bootstrapToken":"`+bootstrap+`"}`), nil)
	if code != 200 {
		t.Fatalf("setup 失败: %d %s", code, body)
	}
	return &adminHarness{Kernel: k, URL: ts.URL, Client: ts.Client(), Cache: cache,
		Token: jsonPathString(body, "data", "accessToken")}
}

func (h *adminHarness) do(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	return DoJSON(t, h.Client, method, h.URL+path, body,
		map[string]string{"Authorization": "Bearer " + h.Token})
}

// jsonPathString 从信封 JSON 提取路径字段（测试用）。
func jsonPathString(data []byte, path ...string) string {
	var v any
	if json.Unmarshal(data, &v) != nil {
		return ""
	}
	cur := v
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[p]
	}
	s, _ := cur.(string)
	return s
}

func jsonPathFloat(data []byte, path ...string) float64 {
	var v any
	if json.Unmarshal(data, &v) != nil {
		return -1
	}
	cur := v
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return -1
		}
		cur = m[p]
	}
	f, _ := cur.(float64)
	return f
}

// G2.1：站点 CRUD + 多 Key + 级联删除全链路。
func TestAdminSitesCRUD(t *testing.T) {
	h := newAdminHarness(t)

	// create
	code, body := h.do(t, "POST", "/api/admin/sites",
		[]byte(`{"name":"测试站","baseUrl":"https://api.test.com","apiKey":"sk-seed-1234567890","supportsOpenAi":true,"supportsResponses":true}`))
	if code != 200 || jsonPathString(body, "data", "id") == "" {
		t.Fatalf("create: %d %s", code, body)
	}
	siteID := jsonPathString(body, "data", "id")

	// list：脱敏 + keyCount=1（种子 Key）
	code, body = h.do(t, "GET", "/api/admin/sites", nil)
	if code != 200 {
		t.Fatalf("list: %d", code)
	}
	if !strings.Contains(string(body), "sk-s***7890") {
		t.Fatalf("脱敏异常: %s", body)
	}
	if !strings.Contains(string(body), `"keyCount":1`) {
		t.Fatalf("keyCount 异常: %s", body)
	}

	// detail：keys 数组
	code, body = h.do(t, "GET", "/api/admin/sites/"+siteID, nil)
	if code != 200 || !strings.Contains(string(body), `"keys":[`) {
		t.Fatalf("detail: %d %s", code, body)
	}

	// keys 子端点：新增第二把
	code, body = h.do(t, "POST", "/api/admin/sites/"+siteID+"/keys",
		[]byte(`{"keyValue":"sk-second-key-abcdef","remark":"备用","priority":1}`))
	if code != 200 {
		t.Fatalf("add key: %d %s", code, body)
	}
	keyID := jsonPathString(body, "data", "id")

	// toggle key
	code, _ = h.do(t, "POST", "/api/admin/sites/"+siteID+"/keys/"+keyID+"/toggle", nil)
	if code != 200 {
		t.Fatal("toggle key")
	}

	// update site（不携带 apiKey → 不动密钥）
	code, _ = h.do(t, "PUT", "/api/admin/sites/"+siteID,
		[]byte(`{"name":"改名站","baseUrl":"https://api2.test.com","endpointPathMode":"versioned-base","supportsOpenAi":true,"clientEmulation":"ClaudeCode"}`))
	if code != 200 {
		t.Fatal("update site")
	}
	code, body = h.do(t, "GET", "/api/admin/sites/"+siteID, nil)
	if !strings.Contains(string(body), `"name":"改名站"`) || !strings.Contains(string(body), "ClaudeCode") {
		t.Fatalf("update 未生效: %s", body)
	}

	// toggle site
	code, body = h.do(t, "POST", "/api/admin/sites/"+siteID+"/toggle", nil)
	if code != 200 || !strings.Contains(string(body), `"isEnabled":false`) {
		t.Fatalf("toggle site: %d %s", code, body)
	}

	// 级联删除
	code, _ = h.do(t, "DELETE", "/api/admin/sites/"+siteID, nil)
	if code != 200 {
		t.Fatal("delete site")
	}
	code, _ = h.do(t, "GET", "/api/admin/sites/"+siteID, nil)
	if code != 404 {
		t.Fatalf("删除后应 404, got %d", code)
	}

	// 不存在站点删除 → 404
	code, body = h.do(t, "DELETE", "/api/admin/sites/00000000-0000-0000-0000-000000000000", nil)
	if code != 404 {
		t.Fatalf("不存在删除应 404: %d %s", code, body)
	}
}

// G2.4：AccessKey 管理 + plain 410。
func TestAdminAccessKeys(t *testing.T) {
	h := newAdminHarness(t)
	code, body := h.do(t, "POST", "/api/admin/access-keys/create",
		[]byte(`{"keyName":"默认","allowedRouteNames":["main"]}`))
	if code != 200 || jsonPathString(body, "data", "plainKey") == "" {
		t.Fatalf("create: %d %s", code, body)
	}
	plain := jsonPathString(body, "data", "plainKey")
	if !strings.HasPrefix(plain, "sk-") {
		t.Fatalf("明文形态异常: %s", plain)
	}
	// 对齐 .NET：create 仅返回 plainKey；keyId 从列表取
	code, body = h.do(t, "GET", "/api/admin/access-keys", nil)
	var wrap struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		t.Fatal(err)
	}
	if len(wrap.Data) != 1 {
		t.Fatalf("list 应 1 条: %d %s", code, body)
	}
	keyID := wrap.Data[0].ID

	code, body = h.do(t, "GET", "/api/admin/access-keys", nil)
	if code != 200 || !strings.Contains(string(body), `"allowedRouteNames":["main"]`) {
		t.Fatalf("list: %d %s", code, body)
	}
	// 明文不可出现在列表
	if strings.Contains(string(body), plain) {
		t.Fatal("列表泄露明文")
	}

	code, _ = h.do(t, "POST", "/api/admin/access-keys/update-routes/"+keyID, []byte(`{"allowedRouteNames":[]}`))
	if code != 200 {
		t.Fatal("update routes")
	}
	code, _ = h.do(t, "POST", "/api/admin/access-keys/toggle/"+keyID, nil)
	if code != 200 {
		t.Fatal("toggle")
	}
	code, body = h.do(t, "GET", "/api/admin/access-keys/"+keyID+"/plain", nil)
	if code != http.StatusGone {
		t.Fatalf("plain 应 410, got %d %s", code, body)
	}
	// 路由候选经 AccessKey 白名单过滤的元数据联动已由 cache.Invalidate 驱动
	code, _ = h.do(t, "POST", "/api/admin/access-keys/delete/"+keyID, nil)
	if code != 200 {
		t.Fatal("delete")
	}
}

// G2.4：系统设置读写 + 钳制 + 看板。
func TestAdminSystemAndDashboard(t *testing.T) {
	h := newAdminHarness(t)
	code, body := h.do(t, "GET", "/api/admin/system/settings", nil)
	if code != 200 || !strings.Contains(string(body), `"proxyRequestTimeoutSeconds":60`) {
		t.Fatalf("settings 默认: %d %s", code, body)
	}
	// 更新 + 钳制（超界值收敛）
	code, _ = h.do(t, "PUT", "/api/admin/system/settings",
		[]byte(`{"proxyRequestTimeoutSeconds":99999,"proxyRetryCount":2,"oauthFeaturesEnabled":true,"circuitBreakerFailureThreshold":8,"oauthAutoDisableThresholdPercent":90}`))
	if code != 200 {
		t.Fatalf("update: %d", code)
	}
	code, body = h.do(t, "GET", "/api/admin/system/settings", nil)
	if !strings.Contains(string(body), `"proxyRequestTimeoutSeconds":600`) {
		t.Fatalf("钳制未生效: %s", body)
	}
	if !strings.Contains(string(body), `"oauthFeaturesEnabled":true`) {
		t.Fatalf("开关未生效: %s", body)
	}

	// 看板
	code, body = h.do(t, "GET", "/api/admin/dashboard/stats", nil)
	if code != 200 || !strings.Contains(string(body), `"siteCount":0`) {
		t.Fatalf("dashboard: %d %s", code, body)
	}

	// clear-usage-logs（空表删除 0）
	code, body = h.do(t, "POST", "/api/admin/system/clear-usage-logs?clearAll=true", []byte(`{}`))
	if code != 200 || jsonPathFloat(body, "data", "deletedCount") != 0 {
		t.Fatalf("clear logs: %d %s", code, body)
	}
}

