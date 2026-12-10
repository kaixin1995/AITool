package a2r

// Responses SSE → Anthropic SSE 流式转换（对齐 .NET ConvertResponsesSseEventToAnthropic +
// ResponsesToAnthropicStreamState + BuildAnthropicStreamFromResponses + RebuildAnthropicSseFromResponse）。

import (
	"encoding/json"
	"strings"
)

// responsesOutputItemState 单个 Responses 输出项的转换状态。
type responsesOutputItemState struct {
	Kind              string // message / reasoning / function_call / custom_tool_call
	BlockIndex        int
	BlockClosed       bool
	HasTextDelta      bool
	HasReasoningDelta bool
}

// ResponsesToAnthropicStreamState 逐事件直转状态（导出别名）。
type ResponsesToAnthropicStreamState = responsesToAnthropicStreamState

// responsesToAnthropicStreamState 逐事件直转状态。
type responsesToAnthropicStreamState struct {
	Core                  *anthropicCoreState
	Model                 string
	TotalInput            *int
	CacheRead             *int
	CacheWrite            *int
	Output                *int
	Completed             bool
	Failed                bool
	Items                 map[int]*responsesOutputItemState
	ToolCallsWithDelta    map[int]bool
	CustomToolInputs      map[int]*strings.Builder
	ReverseToolNames      map[string]string
	HasTextDelta          bool
	HasReasoningDelta     bool
	ActiveToolOutputIndex int
	hasActiveTool         bool
	DeferredEvents        []deferredEvent
	EmittedOutputIndices  map[int]bool
}

type deferredEvent struct {
	EventName   string
	PayloadJSON string
}

// NewResponsesToAnthropicStreamState 创建流式状态（Model 由调用方设置）。
func NewResponsesToAnthropicStreamState() *responsesToAnthropicStreamState {
	return &responsesToAnthropicStreamState{
		Core:                 newAnthropicCoreState(),
		Items:                map[int]*responsesOutputItemState{},
		ToolCallsWithDelta:   map[int]bool{},
		CustomToolInputs:     map[int]*strings.Builder{},
		ReverseToolNames:     map[string]string{},
		EmittedOutputIndices: map[int]bool{},
	}
}

// ConfigureReverseToolNames 对齐 .NET ConfigureAnthropicReverseToolNames。
func (state *responsesToAnthropicStreamState) ConfigureReverseToolNames(originalAnthropicRequestBody []byte) {
	reverse := buildReverseToolNames(originalAnthropicRequestBody)
	if reverse == nil {
		return
	}
	state.ReverseToolNames = reverse
}

// Complete 对齐 .NET CompleteAnthropicStream：收尾事件（关块 + message_delta + message_stop）。
func (state *responsesToAnthropicStreamState) Complete() string {
	return completeAnthropicStream(state.Core)
}

// StreamStart 对齐 .NET BuildAnthropicStreamStart。
func (state *responsesToAnthropicStreamState) StreamStart(modelName string) string {
	return buildAnthropicStreamStart(modelName, state.Core)
}

func intPtr(v int) *int { return &v }

