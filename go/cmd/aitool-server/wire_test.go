package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metadata"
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
}
