package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/codex"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/google"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/kimi"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/xai"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestGatewayWiringPhase7AdminRoutes(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "aitool.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	backend, err := sqlite.Open(dbPath, logger)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer backend.Close()
	if err := backend.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}
	// Enable OAuth & OAuth inspection feature gates.
	if _, err := backend.Writer().ExecContext(ctx,
		`UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1, CodexInspectionEnabled=1, CodexInspectionIntervalSeconds=300, CodexQuotaMaxCacheHours=6, CodexAutoDisableThresholdPercent=95, CodexInspectionCacheEnabled=1 WHERE Id=1`); err != nil {
		t.Fatalf("seed settings: %v", err)
	}

	k := kernel.New(kernel.Options{
		Logger: logger,
		Guard:  func(next http.Handler) http.Handler { return next },
	})
	defer k.Shutdown(ctx)

	metaCache := metadata.NewCache(backend.Reader(), logger)
	circuits := coreproxy.NewCircuitStore(0, 0)
	limiter := coreproxy.NewConcurrencyLimiter()
	forwarder := coreproxy.NewForwarder()
	telemetry := coreproxy.NewUsageLogWriter(backend.Writer(), logger)
	defer telemetry.Close()

	gw, err := newGatewayWiring(ctx, dbPath, filepath.Join(tmp, "profiles.json"), tmp, backend, metaCache, circuits, forwarder, logger)
	if err != nil {
		t.Fatalf("newGatewayWiring: %v", err)
	}
	gw.attachTelemetry(telemetry)

	codexP := codex.NewPlugin(gw.wireCodexDeps(codex.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	googleP := google.NewPlugin(gw.wireGoogleDeps(google.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	kimiP := kimi.NewPlugin(gw.wireKimiDeps(kimi.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	xaiP := xai.NewPlugin(gw.wireXaiDeps(xai.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))

	gw.buildInspection(codexP, googleP, kimiP, xaiP)

	inDeps := gw.wireInboundDeps(inbound.Deps{
		Cache: metaCache, Circuits: circuits, Concurrency: limiter, Forwarder: forwarder, Telemetry: telemetry,
	}, codexP, googleP, kimiP, xaiP)

	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		t.Fatalf("register sqlite: %v", err)
	}
	if err := k.Register(codexP); err != nil {
		t.Fatalf("register codex: %v", err)
	}
	if err := k.Register(googleP); err != nil {
		t.Fatalf("register google: %v", err)
	}
	if err := k.Register(kimiP); err != nil {
		t.Fatalf("register kimi: %v", err)
	}
	if err := k.Register(xaiP); err != nil {
		t.Fatalf("register xai: %v", err)
	}
	if err := gw.registerExtendedPlugins(k, inDeps); err != nil {
		t.Fatalf("registerExtendedPlugins: %v", err)
	}
	pricingSvc := pricing.NewDefault(tmp, logger)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	adminCore := admincore.New(gw.wireAdminDeps(admincore.Deps{
		Reader: backend.Reader(), Writer: backend.Writer(), Cache: metaCache, Pricing: pricingSvc,
	}))
	inPlugin := inbound.New(inDeps)
	if err := k.Register(adminCore); err != nil {
		t.Fatalf("register admincore: %v", err)
	}
	if err := gw.registerObservabilityPlugins(k, pricingSvc, metaCache, inPlugin, circuits, telemetry); err != nil {
		t.Fatalf("registerObservabilityPlugins: %v", err)
	}
	if err := k.ActivateAll(ctx); err != nil {
		t.Fatalf("ActivateAll: %v", err)
	}

	router := k.Router()

	// 1. Device OAuth vendors endpoint (ApiResponse envelope, 12 vendors).
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/device-oauth/vendors", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/admin/device-oauth/vendors status=%d body=%s", rec.Code, rec.Body.String())
	}
	var vendorResp struct {
		Success bool              `json:"success"`
		Data    []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &vendorResp); err != nil || !vendorResp.Success || len(vendorResp.Data) != 12 {
		t.Fatalf("unexpected device vendors payload: %s err=%v", rec.Body.String(), err)
	}

	// 2. Account pools list & sync status (ApiResponse envelope).
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/account-pools", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/admin/account-pools status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/account-pools/sync-status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/admin/account-pools/sync-status status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Inspection routes on Codex AdminAPI (bare JSON, 200 on status/logs, 204 on empty last-run).
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/oauth/inspection/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/admin/oauth/inspection/status status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/oauth/inspection/logs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/admin/oauth/inspection/logs status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/oauth/inspection/last-run", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("/api/admin/oauth/inspection/last-run status=%d want 204 body=%s", rec.Code, rec.Body.String())
	}

	// 4. Phase 8 sitequota + observability + chat endpoints return 200 on empty DB.
	for _, route := range []string{
		"/api/admin/sites/quota/overview",
		"/api/admin/usage-logs/filters",
		"/api/admin/usage-logs/list",
		"/api/admin/usage-logs/summary",
		"/api/admin/route-fallback/list",
		"/api/admin/route-fallback/summary",
		"/api/admin/analytics/options",
		"/api/admin/analytics/dashboard",
		"/api/admin/detection/matrix",
		"/api/admin/detection-tasks",
		"/api/admin/model-health",
		"/api/admin/chat/models",
		"/api/admin/chat/targets",
	} {
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("Phase 8 route %s status=%d body=%s", route, rec.Code, rec.Body.String())
		}
	}
}

