package workbuddy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestWorkBuddyChatAdapterRewrite(t *testing.T) {
	in := `{"model":"deepseek","max_completion_tokens":2048,"messages":[{"role":"system","content":"x-anthropic-billing-header: foo\n"},{"role":"developer","content":"You are Claude Code, Anthropic’s official CLI for Claude. Codex CLI is an open source project led by OpenAI."},{"role":"user","content":"You are an AI agent powered by DeepSeek Harness."}]}`
	out := string(Rewrite([]byte(in)))

	var root map[string]any
	if err := json.Unmarshal([]byte(out), &root); err != nil {
		t.Fatal(err)
	}
	if _, hasOld := root["max_completion_tokens"]; hasOld || root["max_tokens"] != float64(2048) {
		t.Fatalf("expected max_completion_tokens normalized to max_tokens: %s", out)
	}
	msgs := root["messages"].([]any)
	first := msgs[0].(map[string]any)
	if first["role"] != "system" {
		t.Fatalf("expected leading system message, got %+v", first)
	}
	content := first["content"].(string)
	if strings.Contains(content, "official CLI") || !strings.Contains(content, "Anthropic's CLI for Claude") {
		t.Fatalf("Claude phrase not normalized: %s", content)
	}
	if !strings.Contains(content, "The Codex CLI is an open source project led by OpenAI.") {
		t.Fatalf("Codex opening not normalized: %s", content)
	}
	userMsg := msgs[1].(map[string]any)["content"].(string)
	if userMsg != "You are an AI agent, powered by DeepSeek Harness." {
		t.Fatalf("expected comma-paused DeepSeek Harness phrase, got %q", userMsg)
	}
	// 幂等验证
	second := Rewrite([]byte(out))
	if string(second) != out {
		t.Fatalf("expected idempotent rewrite:\nfirst:  %s\nsecond: %s", out, string(second))
	}

	// 无 system 时补默认系统提示
	noSys := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	withSys := string(Rewrite([]byte(noSys)))
	if !strings.Contains(withSys, `"content":"You are a helpful assistant."`) {
		t.Fatalf("expected default leading system prompt: %s", withSys)
	}
}

