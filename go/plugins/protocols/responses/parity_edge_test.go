package responses

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChatToResponsesFullRequestParity(t *testing.T) {
	req := `{
		"model": "gpt-5",
		"stream": true,
		"max_completion_tokens": 2048,
		"reasoning_effort": "high",
		"parallel_tool_calls": true,
		"response_format": {"type": "json_schema", "json_schema": {"name": "ans", "schema": {"type": "object", "properties": {"ok": {"type": "boolean"}}}}},
		"tools": [
			{"type": "function", "function": {"name": "mcp__long_server__very_long_tool_name_that_exceeds_sixty_four_characters_limit_for_testing", "description": "run", "parameters": {"type": "object", "properties": {"q": {"type": "string"}}}}}
		],
		"tool_choice": {"type": "function", "function": {"name": "mcp__long_server__very_long_tool_name_that_exceeds_sixty_four_characters_limit_for_testing"}},
		"messages": [
			{"role": "system", "content": "sys"},
			{"role": "user", "content": [{"type": "text", "text": "hi"}, {"type": "file", "file": {"filename": "a.txt", "file_data": "abc"}}]},
			{"role": "assistant", "content": "working", "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "mcp__long_server__very_long_tool_name_that_exceeds_sixty_four_characters_limit_for_testing", "arguments": "{\"q\":\"go\"}"}}]},
			{"role": "tool", "tool_call_id": "call_1", "content": "ok"},
			{"role": "tool", "content": "orphan-no-id"}
		]
	}`
	outBytes, err := ConvertChatRequestToResponses([]byte(req), "gpt-5", true)
	if err != nil {
		t.Fatalf("ConvertChatRequestToResponses failed: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(outBytes, &out); err != nil {
		t.Fatal(err)
	}
	if out["instructions"] != "sys" || int(num(out["max_output_tokens"])) != 2048 {
		t.Fatalf("instructions/max_output_tokens mismatch: %+v", out)
	}
	if r := mapOf(out["reasoning"]); r == nil || r["effort"] != "high" {
		t.Fatalf("reasoning.effort mismatch: %+v", out["reasoning"])
	}
	if tf := mapOf(mapOf(out["text"])["format"]); tf == nil || tf["name"] != "ans" {
		t.Fatalf("text.format mismatch: %+v", out["text"])
	}
	inp := arrOf(out["input"])
	if len(inp) != 5 {
		t.Fatalf("expected 5 input items (user, assistant msg, function_call, function_call_output, orphan fallback user msg), got %d: %s", len(inp), string(outBytes))
	}
	// Check user input_file & assistant output_text
	uContent := arrOf(mapOf(inp[0])["content"])
	if str(mapOf(uContent[1])["type"]) != "input_file" {
		t.Fatalf("expected input_file in user content: %+v", uContent)
	}
	aContent := arrOf(mapOf(inp[1])["content"])
	if str(mapOf(aContent[0])["type"]) != "output_text" {
		t.Fatalf("assistant content MUST use output_text, got %+v", aContent[0])
	}
	if str(mapOf(inp[2])["type"]) != "function_call" || len(str(mapOf(inp[2])["name"])) > 64 {
		t.Fatalf("function_call item or short tool name invalid: %+v", inp[2])
	}
	if str(mapOf(inp[3])["type"]) != "function_call_output" || str(mapOf(inp[3])["call_id"]) != "call_1" {
		t.Fatalf("function_call_output mismatch: %+v", inp[3])
	}
	if str(mapOf(inp[4])["role"]) != "user" || !strings.Contains(string(outBytes), "Tool output:") {
		t.Fatalf("orphan tool output fallback mismatch: %+v", inp[4])
	}
}

func TestResponsesToChatFullRequestAndResponseParity(t *testing.T) {
	req := `{
		"instructions": "be helpful",
		"max_output_tokens": 1024,
		"output_config": {"effort": "medium"},
		"text": {"format": {"type": "json_schema", "name": "s1", "schema": {"type": "object"}}},
		"tools": [{"type": "function", "name": "search", "namespace": "ns", "parameters": {"type": "object"}}],
		"tool_choice": {"type": "function", "namespace": "ns", "name": "search"},
		"input": [
			{"role": "user", "content": [{"type": "input_text", "text": "q"}, {"type": "input_image", "image_url": "https://x/y.png"}]},
			{"type": "reasoning", "summary": [{"type": "summary_text", "text": "think"}]},
			{"type": "function_call", "call_id": "c1", "namespace": "ns", "name": "search", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "c1", "output": "res"}
		]
	}`
	outBytes, err := ConvertResponsesRequestToChat([]byte(req), "gpt-4o", true, true)
	if err != nil {
		t.Fatalf("ConvertResponsesRequestToChat failed: %v", err)
	}
	var out map[string]any
	_ = json.Unmarshal(outBytes, &out)
	if out["reasoning_effort"] != "medium" || int(num(out["max_tokens"])) != 1024 {
		t.Fatalf("effort/max_tokens mismatch: %s", string(outBytes))
	}
	msgs := arrOf(out["messages"])
	if len(msgs) != 4 {
		t.Fatalf("expected system, user, assistant(tool_calls+reasoning), tool; got %d: %s", len(msgs), string(outBytes))
	}
	if str(mapOf(msgs[2])["reasoning_content"]) != "think" || len(arrOf(mapOf(msgs[2])["tool_calls"])) != 1 {
		t.Fatalf("assistant tool_calls/reasoning mismatch: %+v", msgs[2])
	}
	if str(mapOf(msgs[3])["role"]) != "tool" || str(mapOf(msgs[3])["tool_call_id"]) != "c1" {
		t.Fatalf("tool message mismatch: %+v", msgs[3])
	}

	// Non-stream failed status -> empty (trigger fallback)
	if got, _ := ConvertResponsesResponseToChat([]byte(`{"status":"failed","output":[]}`), "m", 0, 0, 0); len(got) != 0 {
		t.Fatalf("failed status must return nil, got %s", string(got))
	}
	// Non-stream reasoning + custom_tool_call + reverseToolNames
	respBody := `{
		"status":"completed",
		"output":[
			{"type":"reasoning","summary":[{"type":"summary_text","text":"step1"}]},
			{"type":"message","content":[{"type":"output_text","text":"A"},{"type":"output_text","text":"B"}]},
			{"type":"custom_tool_call","call_id":"c2","name":"short_name","input":"raw_in"}
		],
		"usage":{"input_tokens":50,"output_tokens":20,"input_tokens_details":{"cached_tokens":10}}
	}`
	chatOut, err := ConvertResponsesResponseToChatWithTools([]byte(respBody), "m", 0, 0, 0, map[string]string{"short_name": "orig_long_name"})
	if err != nil || len(chatOut) == 0 {
		t.Fatalf("ConvertResponsesResponseToChatWithTools failed: err=%v out=%s", err, string(chatOut))
	}
	var cRoot map[string]any
	_ = json.Unmarshal(chatOut, &cRoot)
	cMsg := mapOf(mapOf(arrOf(cRoot["choices"])[0])["message"])
	if str(cMsg["content"]) != "AB" || str(cMsg["reasoning_content"]) != "step1" {
		t.Fatalf("content/reasoning mismatch: %+v", cMsg)
	}
	fn := mapOf(mapOf(arrOf(cMsg["tool_calls"])[0])["function"])
	if str(fn["name"]) != "orig_long_name" || !strings.Contains(str(fn["arguments"]), "raw_in") {
		t.Fatalf("tool call restoration mismatch: %+v", fn)
	}
}

func TestChatToResponsesStreamToolsReasoningAndDeferUsage(t *testing.T) {
	st := NewChatToResponsesState()
	st.Model = "gpt-5"
	st.DeferChatCompletion = true

	var stream strings.Builder
	stream.WriteString(st.ConvertChunk(`{"id":"1","choices":[{"index":0,"delta":{"role":"assistant","reasoning":"think1"}}]}`))
	stream.WriteString(st.ConvertChunk(`{"id":"1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"calc","arguments":"{\"a\":"}}]}}]}`))
	stream.WriteString(st.ConvertChunk(`{"id":"1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`))
	// finish chunk WITHOUT usage -> must defer response.completed
	mid := st.ConvertChunk(`{"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	stream.WriteString(mid)
	if st.Completed || strings.Contains(mid, "response.completed") {
		t.Fatalf("DeferChatCompletion should defer completion until usage/[DONE], got mid=%s", mid)
	}
	// trailing separate usage chunk triggers completion with non-zero usage!
	tail := st.ConvertChunk(`{"id":"1","choices":[],"usage":{"prompt_tokens":33,"completion_tokens":11,"prompt_tokens_details":{"cached_tokens":5}}}`)
	stream.WriteString(tail)
	if !st.Completed || !strings.Contains(tail, `"input_tokens":33`) || !strings.Contains(tail, `"output_tokens":11`) {
		t.Fatalf("trailing usage chunk should complete with real usage: completed=%v tail=%s", st.Completed, tail)
	}
	in, cached, out := st.Usage()
	if in != 33 || cached != 5 || out != 11 {
		t.Fatalf("state usage mismatch: %d/%d/%d", in, cached, out)
	}
	if !strings.Contains(stream.String(), "response.reasoning_summary_text.delta") || !strings.Contains(stream.String(), "response.function_call_arguments.done") {
		t.Fatalf("missing reasoning or tool call events in stream: %s", stream.String())
	}
}

func TestResponsesToChatStreamingToolCallAddedAndLongToolNameRestore(t *testing.T) {
	longName := "mcp__very_long_server_namespace_prefix_for_testing__execute_specialized_operation_v2"
	reqJSON := []byte(`{"model":"gpt-5","tools":[{"type":"function","function":{"name":"` + longName + `","parameters":{"type":"object"}}}]}`)
	rev := BuildChatReverseToolNames(reqJSON)
	if len(rev) != 1 {
		t.Fatalf("expected shortened reverse map, got %+v", rev)
	}
	var shortName string
	for k := range rev {
		shortName = k
	}
	st := NewResponsesToChatState("gpt-5", reqJSON)
	chunk1 := st.ConvertEvent("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_long_1","name":"`+shortName+`"}}`)
	chunk2 := st.ConvertEvent("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"x\":1}"}`)
	combined := chunk1 + chunk2
	if !strings.Contains(combined, `"call_long_1"`) || !strings.Contains(combined, longName) {
		t.Fatalf("expected output_item.added reachable and long tool name restored: %s", combined)
	}
}

func TestChatToResponsesSkipsEmptyAssistantAndPreservesDeveloperAndReasoningObj(t *testing.T) {
	req := `{
		"model": "gpt-6.2-sol",
		"stream": true,
		"reasoning": {"effort": "xhigh", "summary": "detailed"},
		"messages": [
			{"role": "system", "content": "sys rule"},
			{"role": "developer", "content": "dev instruction"},
			{"role": "user", "content": "run tool"},
			{"role": "assistant", "content": "", "tool_calls": [
				{"id": "call_1", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"a.go\"}"}}
			]},
			{"role": "tool", "tool_call_id": "call_1", "content": "file body"},
			{"role": "assistant", "content": [{"type": "text", "text": ""}], "tool_calls": [
				{"id": "call_2", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"b.go\"}"}}
			]},
			{"role": "tool", "tool_call_id": "call_2", "content": "file b"}
		]
	}`
	outBytes, err := ConvertChatRequestToResponses([]byte(req), "gpt-6.2-sol", true)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(outBytes, &out); err != nil {
		t.Fatal(err)
	}
	if str(out["instructions"]) != "sys rule" {
		t.Fatalf("expected system in instructions only, got %q", str(out["instructions"]))
	}
	rObj := mapOf(out["reasoning"])
	if rObj == nil || str(rObj["effort"]) != "xhigh" || str(rObj["summary"]) != "detailed" {
		t.Fatalf("expected nested reasoning effort+summary preserved, got %+v", out["reasoning"])
	}
	var hasDev bool
	for _, raw := range arrOf(out["input"]) {
		it := mapOf(raw)
		if str(it["type"]) == "message" && str(it["role"]) == "assistant" {
			t.Fatalf("unexpected empty assistant message before tool_calls: %+v", it)
		}
		if str(it["type"]) == "message" && str(it["role"]) == "developer" {
			hasDev = true
		}
	}
	if !hasDev {
		t.Fatalf("expected developer role preserved in input[], got %+v", out["input"])
	}
}

func TestResponsesToChatStreamingStableChunkID(t *testing.T) {
	st := NewResponsesToChatState("gpt-6.2-sol", nil)
	var sb strings.Builder
	sb.WriteString(st.ConvertEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":"hello"}`))
	sb.WriteString(st.ConvertEvent("response.output_text.delta", `{"type":"response.output_text.delta","delta":" world"}`))
	sb.WriteString(st.ConvertEvent("response.completed", `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-6.2-sol","output":[],"usage":{"input_tokens":5,"output_tokens":2}}}`))

	var firstID string
	count := 0
	for _, line := range strings.Split(sb.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") || strings.TrimSpace(line) == "data: [DONE]" {
			continue
		}
		var chunk map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk); err != nil {
			t.Fatalf("invalid chunk json %q: %v", line, err)
		}
		id := str(chunk["id"])
		if id == "" {
			t.Fatalf("missing chunk id: %s", line)
		}
		if firstID == "" {
			firstID = id
		} else if id != firstID {
			t.Fatalf("chunk id changed mid-stream: first=%q got=%q", firstID, id)
		}
		count++
	}
	if count < 3 {
		t.Fatalf("expected at least 3 chunks, got %d", count)
	}
}

