package inbound_test

import (
	"bytes"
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

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/proxywiring"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	"github.com/kaixin1995/AITool/go/plugins/guards/session_isolation"
	"github.com/kaixin1995/AITool/go/plugins/guards/upstream_reference"
	"github.com/kaixin1995/AITool/go/plugins/protocols/composite"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type testHarness struct {
	backend  *sqlite.Backend
	cache    *metadata.Cache
	circuits *proxycore.CircuitStore
	router   *chi.Mux
	server   *httptest.Server
	deps     inbound.Deps
}

type stubReg struct {
	r      chi.Router
	mounts map[string][]func(chi.Router)
}

func (s *stubReg) PluginID() string                                        { return "test" }
func (s *stubReg) AddHook(int, pluginsdk.ProxyLifecycleHook)               {}
func (s *stubReg) AddRouteFilter(pluginsdk.RouteCandidateFilter)           {}
func (s *stubReg) AddRouteScorer(pluginsdk.RouteCandidateScorer)           {}
func (s *stubReg) AddErrorClassifier(pluginsdk.FallbackErrorClassifier)    {}
func (s *stubReg) AddTransformer(pluginsdk.ProtocolTransformer)            {}
func (s *stubReg) AddChannelRewriter(pluginsdk.ChannelRequestRewriter)     {}
func (s *stubReg) MountInbound(m pluginsdk.RouteMount) {
	if s.mounts == nil {
		s.mounts = map[string][]func(chi.Router){}
	}
	s.mounts[m.Pattern] = append(s.mounts[m.Pattern], m.Mount)
}
func (s *stubReg) ApplyMounts() {
	for pat, fns := range s.mounts {
		s.r.Route(pat, func(sub chi.Router) {
			for _, fn := range fns {
				fn(sub)
			}
		})
	}
}
func (s *stubReg) MountAdmin(pluginsdk.RouteMount)                         {}
func (s *stubReg) AddGatewayTool(pluginsdk.GatewayToolPlugin)              {}
func (s *stubReg) AddTelemetrySink(pluginsdk.TelemetrySinkPlugin)          {}
func (s *stubReg) AddOAuthProvider(pluginsdk.OAuthProviderPlugin)          {}
func (s *stubReg) AddSiteQuotaProvider(pluginsdk.SiteQuotaPlugin)          {}
func (s *stubReg) ProvideStorage(pluginsdk.StorageBackend) error           { return nil }
func (s *stubReg) ProvideVault(pluginsdk.SecretVault) error                { return nil }
func (s *stubReg) ProvideService(string, any) error                        { return nil }
func (s *stubReg) SubscribeEvent([]string, pluginsdk.EventHandler)         {}

func newHarness(t *testing.T) *testHarness {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	backend, err := sqlite.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}

	nowStr := time.Now().UTC().Format("2006-01-02 15:04:05")
	keyHash := metadata.AccessKeyHash("sk-client-test")
	_, err = backend.Writer().Exec(`
		INSERT INTO ProxyAccessKeys (Id, KeyName, PlainKey, AccessKeyHash, MaskedValue, IsEnabled, AllowedRouteNames)
		VALUES ('ak-1', 'default', '', ?, 'sk-***est', 1, '')
	`, keyHash)
	if err != nil {
		t.Fatalf("insert access key: %v", err)
	}
	_, err = backend.Writer().Exec(`
		INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		VALUES
		  ('mod-1', 'gpt-4o', 'GPT-4o', 'chat', '', '', 1, ?),
		  ('mod-2', 'claude-sonnet', 'Claude Sonnet', 'chat', '', '', 1, ?)
	`, nowStr, nowStr)
	if err != nil {
		t.Fatalf("insert models: %v", err)
	}

	cache := metadata.NewCache(backend.Reader(), nil)
	circuits := proxycore.NewCircuitStore(2*time.Minute, 5)
	ks := &session_isolation.KeyStore{Writer: backend.Writer(), Reader: backend.Reader()}
	_ = ks.EnsureInitialized(context.Background())
	isoSvc := &session_isolation.Service{
		Deriver: session_isolation.NewDeriver(ks),
		DB:      backend.Reader(),
	}
	ownerStore, err := upstream_reference.NewOwnerStore(backend.Writer(), backend.Reader(), nil, ks)
	if err != nil {
		t.Fatalf("NewOwnerStore: %v", err)
	}

	deps := inbound.Deps{
		Cache:        cache,
		Circuits:     circuits,
		Concurrency:  proxycore.NewConcurrencyLimiter(),
		Forwarder:    proxycore.NewForwarder(),
		Telemetry:    proxycore.NewUsageLogWriter(backend.Writer(), nil),
		Reader:       backend.Reader(),
		Policy:       proxycore.NewCandidatePolicy(backend.Reader(), circuits, proxycore.NewSessionAffinity()),
		Converters:   composite.Registry(),
		SessionGuard: &proxywiring.SessionAdapter{Service: isoSvc},
		RefGuard:     &proxywiring.ReferenceAdapter{Guard: upstream_reference.NewGuard(ownerStore)},
	}

	r := chi.NewRouter()
	reg := &stubReg{r: r}
	if err := inbound.New(deps).Register(reg); err != nil {
		t.Fatalf("Register OpenAI: %v", err)
	}
	if err := inbound.NewAnthropic(deps).Register(reg); err != nil {
		t.Fatalf("Register Anthropic: %v", err)
	}
	if err := inbound.NewResponses(deps).Register(reg); err != nil {
		t.Fatalf("Register Responses: %v", err)
	}
	reg.ApplyMounts()

	srv := httptest.NewServer(r)
	t.Cleanup(func() {
		srv.Close()
		if deps.Telemetry != nil {
			deps.Telemetry.Close()
		}
	})
	return &testHarness{backend: backend, cache: cache, circuits: circuits, router: r, server: srv, deps: deps}
}

