//go:build minimal_gateway

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestMinimalGatewayStackEndToEnd(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "minimal.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"min-1","choices":[{"message":{"role":"assistant","content":"ok-min"}}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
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
	siteID := "11111111-1111-1111-1111-111111111120"
	modelID := "22222222-2222-2222-2222-222222222220"
	_ = storage.Insert(ctx, backend.Writer(), &domain.Site{
		Id: siteID, Name: "MinSite", BaseUrl: up.URL, EndpointPathMode: "standard-root",
		ApiKey: "sk-min", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true, ClientEmulation: "default", CreatedAt: now,
	})
	_ = storage.Insert(ctx, backend.Writer(), &domain.ModelLibraryItem{Id: modelID, ModelName: "test", DisplayName: "test", ModelType: "chat", IsEnabled: true, CreatedAt: now})
	_ = storage.Insert(ctx, backend.Writer(), &domain.SiteModelMapping{Id: "33333333-3333-3333-3333-333333333320", SiteId: siteID, ModelLibraryItemId: modelID, RemoteModelName: "test", IsEnabled: true})
	_ = storage.Insert(ctx, backend.Writer(), &domain.ProxyRouteRule{
		Id: "44444444-4444-4444-4444-444444444420", ExternalModelName: "test", UpstreamModelName: "test",
		TargetKind: "Site", SiteId: siteID, SiteModelName: "test", Priority: 1, IsEnabled: true, AvailabilityMode: "always", TimeRangesJson: "[]",
	})
	rawKey := "sk-minimal-test"
	sum := sha256.Sum256([]byte(rawKey))
	_ = storage.Insert(ctx, backend.Writer(), &domain.ProxyAccessKey{
		Id: "55555555-5555-5555-5555-555555555520", KeyName: "MinKey", AccessKeyHash: strings.ToUpper(hex.EncodeToString(sum[:])),
		MaskedValue: "sk-min...test", IsEnabled: true, AllowedRouteNames: "[]",
	})

	k := kernel.New(kernel.Options{Logger: logger, Guard: func(next http.Handler) http.Handler { return next }})
	defer k.Shutdown(ctx)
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

	if _, err := setupFullOrMinimalStack(ctx, k, dbPath, tmp, backend, metaCache, pricingSvc, vendorSvc, crypto.NewLocalAuthSettings(filepath.Join(tmp, ".aitool-auth.json")), crypto.NewLoginRateLimitService(), circuits, limiter, forwarder, telemetry, "", "", "", logger); err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(ctx); err != nil {
		t.Fatal(err)
	}

	router := k.Router()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+rawKey)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "ok-min") {
		t.Fatalf("minimal proxy failed: %d %s", rec.Code, rec.Body.String())
	}

	// DevTools must NOT be registered in minimal_gateway build (404)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/developer/invocations/list", nil))
	if rec.Code != 404 {
		t.Fatalf("devtools should be absent in minimal_gateway, got %d", rec.Code)
	}
}
