package proxycore

// 非流式 SSE 透明聚合 + usage 提取 + 可用性判定（对齐 .NET ForwardAsync
// 非流式分支与 HasUsableResponse / ExtractUsageMetrics / BuildFailureMessage）。

import (
	"encoding/json"
	"net/http"
	"strings"
)

// aggregateIfSSE 上游对非流式请求回了 SSE → 透明聚合；失败返回 nil（调用方按
// 不可用响应处理）；Gemini 缺 finishReason 直接判上游流不完整（nil）。
func aggregateIfSSE(protocolType string, resp *http.Response, raw []byte) []byte {
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(strings.ToLower(ct), "text/event-stream") &&
		!looksLikeSSE(raw) {
		return nil
	}
	if strings.EqualFold(protocolType, "Gemini") {
		if !geminiSSEHasFinishReason(string(raw)) {
			return nil
		}
		return raw // Gemini SSE 聚合在 Phase 4 桥接层处理；此处仅作完整性门槛
	}
	if out := extractResponsesCompletion(string(raw)); out != "" {
		return []byte(out)
	}
	if out := aggregateChatSSE(string(raw)); out != "" {
		return []byte(out)
	}
	return nil
}

func looksLikeSSE(raw []byte) bool {
	head := string(raw)
	if len(head) > 512 {
		head = head[:512]
	}
	return strings.Contains(head, "data:") || strings.Contains(head, "event:")
}

// geminiSSEHasFinishReason Gemini SSE 完整性门槛（存在 finishReason 即完整）。
func geminiSSEHasFinishReason(sseText string) bool {
	return strings.Contains(sseText, `"finishReason"`) || strings.Contains(sseText, "finishReason")
}

// extractResponsesCompletion Responses SSE → response.completed 载荷。
// 空输出时用 output_text.delta 重建 assistant message（对齐 .NET
// TryExtractResponsesCompletion + RebuildResponseWithDeltaMessage）。
func extractResponsesCompletion(sseText string) string {
	var completed map[string]any
	var deltas strings.Builder
	for _, evt := range splitSSEEvents(sseText) {
		payload := strings.TrimSpace(evt)
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var root map[string]any
		if json.Unmarshal([]byte(payload), &root) != nil {
			continue
		}
		switch t, _ := root["type"].(string); t {
		case "response.completed":
			if respObj, ok := root["response"].(map[string]any); ok {
				completed = respObj
			} else {
				completed = root
			}
		case "response.output_text.delta":
			if d, ok := root["delta"].(string); ok {
				deltas.WriteString(d)
			}
		}
	}
	if completed == nil {
		return ""
	}
	// output 为空 → delta 重建 assistant message
	if emptyOutput(completed) && deltas.Len() > 0 {
		completed["output"] = []map[string]any{{
			"type": "message", "role": "assistant",
			"content": []map[string]any{{"type": "output_text", "text": deltas.String()}},
		}}
	}
	if emptyOutput(completed) {
		return ""
	}
	out, err := json.Marshal(completed)
	if err != nil {
		return ""
	}
	return string(out)
}

func emptyOutput(respObj map[string]any) bool {
	output, _ := respObj["output"].([]any)
	return len(output) == 0
}

// aggregateChatSSE Chat 增量流聚合为完整 completion JSON（content/reasoning/tool_calls）。
func aggregateChatSSE(sseText string) string {
	var agg chatAgg
	seenDone := false
	for _, evt := range splitSSEEvents(sseText) {
		payload := strings.TrimSpace(evt)
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			seenDone = true
			continue
		}
		var root map[string]any
		if json.Unmarshal([]byte(payload), &root) != nil {
			continue
		}
		agg.feed(root)
	}
	if !seenDone && agg.empty() {
		return ""
	}
	out, err := json.Marshal(agg.build())
	if err != nil {
		return ""
	}
	return string(out)
}

type chatToolAgg struct {
	id        string
	name      string
	arguments strings.Builder
}

type chatAgg struct {
	content   strings.Builder
	reasoning strings.Builder
	tools     map[int]*chatToolAgg
	finish    string
	model     string
	id        string
	usage     map[string]any
	sawChoice bool
}

func (a *chatAgg) empty() bool { return !a.sawChoice && a.usage == nil }

