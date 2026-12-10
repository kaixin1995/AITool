package proxycore

// SSE 三守护（G3.3，对齐 .NET SseHeadBuffer / ReplyLoopDetector / SseTerminatorWriter）。

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// ---- SseHeadBuffer：热身块蓄流（上游 200 后秒断可无感回退下一候选） ----

// 额度常量（对齐 .NET）。
const (
	HeadBufferMaxBlocks = 4
	HeadBufferMaxChars  = 8192
	HeadBufferExtBlocks = 256
	HeadBufferExtChars  = 65536
)

// SseHeadBuffer 首包蓄流：未释放期间 TryHold 暂存热身块；遇到真正内容块/
// 超限即自动 Release；上游成功后 Drain 回放。
type SseHeadBuffer struct {
	extended  bool
	held      []string
	heldChars int
	released  bool
}

// NewSseHeadBuffer extended=true 用于 Responses/Chat 扩展蓄流（识别事件语义）。
func NewSseHeadBuffer(extended bool) *SseHeadBuffer { return &SseHeadBuffer{extended: extended} }

// Released 是否已释放。
func (b *SseHeadBuffer) Released() bool { return b.released }

// TryHold 尝试蓄流；false = 已释放或该块为内容块/超限（此时缓冲自动释放）。
func (b *SseHeadBuffer) TryHold(chunk string) bool {
	if b.released {
		return false
	}
	maxBlocks, maxChars := HeadBufferMaxBlocks, HeadBufferMaxChars
	var isContent bool
	if isExplicitExtendedWarmupChunk(chunk) {
		isContent = false
	} else {
		isContent = isContentBearing(chunk)
	}
	if b.extended {
		maxBlocks, maxChars = HeadBufferExtBlocks, HeadBufferExtChars
		if !isExplicitExtendedWarmupChunk(chunk) {
			isContent = isExtendedContent(chunk) || isContent
		}
	}
	if isContent || len(b.held) >= maxBlocks || b.heldChars+len(chunk) > maxChars {
		b.Release()
		return false
	}
	b.held = append(b.held, chunk)
	b.heldChars += len(chunk)
	return true
}

// Release 释放（此后 TryHold 恒 false；已蓄块经 Drain 取出）。
func (b *SseHeadBuffer) Release() { b.released = true }

// Drain 取出全部蓄块。
func (b *SseHeadBuffer) Drain() []string {
	if len(b.held) == 0 {
		return nil
	}
	out := b.held
	b.held = nil
	b.heldChars = 0
	return out
}

// isContentBearing 非 Responses 语义的内容判定（对齐 .NET 逐项）。
func isContentBearing(chunk string) bool {
	if strings.Contains(chunk, "event: ping") ||
		strings.Contains(chunk, `"type":"ping"`) ||
		strings.Contains(chunk, `"type": "ping"`) {
		return false
	}
	if strings.Contains(chunk, "event: content_block_delta") ||
		strings.Contains(chunk, "event: content_block_start") ||
		strings.Contains(chunk, `"type":"content_block_delta"`) ||
		strings.Contains(chunk, `"type": "content_block_delta"`) ||
		strings.Contains(chunk, `"type":"content_block_start"`) ||
		strings.Contains(chunk, `"type": "content_block_start"`) {
		return true
	}
	if containsNonEmptyJSONStringField(chunk, "content") {
		return true
	}
	if strings.Contains(chunk, "output_text.delta") ||
		strings.Contains(chunk, "output_text.added") {
		return true
	}
	if containsNonEmptyJSONArrayField(chunk, "tool_calls") ||
		strings.Contains(chunk, "function_call_arguments.delta") ||
		containsNonEmptyJSONStringField(chunk, "reasoning_content") ||
		containsNonEmptyJSONStringField(chunk, "reasoning") {
		return true
	}
	if strings.Contains(chunk, "[DONE]") ||
		containsNonEmptyJSONStringField(chunk, "finish_reason") ||
		strings.Contains(chunk, "message_stop") ||
		strings.Contains(chunk, "response.completed") {
		return true
	}
	if strings.Contains(chunk, `"error":{`) || strings.Contains(chunk, `"error": {`) {
		return true
	}
	return false
}

// containsNonEmptyJSONStringField 探测 "field":"<非引号>" 非空字符串字段。
func containsNonEmptyJSONStringField(chunk, field string) bool {
	for _, probe := range []string{`"` + field + `":"`, `"` + field + `": "`} {
		idx := strings.Index(chunk, probe)
		for idx >= 0 {
			valueStart := idx + len(probe)
			if valueStart < len(chunk) && chunk[valueStart] != '"' {
				return true
			}
			next := strings.Index(chunk[idx+1:], probe)
			if next < 0 {
				break
			}
			idx = idx + 1 + next
		}
	}
	return false
}

