package a2r

// Anthropic SSE → Responses SSE 流式转换（对齐 .NET ConvertAnthropicStreamChunkToResponses +
// ChatToResponsesStreamState + BuildResponsesStreamFromAnthropic）。

import (
	"sort"
	"strings"
)

// responsesToolCallState 单个工具调用的累积状态。
type responsesToolCallState struct {
	ID        string
	Name      string
	Arguments strings.Builder
}

// ChatToResponsesStreamState 导出别名（Anthropic → Responses 流式状态）。
type ChatToResponsesStreamState = chatToResponsesStreamState

// NewChatToResponsesStreamState 构造 Anthropic → Responses 流式状态。
func NewChatToResponsesStreamState() *ChatToResponsesStreamState {
	return newChatToResponsesStreamState()
}

// chatToResponsesStreamState 流式状态（对齐 .NET ChatToResponsesStreamState 本方向使用面）。
type chatToResponsesStreamState struct {
	CacheCreationTokens       int
	ToolDefinitions           map[string]responsesToolDef
	OutputTools               map[int]*responsesToolCallState
	CompletedItems            map[int]map[string]any
	StopReason                *string
	ResponseStarted           bool
	SawMeaningfulEvent        bool
	ConversionFailed          bool
	MessageAdded              bool
	Done                      bool
	ResponseID                string
	MessageID                 string
	Model                     string
	CreatedAt                 int64
	OutputTextBuf             strings.Builder
	SentToolCallIDs           []string
	ToolCallOutputIndices     map[int]int
	ToolCallOutputIDs         map[int]string
	ToolCallCallIDs           map[int]string
	ChatToolCallOutputIDs     map[int]string
	ChatToolCallOutputIndices map[int]int
	ChatToolCallIDs           map[int]string
	UsageInput                int
	UsageCached               int
	UsageOutput               int
	MessageOutputIndex        int
	ReservedOutputIndexes     int
	ReasoningItemID           string
	ReasoningItemOutputIndex  int
	ReasoningBlockIndex       int
	ReasoningItemAdded        bool
	ReasoningItemClosed       bool
	ReasoningText             strings.Builder
	ReasoningSignature        string
}

func newChatToResponsesStreamState() *chatToResponsesStreamState {
	return &chatToResponsesStreamState{
		ToolDefinitions:           map[string]responsesToolDef{},
		OutputTools:               map[int]*responsesToolCallState{},
		CompletedItems:            map[int]map[string]any{},
		ToolCallOutputIndices:     map[int]int{},
		ToolCallOutputIDs:         map[int]string{},
		ToolCallCallIDs:           map[int]string{},
		ChatToolCallOutputIDs:     map[int]string{},
		ChatToolCallOutputIndices: map[int]int{},
		ChatToolCallIDs:           map[int]string{},
		ReasoningItemOutputIndex:  -1,
		ReasoningBlockIndex:       -1,
	}
}

func (s *chatToResponsesStreamState) appendOutputText(delta string) {
	s.OutputTextBuf.WriteString(delta)
}
func (s *chatToResponsesStreamState) outputText() string { return s.OutputTextBuf.String() }

// nextResponsesOutputIndex 对齐 .NET NextResponsesOutputIndex：已用索引最大值 +1。
func nextResponsesOutputIndex(state *chatToResponsesStreamState) int {
	used := -1
	for _, v := range state.ChatToolCallOutputIndices {
		if v > used {
			used = v
		}
	}
	for _, v := range state.ToolCallOutputIndices {
		if v > used {
			used = v
		}
	}
	for k := range state.CompletedItems {
		if k > used {
			used = k
		}
	}
	if state.MessageAdded && state.MessageID != "" && state.MessageOutputIndex > used {
		used = state.MessageOutputIndex
	}
	if state.ReasoningItemAdded && state.ReasoningItemOutputIndex > used {
		used = state.ReasoningItemOutputIndex
	}
	if state.ReservedOutputIndexes > used+1 {
		return state.ReservedOutputIndexes
	}
	return used + 1
}