func (h *testHarness) addSiteAndRoute(t *testing.T, siteID, baseURL, proto, extModel, siteModel string, prio int) {
	t.Helper()
	nowStr := time.Now().UTC().Format("2006-01-02 15:04:05")
	sOpenAI, sAnth, sResp := 0, 0, 0
	switch proto {
	case "OpenAI":
		sOpenAI = 1
	case "Anthropic":
		sAnth = 1
	case "Responses":
		sResp = 1
	}
	_, err := h.backend.Writer().Exec(`
		INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation)
		VALUES (?, ?, ?, 'standard-root', 'up-secret', ?, ?, ?, ?, 1, ?, '')
	`, siteID, "site-"+siteID, baseURL, proto, sOpenAI, sAnth, sResp, nowStr)
	if err != nil {
		t.Fatalf("insert site %s: %v", siteID, err)
	}
	_, err = h.backend.Writer().Exec(`
		INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
		VALUES (?, ?, ?, 'Site', ?, ?, ?, 0, 0, 1, 'always', '')
	`, "rule-"+siteID+"-"+extModel, extModel, extModel, siteID, siteModel, prio)
	if err != nil {
		t.Fatalf("insert route: %v", err)
	}
	h.cache.Invalidate()
}

// stubReg defined above

func TestOpenAIFailoverAndCrossProtocolAnthropic(t *testing.T) {
	h := newHarness(t)

	// Site 1 always returns 502 (OpenAI) -> falls over to Site 2 (Anthropic bridged to OpenAI!)
	downUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"bad gateway"}}`))
	}))
	defer downUp.Close()

	anthUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("unexpected path on Anthropic upstream: %s", r.URL.Path)
		}
		if r.URL.RawQuery == "stream" || strings.Contains(string(mustRead(r.Body)), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s1\",\"usage\":{\"input_tokens\":6,\"output_tokens\":0}}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello bridged\"}}\n\n")
			_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
			_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"pong from anthropic"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":4}}`)
	}))
	defer anthUp.Close()

	h.addSiteAndRoute(t, "site-down", downUp.URL, "OpenAI", "gpt-4o", "gpt-4o", 1)
	h.addSiteAndRoute(t, "site-anth", anthUp.URL, "Anthropic", "gpt-4o", "claude-sonnet", 2)

	// Non-stream Chat -> bridged Anthropic
	resp := postJSON(t, h.server.URL+"/v1/chat/completions", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","messages":[{"role":"user","content":"ping"}]}`)
	defer resp.Body.Close()
	body := string(mustRead(resp.Body))
	if resp.StatusCode != 200 || !strings.Contains(body, "pong from anthropic") {
		t.Fatalf("chat non-stream failed status=%d body=%s", resp.StatusCode, body)
	}

	// Stream Chat -> bridged Anthropic SSE
	sResp := postJSON(t, h.server.URL+"/v1/chat/completions", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"ping"}]}`)
	defer sResp.Body.Close()
	sBody := string(mustRead(sResp.Body))
	if sResp.StatusCode != 200 || !strings.Contains(sBody, "hello bridged") || !strings.Contains(sBody, "data: [DONE]") {
		t.Fatalf("chat stream failed status=%d body=%s", sResp.StatusCode, sBody)
	}

	// Legacy /v1/completions
	cResp := postJSON(t, h.server.URL+"/v1/completions", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","prompt":"say hi"}`)
	defer cResp.Body.Close()
	cBody := string(mustRead(cResp.Body))
	if cResp.StatusCode != 200 || !strings.Contains(cBody, `"object":"text_completion"`) || !strings.Contains(cBody, "pong from anthropic") {
		t.Fatalf("legacy completions failed status=%d body=%s", cResp.StatusCode, cBody)
	}
}

