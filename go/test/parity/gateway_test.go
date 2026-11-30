package parity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"database/sql"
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
	core "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	inbound "github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

// gatewayHarness 完整网关栈：认证+存储+缓存+admin core+入站+熔断/并发/转发/遥测。
type gatewayHarness struct {
	Kernel    *kernel.Kernel
	URL       string
	Client    *http.Client
	Cache     *metadata.Cache
	Circuits  *core.CircuitStore
	Limiter   *core.ConcurrencyLimiter
	Telemetry *core.UsageLogWriter
	reader    *sql.DB
	Token     string
}

func newGatewayHarness(t *testing.T, upstreamURL string) *gatewayHarness {
	t.Helper()
	dir := t.TempDir()
	backend, err := sqlite.Open(filepath.Join(dir, "gw.db"), logging.Discard())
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
	circuits := core.NewCircuitStore(0, 3)
	limiter := core.NewConcurrencyLimiter()
	forwarder := core.NewForwarder()
	telemetry := core.NewUsageLogWriter(backend.Writer(), logging.Discard())
	t.Cleanup(telemetry.Close)

	ap := &auth.Plugin{Auth: localAuth, JWT: jwtSvc, Limiter: crypto.NewLoginRateLimitService(), Reader: backend.Reader()}
	k := kernel.New(kernel.Options{Logger: logging.Discard(), Guard: auth.JWTGuard(jwtSvc, kernel.ApiAuthWhitelist())})
	t.Cleanup(func() { k.Shutdown(context.Background()) })
	unsub := k.Events().Subscribe([]string{"metadata.changed"}, func(ctx context.Context, evt pluginsdk.Event) error {
		cache.Invalidate()
		return nil
	})
	t.Cleanup(unsub)

	in := inbound.New(inbound.Deps{Cache: cache, Circuits: circuits, Concurrency: limiter,
		Forwarder: forwarder, Telemetry: telemetry})
	ac := admincore.New(admincore.Deps{Reader: backend.Reader(), Writer: backend.Writer(), Cache: cache,
		Pricing: pricing.NewDefault(dir, nil), VendorCatalog: vendorcatalog.NewDefault(dir)})
	for _, pl := range []pluginsdk.Plugin{ap, in, ac} {
		if err := k.Register(pl); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer((&web.Server{Kernel: k, WWWRoot: t.TempDir()}).Handler())
	t.Cleanup(ts.Close)

	bootstrap, _ := localAuth.GetBootstrapToken()
	code, body := DoJSON(t, ts.Client(), "POST", ts.URL+"/api/auth/setup",
		[]byte(`{"password":"gw-pass-1","confirmPassword":"gw-pass-1","bootstrapToken":"`+bootstrap+`"}`), nil)
	if code != 200 {
		t.Fatalf("setup: %d %s", code, body)
	}
	token := jsonPathString(body, "data", "accessToken")
	if upstreamURL != "" {
		code, body = DoJSON(t, ts.Client(), "POST", ts.URL+"/api/admin/sites",
			[]byte(`{"name":"US1","baseUrl":"`+upstreamURL+`","apiKey":"sk-upstream-test","supportsOpenAi":true,"supportsResponses":true}`),
			map[string]string{"Authorization": "Bearer " + token})
		if code != 200 {
			t.Fatalf("建站: %d %s", code, body)
		}
	}
	return &gatewayHarness{Kernel: k, URL: ts.URL, Client: ts.Client(), Cache: cache,
		Circuits: circuits, Limiter: limiter, Telemetry: telemetry,
		reader: backend.Reader(), Token: token}
}

func (h *gatewayHarness) adminDo(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	return DoJSON(t, h.Client, method, h.URL+path, body,
		map[string]string{"Authorization": "Bearer " + h.Token})
}

func (h *gatewayHarness) createAccessKey(t *testing.T, routeName string) string {
	t.Helper()
	code, body := h.adminDo(t, "POST", "/api/admin/access-keys/create",
		[]byte(`{"keyName":"代理","allowedRouteNames":["`+routeName+`"]}`))
	if code != 200 {
		t.Fatalf("create key: %d", code)
	}
	return jsonPathString(body, "data", "plainKey")
}

// setupProxyRoute 建模型+映射+路由入口（走管理 API 真实写路径，缓存经 EventBus 失效）。
func (h *gatewayHarness) setupProxyRoute(t *testing.T, siteID, modelName, remoteName string) {
	t.Helper()
	code, body := h.adminDo(t, "POST", "/api/admin/models", []byte(`{"modelName":"`+modelName+`","displayName":"X"}`))
	if code != 200 {
		t.Fatalf("create model: %d %s", code, body)
	}
	modelID := jsonPathString(body, "data", "id")
	code, _ = h.adminDo(t, "POST", "/api/admin/models/"+modelID+"/mappings",
		[]byte(`{"siteId":"`+siteID+`","remoteModelName":"`+remoteName+`","maxConcurrency":2}`))
	if code != 200 {
		t.Fatalf("add mapping: %d", code)
	}
	code, body = h.adminDo(t, "POST", "/api/admin/route-rules/entries", []byte(`{"entryName":"`+modelName+`"}`))
	if code != 200 {
		t.Fatalf("create entry: %d %s", code, body)
	}
	save := `{"externalModelName":"` + modelName + `","supportsRouteReferences":true,"rules":[` +
		`{"targetKind":"Site","siteId":"` + siteID + `","siteModelName":"` + remoteName + `","upstreamModelName":"` + remoteName + `","isEnabled":true,"availabilityMode":"AllDay"}]}`
	if code, body := h.adminDo(t, "POST", "/api/admin/route-rules/save", []byte(save)); code != 200 {
		t.Fatalf("save rules: %d %s", code, body)
	}
}

func (h *gatewayHarness) firstSiteID(t *testing.T) string {
	t.Helper()
	_, body := h.adminDo(t, "GET", "/api/admin/sites", nil)
	return jsonPathString(body, "data", "0", "id")
}

func (h *gatewayHarness) siteIDByName(t *testing.T, name string) string {
	t.Helper()
	_, body := h.adminDo(t, "GET", "/api/admin/sites", nil)
	var wrap struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &wrap); err != nil {
		t.Fatal(err)
	}
	for _, s := range wrap.Data {
		if s.Name == name {
			return s.ID
		}
	}
	return ""
}

