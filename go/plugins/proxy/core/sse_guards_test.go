package proxycore

import (
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---- SseHeadBuffer ----

func TestHeadBufferHoldReleaseDrain(t *testing.T) {
	b := NewSseHeadBuffer(false)
	if !b.TryHold("data: {\"choices\":[{\"delta\":{}}]}\n\n") {
		t.Fatal("空 delta 热身块应蓄流")
	}
	if !b.TryHold(": keepalive\n\n") {
		t.Fatal("注释块应蓄流")
	}
	if b.Released() {
		t.Fatal("不应已释放")
	}
	// 内容块触发自动释放
	if b.TryHold("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n") {
		t.Fatal("content 块不应蓄流")
	}
	if !b.Released() {
		t.Fatal("内容块应触发释放")
	}
	drained := b.Drain()
	if len(drained) != 2 {
		t.Fatalf("应排出 2 块, got %d", len(drained))
	}
	if len(b.Drain()) != 0 {
		t.Fatal("二次 Drain 应为空")
	}
	// 释放后恒拒绝
	if b.TryHold(": x\n\n") {
		t.Fatal("释放后不应蓄流")
	}
}

func TestHeadBufferLimits(t *testing.T) {
	b := NewSseHeadBuffer(false)
	for i := 0; i < HeadBufferMaxBlocks; i++ {
		if !b.TryHold(": pad\n\n") {
			t.Fatalf("第 %d 块应蓄流", i+1)
		}
	}
	// 第 5 块超块数上限
	if b.TryHold(": pad\n\n") {
		t.Fatal("超上限应释放")
	}
	if !b.Released() {
		t.Fatal("应已释放")
	}
	// 字符上限
	b2 := NewSseHeadBuffer(false)
	if !b2.TryHold(strings.Repeat(":", HeadBufferMaxChars-2) + "\n\n") {
		t.Fatal("恰达上限应蓄流")
	}
	if b2.TryHold(":x\n\n") {
		t.Fatal("超字符上限应释放")
	}
}

func TestHeadBufferExtendedSemantics(t *testing.T) {
	b := NewSseHeadBuffer(true)
	// Responses 热身事件蓄流
	if !b.TryHold("data: {\"type\":\"response.created\"}\n\n") {
		t.Fatal("response.created 应蓄流")
	}
	if !b.TryHold("data: {\"type\":\"ping\"}\n\n") {
		t.Fatal("ping 应蓄流")
	}
	// 失败事件 → 释放
	if b.TryHold("data: {\"type\":\"response.failed\"}\n\n") {
		t.Fatal("response.failed 应释放")
	}
	if !b.Released() {
		t.Fatal("应已释放")
	}
	// 工具调用 item → 释放
	b2 := NewSseHeadBuffer(true)
	if b2.TryHold("data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\"}}\n\n") {
		t.Fatal("function_call item 应释放")
	}
	// content_block_start tool_use → 释放
	b3 := NewSseHeadBuffer(true)
	if b3.TryHold("data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"tool_use\"}}\n\n") {
		t.Fatal("tool_use block 应释放")
	}
	// error 对象 → 释放
	b4 := NewSseHeadBuffer(true)
	if b4.TryHold("data: {\"error\":{\"code\":\"x\"}}\n\n") {
		t.Fatal("error 对象应释放")
	}
}

// ---- ReplyLoopDetector ----

func loopSentence(t *testing.T, d *ReplyLoopDetector, text string, want bool, label string) {
	t.Helper()
	if got := d.Observe(text); got != want {
		t.Fatalf("%s: 期望 %v got %v", label, want, got)
	}
}

func TestLoopDetectorRepeatsDetection(t *testing.T) {
	d := NewReplyLoopDetector()
	// 重复同一句子 256 次 → 触发
	sentence := "对不起，我无法回答这个问题。"
	detected := false
	for i := 0; i < loopWindowUnits; i++ {
		if d.Observe(chatDelta(sentence)) {
			detected = true
			break
		}
	}
	if !detected {
		t.Fatal("256 次重复未触发死循环检测")
	}
}

func chatDelta(content string) string {
	return `{"choices":[{"delta":{"content":` + jsonQuote(content) + `}}]}`
}

func TestLoopDetectorDiverseNotTriggered(t *testing.T) {
	d := NewReplyLoopDetector()
	for i := 0; i < loopWindowUnits+10; i++ {
		if d.Observe(chatDelta("第 " + strconv.Itoa(i) + " 段多样内容" + string(rune('a'+i%26)) + "。")) {
			t.Fatal("多样内容不应触发")
		}
	}
}

func TestLoopDetectorFiltersNonSentences(t *testing.T) {
	d := NewReplyLoopDetector()
	// 纯数字/含 { / 无字母 均不入窗口 → 永不触发
	for i := 0; i < loopWindowUnits+5; i++ {
		if d.Observe(chatDelta("123456.")) {
			t.Fatal("纯数字不应入窗")
		}
		if d.Observe(chatDelta("{\"a\":1};")) {
			t.Fatal("含 { 不应入窗")
		}
	}
}

func TestLoopDetectorReasoningWindowSeparate(t *testing.T) {
	d := NewReplyLoopDetector()
	// 推理窗口重复触发，正文窗口独立
	detected := false
	sentence := "让我想一想这件事。"
	for i := 0; i < loopWindowUnits; i++ {
		if d.Observe(`{"choices":[{"delta":{"reasoning_content":` + jsonQuote(sentence) + `}}]}`) {
			detected = true
			break
		}
	}
	if !detected {
		t.Fatal("推理窗口重复应触发")
	}
}

func TestLoopDetectorResponsesAndAnthropicForms(t *testing.T) {
	// Responses 事件形态
	d := NewReplyLoopDetector()
	detected := false
	for i := 0; i < loopWindowUnits; i++ {
		if d.Observe(`{"type":"response.output_text.delta","delta":` + jsonQuote("same line.") + `}`) {
			detected = true
			break
		}
	}
	if !detected {
		t.Fatal("Responses delta 形态应触发")
	}
	// Anthropic content_block_delta 形态
	d2 := NewReplyLoopDetector()
	detected = false
	for i := 0; i < loopWindowUnits; i++ {
		if d2.Observe(`{"type":"content_block_delta","delta":{"type":"text_delta","text":` + jsonQuote("again.") + `}}`) {
			detected = true
			break
		}
	}
	if !detected {
		t.Fatal("Anthropic delta 形态应触发")
	}
	// 非法 JSON 不触发
	if NewReplyLoopDetector().Observe("{bad json") {
		t.Fatal("非法 JSON 不应触发")
	}
}

// ---- SseTerminatorWriter ----

func TestTerminatorWritesAndFlushes(t *testing.T) {
	rec := httptest.NewRecorder()
	ok := TryWriteTerminator(rec, false, "data: [DONE]\n\n", time.Second)
	if !ok || rec.Body.String() != "data: [DONE]\n\n" {
		t.Fatalf("终止符写出异常: %v %s", ok, rec.Body.String())
	}
	// requestAborted → 跳过
	rec2 := httptest.NewRecorder()
	if TryWriteTerminator(rec2, true, "data: [DONE]\n\n", time.Second) {
		t.Fatal("已断开不应写")
	}
	// 空载荷跳过
	if TryWriteTerminator(httptest.NewRecorder(), false, "", time.Second) {
		t.Fatal("空载荷不应写")
	}
}

func TestEnsureSSEClosed(t *testing.T) {
	rec := httptest.NewRecorder()
	EnsureSSEClosed(rec, false, false, "")
	if rec.Body.String() != "data: [DONE]\n\n" {
		t.Fatalf("默认补 [DONE]: %q", rec.Body.String())
	}
	rec2 := httptest.NewRecorder()
	EnsureSSEClosed(rec2, false, true, "")
	if rec2.Body.Len() != 0 {
		t.Fatal("已发终止符不补")
	}
	rec3 := httptest.NewRecorder()
	EnsureSSEClosed(rec3, false, false, "data: {\"x\":1}\n\n")
	if rec3.Body.String() != "data: {\"x\":1}\n\n" {
		t.Fatalf("自定义收尾块: %q", rec3.Body.String())
	}
}

// jsonQuote JSON 字符串转义（测试辅助）。
func jsonQuote(s string) string {
	b, _ := jsonMarshalString(s)
	return b
}

func jsonMarshalString(s string) (string, bool) {
	b, err := json.Marshal(s)
	return string(b), err == nil
}
