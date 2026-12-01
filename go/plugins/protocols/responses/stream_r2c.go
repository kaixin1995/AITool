package responses

// Responses SSE → Chat Completions SSE 流式聚合（对齐 .NET ConvertResponsesStreamingToChat
// + ResponsesToChatStreamState）。失败约定：转换失败返回空（调用方回退透传，不得把
// 原始 Responses SSE 当 Chat SSE 返回）。

import (
	"encoding/json"
	"strings"
)

// ResponsesToChatStreamState 导出别名。
type ResponsesToChatStreamState = responsesToChatStreamState

// NewResponsesToChatState 创建 Responses → Chat 流式状态。
func NewResponsesToChatState(modelName string, requestBody []byte) *ResponsesToChatStreamState {
	state := &ResponsesToChatStreamState{
		Model:                   modelName,
		MessageItemDeltaByID:    map[string]bool{},
		MessageItemDeltaByIdx:   map[int]bool{},
		MessageItemDoneByID:     map[string]bool{},
		MessageItemDoneByIdx:    map[int]bool{},
		ReasoningItemDeltaByID:  map[string]bool{},
		ReasoningItemDeltaByIdx: map[int]bool{},
		ReasoningItemDoneByID:   map[string]bool{},
		ReasoningItemDoneByIdx:  map[int]bool{},
		ToolCalls:               map[int]*responsesToolCallState{},
		ToolCallChatIndices:     map[int]int{},
		ReverseToolNames:        extractReverseToolNames(requestBody),
	}
	return state
}

// ConvertEvent 把单条 Responses SSE 事件实时转为 OpenAI Chat SSE 片段。
func (s *ResponsesToChatStreamState) ConvertEvent(eventName, payloadJSON string) string {
	return convertResponsesStreamingToChat("event: "+eventName+"\ndata: "+payloadJSON+"\n\n", s)
}

func extractReverseToolNames(requestBody []byte) map[string]string {
	out := map[string]string{}
	if len(requestBody) == 0 {
		return out
	}
	var root map[string]any
	if json.Unmarshal(requestBody, &root) != nil {
		return out
	}
	for _, item := range arrOf(root["tools"]) {
		tool := mapOf(item)
		if tool == nil {
			continue
		}
		fn := mapOf(tool["function"])
		if fn == nil {
			continue
		}
		if name, ok := fn["name"].(string); ok && name != "" {
			if _, ok2 := out[name]; !ok2 {
				out[name] = name
			}
		}
	}
	return out
}

// responsesToChatStreamState 流式聚合共享状态。
type responsesToChatStreamState struct {
	RoleChunkSent            bool
	Completed                bool
	ConversionFailed         bool
	Model                    string
	ContentText              strings.Builder
	ReasoningText            strings.Builder
	MessageItemDeltaByID     map[string]bool
	MessageItemDeltaByIdx    map[int]bool
	MessageItemDoneByID      map[string]bool
	MessageItemDoneByIdx     map[int]bool
	SawUnkeyedTextDelta      bool
	ReasoningItemDeltaByID   map[string]bool
	ReasoningItemDeltaByIdx  map[int]bool
	ReasoningItemDoneByID    map[string]bool
	ReasoningItemDoneByIdx   map[int]bool
	SawUnkeyedReasoningDelta bool
	ToolCalls                map[int]*responsesToolCallState
	ToolCallChatIndices      map[int]int
	InputTokens              int
	CachedTokens             int
	CacheWriteTokens         int
	OutputTokens             int
	ReverseToolNames         map[string]string
}

// responsesToolCallState 单个工具调用增量状态。
type responsesToolCallState struct {
	ID               string
	Name             string
	IsCustom         bool
	ArgumentsEmitted bool
	Arguments        strings.Builder
	CustomInput      strings.Builder
}

