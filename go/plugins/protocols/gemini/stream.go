package gemini

// Gemini SSE 逐块流式转换（对齐 .NET ConvertGeminiSseChunkToAnthropic /
// ConvertGeminiSseChunkToOpenAi / CompleteGeminiToAnthropicStream / CompleteGeminiToOpenAiStream）。

import (
	"encoding/json"
	"strings"
	"time"
)

// GeminiToAnthropicStreamState Gemini → Anthropic 流式状态。
type GeminiToAnthropicStreamState struct {
	MessageID                string
	MessageStartSent         bool
	CurrentBlockType         string // thinking / text / ""（无打开块）
	CurrentBlockIndex        int
	CurrentThinkingSignature string
	HasToolUse               bool
	FinishReason             string
	Completed                bool
	InputTokens              int // 不含缓存
	PromptTokens             *int
	HasUsage                 bool
	CachedTokens             int
	OutputTokens             int // candidates + thoughts
	CandidatesTokens         int
	ThoughtsTokens           int
	ConversionFailed         bool
}

type geminiToAnthropicStreamState = GeminiToAnthropicStreamState

// NewGeminiToAnthropicStreamState 创建 Gemini → Anthropic 流式状态。
func NewGeminiToAnthropicStreamState() *GeminiToAnthropicStreamState {
	return &GeminiToAnthropicStreamState{MessageID: "msg_" + newRandHex(32), CurrentBlockIndex: -1}
}

func newGeminiToAnthropicStreamState() *geminiToAnthropicStreamState {
	return NewGeminiToAnthropicStreamState()
}

// GeminiToOpenAiStreamState Gemini → OpenAI 流式共享状态。
type GeminiToOpenAiStreamState struct {
	InputTokens       int
	PromptTokens      *int
	HasUsage          bool
	CachedTokens      int
	OutputTokens      int
	CandidatesTokens  int
	ThoughtsTokens    int
	FinishReason      string
	Completed         bool
	NextToolCallIndex int
	HasToolUse        bool
	ConversionFailed  bool
}

type geminiToOpenAiStreamState = GeminiToOpenAiStreamState

// NewGeminiToOpenAiStreamState 创建 Gemini → OpenAI 流式共享状态。
func NewGeminiToOpenAiStreamState() *GeminiToOpenAiStreamState {
	return &GeminiToOpenAiStreamState{}
}

func newGeminiToOpenAiStreamState() *geminiToOpenAiStreamState {
	return NewGeminiToOpenAiStreamState()
}