// buildResponsesEventObj 事件构造（对象负载）：生命周期事件包 response/item/part 键。
func buildResponsesEventObj(eventType string, data map[string]any, outputIndex, contentIndex int, itemID string) string {
	evt := map[string]any{"type": eventType}
	if outputIndex >= 0 {
		evt["output_index"] = outputIndex
	}
	if contentIndex >= 0 {
		evt["content_index"] = contentIndex
	}
	if itemID != "" {
		evt["item_id"] = itemID
	}
	switch {
	case eventType == "response.created" || eventType == "response.in_progress" ||
		eventType == "response.completed" || eventType == "response.incomplete" ||
		eventType == "response.failed":
		evt["response"] = data
	case eventType == "response.output_item.added" || eventType == "response.output_item.done":
		evt["item"] = data
	case eventType == "response.content_part.added" || eventType == "response.content_part.done":
		evt["part"] = data
	default:
		return "event: " + eventType + "\ndata: " + string(marshal(data, nil)) + "\n\n"
	}
	return "event: " + eventType + "\ndata: " + string(marshal(evt, nil)) + "\n\n"
}

// buildResponsesEventDelta 事件构造（纯文本增量负载）。
func buildResponsesEventDelta(eventType, deltaText string, outputIndex, contentIndex int, itemID string) string {
	key := "delta"
	if strings.HasSuffix(eventType, ".done") {
		key = "text"
	}
	evt := map[string]any{"type": eventType, key: deltaText}
	if outputIndex >= 0 {
		evt["output_index"] = outputIndex
	}
	if contentIndex >= 0 {
		evt["content_index"] = contentIndex
	}
	if itemID != "" {
		evt["item_id"] = itemID
	}
	if strings.HasPrefix(eventType, "response.reasoning_summary_text.") {
		evt["summary_index"] = 0
	}
	return "event: " + eventType + "\ndata: " + string(marshal(evt, nil)) + "\n\n"
}

// buildToolArgumentsDone 对齐 .NET BuildToolArgumentsDone：tool_search_call 不发事件。
func buildToolArgumentsDone(item map[string]any, outputIndex int) string {
	if str(item["type"]) == "tool_search_call" {
		return ""
	}
	custom := str(item["type"]) == "custom_tool_call"
	eventType := "response.function_call_arguments.done"
	valueKey := "arguments"
	if custom {
		eventType = "response.custom_tool_call_input.done"
		valueKey = "input"
	}
	evt := map[string]any{
		"type":         eventType,
		"item_id":      item["id"],
		"output_index": outputIndex,
		valueKey:       item[valueKey],
	}
	return "event: " + eventType + "\ndata: " + string(marshal(evt, nil)) + "\n\n"
}

// ensureReasoningItemStarted 对齐 .NET EnsureReasoningItemStarted。
func ensureReasoningItemStarted(state *chatToResponsesStreamState, sb *strings.Builder) {
	if state.ReasoningItemAdded {
		return
	}
	state.ReasoningItemOutputIndex = nextResponsesOutputIndex(state)
	state.ReasoningItemAdded = true
	state.ReasoningItemID = "rs_" + randHex(32)
	if state.ReservedOutputIndexes < state.ReasoningItemOutputIndex+1 {
		state.ReservedOutputIndexes = state.ReasoningItemOutputIndex + 1
	}
	sb.WriteString(buildResponsesEventObj("response.output_item.added", map[string]any{
		"type": "reasoning", "id": state.ReasoningItemID,
		"status": "in_progress", "summary": []any{},
	}, state.ReasoningItemOutputIndex, -1, ""))
	part := map[string]any{
		"type": "response.reasoning_summary_part.added", "item_id": state.ReasoningItemID,
		"output_index": state.ReasoningItemOutputIndex, "summary_index": 0,
		"part": map[string]any{"type": "summary_text", "text": ""},
	}
	sb.WriteString("event: response.reasoning_summary_part.added\ndata: " + string(marshal(part, nil)) + "\n\n")
}

