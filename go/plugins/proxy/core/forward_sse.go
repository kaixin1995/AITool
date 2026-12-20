package proxycore

// 非流式 SSE 透明聚合 + usage 提取 + 可用性判定（对齐 .NET ForwardAsync
// 非流式分支与 HasUsableResponse / ExtractUsageMetrics / BuildFailureMessage）。

import (
	"encoding/json"
	"net/http"
	"sort"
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

// geminiSSEHasFinishReason Gemini SSE 完整性门槛（解析 JSON payload 并检查正常 finishReason：仅 STOP / MAX_TOKENS，排除 SAFETY 等失败终态及 error 封套）。
func geminiSSEHasFinishReason(sseText string) bool {
	hasNormalFinish := false
	for _, evt := range splitSSEEvents(sseText) {
		payload := strings.TrimSpace(evt)
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var root map[string]any
		if json.Unmarshal([]byte(payload), &root) != nil {
			continue
		}
		if errVal, has := root["error"]; has && errVal != nil {
			return false
		}
		if wrapped, ok := root["response"].(map[string]any); ok {
			if errVal, has := wrapped["error"]; has && errVal != nil {
				return false
			}
		}
		for _, c := range candidatesOf(root) {
			cand, _ := c.(map[string]any)
			fr, _ := cand["finishReason"].(string)
			if strings.TrimSpace(fr) == "" {
				fr, _ = cand["finish_reason"].(string)
			}
			upper := strings.ToUpper(strings.TrimSpace(fr))
			if upper == "" {
				continue
			}
			if upper == "STOP" || upper == "MAX_TOKENS" {
				hasNormalFinish = true
			} else {
				return false
			}
		}
	}
	return hasNormalFinish
}

// extractResponsesCompletion Responses SSE → response.completed / response.incomplete 载荷。
// 空输出时优先用 output_item.done 已完成条目，其次用 output_text.delta 重建 assistant message。
func extractResponsesCompletion(sseText string) string {
	var completed map[string]any
	var deltas strings.Builder
	completedItems := map[int]map[string]any{}
	for _, evt := range splitSSEEvents(sseText) {
		payload := strings.TrimSpace(evt)
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var root map[string]any
		if json.Unmarshal([]byte(payload), &root) != nil {
			continue
		}
		switch t, _ := root["type"].(string); strings.ToLower(t) {
		case "response.output_item.done":
			item, _ := root["item"].(map[string]any)
			idxF, okIdx := root["output_index"].(float64)
			if item != nil && okIdx && int(idxF) >= 0 {
				if isCompletedResponseItemValid(item) {
					completedItems[int(idxF)] = item
				}
			}
		case "response.completed", "response.incomplete":
			if respObj, ok := root["response"].(map[string]any); ok {
				if strings.EqualFold(t, "response.completed") || completed == nil {
					completed = respObj
				}
			} else if strings.EqualFold(t, "response.completed") || completed == nil {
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
	if emptyOutput(completed) && len(completedItems) > 0 {
		indices := make([]int, 0, len(completedItems))
		for idx := range completedItems {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		items := make([]any, 0, len(indices))
		for _, idx := range indices {
			items = append(items, completedItems[idx])
		}
		completed["output"] = items
	}
	// output 为空 → delta 重建 assistant message
	if emptyOutput(completed) && deltas.Len() > 0 {
		completed["output"] = []any{map[string]any{
			"type": "message", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": deltas.String()}},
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

func isCompletedResponseItemValid(item map[string]any) bool {
	typ, _ := item["type"].(string)
	switch typ {
	case "message":
		content, _ := item["content"].([]any)
		for _, part := range content {
			m, _ := part.(map[string]any)
			if m == nil {
				continue
			}
			if pt, _ := m["type"].(string); pt == "output_text" || pt == "text" || pt == "refusal" {
				return true
			}
		}
		return false
	case "function_call":
		cid, _ := item["call_id"].(string)
		name, _ := item["name"].(string)
		_, hasArgs := item["arguments"].(string)
		return strings.TrimSpace(cid) != "" && strings.TrimSpace(name) != "" && hasArgs
	case "custom_tool_call":
		cid, _ := item["call_id"].(string)
		name, _ := item["name"].(string)
		_, hasIn := item["input"].(string)
		return strings.TrimSpace(cid) != "" && strings.TrimSpace(name) != "" && hasIn
	case "compaction", "compaction_summary":
		enc, _ := item["encrypted_content"].(string)
		return strings.TrimSpace(enc) != ""
	case "reasoning":
		_, hasSummary := item["summary"].([]any)
		_, hasEnc := item["encrypted_content"].(string)
		return hasSummary || hasEnc
	case "web_search_call":
		_, hasAction := item["action"].(map[string]any)
		return hasAction
	default:
		return false
	}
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
				for _, rk := range []string{"reasoning_content", "reasoning", "thinking"} {
					if t, ok := msg[rk].(string); ok && t != "" {
						a.reasoning.WriteString(t)
						break
					}
				}
				a.feedToolCalls(msg["tool_calls"])
			}
			continue
		}
		if t, ok := delta["content"].(string); ok {
			a.content.WriteString(t)
		}
		for _, rk := range []string{"reasoning_content", "reasoning", "thinking"} {
			if t, ok := delta[rk].(string); ok && t != "" {
				a.reasoning.WriteString(t)
				break
			}
		}
		a.feedToolCalls(delta["tool_calls"])
	}
}

func (a *chatAgg) feedToolCalls(raw any) {
	tcs, ok := raw.([]any)
	if !ok {
		return
	}
	for i, tc := range tcs {
		toolCall, _ := tc.(map[string]any)
		if toolCall == nil {
			continue
		}
		idx := i
		if idxF, hasIdx := toolCall["index"].(float64); hasIdx {
			idx = int(idxF)
		}
		st := a.tools[idx]
		if st == nil {
			if a.tools == nil {
				a.tools = map[int]*chatToolAgg{}
			}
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

func (a *chatAgg) build() map[string]any {
	message := map[string]any{"role": "assistant", "content": a.content.String()}
	if a.reasoning.Len() > 0 {
		message["reasoning_content"] = a.reasoning.String()
	}
	if len(a.tools) > 0 {
		indices := make([]int, 0, len(a.tools))
		for idx := range a.tools {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		tools := make([]map[string]any, 0, len(indices))
		for _, idx := range indices {
			t := a.tools[idx]
			args := t.arguments.String()
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			fn := map[string]any{"name": t.name, "arguments": args}
			tools = append(tools, map[string]any{"id": t.id, "type": "function", "function": fn})
		}
		message["tool_calls"] = tools
		if a.content.Len() == 0 {
			message["content"] = nil
		}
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

// splitSSEEvents 按 SSE 事件块及 data: 行切分事件载荷（兼容多行 data JSON 与无空行连续 data:）。
func splitSSEEvents(sseText string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for _, rawLine := range strings.Split(sseText, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "data:") {
			part := strings.TrimPrefix(line[5:], " ")
			if cur.Len() > 0 {
				prev := strings.TrimSpace(cur.String())
				if prev == "[DONE]" || strings.TrimSpace(part) == "[DONE]" || json.Valid([]byte(prev)) {
					flush()
				} else {
					cur.WriteByte('\n')
				}
			}
			cur.WriteString(part)
		}
	}
	flush()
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

// ExtractUsage 统一 usage 口径（对齐 .NET ExtractUsageFromElement）：
// Anthropic input_tokens 原样保留；OpenAI/Responses/Gemini 从总输入扣除 cached；cached 独立。
func ExtractUsage(body []byte, protocolType string) (int64, int64, int64) {
	if strings.EqualFold(protocolType, "Gemini") && looksLikeSSE(body) {
		var maxPromptTotal, maxCached, maxOut int64
		for _, evt := range splitSSEEvents(string(body)) {
			if i, c, o, ok := extractUsageFromSSEPayload(strings.TrimSpace(evt), protocolType); ok {
				promptTotal := i + c
				if promptTotal > maxPromptTotal {
					maxPromptTotal = promptTotal
				}
				if c > maxCached {
					maxCached = c
				}
				if o > maxOut {
					maxOut = o
				}
			}
		}
		netIn := maxPromptTotal - maxCached
		if netIn < 0 {
			netIn = 0
		}
		return netIn, maxCached, maxOut
	}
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
		prompt := num(u["promptTokenCount"])
		if prompt == 0 {
			prompt = num(u["prompt_token_count"])
		}
		cached = num(u["cachedContentTokenCount"])
		if cached == 0 {
			cached = num(u["cached_content_token_count"])
		}
		candidates := num(u["candidatesTokenCount"])
		if candidates == 0 {
			candidates = num(u["candidates_token_count"])
		}
		if candidates == 0 {
			candidates = num(u["outputTokenCount"])
		}
		if candidates == 0 {
			candidates = num(u["output_token_count"])
		}
		thoughts := num(u["thoughtsTokenCount"])
		if thoughts == 0 {
			thoughts = num(u["thoughts_token_count"])
		}
		input = prompt - cached
		if input < 0 {
			input = 0
		}
		output = candidates + thoughts
		return input, cached, output
	}
	// OpenAI / Responses：prompt_tokens 已含缓存 → 落库减去（Input 不含缓存的新输入）
	input = num(u["input_tokens"])
	if input == 0 {
		input = num(u["prompt_tokens"])
	}
	if d, ok := u["input_tokens_details"].(map[string]any); ok {
		cached = num(d["cached_tokens"]) + num(d["cached_creation_tokens"]) + num(d["cache_write_tokens"])
	}
	if cached == 0 {
		if d, ok := u["prompt_tokens_details"].(map[string]any); ok {
			cached = num(d["cached_tokens"]) + num(d["cached_creation_tokens"]) + num(d["cache_write_tokens"])
		}
	}
	if cached == 0 {
		cached = num(u["cached_tokens"])
	}
	output = num(u["output_tokens"])
	if output == 0 {
		output = num(u["completion_tokens"])
	}
	if cached > 0 {
		input -= cached
		if input < 0 {
			input = 0
		}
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
	if errVal, has := root["error"]; has && errVal != nil {
		return false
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
