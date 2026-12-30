package dumps

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

func TestDumpsRecordListReadPruneAndSampling(t *testing.T) {
	logsDir := filepath.Join(t.TempDir(), "logs")
	p := NewPlugin(Deps{LogsDir: logsDir})
	r := chi.NewRouter()
	r.Route(AdminPrefix, p.Admin().Mount)

	// 1. Config update clamps bounds (1..100MB body, 1..50MB round, 10..500 failures/day, 32..4096MB disk) and persists to disk
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/diagnostic-config", strings.NewReader(`{"maxBodyLengthMb":999,"maxRoundResponseMb":1,"retentionDays":2,"maxFailuresPerDay":5,"maxTotalDiskMb":10}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"maxBodyLengthMb":100`) || !strings.Contains(w.Body.String(), `"maxFailuresPerDay":10`) || !strings.Contains(w.Body.String(), `"maxTotalDiskMb":32`) {
		t.Fatalf("config clamp mismatch: %d %s", w.Code, w.Body.String())
	}
	// Fresh service reloads persisted config
	reloadedCfg := NewService(logsDir, nil, nil).GetConfig()
	if reloadedCfg.MaxBodyLengthMb != 100 || reloadedCfg.MaxTotalDiskMb != 32 {
		t.Fatalf("expected persisted config reload, got %+v", reloadedCfg)
	}

	// 2. Enable sampling (max 10 min clamp)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/diagnostic-sampling/enable?durationMinutes=30", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":true`) {
		t.Fatalf("enable sampling mismatch: %d %s", w.Code, w.Body.String())
	}

	// 3. Record 1 failure + 1 sampled success
	p.Service().Record(DiagnosticRecordInput{
		RequestID:      "fail-1111",
		RouteName:      "test",
		SiteName:       "Alpha",
		RequestModel:   "test",
		AttemptedModel: "test",
		ClientProtocol: "OpenAI",
		StatusCode:     502,
		Success:        false,
		ErrorMessage:   "upstream down",
		ClientHeaders:  map[string]string{"Authorization": "Bearer sk-secret", "Proxy-Authorization": "Basic secret", "X-Custom-Secret": "top-secret", "User-Agent": "ua"},
	})
	p.Service().Record(DiagnosticRecordInput{
		RequestID:      "ok-2222",
		RouteName:      "test",
		SiteName:       "Alpha",
		RequestModel:   "test",
		AttemptedModel: "test",
		ClientProtocol: "OpenAI",
		StatusCode:     200,
		Success:        true,
	})

	// 4. List + read dump + reject path traversal
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminPrefix+"/diagnostic-dumps?limit=10", nil))
	var listEnv struct {
		Data []DiagnosticDumpItem `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listEnv); err != nil || len(listEnv.Data) != 2 {
		t.Fatalf("expected 2 dumps, got %s err=%v", w.Body.String(), err)
	}
	if listEnv.Data[0].ForwardingModeLabel != "未转发 (not forwarded)" {
		t.Fatalf("empty forwardingMode must format as 未转发, got %q", listEnv.Data[0].ForwardingModeLabel)
	}
	if FormatForwardingMode("direct") != "直接透传 (direct)" || FormatForwardingMode("bridge") != "兼容转换 (bridge)" || FormatForwardingMode("") != "未转发 (not forwarded)" {
		t.Fatalf("FormatForwardingMode mismatch")
	}

	// 4b. RecordUnknownItemAllowed writes to unknown-items with dumpType=unknown_item_allowed
	p.Service().RecordUnknownItemAllowed(DiagnosticRecordInput{
		RequestID:      "unk-3333",
		RouteName:      "gateway unknown item",
		RequestModel:   "gpt-5",
		ClientProtocol: "Responses",
		ErrorMessage:   "unknown_item_allowed: future_thing(id,output,type)",
		RawRequestBody: `{"model":"gpt-5"}`,
	})
	list2 := p.Service().ListRecentDumps(10)
	if len(list2) != 3 || list2[0].Category != "unknown_item" || !list2[0].Success {
		t.Fatalf("expected unknown_item dump recorded, got %+v", list2)
	}
	if rawDump, ok := p.Service().ReadDumpContent(list2[0].FileName); !ok || !strings.Contains(rawDump, `"dumpType": "unknown_item_allowed"`) {
		t.Fatalf("unknown_item dump file content mismatch: ok=%v body=%s", ok, rawDump)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminPrefix+"/diagnostic-dumps/"+listEnv.Data[0].FileName, nil))
	if w.Code != 200 {
		t.Fatalf("read dump failed: %d", w.Code)
	}
	for _, it := range listEnv.Data {
		if it.Category == "failure" {
			raw, ok := p.Service().ReadDumpContent(it.FileName)
			if !ok || !strings.Contains(raw, "[REDACTED]") || strings.Contains(raw, "sk-secret") || strings.Contains(raw, "top-secret") || !strings.Contains(raw, `"User-Agent": "ua"`) {
				t.Fatalf("fail dump headers must redact sensitive values: ok=%v body=%s", ok, raw)
			}
		}
	}
	if _, ok := p.Service().ReadDumpContent("..\\..\\etc\\passwd"); ok {
		t.Fatalf("path traversal must be rejected")
	}

	// 5. Disable sampling & clear dumps
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/diagnostic-sampling/disable", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatalf("disable sampling mismatch: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, AdminPrefix+"/diagnostic-dumps", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"deletedCount":3`) {
		t.Fatalf("clear dumps mismatch: %d %s", w.Code, w.Body.String())
	}
	if entries, _ := os.ReadDir(logsDir); len(entries) != 1 || entries[0].Name() != configFileName {
		t.Fatalf("expected only config.json remaining in logsDir after clear, got %d entries", len(entries))
	}
}

