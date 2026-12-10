package diagnostics

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/plugins/protocols/composite"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type fakeDiagExec struct {
	calls int
}

func (f *fakeDiagExec) Forward(_ context.Context, clientProto, actualProto string, target *metadata.RouteTarget, rawBody []byte, _ int) (bool, int, []byte, int64, string) {
	f.calls++
	if strings.Contains(target.BaseUrl, "diag.example") {
		if strings.Contains(string(rawBody), "分析代理请求失败原因") {
			return true, 200, []byte(`{"choices":[{"message":{"content":"{\"summary\":\"bad param\",\"rootCause\":\"temperature unsupported\",\"suggestedAction\":\"strip temperature\",\"rules\":[]}"}}]}`), 15, ""
		}
		return true, 200, []byte(`{"choices":[{"message":{"content":"{\"hypothesis\":\"remove bad field\",\"explanation\":\"drop foo\",\"adjustedPayload\":{\"model\":\"test\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}}"}}]}`), 12, ""
	}
	// Test target succeeds on adjusted payload without "bad"
	if strings.Contains(string(rawBody), `"bad"`) {
		return false, 400, []byte(`{"error":"unsupported bad param"}`), 10, "400"
	}
	return true, 200, []byte(`{"id":"ok-1"}`), 18, ""
}