func TestAnthropicMessagesAndCountTokens(t *testing.T) {
	h := newHarness(t)

	oaiUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := string(mustRead(r.Body))
		if strings.Contains(raw, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"anth stream\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-2","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"anth sync"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":3}}`)
	}))
	defer oaiUp.Close()

	h.addSiteAndRoute(t, "site-oai", oaiUp.URL, "OpenAI", "claude-sonnet", "gpt-4o", 1)

	// Missing auth -> Anthropic error shape
	unauth := postJSON(t, h.server.URL+"/v1/messages", "", "", `{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`)
	defer unauth.Body.Close()
	unauthBody := string(mustRead(unauth.Body))
	if unauth.StatusCode != 401 || !strings.Contains(unauthBody, `"type":"error"`) {
		t.Fatalf("expected Anthropic 401 error format, got %d %s", unauth.StatusCode, unauthBody)
	}

	// Non-stream Anthropic <- OpenAI using x-api-key
	resp := postJSON(t, h.server.URL+"/v1/messages", "", "sk-client-test",
		`{"model":"claude-sonnet","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	body := string(mustRead(resp.Body))
	if resp.StatusCode != 200 || !strings.Contains(body, `"type":"message"`) || !strings.Contains(body, "anth sync") {
		t.Fatalf("anthropic non-stream failed status=%d body=%s", resp.StatusCode, body)
	}

	// Stream Anthropic <- OpenAI
	sResp := postJSON(t, h.server.URL+"/v1/messages", "", "sk-client-test",
		`{"model":"claude-sonnet","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	defer sResp.Body.Close()
	sBody := string(mustRead(sResp.Body))
	if sResp.StatusCode != 200 || !strings.Contains(sBody, "event: message_start") || !strings.Contains(sBody, "anth stream") {
		t.Fatalf("anthropic stream failed status=%d body=%s", sResp.StatusCode, sBody)
	}

	// /v1/messages/count_tokens local fallback for non-Anthropic route
	ctResp := postJSON(t, h.server.URL+"/v1/messages/count_tokens", "", "sk-client-test",
		`{"model":"claude-sonnet","messages":[{"role":"user","content":"hello world tokens"}]}`)
	defer ctResp.Body.Close()
	var ctOut map[string]int
	_ = json.NewDecoder(ctResp.Body).Decode(&ctOut)
	if ctResp.StatusCode != 200 || ctOut["input_tokens"] <= 0 {
		t.Fatalf("count_tokens unexpected response status=%d body=%+v", ctResp.StatusCode, ctOut)
	}
}

func TestResponsesReferenceGuardCompactAndWebSocket(t *testing.T) {
	h := newHarness(t)

	var turn int32
	respUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := string(mustRead(r.Body))
		if r.URL.Path == "/v1/responses/compact" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"compact endpoint not supported"}}`))
			return
		}
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected path on Responses upstream: %s", r.URL.Path)
		}
		n := atomic.AddInt32(&turn, 1)
		if strings.Contains(raw, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			respID := fmt.Sprintf("resp_%d", n)
			_, _ = io.WriteString(w, fmt.Sprintf("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":%q,\"status\":\"in_progress\"}}\n\n", respID))
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ws answer\"}\n\n")
			_, _ = io.WriteString(w, fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_%d\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ws answer\"}]}],\"usage\":{\"input_tokens\":4,\"output_tokens\":2}}}\n\n", respID, n))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(`{"id":"resp_sync_%d","object":"response","status":"completed","output":[{"type":"message","id":"msg_sync_%d","role":"assistant","status":"completed","content":[{"type":"output_text","text":"summary done"}]}],"usage":{"input_tokens":5,"output_tokens":3}}`, n, n))
	}))
	defer respUp.Close()

	h.addSiteAndRoute(t, "site-resp", respUp.URL, "Responses", "gpt-4o", "gpt-4o", 1)

	// 1. Unknown previous_response_id rejected by UpstreamReferenceGuard
	badRef := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","previous_response_id":"resp_unknown_999","input":"hi"}`)
	defer badRef.Body.Close()
	badRefBody := string(mustRead(badRef.Body))
	if badRef.StatusCode != 400 || !strings.Contains(badRefBody, "unknown_reference") {
		t.Fatalf("expected unknown_reference 400, got %d %s", badRef.StatusCode, badRefBody)
	}

	// 2. Normal Responses turn commits resp_sync_1; follow-up with previous_response_id succeeds!
	okResp := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","input":"hello"}`)
	defer okResp.Body.Close()
	if okResp.StatusCode != 200 {
		t.Fatalf("responses sync failed: %d", okResp.StatusCode)
	}
	var synced map[string]any
	_ = json.NewDecoder(okResp.Body).Decode(&synced)
	syncedID, _ := synced["id"].(string)
	followUp := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
		fmt.Sprintf(`{"model":"gpt-4o","previous_response_id":%q,"input":"next"}`, syncedID))
	defer followUp.Body.Close()
	if followUp.StatusCode != 200 {
		t.Fatalf("followUp with committed reference failed: %d %s", followUp.StatusCode, string(mustRead(followUp.Body)))
	}

	// 3. /v1/responses/compact retries with plain summary / local compact on 404 shape failure
	cmpResp := postJSON(t, h.server.URL+"/v1/responses/compact", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","input":[{"type":"message","role":"user","content":"compact this"}]}`)
	defer cmpResp.Body.Close()
	cmpBody := string(mustRead(cmpResp.Body))
	if cmpResp.StatusCode != 200 || !strings.Contains(cmpBody, "compaction") {
		t.Fatalf("compact fallback failed: status=%d body=%s", cmpResp.StatusCode, cmpBody)
	}

	// 4. WebSocket GET /v1/responses -> response.create + response.append
	wsURL := "ws" + strings.TrimPrefix(h.server.URL, "http") + "/v1/responses"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer sk-client-test"}},
	})
	if err != nil {
		t.Fatalf("websocket dial: %v", err)
	}
	defer conn.CloseNow()

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o","input":[{"type":"message","role":"user","content":"ws turn 1"}]}`)); err != nil {
		t.Fatalf("ws write turn 1: %v", err)
	}
	var gotCompleted bool
	for !gotCompleted {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws read turn 1: %v", err)
		}
		if strings.Contains(string(data), "response.completed") {
			gotCompleted = true
		}
	}

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.append","input":[{"type":"message","role":"user","content":"ws turn 2"}]}`)); err != nil {
		t.Fatalf("ws write turn 2: %v", err)
	}
	gotCompleted = false
	for !gotCompleted {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("ws read turn 2: %v", err)
		}
		if strings.Contains(string(data), "response.completed") {
			gotCompleted = true
		}
	}
	_ = conn.Close(websocket.StatusNormalClosure, "bye")
}

