package inbound

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/composite"
	"github.com/kaixin1995/AITool/go/plugins/protocols/gemini"
	"github.com/kaixin1995/AITool/go/plugins/protocols/workbuddy"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

const e2eClientAccessKey = "sk-e2e-test-secret-key-9999"

// ---- E2E 基础设施夹具（独立构造，避免循环导入） ----

type e2eRegistrar struct {
	r       chi.Router
	order   []string
	mounts  map[string][]func(chi.Router)
}

func (e *e2eRegistrar) PluginID() string                                        { return "e2e-gateway" }
func (e *e2eRegistrar) AddHook(int, pluginsdk.ProxyLifecycleHook)               {}
func (e *e2eRegistrar) AddRouteFilter(pluginsdk.RouteCandidateFilter)           {}
func (e *e2eRegistrar) AddRouteScorer(pluginsdk.RouteCandidateScorer)           {}
func (e *e2eRegistrar) AddErrorClassifier(pluginsdk.FallbackErrorClassifier)    {}
func (e *e2eRegistrar) AddTransformer(pluginsdk.ProtocolTransformer)            {}
func (e *e2eRegistrar) AddChannelRewriter(pluginsdk.ChannelRequestRewriter)     {}
func (e *e2eRegistrar) AddGatewayTool(pluginsdk.GatewayToolPlugin)              {}
func (e *e2eRegistrar) AddTelemetrySink(pluginsdk.TelemetrySinkPlugin)          {}
func (e *e2eRegistrar) AddOAuthProvider(pluginsdk.OAuthProviderPlugin)          {}
func (e *e2eRegistrar) AddSiteQuotaProvider(pluginsdk.SiteQuotaPlugin)          {}
func (e *e2eRegistrar) ProvideStorage(pluginsdk.StorageBackend) error           { return nil }
func (e *e2eRegistrar) ProvideVault(pluginsdk.SecretVault) error                { return nil }
func (e *e2eRegistrar) ProvideService(string, any) error                        { return nil }
func (e *e2eRegistrar) SubscribeEvent([]string, pluginsdk.EventHandler)         {}

func (e *e2eRegistrar) MountInbound(m pluginsdk.RouteMount) {
	e.addMount(m)
}

func (e *e2eRegistrar) MountAdmin(m pluginsdk.RouteMount) {
	e.addMount(m)
}

func (e *e2eRegistrar) addMount(m pluginsdk.RouteMount) {
	if m.Mount == nil || m.Pattern == "" {
		return
	}
	if e.mounts == nil {
		e.mounts = map[string][]func(chi.Router){}
	}
	if _, exists := e.mounts[m.Pattern]; !exists {
		e.order = append(e.order, m.Pattern)
	}
	e.mounts[m.Pattern] = append(e.mounts[m.Pattern], m.Mount)
}

func (e *e2eRegistrar) apply() {
	for _, pat := range e.order {
		sub := chi.NewRouter()
		for _, fn := range e.mounts[pat] {
			fn(sub)
		}
		e.r.Mount(pat, sub)
	}
}

var _ pluginsdk.Registrar = (*e2eRegistrar)(nil)

type e2eBus struct {
	cache     *metadata.Cache
	mu        sync.Mutex
	published []string
}

func (b *e2eBus) Publish(topic string, payload any) {
	b.mu.Lock()
	b.published = append(b.published, topic)
	b.mu.Unlock()
	if topic == pluginsdk.EventMetadataChanged && b.cache != nil {
		b.cache.Invalidate()
	}
	_ = payload
}

type capturedUpstreamReq struct {
	Method  string
	Path    string
	RawBody []byte
	Body    map[string]any
	Headers http.Header
}

type e2eVirtualHostTransport struct {
	mu    sync.RWMutex
	hosts map[string]*url.URL
	base  http.RoundTripper
}

func newE2EVirtualHostTransport(base http.RoundTripper) *e2eVirtualHostTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &e2eVirtualHostTransport{
		hosts: make(map[string]*url.URL),
		base:  base,
	}
}

func (tr *e2eVirtualHostTransport) register(virtualHost, targetServerURL string) error {
	u, err := url.Parse(targetServerURL)
	if err != nil {
		return err
	}
	tr.mu.Lock()
	tr.hosts[strings.ToLower(strings.TrimSpace(virtualHost))] = u
	tr.mu.Unlock()
	return nil
}

func (tr *e2eVirtualHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil {
		host := strings.ToLower(req.URL.Hostname())
		tr.mu.RLock()
		target, ok := tr.hosts[host]
		tr.mu.RUnlock()
		if ok && target != nil {
			cloned := req.Clone(req.Context())
			cloned.URL.Scheme = target.Scheme
			cloned.URL.Host = target.Host
			return tr.base.RoundTrip(cloned)
		}
	}
	return tr.base.RoundTrip(req)
}

type e2eHarness struct {
	dir        string
	logDir     string
	backend    *sqlite.Backend
	cache      *metadata.Cache
	catalog    *headerprofile.Catalog
	circuits   *proxycore.CircuitStore
	forwarder  *proxycore.Forwarder
	vhostRT    *e2eVirtualHostTransport
	bus        *e2eBus
	router     *chi.Mux
	server     *httptest.Server
	deps       Deps
	admin      *admincore.Plugin
}

func (h *e2eHarness) mountVirtualHost(t *testing.T, virtualHost string, target *httptest.Server) {
	t.Helper()
	if err := h.vhostRT.register(virtualHost, target.URL); err != nil {
		t.Fatalf("mountVirtualHost(%s -> %s): %v", virtualHost, target.URL, err)
	}
}

func newE2EHarness(t *testing.T) *e2eHarness {
	t.Helper()
	dir := t.TempDir()
	logDir := filepath.Join(dir, "logs")

	origLogger := slog.Default()
	logger, closeLog := logging.NewWithCloser(logDir, "debug")
	slog.SetDefault(logger)
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
		if closeLog != nil {
			_ = closeLog()
		}
	})

	backend, err := sqlite.Open(filepath.Join(dir, "e2e.db"), logging.Discard())
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatalf("InitializeDatabase: %v", err)
	}

	keyHash := metadata.AccessKeyHash(e2eClientAccessKey)
	if _, err := backend.Writer().Exec(`
		INSERT INTO ProxyAccessKeys (Id, KeyName, PlainKey, AccessKeyHash, MaskedValue, IsEnabled, AllowedRouteNames)
		VALUES ('ak-e2e-1', 'e2e-default', '', ?, 'sk-e***9999', 1, '')
	`, keyHash); err != nil {
		t.Fatalf("insert access key: %v", err)
	}

	cache := metadata.NewCache(backend.Reader(), nil)
	circuits := proxycore.NewCircuitStore(2*time.Minute, 5)
	catalog := headerprofile.NewCatalog(filepath.Join(dir, headerprofile.CatalogFileName), "")
	forwarder := proxycore.NewForwarder()
	forwarder.Logger = logger
	vhostRT := newE2EVirtualHostTransport(forwarder.Client.Transport)
	forwarder.Client.Transport = vhostRT
	// 与 go/cmd/aitool-server/wire.go:98-133 保持一致的渠道回调装配。
	forwarder.ChannelRewrite = func(channel string, body []byte) []byte {
		if workbuddy.IsWorkBuddyChannel(channel) {
			return workbuddy.Rewrite(body)
		}
		return body
	}
	forwarder.ChannelPrepare = func(channel, targetPath string, headers http.Header, body []byte) proxycore.ChannelPrepared {
		if !workbuddy.IsWorkBuddyChannel(channel) {
			return proxycore.ChannelPrepared{Body: body, Headers: headers}
		}
		tp := strings.ToLower(strings.TrimSpace(targetPath))
		isChatPath := tp == "" || strings.Contains(tp, "chat/completions")
		if !isChatPath {
			return proxycore.ChannelPrepared{Body: body, Headers: headers}
		}
		prep := workbuddy.PrepareRequest(body, workbuddy.RequestOptions{
			IsGlobal:            workbuddy.IsWorkBuddyGlobalChannel(channel),
			HideDeepSeekHarness: true,
			Headers:             headers,
		})
		toolMap := prep.ToolNameMap
		return proxycore.ChannelPrepared{
			Body:     prep.Body,
			Headers:  headers,
			GzipBody: prep.IsChatRequest,
			CleanResponseJSON: func(raw []byte) []byte {
				return workbuddy.CleanResponseJSON(raw, toolMap)
			},
			CleanSSEPayload: func(payload string) (string, bool) {
				return workbuddy.CleanSSEPayload(payload, toolMap)
			},
			RetryOn400: workbuddy.RetryOn400,
		}
	}

	deps := Deps{
		Cache:          cache,
		Circuits:       circuits,
		Concurrency:    proxycore.NewConcurrencyLimiter(),
		Forwarder:      forwarder,
		Telemetry:      proxycore.NewUsageLogWriter(backend.Writer(), nil),
		Reader:         backend.Reader(),
		Policy:         proxycore.NewCandidatePolicy(backend.Reader(), circuits, proxycore.NewSessionAffinity()),
		Converters:     composite.Registry(),
		HeaderProfiles: catalog,
		Logger:         logger,
	}

	bus := &e2eBus{cache: cache}
	admin := admincore.New(admincore.Deps{
		Reader:        backend.Reader(),
		Writer:        backend.Writer(),
		Cache:         cache,
		Bus:           bus,
		Pricing:       pricing.NewDefault(dir, nil),
		VendorCatalog: vendorcatalog.NewDefault(dir),
		Logger:        logger,
	})

	r := chi.NewRouter()
	reg := &e2eRegistrar{r: r}
	if err := New(deps).Register(reg); err != nil {
		t.Fatalf("Register OpenAI inbound: %v", err)
	}
	if err := NewAnthropic(deps).Register(reg); err != nil {
		t.Fatalf("Register Anthropic inbound: %v", err)
	}
	if err := NewResponses(deps).Register(reg); err != nil {
		t.Fatalf("Register Responses inbound: %v", err)
	}
	if err := admin.Register(reg); err != nil {
		t.Fatalf("Register admin core: %v", err)
	}
	reg.apply()

	srv := httptest.NewServer(r)
	t.Cleanup(func() {
		srv.Close()
		if deps.Telemetry != nil {
			deps.Telemetry.Close()
		}
	})

	return &e2eHarness{
		dir:       dir,
		logDir:    logDir,
		backend:   backend,
		cache:     cache,
		catalog:   catalog,
		circuits:  circuits,
		forwarder: forwarder,
		vhostRT:   vhostRT,
		bus:       bus,
		router:    r,
		server:    srv,
		deps:      deps,
		admin:     admin,
	}
}

