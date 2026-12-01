package enhancements

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type stubExtraTool struct {
	name string
}

func (s *stubExtraTool) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{ID: "ext." + s.name, Name: s.name, Version: "1.0.0", Category: pluginsdk.CategoryGateway, DefaultEnabled: true}
}
func (s *stubExtraTool) Register(pluginsdk.Registrar) error              { return nil }
func (s *stubExtraTool) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (s *stubExtraTool) Reload(context.Context, json.RawMessage) error  { return nil }
func (s *stubExtraTool) Stop(context.Context) error                     { return nil }
func (s *stubExtraTool) ToolName() string                               { return s.name }
func (s *stubExtraTool) Description() string                            { return "extra tool" }
func (s *stubExtraTool) InputSchema() []byte                            { return []byte(`{"type":"object"}`) }
func (s *stubExtraTool) Execute(_ context.Context, _ pluginsdk.Runtime, args json.RawMessage) (pluginsdk.ToolResult, error) {
	return pluginsdk.ToolResult{Content: "ext:" + string(args)}, nil
}

type testVault struct{ *crypto.Vault }

func (v testVault) Encrypt(_ context.Context, purpose string, plaintext []byte) ([]byte, error) {
	return v.Vault.Encrypt(purpose, plaintext)
}
func (v testVault) Decrypt(_ context.Context, purpose string, ciphertext []byte) ([]byte, error) {
	return v.Vault.Decrypt(purpose, ciphertext)
}

