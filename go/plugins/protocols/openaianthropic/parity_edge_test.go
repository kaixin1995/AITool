package openaianthropic

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOpenAIAnthropicThinkingAndUsageFallback(t *testing.T) {
	// 1. Anthropic thinking block -> OpenAI reasoning_content
	anthResp := `{"id":"m1","content":[{"type":"thinking","thinking":"deep thought"},{"type":"text","text":"answer"}],"stop_reason":"end_turn","usage":{"input_tokens":20,"output_tokens":5}}`
	oaBytes, err := BuildOpenAIResponseFromAnthropic([]byte(anthResp), "claude", 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var oa map[string]any
	_ = json.Unmarshal(oaBytes, &oa)
	msg, _ := obj(arr(oa["choices"])[0])["message"].(map[string]any)
	if str(msg["reasoning_content"]) != "deep thought" || str(msg["content"]) != "answer" {
		t.Fatalf("expected thinking preserved as reasoning_content: %s", string(oaBytes))
	}

	// 2. OpenAI response with "reasoning" alias + usage in body while caller passes (0,0,0)
	oaIn := `{"id":"c1","choices":[{"message":{"role":"assistant","reasoning":"r-alias","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":25},"completion_tokens":30}}`
	anthOutBytes, err := BuildAnthropicResponseFromOpenAI([]byte(oaIn), "claude", 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var anthOut map[string]any
	_ = json.Unmarshal(anthOutBytes, &anthOut)
	usage := mapOf(anthOut["usage"])
	if int(num(usage["input_tokens"])) != 75 || int(num(usage["cache_read_input_tokens"])) != 25 || int(num(usage["output_tokens"])) != 30 {
		t.Fatalf("usage overwritten or miscalculated: %s", string(anthOutBytes))
	}
	blocks := arr(anthOut["content"])
	if len(blocks) < 2 || str(obj(blocks[0])["type"]) != "thinking" || str(obj(blocks[0])["thinking"]) != "r-alias" {
		t.Fatalf("expected thinking block from reasoning alias: %s", string(anthOutBytes))
	}

	// 3. Stream reasoning alias + deterministic tool close order
	st := NewStreamState()
	ev := st.BuildStreamStart("claude")
	ev += st.ConvertChunk(`{"choices":[{"delta":{"reasoning":"stepA"}}]}`)
	ev += st.ConvertChunk(`{"choices":[{"delta":{"content":"hello"}}]}`)
	ev += st.ConvertChunk(`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"t2","function":{"name":"b","arguments":"{}"}},{"index":0,"id":"t1","function":{"name":"a","arguments":"{}"}}]}}]}`)
	ev += st.Complete()
	if !strings.Contains(ev, `"thinking":"stepA"`) || !strings.Contains(ev, `"type":"text_delta"`) || !strings.Contains(ev, `"type":"message_stop"`) {
		t.Fatalf("stream output mismatch: %s", ev)
	}
}

func TestMergedSameRoleMessagesAndParallelToolCalls(t *testing.T) {
	// 1. Consecutive same-role messages (starting from single text string) must preserve merged content.
	reqBody := `{
		"model":"claude-3-7-sonnet",
		"messages":[
			{"role":"user","content":"first part"},
			{"role":"user","content":"second part"}
		],
		"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],
		"tool_choice":{"type":"function","function":{"name":"lookup"}},
		"parallel_tool_calls":false,
		"web_search_options":{"search_context_size":"high","user_location":{"approximate":{"city":"Shanghai","country":"CN"}}}
	}`
	anthBytes, err := OpenAIToAnthropic([]byte(reqBody), "claude-3-7-sonnet", false, false)
	if err != nil {
		t.Fatal(err)
	}
	anthStr := string(anthBytes)
	if !strings.Contains(anthStr, "first part") || !strings.Contains(anthStr, "second part") {
		t.Fatalf("consecutive user messages lost merged content: %s", anthStr)
	}
	if !strings.Contains(anthStr, `"disable_parallel_tool_use":true`) || strings.Contains(anthStr, `"parallel_tool_calls"`) {
		t.Fatalf("parallel_tool_calls should map to tool_choice.disable_parallel_tool_use: %s", anthStr)
	}
	if !strings.Contains(anthStr, `"max_uses":10`) || !strings.Contains(anthStr, `"city":"Shanghai"`) {
		t.Fatalf("web_search_options max_uses/user_location missing: %s", anthStr)
	}

	// 2. Anthropic -> OpenAI preserves disable_parallel_tool_use on specific tool & strips billing header.
	anthReq := `{
		"model":"gpt-4o",
		"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=1\nBe concise."}],
		"messages":[{"role":"user","content":"hi"}],
		"tool_choice":{"type":"tool","name":"lookup","disable_parallel_tool_use":true}
	}`
	oaBytes, err := AnthropicToOpenAI([]byte(anthReq), "gpt-4o", false, false)
	if err != nil {
		t.Fatal(err)
	}
	oaStr := string(oaBytes)
	if !strings.Contains(oaStr, `"parallel_tool_calls":false`) {
		t.Fatalf("expected parallel_tool_calls:false for specific tool: %s", oaStr)
	}
	if strings.Contains(oaStr, "x-anthropic-billing-header") || !strings.Contains(oaStr, "Be concise.") {
		t.Fatalf("billing header should be stripped from system: %s", oaStr)
	}

	// 3. Legacy completions SSE chunk with empty choices emits [] instead of null.
	legacy := ConvertChatCompletionSSEBlockToCompletions("data: {\"id\":\"chatcmpl-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":1}}\n\n")
	if !strings.Contains(legacy, `"choices":[]`) {
		t.Fatalf("expected non-null empty choices array: %s", legacy)
	}

	// 4. OpenAI -> Anthropic preserves nested reasoning.effort object.
	nestedReq := `{"model":"claude-sonnet","max_tokens":4096,"temperature":0.5,"reasoning":{"effort":"high"},"messages":[{"role":"user","content":"think"}]}`
	nestedOut, err := OpenAIToAnthropic([]byte(nestedReq), "claude-sonnet", false, false)
	if err != nil {
		t.Fatal(err)
	}
	nestedStr := string(nestedOut)
	if !strings.Contains(nestedStr, `"thinking":{"budget_tokens":4095,"type":"enabled"}`) && !strings.Contains(nestedStr, `"type":"enabled"`) {
		t.Fatalf("expected thinking enabled from nested reasoning.effort: %s", nestedStr)
	}
	if strings.Contains(nestedStr, `"temperature"`) {
		t.Fatalf("temperature must be removed when thinking is enabled: %s", nestedStr)
	}

	// 5. OpenAI -> Anthropic maps reasoning_effort="ultra" to max thinking budget (16384).
	ultraReq := `{"model":"claude-sonnet","max_tokens":32768,"reasoning_effort":"ultra","messages":[{"role":"user","content":"think hard"}]}`
	ultraOut, err := OpenAIToAnthropic([]byte(ultraReq), "claude-sonnet", false, false)
	if err != nil {
		t.Fatal(err)
	}
	var ultraObj map[string]any
	if err := json.Unmarshal(ultraOut, &ultraObj); err != nil {
		t.Fatal(err)
	}
	thObj, _ := ultraObj["thinking"].(map[string]any)
	if thObj == nil || int(num(thObj["budget_tokens"])) != 16384 {
		t.Fatalf("expected ultra mapped to budget_tokens=16384, got %+v (%s)", ultraObj["thinking"], string(ultraOut))
	}
}
