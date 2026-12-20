package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/internal/web"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	"github.com/kaixin1995/AITool/go/plugins/auth"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

// adminHarness 真实管理栈：认证 + 存储 + 元数据缓存 + admin core（真实 JWT 守卫）。
type adminHarness struct {
	Kernel  *kernel.Kernel
	Backend *sqlite.Backend
	URL     string
	Client  *http.Client
	Cache   *metadata.Cache
	Token   string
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
	core := admincore.New(admincore.Deps{Reader: backend.Reader(), Writer: backend.Writer(), Cache: cache,
		Pricing: pricing.NewDefault(dir, nil), VendorCatalog: vendorcatalog.NewDefault(dir)})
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

	code, body := DoJSON(t, ts.Client(), "POST", ts.URL+"/api/auth/setup",
		[]byte(`{"password":"admin-pass-1","confirmPassword":"admin-pass-1"}`), nil)
	if code != 200 {
		t.Fatalf("setup 失败: %d %s", code, body)
	}
	return &adminHarness{Kernel: k, Backend: backend, URL: ts.URL, Client: ts.Client(), Cache: cache,
		Token: jsonPathString(body, "data", "accessToken")}
}

func (h *adminHarness) do(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	return DoJSON(t, h.Client, method, h.URL+path, body,
		map[string]string{"Authorization": "Bearer " + h.Token})
}

// jsonPathString 从信封 JSON 提取路径字段（测试用）。
func jsonPathString(data []byte, path ...string) string {
	cur := jsonPathValue(data, path)
	s, _ := cur.(string)
	return s
}

func jsonPathFloat2(data []byte, path ...string) float64 {
	cur := jsonPathValue(data, path)
	f, _ := cur.(float64)
	return f
}