// ConvertResponsesStreamingToChat 完整 Responses SSE 聚合为 Chat SSE chunks
// （对齐 .NET 公开重载；reverse 工具名映射可空）。
func ConvertResponsesStreamingToChat(sseBody, modelName string, in, cached, out int64, reverseToolNames map[string]string) string {
	state := &responsesToChatStreamState{
		Model:                   modelName,
		InputTokens:             int(in),
		CachedTokens:            int(cached),
		OutputTokens:            int(out),
		MessageItemDeltaByID:    map[string]bool{},
		MessageItemDeltaByIdx:   map[int]bool{},
		MessageItemDoneByID:     map[string]bool{},
		MessageItemDoneByIdx:    map[int]bool{},
		ReasoningItemDeltaByID:  map[string]bool{},
		ReasoningItemDeltaByIdx: map[int]bool{},
		ReasoningItemDoneByID:   map[string]bool{},
		ReasoningItemDoneByIdx:  map[int]bool{},
		ToolCalls:               map[int]*responsesToolCallState{},
		ToolCallChatIndices:     map[int]int{},
		ReverseToolNames:        map[string]string{},
	}
	for k, v := range reverseToolNames {
		state.ReverseToolNames[k] = v
	}
	return convertResponsesStreamingToChat(sseBody, state)
}

func buildChatCompletionChunk(modelName string, delta map[string]any, finishReason string, usage map[string]any) string {
	choice := map[string]any{"index": 0, "delta": delta}
	if finishReason == "" {
		choice["finish_reason"] = nil
	} else {
		choice["finish_reason"] = finishReason
	}
	payload := map[string]any{
		"id": "chatcmpl-" + randHex(32), "object": "chat.completion.chunk",
		"created": timeNowSec(), "model": modelName,
		"choices": []any{choice},
	}
	if usage != nil {
		payload["usage"] = usage
	}
	return "data: " + string(marshal(payload, nil)) + "\n\n"
}

// itemKey 解析 output_index 与 item id。
func itemKey(root map[string]any, itemEl map[string]any) (string, int) {
	itemID := ""
	if itemEl != nil {
		if id, isStr := itemEl["id"].(string); isStr {
			itemID = id
		}
	}
	if itemID == "" {
		if id, isStr := root["item_id"].(string); isStr {
			itemID = id
		}
	}
	outputIndex := -1
	if v, ok := intOf(root["output_index"]); ok {
		outputIndex = v
	}
	return itemID, outputIndex
}

