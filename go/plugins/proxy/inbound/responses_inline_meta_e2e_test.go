package inbound_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/plugins/devtools/dumps"
	"github.com/kaixin1995/AITool/go/plugins/devtools/trace"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
)

type capturedWarnLog struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type captureWarnHandler struct {
	mu      sync.Mutex
	records []capturedWarnLog
}

func (h *captureWarnHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureWarnHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedWarnLog{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *captureWarnHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureWarnHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureWarnHandler) snapshot() []capturedWarnLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedWarnLog, len(h.records))
	copy(out, h.records)
	return out
}

type recordingGatewayDiag struct {
	mu               sync.Mutex
	admittedCount    int
	admittedFamilies [][]inbound.UnknownItemFamily
	rejectedCount    int
	recordedInputs   []dumps.DiagnosticRecordInput
	dumpSvc          *dumps.Service
}

func (d *recordingGatewayDiag) OnUnknownItemsAdmitted(_ context.Context, _, _, _, _, _ string, _ http.Header, _ []byte, _ string, families []inbound.UnknownItemFamily) {
	d.mu.Lock()
	d.admittedCount++
	cp := make([]inbound.UnknownItemFamily, len(families))
	copy(cp, families)
	d.admittedFamilies = append(d.admittedFamilies, cp)
	d.mu.Unlock()
}

func (d *recordingGatewayDiag) OnGatewayRejected(_ context.Context, reqID, clientProto, source, reqPath, modelName string, headers http.Header, rawBody []byte, remoteAddr string, statusCode int, category, diagnostic string) {
	safeCode := trace.SafeGatewayRejectionLabel(category)
	msg := safeCode
	if strings.TrimSpace(diagnostic) != "" {
		msg = safeCode + ": " + diagnostic
	}
	clientErrBytes, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"type":    "invalid_request_error",
			"code":    safeCode,
			"message": msg,
		},
	})
	clientErrBody := string(clientErrBytes)
	flatHdrs := make(map[string]string, len(headers))
	for k, vs := range headers {
		if len(vs) > 0 {
			flatHdrs[k] = strings.Join(vs, ", ")
		}
	}
	rec := dumps.DiagnosticRecordInput{
		RequestID:          reqID,
		ClientProtocol:     clientProto,
		RequestSource:      source,
		ClientIP:           remoteAddr,
		UserAgent:          headers.Get("User-Agent"),
		RequestPath:        reqPath,
		RouteName:          "gateway rejection",
		RequestModel:       modelName,
		ClientHeaders:      flatHdrs,
		RawRequestBody:     string(rawBody),
		Success:            false,
		StatusCode:         statusCode,
		ErrorMessage:       msg,
		ResponseBody:       clientErrBody,
		ClientResponseBody: clientErrBody,
	}
	d.mu.Lock()
	d.rejectedCount++
	d.recordedInputs = append(d.recordedInputs, rec)
	d.mu.Unlock()
	if d.dumpSvc != nil {
		d.dumpSvc.Record(rec)
	}
}

