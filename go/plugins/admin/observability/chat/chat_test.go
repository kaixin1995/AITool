package chat

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/plugins/protocols/composite"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type fakeExecutor struct {
	mu          sync.Mutex
	forwardFn   func(ctx context.Context, req TargetRequest) TargetOutcome
	streamFn    func(ctx context.Context, req TargetRequest) TargetStreamHandle
	seenTargets []string
}

func (f *fakeExecutor) ForwardTarget(ctx context.Context, req TargetRequest) TargetOutcome {
	f.mu.Lock()
	if req.Candidate != nil {
		f.seenTargets = append(f.seenTargets, req.Candidate.SiteId+":"+req.Candidate.SiteKeyId)
	}
	f.mu.Unlock()
	if f.forwardFn != nil {
		return f.forwardFn(ctx, req)
	}
	return TargetOutcome{StatusCode: 500, ErrorMessage: "unconfigured"}
}

func (f *fakeExecutor) OpenTargetStream(ctx context.Context, req TargetRequest) TargetStreamHandle {
	f.mu.Lock()
	if req.Candidate != nil {
		f.seenTargets = append(f.seenTargets, req.Candidate.SiteId+":"+req.Candidate.SiteKeyId)
	}
	f.mu.Unlock()
	if f.streamFn != nil {
		return f.streamFn(ctx, req)
	}
	return TargetStreamHandle{Failed: &TargetOutcome{StatusCode: 500, ErrorMessage: "unconfigured"}}
}

type fakeCircuit struct {
	mu       sync.Mutex
	blocked  map[[16]byte]bool
	okCalls  int
	errCalls int
}

func (c *fakeCircuit) IsBlocked(k [16]byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.blocked[k]
}
func (c *fakeCircuit) Succeed(k [16]byte) {
	c.mu.Lock()
	c.okCalls++
	delete(c.blocked, k)
	c.mu.Unlock()
}
func (c *fakeCircuit) Block(k [16]byte, _, _, _, _ string) {
	c.mu.Lock()
	c.errCalls++
	if c.blocked == nil {
		c.blocked = map[[16]byte]bool{}
	}
	c.blocked[k] = true
	c.mu.Unlock()
}

func setupChatTestDB(t *testing.T) (*sql.DB, *metadata.Cache) {
	t.Helper()
	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "chat.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	db := b.Writer()
	now := domain.NewDbTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local))

	for _, m := range []domain.ModelLibraryItem{
		{Id: "11111111-1111-1111-1111-111111111111", ModelName: "claude-sonnet-4", DisplayName: "claude-sonnet-4", ModelType: "chat", IsEnabled: true, CreatedAt: now},
		{Id: "22222222-2222-2222-2222-222222222222", ModelName: "disabled-model", DisplayName: "disabled-model", ModelType: "chat", IsEnabled: false, CreatedAt: now},
	} {
		if err := storage.Insert(ctx, db, &m); err != nil {
			t.Fatal(err)
		}
	}

	for _, s := range []domain.Site{
		{Id: "aaaa1111-1111-1111-1111-111111111111", Name: "AlphaSite", BaseUrl: "https://a.example", ApiKey: "sk-a-fallback", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true, EndpointPathMode: "standard-root", ClientEmulation: "default", CreatedAt: now},
		{Id: "bbbb1111-1111-1111-1111-111111111111", Name: "BetaSite", BaseUrl: "https://b.example", ApiKey: "sk-b", ProtocolType: "Anthropic", SupportsAnthropic: true, IsEnabled: true, EndpointPathMode: "standard-root", ClientEmulation: "default", CreatedAt: now},
		{Id: "cccc1111-1111-1111-1111-111111111111", Name: "GammaDisabled", BaseUrl: "https://c.example", ApiKey: "sk-c", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: false, EndpointPathMode: "standard-root", ClientEmulation: "default", CreatedAt: now},
	} {
		if err := storage.Insert(ctx, db, &s); err != nil {
			t.Fatal(err)
		}
	}
	for _, sk := range []domain.SiteKey{
		{Id: "1a111111-1111-1111-1111-111111111111", SiteId: "aaaa1111-1111-1111-1111-111111111111", KeyValue: "sk-k1", Priority: 1, IsEnabled: true, CreatedAt: now},
		{Id: "2a222222-1111-1111-1111-111111111111", SiteId: "aaaa1111-1111-1111-1111-111111111111", KeyValue: "sk-k2", Priority: 2, IsEnabled: true, CreatedAt: now},
	} {
		if err := storage.Insert(ctx, db, &sk); err != nil {
			t.Fatal(err)
		}
	}
	for _, mp := range []domain.SiteModelMapping{
		{Id: "a1111111-1111-1111-1111-111111111111", SiteId: "aaaa1111-1111-1111-1111-111111111111", ModelLibraryItemId: "11111111-1111-1111-1111-111111111111", RemoteModelName: "alpha-sonnet", IsEnabled: true, ClientEmulation: "default"},
		{Id: "b2222222-1111-1111-1111-111111111111", SiteId: "bbbb1111-1111-1111-1111-111111111111", ModelLibraryItemId: "11111111-1111-1111-1111-111111111111", RemoteModelName: "claude-sonnet-4", IsEnabled: true, ClientEmulation: "default"},
		{Id: "c3333333-1111-1111-1111-111111111111", SiteId: "cccc1111-1111-1111-1111-111111111111", ModelLibraryItemId: "11111111-1111-1111-1111-111111111111", RemoteModelName: "disabled-sonnet", IsEnabled: true, ClientEmulation: "default"},
	} {
		if err := storage.Insert(ctx, db, &mp); err != nil {
			t.Fatal(err)
		}
	}
	for _, rr := range []domain.ProxyRouteRule{
		{Id: "d1111111-1111-1111-1111-111111111111", ExternalModelName: "claude-sonnet-4", SiteId: "aaaa1111-1111-1111-1111-111111111111", SiteModelName: "alpha-sonnet", UpstreamModelName: "alpha-sonnet", TargetKind: "Site", AvailabilityMode: "AllDay", Priority: 1, IsEnabled: true},
		{Id: "d2222222-1111-1111-1111-111111111111", ExternalModelName: "claude-sonnet-4", SiteId: "bbbb1111-1111-1111-1111-111111111111", SiteModelName: "claude-sonnet-4", UpstreamModelName: "claude-sonnet-4", TargetKind: "Site", AvailabilityMode: "AllDay", Priority: 2, IsEnabled: true},
	} {
		if err := storage.Insert(ctx, db, &rr); err != nil {
			t.Fatal(err)
		}
	}
	return db, metadata.NewCache(b.Reader(), nil)
}