// closeReasoningItemIfNeeded 对齐 .NET CloseReasoningItemIfNeeded：
// 携带签名时把签名编码进 encrypted_content 桥接载体，下一轮请求方向还原带签名 thinking 块。
func closeReasoningItemIfNeeded(state *chatToResponsesStreamState, sb *strings.Builder) {
	if !state.ReasoningItemAdded || state.ReasoningItemClosed {
		return
	}
	state.ReasoningItemClosed = true
	reasoningText := state.ReasoningText.String()
	item := map[string]any{
		"type": "reasoning", "id": state.ReasoningItemID,
		"status": "completed", "summary": []any{},
	}
	if len(reasoningText) > 0 {
		item["summary"] = []any{map[string]any{"type": "summary_text", "text": reasoningText}}
	}
	if state.ReasoningSignature != "" {
		item["encrypted_content"] = encodeAnthropicThinkingBridge(reasoningText, state.ReasoningSignature)
	}
	sb.WriteString(buildResponsesEventDelta("response.reasoning_summary_text.done", reasoningText,
		state.ReasoningItemOutputIndex, -1, state.ReasoningItemID))
	partDone := map[string]any{
		"type": "response.reasoning_summary_part.done", "item_id": state.ReasoningItemID,
		"output_index": state.ReasoningItemOutputIndex, "summary_index": 0,
		"part": map[string]any{"type": "summary_text", "text": reasoningText},
	}
	sb.WriteString("event: response.reasoning_summary_part.done\ndata: " + string(marshal(partDone, nil)) + "\n\n")
	state.CompletedItems[state.ReasoningItemOutputIndex] = deepCopyAny(item).(map[string]any)
	sb.WriteString(buildResponsesEventObj("response.output_item.done", item, state.ReasoningItemOutputIndex, -1, ""))
}

// ensureMessageStarted 对齐 .NET EnsureMessageStarted。
func ensureMessageStarted(state *chatToResponsesStreamState, sb *strings.Builder) {
	if state.MessageAdded {
		return
	}
	state.MessageOutputIndex = nextResponsesOutputIndex(state)
	state.MessageAdded = true
	state.MessageID = "msg_" + randHex(32)
	sb.WriteString(buildResponsesEventObj("response.output_item.added", map[string]any{
		"type": "message", "id": state.MessageID, "status": "in_progress",
		"role": "assistant", "content": []any{},
	}, state.MessageOutputIndex, -1, ""))
	sb.WriteString(buildResponsesEventObj("response.content_part.added", map[string]any{
		"type": "output_text", "text": "",
	}, state.MessageOutputIndex, 0, ""))
}

