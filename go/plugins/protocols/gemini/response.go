package gemini

// Gemini 响应转换（对齐 .NET ProxyProtocolBridge.GeminiResponse.cs 非流式 + SSE 聚合分支）。
// 上游统一走 alt=sse（端点指纹对齐官方 CLI）：SSE 形态响应体自动聚合为单个响应。
// 失败约定：返回 errConvFailedG（对齐 .NET null），调用方按转换失败回退。

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var errConvFailedG = errors.New("gemini: 响应转换失败（回退透传）")

// BuildAnthropicResponseFromGemini Gemini 非流式响应 → Anthropic Messages。
func BuildAnthropicResponseFromGemini(body []byte, modelName string) ([]byte, error) {
	// SSE 形态自动聚合。
	if looksLikeGeminiSse(body) {
		return BuildAnthropicResponseFromGeminiSSE(string(body), modelName)
	}
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return nil, errConvFailedG
	}
	response := unwrapGeminiResponse(root)
	if reason := detectGeminiErrorEnvelope(root, response); reason != "" {
		return nil, errConvFailedG
	}
	candidate := firstCandidate(response)
	if len(candidate) == 0 || isGeminiFailedFinish(candidate) {
		return nil, errConvFailedG
	}
	parts := candidateParts(candidate)
	usageMetadata := responseUsageMetadata(response, candidate)

	content, hasToolUse, err := buildAnthropicContentFromParts(parts)
	if err != nil {
		return nil, err
	}
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": ""})
	}
	usage := buildAnthropicUsageFromGemini(usageMetadata)
	stopReason := "end_turn"
	if hasToolUse && strings.EqualFold(str(candidate["finishReason"]), "STOP") {
		stopReason = "tool_use"
	} else if strings.EqualFold(str(candidate["finishReason"]), "MAX_TOKENS") {
		stopReason = "max_tokens"
	}
	return json.Marshal(map[string]any{
		"id": "msg_" + newRandHex(32), "type": "message", "role": "assistant",
		"model": modelName, "content": content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage":         usage,
	})
}

// buildAnthropicContentFromParts parts → Anthropic 内容块。
func buildAnthropicContentFromParts(parts []any) ([]any, bool, error) {
	content := []any{}
	hasToolUse := false
	for _, partNode := range parts {
		part, isObj := partNode.(map[string]any)
		if !isObj {
			continue
		}
		if b, isBool := part["thought"].(bool); isBool && b {
			if isGeminiThoughtSignaturePlaceholder(part) {
				continue
			}
			thinkingBlock := map[string]any{
				"type": "thinking", "thinking": str(part["text"]),
			}
			if signature := str(part["thoughtSignature"]); signature != "" &&
				signature != SkipThoughtSignatureValidator {
				thinkingBlock["thoughtSignature"] = signature
			}
			content = append(content, thinkingBlock)
		} else if _, hasText := part["text"]; hasText {
			if isGeminiThoughtSignaturePlaceholder(part) {
				continue
			}
			content = append(content, map[string]any{
				"type": "text", "text": str(part["text"]),
			})
		} else if functionCall, isFC := part["functionCall"].(map[string]any); isFC {
			hasToolUse = true
			id := str(functionCall["id"])
			if id == "" {
				id = "toolu_" + newRandHex(32)
			}
			content = append(content, map[string]any{
				"type": "tool_use", "id": id,
				"name":  orDef(str(functionCall["name"]), ""),
				"input": removeNullFields(withDefaultObj(functionCall["args"])),
			})
		} else if inline, isInline := part["inlineData"].(map[string]any); isInline {
			content = append(content, map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": orDef(str(inline["mimeType"]), "image/png"),
					"data":       orDef(str(inline["data"]), ""),
				},
			})
		}
	}
	return content, hasToolUse, nil
}

