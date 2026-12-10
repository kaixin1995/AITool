package openaianthropic

// G4.2 流式状态机：OpenAI chunks → Anthropic SSE 事件流（对齐 .NET StreamToAnthropic.cs
// AnthropicOpenAiStreamState / BuildAnthropicStreamStart / ConvertOpenAiStreamChunkToAnthropic /
// CompleteAnthropicStream）。

import (
	"encoding/json"
	"sort"
	"strings"
)

// AnthropicStreamState 流式会话状态（对齐 .NET 字段族）。
type AnthropicStreamState struct {
	MessageID           string
	InputTokens         int64
	CachedTokens        int64
	CacheCreationTokens int64
	OutputTokens        int64
	StopReason          string
	// ConversionFailed 转换失败标记（未写首字节时可 fallback）。
	ConversionFailed bool
	// 内部：message_start 是否已发
	started bool
	// 最近开启的块 index（重开语义：每次 openBlock 分配新 index，对齐 .NET NextContentIndex++）
	lastTextIdx  int
	lastThinkIdx int
	// 块生命周期
	textOpen      bool
	thinkingOpen  bool
	nextIndex     int
	toolStates    map[int]*toolBlockState
	toolNext      int
	sawMeaningful bool
}

type toolBlockState struct {
	index   int
	id      string
	name    string
	closed  bool
	started bool
}

// NewStreamState 构造（MessageID msg_ 前缀随机）。
func NewStreamState() *AnthropicStreamState {
	return &AnthropicStreamState{MessageID: "msg_" + randHex12(), toolStates: map[int]*toolBlockState{}}
}

func sseEvent(event, data string) string {
	return "event: " + event + "\ndata: " + data + "\n\n"
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func fnum(v any) float64 { return num(v) }

// BuildStreamStart 惰性 message_start（空内容不启动，对齐 .NET 惰性首写）。
func (s *AnthropicStreamState) BuildStreamStart(modelName string) string {
	if s.started {
		return ""
	}
	s.started = true
	return sseEvent("message_start", mustJSON(map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": s.MessageID, "type": "message", "role": "assistant", "model": modelName,
			"usage": map[string]any{
				"input_tokens": 0, "cache_creation_input_tokens": 0,
				"cache_read_input_tokens": 0, "output_tokens": 0,
			},
			"content": []any{},
		},
	}))
}

// closeOpenTools 关闭所有尚未关闭的 tool_use 块（保证 Anthropic 块顺序严格不重叠）。
func (s *AnthropicStreamState) closeOpenTools(out *strings.Builder) {
	if len(s.toolStates) == 0 {
		return
	}
	toolKeys := make([]int, 0, len(s.toolStates))
	for k := range s.toolStates {
		toolKeys = append(toolKeys, k)
	}
	sort.Ints(toolKeys)
	for _, k := range toolKeys {
		st := s.toolStates[k]
		if st.started && !st.closed {
			out.WriteString(sseEvent("content_block_stop", mustJSON(map[string]any{
				"type": "content_block_stop", "index": st.index,
			})))
			st.closed = true
		}
	}
}

// openBlock 开启 content_block（text 或 thinking），自动先关闭既有开启块。
func (s *AnthropicStreamState) openBlock(kind string) string {
	var out strings.Builder
	if s.textOpen {
		out.WriteString(sseEvent("content_block_stop", mustJSON(map[string]any{
			"type": "content_block_stop", "index": s.lastTextIdx,
		})))
		s.textOpen = false
	}
	if s.thinkingOpen {
		out.WriteString(sseEvent("content_block_stop", mustJSON(map[string]any{
			"type": "content_block_stop", "index": s.lastThinkIdx,
		})))
		s.thinkingOpen = false
	}
	s.closeOpenTools(&out)
	idx := s.nextIndex
	s.nextIndex++
	var block map[string]any
	if kind == "text" {
		block = map[string]any{"type": "text", "text": ""}
		s.textOpen = true
		s.lastTextIdx = idx
	} else {
		block = map[string]any{"type": "thinking", "thinking": ""}
		s.thinkingOpen = true
		s.lastThinkIdx = idx
	}
	out.WriteString(sseEvent("content_block_start", mustJSON(map[string]any{
		"type": "content_block_start", "index": idx, "content_block": block,
	})))
	return out.String()
}

