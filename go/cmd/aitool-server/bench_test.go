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
	"runtime"
	"strings"
	"sync"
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

func setupBenchGateway(tb testing.TB) (http.Handler, string, func()) {
	tb.Helper()
	ctx := context.Background()
	tmp := tb.TempDir()
	dbPath := filepath.Join(tmp, "bench.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/messages":
			_, _ = fmt.Fprint(w, `{"id":"msg-b","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":2}}`)
		case "/v1/responses":
			_, _ = fmt.Fprint(w, `{"id":"resp-b","object":"response","status":"completed","output":[{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}`)
		default:
			_, _ = fmt.Fprint(w, `{"id":"cmpl-b","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
		}
	}))

	backend, err := sqlite.Open(dbPath, logger)
	if err != nil {
		tb.Fatal(err)
	}
	if err := backend.InitializeDatabase(ctx); err != nil {
		tb.Fatal(err)
	}
	now := domain.NewDbTime(time.Now().Local())
	siteID := "b1111111-1111-1111-1111-111111111111"
	modelID := "b2222222-2222-2222-2222-222222222222"
	keyID := "b5555555-5555-5555-5555-555555555555"
	rawKey := "sk-bench-key"
	sum := sha256.Sum256([]byte(rawKey))

	_ = storage.Insert(ctx, backend.Writer(), &domain.Site{
		Id: siteID, Name: "BenchSite", BaseUrl: up.URL, EndpointPathMode: "standard-root",
		ApiKey: "sk-up-bench", ProtocolType: "OpenAI", SupportsOpenAi: true, SupportsAnthropic: true, SupportsResponses: true,
		IsEnabled: true, ClientEmulation: "default", CreatedAt: now,
	})
	_ = storage.Insert(ctx, backend.Writer(), &domain.ModelLibraryItem{Id: modelID, ModelName: "test", DisplayName: "test", ModelType: "chat", IsEnabled: true, CreatedAt: now})
	_ = storage.Insert(ctx, backend.Writer(), &domain.SiteModelMapping{Id: "b3333333-3333-3333-3333-333333333333", SiteId: siteID, ModelLibraryItemId: modelID, RemoteModelName: "test", IsEnabled: true})
	_ = storage.Insert(ctx, backend.Writer(), &domain.ProxyRouteRule{
		Id: "b4444444-4444-4444-4444-444444444444", ExternalModelName: "test", UpstreamModelName: "test",
		TargetKind: "Site", SiteId: siteID, SiteModelName: "test", Priority: 1, IsEnabled: true, AvailabilityMode: "always", TimeRangesJson: "[]",
	})
	_ = storage.Insert(ctx, backend.Writer(), &domain.ProxyAccessKey{
		Id: keyID, KeyName: "BenchKey", AccessKeyHash: strings.ToUpper(hex.EncodeToString(sum[:])),
		MaskedValue: "sk-ben...key", IsEnabled: true, AllowedRouteNames: "[]",
	})

	k := kernel.New(kernel.Options{Logger: logger, Guard: func(next http.Handler) http.Handler { return next }})
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		tb.Fatal(err)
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

	after, err := setupFullOrMinimalStack(
		ctx, k, dbPath, tmp, backend, metaCache, pricingSvc, vendorSvc,
		crypto.NewLocalAuthSettings(filepath.Join(tmp, ".aitool-auth.json")),
		crypto.NewLoginRateLimitService(), circuits, limiter, forwarder, telemetry,
		filepath.Join(tmp, "logs"), filepath.Join(tmp, "plugins"), filepath.Join(tmp, "sql"),
		logger,
	)
	if err != nil {
		tb.Fatal(err)
	}
	if err := k.ActivateAll(ctx); err != nil {
		tb.Fatal(err)
	}
	if after != nil {
		after(ctx)
	}

	cleanup := func() {
		telemetry.Close()
		k.Shutdown(ctx)
		_ = backend.Close()
		up.Close()
	}
	return k.Router(), rawKey, cleanup
}

func BenchmarkProxyPipelineNonStream(b *testing.B) {
	router, rawKey, cleanup := setupBenchGateway(b)
	defer cleanup()

	payload := `{"model":"test","messages":[{"role":"user","content":"hi"}]}`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+rawKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
}

func TestGatewayConcurrentMixedProtocolsAndGoroutineStability(t *testing.T) {
	router, rawKey, cleanup := setupBenchGateway(t)
	defer cleanup()

	runtime.GC()
	baseG := runtime.NumGoroutine()

	const workers = 16
	const perWorker = 8
	var wg sync.WaitGroup
	errs := make(chan string, workers*perWorker)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				var path, body string
				switch (id + i) % 3 {
				case 0:
					path = "/v1/chat/completions"
					body = `{"model":"test","messages":[{"role":"user","content":"hi"}]}`
				case 1:
					path = "/v1/messages"
					body = `{"model":"test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
				default:
					path = "/v1/responses"
					body = `{"model":"test","input":"hi"}`
				}
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+rawKey)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
					errs <- fmt.Sprintf("%s -> %d: %s", path, rec.Code, rec.Body.String())
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}

	// Verify hot plugin toggle concurrency doesn't leak goroutines
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/plugins/aitool.devtools.trace/disable", nil))
	if rec.Code != 200 {
		t.Fatalf("disable trace failed: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/plugins/aitool.devtools.trace/enable", nil))
	if rec.Code != 200 {
		t.Fatalf("enable trace failed: %d", rec.Code)
	}

	time.Sleep(50 * time.Millisecond)
	runtime.GC()
	afterG := runtime.NumGoroutine()
	if afterG > baseG+6 {
		t.Fatalf("possible goroutine leak: before=%d after=%d", baseG, afterG)
	}
}