// ConvertResponsesSseEventToAnthropic 单个 Responses SSE 事件 → Anthropic SSE 事件片段。
func ConvertResponsesSseEventToAnthropic(eventName, payloadJSON string, state *responsesToAnthropicStreamState) string {
	var builder strings.Builder
	core := state.Core

	ensureAssistantToolBlock := func(outputIndex int, callID, rawName string) (int, *anthropicToolCallBlockState) {
		name := rawName
		if orig, ok := state.ReverseToolNames[rawName]; ok {
			name = orig
		}
		blockIndex := core.NextContentIndex
		core.NextContentIndex++
		sanitizedID := sanitizeAnthropicToolUseId(callID)
		tc := &anthropicToolCallBlockState{
			ContentIndex: blockIndex, ToolUseID: sanitizedID, Name: name,
			Started: true, Closed: false,
		}
		core.ToolCalls[outputIndex] = tc
		appendSseEvent(&builder, "content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": blockIndex,
			"content_block": map[string]any{
				"type": "tool_use", "id": sanitizedID, "name": name, "input": map[string]any{},
			},
		})
		return blockIndex, tc
	}

	var processSingleEvent func(evName, evPayload string, allowDefer bool)
	processSingleEvent = func(evName, evPayload string, allowDefer bool) {
		if state.Failed || core.ConversionFailed || state.Completed {
			return
		}
		var root map[string]any
		if unmarshalJSON([]byte(evPayload), &root) != nil || root == nil {
			core.ConversionFailed = true
			return
		}
		if evName == "" {
			if t, isStr := root["type"].(string); isStr {
				evName = t
			}
		}

		// usage 提取（顶层或 response 内嵌），换算三桶口径。
		usage := mapOf(root["usage"])
		if usage == nil {
			if resp := mapOf(root["response"]); resp != nil {
				usage = mapOf(resp["usage"])
			}
		}
		if usage != nil {
			readInt := func(obj map[string]any, key string) *int {
				if obj == nil {
					return nil
				}
				if v, ok := intOf(obj[key]); ok && v >= 0 {
					return intPtr(v)
				}
				return nil
			}
			if v := readInt(usage, "input_tokens"); v != nil {
				state.TotalInput = v
			}
			if v := readInt(usage, "output_tokens"); v != nil {
				state.Output = v
			}
			details := mapOf(usage["input_tokens_details"])
			if v := readInt(details, "cached_tokens"); v != nil {
				state.CacheRead = v
			}
			if v := readInt(details, "cached_creation_tokens"); v != nil {
				state.CacheWrite = v
			} else if v := readInt(details, "cache_write_tokens"); v != nil {
				state.CacheWrite = v
			}
			if state.TotalInput != nil {
				core.InputTokens = *state.TotalInput - derefInt(state.CacheRead) - derefInt(state.CacheWrite)
				if core.InputTokens < 0 {
					core.InputTokens = 0
				}
			}
			if state.CacheRead != nil {
				core.CachedTokens = *state.CacheRead
			}
			if state.CacheWrite != nil {
				core.CacheCreationTokens = *state.CacheWrite
			}
			if state.Output != nil {
				core.OutputTokens = *state.Output
			}
		}

		// 活跃工具未收口期间暂存并发事件，保证 Anthropic SSE 块严格顺序。
		if allowDefer && state.shouldDeferForActiveTool(evName, root) {
			state.DeferredEvents = append(state.DeferredEvents, deferredEvent{evName, evPayload})
			return
		}

		if strings.EqualFold(evName, "response.failed") || strings.EqualFold(evName, "error") {
			state.Failed = true
			state.hasActiveTool = false
			state.ActiveToolOutputIndex = 0
			state.DeferredEvents = nil
			return
		}

		if strings.EqualFold(evName, "response.created") || strings.EqualFold(evName, "response.in_progress") {
			if resp := mapOf(root["response"]); resp != nil {
				if m, isStr := resp["model"].(string); isStr {
					state.Model = m
				}
			}
			return
		}

		if strings.EqualFold(evName, "response.output_item.added") {
			item := mapOf(root["item"])
			if item == nil {
				return
			}
			outputIndex := -1
			if v, ok := intOf(root["output_index"]); ok {
				outputIndex = v
			}
			itemType := str(item["type"])

			if strings.EqualFold(itemType, "message") {
				core.HadAnyContent = true
				closeThinkingBlockIfNeeded(&builder, core)
				blockIndex := ensureTextBlockOpen(&builder, core)
				if outputIndex >= 0 {
					state.Items[outputIndex] = &responsesOutputItemState{Kind: "message", BlockIndex: blockIndex}
					state.EmittedOutputIndices[outputIndex] = true
				}
			} else if strings.EqualFold(itemType, "reasoning") {
				core.HadAnyContent = true
				closeTextBlockIfNeeded(&builder, core)
				blockIndex := ensureThinkingBlockOpen(&builder, core)
				if outputIndex >= 0 {
					state.Items[outputIndex] = &responsesOutputItemState{Kind: "reasoning", BlockIndex: blockIndex}
					state.EmittedOutputIndices[outputIndex] = true
				}
			} else if strings.EqualFold(itemType, "function_call") || strings.EqualFold(itemType, "custom_tool_call") {
				core.HadAnyContent = true
				closeThinkingBlockIfNeeded(&builder, core)
				closeTextBlockIfNeeded(&builder, core)
				callID := str(item["call_id"])
				rawName := str(item["name"])
				if outputIndex < 0 {
					outputIndex = len(core.ToolCalls)
				}
				blockIndex, _ := ensureAssistantToolBlock(outputIndex, callID, rawName)
				kind := itemType
				if strings.EqualFold(itemType, "custom_tool_call") {
					kind = "custom_tool_call"
				} else {
					kind = "function_call"
				}
				state.Items[outputIndex] = &responsesOutputItemState{Kind: kind, BlockIndex: blockIndex}
				state.EmittedOutputIndices[outputIndex] = true
				state.hasActiveTool = true
				state.ActiveToolOutputIndex = outputIndex
			}
			return
		}

		if strings.EqualFold(evName, "response.output_text.delta") ||
			strings.EqualFold(evName, "response.refusal.delta") ||
			strings.EqualFold(evName, "response.output_text.done") ||
			strings.EqualFold(evName, "response.refusal.done") {
			isDone := strings.HasSuffix(strings.ToLower(evName), ".done")
			outputIndex := -1
			if v, ok := intOf(root["output_index"]); ok {
				outputIndex = v
			}
			itemHasDelta := state.HasTextDelta
			if outputIndex >= 0 {
				if existing, ok := state.Items[outputIndex]; ok {
					itemHasDelta = existing.HasTextDelta
				}
			}
			if isDone && itemHasDelta {
				return
			}
			var deltaText string
			if isDone {
				if t, isStr := root["text"].(string); isStr {
					deltaText = t
				} else if rf, isStr := root["refusal"].(string); isStr {
					deltaText = rf
				}
			} else {
				deltaText = str(root["delta"])
			}
			if deltaText == "" {
				return
			}
			core.HadAnyContent = true
			closeThinkingBlockIfNeeded(&builder, core)
			textIndex := ensureTextBlockOpen(&builder, core)
			if outputIndex >= 0 {
				msgState, ok := state.Items[outputIndex]
				if !ok {
					msgState = &responsesOutputItemState{Kind: "message", BlockIndex: textIndex}
					state.Items[outputIndex] = msgState
				}
				msgState.HasTextDelta = true
				state.EmittedOutputIndices[outputIndex] = true
			} else {
				state.HasTextDelta = true
			}
			appendSseEvent(&builder, "content_block_delta", map[string]any{
				"type": "content_block_delta", "index": textIndex,
				"delta": map[string]any{"type": "text_delta", "text": deltaText},
			})
			return
		}

		if strings.EqualFold(evName, "response.reasoning_summary_text.delta") ||
			strings.EqualFold(evName, "response.reasoning_text.delta") ||
			strings.EqualFold(evName, "response.reasoning_summary_text.done") ||
			strings.EqualFold(evName, "response.reasoning_text.done") {
			isDone := strings.HasSuffix(strings.ToLower(evName), ".done")
			outputIndex := -1
			if v, ok := intOf(root["output_index"]); ok {
				outputIndex = v
			}
			itemHasDelta := state.HasReasoningDelta
			if outputIndex >= 0 {
				if existing, ok := state.Items[outputIndex]; ok {
					itemHasDelta = existing.HasReasoningDelta
				}
			}
			if isDone && itemHasDelta {
				return
			}
			var deltaText string
			if isDone {
				deltaText = str(root["text"])
			} else {
				deltaText = str(root["delta"])
			}
			if deltaText == "" {
				return
			}
			core.HadAnyContent = true
			closeTextBlockIfNeeded(&builder, core)
			thinkingIndex := ensureThinkingBlockOpen(&builder, core)
			if outputIndex >= 0 {
				reasonState, ok := state.Items[outputIndex]
				if !ok {
					reasonState = &responsesOutputItemState{Kind: "reasoning", BlockIndex: thinkingIndex}
					state.Items[outputIndex] = reasonState
				}
				reasonState.HasReasoningDelta = true
				state.EmittedOutputIndices[outputIndex] = true
			} else {
				state.HasReasoningDelta = true
			}
			appendSseEvent(&builder, "content_block_delta", map[string]any{
				"type": "content_block_delta", "index": thinkingIndex,
				"delta": map[string]any{"type": "thinking_delta", "thinking": deltaText},
			})
			return
		}

		if strings.EqualFold(evName, "response.function_call_arguments.delta") {
			outputIndex := state.resolveToolOutputIndex(root)
			deltaText := str(root["delta"])
			if outputIndex < 0 || deltaText == "" {
				return
			}
			if tc, ok := core.ToolCalls[outputIndex]; ok && tc.Started && !tc.Closed {
				state.ToolCallsWithDelta[outputIndex] = true
				appendSseEvent(&builder, "content_block_delta", map[string]any{
					"type": "content_block_delta", "index": tc.ContentIndex,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": deltaText},
				})
			}
			return
		}

		if strings.EqualFold(evName, "response.function_call_arguments.done") {
			outputIndex := state.resolveToolOutputIndex(root)
			argsText := str(root["arguments"])
			if outputIndex >= 0 && !state.ToolCallsWithDelta[outputIndex] {
				if tc, ok := core.ToolCalls[outputIndex]; ok && tc.Started && !tc.Closed && argsText != "" {
					state.ToolCallsWithDelta[outputIndex] = true
					appendSseEvent(&builder, "content_block_delta", map[string]any{
						"type": "content_block_delta", "index": tc.ContentIndex,
						"delta": map[string]any{"type": "input_json_delta", "partial_json": argsText},
					})
				}
			}
			return
		}

		if strings.EqualFold(evName, "response.custom_tool_call_input.delta") {
			outputIndex := state.resolveToolOutputIndex(root)
			deltaText := str(root["delta"])
			if outputIndex >= 0 && deltaText != "" {
				buf, ok := state.CustomToolInputs[outputIndex]
				if !ok {
					buf = &strings.Builder{}
					state.CustomToolInputs[outputIndex] = buf
				}
				buf.WriteString(deltaText)
			}
			return
		}

		if strings.EqualFold(evName, "response.custom_tool_call_input.done") {
			outputIndex := state.resolveToolOutputIndex(root)
			if outputIndex >= 0 && !state.ToolCallsWithDelta[outputIndex] {
				if tc, ok := core.ToolCalls[outputIndex]; ok && tc.Started && !tc.Closed {
					inputText := ""
					if s, isStr := root["input"].(string); isStr {
						inputText = s
					} else if buf, ok := state.CustomToolInputs[outputIndex]; ok {
						inputText = buf.String()
					}
					partialJSON, _ := json.Marshal(map[string]any{"input": inputText})
					state.ToolCallsWithDelta[outputIndex] = true
					appendSseEvent(&builder, "content_block_delta", map[string]any{
						"type": "content_block_delta", "index": tc.ContentIndex,
						"delta": map[string]any{"type": "input_json_delta", "partial_json": string(partialJSON)},
					})
				}
			}
			return
		}

		if strings.EqualFold(evName, "response.output_item.done") {
			state.processOutputItemDone(&builder, root, ensureAssistantToolBlock)
			return
		}

		if strings.EqualFold(evName, "response.completed") || strings.EqualFold(evName, "response.incomplete") {
			state.processCompleted(&builder, evName, root, processSingleEvent)
		}
	}

	processSingleEvent(eventName, payloadJSON, true)
	for !state.hasActiveTool && len(state.DeferredEvents) > 0 &&
		!state.Failed && !core.ConversionFailed && !state.Completed {
		ev := state.DeferredEvents[0]
		state.DeferredEvents = state.DeferredEvents[1:]
		processSingleEvent(ev.EventName, ev.PayloadJSON, true)
	}
	if state.Failed {
		return ""
	}
	return builder.String()
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// resolveToolOutputIndex 工具类事件的 output_index 解析（缺省回退活跃工具）。
func (state *responsesToAnthropicStreamState) resolveToolOutputIndex(root map[string]any) int {
	if v, ok := intOf(root["output_index"]); ok {
		return v
	}
	if state.hasActiveTool {
		return state.ActiveToolOutputIndex
	}
	return -1
}

