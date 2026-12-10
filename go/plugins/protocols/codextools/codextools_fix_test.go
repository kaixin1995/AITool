package codextools_test

import (
	"encoding/json"
	"testing"

	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

func TestCodexLitePreservesParallelToolCallsAndAdditionalTools(t *testing.T) {
	raw := `{
		"model": "gpt-6.2-sol",
		"parallel_tool_calls": false,
		"input": [
			{
				"type": "additional_tools",
				"tools": [
					{
						"type": "namespace",
						"name": "code_mode",
						"tools": [
							{"type": "custom", "name": "exec"},
							{"type": "web_search_preview"}
						]
					}
				]
			},
			{"type": "message", "role": "user", "content": [{"type": "input_text", "text": "hi"}]}
		]
	}`

	got, err := core.PrepareRequestBodyE(&core.TransformRequestInput{
		ClientProtocol:     "Responses",
		TargetProtocol:     "Responses",
		RequestBody:        []byte(raw),
		TargetModelName:    "gpt-6.2-sol",
		TargetBaseURL:      "https://chatgpt.com/backend-api/codex",
		IsPassthrough:      true,
		CodexResponsesLite: true,
	})
	if err != nil {
		t.Fatalf("PrepareRequestBodyE failed: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, got)
	}
	ptc, ok := parsed["parallel_tool_calls"].(bool)
	if !ok || ptc {
		t.Fatalf("expected parallel_tool_calls=false to be preserved, got %#v (%s)", parsed["parallel_tool_calls"], got)
	}

	// 验证 additional_tools -> namespace 下的 web_search_preview 也被归一为 web_search。
	inp, _ := parsed["input"].([]any)
	at, _ := inp[0].(map[string]any)
	atTools, _ := at["tools"].([]any)
	ns, _ := atTools[0].(map[string]any)
	nsTools, _ := ns["tools"].([]any)
	ws, _ := nsTools[1].(map[string]any)
	if ws["type"] != "web_search" {
		t.Fatalf("expected nested web_search_preview normalized to web_search, got %#v", ws["type"])
	}
}

func TestCodexStringInputNormalizedToList(t *testing.T) {
	raw := `{"model":"gpt-6.1-sol","input":"你好，帮我测试一下"}`

	got, err := core.PrepareRequestBodyE(&core.TransformRequestInput{
		ClientProtocol:  "Responses",
		TargetProtocol:  "Responses",
		RequestBody:     []byte(raw),
		TargetModelName: "gpt-6.1-sol",
		TargetBaseURL:   "https://chatgpt.com/backend-api/codex",
		IsPassthrough:   true,
	})
	if err != nil {
		t.Fatalf("PrepareRequestBodyE failed: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, got)
	}
	inp, ok := parsed["input"].([]any)
	if !ok || len(inp) != 1 {
		t.Fatalf("expected string input normalized to 1-element list, got %#v (%s)", parsed["input"], got)
	}
	msg, _ := inp[0].(map[string]any)
	if msg["type"] != "message" || msg["role"] != "user" {
		t.Fatalf("unexpected wrapped message: %#v", msg)
	}
	content, _ := msg["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("unexpected wrapped content: %#v", content)
	}
	part, _ := content[0].(map[string]any)
	if part["type"] != "input_text" || part["text"] != "你好，帮我测试一下" {
		t.Fatalf("unexpected input_text part: %#v", part)
	}
}

func TestCodexResponsesLiteHeaderEnforcesParallelToolCallsFalse(t *testing.T) {
	// 即便请求没有任何 tools / additional_tools，只要携带 Lite 头，也必须保证 parallel_tool_calls=false。
	raw := `{"model":"gpt-6.2-sol","input":"ping","parallel_tool_calls":true}`
	got, err := core.PrepareRequestBodyE(&core.TransformRequestInput{
		ClientProtocol:     "Responses",
		TargetProtocol:     "Responses",
		RequestBody:        []byte(raw),
		TargetModelName:    "gpt-6.2-sol",
		TargetBaseURL:      "https://chatgpt.com/backend-api/codex",
		IsPassthrough:      true,
		CodexResponsesLite: true,
	})
	if err != nil {
		t.Fatalf("PrepareRequestBodyE failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	ptc, ok := parsed["parallel_tool_calls"].(bool)
	if !ok || ptc {
		t.Fatalf("expected Lite mode to enforce parallel_tool_calls=false, got %#v", parsed["parallel_tool_calls"])
	}

	// 非 Lite 模式且完全没有工具时，parallel_tool_calls=true 仍会被剔除，parallel_tool_calls=false 保留。
	gotTrue, _ := core.PrepareRequestBodyE(&core.TransformRequestInput{
		ClientProtocol:  "Responses",
		TargetProtocol:  "Responses",
		RequestBody:     []byte(`{"model":"gpt-6.2-sol","input":"ping","parallel_tool_calls":true}`),
		TargetModelName: "gpt-6.2-sol",
		TargetBaseURL:   "https://chatgpt.com/backend-api/codex",
		IsPassthrough:   true,
	})
	var parsedTrue map[string]any
	_ = json.Unmarshal(gotTrue, &parsedTrue)
	if _, exists := parsedTrue["parallel_tool_calls"]; exists {
		t.Fatalf("expected parallel_tool_calls=true without tools to be deleted, got %#v", parsedTrue["parallel_tool_calls"])
	}

	gotFalse, _ := core.PrepareRequestBodyE(&core.TransformRequestInput{
		ClientProtocol:  "Responses",
		TargetProtocol:  "Responses",
		RequestBody:     []byte(`{"model":"gpt-6.2-sol","input":"ping","parallel_tool_calls":false}`),
		TargetModelName: "gpt-6.2-sol",
		TargetBaseURL:   "https://chatgpt.com/backend-api/codex",
		IsPassthrough:   true,
	})
	var parsedFalse map[string]any
	_ = json.Unmarshal(gotFalse, &parsedFalse)
	if v, ok := parsedFalse["parallel_tool_calls"].(bool); !ok || v {
		t.Fatalf("expected explicit parallel_tool_calls=false to be preserved, got %#v", parsedFalse["parallel_tool_calls"])
	}
}

func TestCodexClampsUltraReasoningEffortToMax(t *testing.T) {
	// 1. 客户端请求体自带 reasoning.effort="ultra" 发往 Codex 上游时必须钳制为 "max"。
	gotCodex, err := core.PrepareRequestBodyE(&core.TransformRequestInput{
		ClientProtocol:  "Responses",
		TargetProtocol:  "Responses",
		RequestBody:     []byte(`{"model":"gpt-5.4","input":"hi","reasoning":{"effort":"ultra","summary":"auto"}}`),
		TargetModelName: "gpt-5.4",
		TargetBaseURL:   "https://chatgpt.com/backend-api/codex",
		IsPassthrough:   true,
	})
	if err != nil {
		t.Fatalf("PrepareRequestBodyE failed: %v", err)
	}
	var parsedCodex map[string]any
	if err := json.Unmarshal(gotCodex, &parsedCodex); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, gotCodex)
	}
	rCodex, _ := parsedCodex["reasoning"].(map[string]any)
	if rCodex == nil || rCodex["effort"] != "max" || rCodex["summary"] != "auto" {
		t.Fatalf("expected Codex reasoning.effort clamped to max preserving summary, got %#v", parsedCodex["reasoning"])
	}

	// 2. 路由/模型覆盖 OverrideReasoningEffort="ultra" 发往 Codex 时同样钳制为 "max"。
	gotOverride, err := core.PrepareRequestBodyE(&core.TransformRequestInput{
		ClientProtocol:        "Responses",
		TargetProtocol:        "Responses",
		RequestBody:           []byte(`{"model":"gpt-5.4","input":"hi"}`),
		TargetModelName:       "gpt-5.4",
		TargetBaseURL:         "https://chatgpt.com/backend-api/codex",
		OverrideReasoningEffort: "ultra",
		IsPassthrough:         true,
	})
	if err != nil {
		t.Fatalf("PrepareRequestBodyE override failed: %v", err)
	}
	var parsedOverride map[string]any
	_ = json.Unmarshal(gotOverride, &parsedOverride)
	rOv, _ := parsedOverride["reasoning"].(map[string]any)
	if rOv == nil || rOv["effort"] != "max" {
		t.Fatalf("expected Codex override ultra clamped to max, got %#v", parsedOverride["reasoning"])
	}

	// 3. 非 Codex 的普通 OpenAI Responses 目标保留 "ultra" 透传。
	gotNonCodex, err := core.PrepareRequestBodyE(&core.TransformRequestInput{
		ClientProtocol:  "Responses",
		TargetProtocol:  "Responses",
		RequestBody:     []byte(`{"model":"gpt-5.4","input":"hi","reasoning":{"effort":"ultra"}}`),
		TargetModelName: "gpt-5.4",
		TargetBaseURL:   "https://api.openai.com/v1",
		IsPassthrough:   true,
	})
	if err != nil {
		t.Fatalf("PrepareRequestBodyE non-codex failed: %v", err)
	}
	var parsedNonCodex map[string]any
	_ = json.Unmarshal(gotNonCodex, &parsedNonCodex)
	rNon, _ := parsedNonCodex["reasoning"].(map[string]any)
	if rNon == nil || rNon["effort"] != "ultra" {
		t.Fatalf("expected non-Codex Responses target to keep ultra passthrough, got %#v", parsedNonCodex["reasoning"])
	}
}