// TestLiveUpstreamThreeProtocols 验证全栈网关直连真实上游 OpenAI/Anthropic/Responses 三协议（流式+非流式）。
func TestLiveUpstreamThreeProtocols(t *testing.T) {
	if os.Getenv("AI_TOOL_REAL_UPSTREAM") != "1" {
		t.Skip("set AI_TOOL_REAL_UPSTREAM=1 with AI_TOOL_REAL_BASE/KEY/MODEL to run live smoke")
	}
	baseURL := strings.TrimSpace(os.Getenv("AI_TOOL_REAL_BASE"))
	apiKey := strings.TrimSpace(os.Getenv("AI_TOOL_REAL_KEY"))
	modelName := strings.TrimSpace(os.Getenv("AI_TOOL_REAL_MODEL"))
	if baseURL == "" || apiKey == "" || modelName == "" {
		t.Skip("missing AI_TOOL_REAL_BASE / AI_TOOL_REAL_KEY / AI_TOOL_REAL_MODEL")
	}

	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "live.db")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	backend, err := sqlite.Open(dbPath, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	if err := backend.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}

	now := domain.NewDbTime(time.Now().Local())
	siteID := "e1111111-1111-1111-1111-111111111111"
	modelID := "e2222222-2222-2222-2222-222222222222"
	rawKey := "sk-live-local-access"
	sum := sha256.Sum256([]byte(rawKey))

	_ = storage.Insert(ctx, backend.Writer(), &domain.Site{
		Id: siteID, Name: "LiveUpstream", BaseUrl: baseURL, EndpointPathMode: "standard-root",
		ApiKey: apiKey, ProtocolType: "OpenAI", SupportsOpenAi: true, SupportsAnthropic: true, SupportsResponses: true,
		IsEnabled: true, ClientEmulation: "default", CreatedAt: now,
	})
	_ = storage.Insert(ctx, backend.Writer(), &domain.ModelLibraryItem{Id: modelID, ModelName: modelName, DisplayName: modelName, ModelType: "chat", IsEnabled: true, CreatedAt: now})
	_ = storage.Insert(ctx, backend.Writer(), &domain.SiteModelMapping{Id: "e3333333-3333-3333-3333-333333333333", SiteId: siteID, ModelLibraryItemId: modelID, RemoteModelName: modelName, IsEnabled: true})
	_ = storage.Insert(ctx, backend.Writer(), &domain.ProxyRouteRule{
		Id: "e4444444-4444-4444-4444-444444444444", ExternalModelName: modelName, UpstreamModelName: modelName,
		TargetKind: "Site", SiteId: siteID, SiteModelName: modelName, Priority: 1, IsEnabled: true, AvailabilityMode: "always", TimeRangesJson: "[]",
	})
	_ = storage.Insert(ctx, backend.Writer(), &domain.ProxyAccessKey{
		Id: "e5555555-5555-5555-5555-555555555555", KeyName: "LiveKey", AccessKeyHash: strings.ToUpper(hex.EncodeToString(sum[:])),
		MaskedValue: "sk-live", IsEnabled: true, AllowedRouteNames: "[]",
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

	after, err := setupFullOrMinimalStack(
		ctx, k, dbPath, tmp, backend, metaCache, pricingSvc, vendorSvc,
		crypto.NewLocalAuthSettings(filepath.Join(tmp, ".aitool-auth.json")),
		crypto.NewLoginRateLimitService(), circuits, limiter, forwarder, telemetry,
		filepath.Join(tmp, "logs"), filepath.Join(tmp, "plugins"), filepath.Join(tmp, "sql"),
		logger,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(ctx); err != nil {
		t.Fatal(err)
	}
	if after != nil {
		after(ctx)
	}

	router := k.Router()
	cases := []struct {
		name, path, body, expect string
	}{
		{"OpenAI-NonStream", "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"stream":false,"max_tokens":16,"messages":[{"role":"user","content":"Reply OK"}]}`, modelName), "choices"},
		{"OpenAI-Stream", "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"stream":true,"max_tokens":16,"messages":[{"role":"user","content":"Reply OK"}]}`, modelName), "data:"},
		{"Anthropic-NonStream", "/v1/messages", fmt.Sprintf(`{"model":%q,"stream":false,"max_tokens":16,"messages":[{"role":"user","content":"Reply OK"}]}`, modelName), "content"},
		{"Anthropic-Stream", "/v1/messages", fmt.Sprintf(`{"model":%q,"stream":true,"max_tokens":16,"messages":[{"role":"user","content":"Reply OK"}]}`, modelName), "event:"},
		{"Responses-NonStream", "/v1/responses", fmt.Sprintf(`{"model":%q,"stream":false,"max_output_tokens":16,"input":[{"type":"message","role":"user","content":"Reply OK"}]}`, modelName), "output"},
		{"Responses-Stream", "/v1/responses", fmt.Sprintf(`{"model":%q,"stream":true,"max_output_tokens":16,"input":[{"type":"message","role":"user","content":"Reply OK"}]}`, modelName), "event:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+rawKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.expect) {
				t.Fatalf("%s failed: code=%d body=%s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}