// ConvertGeminiSseChunkToAnthropic 单个 Gemini SSE data 负载 → Anthropic SSE 事件文本。
func ConvertGeminiSseChunkToAnthropic(dataPayload, modelName string, state *geminiToAnthropicStreamState) string {
	var builder strings.Builder
	appendAnthropicEvent := func(event string, payload map[string]any) {
		builder.WriteString("event: " + event + "\ndata: " + string(mustJSON(payload)) + "\n\n")
	}
	closeCurrentBlock := func() {
		if state.CurrentBlockType == "" {
			return
		}
		appendAnthropicEvent("content_block_stop", map[string]any{
			"type": "content_block_stop", "index": state.CurrentBlockIndex,
		})
		state.CurrentBlockType = ""
		state.CurrentThinkingSignature = ""
	}

	func() {
		root := parseJSONObj(dataPayload)
		if root == nil {
			state.ConversionFailed = true
			return
		}
		response := unwrapGeminiResponse(root)
		if reason := detectGeminiErrorEnvelope(root, response); reason != "" {
			state.ConversionFailed = true
			return
		}
		candidate := firstCandidate(response)
		if isGeminiFailedFinish(candidate) {
			state.ConversionFailed = true
			return
		}
		parts := candidateParts(candidate)

		if usageMetadata := mapOf(response["usageMetadata"]); usageMetadata != nil {
			if prompt, ok := readGeminiUsageInteger(usageMetadata, "promptTokenCount", "prompt_token_count"); ok {
				p := prompt
				state.PromptTokens = &p
			}
			state.HasUsage = state.HasUsage || hasGeminiUsageCounts(usageMetadata)
			input, cached, candidates, thoughts := updateGeminiUsage(usageMetadata,
				state.InputTokens, state.CachedTokens, state.CandidatesTokens, state.ThoughtsTokens)
			if state.PromptTokens != nil {
				state.InputTokens = maxInt(0, *state.PromptTokens-cached)
			} else {
				state.InputTokens = input
			}
			state.CachedTokens = cached
			state.CandidatesTokens = candidates
			state.ThoughtsTokens = thoughts
			state.OutputTokens = candidates + thoughts
		}

		if !state.MessageStartSent {
			state.MessageStartSent = true
			appendAnthropicEvent("message_start", map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id": state.MessageID, "type": "message", "role": "assistant",
					"model": modelName, "content": []any{},
					"stop_reason": nil, "stop_sequence": nil,
					"usage": buildAnthropicUsageObject(state.InputTokens, state.CachedTokens, state.OutputTokens),
				},
			})
		}

		for _, partNode := range parts {
			part, isObj := partNode.(map[string]any)
			if !isObj {
				continue
			}
			if b, isBool := part["thought"].(bool); isBool && b {
				if isGeminiThoughtSignaturePlaceholder(part) {
					continue
				}
				thinkingText := orDef(str(part["text"]), "")
				signature := str(part["thoughtSignature"])
				// 签名变化时切块。
				if state.CurrentBlockType != "thinking" ||
					(signature != "" && signature != state.CurrentThinkingSignature) {
					closeCurrentBlock()
					state.CurrentBlockIndex++
					state.CurrentBlockType = "thinking"
					state.CurrentThinkingSignature = signature
					block := map[string]any{"type": "thinking", "thinking": ""}
					if signature != "" && signature != SkipThoughtSignatureValidator {
						block["thoughtSignature"] = signature
					}
					appendAnthropicEvent("content_block_start", map[string]any{
						"type": "content_block_start", "index": state.CurrentBlockIndex,
						"content_block": block,
					})
				}
				if len(thinkingText) > 0 {
					appendAnthropicEvent("content_block_delta", map[string]any{
						"type": "content_block_delta", "index": state.CurrentBlockIndex,
						"delta": map[string]any{"type": "thinking_delta", "thinking": thinkingText},
					})
				}
				continue
			}

			if _, hasText := part["text"]; hasText {
				if isGeminiThoughtSignaturePlaceholder(part) {
					continue
				}
				text := orDef(str(part["text"]), "")
				if text == "" {
					continue
				}
				if state.CurrentBlockType != "text" {
					closeCurrentBlock()
					state.CurrentBlockIndex++
					state.CurrentBlockType = "text"
					appendAnthropicEvent("content_block_start", map[string]any{
						"type": "content_block_start", "index": state.CurrentBlockIndex,
						"content_block": map[string]any{"type": "text", "text": ""},
					})
				}
				appendAnthropicEvent("content_block_delta", map[string]any{
					"type": "content_block_delta", "index": state.CurrentBlockIndex,
					"delta": map[string]any{"type": "text_delta", "text": text},
				})
				continue
			}

			if functionCall, isFC := part["functionCall"].(map[string]any); isFC {
				closeCurrentBlock()
				state.HasToolUse = true
				state.CurrentBlockIndex++
				id := str(functionCall["id"])
				toolID := id
				if toolID == "" {
					toolID = "toolu_" + newRandHex(32)
				}
				appendAnthropicEvent("content_block_start", map[string]any{
					"type": "content_block_start", "index": state.CurrentBlockIndex,
					"content_block": map[string]any{
						"type": "tool_use", "id": toolID,
						"name":  orDef(str(functionCall["name"]), ""),
						"input": map[string]any{},
					},
				})
				appendAnthropicEvent("content_block_delta", map[string]any{
					"type": "content_block_delta", "index": state.CurrentBlockIndex,
					"delta": map[string]any{
						"type":         "input_json_delta",
						"partial_json": string(mustJSON(removeNullFields(withDefaultObj(functionCall["args"])))),
					},
				})
				appendAnthropicEvent("content_block_stop", map[string]any{
					"type": "content_block_stop", "index": state.CurrentBlockIndex,
				})
			}
		}

		if finish := str(candidate["finishReason"]); finish != "" && state.FinishReason == "" {
			state.FinishReason = finish
		}
	}()

	// 单块部分事件已生成时照常返回；完全失败才返回空。
	if state.ConversionFailed && builder.Len() == 0 {
		return ""
	}
	return builder.String()
}