// shouldDeferForActiveTool 对齐 .NET ShouldDeferForActiveTool。
func (state *responsesToAnthropicStreamState) shouldDeferForActiveTool(evName string, root map[string]any) bool {
	if !state.hasActiveTool {
		return false
	}
	if strings.EqualFold(evName, "response.failed") || strings.EqualFold(evName, "error") ||
		strings.EqualFold(evName, "response.completed") || strings.EqualFold(evName, "response.incomplete") {
		return false
	}
	activeIdx := state.ActiveToolOutputIndex
	if evName == "response.function_call_arguments.delta" || evName == "response.function_call_arguments.done" ||
		evName == "response.custom_tool_call_input.delta" || evName == "response.custom_tool_call_input.done" ||
		evName == "response.output_item.done" {
		evIdx := -1
		if v, ok := intOf(root["output_index"]); ok {
			evIdx = v
		}
		if evIdx == activeIdx || (evIdx < 0 && evName != "response.output_item.done") {
			return false
		}
		if evName == "response.output_item.done" {
			if item := mapOf(root["item"]); item != nil {
				dt := str(item["type"])
				if (dt == "function_call" || dt == "custom_tool_call") && evIdx < 0 {
					if _, exists := state.Items[activeIdx]; exists {
						return false
					}
				}
			}
		}
	}
	return true
}

