package a2r

import (
	"encoding/json"
	"testing"
)

func TestResponsesToAnthropicEffortNormalizationAndNone(t *testing.T) {
	// 1. reasoning.effort="none" must NOT enable thinking or emit output_config.
	noneReq := `{"model":"claude","input":"hi","temperature":0.5,"reasoning":{"effort":"none"}}`
	noneOut, err := ResponsesToAnthropic([]byte(noneReq), "claude", false)
	if err != nil {
		t.Fatal(err)
	}
	var mNone map[string]any
	if err := json.Unmarshal(noneOut, &mNone); err != nil {
		t.Fatal(err)
	}
	if _, has := mNone["thinking"]; has {
		t.Fatalf("effort=none must not inject thinking: %s", noneOut)
	}
	if _, has := mNone["output_config"]; has {
		t.Fatalf("effort=none must not inject output_config: %s", noneOut)
	}

	// 2. reasoning.effort="xhigh" maps to output_config.effort="max", enables thinking, and strips temperature/top_p.
	xhighReq := `{"model":"claude","input":"deep","max_output_tokens":16384,"temperature":0.7,"top_p":0.9,"reasoning":{"effort":"xhigh"}}`
	xhighOut, err := ResponsesToAnthropic([]byte(xhighReq), "claude", false)
	if err != nil {
		t.Fatal(err)
	}
	var mX map[string]any
	if err := json.Unmarshal(xhighOut, &mX); err != nil {
		t.Fatal(err)
	}
	oc, _ := mX["output_config"].(map[string]any)
	if oc == nil || oc["effort"] != "max" {
		t.Fatalf("expected output_config.effort=max, got %+v", mX["output_config"])
	}
	if _, has := mX["temperature"]; has {
		t.Fatalf("expected temperature stripped when thinking enabled: %s", xhighOut)
	}
	if _, has := mX["top_p"]; has {
		t.Fatalf("expected top_p stripped when thinking enabled: %s", xhighOut)
	}

	// 3. reasoning.effort="ultra" maps to output_config.effort="max" and budget_tokens=16384 (never raw "ultra").
	ultraReq := `{"model":"claude","input":"deepest","max_output_tokens":32768,"reasoning":{"effort":"ultra"}}`
	ultraOut, err := ResponsesToAnthropic([]byte(ultraReq), "claude", false)
	if err != nil {
		t.Fatal(err)
	}
	var mU map[string]any
	if err := json.Unmarshal(ultraOut, &mU); err != nil {
		t.Fatal(err)
	}
	ocU, _ := mU["output_config"].(map[string]any)
	thU, _ := mU["thinking"].(map[string]any)
	if ocU == nil || ocU["effort"] != "max" {
		t.Fatalf("expected ultra mapped to output_config.effort=max, got %+v", mU["output_config"])
	}
	if thU == nil || int(thU["budget_tokens"].(float64)) != 16384 {
		t.Fatalf("expected ultra mapped to budget_tokens=16384, got %+v", mU["thinking"])
	}
}