func convertResponsesStreamingToChat(sseBody string, state *responsesToChatStreamState) string {
	var builder strings.Builder
	finishReason := "stop"

	emitAssistantText := func(deltaText string) {
		if deltaText == "" {
			return
		}
		if !state.RoleChunkSent {
			builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
				"role": "assistant", "content": "",
			}, "", nil))
			state.RoleChunkSent = true
		}
		state.ContentText.WriteString(deltaText)
		builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
			"content": deltaText,
		}, "", nil))
	}
	emitAssistantReasoning := func(deltaText string) {
		if deltaText == "" {
			return
		}
		if !state.RoleChunkSent {
			builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
				"role": "assistant", "content": "",
			}, "", nil))
			state.RoleChunkSent = true
		}
		state.ReasoningText.WriteString(deltaText)
		builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
			"reasoning_content": deltaText,
		}, "", nil))
	}
	markMessageDelta := func(itemID string, outputIndex int) {
		if itemID != "" {
			state.MessageItemDeltaByID[itemID] = true
		}
		if outputIndex >= 0 {
			state.MessageItemDeltaByIdx[outputIndex] = true
		}
		if itemID == "" && outputIndex < 0 {
			state.SawUnkeyedTextDelta = true
		}
	}
	hasMessageDelta := func(itemID string, outputIndex int) bool {
		if itemID != "" && state.MessageItemDeltaByID[itemID] {
			return true
		}
		if outputIndex >= 0 && state.MessageItemDeltaByIdx[outputIndex] {
			return true
		}
		return state.SawUnkeyedTextDelta
	}
	markMessageDone := func(itemID string, outputIndex int) {
		if itemID != "" {
			state.MessageItemDoneByID[itemID] = true
		}
		if outputIndex >= 0 {
			state.MessageItemDoneByIdx[outputIndex] = true
		}
	}
	wasMessageHandled := func(itemID string, outputIndex int) bool {
		if state.SawUnkeyedTextDelta {
			return true
		}
		if itemID != "" && (state.MessageItemDoneByID[itemID] || state.MessageItemDeltaByID[itemID]) {
			return true
		}
		if outputIndex >= 0 && (state.MessageItemDoneByIdx[outputIndex] || state.MessageItemDeltaByIdx[outputIndex]) {
			return true
		}
		return false
	}
	markReasoningDelta := func(itemID string, outputIndex int) {
		if itemID != "" {
			state.ReasoningItemDeltaByID[itemID] = true
		}
		if outputIndex >= 0 {
			state.ReasoningItemDeltaByIdx[outputIndex] = true
		}
		if itemID == "" && outputIndex < 0 {
			state.SawUnkeyedReasoningDelta = true
		}
	}
	hasReasoningDelta := func(itemID string, outputIndex int) bool {
		if itemID != "" && state.ReasoningItemDeltaByID[itemID] {
			return true
		}
		if outputIndex >= 0 && state.ReasoningItemDeltaByIdx[outputIndex] {
			return true
		}
		return state.SawUnkeyedReasoningDelta
	}
	markReasoningDone := func(itemID string, outputIndex int) {
		if itemID != "" {
			state.ReasoningItemDoneByID[itemID] = true
		}
		if outputIndex >= 0 {
			state.ReasoningItemDoneByIdx[outputIndex] = true
		}
	}
	wasReasoningHandled := func(itemID string, outputIndex int) bool {
		if state.SawUnkeyedReasoningDelta {
			return true
		}
		if itemID != "" && (state.ReasoningItemDoneByID[itemID] || state.ReasoningItemDeltaByID[itemID]) {
			return true
		}
		if outputIndex >= 0 && (state.ReasoningItemDoneByIdx[outputIndex] || state.ReasoningItemDeltaByIdx[outputIndex]) {
			return true
		}
		return false
	}
	ensureRoleChunk := func() {
		if !state.RoleChunkSent {
			builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
				"role": "assistant", "content": "",
			}, "", nil))
			state.RoleChunkSent = true
		}
	}
	ensureChatIndex := func(outputIndex int) int {
		if chatIndex, ok := state.ToolCallChatIndices[outputIndex]; ok {
			return chatIndex
		}
		chatIndex := len(state.ToolCallChatIndices)
		state.ToolCallChatIndices[outputIndex] = chatIndex
		return chatIndex
	}

	flushEvent := func(currentEvent string, dataLines []string) string {
		if state.Completed || state.ConversionFailed {
			return ""
		}
		if len(dataLines) == 0 {
			return ""
		}
		payload := strings.Join(dataLines, "\n")
		if strings.TrimSpace(payload) == "" || strings.EqualFold(payload, "[DONE]") {
			return ""
		}
		var root map[string]any
		if json.Unmarshal([]byte(payload), &root) != nil || root == nil {
			state.ConversionFailed = true
			return ""
		}
		eventType := currentEvent
		if eventType == "" {
			eventType = str(root["type"])
		}

		if strings.EqualFold(eventType, "response.failed") || strings.EqualFold(eventType, "error") {
			state.ConversionFailed = true
			return ""
		}

		if strings.EqualFold(eventType, "response.created") || strings.EqualFold(eventType, "response.in_progress") {
			if resp := mapOf(root["response"]); resp != nil {
				if m, isStr := resp["model"].(string); isStr {
					state.Model = m
				}
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.output_text.delta") ||
			strings.EqualFold(eventType, "response.output_text.done") {
			itemID, outIdx := itemKey(root, nil)
			isDone := strings.EqualFold(eventType, "response.output_text.done")
			if !isDone || !hasMessageDelta(itemID, outIdx) {
				key := "delta"
				if isDone {
					key = "text"
				}
				deltaText := str(root[key])
				if deltaText != "" {
					emitAssistantText(deltaText)
					markMessageDelta(itemID, outIdx)
				}
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.refusal.delta") ||
			strings.EqualFold(eventType, "response.refusal.done") {
			itemID, outIdx := itemKey(root, nil)
			isDone := strings.EqualFold(eventType, "response.refusal.done")
			if !isDone || !hasMessageDelta(itemID, outIdx) {
				deltaText := str(root["delta"])
				if deltaText == "" {
					deltaText = str(root["refusal"])
				}
				if deltaText != "" {
					emitAssistantText(deltaText)
					markMessageDelta(itemID, outIdx)
				}
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.output_item.added") {
			if item := mapOf(root["item"]); item != nil && strings.EqualFold(str(item["type"]), "message") {
				itemID, outIdx := itemKey(root, item)
				if itemID != "" {
					state.MessageItemDeltaByID[itemID] = false
				}
				if outIdx >= 0 {
					state.MessageItemDeltaByIdx[outIdx] = false
				}
				var extracted []string
				if content, isArr := item["content"].([]any); isArr {
					for _, partNode := range content {
						part, isPartObj := partNode.(map[string]any)
						if !isPartObj {
							continue
						}
						pt := str(part["type"])
						if (strings.EqualFold(pt, "output_text") || strings.EqualFold(pt, "text")) &&
							part["text"] != nil {
							extracted = append(extracted, str(part["text"]))
						}
					}
				}
				inlineText := strings.Join(extracted, "")
				if inlineText != "" {
					emitAssistantText(inlineText)
					markMessageDelta(itemID, outIdx)
				}
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.output_item.done") {
			item := mapOf(root["item"])
			if item == nil {
				return ""
			}
			doneType := str(item["type"])
			if strings.EqualFold(doneType, "message") {
				itemID, outIdx := itemKey(root, item)
				if !hasMessageDelta(itemID, outIdx) {
					if content, isArr := item["content"].([]any); isArr {
						var fallbackParts []string
						for _, partNode := range content {
							part, isPartObj := partNode.(map[string]any)
							if !isPartObj {
								continue
							}
							pt := str(part["type"])
							if (strings.EqualFold(pt, "output_text") || strings.EqualFold(pt, "text")) && part["text"] != nil {
								fallbackParts = append(fallbackParts, str(part["text"]))
							} else if strings.EqualFold(pt, "refusal") {
								rf := str(part["refusal"])
								if rf == "" {
									rf = str(part["text"])
								}
								if rf != "" {
									fallbackParts = append(fallbackParts, rf)
								}
							}
						}
						fallbackText := strings.Join(fallbackParts, "")
						if fallbackText != "" {
							emitAssistantText(fallbackText)
							markMessageDelta(itemID, outIdx)
						}
					}
				}
				markMessageDone(itemID, outIdx)
				return ""
			}
			if strings.EqualFold(doneType, "reasoning") {
				itemID, outIdx := itemKey(root, item)
				if !hasReasoningDelta(itemID, outIdx) {
					var reasonSb strings.Builder
					if summary, isArr := item["summary"].([]any); isArr {
						for _, sp := range summary {
							if po, isObj := sp.(map[string]any); isObj {
								reasonSb.WriteString(str(po["text"]))
							}
						}
					}
					if content, isArr := item["content"].([]any); isArr {
						for _, cp := range content {
							if po, isObj := cp.(map[string]any); isObj {
								reasonSb.WriteString(str(po["text"]))
							}
						}
					}
					if reasonSb.Len() > 0 {
						emitAssistantReasoning(reasonSb.String())
						markReasoningDelta(itemID, outIdx)
					}
				}
				markReasoningDone(itemID, outIdx)
				return ""
			}
			if strings.EqualFold(doneType, "function_call") || strings.EqualFold(doneType, "custom_tool_call") {
				state.handleToolCallDone(&builder, root, item, doneType, ensureChatIndex, ensureRoleChunk)
				return ""
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.reasoning_summary_text.delta") ||
			strings.EqualFold(eventType, "response.reasoning_text.delta") ||
			strings.EqualFold(eventType, "response.reasoning_summary_text.done") ||
			strings.EqualFold(eventType, "response.reasoning_text.done") {
			itemID, outIdx := itemKey(root, nil)
			isDone := strings.HasSuffix(strings.ToLower(eventType), ".done")
			if !isDone || !hasReasoningDelta(itemID, outIdx) {
				key := "delta"
				if isDone {
					key = "text"
				}
				deltaText := str(root[key])
				if deltaText != "" {
					emitAssistantReasoning(deltaText)
					markReasoningDelta(itemID, outIdx)
				}
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.output_item.added") {
			// function_call / custom_tool_call added：建工具状态 + 发起手 chunk。
			item := mapOf(root["item"])
			if item != nil {
				doneType := str(item["type"])
				if strings.EqualFold(doneType, "function_call") || strings.EqualFold(doneType, "custom_tool_call") {
					state.handleToolCallAdded(&builder, root, item, doneType, ensureChatIndex, ensureRoleChunk)
				}
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.function_call_arguments.delta") {
			outputIndex := -1
			if v, ok := intOf(root["output_index"]); ok {
				outputIndex = v
			}
			deltaText := str(root["delta"])
			if outputIndex >= 0 && deltaText != "" {
				toolCall, ok := state.ToolCalls[outputIndex]
				if !ok {
					toolCall = &responsesToolCallState{ID: "call_" + randHex(32)}
					state.ToolCalls[outputIndex] = toolCall
				}
				toolCall.Arguments.WriteString(deltaText)
				toolCall.ArgumentsEmitted = true
				chatIndex := ensureChatIndex(outputIndex)
				ensureRoleChunk()
				builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
					"tool_calls": []any{map[string]any{
						"index":    chatIndex,
						"function": map[string]any{"arguments": deltaText},
					}},
				}, "", nil))
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.function_call_arguments.done") {
			outputIndex := -1
			if v, ok := intOf(root["output_index"]); ok {
				outputIndex = v
			}
			fullArgs := str(root["arguments"])
			if outputIndex >= 0 {
				if toolCall, ok := state.ToolCalls[outputIndex]; ok && !toolCall.ArgumentsEmitted {
					normalizedArgs := fullArgs
					if strings.TrimSpace(normalizedArgs) == "" {
						normalizedArgs = "{}"
					}
					toolCall.Arguments.WriteString(normalizedArgs)
					toolCall.ArgumentsEmitted = true
					chatIndex := ensureChatIndex(outputIndex)
					ensureRoleChunk()
					builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
						"tool_calls": []any{map[string]any{
							"index":    chatIndex,
							"function": map[string]any{"arguments": normalizedArgs},
						}},
					}, "", nil))
				}
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.custom_tool_call_input.delta") {
			outputIndex := -1
			if v, ok := intOf(root["output_index"]); ok {
				outputIndex = v
			}
			deltaText := str(root["delta"])
			if outputIndex >= 0 && deltaText != "" {
				toolCall, ok := state.ToolCalls[outputIndex]
				if !ok {
					toolCall = &responsesToolCallState{ID: "call_" + randHex(32), IsCustom: true}
					state.ToolCalls[outputIndex] = toolCall
				}
				toolCall.IsCustom = true
				toolCall.CustomInput.WriteString(deltaText)
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.custom_tool_call_input.done") {
			outputIndex := -1
			if v, ok := intOf(root["output_index"]); ok {
				outputIndex = v
			}
			if outputIndex >= 0 {
				if toolCall, ok := state.ToolCalls[outputIndex]; ok && !toolCall.ArgumentsEmitted {
					customInput := ""
					if s, isStr := root["input"].(string); isStr {
						customInput = s
					} else {
						customInput = toolCall.CustomInput.String()
					}
					jsonArgs, _ := json.Marshal(map[string]any{"input": customInput})
					toolCall.Arguments.WriteString(string(jsonArgs))
					toolCall.ArgumentsEmitted = true
					chatIndex := ensureChatIndex(outputIndex)
					ensureRoleChunk()
					builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
						"tool_calls": []any{map[string]any{
							"index":    chatIndex,
							"function": map[string]any{"arguments": string(jsonArgs)},
						}},
					}, "", nil))
				}
			}
			return ""
		}

		if strings.EqualFold(eventType, "response.completed") || strings.EqualFold(eventType, "response.incomplete") {
			state.handleCompleted(&builder, eventType, root, wasMessageHandled, wasReasoningHandled,
				emitAssistantText, emitAssistantReasoning, ensureChatIndex, ensureRoleChunk, &finishReason)
		}
		return ""
	}

	var currentEvent string
	var dataLines []string
	for _, line := range strings.Split(sseBody, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) >= 6 && strings.EqualFold(line[:6], "event:") {
			currentEvent = strings.TrimSpace(line[6:])
			continue
		}
		if line == "" {
			flushEvent(currentEvent, dataLines)
			currentEvent = ""
			dataLines = nil
			continue
		}
		if len(line) >= 5 && strings.EqualFold(line[:5], "data:") {
			data := line[5:]
			if strings.HasPrefix(data, " ") {
				data = data[1:]
			}
			dataLines = append(dataLines, data)
		}
	}
	flushEvent(currentEvent, dataLines)

	if state.ConversionFailed {
		return ""
	}
	_ = finishReason
	return builder.String()
}

// handleToolCallAdded function_call/custom_tool_call added 事件处理。
func (state *responsesToChatStreamState) handleToolCallAdded(
	builder *strings.Builder, root, item map[string]any, doneType string,
	ensureChatIndex func(int) int, ensureRoleChunk func(),
) {
	isCustom := strings.EqualFold(doneType, "custom_tool_call")
	index := -1
	if v, ok := intOf(root["output_index"]); ok {
		index = v
	} else {
		index = len(state.ToolCalls)
	}
	callID := str(item["call_id"])
	rawName := str(item["name"])
	name := rawName
	if restored, ok := state.ReverseToolNames[rawName]; ok {
		name = restored
	}

	chatIndex := ensureChatIndex(index)
	toolCall, ok := state.ToolCalls[index]
	if !ok {
		toolCall = &responsesToolCallState{IsCustom: isCustom}
		state.ToolCalls[index] = toolCall
	} else if isCustom {
		toolCall.IsCustom = true
	}
	if strings.TrimSpace(callID) != "" {
		toolCall.ID = callID
	} else if strings.TrimSpace(toolCall.ID) == "" {
		toolCall.ID = "call_" + randHex(32)
	}
	if strings.TrimSpace(name) != "" {
		toolCall.Name = name
	}
	ensureRoleChunk()
	builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
		"tool_calls": []any{map[string]any{
			"index": chatIndex, "id": toolCall.ID, "type": "function",
			"function": map[string]any{"name": toolCall.Name, "arguments": ""},
		}},
	}, "", nil))
}