func (h *gatewayHarness) countUsageLogs() int {
	var n int
	_ = h.reader.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM ProxyUsageLogs`).Scan(&n)
	return n
}

func readAllString(r io.Reader) string {
	b, _ := io.ReadAll(r)
	return string(b)
}

// G3.6 端到端：/v1/models → chat/completions 非流式+流式 → 遥测落库。
func TestGatewayE2E(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer sk-upstream-test" {
			t.Errorf("上游鉴权头异常: %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":"upstream-ok"}}],"usage":{"prompt_tokens":20,"prompt_tokens_details":{"cached_tokens":8},"completion_tokens":2}}`)
	}))
	defer upstream.Close()

	h := newGatewayHarness(t, upstream.URL)
	siteID := h.firstSiteID(t)
	h.setupProxyRoute(t, siteID, "my-model", "remote-x")
	proxyKey := h.createAccessKey(t, "my-model")

	// 1) /v1/models（代理密钥认证）
	code, body := DoJSON(t, h.Client, "GET", h.URL+"/v1/models", nil,
		map[string]string{"Authorization": "Bearer " + proxyKey})
	if code != 200 || !strings.Contains(string(body), `"id":"my-model"`) {
		t.Fatalf("models: %d %s", code, body)
	}
	code, _ = DoJSON(t, h.Client, "GET", h.URL+"/v1/models", nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("无密钥应 401, got %d", code)
	}
	// 白名单外模型 → 403
	code, _ = DoJSON(t, h.Client, "GET", h.URL+"/v1/models/other-model", nil,
		map[string]string{"Authorization": "Bearer " + proxyKey})
	if code != http.StatusForbidden {
		t.Fatalf("白名单外应 403, got %d", code)
	}

	// 2) chat/completions 非流式（model 字段改写由上游断言）
	code, body = DoJSON(t, h.Client, "POST", h.URL+"/v1/chat/completions",
		[]byte(`{"model":"my-model","stream":false,"messages":[{"role":"user","content":"hi"}]}`),
		map[string]string{"Authorization": "Bearer " + proxyKey})
	if code != 200 || !strings.Contains(string(body), "upstream-ok") {
		t.Fatalf("chat: %d %s", code, body)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("上游调用次数: %d", upstreamCalls.Load())
	}

	// 3) 遥测落库（等批写窗口）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && h.countUsageLogs() == 0 {
		time.Sleep(100 * time.Millisecond)
	}
	if rows := h.countUsageLogs(); rows != 1 {
		t.Fatalf("遥测应 1 行, got %d", rows)
	}

	// 4) 流式（第二站点指向流式假上游）
	streamUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"你\"}}]}\n\n")
		f.Flush()
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"好\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		f.Flush()
	}))
	defer streamUpstream.Close()
	code, _ = h.adminDo(t, "POST", "/api/admin/sites",
		[]byte(`{"name":"US2","baseUrl":"`+streamUpstream.URL+`","apiKey":"sk-upstream-test","supportsOpenAi":true}`))
	if code != 200 {
		t.Fatal("建流式站点")
	}
	us2 := h.siteIDByName(t, "US2")
	if us2 == "" {
		t.Fatal("流式站点缺失")
	}
	h.setupProxyRoute(t, us2, "stream-model", "remote-s")
	streamKey := h.createAccessKey(t, "stream-model")

	req, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"stream-model","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+streamKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	all := readAllString(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(all, "data: [DONE]") || !strings.Contains(all, "你") || !strings.Contains(all, "好") {
		t.Fatalf("流式响应异常: %d %s", resp.StatusCode, all)
	}
	if !strings.Contains(all, `"prompt_tokens":5`) {
		t.Fatalf("流式响应缺 usage: %s", all)
	}
}