// ConvertAnthropicStreamChunkToResponses 单个 Anthropic SSE 事件 → Responses SSE 事件片段
// （对齐 .NET ConvertAnthropicStreamChunkToResponses）。
func ConvertAnthropicStreamChunkToResponses(eventName, payloadJSON string, state *chatToResponsesStreamState) string {
	var sb strings.Builder
	defer func() {}()

	process := func() {
		var root map[string]any
		if unmarshalJSON([]byte(payloadJSON), &root) != nil || root == nil {
			state.ConversionFailed = true
			return
		}
		if strings.EqualFold(strings.TrimSpace(eventName), "error") || strings.EqualFold(str(root["type"]), "error") {
			state.ConversionFailed = true
			return
		}
		isMessageStart := strings.EqualFold(eventName, "message_start")
		isContentBlockStart := strings.EqualFold(eventName, "content_block_start")
		isContentBlockDelta := strings.EqualFold(eventName, "content_block_delta")
		isContentBlockStop := strings.EqualFold(eventName, "content_block_stop")
		isMessageDelta := strings.EqualFold(eventName, "message_delta")
		isMessageStop := strings.EqualFold(eventName, "message_stop")
		if !isMessageStart && !isContentBlockStart && !isContentBlockDelta && !isContentBlockStop && !isMessageDelta && !isMessageStop {
			return // 只有已知事件才参与转换，未知事件不能制造空 Responses 流
		}

		ensureResponseStarted := func() {
			if state.ResponseStarted {
				return
			}
			state.ResponseStarted = true
			state.ResponseID = "resp_" + randHex(32)
			state.CreatedAt = currentUnixSec()
			sb.WriteString(buildResponsesEventObj("response.created", map[string]any{
				"id": state.ResponseID, "object": "response", "created_at": state.CreatedAt,
				"status": "in_progress", "model": state.Model,
				"output": []any{}, "usage": nil,
			}, -1, -1, ""))
			sb.WriteString(buildResponsesEventObj("response.in_progress", map[string]any{
				"id": state.ResponseID, "object": "response", "created_at": state.CreatedAt,
				"status": "in_progress", "model": state.Model,
				"output": []any{}, "usage": nil,
			}, -1, -1, ""))
		}

		// message_start 仅提供元数据，不能单独启动空的 Responses 流。
		if isMessageStart {
			if message := mapOf(root["message"]); message != nil {
				if m, isStr := message["model"].(string); isStr {
					state.Model = m
				}
				if usage := mapOf(message["usage"]); usage != nil {
					in, _ := intOf(usage["input_tokens"])
					cached, _ := intOf(usage["cache_read_input_tokens"])
					state.UsageInput, state.UsageCached, state.UsageOutput = in, cached, 0
					if creation, has := intOf(usage["cache_creation_input_tokens"]); has {
						state.CacheCreationTokens = creation
					}
				}
			}
		}

		if isContentBlockStart {
			block := mapOf(root["content_block"])
			if block != nil {
				blockType := str(block["type"])
				switch blockType {
				case "text", "tool_use", "thinking", "redacted_thinking":
					state.SawMeaningfulEvent = true
					ensureResponseStarted()
				}
				if blockType == "redacted_thinking" {
					closeReasoningItemIfNeeded(state, &sb)
					index := nextResponsesOutputIndex(state)
					item := map[string]any{
						"type": "reasoning", "id": "rs_" + randHex(32),
						"status": "completed", "summary": []any{},
						"encrypted_content": encodeAnthropicRedactedThinking(block),
					}
					state.CompletedItems[index] = deepCopyAny(item).(map[string]any)
					sb.WriteString(buildResponsesEventObj("response.output_item.added", item, index, -1, ""))
					sb.WriteString(buildResponsesEventObj("response.output_item.done", item, index, -1, ""))
				}
				if blockType == "thinking" {
					// 分段思考（上一项尚未关闭或已关闭）均先收口再开新项，避免多段 thinking 文本与签名混拼。
					if state.ReasoningItemAdded && !state.ReasoningItemClosed {
						closeReasoningItemIfNeeded(state, &sb)
					}
					if state.ReasoningItemAdded && state.ReasoningItemClosed {
						state.ReasoningItemAdded = false
						state.ReasoningItemClosed = false
						state.ReasoningItemID = ""
						state.ReasoningItemOutputIndex = -1
						state.ReasoningBlockIndex = -1
						state.ReasoningText.Reset()
						state.ReasoningSignature = ""
					}
					if bi, hasBi := intOf(root["index"]); hasBi {
						state.ReasoningBlockIndex = bi
					} else {
						state.ReasoningBlockIndex = -1
					}
					ensureReasoningItemStarted(state, &sb)
				}
				if blockType == "text" && !state.MessageAdded {
					closeReasoningItemIfNeeded(state, &sb)
					state.MessageOutputIndex = nextResponsesOutputIndex(state)
					state.MessageAdded = true
					state.MessageID = "msg_" + randHex(32)
					sb.WriteString(buildResponsesEventObj("response.output_item.added", map[string]any{
						"type": "message", "id": state.MessageID, "status": "in_progress",
						"role": "assistant", "content": []any{},
					}, state.MessageOutputIndex, -1, ""))
					sb.WriteString(buildResponsesEventObj("response.content_part.added", map[string]any{
						"type": "output_text", "text": "",
					}, state.MessageOutputIndex, 0, ""))
				}
				if blockType == "tool_use" {
					closeReasoningItemIfNeeded(state, &sb)
					// 使用 Anthropic content block index 关联后续 input_json_delta，避免多工具串线。
					blockIndex := -1
					if v, has := intOf(root["index"]); has {
						blockIndex = v
					} else {
						blockIndex = len(state.ToolCallOutputIndices)
					}
					callID := str(block["id"])
					name := str(block["name"])
					outputIndex := nextResponsesOutputIndex(state)
					itemID := "fc_" + randHex(32)
					if callID == "" {
						callID = "call_" + randHex(32)
					}
					state.SentToolCallIDs = append(state.SentToolCallIDs, callID)
					state.ToolCallOutputIndices[blockIndex] = outputIndex
					state.ToolCallOutputIDs[blockIndex] = itemID
					state.ToolCallCallIDs[blockIndex] = callID
					state.OutputTools[blockIndex] = &responsesToolCallState{ID: callID, Name: name}
					added := responsesCall(itemID, callID, name, "", state.ToolDefinitions)
					added["status"] = "in_progress"
					sb.WriteString(buildResponsesEventObj("response.output_item.added", added, outputIndex, -1, ""))
					if inp, ok := block["input"].(map[string]any); ok && len(inp) > 0 {
						initialArgs := string(marshal(inp, nil))
						if initialArgs != "" && initialArgs != "{}" {
							state.OutputTools[blockIndex].Arguments.WriteString(initialArgs)
							def, hasDef := state.ToolDefinitions[name]
							if !(hasDef && (def.Custom || def.Search)) {
								sb.WriteString(buildResponsesEventDelta("response.function_call_arguments.delta", initialArgs,
									outputIndex, -1, itemID))
							}
						}
					}
				}
			}
		}

		if isContentBlockStop {
			if state.ReasoningItemAdded && !state.ReasoningItemClosed {
				idx, hasIdx := intOf(root["index"])
				if !hasIdx || state.ReasoningBlockIndex < 0 || idx == state.ReasoningBlockIndex {
					closeReasoningItemIfNeeded(state, &sb)
				}
			}
		}

		if isContentBlockDelta {
			if delta := mapOf(root["delta"]); delta != nil {
				deltaType := str(delta["type"])
				deltaText := str(delta["text"])
				// Anthropic 思维链增量在 delta.thinking（delta.text 只是正文）；thinking 优先、text 兜底。
				thinkingText := str(delta["thinking"])
				effectiveThinkingText := thinkingText
				if effectiveThinkingText == "" {
					effectiveThinkingText = deltaText
				}
				partialJSON := str(delta["partial_json"])
				signatureText := str(delta["signature"])

				if (deltaType == "text_delta" && deltaText != "") ||
					(deltaType == "thinking_delta" && effectiveThinkingText != "") ||
					(deltaType == "signature_delta" && signatureText != "") ||
					(deltaType == "input_json_delta" && partialJSON != "") {
					state.SawMeaningfulEvent = true
					ensureResponseStarted()
				}

				if deltaType == "text_delta" && deltaText != "" {
					closeReasoningItemIfNeeded(state, &sb)
					ensureMessageStarted(state, &sb)
					sb.WriteString(buildResponsesEventDelta("response.output_text.delta", deltaText,
						state.MessageOutputIndex, 0, state.MessageID))
					state.appendOutputText(deltaText)
				} else if deltaType == "thinking_delta" && effectiveThinkingText != "" {
					ensureReasoningItemStarted(state, &sb)
					state.ReasoningText.WriteString(effectiveThinkingText)
					sb.WriteString(buildResponsesEventDelta("response.reasoning_summary_text.delta", effectiveThinkingText,
						state.ReasoningItemOutputIndex, -1, state.ReasoningItemID))
				} else if deltaType == "signature_delta" && signatureText != "" {
					// 签名增量累积后在 reasoning 项收口时编码进桥接载体。
					state.ReasoningSignature += signatureText
				} else if deltaType == "input_json_delta" && partialJSON != "" {
					blockIndex := -1
					if v, has := intOf(root["index"]); has {
						blockIndex = v
					}
					if blockIndex >= 0 {
						if outputIndex, ok := state.ToolCallOutputIndices[blockIndex]; ok {
							itemID := state.ToolCallOutputIDs[blockIndex]
							tool := state.OutputTools[blockIndex]
							tool.Arguments.WriteString(partialJSON)
							def, hasDef := state.ToolDefinitions[tool.Name]
							if !(hasDef && (def.Custom || def.Search)) {
								sb.WriteString(buildResponsesEventDelta("response.function_call_arguments.delta", partialJSON,
									outputIndex, -1, itemID))
							}
						}
					}
				}
			}
		}

		if isMessageDelta {
			if md := mapOf(root["delta"]); md != nil {
				if stop, isStr := md["stop_reason"].(string); isStr {
					s := stop
					state.StopReason = &s
				}
			}
			if usage := mapOf(root["usage"]); usage != nil {
				in := state.UsageInput
				if v, has := intOf(usage["input_tokens"]); has && v > 0 {
					in = v
				}
				cached := state.UsageCached
				if v, has := intOf(usage["cache_read_input_tokens"]); has && v > 0 {
					cached = v
				}
				out := state.UsageOutput
				if v, has := intOf(usage["output_tokens"]); has && v > 0 {
					out = v
				}
				if v, has := intOf(usage["cache_creation_input_tokens"]); has && v > 0 {
					state.CacheCreationTokens = v
				}
				state.UsageInput, state.UsageCached, state.UsageOutput = in, cached, out
			}
		}

		if isMessageStop {
			if !state.SawMeaningfulEvent {
				state.ConversionFailed = true
				return
			}
			ensureResponseStarted()
			// reasoning 项先于 message 项关闭，保持 Responses 事件序与 Anthropic 块序一致。
			closeReasoningItemIfNeeded(state, &sb)

			if state.MessageAdded {
				outputText := state.outputText()
				sb.WriteString(buildResponsesEventDelta("response.output_text.done", outputText,
					state.MessageOutputIndex, 0, state.MessageID))
				sb.WriteString(buildResponsesEventObj("response.content_part.done", map[string]any{
					"type": "output_text", "text": outputText,
				}, state.MessageOutputIndex, 0, ""))
				messageItem := map[string]any{
					"type": "message", "id": state.MessageID, "status": "completed",
					"role":    "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": outputText}},
				}
				state.CompletedItems[state.MessageOutputIndex] = deepCopyAny(messageItem).(map[string]any)
				sb.WriteString(buildResponsesEventObj("response.output_item.done", messageItem, state.MessageOutputIndex, -1, ""))
			}

			// 工具调用按 output_index 排序收口。
			type toolEntry struct {
				blockIndex, outputIndex int
			}
			var entries []toolEntry
			for bi, oi := range state.ToolCallOutputIndices {
				entries = append(entries, toolEntry{blockIndex: bi, outputIndex: oi})
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].outputIndex < entries[j].outputIndex })
			for _, e := range entries {
				callID := state.ToolCallCallIDs[e.blockIndex]
				if callID == "" {
					fbIdx := e.outputIndex
					if state.MessageAdded {
						fbIdx = e.outputIndex - 1
					}
					if fbIdx >= 0 && fbIdx < len(state.SentToolCallIDs) {
						callID = state.SentToolCallIDs[fbIdx]
					}
				}
				tool := state.OutputTools[e.blockIndex]
				args := tool.Arguments.String()
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				item := responsesCall(state.ToolCallOutputIDs[e.blockIndex], callID, tool.Name, args, state.ToolDefinitions)
				sb.WriteString(buildToolArgumentsDone(item, e.outputIndex))
				state.CompletedItems[e.outputIndex] = deepCopyAny(item).(map[string]any)
				sb.WriteString(buildResponsesEventObj("response.output_item.done", item, e.outputIndex, -1, ""))
			}

			inp, cached, outp := state.UsageInput, state.UsageCached, state.UsageOutput
			incomplete := state.StopReason != nil && *state.StopReason == "max_tokens"
			incompleteDetails := any(nil)
			if incomplete {
				incompleteDetails = map[string]any{"reason": "max_output_tokens"}
			}
			// CompletedItems 按 output_index 排序输出。
			keys := make([]int, 0, len(state.CompletedItems))
			for k := range state.CompletedItems {
				keys = append(keys, k)
			}
			sort.Ints(keys)
			outputArr := make([]any, 0, len(keys))
			for _, k := range keys {
				outputArr = append(outputArr, deepCopyAny(state.CompletedItems[k]))
			}
			sb.WriteString(buildResponsesEventObj(
				map[bool]string{true: "response.incomplete", false: "response.completed"}[incomplete],
				map[string]any{
					"id": state.ResponseID, "object": "response", "created_at": state.CreatedAt,
					"status":             map[bool]string{true: "incomplete", false: "completed"}[incomplete],
					"incomplete_details": incompleteDetails,
					"model":              state.Model,
					"output":             outputArr,
					"usage": map[string]any{
						"prompt_tokens":         inp + cached + state.CacheCreationTokens,
						"completion_tokens":     outp,
						"total_tokens":          inp + cached + state.CacheCreationTokens + outp,
						"prompt_tokens_details": map[string]any{"cached_tokens": cached},
						// Anthropic input_tokens 是新输入，Responses 输入需包含缓存读写。
						"input_tokens":        inp + cached + state.CacheCreationTokens,
						"output_tokens":       outp,
						"total_output_tokens": outp,
						"input_tokens_details": map[string]any{
							"cached_tokens": cached, "cached_creation_tokens": state.CacheCreationTokens,
						},
					},
				}, -1, -1, ""))
			state.Done = true
		}
	}
	process()
	if state.ConversionFailed {
		return ""
	}
	return sb.String()
}

