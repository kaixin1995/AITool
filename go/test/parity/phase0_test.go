package parity

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"net/http/httptest"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/web"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// G0.6/G0.7 Phase 0 端到端验收：宿主装配 + 守卫覆盖 + 静态托管 + gzip 语义。

func TestHealthEndpoint(t *testing.T) {
	h := NewHarness(t)
	code, body := DoJSON(t, h.Server.Client(), "GET", h.Server.URL+"/health", nil, nil)
	if code != 200 {
		t.Fatalf("/health 状态码 %d", code)
	}
	if err := JSONEqual(body, []byte(`{"status":"ok"}`)); err != nil {
		t.Fatal(err)
	}
}

// 守卫覆盖专项（rust 版曾因 fallback 注册顺序导致守卫裸奔）：
// 1) /api/admin/* 未经守卫不得直达；2) 白名单外 /api 401 JSON；3) 白名单路径不 401。
func TestGuardCoverage(t *testing.T) {
	h := NewHarness(t)
	client := h.Server.Client()

	code, body := DoJSON(t, client, "GET", h.Server.URL+"/api/admin/plugins", nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("未认证控制面应 401, got %d", code)
	}
	if !strings.Contains(string(body), `"unauthenticated"`) {
		t.Fatalf("401 响应应为 unauthenticated 信封: %s", body)
	}
	// 白名单外 auth 端点
	code, _ = DoJSON(t, client, "POST", h.Server.URL+"/api/auth/login", []byte(`{}`), nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("未认证 login 应 401（Phase 0 占位）, got %d", code)
	}
	// 白名单内 status 可匿名访问
	code, body = DoJSON(t, client, "GET", h.Server.URL+"/api/auth/status", nil, nil)
	if code != 200 {
		t.Fatalf("auth/status 应匿名 200, got %d", code)
	}
	var status map[string]any
	if err := json.Unmarshal(body, &status); err != nil {
		t.Fatal(err)
	}
	if _, ok := status["hasPassword"]; !ok {
		t.Fatalf("status 形状缺失 hasPassword: %s", body)
	}
}

func TestStaticAndSPAFallback(t *testing.T) {
	h := NewHarness(t)
	client := h.Server.Client()

	// 根路径 → index.html（no-cache）
	resp, err := client.Get(h.Server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(data), "spa-index") {
		t.Fatalf("根路径应回 index: %d %s", resp.StatusCode, data)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("index 应 no-cache, got %q", cc)
	}
	// SPA history 路由 fallback
	resp2, _ := client.Get(h.Server.URL + "/login")
	data2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if !strings.Contains(string(data2), "spa-index") {
		t.Fatal("/login 应 SPA fallback 到 index")
	}
	// /assets 强缓存
	resp3, _ := client.Get(h.Server.URL + "/assets/app.js")
	resp3.Body.Close()
	if cc := resp3.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("/assets 应 immutable 强缓存, got %q", cc)
	}
	// /api 未匹配 → 401（对齐 .NET：认证先于路由，未知 API 路径不泄露存在性）
	code, body := DoJSON(t, client, "GET", h.Server.URL+"/api/unknown-endpoint", nil, nil)
	if code != http.StatusUnauthorized || !strings.Contains(string(body), `"unauthenticated"`) {
		t.Fatalf("/api 未匹配应 401, got %d %s", code, body)
	}
}

func TestGzipOnlyOnAPI(t *testing.T) {
	h := NewHarness(t)
	client := h.Server.Client()

	req, _ := http.NewRequest("GET", h.Server.URL+"/api/auth/status", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("/api 响应应 gzip, got %q", resp.Header.Get("Content-Encoding"))
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(gz)
	if !strings.Contains(string(data), "hasPassword") {
		t.Fatalf("gzip 解压内容异常: %s", data)
	}

	// /health 不压缩
	req2, _ := http.NewRequest("GET", h.Server.URL+"/health", nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.Header.Get("Content-Encoding") == "gzip" {
		t.Fatal("/health 不应压缩")
	}
}

// 插件启停 → 管理模块路由出现/消失，且守卫仍覆盖（G0.7 守卫回归）。
type mockBase struct{}

func (mockBase) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{ID: "echo", Name: "Echo", Version: "0", Category: pluginsdk.CategoryAdmin, DefaultEnabled: true}
}
func (mockBase) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (mockBase) Reload(context.Context, json.RawMessage) error  { return nil }
func (mockBase) Stop(context.Context) error                     { return nil }

type echoModule struct{ mockBase }

func (m *echoModule) Register(r pluginsdk.Registrar) error {
	r.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/echo", Mount: func(r chi.Router) {
		r.Get("/ping", func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(http.StatusOK) })
	}})
	return nil
}

func TestPluginAdminRouteLifecycle(t *testing.T) {
	// 本测试用透传守卫内核区分路由生命周期；401 语义由 TestGuardCoverage 锁定
	k := kernel.New(kernel.Options{Logger: logging.Discard(), Guard: kernel.PassthroughGuard()})
	t.Cleanup(func() { k.Shutdown(context.Background()) })
	www := t.TempDir()
	ts := httptest.NewServer((&web.Server{Kernel: k, WWWRoot: www}).Handler())
	t.Cleanup(ts.Close)

	p := &echoModule{}
	if err := k.Register(p); err != nil {
		t.Fatal(err)
	}
	// 激活前 404
	code, _ := DoJSON(t, ts.Client(), "GET", ts.URL+"/api/admin/echo/ping", nil, nil)
	if code != 404 {
		t.Fatalf("激活前应 404, got %d", code)
	}
	if err := k.Activate(context.Background(), "echo"); err != nil {
		t.Fatal(err)
	}
	// 激活后：透传守卫下端点可达 200
	code, _ = DoJSON(t, ts.Client(), "GET", ts.URL+"/api/admin/echo/ping", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("激活后应 200, got %d", code)
	}
	// 停用后路由消失
	if err := k.Deactivate("echo"); err != nil {
		t.Fatal(err)
	}
	code, _ = DoJSON(t, ts.Client(), "GET", ts.URL+"/api/admin/echo/ping", nil, nil)
	if code != 404 {
		t.Fatalf("停用后应 404, got %d", code)
	}
}