func TestResponsesToChatTextRefusalEmptyArgsAndArrayToolOutput(t *testing.T) {
	req := `{
		"model": "gpt-4o",
		"input": [
			{"type":"message","role":"user","content":[{"type":"text","text":"hello"}]},
			{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"cannot do"}]},
			{"type":"function_call","call_id":"call_empty","name":"noop","arguments":""},
			{"type":"function_call_output","call_id":"call_empty","output":[{"type":"input_text","text":"tool ok"}]}
		]
	}`
	outBytes, err := ConvertResponsesRequestToChat([]byte(req), "gpt-4o", false, false)
	if err != nil {
		t.Fatalf("ConvertResponsesRequestToChat failed: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(outBytes, &out); err != nil {
		t.Fatal(err)
	}
	msgs := arrOf(out["messages"])
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages (user, assistant+tool_calls, tool), got %d: %s", len(msgs), outBytes)
	}
	if str(mapOf(msgs[0])["content"]) != "hello" {
		t.Fatalf("user text block mismatch: %+v", msgs[0])
	}
	asst := mapOf(msgs[1])
	if str(asst["content"]) != "cannot do" {
		t.Fatalf("refusal block mismatch: %+v", asst)
	}
	tcs := arrOf(asst["tool_calls"])
	if len(tcs) != 1 || str(mapOf(mapOf(tcs[0])["function"])["arguments"]) != "{}" {
		t.Fatalf("empty function_call arguments must normalize to {}, got %+v", tcs)
	}
	if str(mapOf(msgs[2])["content"]) != "tool ok" {
		t.Fatalf("array function_call_output should convert to Chat text, got %+v", msgs[2])
	}
}