type siteSeed struct {
	ID              string
	BaseURL         string
	APIKey          string
	Protocol        string
	ManagedSource   string
	ClientEmulation string
	ExtraHeaders    string
}

func (h *e2eHarness) seedSiteAndRoute(t *testing.T, s siteSeed, extModel, siteModel string, prio int) {
	t.Helper()
	nowStr := domain.FormatDbTime(time.Now().UTC())
	sOAI, sAnth, sResp := 0, 0, 0
	switch s.Protocol {
	case "OpenAI":
		sOAI = 1
	case "Anthropic":
		sAnth = 1
	case "Responses":
		sResp = 1
	}
	apiKey := s.APIKey
	if apiKey == "" {
		apiKey = "up-secret-" + s.ID
	}
	var managed any
	if s.ManagedSource != "" {
		managed = s.ManagedSource
	}
	var extraHdr any
	if s.ExtraHeaders != "" {
		extraHdr = s.ExtraHeaders
	}
	emu := s.ClientEmulation
	if emu == "" {
		emu = domain.EmulationNone
	}
	if _, err := h.backend.Writer().Exec(`
		INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ManagedSource, ExtraHeadersJson, ClientEmulation)
		VALUES (?, ?, ?, 'standard-root', ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
	`, s.ID, "site-"+s.ID, s.BaseURL, apiKey, s.Protocol, sOAI, sAnth, sResp, nowStr, managed, extraHdr, emu); err != nil {
		t.Fatalf("insert site %s: %v", s.ID, err)
	}
	if _, err := h.backend.Writer().Exec(`
		INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
		VALUES (?, ?, ?, 'Site', ?, ?, ?, 0, 0, 1, 'always', '')
	`, "rule-"+s.ID+"-"+extModel, extModel, extModel, s.ID, siteModel, prio); err != nil {
		t.Fatalf("insert route rule %s: %v", s.ID, err)
	}
	h.cache.Invalidate()
}

func newMockUpstream(t *testing.T, proto string) (*httptest.Server, *[]capturedUpstreamReq, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var captured []capturedUpstreamReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "failed to read request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") && len(raw) > 0 {
			gz, gerr := gzip.NewReader(bytes.NewReader(raw))
			if gerr != nil {
				t.Errorf("newMockUpstream invalid gzip header on %s: %v", r.URL.Path, gerr)
				http.Error(w, "invalid gzip body: "+gerr.Error(), http.StatusBadRequest)
				return
			}
			unzipped, rerr := io.ReadAll(gz)
			_ = gz.Close()
			if rerr != nil {
				t.Errorf("newMockUpstream gzip read failed on %s: %v", r.URL.Path, rerr)
				http.Error(w, "gzip read error: "+rerr.Error(), http.StatusBadRequest)
				return
			}
			raw = unzipped
		}
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)

		mu.Lock()
		captured = append(captured, capturedUpstreamReq{
			Method:  r.Method,
			Path:    r.URL.Path,
			RawBody: raw,
			Body:    parsed,
			Headers: r.Header.Clone(),
		})
		mu.Unlock()

		isStream := strings.Contains(string(raw), `"stream":true`) || strings.Contains(r.URL.RawQuery, "alt=sse")
		switch strings.ToLower(proto) {
		case "anthropic":
			if isStream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_e2e\",\"usage\":{\"input_tokens\":8,\"output_tokens\":0}}}\n\n")
				_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
				_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"anth e2e ok\"}}\n\n")
				_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
				_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n")
				_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg_e2e_1","type":"message","role":"assistant","content":[{"type":"text","text":"anth e2e ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":4}}`)
		case "responses":
			if strings.HasSuffix(strings.ToLower(r.URL.Path), "/responses/compact") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"resp_cmp_e2e","object":"response.compaction","output":[{"type":"compaction","id":"cmp_e2e_1","encrypted_content":"opaque-compact-e2e"}]}`)
				return
			}
			if isStream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_e2e_1\",\"status\":\"in_progress\"}}\n\n")
				_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"resp e2e ok\"}\n\n")
				_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_e2e_1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_r1\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"resp e2e ok\"}]}],\"usage\":{\"input_tokens\":6,\"output_tokens\":3}}}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_e2e_1","object":"response","status":"completed","output":[{"type":"message","id":"msg_r1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"resp e2e ok"}]}],"usage":{"input_tokens":6,"output_tokens":3}}`)
		case "gemini":
			if isStream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"gem e2e ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":7,\"candidatesTokenCount\":3}}}\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"gem e2e ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3}}}`)
		default: // OpenAI
			if isStream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-e2e\",\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"oai e2e ok\"}}]}\n\n")
				_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-e2e\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chatcmpl-e2e","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"oai e2e ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &captured, &mu
}

func doHTTPJSON(t *testing.T, method, url, payload string, extraHeaders map[string]string) (int, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if payload != "" {
		bodyReader = bytes.NewBufferString(payload)
	}
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		t.Fatalf("http.NewRequest: %v", err)
	}
	if payload != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http.Do(%s %s): %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("io.ReadAll: %v", err)
	}
	return resp.StatusCode, raw
}

func readAitoolLogLines(t *testing.T, logDir string) ([]string, []map[string]any) {
	t.Helper()
	logPath := filepath.Join(logDir, "aitool.log")
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("expected aitool.log at %s: %v", logPath, err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	parsed := make([]map[string]any, 0, len(lines))
	var nonEmpty []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		nonEmpty = append(nonEmpty, line)
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("aitool.log line is not valid JSON: %v; line=%s", err, line)
		}
		parsed = append(parsed, m)
	}
	if len(parsed) == 0 {
		t.Fatalf("aitool.log has zero JSON entries")
	}
	return nonEmpty, parsed
}

func assertNoSecretLeakInLogs(t *testing.T, rawLines []string, secrets ...string) {
	t.Helper()
	joined := strings.Join(rawLines, "\n")
	for _, sec := range secrets {
		if sec != "" && strings.Contains(joined, sec) {
			t.Fatalf("secret %q leaked into aitool.log!", sec)
		}
	}
}

func splitCSVLowerSet(csv string) ([]string, map[string]int) {
	parts := strings.Split(csv, ",")
	tokens := make([]string, 0, len(parts))
	counts := map[string]int{}
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		tokens = append(tokens, trimmed)
		counts[strings.ToLower(trimmed)]++
	}
	return tokens, counts
}

// ============================================================================
// Test 1: F1 + F2 + F11 — Claude Code / Desktop anthropic-beta 合并与预设完整性
// ============================================================================

func TestE2E_F1_F2_ClaudeCodeAnthropicBetaMergeAndDesktopPreset(t *testing.T) {
	h := newE2EHarness(t)

	// 1. F2: 验证 headerprofile.Catalog & proxycore.ResolveHeaders 中 ClaudeCodeDesktop 新增 Beta 标签
	desktopHeaders, ok := h.catalog.GetActiveHeaders(domain.EmulationClaudeCodeDesktop)
	if !ok {
		t.Fatalf("ClaudeCodeDesktop missing from headerprofile.Catalog")
	}
	requiredDesktopBetas := []string{
		"claude-code-20250219",
		"interleaved-thinking-2025-05-14",
		"tool-search-tool-2025-10-19",
		"effort-2025-11-24",
		"advanced-tool-use-2025-11-20",
		"context-1m-2025-08-07",
		"context-management-2025-06-27",
	}
	var catalogDesktopBeta string
	for k, v := range desktopHeaders {
		if strings.EqualFold(k, "anthropic-beta") {
			catalogDesktopBeta = v
			break
		}
	}
	_, catalogCounts := splitCSVLowerSet(catalogDesktopBeta)
	for _, tag := range requiredDesktopBetas {
		if catalogCounts[strings.ToLower(tag)] != 1 {
			t.Fatalf("Catalog ClaudeCodeDesktop missing or duplicated beta %q; got=%q", tag, catalogDesktopBeta)
		}
	}
	resolvedFallback, err := proxycore.ResolveHeaders(domain.EmulationClaudeCodeDesktop, nil, "claude-sonnet-4-5", "", false)
	if err != nil {
		t.Fatalf("ResolveHeaders(ClaudeCodeDesktop): %v", err)
	}
	_, fallbackCounts := splitCSVLowerSet(resolvedFallback.Get("anthropic-beta"))
	for _, tag := range requiredDesktopBetas {
		if fallbackCounts[strings.ToLower(tag)] != 1 {
			t.Fatalf("proxycore ClaudeCodeDesktop missing beta %q; got=%q", tag, resolvedFallback.Get("anthropic-beta"))
		}
	}

	// 验证旧版 ClaudeCodeDesktop 默认文件在加载时自动升级补全，而用户定制项不被覆盖 (T2-F2-01 / T1-F2-05)
	legacyDir := t.TempDir()
	legacyProfiles := []headerprofile.Profile{{
		Id:        "10000000-0000-0000-0000-000000000009",
		Key:       "ClaudeCodeDesktop",
		Name:      "Claude Code Desktop",
		HeadersJson: e2eStrPtr(`{"User-Agent":"claude-cli/2.1.326 (external, local-agent, agent-sdk/0.3.326)","Anthropic-Beta":"claude-code-20250219,interleaved-thinking-2025-05-14,tool-search-tool-2025-10-19,effort-2025-11-24"}`),
		IsBuiltIn: true,
		IsEnabled: true,
		SortOrder: 2,
		CreatedAt: time.Now().UTC(),
	}}
	legacyRaw, _ := json.Marshal(legacyProfiles)
	if err := os.WriteFile(filepath.Join(legacyDir, headerprofile.CatalogFileName), legacyRaw, 0o644); err != nil {
		t.Fatalf("write legacy catalog: %v", err)
	}
	legacyCat := headerprofile.NewCatalog(filepath.Join(legacyDir, headerprofile.CatalogFileName), "")
	upgradedHdrs, uok := legacyCat.GetActiveHeaders(domain.EmulationClaudeCodeDesktop)
	if !uok {
		t.Fatalf("legacy catalog failed to load ClaudeCodeDesktop")
	}
	var upgradedBeta string
	for k, v := range upgradedHdrs {
		if strings.EqualFold(k, "anthropic-beta") {
			upgradedBeta = v
		}
	}
	if !strings.Contains(upgradedBeta, "advanced-tool-use-2025-11-20") || !strings.Contains(upgradedBeta, "context-1m-2025-08-07") {
		t.Fatalf("expected legacy ClaudeCodeDesktop auto-upgrade to include new beta tags, got=%q", upgradedBeta)
	}

	// 2. 端到端 HTTP 代理路径测试 anthropic-beta 去重合并 (F1 + F2 + F11)
	anthUp, captured, mu := newMockUpstream(t, "Anthropic")
	h.seedSiteAndRoute(t, siteSeed{
		ID:              "site-cc-cli",
		BaseURL:         anthUp.URL,
		APIKey:          "up-secret-cc-cli",
		Protocol:        "Anthropic",
		ClientEmulation: domain.EmulationClaudeCode,
	}, "claude-cc-cli", "claude-sonnet-4-5", 1)
	h.seedSiteAndRoute(t, siteSeed{
		ID:              "site-cc-desk",
		BaseURL:         anthUp.URL,
		APIKey:          "up-secret-cc-desk",
		Protocol:        "Anthropic",
		ClientEmulation: domain.EmulationClaudeCodeDesktop,
	}, "claude-cc-desktop", "claude-opus-4-5", 1)

	cases := []struct {
		name         string
		model        string
		incomingBeta string
		wantStatus   int
		mustContain  []string
	}{
		{
			name:         "preset_plus_custom_and_case_insensitive_dedup",
			model:        "claude-cc-cli",
			incomingBeta: "claude-code-20250219, INTERLEAVED-THINKING-2025-05-14, custom-beta-2026",
			wantStatus:   http.StatusOK,
			mustContain:  []string{"claude-code-20250219", "interleaved-thinking-2025-05-14", "custom-beta-2026", "advanced-tool-use-2025-11-20"},
		},
		{
			name:         "whitespace_and_empty_tokens_cleaned",
			model:        "claude-cc-cli",
			incomingBeta: " , beta-x , , beta-y , ",
			wantStatus:   http.StatusOK,
			mustContain:  []string{"beta-x", "beta-y", "claude-code-20250219"},
		},
		{
			name:         "desktop_preset_merges_with_incoming_betas",
			model:        "claude-cc-desktop",
			incomingBeta: "ADVANCED-TOOL-USE-2025-11-20,desktop-extra-2026",
			wantStatus:   http.StatusOK,
			mustContain:  []string{"advanced-tool-use-2025-11-20", "context-1m-2025-08-07", "context-management-2025-06-27", "desktop-extra-2026"},
		},
		{
			name:         "crlf_injection_in_anthropic_beta_rejected_400",
			model:        "claude-cc-cli",
			incomingBeta: "custom-beta\r\nX-Injected: evil",
			wantStatus:   http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			beforeCount := len(*captured)
			mu.Unlock()

			hdrs := map[string]string{
				"x-api-key":         e2eClientAccessKey,
				"anthropic-version": "2023-06-01",
				"cookie":            "session=s3cr3t-cookie-value",
			}
			if tc.incomingBeta != "" {
				hdrs["anthropic-beta"] = tc.incomingBeta
			}
			payload := fmt.Sprintf(`{"model":%q,"max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`, tc.model)
			var status int
			var respBody []byte
			if strings.ContainsAny(tc.incomingBeta, "\r\n") {
				// Go net/http Client 会先于服务端拒绝含 CR/LF 的请求头；直调 router 以覆盖服务端 400 防护。
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				for k, v := range hdrs {
					req.Header[http.CanonicalHeaderKey(k)] = []string{v}
				}
				rec := httptest.NewRecorder()
				h.router.ServeHTTP(rec, req)
				status = rec.Code
				respBody = rec.Body.Bytes()
			} else {
				status, respBody = doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/messages", payload, hdrs)
			}
			if status != tc.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", status, tc.wantStatus, string(respBody))
			}
			if tc.wantStatus != http.StatusOK {
				return
			}

			mu.Lock()
			if len(*captured) <= beforeCount {
				mu.Unlock()
				t.Fatalf("upstream did not receive request")
			}
			upReq := (*captured)[len(*captured)-1]
			mu.Unlock()

			gotBeta := upReq.Headers.Get("anthropic-beta")
			tokens, counts := splitCSVLowerSet(gotBeta)
			if len(tokens) == 0 {
				t.Fatalf("upstream received empty anthropic-beta")
			}
			for tok, cnt := range counts {
				if cnt != 1 {
					t.Fatalf("duplicate anthropic-beta token %q (count=%d) in %q", tok, cnt, gotBeta)
				}
			}
			for _, want := range tc.mustContain {
				if counts[strings.ToLower(want)] != 1 {
					t.Fatalf("expected %q in merged anthropic-beta %q", want, gotBeta)
				}
			}
			if strings.Contains(gotBeta, ",,") || strings.HasPrefix(gotBeta, ",") || strings.HasSuffix(gotBeta, ",") {
				t.Fatalf("malformed commas in anthropic-beta: %q", gotBeta)
			}
		})
	}

	rawLines, entries := readAitoolLogLines(t, h.logDir)
	assertNoSecretLeakInLogs(t, rawLines, e2eClientAccessKey, "up-secret-cc-cli", "up-secret-cc-desk", "s3cr3t-cookie-value")
	var sawBetaMergeLog bool
	for _, e := range entries {
		msg, _ := e["msg"].(string)
		if msg == "proxy.headers: 合并入站 anthropic-beta" {
			mergedBeta, _ := e["mergedBeta"].(string)
			if strings.Contains(mergedBeta, "custom-beta-2026") || strings.Contains(mergedBeta, "desktop-extra-2026") {
				sawBetaMergeLog = true
				break
			}
		}
	}
	if !sawBetaMergeLog {
		t.Fatalf("expected exact 'proxy.headers: 合并入站 anthropic-beta' log with mergedBeta in aitool.log; lines=%s", strings.Join(rawLines, "\n"))
	}
}

