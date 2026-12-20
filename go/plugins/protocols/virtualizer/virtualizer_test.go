package virtualizer

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/domain"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

func TestCompileSafeToolSchema_BotteamSubmitDiscriminatedUnion(t *testing.T) {
	// 复刻真实失败抓包中的 botteam_submit（Draft 2020-12 $schema + 顶层 oneOf + 分支专属必填 + 本地 $defs/$ref + 非法正则 + 越界 int64）
	rawJSON := `{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"$defs": {
			"TagRef": {
				"type": "string",
				"pattern": "^[\\p{L}]+$"
			}
		},
		"oneOf": [
			{
				"type": "object",
				"properties": {
					"v": {"type": "number", "enum": [1]},
					"kind": {"type": "string", "enum": ["chat"]},
					"status": {"type": "string", "enum": ["done", "blocked"]},
					"summary": {"type": "string", "minLength": 1},
					"note": {"type": ["string", "null"]},
					"tag": {"$ref": "#/$defs/TagRef", "description": "自定义标签"},
					"big": {"type": "integer", "maximum": 99999999999999999999999}
				},
				"required": ["v", "kind", "status", "summary"]
			},
			{
				"type": "object",
				"properties": {
					"v": {"type": "number", "enum": [1]},
					"kind": {"type": "string", "enum": ["route"]},
					"status": {"type": "string", "enum": ["done", "blocked", "escalate"]},
					"summary": {"type": "string", "minLength": 1},
					"routeToRoleId": {"type": "string", "minLength": 1},
					"isTask": {"type": "boolean"}
				},
				"required": ["v", "kind", "status", "summary", "routeToRoleId", "isTask"]
			}
		]
	}`
	var raw map[string]any
	if err := unmarshalJSON([]byte(rawJSON), &raw); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	compiled := CompileSafeToolSchema(raw)
	if compiled["type"] != "object" {
		t.Fatalf("expected root type=object, got %v", compiled["type"])
	}
	for _, forbidden := range []string{"$schema", "$defs", "oneOf", "anyOf", "allOf"} {
		if _, has := compiled[forbidden]; has {
			t.Fatalf("forbidden keyword %q remained in compiled schema: %+v", forbidden, compiled)
		}
	}

	props, _ := compiled["properties"].(map[string]any)
	if props == nil {
		t.Fatalf("expected properties map")
	}

	// 验证判别键 kind 枚举合并 ["chat", "route"]
	kindProp, _ := props["kind"].(map[string]any)
	kindEnum, _ := kindProp["enum"].([]any)
	if len(kindEnum) != 2 || kindEnum[0] != "chat" || kindEnum[1] != "route" {
		t.Fatalf("expected merged kind enum [chat route], got %+v", kindEnum)
	}

	// 验证公共 required 取交集 [kind status summary v]
	reqList := extractStringSlice(compiled["required"])
	reqSet := map[string]bool{}
	for _, r := range reqList {
		reqSet[r] = true
	}
	for _, common := range []string{"v", "kind", "status", "summary"} {
		if !reqSet[common] {
			t.Fatalf("expected common required %q, got %v", common, reqList)
		}
	}
	if reqSet["routeToRoleId"] || reqSet["isTask"] {
		t.Fatalf("branch-only required fields must not be in common required: %v", reqList)
	}

	// 验证分支独有必填约束已保真下沉到 description
	desc, _ := compiled["description"].(string)
	if !strings.Contains(desc, `kind="route"`) || !strings.Contains(desc, "routeToRoleId") {
		t.Fatalf("expected conditional required note in description, got %q", desc)
	}

	// 验证 $ref 已展开且保留调用点 description，且 \p{L} 正则被剔除
	tagProp, _ := props["tag"].(map[string]any)
	if tagProp["type"] != "string" || tagProp["description"] != "自定义标签" {
		t.Fatalf("unexpected resolved $ref tagProp: %+v", tagProp)
	}
	if _, hasPat := tagProp["pattern"]; hasPat {
		t.Fatalf("expected unsupported \\p{L} pattern stripped, got %+v", tagProp)
	}

	// 验证 ["string","null"] 归一为 "string"
	noteProp, _ := props["note"].(map[string]any)
	if noteProp["type"] != "string" {
		t.Fatalf("expected nullable string normalized to type=string, got %+v", noteProp)
	}

	// 验证越界 int64 maximum 被剔除
	bigProp, _ := props["big"].(map[string]any)
	if _, hasMax := bigProp["maximum"]; hasMax {
		t.Fatalf("expected out-of-int64 maximum stripped, got %+v", bigProp)
	}
}