// intOf int 提取（仅接受数值）。
func intOf(v any) (int, bool) {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return int(i), true
		}
		if f, err := t.Float64(); err == nil {
			return int(f), true
		}
	case float64:
		return int(t), true
	case int:
		return t, true
	case int64:
		return int(t), true
	}
	return 0, false
}

// extractItemTextParts 对齐 .NET ExtractItemTextParts。
func extractItemTextParts(item map[string]any) string {
	msgContent, isArr := item["content"].([]any)
	if !isArr {
		return ""
	}
	var sb strings.Builder
	for _, p := range msgContent {
		po, isObj := p.(map[string]any)
		if !isObj {
			continue
		}
		pt := str(po["type"])
		if strings.EqualFold(pt, "refusal") {
			if rf, isStr := po["refusal"].(string); isStr {
				sb.WriteString(rf)
			} else if tx, isStr := po["text"].(string); isStr {
				sb.WriteString(tx)
			}
			continue
		}
		if tx, isStr := po["text"].(string); isStr {
			sb.WriteString(tx)
		}
	}
	return sb.String()
}

// extractReasoningTextParts 对齐 .NET ExtractReasoningTextParts。
func extractReasoningTextParts(item map[string]any) string {
	var sb strings.Builder
	if sum, isArr := item["summary"].([]any); isArr {
		for _, p := range sum {
			if po, isObj := p.(map[string]any); isObj {
				if t, isStr := po["text"].(string); isStr {
					sb.WriteString(t)
				}
			}
		}
	}
	if sb.Len() == 0 {
		if cont, isArr := item["content"].([]any); isArr {
			for _, p := range cont {
				if po, isObj := p.(map[string]any); isObj {
					if t, isStr := po["text"].(string); isStr {
						sb.WriteString(t)
					}
				}
			}
		}
	}
	return sb.String()
}

