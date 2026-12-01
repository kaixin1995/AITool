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
}