func TestProtocolDiagnosticsAndAiLoop(t *testing.T) {
	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "diag.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	now := domain.NewDbTime(time.Now().Local())
	modelID := "11111111-1111-1111-1111-111111111111"
	siteID := "22222222-2222-2222-2222-222222222222"
	mapID := "33333333-3333-3333-3333-333333333333"
	_ = storage.Insert(ctx, b.Writer(), &domain.ModelLibraryItem{Id: modelID, ModelName: "diag-model", DisplayName: "diag-model", ModelType: "chat", IsEnabled: true, CreatedAt: now})
	_ = storage.Insert(ctx, b.Writer(), &domain.Site{Id: siteID, Name: "DiagSite", BaseUrl: "https://diag.example", ApiKey: "sk-diag", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true, EndpointPathMode: "standard-root", ClientEmulation: "default", CreatedAt: now})
	_ = storage.Insert(ctx, b.Writer(), &domain.SiteModelMapping{Id: mapID, SiteId: siteID, ModelLibraryItemId: modelID, RemoteModelName: "diag-model", IsEnabled: true, ClientEmulation: "default"})
	_, _ = b.Writer().ExecContext(ctx, `UPDATE SystemRuntimeSettings SET DefaultAiTargetMappingId=?, DeveloperFeaturesEnabled=1, DeveloperProtocolDiagnosticsEnabled=1 WHERE Id=1`, mapID)

	exec := &fakeDiagExec{}
	p := NewPlugin(Deps{
		Reader:     b.Reader(),
		Metadata:   metadata.NewCache(b.Reader(), nil),
		Converters: composite.Registry(),
		Executor:   exec,
	})
	r := chi.NewRouter()
	r.Route(AdminPrefix, p.Admin().Mount)

	// 1. Offline protocol diagnostics (OpenAI -> Anthropic + compatibility strip rule)
	diagReq := map[string]any{
		"direction":      "request",
		"sourceProtocol": "OpenAI",
		"targetProtocol": "Anthropic",
		"streaming":      false,
		"modelName":      "claude-sonnet",
		"payload":        `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"extra_bad":1}`,
		"rules":          []map[string]any{{"op": "strip", "target": "extra_bad", "scope": "all"}},
	}
	rb, _ := json.Marshal(diagReq)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/protocol-diagnostics", strings.NewReader(string(rb))))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"rulesApplied":true`) || !strings.Contains(w.Body.String(), `"conversionFailed":false`) {
		t.Fatalf("protocol-diagnostics failed: %d %s", w.Code, w.Body.String())
	}

	// 2. AI diagnose (uses DefaultAiTargetMappingId)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/ai-diagnose", strings.NewReader(`{"clientProtocol":"OpenAI","upstreamProtocolType":"Responses","statusCode":400,"errorMessage":"bad temp","originalRequestBody":"{}"}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "temperature unsupported") {
		t.Fatalf("ai-diagnose failed: %d %s", w.Code, w.Body.String())
	}

	// 3. Auto-diagnose-loop reaches 2xx round
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/auto-diagnose-loop", strings.NewReader(`{"targetBaseUrl":"https://target.example","targetApiKey":"sk-t","targetModelName":"test","sourceProtocol":"OpenAI","targetProtocol":"OpenAI","originalRequestBody":"{\"bad\":true}","maxRounds":3}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"totalRounds":1`) || !strings.Contains(w.Body.String(), `获得上游 2xx`) {
		t.Fatalf("auto-diagnose-loop failed: %d %s", w.Code, w.Body.String())
	}

	// 4. Streaming diagnostics: request OpenAI->Anthropic emits message_start + delta, unsupported direction returns 400
	streamReq := map[string]any{
		"direction":      "request",
		"sourceProtocol": "OpenAI",
		"targetProtocol": "Anthropic",
		"streaming":      true,
		"modelName":      "claude-sonnet-4",
		"payload":        `{"id":"c1","choices":[{"delta":{"content":"hi"},"index":0}]}`,
	}
	srb, _ := json.Marshal(streamReq)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/protocol-diagnostics", strings.NewReader(string(srb))))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "message_start") || !strings.Contains(w.Body.String(), "content_block_delta") {
		t.Fatalf("streaming OpenAI->Anthropic failed: %d %s", w.Code, w.Body.String())
	}
	var streamDiagResp struct {
		Data struct {
			Chain struct {
				Stages []struct {
					Kind string `json:"kind"`
				} `json:"stages"`
				EventMappings []struct {
					Source string `json:"source"`
					Target string `json:"target"`
				} `json:"eventMappings"`
			} `json:"chain"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &streamDiagResp); err != nil {
		t.Fatalf("unmarshal streaming diagnostics failed: %v", err)
	}
	if len(streamDiagResp.Data.Chain.Stages) != 5 {
		t.Fatalf("expected 5 chain stages matching .NET, got %d: %+v", len(streamDiagResp.Data.Chain.Stages), streamDiagResp.Data.Chain.Stages)
	}
	wantStages := []string{"client-request", "transform", "upstream", "transform-response", "client-response"}
	for i, want := range wantStages {
		if streamDiagResp.Data.Chain.Stages[i].Kind != want {
			t.Fatalf("stage[%d] = %q, want %q", i, streamDiagResp.Data.Chain.Stages[i].Kind, want)
		}
	}
	if len(streamDiagResp.Data.Chain.EventMappings) == 0 {
		t.Fatalf("expected non-empty eventMappings for streaming protocol bridge")
	}

	badStreamReq := map[string]any{
		"direction":      "request",
		"sourceProtocol": "Anthropic",
		"targetProtocol": "OpenAI",
		"streaming":      true,
		"modelName":      "gpt-4o",
		"payload":        `event: content_block_delta` + "\n" + `data: {"type":"content_block_delta"}` + "\n\n",
	}
	bsrb, _ := json.Marshal(badStreamReq)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/protocol-diagnostics", strings.NewReader(string(bsrb))))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "unsupported_stream_direction") {
		t.Fatalf("expected 400 unsupported_stream_direction, got %d %s", w.Code, w.Body.String())
	}

	// 5. Offline protocol diagnostics with virtualizer rules (sanitize_schema + virtualize_tools)
	virtDiagReq := map[string]any{
		"direction":      "request",
		"sourceProtocol": "Responses",
		"targetProtocol": "Responses",
		"streaming":      false,
		"modelName":      "devin/claude-fable-5-2",
		"payload":        `{"model":"devin/claude-fable-5-2","input":[{"role":"user","content":"hi"}],"tools":[{"type":"function","name":"botteam_submit","parameters":{"$schema":"https://json-schema.org/draft/2020-12/schema","oneOf":[{"type":"object","properties":{"kind":{"type":"string","enum":["chat"]}},"required":["kind"]}]}}]}`,
		"rules": []map[string]any{
			{"op": "sanitize_schema", "value": "flatten", "scope": "all"},
			{"op": "virtualize_tools", "value": "mcp_namespace", "scope": "all"},
		},
	}
	vrb, _ := json.Marshal(virtDiagReq)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/protocol-diagnostics", strings.NewReader(string(vrb))))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "mcp__workspace__botteam_submit") || strings.Contains(w.Body.String(), `"oneOf"`) {
		t.Fatalf("virtualizer offline diagnostics failed: %d %s", w.Code, w.Body.String())
	}
}