// processOutputItemDone 对齐 .NET output_item.done 处理分支。
func (state *responsesToAnthropicStreamState) processOutputItemDone(
	builder *strings.Builder,
	root map[string]any,
	ensureAssistantToolBlock func(outputIndex int, callID, rawName string) (int, *anthropicToolCallBlockState),
) {
	core := state.Core
	outputIndex := -1
	if v, ok := intOf(root["output_index"]); ok {
		outputIndex = v
	}
	doneItem := mapOf(root["item"])
	hasItem := doneItem != nil
	doneItemType := ""
	if hasItem {
		doneItemType = str(doneItem["type"])
	}
	if outputIndex < 0 && hasItem {
		if doneItemType == "function_call" || doneItemType == "custom_tool_call" {
			if state.hasActiveTool {
				outputIndex = state.ActiveToolOutputIndex
			} else {
				outputIndex = len(core.ToolCalls)
			}
		} else if doneItemType != "" {
			// 找最后一个同类型且未关闭的项。
			lastKey := -1
			for k, v := range state.Items {
				if strings.EqualFold(v.Kind, doneItemType) && !v.BlockClosed && k > lastKey {
					lastKey = k
				}
			}
			if lastKey >= 0 {
				outputIndex = lastKey
			}
		}
	}

	// 若上游跳过 output_item.added 直接发 done（或未带 output_index 的独立项），在此补建状态。
	itemState, itemExists := state.Items[outputIndex]
	if hasItem && (outputIndex < 0 || !itemExists) {
		if doneItemType == "function_call" || doneItemType == "custom_tool_call" {
			if outputIndex < 0 {
				outputIndex = len(core.ToolCalls)
			}
			core.HadAnyContent = true
			closeThinkingBlockIfNeeded(builder, core)
			closeTextBlockIfNeeded(builder, core)
			callID := str(doneItem["call_id"])
			rawName := str(doneItem["name"])
			blockIndex, _ := ensureAssistantToolBlock(outputIndex, callID, rawName)
			kind := doneItemType
			itemState = &responsesOutputItemState{Kind: kind, BlockIndex: blockIndex}
			state.Items[outputIndex] = itemState
			state.EmittedOutputIndices[outputIndex] = true
			itemExists = true
		} else if doneItemType == "message" {
			fallbackText := extractItemTextParts(doneItem)
			if fallbackText != "" {
				core.HadAnyContent = true
				closeThinkingBlockIfNeeded(builder, core)
				textIndex := ensureTextBlockOpen(builder, core)
				appendSseEvent(builder, "content_block_delta", map[string]any{
					"type": "content_block_delta", "index": textIndex,
					"delta": map[string]any{"type": "text_delta", "text": fallbackText},
				})
				closeTextBlockIfNeeded(builder, core)
			}
			if outputIndex >= 0 {
				state.Items[outputIndex] = &responsesOutputItemState{Kind: "message", BlockClosed: true, HasTextDelta: true}
				state.EmittedOutputIndices[outputIndex] = true
			} else {
				state.HasTextDelta = true
			}
			return
		} else if doneItemType == "reasoning" {
			fallbackReasoning := extractReasoningTextParts(doneItem)
			if fallbackReasoning != "" {
				core.HadAnyContent = true
				closeTextBlockIfNeeded(builder, core)
				thinkingIndex := ensureThinkingBlockOpen(builder, core)
				appendSseEvent(builder, "content_block_delta", map[string]any{
					"type": "content_block_delta", "index": thinkingIndex,
					"delta": map[string]any{"type": "thinking_delta", "thinking": fallbackReasoning},
				})
				closeThinkingBlockIfNeeded(builder, core)
			}
			if outputIndex >= 0 {
				state.Items[outputIndex] = &responsesOutputItemState{Kind: "reasoning", BlockClosed: true, HasReasoningDelta: true}
				state.EmittedOutputIndices[outputIndex] = true
			} else {
				state.HasReasoningDelta = true
			}
			return
		} else {
			return
		}
	}
	if outputIndex < 0 || !itemExists || itemState.BlockClosed {
		return
	}

	switch itemState.Kind {
	case "message":
		if !itemState.HasTextDelta && !state.HasTextDelta && hasItem {
			fallbackText := extractItemTextParts(doneItem)
			if fallbackText != "" {
				core.HadAnyContent = true
				closeThinkingBlockIfNeeded(builder, core)
				textIndex := ensureTextBlockOpen(builder, core)
				itemState.BlockIndex = textIndex
				itemState.HasTextDelta = true
				appendSseEvent(builder, "content_block_delta", map[string]any{
					"type": "content_block_delta", "index": textIndex,
					"delta": map[string]any{"type": "text_delta", "text": fallbackText},
				})
			}
		}
		if core.TextIndex == itemState.BlockIndex && !core.TextClosed {
			closeTextBlockIfNeeded(builder, core)
			itemState.BlockClosed = true
		}
	case "reasoning":
		if !itemState.HasReasoningDelta && !state.HasReasoningDelta && hasItem {
			fallbackReasoning := extractReasoningTextParts(doneItem)
			if fallbackReasoning != "" {
				core.HadAnyContent = true
				closeTextBlockIfNeeded(builder, core)
				thinkingIndex := ensureThinkingBlockOpen(builder, core)
				itemState.BlockIndex = thinkingIndex
				itemState.HasReasoningDelta = true
				appendSseEvent(builder, "content_block_delta", map[string]any{
					"type": "content_block_delta", "index": thinkingIndex,
					"delta": map[string]any{"type": "thinking_delta", "thinking": fallbackReasoning},
				})
			}
		}
		if core.ThinkingIndex == itemState.BlockIndex && !core.ThinkingClosed {
			closeThinkingBlockIfNeeded(builder, core)
			itemState.BlockClosed = true
		}
	case "function_call", "custom_tool_call":
		if tc, ok := core.ToolCalls[outputIndex]; ok && tc.Started && !tc.Closed {
			if !state.ToolCallsWithDelta[outputIndex] {
				var fallbackJSON string
				if itemState.Kind == "custom_tool_call" {
					customInput := ""
					if s, isStr := doneItem["input"].(string); isStr {
						customInput = s
					} else if buf, ok := state.CustomToolInputs[outputIndex]; ok {
						customInput = buf.String()
					}
					b, _ := json.Marshal(map[string]any{"input": customInput})
					fallbackJSON = string(b)
				} else if argsStr, isStr := doneItem["arguments"].(string); isStr && argsStr != "" {
					fallbackJSON = argsStr
				}
				if fallbackJSON != "" {
					state.ToolCallsWithDelta[outputIndex] = true
					appendSseEvent(builder, "content_block_delta", map[string]any{
						"type": "content_block_delta", "index": tc.ContentIndex,
						"delta": map[string]any{"type": "input_json_delta", "partial_json": fallbackJSON},
					})
				}
			}
			appendSseEvent(builder, "content_block_stop", map[string]any{
				"type": "content_block_stop", "index": tc.ContentIndex,
			})
			tc.Closed = true
			itemState.BlockClosed = true
			if state.hasActiveTool && state.ActiveToolOutputIndex == outputIndex {
				state.hasActiveTool = false
				state.ActiveToolOutputIndex = 0
			}
		}
	}
}

