//go:build !minimal_gateway

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/internal/web"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	"github.com/kaixin1995/AITool/go/plugins/auth"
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
	gw.initFullExtras(ctx, telemetry)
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
	gw.initFullExtras(ctx, telemetry)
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

func TestGatewayWiringPhase9FullStackAndHooks(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "aitool.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/chat/completions" {
			_, _ = fmt.Fprint(w, `{"id":"chatcmpl-p9","choices":[{"message":{"role":"assistant","content":"{\"version\":\"2.5.0\"}"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
			return
		}
		http.NotFound(w, r)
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
	if _, err := backend.Writer().ExecContext(ctx,
		`UPDATE SystemRuntimeSettings SET DeveloperFeaturesEnabled=1, DeveloperTraceEnabled=1, DeveloperFailureDumpEnabled=1, DeveloperProtocolDiagnosticsEnabled=1, DeveloperSqlMigrationsEnabled=1 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}

	now := domain.NewDbTime(time.Now().Local())
	siteID := "11111111-1111-1111-1111-111111111119"
	modelID := "22222222-2222-2222-2222-222222222229"
	mapID := "33333333-3333-3333-3333-333333333339"
	keyID := "55555555-5555-5555-5555-555555555559"
	rawAccessKey := "sk-p9-live-key"
	sum := sha256.Sum256([]byte(rawAccessKey))
	hash := strings.ToUpper(hex.EncodeToString(sum[:]))

	if err := storage.Insert(ctx, backend.Writer(), &domain.Site{
		Id: siteID, Name: "P9Site", BaseUrl: up.URL, EndpointPathMode: "standard-root",
		ApiKey: "sk-up-p9", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true,
		ClientEmulation: "default", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.ModelLibraryItem{
		Id: modelID, ModelName: "test", DisplayName: "test", ModelType: "chat", IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.SiteModelMapping{
		Id: mapID, SiteId: siteID, ModelLibraryItemId: modelID, RemoteModelName: "test", IsEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.ProxyRouteRule{
		Id: "66666666-6666-6666-6666-666666666669", ExternalModelName: "test", UpstreamModelName: "test",
		TargetKind: "Site", SiteId: siteID, SiteModelName: "test", Priority: 1, IsEnabled: true, AvailabilityMode: "always", TimeRangesJson: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.ProxyAccessKey{
		Id: keyID, KeyName: "P9Key", AccessKeyHash: hash, MaskedValue: "sk-p9...key", IsEnabled: true, AllowedRouteNames: "[]",
	}); err != nil {
		t.Fatal(err)
	}

	// Prepare declarative plugin.toml and sql migration script in temp workspace
	pluginsDir := filepath.Join(tmp, "plugins")
	_ = os.MkdirAll(filepath.Join(pluginsDir, "demo-pack"), 0o755)
	_ = os.WriteFile(filepath.Join(pluginsDir, "demo-pack", "plugin.toml"), []byte("id = \"ext.p9.demo\"\nname = \"Demo P9 Pack\"\nversion = \"1.0.0\"\n[[tools]]\nname = \"demo_lookup\"\ndescription = \"Demo tool\"\nurl = \"http://127.0.0.1:9/ok\"\nmethod = \"GET\"\n"), 0o644)

	sqlDir := filepath.Join(tmp, "sql-migrations")
	_ = os.MkdirAll(sqlDir, 0o755)
	_ = os.WriteFile(filepath.Join(sqlDir, "001_demo.sql"), []byte("SELECT 1;\n"), 0o644)

	localAuth := crypto.NewLocalAuthSettings(filepath.Join(tmp, ".aitool-auth.json"))
	_, _ = localAuth.TrySetInitialPassword("StrongP9Pass!")

	k := kernel.New(kernel.Options{Logger: logger, Guard: func(next http.Handler) http.Handler { return next }})
	defer k.Shutdown(ctx)
	if err := k.AttachStateStore(ctx, kernel.NewSQLitePluginStateStore(backend.Writer(), backend.Reader())); err != nil {
		t.Fatal(err)
	}

	metaCache := metadata.NewCache(backend.Reader(), logger)
	circuits := coreproxy.NewCircuitStore(0, 0)
	limiter := coreproxy.NewConcurrencyLimiter()
	forwarder := coreproxy.NewForwarder()
	telemetry := coreproxy.NewUsageLogWriter(backend.Writer(), logger)
	defer telemetry.Close()

	gw, err := newGatewayWiring(ctx, dbPath, filepath.Join(tmp, "profiles.json"), tmp, backend, metaCache, circuits, forwarder, logger)
	if err != nil {
		t.Fatal(err)
	}
	gw.initFullExtras(ctx, telemetry)
	codexP := codex.NewPlugin(gw.wireCodexDeps(codex.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	googleP := google.NewPlugin(gw.wireGoogleDeps(google.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	kimiP := kimi.NewPlugin(gw.wireKimiDeps(kimi.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	xaiP := xai.NewPlugin(gw.wireXaiDeps(xai.PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Logger: logger}))
	gw.buildInspection(codexP, googleP, kimiP, xaiP)

	inDeps := gw.wireInboundDeps(inbound.Deps{Cache: metaCache, Circuits: circuits, Concurrency: limiter, Forwarder: forwarder, Telemetry: telemetry}, codexP, googleP, kimiP, xaiP)
	inDeps.PipelineHooks = func() []pluginsdk.ProxyLifecycleHook {
		if s := k.Pipeline(); s != nil {
			return s.Hooks
		}
		return nil
	}
	inPlugin := inbound.New(inDeps)
	pricingSvc := pricing.NewDefault(tmp, logger)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	adminCore := admincore.New(gw.wireAdminDeps(admincore.Deps{Reader: backend.Reader(), Writer: backend.Writer(), Cache: metaCache, Pricing: pricingSvc}))

	for _, p := range []pluginsdk.Plugin{sqlite.NewStoragePlugin(backend), codexP, googleP, kimiP, xaiP, inPlugin, adminCore} {
		if err := k.Register(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := gw.registerExtendedPlugins(k, inDeps); err != nil {
		t.Fatal(err)
	}
	if err := gw.registerObservabilityPlugins(k, pricingSvc, metaCache, inPlugin, circuits, telemetry); err != nil {
		t.Fatal(err)
	}
	if err := gw.registerPhase9Plugins(k, inPlugin, limiter, localAuth, crypto.NewLoginRateLimitService(), pricingSvc, filepath.Join(tmp, "logs"), pluginsDir, sqlDir); err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.declarativeEngine.Reload(ctx); err != nil {
		t.Fatal(err)
	}

	router := k.Router()

	// 1. Live /v1/chat/completions triggers PipelineHooks (enhancements budget metric + devtools trace + dumps)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+rawAccessKey)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/v1/chat/completions expected 200, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Trace endpoints captured the live call & attempt
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/developer/invocations/list", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"requestModel":"test"`) {
		t.Fatalf("trace list failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/developer/invocations/init", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"models"`) || !strings.Contains(rec.Body.String(), `"totalCount":1`) {
		t.Fatalf("trace init failed: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Gateway enhancements POST + status + MCP lists both builtin & plugin.toml dynamic tool!
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/gateway-enhancements", strings.NewReader(`{"keepAliveSeconds":15,"metricsRetentionDays":30,"searchEndpoint":"http://127.0.0.1:9/search","toolAllowedKeyIds":["`+keyID+`"],"budgets":[],"mcpServers":[]}`)))
	if rec.Code != 200 {
		t.Fatalf("enhancements post failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/gateway-enhancements/status", nil))
	if rec.Code != 200 {
		t.Fatalf("enhancements status failed: %d %s", rec.Code, rec.Body.String())
	}
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp/aitool", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpReq.Header.Set("Authorization", "Bearer "+rawAccessKey)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, mcpReq)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), pluginsdk.ToolWebSearch) || !strings.Contains(rec.Body.String(), "demo_lookup") {
		t.Fatalf("mcp tools/list failed: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Devtools diagnostics, dumps, headers, sql-migrations, plugins reload
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/developer/invocations/protocol-diagnostics", strings.NewReader(`{"direction":"request","sourceProtocol":"OpenAI","targetProtocol":"Anthropic","payload":"{\"model\":\"test\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}"}`)))
	if rec.Code != 200 {
		t.Fatalf("protocol-diagnostics failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/developer/invocations/diagnostic-config", nil))
	if rec.Code != 200 {
		t.Fatalf("diagnostic-config failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/developer/header-profiles/preview", strings.NewReader(`{"headersJson":"{\"X-M\":\"${model}\"}","modelName":"test"}`)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"X-M":"test"`) {
		t.Fatalf("header-profiles preview failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/sql-migrations/001_demo.sql/execute", strings.NewReader(`{"password":"StrongP9Pass!","dryRun":true}`)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"dryRun":true`) {
		t.Fatalf("sql-migrations execute failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/plugins/reload", nil))
	if rec.Code != 200 {
		t.Fatalf("plugins reload failed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestStartupSigningKeyAutoGenerated(t *testing.T) {
	tmpDir := t.TempDir()
	dbFile := filepath.Join(tmpDir, "data", "aitool.db")
	authPath := resolveAuthPath(dbFile, filepath.Join(tmpDir, ".aitool-auth.json"))
	if filepath.Dir(authPath) != filepath.Dir(dbFile) {
		t.Fatalf("expected auth file alongside db dir, got %s", authPath)
	}
	la := crypto.NewLocalAuthSettings(authPath)
	key, err := la.ResolveSigningKey("")
	if err != nil {
		t.Fatal(err)
	}
	if len(key) < 32 {
		t.Fatalf("expected auto-generated signing key >= 32 chars, got len=%d", len(key))
	}
	raw, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		SigningKey     string `json:"SigningKey"`
		PasswordHash   string `json:"PasswordHash"`
		BootstrapToken string `json:"BootstrapToken"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.SigningKey == "" || parsed.PasswordHash != "" || parsed.BootstrapToken != "" {
		t.Fatalf("unexpected .aitool-auth.json state: %+v", parsed)
	}
	if got := resolveAuthPath("aitool.db", "/tmp/.aitool-auth.json"); got != "/tmp/.aitool-auth.json" {
		t.Fatalf("expected fallback auth path when db in current dir, got %s", got)
	}
}

func TestRealHTTPServerEndToEndChatDetectionAndAuth(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "aitool.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var capturedResponsesProbe string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/responses":
			capturedResponsesProbe = string(body)
			if strings.Contains(capturedResponsesProbe, `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\"}}\n\n")
				_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"7\"}\n\n")
				_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_ok","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"42"}]}],"usage":{"input_tokens":5,"output_tokens":1}}`)
		case "/v1/chat/completions":
			if strings.Contains(string(body), `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chat-ok\"}}]}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"c1","choices":[{"message":{"role":"assistant","content":"[{\"id\":\"new-test-model\",\"displayName\":\"New Test\",\"input\":1.5,\"output\":6}]"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	backend, err := sqlite.Open(dbPath, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	if err := backend.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}

	respSiteID := "aaaaaaaa-1111-1111-1111-111111111111"
	openaiSiteID := "bbbbbbbb-1111-1111-1111-111111111111"
	modelID := "cccccccc-1111-1111-1111-111111111111"
	respMapID := "dddddddd-1111-1111-1111-111111111111"
	openaiMapID := "eeeeeeee-1111-1111-1111-111111111111"

	now := domain.NowDbTime()
	for _, s := range []domain.Site{
		{Id: respSiteID, Name: "RespUp", BaseUrl: upstream.URL, EndpointPathMode: "standard-root", ApiKey: "sk-resp", ProtocolType: "Responses", SupportsResponses: true, IsEnabled: true, ClientEmulation: "default", CreatedAt: now},
		{Id: openaiSiteID, Name: "OpenAIUp", BaseUrl: upstream.URL, EndpointPathMode: "standard-root", ApiKey: "sk-oai", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true, ClientEmulation: "default", CreatedAt: now},
	} {
		if err := storage.Insert(ctx, backend.Writer(), &s); err != nil {
			t.Fatal(err)
		}
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.ModelLibraryItem{
		Id: modelID, ModelName: "gpt-6.1-terra", DisplayName: "gpt-6.1-terra", ModelType: "chat", IsEnabled: true, ClientEmulation: "default", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []domain.SiteModelMapping{
		{Id: respMapID, SiteId: respSiteID, ModelLibraryItemId: modelID, RemoteModelName: "gpt-6.1-terra", IsEnabled: true, ClientEmulation: "default"},
		{Id: openaiMapID, SiteId: openaiSiteID, ModelLibraryItemId: modelID, RemoteModelName: "gpt-6.1-sol", IsEnabled: true, ClientEmulation: "default"},
	} {
		if err := storage.Insert(ctx, backend.Writer(), &m); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = backend.Writer().ExecContext(ctx, `UPDATE SystemRuntimeSettings SET DefaultAiTargetMappingId=? WHERE Id=1`, openaiMapID)

	localAuth := crypto.NewLocalAuthSettings(filepath.Join(tmp, ".aitool-auth.json"))
	signingKey, err := localAuth.ResolveSigningKey("")
	if err != nil {
		t.Fatal(err)
	}
	jwtSvc, err := crypto.NewJWTService(crypto.JWTOptions{Issuer: "AITool", Audience: "AIToolAdmin", SigningKey: signingKey, AccessTokenMinutes: 60, RefreshTokenDays: 7}, backend.Writer())
	if err != nil {
		t.Fatal(err)
	}
	authP := &auth.Plugin{Auth: localAuth, Limiter: crypto.NewLoginRateLimitService(), JWT: jwtSvc, Reader: backend.Reader()}

	k := kernel.New(kernel.Options{Logger: logger, Guard: auth.JWTGuard(jwtSvc, kernel.ApiAuthWhitelist())})
	defer k.Shutdown(ctx)
	if err := k.AttachStateStore(ctx, kernel.NewSQLitePluginStateStore(backend.Writer(), backend.Reader())); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(authP); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		t.Fatal(err)
	}

	metaCache := metadata.NewCache(backend.Reader(), logger)
	pricingSvc := pricing.NewDefault(tmp, logger)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	vendorSvc := vendorcatalog.NewDefault(tmp)
	vendorSvc.SetEmbeddedTemplate(vendorcatalog.DefaultTemplate)
	circuits := coreproxy.NewCircuitStore(0, 0)
	limiter := coreproxy.NewConcurrencyLimiter()
	forwarder := coreproxy.NewForwarder()
	telemetry := coreproxy.NewUsageLogWriter(backend.Writer(), logger)
	defer telemetry.Close()

	afterActivate, err := setupFullOrMinimalStack(
		ctx, k, dbPath, t.TempDir(), backend, metaCache, pricingSvc, vendorSvc,
		localAuth, authP.Limiter, circuits, limiter, forwarder, telemetry,
		filepath.Join(tmp, "logs"), tmp, tmp, logger,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(ctx); err != nil {
		t.Fatal(err)
	}
	if afterActivate != nil {
		afterActivate(ctx)
	}

	srv := httptest.NewServer((&web.Server{Kernel: k, WWWRoot: t.TempDir()}).Handler())
	defer srv.Close()
	client := srv.Client()

	// 1. Setup admin password (no BootstrapToken required) & obtain JWT
	resp, err := client.Post(srv.URL+"/api/auth/setup", "application/json", strings.NewReader(`{"password":"StrongPass123!","confirmPassword":"StrongPass123!"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("setup failed: %v status=%v", err, resp)
	}
	var setupPayload struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&setupPayload)
	resp.Body.Close()
	if setupPayload.Data.AccessToken == "" {
		t.Fatalf("empty access token from setup")
	}

	doAuthed := func(method, path, body string) (*http.Response, string) {
		var rBody io.Reader
		if body != "" {
			rBody = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rBody)
		req.Header.Set("Authorization", "Bearer "+setupPayload.Data.AccessToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s error: %v", method, path, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, string(b)
	}

	// 2. Chat send-stream over real HTTP/1.1 + web middleware:
	// (a) empty body -> 400 JSON before SSE headers
	rEmpty, bEmpty := doAuthed(http.MethodPost, "/api/admin/chat/send-stream", "")
	if rEmpty.StatusCode != 400 || !strings.Contains(bEmpty, "请求体不能为空") {
		t.Fatalf("empty send-stream want 400 JSON, got %d %s", rEmpty.StatusCode, bEmpty)
	}
	// (b) valid Responses stream request -> 200 text/event-stream + real token "7" + done
	rRespSSE, bRespSSE := doAuthed(http.MethodPost, "/api/admin/chat/send-stream",
		fmt.Sprintf(`{"modelId":%q,"mappingId":%q,"message":"1+6=","enableStreaming":true}`, modelID, respMapID))
	if rRespSSE.StatusCode != 200 || !strings.Contains(rRespSSE.Header.Get("Content-Type"), "text/event-stream") ||
		!strings.Contains(bRespSSE, `"content":"7"`) || !strings.Contains(bRespSSE, "event: done") {
		t.Fatalf("responses chat send-stream failed: %d ct=%s body=%s", rRespSSE.StatusCode, rRespSSE.Header.Get("Content-Type"), bRespSSE)
	}
	// (c) valid OpenAI stream request -> 200 text/event-stream + real token "chat-ok"
	rOaiSSE, bOaiSSE := doAuthed(http.MethodPost, "/api/admin/chat/send-stream",
		fmt.Sprintf(`{"modelId":%q,"mappingId":%q,"message":"1+6=","enableStreaming":true}`, modelID, openaiMapID))
	if rOaiSSE.StatusCode != 200 || !strings.Contains(bOaiSSE, `"content":"chat-ok"`) {
		t.Fatalf("openai chat send-stream failed: %d body=%s", rOaiSSE.StatusCode, bOaiSSE)
	}

	// 3. Detection probe on Responses site sends real input_text + store:false (not empty input:[])
	rProbe, bProbe := doAuthed(http.MethodPost, "/api/admin/detection/probe/"+respMapID, "")
	if rProbe.StatusCode != 200 || !strings.Contains(bProbe, `"status":"success"`) {
		t.Fatalf("responses detection probe failed: %d body=%s sent=%s", rProbe.StatusCode, bProbe, capturedResponsesProbe)
	}
	if !strings.Contains(capturedResponsesProbe, `"input_text"`) || !strings.Contains(capturedResponsesProbe, `"store":false`) || strings.Contains(capturedResponsesProbe, `"input":[]`) {
		t.Fatalf("responses detection probe sent invalid upstream body: %s", capturedResponsesProbe)
	}

	// 4. AI pricing query works end-to-end against live OpenAI mock site (no Phase 9 501!)
	rPrice, bPrice := doAuthed(http.MethodPost, "/api/admin/models/pricing/ai-query", `{"queries":[{"id":"new-test-model"}]}`)
	if rPrice.StatusCode != 200 || !strings.Contains(bPrice, `"new-test-model"`) || !strings.Contains(bPrice, `"input":1.5`) {
		t.Fatalf("pricing ai-query failed: %d %s", rPrice.StatusCode, bPrice)
	}

	// 5. Empty-body POST clear-usage-logs?clearAll=true and logout both return clean 200 OK
	rClear, bClear := doAuthed(http.MethodPost, "/api/admin/system/clear-usage-logs?clearAll=true", "")
	if rClear.StatusCode != 200 || !strings.Contains(bClear, `"success":true`) {
		t.Fatalf("clear-usage-logs empty body failed: %d %s", rClear.StatusCode, bClear)
	}
	rLogout, bLogout := doAuthed(http.MethodPost, "/api/auth/logout", "")
	if rLogout.StatusCode != 200 || !strings.Contains(bLogout, `"success":true`) {
		t.Fatalf("logout empty body failed: %d %s", rLogout.StatusCode, bLogout)
	}
}

func TestDeveloperInvocationsStreamingTraceParity(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "aitool-trace.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/responses" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_stream_1\"}}\n\n")
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"你好\"}\n\n")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_stream_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":120,\"input_tokens_details\":{\"cached_tokens\":30},\"output_tokens\":15}}}\n\n")
			return
		}
		http.NotFound(w, r)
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
	if _, err := backend.Writer().ExecContext(ctx,
		`UPDATE SystemRuntimeSettings SET DeveloperFeaturesEnabled=1, DeveloperTraceEnabled=1 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}

	now := domain.NowDbTime()
	siteID := "11111111-2222-3333-4444-555555555501"
	modelID := "11111111-2222-3333-4444-555555555502"
	mapID := "11111111-2222-3333-4444-555555555503"
	keyID := "11111111-2222-3333-4444-555555555504"
	rawKey := "sk-trace-parity-key"
	sum := sha256.Sum256([]byte(rawKey))
	keyHash := strings.ToUpper(hex.EncodeToString(sum[:]))

	for _, rec := range []any{
		&domain.Site{Id: siteID, Name: "StarSite", BaseUrl: up.URL, EndpointPathMode: "standard-root", ApiKey: "sk-up", ProtocolType: "Responses", SupportsResponses: true, IsEnabled: true, ClientEmulation: "default", CreatedAt: now},
		&domain.ModelLibraryItem{Id: modelID, ModelName: "gpt-6.1-sol", DisplayName: "gpt-6.1-sol", ModelType: "chat", IsEnabled: true, ClientEmulation: "default", CreatedAt: now},
		&domain.SiteModelMapping{Id: mapID, SiteId: siteID, ModelLibraryItemId: modelID, RemoteModelName: "gpt-6.1-sol", IsEnabled: true, ClientEmulation: "default"},
		&domain.ProxyRouteRule{Id: "11111111-2222-3333-4444-555555555505", ExternalModelName: "1M", UpstreamModelName: "gpt-6.1-sol", TargetKind: "Site", SiteId: siteID, SiteModelName: "gpt-6.1-sol", Priority: 1, IsEnabled: true, AvailabilityMode: "always", TimeRangesJson: "[]"},
		&domain.ProxyAccessKey{Id: keyID, KeyName: "TraceKey", AccessKeyHash: keyHash, MaskedValue: "sk-tr...ey", IsEnabled: true, AllowedRouteNames: "[]"},
	} {
		if err := storage.Insert(ctx, backend.Writer(), rec); err != nil {
			t.Fatal(err)
		}
	}

	localAuth := crypto.NewLocalAuthSettings(filepath.Join(tmp, ".aitool-auth.json"))
	signingKey, err := localAuth.ResolveSigningKey("")
	if err != nil {
		t.Fatal(err)
	}
	jwtSvc, err := crypto.NewJWTService(crypto.JWTOptions{Issuer: "AITool", Audience: "AIToolAdmin", SigningKey: signingKey, AccessTokenMinutes: 60, RefreshTokenDays: 7}, backend.Writer())
	if err != nil {
		t.Fatal(err)
	}
	authP := &auth.Plugin{Auth: localAuth, Limiter: crypto.NewLoginRateLimitService(), JWT: jwtSvc, Reader: backend.Reader()}

	k := kernel.New(kernel.Options{Logger: logger, Guard: func(next http.Handler) http.Handler { return next }})
	defer k.Shutdown(ctx)
	if err := k.AttachStateStore(ctx, kernel.NewSQLitePluginStateStore(backend.Writer(), backend.Reader())); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(authP); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		t.Fatal(err)
	}

	metaCache := metadata.NewCache(backend.Reader(), logger)
	pricingSvc := pricing.NewDefault(tmp, logger)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	vendorSvc := vendorcatalog.NewDefault(tmp)
	vendorSvc.SetEmbeddedTemplate(vendorcatalog.DefaultTemplate)
	circuits := coreproxy.NewCircuitStore(0, 0)
	limiter := coreproxy.NewConcurrencyLimiter()
	forwarder := coreproxy.NewForwarder()
	telemetry := coreproxy.NewUsageLogWriter(backend.Writer(), logger)
	defer telemetry.Close()

	afterActivate, err := setupFullOrMinimalStack(
		ctx, k, dbPath, t.TempDir(), backend, metaCache, pricingSvc, vendorSvc,
		localAuth, authP.Limiter, circuits, limiter, forwarder, telemetry,
		filepath.Join(tmp, "logs"), tmp, tmp, logger,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(ctx); err != nil {
		t.Fatal(err)
	}
	if afterActivate != nil {
		afterActivate(ctx)
	}

	srv := httptest.NewServer((&web.Server{Kernel: k, WWWRoot: t.TempDir()}).Handler())
	defer srv.Close()
	client := srv.Client()

	postProxy := func(path, body string) string {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+rawKey)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST %s error: %v", path, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("POST %s status=%d body=%s", path, res.StatusCode, string(b))
		}
		return string(b)
	}

	// 1. Streaming passthrough POST /v1/responses (include custom client headers to verify unredacted trace display)
	req1, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(`{"model":"1M","input":"你好","stream":true}`))
	req1.Header.Set("Authorization", "Bearer "+rawKey)
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("Originator", "codex_cli_rs")
	req1.Header.Set("Session-Id", "sess-parity-99")
	res1, err1 := client.Do(req1)
	if err1 != nil || res1.StatusCode != 200 {
		t.Fatalf("POST /v1/responses failed: %v %v", err1, res1)
	}
	b1, _ := io.ReadAll(res1.Body)
	res1.Body.Close()
	if !strings.Contains(string(b1), "response.completed") {
		t.Fatalf("passthrough /v1/responses missing completed event: %s", string(b1))
	}

	// 2. Bridged streaming POST /v1/chat/completions -> Responses upstream
	if got := postProxy("/v1/chat/completions", `{"model":"1M","messages":[{"role":"user","content":"你好"}],"stream":true}`); !strings.Contains(got, "chat.completion.chunk") {
		t.Fatalf("bridged /v1/chat/completions missing chunk event: %s", got)
	}

	// Query invocations list
	resList, err := client.Get(srv.URL + "/api/admin/developer/invocations/list")
	if err != nil || resList.StatusCode != 200 {
		t.Fatalf("invocations list failed: %v %v", err, resList)
	}
	var listPayload struct {
		Data struct {
			Entries []struct {
				TraceID     string `json:"traceId"`
				RequestPath string `json:"requestPath"`
			} `json:"entries"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resList.Body).Decode(&listPayload); err != nil {
		t.Fatal(err)
	}
	resList.Body.Close()
	if len(listPayload.Data.Entries) != 2 {
		t.Fatalf("expected 2 trace items, got %d", len(listPayload.Data.Entries))
	}

	seenPath := map[string]bool{}
	for _, it := range listPayload.Data.Entries {
		seenPath[it.RequestPath] = true
		resDet, err := client.Get(srv.URL + "/api/admin/developer/invocations/" + it.TraceID)
		if err != nil || resDet.StatusCode != 200 {
			t.Fatalf("get trace detail %s failed: %v %v", it.TraceID, err, resDet)
		}
		var det struct {
			Data struct {
				RequestPath    string            `json:"requestPath"`
				ClientIP       string            `json:"clientIp"`
				RequestHeaders map[string]string `json:"requestHeaders"`
				ResponseBody   string            `json:"responseBody"`
				InputTokens    int64             `json:"inputTokens"`
				CachedTokens   int64             `json:"cachedTokens"`
				OutputTokens   int64             `json:"outputTokens"`
				Attempts       []struct {
					Status         string `json:"status"`
					ForwardingMode string `json:"forwardingMode"`
					ResponseBody   string `json:"responseBody"`
					InputTokens    int64  `json:"inputTokens"`
					CachedTokens   int64  `json:"cachedTokens"`
					OutputTokens   int64  `json:"outputTokens"`
				} `json:"attempts"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resDet.Body).Decode(&det); err != nil {
			t.Fatal(err)
		}
		resDet.Body.Close()
		if strings.Contains(det.Data.ClientIP, ":") {
			t.Fatalf("clientIp should strip port, got %q", det.Data.ClientIP)
		}
		if det.Data.InputTokens != 90 || det.Data.CachedTokens != 30 || det.Data.OutputTokens != 15 {
			t.Fatalf("path %s detail tokens = %d/%d/%d, want 90/30/15", it.RequestPath, det.Data.InputTokens, det.Data.CachedTokens, det.Data.OutputTokens)
		}
		if len(det.Data.Attempts) != 1 {
			t.Fatalf("path %s expected 1 attempt, got %d", it.RequestPath, len(det.Data.Attempts))
		}
		att := det.Data.Attempts[0]
		if att.Status != "success" || att.InputTokens != 90 || att.CachedTokens != 30 || att.OutputTokens != 15 {
			t.Fatalf("path %s attempt mismatch: %+v", it.RequestPath, att)
		}
		if det.Data.ResponseBody == "" || att.ResponseBody == "" {
			t.Fatalf("path %s response bodies must not be empty: detail=%q attempt=%q", it.RequestPath, det.Data.ResponseBody, att.ResponseBody)
		}
		if it.RequestPath == "/v1/responses" {
			if att.ForwardingMode != "direct" || !strings.Contains(det.Data.ResponseBody, "response.completed") {
				t.Fatalf("passthrough trace mismatch: mode=%q detail=%q", att.ForwardingMode, det.Data.ResponseBody)
			}
			if det.Data.RequestHeaders["Originator"] != "codex_cli_rs" || det.Data.RequestHeaders["Session-Id"] != "sess-parity-99" || det.Data.RequestHeaders["Authorization"] != "Bearer "+rawKey {
				t.Fatalf("expected unredacted request headers for diagnostics, got %+v", det.Data.RequestHeaders)
			}
		} else if it.RequestPath == "/v1/chat/completions" {
			if att.ForwardingMode != "bridge" || !strings.Contains(det.Data.ResponseBody, "chat.completion.chunk") || !strings.Contains(att.ResponseBody, "response.completed") {
				t.Fatalf("bridged trace mismatch: mode=%q client=%q upstream=%q", att.ForwardingMode, det.Data.ResponseBody, att.ResponseBody)
			}
		}
	}
	if !seenPath["/v1/responses"] || !seenPath["/v1/chat/completions"] {
		t.Fatalf("expected both /v1/responses and /v1/chat/completions paths, got %+v", seenPath)
	}

	// 3. Disabling DeveloperTraceEnabled prevents recording new traces
	if _, err := backend.Writer().ExecContext(ctx, `UPDATE SystemRuntimeSettings SET DeveloperTraceEnabled=0 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	metaCache.Invalidate()
	_ = postProxy("/v1/responses", `{"model":"1M","input":"ignored","stream":true}`)
	if _, err := backend.Writer().ExecContext(ctx, `UPDATE SystemRuntimeSettings SET DeveloperTraceEnabled=1 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	metaCache.Invalidate()
	resList2, err := client.Get(srv.URL + "/api/admin/developer/invocations/list")
	if err != nil || resList2.StatusCode != 200 {
		t.Fatalf("invocations list after disable failed: %v", err)
	}
	var listPayload2 struct {
		Data struct {
			Entries []struct{ TraceID string `json:"traceId"` } `json:"entries"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resList2.Body).Decode(&listPayload2)
	resList2.Body.Close()
	if len(listPayload2.Data.Entries) != 2 {
		t.Fatalf("expected trace count to stay 2 when DeveloperTraceEnabled=0, got %d", len(listPayload2.Data.Entries))
	}
}

func TestDeveloperInvocationsAllNineTabsEndToEnd(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "aitool-tabs.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/responses" {
			if strings.Contains(string(body), "FORCE_FAIL") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"message":"rate limit hit"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			// Real Responses JSON always has "error": null!
			txt := `{"version":"2.9.9","known":true,"note":"ok","summary":"s","rootCause":"r","suggestedAction":"a","rules":[]}`
			resp := map[string]any{
				"id":     "resp_nonstream_1",
				"object": "response",
				"status": "completed",
				"error":  nil,
				"output": []map[string]any{
					{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": txt}}},
				},
				"usage": map[string]any{"input_tokens": 30, "output_tokens": 12},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		http.NotFound(w, r)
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

	now := domain.NowDbTime()
	siteID := "22222222-1111-1111-1111-111111111101"
	modelID := "22222222-1111-1111-1111-111111111102"
	mapID := "22222222-1111-1111-1111-111111111103"
	keyID := "22222222-1111-1111-1111-111111111104"
	rawKey := "sk-tabs-e2e-key"
	sum := sha256.Sum256([]byte(rawKey))
	keyHash := strings.ToUpper(hex.EncodeToString(sum[:]))

	for _, rec := range []any{
		&domain.Site{Id: siteID, Name: "RespTabSite", BaseUrl: up.URL, EndpointPathMode: "standard-root", ApiKey: "sk-up", ProtocolType: "Responses", SupportsResponses: true, IsEnabled: true, ClientEmulation: "default", CreatedAt: now},
		&domain.ModelLibraryItem{Id: modelID, ModelName: "gpt-6.1-sol", DisplayName: "gpt-6.1-sol", ModelType: "chat", IsEnabled: true, ClientEmulation: "default", CreatedAt: now},
		&domain.SiteModelMapping{Id: mapID, SiteId: siteID, ModelLibraryItemId: modelID, RemoteModelName: "gpt-6.1-sol", IsEnabled: true, ClientEmulation: "default"},
		&domain.ProxyRouteRule{Id: "22222222-1111-1111-1111-111111111105", ExternalModelName: "1M", UpstreamModelName: "gpt-6.1-sol", TargetKind: "Site", SiteId: siteID, SiteModelName: "gpt-6.1-sol", Priority: 1, IsEnabled: true, AvailabilityMode: "always", TimeRangesJson: "[]"},
		&domain.ProxyAccessKey{Id: keyID, KeyName: "TabsKey", AccessKeyHash: keyHash, MaskedValue: "sk-ta...ey", IsEnabled: true, AllowedRouteNames: "[]"},
	} {
		if err := storage.Insert(ctx, backend.Writer(), rec); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := backend.Writer().ExecContext(ctx,
		`UPDATE SystemRuntimeSettings SET DefaultAiTargetMappingId=?, DeveloperFeaturesEnabled=1, DeveloperTraceEnabled=1, DeveloperFailureDumpEnabled=1, DeveloperSimulatorEnabled=1, DeveloperProtocolDiagnosticsEnabled=1, DeveloperSqlMigrationsEnabled=1, DeveloperProxyProfilesEnabled=1 WHERE Id=1`,
		mapID); err != nil {
		t.Fatal(err)
	}

	localAuth := crypto.NewLocalAuthSettings(filepath.Join(tmp, ".aitool-auth.json"))
	signingKey, err := localAuth.ResolveSigningKey("")
	if err != nil {
		t.Fatal(err)
	}
	jwtSvc, err := crypto.NewJWTService(crypto.JWTOptions{Issuer: "AITool", Audience: "AIToolAdmin", SigningKey: signingKey, AccessTokenMinutes: 60, RefreshTokenDays: 7}, backend.Writer())
	if err != nil {
		t.Fatal(err)
	}
	authP := &auth.Plugin{Auth: localAuth, Limiter: crypto.NewLoginRateLimitService(), JWT: jwtSvc, Reader: backend.Reader()}

	k := kernel.New(kernel.Options{Logger: logger, Guard: auth.JWTGuard(jwtSvc, kernel.ApiAuthWhitelist())})
	defer k.Shutdown(ctx)
	if err := k.AttachStateStore(ctx, kernel.NewSQLitePluginStateStore(backend.Writer(), backend.Reader())); err != nil {
		t.Fatal(err)
	}
	_ = k.Register(authP)
	_ = k.Register(sqlite.NewStoragePlugin(backend))

	metaCache := metadata.NewCache(backend.Reader(), logger)
	pricingSvc := pricing.NewDefault(tmp, logger)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	vendorSvc := vendorcatalog.NewDefault(tmp)
	vendorSvc.SetEmbeddedTemplate(vendorcatalog.DefaultTemplate)
	circuits := coreproxy.NewCircuitStore(0, 0)
	limiter := coreproxy.NewConcurrencyLimiter()
	forwarder := coreproxy.NewForwarder()
	telemetry := coreproxy.NewUsageLogWriter(backend.Writer(), logger)
	defer telemetry.Close()

	afterActivate, err := setupFullOrMinimalStack(
		ctx, k, dbPath, t.TempDir(), backend, metaCache, pricingSvc, vendorSvc,
		localAuth, authP.Limiter, circuits, limiter, forwarder, telemetry,
		filepath.Join(tmp, "logs"), tmp, filepath.Join(tmp, "sql-migrations"), logger,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(ctx); err != nil {
		t.Fatal(err)
	}
	if afterActivate != nil {
		afterActivate(ctx)
	}

	srv := httptest.NewServer((&web.Server{Kernel: k, WWWRoot: t.TempDir()}).Handler())
	defer srv.Close()
	client := srv.Client()

	// Authenticate via /api/auth/setup
	setupRes, err := client.Post(srv.URL+"/api/auth/setup", "application/json", strings.NewReader(`{"password":"StrongPass123!","confirmPassword":"StrongPass123!"}`))
	if err != nil || setupRes.StatusCode != 200 {
		t.Fatalf("setup failed: %v %v", err, setupRes)
	}
	var tokResp struct {
		Data struct{ AccessToken string `json:"accessToken"` } `json:"data"`
	}
	_ = json.NewDecoder(setupRes.Body).Decode(&tokResp)
	setupRes.Body.Close()

	doAdmin := func(method, path, body string) (int, string) {
		var rBody io.Reader
		if body != "" {
			rBody = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rBody)
		req.Header.Set("Authorization", "Bearer "+tokResp.Data.AccessToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s error: %v", method, path, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res.StatusCode, string(b)
	}

	// Tab 4 (客户端模拟): non-streaming /v1/completions -> Responses with "error": null MUST succeed!
	cReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/completions", strings.NewReader(`{"model":"1M","prompt":"hello","max_tokens":64,"stream":false}`))
	cReq.Header.Set("Authorization", "Bearer "+rawKey)
	cReq.Header.Set("Content-Type", "application/json")
	cRes, err := client.Do(cReq)
	if err != nil || cRes.StatusCode != 200 {
		t.Fatalf("non-streaming /v1/completions -> Responses failed: %v %v", err, cRes)
	}
	cRes.Body.Close()

	// Trigger one 429 failure so Tab 2 (诊断抓包与样本) has a live dump on disk
	fReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(`{"model":"1M","input":"FORCE_FAIL","stream":false}`))
	fReq.Header.Set("Authorization", "Bearer "+rawKey)
	fReq.Header.Set("Content-Type", "application/json")
	fRes, _ := client.Do(fReq)
	if fRes != nil {
		fRes.Body.Close()
	}

	// Tab 1 (调用调试)
	for _, p := range []string{
		"/api/admin/developer/invocations/init",
		"/api/admin/developer/invocations/list",
		"/api/admin/developer/invocations/concurrency",
		"/api/admin/developer/invocations/circuit-breaker",
	} {
		if code, body := doAdmin(http.MethodGet, p, ""); code != 200 {
			t.Fatalf("Tab1 GET %s = %d %s", p, code, body)
		}
	}

	// Tab 2 (诊断抓包与样本): list + detail with full .NET diagnostic & captureInfo & bodies
	code, dumpsBody := doAdmin(http.MethodGet, "/api/admin/developer/invocations/diagnostic-dumps?limit=10", "")
	if code != 200 {
		t.Fatalf("Tab2 diagnostic-dumps = %d %s", code, dumpsBody)
	}
	var dumpList struct {
		Data []struct {
			FileName string `json:"fileName"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(dumpsBody), &dumpList); err != nil || len(dumpList.Data) == 0 {
		t.Fatalf("Tab2 expected at least 1 failure dump, got %s", dumpsBody)
	}
	code, dumpDetail := doAdmin(http.MethodGet, "/api/admin/developer/invocations/diagnostic-dumps/"+dumpList.Data[0].FileName, "")
	if code != 200 || !strings.Contains(dumpDetail, `"diagnostic"`) || !strings.Contains(dumpDetail, `"captureInfo"`) || !strings.Contains(dumpDetail, `"preparedRequestBody"`) || !strings.Contains(dumpDetail, `"upstreamResponseBody"`) {
		t.Fatalf("Tab2 dump detail schema invalid: %d %s", code, dumpDetail)
	}

	// Tab 3 (协议自愈): ai-diagnose using Responses default AI model (error: null)
	code, diagBody := doAdmin(http.MethodPost, "/api/admin/developer/invocations/ai-diagnose",
		`{"clientProtocol":"OpenAI","upstreamProtocolType":"Responses","statusCode":400,"errorMessage":"bad param","originalRequestBody":"{}"}`)
	if code != 200 || !strings.Contains(diagBody, `"success":true`) || !strings.Contains(diagBody, `"rootCause":"r"`) {
		t.Fatalf("Tab3 ai-diagnose failed: %d %s", code, diagBody)
	}

	// Tab 5 (请求头模板库): GET list (no trailing slash!) + custom create + AI latest version via Responses model
	code, hpBody := doAdmin(http.MethodGet, "/api/admin/developer/header-profiles", "")
	if code != 200 || !strings.HasPrefix(strings.TrimSpace(hpBody), "[") || !strings.Contains(hpBody, "ClaudeCodeDesktop") {
		t.Fatalf("Tab5 GET header-profiles failed: %d %s", code, hpBody)
	}
	code, createdHP := doAdmin(http.MethodPost, "/api/admin/developer/header-profiles",
		`{"key":"CustomTab5","name":"CustomTab5","headersJson":"{\"User-Agent\":\"CustomTab5/1.0.0\"}","isEnabled":true,"sortOrder":99}`)
	if code != 200 {
		t.Fatalf("Tab5 create header-profile failed: %d %s", code, createdHP)
	}
	var hpIDResp struct {
		Data struct{ ID string `json:"id"` } `json:"data"`
	}
	_ = json.Unmarshal([]byte(createdHP), &hpIDResp)
	code, aiVerBody := doAdmin(http.MethodPost, "/api/admin/developer/header-profiles/"+hpIDResp.Data.ID+"/ai-latest-version", "{}")
	if code != 200 || !strings.Contains(aiVerBody, `"latestVersion":"2.9.9"`) || !strings.Contains(aiVerBody, `CustomTab5/2.9.9`) {
		t.Fatalf("Tab5 ai-latest-version via Responses model failed: %d %s", code, aiVerBody)
	}

	// Tab 6 (网络代理池)
	if code, body := doAdmin(http.MethodGet, "/api/admin/developer/proxy-profiles", ""); code != 200 {
		t.Fatalf("Tab6 GET proxy-profiles failed: %d %s", code, body)
	}

	// Tab 7 (SQL 迁移)
	if code, body := doAdmin(http.MethodGet, "/api/admin/sql-migrations", ""); code != 200 || !strings.Contains(body, `"scripts"`) {
		t.Fatalf("Tab7 GET sql-migrations failed: %d %s", code, body)
	}

	// Tab 8 & 9 (搜索与识图 & 共享 MCP)
	for _, p := range []string{
		"/api/admin/gateway-enhancements",
		"/api/admin/gateway-enhancements/status",
		"/api/admin/access-keys",
	} {
		if code, body := doAdmin(http.MethodGet, p, ""); code != 200 {
			t.Fatalf("Tab8/9 GET %s failed: %d %s", p, code, body)
		}
	}
}

func TestOAuthManagementAndCrossProtocolMatrixEndToEnd(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "aitool-oauth-proto.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		switch {
		case r.URL.Path == "/v1/chat/completions":
			if strings.Contains(bodyStr, `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"id\":\"chat_1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"from-oai\"}}]}\n\n")
				_, _ = io.WriteString(w, "data: {\"id\":\"chat_1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4}}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chat_sync","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"from-oai-sync"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":4}}`)
		case r.URL.Path == "/v1/messages":
			if r.Header.Get("anthropic-version") == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"missing anthropic-version"}}`)
				return
			}
			if strings.Contains(bodyStr, `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"m\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
				_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
				_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"from-anth\"}}\n\n")
				_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
				_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
				_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg_sync","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"from-anth-sync"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`)
		case r.URL.Path == "/v1/responses":
			if strings.Contains(bodyStr, `"model":"m-codex-med"`) && !strings.Contains(bodyStr, `"effort":"medium"`) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"missing overridden reasoning effort medium"}}`)
				return
			}
			if strings.Contains(bodyStr, `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n")
				_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"from-resp\"}\n\n")
				_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"from-resp\"}]}],\"usage\":{\"input_tokens\":15,\"output_tokens\":6}}}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_sync","object":"response","status":"completed","error":null,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"from-resp-sync"}]}],"usage":{"input_tokens":15,"output_tokens":6}}`)
		case strings.Contains(r.URL.Path, "streamGenerateContent"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"from-gem\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":20,\"cachedContentTokenCount\":5,\"candidatesTokenCount\":4,\"thoughtsTokenCount\":2}}}\n\n")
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
	if _, err := backend.Writer().ExecContext(ctx,
		`UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1, CodexInspectionEnabled=1, DeveloperFeaturesEnabled=1, DeveloperProxyProfilesEnabled=1 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}

	now := domain.NowDbTime()
	rawKey := "sk-matrix-e2e-key"
	sum := sha256.Sum256([]byte(rawKey))
	keyHash := strings.ToUpper(hex.EncodeToString(sum[:]))

	sites := []struct {
		id, name, proto, base, routeName string
		priority                         int
	}{
		{"22222222-0000-0000-0000-000000000001", "SiteOAI", "OpenAI", up.URL, "to-oai", 1},
		{"22222222-0000-0000-0000-000000000002", "SiteAnth", "Anthropic", up.URL, "to-anth", 1},
		{"22222222-0000-0000-0000-000000000003", "SiteResp", "Responses", up.URL, "to-resp", 1},
		{"22222222-0000-0000-0000-000000000004", "SiteGem", "Gemini", up.URL, "to-gem", 1},
		// Antigravity primary site fails PrepareRequestBodyE on unsupported `stop`, falling back to priority 2 OpenAI site.
		{"22222222-0000-0000-0000-000000000005", "SiteAnti", "Gemini", "https://daily-cloudcode-pa.googleapis.com", "anti-fallback", 1},
	}
	for i, s := range sites {
		siteRec := &domain.Site{
			Id: s.id, Name: s.name, BaseUrl: s.base, EndpointPathMode: "standard-root",
			ApiKey: "sk-up", ProtocolType: s.proto,
			SupportsOpenAi: s.proto == "OpenAI", SupportsAnthropic: s.proto == "Anthropic",
			SupportsResponses: s.proto == "Responses",
			IsEnabled: true, ClientEmulation: "default", CreatedAt: now,
		}
		if err := storage.Insert(ctx, backend.Writer(), siteRec); err != nil {
			t.Fatal(err)
		}
		ruleID := fmt.Sprintf("33333333-0000-0000-0000-00000000000%d", i+1)
		if err := storage.Insert(ctx, backend.Writer(), &domain.ProxyRouteRule{
			Id: ruleID, ExternalModelName: s.routeName, UpstreamModelName: "m",
			TargetKind: "Site", SiteId: s.id, SiteModelName: "m",
			Priority: s.priority, IsEnabled: true, AvailabilityMode: "always", TimeRangesJson: "[]",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.ProxyRouteRule{
		Id: "33333333-0000-0000-0000-000000000009", ExternalModelName: "anti-fallback", UpstreamModelName: "m",
		TargetKind: "Site", SiteId: sites[0].id, SiteModelName: "m",
		Priority: 2, IsEnabled: true, AvailabilityMode: "always", TimeRangesJson: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.ProxyAccessKey{
		Id: "44444444-0000-0000-0000-000000000001", KeyName: "MatrixKey",
		AccessKeyHash: keyHash, MaskedValue: "sk-ma...ey", IsEnabled: true, AllowedRouteNames: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	// Seed a managed Codex OAuth site + ModelLibraryItem(OverrideReasoningEffort="medium") + CodexAccount with UPPERCASE .NET GUIDs!
	codexManagedSiteID := "AAAA1111-0000-0000-0000-000000000099"
	codexManagedSource := "Codex"
	if err := storage.Insert(ctx, backend.Writer(), &domain.Site{
		Id: codexManagedSiteID, Name: "CodexManagedSite", BaseUrl: sites[2].base,
		EndpointPathMode: "standard-root", ApiKey: "sk-codex-token", ProtocolType: "Responses",
		SupportsResponses: true, IsEnabled: true, ClientEmulation: "None",
		ManagedSource: &codexManagedSource, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.ModelLibraryItem{
		Id: "66666666-0000-0000-0000-000000000099", ModelName: "m-codex-med", DisplayName: "m-codex-med",
		ModelType: "chat", OverrideReasoningEffort: "medium", ClientEmulation: "None", IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.ProxyRouteRule{
		Id: "33333333-0000-0000-0000-000000000099", ExternalModelName: "codex-oauth-chat", UpstreamModelName: "m-codex-med",
		TargetKind: "Site", SiteId: codexManagedSiteID, SiteModelName: "m-codex-med",
		Priority: 1, IsEnabled: true, AvailabilityMode: "always", TimeRangesJson: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	codexAcctID := "55555555-ABCD-0000-0000-000000000001"
	email := "c@test.local"
	codexToken := "sk-codex-token"
	if err := storage.Insert(ctx, backend.Writer(), &domain.CodexAccount{
		Id: codexAcctID, DisplayName: "CodexTest", Email: &email, LinkedSiteId: codexManagedSiteID,
		AccessToken: &codexToken, IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	localAuth := crypto.NewLocalAuthSettings(filepath.Join(tmp, ".aitool-auth.json"))
	signingKey, err := localAuth.ResolveSigningKey("")
	if err != nil {
		t.Fatal(err)
	}
	jwtSvc, err := crypto.NewJWTService(crypto.JWTOptions{Issuer: "AITool", Audience: "AIToolAdmin", SigningKey: signingKey, AccessTokenMinutes: 60, RefreshTokenDays: 7}, backend.Writer())
	if err != nil {
		t.Fatal(err)
	}
	authP := &auth.Plugin{Auth: localAuth, Limiter: crypto.NewLoginRateLimitService(), JWT: jwtSvc, Reader: backend.Reader()}

	k := kernel.New(kernel.Options{Logger: logger, Guard: func(next http.Handler) http.Handler { return next }})
	defer k.Shutdown(ctx)
	if err := k.AttachStateStore(ctx, kernel.NewSQLitePluginStateStore(backend.Writer(), backend.Reader())); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(authP); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		t.Fatal(err)
	}

	metaCache := metadata.NewCache(backend.Reader(), logger)
	pricingSvc := pricing.NewDefault(tmp, logger)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	vendorSvc := vendorcatalog.NewDefault(tmp)
	vendorSvc.SetEmbeddedTemplate(vendorcatalog.DefaultTemplate)
	circuits := coreproxy.NewCircuitStore(0, 0)
	limiter := coreproxy.NewConcurrencyLimiter()
	forwarder := coreproxy.NewForwarder()
	telemetry := coreproxy.NewUsageLogWriter(backend.Writer(), logger)
	defer telemetry.Close()

	afterActivate, err := setupFullOrMinimalStack(
		ctx, k, dbPath, t.TempDir(), backend, metaCache, pricingSvc, vendorSvc,
		localAuth, authP.Limiter, circuits, limiter, forwarder, telemetry,
		filepath.Join(tmp, "logs"), tmp, tmp, logger,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(ctx); err != nil {
		t.Fatal(err)
	}
	if afterActivate != nil {
		afterActivate(ctx)
	}

	srv := httptest.NewServer((&web.Server{Kernel: k, WWWRoot: t.TempDir()}).Handler())
	defer srv.Close()
	client := srv.Client()

	doReq := func(method, path, body, authHeader string) (int, string) {
		var rBody io.Reader
		if body != "" {
			rBody = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rBody)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s error: %v", method, path, err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res.StatusCode, string(b)
	}

	// 1. Verify ALL OAuth management surfaces return 200 & expected contracts when enabled.
	for _, ep := range []string{
		"/api/admin/oauth/accounts",
		"/api/admin/google-accounts/accounts",
		"/api/admin/kimi-accounts/accounts",
		"/api/admin/xai-accounts/accounts",
		"/api/admin/device-oauth/vendors",
		"/api/admin/device-oauth/accounts",
		"/api/admin/account-pools",
		"/api/admin/oauth/network-policies/capabilities",
		"/api/admin/oauth/network-policies/proxy-options",
		"/api/admin/oauth/inspection/status",
	} {
		if code, body := doReq(http.MethodGet, ep, "", ""); code != 200 {
			t.Fatalf("OAuth GET %s failed: %d %s", ep, code, body)
		}
	}
	// Network policies batch returns camelCase success:true!
	code, batchBody := doReq(http.MethodPost, "/api/admin/oauth/network-policies/batch",
		`{"accounts":[{"providerKey":"codex","accountId":"`+codexAcctID+`"}],"networkSelection":{"mode":1}}`, "")
	if code != 200 || !strings.Contains(batchBody, `"success":true`) || strings.Contains(batchBody, `"Success"`) {
		t.Fatalf("OAuth network-policies batch contract mismatch: %d %s", code, batchBody)
	}

	// 2. Full-stack Cross-Protocol Matrix (OpenAI / Anthropic / Responses -> OpenAI / Anthropic / Responses / Gemini, sync + stream).
	authHdr := "Bearer " + rawKey
	matrixCases := []struct {
		name, path, body, want string
	}{
		{"OAI->Anth sync", "/v1/chat/completions", `{"model":"to-anth","messages":[{"role":"user","content":"hi"}]}`, "from-anth-sync"},
		{"OAI->Anth stream", "/v1/chat/completions", `{"model":"to-anth","stream":true,"messages":[{"role":"user","content":"hi"}]}`, "from-anth"},
		{"OAI->Resp sync", "/v1/chat/completions", `{"model":"to-resp","messages":[{"role":"user","content":"hi"}]}`, "from-resp-sync"},
		{"OAI->Resp stream", "/v1/chat/completions", `{"model":"to-resp","stream":true,"messages":[{"role":"user","content":"hi"}]}`, "from-resp"},
		{"OAI->Gem sync", "/v1/chat/completions", `{"model":"to-gem","messages":[{"role":"user","content":"hi"}]}`, "from-gem"},
		{"OAI->Gem stream", "/v1/chat/completions", `{"model":"to-gem","stream":true,"messages":[{"role":"user","content":"hi"}]}`, "from-gem"},
		{"Anth->OAI sync", "/v1/messages", `{"model":"to-oai","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, "from-oai-sync"},
		{"Anth->OAI stream", "/v1/messages", `{"model":"to-oai","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, "from-oai"},
		{"Anth->Resp sync", "/v1/messages", `{"model":"to-resp","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, "from-resp-sync"},
		{"Anth->Resp stream", "/v1/messages", `{"model":"to-resp","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, "from-resp"},
		{"Anth->Gem sync", "/v1/messages", `{"model":"to-gem","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, "from-gem"},
		{"Anth->Gem stream", "/v1/messages", `{"model":"to-gem","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, "from-gem"},
		{"Resp->OAI sync", "/v1/responses", `{"model":"to-oai","input":"hi"}`, "from-oai-sync"},
		{"Resp->OAI stream", "/v1/responses", `{"model":"to-oai","stream":true,"input":"hi"}`, "from-oai"},
		{"Resp->Anth sync", "/v1/responses", `{"model":"to-anth","input":"hi"}`, "from-anth-sync"},
		{"Resp->Anth stream", "/v1/responses", `{"model":"to-anth","stream":true,"input":"hi"}`, "from-anth"},
		{"Resp->Gem sync", "/v1/responses", `{"model":"to-gem","input":"hi"}`, "from-gem"},
		{"Resp->Gem stream", "/v1/responses", `{"model":"to-gem","stream":true,"input":"hi"}`, "from-gem"},
		// Protocol conversion error on priority-1 Antigravity target (unsupported stop) cleanly falls back to priority-2 OpenAI target!
		{"Antigravity stop fallback", "/v1/chat/completions", `{"model":"anti-fallback","stop":["END"],"messages":[{"role":"user","content":"hi"}]}`, "from-oai-sync"},
		// Managed Codex OAuth site with uppercase .NET GUIDs: OpenAI Chat -> Codex Responses sync + stream!
		{"Codex OAuth Chat->Resp sync", "/v1/chat/completions", `{"model":"codex-oauth-chat","messages":[{"role":"user","content":"hi"}]}`, "from-resp-sync"},
		{"Codex OAuth Chat->Resp stream", "/v1/chat/completions", `{"model":"codex-oauth-chat","stream":true,"messages":[{"role":"user","content":"hi"}]}`, "from-resp"},
	}
	for _, tc := range matrixCases {
		c, b := doReq(http.MethodPost, tc.path, tc.body, authHdr)
		if c != 200 || !strings.Contains(b, tc.want) {
			t.Fatalf("matrix %s failed: status=%d want=%q body=%s", tc.name, c, tc.want, b)
		}
	}
	telemetry.Close()
	var loggedEffort string
	if err := backend.Reader().QueryRowContext(ctx,
		`SELECT ReasoningEffort FROM ProxyUsageLogs WHERE RequestModel='codex-oauth-chat' AND Status='success' LIMIT 1`,
	).Scan(&loggedEffort); err != nil || loggedEffort != "medium" {
		t.Fatalf("expected overridden ReasoningEffort='medium' in ProxyUsageLogs, got %q (err=%v)", loggedEffort, err)
	}

	// 3. Disabling OAuth feature toggle hides ALL OAuth surfaces (404 JSON).
	if _, err := backend.Writer().ExecContext(ctx, `UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=0 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	for _, ep := range []string{
		"/api/admin/oauth/accounts",
		"/api/admin/google-accounts/accounts",
		"/api/admin/kimi-accounts/accounts",
		"/api/admin/xai-accounts/accounts",
		"/api/admin/device-oauth/accounts",
		"/api/admin/account-pools",
		"/api/admin/oauth/network-policies/capabilities",
	} {
		if code, body := doReq(http.MethodGet, ep, "", ""); code != 404 {
			t.Fatalf("OAuth disabled %s expected 404, got %d %s", ep, code, body)
		}
	}
}

func TestResolveRuntimePathsModes(t *testing.T) {
	root := t.TempDir()
	appDir := filepath.Join(root, "app")
	dataDir := filepath.Join(root, "data")
	cwdDir := filepath.Join(root, "cwd")
	sysTemp := filepath.Join(root, "tmp")
	for _, d := range []string{appDir, dataDir, cwdDir, sysTemp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Docker --data-dir 模式：所有运行时数据文件收敛在 dataDir
	pDocker := resolveRuntimePaths(runtimePathInput{
		DataDir:         dataDir,
		ConfigFlag:      "appsettings.json",
		DBFlag:          "aitool.db",
		WWWRootFlag:     "wwwroot",
		ExplicitDataDir: true,
		CWD:             appDir,
		ExeDir:          appDir,
		TempDir:         sysTemp,
	})
	if pDocker.DataDir != dataDir {
		t.Fatalf("docker DataDir=%q want %q", pDocker.DataDir, dataDir)
	}
	if pDocker.DBPath != filepath.Join(dataDir, "aitool.db") {
		t.Fatalf("docker DBPath=%q", pDocker.DBPath)
	}
	if pDocker.AuthPath != filepath.Join(dataDir, ".aitool-auth.json") {
		t.Fatalf("docker AuthPath=%q", pDocker.AuthPath)
	}
	if pDocker.PricingDir != dataDir || pDocker.VendorDir != dataDir {
		t.Fatalf("docker PricingDir=%q VendorDir=%q want %q", pDocker.PricingDir, pDocker.VendorDir, dataDir)
	}
	if got := resolveLoggingDir(pDocker.DataDir, "logs"); got != filepath.Join(dataDir, "logs") {
		t.Fatalf("docker loggingDir=%q want %q", got, filepath.Join(dataDir, "logs"))
	}

	// 2. Linux systemd --db 模式：未指定 --data-dir，但显式指定 --db 时自动锚定 db 所在目录
	optDir := filepath.Join(root, "opt-aitool")
	optDB := filepath.Join(optDir, "aitool.db")
	pSystemd := resolveRuntimePaths(runtimePathInput{
		ConfigFlag:  "appsettings.json",
		DBFlag:      optDB,
		WWWRootFlag: "wwwroot",
		ExplicitDB:  true,
		CWD:         cwdDir,
		ExeDir:      appDir,
		TempDir:     sysTemp,
	})
	if pSystemd.DataDir != optDir || pSystemd.PricingDir != optDir || pSystemd.VendorDir != optDir {
		t.Fatalf("systemd paths not anchored to db dir: %+v", pSystemd)
	}
	if pSystemd.DBPath != optDB || pSystemd.AuthPath != filepath.Join(optDir, ".aitool-auth.json") {
		t.Fatalf("systemd db/auth mismatch: %+v", pSystemd)
	}

	// 3. Windows 独立 .exe 跨目录/服务启动模式：无显式参数且 CWD 无数据文件，自动锚定 ExeDir
	pExe := resolveRuntimePaths(runtimePathInput{
		ConfigFlag:  "appsettings.json",
		DBFlag:      "aitool.db",
		WWWRootFlag: "wwwroot",
		CWD:         cwdDir,
		ExeDir:      appDir,
		TempDir:     sysTemp,
	})
	if pExe.DataDir != appDir || pExe.DBPath != filepath.Join(appDir, "aitool.db") {
		t.Fatalf("standalone exe should anchor to ExeDir %q, got %+v", appDir, pExe)
	}

	// 4. go run 临时构建目录模式：忽略临时目录，回退到 CWD
	goRunExeDir := filepath.Join(sysTemp, "go-build1234", "b001", "exe")
	pGoRun := resolveRuntimePaths(runtimePathInput{
		ConfigFlag:  "appsettings.json",
		DBFlag:      "aitool.db",
		WWWRootFlag: "wwwroot",
		CWD:         cwdDir,
		ExeDir:      goRunExeDir,
		TempDir:     sysTemp,
	})
	if pGoRun.DataDir != cwdDir || pGoRun.DBPath != filepath.Join(cwdDir, "aitool.db") {
		t.Fatalf("go run should fallback to CWD %q, got %+v", cwdDir, pGoRun)
	}
}