// ConvertChunk 单 OpenAI chunk → 0..n Anthropic 事件（对齐 .NET 增量状态机）。
func (s *AnthropicStreamState) ConvertChunk(chunkJSON string) string {
	var out strings.Builder
	var root map[string]any
	if unmarshalJSON([]byte(chunkJSON), &root) != nil || root == nil {
		s.ConversionFailed = true
		return ""
	}
	if errVal, has := root["error"]; has && errVal != nil {
		s.ConversionFailed = true
		return ""
	}
	// usage 提取（覆盖语义：非零才覆盖）
	if usage, ok := root["usage"].(map[string]any); ok {
		rawInput := fnum(usage["prompt_tokens"])
		if rawInput == 0 {
			rawInput = fnum(usage["input_tokens"])
		}
		cachedRead, cacheWrite := 0.0, 0.0
		details := mapOf(usage["prompt_tokens_details"])
		if details == nil {
			details = mapOf(usage["input_tokens_details"])
		}
		if details != nil {
			cachedRead = fnum(details["cached_tokens"])
			if v := fnum(details["cached_creation_tokens"]); v > 0 {
				cacheWrite = v
			} else if v := fnum(details["cache_write_tokens"]); v > 0 {
				cacheWrite = v
			}
		}
		if fresh := rawInput - cachedRead - cacheWrite; fresh > 0 {
			s.InputTokens = int64(fresh)
		}
		if cachedRead > 0 {
			s.CachedTokens = int64(cachedRead)
		}
		if cacheWrite > 0 {
			s.CacheCreationTokens = int64(cacheWrite)
		}
		if rawOutput := fnum(usage["completion_tokens"]); rawOutput > 0 {
			s.OutputTokens = int64(rawOutput)
		} else if v := fnum(usage["output_tokens"]); v > 0 {
			s.OutputTokens = int64(v)
		}
	}
	choices := arr(root["choices"])
	for _, c := range choices {
		choice := obj(c)
		if choice == nil {
			continue
		}
		// finish_reason（允许无 delta 仅含 finish_reason 的收尾块）
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" && s.StopReason == "" {
			s.StopReason = mapFinish(fr)
		}
		delta := obj(choice["delta"])
		if delta == nil {
			continue
		}
		// reasoning_content / reasoning / thinking → thinking 块
		if rc := extractReasoningDelta(delta); rc != "" {
			if !s.thinkingOpen {
				ev := s.openBlock("thinking")
				out.WriteString(ev)
				s.lastThinkIdx = s.nextIndex - 1
			}
			s.sawMeaningful = true
			out.WriteString(sseEvent("content_block_delta", mustJSON(map[string]any{
				"type": "content_block_delta", "index": s.lastThinkIdx,
				"delta": map[string]any{"type": "thinking_delta", "thinking": rc},
			})))
		}
		// content → text 块
		if ct, ok := delta["content"].(string); ok && ct != "" {
			if !s.textOpen {
				ev := s.openBlock("text")
				out.WriteString(ev)
				s.lastTextIdx = s.nextIndex - 1
			}
			s.sawMeaningful = true
			out.WriteString(sseEvent("content_block_delta", mustJSON(map[string]any{
				"type": "content_block_delta", "index": s.lastTextIdx,
				"delta": map[string]any{"type": "text_delta", "text": ct},
			})))
		}
		// tool_calls 增量
		for _, tc := range arr(delta["tool_calls"]) {
			tcObj := obj(tc)
			if tcObj == nil {
				continue
			}
			fn := obj(tcObj["function"])
			tIdx := 0
			if idxI, hasIdx := intVal(tcObj["index"]); hasIdx {
				tIdx = idxI
				if tIdx >= s.toolNext {
					s.toolNext = tIdx + 1
				}
			} else {
				// 缺失 index：含新 id 或 name 视作新调用，否则续写上一个
				if str(tcObj["id"]) != "" || (fn != nil && str(fn["name"]) != "") || s.toolNext == 0 {
					tIdx = s.toolNext
					s.toolNext++
				} else {
					tIdx = s.toolNext - 1
				}
			}
			st := s.toolStates[tIdx]
			if st == nil {
				// 关闭开启块（含之前的 tool_use 块，确保 Anthropic 严格串行块）
				if s.textOpen {
					out.WriteString(sseEvent("content_block_stop", mustJSON(map[string]any{
						"type": "content_block_stop", "index": s.lastTextIdx,
					})))
					s.textOpen = false
				}
				if s.thinkingOpen {
					out.WriteString(sseEvent("content_block_stop", mustJSON(map[string]any{
						"type": "content_block_stop", "index": s.lastThinkIdx,
					})))
					s.thinkingOpen = false
				}
				s.closeOpenTools(&out)
				id := orDefault(str(tcObj["id"]), "call_"+randHex12())
				name := ""
				if fn != nil {
					name = str(fn["name"])
				}
				bIdx := s.nextIndex
				s.nextIndex++
				st = &toolBlockState{index: bIdx, id: id, name: name, started: true}
				s.toolStates[tIdx] = st
				s.sawMeaningful = true
				out.WriteString(sseEvent("content_block_start", mustJSON(map[string]any{
					"type": "content_block_start", "index": bIdx,
					"content_block": map[string]any{
						"type": "tool_use", "id": id, "name": name, "input": map[string]any{},
					},
				})))
			}
			if fn != nil {
				if a, ok := fn["arguments"].(string); ok && a != "" {
					out.WriteString(sseEvent("content_block_delta", mustJSON(map[string]any{
						"type": "content_block_delta", "index": st.index,
						"delta": map[string]any{"type": "input_json_delta", "partial_json": a},
					})))
				}
			}
		}
		// finish_reason 已在块首处理
	}
	return out.String()
}