// CompleteGeminiToAnthropicStream 收尾事件（关块 + message_delta + message_stop）。幂等。
func CompleteGeminiToAnthropicStream(state *geminiToAnthropicStreamState) string {
	if state.Completed || state.ConversionFailed || state.FinishReason == "" {
		return ""
	}
	state.Completed = true
	var builder strings.Builder
	appendAnthropicEvent := func(event string, payload map[string]any) {
		builder.WriteString("event: " + event + "\ndata: " + string(mustJSON(payload)) + "\n\n")
	}

	if !state.MessageStartSent {
		// 空流兜底：确保客户端至少收到完整事件序列。
		state.MessageStartSent = true
		appendAnthropicEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": state.MessageID, "type": "message", "role": "assistant",
				"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
				"usage": buildAnthropicUsageObject(state.InputTokens, state.CachedTokens, state.OutputTokens),
			},
		})
	}

	if state.CurrentBlockType != "" {
		appendAnthropicEvent("content_block_stop", map[string]any{
			"type": "content_block_stop", "index": state.CurrentBlockIndex,
		})
		state.CurrentBlockType = ""
		state.CurrentThinkingSignature = ""
	}
	appendAnthropicEvent("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   mapGeminiFinishToAnthropicStop(state.FinishReason, state.HasToolUse),
			"stop_sequence": nil,
		},
		"usage": buildAnthropicUsageObject(state.InputTokens, state.CachedTokens, state.OutputTokens),
	})
	appendAnthropicEvent("message_stop", map[string]any{"type": "message_stop"})
	return builder.String()
}

// BuildAnthropicStreamingResponseFromGemini 聚合 Gemini SSE → Anthropic SSE 整段。
func BuildAnthropicStreamingResponseFromGemini(sseText, modelName string) ([]byte, error) {
	state := newGeminiToAnthropicStreamState()
	var builder strings.Builder
	for _, payload := range extractGeminiSseDataPayloads(sseText) {
		builder.WriteString(ConvertGeminiSseChunkToAnthropic(payload, modelName, state))
	}
	if state.ConversionFailed || state.FinishReason == "" {
		return nil, errConvFailedG
	}
	builder.WriteString(CompleteGeminiToAnthropicStream(state))
	return []byte(builder.String()), nil
}

// ConvertGeminiSseChunkToOpenAi 单个 Gemini SSE data 负载 → OpenAI chat.completion.chunk SSE。
func ConvertGeminiSseChunkToOpenAi(dataPayload, modelName, responseID string, state *geminiToOpenAiStreamState) string {
	root := parseJSONObj(dataPayload)
	if root == nil {
		state.ConversionFailed = true
		return ""
	}
	response := unwrapGeminiResponse(root)
	if reason := detectGeminiErrorEnvelope(root, response); reason != "" {
		state.ConversionFailed = true
		return ""
	}
	candidate := firstCandidate(response)
	if isGeminiFailedFinish(candidate) {
		state.ConversionFailed = true
		return ""
	}
	parts := candidateParts(candidate)

	if usageMetadata := mapOf(response["usageMetadata"]); usageMetadata != nil {
		if prompt, ok := readGeminiUsageInteger(usageMetadata, "promptTokenCount", "prompt_token_count"); ok {
			p := prompt
			state.PromptTokens = &p
		}
		state.HasUsage = state.HasUsage || hasGeminiUsageCounts(usageMetadata)
		input, cached, candidates, thoughts := updateGeminiUsage(usageMetadata,
			state.InputTokens, state.CachedTokens, state.CandidatesTokens, state.ThoughtsTokens)
		if state.PromptTokens != nil {
			state.InputTokens = maxInt(0, *state.PromptTokens-cached)
		} else {
			state.InputTokens = input
		}
		state.CachedTokens = cached
		state.CandidatesTokens = candidates
		state.ThoughtsTokens = thoughts
		state.OutputTokens = candidates + thoughts
	}

	var textBuilder, reasoningBuilder strings.Builder
	var toolCalls []any
	for _, partNode := range parts {
		part, isObj := partNode.(map[string]any)
		if !isObj {
			continue
		}
		if b, isBool := part["thought"].(bool); isBool && b {
			if isGeminiThoughtSignaturePlaceholder(part) {
				continue
			}
			reasoningBuilder.WriteString(orDef(str(part["text"]), ""))
		} else if _, hasText := part["text"]; hasText {
			if isGeminiThoughtSignaturePlaceholder(part) {
				continue
			}
			textBuilder.WriteString(orDef(str(part["text"]), ""))
		} else if functionCall, isFC := part["functionCall"].(map[string]any); isFC {
			state.HasToolUse = true
			id := str(functionCall["id"])
			if id == "" {
				id = "call_" + newRandHex(32)
			}
			argsJSON, _ := json.Marshal(withDefaultObj(functionCall["args"]))
			toolCalls = append(toolCalls, map[string]any{
				"index": state.NextToolCallIndex,
				"id":    id, "type": "function",
				"function": map[string]any{
					"name":      orDef(str(functionCall["name"]), ""),
					"arguments": string(argsJSON),
				},
			})
			state.NextToolCallIndex++
		}
	}

	if finish := str(candidate["finishReason"]); finish != "" && state.FinishReason == "" {
		state.FinishReason = finish
	}

	hasDelta := textBuilder.Len() > 0 || reasoningBuilder.Len() > 0 || len(toolCalls) > 0
	if !hasDelta {
		return ""
	}
	delta := map[string]any{}
	if len(toolCalls) > 0 {
		delta["tool_calls"] = toolCalls
	}
	if textBuilder.Len() > 0 {
		delta["content"] = textBuilder.String()
	}
	if reasoningBuilder.Len() > 0 {
		delta["reasoning_content"] = reasoningBuilder.String()
	}
	payload := map[string]any{
		"id": responseID, "object": "chat.completion.chunk",
		"created": time.Now().Unix(), "model": modelName,
		"choices": []any{map[string]any{
			"index": 0, "delta": delta, "finish_reason": nil,
		}},
	}
	return "data: " + string(mustJSON(payload)) + "\n\n"
}