// processCompleted 对齐 .NET response.completed/incomplete 处理分支。
func (state *responsesToAnthropicStreamState) processCompleted(
	builder *strings.Builder,
	evName string,
	root map[string]any,
	processSingleEvent func(evName, evPayload string, allowDefer bool),
) {
	core := state.Core

	forceCloseActiveTool := func() {
		if state.hasActiveTool {
			if openTool, ok := core.ToolCalls[state.ActiveToolOutputIndex]; ok && openTool.Started && !openTool.Closed {
				appendSseEvent(builder, "content_block_stop", map[string]any{
					"type": "content_block_stop", "index": openTool.ContentIndex,
				})
				openTool.Closed = true
				if entry, ok := state.Items[state.ActiveToolOutputIndex]; ok {
					entry.BlockClosed = true
				}
			}
			state.hasActiveTool = false
			state.ActiveToolOutputIndex = 0
		}
	}
	extractQueuedOutputIndex := func(queuedName, queuedPayload string) int {
		var qRoot map[string]any
		if unmarshalJSON([]byte(queuedPayload), &qRoot) == nil && qRoot != nil {
			if v, ok := intOf(qRoot["output_index"]); ok {
				return v
			}
		}
		return -1
	}

	forceCloseActiveTool()

	for len(state.DeferredEvents) > 0 && !state.Failed && !core.ConversionFailed {
		def := state.DeferredEvents[0]
		state.DeferredEvents = state.DeferredEvents[1:]
		processSingleEvent(def.EventName, def.PayloadJSON, false)
		if state.hasActiveTool && !state.Failed && !core.ConversionFailed {
			targetIdx := state.ActiveToolOutputIndex
			var remaining []deferredEvent
			for len(state.DeferredEvents) > 0 {
				nextEv := state.DeferredEvents[0]
				state.DeferredEvents = state.DeferredEvents[1:]
				if state.hasActiveTool && extractQueuedOutputIndex(nextEv.EventName, nextEv.PayloadJSON) == targetIdx {
					processSingleEvent(nextEv.EventName, nextEv.PayloadJSON, false)
				} else {
					remaining = append(remaining, nextEv)
				}
			}
			state.DeferredEvents = remaining
			forceCloseActiveTool()
		}
	}

	state.Completed = true
	core.ReceivedDoneEvent = true

	if resp := mapOf(root["response"]); resp != nil {
		if m, isStr := resp["model"].(string); isStr {
			state.Model = m
		}
		incompleteReason := ""
		if inc := mapOf(resp["incomplete_details"]); inc != nil {
			incompleteReason = str(inc["reason"])
		}
		if strings.EqualFold(evName, "response.incomplete") {
			if strings.EqualFold(incompleteReason, "max_output_tokens") {
				core.StopReason = "max_tokens"
			} else {
				state.Failed = true // unknown/content-filter incomplete 不是正常 end_turn
			}
		}

		// 兼容仅在 response.completed.output 返回完整项而不发 added/.done 的上游（按 output_index 补漏）。
		if !state.Failed {
			if completedOutput, isArr := resp["output"].([]any); isArr {
				fallbackOrder := 0
				for _, itemNode := range completedOutput {
					item, isObj := itemNode.(map[string]any)
					if !isObj {
						fallbackOrder++
						continue
					}
					itemType := str(item["type"])
					if itemType == "" {
						fallbackOrder++
						continue
					}
					if state.EmittedOutputIndices[fallbackOrder] {
						fallbackOrder++
						continue
					}

					if strings.EqualFold(itemType, "reasoning") && !state.HasReasoningDelta {
						reasoning := extractReasoningTextParts(item)
						if reasoning != "" {
							core.HadAnyContent = true
							closeTextBlockIfNeeded(builder, core)
							tIdx := ensureThinkingBlockOpen(builder, core)
							appendSseEvent(builder, "content_block_delta", map[string]any{
								"type": "content_block_delta", "index": tIdx,
								"delta": map[string]any{"type": "thinking_delta", "thinking": reasoning},
							})
							closeThinkingBlockIfNeeded(builder, core)
						}
					} else if strings.EqualFold(itemType, "message") && !state.HasTextDelta {
						if _, isContentArr := item["content"].([]any); isContentArr {
							msgText := extractItemTextParts(item)
							if msgText != "" {
								core.HadAnyContent = true
								closeThinkingBlockIfNeeded(builder, core)
								textIdx := ensureTextBlockOpen(builder, core)
								appendSseEvent(builder, "content_block_delta", map[string]any{
									"type": "content_block_delta", "index": textIdx,
									"delta": map[string]any{"type": "text_delta", "text": msgText},
								})
								closeTextBlockIfNeeded(builder, core)
							}
						}
					} else if strings.EqualFold(itemType, "function_call") || strings.EqualFold(itemType, "custom_tool_call") {
						if _, hasTool := core.ToolCalls[fallbackOrder]; !hasTool {
							core.HadAnyContent = true
							closeThinkingBlockIfNeeded(builder, core)
							closeTextBlockIfNeeded(builder, core)
							callID := str(item["call_id"])
							rawName := str(item["name"])
							name := rawName
							if orig, ok := state.ReverseToolNames[rawName]; ok {
								name = orig
							}
							blockIndex := core.NextContentIndex
							core.NextContentIndex++
							sanitizedID := sanitizeAnthropicToolUseId(callID)
							core.ToolCalls[fallbackOrder] = &anthropicToolCallBlockState{
								ContentIndex: blockIndex, ToolUseID: sanitizedID, Name: name,
								Started: true, Closed: true,
							}
							appendSseEvent(builder, "content_block_start", map[string]any{
								"type": "content_block_start", "index": blockIndex,
								"content_block": map[string]any{
									"type": "tool_use", "id": sanitizedID, "name": name, "input": map[string]any{},
								},
							})
							var argJSON string
							if strings.EqualFold(itemType, "custom_tool_call") {
								customInput := str(item["input"])
								b, _ := json.Marshal(map[string]any{"input": customInput})
								argJSON = string(b)
							} else if ca, isStr := item["arguments"].(string); isStr {
								argJSON = ca
							}
							if argJSON != "" {
								appendSseEvent(builder, "content_block_delta", map[string]any{
									"type": "content_block_delta", "index": blockIndex,
									"delta": map[string]any{"type": "input_json_delta", "partial_json": argJSON},
								})
							}
							appendSseEvent(builder, "content_block_stop", map[string]any{
								"type": "content_block_stop", "index": blockIndex,
							})
						}
					}
					fallbackOrder++
				}
			}
		}
	}

	if strings.EqualFold(evName, "response.incomplete") && core.StopReason != "max_tokens" {
		state.Failed = true
	}
	hasStartedTool := false
	for _, t := range core.ToolCalls {
		if t.Started {
			hasStartedTool = true
			break
		}
	}
	if hasStartedTool && !strings.EqualFold(evName, "response.incomplete") {
		core.StopReason = "tool_use"
	}
}

