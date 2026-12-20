package openaianthropic

// Anthropic 原生 SSE → OpenAI Chat Completions SSE 实时流式桥接
// （对齐 .NET ForwardAnthropicStreamAsOpenAiAsync / AnthropicToOpenAiStreamState）
// + Chat Completions SSE → legacy Completions SSE 降级块转换。

import (
	"encoding/json"
	"strings"
	"time"
)

type anthropicToolState struct {
	Index   int
	ID      string
	Name    string
	HasArgs bool
}

// AnthropicToOpenAiState Anthropic SSE → OpenAI Chat SSE 状态机。
type AnthropicToOpenAiState struct {
	StreamID            string
	Model               string
	RoleChunkSent       bool
	ReceivedMessageStop bool
	ConversionFailed    bool
	InputTokens         int64
	CachedTokens        int64
	CacheCreationTokens int64
	OutputTokens        int64
	StopReason          string
	ToolCalls           map[int]*anthropicToolState
}

// NewAnthropicToOpenAiState 创建 Anthropic → OpenAI 流式状态机。
func NewAnthropicToOpenAiState(modelName string) *AnthropicToOpenAiState {
	return &AnthropicToOpenAiState{
		StreamID:  "chatcmpl-" + randHex12(),
		Model:     modelName,
		ToolCalls: map[int]*anthropicToolState{},
	}
}

// ConvertEvent 转换单个 Anthropic SSE 事件为 0..N 个 OpenAI Chat Completions SSE 块。
func (s *AnthropicToOpenAiState) ConvertEvent(eventName, payloadJSON string) string {
	trimmed := strings.TrimSpace(payloadJSON)
	if trimmed == "" || strings.EqualFold(trimmed, "[DONE]") {
		return ""
	}
	var root map[string]any
	if unmarshalJSON([]byte(payloadJSON), &root) != nil || root == nil {
		s.ConversionFailed = true
		return ""
	}
	evLower := strings.ToLower(strings.TrimSpace(eventName))
	if evLower == "error" || strings.EqualFold(str(root["type"]), "error") {
		s.ConversionFailed = true
		return ""
	}
	if s.StreamID == "" {
		s.StreamID = "chatcmpl-" + randHex12()
	}
	var out strings.Builder
	ensureRole := func() {
		if s.RoleChunkSent {
			return
		}
		s.RoleChunkSent = true
		out.WriteString(buildOpenAIDeltaChunk(s.StreamID, s.Model, map[string]any{
			"role":    "assistant",
			"content": "",
		}, ""))
	}

	switch evLower {
	case "message_start":
		if msg, ok := root["message"].(map[string]any); ok {
			if usage, ok := msg["usage"].(map[string]any); ok {
				s.observeUsage(usage)
			}
		}
		ensureRole()
	case "content_block_start":
		cb, _ := root["content_block"].(map[string]any)
		if cb == nil {
			return ""
		}
		blockType, _ := cb["type"].(string)
		if strings.EqualFold(blockType, "tool_use") {
			blockIdx := len(s.ToolCalls)
			if v, ok := intVal(root["index"]); ok {
				blockIdx = v
			}
			ts, ok := s.ToolCalls[blockIdx]
			if !ok {
				ts = &anthropicToolState{Index: len(s.ToolCalls)}
				s.ToolCalls[blockIdx] = ts
			}
			if id, ok := cb["id"].(string); ok {
				ts.ID = id
			}
			if name, ok := cb["name"].(string); ok {
				ts.Name = name
			}
			initialArgs := ""
			if inp, ok := cb["input"].(map[string]any); ok && len(inp) > 0 {
				if b, err := json.Marshal(inp); err == nil {
					initialArgs = string(b)
					ts.HasArgs = true
				}
			}
			ensureRole()
			out.WriteString(buildOpenAIDeltaChunk(s.StreamID, s.Model, map[string]any{
				"tool_calls": []any{map[string]any{
					"index": ts.Index,
					"id":    ts.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      ts.Name,
						"arguments": initialArgs,
					},
				}},
			}, ""))
		}
	case "content_block_delta":
		delta, _ := root["delta"].(map[string]any)
		if delta == nil {
			return ""
		}
		deltaType, _ := delta["type"].(string)
		switch strings.ToLower(deltaType) {
		case "text_delta":
			if text, ok := delta["text"].(string); ok && text != "" {
				ensureRole()
				out.WriteString(buildOpenAIDeltaChunk(s.StreamID, s.Model, map[string]any{"content": text}, ""))
			}
		case "thinking_delta":
			if thinking, ok := delta["thinking"].(string); ok && thinking != "" {
				ensureRole()
				out.WriteString(buildOpenAIDeltaChunk(s.StreamID, s.Model, map[string]any{"reasoning_content": thinking}, ""))
			}
		case "input_json_delta":
			blockIdx := -1
			if v, ok := intVal(root["index"]); ok {
				blockIdx = v
			}
			partial, _ := delta["partial_json"].(string)
			if blockIdx >= 0 && partial != "" {
				if ts, ok := s.ToolCalls[blockIdx]; ok {
					ts.HasArgs = true
					ensureRole()
					out.WriteString(buildOpenAIDeltaChunk(s.StreamID, s.Model, map[string]any{
						"tool_calls": []any{map[string]any{
							"index": ts.Index,
							"function": map[string]any{
								"arguments": partial,
							},
						}},
					}, ""))
				}
			}
		}
	case "content_block_stop":
		if v, ok := intVal(root["index"]); ok {
			if ts, exists := s.ToolCalls[v]; exists && !ts.HasArgs {
				ts.HasArgs = true
				ensureRole()
				out.WriteString(buildOpenAIDeltaChunk(s.StreamID, s.Model, map[string]any{
					"tool_calls": []any{map[string]any{
						"index": ts.Index,
						"function": map[string]any{
							"arguments": "{}",
						},
					}},
				}, ""))
			}
		}
	case "message_delta":
		if delta, ok := root["delta"].(map[string]any); ok {
			if sr, ok := delta["stop_reason"].(string); ok && sr != "" {
				s.StopReason = sr
			}
		}
		if usage, ok := root["usage"].(map[string]any); ok {
			s.observeUsage(usage)
		}
	case "message_stop":
		s.ReceivedMessageStop = true
		ensureRole()
		totalIn := s.InputTokens + s.CachedTokens + s.CacheCreationTokens
		out.WriteString(buildOpenAIFinishChunk(
			s.StreamID,
			s.Model,
			mapAnthropicStop(s.StopReason),
			totalIn,
			s.CachedTokens,
			s.CacheCreationTokens,
			s.OutputTokens,
		))
		out.WriteString("data: [DONE]\n\n")
	}
	return out.String()
}