func jsonPathValue(data []byte, path []string) any {
	var v any
	if json.Unmarshal(data, &v) != nil {
		return nil
	}
	cur := v
	for _, p := range path {
		if idx, err := strconv.Atoi(p); err == nil {
			arr, ok := cur.([]any)
			if !ok || idx >= len(arr) {
				return nil
			}
			cur = arr[idx]
			continue
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[p]
	}
	return cur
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

// G2.4：AccessKey 管理 + 按需读取明文 + 旧版仅哈希补录校验。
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
	code, body = h.do(t, "GET", "/api/admin/access-keys", nil)
	var wrap struct {
		Data []struct {
			ID          string `json:"id"`
			HasPlainKey bool   `json:"hasPlainKey"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		t.Fatal(err)
	}
	if len(wrap.Data) != 1 || !wrap.Data[0].HasPlainKey {
		t.Fatalf("list 应 1 条且 hasPlainKey=true: %d %s", code, body)
	}
	keyID := wrap.Data[0].ID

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

	// 新建密钥支持按需取回明文且响应头包含 Cache-Control: no-store
	req, err := http.NewRequest("GET", h.URL+"/api/admin/access-keys/"+keyID+"/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	resp, err := h.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plain 应 200, got %d", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("plain 响应应包含 Cache-Control: no-store, got %q", cc)
	}
	var plainWrap struct {
		Data struct {
			PlainKey string `json:"plainKey"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&plainWrap); err != nil {
		t.Fatal(err)
	}
	if plainWrap.Data.PlainKey != plain {
		t.Fatalf("plain 不匹配: got=%q want=%q", plainWrap.Data.PlainKey, plain)
	}

	// 旧版仅哈希密钥：hasPlainKey=false，plain 返回 410，补录校验不匹配返回 400，匹配后可正常查看
	legacyID := "legacy-key-0001"
	legacyPlain := "sk-legacy-bind-test-00001111"
	legacyHash := metadata.AccessKeyHash(legacyPlain)
	if _, err := h.Backend.Writer().Exec(
		`INSERT INTO ProxyAccessKeys (Id, KeyName, PlainKey, AccessKeyHash, MaskedValue, IsEnabled, AllowedRouteNames) VALUES (?, ?, '', ?, ?, 1, '')`,
		legacyID, "旧密钥", legacyHash, "sk-lega***1111",
	); err != nil {
		t.Fatal(err)
	}
	code, body = h.do(t, "GET", "/api/admin/access-keys", nil)
	if code != 200 || !strings.Contains(string(body), `"id":"legacy-key-0001"`) || !strings.Contains(string(body), `"hasPlainKey":false`) {
		t.Fatalf("list 应标记旧密钥 hasPlainKey=false: %d %s", code, body)
	}
	code, body = h.do(t, "GET", "/api/admin/access-keys/"+legacyID+"/plain", nil)
	if code != http.StatusGone {
		t.Fatalf("旧密钥 plain 应 410, got %d %s", code, body)
	}
	code, body = h.do(t, "POST", "/api/admin/access-keys/bind-plain/"+legacyID, []byte(`{"plainKey":"sk-wrong-key"}`))
	if code != http.StatusBadRequest || !strings.Contains(string(body), "plain_key_mismatch") {
		t.Fatalf("错误补录应 400 plain_key_mismatch, got %d %s", code, body)
	}
	code, body = h.do(t, "POST", "/api/admin/access-keys/bind-plain/"+legacyID, []byte(`{"plainKey":"`+legacyPlain+`"}`))
	if code != http.StatusOK || !strings.Contains(string(body), `"hasPlainKey":true`) {
		t.Fatalf("正确补录应 200, got %d %s", code, body)
	}
	code, body = h.do(t, "GET", "/api/admin/access-keys/"+legacyID+"/plain", nil)
	if code != http.StatusOK || jsonPathString(body, "data", "plainKey") != legacyPlain {
		t.Fatalf("补录后 plain 应 200 且匹配原密钥, got %d %s", code, body)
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
	if code != 200 || !strings.Contains(string(body), `"proxyRequestTimeoutSeconds":60`) || !strings.Contains(string(body), `"responsesUnknownItemPolicy":"warn"`) {
		t.Fatalf("settings 默认: %d %s", code, body)
	}
	// 更新 + 钳制（对齐 .NET SystemRuntimeSettingsService：ProxyRequestTimeoutSeconds 仅钳下限 >=1，ProxyStreamIdleTimeoutSeconds 钳 [0, 86400]）+ ResponsesUnknownItemPolicy 白名单约束
	code, _ = h.do(t, "PUT", "/api/admin/system/settings",
		[]byte(`{"proxyRequestTimeoutSeconds":0,"proxyStreamIdleTimeoutSeconds":999999,"proxyRetryCount":2,"oauthFeaturesEnabled":true,"circuitBreakerFailureThreshold":8,"oauthAutoDisableThresholdPercent":90,"responsesUnknownItemPolicy":"reject"}`))
	if code != 200 {
		t.Fatalf("update: %d", code)
	}
	code, body = h.do(t, "GET", "/api/admin/system/settings", nil)
	if !strings.Contains(string(body), `"proxyRequestTimeoutSeconds":1`) || !strings.Contains(string(body), `"proxyStreamIdleTimeoutSeconds":86400`) {
		t.Fatalf("钳制未生效: %s", body)
	}
	if !strings.Contains(string(body), `"oauthFeaturesEnabled":true`) {
		t.Fatalf("开关未生效: %s", body)
	}
	if !strings.Contains(string(body), `"responsesUnknownItemPolicy":"reject"`) {
		t.Fatalf("responsesUnknownItemPolicy 未更新: %s", body)
	}
	// 非白名单值 / 空值 PUT 保持现值 ("reject")
	code, _ = h.do(t, "PUT", "/api/admin/system/settings",
		[]byte(`{"proxyRequestTimeoutSeconds":60,"responsesUnknownItemPolicy":"bogus"}`))
	if code != 200 {
		t.Fatalf("update bogus policy: %d", code)
	}
	code, body = h.do(t, "GET", "/api/admin/system/settings", nil)
	if !strings.Contains(string(body), `"responsesUnknownItemPolicy":"reject"`) {
		t.Fatalf("非白名单值不应覆盖现值: %s", body)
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

// G2.2/G2.3：模型 CRUD+映射 / 路由入口+规则整存+引用 / 兼容规则集。
func TestAdminModelsRoutesCompat(t *testing.T) {
	h := newAdminHarness(t)
	// 前置：建站点
	code, _ := h.do(t, "POST", "/api/admin/sites",
		[]byte(`{"name":"S1","baseUrl":"https://s1.test.com","apiKey":"sk-s1","supportsOpenAi":true}`))
	if code != 200 {
		t.Fatal("前置站点失败")
	}
	code, body := h.do(t, "GET", "/api/admin/sites", nil)
	siteID := extractFirstID(body)
	if siteID == "" {
		t.Fatal("站点列表缺 id")
	}

	// 模型创建 → 详情 → 映射 → 并发
	code, body = h.do(t, "POST", "/api/admin/models", []byte(`{"modelName":"gpt-x","displayName":"X 模型","overrideReasoningEffort":"high"}`))
	if code != 200 || jsonPathString(body, "data", "id") == "" {
		t.Fatalf("create model: %d %s", code, body)
	}
	modelID := jsonPathString(body, "data", "id")
	code, _ = h.do(t, "POST", "/api/admin/models/"+modelID+"/mappings",
		[]byte(`{"siteId":"`+siteID+`","remoteModelName":"gpt-x-remote","maxConcurrency":3}`))
	if code != 200 {
		t.Fatal("add mapping")
	}
	code, body = h.do(t, "GET", "/api/admin/models/"+modelID, nil)
	if !strings.Contains(string(body), `"siteMappings":[`) || !strings.Contains(string(body), "gpt-x-remote") {
		t.Fatalf("model detail: %s", body)
	}
	mappingID := jsonPathString(body, "data", "siteMappings")
	_ = mappingID
	// 从 detail 提取 mappingId（data.siteMappings[0].mappingId）
	mappingID = extractNestedID(body, "siteMappings")
	code, body = h.do(t, "PUT", "/api/admin/models/mappings/"+mappingID+"/concurrency", []byte(`{"maxConcurrency":5}`))
	if code != 200 || jsonPathFloat(body, "data", "maxConcurrency") != 5 {
		t.Fatalf("concurrency: %d %s", code, body)
	}
	// 模型列表（vendorGroups 形态）
	code, body = h.do(t, "GET", "/api/admin/models", nil)
	if !strings.Contains(string(body), `"vendorGroups":[`) {
		t.Fatalf("models list: %s", body)
	}

	// 路由：入口 → 规则整存 → 列表 → 引用目标
	code, _ = h.do(t, "POST", "/api/admin/route-rules/entries", []byte(`{"entryName":"main"}`))
	if code != 200 {
		t.Fatal("create entry")
	}
	code, _ = h.do(t, "POST", "/api/admin/route-rules/entries", []byte(`{"entryName":"main"}`))
	if code != http.StatusConflict {
		t.Fatalf("重复入口应 409: %d", code)
	}
	code, body = h.do(t, "GET", "/api/admin/route-rules/entries", nil)
	_ = extractFirstID(body) // entryID 经入口名寻址
	saveBody := `{"externalModelName":"main","supportsRouteReferences":true,"rules":[` +
		`{"targetKind":"Site","siteId":"` + siteID + `","siteModelName":"gpt-x-remote","upstreamModelName":"gpt-x","isEnabled":true,"availabilityMode":"AllDay"}]}`
	code, _ = h.do(t, "POST", "/api/admin/route-rules/save", []byte(saveBody))
	if code != 200 {
		t.Fatal("save rules")
	}
	code, body = h.do(t, "GET", "/api/admin/route-rules/list?modelName=main", nil)
	if !strings.Contains(string(body), `"priority":0`) || !strings.Contains(string(body), "gpt-x-remote") {
		t.Fatalf("rules list: %s", body)
	}
	// RouteRuleItem 契约字段为 ruleId（非 id）
	ruleID := jsonPathString(body, "data", "0", "ruleId")
	code, _ = h.do(t, "POST", "/api/admin/route-rules/toggle/"+ruleID, nil)
	if code != 200 {
		t.Fatal("toggle rule")
	}
	// toggle 回启用（后续热路径断言需要规则生效）
	code, _ = h.do(t, "POST", "/api/admin/route-rules/toggle/"+ruleID, nil)
	if code != 200 {
		t.Fatal("toggle rule back")
	}
	// 唯一入口 main 返回但标记不可自引用（对齐 .NET GetReferenceTargets）
	code, body = h.do(t, "GET", "/api/admin/route-rules/reference-targets?parentEntryName=main", nil)
	if !strings.Contains(string(body), `"entryName":"main"`) || !strings.Contains(string(body), `"canSelect":false`) || !strings.Contains(string(body), `"入口不能引用自身"`) {
		t.Fatalf("reference targets 自引用标记: %s", body)
	}
	// 第二入口 entry-b（含 1 条规则）→ 出现在候选中
	h.do(t, "POST", "/api/admin/route-rules/entries", []byte(`{"entryName":"entry-b"}`))
	h.do(t, "POST", "/api/admin/route-rules/save", []byte(`{"externalModelName":"entry-b","supportsRouteReferences":true,"rules":[{"targetKind":"Site","siteId":"`+siteID+`","siteModelName":"gpt-x-remote","upstreamModelName":"gpt-x","isEnabled":true,"availabilityMode":"AllDay"}]}`))
	code, body = h.do(t, "GET", "/api/admin/route-rules/reference-targets?parentEntryName=main", nil)
	if !strings.Contains(string(body), `"entryName":"entry-b"`) || !strings.Contains(string(body), `"candidateCount":1`) {
		t.Fatalf("reference targets: %s", body)
	}
	// 热路径联动：入口展开经缓存可见（metadata 失效已触发）
	targets, err := h.Cache.GetRouteTargets(context.Background(), "main")
	if err != nil || len(targets) != 1 {
		t.Fatalf("热路径展开应 1 条: %v %d", err, len(targets))
	}
	if targets[0].CircuitKey == (circuitKeyZero()) {
		t.Fatal("熔断键未派生")
	}

	// 兼容规则集
	code, _ = h.do(t, "POST", "/api/admin/compatibility-profiles",
		[]byte(`{"name":"宽松","description":"d","rulesJson":"[{\"op\":\"strip\",\"target\":\"metadata\"}]","isEnabled":true}`))
	if code != 200 {
		t.Fatal("create profile")
	}
	code, body = h.do(t, "GET", "/api/admin/compatibility-profiles", nil)
	if !strings.Contains(string(body), `"ruleCount":1`) {
		t.Fatalf("profiles list: %s", body)
	}
	profileID := extractFirstID(body)
	code, _ = h.do(t, "DELETE", "/api/admin/compatibility-profiles/"+profileID, nil)
	if code != 200 {
		t.Fatal("delete profile")
	}
}

func circuitKeyZero() (k circuitKeyAlias) { return }

type circuitKeyAlias = [16]byte

func extractFirstID(body []byte) string {
	return jsonPathString(body, "data", "0", "id")
}

func extractNestedID(body []byte, field string) string {
	return jsonPathString(body, "data", field, "0", "mappingId")
}

// jsonPath 支持数组下标（"0"/"1"…）。
func init() {
	orig := jsonPathString
	_ = orig
}

// G2.2 厂商目录 / 价格表端点（经内核路由 + JWT 守卫）：裸对象响应、业务失败 HTTP 200 + success=false、
// 保存后价格表条目带 vendorName、模型列表按真实厂商规则分组。
func TestAdminVendorPricingEndpoints(t *testing.T) {
	h := newAdminHarness(t)
	// 守卫生效：无 token → 401。
	code, _ := DoJSON(t, h.Client, "GET", h.URL+"/api/admin/models/vendor-catalog", nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401: %d", code)
	}
	// GET：裸对象（无 success/data 包装），全新目录仅「未分类」。
	code, body := h.do(t, "GET", "/api/admin/models/vendor-catalog", nil)
	if code != 200 || !strings.HasPrefix(string(body), `{"vendors":[`) || strings.Contains(string(body), `"success"`) {
		t.Fatalf("GET vendor-catalog: %d %s", code, body)
	}
	// PUT：合法目录 → 非泛型 Ok（无 data 键）。
	code, body = h.do(t, "PUT", "/api/admin/models/vendor-catalog",
		[]byte(`{"vendors":[{"vendorName":"OpenAI","sortOrder":1,"iconSvgBody":"<svg viewBox=\"0 0 1 1\"><p/></svg>"}],"rules":[{"vendorName":"openai","pattern":"gpt*","priority":1}]}`))
	if code != 200 || !strings.HasPrefix(string(body), `{"success":true,"message":"厂商规则已保存","errorCode":null}`) {
		t.Fatalf("PUT vendor-catalog: %d %s", code, body)
	}
	// PUT：引用不存在的厂商 → 200 + success=false（文案逐字对齐 .NET）。
	code, body = h.do(t, "PUT", "/api/admin/models/vendor-catalog",
		[]byte(`{"vendors":[{"vendorName":"A"}],"rules":[{"vendorName":"B","pattern":"x*"}]}`))
	if code != 200 || !strings.Contains(string(body), `"message":"保存失败：匹配规则引用了不存在的厂商：B"`) ||
		!strings.Contains(string(body), `"errorCode":"save_failed"`) || strings.Contains(string(body), `"data"`) {
		t.Fatalf("PUT 校验失败: %d %s", code, body)
	}
	// PUT pricing：规范化（去重、汇率钳制）→ GET：裸对象、decimal 标度、vendorName。
	code, body = h.do(t, "PUT", "/api/admin/models/pricing", []byte(`{"usdToCny":500,"models":[
		{"id":"gpt-x","input":5,"output":25,"cacheRead":0.5},
		{"id":"other","input":1.50}]}`))
	if code != 200 || !strings.Contains(string(body), `"模型价格已保存"`) {
		t.Fatalf("PUT pricing: %d %s", code, body)
	}
	code, body = h.do(t, "GET", "/api/admin/models/pricing", nil)
	if code != 200 || !strings.HasPrefix(string(body), `{"usdToCny":100,"models":[`) || strings.Contains(string(body), `"success"`) {
		t.Fatalf("GET pricing: %d %s", code, body)
	}
	if !strings.Contains(string(body), `"vendorName":"OpenAI"`) || !strings.Contains(string(body), `"vendorName":"未分类"`) ||
		!strings.Contains(string(body), `"input":1.50`) || !strings.Contains(string(body), `"offPeak":null`) {
		t.Fatalf("GET pricing 内容: %s", body)
	}
	// PUT pricing：JSON null → 400 empty_input。
	code, body = h.do(t, "PUT", "/api/admin/models/pricing", []byte(`null`))
	if code != http.StatusBadRequest || !strings.Contains(string(body), `"价格数据不能为空"`) {
		t.Fatalf("PUT pricing null: %d %s", code, body)
	}
	// 模型列表：gpt-x 归 OpenAI（带图标），自定义模型归未分类。
	for _, name := range []string{"gpt-x", "my-model"} {
		if code, _ = h.do(t, "POST", "/api/admin/models", []byte(`{"modelName":"`+name+`"}`)); code != 200 {
			t.Fatalf("create %s: %d", name, code)
		}
	}
	code, body = h.do(t, "GET", "/api/admin/models", nil)
	if code != 200 || !strings.HasPrefix(string(body), `{"success":true,"message":null,"errorCode":null,"data":{"vendorGroups":[`) {
		t.Fatalf("models list: %d %s", code, body)
	}
	// Go 的 encoding/json 会把 < > & 转义成 \u003c 等（.NET 转义更多），按解码后的值断言。
	groups, _ := jsonPathValue(body, []string{"data", "vendorGroups"}).([]any)
	if len(groups) != 2 {
		t.Fatalf("models list 分组数 %d: %s", len(groups), body)
	}
	first, _ := groups[0].(map[string]any)
	last, _ := groups[1].(map[string]any)
	firstModels, _ := first["models"].([]any)
	lastModels, _ := last["models"].([]any)
	if first["vendorName"] != "OpenAI" || first["iconSvgBody"] != `<svg viewBox="0 0 1 1"><p/></svg>` ||
		len(firstModels) != 1 || firstModels[0].(map[string]any)["modelName"] != "gpt-x" ||
		last["vendorName"] != "未分类" || len(lastModels) != 1 || lastModels[0].(map[string]any)["modelName"] != "my-model" {
		t.Fatalf("models list 分组: %s", body)
	}
}