// ============================================================================
// Test 2: F3 + F4 + F12 — 跨协议工具转换与清理 + 日志追踪
// ============================================================================

func TestE2E_F3_F4_F12_CrossProtocolToolHandlingToAnthropicAndOpenAI(t *testing.T) {
	h := newE2EHarness(t)

	anthUp, anthCap, anthMu := newMockUpstream(t, "Anthropic")
	oaiUp, oaiCap, oaiMu := newMockUpstream(t, "OpenAI")
	respUp, respCap, respMu := newMockUpstream(t, "Responses")

	h.seedSiteAndRoute(t, siteSeed{ID: "s-anth", BaseURL: anthUp.URL, Protocol: "Anthropic"}, "route-to-anth", "claude-sonnet-4-5", 1)
	h.seedSiteAndRoute(t, siteSeed{ID: "s-oai", BaseURL: oaiUp.URL, Protocol: "OpenAI"}, "route-to-oai", "gpt-4o", 1)
	h.seedSiteAndRoute(t, siteSeed{ID: "s-resp", BaseURL: respUp.URL, Protocol: "Responses"}, "route-to-resp", "gpt-5", 1)

	t.Run("F3_Responses_to_Anthropic_no_tool_choice_without_tools", func(t *testing.T) {
		subCases := []struct {
			name    string
			payload string
		}{
			{
				name:    "parallel_tool_calls_false_without_tools",
				payload: `{"model":"route-to-anth","parallel_tool_calls":false,"input":"hello"}`,
			},
			{
				name:    "tool_choice_auto_without_tools",
				payload: `{"model":"route-to-anth","tool_choice":"auto","input":"hello"}`,
			},
			{
				name:    "empty_tools_and_tool_choice_required",
				payload: `{"model":"route-to-anth","tools":[],"tool_choice":"required","input":"hello"}`,
			},
		}
		for _, tc := range subCases {
			t.Run(tc.name, func(t *testing.T) {
				anthMu.Lock()
				before := len(*anthCap)
				anthMu.Unlock()

				status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/responses", tc.payload, map[string]string{
					"Authorization": "Bearer " + e2eClientAccessKey,
				})
				if status != http.StatusOK {
					t.Fatalf("status=%d body=%s", status, string(body))
				}
				anthMu.Lock()
				req := (*anthCap)[before]
				anthMu.Unlock()
				if _, hasTC := req.Body["tool_choice"]; hasTC {
					t.Fatalf("Anthropic upstream must not receive tool_choice without tools; body=%s", string(req.RawBody))
				}
			})
		}
	})

	t.Run("F3_OpenAI_Chat_to_Anthropic_tool_choice_and_web_search_ordering", func(t *testing.T) {
		// 无 tools 时 parallel_tool_calls: false 与 tool_choice: "required" 均不得下发 tool_choice
		for _, tc := range []struct {
			name            string
			payload         string
			expectTools     bool
			expectToolChoice bool
		}{
			{
				name:             "no_tools_with_parallel_tool_calls_false",
				payload:          `{"model":"route-to-anth","parallel_tool_calls":false,"messages":[{"role":"user","content":"hi"}]}`,
				expectTools:      false,
				expectToolChoice: false,
			},
			{
				name:             "no_tools_with_tool_choice_required",
				payload:          `{"model":"route-to-anth","tool_choice":"required","messages":[{"role":"user","content":"hi"}]}`,
				expectTools:      false,
				expectToolChoice: false,
			},
			{
				name:             "web_search_options_creates_tools_before_tool_choice",
				payload:          `{"model":"route-to-anth","web_search_options":{},"tool_choice":"auto","messages":[{"role":"user","content":"search news"}]}`,
				expectTools:      true,
				expectToolChoice: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				anthMu.Lock()
				before := len(*anthCap)
				anthMu.Unlock()

				status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/chat/completions", tc.payload, map[string]string{
					"Authorization": "Bearer " + e2eClientAccessKey,
				})
				if status != http.StatusOK {
					t.Fatalf("status=%d body=%s", status, string(body))
				}
				anthMu.Lock()
				req := (*anthCap)[before]
				anthMu.Unlock()

				toolsArr, hasTools := req.Body["tools"].([]any)
				if tc.expectTools && (!hasTools || len(toolsArr) == 0) {
					t.Fatalf("expected web_search tool in Anthropic payload; got=%s", string(req.RawBody))
				}
				if !tc.expectTools && hasTools && len(toolsArr) > 0 {
					t.Fatalf("expected no tools in Anthropic payload; got=%s", string(req.RawBody))
				}
				_, hasTC := req.Body["tool_choice"]
				if hasTC != tc.expectToolChoice {
					t.Fatalf("tool_choice presence=%v want=%v; body=%s", hasTC, tc.expectToolChoice, string(req.RawBody))
				}
			})
		}
	})

	t.Run("F4_Anthropic_server_tools_to_OpenAI_Chat_and_Responses", func(t *testing.T) {
		// 1. 混合自定义工具 + 支持/不支持的 Claude 服务端工具 (含 web_search_20260209 + allowed_domains) -> Responses 上游 (T1-F4-01/03/05)
		respMu.Lock()
		beforeResp := len(*respCap)
		respMu.Unlock()

		mixedPayload := `{
			"model": "route-to-resp",
			"max_tokens": 128,
			"tools": [
				{"type": "web_search_20260209", "name": "web_search", "allowed_domains": ["example.com", "docs.anthropic.com"]},
				{"type": "code_execution_20250522", "name": "code_execution"},
				{"type": "text_editor_20250124", "name": "str_replace_editor"},
				{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"},
				{"name": "get_weather", "description": "Get weather", "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}}
			],
			"tool_choice": {"type": "auto"},
			"messages": [{"role": "user", "content": "check weather"}]
		}`
		status, respBody := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/messages", mixedPayload, map[string]string{
			"x-api-key": e2eClientAccessKey,
		})
		if status != http.StatusOK {
			t.Fatalf("Anthropic->Responses failed status=%d body=%s", status, string(respBody))
		}
		respMu.Lock()
		respReq := (*respCap)[beforeResp]
		respMu.Unlock()

		toolsSlice, _ := respReq.Body["tools"].([]any)
		var sawWebSearch, sawAllowedDomains, sawGetWeather bool
		for _, item := range toolsSlice {
			tm, _ := item.(map[string]any)
			typ, _ := tm["type"].(string)
			name, _ := tm["name"].(string)
			if typ == "web_search" {
				sawWebSearch = true
				if filters, ok := tm["filters"].(map[string]any); ok {
					if domains, ok := filters["allowed_domains"].([]any); ok && len(domains) == 2 &&
						domains[0] == "example.com" && domains[1] == "docs.anthropic.com" {
						sawAllowedDomains = true
					}
				}
			}
			if typ == "function" && name == "get_weather" {
				sawGetWeather = true
			}
			if name == "code_execution" || name == "str_replace_editor" || name == "tool_search_tool_regex" {
				t.Fatalf("unsupported Anthropic server tool %q leaked as %q into Responses payload: %s", name, typ, string(respReq.RawBody))
			}
		}
		if !sawWebSearch || !sawAllowedDomains || !sawGetWeather {
			t.Fatalf("expected web_search with filters.allowed_domains + get_weather in Responses tools, got=%s", string(respReq.RawBody))
		}

		// 1b. T2-F4-02: 混合工具（保留 get_weather + 过滤 str_replace_editor）且 tool_choice 显式强指被过滤内置工具 -> 拒绝转换不静默篡改
		for _, tc := range []struct {
			name   string
			model  string
			capPtr *[]capturedUpstreamReq
			muPtr  *sync.Mutex
			isOAI  bool
		}{
			{name: "T2_F4_02_responses_rejects_forced_filtered_tool_choice", model: "route-to-resp", capPtr: respCap, muPtr: respMu, isOAI: false},
			{name: "T2_F4_02_openai_rejects_forced_filtered_tool_choice", model: "route-to-oai", capPtr: oaiCap, muPtr: oaiMu, isOAI: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tc.muPtr.Lock()
				before := len(*tc.capPtr)
				tc.muPtr.Unlock()

				mixedTargetedPayload := fmt.Sprintf(`{
					"model": %q,
					"max_tokens": 128,
					"tools": [
						{"type": "text_editor_20250124", "name": "str_replace_editor"},
						{"name": "get_weather", "description": "Get weather", "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}}
					],
					"tool_choice": {"type": "tool", "name": "str_replace_editor"},
					"messages": [{"role": "user", "content": "edit or check"}]
				}`, tc.model)
				st, rb := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/messages", mixedTargetedPayload, map[string]string{
					"x-api-key": e2eClientAccessKey,
				})
				if st == http.StatusOK {
					t.Fatalf("expected forced filtered builtin tool_choice to be rejected, got 200 body=%s", string(rb))
				}
				tc.muPtr.Lock()
				after := len(*tc.capPtr)
				tc.muPtr.Unlock()
				if after != before {
					t.Fatalf("expected upstream not to be called when forced builtin tool is unsupported, got %d new calls", after-before)
				}
			})
		}

		// 2. 全量仅为不支持的专用服务端工具 + tool_choice=auto -> OpenAI Chat 上游应安全过滤并清理孤立 tool_choice
		oaiMu.Lock()
		beforeOAI := len(*oaiCap)
		oaiMu.Unlock()

		onlyUnsupportedPayload := `{
			"model": "route-to-oai",
			"max_tokens": 128,
			"tools": [
				{"type": "code_execution_20250522", "name": "code_execution"},
				{"type": "tool_search_tool_regex_20251119", "name": "tool_search_tool_regex"}
			],
			"tool_choice": {"type": "auto"},
			"messages": [{"role": "user", "content": "run code"}]
		}`
		status, oaiBody := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/messages", onlyUnsupportedPayload, map[string]string{
			"x-api-key": e2eClientAccessKey,
		})
		if status != http.StatusOK {
			t.Fatalf("Anthropic->OpenAI failed status=%d body=%s", status, string(oaiBody))
		}
		oaiMu.Lock()
		oaiReq := (*oaiCap)[beforeOAI]
		oaiMu.Unlock()

		if tools, has := oaiReq.Body["tools"].([]any); has && len(tools) > 0 {
			for _, item := range tools {
				tm, _ := item.(map[string]any)
				fn, _ := tm["function"].(map[string]any)
				fname, _ := fn["name"].(string)
				if fname == "code_execution" || fname == "tool_search_tool_regex" {
					t.Fatalf("unsupported Anthropic server tool %q converted to OpenAI function: %s", fname, string(oaiReq.RawBody))
				}
			}
		}
		if _, hasTC := oaiReq.Body["tool_choice"]; hasTC {
			if tools, _ := oaiReq.Body["tools"].([]any); len(tools) == 0 {
				t.Fatalf("orphaned tool_choice remained after server tools were filtered: %s", string(oaiReq.RawBody))
			}
		}
	})

	// 验证 F12 日志记录落盘且无密钥泄漏（精确校验各关键事件 msg）
	rawLines, entries := readAitoolLogLines(t, h.logDir)
	assertNoSecretLeakInLogs(t, rawLines, e2eClientAccessKey, "up-secret-s-anth", "up-secret-s-oai", "up-secret-s-resp")
	requiredF12Msgs := map[string]bool{
		"a2r suppressed tool_choice without tools":                    false,
		"a2r mapped anthropic builtin tool":                           false,
		"a2r filtered unsupported anthropic builtin tool":             false,
		"a2r rejected tool_choice forcing filtered builtin tool":      false,
		"openaianthropic suppressed tool_choice without tools":        false,
		"openaianthropic mapped web_search_options to anthropic tool": false,
		"openaianthropic filtered unsupported anthropic builtin tool": false,
		"openaianthropic omitted tool_choice after tool filtering":    false,
		"openaianthropic rejected tool_choice forcing filtered builtin tool": false,
	}
	for _, e := range entries {
		msg, _ := e["msg"].(string)
		if _, wanted := requiredF12Msgs[msg]; wanted {
			requiredF12Msgs[msg] = true
		}
	}
	for msg, seen := range requiredF12Msgs {
		if !seen {
			t.Fatalf("expected exact F12 log msg %q in aitool.log; lines=%s", msg, strings.Join(rawLines, "\n"))
		}
	}
}

