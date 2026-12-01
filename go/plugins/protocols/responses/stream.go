package responses

// G4.3 流式状态机：ChatToResponsesStreamState（Chat chunks → Responses SSE events）。
// 完整对齐 .NET ProxyProtocolBridge.Responses.cs ConvertChatStreamChunkToResponses / FlushChatResponsesCompletion。

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/plugins/protocols/a2r"
)

type chatRespToolState struct {
	ID        string
	Name      string
	Arguments strings.Builder
}

// ChatToResponsesStreamState Chat→Responses 流式状态。
type ChatToResponsesStreamState struct {
	ResponseID                string
	MessageID                 string
	CreatedAt                 int64
	Started                   bool
	ItemAdded                 bool
	PartAdded                 bool
	TextDone                  bool
	Completed                 bool
	ConversionFailed          bool
	DeferChatCompletion       bool
	PendingChatCompletion     string
	TextBuf                   string
	Model                     string
	StopReason                string
	ToolDefinitions           map[string]a2r.ResponsesToolDef
	OutputTools               map[int]*chatRespToolState
	ChatToolCallOutputIndices map[int]int
	ChatToolCallOutputIDs     map[int]string
	ChatToolCallIDs           map[int]string
	CompletedItems            map[int]map[string]any
	ToolCallIndex             int
	MessageOutputIndex        int
	ReservedOutputIndexes     int
	ReasoningItemID           string
	ReasoningItemOutputIndex  int
	ReasoningItemAdded        bool
	ReasoningItemClosed       bool
	ReasoningText             strings.Builder
	UsageInput                int64
	UsageCached               int64
	UsageOutput               int64
}

// NewChatToResponsesState 构造基础流式状态（保持与既有调用兼容）。
func NewChatToResponsesState() *ChatToResponsesStreamState {
	return &ChatToResponsesStreamState{
		ResponseID:                "resp_" + randHex(24),
		MessageID:                 "msg_" + randHex(24),
		CreatedAt:                 time.Now().Unix(),
		ToolDefinitions:           map[string]a2r.ResponsesToolDef{},
		OutputTools:               map[int]*chatRespToolState{},
		ChatToolCallOutputIndices: map[int]int{},
		ChatToolCallOutputIDs:     map[int]string{},
		ChatToolCallIDs:           map[int]string{},
		CompletedItems:            map[int]map[string]any{},
		ReasoningItemOutputIndex:  -1,
	}
}

// NewChatToResponsesStateWithRequest 带原始请求上下文构造流式状态（预置 custom/tool_search 映射）。
func NewChatToResponsesStateWithRequest(model string, requestBody []byte) *ChatToResponsesStreamState {
	st := NewChatToResponsesState()
	st.Model = model
	if len(requestBody) > 0 {
		st.ToolDefinitions = a2r.ConfigureResponsesToolDefs(requestBody)
	}
	return st
}

// Usage 返回观测到的用量三元组（prompt/input 含缓存或净值以服务端为准）。
func (s *ChatToResponsesStreamState) Usage() (int64, int64, int64) {
	return s.UsageInput, s.UsageCached, s.UsageOutput
}

func sseEvent(event, data string) string {
	return "event: " + event + "\ndata: " + data + "\n\n"
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func fnum(v any) float64 { f, _ := v.(float64); return f }

func (s *ChatToResponsesStreamState) ensureInitMaps() {
	if s.ToolDefinitions == nil {
		s.ToolDefinitions = map[string]a2r.ResponsesToolDef{}
	}
	if s.OutputTools == nil {
		s.OutputTools = map[int]*chatRespToolState{}
	}
	if s.ChatToolCallOutputIndices == nil {
		s.ChatToolCallOutputIndices = map[int]int{}
	}
	if s.ChatToolCallOutputIDs == nil {
		s.ChatToolCallOutputIDs = map[int]string{}
	}
	if s.ChatToolCallIDs == nil {
		s.ChatToolCallIDs = map[int]string{}
	}
	if s.CompletedItems == nil {
		s.CompletedItems = map[int]map[string]any{}
	}
}

func (s *ChatToResponsesStreamState) nextOutputIndex() int {
	used := -1
	for _, v := range s.ChatToolCallOutputIndices {
		if v > used {
			used = v
		}
	}
	for k := range s.CompletedItems {
		if k > used {
			used = k
		}
	}
	if s.ItemAdded && s.MessageOutputIndex > used {
		used = s.MessageOutputIndex
	}
	if s.ReasoningItemAdded && s.ReasoningItemOutputIndex > used {
		used = s.ReasoningItemOutputIndex
	}
	if s.ReservedOutputIndexes > used+1 {
		return s.ReservedOutputIndexes
	}
	return used + 1
}

func (s *ChatToResponsesStreamState) responseSnapshot(status string) map[string]any {
	return map[string]any{
		"id": s.ResponseID, "object": "response",
		"created_at": s.CreatedAt, "status": status,
		"model": s.Model, "output": []any{}, "usage": nil,
	}
}

func (s *ChatToResponsesStreamState) orderedCompletedOutput() []any {
	keys := make([]int, 0, len(s.CompletedItems))
	for k := range s.CompletedItems {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, s.CompletedItems[k])
	}
	return out
}