// BuildResponsesStreamFromAnthropic 完整 Anthropic SSE 聚合重建为 Responses SSE
// （对齐 .NET BuildResponsesStreamFromAnthropic）。
func BuildResponsesStreamFromAnthropic(sseBody string) string {
	state := newChatToResponsesStreamState()
	var builder strings.Builder
	var currentEvent string
	var dataLines []string

	flushEvent := func() {
		if len(dataLines) == 0 {
			currentEvent = ""
			return
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		trimmed := strings.TrimSpace(payload)
		if trimmed != "" && !strings.EqualFold(trimmed, "[DONE]") {
			builder.WriteString(ConvertAnthropicStreamChunkToResponses(currentEvent, payload, state))
		}
		currentEvent = ""
	}

	for _, line := range strings.Split(sseBody, "\n") {
		line = strings.TrimRight(line, "\r")
		if val, ok := extractSseFieldPayload(line, "event"); ok {
			currentEvent = strings.TrimSpace(val)
			continue
		}
		if line == "" {
			flushEvent()
			continue
		}
		if val, ok := extractSseFieldPayload(line, "data"); ok {
			dataLines = append(dataLines, val)
		}
	}
	flushEvent()
	return builder.String()
}

// extractSseFieldPayload 对齐 .NET TryExtractSseFieldPayload：兼容 "data:value" 与 "data: value"。
func extractSseFieldPayload(line, fieldName string) (string, bool) {
	prefix := fieldName + ":"
	if len(line) < len(prefix) || !strings.EqualFold(line[:len(prefix)], prefix) {
		return "", false
	}
	value := line[len(prefix):]
	if strings.HasPrefix(value, " ") {
		value = value[1:]
	}
	return value, true
}