func postJSONWithUA(t *testing.T, url, auth, ua, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// buildDeepSeekHarnessTurn2Payload 复刻 2026-12-11 真实失败样本（134942_failure_01a2655d.json）：
// deepseek-harness 第 2 轮带双 reasoning + internal_chat_message_metadata_passthrough + metadata +
// assistant commentary message + function_call + function_call_output + 顶层 metadata + tools。
func buildDeepSeekHarnessTurn2Payload(model string, stream bool) string {
	payload := map[string]any{
		"model":             model,
		"store":             false,
		"stream":            stream,
		"max_output_tokens": 128000,
		"include":           []any{"reasoning.encrypted_content"},
		"metadata": map[string]any{
			"client":     "deepseek-harness",
			"session_id": "session-botteam-62ca93e5-89c6-4e95-98c0-0166d8467ac9",
		},
		"reasoning": map[string]any{
			"effort":  "max",
			"summary": "auto",
		},
		"input": []any{
			map[string]any{
				"role":    "developer",
				"content": "You are an AI agent powered by DeepSeek Harness.",
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "input_text", "text": "请简短回执。"},
				},
			},
			map[string]any{
				"type":              "reasoning",
				"id":                "rs_0d01dadb5e62a258016b1bff64f74487d282b4d6f9fe6a8c1f",
				"content":           []any{},
				"summary":           []any{},
				"encrypted_content": "gAAAAABrG_9x_encrypted_turn1_reasoning_a",
				"internal_chat_message_metadata_passthrough": map[string]any{
					"turn_id": "2663ab02-3a02-4d10-83f3-64dc1764b72b",
				},
				"metadata": map[string]any{
					"turn_id": "2663ab02-3a02-4d10-83f3-64dc1764b72b",
				},
			},
			map[string]any{
				"type":              "reasoning",
				"id":                "rs_0d01dadb5e62a258016b1bff71777087d28aa5ca8315ff0f8a",
				"content":           []any{},
				"summary":           []any{},
				"encrypted_content": "gAAAAABrG_9z_encrypted_turn1_reasoning_b",
				"internal_chat_message_metadata_passthrough": map[string]any{
					"turn_id": "2663ab02-3a02-4d10-83f3-64dc1764b72b",
				},
				"metadata": map[string]any{
					"turn_id": "2663ab02-3a02-4d10-83f3-64dc1764b72b",
				},
			},
			map[string]any{
				"type":   "message",
				"id":     "msg_0d01dadb5e62a258016b1bff7330d887d2b3636f606e8b30ef",
				"role":   "assistant",
				"phase":  "commentary",
				"status": "completed",
				"content": []any{
					map[string]any{
						"type":        "output_text",
						"text":        "@cco 已知悉以上四点。",
						"annotations": []any{},
					},
				},
			},
			map[string]any{
				"type":      "function_call",
				"id":        "fc_0d01dadb5e62a258016b1bff73367087d2af1f52231db94f09",
				"call_id":   "call_73695b4de11c4f78aecd9d57ba03cbb5",
				"name":      "botteam_submit",
				"arguments": `{"kind":"chat","status":"done","metadata":{"keep":"inside-args"}}`,
			},
			map[string]any{
				"type":    "function_call_output",
				"call_id": "call_73695b4de11c4f78aecd9d57ba03cbb5",
				"output":  "Error: 请省略空数组字段后重试",
			},
		},
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "botteam_submit",
				"description": "Submit structured result.",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"metadata": map[string]any{"type": "object"},
					},
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func TestResponsesInlineMetaDeepSeekHarnessE2E(t *testing.T) {
	h := newHarness(t)
	logsDir := filepath.Join(t.TempDir(), "dumps")
	diag := &recordingGatewayDiag{
		dumpSvc: dumps.NewService(logsDir, nil, nil),
	}
	deps := h.deps
	deps.GatewayDiag = diag
	r := chi.NewRouter()
	reg := &stubReg{r: r}
	if err := inbound.NewResponses(deps).Register(reg); err != nil {
		t.Fatal(err)
	}
	reg.ApplyMounts()
	srv := httptest.NewServer(r)
	defer srv.Close()

	var (
		upMu           sync.Mutex
		capturedBodies []map[string]any
		upstreamHits   atomic.Int32
	)
	strictResponsesUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		raw := mustRead(r.Body)
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"invalid json"}}`)
			return
		}
		// 严格校验 schema 的标准 OpenAI Responses 上游：若任何 input 条目仍残留非标准元数据则 400 拒单
		if items, ok := parsed["input"].([]any); ok {
			for _, node := range items {
				if obj, isObj := node.(map[string]any); isObj {
					if _, has := obj["internal_chat_message_metadata_passthrough"]; has {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"error":{"message":"Unknown parameter: input[].internal_chat_message_metadata_passthrough"}}`)
						return
					}
					if _, has := obj["metadata"]; has {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"error":{"message":"Unknown parameter: input[].metadata"}}`)
						return
					}
				}
			}
		}
		upMu.Lock()
		capturedBodies = append(capturedBodies, parsed)
		upMu.Unlock()

		if stream, _ := parsed["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_dsh_turn2\",\"status\":\"in_progress\"}}\n\n")
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"turn2-ok\"}\n\n")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_dsh_turn2\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_turn2\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"turn2-ok\"}]}],\"usage\":{\"input_tokens\":100,\"output_tokens\":20}}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_dsh_turn2","object":"response","status":"completed","output":[{"type":"message","id":"msg_turn2","role":"assistant","content":[{"type":"output_text","text":"turn2-ok"}]}]}`)
	}))
	defer strictResponsesUp.Close()

	h.addSiteAndRoute(t, "site-strict-resp", strictResponsesUp.URL, "Responses", "gpt-4o", "gpt-6.2-sol", 1)

	dshUA := "deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness) dsh-profile/web"
	reqPayload := buildDeepSeekHarnessTurn2Payload("gpt-4o", true)

	// 1. PolicyWarn（默认）下：入站 200 放行，零未知家族告警，上游已剥离条目级元数据且顶层 metadata 保留。
	res := postJSONWithUA(t, srv.URL+"/v1/responses", "Bearer sk-client-test", dshUA, reqPayload)
	body := string(mustRead(res.Body))
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "turn2-ok") {
		t.Fatalf("deepseek-harness 第2轮在 PolicyWarn 下应 200 放行: status=%d body=%s", res.StatusCode, body)
	}
	if diag.admittedCount != 0 || diag.rejectedCount != 0 {
		t.Fatalf("第一层标准透传元数据应零告警零拒单: admitted=%d rejected=%d", diag.admittedCount, diag.rejectedCount)
	}
	upMu.Lock()
	if len(capturedBodies) != 1 {
		upMu.Unlock()
		t.Fatalf("预期上游收到 1 次请求, got %d", len(capturedBodies))
	}
	sent := capturedBodies[0]
	upMu.Unlock()

	topMeta, ok := sent["metadata"].(map[string]any)
	if !ok || topMeta["client"] != "deepseek-harness" {
		t.Fatalf("发往标准 Responses 上游时顶层 metadata 必须保留: %+v", sent["metadata"])
	}
	sentItems := sent["input"].([]any)
	if sentItems[2].(map[string]any)["encrypted_content"] != "gAAAAABrG_9x_encrypted_turn1_reasoning_a" ||
		sentItems[3].(map[string]any)["encrypted_content"] != "gAAAAABrG_9z_encrypted_turn1_reasoning_b" {
		t.Fatalf("双 reasoning 项 encrypted_content 应完好转发: %+v", sentItems[2:4])
	}
	if !strings.Contains(sentItems[5].(map[string]any)["arguments"].(string), `"metadata":{"keep":"inside-args"}`) {
		t.Fatalf("function_call arguments 内层 metadata 不得被破坏: %+v", sentItems[5])
	}
	toolProps := sent["tools"].([]any)[0].(map[string]any)["parameters"].(map[string]any)["properties"].(map[string]any)
	if _, has := toolProps["metadata"]; !has {
		t.Fatalf("tools schema 中名为 metadata 的属性不得被误删: %+v", toolProps)
	}

	// 2. PolicyReject 下：同样作为标准合法内联项零告警 200 放行。
	if _, err := h.backend.Writer().Exec(`UPDATE SystemRuntimeSettings SET ResponsesUnknownItemPolicy='reject' WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	h.cache.Invalidate()
	resRejPol := postJSONWithUA(t, srv.URL+"/v1/responses", "Bearer sk-client-test", dshUA, reqPayload)
	rejPolBody := string(mustRead(resRejPol.Body))
	resRejPol.Body.Close()
	if resRejPol.StatusCode != http.StatusOK || !strings.Contains(rejPolBody, "turn2-ok") {
		t.Fatalf("PolicyReject 下带标准透传元数据的 reasoning 同样应 200 放行: status=%d body=%s", resRejPol.StatusCode, rejPolBody)
	}
	if diag.admittedCount != 0 || diag.rejectedCount != 0 {
		t.Fatalf("PolicyReject 下标准透传元数据应零告警零拒单: admitted=%d rejected=%d", diag.admittedCount, diag.rejectedCount)
	}

	// 2b. 发往 Codex 上游（chatgpt.com/backend-api/codex）：同样 200 放行且剥离条目级元数据与 Codex 不支持的顶层 metadata。
	var codexGotBody map[string]any
	codexUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := mustRead(r.Body)
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if items, ok := parsed["input"].([]any); ok {
			for _, node := range items {
				if obj, isObj := node.(map[string]any); isObj {
					if _, has := obj["internal_chat_message_metadata_passthrough"]; has {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"error":{"message":"Unknown parameter: internal_chat_message_metadata_passthrough"}}`)
						return
					}
					if _, has := obj["metadata"]; has {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"error":{"message":"Unknown parameter: metadata"}}`)
						return
					}
				}
			}
		}
		codexGotBody = parsed
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"codex-turn2-ok\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_codex_turn2\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_c2\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"codex-turn2-ok\"}]}]}}\n\n")
	}))
	defer codexUp.Close()
	h.addSiteAndRoute(t, "site-codex-dsh", codexUp.URL+"/chatgpt.com/backend-api/codex", "Responses", "claude-sonnet", "gpt-6.2-sol", 1)
	resCodex := postJSONWithUA(t, srv.URL+"/v1/responses", "Bearer sk-client-test", dshUA, buildDeepSeekHarnessTurn2Payload("claude-sonnet", true))
	codexBody := string(mustRead(resCodex.Body))
	resCodex.Body.Close()
	if resCodex.StatusCode != http.StatusOK || !strings.Contains(codexBody, "codex-turn2-ok") {
		t.Fatalf("Codex 上游处理 deepseek-harness 第2轮应 200 放行: status=%d body=%s", resCodex.StatusCode, codexBody)
	}
	if _, hasTopMeta := codexGotBody["metadata"]; hasTopMeta {
		t.Fatalf("Codex 上游应剔除顶层 metadata: %+v", codexGotBody["metadata"])
	}

	// 恢复 PolicyWarn 以测试第二层兼容、安全锁与网关拒单可观测性。
	if _, err := h.backend.Writer().Exec(`UPDATE SystemRuntimeSettings SET ResponsesUnknownItemPolicy='warn' WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	h.cache.Invalidate()

	// 3. 网关拒单安全锁与可观测性（捕获 slog.Warn + dumps ClientResponseBody）。
	warnHandler := &captureWarnHandler{}
	origLogger := slog.Default()
	slog.SetDefault(slog.New(warnHandler))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	beforeHits := upstreamHits.Load()

	// 3a. 缺载荷走私（即使携带合法 metadata）在 PolicyWarn 下必须 400 invalid_reference_shape。
	smugglePayload := `{"model":"gpt-4o","input":[{"type":"reasoning","id":"rs-smuggle","metadata":{"turn_id":"t1"}}]}`
	resSmuggle := postJSONWithUA(t, srv.URL+"/v1/responses", "Bearer sk-client-test", dshUA, smugglePayload)
	smuggleBody := string(mustRead(resSmuggle.Body))
	resSmuggle.Body.Close()
	if resSmuggle.StatusCode != http.StatusBadRequest || !strings.Contains(smuggleBody, "invalid_reference_shape") {
		t.Fatalf("缺载荷走私在 PolicyWarn 下必须返回 400 invalid_reference_shape: status=%d body=%s", resSmuggle.StatusCode, smuggleBody)
	}

	// 3b. 非对象 metadata 必须在 PolicyWarn 下被拒。
	badMetaPayload := `{"model":"gpt-4o","input":[{"type":"reasoning","id":"rs_bad","summary":[],"metadata":"not-object"}]}`
	resBadMeta := postJSONWithUA(t, srv.URL+"/v1/responses", "Bearer sk-client-test", dshUA, badMetaPayload)
	badMetaBody := string(mustRead(resBadMeta.Body))
	resBadMeta.Body.Close()
	if resBadMeta.StatusCode != http.StatusBadRequest || !strings.Contains(badMetaBody, "invalid_reference_shape") {
		t.Fatalf("非对象 metadata 必须 400 invalid_reference_shape: status=%d body=%s", resBadMeta.StatusCode, badMetaBody)
	}

	// 3c. 跨 scope 冒充他方账本 id（已知家族带未来未知扩展字段）：在 PolicyWarn 下硬拒 reference_owner_mismatch。
	if cerr := h.deps.RefGuard.CommitOutput(context.Background(), inbound.ReferenceCommitContext{
		ClientScope:       "scope-other-tenant",
		OwnerProviderKey:  "codex",
		OwnerAccountID:    "33333333-3333-3333-3333-333333333333",
		UpstreamNamespace: h.deps.RefGuard.Namespace("responses", "https://api.openai.com"),
	}, `{"id":"resp_other","output":[{"type":"reasoning","id":"victim-rs-e2e","summary":[]}]}`, true); cerr != nil {
		t.Fatalf("预置他方账本失败: %v", cerr)
	}
	foreignPayload := `{"model":"gpt-4o","input":[{"type":"reasoning","id":"victim-rs-e2e","summary":[],"future_vendor_ext":"v1"}]}`
	resForeign := postJSONWithUA(t, srv.URL+"/v1/responses", "Bearer sk-client-test", dshUA, foreignPayload)
	foreignBody := string(mustRead(resForeign.Body))
	resForeign.Body.Close()
	if resForeign.StatusCode != http.StatusBadRequest || !strings.Contains(foreignBody, "reference_owner_mismatch") || strings.Contains(foreignBody, "victim-rs-e2e") {
		t.Fatalf("跨 scope foreign ID 必须硬拒且不泄漏 id: status=%d body=%s", resForeign.StatusCode, foreignBody)
	}

	if upstreamHits.Load() != beforeHits {
		t.Fatalf("上述 3 次网关前置拒单绝不得转发到上游: before=%d after=%d", beforeHits, upstreamHits.Load())
	}

	// 校验结构化 slog.Warn("gateway rejected inbound request", ...) 已准确输出。
	warnLogs := warnHandler.snapshot()
	var matchedRejectLogs []capturedWarnLog
	for _, rec := range warnLogs {
		if rec.level == slog.LevelWarn && rec.msg == "gateway rejected inbound request" {
			matchedRejectLogs = append(matchedRejectLogs, rec)
		}
	}
	if len(matchedRejectLogs) < 3 {
		t.Fatalf("预期至少 3 条 gateway rejected inbound request 告警日志, got %d (%+v)", len(matchedRejectLogs), warnLogs)
	}
	lastWarn := matchedRejectLogs[len(matchedRejectLogs)-1]
	if lastWarn.attrs["protocol"] != "Responses" ||
		lastWarn.attrs["path"] != "/v1/responses" ||
		lastWarn.attrs["model"] != "gpt-4o" ||
		lastWarn.attrs["code"] != "reference_owner_mismatch" ||
		lastWarn.attrs["source"] != "deepseek-harness" ||
		lastWarn.attrs["requestId"] == "" {
		t.Fatalf("gateway rejected inbound request 结构化字段不完整: %+v", lastWarn.attrs)
	}

	// 校验网关拒单均已构造并记录非空 ClientResponseBody & ResponseBody，且 dump 落盘响应体非空 JSON。
	diag.mu.Lock()
	recorded := append([]dumps.DiagnosticRecordInput(nil), diag.recordedInputs...)
	diag.mu.Unlock()
	if len(recorded) != 3 {
		t.Fatalf("预期 3 条网关拒单诊断记录, got %d", len(recorded))
	}
	for i, rec := range recorded {
		if strings.TrimSpace(rec.ClientResponseBody) == "" || strings.TrimSpace(rec.ResponseBody) == "" {
			t.Fatalf("第 %d 条拒单记录缺少 ClientResponseBody/ResponseBody: %+v", i, rec)
		}
		var errDoc map[string]any
		if err := json.Unmarshal([]byte(rec.ClientResponseBody), &errDoc); err != nil {
			t.Fatalf("第 %d 条 ClientResponseBody 非合法 JSON: %v (%s)", i, err, rec.ClientResponseBody)
		}
	}
	dumpItems := diag.dumpSvc.ListRecentDumps(10)
	if len(dumpItems) == 0 {
		t.Fatalf("预期 dumps.Service 已落盘失败抓包文件")
	}
	rawDump, ok := diag.dumpSvc.ReadDumpContent(dumpItems[0].FileName)
	if !ok || !strings.Contains(rawDump, `"reference_owner_mismatch"`) || strings.Contains(rawDump, `"upstreamResponseBody": ""`) {
		t.Fatalf("落盘抓包应记录非空错误响应体: ok=%v body=%s", ok, rawDump)
	}
}