// BuildOpenAIResponseFromGemini Gemini 非流式响应 → OpenAI Chat Completions。
func BuildOpenAIResponseFromGemini(body []byte, modelName string) ([]byte, error) {
	if looksLikeGeminiSse(body) {
		return BuildOpenAIResponseFromGeminiSSE(string(body), modelName)
	}
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return nil, errConvFailedG
	}
	response := unwrapGeminiResponse(root)
	if reason := detectGeminiErrorEnvelope(root, response); reason != "" {
		return nil, errConvFailedG
	}
	candidate := firstCandidate(response)
	if len(candidate) == 0 || isGeminiFailedFinish(candidate) {
		return nil, errConvFailedG
	}
	parts := candidateParts(candidate)
	usageMetadata := responseUsageMetadata(response, candidate)

	var textBuilder, reasoningBuilder strings.Builder
	var toolCalls []any
	hasToolUse := false
	for _, partNode := range parts {
		part, isObj := partNode.(map[string]any)
		if !isObj {
			continue
		}
		if b, isBool := part["thought"].(bool); isBool && b {
			if isGeminiThoughtSignaturePlaceholder(part) {
				continue
			}
			if reasoningBuilder.Len() > 0 {
				reasoningBuilder.WriteString("\n\n")
			}
			reasoningBuilder.WriteString(str(part["text"]))
		} else if _, hasText := part["text"]; hasText {
			if isGeminiThoughtSignaturePlaceholder(part) {
				continue
			}
			textBuilder.WriteString(str(part["text"]))
		} else if functionCall, isFC := part["functionCall"].(map[string]any); isFC {
			hasToolUse = true
			id := str(functionCall["id"])
			if id == "" {
				id = "call_" + newRandHex(32)
			}
			argsJSON, _ := json.Marshal(withDefaultObj(functionCall["args"]))
			toolCalls = append(toolCalls, map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{
					"name":      orDef(str(functionCall["name"]), ""),
					"arguments": string(argsJSON),
				},
			})
		} else if inline, isInline := part["inlineData"].(map[string]any); isInline {
			mime := orDef(str(inline["mimeType"]), "image/png")
			textBuilder.WriteString(fmt.Sprintf("![gemini-generated-content](data:%s;base64,%s)", mime, orDef(str(inline["data"]), "")))
		}
	}

	message := map[string]any{"role": "assistant"}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
		if textBuilder.Len() > 0 {
			message["content"] = textBuilder.String()
		} else {
			message["content"] = nil
		}
	} else {
		message["content"] = textBuilder.String()
	}
	if reasoningBuilder.Len() > 0 {
		message["reasoning_content"] = reasoningBuilder.String()
	}

	payload := map[string]any{
		"id":      "chatcmpl-" + newRandHex(32),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   modelName,
		"choices": []any{map[string]any{
			"index": 0, "message": message,
			"finish_reason": resolveOpenAIFinishReason(str(candidate["finishReason"]), hasToolUse),
		}},
	}
	if usageMetadata != nil && hasGeminiUsageCounts(usageMetadata) {
		usage := buildAnthropicUsageFromGemini(usageMetadata)
		input := intFromAny(usage["input_tokens"])
		cached := intFromAny(usage["cache_read_input_tokens"])
		output := intFromAny(usage["output_tokens"])
		payload["usage"] = map[string]any{
			"prompt_tokens":     input + cached,
			"completion_tokens": output,
			"total_tokens":      input + cached + output,
			"prompt_tokens_details": map[string]any{
				"cached_tokens": cached,
			},
		}
	}
	return json.Marshal(payload)
}