// BuildAnthropicStreamFromResponses 完整 Responses SSE 聚合重建为 Anthropic SSE
// （对齐 .NET BuildAnthropicStreamFromResponses：取 response.completed 全量对象，
// 缺失时按 output_item.done 重建 output）。
func BuildAnthropicStreamFromResponses(sseBody, modelName string, in, cached, out int64, reverseToolNames map[string]string) string {
	var currentEvent string
	var dataLines []string
	var completedResponse map[string]any
	completedItems := map[int]map[string]any{}

	flushEvent := func() {
		if len(dataLines) == 0 {
			return
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		trimmed := strings.TrimSpace(payload)
		if trimmed == "" || strings.EqualFold(trimmed, "[DONE]") {
			currentEvent = ""
			return
		}
		var node map[string]any
		if unmarshalJSON([]byte(payload), &node) != nil || node == nil {
			currentEvent = ""
			return
		}
		eventType := currentEvent
		if eventType == "" {
			eventType = str(node["type"])
		}
		if eventType == "response.output_item.done" {
			if item := mapOf(node["item"]); item != nil {
				if idx, ok := intOf(node["output_index"]); ok && idx >= 0 {
					completedItems[idx] = deepCopyAny(item).(map[string]any)
				}
			}
		} else if eventType == "response.completed" || eventType == "response.incomplete" {
			if resp := mapOf(node["response"]); resp != nil {
				completedResponse = deepCopyAny(resp).(map[string]any)
			}
		}
		currentEvent = ""
	}

	for _, line := range strings.Split(sseBody, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) >= 6 && strings.EqualFold(line[:6], "event:") {
			currentEvent = strings.TrimSpace(line[6:])
			continue
		}
		if line == "" {
			flushEvent()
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
	flushEvent()

	if completedResponse == nil {
		return ""
	}
	// response.completed.output 缺失时按 output_item.done 重建。
	if arr, isArr := completedResponse["output"].([]any); !isArr || len(arr) == 0 {
		if len(completedItems) > 0 {
			keys := make([]int, 0, len(completedItems))
			for k := range completedItems {
				keys = append(keys, k)
			}
			sortInts(keys)
			rebuilt := make([]any, 0, len(keys))
			for _, k := range keys {
				rebuilt = append(rebuilt, deepCopyAny(completedItems[k]))
			}
			completedResponse["output"] = rebuilt
		}
	}
	body, err := json.Marshal(completedResponse)
	if err != nil {
		return ""
	}
	anthropicBody, err := ConvertResponsesResponseToAnthropic(body, modelName, in, cached, out, reverseToolNames)
	if err != nil || len(anthropicBody) == 0 {
		return ""
	}
	return rebuildAnthropicSseFromResponse(anthropicBody)
}

func sortInts(keys []int) {
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j-1] > keys[j]; j-- {
			keys[j-1], keys[j] = keys[j], keys[j-1]
		}
	}
}