func (s *AnthropicToOpenAiState) observeUsage(u map[string]any) {
	if v := int64(num(u["input_tokens"])); v > 0 {
		s.InputTokens = v
	}
	if v := int64(num(u["cache_read_input_tokens"])); v > 0 {
		s.CachedTokens = v
	}
	if v := int64(num(u["cache_creation_input_tokens"])); v > 0 {
		s.CacheCreationTokens = v
	}
	if v := int64(num(u["output_tokens"])); v > 0 {
		s.OutputTokens = v
	}
}

func mapAnthropicStop(stop string) string {
	switch strings.ToLower(strings.TrimSpace(stop)) {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default:
		return "stop"
	}
}

func buildOpenAIDeltaChunk(streamID, model string, delta map[string]any, finishReason string) string {
	choice := map[string]any{
		"index": 0,
		"delta": delta,
	}
	if finishReason == "" {
		choice["finish_reason"] = nil
	} else {
		choice["finish_reason"] = finishReason
	}
	payload := map[string]any{
		"id":      streamID,
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{choice},
	}
	return "data: " + mustJSON(payload) + "\n\n"
}

func buildOpenAIFinishChunk(streamID, model, finishReason string, totalIn, cached, cacheCreate, out int64) string {
	payload := map[string]any{
		"id":      streamID,
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         map[string]any{},
			"finish_reason": finishReason,
		}},
		"usage": map[string]any{
			"prompt_tokens":     totalIn,
			"completion_tokens": out,
			"total_tokens":      totalIn + out,
			"prompt_tokens_details": map[string]any{
				"cached_tokens":          cached,
				"cache_creation_tokens":  cacheCreate,
				"cached_creation_tokens": cacheCreate,
			},
		},
	}
	return "data: " + mustJSON(payload) + "\n\n"
}

// ConvertChatCompletionSSEBlockToCompletions 把单个 Chat Completions SSE 块转为 legacy Completions SSE 块。
func ConvertChatCompletionSSEBlockToCompletions(block string) string {
	if strings.TrimSpace(block) == "" {
		return ""
	}
	var dataLines []string
	for _, rawLine := range strings.Split(strings.ReplaceAll(block, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(line[5:]))
		}
	}
	if len(dataLines) == 0 {
		return block
	}
	payload := strings.Join(dataLines, "\n")
	if strings.EqualFold(strings.TrimSpace(payload), "[DONE]") {
		return "data: [DONE]\n\n"
	}
	var root map[string]any
	if unmarshalJSON([]byte(payload), &root) != nil {
		return block
	}
	id, _ := root["id"].(string)
	if strings.HasPrefix(id, "chatcmpl-") {
		id = "cmpl-" + id[len("chatcmpl-"):]
	} else if id == "" {
		id = "cmpl-" + randHex12()
	}
	created := time.Now().Unix()
	if c := int64(num(root["created"])); c > 0 {
		created = c
	}
	model, _ := root["model"].(string)
	outChoices := make([]any, 0)
	if choices, ok := root["choices"].([]any); ok {
		for idx, rawChoice := range choices {
			c, _ := rawChoice.(map[string]any)
			if c == nil {
				continue
			}
			choiceIndex := idx
			if iv, ok := intVal(c["index"]); ok {
				choiceIndex = iv
			}
			var fr any
			if v, exists := c["finish_reason"]; exists {
				fr = v
			}
			text := ""
			if delta, ok := c["delta"].(map[string]any); ok {
				if s, ok := delta["content"].(string); ok {
					text = s
				} else if rs, ok := delta["reasoning_content"].(string); ok {
					text = rs
				}
			} else if msg, ok := c["message"].(map[string]any); ok {
				if s, ok := msg["content"].(string); ok {
					text = s
				}
			}
			outChoices = append(outChoices, map[string]any{
				"text":          text,
				"index":         choiceIndex,
				"logprobs":      nil,
				"finish_reason": fr,
			})
		}
	}
	res := map[string]any{
		"id":      id,
		"object":  "text_completion",
		"created": created,
		"model":   model,
		"choices": outChoices,
	}
	if u, exists := root["usage"]; exists {
		res["usage"] = u
	}
	return "data: " + mustJSON(res) + "\n\n"
}