// BuildAnthropicResponseFromGeminiSSE Gemini SSE → Anthropic 非流式响应（截断流失败）。
func BuildAnthropicResponseFromGeminiSSE(sseText, modelName string) ([]byte, error) {
	state := newGeminiToAnthropicStreamState()
	content := []any{}
	hasToolUse := false
	conversionFailed := false

	for _, payload := range extractGeminiSseDataPayloads(sseText) {
		root := parseJSONObj(payload)
		if root == nil {
			conversionFailed = true
			continue
		}
		response := unwrapGeminiResponse(root)
		if reason := detectGeminiErrorEnvelope(root, response); reason != "" {
			return nil, errConvFailedG
		}
		if usageMetadata := mapOf(response["usageMetadata"]); usageMetadata != nil {
			if prompt, ok := readGeminiUsageInteger(usageMetadata, "promptTokenCount", "prompt_token_count"); ok {
				p := prompt
				state.PromptTokens = &p
			}
			input, cached, candidates, thoughts := updateGeminiUsage(usageMetadata,
				state.InputTokens, state.CachedTokens, state.CandidatesTokens, state.ThoughtsTokens)
			if state.PromptTokens != nil {
				state.InputTokens = maxInt(0, *state.PromptTokens-cached)
			} else {
				state.InputTokens = input
			}
			state.CachedTokens = cached
			state.CandidatesTokens, state.ThoughtsTokens = candidates, thoughts
			state.OutputTokens = candidates + thoughts
		}
		candidate := firstCandidate(response)
		if isGeminiFailedFinish(candidate) {
			return nil, errConvFailedG
		}
		parts := candidateParts(candidate)
		blocks, toolFlag, err := buildAnthropicContentFromParts(parts)
		if err != nil {
			return nil, err
		}
		content = mergeAnthropicBlocks(content, blocks)
		if toolFlag {
			hasToolUse = true
		}
		if finish := str(candidate["finishReason"]); finish != "" && state.FinishReason == "" {
			state.FinishReason = finish
		}
	}
	if conversionFailed || state.FinishReason == "" {
		return nil, errConvFailedG
	}

	usage := buildAnthropicUsageObject(state.InputTokens, state.CachedTokens, state.OutputTokens)
	stopReason := "end_turn"
	if hasToolUse && strings.EqualFold(state.FinishReason, "STOP") {
		stopReason = "tool_use"
	} else if strings.EqualFold(state.FinishReason, "MAX_TOKENS") {
		stopReason = "max_tokens"
	}
	return json.Marshal(map[string]any{
		"id": state.MessageID, "type": "message", "role": "assistant",
		"content": content, "model": modelName,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage":         usage,
	})
}

// BuildOpenAIResponseFromGeminiSSE Gemini SSE → OpenAI 非流式响应（截断流失败）。
func BuildOpenAIResponseFromGeminiSSE(sseText, modelName string) ([]byte, error) {
	state := newGeminiToOpenAiStreamState()
	var textBuilder, reasoningBuilder strings.Builder
	var toolCalls []any
	hasToolUse := false
	conversionFailed := false

	for _, payload := range extractGeminiSseDataPayloads(sseText) {
		root := parseJSONObj(payload)
		if root == nil {
			conversionFailed = true
			continue
		}
		response := unwrapGeminiResponse(root)
		if reason := detectGeminiErrorEnvelope(root, response); reason != "" {
			return nil, errConvFailedG
		}
		if usageMetadata := mapOf(response["usageMetadata"]); usageMetadata != nil {
			if prompt, ok := readGeminiUsageInteger(usageMetadata, "promptTokenCount", "prompt_token_count"); ok {
				p := prompt
				state.PromptTokens = &p
			}
			input, cached, candidates, thoughts := updateGeminiUsage(usageMetadata,
				state.InputTokens, state.CachedTokens, state.CandidatesTokens, state.ThoughtsTokens)
			if state.PromptTokens != nil {
				state.InputTokens = maxInt(0, *state.PromptTokens-cached)
			} else {
				state.InputTokens = input
			}
			state.CachedTokens = cached
			state.CandidatesTokens, state.ThoughtsTokens = candidates, thoughts
			state.OutputTokens = candidates + thoughts
		}
		candidate := firstCandidate(response)
		if isGeminiFailedFinish(candidate) {
			return nil, errConvFailedG
		}
		for _, partNode := range candidateParts(candidate) {
			part, isObj := partNode.(map[string]any)
			if !isObj {
				continue
			}
			if b, isBool := part["thought"].(bool); isBool && b {
				if isGeminiThoughtSignaturePlaceholder(part) {
					continue
				}
				reasoningBuilder.WriteString(str(part["text"]))
			} else if _, hasText := part["text"]; hasText {
				if isGeminiThoughtSignaturePlaceholder(part) {
					continue
				}
				textBuilder.WriteString(str(part["text"]))
			} else if functionCall, isFC := part["functionCall"].(map[string]any); isFC {
				hasToolUse = true
				id := str(functionCall["id"])
				if id == "" {
					id = "call_" + newRandHex(32)
				}
				argsJSON, _ := json.Marshal(withDefaultObj(functionCall["args"]))
				toolCalls = append(toolCalls, map[string]any{
					"id": id, "type": "function",
					"function": map[string]any{
						"name":      orDef(str(functionCall["name"]), ""),
						"arguments": string(argsJSON),
					},
				})
			} else if inline, isInline := part["inlineData"].(map[string]any); isInline {
				mime := orDef(str(inline["mimeType"]), "image/png")
				textBuilder.WriteString(fmt.Sprintf("![gemini-generated-content](data:%s;base64,%s)", mime, orDef(str(inline["data"]), "")))
			}
		}
		if finish := str(candidate["finishReason"]); finish != "" && state.FinishReason == "" {
			state.FinishReason = finish
		}
	}

	if conversionFailed || state.FinishReason == "" {
		return nil, errConvFailedG
	}
	message := map[string]any{"role": "assistant"}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
		if textBuilder.Len() > 0 {
			message["content"] = textBuilder.String()
		} else {
			message["content"] = nil
		}
	} else {
		message["content"] = textBuilder.String()
	}
	if reasoningBuilder.Len() > 0 {
		message["reasoning_content"] = reasoningBuilder.String()
	}
	return json.Marshal(map[string]any{
		"id":      "chatcmpl-" + newRandHex(32),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   modelName,
		"choices": []any{map[string]any{
			"index": 0, "message": message,
			"finish_reason": resolveOpenAIFinishReason(state.FinishReason, hasToolUse),
		}},
		"usage": map[string]any{
			"prompt_tokens":     state.InputTokens + state.CachedTokens,
			"completion_tokens": state.OutputTokens,
			"total_tokens":      state.InputTokens + state.CachedTokens + state.OutputTokens,
			"prompt_tokens_details": map[string]any{
				"cached_tokens": state.CachedTokens,
			},
		},
	})
}

