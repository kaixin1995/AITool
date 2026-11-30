package a2r

// Anthropic SSE 流式核心状态（对齐 .NET AnthropicOpenAiStreamState + StreamToAnthropic.cs
// 的块管理与收尾事件，供 A2R 双向流式状态机共享）。

import (
	"sort"
	"strings"
)

// anthropicToolCallBlockState 单个 Anthropic tool_use 内容块的输出状态。
type anthropicToolCallBlockState struct {
	ContentIndex int
	ToolUseID    string
	Name         string
	Started      bool
	Closed       bool
}

// anthropicCoreState 块管理 / usage / 收尾共享状态（对齐 AnthropicOpenAiStreamState）。
type anthropicCoreState struct {
	MessageID           string
	NextContentIndex    int
	ThinkingIndex       int
	TextIndex           int
	ThinkingClosed      bool
	TextClosed          bool
	HadAnyContent       bool
	ReceivedDoneEvent   bool
	ConversionFailed    bool
	InputTokens         int
	CachedTokens        int
	CacheCreationTokens int
	OutputTokens        int
	StopReason          string
	ToolCalls           map[int]*anthropicToolCallBlockState
}

func newAnthropicCoreState() *anthropicCoreState {
	return &anthropicCoreState{
		MessageID:     "msg_" + randHex(32),
		ThinkingIndex: -1,
		TextIndex:     -1,
		StopReason:    "end_turn",
		ToolCalls:     map[int]*anthropicToolCallBlockState{},
	}
}

// appendSseEvent 追加单个 SSE 事件帧。
func appendSseEvent(sb *strings.Builder, eventName string, payload map[string]any) {
	sb.WriteString("event: ")
	sb.WriteString(eventName)
	sb.WriteByte('\n')
	sb.WriteString("data: ")
	sb.WriteString(string(marshal(payload, nil)))
	sb.WriteString("\n\n")
}

// ensureTextBlockOpen 确保 text 内容块已打开（已关闭的块用新索引重开）。
func ensureTextBlockOpen(sb *strings.Builder, state *anthropicCoreState) int {
	if state.TextIndex >= 0 && !state.TextClosed {
		return state.TextIndex
	}
	state.TextIndex = state.NextContentIndex
	state.NextContentIndex++
	state.TextClosed = false
	appendSseEvent(sb, "content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         state.TextIndex,
		"content_block": map[string]any{"type": "text", "text": ""},
	})
	return state.TextIndex
}

// ensureThinkingBlockOpen 确保 thinking 内容块已打开（分段思考防御）。
func ensureThinkingBlockOpen(sb *strings.Builder, state *anthropicCoreState) int {
	if state.ThinkingIndex >= 0 && !state.ThinkingClosed {
		return state.ThinkingIndex
	}
	state.ThinkingIndex = state.NextContentIndex
	state.NextContentIndex++
	state.ThinkingClosed = false
	appendSseEvent(sb, "content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         state.ThinkingIndex,
		"content_block": map[string]any{"type": "thinking", "thinking": ""},
	})
	return state.ThinkingIndex
}

func closeThinkingBlockIfNeeded(sb *strings.Builder, state *anthropicCoreState) {
	if state.ThinkingIndex < 0 || state.ThinkingClosed {
		return
	}
	appendSseEvent(sb, "content_block_stop", map[string]any{
		"type": "content_block_stop", "index": state.ThinkingIndex,
	})
	state.ThinkingClosed = true
}

func closeTextBlockIfNeeded(sb *strings.Builder, state *anthropicCoreState) {
	if state.TextIndex < 0 || state.TextClosed {
		return
	}
	appendSseEvent(sb, "content_block_stop", map[string]any{
		"type": "content_block_stop", "index": state.TextIndex,
	})
	state.TextClosed = true
}

// closeToolCallBlocks 关闭所有已开始但尚未结束的工具调用内容块。
func closeToolCallBlocks(sb *strings.Builder, state *anthropicCoreState) {
	keys := make([]int, 0, len(state.ToolCalls))
	for k := range state.ToolCalls {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		tc := state.ToolCalls[k]
		if !tc.Started || tc.Closed {
			continue
		}
		appendSseEvent(sb, "content_block_stop", map[string]any{
			"type": "content_block_stop", "index": tc.ContentIndex,
		})
		tc.Closed = true
	}
}

// buildAnthropicStreamStart 构造 Anthropic 流式响应起始事件（对齐 BuildAnthropicStreamStart）。
func buildAnthropicStreamStart(modelName string, state *anthropicCoreState) string {
	var sb strings.Builder
	appendSseEvent(&sb, "message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": state.MessageID, "type": "message", "role": "assistant",
			"model": modelName,
			"usage": map[string]any{
				"input_tokens": 0, "cache_creation_input_tokens": 0,
				"cache_read_input_tokens": 0, "output_tokens": 0,
			},
			"content": []any{},
		},
	})
	return sb.String()
}

// completeAnthropicStream 流收尾：关闭未关块 + message_delta（三桶口径）+ message_stop
// （对齐 CompleteAnthropicStream）。
func completeAnthropicStream(state *anthropicCoreState) string {
	var sb strings.Builder
	if state.ThinkingIndex >= 0 && !state.ThinkingClosed {
		appendSseEvent(&sb, "content_block_stop", map[string]any{
			"type": "content_block_stop", "index": state.ThinkingIndex,
		})
		state.ThinkingClosed = true
	}
	if state.TextIndex >= 0 && !state.TextClosed {
		appendSseEvent(&sb, "content_block_stop", map[string]any{
			"type": "content_block_stop", "index": state.TextIndex,
		})
		state.TextClosed = true
	}
	closeToolCallBlocks(&sb, state)
	appendSseEvent(&sb, "message_delta", map[string]any{
		"type": "message_delta",
		"usage": map[string]any{
			// Anthropic 官方语义：input_tokens 不含缓存，与 cache_read/creation 三桶相加才是总输入。
			"input_tokens":                state.InputTokens,
			"cache_creation_input_tokens": state.CacheCreationTokens,
			"cache_read_input_tokens":     state.CachedTokens,
			"output_tokens":               state.OutputTokens,
		},
		"delta": map[string]any{"stop_reason": state.StopReason},
	})
	appendSseEvent(&sb, "message_stop", map[string]any{"type": "message_stop"})
	return sb.String()
}