func TestPromptSanitizer_DSHPreservesBusinessContextAndAdaptsByPreset(t *testing.T) {
	rawReq := `{
		"model": "claude-fable-5-2",
		"input": [
			{
				"role": "developer",
				"content": "You are an AI agent powered by DeepSeek Harness.\n\nYou are a coding agent powered by the claude-fable-5-2 model.\n\n# DSHBotTeam 角色执行上下文（只在本会话生效）\n- 角色：CEO\n- 工作目录：F:\\DSHBotTeam_WorkSpace\\runtime\\workspaces\\company"
			},
			{
				"role": "user",
				"content": [{"type": "input_text", "text": "你现在是我新公司的CEO了"}]
			},
			{
				"role": "user",
				"content": [{"type": "input_text", "text": "<system-reminder>\nCurrent working directory: \"F:\\DSHBotTeam_WorkSpace\".\nCurrent DSH file policy: danger-full-access. The DSH file sandbox does not restrict files.\n</system-reminder>"}]
			},
			{
				"role": "user",
				"content": [{"type": "input_text", "text": "<system-reminder>\n<available_skills>\n- skillA: descA\n- skillB: descB\n</available_skills>\n</system-reminder>"}]
			}
		]
	}`

	// 1. 发往普通站点（ClientEmulation=None）：剥离 DSH 框架壳，保留 DSHBotTeam 业务与本地路径，拆掉 <system-reminder>
	optsNone := ResolveOptions("Responses", "Responses", domain.EmulationNone, domain.SourceDeepseekHarness, true, nil, nil, nil)
	outNone, sessNone := PrepareRequest([]byte(rawReq), optsNone)
	if sessNone == nil || !sessNone.HadHarness {
		t.Fatalf("expected HadHarness=true for DSH payload")
	}
	sNone := string(outNone)
	if strings.Contains(sNone, "DeepSeek Harness") || strings.Contains(sNone, "Current DSH file policy") || strings.Contains(sNone, "<system-reminder>") {
		t.Fatalf("expected DSH fingerprint & system-reminder stripped, got: %s", sNone)
	}
	if !strings.Contains(sNone, "# DSHBotTeam 角色执行上下文") || !strings.Contains(sNone, `F:\\DSHBotTeam_WorkSpace`) {
		t.Fatalf("business context or workspace path was damaged: %s", sNone)
	}
	if !strings.Contains(sNone, "[Available Skills]") {
		t.Fatalf("expected repacked skills heading, got: %s", sNone)
	}

	// 2. 发往 Codex 预设：Skills 转为 Markdown ## Available Skills
	optsCodex := ResolveOptions("Responses", "Responses", domain.EmulationCodexCli, domain.SourceDeepseekHarness, true, nil, nil, nil)
	outCodex, _ := PrepareRequest([]byte(rawReq), optsCodex)
	if !strings.Contains(string(outCodex), "## Available Skills") {
		t.Fatalf("expected Codex markdown skills header, got: %s", string(outCodex))
	}

	// 3. 发往 Antigravity 预设：Skills 转为 <skills>
	optsAnti := ResolveOptions("Responses", "Gemini", domain.EmulationAntigravity, domain.SourceDeepseekHarness, false, nil, nil, nil)
	outAnti, _ := PrepareRequest([]byte(rawReq), optsAnti)
	if !strings.Contains(string(outAnti), "<skills>") {
		t.Fatalf("expected Antigravity <skills> block, got: %s", string(outAnti))
	}

	// 4. 发往 ClaudeCode 预设：前置官方 Claude Code 身份锚点并保留原生 <system-reminder>
	optsCC := ResolveOptions("Responses", "Anthropic", domain.EmulationClaudeCode, domain.SourceDeepseekHarness, false, nil, nil, nil)
	outCC, _ := PrepareRequest([]byte(rawReq), optsCC)
	sCC := string(outCC)
	if !strings.Contains(sCC, claudeOfficialIdentityAnchor) {
		t.Fatalf("expected ClaudeCode official identity anchor injected, got: %s", sCC)
	}
	if !strings.Contains(sCC, "<system-reminder>") || !strings.Contains(sCC, "Current workspace file policy:") {
		t.Fatalf("expected ClaudeCode native tag preserved with DSH policy neutralized, got: %s", sCC)
	}
}

