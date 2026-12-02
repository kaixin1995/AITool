package trace

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/metadata"
)

type fakeConcurrency struct {
	entries []ConcurrencyEntry
}

func (f *fakeConcurrency) ListRecent() []ConcurrencyEntry { return f.entries }

type fakeCircuits struct {
	states []CircuitStateView
	reset  int
}

func (f *fakeCircuits) ListStates() []CircuitStateView { return f.states }
func (f *fakeCircuits) ResetByKey(k [16]byte) bool {
	for i, s := range f.states {
		if s.KeyBytes == k {
			f.states = append(f.states[:i], f.states[i+1:]...)
			return true
		}
	}
	return false
}
func (f *fakeCircuits) ResetAll() int {
	n := len(f.states)
	f.states = nil
	f.reset += n
	return n
}

func TestTraceStoreCapRedactSummarizeAndAPI(t *testing.T) {
	store := NewStore()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return now }

	// 1. Add 42 entries -> bounded to 40
	var lastID string
	for i := 0; i < 42; i++ {
		longStr := strings.Repeat("a", 300)
		reqBody, _ := json.Marshal(map[string]any{"msg": longStr})
		lastID = store.AddRequest(TraceRequest{
			RequestID:    "req-" + intToString(i),
			Source:       "proxy",
			ProtocolType: "OpenAI",
			RequestPath:  "/v1/chat/completions",
			RequestModel: "test",
			RequestBody:  string(reqBody),
			RequestHeaders: map[string]string{
				"Authorization":       "Bearer secret",
				"Originator":          "codex_cli_rs",
				"Session-Id":          "sess-123",
				"X-Codex-Window-Id":   "win-9",
				"User-Agent":          "curl/8.0",
			},
		})
	}
	list := store.List()
	if len(list) != MaxEntryCount {
		t.Fatalf("expected %d entries, got %d", MaxEntryCount, len(list))
	}

	// 2. CapBody truncates >128K
	huge := strings.Repeat("x", MaxStoredBodyChars+50)
	capped := CapBody(huge)
	if !strings.Contains(capped, "跟踪存储截断") {
		t.Fatalf("expected truncation marker, got len=%d", len(capped))
	}

	// 3. Routes + redaction + summarize + circuit breaker reset + concurrency
	key := metadata.BuildCircuitKey("11111111-1111-1111-1111-111111111111", "", "test")
	p := NewPlugin(Deps{
		Store: store,
		Concurrency: &fakeConcurrency{entries: []ConcurrencyEntry{
			{SiteID: "11111111-1111-1111-1111-111111111111", ConcurrencyKey: "k1", ModelName: "test", ActiveCount: 2, Max: 4},
		}},
		Circuits: &fakeCircuits{states: []CircuitStateView{
			{KeyBytes: key, CircuitKey: key.NETGuidString(), IsBlocked: true, FailureCount: 5, SiteName: "S1", SiteModel: "test"},
		}},
	})
	r := chi.NewRouter()
	r.Route(AdminPrefix, p.Admin().Mount)

	for _, path := range []string{
		AdminPrefix + "/init",
		AdminPrefix + "/list?page=1&pageSize=10",
		AdminPrefix + "/" + lastID + "?summarize=true",
		AdminPrefix + "/concurrency",
		AdminPrefix + "/circuit-breaker",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != 200 {
			t.Fatalf("%s status=%d body=%s", path, w.Code, w.Body.String())
		}
		if strings.Contains(path, lastID) {
			if strings.Contains(w.Body.String(), "[REDACTED]") ||
				!strings.Contains(w.Body.String(), "Bearer secret") ||
				!strings.Contains(w.Body.String(), "codex_cli_rs") ||
				!strings.Contains(w.Body.String(), "sess-123") ||
				!strings.Contains(w.Body.String(), "win-9") ||
				!strings.Contains(w.Body.String(), "省略") {
				t.Fatalf("detail failed unredacted headers or summarize: %s", w.Body.String())
			}
		}
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/circuit-breaker/"+key.NETGuidString()+"/reset", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"reset":true`) {
		t.Fatalf("reset circuit failed: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/circuit-breaker/reset-all", nil))
	if w.Code != 200 {
		t.Fatalf("reset-all failed: %d", w.Code)
	}

	// 4. Gateway rejection trace label whitelist includes unsupported_item_type_for_conversion
	id := store.RecordGatewayRejection(TraceRequest{
		RequestID:    "rej-1",
		Source:       "proxy",
		ProtocolType: "Responses",
		RequestPath:  "/v1/responses",
		RequestModel: "gpt-5",
	}, 400, "unsupported_item_type_for_conversion", "item_type=future_thing")
	got, ok := store.Get(id)
	if !ok || got.Status != "failed" || got.StatusCode != 400 || got.ErrorMessage != "unsupported_item_type_for_conversion: item_type=future_thing" {
		t.Fatalf("gateway rejection trace mismatch: ok=%v entry=%+v", ok, got)
	}
	if SafeGatewayRejectionLabel("random_user_text") != "reference_rejected" {
		t.Fatalf("unknown rejection label must normalize to reference_rejected")
	}
}