// ============================================================================
// Test 3: F5 + F6 + F11 + F12 — WorkBuddy 特征兜底与 tool_choice:"none" 清理
// ============================================================================

func TestE2E_F5_F6_F11_WorkBuddyChannelFallbackAndToolCleanup(t *testing.T) {
	h := newE2EHarness(t)

	wbUp, wbCap, wbMu := newMockUpstream(t, "OpenAI")
	normalUp, normCap, normMu := newMockUpstream(t, "OpenAI")
	h.mountVirtualHost(t, "api.workbuddy.ai", wbUp)
	h.mountVirtualHost(t, "api.codebuddy.cn", wbUp)

	// 1. 显式 WorkBuddy 预设站点
	h.seedSiteAndRoute(t, siteSeed{
		ID:              "s-wb-explicit",
		BaseURL:         wbUp.URL,
		Protocol:        "OpenAI",
		ClientEmulation: domain.EmulationWorkBuddy,
	}, "wb-explicit", "deepseek-chat", 1)

	// 2. F6 兜底站点 (T1-F6-01)：ClientEmulation="None"（无 X-AITool-Rewrite-Channel），真实域名 BaseURL 含 workbuddy.ai，由 RoundTripper 路由至 wbUp
	h.seedSiteAndRoute(t, siteSeed{
		ID:              "s-wb-ai-url",
		BaseURL:         "https://api.workbuddy.ai/v1",
		Protocol:        "OpenAI",
		ClientEmulation: domain.EmulationNone,
		ExtraHeaders:    `{"X-AITool-Force-Stream":"true"}`,
	}, "wb-fallback-ai-url", "deepseek-chat", 1)

	// 3. F6 兜底站点 (T1-F6-02)：ClientEmulation="None"，真实域名 BaseURL 含 codebuddy.cn，由 RoundTripper 路由至 wbUp
	h.seedSiteAndRoute(t, siteSeed{
		ID:              "s-wb-cn-url",
		BaseURL:         "https://api.codebuddy.cn/v1",
		Protocol:        "OpenAI",
		ClientEmulation: domain.EmulationNone,
		ExtraHeaders:    `{"X-AITool-Force-Stream":"true"}`,
	}, "wb-fallback-cn-url", "deepseek-chat", 1)

	// 4. F6 兜底站点 (T1-F6-03/05)：ClientEmulation="None"，由站点 ExtraHeaders 配置的 User-Agent / X-IDE-Type / X-CodeBuddy-Request 特征头触发 CN 兜底（注：bridge.go 不透传入站客户端的这些头）
	h.seedSiteAndRoute(t, siteSeed{
		ID:              "s-wb-cn-hdr",
		BaseURL:         wbUp.URL,
		Protocol:        "OpenAI",
		ClientEmulation: domain.EmulationNone,
		ExtraHeaders:    `{"X-AITool-Force-Stream":"true","User-Agent":"WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0","X-IDE-Type":"WorkBuddy","X-CodeBuddy-Request":"1"}`,
	}, "wb-fallback-cn-hdr", "deepseek-chat", 1)

	// 5. 普通非 WorkBuddy OpenAI 站点（阴性对照，不应误触发）
	h.seedSiteAndRoute(t, siteSeed{
		ID:              "s-oai-plain",
		BaseURL:         normalUp.URL,
		Protocol:        "OpenAI",
		ClientEmulation: domain.EmulationNone,
	}, "plain-oai", "gpt-4o", 1)

	assertNonNilBody := func(t *testing.T, req capturedUpstreamReq) {
		t.Helper()
		if req.Body == nil {
			t.Fatalf("expected decoded non-nil upstream JSON body (check gzip decompression), raw=%q", string(req.RawBody))
		}
	}

	t.Run("F5_explicit_WorkBuddy_tool_choice_none_deletes_parallel_tool_calls", func(t *testing.T) {
		wbMu.Lock()
		before := len(*wbCap)
		wbMu.Unlock()

		payload := `{
			"model": "wb-explicit",
			"max_completion_tokens": 1024,
			"tool_choice": "none",
			"parallel_tool_calls": true,
			"tools": [{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],
			"messages": [{"role":"user","content":"just reply hello"}]
		}`
		status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/chat/completions", payload, map[string]string{
			"Authorization": "Bearer " + e2eClientAccessKey,
		})
		if status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, string(body))
		}
		wbMu.Lock()
		req := (*wbCap)[before]
		wbMu.Unlock()
		assertNonNilBody(t, req)

		for _, forbidden := range []string{"tool_choice", "tools", "functions", "parallel_tool_calls"} {
			if _, exists := req.Body[forbidden]; exists {
				t.Fatalf("WorkBuddy must delete %q when tool_choice=none; body=%s", forbidden, string(req.RawBody))
			}
		}
		if _, hasMaxTokens := req.Body["max_tokens"]; !hasMaxTokens {
			t.Fatalf("expected max_completion_tokens converted to max_tokens; body=%s", string(req.RawBody))
		}
	})

	t.Run("F5_object_tool_choice_none_deletes_parallel_tool_calls", func(t *testing.T) {
		wbMu.Lock()
		before := len(*wbCap)
		wbMu.Unlock()

		payload := `{
			"model": "wb-explicit",
			"tool_choice": {"type":"none"},
			"parallel_tool_calls": false,
			"tools": [{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],
			"messages": [{"role":"user","content":"hello"}]
		}`
		status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/chat/completions", payload, map[string]string{
			"Authorization": "Bearer " + e2eClientAccessKey,
		})
		if status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, string(body))
		}
		wbMu.Lock()
		req := (*wbCap)[before]
		wbMu.Unlock()
		assertNonNilBody(t, req)

		for _, forbidden := range []string{"tool_choice", "tools", "functions", "parallel_tool_calls"} {
			if _, exists := req.Body[forbidden]; exists {
				t.Fatalf("WorkBuddy must delete %q on object tool_choice=none; body=%s", forbidden, string(req.RawBody))
			}
		}
	})

	t.Run("F6_F5_fallback_workbuddy_ai_by_target_url", func(t *testing.T) {
		wbMu.Lock()
		before := len(*wbCap)
		wbMu.Unlock()

		payload := `{
			"model": "wb-fallback-ai-url",
			"tool_choice": "none",
			"parallel_tool_calls": true,
			"tools": [{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}],
			"messages": [{"role":"user","content":"hello global"}]
		}`
		status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/chat/completions", payload, map[string]string{
			"Authorization": "Bearer " + e2eClientAccessKey,
		})
		if status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, string(body))
		}
		wbMu.Lock()
		req := (*wbCap)[before]
		wbMu.Unlock()
		assertNonNilBody(t, req)

		for _, forbidden := range []string{"tool_choice", "tools", "functions", "parallel_tool_calls"} {
			if _, exists := req.Body[forbidden]; exists {
				t.Fatalf("fallback WorkBuddy AI must strip %q; body=%s", forbidden, string(req.RawBody))
			}
		}
		extraVars, _ := req.Body["extra_vars"].(map[string]any)
		if extraVars == nil || extraVars["growthEvent"] == nil {
			t.Fatalf("expected workbuddy-ai fallback to inject extra_vars.growthEvent; body=%s", string(req.RawBody))
		}
	})

	t.Run("F6_F5_fallback_workbuddy_cn_by_target_url", func(t *testing.T) {
		wbMu.Lock()
		before := len(*wbCap)
		wbMu.Unlock()

		payload := `{
			"model": "wb-fallback-cn-url",
			"tool_choice": "none",
			"parallel_tool_calls": true,
			"tools": [{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}],
			"messages": [{"role":"user","content":"hello codebuddy cn"}]
		}`
		status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/chat/completions", payload, map[string]string{
			"Authorization": "Bearer " + e2eClientAccessKey,
		})
		if status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, string(body))
		}
		wbMu.Lock()
		req := (*wbCap)[before]
		wbMu.Unlock()
		assertNonNilBody(t, req)

		for _, forbidden := range []string{"tool_choice", "tools", "functions", "parallel_tool_calls"} {
			if _, exists := req.Body[forbidden]; exists {
				t.Fatalf("fallback WorkBuddy CN (TargetBaseURL) must strip %q; body=%s", forbidden, string(req.RawBody))
			}
		}
		if _, hasGrowth := req.Body["extra_vars"]; hasGrowth {
			t.Fatalf("codebuddy.cn CN fallback should not inject global growthEvent; body=%s", string(req.RawBody))
		}
	})

	t.Run("F6_F5_fallback_workbuddy_cn_by_site_extra_headers", func(t *testing.T) {
		wbMu.Lock()
		before := len(*wbCap)
		wbMu.Unlock()

		payload := `{
			"model": "wb-fallback-cn-hdr",
			"tool_choice": "none",
			"parallel_tool_calls": true,
			"tools": [{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}],
			"messages": [{"role":"user","content":"hello cn"}]
		}`
		status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/chat/completions", payload, map[string]string{
			"Authorization": "Bearer " + e2eClientAccessKey,
		})
		if status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, string(body))
		}
		wbMu.Lock()
		req := (*wbCap)[before]
		wbMu.Unlock()
		assertNonNilBody(t, req)

		for _, forbidden := range []string{"tool_choice", "tools", "functions", "parallel_tool_calls"} {
			if _, exists := req.Body[forbidden]; exists {
				t.Fatalf("fallback WorkBuddy CN must strip %q; body=%s", forbidden, string(req.RawBody))
			}
		}
	})

	t.Run("F6_forwarder_direct_fallback_logs_proxy_forward_event", func(t *testing.T) {
		wbMu.Lock()
		before := len(*wbCap)
		wbMu.Unlock()

		res := h.forwarder.Forward(context.Background(), &proxycore.ForwardRequest{
			TargetBaseURL:    "https://api.workbuddy.ai/v1",
			EndpointPathMode: "standard-root",
			TargetPath:       "chat/completions",
			TargetAPIKey:     "up-secret-direct-wb",
			ProtocolType:     "OpenAI",
			TargetModelName:  "deepseek-chat",
			RequestBody: []byte(`{
				"model": "deepseek-chat",
				"tool_choice": "none",
				"parallel_tool_calls": true,
				"tools": [{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}],
				"messages": [{"role":"user","content":"direct forward fallback"}]
			}`),
			ForwardHeaders: http.Header{
				"X-AITool-Force-Stream": []string{"true"},
			},
		})
		if !res.Success || res.StatusCode != http.StatusOK {
			t.Fatalf("direct Forwarder fallback failed: status=%d err=%s body=%s", res.StatusCode, res.ErrorMessage, string(res.Body))
		}
		wbMu.Lock()
		req := (*wbCap)[before]
		wbMu.Unlock()
		assertNonNilBody(t, req)
		for _, forbidden := range []string{"tool_choice", "tools", "functions", "parallel_tool_calls"} {
			if _, exists := req.Body[forbidden]; exists {
				t.Fatalf("direct Forwarder WorkBuddy fallback must strip %q; body=%s", forbidden, string(req.RawBody))
			}
		}
	})

	t.Run("F6_negative_non_workbuddy_site_untouched", func(t *testing.T) {
		normMu.Lock()
		before := len(*normCap)
		normMu.Unlock()

		payload := `{
			"model": "plain-oai",
			"tool_choice": "none",
			"parallel_tool_calls": true,
			"tools": [{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}],
			"messages": [{"role":"user","content":"normal openai"}]
		}`
		status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/chat/completions", payload, map[string]string{
			"Authorization": "Bearer " + e2eClientAccessKey,
			"User-Agent":    "curl/8.0.1",
		})
		if status != http.StatusOK {
			t.Fatalf("status=%d body=%s", status, string(body))
		}
		normMu.Lock()
		req := (*normCap)[before]
		normMu.Unlock()
		assertNonNilBody(t, req)

		if _, exists := req.Body["parallel_tool_calls"]; !exists {
			t.Fatalf("plain OpenAI site must NOT trigger WorkBuddy cleanup; body=%s", string(req.RawBody))
		}
	})

	rawLines, entries := readAitoolLogLines(t, h.logDir)
	assertNoSecretLeakInLogs(t, rawLines, e2eClientAccessKey, "up-secret-s-wb-explicit", "up-secret-s-wb-ai-url", "up-secret-s-wb-cn-url", "up-secret-s-wb-cn-hdr", "up-secret-direct-wb")
	var sawHeaderFallbackAI, sawHeaderFallbackCN, sawForwardFallback, sawWBCleanup bool
	for _, e := range entries {
		msg, _ := e["msg"].(string)
		switch msg {
		case "proxy.headers: WorkBuddy 渠道标记缺失，启用特征兜底":
			ch, _ := e["detectedChannel"].(string)
			if ch == "workbuddy-ai" {
				sawHeaderFallbackAI = true
			}
			if ch == "workbuddy" {
				sawHeaderFallbackCN = true
			}
		case "proxy.forward: 触发 WorkBuddy 渠道特征兜底":
			if ch, _ := e["detectedChannel"].(string); ch == "workbuddy-ai" {
				sawForwardFallback = true
			}
		case "workbuddy: cleared tools and parallel_tool_calls for tool_choice=none":
			sawWBCleanup = true
		}
	}
	if !sawHeaderFallbackAI || !sawHeaderFallbackCN || !sawForwardFallback || !sawWBCleanup {
		t.Fatalf("missing exact WorkBuddy R5 logs (hdrAI=%v hdrCN=%v fwdFallback=%v wbCleanup=%v); lines=%s",
			sawHeaderFallbackAI, sawHeaderFallbackCN, sawForwardFallback, sawWBCleanup, strings.Join(rawLines, "\n"))
	}
}