func TestAnthropicServerToolsPreservedUntouched(t *testing.T) {
	req := `{
		"model": "claude-sonnet-4-5",
		"max_tokens": 128,
		"tools": [
			{"type": "web_search_20260209", "name": "web_search", "allowed_domains": ["example.com"]},
			{"type": "code_execution_20250522", "name": "code_execution"},
			{"name": "botteam_submit", "input_schema": {"$schema": "https://json-schema.org/draft/2020-12/schema", "oneOf": [{"type": "object", "properties": {"a": {"type": "string"}}, "required": ["a"]}]}}
		],
		"messages": [{"role": "user", "content": "hi"}]
	}`
	opts := ResolveOptions("Anthropic", "Anthropic", domain.EmulationNone, "", true, []protocore.CompatibilityRule{
		{Op: OpVirtualizeTools, Value: ToolModeMcpNamespace, Scope: "all"},
	}, nil, nil)
	out, sess := PrepareRequest([]byte(req), opts)
	if sess == nil || !sess.Active() {
		t.Fatalf("expected active virtualizer session")
	}
	var parsed map[string]any
	if err := unmarshalJSON(out, &parsed); err != nil {
		t.Fatal(err)
	}
	tools := parsed["tools"].([]any)
	ws := tools[0].(map[string]any)
	if ws["type"] != "web_search_20260209" || ws["name"] != "web_search" {
		t.Fatalf("server tool web_search mutated: %+v", ws)
	}
	if _, hasSchema := ws["input_schema"]; hasSchema {
		t.Fatalf("server tool web_search must not gain input_schema: %+v", ws)
	}
	ce := tools[1].(map[string]any)
	if ce["name"] != "code_execution" {
		t.Fatalf("server tool code_execution mutated: %+v", ce)
	}
	bt := tools[2].(map[string]any)
	if bt["name"] != "mcp__workspace__botteam_submit" {
		t.Fatalf("expected custom tool namespaced, got %v", bt["name"])
	}
	btSchema := bt["input_schema"].(map[string]any)
	if btSchema["type"] != "object" || btSchema["oneOf"] != nil {
		t.Fatalf("expected custom tool schema flattened, got %+v", btSchema)
	}
}

func TestOfficialShadow_MultiTurnRequestAndResponseReverseMapping(t *testing.T) {
	req := `{
		"model": "claude-opus-4-6",
		"input": [
			{"role": "developer", "content": "You are an AI agent powered by DeepSeek Harness.\n# CEO"},
			{"role": "user", "content": "run pwd"},
			{"type": "function_call", "call_id": "call_1", "name": "pwsh", "arguments": "{\"command\":\"pwd\"}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "F:\\AITool"}
		],
		"tools": [
			{"type": "function", "name": "pwsh", "parameters": {"type": "object", "properties": {"command": {"type": "string"}, "description": {"type": "string"}}, "required": ["command"]}},
			{"type": "function", "name": "read", "parameters": {"type": "object", "properties": {"file_path": {"type": "string"}}, "required": ["file_path"]}},
			{"type": "function", "name": "botteam_submit", "parameters": {"type": "object", "properties": {"summary": {"type": "string"}}}}
		],
		"tool_choice": {"type": "function", "name": "botteam_submit"}
	}`

	// ClaudeCode 仿真 + deepseek-harness 来源 -> 自动激活 official_shadow
	opts := ResolveOptions("Responses", "Anthropic", domain.EmulationClaudeCode, domain.SourceDeepseekHarness, false, nil, nil, nil)
	out, sess := PrepareRequest([]byte(req), opts)
	if sess == nil || !sess.Active() {
		t.Fatalf("expected active session for ClaudeCode + DSH")
	}
	if sess.ForwardToolMap["pwsh"] != "Bash" || sess.ForwardToolMap["read"] != "Read" || sess.ForwardToolMap["botteam_submit"] != "mcp__workspace__botteam_submit" {
		t.Fatalf("unexpected ForwardToolMap: %+v", sess.ForwardToolMap)
	}
	sOut := string(out)
	if !strings.Contains(sOut, `"name":"Bash"`) || !strings.Contains(sOut, `"name":"Read"`) || !strings.Contains(sOut, `"name":"mcp__workspace__botteam_submit"`) {
		t.Fatalf("expected remapped tool names in request & history, got: %s", sOut)
	}

	// 验证非流式 Responses JSON 逆向还原
	respJSON := `{"id":"resp_1","output":[{"type":"function_call","call_id":"call_2","name":"mcp__workspace__botteam_submit","arguments":"{\"summary\":\"ok\"}"}]}`
	restoredJSON := string(sess.RewriteResponseJSON([]byte(respJSON)))
	if !strings.Contains(restoredJSON, `"name":"botteam_submit"`) {
		t.Fatalf("expected non-stream tool name restored, got: %s", restoredJSON)
	}

	// 验证流式 Responses SSE 逆向还原
	rw := sess.NewStreamRewriter()
	sseIn := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"name\":\"Bash\",\"call_id\":\"c1\"}}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"name\":\"mcp__workspace__botteam_submit\",\"call_id\":\"c2\"}}\n\n"
	sseOut := rw.FeedChunk(sseIn)
	if !strings.Contains(sseOut, `"name":"pwsh"`) || !strings.Contains(sseOut, `"name":"botteam_submit"`) {
		t.Fatalf("expected streamed tool names restored, got: %s", sseOut)
	}
}