// CompleteGeminiToOpenAiStream 收尾块（finish_reason + usage + [DONE]）。幂等。
func CompleteGeminiToOpenAiStream(modelName, responseID string, state *geminiToOpenAiStreamState) string {
	if state.Completed || state.ConversionFailed || state.FinishReason == "" {
		return ""
	}
	state.Completed = true
	usage := map[string]any{
		"prompt_tokens":     state.InputTokens + state.CachedTokens,
		"completion_tokens": state.OutputTokens,
		"total_tokens":      state.InputTokens + state.CachedTokens + state.OutputTokens,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": state.CachedTokens,
		},
	}
	payload := map[string]any{
		"id": responseID, "object": "chat.completion.chunk",
		"created": time.Now().Unix(), "model": modelName,
		"choices": []any{map[string]any{
			"index": 0, "delta": map[string]any{},
			"finish_reason": resolveOpenAIFinishReason(state.FinishReason, state.HasToolUse),
		}},
		"usage": nil,
	}
	if state.HasUsage {
		payload["usage"] = usage
	}
	return "data: " + string(mustJSON(payload)) + "\n\ndata: [DONE]\n\n"
}

// BuildOpenAiStreamingResponseFromGemini 聚合 Gemini SSE → OpenAI SSE 整段。
func BuildOpenAiStreamingResponseFromGemini(sseText, modelName string) ([]byte, error) {
	state := newGeminiToOpenAiStreamState()
	responseID := "chatcmpl-" + newRandHex(32)
	var builder strings.Builder
	for _, payload := range extractGeminiSseDataPayloads(sseText) {
		builder.WriteString(ConvertGeminiSseChunkToOpenAi(payload, modelName, responseID, state))
	}
	if state.ConversionFailed || state.FinishReason == "" {
		return nil, errConvFailedG
	}
	builder.WriteString(CompleteGeminiToOpenAiStream(modelName, responseID, state))
	return []byte(builder.String()), nil
}

// mapGeminiFinishToAnthropicStop Gemini finishReason → Anthropic stop_reason。
func mapGeminiFinishToAnthropicStop(finishReason string, hasToolUse bool) string {
	if hasToolUse && strings.EqualFold(finishReason, "STOP") {
		return "tool_use"
	}
	if strings.EqualFold(finishReason, "MAX_TOKENS") {
		return "max_tokens"
	}
	return "end_turn"
}