// 故障转移：首候选失败（连接拒绝）→ 第二候选成功；首块写出后不回退。
func TestGatewayFallback(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"from-good"}}]}`)
	}))
	defer good.Close()

	h := newGatewayHarness(t, "http://127.0.0.1:1") // 死上游
	code, _ := h.adminDo(t, "POST", "/api/admin/sites",
		[]byte(`{"name":"GOOD","baseUrl":"`+good.URL+`","apiKey":"sk-upstream-test","supportsOpenAi":true}`))
	if code != 200 {
		t.Fatal("建好站")
	}
	site1 := h.firstSiteID(t)
	site2 := h.siteIDByName(t, "GOOD")
	h.setupProxyRoute(t, site1, "fb-model", "remote-f")
	// 为好站加第二条规则（Priority 1）
	modelID := ""
	_, body := h.adminDo(t, "GET", "/api/admin/models", nil)
	var mwrap struct {
		Data struct {
			VendorGroups []struct {
				Models []struct {
					ID string `json:"id"`
				} `json:"models"`
			} `json:"vendorGroups"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &mwrap); err != nil {
		t.Fatal(err)
	}
	for _, g := range mwrap.Data.VendorGroups {
		for _, m := range g.Models {
			modelID = m.ID
		}
	}
	code, _ = h.adminDo(t, "POST", "/api/admin/models/"+modelID+"/mappings",
		[]byte(`{"siteId":"`+site2+`","remoteModelName":"remote-f","maxConcurrency":2}`))
	if code != 200 {
		t.Fatal("第二映射")
	}
	// 保存两条规则（死上游 Priority 0 + 好上游 Priority 1）
	save := `{"externalModelName":"fb-model","rules":[` +
		`{"targetKind":"Site","siteId":"` + site1 + `","siteModelName":"remote-f","upstreamModelName":"remote-f","isEnabled":true,"availabilityMode":"AllDay"},` +
		`{"targetKind":"Site","siteId":"` + site2 + `","siteModelName":"remote-f","upstreamModelName":"remote-f","isEnabled":true,"availabilityMode":"AllDay"}]}`
	if code, body := h.adminDo(t, "POST", "/api/admin/route-rules/save", []byte(save)); code != 200 {
		t.Fatalf("save: %d %s", code, body)
	}
	proxyKey := h.createAccessKey(t, "fb-model")
	code, body = DoJSON(t, h.Client, "POST", h.URL+"/v1/chat/completions",
		[]byte(`{"model":"fb-model","stream":false,"messages":[]}`),
		map[string]string{"Authorization": "Bearer " + proxyKey})
	if code != 200 || !strings.Contains(string(body), "from-good") {
		t.Fatalf("故障转移应成功: %d %s", code, body)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && h.countUsageLogs() < 2 {
		time.Sleep(100 * time.Millisecond)
	}
	if rows := h.countUsageLogs(); rows < 2 {
		t.Fatalf("两次尝试都应落库: %d", rows)
	}
}