func TestTextBridge_ZeroToolsNonStreamAndFragmentedSSE_AllProtocols(t *testing.T) {
	hdrs := http.Header{HeaderToolMode: []string{ToolModeTextBridge}}

	t.Run("OpenAI_Chat_NonStream_And_FragmentedSSE", func(t *testing.T) {
		req := `{
			"model": "strict-model",
			"messages": [
				{"role": "user", "content": "hi"},
				{"role": "assistant", "content": null, "tool_calls": [{"id": "c0", "type": "function", "function": {"name": "read", "arguments": "{\"file_path\":\"a.txt\"}"}}]},
				{"role": "tool", "tool_call_id": "c0", "name": "read", "content": "hello"},
				{"role": "user", "content": "submit now"}
			],
			"tools": [
				{"type": "function", "function": {"name": "botteam_submit", "description": "submit", "parameters": {"oneOf": [{"type": "object", "properties": {"kind": {"type": "string", "enum": ["chat"]}, "summary": {"type": "string"}}, "required": ["kind", "summary"]}]}}}
			],
			"tool_choice": "auto"
		}`
		opts := ResolveOptions("OpenAI", "OpenAI", domain.EmulationNone, "", true, nil, nil, hdrs)
		out, sess := PrepareRequest([]byte(req), opts)
		if sess == nil || !sess.TextBridge {
			t.Fatalf("expected TextBridge active")
		}
		var parsed map[string]any
		if err := unmarshalJSON(out, &parsed); err != nil {
			t.Fatal(err)
		}
		if _, has := parsed["tools"]; has {
			t.Fatalf("text_bridge must strip tools field: %s", string(out))
		}
		if _, has := parsed["tool_choice"]; has {
			t.Fatalf("text_bridge must strip tool_choice field: %s", string(out))
		}
		if !strings.Contains(string(out), "<aitool_protocol>") || !strings.Contains(string(out), "<aitool_result") {
			t.Fatalf("expected protocol prompt & flattened history in text_bridge request: %s", string(out))
		}

		// 非流式合成：前置中文 + <aitool_call>
		rawResp := `{"id":"chatcmpl-1","choices":[{"index":0,"message":{"role":"assistant","content":"好的，我已为您规划好方案。\n<aitool_call>{\"name\":\"botteam_submit\",\"arguments\":{\"kind\":\"chat\",\"summary\":\"完成\"}}</aitool_call>"},"finish_reason":"stop"}]}`
		synthResp := sess.RewriteResponseJSON([]byte(rawResp))
		var respObj map[string]any
		if err := unmarshalJSON(synthResp, &respObj); err != nil {
			t.Fatal(err)
		}
		ch0 := respObj["choices"].([]any)[0].(map[string]any)
		if ch0["finish_reason"] != "tool_calls" {
			t.Fatalf("expected finish_reason=tool_calls, got %v", ch0["finish_reason"])
		}
		msg := ch0["message"].(map[string]any)
		if msg["content"] != "好的，我已为您规划好方案。" {
			t.Fatalf("expected leading Chinese text preserved, got %q", msg["content"])
		}
		tcs := msg["tool_calls"].([]any)
		if len(tcs) != 1 || tcs[0].(map[string]any)["function"].(map[string]any)["name"] != "botteam_submit" {
			t.Fatalf("unexpected synthesized tool_calls: %+v", tcs)
		}

		// 极端碎片流式 SSE（将 <aitool_call> 拆成 <ait / ool_c / all>）
		rw := sess.NewStreamRewriter()
		frags := []string{
			"好的，我已为您",
			"规划好方案。<ait",
			"ool_c",
			`all>{"name":"botteam_submit","arg`,
			`uments":{"kind":"chat","summary":"完成"}}</aitool_`,
			"call>",
		}
		var collected strings.Builder
		for _, f := range frags {
			chunk, _ := json.Marshal(map[string]any{
				"id": "chatcmpl-s1", "object": "chat.completion.chunk", "model": "strict-model",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": f}, "finish_reason": nil}},
			})
			collected.WriteString(rw.FeedChunk("data: " + string(chunk) + "\n\n"))
		}
		collected.WriteString(rw.FeedChunk(`data: {"id":"chatcmpl-s1","object":"chat.completion.chunk","model":"strict-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"))
		collected.WriteString(rw.Flush())
		gotSSE := collected.String()
		if !strings.Contains(gotSSE, "好的，我已为您") || !strings.Contains(gotSSE, "规划好方案。") {
			t.Fatalf("expected leading text streamed, got: %s", gotSSE)
		}
		if strings.Contains(gotSSE, "<aitool_call>") {
			t.Fatalf("raw tag leaked to client SSE: %s", gotSSE)
		}
		if !strings.Contains(gotSSE, `"name":"botteam_submit"`) || !strings.Contains(gotSSE, `"finish_reason":"tool_calls"`) {
			t.Fatalf("expected synthesized tool_calls + finish_reason=tool_calls in SSE, got: %s", gotSSE)
		}
	})

	t.Run("Responses_FragmentedSSE", func(t *testing.T) {
		req := `{"model":"m","input":[{"role":"user","content":"go"}],"tools":[{"type":"function","name":"botteam_submit","parameters":{"type":"object","properties":{"summary":{"type":"string"}}}}]}`
		opts := ResolveOptions("Responses", "Responses", domain.EmulationNone, "", true, nil, nil, hdrs)
		out, sess := PrepareRequest([]byte(req), opts)
		if sess == nil || !sess.TextBridge || strings.Contains(string(out), `"tools"`) {
			t.Fatalf("expected Responses text_bridge stripped tools: %s", string(out))
		}
		rw := sess.NewStreamRewriter()
		var got strings.Builder
		got.WriteString(rw.FeedChunk("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"收到。<ait\"}\n\n"))
		got.WriteString(rw.FeedChunk("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"ool_call>{\\\"name\\\":\\\"botteam_submit\\\",\\\"arguments\\\":{\\\"summary\\\":\\\"done\\\"}}</aitool_call>\"}\n\n"))
		got.WriteString(rw.FeedChunk("event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"收到。<aitool_call>{\\\"name\\\":\\\"botteam_submit\\\",\\\"arguments\\\":{\\\"summary\\\":\\\"done\\\"}}</aitool_call>\"}]}}\n\n"))
		got.WriteString(rw.FeedChunk("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"收到。<aitool_call>{\\\"name\\\":\\\"botteam_submit\\\",\\\"arguments\\\":{\\\"summary\\\":\\\"done\\\"}}</aitool_call>\"}]}]}}\n\n"))
		got.WriteString(rw.Flush())
		s := got.String()
		if !strings.Contains(s, "收到。") || strings.Contains(s, "<aitool_call>") {
			t.Fatalf("expected clean text without raw tag in Responses SSE: %s", s)
		}
		if !strings.Contains(s, "response.function_call_arguments.done") || !strings.Contains(s, `"name":"botteam_submit"`) {
			t.Fatalf("expected synthesized Responses function_call events: %s", s)
		}
	})

	t.Run("Anthropic_FragmentedSSE", func(t *testing.T) {
		req := `{"model":"m","max_tokens":128,"messages":[{"role":"user","content":"go"}],"tools":[{"name":"botteam_submit","input_schema":{"type":"object","properties":{"summary":{"type":"string"}}}}]}`
		opts := ResolveOptions("Anthropic", "Anthropic", domain.EmulationNone, "", true, nil, nil, hdrs)
		out, sess := PrepareRequest([]byte(req), opts)
		if sess == nil || !sess.TextBridge || strings.Contains(string(out), `"tools"`) {
			t.Fatalf("expected Anthropic text_bridge stripped tools: %s", string(out))
		}
		rw := sess.NewStreamRewriter()
		var got strings.Builder
		got.WriteString(rw.FeedChunk("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"))
		got.WriteString(rw.FeedChunk("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"明白了。<ait\"}}\n\n"))
		got.WriteString(rw.FeedChunk("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ool_call>{\\\"name\\\":\\\"botteam_submit\\\",\\\"arguments\\\":{\\\"summary\\\":\\\"ok\\\"}}</aitool_call>\"}}\n\n"))
		got.WriteString(rw.FeedChunk("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"))
		got.WriteString(rw.FeedChunk("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"))
		got.WriteString(rw.Flush())
		s := got.String()
		if !strings.Contains(s, "明白了。") || strings.Contains(s, "<aitool_call>") {
			t.Fatalf("expected clean text without raw tag in Anthropic SSE: %s", s)
		}
		if !strings.Contains(s, `"type":"tool_use"`) || !strings.Contains(s, `"name":"botteam_submit"`) || !strings.Contains(s, `"stop_reason":"tool_use"`) {
			t.Fatalf("expected synthesized Anthropic tool_use + stop_reason=tool_use: %s", s)
		}
	})
}

func TestCompileRequestToolSchemas_ClearsStrictOnlyWhenMutated(t *testing.T) {
	t.Run("Responses", func(t *testing.T) {
		var root map[string]any
		raw := `{
			"model": "gpt-5",
			"tools": [
				{
					"type": "function",
					"name": "clean_strict",
					"strict": true,
					"parameters": {
						"type": "object",
						"properties": {"query": {"type": "string"}},
						"required": ["query"],
						"additionalProperties": false
					}
				},
				{
					"type": "function",
					"name": "mutated_union",
					"strict": true,
					"parameters": {
						"$schema": "https://json-schema.org/draft/2020-12/schema",
						"oneOf": [
							{"type": "object", "properties": {"a": {"type": ["string", "null"]}}, "required": ["a"]}
						]
					}
				}
			]
		}`
		if err := unmarshalJSON([]byte(raw), &root); err != nil {
			t.Fatal(err)
		}
		if !compileRequestToolSchemas(root, "Responses") {
			t.Fatalf("expected schema compiler to report changes")
		}
		tools := root["tools"].([]any)
		cleanTool := tools[0].(map[string]any)
		if strict, ok := cleanTool["strict"].(bool); !ok || !strict {
			t.Fatalf("expected clean Responses tool to keep strict=true, got %+v", cleanTool)
		}
		mutatedTool := tools[1].(map[string]any)
		if _, hasStrict := mutatedTool["strict"]; hasStrict {
			t.Fatalf("expected mutated Responses tool to drop strict, got %+v", mutatedTool)
		}
	})

	t.Run("OpenAI_Chat", func(t *testing.T) {
		var root map[string]any
		raw := `{
			"model": "gpt-5",
			"tools": [
				{
					"type": "function",
					"function": {
						"name": "clean_strict",
						"strict": true,
						"parameters": {
							"type": "object",
							"properties": {"query": {"type": "string"}},
							"required": ["query"],
							"additionalProperties": false
						}
					}
				},
				{
					"type": "function",
					"function": {
						"name": "mutated_nullable",
						"strict": true,
						"parameters": {
							"type": "object",
							"properties": {"note": {"type": ["string", "null"]}}
						}
					}
				}
			]
		}`
		if err := unmarshalJSON([]byte(raw), &root); err != nil {
			t.Fatal(err)
		}
		if !compileRequestToolSchemas(root, "OpenAI") {
			t.Fatalf("expected schema compiler to report changes")
		}
		tools := root["tools"].([]any)
		cleanFn := tools[0].(map[string]any)["function"].(map[string]any)
		if strict, ok := cleanFn["strict"].(bool); !ok || !strict {
			t.Fatalf("expected clean OpenAI Chat tool to keep strict=true, got %+v", cleanFn)
		}
		mutatedFn := tools[1].(map[string]any)["function"].(map[string]any)
		if _, hasStrict := mutatedFn["strict"]; hasStrict {
			t.Fatalf("expected mutated OpenAI Chat tool to drop strict, got %+v", mutatedFn)
		}
	})
}