func TestChatModelsTargetsAndFallbackSend(t *testing.T) {
	_, meta := setupChatTestDB(t)
	var logs []*domain.ProxyUsageLog
	exec := &fakeExecutor{
		forwardFn: func(_ context.Context, req TargetRequest) TargetOutcome {
			if req.Candidate.SiteId == "aaaa1111-1111-1111-1111-111111111111" {
				return TargetOutcome{StatusCode: 502, ErrorMessage: "alpha down", TotalDurationMs: 12}
			}
			body := `{"content":[{"type":"thinking","thinking":"deep thought"},{"type":"text","text":"final answer"}]}`
			return TargetOutcome{
				Success:         true,
				StatusCode:      200,
				Body:            []byte(body),
				AdaptedBody:     []byte(body),
				InputTokens:     10,
				CachedTokens:    2,
				OutputTokens:    5,
				TotalDurationMs: 25,
			}
		},
	}
	circ := &fakeCircuit{blocked: map[[16]byte]bool{}}
	p := NewPlugin(Deps{
		Metadata:  meta,
		Executor:  exec,
		Circuit:   circ,
		RecordLog: func(e *domain.ProxyUsageLog) { logs = append(logs, e) },
	})
	r := chi.NewRouter()
	r.Route(AdminChatPrefix, p.Admin().Mount)

	// 1. GET /models & /targets
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminChatPrefix+"/models", nil))
	if w.Code != 200 {
		t.Fatalf("models code = %d body=%s", w.Code, w.Body.String())
	}
	var models []ChatModelItem
	if err := json.Unmarshal(w.Body.Bytes(), &models); err != nil || len(models) != 1 || models[0].AvailableSiteCount != 2 {
		t.Fatalf("unexpected models: %+v err=%v", models, err)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminChatPrefix+"/models/11111111-1111-1111-1111-111111111111/targets", nil))
	var targets []ChatModelTargetItem
	if err := json.Unmarshal(w.Body.Bytes(), &targets); err != nil || len(targets) != 3 {
		t.Fatalf("expected 3 key-expanded targets (2 for Alpha + 1 for Beta), got %+v err=%v", targets, err)
	}

	// 2. Validation 400 on empty message
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminChatPrefix+"/send", strings.NewReader(`{"modelId":"11111111-1111-1111-1111-111111111111","message":""}`)))
	if w.Code != 400 {
		t.Fatalf("expected 400 for blank message, got %d", w.Code)
	}

	// 3. POST /send routes across Alpha keys -> Beta Anthropic and extracts thinking + content
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminChatPrefix+"/send", strings.NewReader(`{"modelId":"11111111-1111-1111-1111-111111111111","message":"hi","enableReasoning":true,"reasoningEffort":"medium"}`)))
	if w.Code != 200 {
		t.Fatalf("send code = %d body=%s", w.Code, w.Body.String())
	}
	var res ChatSendResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.Success || res.Content != "final answer" || res.ReasoningContent != "deep thought" || res.TotalTokens != 17 || len(res.Attempts) != 3 {
		t.Fatalf("unexpected chat result: %+v", res)
	}
	if len(logs) != 3 || logs[2].Status != "success" || logs[0].FallbackTriggered != true || logs[2].IsFinalResult != true {
		t.Fatalf("unexpected usage logs: %+v", logs)
	}
	if circ.errCalls != 2 || circ.okCalls != 1 {
		t.Fatalf("expected circuit block=2 ok=1, got %+v", circ)
	}
}

