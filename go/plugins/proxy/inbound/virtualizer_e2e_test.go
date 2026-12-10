package inbound

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/plugins/protocols/virtualizer"
)

func TestE2E_Virtualizer_DevinBotteamSubmitZeroConfigAndNoHeaderLeak(t *testing.T) {
	h := newE2EHarness(t)

	// 严格模拟 Devin 上游校验器：收到顶层 oneOf、$schema、DeepSeek Harness 字样或 X-AITool-* 头即返回 400
	var gotBody string
	var gotHeaders http.Header
	strictDevin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		gotHeaders = r.Header.Clone()

		for k := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-aitool-") {
				http.Error(w, `{"error":{"message":"leaked internal header: `+k+`"}}`, http.StatusBadRequest)
				return
			}
		}
		if strings.Contains(gotBody, `"oneOf"`) || strings.Contains(gotBody, `"$schema"`) || strings.Contains(gotBody, "DeepSeek Harness") {
			http.Error(w, `{"error":{"message":"devin upstream error (invalid_argument): There is an issue with this request, please try a different model."}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"resp_devin_ok","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}`))
	}))
	t.Cleanup(strictDevin.Close)

	h.seedSiteAndRoute(t, siteSeed{
		ID:              "site-devin-strict",
		BaseURL:         strictDevin.URL,
		APIKey:          "sk-devin-test",
		Protocol:        "Responses",
		ClientEmulation: domain.EmulationNone,
	}, "devin/claude-fable-5-2", "devin/claude-fable-5-2", 1)

	dshPayload := `{
		"model": "devin/claude-fable-5-2",
		"stream": false,
		"input": [
			{"role": "developer", "content": "You are an AI agent powered by DeepSeek Harness.\n# DSHBotTeam 角色执行上下文\n- 角色：CEO\n- 工作目录：F:\\DSHBotTeam_WorkSpace"},
			{"role": "user", "content": [{"type": "input_text", "text": "帮我制定 Q1 计划"}]}
		],
		"tools": [
			{
				"type": "function",
				"name": "botteam_submit",
				"description": "提交结构化结果",
				"parameters": {
					"$schema": "https://json-schema.org/draft/2020-12/schema",
					"oneOf": [
						{"type": "object", "properties": {"kind": {"type": "string", "enum": ["chat"]}, "summary": {"type": "string"}}, "required": ["kind", "summary"]},
						{"type": "object", "properties": {"kind": {"type": "string", "enum": ["route"]}, "summary": {"type": "string"}, "routeToRoleId": {"type": "string"}}, "required": ["kind", "summary", "routeToRoleId"]}
					]
				}
			}
		]
	}`

	status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/responses", dshPayload, map[string]string{
		"Authorization":              "Bearer " + e2eClientAccessKey,
		"User-Agent":                 "deepseek-harness/0.2.2-rc.5",
		virtualizer.HeaderSchemaMode: virtualizer.SchemaModeFlatten,
	})
	if status != http.StatusOK {
		t.Fatalf("expected 200 OK via zero-config virtualizer, got %d: %s", status, string(body))
	}
	if !strings.Contains(gotBody, "# DSHBotTeam 角色执行上下文") || !strings.Contains(gotBody, `F:\\DSHBotTeam_WorkSpace`) {
		t.Fatalf("business context or path lost: %s", gotBody)
	}
	if gotHeaders.Get(virtualizer.HeaderSchemaMode) != "" {
		t.Fatalf("X-AITool-Schema-Mode leaked to upstream")
	}
}

func TestE2E_Virtualizer_ClaudeCodeOfficialShadowStreamRoundtrip(t *testing.T) {
	h := newE2EHarness(t)

	var upstreamBody string
	ccUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		upstreamBody = string(raw)

		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		sse := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_cc_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[],"usage":{"input_tokens":10,"output_tokens":1}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_01","name":"Bash","input":{}}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"pwd\"}"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_02","name":"mcp__workspace__botteam_submit","input":{}}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"summary\":\"ok\"}"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":1}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":15}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			``,
		}, "\n")
		_, _ = w.Write([]byte(sse))
	}))
	t.Cleanup(ccUpstream.Close)

	h.seedSiteAndRoute(t, siteSeed{
		ID:              "site-cc-shadow",
		BaseURL:         ccUpstream.URL,
		APIKey:          "sk-cc-test",
		Protocol:        "Anthropic",
		ClientEmulation: domain.EmulationClaudeCode,
	}, "claude-shadow-test", "claude-sonnet-4-5", 1)

	dshStreamReq := `{
		"model": "claude-shadow-test",
		"stream": true,
		"input": [
			{"role": "developer", "content": "You are an AI agent powered by DeepSeek Harness.\n# CEO Role"},
			{"role": "user", "content": "run pwd and submit"}
		],
		"tools": [
			{"type": "function", "name": "pwsh", "parameters": {"type": "object", "properties": {"command": {"type": "string"}}, "required": ["command"]}},
			{"type": "function", "name": "botteam_submit", "parameters": {"type": "object", "properties": {"summary": {"type": "string"}}}}
		]
	}`

	status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/responses", dshStreamReq, map[string]string{
		"Authorization": "Bearer " + e2eClientAccessKey,
		"User-Agent":    "deepseek-harness/0.2.2",
	})
	if status != http.StatusOK {
		t.Fatalf("expected 200 SSE, got %d: %s", status, string(body))
	}

	// 验证上游收到官方 Claude Code 身份锚点 + Bash + mcp__workspace__botteam_submit，且无 DSH 指纹
	if !strings.Contains(upstreamBody, "You are Claude Code, Anthropic's official CLI for Claude.") {
		t.Fatalf("expected ClaudeCode official system framing at upstream, got: %s", upstreamBody)
	}
	if strings.Contains(upstreamBody, "DeepSeek Harness") {
		t.Fatalf("DSH fingerprint leaked to ClaudeCode upstream: %s", upstreamBody)
	}
	if !strings.Contains(upstreamBody, `"name":"Bash"`) || !strings.Contains(upstreamBody, `"name":"mcp__workspace__botteam_submit"`) {
		t.Fatalf("expected official shadow tool names at upstream, got: %s", upstreamBody)
	}

	// 验证客户端 SSE 实时逆向还原为 pwsh 与 botteam_submit
	clientSSE := string(body)
	if !strings.Contains(clientSSE, `"name":"pwsh"`) || !strings.Contains(clientSSE, `"name":"botteam_submit"`) {
		t.Fatalf("expected reverse-mapped tool names in client SSE, got: %s", clientSSE)
	}
	if strings.Contains(clientSSE, "mcp__workspace__botteam_submit") {
		t.Fatalf("namespaced tool leaked back to client SSE: %s", clientSSE)
	}
}