func (a *chatAgg) feed(root map[string]any) {
	if u, ok := root["usage"].(map[string]any); ok {
		a.usage = u
	}
	choices, _ := root["choices"].([]any)
	for _, c := range choices {
		a.sawChoice = true
		choice, _ := c.(map[string]any)
		if v, ok := root["model"].(string); ok && a.model == "" {
			a.model = v
		}
		if v, ok := root["id"].(string); ok && a.id == "" {
			a.id = v
		}
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
			a.finish = fr
		}
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			// 非流式形态混入：直接取 message
			if msg, ok := choice["message"].(map[string]any); ok {
				if t, ok := msg["content"].(string); ok {
					a.content.WriteString(t)
				}
			}
			continue
		}
		if t, ok := delta["content"].(string); ok {
			a.content.WriteString(t)
		}
		if t, ok := delta["reasoning_content"].(string); ok {
			a.reasoning.WriteString(t)
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, tc := range tcs {
				toolCall, _ := tc.(map[string]any)
				idxF, _ := toolCall["index"].(float64)
				idx := int(idxF)
				st := a.tools[idx]
				if st == nil {
					st = &chatToolAgg{}
					a.tools[idx] = st
				}
				if v, ok := toolCall["id"].(string); ok && v != "" {
					st.id = v
				}
				if fn, ok := toolCall["function"].(map[string]any); ok {
					if v, ok := fn["name"].(string); ok && v != "" {
						st.name = v
					}
					if v, ok := fn["arguments"].(string); ok {
						st.arguments.WriteString(v)
					}
				}
			}
		}
	}
}

func (a *chatAgg) build() map[string]any {
	message := map[string]any{"role": "assistant", "content": a.content.String()}
	if a.reasoning.Len() > 0 {
		message["reasoning_content"] = a.reasoning.String()
	}
	if len(a.tools) > 0 {
		tools := []map[string]any{}
		for i := 0; i < len(a.tools); i++ {
			if t, ok := a.tools[i]; ok {
				fn := map[string]any{"name": t.name, "arguments": t.arguments.String()}
				tools = append(tools, map[string]any{"id": t.id, "type": "function", "function": fn})
			}
		}
		message["tool_calls"] = tools
		message["content"] = nil
	}
	if a.finish == "" {
		a.finish = "stop"
	}
	out := map[string]any{
		"id": a.id, "object": "chat.completion",
		"model": a.model,
		"choices": []map[string]any{{
			"index": 0, "message": message, "finish_reason": a.finish,
		}},
	}
	if a.usage != nil {
		out["usage"] = a.usage
	}
	return out
}

// splitSSEEvents 按 data: 行切分事件载荷（宽容解析：无空格 data: 兼容）。
func splitSSEEvents(sseText string) []string {
	var out []string
	for _, line := range strings.Split(sseText, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "data:") {
			out = append(out, strings.TrimPrefix(line[5:], " "))
		}
	}
	return out
}

// extractUsageObjectFromRoot 从 OpenAI/Responses/Anthropic/Gemini 的单块或整包 JSON 根对象提取 usage map。
func extractUsageObjectFromRoot(root map[string]any, protocolType string) (map[string]any, string, bool) {
	if root == nil {
		return nil, protocolType, false
	}
	if u, ok := root["usage"].(map[string]any); ok && u != nil {
		return u, protocolType, true
	}
	if resp, ok := root["response"].(map[string]any); ok && resp != nil {
		if u, ok := resp["usage"].(map[string]any); ok && u != nil {
			return u, protocolType, true
		}
		if u, ok := resp["usageMetadata"].(map[string]any); ok && u != nil {
			return u, "Gemini", true
		}
	}
	if msg, ok := root["message"].(map[string]any); ok && msg != nil {
		if u, ok := msg["usage"].(map[string]any); ok && u != nil {
			return u, protocolType, true
		}
	}
	if u, ok := root["usageMetadata"].(map[string]any); ok && u != nil {
		return u, "Gemini", true
	}
	return nil, protocolType, false
}

// extractUsageFromSSEPayload 流式块 usage 提取（兼容 OpenAI/Responses response.usage / Anthropic message.usage / Gemini usageMetadata）。
func extractUsageFromSSEPayload(payload, protocolType string) (int64, int64, int64, bool) {
	var root map[string]any
	if json.Unmarshal([]byte(payload), &root) != nil {
		return 0, 0, 0, false
	}
	u, proto, ok := extractUsageObjectFromRoot(root, protocolType)
	if !ok {
		return 0, 0, 0, false
	}
	in, cached, outp := extractUsageFromMap(u, proto)
	return in, cached, outp, true
}

// ExtractUsage 统一 usage 口径（对齐 .NET ExtractUsageFromElement，PC-06 修正后语义）：
// Anthropic input 原样保留（不扣缓存）；OpenAI/Responses/Gemini input 含缓存原样，
// cached 字段独立；total = input+cached+output 由调用方落库合并。
func ExtractUsage(body []byte, protocolType string) (int64, int64, int64) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return 0, 0, 0
	}
	if u, proto, ok := extractUsageObjectFromRoot(root, protocolType); ok {
		in, cached, outp := extractUsageFromMap(u, proto)
		return in, cached, outp
	}
	return 0, 0, 0
}

func num(v any) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case json.Number:
		n, _ := t.Int64()
		return n
	}
	return 0
}