// mergeAnthropicBlocks 合并连续同类 text / thinking 块（避免 Gemini SSE 逐片输出造成数百碎片块）。
func mergeAnthropicBlocks(dst, incoming []any) []any {
	for _, b := range incoming {
		cur, ok := b.(map[string]any)
		if !ok || len(dst) == 0 {
			dst = append(dst, b)
			continue
		}
		prev, okPrev := dst[len(dst)-1].(map[string]any)
		if !okPrev {
			dst = append(dst, b)
			continue
		}
		ct, _ := cur["type"].(string)
		pt, _ := prev["type"].(string)
		if ct == "text" && pt == "text" {
			if s1, ok1 := prev["text"].(string); ok1 {
				if s2, ok2 := cur["text"].(string); ok2 {
					prev["text"] = s1 + s2
					continue
				}
			}
		} else if ct == "thinking" && pt == "thinking" {
			if s1, ok1 := prev["thinking"].(string); ok1 {
				if s2, ok2 := cur["thinking"].(string); ok2 {
					prev["thinking"] = s1 + s2
					if sig, has := cur["thoughtSignature"].(string); has && sig != "" {
						prev["thoughtSignature"] = sig
					}
					if sig, has := cur["signature"].(string); has && sig != "" {
						prev["signature"] = sig
					}
					continue
				}
			}
		}
		dst = append(dst, b)
	}
	return dst
}

// ---- 公共辅助 ----

// unwrapGeminiResponse 解包 v1internal {"response": {...}} 封套；无封套原样返回。
func unwrapGeminiResponse(root map[string]any) map[string]any {
	if response, isObj := root["response"].(map[string]any); isObj {
		return response
	}
	return root
}