func TestResponsesKnownFamilyUnknownFieldAllowsBridgeConversion(t *testing.T) {
	h := newHarness(t)
	diag := &recordingGatewayDiag{}
	deps := h.deps
	deps.GatewayDiag = diag
	r := chi.NewRouter()
	reg := &stubReg{r: r}
	if err := inbound.NewResponses(deps).Register(reg); err != nil {
		t.Fatal(err)
	}
	reg.ApplyMounts()
	srv := httptest.NewServer(r)
	defer srv.Close()

	var chatHits atomic.Int32
	chatUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-bridge-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"bridged-known-type-ok"},"finish_reason":"stop"}]}`)
	}))
	defer chatUp.Close()

	// 仅配置 OpenAI Chat 上游（无原生 Responses 路由）
	h.addSiteAndRoute(t, "site-chat-only", chatUp.URL, "OpenAI", "gpt-4o", "gpt-4o", 1)

	// 1. 已知家族（reasoning）载荷齐全 + 携带未来未知扩展字段：
	// PolicyWarn 下 KnownType == true，应允许跨协议桥接到 OpenAI Chat 上游成功返回 200！
	knownWithExt := `{"model":"gpt-4o","input":[
		{"type":"message","id":"msg_u1","role":"user","content":[{"type":"input_text","text":"hi"}]},
		{"type":"reasoning","id":"rs_future_1","summary":[{"type":"summary_text","text":"think"}],"future_vendor_hint":"v2"}
	]}`
	resKnown := postJSON(t, srv.URL+"/v1/responses", "Bearer sk-client-test", "", knownWithExt)
	knownBody := string(mustRead(resKnown.Body))
	resKnown.Body.Close()
	if resKnown.StatusCode != http.StatusOK || !strings.Contains(knownBody, "bridged-known-type-ok") {
		t.Fatalf("已知家族携带未知扩展字段在无原生路由时应允许跨协议桥接: status=%d body=%s", resKnown.StatusCode, knownBody)
	}
	if chatHits.Load() != 1 {
		t.Fatalf("预期跨协议桥接命中 OpenAI Chat 上游 1 次, got %d", chatHits.Load())
	}
	diag.mu.Lock()
	if diag.admittedCount != 1 || len(diag.admittedFamilies) != 1 || len(diag.admittedFamilies[0]) != 1 || !diag.admittedFamilies[0][0].KnownType {
		diag.mu.Unlock()
		t.Fatalf("预期记录 KnownType=true 的遥测: admitted=%d families=%+v", diag.admittedCount, diag.admittedFamilies)
	}
	diag.mu.Unlock()

	// 2. 混合携带 KnownType=true 项与真正未知类型（KnownType=false）项：
	// 无原生 Responses 路由时，必须精准以真正未知的条目类型返回 400 unsupported_item_type_for_conversion！
	mixedPayload := `{"model":"gpt-4o","input":[
		{"type":"reasoning","id":"rs_future_2","summary":[],"future_vendor_hint":"v2"},
		{"type":"brand_new_widget_v9","id":"w_1","payload":"abc"}
	]}`
	resUnknown := postJSON(t, srv.URL+"/v1/responses", "Bearer sk-client-test", "", mixedPayload)
	unknownBody := string(mustRead(resUnknown.Body))
	resUnknown.Body.Close()
	if resUnknown.StatusCode != http.StatusBadRequest ||
		!strings.Contains(unknownBody, "unsupported_item_type_for_conversion") ||
		!strings.Contains(unknownBody, "brand_new_widget_v9") {
		t.Fatalf("包含真正未知类型时必须精准返回 400 unsupported_item_type_for_conversion(brand_new_widget_v9): status=%d body=%s", resUnknown.StatusCode, unknownBody)
	}
	if chatHits.Load() != 1 {
		t.Fatalf("含真正未知类型的请求不得转发到非原生上游: chatHits=%d", chatHits.Load())
	}
}

func TestResponsesSSEPreFirstByteQuotaErrorAndKeepaliveForwarding(t *testing.T) {
	h := newHarness(t)
	r := chi.NewRouter()
	reg := &stubReg{r: r}
	if err := inbound.NewResponses(h.deps).Register(reg); err != nil {
		t.Fatal(err)
	}
	reg.ApplyMounts()
	srv := httptest.NewServer(r)
	defer srv.Close()

	// 1. 上游返回 HTTP 200 SSE 但在首字节前发 response.failed(insufficient_balance)：
	// 客户端必须收到 HTTP 429 及含标准 code/type/message 的 JSON 错误体，而非 502 server_error。
	quotaUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"insufficient_balance\",\"message\":\"Token quota exhausted\"}}}\n\n")
	}))
	defer quotaUp.Close()
	h.addSiteAndRoute(t, "site-quota-sse", quotaUp.URL, "Responses", "claude-quota-test", "claude-opus-5-5", 1)

	resQ := postJSON(t, srv.URL+"/v1/responses", "Bearer sk-client-test", "", `{"model":"claude-quota-test","stream":true,"input":"hi"}`)
	qBody := string(mustRead(resQ.Body))
	resQ.Body.Close()
	if resQ.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("首字节前 SSE 配额错误应透传 HTTP 429, got status=%d body=%s", resQ.StatusCode, qBody)
	}
	var qDoc map[string]any
	if err := json.Unmarshal([]byte(qBody), &qDoc); err != nil {
		t.Fatalf("预期合法 JSON 错误体: %v (%s)", err, qBody)
	}
	errObj, _ := qDoc["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "insufficient_balance" || errObj["type"] != "rate_limit_error" {
		t.Fatalf("标准错误码/类型透传缺失: %s", qBody)
	}

	// 2. 长思考期间上游发 SSE 注释心跳帧 (: ping)，网关在已写响应头后透传 : keepalive 并正常完成流。
	kaUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_ka\",\"status\":\"in_progress\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"start\"}\n\n")
		_, _ = io.WriteString(w, ": ping\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ka\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_ka\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"start\"}]}]}}\n\n")
	}))
	defer kaUp.Close()
	h.addSiteAndRoute(t, "site-keepalive-sse", kaUp.URL, "Responses", "gpt-ka-test", "gpt-6.2-sol", 1)

	resKA := postJSON(t, srv.URL+"/v1/responses", "Bearer sk-client-test", "", `{"model":"gpt-ka-test","stream":true,"input":"hi"}`)
	kaBody := string(mustRead(resKA.Body))
	resKA.Body.Close()
	if resKA.StatusCode != http.StatusOK || !strings.Contains(kaBody, ": keepalive") || !strings.Contains(kaBody, "response.completed") {
		t.Fatalf("长思考保活注释帧应透传且正常收尾: status=%d body=%s", resKA.StatusCode, kaBody)
	}
}