func TestGeminiBridgeStrictFallbackAndAffinity(t *testing.T) {
	h := newHarness(t)

	// Enable StrictClientErrorFallback + SessionAffinity in SystemRuntimeSettings
	_, _ = h.backend.Writer().Exec(`
		UPDATE SystemRuntimeSettings SET StrictClientErrorFallbackEnabled=1, SessionAffinityEnabled=1 WHERE Id=1
	`)
	h.cache.Invalidate()

	var secondCalled atomic.Int32
	bad400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid parameter value"}}`)
	}))
	defer bad400.Close()

	gemUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalled.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"gemini ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":6,\"candidatesTokenCount\":2}}}\n\n")
	}))
	defer gemUp.Close()

	// Strict fallback test on gpt-4o
	h.addSiteAndRoute(t, "site-strict", bad400.URL, "OpenAI", "gpt-4o", "gpt-4o", 1)
	h.addSiteAndRoute(t, "site-gem-skip", gemUp.URL, "Gemini", "gpt-4o", "gemini-2.5-pro", 2)

	res := postJSON(t, h.server.URL+"/v1/chat/completions", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","messages":[{"role":"user","content":"bad"}]}`)
	defer res.Body.Close()
	if res.StatusCode != 400 || secondCalled.Load() != 0 {
		t.Fatalf("expected strict 400 to block fallback, got status=%d secondCalled=%d", res.StatusCode, secondCalled.Load())
	}

	// Direct Gemini <- Anthropic streaming & non-streaming
	_, _ = h.backend.Writer().Exec(`UPDATE Sites SET ProtocolType='Gemini', SupportsOpenAi=0 WHERE Id='site-gem-skip'`)
	_, _ = h.backend.Writer().Exec(`
		INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
		VALUES ('rule-gem-anth', 'claude-sonnet', 'claude-sonnet', 'Site', 'site-gem-skip', 'gemini-2.5-pro', 1, 0, 0, 1, 'always', '')
	`)
	h.cache.Invalidate()

	gemAnth := postJSON(t, h.server.URL+"/v1/messages", "", "sk-client-test",
		`{"model":"claude-sonnet","max_tokens":50,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	defer gemAnth.Body.Close()
	gemAnthBody := string(mustRead(gemAnth.Body))
	if gemAnth.StatusCode != 200 || !strings.Contains(gemAnthBody, "gemini ok") {
		t.Fatalf("anthropic<-gemini stream failed: status=%d body=%s", gemAnth.StatusCode, gemAnthBody)
	}
}

func TestRealInboundMultiProtocolSmoke(t *testing.T) {
	if os.Getenv("AI_TOOL_REAL_UPSTREAM") != "1" {
		t.Skip("AI_TOOL_REAL_UPSTREAM != 1")
	}
	base := strings.TrimSpace(os.Getenv("AI_TOOL_REAL_BASE"))
	key := strings.TrimSpace(os.Getenv("AI_TOOL_REAL_KEY"))
	model := strings.TrimSpace(os.Getenv("AI_TOOL_REAL_MODEL"))
	if base == "" || key == "" || model == "" {
		t.Skip("missing AI_TOOL_REAL_* env vars")
	}

	h := newHarness(t)
	nowStr := time.Now().UTC().Format("2006-01-02 15:04:05")
	for _, item := range []struct {
		id    string
		proto string
		ext   string
	}{
		{"real-oai", "OpenAI", "real-oai"},
		{"real-anth", "Anthropic", "real-anth"},
		{"real-resp", "Responses", "real-resp"},
	} {
		sO, sA, sR := 0, 0, 0
		switch item.proto {
		case "OpenAI":
			sO = 1
		case "Anthropic":
			sA = 1
		case "Responses":
			sR = 1
		}
		_, err := h.backend.Writer().Exec(`
			INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ExtraHeadersJson, ClientEmulation)
			VALUES (?, ?, ?, 'standard-root', ?, ?, ?, ?, ?, 1, ?, '{"X-AITool-Force-Stream":"1"}', '')
		`, item.id, item.id, base, key, item.proto, sO, sA, sR, nowStr)
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.backend.Writer().Exec(`
			INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
			VALUES (?, ?, ?, 'Site', ?, ?, 1, 0, 0, 1, 'always', '')
		`, "r-"+item.id, item.ext, item.ext, item.id, model)
		if err != nil {
			t.Fatal(err)
		}
	}
	h.cache.Invalidate()

	// 1) OpenAI stream & force-stream non-stream
	t.Run("OpenAI_NonStream", func(t *testing.T) {
		r1 := postJSON(t, h.server.URL+"/v1/chat/completions", "Bearer sk-client-test", "",
			`{"model":"real-oai","messages":[{"role":"user","content":"Reply OK"}]}`)
		b1 := string(mustRead(r1.Body))
		r1.Body.Close()
		if r1.StatusCode != 200 || len(b1) == 0 {
			t.Fatalf("real OpenAI non-stream status=%d body=%s", r1.StatusCode, b1)
		}
		t.Logf("OpenAI non-stream OK (%d bytes)", len(b1))
	})

	t.Run("OpenAI_Stream", func(t *testing.T) {
		r1s := postJSON(t, h.server.URL+"/v1/chat/completions", "Bearer sk-client-test", "",
			`{"model":"real-oai","stream":true,"messages":[{"role":"user","content":"Reply OK"}]}`)
		b1s := string(mustRead(r1s.Body))
		r1s.Body.Close()
		if r1s.StatusCode != 200 || !strings.Contains(b1s, "data:") {
			t.Fatalf("real OpenAI stream status=%d body=%s", r1s.StatusCode, b1s)
		}
		t.Logf("OpenAI stream OK (%d bytes)", len(b1s))
	})

	// 2) Anthropic stream & non-stream
	t.Run("Anthropic_NonStream", func(t *testing.T) {
		r2 := postJSON(t, h.server.URL+"/v1/messages", "", "sk-client-test",
			`{"model":"real-anth","max_tokens":32,"messages":[{"role":"user","content":"Reply with OK"}]}`)
		b2 := string(mustRead(r2.Body))
		r2.Body.Close()
		if r2.StatusCode != 200 || len(b2) == 0 {
			t.Fatalf("real Anthropic non-stream status=%d body=%s", r2.StatusCode, b2)
		}
		t.Logf("Anthropic non-stream OK (%d bytes)", len(b2))
	})

	t.Run("Anthropic_Stream", func(t *testing.T) {
		r2s := postJSON(t, h.server.URL+"/v1/messages", "", "sk-client-test",
			`{"model":"real-anth","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"Reply OK"}]}`)
		b2s := string(mustRead(r2s.Body))
		r2s.Body.Close()
		if r2s.StatusCode != 200 || !strings.Contains(b2s, "data:") {
			t.Fatalf("real Anthropic stream status=%d body=%s", r2s.StatusCode, b2s)
		}
		t.Logf("Anthropic stream OK (%d bytes)", len(b2s))
	})

	// 3) Responses non-stream & stream
	t.Run("Responses_NonStream", func(t *testing.T) {
		r3 := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
			`{"model":"real-resp","input":[{"role":"user","content":"Reply with OK"}]}`)
		b3 := string(mustRead(r3.Body))
		r3.Body.Close()
		if r3.StatusCode != 200 || len(b3) == 0 {
			t.Fatalf("real Responses non-stream status=%d body=%s", r3.StatusCode, b3)
		}
		t.Logf("Responses non-stream OK (%d bytes)", len(b3))
	})

	t.Run("Responses_Stream", func(t *testing.T) {
		r3s := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
			`{"model":"real-resp","stream":true,"input":"Reply OK"}`)
		b3s := string(mustRead(r3s.Body))
		r3s.Body.Close()
		if r3s.StatusCode != 200 || !strings.Contains(b3s, "data:") {
			t.Fatalf("real Responses stream status=%d body=%s", r3s.StatusCode, b3s)
		}
		t.Logf("Responses stream OK (%d bytes)", len(b3s))
	})
}