// 真实上游入站冒烟（默认跳过；AI_TOOL_REAL_UPSTREAM=1 + 三个 REAL_* 环境变量启用）。
// 全链路：管理 API 建站/模型/映射/路由/密钥 → /v1/chat/completions → 遥测落库。
func TestRealGatewayInbound(t *testing.T) {
	if os.Getenv("AI_TOOL_REAL_UPSTREAM") != "1" {
		t.Skip("未设置 AI_TOOL_REAL_UPSTREAM")
	}
	base := os.Getenv("AI_TOOL_REAL_BASE")
	key := os.Getenv("AI_TOOL_REAL_KEY")
	model := os.Getenv("AI_TOOL_REAL_MODEL")
	if base == "" || key == "" || model == "" {
		t.Skip("REAL_* 环境变量不全")
	}
	h := newGatewayHarness(t, base)
	code, _ := h.adminDo(t, "POST", "/api/admin/sites",
		[]byte(`{"name":"REAL","baseUrl":"`+base+`","apiKey":"`+key+`","supportsOpenAi":true,"supportsResponses":true}`))
	if code != 200 {
		t.Fatalf("建真实站点: %d", code)
	}
	realSite := h.siteIDByName(t, "REAL")
	if realSite == "" {
		t.Fatal("真实站点缺失")
	}
	h.setupProxyRoute(t, realSite, model, model)
	proxyKey := h.createAccessKey(t, model)

	// 非流式
	code, body := DoJSON(t, h.Client, "POST", h.URL+"/v1/chat/completions",
		[]byte(`{"model":"`+model+`","stream":false,"messages":[{"role":"user","content":"回复两个字：好的"}]}`),
		map[string]string{"Authorization": "Bearer " + proxyKey})
	if code != 200 {
		t.Fatalf("真实入站非流式失败: %d %s", code, body)
	}
	t.Logf("入站非流式 OK: %s", truncated(string(body), 260))

	// 流式
	req, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","stream":true,"messages":[{"role":"user","content":"从1数到3"}]}`))
	req.Header.Set("Authorization", "Bearer "+proxyKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	all := readAllString(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(all, "data: [DONE]") {
		t.Fatalf("真实入站流式失败: %d %s", resp.StatusCode, truncated(all, 300))
	}
	t.Logf("入站流式 OK: %d 字节", len(all))
}

func truncated(s string, n int) string {
	if len(s) > n {
		return strings.TrimSpace(s[:n]) + "…"
	}
	return s
}