func mapFinish(fr string) string {
	switch fr {
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	case "content_filter":
		return "refusal"
	default:
		return "end_turn"
	}
}

// Complete 收尾：关闭开启块 + message_delta(usage) + message_stop（对齐 .NET CompleteAnthropicStream）。
// 若已失败或从未观测到任何有效内容/终态，绝不伪造正常 end_turn / message_stop。
func (s *AnthropicStreamState) Complete() string {
	if s.ConversionFailed || (!s.sawMeaningful && s.StopReason == "") {
		return ""
	}
	var out strings.Builder
	if !s.started {
		out.WriteString(s.BuildStreamStart("claude"))
	}
	if s.thinkingOpen {
		out.WriteString(sseEvent("content_block_stop", mustJSON(map[string]any{
			"type": "content_block_stop", "index": s.lastThinkIdx,
		})))
		s.thinkingOpen = false
	}
	if s.textOpen {
		out.WriteString(sseEvent("content_block_stop", mustJSON(map[string]any{
			"type": "content_block_stop", "index": s.lastTextIdx,
		})))
		s.textOpen = false
	}
	toolKeys := make([]int, 0, len(s.toolStates))
	for k := range s.toolStates {
		toolKeys = append(toolKeys, k)
	}
	sort.Ints(toolKeys)
	for _, k := range toolKeys {
		st := s.toolStates[k]
		if st.started && !st.closed {
			out.WriteString(sseEvent("content_block_stop", mustJSON(map[string]any{
				"type": "content_block_stop", "index": st.index,
			})))
			st.closed = true
		}
	}
	stop := s.StopReason
	if stop == "" {
		stop = "end_turn"
	}
	if len(s.toolStates) > 0 && stop == "end_turn" {
		stop = "tool_use"
	}
	out.WriteString(sseEvent("message_delta", mustJSON(map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]any{
			"input_tokens":                s.InputTokens,
			"cache_creation_input_tokens": s.CacheCreationTokens,
			"cache_read_input_tokens":     s.CachedTokens,
			"output_tokens":               s.OutputTokens,
		},
	})))
	out.WriteString(sseEvent("message_stop", mustJSON(map[string]any{"type": "message_stop"})))
	return out.String()
}

func extractReasoningDelta(delta map[string]any) string {
	for _, k := range []string{"reasoning_content", "reasoning", "thinking"} {
		if s, ok := delta[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