// detectGeminiErrorEnvelope 错误封套/promptFeedback 阻断检测（返回可读原因，空=无错误）。
func detectGeminiErrorEnvelope(root, response map[string]any) string {
	if errorObj, isObj := root["error"].(map[string]any); isObj {
		return fmt.Sprintf("gemini upstream error envelope (code=%s, status=%s)",
			orDef(str(errorObj["code"]), "unknown"), orDef(str(errorObj["status"]), "unknown"))
	}
	if errorObj, isObj := response["error"].(map[string]any); isObj {
		return fmt.Sprintf("gemini upstream error envelope (code=%s, status=%s)",
			orDef(str(errorObj["code"]), "unknown"), orDef(str(errorObj["status"]), "unknown"))
	}
	if feedback, isObj := response["promptFeedback"].(map[string]any); isObj {
		if blockReason, has := feedback["blockReason"]; has && blockReason != nil {
			if candidates, isArr := response["candidates"].([]any); !isArr || len(candidates) == 0 {
				return fmt.Sprintf("gemini prompt blocked (blockReason=%v)", blockReason)
			}
		}
	}
	return ""
}

func looksLikeGeminiSse(body []byte) bool {
	trimmed := strings.TrimLeft(string(body), " \t\n\r")
	return strings.HasPrefix(trimmed, "data:") || strings.HasPrefix(trimmed, "event:")
}