func (s *ChatToResponsesStreamState) ensureMessageStarted(out *strings.Builder) {
	if s.ItemAdded {
		return
	}
	s.MessageOutputIndex = s.nextOutputIndex()
	s.ItemAdded = true
	if s.MessageID == "" {
		s.MessageID = "msg_" + randHex(24)
	}
	out.WriteString(sseEvent("response.output_item.added", mustJSON(map[string]any{
		"type": "response.output_item.added", "output_index": s.MessageOutputIndex,
		"item": map[string]any{
			"type": "message", "id": s.MessageID, "status": "in_progress",
			"role": "assistant", "content": []any{},
		},
	})))
	out.WriteString(sseEvent("response.content_part.added", mustJSON(map[string]any{
		"type": "response.content_part.added", "output_index": s.MessageOutputIndex, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": ""},
	})))
	s.PartAdded = true
}

func (s *ChatToResponsesStreamState) ensureReasoningStarted(out *strings.Builder) {
	if s.ReasoningItemAdded {
		return
	}
	s.ReasoningItemOutputIndex = s.nextOutputIndex()
	s.ReasoningItemAdded = true
	s.ReasoningItemID = "rs_" + randHex(24)
	if s.ReasoningItemOutputIndex+1 > s.ReservedOutputIndexes {
		s.ReservedOutputIndexes = s.ReasoningItemOutputIndex + 1
	}
	out.WriteString(sseEvent("response.output_item.added", mustJSON(map[string]any{
		"type": "response.output_item.added", "output_index": s.ReasoningItemOutputIndex,
		"item": map[string]any{
			"type": "reasoning", "id": s.ReasoningItemID, "status": "in_progress",
			"summary": []any{},
		},
	})))
	out.WriteString(sseEvent("response.reasoning_summary_part.added", mustJSON(map[string]any{
		"type": "response.reasoning_summary_part.added", "item_id": s.ReasoningItemID,
		"output_index": s.ReasoningItemOutputIndex, "summary_index": 0,
		"part": map[string]any{"type": "summary_text", "text": ""},
	})))
}

func (s *ChatToResponsesStreamState) closeReasoningIfNeeded(out *strings.Builder) {
	if !s.ReasoningItemAdded || s.ReasoningItemClosed {
		return
	}
	s.ReasoningItemClosed = true
	rt := s.ReasoningText.String()
	item := map[string]any{
		"type": "reasoning", "id": s.ReasoningItemID, "status": "completed", "summary": []any{},
	}
	if rt != "" {
		item["summary"] = []any{map[string]any{"type": "summary_text", "text": rt}}
	}
	out.WriteString(sseEvent("response.reasoning_summary_text.done", mustJSON(map[string]any{
		"type": "response.reasoning_summary_text.done", "item_id": s.ReasoningItemID,
		"output_index": s.ReasoningItemOutputIndex, "summary_index": 0, "text": rt,
	})))
	out.WriteString(sseEvent("response.reasoning_summary_part.done", mustJSON(map[string]any{
		"type": "response.reasoning_summary_part.done", "item_id": s.ReasoningItemID,
		"output_index": s.ReasoningItemOutputIndex, "summary_index": 0,
		"part": map[string]any{"type": "summary_text", "text": rt},
	})))
	s.CompletedItems[s.ReasoningItemOutputIndex] = item
	out.WriteString(sseEvent("response.output_item.done", mustJSON(map[string]any{
		"type": "response.output_item.done", "output_index": s.ReasoningItemOutputIndex, "item": item,
	})))
}