func postJSON(t *testing.T, url, auth, apiKey, payload string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewBufferString(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func mustRead(r io.Reader) []byte {
	b, _ := io.ReadAll(r)
	return b
}

// TestUpstreamRouteSteering 对齐 .NET UpstreamRouteSteeringTests：
// 存在原生 Responses 路由时收敛到原生；全是转换路由时原样返回以给出精确错误；无未知家族时原样保留。
func TestUpstreamRouteSteering(t *testing.T) {
	route := func(supportsResponses bool, name string) *metadata.RouteTarget {
		return &metadata.RouteTarget{
			SiteId:            "site-" + name,
			SiteName:          name,
			ProtocolType:      "OpenAI",
			SupportsOpenAi:    true,
			SupportsResponses: supportsResponses,
		}
	}
	families := []inbound.UnknownItemFamily{{Type: "future_thing", Fields: []string{"id", "output"}}}

	mixed := []*metadata.RouteTarget{route(false, "chat-site"), route(true, "native-site"), route(false, "chat-2")}
	steered := inbound.PreferNativeResponsesRoutes(mixed, families)
	if len(steered) != 1 || steered[0].SiteName != "native-site" {
		t.Fatalf("混合路由未收敛到原生 Responses: %+v", steered)
	}
	if !inbound.HasNativeResponsesRoute(mixed) {
		t.Fatal("HasNativeResponsesRoute 应返回 true")
	}

	chatOnly := []*metadata.RouteTarget{route(false, "chat-a"), route(false, "chat-b")}
	steeredChat := inbound.PreferNativeResponsesRoutes(chatOnly, families)
	if len(steeredChat) != 2 || inbound.HasNativeResponsesRoute(chatOnly) {
		t.Fatalf("无原生路由时应原样保留: %+v", steeredChat)
	}

	untouched := inbound.PreferNativeResponsesRoutes(mixed, nil)
	if len(untouched) != 3 {
		t.Fatalf("无未知家族时不得裁剪路由: %+v", untouched)
	}
}

type spyGatewayDiag struct {
	admitted int32
	rejected int32
	lastCode string
}

func (s *spyGatewayDiag) OnUnknownItemsAdmitted(_ context.Context, _, _, _, _, _ string, _ http.Header, _ []byte, _ string, _ []inbound.UnknownItemFamily) {
	atomic.AddInt32(&s.admitted, 1)
}

func (s *spyGatewayDiag) OnGatewayRejected(_ context.Context, _, _, _, _, _ string, _ http.Header, _ []byte, _ string, _ int, category, _ string) {
	atomic.AddInt32(&s.rejected, 1)
	s.lastCode = category
}

func TestResponsesUnknownItemPolicyEndToEnd(t *testing.T) {
	h := newHarness(t)
	var diag spyGatewayDiag
	// 重新挂载带 GatewayDiag spy 的 Responses 路由以验证遥测触发。
	deps := h.deps
	deps.GatewayDiag = &diag
	rDiag := chi.NewRouter()
	reg := &stubReg{r: rDiag}
	if err := inbound.NewResponses(deps).Register(reg); err != nil {
		t.Fatal(err)
	}
	reg.ApplyMounts()
	diagSrv := httptest.NewServer(rDiag)
	defer diagSrv.Close()

	var chatHits, nativeHits int32
	chatUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&chatHits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"chat ok"},"finish_reason":"stop"}]}`)
	}))
	defer chatUp.Close()

	nativeUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&nativeHits, 1)
		raw := string(mustRead(r.Body))
		if r.URL.Path == "/v1/responses/compact" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_cmp_1","object":"response.compaction","output":[{"type":"compaction","id":"cmp_1","encrypted_content":"opaque-compact"}]}`)
			return
		}
		if strings.Contains(raw, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_ws_unk\",\"status\":\"in_progress\"}}\n\n")
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ws_unk\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_u\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_nat_1","object":"response","status":"completed","output":[{"type":"message","id":"msg_nat_1","role":"assistant","content":[{"type":"output_text","text":"native ok"}]}]}`)
	}))
	defer nativeUp.Close()

	// 1. 仅存在 OpenAI Chat 转换路由：warn 策略下精准拒为 unsupported_item_type_for_conversion
	h.addSiteAndRoute(t, "site-chat", chatUp.URL, "OpenAI", "gpt-4o", "gpt-4o", 1)
	unknownPayload := `{"model":"gpt-4o","input":[{"type":"future_thing_v9","id":"ft_1","payload":"abc"}]}`

	resNoNative := postJSON(t, diagSrv.URL+"/v1/responses", "Bearer sk-client-test", "", unknownPayload)
	noNatBody := string(mustRead(resNoNative.Body))
	resNoNative.Body.Close()
	if resNoNative.StatusCode != 400 || !strings.Contains(noNatBody, "unsupported_item_type_for_conversion") {
		t.Fatalf("仅转换路由时应返回 unsupported_item_type_for_conversion 400, got %d %s", resNoNative.StatusCode, noNatBody)
	}
	if atomic.LoadInt32(&chatHits) != 0 || atomic.LoadInt32(&diag.admitted) != 1 || atomic.LoadInt32(&diag.rejected) != 1 || diag.lastCode != "unsupported_item_type_for_conversion" {
		t.Fatalf("无原生路由时不得发上游且需记遥测/拒绝: chatHits=%d diag=%+v", chatHits, diag)
	}

	// Compact 与 WebSocket 入口同样返回 unsupported_item_type_for_conversion
	cmpNoNative := postJSON(t, diagSrv.URL+"/v1/responses/compact", "Bearer sk-client-test", "", unknownPayload)
	cmpNoNatBody := string(mustRead(cmpNoNative.Body))
	cmpNoNative.Body.Close()
	if cmpNoNative.StatusCode != 400 || !strings.Contains(cmpNoNatBody, "unsupported_item_type_for_conversion") {
		t.Fatalf("compact 无原生路由应返回 unsupported_item_type_for_conversion, got %d %s", cmpNoNative.StatusCode, cmpNoNatBody)
	}

	// 2. 增加较低优先级 Responses 原生路由（prio=2）：未知家族触发优先路由引导，跳过 prio=1 chat-site 直达 prio=2 native-site
	h.addSiteAndRoute(t, "site-resp-native", nativeUp.URL, "Responses", "gpt-4o", "gpt-4o", 2)
	resSteered := postJSON(t, diagSrv.URL+"/v1/responses", "Bearer sk-client-test", "", unknownPayload)
	steeredBody := string(mustRead(resSteered.Body))
	resSteered.Body.Close()
	if resSteered.StatusCode != 200 || !strings.Contains(steeredBody, "native ok") {
		t.Fatalf("未知家族应路由引导至原生 Responses 站点: status=%d body=%s", resSteered.StatusCode, steeredBody)
	}
	if atomic.LoadInt32(&chatHits) != 0 || atomic.LoadInt32(&nativeHits) != 1 {
		t.Fatalf("应完全绕过 chat-site 直达 native-site: chat=%d native=%d", chatHits, nativeHits)
	}

	// WebSocket 同样在 warn 下放行并路由引导到 native-site
	wsURL := "ws" + strings.TrimPrefix(diagSrv.URL, "http") + "/v1/responses"
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer sk-client-test"}},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer wsConn.CloseNow()
	if err := wsConn.Write(wsCtx, websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o","input":[{"type":"future_thing_v9","id":"ft_ws_1","payload":"abc"}]}`)); err != nil {
		t.Fatal(err)
	}
	wsDone := false
	for !wsDone {
		_, d, rerr := wsConn.Read(wsCtx)
		if rerr != nil {
			t.Fatalf("ws read: %v", rerr)
		}
		if strings.Contains(string(d), "response.completed") {
			wsDone = true
		}
	}
	_ = wsConn.Close(websocket.StatusNormalClosure, "ok")
	if atomic.LoadInt32(&chatHits) != 0 || atomic.LoadInt32(&nativeHits) != 2 {
		t.Fatalf("WS 未知家族应仅命中 native-site: chat=%d native=%d", chatHits, nativeHits)
	}

	// 3. 切换为 reject 策略：HTTP/Compact/WS 一律返回 invalid_reference_shape
	if _, err := h.backend.Writer().Exec(`UPDATE SystemRuntimeSettings SET ResponsesUnknownItemPolicy='reject' WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	h.cache.Invalidate()
	resReject := postJSON(t, diagSrv.URL+"/v1/responses", "Bearer sk-client-test", "", unknownPayload)
	rejectBody := string(mustRead(resReject.Body))
	resReject.Body.Close()
	if resReject.StatusCode != 400 || !strings.Contains(rejectBody, "invalid_reference_shape") {
		t.Fatalf("reject 策略应返回 invalid_reference_shape 400: status=%d body=%s", resReject.StatusCode, rejectBody)
	}
	cmpReject := postJSON(t, diagSrv.URL+"/v1/responses/compact", "Bearer sk-client-test", "", unknownPayload)
	cmpRejectBody := string(mustRead(cmpReject.Body))
	cmpReject.Body.Close()
	if cmpReject.StatusCode != 400 || !strings.Contains(cmpRejectBody, "invalid_reference_shape") {
		t.Fatalf("compact reject 策略应返回 invalid_reference_shape 400: status=%d body=%s", cmpReject.StatusCode, cmpRejectBody)
	}
}

func TestTargetExecGoogleManagedSourceAndHeaderError(t *testing.T) {
	var seenUserAgent, seenPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenUserAgent = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"gem-ok"}]}}]}}`)
	}))
	defer up.Close()

	h := newHarness(t)
	pl := inbound.New(h.deps)

	// 1. ManagedSource == "Google" activates Antigravity headers + Gemini internal envelope even on custom URL.
	res := pl.ForwardTarget(context.Background(), inbound.TargetExecInput{
		ClientProtocol: "OpenAI",
		ActualProtocol: "Gemini",
		Candidate: &metadata.RouteTarget{
			SiteId:           "g1",
			SiteName:         "GoogleManaged",
			BaseUrl:          up.URL,
			EndpointPathMode: "standard-root",
			ApiKey:           "tok-g",
			ManagedSource:    "Google",
			ProtocolType:     "Gemini",
			SiteModelName:    "gemini-2.5-flash",
			GoogleProjectId:  "proj-123",
			ClientEmulation:  "antigravity",
		},
		RawBody:        []byte(`{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`),
		TimeoutSeconds: 10,
	})
	if res.Forward == nil || !res.Forward.Success || !strings.Contains(seenPath, "streamGenerateContent") || seenUserAgent == "" {
		t.Fatalf("expected Google ManagedSource Antigravity forward success, res=%+v path=%q ua=%q", res.Forward, seenPath, seenUserAgent)
	}

	// 2. Invalid ExtraHeadersJson returns 400 candidate header invalid instead of silently ignoring error.
	badRes := pl.ForwardTarget(context.Background(), inbound.TargetExecInput{
		ClientProtocol: "OpenAI",
		ActualProtocol: "OpenAI",
		Candidate: &metadata.RouteTarget{
			SiteId:           "bad1",
			SiteName:         "BadHdr",
			BaseUrl:          up.URL,
			EndpointPathMode: "standard-root",
			ApiKey:           "tok-b",
			ProtocolType:     "OpenAI",
			SiteModelName:    "gpt-4o",
			ExtraHeadersJson: `{"Bad-Header":"evil\r\nX-Injected: yes"}`,
		},
		RawBody:        []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`),
		TimeoutSeconds: 10,
	})
	if badRes.Forward == nil || badRes.Forward.StatusCode != 400 || !strings.Contains(badRes.Forward.ErrorMessage, "candidate header invalid") {
		t.Fatalf("expected 400 candidate header invalid, got %+v", badRes.Forward)
	}
}

func TestStreamHeadBufferWarmupEOFFallsBackToNextCandidate(t *testing.T) {
	h := newHarness(t)
	if _, err := h.backend.Writer().Exec(`UPDATE SystemRuntimeSettings SET StreamHeadBufferEnabled=1 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	h.cache.Invalidate()

	var firstHits, secondHits atomic.Int32
	emptyWarmupUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// 只吐热身事件后直接 EOF 断开（空流，无正文也无 response.completed）
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_empty\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_empty\"}}\n\n")
	}))
	defer emptyWarmupUp.Close()

	healthyUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_ok\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"recovered ok\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"recovered ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n")
	}))
	defer healthyUp.Close()

	h.addSiteAndRoute(t, "site-warmup-eof", emptyWarmupUp.URL, "Responses", "gpt-4o", "gpt-4o", 1)
	h.addSiteAndRoute(t, "site-healthy-resp", healthyUp.URL, "Responses", "gpt-4o", "gpt-4o", 2)

	res := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	defer res.Body.Close()
	body := string(mustRead(res.Body))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "recovered ok") {
		t.Fatalf("expected failover to healthy upstream after warmup-only EOF, status=%d body=%s", res.StatusCode, body)
	}
	if strings.Contains(body, "resp_empty") {
		t.Fatalf("warmup chunks from failed empty stream must not leak to client: %s", body)
	}
	if firstHits.Load() != 1 || secondHits.Load() != 1 {
		t.Fatalf("expected 1 hit on first upstream and 1 on second, got first=%d second=%d", firstHits.Load(), secondHits.Load())
	}
}