// extractGeminiSseDataPayloads 从聚合 SSE 文本提取全部 data 负载（跳过 [DONE] 与非法行）。
func extractGeminiSseDataPayloads(sseText string) []string {
	var payloads []string
	for _, line := range strings.Split(strings.ReplaceAll(sseText, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimRight(line, "\r")
		if !strings.HasPrefix(strings.ToLower(trimmed), "data:") && !strings.HasPrefix(trimmed, "DATA:") {
			if !strings.HasPrefix(trimmed, "data:") {
				continue
			}
		}
		payload := strings.TrimPrefix(strings.TrimPrefix(trimmed, "data:"), " ")
		payload = strings.TrimLeft(payload, " ")
		if len(payload) == 0 || strings.EqualFold(payload, "[DONE]") {
			continue
		}
		payloads = append(payloads, payload)
	}
	return payloads
}

// isGeminiThoughtSignaturePlaceholder 跳过校验占位符 + "..." 文本的 part 丢弃。
func isGeminiThoughtSignaturePlaceholder(part map[string]any) bool {
	if str(part["thoughtSignature"]) != SkipThoughtSignatureValidator {
		return false
	}
	if _, hasFC := part["functionCall"]; hasFC {
		return false
	}
	if _, hasFR := part["functionResponse"]; hasFR {
		return false
	}
	text := strings.TrimSpace(str(part["text"]))
	return text == "..." || text == "…"
}

func firstCandidate(response map[string]any) map[string]any {
	if candidates, isArr := response["candidates"].([]any); isArr && len(candidates) > 0 {
		if candidate, isObj := candidates[0].(map[string]any); isObj {
			return candidate
		}
	}
	return map[string]any{}
}

func candidateParts(candidate map[string]any) []any {
	if candidate == nil {
		return nil
	}
	if content, isObj := candidate["content"].(map[string]any); isObj {
		if parts, isArr := content["parts"].([]any); isArr {
			return parts
		}
	}
	return nil
}

func responseUsageMetadata(response, candidate map[string]any) map[string]any {
	if usage, isObj := response["usageMetadata"].(map[string]any); isObj {
		return usage
	}
	if usage, isObj := candidate["usageMetadata"].(map[string]any); isObj {
		return usage
	}
	return nil
}

func isGeminiFailedFinish(candidate map[string]any) bool {
	if candidate == nil {
		return false
	}
	reason := orDef(str(candidate["finishReason"]), "")
	if reason == "" {
		return false
	}
	upper := strings.ToUpper(reason)
	return upper != "STOP" && upper != "MAX_TOKENS"
}

// buildAnthropicUsageObject Anthropic usage 三桶对象（cached>0 才输出 cache_read 桶）。
func buildAnthropicUsageObject(inputTokens, cachedTokens, outputTokens int) map[string]any {
	usage := map[string]any{
		"input_tokens":  inputTokens,
		"output_tokens": outputTokens,
	}
	if cachedTokens > 0 {
		usage["cache_read_input_tokens"] = cachedTokens
	}
	return usage
}

func buildAnthropicUsageFromGemini(usageMetadata map[string]any) map[string]any {
	input, cached, candidates, thoughts := updateGeminiUsage(usageMetadata, 0, 0, 0, 0)
	return buildAnthropicUsageObject(input, cached, candidates+thoughts)
}

// updateGeminiUsage 从 usageMetadata 合并用量（新输入口径）：input = prompt - cached、
// output = candidates + thoughts；缺失字段保留上一块的值（不能覆盖成 0）。
func updateGeminiUsage(usageMetadata map[string]any, currentInput, currentCached, currentCandidates, currentThoughts int) (inputTokens, cachedTokens, candidatesTokens, thoughtsTokens int) {
	inputTokens = currentInput
	cachedTokens = currentCached
	candidatesTokens = currentCandidates
	thoughtsTokens = currentThoughts
	if usageMetadata == nil {
		return
	}
	if prompt, ok := readGeminiUsageInteger(usageMetadata, "promptTokenCount", "prompt_token_count"); ok {
		inputTokens = maxInt(0, prompt-cachedTokens)
	}
	if cached, ok := readGeminiUsageInteger(usageMetadata, "cachedContentTokenCount", "cached_content_token_count"); ok {
		cachedTokens = cached
		if prompt, ok := readGeminiUsageInteger(usageMetadata, "promptTokenCount", "prompt_token_count"); ok {
			inputTokens = maxInt(0, prompt-cachedTokens)
		}
	}
	if candidates, ok := readGeminiUsageInteger(usageMetadata, "candidatesTokenCount", "candidates_token_count"); ok {
		candidatesTokens = candidates
	}
	if thoughts, ok := readGeminiUsageInteger(usageMetadata, "thoughtsTokenCount", "thoughts_token_count"); ok {
		thoughtsTokens = thoughts
	}
	return
}

func hasGeminiUsageCounts(usage map[string]any) bool {
	if _, ok := readGeminiUsageInteger(usage, "promptTokenCount", "prompt_token_count"); ok {
		return true
	}
	if _, ok := readGeminiUsageInteger(usage, "cachedContentTokenCount", "cached_content_token_count"); ok {
		return true
	}
	if _, ok := readGeminiUsageInteger(usage, "candidatesTokenCount", "candidates_token_count"); ok {
		return true
	}
	_, ok := readGeminiUsageInteger(usage, "thoughtsTokenCount", "thoughts_token_count")
	return ok
}

// readGeminiUsageInteger camelCase/snake_case 双字段名读数（≥0 截断）。
func readGeminiUsageInteger(usageMetadata map[string]any, camelCaseName, snakeCaseName string) (int, bool) {
	node, has := usageMetadata[camelCaseName]
	if !has {
		node, has = usageMetadata[snakeCaseName]
	}
	if !has || node == nil {
		return 0, false
	}
	if v, ok := toInt(node); ok {
		if v < 0 {
			v = 0
		}
		return v, true
	}
	return 0, false
}

// removeNullFields 递归移除 null 字段/元素（Roo/Kilo 会把 null 当真实入参执行）。
func removeNullFields(node any) any {
	switch t := node.(type) {
	case map[string]any:
		cleaned := map[string]any{}
		for key, value := range t {
			if value == nil {
				continue
			}
			if _, isNil := value.(jsonNil); isNil {
				continue
			}
			cleaned[key] = removeNullFields(value)
		}
		return cleaned
	case []any:
		cleaned := []any{}
		for _, item := range t {
			if item == nil {
				continue
			}
			cleaned = append(cleaned, removeNullFields(item))
		}
		return cleaned
	default:
		return deepCopyAny(node)
	}
}

// jsonNil 标记 JSON null 值（encoding/json 解码 map[string]any 时 null → nil，此类型仅兜底）。
type jsonNil struct{}

func resolveOpenAIFinishReason(geminiFinishReason string, hasToolUse bool) string {
	if hasToolUse && strings.EqualFold(geminiFinishReason, "STOP") {
		return "tool_calls"
	}
	switch strings.ToUpper(geminiFinishReason) {
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "RECITATION":
		return "content_filter"
	default:
		return "stop"
	}
}

func parseJSONObj(payload string) map[string]any {
	var m map[string]any
	if unmarshalJSON([]byte(payload), &m) != nil {
		return nil
	}
	return m
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