// containsNonEmptyJSONArrayField 探测 "field":[<非空>] 非空数组字段（跳过 "tool_calls":[]）。
func containsNonEmptyJSONArrayField(chunk, field string) bool {
	for _, probe := range []string{`"` + field + `":[`, `"` + field + `": [`} {
		idx := strings.Index(chunk, probe)
		for idx >= 0 {
			pos := idx + len(probe)
			for pos < len(chunk) && (chunk[pos] == ' ' || chunk[pos] == '\t' || chunk[pos] == '\r' || chunk[pos] == '\n') {
				pos++
			}
			if pos < len(chunk) && chunk[pos] != ']' {
				return true
			}
			next := strings.Index(chunk[idx+1:], probe)
			if next < 0 {
				break
			}
			idx = idx + 1 + next
		}
	}
	return false
}

// isExplicitExtendedWarmupChunk 判断 chunk 中全部 data: 载荷是否均为明确的无正文热身事件
// （对齐 CLIProxyAPI #6856：response.metadata / codex.response.metadata 属于热身元数据帧，不得触发提前刷出，
// 且即使元数据内部携带 "content" 等键名也不得被 isContentBearing 误判为正文块）。
func isExplicitExtendedWarmupChunk(chunk string) bool {
	sawData := false
	for _, line := range strings.Split(chunk, "\n") {
		trimmed := strings.TrimRight(line, "\r")
		if !strings.HasPrefix(trimmed, "data:") {
			continue
		}
		payload := strings.TrimSpace(trimmed[5:])
		if payload == "" {
			continue
		}
		sawData = true
		if payload == "[DONE]" {
			return false
		}
		var root map[string]any
		if json.Unmarshal([]byte(payload), &root) != nil || root == nil {
			return false
		}
		if errVal, hasErr := root["error"]; hasErr && errVal != nil {
			return false
		}
		t, ok := root["type"].(string)
		if !ok {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "response.created", "response.in_progress", "response.metadata", "codex.response.metadata", "ping", "message_start":
			continue
		default:
			return false
		}
	}
	return sawData
}

// isExtendedContent Responses/Anthropic 事件语义判定（对齐 .NET IsExtendedContent）。
func isExtendedContent(chunk string) bool {
	for _, line := range strings.Split(chunk, "\n") {
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(line[5:])
		if payload == "[DONE]" {
			return true
		}
		var root map[string]any
		if json.Unmarshal([]byte(payload), &root) != nil {
			continue // 解析失败 → 该行不触发（对齐 .NET catch）
		}
		if t, ok := root["type"].(string); ok {
			switch t {
			case "response.created", "response.in_progress", "response.metadata", "codex.response.metadata", "ping", "message_start":
				continue
			case "error", "response.failed", "response.incomplete":
				return true
			case "response.output_item.added", "response.output_item.done":
				item, _ := root["item"].(map[string]any)
				itemType, _ := item["type"].(string)
				switch itemType {
				case "function_call", "custom_tool_call", "tool_search_call":
					return true
				}
				continue
			case "content_block_start":
				block, _ := root["content_block"].(map[string]any)
				blockType, _ := block["type"].(string)
				if blockType == "tool_use" || blockType == "redacted_thinking" {
					return true
				}
				continue
			}
		}
		if _, ok := root["error"].(map[string]any); ok {
			return true
		}
		if isContentBearing(chunk) || strings.Contains(chunk, "reasoning_summary_text.delta") {
			return true
		}
	}
	return false
}

// ---- ReplyLoopDetector：低熵重复死循环检测（推理/正文双窗口） ----

// 循环判定常量（对齐 .NET）。
const (
	loopPendingCap    = 4096
	loopUnitCap       = 256
	loopWindowUnits   = 256
	loopDistinctTake  = 25
	loopDistinctLimit = 24
)

type loopWindow struct {
	pending    strings.Builder
	pendingLen int
	units      []string // 环形 FIFO
}

// append 喂文本；返回 true = 判定死循环。
func (w *loopWindow) append(value string) bool {
	for _, c := range value {
		if w.pendingLen < loopPendingCap {
			w.pending.WriteRune(c)
			w.pendingLen++
		}
		if !isSentenceBreak(c) {
			continue
		}
		unit := strings.ToLower(strings.TrimSpace(w.pending.String()))
		w.pending.Reset()
		w.pendingLen = 0
		if !containsLetter(unit) || containsDigit(unit) ||
			strings.Contains(unit, "{") || strings.Contains(unit, ";") {
			continue
		}
		if len(unit) > 256 {
			unit = unit[:256]
		}
		w.units = append(w.units, unit)
		if len(w.units) > loopWindowUnits {
			w.units = w.units[1:]
		}
		if len(w.units) == loopWindowUnits && distinctTakeLimited(w.units, loopDistinctTake) <= loopDistinctLimit {
			return true
		}
	}
	return false
}

func isSentenceBreak(c rune) bool {
	switch c {
	case '\n', '.', '!', '?', '。', '！', '？':
		return true
	}
	return false
}

