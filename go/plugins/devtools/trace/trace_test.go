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

	// 1. Add MaxEntryCount+5 entries -> bounded to MaxEntryCount on store, and /list caps display to MaxDisplayCount (100)
	var lastID string
	for i := 0; i < MaxEntryCount+5; i++ {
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
		AdminPrefix + "/list?page=1&pageSize=100",
		AdminPrefix + "/" + lastID + "?summarize=true",
		AdminPrefix + "/concurrency",
		AdminPrefix + "/circuit-breaker",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != 200 {
			t.Fatalf("%s status=%d body=%s", path, w.Code, w.Body.String())
		}
		if strings.Contains(path, "/list") && !strings.Contains(w.Body.String(), `"totalCount":100`) {
			t.Fatalf("expected /list capped at MaxDisplayCount=100, got %s", w.Body.String())
		}
		if strings.Contains(path, lastID) {
			if !strings.Contains(w.Body.String(), "[REDACTED]") ||
				strings.Contains(w.Body.String(), "Bearer secret") ||
				!strings.Contains(w.Body.String(), "codex_cli_rs") ||
				!strings.Contains(w.Body.String(), "sess-123") ||
				!strings.Contains(w.Body.String(), "win-9") ||
				!strings.Contains(w.Body.String(), "省略") {
				t.Fatalf("detail failed redacted headers or summarize: %s", w.Body.String())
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

func TestStoreGzipRoundtripAndPurge(t *testing.T) {
	now := time.Now().UTC()
	st := NewStore()
	st.Now = func() time.Time { return now }

	bigReq := `{"messages":[{"role":"user","content":"` + strings.Repeat("hello-world-", 300) + `"}]}`
	bigResp := `{"choices":[{"message":{"content":"` + strings.Repeat("reply-chunk-", 300) + `"}}]}`
	id := st.AddRequest(TraceRequest{
		RequestID:    "gz-1",
		ProtocolType: "OpenAI",
		RequestPath:  "/v1/chat/completions",
		RequestModel: "gpt-5",
		RequestBody:  bigReq,
	})
	st.CompleteRequest(id, "success", 200, "", bigResp, "application/json", false, 12, 10, 0, 5)

	// 内部已压缩存储（明文置空，gzip 显著小于原文）
	st.mu.Lock()
	raw := st.byID[id]
	if raw.RequestBody != "" || len(raw.reqBodyGz) == 0 || len(raw.reqBodyGz) >= len(bigReq)/2 {
		st.mu.Unlock()
		t.Fatalf("expected compressed request body, plain=%d gz=%d orig=%d", len(raw.RequestBody), len(raw.reqBodyGz), len(bigReq))
	}
	st.mu.Unlock()

	// Get / List 透明解压还原；ListMeta 不解压正文
	got, ok := st.Get(id)
	if !ok || got.RequestBody != bigReq || got.ResponseBody != bigResp {
		t.Fatalf("gzip roundtrip mismatch: ok=%v reqLen=%d respLen=%d", ok, len(got.RequestBody), len(got.ResponseBody))
	}
	meta := st.ListMeta()
	if len(meta) != 1 || meta[0].RequestBody != "" {
		t.Fatalf("ListMeta should skip decompressing bodies: len=%d bodyLen=%d", len(meta), len(meta[0].RequestBody))
	}

	// 超过保留期后 PurgeExpired 主动释放
	now = now.Add(EntryRetention + time.Minute)
	st.PurgeExpired()
	if len(st.ListMeta()) != 0 {
		t.Fatalf("PurgeExpired did not evict expired entry")
	}
}

func TestStoreDiskCacheZeroBodyInMemoryHydrateAndQuota(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	st := NewStoreWithDir(dir, nil)
	st.Now = func() time.Time { return now }

	bigReq := `{"messages":[{"role":"user","content":"` + strings.Repeat("disk-trace-body-", 1000) + `"}]}`
	bigResp := `{"choices":[{"message":{"content":"` + strings.Repeat("disk-reply-chunk-", 1000) + `"}}]}`
	id := st.AddRequest(TraceRequest{
		RequestID:      "disk-req-1",
		ProtocolType:   "OpenAI",
		RequestPath:    "/v1/chat/completions",
		RequestModel:   "gpt-5",
		RequestBody:    bigReq,
		RequestHeaders: map[string]string{"Authorization": "Bearer topsecret", "Originator": "codex"},
	})
	attID := st.BeginAttempt(id, TraceAttempt{
		TargetSiteID:           "site-1",
		TargetSiteName:         "SiteA",
		AttemptedModel:         "gpt-5",
		PreparedRequestBody:    bigReq,
		PreparedRequestHeaders: map[string]string{"Authorization": "Bearer upstream-secret"},
	})
	st.CompleteAttempt(id, attID, TraceAttempt{
		TargetSiteID:   "site-1",
		TargetSiteName: "SiteA",
		AttemptedModel: "gpt-5",
		Status:         "success",
		StatusCode:     200,
		ResponseBody:   bigResp,
	})
	st.CompleteRequest(id, "success", 200, "", bigResp, "application/json", false, 45, 100, 0, 50)

	// 1. 内存中不得保留请求体、响应体、压缩体与请求头
	st.mu.Lock()
	mem := st.byID[id]
	if mem == nil || mem.RequestBody != "" || mem.ResponseBody != "" || len(mem.reqBodyGz) != 0 || len(mem.respBodyGz) != 0 || len(mem.RequestHeaders) != 0 {
		st.mu.Unlock()
		t.Fatalf("disk-backed store must not retain bodies or headers in RAM: %+v", mem)
	}
	st.mu.Unlock()

	// 2. Get 按需从磁盘读取并还原完整内容与脱敏头
	got, ok := st.Get(id)
	if !ok || got.RequestBody != bigReq || got.ResponseBody != bigResp || got.RequestHeaders["Authorization"] != "[REDACTED]" || got.RequestHeaders["Originator"] != "codex" {
		t.Fatalf("disk Get roundtrip mismatch: ok=%v got=%+v", ok, got)
	}

	// 3. 重启后新实例自动从磁盘恢复轻量索引
	st2 := NewStoreWithDir(dir, nil)
	st2.Now = func() time.Time { return now }
	if meta := st2.ListMeta(); len(meta) != 1 || meta[0].TraceID != id {
		t.Fatalf("expected hydrated meta after restart, got %+v", meta)
	}

	// 4. 磁盘配额触发自动淘汰最旧文件
	st2.SetMaxDiskBytesForTest(1)
	st2.PurgeExpired()
	if len(st2.ListMeta()) != 0 {
		t.Fatalf("expected disk quota eviction to clear oversized cache")
	}
}
