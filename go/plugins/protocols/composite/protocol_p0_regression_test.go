package composite

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/gemini"
	oa "github.com/kaixin1995/AITool/go/plugins/protocols/openaianthropic"
)

func TestP0AnthropicFromResponsesEmitsMessageDeltaAndStop(t *testing.T) {
	sess := newStreamSession("Anthropic", "Responses", "gpt-5", nil)
	if sess == nil {
		t.Fatal("expected respToAnthSession")
	}
	var all strings.Builder
	all.WriteString(sess.Feed("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"Hello"}`))
	all.WriteString(sess.Feed("response.completed", `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5","status":"completed","usage":{"input_tokens":10,"output_tokens":5}}}`))
	all.WriteString(sess.Complete())

	out := all.String()
	if !strings.Contains(out, "event: message_start") {
		t.Fatalf("missing message_start: %s", out)
	}
	if !strings.Contains(out, "event: message_delta") {
		t.Fatalf("missing message_delta on Responses->Anthropic stream: %s", out)
	}
	if !strings.Contains(out, "event: message_stop") {
		t.Fatalf("missing message_stop on Responses->Anthropic stream: %s", out)
	}
	if !sess.Completed() {
		t.Fatal("expected session Completed() == true")
	}
}

func TestP0OpenAIAnthropicEmojiSurrogateAndParallelToolResults(t *testing.T) {
	// 1. Emoji (U+1F680 🚀) 往返不得损坏为非法 5 位 \u1f680
	oaReq := `{"model":"claude-sonnet-4","max_tokens":2048,"messages":[
		{"role":"user","content":"Launch 🚀 now"},
		{"role":"assistant","content":"","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"f1","arguments":"{}"}},
			{"id":"c2","type":"function","function":{"name":"f2","arguments":"{}"}}
		],"reasoning_content":"secret thinking"},
		{"role":"tool","tool_call_id":"c1","content":"res1"},
		{"role":"tool","tool_call_id":"c2","content":"res2"},
		{"role":"user","content":"follow up"}
	]}`
	anthBytes, err := oa.OpenAIToAnthropic([]byte(oaReq), "claude-sonnet-4", true, false)
	if err != nil {
		t.Fatalf("OpenAIToAnthropic failed: %v", err)
	}
	var anth map[string]any
	if err := json.Unmarshal(anthBytes, &anth); err != nil {
		t.Fatalf("OpenAIToAnthropic produced invalid JSON (emoji surrogate bug?): %v\n%s", err, string(anthBytes))
	}
	msgs := anth["messages"].([]any)
	// user0 ("Launch 🚀 now"), assistant1 (tool_use c1, c2 — NO empty text, NO unsigned thinking), user2 (tool_result c1 + tool_result c2 + follow up)
	if len(msgs) != 3 {
		t.Fatalf("expected 3 alternating messages (user, assistant, merged user), got %d: %s", len(msgs), string(anthBytes))
	}
	if msgs[0].(map[string]any)["content"] != "Launch 🚀 now" {
		t.Fatalf("emoji corrupted: %#v", msgs[0])
	}
	asstBlocks := msgs[1].(map[string]any)["content"].([]any)
	if len(asstBlocks) != 2 {
		t.Fatalf("expected only 2 tool_use blocks (no empty text / no unsigned thinking), got %+v", asstBlocks)
	}
	user2Blocks := msgs[2].(map[string]any)["content"].([]any)
	if len(user2Blocks) != 3 {
		t.Fatalf("expected 2 tool_results + 1 follow-up text merged in single user message, got %+v", user2Blocks)
	}

	// 2. Anthropic -> OpenAI 流式应补齐 stream_options.include_usage=true，且 document 块不得丢弃后续 tool_result
	anthReq := `{"model":"gpt-5","max_tokens":1024,"messages":[{"role":"user","content":[
		{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}},
		{"type":"tool_result","tool_use_id":"c1","content":"ok 🚀"},
		{"type":"text","text":"after doc"}
	]}]}`
	oaOut, err := oa.AnthropicToOpenAI([]byte(anthReq), "gpt-5", true, false)
	if err != nil {
		t.Fatalf("AnthropicToOpenAI failed: %v", err)
	}
	var oaMap map[string]any
	if err := json.Unmarshal(oaOut, &oaMap); err != nil {
		t.Fatalf("AnthropicToOpenAI produced invalid JSON: %v\n%s", err, string(oaOut))
	}
	so, ok := oaMap["stream_options"].(map[string]any)
	if !ok || so["include_usage"] != true {
		t.Fatalf("expected stream_options.include_usage=true, got %+v", oaMap["stream_options"])
	}
	oaMsgs := oaMap["messages"].([]any)
	if len(oaMsgs) != 2 || oaMsgs[0].(map[string]any)["role"] != "tool" || oaMsgs[0].(map[string]any)["content"] != "ok 🚀" {
		t.Fatalf("document block must not drop tool_result or text: %s", string(oaOut))
	}
}

func TestP0OpenAIToAnthropicParallelToolsAndStopReason(t *testing.T) {
	st := oa.NewStreamState()
	var sb strings.Builder
	sb.WriteString(st.BuildStreamStart("claude"))
	sb.WriteString(st.ConvertChunk(`{"choices":[{"delta":{"tool_calls":[{"id":"c1","function":{"name":"a","arguments":"{\"x\":1}"}}]}}]}`))
	sb.WriteString(st.ConvertChunk(`{"choices":[{"delta":{"tool_calls":[{"id":"c2","function":{"name":"b","arguments":"{\"y\":2}"}}]}}]}`))
	sb.WriteString(st.ConvertChunk(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`))
	sb.WriteString(st.Complete())
	out := sb.String()
	// 第一个 tool_use 块（index 0）必须在第二个（index 1）开启前关闭
	stop0 := strings.Index(out, `{"index":0,"type":"content_block_stop"}`)
	start1 := strings.Index(out, `"index":1`)
	if stop0 < 0 || start1 < 0 || stop0 > start1 {
		t.Fatalf("expected tool block 0 closed before tool block 1 starts: %s", out)
	}
	if !strings.Contains(out, `"stop_reason":"tool_use"`) {
		t.Fatalf("expected stop_reason upgraded to tool_use when tool calls exist: %s", out)
	}
}

func TestP0ChatToResponsesNoEmptyMessageBeforeReasoningOrTools(t *testing.T) {
	sess := newStreamSession("Responses", "OpenAI", "gpt-5", nil)
	out := sess.Feed("", `{"choices":[{"delta":{"role":"assistant","reasoning_content":"step 1"}}]}`)
	out += sess.Feed("", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"run","arguments":"{}"}}]}}]}`)
	out += sess.Feed("", `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
	out += sess.Complete()
	if strings.Contains(out, `"type":"message"`) {
		t.Fatalf("tool-only + reasoning turn must not emit bogus empty message item: %s", out)
	}
	rPos := strings.Index(out, `"type":"reasoning"`)
	fcPos := strings.Index(out, `"type":"function_call"`)
	if rPos < 0 || fcPos < 0 || rPos > fcPos {
		t.Fatalf("expected reasoning item before function_call: %s", out)
	}
}

func TestP0ReasoningEffortNoneAndAnthropicConstraints(t *testing.T) {
	// 1. reasoning_effort: "none" 不得开启 Anthropic 或 Gemini 思考
	outAnth, err := core.ApplyReasoningEffortE([]byte(`{"model":"claude","max_tokens":4096,"thinking":{"type":"enabled","budget_tokens":2048}}`), "none", "Anthropic")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(outAnth), `"thinking"`) {
		t.Fatalf("effort=none must disable/remove Anthropic thinking: %s", string(outAnth))
	}

	// 2. Anthropic xhigh 规整为 max 并移除不兼容的 temperature/top_p
	outXHigh, err := core.ApplyReasoningEffortE([]byte(`{"model":"claude","max_tokens":16384,"temperature":0.7,"top_p":0.9}`), "xhigh", "Anthropic")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outXHigh), `"effort":"max"`) || strings.Contains(string(outXHigh), `"temperature"`) || strings.Contains(string(outXHigh), `"top_p"`) {
		t.Fatalf("Anthropic xhigh must clamp to max and strip temperature/top_p: %s", string(outXHigh))
	}

	// 3. Gemini effort=none 必须禁用思考（includeThoughts:false）
	outGem, err := gemini.ApplyGeminiThinkingEffort([]byte(`{"contents":[]}`), "none", "gemini-3.5-flash")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outGem), `"includeThoughts":false`) {
		t.Fatalf("Gemini effort=none must set includeThoughts=false: %s", string(outGem))
	}

	// 4. ultra 思考等级：Anthropic 映射为 max / 16384，Gemini 映射为最高预算（pro=32768, flash=24576）
	outUltraAnth, err := core.ApplyReasoningEffortE([]byte(`{"model":"claude","max_tokens":32768,"temperature":0.7}`), "ultra", "Anthropic")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outUltraAnth), `"effort":"max"`) || !strings.Contains(string(outUltraAnth), `"budget_tokens":16384`) {
		t.Fatalf("Anthropic ultra must map to effort=max and budget_tokens=16384: %s", string(outUltraAnth))
	}

	outUltraGemPro, err := gemini.ApplyGeminiThinkingEffort([]byte(`{"contents":[]}`), "ultra", "gemini-2.5-pro")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outUltraGemPro), `"thinkingBudget":32768`) {
		t.Fatalf("Gemini 2.5 Pro ultra must map to thinkingBudget=32768: %s", string(outUltraGemPro))
	}

	outUltraGemFlash, err := gemini.ApplyGeminiThinkingEffort([]byte(`{"contents":[]}`), "ultra", "gemini-2.5-flash")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outUltraGemFlash), `"thinkingBudget":24576`) {
		t.Fatalf("Gemini 2.5 Flash ultra must map to thinkingBudget=24576: %s", string(outUltraGemFlash))
	}
}

func TestP0GeminiSSEAnthropicMergesConsecutiveBlocks(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"candidates":[{"content":{"parts":[{"text":"Hello "}]}}]}`,
		`data: {"candidates":[{"content":{"parts":[{"text":"world!"}]},"finishReason":"STOP"}]}`,
	}, "\n\n") + "\n\n"
	out, err := gemini.BuildAnthropicResponseFromGeminiSSE(sse, "gemini-2.5-pro")
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]any
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatal(err)
	}
	blocks := root["content"].([]any)
	if len(blocks) != 1 || blocks[0].(map[string]any)["text"] != "Hello world!" {
		t.Fatalf("expected consecutive text blocks merged into 1, got %+v", blocks)
	}
}