// ============================================================================
// Test 4: F8 + F12 — Gemini / Antigravity 无 tools 时禁发 toolConfig
// ============================================================================

func TestE2E_F8_F12_GeminiNoToolConfigWithoutTools(t *testing.T) {
	h := newE2EHarness(t)

	gemUp, gemCap, gemMu := newMockUpstream(t, "Gemini")
	h.mountVirtualHost(t, "daily-cloudcode-pa.sandbox.googleapis.com", gemUp)

	h.seedSiteAndRoute(t, siteSeed{
		ID:              "s-gem-std",
		BaseURL:         gemUp.URL,
		APIKey:          "up-secret-gem-std",
		Protocol:        "Gemini",
		ClientEmulation: domain.EmulationNone,
	}, "gem-std", "gemini-2.5-pro", 1)
	h.seedSiteAndRoute(t, siteSeed{
		ID:              "s-gem-anti",
		BaseURL:         "https://daily-cloudcode-pa.sandbox.googleapis.com",
		APIKey:          "up-secret-gem-anti",
		Protocol:        "Gemini",
		ManagedSource:   domain.ManagedSourceGoogle,
		ClientEmulation: domain.EmulationAntigravity,
	}, "gem-anti", "gemini-2.5-pro", 1)

	cases := []struct {
		name            string
		endpoint        string
		authHeader      map[string]string
		payload         string
		wantToolConfig  bool
		wantAntigravity bool
	}{
		{
			name:           "anthropic_no_tools_with_tool_choice_auto",
			endpoint:       "/v1/messages",
			authHeader:     map[string]string{"x-api-key": e2eClientAccessKey},
			payload:        `{"model":"gem-std","max_tokens":64,"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"hi"}]}`,
			wantToolConfig: false,
		},
		{
			name:           "openai_no_tools_with_tool_choice_required",
			endpoint:       "/v1/chat/completions",
			authHeader:     map[string]string{"Authorization": "Bearer " + e2eClientAccessKey},
			payload:        `{"model":"gem-std","tool_choice":"required","messages":[{"role":"user","content":"hi"}]}`,
			wantToolConfig: false,
		},
		{
			name:           "responses_no_tools_with_tool_choice_auto",
			endpoint:       "/v1/responses",
			authHeader:     map[string]string{"Authorization": "Bearer " + e2eClientAccessKey},
			payload:        `{"model":"gem-std","tool_choice":"auto","input":"hi"}`,
			wantToolConfig: false,
		},
		{
			name:            "antigravity_managed_no_tools_omits_toolConfig",
			endpoint:        "/v1/messages",
			authHeader:      map[string]string{"x-api-key": e2eClientAccessKey},
			payload:         `{"model":"gem-anti","max_tokens":64,"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"}]}`,
			wantToolConfig:  false,
			wantAntigravity: true,
		},
		{
			name:     "anthropic_with_tools_preserves_toolConfig",
			endpoint: "/v1/messages",
			authHeader: map[string]string{
				"x-api-key": e2eClientAccessKey,
			},
			payload: `{
				"model":"gem-std","max_tokens":64,
				"tools":[{"name":"lookup","description":"lookup","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}],
				"tool_choice":{"type":"any"},
				"messages":[{"role":"user","content":"lookup x"}]
			}`,
			wantToolConfig: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gemMu.Lock()
			before := len(*gemCap)
			gemMu.Unlock()

			status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+tc.endpoint, tc.payload, tc.authHeader)
			if status != http.StatusOK {
				t.Fatalf("status=%d body=%s", status, string(body))
			}

			gemMu.Lock()
			req := (*gemCap)[before]
			gemMu.Unlock()

			inner, _ := req.Body["request"].(map[string]any)
			if inner == nil {
				t.Fatalf("missing Gemini wrapper request object: %s", string(req.RawBody))
			}
			_, hasToolConfig := inner["toolConfig"]
			if hasToolConfig != tc.wantToolConfig {
				t.Fatalf("inner.toolConfig present=%v want=%v; body=%s", hasToolConfig, tc.wantToolConfig, string(req.RawBody))
			}
			if tc.wantAntigravity {
				if ua, _ := req.Body["userAgent"].(string); ua != "antigravity" {
					t.Fatalf("expected Antigravity CLI wrap userAgent='antigravity', got=%q body=%s", ua, string(req.RawBody))
				}
				if _, hasLabels := inner["labels"].(map[string]any); !hasLabels {
					t.Fatalf("expected Antigravity CLI wrap labels in request, got=%s", string(req.RawBody))
				}
			}
		})
	}

	// T2-F8-03: tools: [{"functionDeclarations": []}] + toolConfig -> 清除空 tools 与 toolConfig
	t.Run("T2_F8_03_empty_functionDeclarations_strips_toolConfig", func(t *testing.T) {
		inner := map[string]any{
			"contents":   []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}}},
			"tools":      []any{map[string]any{"functionDeclarations": []any{}}},
			"toolConfig": map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}},
		}
		if err := gemini.NormalizeGeminiInner(inner, "gemini-2.5-pro"); err != nil {
			t.Fatalf("NormalizeGeminiInner failed: %v", err)
		}
		if _, hasTools := inner["tools"]; hasTools {
			t.Fatalf("expected empty functionDeclarations tools deleted, got=%v", inner)
		}
		if _, hasTC := inner["toolConfig"]; hasTC {
			t.Fatalf("expected orphan toolConfig deleted when functionDeclarations is empty, got=%v", inner)
		}
	})

	// T2-F8-05: Antigravity 有有效 tools 且 toolConfig 缺 mode -> 回填 mode: "VALIDATED"
	t.Run("T2_F8_05_antigravity_with_tools_backfills_validated_mode", func(t *testing.T) {
		wrapped, err := gemini.WrapGeminiUpstreamBody(
			[]byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"lookup"}]}],"toolConfig":{"functionCallingConfig":{}}}`),
			"gemini-2.5-pro",
			"proj-e2e",
			true,
		)
		if err != nil {
			t.Fatalf("WrapGeminiUpstreamBody failed: %v", err)
		}
		var env map[string]any
		if err := json.Unmarshal(wrapped, &env); err != nil {
			t.Fatalf("invalid wrapped JSON: %v", err)
		}
		inner, _ := env["request"].(map[string]any)
		tcObj, _ := inner["toolConfig"].(map[string]any)
		fcObj, _ := tcObj["functionCallingConfig"].(map[string]any)
		if mode, _ := fcObj["mode"].(string); mode != "VALIDATED" {
			t.Fatalf("expected Antigravity default toolConfig mode='VALIDATED', got=%v (%s)", fcObj, string(wrapped))
		}
	})

	rawLines, entries := readAitoolLogLines(t, h.logDir)
	assertNoSecretLeakInLogs(t, rawLines, e2eClientAccessKey, "up-secret-gem-std", "up-secret-gem-anti")
	var sawSuppressed, sawRemovedOrphan, sawValidatedMode bool
	for _, e := range entries {
		msg, _ := e["msg"].(string)
		switch msg {
		case "gemini: suppressed toolConfig because tools are empty":
			sawSuppressed = true
		case "gemini: removed orphan toolConfig without tools":
			sawRemovedOrphan = true
		case "gemini: applied default toolConfig mode":
			sawValidatedMode = true
		}
	}
	if !sawSuppressed || !sawRemovedOrphan || !sawValidatedMode {
		t.Fatalf("expected exact Gemini R5 logs (suppressed=%v removed=%v validated=%v); lines=%s",
			sawSuppressed, sawRemovedOrphan, sawValidatedMode, strings.Join(rawLines, "\n"))
	}
}

// ============================================================================
// Test 5: F9 + F11 — 模型库一键预设、自定义 Key 保留、三层优先级与日志审计
// ============================================================================

func TestE2E_F9_F11_ModelLibraryOneClickPresetAndPrecedence(t *testing.T) {
	h := newE2EHarness(t)

	// 1. 创建自定义 HeaderProfile ("MyCustomClaude")
	customHeadersJSON := `{"User-Agent":"my-custom-claude/1.0","X-Profile-Origin":"custom-profile","anthropic-beta":"custom-profile-beta-2026"}`
	if _, err := h.catalog.Create(headerprofile.Profile{
		Key:         "MyCustomClaude",
		Name:        "My Custom Claude",
		HeadersJson: &customHeadersJSON,
		IsBuiltIn:   false,
		IsEnabled:   true,
		SortOrder:   100,
	}); err != nil {
		t.Fatalf("catalog.Create custom profile: %v", err)
	}

	// 2. 通过 Admin API 创建两个模型（验证保留自定义 Key 并拿回 string GUID）
	st, rawCreate1 := doHTTPJSON(t, http.MethodPost, h.server.URL+"/api/admin/models", `{
		"modelName": "claude-sonnet-4-5",
		"displayName": "Claude Sonnet 4.5",
		"clientEmulation": "MyCustomClaude",
		"extraHeadersJson": "{\"X-Model-Layer\":\"m-initial\",\"X-Layer-Winner\":\"model\"}"
	}`, nil)
	if st != http.StatusOK {
		t.Fatalf("createModel 1 failed status=%d body=%s", st, string(rawCreate1))
	}
	var createResp1 struct {
		Success bool              `json:"success"`
		Data    map[string]string `json:"data"`
	}
	if err := json.Unmarshal(rawCreate1, &createResp1); err != nil || !createResp1.Success || createResp1.Data["id"] == "" {
		t.Fatalf("unexpected createModel 1 response: %s", string(rawCreate1))
	}
	modelID1 := createResp1.Data["id"]

	// 验证 M2 "default" 历史哨兵归一化为 None（不当作自定义 Key 保留），同时自定义 Key 原样保留
	if got := metadata.NormalizeEmulationPreservingCustom("default"); got != domain.EmulationNone {
		t.Fatalf("NormalizeEmulationPreservingCustom(\"default\") = %q, want %q", got, domain.EmulationNone)
	}
	if got := proxycore.ResolveEffectivePreset("Default", "Anthropic", ""); got != domain.EmulationNone {
		t.Fatalf("ResolveEffectivePreset(\"Default\") = %q, want %q", got, domain.EmulationNone)
	}
	if got := proxycore.ResolveEffectivePreset("MyCustomClaude", "Anthropic", ""); got != "MyCustomClaude" {
		t.Fatalf("ResolveEffectivePreset(\"MyCustomClaude\") = %q, want MyCustomClaude", got)
	}

	st, rawCreate2 := doHTTPJSON(t, http.MethodPost, h.server.URL+"/api/admin/models", `{
		"modelName": "claude-haiku-4-5",
		"displayName": "Claude Haiku 4.5",
		"clientEmulation": "default",
		"extraHeadersJson": "{\"X-Existing-Model\":\"keep-me\"}"
	}`, nil)
	if st != http.StatusOK {
		t.Fatalf("createModel 2 failed status=%d body=%s", st, string(rawCreate2))
	}
	var createResp2 struct {
		Success bool              `json:"success"`
		Data    map[string]string `json:"data"`
	}
	_ = json.Unmarshal(rawCreate2, &createResp2)
	modelID2 := createResp2.Data["id"]

	// 3. GET /api/admin/models 返回 clientEmulation & extraHeadersJson，且 id 为 string GUID
	st, rawList := doHTTPJSON(t, http.MethodGet, h.server.URL+"/api/admin/models", "", nil)
	if st != http.StatusOK {
		t.Fatalf("listModels failed status=%d body=%s", st, string(rawList))
	}
	var listEnv struct {
		Success bool `json:"success"`
		Data    struct {
			VendorGroups []struct {
				VendorName string `json:"vendorName"`
				Models     []struct {
					ID               string `json:"id"`
					ModelName        string `json:"modelName"`
					ClientEmulation  string `json:"clientEmulation"`
					ExtraHeadersJson string `json:"extraHeadersJson"`
				} `json:"models"`
			} `json:"vendorGroups"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawList, &listEnv); err != nil || !listEnv.Success {
		t.Fatalf("unmarshal listModels: %v; body=%s", err, string(rawList))
	}
	var foundModel1, foundModel2 bool
	for _, g := range listEnv.Data.VendorGroups {
		for _, m := range g.Models {
			if m.ID == modelID1 {
				foundModel1 = true
				if m.ClientEmulation != "MyCustomClaude" {
					t.Fatalf("expected listModels to preserve custom clientEmulation=%q, got=%q", "MyCustomClaude", m.ClientEmulation)
				}
				if !strings.Contains(m.ExtraHeadersJson, "X-Model-Layer") {
					t.Fatalf("expected listModels to return extraHeadersJson, got=%q", m.ExtraHeadersJson)
				}
			}
			if m.ID == modelID2 {
				foundModel2 = true
				if m.ClientEmulation != domain.EmulationNone {
					t.Fatalf("expected listModels to normalize 'default' sentinel to %q, got=%q", domain.EmulationNone, m.ClientEmulation)
				}
			}
		}
	}
	if !foundModel1 || !foundModel2 {
		t.Fatalf("expected models in listModels (m1=%v m2=%v): %s", foundModel1, foundModel2, string(rawList))
	}

	// 4. POST /api/admin/models/apply-header-preset：测试错误拦截 + 三种合法模式
	st, rawBadEmpty := doHTTPJSON(t, http.MethodPost, h.server.URL+"/api/admin/models/apply-header-preset",
		`{"modelIds":[],"clientEmulation":"ClaudeCode"}`, nil)
	if st != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty modelIds, got status=%d body=%s", st, string(rawBadEmpty))
	}

	st, rawBadJSON := doHTTPJSON(t, http.MethodPost, h.server.URL+"/api/admin/models/apply-header-preset",
		fmt.Sprintf(`{"modelIds":[%q],"clientEmulation":"ClaudeCode","extraHeadersJson":"{not-json"}`, modelID2), nil)
	if st != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid extraHeadersJson, got status=%d body=%s", st, string(rawBadJSON))
	}

	// T2-F9-03: 不存在的 GUID（含单独 & 混合合法+不存在 GUID）返回 404 且事务回滚零部分提交
	st, rawMissingSingle := doHTTPJSON(t, http.MethodPost, h.server.URL+"/api/admin/models/apply-header-preset",
		`{"modelIds":["99999999-9999-9999-9999-999999999999"],"clientEmulation":"ClaudeCode"}`, nil)
	if st != http.StatusNotFound {
		t.Fatalf("expected 404 on non-existent modelId, got status=%d body=%s", st, string(rawMissingSingle))
	}
	st, rawMissingMixed := doHTTPJSON(t, http.MethodPost, h.server.URL+"/api/admin/models/apply-header-preset",
		fmt.Sprintf(`{"modelIds":[%q,"99999999-9999-9999-9999-999999999999"],"clientEmulation":"ClaudeCode","applyMode":"replace","extraHeadersJson":"{\"X-Should-Rollback\":\"1\"}"}`, modelID1), nil)
	if st != http.StatusNotFound {
		t.Fatalf("expected 404 on mixed valid+non-existent modelIds, got status=%d body=%s", st, string(rawMissingMixed))
	}
	stCheck, rawCheck := doHTTPJSON(t, http.MethodGet, h.server.URL+"/api/admin/models", "", nil)
	if stCheck != http.StatusOK || strings.Contains(string(rawCheck), "X-Should-Rollback") {
		t.Fatalf("expected rollback with zero partial DB mutation on 404, status=%d body=%s", stCheck, string(rawCheck))
	}

	// replace_emulation_merge_headers：批量应用（含自定义 Key）并保留已有 model extraHeaders
	applyPayload := fmt.Sprintf(`{
		"modelIds": [%q, %q],
		"clientEmulation": "MyCustomClaude",
		"extraHeadersJson": "{\"X-Preset-Applied\":\"yes\",\"X-Layer-Winner\":\"model-updated\"}",
		"applyMode": "replace_emulation_merge_headers"
	}`, modelID1, modelID2)
	st, rawApply := doHTTPJSON(t, http.MethodPost, h.server.URL+"/api/admin/models/apply-header-preset", applyPayload, nil)
	if st != http.StatusOK {
		t.Fatalf("apply-header-preset failed status=%d body=%s", st, string(rawApply))
	}
	var applyEnv struct {
		Success bool `json:"success"`
		Data    struct {
			UpdatedCount int `json:"updatedCount"`
			Items        []struct {
				ID               string `json:"id"`
				ModelName        string `json:"modelName"`
				ClientEmulation  string `json:"clientEmulation"`
				ExtraHeadersJson string `json:"extraHeadersJson"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawApply, &applyEnv); err != nil || !applyEnv.Success {
		t.Fatalf("unmarshal apply-header-preset: %v; body=%s", err, string(rawApply))
	}
	if applyEnv.Data.UpdatedCount != 2 || len(applyEnv.Data.Items) != 2 {
		t.Fatalf("unexpected apply result: %+v", applyEnv.Data)
	}
	for _, it := range applyEnv.Data.Items {
		if it.ClientEmulation != "MyCustomClaude" {
			t.Fatalf("apply-header-preset failed to preserve custom key: %+v", it)
		}
		if it.ID == modelID2 && !strings.Contains(it.ExtraHeadersJson, "X-Existing-Model") {
			t.Fatalf("merge_headers should retain X-Existing-Model on model2, got=%s", it.ExtraHeadersJson)
		}
	}

	// replace 模式覆盖 extraHeadersJson
	replacePayload := fmt.Sprintf(`{
		"modelIds": [%q],
		"clientEmulation": "ClaudeCode",
		"extraHeadersJson": "{\"X-Replaced-Only\":\"1\"}",
		"applyMode": "replace"
	}`, modelID2)
	st, rawReplace := doHTTPJSON(t, http.MethodPost, h.server.URL+"/api/admin/models/apply-header-preset", replacePayload, nil)
	if st != http.StatusOK || strings.Contains(string(rawReplace), "X-Existing-Model") || !strings.Contains(string(rawReplace), "X-Replaced-Only") {
		t.Fatalf("applyMode=replace failed status=%d body=%s", st, string(rawReplace))
	}

	// merge_headers 模式：合并新增头并保留已有模型 ClientEmulation（ClaudeCode）与已有头（X-Replaced-Only）
	mergeOnlyPayload := fmt.Sprintf(`{
		"modelIds": [%q],
		"clientEmulation": "ClaudeCode",
		"extraHeadersJson": "{\"X-Merged-Extra\":\"2\"}",
		"applyMode": "merge_headers"
	}`, modelID2)
	st, rawMergeOnly := doHTTPJSON(t, http.MethodPost, h.server.URL+"/api/admin/models/apply-header-preset", mergeOnlyPayload, nil)
	if st != http.StatusOK || !strings.Contains(string(rawMergeOnly), "X-Replaced-Only") || !strings.Contains(string(rawMergeOnly), "X-Merged-Extra") {
		t.Fatalf("applyMode=merge_headers failed status=%d body=%s", st, string(rawMergeOnly))
	}

	// 5. 挂载站点 + SiteModelMapping + 路由，验证三层头优先级 Sites -> ModelLibraryItems -> SiteModelMappings 实际生效到上游
	anthUp, anthCap, anthMu := newMockUpstream(t, "Anthropic")
	h.seedSiteAndRoute(t, siteSeed{
		ID:              "site-3layer",
		BaseURL:         anthUp.URL,
		APIKey:          "up-secret-3layer",
		Protocol:        "Anthropic",
		ClientEmulation: domain.EmulationNone,
		ExtraHeaders:    `{"X-Site-Only":"site","X-Layer-Winner":"site"}`,
	}, "claude-sonnet-4-5", "claude-sonnet-4-5", 1)

	if _, err := h.backend.Writer().Exec(`
		INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation, ExtraHeadersJson)
		VALUES ('map-3layer-1', 'site-3layer', ?, 'claude-sonnet-4-5', 'manual', 0, 1, 'None', ?)
	`, modelID1, `{"X-Mapping-Only":"mapping","X-Layer-Winner":"mapping"}`); err != nil {
		t.Fatalf("insert SiteModelMappings: %v", err)
	}
	h.cache.Invalidate()

	anthMu.Lock()
	before := len(*anthCap)
	anthMu.Unlock()

	st, proxyResp := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/messages",
		`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{
			"x-api-key":         e2eClientAccessKey,
			"anthropic-version": "2023-06-01",
			"anthropic-beta":    "client-extra-beta-2026",
		})
	if st != http.StatusOK {
		t.Fatalf("3-layer proxy call failed status=%d body=%s", st, string(proxyResp))
	}

	anthMu.Lock()
	upReq := (*anthCap)[before]
	anthMu.Unlock()

	if got := upReq.Headers.Get("X-Profile-Origin"); got != "custom-profile" {
		t.Fatalf("custom profile MyCustomClaude not applied! X-Profile-Origin=%q", got)
	}
	if got := upReq.Headers.Get("X-Site-Only"); got != "site" {
		t.Fatalf("expected Site layer header X-Site-Only=site, got=%q", got)
	}
	if got := upReq.Headers.Get("X-Preset-Applied"); got != "yes" {
		t.Fatalf("expected Model layer header X-Preset-Applied=yes, got=%q", got)
	}
	if got := upReq.Headers.Get("X-Mapping-Only"); got != "mapping" {
		t.Fatalf("expected Mapping layer header X-Mapping-Only=mapping, got=%q", got)
	}
	if got := upReq.Headers.Get("X-Layer-Winner"); got != "mapping" {
		t.Fatalf("expected SiteModelMapping layer to win X-Layer-Winner=mapping, got=%q", got)
	}
	if beta := upReq.Headers.Get("anthropic-beta"); !strings.Contains(beta, "custom-profile-beta-2026") || !strings.Contains(beta, "client-extra-beta-2026") {
		t.Fatalf("expected merged custom profile + client anthropic-beta, got=%q", beta)
	}

	// 验证映射层写入历史哨兵 "default" 时通过 Admin API 归一化为 None 并正确回退模型层 MyCustomClaude
	st, rawMapUpdate := doHTTPJSON(t, http.MethodPut, h.server.URL+"/api/admin/models/mappings/map-3layer-1", `{
		"clientEmulation": "default",
		"extraHeadersJson": "{\"X-Mapping-Only\":\"mapping\",\"X-Layer-Winner\":\"mapping\"}"
	}`, nil)
	if st != http.StatusOK {
		t.Fatalf("updateModelMapping with default sentinel failed status=%d body=%s", st, string(rawMapUpdate))
	}
	if !strings.Contains(string(rawMapUpdate), `"clientEmulation":"None"`) {
		t.Fatalf("expected updateModelMapping to normalize 'default' sentinel to None, got=%s", string(rawMapUpdate))
	}
	anthMu.Lock()
	beforeDefaultSentinel := len(*anthCap)
	anthMu.Unlock()
	st, proxyResp2 := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/messages",
		`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi again"}]}`,
		map[string]string{
			"x-api-key":         e2eClientAccessKey,
			"anthropic-version": "2023-06-01",
		})
	if st != http.StatusOK {
		t.Fatalf("3-layer default-sentinel fallback proxy call failed status=%d body=%s", st, string(proxyResp2))
	}
	anthMu.Lock()
	upReq2 := (*anthCap)[beforeDefaultSentinel]
	anthMu.Unlock()
	if got := upReq2.Headers.Get("X-Profile-Origin"); got != "custom-profile" {
		t.Fatalf("expected mapping 'default' sentinel to fall back to model custom profile MyCustomClaude, X-Profile-Origin=%q", got)
	}

	// 6. 审计 aitool.log：精确断言 admin.models: 应用请求头预设 审计日志与关键属性，且无敏感凭据明文
	rawLines, entries := readAitoolLogLines(t, h.logDir)
	assertNoSecretLeakInLogs(t, rawLines, e2eClientAccessKey, "up-secret-3layer")
	var sawPresetAudit bool
	for _, e := range entries {
		msg, _ := e["msg"].(string)
		if msg == "admin.models: 应用请求头预设" {
			cnt, _ := e["updatedCount"].(float64)
			emu, _ := e["clientEmulation"].(string)
			if cnt == 2 && emu == "MyCustomClaude" {
				sawPresetAudit = true
				break
			}
		}
	}
	if !sawPresetAudit {
		t.Fatalf("expected exact 'admin.models: 应用请求头预设' audit log (updatedCount=2, clientEmulation=MyCustomClaude) in aitool.log; lines=%s", strings.Join(rawLines, "\n"))
	}
}