func TestDumpSchemaDiskHydrationAndLegacyNormalization(t *testing.T) {
	logsDir := filepath.Join(t.TempDir(), "logs")
	svc1 := NewService(logsDir, nil, nil)
	svc1.Record(DiagnosticRecordInput{
		RequestID:            "req-schema-1",
		TraceID:              "trace-schema-1",
		ClientProtocol:       "OpenAI",
		UpstreamProtocol:     "Responses",
		ClientIP:             "198.51.100.10",
		RequestPath:          "/v1/completions",
		RouteName:            "1M",
		SiteName:             "StarSite",
		TargetBaseURL:        "https://up.example",
		RequestModel:         "1M",
		AttemptedModel:       "gpt-6.1-sol",
		ForwardingMode:       "bridge",
		RawRequestBody:       `{"model":"1M","prompt":"hi"}`,
		PreparedBody:         `{"model":"gpt-6.1-sol","input":"hi"}`,
		UpstreamResponseBody: `{"error":{"message":"rate limit"}}`,
		ClientResponseBody:   `{"error":{"message":"rate limit"}}`,
		StatusCode:           429,
		Success:              false,
		IsStreaming:          true,
		ErrorMessage:         "rate limit",
		TotalDurationMs:      321,
	})

	// 1. Fresh service instance hydrates existing dump from disk after restart
	svc2 := NewService(logsDir, nil, nil)
	items := svc2.ListRecentDumps(10)
	if len(items) != 1 || items[0].SiteName != "StarSite" || items[0].AttemptedModel != "gpt-6.1-sol" || items[0].ForwardingMode != "bridge" {
		t.Fatalf("disk hydration failed: %+v", items)
	}

	// 2. Detail payload matches .NET nested schema expected by DiagnosticDumpsTab.vue
	raw, ok := svc2.ReadDumpContent(items[0].FileName)
	if !ok {
		t.Fatalf("ReadDumpContent failed")
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	diag, _ := doc["diagnostic"].(map[string]any)
	capInfo, _ := doc["captureInfo"].(map[string]any)
	if diag == nil || diag["routeName"] != "1M" || diag["siteName"] != "StarSite" || diag["clientIp"] != "198.51.100.10" || diag["httpStatusCode"] != float64(429) {
		t.Fatalf("diagnostic block mismatch: %+v", diag)
	}
	if capInfo == nil || capInfo["schemaVersion"] != float64(2) || capInfo["upstreamBodySource"] != "pre-conversion-stream" {
		t.Fatalf("captureInfo mismatch: %+v", capInfo)
	}
	if _, ok := doc["clientRequestBody"].(map[string]any); !ok {
		t.Fatalf("clientRequestBody should be parsed JSON object, got %T", doc["clientRequestBody"])
	}
	if _, ok := doc["preparedRequestBody"].(map[string]any); !ok {
		t.Fatalf("preparedRequestBody should be parsed JSON object, got %T", doc["preparedRequestBody"])
	}
	if _, ok := doc["upstreamResponseBody"].(map[string]any); !ok {
		t.Fatalf("upstreamResponseBody should be parsed JSON object, got %T", doc["upstreamResponseBody"])
	}

	// 3. Legacy flat dump files already on disk are auto-normalized on read
	legacyDir := filepath.Join(logsDir, "2026-12-02", "failures")
	_ = os.MkdirAll(legacyDir, 0o755)
	legacyFile := "legacy_flat_01a232b7.json"
	legacyJSON := `{"category":"failure","routeName":"1M","siteName":"StarSite","targetBaseUrl":"https://up.example","requestModel":"1M","attemptedModel":"gpt-6.1-sol","clientProtocol":"OpenAI","upstreamProtocol":"Responses","forwardingMode":"bridge","forwardingModeLabel":"兼容转换 (bridge)","statusCode":429,"success":false,"totalDurationMs":1500,"errorMessage":"boom","rawRequestBody":"{\"model\":\"1M\"}","preparedBody":"{\"model\":\"gpt-6.1-sol\"}","responseBody":"{\"error\":\"boom\"}"}`
	if err := os.WriteFile(filepath.Join(legacyDir, legacyFile), []byte(legacyJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	normRaw, ok := svc2.ReadDumpContent(legacyFile)
	if !ok {
		t.Fatalf("ReadDumpContent legacy failed")
	}
	var normDoc map[string]any
	if err := json.Unmarshal([]byte(normRaw), &normDoc); err != nil {
		t.Fatal(err)
	}
	nd, _ := normDoc["diagnostic"].(map[string]any)
	if nd == nil || nd["siteName"] != "StarSite" || nd["httpStatusCode"] != float64(429) || normDoc["preparedRequestBody"] == nil || normDoc["upstreamResponseBody"] == nil {
		t.Fatalf("legacy normalization failed: %s", normRaw)
	}
}

func TestDumpHookSkipsCanceledRequests(t *testing.T) {
	logsDir := filepath.Join(t.TempDir(), "logs")
	svc := NewService(logsDir, nil, nil)
	hook := &DumpHook{Svc: svc}

	makeCtx := func(reqID string) *pluginsdk.HookContext {
		return &pluginsdk.HookContext{
			RequestID: reqID,
			Envelope: &pluginsdk.ProxyRequestEnvelope{
				ClientProtocol: "OpenAI",
				Source:         "proxy",
				Model:          "gpt-6-luna",
				RequestPath:    "/v1/chat/completions",
				RemoteAddr:     "106.14.11.106",
				Headers:        http.Header{},
				RawBody:        []byte(`{"model":"gpt-6-luna"}`),
			},
			Values: map[string]any{},
		}
	}

	// 客户端主动取消（out.Canceled=true）不应落盘失败抓包。
	hcCancel := makeCtx("req-cancel-1")
	_, _ = hook.OnRequestReceived(context.Background(), hcCancel)
	hook.OnRequestFinished(context.Background(), hcCancel, &pluginsdk.RequestOutcome{
		Success:    false,
		Canceled:   true,
		StatusCode: 0,
		DurationMs: 120000,
	})
	if items := svc.ListRecentDumps(10); len(items) != 0 {
		t.Fatalf("canceled request must not record failure dump, got %+v", items)
	}

	// 真实失败（out.Canceled=false, out.Success=false）仍正常落盘失败抓包。
	hcFail := makeCtx("req-fail-1")
	_, _ = hook.OnRequestReceived(context.Background(), hcFail)
	hook.OnRequestFinished(context.Background(), hcFail, &pluginsdk.RequestOutcome{
		Success:      false,
		Canceled:     false,
		StatusCode:   502,
		ErrorMessage: "upstream boom",
		DurationMs:   500,
	})
	if items := svc.ListRecentDumps(10); len(items) != 1 || items[0].Category != "failure" {
		t.Fatalf("real failure must record failure dump, got %+v", items)
	}
}