func TestStrictClientErrorUnsupportedValueBlocksFallbackAndDoesNotTripCircuit(t *testing.T) {
	h := newHarness(t)
	h.circuits.UpdateOptions(2*time.Minute, 1)
	if _, err := h.backend.Writer().Exec(`UPDATE SystemRuntimeSettings SET StrictClientErrorFallbackEnabled=1, CircuitBreakerFailureThreshold=1 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	h.cache.Invalidate()

	var firstHits, secondHits atomic.Int32
	up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"X-OpenAI-Internal-Codex-Responses-Lite requires parallel_tool_calls to be false","type":"invalid_request_error","param":"parallel_tool_calls","code":"unsupported_value"}}`)
	}))
	defer up1.Close()

	up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"resp_2","status":"completed","output":[]}`)
	}))
	defer up2.Close()

	h.addSiteAndRoute(t, "site-lite-400", up1.URL, "Responses", "gpt-4o", "gpt-4o", 1)
	h.addSiteAndRoute(t, "site-lite-backup", up2.URL, "Responses", "gpt-4o", "gpt-4o", 2)

	res := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","stream":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	defer res.Body.Close()
	body := string(mustRead(res.Body))
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(body, "unsupported_value") {
		t.Fatalf("expected immediate 400 unsupported_value, status=%d body=%s", res.StatusCode, body)
	}
	if firstHits.Load() != 1 || secondHits.Load() != 0 {
		t.Fatalf("expected no fallback on unsupported_value 400, got first=%d second=%d", firstHits.Load(), secondHits.Load())
	}

	// 健康站点不应因客户端 400 被打进熔断：第二次请求仍应命中 up1。
	res2 := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","stream":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	defer res2.Body.Close()
	_ = mustRead(res2.Body)
	if firstHits.Load() != 2 || secondHits.Load() != 0 {
		t.Fatalf("expected strict-blocked 400 not to trip circuit breaker, got first=%d second=%d", firstHits.Load(), secondHits.Load())
	}
}

func TestStreamHeadBufferCodexMetadataThenOverloadFailsOverAndCoolsDown(t *testing.T) {
	h := newHarness(t)
	if _, err := h.backend.Writer().Exec(`UPDATE SystemRuntimeSettings SET StreamHeadBufferEnabled=1, TieredRouteCooldownEnabled=1 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	h.cache.Invalidate()

	var firstHits, secondHits atomic.Int32
	overloadedUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// 复现线上真实 Codex SSE 序列：created -> in_progress -> keep-alive -> response.metadata(含 content 键) -> event: error(server_is_overloaded)
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_ov1\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_ov1\"}}\n\n")
		_, _ = io.WriteString(w, ": keep-alive\n\n")
		_, _ = io.WriteString(w, "event: response.metadata\ndata: {\"type\":\"response.metadata\",\"openai_chatgpt_moderation_metadata\":{\"content\":\"checked\"}}\n\n")
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"service_unavailable_error\",\"code\":\"server_is_overloaded\",\"message\":\"The server is currently overloaded.\",\"headers\":{\"retry-after\":\"343\",\"retry-after-ms\":\"343000\"}}}\n\n")
	}))
	defer overloadedUp.Close()

	healthyUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_ok2\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"switched cleanly\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok2\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"switched cleanly\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n")
	}))
	defer healthyUp.Close()

	h.addSiteAndRoute(t, "site-ov-1", overloadedUp.URL, "Responses", "gpt-4o", "gpt-4o", 1)
	h.addSiteAndRoute(t, "site-ov-2", healthyUp.URL, "Responses", "gpt-4o", "gpt-4o", 2)

	res := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	defer res.Body.Close()
	body := string(mustRead(res.Body))
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "switched cleanly") {
		t.Fatalf("expected seamless failover after metadata+overload SSE error, status=%d body=%s", res.StatusCode, body)
	}
	if strings.Contains(body, "resp_ov1") || strings.Contains(body, "server_is_overloaded") {
		t.Fatalf("overloaded upstream warmup/error frames must not leak to client: %s", body)
	}
	if firstHits.Load() != 1 || secondHits.Load() != 1 {
		t.Fatalf("expected first=1 second=1, got first=%d second=%d", firstHits.Load(), secondHits.Load())
	}

	// 候选 1 已进入短暂过载休息（<=30s），紧接着第二笔请求应直接命中候选 2。
	res2 := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi again"}]}]}`)
	defer res2.Body.Close()
	body2 := string(mustRead(res2.Body))
	if res2.StatusCode != http.StatusOK || !strings.Contains(body2, "switched cleanly") {
		t.Fatalf("second request should succeed directly on healthy backup, status=%d body=%s", res2.StatusCode, body2)
	}
	if firstHits.Load() != 1 || secondHits.Load() != 2 {
		t.Fatalf("overloaded candidate should be resting and skipped on immediate retry, got first=%d second=%d", firstHits.Load(), secondHits.Load())
	}
}