func containsLetter(s string) bool {
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80 && isUnicodeLetter(c) {
			return true
		}
	}
	return false
}

// isUnicodeLetter 粗判（对齐 .NET char.IsLetter 的常见 CJK 情形足够）。
func isUnicodeLetter(c rune) bool {
	return (c >= 0x4E00 && c <= 0x9FFF) || (c >= 0x3400 && c <= 0x4DBF)
}

func containsDigit(s string) bool {
	for _, c := range s {
		if c >= '0' && c <= '9' {
			return true
		}
	}
	return false
}

// distinctTakeLimited 取前 n 个去重计数。
func distinctTakeLimited(units []string, n int) int {
	seen := map[string]bool{}
	for _, u := range units {
		if seen[u] {
			continue
		}
		seen[u] = true
		if len(seen) >= n {
			break
		}
	}
	return len(seen)
}

// ReplyLoopDetector 流式推理/正文重复输出检测。
type ReplyLoopDetector struct {
	text      loopWindow
	reasoning loopWindow
}

// NewReplyLoopDetector 构造。
func NewReplyLoopDetector() *ReplyLoopDetector { return &ReplyLoopDetector{} }

// Observe 观察一个 SSE 事件 JSON 块；返回 true = 检测到死循环应中止。
func (d *ReplyLoopDetector) Observe(eventJSON string) bool {
	var root map[string]any
	if json.Unmarshal([]byte(eventJSON), &root) != nil {
		return false
	}
	// Gemini 包裹形态（response 字段对象）取内层
	if wrapped, ok := root["response"].(map[string]any); ok {
		root = wrapped
	}
	if candidates, ok := root["candidates"].([]any); ok {
		for _, c := range candidates {
			cand, _ := c.(map[string]any)
			content, _ := cand["content"].(map[string]any)
			parts, _ := content["parts"].([]any)
			for _, p := range parts {
				part, _ := p.(map[string]any)
				text, isStr := part["text"].(string)
				if !isStr {
					continue
				}
				thought, _ := part["thought"].(bool)
				if thought {
					if d.reasoning.append(text) {
						return true
					}
				} else if d.text.append(text) {
					return true
				}
			}
		}
	}
	if choices, ok := root["choices"].([]any); ok {
		for _, c := range choices {
			choice, _ := c.(map[string]any)
			delta, _ := choice["delta"].(map[string]any)
			for _, name := range []string{"content", "reasoning_content", "reasoning", "thinking"} {
				if v, isStr := delta[name].(string); isStr {
					w := &d.reasoning
					if name == "content" {
						w = &d.text
					}
					if w.append(v) {
						return true
					}
				}
			}
		}
	}
	t, _ := root["type"].(string)
	switch t {
	case "response.output_text.delta", "response.reasoning_summary_text.delta":
		if v, ok := root["delta"].(string); ok {
			w := &d.reasoning
			if t == "response.output_text.delta" {
				w = &d.text
			}
			return w.append(v)
		}
	case "content_block_delta":
		block, _ := root["delta"].(map[string]any)
		bt, _ := block["type"].(string)
		field := ""
		switch bt {
		case "thinking_delta":
			field = "thinking"
		case "text_delta":
			field = "text"
		}
		if field != "" {
			if v, ok := block[field].(string); ok {
				w := &d.text
				if field == "thinking" {
					w = &d.reasoning
				}
				return w.append(v)
			}
		}
	}
	return false
}

// ---- SseTerminatorWriter：客户端断开后的终止符兜底补写（5s 预算） ----

// DefaultWriteBudget 终止符写出预算（对齐 .NET 5s）。
const DefaultWriteBudget = 5 * time.Second

// TryWriteTerminator 尽力补写终止符：预算内写+Flush；超时置写截止（后续写失败
// 由连接层终止）。requestAborted 语义由调用方传入（ctx 已取消则跳过）。
func TryWriteTerminator(w http.ResponseWriter, requestAborted bool, payload string, budget time.Duration) bool {
	if payload == "" || requestAborted {
		return false
	}
	if budget <= 0 {
		budget = DefaultWriteBudget
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(budget))
	_, err := w.Write([]byte(payload))
	if err != nil {
		return false
	}
	flusher, ok := w.(http.Flusher)
	if ok {
		flusher.Flush()
	}
	return true
}

// EnsureSSEClosed 兜底：流未正常收尾时按需补 data: [DONE]（Chat 协议红线：
// 桥接流正常完成不发终止符会让 DSH 类客户端挂起 abort）。
func EnsureSSEClosed(w http.ResponseWriter, requestAborted bool, doneAlreadySent bool, finalChunk string) {
	if doneAlreadySent || requestAborted {
		return
	}
	payload := finalChunk
	if payload == "" {
		payload = "data: [DONE]\n\n"
	}
	TryWriteTerminator(w, requestAborted, payload, DefaultWriteBudget)
}