func hashKeyHex(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func TestEnhancementsConfigBudgetToolsAndMCP(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	b, err := sqlite.Open(filepath.Join(tmp, "enh.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	vault, err := crypto.OpenVault(filepath.Join(tmp, ".aitool-master.key"))
	if err != nil {
		t.Fatal(err)
	}

	keyID := "11111111-1111-1111-1111-111111111111"
	plainKey := "sk-gw-enh-test-key"
	if err := storage.Insert(ctx, b.Writer(), &domain.ProxyAccessKey{
		Id: keyID, KeyName: "EnhKey", PlainKey: "", AccessKeyHash: hashKeyHex(plainKey), MaskedValue: "sk-g***ey", IsEnabled: true, AllowedRouteNames: "",
	}); err != nil {
		t.Fatal(err)
	}

	// Fake SearXNG + paginated remote MCP server with session DELETE tracking.
	deletedSession := false
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[{"title":"Go Lang","url":"https://go.dev","content":"Fast"}]}`))
		case "/mcp":
			if r.Method == http.MethodDelete {
				deletedSession = r.Header.Get("Mcp-Session-Id") == "sess-1"
				w.WriteHeader(http.StatusOK)
				return
			}
			var rpc map[string]any
			_ = json.NewDecoder(r.Body).Decode(&rpc)
			method, _ := rpc["method"].(string)
			if strings.HasPrefix(method, "notifications/") {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sess-1")
			switch method {
			case "initialize":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26"}}`))
			case "tools/list":
				params, _ := rpc["params"].(map[string]any)
				if cur, _ := params["cursor"].(string); cur == "page2" {
					_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"echo2","description":"second"}]}}`))
					return
				}
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"echo","description":"first"}],"nextCursor":"page2"}}`))
			case "tools/call":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"remote ok"}]}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer extSrv.Close()

	cfgPath := filepath.Join(tmp, "gateway-enhancements.json")
	pricingSvc := pricing.NewDefault(tmp, nil)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	p := NewPlugin(Deps{
		ConfigPath: cfgPath,
		Vault:      testVault{vault},
		Reader:     b.Reader(),
		Writer:     b.Writer(),
		Metadata:   metadata.NewCache(b.Reader(), nil),
		Pricing:    pricingSvc,
		HTTPClient: extSrv.Client(),
		LocalChat: func(_ context.Context, authHeader, sessionID string, body []byte) (int, []byte, error) {
			if !strings.HasPrefix(sessionID, "vision-") || !strings.Contains(string(body), "https://img.example/a.png") {
				return 400, []byte(`{"error":"bad vision payload"}`), nil
			}
			return 200, []byte(`{"id":"vis-1","choices":[{"message":{"content":"a cat"}}]}`), nil
		},
		PipelineTools: func() []pluginsdk.GatewayToolPlugin {
			return []pluginsdk.GatewayToolPlugin{&stubExtraTool{name: "custom_plugin_tool"}}
		},
	})

	r := chi.NewRouter()
	r.Route(AdminRoutePrefix, p.admin.Mount)
	r.Route("/v1", p.tools.mountV1Tools)
	r.Route("/mcp", p.tools.mountMCP)

	// 1. Save configuration + secret masking + revision conflict
	saveBody := map[string]any{
		"revision":                  "",
		"keepAliveEnabled":          true,
		"keepAliveSeconds":          15,
		"loopDetectionEnabled":      true,
		"extendedHeadBufferEnabled": false,
		"metricsRetentionDays":      30,
		"budgets": []map[string]any{
			{"keyId": keyID, "period": "day", "tokenLimit": 100, "costLimitUsd": 0},
		},
		"searchEndpoint":    extSrv.URL + "/search",
		"searchApiKey":      "secret-search-key",
		"visionRoute":       "gpt-4o",
		"toolAllowedKeyIds": []string{keyID},
		"mcpServers": []map[string]any{
			{"name": "extsrv", "url": extSrv.URL + "/mcp", "apiKey": "secret-mcp", "enabled": true, "allowedKeyIds": []string{keyID}},
		},
	}
	rawSave, _ := json.Marshal(saveBody)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminRoutePrefix+"/", bytes.NewReader(rawSave)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), maskValue) || strings.Contains(w.Body.String(), "secret-search-key") {
		t.Fatalf("save failed or leaked secret: %d %s", w.Code, w.Body.String())
	}

	// Reload from encrypted disk confirms persistence + vault decryption
	p2 := NewSettingsStore(cfgPath, testVault{vault})
	if p2.LoadError() != nil || p2.Current().SearchAPIKey != "secret-search-key" {
		t.Fatalf("reload failed: err=%v cfg=%+v", p2.LoadError(), p2.Current())
	}

	// Revision conflict check
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminRoutePrefix+"/", bytes.NewReader(rawSave)))
	if w.Code != 409 {
		t.Fatalf("expected 409 revision conflict, got %d %s", w.Code, w.Body.String())
	}

	// 2. Tools HTTP: search & describe-image
	req := httptest.NewRequest(http.MethodPost, "/v1/tools/search", strings.NewReader(`{"query":"golang"}`))
	req.Header.Set("Authorization", "Bearer "+plainKey)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Go Lang") {
		t.Fatalf("search failed: %d %s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/tools/describe-image", strings.NewReader(`{"imageUrl":"https://img.example/a.png","query":"what is this?"}`))
	req.Header.Set("Authorization", "Bearer "+plainKey)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "a cat") {
		t.Fatalf("describe-image failed: %d %s", w.Code, w.Body.String())
	}

	// 3. MCP JSON-RPC 2.0: tools/list merges builtin + extra plugin tool + remote cursor-paginated tools, and deletes remote session
	mcpReq := func(payload string) *httptest.ResponseRecorder {
		rq := httptest.NewRequest(http.MethodPost, "/mcp/aitool", strings.NewReader(payload))
		rq.Header.Set("Authorization", "Bearer "+plainKey)
		rc := httptest.NewRecorder()
		r.ServeHTTP(rc, rq)
		return rc
	}
	w = mcpReq(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "aitool_search") || !strings.Contains(w.Body.String(), "custom_plugin_tool") || !strings.Contains(w.Body.String(), "extsrv__echo") || !strings.Contains(w.Body.String(), "extsrv__echo2") {
		t.Fatalf("mcp tools/list mismatch: %d %s", w.Code, w.Body.String())
	}
	if !deletedSession {
		t.Fatalf("expected stateless MCP to DELETE upstream session after tools/list")
	}
	w = mcpReq(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"custom_plugin_tool","arguments":{"k":1}}}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `ext:{\"k\":1}`) {
		t.Fatalf("mcp custom tool call mismatch: %d %s", w.Code, w.Body.String())
	}

	// 4. Budget gate via LifecycleHook: permit 60 tokens, block next call (or after >= 100 tokens)
	hc1 := &pluginsdk.HookContext{
		RequestID: "req-1",
		Envelope:  &pluginsdk.ProxyRequestEnvelope{Model: "test"},
		Values:    map[string]any{},
		AccessKey: &pluginsdk.AccessKeyInfo{ID: keyID},
	}
	if dec, gwErr := p.Hook().OnRequestReceived(ctx, hc1); dec != pluginsdk.DecisionContinue || gwErr != nil {
		t.Fatalf("expected budget admission, got dec=%v err=%v", dec, gwErr)
	}
	if p.Gate().InFlight() != 1 {
		t.Fatalf("expected inFlight=1, got %d", p.Gate().InFlight())
	}
	p.Hook().OnRequestFinished(ctx, hc1, &pluginsdk.RequestOutcome{Success: true, StatusCode: 200, TotalTokens: 120, DurationMs: 10})
	if p.Gate().InFlight() != 0 {
		t.Fatalf("expected inFlight=0 after finish, got %d", p.Gate().InFlight())
	}

	// Budgets overview shows 120 usedTokens
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminRoutePrefix+"/budgets", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"usedTokens":120`) {
		t.Fatalf("budgets view mismatch: %d %s", w.Code, w.Body.String())
	}

	// Next request over 100 token limit -> 429 budget_exceeded
	hc2 := &pluginsdk.HookContext{
		RequestID: "req-2",
		Envelope:  &pluginsdk.ProxyRequestEnvelope{Model: "test"},
		Values:    map[string]any{},
		AccessKey: &pluginsdk.AccessKeyInfo{ID: keyID},
	}
	if dec, gwErr := p.Hook().OnRequestReceived(ctx, hc2); dec != pluginsdk.DecisionAbort || gwErr == nil || gwErr.StatusCode != 429 {
		t.Fatalf("expected 429 budget_exceeded, got dec=%v err=%+v", dec, gwErr)
	}

	// 5. SSE keepalive frame boundary guard: partial write does NOT trigger heartbeat; complete \n\n triggers heartbeat
	recSSE := httptest.NewRecorder()
	kw, stop := WrapKeepAliveResponseWriter(recSSE, true, 5)
	kw.Header().Set("Content-Type", "text/event-stream")
	_, _ = kw.Write([]byte("data: partial"))
	kw.mu.Lock()
	canPartial := kw.canEmitHeartbeatLocked()
	kw.mu.Unlock()
	if canPartial {
		t.Fatalf("keepalive must not inject into partial SSE event")
	}
	_, _ = kw.Write([]byte("\n\n"))
	kw.mu.Lock()
	canBoundary := kw.canEmitHeartbeatLocked()
	kw.mu.Unlock()
	stop()
	if !canBoundary {
		t.Fatalf("expected keepalive eligible on completed \\n\\n boundary")
	}
}