func TestAllCandidatesStreamOverloadReturns503Not200(t *testing.T) {
	h := newHarness(t)
	if _, err := h.backend.Writer().Exec(`UPDATE SystemRuntimeSettings SET StreamHeadBufferEnabled=1 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	h.cache.Invalidate()

	overloadedUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_ov\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.metadata\ndata: {\"type\":\"response.metadata\",\"openai_chatgpt_moderation_metadata\":{}}\n\n")
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"service_unavailable_error\",\"code\":\"server_is_overloaded\",\"message\":\"The server is currently overloaded.\",\"headers\":{\"retry-after\":\"120\"}}}\n\n")
	}))
	defer overloadedUp.Close()

	h.addSiteAndRoute(t, "site-only-ov", overloadedUp.URL, "Responses", "gpt-4o", "gpt-4o", 1)

	res := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	defer res.Body.Close()
	body := string(mustRead(res.Body))
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("all-overloaded candidates must return HTTP 503 (never HTTP 200), got status=%d body=%s", res.StatusCode, body)
	}
	if !strings.Contains(body, "server_is_overloaded") {
		t.Fatalf("error body should retain server_is_overloaded detail: %s", body)
	}
}

func TestCodexResponsesLiteFromExtraHeadersEnforcesParallelToolCallsFalse(t *testing.T) {
	h := newHarness(t)

	var gotBody string
	var gotLiteHdr string
	codexUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLiteHdr = r.Header.Get("X-Openai-Internal-Codex-Responses-Lite")
		gotBody = string(mustRead(r.Body))
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_lite\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n")
	}))
	defer codexUp.Close()

	// BaseUrl 包含 chatgpt.com/backend-api 触发 IsCodexTarget，且仅在站点 ExtraHeadersJson 中以小写键注入 Codex-Responses-Lite 头。
	h.addSiteAndRoute(t, "site-codex-lite", codexUp.URL+"/chatgpt.com/backend-api/codex", "Responses", "gpt-4o", "gpt-4o", 1)
	if _, err := h.backend.Writer().Exec(`UPDATE Sites SET ExtraHeadersJson=? WHERE Id='site-codex-lite'`, `{"x-openai-internal-codex-responses-lite":"1"}`); err != nil {
		t.Fatal(err)
	}
	h.cache.Invalidate()

	// 1. 入站客户端不携带 Codex-Responses-Lite 头，且显式传 parallel_tool_calls: true。
	res := postJSON(t, h.server.URL+"/v1/responses", "Bearer sk-client-test", "",
		`{"model":"gpt-4o","stream":true,"parallel_tool_calls":true,"input":"hello"}`)
	defer res.Body.Close()
	_ = mustRead(res.Body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from codex upstream, got %d", res.StatusCode)
	}
	if gotLiteHdr != "1" {
		t.Fatalf("expected X-Openai-Internal-Codex-Responses-Lite=1 forwarded, got %q", gotLiteHdr)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
		t.Fatalf("invalid upstream body JSON: %v (%s)", err, gotBody)
	}
	if ptc, ok := parsed["parallel_tool_calls"].(bool); !ok || ptc {
		t.Fatalf("expected parallel_tool_calls=false enforced after resolveCandidateHeaders, got %#v (body=%s)", parsed["parallel_tool_calls"], gotBody)
	}

	// 2. TargetExec (ForwardTarget) 链路同样在 resolveCandidateHeaders 后闭合 parallel_tool_calls=false。
	gotBody = ""
	pl := inbound.New(h.deps)
	tRes := pl.ForwardTarget(context.Background(), inbound.TargetExecInput{
		ClientProtocol: "Responses",
		ActualProtocol: "Responses",
		Candidate: &metadata.RouteTarget{
			SiteId:           "site-codex-lite",
			SiteName:         "codex-lite",
			BaseUrl:          codexUp.URL + "/chatgpt.com/backend-api/codex",
			EndpointPathMode: "standard-root",
			ApiKey:           "tok-c",
			ProtocolType:     "Responses",
			SiteModelName:    "gpt-4o",
			ExtraHeadersJson: `{"x-openai-internal-codex-responses-lite":"1"}`,
		},
		RawBody:        []byte(`{"model":"gpt-4o","parallel_tool_calls":true,"input":"probe"}`),
		TimeoutSeconds: 10,
	})
	if tRes.Forward == nil || !tRes.Forward.Success {
		t.Fatalf("expected ForwardTarget success, got %+v", tRes.Forward)
	}
	if !strings.Contains(string(tRes.Forward.Body), `"ok"`) {
		t.Fatalf("expected ForwardTarget to aggregate Codex SSE into non-empty body, got %q", string(tRes.Forward.Body))
	}
	var parsedTarget map[string]any
	if err := json.Unmarshal([]byte(gotBody), &parsedTarget); err != nil {
		t.Fatalf("invalid target upstream JSON: %v (%s)", err, gotBody)
	}
	if ptc, ok := parsedTarget["parallel_tool_calls"].(bool); !ok || ptc {
		t.Fatalf("expected TargetExec parallel_tool_calls=false, got %#v (body=%s)", parsedTarget["parallel_tool_calls"], gotBody)
	}
}

// 回归验证：非流式 ForwardTarget（如 AI 助手 / 查最新版 / 协议诊断）调用 Codex OAuth（强制流式 Responses SSE）时，
// 必须走 forceUpstreamStream 聚合完整响应体并桥接回 OpenAI JSON，不得丢失 Body 导致「AI 返回空内容」。
func TestForwardTargetCodexNonStreamAggregatesSSEAndAdaptsOpenAI(t *testing.T) {
	h := newHarness(t)
	codexUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := string(mustRead(r.Body))
		if !strings.Contains(body, `"stream":true`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"detail":"Stream must be set to true"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"{\\\"version\\\":\\\"0.176.0-alpha.17\\\",\\\"known\\\":true}\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_codex_ai\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"{\\\"version\\\":\\\"0.176.0-alpha.17\\\",\\\"known\\\":true}\"}]}],\"usage\":{\"input_tokens\":522,\"output_tokens\":224,\"total_tokens\":746}}}\n\n")
	}))
	defer codexUp.Close()

	pl := inbound.New(h.deps)
	tRes := pl.ForwardTarget(context.Background(), inbound.TargetExecInput{
		ClientProtocol: "OpenAI",
		ActualProtocol: "Responses",
		Candidate: &metadata.RouteTarget{
			SiteId:           "site-codex-ai",
			SiteName:         "codex-team",
			BaseUrl:          codexUp.URL + "/chatgpt.com/backend-api/codex",
			EndpointPathMode: "standard-root",
			ApiKey:           "tok-codex",
			ProtocolType:     "Responses",
			SiteModelName:    "gpt-6.1-sol",
		},
		RawBody:        []byte(`{"model":"gpt-6.1-sol","stream":false,"messages":[{"role":"user","content":"check version"}]}`),
		TimeoutSeconds: 10,
	})
	if tRes.Forward == nil || !tRes.Forward.Success {
		t.Fatalf("expected Codex ForwardTarget success, got %+v", tRes.Forward)
	}
	if tRes.Forward.InputTokens != 522 || tRes.Forward.OutputTokens != 224 {
		t.Fatalf("expected usage 522/224, got %d/%d", tRes.Forward.InputTokens, tRes.Forward.OutputTokens)
	}
	if !strings.Contains(string(tRes.Forward.Body), `0.176.0-alpha.17`) {
		t.Fatalf("expected aggregated Responses body to contain version text, got %q", string(tRes.Forward.Body))
	}
	if !strings.Contains(string(tRes.AdaptedBody), `0.176.0-alpha.17`) {
		t.Fatalf("expected adapted OpenAI body to contain version text, got %q", string(tRes.AdaptedBody))
	}
}