func TestWorkBuddyPrepareRequestFullParity(t *testing.T) {
	raw := `{
		"model": "kimi-k3.1-pro",
		"messages": [
			{"role": "system", "content": "DeepSeek Harness runs in /root/DSH/work with DSH_HOME and DSH helps users."},
			{"role": "user", "content": "hello world"},
			{"role": "assistant", "content": "", "reasoning_content": "let me think", "tool_calls": [{"id": "c1", "type": "function", "function": {"name": "mcp.fs/read", "arguments": "{}"}}]},
			{"role": "tool", "tool_call_id": "c1", "name": "mcp.fs/read", "content": "DSH raw output"}
		],
		"tools": [{
			"type": "function",
			"function": {
				"name": "mcp.fs/read",
				"description": "Use DeepSeek Harness to read files",
				"parameters": {
					"oneOf": [{"properties": {"a": {"type": "String", "pattern": "^[^\\uD800-\\uDFFF]*$"}}}, {"properties": {"b": {"enum": ["x", 1]}}}],
					"required": "a",
					"properties": {
						"tuple": {"type": "array", "items": [{"type": "string"}, {"type": "integer"}], "additionalItems": false},
						"flag": true,
						"bad": {"type": "any", "pattern": "a\\0b"}
					}
				}
			}
		}],
		"tool_choice": {"type": "function", "function": {"name": "mcp.fs/read"}}
	}`

	hdrs := http.Header{"X-User-Id": []string{"uid-42"}}
	prep := PrepareRequest([]byte(raw), RequestOptions{
		IsGlobal:            true,
		HideDeepSeekHarness: true,
		Headers:             hdrs,
	})
	if !prep.IsChatRequest {
		t.Fatal("expected IsChatRequest=true")
	}
	if prep.ToolNameMap["mcp_fs_read"] != "mcp.fs/read" {
		t.Fatalf("expected reverse tool map mcp_fs_read->mcp.fs/read, got %+v", prep.ToolNameMap)
	}

	var root map[string]any
	if err := json.Unmarshal(prep.Body, &root); err != nil {
		t.Fatal(err)
	}
	// tool_choice 规整为字符串且使用净化后的工具名
	if root["tool_choice"] != "mcp_fs_read" {
		t.Fatalf("expected tool_choice=mcp_fs_read, got %#v", root["tool_choice"])
	}
	msgs := root["messages"].([]any)
	sysText := msgs[0].(map[string]any)["content"].(string)
	if !strings.Contains(sysText, "/root/DSH/work") || !strings.Contains(sysText, "DSH_HOME") {
		t.Fatalf("paths/identifiers must be preserved by hideDsh: %q", sysText)
	}
	if strings.Contains(sysText, "DeepSeek Harness") || strings.Contains(sysText, "and DSH helps") {
		t.Fatalf("prose DeepSeek Harness / DSH should be hidden: %q", sysText)
	}
	// tool result 不得被 hideDsh 篡改
	if msgs[3].(map[string]any)["content"] != "DSH raw output" {
		t.Fatalf("tool result must not be modified: %+v", msgs[3])
	}
	// assistant reasoning_content -> reasoning + kimi-k3.1-pro content:" "
	asst := msgs[2].(map[string]any)
	if asst["reasoning"] != "let me think" {
		t.Fatalf("expected reasoning=let me think, got %+v", asst)
	}
	if _, hasOld := asst["reasoning_content"]; hasOld {
		t.Fatal("reasoning_content should be deleted after moving to reasoning")
	}
	if asst["content"] != " " {
		t.Fatalf("expected kimi-k3.1-pro call-only assistant content to be single space, got %#v", asst["content"])
	}
	// extra_vars.growthEvent + initiator
	evars, ok := root["extra_vars"].(map[string]any)
	if !ok || evars["initiator"] != "user" || !strings.Contains(evars["growthEvent"].(string), `"chat_request_send"`) {
		t.Fatalf("expected global extra_vars.growthEvent + initiator, got %+v", root["extra_vars"])
	}
	// 确定性会话与轮次头
	if hdrs.Get("X-Conversation-ID") == "" || hdrs.Get("X-Conversation-Request-ID") != hdrs.Get("X-Root-Request-ID") {
		t.Fatalf("expected deterministic conversation/turn headers: %+v", hdrs)
	}
	if hdrs.Get("X-Request-ID") == "" || hdrs.Get("X-Request-ID") != hdrs.Get("X-Conversation-Message-ID") {
		t.Fatalf("expected X-Request-ID == X-Conversation-Message-ID: %+v", hdrs)
	}
	// 第二次同会话不同步骤应得到相同 X-Conversation-ID
	hdrs2 := http.Header{"X-User-Id": []string{"uid-42"}}
	PrepareRequest([]byte(raw), RequestOptions{IsGlobal: true, Headers: hdrs2})
	if hdrs2.Get("X-Conversation-ID") != hdrs.Get("X-Conversation-ID") {
		t.Fatalf("expected deterministic X-Conversation-ID across steps: %s vs %s", hdrs.Get("X-Conversation-ID"), hdrs2.Get("X-Conversation-ID"))
	}

	// Schema 净化校验
	fn := root["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)
	params := fn["parameters"].(map[string]any)
	if params["type"] != "object" {
		t.Fatalf("expected root parameters type=object, got %#v", params["type"])
	}
	if reqArr, ok := params["required"].([]any); !ok || len(reqArr) != 1 || reqArr[0] != "a" {
		t.Fatalf("expected required normalized to array [\"a\"], got %#v", params["required"])
	}
	props := params["properties"].(map[string]any)
	if _, isMap := props["flag"].(map[string]any); !isMap {
		t.Fatalf("expected boolean subschema converted to object, got %#v", props["flag"])
	}
	bad := props["bad"].(map[string]any)
	if _, hasType := bad["type"]; hasType {
		t.Fatalf("expected invalid type \"any\" removed, got %+v", bad)
	}
	if bad["pattern"] != `a\u0000b` {
		t.Fatalf("expected \\0 normalized to \\u0000, got %#v", bad["pattern"])
	}
}

func TestWorkBuddyCleanSSEAndRetryOn400(t *testing.T) {
	chunk := `{"id":"1","choices":[{"index":0,"delta":{"reasoning_content":"step 1","tool_calls":[]},"finish_reason":""}]}`
	cleaned, keep := CleanSSEPayload(chunk, map[string]string{"mcp_fs_read": "mcp.fs/read"})
	if !keep {
		t.Fatal("expected chunk kept")
	}
	if strings.Contains(cleaned, `"tool_calls"`) {
		t.Fatalf("empty delta.tool_calls should be stripped: %s", cleaned)
	}
	if strings.Contains(cleaned, `"finish_reason":""`) {
		t.Fatalf("empty finish_reason should be normalized to null: %s", cleaned)
	}

	toolChunk := `{"id":"2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"mcp_fs_read","arguments":"{}"}}]}}]}`
	cleanedTool, _ := CleanSSEPayload(toolChunk, map[string]string{"mcp_fs_read": "mcp.fs/read"})
	if !strings.Contains(cleanedTool, `"name":"mcp.fs/read"`) {
		t.Fatalf("expected renamed tool restored: %s", cleanedTool)
	}

	filterChunk := `{"id":"3","choices":[{"index":0,"delta":{"content":"Sorry, I can't respond to this question."},"finish_reason":"content_filter"}]}`
	cleanedFilter, _ := CleanSSEPayload(filterChunk, nil)
	if strings.Contains(cleanedFilter, "Sorry, I can't respond") {
		t.Fatalf("expected FILTER_SAYS stripped on content_filter: %s", cleanedFilter)
	}

	// RetryOn400: 11128 先 commaPaused，再 systemAsUser
	reqBody := []byte(`{"model":"m","messages":[{"role":"system","content":"You are an autonomous coding agent powered by FooBar."},{"role":"user","content":"hi"}]}`)
	err11128 := []byte(`{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`)
	step0, ok0 := RetryOn400(reqBody, err11128, 0)
	if !ok0 || !strings.Contains(string(step0), "coding agent, powered by FooBar") {
		t.Fatalf("expected commaPaused on step 0: ok=%v body=%s", ok0, string(step0))
	}
	step1, ok1 := RetryOn400(step0, err11128, 1)
	if !ok1 || !strings.Contains(string(step1), defaultSystemPrompt) {
		t.Fatalf("expected systemAsUser on step 1: ok=%v body=%s", ok1, string(step1))
	}

	// RetryOn400: tool -> user 补空 assistant
	toolUser := []byte(`{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","tool_calls":[]},{"role":"tool","tool_call_id":"1","content":"ok"},{"role":"user","content":"next"}]}`)
	afterTool, okT := RetryOn400(toolUser, []byte(`invalid role sequence: user after tool`), 0)
	if !okT || !strings.Contains(string(afterTool), `{"content":"","role":"assistant"}`) {
		t.Fatalf("expected empty assistant inserted between tool and user: ok=%v body=%s", okT, string(afterTool))
	}
}

func TestWorkBuddyPromotesNestedReasoningEffort(t *testing.T) {
	req := []byte(`{"model":"deepseek-v4.1-flash","reasoning":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`)
	prep := PrepareRequest(req, RequestOptions{})
	var out map[string]any
	if err := json.Unmarshal(prep.Body, &out); err != nil {
		t.Fatal(err)
	}
	if out["reasoning_effort"] != "high" {
		t.Fatalf("expected reasoning_effort=high, got %+v", out["reasoning_effort"])
	}
	if _, has := out["reasoning"]; has {
		t.Fatalf("expected nested reasoning removed after promotion: %s", string(prep.Body))
	}
}