func extractUsageFromMap(u map[string]any, protocolType string) (int64, int64, int64) {
	var input, cached, output int64
	if strings.EqualFold(protocolType, "Anthropic") {
		input = num(u["input_tokens"])
		cacheRead := num(u["cache_read_input_tokens"])
		cacheWrite := num(u["cache_creation_input_tokens"])
		if cacheWrite == 0 {
			cacheWrite = num(u["cached_creation_tokens"])
			if cacheWrite == 0 {
				cacheWrite = num(u["cache_write_tokens"])
			}
		}
		cached = cacheRead + cacheWrite
		output = num(u["output_tokens"])
		return input, cached, output
	}
	if strings.EqualFold(protocolType, "Gemini") {
		input = num(u["promptTokenCount"])
		cached = num(u["cachedContentTokenCount"])
		output = num(u["candidatesTokenCount"])
		if output == 0 {
			output = num(u["outputTokenCount"])
		}
		return input, cached, output
	}
	// OpenAI / Responses：prompt_tokens 已含缓存 → 落库减去（Input 不含缓存的新输入）
	input = num(u["input_tokens"])
	if input == 0 {
		input = num(u["prompt_tokens"])
	}
	if d, ok := u["input_tokens_details"].(map[string]any); ok {
		cached = num(d["cached_tokens"])
	}
	if cached == 0 {
		if d, ok := u["prompt_tokens_details"].(map[string]any); ok {
			cached = num(d["cached_tokens"])
		}
	}
	output = num(u["output_tokens"])
	if output == 0 {
		output = num(u["completion_tokens"])
	}
	if cached > 0 && cached <= input {
		input -= cached
	}
	return input, cached, output
}

// ExtractUsageFromChunk 原始 SSE 块或单条事件 JSON 载荷中的 usage 提取（流式扫描用）。
func ExtractUsageFromChunk(chunk []byte, protocolType string) (int64, int64, int64, bool) {
	text := strings.TrimSpace(string(chunk))
	if text == "" {
		return 0, 0, 0, false
	}
	if strings.HasPrefix(text, "{") {
		return extractUsageFromSSEPayload(text, protocolType)
	}
	for _, evt := range splitSSEEvents(text) {
		if in, cached, out, ok := extractUsageFromSSEPayload(strings.TrimSpace(evt), protocolType); ok {
			return in, cached, out, true
		}
	}
	return 0, 0, 0, false
}

// hasUsableResponse 可用性判定（对齐 .NET HasUsableResponse）。
func hasUsableResponse(body []byte, protocolType string) bool {
	if strings.TrimSpace(string(body)) == "" {
		return false
	}
	trimmed := strings.TrimLeft(string(body), " \t\r\n")
	if strings.EqualFold(protocolType, "Gemini") &&
		(strings.HasPrefix(trimmed, "data:") || strings.HasPrefix(trimmed, "event:")) {
		return geminiSSEHasFinishReason(string(body))
	}
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return false
	}
	if _, has := root["error"]; has {
		if _, isNull := root["error"]; isNull {
			return false
		}
		if root["error"] != nil {
			return false
		}
	}
	if st, ok := root["status"].(string); ok &&
		(strings.EqualFold(st, "failed") || strings.EqualFold(st, "cancelled")) {
		return false
	}
	if strings.EqualFold(protocolType, "Anthropic") {
		content, _ := root["content"].([]any)
		return len(content) > 0
	}
	if strings.EqualFold(protocolType, "Gemini") {
		candidates := candidatesOf(root)
		return len(candidates) > 0
	}
	if choices, _ := root["choices"].([]any); len(choices) > 0 {
		return true
	}
	if output, _ := root["output"].([]any); len(output) > 0 {
		return true
	}
	if msg, ok := root["output_text"].(string); ok && msg != "" {
		return true
	}
	return false
}

func candidatesOf(root map[string]any) []any {
	if wrapped, ok := root["response"].(map[string]any); ok {
		if c, ok := wrapped["candidates"].([]any); ok {
			return c
		}
	}
	c, _ := root["candidates"].([]any)
	return c
}

// buildFailureMessage 失败信息提取（error.message / promptFeedback / status）。
func buildFailureMessage(body []byte, protocolType string) string {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return "上游返回不可解析响应"
	}
	if e, ok := root["error"].(map[string]any); ok {
		if m, ok := e["message"].(string); ok && m != "" {
			return m
		}
	}
	if m, ok := root["message"].(string); ok && m != "" {
		return m
	}
	if pf, ok := root["promptFeedback"].(map[string]any); ok {
		if b, _ := json.Marshal(pf); len(b) > 0 && string(b) != "{}" {
			return "promptFeedback: " + string(b)
		}
	}
	if st, ok := root["status"].(string); ok && st != "" {
		return "status: " + st
	}
	return "上游返回无可用内容"
}