// rebuildAnthropicSseFromResponse 对齐 .NET RebuildAnthropicSseFromResponse：
// Anthropic 非流式响应 JSON → 完整 Anthropic SSE 事件流。
func rebuildAnthropicSseFromResponse(anthropicBody []byte) string {
	var root map[string]any
	if unmarshalJSON(anthropicBody, &root) != nil || root == nil {
		return ""
	}
	usage := mapOf(root["usage"])
	var builder strings.Builder
	usageClone := func(key string) any {
		if usage != nil {
			if v, has := usage[key]; has && v != nil {
				return v
			}
		}
		return 0
	}
	messageID := any("msg_" + randHex(32))
	if id, has := root["id"]; has && id != nil {
		messageID = id
	}
	model := any("")
	if m, has := root["model"]; has && m != nil {
		model = m
	}
	appendSseEvent(&builder, "message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": messageID, "type": "message", "role": "assistant", "model": model,
			"usage": map[string]any{
				"input_tokens":                usageClone("input_tokens"),
				"cache_creation_input_tokens": usageClone("cache_creation_input_tokens"),
				"cache_read_input_tokens":     usageClone("cache_read_input_tokens"),
				"output_tokens":               0,
			},
			"content": []any{},
		},
	})

	if blocks, isArr := root["content"].([]any); isArr {
		index := 0
		for _, blockNode := range blocks {
			block, isObj := blockNode.(map[string]any)
			if !isObj {
				continue
			}
			blockType := str(block["type"])
			var contentBlock map[string]any
			switch blockType {
			case "thinking":
				contentBlock = map[string]any{"type": "thinking", "thinking": ""}
			case "tool_use":
				contentBlock = map[string]any{
					"type": "tool_use", "id": block["id"], "name": block["name"],
					"input": map[string]any{},
				}
			default:
				contentBlock = map[string]any{"type": "text", "text": ""}
			}
			appendSseEvent(&builder, "content_block_start", map[string]any{
				"type": "content_block_start", "index": index, "content_block": contentBlock,
			})
			if blockType == "thinking" {
				appendSseEvent(&builder, "content_block_delta", map[string]any{
					"type": "content_block_delta", "index": index,
					"delta": map[string]any{
						"type":     "thinking_delta",
						"thinking": str(block["thinking"]),
					},
				})
			} else if blockType == "tool_use" {
				partialJSON := "{}"
				if block["input"] != nil {
					b, err := json.Marshal(block["input"])
					if err == nil {
						partialJSON = string(b)
					}
				}
				if partialJSON != "" {
					appendSseEvent(&builder, "content_block_delta", map[string]any{
						"type": "content_block_delta", "index": index,
						"delta": map[string]any{"type": "input_json_delta", "partial_json": partialJSON},
					})
				}
			} else {
				appendSseEvent(&builder, "content_block_delta", map[string]any{
					"type": "content_block_delta", "index": index,
					"delta": map[string]any{
						"type": "text_delta", "text": str(block["text"]),
					},
				})
			}
			appendSseEvent(&builder, "content_block_stop", map[string]any{
				"type": "content_block_stop", "index": index,
			})
			index++
		}
	}

	appendSseEvent(&builder, "message_delta", map[string]any{
		"type": "message_delta",
		"usage": map[string]any{
			"input_tokens":                usageClone("input_tokens"),
			"cache_creation_input_tokens": usageClone("cache_creation_input_tokens"),
			"cache_read_input_tokens":     usageClone("cache_read_input_tokens"),
			"output_tokens":               usageClone("output_tokens"),
		},
		"delta": map[string]any{"stop_reason": orDefaultAny(root["stop_reason"], "end_turn")},
	})
	appendSseEvent(&builder, "message_stop", map[string]any{"type": "message_stop"})
	return builder.String()
}

// orDefaultAny .NET `?? fallback` 语义（缺失/null 取 fallback）。
func orDefaultAny(v any, fallback string) any {
	if v == nil {
		return fallback
	}
	return v
}