func hasChatDeltaMeaningfulContent(choices []any) bool {
	for _, c := range choices {
		ch := mapOf(c)
		if ch == nil {
			continue
		}
		if fr, ok := ch["finish_reason"].(string); ok && strings.TrimSpace(fr) != "" {
			return true
		}
		d := mapOf(ch["delta"])
		if d == nil {
			continue
		}
		if ct, ok := d["content"].(string); ok && ct != "" {
			return true
		}
		if extractDeltaReasoningText(d) != "" {
			return true
		}
		if len(arrOf(d["tool_calls"])) > 0 {
			return true
		}
	}
	return false
}

func extractDeltaReasoningText(delta map[string]any) string {
	for _, k := range []string{"reasoning_content", "reasoning", "thinking"} {
		if s, ok := delta[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// ConvertChunk Chat chunk → 0..n Responses SSE 事件。
func (s *ChatToResponsesStreamState) ConvertChunk(chunkJSON string) string {
	s.ensureInitMaps()
	trimmed := strings.TrimSpace(chunkJSON)
	if trimmed == "[DONE]" {
		return s.FlushChatResponsesCompletion()
	}

	var root map[string]any
	if json.Unmarshal([]byte(trimmed), &root) != nil || root == nil {
		s.ConversionFailed = true
		return ""
	}

	if usage := mapOf(root["usage"]); usage != nil {
		in := int64(fnum(usage["prompt_tokens"]))
		if in == 0 {
			in = int64(fnum(usage["input_tokens"]))
		}
		outT := int64(fnum(usage["completion_tokens"]))
		if outT == 0 {
			outT = int64(fnum(usage["output_tokens"]))
		}
		var cached int64
		if d := mapOf(usage["prompt_tokens_details"]); d != nil {
			cached = int64(fnum(d["cached_tokens"]))
		} else if d := mapOf(usage["input_tokens_details"]); d != nil {
			cached = int64(fnum(d["cached_tokens"]))
		}
		s.UsageInput, s.UsageCached, s.UsageOutput = in, cached, outT
		if s.DeferChatCompletion && s.PendingChatCompletion != "" && len(arrOf(root["choices"])) == 0 {
			return s.FlushChatResponsesCompletion()
		}
	}

	choices := arrOf(root["choices"])
	if s.DeferChatCompletion && !s.Completed && s.PendingChatCompletion == "" && len(choices) > 0 && mapOf(root["usage"]) == nil {
		if ch0 := mapOf(choices[0]); ch0 != nil {
			if fr, ok := ch0["finish_reason"].(string); ok && fr != "" {
				partialRoot := cloneMap(root)
				partialChoices := make([]any, len(choices))
				for i, c := range choices {
					cm := cloneMap(mapOf(c))
					if i == 0 && cm != nil {
						cm["finish_reason"] = nil
					}
					partialChoices[i] = cm
				}
				partialRoot["choices"] = partialChoices
				partialBytes, _ := json.Marshal(partialRoot)
				partial := s.ConvertChunk(string(partialBytes))

				pendRoot := cloneMap(root)
				pendChoice := cloneMap(ch0)
				pendChoice["delta"] = map[string]any{}
				pendChoice["finish_reason"] = fr
				pendRoot["choices"] = []any{pendChoice}
				delete(pendRoot, "usage")
				pendBytes, _ := json.Marshal(pendRoot)
				s.PendingChatCompletion = string(pendBytes)
				return partial
			}
		}
	}

	if !hasChatDeltaMeaningfulContent(choices) {
		return ""
	}

	var out strings.Builder
	if !s.Started {
		s.Started = true
		if rawID := str(root["id"]); rawID != "" {
			if strings.HasPrefix(rawID, "resp_") {
				s.ResponseID = rawID
			} else {
				s.ResponseID = "resp_" + rawID
			}
		}
		if s.Model == "" {
			s.Model = str(root["model"])
		}
		if cr := int64(fnum(root["created"])); cr > 0 {
			s.CreatedAt = cr
		}
		out.WriteString(sseEvent("response.created", mustJSON(map[string]any{
			"type": "response.created", "response": s.responseSnapshot("in_progress"),
		})))
		out.WriteString(sseEvent("response.in_progress", mustJSON(map[string]any{
			"type": "response.in_progress", "response": s.responseSnapshot("in_progress"),
		})))
	}

	choice := mapOf(choices[0])
	if choice == nil {
		return out.String()
	}
	delta := mapOf(choice["delta"])

	if delta != nil {
		if role, ok := delta["role"].(string); ok && role == "assistant" && !s.ItemAdded {
			s.ensureMessageStarted(&out)
		}

		if ct, ok := delta["content"].(string); ok && ct != "" {
			s.closeReasoningIfNeeded(&out)
			s.ensureMessageStarted(&out)
			s.TextBuf += ct
			out.WriteString(sseEvent("response.output_text.delta", mustJSON(map[string]any{
				"type": "response.output_text.delta", "delta": ct,
				"output_index": s.MessageOutputIndex, "content_index": 0, "item_id": s.MessageID,
			})))
		}

		if rt := extractDeltaReasoningText(delta); rt != "" {
			if s.ReasoningItemClosed {
				s.ReasoningItemAdded = false
				s.ReasoningItemClosed = false
				s.ReasoningText.Reset()
			}
			s.ensureReasoningStarted(&out)
			s.ReasoningText.WriteString(rt)
			out.WriteString(sseEvent("response.reasoning_summary_text.delta", mustJSON(map[string]any{
				"type": "response.reasoning_summary_text.delta", "delta": rt,
				"output_index": s.ReasoningItemOutputIndex, "summary_index": 0, "item_id": s.ReasoningItemID,
			})))
		}

		for _, tcRaw := range arrOf(delta["tool_calls"]) {
			tc := mapOf(tcRaw)
			if tc == nil {
				continue
			}
			s.closeReasoningIfNeeded(&out)
			callID := str(tc["id"])
			idx := s.ToolCallIndex
			if fIdx, ok := tc["index"].(float64); ok {
				idx = int(fIdx)
			}
			fn := mapOf(tc["function"])
			fnName, fnArgs := "", ""
			if fn != nil {
				fnName = str(fn["name"])
				if a, ok := fn["arguments"].(string); ok {
					fnArgs = a
				}
			}

			outIdx, hasOutIdx := s.ChatToolCallOutputIndices[idx]
			if !hasOutIdx {
				outIdx = s.nextOutputIndex()
				s.ChatToolCallOutputIndices[idx] = outIdx
			}
			if callID == "" {
				callID = s.ChatToolCallIDs[idx]
			}
			if callID == "" {
				callID = "call_" + randHex(24)
			}
			itemID, hasItemID := s.ChatToolCallOutputIDs[idx]
			if !hasItemID {
				itemID = "fc_" + randHex(24)
				s.ChatToolCallOutputIDs[idx] = itemID
				s.ChatToolCallIDs[idx] = callID
				s.OutputTools[idx] = &chatRespToolState{ID: callID, Name: fnName}
				if idx+1 > s.ToolCallIndex {
					s.ToolCallIndex = idx + 1
				}
				added := a2r.ResponsesCall(itemID, callID, fnName, "", s.ToolDefinitions)
				added["status"] = "in_progress"
				out.WriteString(a2r.BuildResponsesEventObj("response.output_item.added", added, outIdx, -1, ""))
			}
			ts := s.OutputTools[idx]
			if fnName != "" {
				ts.Name = fnName
			}
			if fnArgs != "" {
				ts.Arguments.WriteString(fnArgs)
				def, known := s.ToolDefinitions[ts.Name]
				if !known || (!def.Custom && !def.Search) {
					out.WriteString(a2r.BuildResponsesEventDelta("response.function_call_arguments.delta", fnArgs, outIdx, -1, itemID))
				}
			}
		}
	}

	if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
		if s.Completed {
			return out.String()
		}
		s.finalizeCompletion(&out, fr)
	}
	return out.String()
}

func (s *ChatToResponsesStreamState) finalizeCompletion(out *strings.Builder, finishReason string) {
	s.closeReasoningIfNeeded(out)

	if s.ItemAdded {
		out.WriteString(sseEvent("response.output_text.done", mustJSON(map[string]any{
			"type": "response.output_text.done", "text": s.TextBuf,
			"output_index": s.MessageOutputIndex, "content_index": 0, "item_id": s.MessageID,
		})))
		out.WriteString(sseEvent("response.content_part.done", mustJSON(map[string]any{
			"type": "response.content_part.done", "output_index": s.MessageOutputIndex, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": s.TextBuf},
		})))
		msgItem := map[string]any{
			"type": "message", "id": s.MessageID, "status": "completed",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": s.TextBuf}},
		}
		s.CompletedItems[s.MessageOutputIndex] = msgItem
		out.WriteString(sseEvent("response.output_item.done", mustJSON(map[string]any{
			"type": "response.output_item.done", "output_index": s.MessageOutputIndex,
			"item": msgItem,
		})))
		s.TextDone = true
	}

	type toolPair struct{ chatIdx, outIdx int }
	pairs := make([]toolPair, 0, len(s.ChatToolCallOutputIndices))
	for ck, oi := range s.ChatToolCallOutputIndices {
		pairs = append(pairs, toolPair{chatIdx: ck, outIdx: oi})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].outIdx < pairs[j].outIdx })
	for _, p := range pairs {
		ts := s.OutputTools[p.chatIdx]
		if ts == nil {
			continue
		}
		args := ts.Arguments.String()
		if args == "" {
			args = "{}"
		}
		item := a2r.ResponsesCall(s.ChatToolCallOutputIDs[p.chatIdx], s.ChatToolCallIDs[p.chatIdx], ts.Name, args, s.ToolDefinitions)
		out.WriteString(a2r.BuildToolArgumentsDone(item, p.outIdx))
		s.CompletedItems[p.outIdx] = item
		out.WriteString(a2r.BuildResponsesEventObj("response.output_item.done", item, p.outIdx, -1, ""))
	}

	s.StopReason = finishReason
	evtName := "response.completed"
	status := "completed"
	var incDetails any = nil
	var errDetails any = nil
	if finishReason == "length" {
		evtName = "response.incomplete"
		status = "incomplete"
		incDetails = map[string]any{"reason": "max_output_tokens"}
	} else if finishReason == "error" {
		evtName = "response.failed"
		status = "failed"
		errDetails = map[string]any{"code": "upstream_error", "message": "The upstream reported an error."}
	}

	resp := s.responseSnapshot(status)
	resp["incomplete_details"] = incDetails
	resp["error"] = errDetails
	resp["output"] = s.orderedCompletedOutput()
	resp["usage"] = map[string]any{
		"prompt_tokens": s.UsageInput, "completion_tokens": s.UsageOutput,
		"total_tokens": s.UsageInput + s.UsageOutput,
		"input_tokens": s.UsageInput, "output_tokens": s.UsageOutput,
		"total_output_tokens":   s.UsageOutput,
		"input_tokens_details":  map[string]any{"cached_tokens": s.UsageCached},
		"prompt_tokens_details": map[string]any{"cached_tokens": s.UsageCached},
	}
	out.WriteString(sseEvent(evtName, mustJSON(map[string]any{
		"type": evtName, "response": resp,
	})))
	s.Completed = true
}

// FlushChatResponsesCompletion 收尾兜底（刷新延迟 finish_reason 或未完整结束的流）。
func (s *ChatToResponsesStreamState) FlushChatResponsesCompletion() string {
	s.ensureInitMaps()
	if s.Completed {
		return ""
	}
	if s.PendingChatCompletion != "" {
		pend := s.PendingChatCompletion
		s.PendingChatCompletion = ""
		prevDefer := s.DeferChatCompletion
		s.DeferChatCompletion = false
		res := s.ConvertChunk(pend)
		s.DeferChatCompletion = prevDefer
		return res
	}
	if !s.Started && !s.ItemAdded && len(s.ChatToolCallOutputIndices) == 0 && !s.ReasoningItemAdded {
		return ""
	}
	var out strings.Builder
	s.finalizeCompletion(&out, "stop")
	return out.String()
}