// ============================================================================
// Test 6: F13 (R6) — Codex 基线回归保护
// ============================================================================

func TestE2E_F13_CodexBaselineIntegrityRegression(t *testing.T) {
	h := newE2EHarness(t)

	respUp, respCap, respMu := newMockUpstream(t, "Responses")
	h.mountVirtualHost(t, "chatgpt.com", respUp)

	h.seedSiteAndRoute(t, siteSeed{
		ID:              "site-codex-managed",
		BaseURL:         "https://chatgpt.com/backend-api/codex",
		APIKey:          "up-secret-codex",
		Protocol:        "Responses",
		ManagedSource:   domain.ManagedSourceCodex,
		ClientEmulation: domain.EmulationCodexCli,
	}, "gpt-5.3-codex", "gpt-5.3-codex", 1)

	t.Run("codex_responses_lite_preserves_parallel_tool_calls_false_and_session_id", func(t *testing.T) {
		respMu.Lock()
		before := len(*respCap)
		respMu.Unlock()

		payload := `{
			"model": "gpt-5.3-codex",
			"prompt_cache_key": "cache-session-codex-001",
			"input": [{"type": "message", "role": "user", "content": "check codex"}]
		}`
		status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/responses", payload, map[string]string{
			"Authorization":                          "Bearer " + e2eClientAccessKey,
			"X-OpenAI-Internal-Codex-Responses-Lite": "1",
			"X-Codex-Beta-Features":                  "remote_compaction_v2",
			"X-Client-Request-Id":                    "req-codex-e2e-1",
		})
		if status != http.StatusOK {
			t.Fatalf("Codex Responses failed status=%d body=%s", status, string(body))
		}

		respMu.Lock()
		req := (*respCap)[before]
		respMu.Unlock()

		if got := req.Headers.Get("X-Openai-Internal-Codex-Responses-Lite"); got != "1" {
			t.Fatalf("expected Codex Responses Lite header forwarded, got=%q", got)
		}
		if got := req.Headers.Get("Session-Id"); got != "cache-session-codex-001" {
			t.Fatalf("expected Session-Id == prompt_cache_key, got=%q", got)
		}
		if got := req.Headers.Get("X-Client-Request-Id"); got != "req-codex-e2e-1" {
			t.Fatalf("expected X-Client-Request-Id forwarded, got=%q", got)
		}
		ptc, hasPTC := req.Body["parallel_tool_calls"].(bool)
		if !hasPTC || ptc {
			t.Fatalf("expected parallel_tool_calls=false for CodexResponsesLite, got has=%v val=%v body=%s", hasPTC, ptc, string(req.RawBody))
		}
	})

	t.Run("codex_without_lite_header_does_not_force_parallel_tool_calls_false", func(t *testing.T) {
		respMu.Lock()
		before := len(*respCap)
		respMu.Unlock()

		payload := `{
			"model": "gpt-5.3-codex",
			"prompt_cache_key": "cache-session-codex-002",
			"input": [{"type": "message", "role": "user", "content": "check non-lite"}]
		}`
		status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/responses", payload, map[string]string{
			"Authorization": "Bearer " + e2eClientAccessKey,
		})
		if status != http.StatusOK {
			t.Fatalf("Codex Responses failed status=%d body=%s", status, string(body))
		}

		respMu.Lock()
		req := (*respCap)[before]
		respMu.Unlock()

		if _, hasPTC := req.Body["parallel_tool_calls"]; hasPTC {
			t.Fatalf("did not expect parallel_tool_calls injected without lite header, got=%s", string(req.RawBody))
		}
	})

	t.Run("T1_F13_04_codex_responses_compact_strips_stream_and_preserves_session_id", func(t *testing.T) {
		respMu.Lock()
		before := len(*respCap)
		respMu.Unlock()

		payload := `{
			"model": "gpt-5.3-codex",
			"stream": true,
			"prompt_cache_key": "cache-session-compact-003",
			"input": [{"type": "message", "role": "user", "content": "compact codex session"}]
		}`
		status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/responses/compact", payload, map[string]string{
			"Authorization": "Bearer " + e2eClientAccessKey,
		})
		if status != http.StatusOK || !strings.Contains(string(body), "compaction") {
			t.Fatalf("Codex /v1/responses/compact failed status=%d body=%s", status, string(body))
		}

		respMu.Lock()
		req := (*respCap)[before]
		respMu.Unlock()

		if !strings.HasSuffix(strings.ToLower(req.Path), "/responses/compact") {
			t.Fatalf("expected upstream path ending in /responses/compact, got=%q", req.Path)
		}
		if _, hasStream := req.Body["stream"]; hasStream {
			t.Fatalf("expected Codex compact request to strip stream field, got=%s", string(req.RawBody))
		}
		if got := req.Headers.Get("Session-Id"); got != "cache-session-compact-003" {
			t.Fatalf("expected compact Session-Id == prompt_cache_key, got=%q", got)
		}
	})

	t.Run("T2_F13_03_codex_prompt_cache_key_crlf_rejected_400", func(t *testing.T) {
		payload := `{
			"model": "gpt-5.3-codex",
			"prompt_cache_key": "bad-key\r\nX-Injected: evil",
			"input": [{"type": "message", "role": "user", "content": "crlf test"}]
		}`
		status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/responses", payload, map[string]string{
			"Authorization": "Bearer " + e2eClientAccessKey,
		})
		if status != http.StatusBadRequest {
			t.Fatalf("expected 400 for CRLF prompt_cache_key, got status=%d body=%s", status, string(body))
		}
	})

	rawLines, _ := readAitoolLogLines(t, h.logDir)
	assertNoSecretLeakInLogs(t, rawLines, e2eClientAccessKey, "up-secret-codex")
}

func e2eStrPtr(s string) *string { return &s }