func TestGatewayWiringPhase8EndToEndFlow(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "aitool-e2e.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if stream, _ := body["stream"].(bool); stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"live-e2e\"}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":2}}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			_, _ = fmt.Fprint(w, `{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"pong"}}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`)
		case "/user/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"42.50","granted_balance":"2.50","topped_up_balance":"40.00"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	backend, err := sqlite.Open(dbPath, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	if err := backend.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}

	now := domain.NewDbTime(time.Now().Local())
	siteID := "11111111-1111-1111-1111-111111111111"
	modelID := "22222222-2222-2222-2222-222222222222"
	mapID := "33333333-3333-3333-3333-333333333333"
	balCfg := fmt.Sprintf(`{"url":%q,"method":"GET","expression":"$.balance_infos[0].total_balance","currency":"CNY"}`, up.URL+"/user/info")
	if err := storage.Insert(ctx, backend.Writer(), &domain.Site{
		Id: siteID, Name: "E2ESite", BaseUrl: up.URL, EndpointPathMode: "standard-root",
		ApiKey: "sk-e2e", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true,
		ClientEmulation: "default", QuotaBalanceJson: &balCfg, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.SiteKey{
		Id: "44444444-1111-1111-1111-111111111111", SiteId: siteID, KeyValue: "sk-e2e-k1", Priority: 1, IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.ModelLibraryItem{
		Id: modelID, ModelName: "test", DisplayName: "test", ModelType: "chat", IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.SiteModelMapping{
		Id: mapID, SiteId: siteID, ModelLibraryItemId: modelID, RemoteModelName: "test", IsEnabled: true, ClientEmulation: "default",
	}); err != nil {
		t.Fatal(err)
	}

	k := kernel.New(kernel.Options{Logger: logger, Guard: func(next http.Handler) http.Handler { return next }})
	defer k.Shutdown(ctx)

	metaCache := metadata.NewCache(backend.Reader(), logger)
	circuits := coreproxy.NewCircuitStore(0, 0)
	limiter := coreproxy.NewConcurrencyLimiter()
	forwarder := coreproxy.NewForwarder()
	telemetry := coreproxy.NewUsageLogWriter(backend.Writer(), logger)
	gw, err := newGatewayWiring(ctx, dbPath, filepath.Join(tmp, "profiles.json"), tmp, backend, metaCache, circuits, forwarder, logger)
	if err != nil {
		t.Fatal(err)
	}
	codexP := codex.NewPlugin(gw.wireCodexDeps(codex.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	googleP := google.NewPlugin(gw.wireGoogleDeps(google.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	kimiP := kimi.NewPlugin(gw.wireKimiDeps(kimi.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	xaiP := xai.NewPlugin(gw.wireXaiDeps(xai.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	gw.buildInspection(codexP, googleP, kimiP, xaiP)

	inDeps := gw.wireInboundDeps(inbound.Deps{Cache: metaCache, Circuits: circuits, Concurrency: limiter, Forwarder: forwarder, Telemetry: telemetry}, codexP, googleP, kimiP, xaiP)
	inPlugin := inbound.New(inDeps)
	pricingSvc := pricing.NewDefault(tmp, logger)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	adminCore := admincore.New(gw.wireAdminDeps(admincore.Deps{Reader: backend.Reader(), Writer: backend.Writer(), Cache: metaCache, Pricing: pricingSvc}))

	for _, p := range []any{
		gw.siteQuotaPlugin, inPlugin, adminCore,
	} {
		_ = p
	}
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(codexP); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(googleP); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(kimiP); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(xaiP); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(inPlugin); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(adminCore); err != nil {
		t.Fatal(err)
	}
	if err := gw.registerExtendedPlugins(k, inDeps); err != nil {
		t.Fatal(err)
	}
	if err := gw.registerObservabilityPlugins(k, pricingSvc, metaCache, inPlugin, circuits, telemetry); err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(ctx); err != nil {
		t.Fatal(err)
	}

	router := k.Router()

	// 1. SiteQuota refresh via admincore -> sitequota CustomBalanceProvider -> HTTP mock
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/sites/"+siteID+"/quota/refresh", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "42.5") {
		t.Fatalf("sitequota refresh failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Detection manual probe -> inbound ForwardTarget -> HTTP mock -> telemetry
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection/probe/"+mapID, nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"success"`) {
		t.Fatalf("detection probe failed: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Chat send & stream -> inbound ForwardTarget/OpenTargetStream -> HTTP mock -> telemetry
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/chat/send", strings.NewReader(`{"modelId":"`+modelID+`","message":"ping"}`)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"content":"pong"`) {
		t.Fatalf("chat send failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/chat/send-stream", strings.NewReader(`{"modelId":"`+modelID+`","message":"ping","enableStreaming":true}`)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "live-e2e") || !strings.Contains(rec.Body.String(), "event: done") {
		t.Fatalf("chat stream failed: %d %s", rec.Code, rec.Body.String())
	}

	// Flush telemetry writer so usage logs appear in usagelogs / analytics / model-health.
	telemetry.Close()

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/usage-logs/list", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"totalCount":3`) {
		t.Fatalf("expected 3 flushed usage logs (probe+chat+chat-stream), got %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/analytics/dashboard", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"totalRequests":3`) {
		t.Fatalf("expected analytics totalRequests=3, got %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/model-health", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"success":true`) {
		t.Fatalf("model-health failed: %d %s", rec.Code, rec.Body.String())
	}
}
