package proxywiring

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/plugins/devtools/headers"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestHeadersAiCompleterRecordsUsageLogAndTraces(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ai-completer.db")
	backend, err := sqlite.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(ctx); err != nil {
		t.Fatalf("InitializeDatabase: %v", err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"{\"version\":\"2.0.0\",\"known\":true,\"note\":\"ok\"}"}}],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}}`))
	}))
	defer upstream.Close()

	now := domain.NowDbTime()
	siteID := "11111111-1111-1111-1111-111111111111"
	modelID := "22222222-2222-2222-2222-222222222222"
	mappingID := "33333333-3333-3333-3333-333333333333"

	wdb := backend.Writer()
	if err := storage.Insert(ctx, wdb, &domain.Site{
		Id: siteID, Name: "AI测试站点", BaseUrl: upstream.URL + "/v1", ApiKey: "sk-test",
		ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatalf("insert site: %v", err)
	}
	if err := storage.Insert(ctx, wdb, &domain.ModelLibraryItem{
		Id: modelID, ModelName: "gpt-5.4", DisplayName: "gpt-5.4", ModelType: "chat", IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatalf("insert model: %v", err)
	}
	if err := storage.Insert(ctx, wdb, &domain.SiteModelMapping{
		Id: mappingID, SiteId: siteID, ModelLibraryItemId: modelID, RemoteModelName: "gpt-5.4", IsEnabled: true,
	}); err != nil {
		t.Fatalf("insert mapping: %v", err)
	}
	if _, err := wdb.ExecContext(ctx,
		`UPDATE SystemRuntimeSettings SET DefaultAiTargetMappingId=?, DefaultAiReasoningEffort='low'`,
		mappingID,
	); err != nil {
		t.Fatalf("update system settings: %v", err)
	}

	metaCache := metadata.NewCache(backend.Reader(), nil)
	fwd := coreproxy.NewForwarder()
	fwd.Client = upstream.Client()
	inPlugin := inbound.New(inbound.Deps{
		Cache:     metaCache,
		Forwarder: fwd,
	})

	var mu sync.Mutex
	var recordedLogs []*domain.ProxyUsageLog
	var traceEvents []headers.AiCallAttemptTrace

	completer := NewHeadersAiCompleterWithOptions(metaCache, inPlugin, AiCompleterOptions{
		RecordLog: func(entry *domain.ProxyUsageLog) {
			mu.Lock()
			recordedLogs = append(recordedLogs, entry)
			mu.Unlock()
		},
	})

	callCtx := headers.WithAiCallPurpose(ctx, "header-version-check:CodexCli")
	callCtx = headers.WithAiCallObserver(callCtx, func(ev headers.AiCallAttemptTrace) {
		mu.Lock()
		traceEvents = append(traceEvents, ev)
		mu.Unlock()
	})

	out, err := completer(callCtx, "查版本")
	if err != nil {
		t.Fatalf("completer failed: %v", err)
	}
	if !strings.Contains(out, `"version":"2.0.0"`) {
		t.Fatalf("unexpected output: %s", out)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(traceEvents) != 2 || traceEvents[0].Status != "running" || traceEvents[1].Status != "success" {
		t.Fatalf("expected running+success trace events, got %+v", traceEvents)
	}
	if traceEvents[1].SiteName != "AI测试站点" || traceEvents[1].ModelName != "gpt-5.4" || traceEvents[1].ReasoningEffort != "low" || traceEvents[1].InputTokens != 120 || traceEvents[1].OutputTokens != 30 {
		t.Fatalf("trace event metadata mismatch: %+v", traceEvents[1])
	}
	if len(recordedLogs) != 1 {
		t.Fatalf("expected 1 usage log, got %d", len(recordedLogs))
	}
	lg := recordedLogs[0]
	if lg.Source != "ai-assistant" || lg.Status != "success" || lg.TargetSiteId != siteID || lg.AttemptedModel != "gpt-5.4" || lg.ReasoningEffort != "low" || lg.TotalTokens != 150 || !lg.IsFinalResult {
		t.Fatalf("unexpected usage log entry: %+v", lg)
	}
}