// handleToolCallDone function_call/custom_tool_call done 事件处理（含无参数回退）。
func (state *responsesToChatStreamState) handleToolCallDone(
	builder *strings.Builder, root, item map[string]any, doneType string,
	ensureChatIndex func(int) int, ensureRoleChunk func(),
) {
	isCustom := strings.EqualFold(doneType, "custom_tool_call")
	outputIndex := -1
	if v, ok := intOf(root["output_index"]); ok {
		outputIndex = v
	} else {
		outputIndex = len(state.ToolCalls)
	}
	callID := str(item["call_id"])
	rawName := str(item["name"])
	name := rawName
	if restored, ok := state.ReverseToolNames[rawName]; ok {
		name = restored
	}

	chatIndex := ensureChatIndex(outputIndex)
	toolCall, ok := state.ToolCalls[outputIndex]
	if !ok {
		toolCall = &responsesToolCallState{
			ID: orDef(callID, "call_"+randHex(32)), Name: name, IsCustom: isCustom,
		}
		state.ToolCalls[outputIndex] = toolCall
		ensureRoleChunk()
		builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
			"tool_calls": []any{map[string]any{
				"index": chatIndex, "id": toolCall.ID, "type": "function",
				"function": map[string]any{"name": toolCall.Name, "arguments": ""},
			}},
		}, "", nil))
	}

	if !toolCall.ArgumentsEmitted {
		var fallbackArgs string
		if isCustom {
			customInput := ""
			if s, isStr := item["input"].(string); isStr {
				customInput = s
			} else {
				customInput = toolCall.CustomInput.String()
			}
			b, _ := json.Marshal(map[string]any{"input": customInput})
			fallbackArgs = string(b)
		} else if argsEl, has := item["arguments"]; has {
			if s, isStr := argsEl.(string); isStr {
				fallbackArgs = orDef(s, "{}")
			} else {
				b, _ := json.Marshal(argsEl)
				fallbackArgs = string(b)
			}
			if strings.TrimSpace(fallbackArgs) == "" {
				fallbackArgs = "{}"
			}
		} else {
			fallbackArgs = "{}"
		}
		if fallbackArgs != "" {
			toolCall.Arguments.WriteString(fallbackArgs)
			toolCall.ArgumentsEmitted = true
			builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
				"tool_calls": []any{map[string]any{
					"index":    chatIndex,
					"function": map[string]any{"arguments": fallbackArgs},
				}},
			}, "", nil))
		}
	}
}