func TestChatSendStreamNamedSSEEventsAndResponsesBridge(t *testing.T) {
	_, meta := setupChatTestDB(t)
	ssePayload := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_content":"step 1"}}]}`,
		``,
		`data: {"choices":[{"delta":{"content":"hello "}}]}`,
		``,
		`data: {"choices":[{"delta":{"content":"world"}}],"usage":{"prompt_tokens":12,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":2}}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	exec := &fakeExecutor{
		streamFn: func(_ context.Context, req TargetRequest) TargetStreamHandle {
			return TargetStreamHandle{
				ActualProtocol: "OpenAI",
				RequestBody:    req.RawBody,
				Resp: &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(bytes.NewBufferString(ssePayload)),
				},
			}
		},
	}
	p := NewPlugin(Deps{Metadata: meta, Executor: exec})
	r := chi.NewRouter()
	r.Route(AdminChatPrefix, p.Admin().Mount)

	reqBody := `{"modelId":"11111111-1111-1111-1111-111111111111","mappingId":"a1111111-1111-1111-1111-111111111111","message":"stream hi","enableReasoning":true,"enableStreaming":true}`
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminChatPrefix+"/send-stream", strings.NewReader(reqBody)))
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("unexpected content-type: %q", ct)
	}
	out := w.Body.String()
	for _, want := range []string{
		"event: reasoning\n", `"step 1"`,
		"event: token\n", `"hello "`, `"world"`,
		"event: meta\n", `"content":"hello world"`, `"inputTokens":10`, `"cachedTokens":2`, `"outputTokens":4`, `"totalTokens":16`,
		"event: done\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("SSE output missing %q:\n%s", want, out)
		}
	}

	// Verify composite.Registry() StreamSession bridging Responses SSE -> OpenAI chunks cleanly.
	reg := composite.Registry()
	respSSE := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_1","model":"test"}}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"bridged ok"}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":8,"output_tokens":3,"input_tokens_details":{"cached_tokens":1}}}}`,
		``,
	}, "\n")
	var gotTokens strings.Builder
	parsed := consumeUpstreamStream(
		context.Background(),
		&http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(respSSE))},
		"Responses", "test", nil, 10,
		func(clientProto, upstreamProto, model string, raw []byte) StreamSession {
			return reg.NewStreamSession(clientProto, upstreamProto, model, raw)
		},
		func(s string) { gotTokens.WriteString(s) },
		nil,
	)
	if !parsed.Success || gotTokens.String() != "bridged ok" || parsed.OutputTokens != 3 {
		t.Fatalf("unexpected responses bridged stream: %+v tokens=%q", parsed, gotTokens.String())
	}

	// Verify Anthropic SSE without explicit event: header falls back to root["type"].
	anthNoEvent := strings.Join([]string{
		`data: {"type":"message_start","message":{"usage":{"input_tokens":6,"output_tokens":0}}}`,
		``,
		`data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hmm"}}`,
		``,
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"anth ok"}}`,
		``,
		`data: {"type":"message_delta","usage":{"output_tokens":2}}`,
		``,
	}, "\n")
	var anthTok, anthReas strings.Builder
	parsedAnth := consumeUpstreamStream(
		context.Background(),
		&http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(anthNoEvent))},
		"Anthropic", "claude-sonnet-4", nil, 10, nil,
		func(s string) { anthTok.WriteString(s) },
		func(s string) { anthReas.WriteString(s) },
	)
	if !parsedAnth.Success || anthTok.String() != "anth ok" || anthReas.String() != "hmm" || parsedAnth.InputTokens != 6 || parsedAnth.OutputTokens != 2 {
		t.Fatalf("unexpected anthropic no-event stream: %+v tok=%q reas=%q", parsedAnth, anthTok.String(), anthReas.String())
	}
}

type realUpstreamForwarder struct {
	client *http.Client
}

func (r *realUpstreamForwarder) ForwardTarget(ctx context.Context, req TargetRequest) TargetOutcome {
	path := "/v1/chat/completions"
	switch strings.ToLower(req.ActualProtocol) {
	case "anthropic":
		path = "/v1/messages"
	case "responses":
		path = "/v1/responses"
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(req.Candidate.BaseUrl, "/")+path, bytes.NewReader(req.RawBody))
	if err != nil {
		return TargetOutcome{ErrorMessage: err.Error()}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if strings.EqualFold(req.ActualProtocol, "Anthropic") {
		httpReq.Header.Set("x-api-key", req.Candidate.ApiKey)
		httpReq.Header.Set("anthropic-version", "2023-06-01")
	} else {
		httpReq.Header.Set("Authorization", "Bearer "+req.Candidate.ApiKey)
	}
	resp, err := r.client.Do(httpReq)
	if err != nil {
		return TargetOutcome{ErrorMessage: err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return TargetOutcome{
		Success:    resp.StatusCode >= 200 && resp.StatusCode < 300,
		StatusCode: resp.StatusCode,
		Body:       body,
		AdaptedBody: body,
	}
}

func (r *realUpstreamForwarder) OpenTargetStream(ctx context.Context, req TargetRequest) TargetStreamHandle {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(req.Candidate.BaseUrl, "/")+"/v1/chat/completions", bytes.NewReader(req.RawBody))
	if err != nil {
		return TargetStreamHandle{Failed: &TargetOutcome{ErrorMessage: err.Error()}}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+req.Candidate.ApiKey)
	resp, err := r.client.Do(httpReq)
	if err != nil {
		return TargetStreamHandle{Failed: &TargetOutcome{ErrorMessage: err.Error()}}
	}
	return TargetStreamHandle{Resp: resp, ActualProtocol: req.ActualProtocol, RequestBody: req.RawBody}
}

// TestChatLiveUpstreamSmoke 环境开关 AI_TOOL_REAL_UPSTREAM=1 时实测真实测试上游三协议连通性。
func TestChatLiveUpstreamSmoke(t *testing.T) {
	if os.Getenv("AI_TOOL_REAL_UPSTREAM") != "1" {
		t.Skip("set AI_TOOL_REAL_UPSTREAM=1 to run live upstream chat smoke")
	}
	baseURL := strings.TrimSpace(os.Getenv("AI_TOOL_REAL_BASE"))
	apiKey := strings.TrimSpace(os.Getenv("AI_TOOL_REAL_KEY"))
	modelName := strings.TrimSpace(os.Getenv("AI_TOOL_REAL_MODEL"))
	if baseURL == "" || apiKey == "" || modelName == "" {
		t.Fatal("AI_TOOL_REAL_BASE / AI_TOOL_REAL_KEY / AI_TOOL_REAL_MODEL must be set")
	}
	exec := &realUpstreamForwarder{client: &http.Client{Timeout: 30 * time.Second}}
	svc := &Service{Executor: exec}
	cand := &metadata.RouteTarget{
		SiteId:           "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		SiteName:         "LiveSmoke",
		ProtocolType:     "OpenAI",
		BaseUrl:          baseURL,
		EndpointPathMode: "standard-root",
		ApiKey:           apiKey,
		SiteModelName:    modelName,
	}
	raw, _ := BuildChatRequestBody("OpenAI", modelName, "Reply with pong", false, true, "high")
	st, _, busy := svc.forwardStreamTarget(
		context.Background(), "OpenAI", cand, raw,
		ChatSendRequest{Message: "Reply with pong", EnableStreaming: true},
		&domain.SystemRuntimeSettings{ProxyRequestTimeoutSeconds: 30}, "", StreamCallbacks{},
	)
	if busy || !st.Success || strings.TrimSpace(st.Content) == "" {
		t.Fatalf("live chat stream failed: busy=%v res=%+v", busy, st)
	}
}