func TestResponsesToAnthropicMultiTurnToolAndThinkingPreservation(t *testing.T) {
	enc1 := encodeAnthropicThinkingBridge("first thought", "sig_1")
	enc2 := encodeAnthropicRedactedThinking(map[string]any{"type": "redacted_thinking", "data": "opaque_2"})
	req := map[string]any{
		"model": "claude-opus-5-5",
		"input": []any{
			map[string]any{"role": "user", "content": "turn 1"},
			map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{}, "encrypted_content": enc1},
			map[string]any{"type": "reasoning", "id": "rs_2", "summary": []any{}, "encrypted_content": enc2},
			map[string]any{"type": "message", "id": "msg_1", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "calling"}}},
			map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call.a|b", "name": "ping", "arguments": ""},
			map[string]any{"type": "function_call", "id": "fc_2", "call_id": "call.c|d", "name": "pong", "arguments": "null"},
			map[string]any{"type": "function_call_output", "call_id": "call.a|b", "output": "ok1"},
			map[string]any{"type": "function_call_output", "call_id": "call.c|d", "output": "ok2"},
		},
	}
	raw, _ := json.Marshal(req)
	out, err := ResponsesToAnthropic(raw, "claude-opus-5-5", true)
	if err != nil {
		t.Fatalf("ResponsesToAnthropic failed: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	msgs, _ := doc["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages (user, assistant, user tool_results), got %d: %s", len(msgs), out)
	}
	asst := msgs[1].(map[string]any)
	blocks := asst["content"].([]any)
	if len(blocks) != 5 {
		t.Fatalf("expected 5 assistant blocks (thinking, redacted_thinking, text, 2 tool_use), got %d: %s", len(blocks), out)
	}
	// 多段 thinking 保持原始顺序（不能反转）
	b0 := blocks[0].(map[string]any)
	b1 := blocks[1].(map[string]any)
	if b0["type"] != "thinking" || b0["thinking"] != "first thought" || b0["signature"] != "sig_1" {
		t.Fatalf("first block must be thinking sig_1: %+v", b0)
	}
	if b1["type"] != "redacted_thinking" || b1["data"] != "opaque_2" {
		t.Fatalf("second block must be redacted_thinking opaque_2: %+v", b1)
	}
	// 空参数与 null 参数均归一化为 JSON object {}，且 call_id 对称消毒匹配
	tu1 := blocks[3].(map[string]any)
	tu2 := blocks[4].(map[string]any)
	if _, ok := tu1["input"].(map[string]any); !ok {
		t.Fatalf("empty function_call arguments must become JSON object, got %T (%v)", tu1["input"], tu1["input"])
	}
	if _, ok := tu2["input"].(map[string]any); !ok {
		t.Fatalf("null function_call arguments must become JSON object, got %T (%v)", tu2["input"], tu2["input"])
	}
	if tu1["id"] != "call_a_b" || tu2["id"] != "call_c_d" {
		t.Fatalf("tool_use ids not sanitized as expected: %v / %v", tu1["id"], tu2["id"])
	}
	user2Blocks := msgs[2].(map[string]any)["content"].([]any)
	if user2Blocks[0].(map[string]any)["tool_use_id"] != "call_a_b" || user2Blocks[1].(map[string]any)["tool_use_id"] != "call_c_d" {
		t.Fatalf("tool_result tool_use_id must symmetrically match sanitized tool_use.id: %+v", user2Blocks)
	}
}

func TestAnthropicStreamToResponsesMultiThinkingAndInlineToolInput(t *testing.T) {
	st := NewChatToResponsesStreamState()
	st.Model = "claude-opus-5-5"
	events := [][2]string{
		{"message_start", `{"type":"message_start","message":{"model":"claude-opus-5-5","usage":{"input_tokens":10}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"thought A"}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sigA"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"thought B"}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"sigB"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":1}`},
		{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"ping","input":{"x":1}}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":2}`},
		{"content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_2","name":"noop","input":{}}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"   "}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":3}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`},
		{"message_stop", `{"type":"message_stop"}`},
	}
	var combined string
	for _, ev := range events {
		combined += ConvertAnthropicStreamChunkToResponses(ev[0], ev[1], st)
	}
	if !st.Done || st.ConversionFailed {
		t.Fatalf("stream conversion failed: done=%v failed=%v", st.Done, st.ConversionFailed)
	}
	// 检查两个独立 reasoning 块分别保存各自签名，不混拼
	if len(st.CompletedItems) != 4 {
		t.Fatalf("expected 4 completed items (2 reasoning + 2 function_call), got %d: %+v", len(st.CompletedItems), st.CompletedItems)
	}
	t0, sig0, ok0 := tryDecodeAnthropicThinkingBridge(str(st.CompletedItems[0]["encrypted_content"]))
	t1, sig1, ok1 := tryDecodeAnthropicThinkingBridge(str(st.CompletedItems[1]["encrypted_content"]))
	if !ok0 || t0 != "thought A" || sig0 == nil || *sig0 != "sigA" {
		t.Fatalf("reasoning[0] mismatch: ok=%v t=%q sig=%v", ok0, t0, sig0)
	}
	if !ok1 || t1 != "thought B" || sig1 == nil || *sig1 != "sigB" {
		t.Fatalf("reasoning[1] mismatch: ok=%v t=%q sig=%v", ok1, t1, sig1)
	}
	// 内联 tool_use input 保留；空白参数归一化为 {}
	if str(st.CompletedItems[2]["arguments"]) != `{"x":1}` {
		t.Fatalf("inline tool input lost: %+v", st.CompletedItems[2])
	}
	if str(st.CompletedItems[3]["arguments"]) != `{}` {
		t.Fatalf("whitespace tool arguments should normalize to {}, got %q", str(st.CompletedItems[3]["arguments"]))
	}
	_ = combined
}