// handleCompleted response.completed/incomplete 终态处理（补漏 + usage + [DONE]）。
func (state *responsesToChatStreamState) handleCompleted(
	builder *strings.Builder, eventType string, root map[string]any,
	wasMessageHandled, wasReasoningHandled func(string, int) bool,
	emitAssistantText, emitAssistantReasoning func(string),
	ensureChatIndex func(int) int, ensureRoleChunk func(),
	finishReason *string,
) {
	completedResponse := mapOf(root["response"])
	if completedResponse == nil {
		return
	}
	incomplete := strings.EqualFold(eventType, "response.incomplete")
	if incomplete {
		reason := ""
		if details, isObj := completedResponse["incomplete_details"].(map[string]any); isObj {
			reason = str(details["reason"])
		}
		if !strings.EqualFold(reason, "max_output_tokens") {
			state.ConversionFailed = true
			return
		}
	}
	if m, isStr := completedResponse["model"].(string); isStr {
		state.Model = m
	}

	completedOutput, isArr := completedResponse["output"].([]any)
	if !isArr {
		completedOutput = nil
	} else {
		var extractedTexts []string
		for completedIdx, outputItemNode := range completedOutput {
			outputItem, isObj := outputItemNode.(map[string]any)
			if !isObj {
				continue
			}
			outputItemType := str(outputItem["type"])
			if outputItemType == "" {
				continue
			}
			completedItemID := str(outputItem["id"])
			if strings.EqualFold(outputItemType, "message") && !wasMessageHandled(completedItemID, completedIdx) {
				if content, isContentArr := outputItem["content"].([]any); isContentArr {
					for _, partNode := range content {
						part, isPartObj := partNode.(map[string]any)
						if !isPartObj {
							continue
						}
						pt := str(part["type"])
						if (strings.EqualFold(pt, "output_text") || strings.EqualFold(pt, "text")) && part["text"] != nil {
							extractedTexts = append(extractedTexts, str(part["text"]))
						} else if strings.EqualFold(pt, "refusal") {
							rfText := str(part["refusal"])
							if rfText == "" {
								rfText = str(part["text"])
							}
							if rfText != "" {
								extractedTexts = append(extractedTexts, rfText)
							}
						} else if (strings.EqualFold(pt, "reasoning") || strings.EqualFold(pt, "reasoning_summary")) &&
							part["text"] != nil && !wasReasoningHandled(completedItemID, completedIdx) {
							emitAssistantReasoning(str(part["text"]))
						}
					}
				}
			} else if strings.EqualFold(outputItemType, "reasoning") && !wasReasoningHandled(completedItemID, completedIdx) {
				var reasonSb strings.Builder
				if summary, isSumArr := outputItem["summary"].([]any); isSumArr {
					for _, summaryPart := range summary {
						if po, isObj := summaryPart.(map[string]any); isObj {
							reasonSb.WriteString(str(po["text"]))
						}
					}
				}
				if content, isContArr := outputItem["content"].([]any); isContArr {
					for _, reasonPart := range content {
						if po, isObj := reasonPart.(map[string]any); isObj {
							reasonSb.WriteString(str(po["text"]))
						}
					}
				}
				if reasonSb.Len() > 0 {
					emitAssistantReasoning(reasonSb.String())
				}
			} else if strings.EqualFold(outputItemType, "function_call") || strings.EqualFold(outputItemType, "custom_tool_call") {
				isCustom := strings.EqualFold(outputItemType, "custom_tool_call")
				index := completedIdx
				if v, ok := intOf(outputItem["output_index"]); ok {
					index = v
				}
				callID := str(outputItem["call_id"])
				rawName := str(outputItem["name"])
				name := rawName
				if restored, ok := state.ReverseToolNames[rawName]; ok {
					name = restored
				}
				var arguments string
				if isCustom {
					customInput := ""
					if inputEl, has := outputItem["input"]; has {
						if s, isStr := inputEl.(string); isStr {
							customInput = s
						} else {
							b, _ := json.Marshal(inputEl)
							customInput = string(b)
						}
					}
					b, _ := json.Marshal(map[string]any{"input": customInput})
					arguments = string(b)
				} else {
					if argsEl, has := outputItem["arguments"]; has {
						if s, isStr := argsEl.(string); isStr {
							arguments = orDef(s, "{}")
						} else {
							b, _ := json.Marshal(argsEl)
							arguments = string(b)
						}
						if strings.TrimSpace(arguments) == "" {
							arguments = "{}"
						}
					} else {
						arguments = "{}"
					}
				}
				chatIndex := ensureChatIndex(index)
				toolCall, ok := state.ToolCalls[index]
				if !ok {
					toolCall = &responsesToolCallState{
						ID: orDef(callID, "call_"+randHex(32)), Name: name, IsCustom: isCustom,
					}
					state.ToolCalls[index] = toolCall
					ensureRoleChunk()
					builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
						"tool_calls": []any{map[string]any{
							"index": chatIndex, "id": toolCall.ID, "type": "function",
							"function": map[string]any{"name": toolCall.Name, "arguments": ""},
						}},
					}, "", nil))
				}
				if arguments != "" && !toolCall.ArgumentsEmitted && toolCall.Arguments.Len() == 0 {
					toolCall.Arguments.WriteString(arguments)
					toolCall.ArgumentsEmitted = true
					builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{
						"tool_calls": []any{map[string]any{
							"index":    chatIndex,
							"function": map[string]any{"arguments": arguments},
						}},
					}, "", nil))
				}
			}
		}
		if len(extractedTexts) > 0 {
			emitAssistantText(strings.Join(extractedTexts, ""))
		}
	}

	inputTokensFromUsage := false
	if usage := mapOf(completedResponse["usage"]); usage != nil {
		if v, ok := intOf(usage["input_tokens"]); ok {
			state.InputTokens = v
			inputTokensFromUsage = true
		}
		if v, ok := intOf(usage["output_tokens"]); ok {
			state.OutputTokens = v
		}
		if details := mapOf(usage["input_tokens_details"]); details != nil {
			if v, ok := intOf(details["cached_tokens"]); ok {
				state.CachedTokens = v
			}
			if v, ok := intOf(details["cached_creation_tokens"]); ok {
				state.CacheWriteTokens = v
			} else if v, ok := intOf(details["cache_write_tokens"]); ok {
				state.CacheWriteTokens = v
			}
		}
	}

	*finishReason = "stop"
	if incomplete {
		*finishReason = "length"
	} else if len(state.ToolCalls) > 0 {
		*finishReason = "tool_calls"
	}
	state.Completed = true
	// OpenAI 协议 prompt_tokens 含缓存命中：completed 未提供 input_tokens 时还原为 新输入+缓存。
	promptTokens := state.InputTokens
	if !inputTokensFromUsage {
		promptTokens = state.InputTokens + state.CachedTokens + state.CacheWriteTokens
	}
	builder.WriteString(buildChatCompletionChunk(state.Model, map[string]any{}, *finishReason, map[string]any{
		"prompt_tokens": promptTokens,
		"prompt_tokens_details": map[string]any{
			"cached_tokens":          state.CachedTokens,
			"cached_creation_tokens": state.CacheWriteTokens,
		},
		"completion_tokens": state.OutputTokens,
		"total_tokens":      promptTokens + state.OutputTokens,
	}))
	builder.WriteString("data: [DONE]\n\n")
}

// intOf 数值提取（仅接受数值类型）。
func intOf(v any) (int, bool) {
	switch t := v.(type) {
	case float64:
		return int(t), true
	case int:
		return t, true
	case int64:
		return int(t), true
	}
	return 0, false
}