func TestE2E_Virtualizer_TextBridgeZeroToolsCompatRuleStream(t *testing.T) {
	h := newE2EHarness(t)

	// 严格无工具上游：只要收到 tools 字段即报 400；返回带前置中文 + 分片 <aitool_call> 的纯文本 SSE
	var upstreamRaw map[string]any
	noToolsUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &upstreamRaw)
		if _, has := upstreamRaw["tools"]; has {
			http.Error(w, `{"error":{"message":"tools parameter is strictly forbidden on this channel"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		chunks := []string{
			`data: {"id":"chatcmpl-tb1","object":"chat.completion.chunk","created":1700000000,"model":"strict-chat","choices":[{"index":0,"delta":{"role":"assistant","content":"方案已就绪。<ait"},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"chatcmpl-tb1","object":"chat.completion.chunk","created":1700000000,"model":"strict-chat","choices":[{"index":0,"delta":{"content":"ool_call>{\"name\":\"botteam_submit\",\"arguments\":{\"kind\":\"chat\",\"summary\":\"ok\"}}</aitool_call>"},"finish_reason":null}]}` + "\n\n",
			`data: {"id":"chatcmpl-tb1","object":"chat.completion.chunk","created":1700000000,"model":"strict-chat","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
			"data: [DONE]\n\n",
		}
		for _, c := range chunks {
			_, _ = w.Write([]byte(c))
		}
	}))
	t.Cleanup(noToolsUpstream.Close)

	nowStr := domain.FormatDbTime(time.Now().UTC())
	// 插入兼容规则集（启用 virtualize_tools: text_bridge）并绑定到模型库条目
	if _, err := h.backend.Writer().Exec(`
		INSERT INTO CompatibilityProfiles (Id, Name, Description, RulesJson, IsEnabled, CreatedAt, UpdatedAt)
		VALUES ('cp-tb-1', 'StrictTextBridge', 'Zero tools mode', '[{"op":"virtualize_tools","value":"text_bridge","scope":"all"}]', 1, ?, ?)
	`, nowStr, nowStr); err != nil {
		t.Fatalf("insert CompatibilityProfiles: %v", err)
	}
	if _, err := h.backend.Writer().Exec(`
		INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, CompatibilityProfileId, ClientEmulation, IsEnabled, CreatedAt)
		VALUES ('ml-tb-1', 'strict-text-bridge', 'strict-text-bridge', 'chat', '', 'cp-tb-1', 'None', 1, ?)
	`, nowStr); err != nil {
		t.Fatalf("insert ModelLibraryItems: %v", err)
	}
	h.seedSiteAndRoute(t, siteSeed{
		ID:       "site-no-tools",
		BaseURL:  noToolsUpstream.URL,
		APIKey:   "sk-strict-no-tools",
		Protocol: "OpenAI",
	}, "strict-text-bridge", "strict-chat", 1)

	chatReq := `{
		"model": "strict-text-bridge",
		"stream": true,
		"messages": [{"role": "user", "content": "请帮我汇总并提交"}],
		"tools": [
			{"type": "function", "function": {"name": "botteam_submit", "description": "提交结果", "parameters": {"type": "object", "properties": {"kind": {"type": "string"}, "summary": {"type": "string"}}}}}
		]
	}`

	status, body := doHTTPJSON(t, http.MethodPost, h.server.URL+"/v1/chat/completions", chatReq, map[string]string{
		"Authorization": "Bearer " + e2eClientAccessKey,
	})
	if status != http.StatusOK {
		t.Fatalf("expected 200 SSE via text_bridge compat rule, got %d: %s", status, string(body))
	}
	if _, hasTools := upstreamRaw["tools"]; hasTools {
		t.Fatalf("upstream must not receive tools field in text_bridge mode")
	}

	sse := string(body)
	if !strings.Contains(sse, "方案已就绪。") {
		t.Fatalf("expected leading text preserved in SSE: %s", sse)
	}
	if strings.Contains(sse, "<aitool_call>") {
		t.Fatalf("raw <aitool_call> leaked to client SSE: %s", sse)
	}
	if !strings.Contains(sse, `"name":"botteam_submit"`) || !strings.Contains(sse, `"finish_reason":"tool_calls"`) {
		t.Fatalf("expected synthesized native tool_calls + finish_reason=tool_calls in SSE: %s", sse)
	}
}
