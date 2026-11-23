using System.Text.Json;
using System.Text.Json.Nodes;
using AITool.Protocol;
using FluentAssertions;

namespace AITool.IntegrationTests.Proxy;

/// <summary>
/// Gemini（Antigravity 上游）协议桥回归测试：
/// 请求方向（Anthropic/OpenAI/Responses → Gemini 封套）、响应方向（Gemini → Anthropic/OpenAI/Responses）、
/// SSE 状态机、思考等级强覆盖（受保护功能）与 Antigravity CLI 封套。行为对齐 gcli2api。
/// </summary>
public sealed class ProxyProtocolBridgeGeminiTests
{
    private const string StandardGeminiBaseUrl = "https://cloudcode-pa.googleapis.com";
    private const string AntigravityBaseUrl = "https://daily-cloudcode-pa.googleapis.com";

    private static JsonObject ParseEnvelope(string body)
    {
        var root = JsonNode.Parse(body)!.AsObject();
        root.ContainsKey("request").Should().BeTrue("Gemini 上游请求必须为 {model, project, request} 封套");
        return root;
    }

    // ============ 请求方向：Anthropic → Gemini ============

    [Theory]
    [InlineData("#")]
    [InlineData("#/$defs/missing")]
    [InlineData("https://example.com/schema")]
    public void Unsafe_schema_references_are_rejected(string reference)
    {
        var schema = new JsonObject { ["type"] = "object", ["properties"] = new JsonObject { ["item"] = new JsonObject { ["$ref"] = reference } } };
        var request = new JsonObject { ["messages"] = new JsonArray(new JsonObject { ["role"] = "user", ["content"] = "hi" }), ["tools"] = new JsonArray(new JsonObject { ["name"] = "t", ["input_schema"] = schema }) };
        Action act = () => ProxyProtocolBridge.BuildGeminiInnerFromAnthropic(request, "test");
        act.Should().Throw<ProtocolConversionException>();
    }

    [Fact]
    public void Reference_with_sibling_validation_is_not_silently_weakened()
    {
        var request = JsonNode.Parse("""{"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"t","input_schema":{"type":"object","$defs":{"path":{"type":"string"}},"properties":{"x":{"$ref":"#/$defs/path","minLength":10}}}}]}""")!.AsObject();
        Action act = () => ProxyProtocolBridge.BuildGeminiInnerFromAnthropic(request, "test");
        act.Should().Throw<ProtocolConversionException>().WithMessage("*additional constraints*");
    }

    [Fact]
    public void Mutually_recursive_reference_aliases_are_rejected()
    {
        var request = JsonNode.Parse("""{"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"t","input_schema":{"type":"object","$defs":{"a":{"$ref":"#/$defs/b"},"b":{"$ref":"#/$defs/a"}},"properties":{"x":{"$ref":"#/$defs/a"}}}}]}""")!.AsObject();
        Action act = () => ProxyProtocolBridge.BuildGeminiInnerFromAnthropic(request, "test");
        act.Should().Throw<ProtocolConversionException>().WithMessage("*recursive*");
    }

    [Fact]
    public void Gemini_tool_results_keep_all_text_and_mark_errors_without_replaying_signature()
    {
        var request = JsonNode.Parse("""{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call1","name":"t","input":{},"signature":"foreign-secret"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call1","is_error":true,"content":[{"type":"text","text":"first"},{"type":"text","text":"second"}]}]}]}""")!.AsObject();
        var result = ProxyProtocolBridge.BuildGeminiInnerFromAnthropic(request, "test").ToJsonString();
        result.Should().Contain("first").And.Contain("second").And.Contain("Tool execution error");
        result.Should().Contain(ProxyProtocolBridge.SkipThoughtSignatureValidator).And.NotContain("foreign-secret");
    }

    [Fact]
    public void Gemini_does_not_silently_drop_unmatched_tool_result()
    {
        var request = JsonNode.Parse("""{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"missing","content":"result"}]}]}""")!.AsObject();
        Action act = () => ProxyProtocolBridge.BuildGeminiInnerFromAnthropic(request, "test");
        act.Should().Throw<ProtocolConversionException>().WithMessage("*tool results*");
    }

    [Fact]
    public void AllOf_overlapping_properties_are_rejected()
    {
        var request = JsonNode.Parse("""{"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"t","input_schema":{"allOf":[{"type":"object","properties":{"x":{"type":"string"}}},{"type":"object","properties":{"x":{"type":"number"}}}]}}]}""")!.AsObject();
        Action act = () => ProxyProtocolBridge.BuildGeminiInnerFromAnthropic(request, "test");
        act.Should().Throw<ProtocolConversionException>();
    }

    [Fact]
    public void Tool_choice_none_is_preserved_for_gemini()
    {
        var request = JsonNode.Parse("""{"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"t","input_schema":{"type":"object"}}],"tool_choice":{"type":"none"}}""")!.AsObject();
        var result = ProxyProtocolBridge.BuildGeminiInnerFromAnthropic(request, "test");
        result["toolConfig"]!["functionCallingConfig"]!["mode"]!.ToString().Should().Be("NONE");
    }

    [Fact]
    public void Tool_schema_alternatives_are_not_silently_dropped()
    {
        var request = JsonNode.Parse("""{"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"t","input_schema":{"type":"object","properties":{"arg":{"oneOf":[{"type":"string"},{"type":"number"}]}}}}]}""")!.AsObject();
        Action act = () => ProxyProtocolBridge.BuildGeminiInnerFromAnthropic(request, "test");
        act.Should().Throw<ProtocolConversionException>().WithMessage("*alternatives*");
    }

    [Fact]
    public void Recursive_tool_schema_is_rejected_without_unbounded_expansion()
    {
        var request = JsonNode.Parse("""{"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"node","input_schema":{"type":"object","properties":{"child":{"$ref":"#"}},"$defs":{"node":{"type":"object","properties":{"child":{"$ref":"#/$defs/node"}}}}}}]}""")!.AsObject();
        request["tools"]![0]!["input_schema"]!["properties"]!["child"]!["$ref"] = "#/$defs/node";
        var act = () => ProxyProtocolBridge.BuildGeminiInnerFromAnthropic(request, "test");
        act.Should().Throw<InvalidOperationException>().WithMessage("*recursive reference*");
    }

    [Fact]
    public void PrepareRequestBody_anthropic_to_gemini_builds_envelope_and_contents()
    {
        var anthropicBody = """
        {
          "model": "route-entry",
          "system": "you are helpful",
          "max_tokens": 2048,
          "temperature": 0.3,
          "top_p": 0.9,
          "messages": [
            { "role": "user", "content": [ { "type": "text", "text": "hi" } ] },
            { "role": "assistant", "content": [
              { "type": "thinking", "thinking": "internal thought", "thoughtSignature": "sig-1" },
              { "type": "text", "text": "calling tool" },
              { "type": "tool_use", "id": "toolu_1", "name": "write", "input": { "path": "a.txt" } }
            ] },
            { "role": "user", "content": [
              { "type": "tool_result", "tool_use_id": "toolu_1", "content": "ok" },
              { "type": "text", "text": "continue" }
            ] }
          ],
          "tools": [ { "name": "write", "description": "write file", "input_schema": { "type": "object", "properties": { "path": { "type": "string" } }, "required": [ "path" ] } } ],
          "tool_choice": { "type": "auto" }
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "Anthropic", "Gemini", anthropicBody, "gemini-2.5-pro", enableStreaming: false,
            targetBaseUrl: StandardGeminiBaseUrl, geminiProjectId: "my-project");

        var envelope = ParseEnvelope(result);
        envelope["model"]!.GetValue<string>().Should().Be("gemini-2.5-pro");
        envelope["project"]!.GetValue<string>().Should().Be("my-project");

        var request = envelope["request"]!.AsObject();
        // system → systemInstruction
        request["systemInstruction"]!["parts"]!.AsArray()[0]!["text"]!.GetValue<string>().Should().Be("you are helpful");

        var contents = request["contents"]!.AsArray();
        // 轮次归一合并后（保证严格 user ↔ model 交替，对齐 Google Gemini 规范）：
        // user(hi) → model(calling tool + functionCall) → user(functionResponse + continue)
        contents.Should().HaveCount(3);
        contents[0]!["role"]!.GetValue<string>().Should().Be("user");
        contents[0]!["parts"]!.AsArray()[0]!["text"]!.GetValue<string>().Should().Be("hi");
        
        contents[1]!["role"]!.GetValue<string>().Should().Be("model");
        contents[1]!["parts"]!.AsArray()[0]!["text"]!.GetValue<string>().Should().Be("calling tool");
        var functionCallPart = contents[1]!["parts"]!.AsArray()[1]!.AsObject();
        functionCallPart["functionCall"]!["name"]!.GetValue<string>().Should().Be("write");
        functionCallPart["functionCall"]!["id"]!.GetValue<string>().Should().Be("toolu_1");
        functionCallPart["functionCall"]!["args"]!["path"]!.GetValue<string>().Should().Be("a.txt");
        // functionCall 部件必须带官方跳过校验占位符（中转场景真实签名不可信）。
        functionCallPart["thoughtSignature"]!.GetValue<string>().Should().Be(ProxyProtocolBridge.SkipThoughtSignatureValidator);

        contents[2]!["role"]!.GetValue<string>().Should().Be("user");
        contents[2]!["parts"]!.AsArray()[0]!["functionResponse"]!["name"]!.GetValue<string>().Should().Be("write");
        contents[2]!["parts"]!.AsArray()[0]!["functionResponse"]!["id"]!.GetValue<string>().Should().Be("toolu_1");
        contents[2]!["parts"]!.AsArray()[1]!["text"]!.GetValue<string>().Should().Be("continue");

        // Preserve explicit output limits and do not invent a sampling topK.
        var config = request["generationConfig"]!.AsObject();
        config["maxOutputTokens"]!.GetValue<int>().Should().Be(2048);
        config.ContainsKey("topK").Should().BeFalse();
        config["temperature"]!.GetValue<double>().Should().Be(0.3);

        // tools → functionDeclarations（parametersJsonSchema 保留 required）
        var tools = request["tools"]!.AsArray();
        var declaration = tools[0]!["functionDeclarations"]!.AsArray()[0]!.AsObject();
        declaration["name"]!.GetValue<string>().Should().Be("write");
        var schema = declaration["parameters"]!.AsObject();
        schema["type"]!.GetValue<string>().Should().Be("object");
        schema["required"]!.AsArray().Should().HaveCount(1);

        // tool_choice auto → AUTO
        request["toolConfig"]!["functionCallingConfig"]!["mode"]!.GetValue<string>().Should().Be("AUTO");

        // safetySettings：非 Antigravity 历史上游保留全量 BLOCK_NONE（10 类）
        var safety = request["safetySettings"]!.AsArray();
        safety.Should().HaveCount(10);
        safety[0]!["threshold"]!.GetValue<string>().Should().Be("BLOCK_NONE");
    }

    [Fact]
    public void PrepareRequestBody_anthropic_thinking_maps_to_thinking_config()
    {
        var anthropicBody = """
        {
          "model": "m",
          "max_tokens": 100,
          "thinking": { "type": "enabled", "budget_tokens": 8000 },
          "messages": [ { "role": "user", "content": "hi" } ]
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "Anthropic", "Gemini", anthropicBody, "gemini-2.5-pro", enableStreaming: false, targetBaseUrl: StandardGeminiBaseUrl);

        var request = ParseEnvelope(result)["request"]!.AsObject();
        var thinking = request["generationConfig"]!["thinkingConfig"]!.AsObject();
        thinking["thinkingBudget"]!.GetValue<int>().Should().Be(8000);
        thinking["includeThoughts"]!.GetValue<bool>().Should().BeTrue();
    }

    [Fact]
    public void PrepareRequestBody_anthropic_thinking_on_gemini3_converts_budget_to_level()
    {
        var anthropicBody = """
        {
          "model": "m",
          "max_tokens": 100,
          "thinking": { "type": "enabled", "budget_tokens": 24000 },
          "messages": [ { "role": "user", "content": "hi" } ]
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "Anthropic", "Gemini", anthropicBody, "gemini-3-pro-preview", enableStreaming: false, targetBaseUrl: StandardGeminiBaseUrl);

        var request = ParseEnvelope(result)["request"]!.AsObject();
        var thinking = request["generationConfig"]!["thinkingConfig"]!.AsObject();
        // gemini-3 不支持 thinkingBudget：预算 >=16000 映射为 high 等级。
        thinking.ContainsKey("thinkingBudget").Should().BeFalse();
        thinking["thinkingLevel"]!.GetValue<string>().Should().Be("high");
        thinking["includeThoughts"]!.GetValue<bool>().Should().BeTrue();
    }

    [Fact]
    public void PrepareRequestBody_anthropic_image_base64_maps_to_inline_data()
    {
        var anthropicBody = """
        {
          "model": "m",
          "max_tokens": 100,
          "messages": [ { "role": "user", "content": [
            { "type": "image", "source": { "type": "base64", "media_type": "image/png", "data": "aGVsbG8=" } },
            { "type": "text", "text": "what is this" }
          ] } ]
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "Anthropic", "Gemini", anthropicBody, "gemini-2.5-flash", enableStreaming: false, targetBaseUrl: StandardGeminiBaseUrl);

        // 单条 user 消息内的多个 part（图片+文本）保持在同一个 user 轮次中。
        var contents = ParseEnvelope(result)["request"]!["contents"]!.AsArray();
        contents.Should().HaveCount(1);
        contents[0]!["parts"]!.AsArray()[0]!["inlineData"]!["mimeType"]!.GetValue<string>().Should().Be("image/png");
        contents[0]!["parts"]!.AsArray()[0]!["inlineData"]!["data"]!.GetValue<string>().Should().Be("aGVsbG8=");
        contents[0]!["parts"]!.AsArray()[1]!["text"]!.GetValue<string>().Should().Be("what is this");
    }

    // ============ 请求方向：OpenAI → Gemini ============

    [Fact]
    public void PrepareRequestBody_openai_to_gemini_maps_tools_and_tool_results()
    {
        var openAiBody = """
        {
          "model": "gpt-x",
          "messages": [
            { "role": "system", "content": "be brief" },
            { "role": "user", "content": "read the file" },
            { "role": "assistant", "content": null, "tool_calls": [
              { "id": "call_1", "type": "function", "function": { "name": "read", "arguments": "{\"path\":\"a.txt\"}" } }
            ] },
            { "role": "tool", "tool_call_id": "call_1", "content": "file body" },
            { "role": "user", "content": "summarize" }
          ],
          "tools": [ { "type": "function", "function": { "name": "read", "description": "read", "parameters": { "type": "object", "properties": { "path": { "type": "string" } } } } } ],
          "tool_choice": "auto",
          "reasoning_effort": "medium"
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "OpenAI", "Gemini", openAiBody, "gemini-2.5-pro", enableStreaming: true,
            targetBaseUrl: StandardGeminiBaseUrl, geminiProjectId: "p1");

        var envelope = ParseEnvelope(result);
        var request = envelope["request"]!.AsObject();
        request["systemInstruction"]!["parts"]!.AsArray()[0]!["text"]!.GetValue<string>().Should().Be("be brief");

        var contents = request["contents"]!.AsArray();
        // 轮次归一后连续 user 轮合并：user(text) → model(functionCall) → user(functionResponse + text)
        contents.Should().HaveCount(3);
        var callPart = contents[1]!["parts"]!.AsArray()[0]!.AsObject();
        callPart["functionCall"]!["name"]!.GetValue<string>().Should().Be("read");
        callPart["functionCall"]!["args"]!["path"]!.GetValue<string>().Should().Be("a.txt");
        var responsePart = contents[2]!["parts"]!.AsArray()[0]!.AsObject();
        responsePart["functionResponse"]!["name"]!.GetValue<string>().Should().Be("read");
        responsePart["functionResponse"]!["id"]!.GetValue<string>().Should().Be("call_1");
        responsePart["functionResponse"]!["response"]!["result"]!.GetValue<string>().Should().Be("file body");
        contents[2]!["parts"]!.AsArray()[1]!["text"]!.GetValue<string>().Should().Be("summarize");

        // reasoning_effort=medium → thinkingBudget 8192
        var thinking = request["generationConfig"]!["thinkingConfig"]!.AsObject();
        thinking["thinkingBudget"]!.GetValue<int>().Should().Be(8192);
    }

    // ============ 请求方向：Responses → Gemini（经 Anthropic 桥链转）============

    [Fact]
    public void PrepareRequestBody_responses_to_gemini_chains_through_anthropic()
    {
        var responsesBody = """
        {
          "model": "gpt-x",
          "instructions": "be nice",
          "input": [
            { "type": "message", "role": "user", "content": "hello" }
          ],
          "max_output_tokens": 512
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "Responses", "Gemini", responsesBody, "gemini-2.5-pro", enableStreaming: false, targetBaseUrl: StandardGeminiBaseUrl);

        var envelope = ParseEnvelope(result);
        var request = envelope["request"]!.AsObject();
        request["systemInstruction"]!["parts"]!.AsArray()[0]!["text"]!.GetValue<string>().Should().Be("be nice");
        request["contents"]!.AsArray()[0]!["parts"]!.AsArray()[0]!["text"]!.GetValue<string>().Should().Be("hello");
    }

    // ============ 思考等级强覆盖（受保护功能）============

    [Fact]
    public void PrepareRequestBody_gemini_effort_override_wins_over_client_thinking()
    {
        var anthropicBody = """
        {
          "model": "m",
          "max_tokens": 100,
          "thinking": { "type": "enabled", "budget_tokens": 48000 },
          "messages": [ { "role": "user", "content": "hi" } ]
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "Anthropic", "Gemini", anthropicBody, "gemini-2.5-pro", enableStreaming: false,
            overrideReasoningEffort: "low", targetBaseUrl: StandardGeminiBaseUrl);

        var thinking = ParseEnvelope(result)["request"]!["generationConfig"]!["thinkingConfig"]!.AsObject();
        thinking["thinkingBudget"]!.GetValue<int>().Should().Be(1024, "覆盖值 low 必须盖过客户端 thinking.budget_tokens");
    }

    [Fact]
    public void PrepareRequestBody_gemini3_effort_override_uses_thinking_level()
    {
        var anthropicBody = """
        {
          "model": "m",
          "max_tokens": 100,
          "messages": [ { "role": "user", "content": "hi" } ]
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "Anthropic", "Gemini", anthropicBody, "gemini-3-pro-preview", enableStreaming: false,
            overrideReasoningEffort: "low", targetBaseUrl: StandardGeminiBaseUrl);

        var thinking = ParseEnvelope(result)["request"]!["generationConfig"]!["thinkingConfig"]!.AsObject();
        thinking["thinkingLevel"]!.GetValue<string>().Should().Be("low");
        // gemini-3 覆盖等级时只写 thinkingLevel，不再写 thinkingBudget。
        thinking.ContainsKey("thinkingBudget").Should().BeFalse();
    }

    [Theory]
    [InlineData("OpenAI")]
    [InlineData("Anthropic")]
    [InlineData("Responses")]
    public void Gemini4_preserves_level_overrides_through_all_client_bridges_and_cli_wrap(string protocol)
    {
        var body = protocol switch
        {
            "Anthropic" => """{"max_tokens":2048,"system":"Keep original policy","thinking":{"type":"enabled","budget_tokens":8192},"messages":[{"role":"user","content":"hello"}]}""",
            "Responses" => """{"max_output_tokens":2048,"instructions":"Keep original policy","input":"hello"}""",
            _ => """{"max_tokens":2048,"temperature":0.3,"messages":[{"role":"system","content":"Keep original policy"},{"role":"user","content":"hello"}]}"""
        };
        foreach (var model in new[] { "gemini-4-neon-high", "gemini-4-argon-high", "gemini-4-hydrogen-high", "gemini-3.8-flash-high" })
        {
            var result = ProxyProtocolBridge.PrepareRequestBody(protocol, "Gemini", body, model, false,
                overrideReasoningEffort: "high", targetBaseUrl: AntigravityBaseUrl);
            var inner = ParseEnvelope(result)["request"]!;
            var thinking = inner["generationConfig"]!["thinkingConfig"]!.AsObject();
            thinking["thinkingLevel"]!.GetValue<string>().Should().Be("high");
            thinking.ContainsKey("thinkingBudget").Should().BeFalse();
            // 指纹对齐：官方 CLI 恒用 262144（客户端 max_tokens 不透传到上游）。
            inner["generationConfig"]!["maxOutputTokens"]!.GetValue<int>().Should().Be(262144);
            // 官方身份词占据 systemInstruction；客户端 system 降级前置进首条用户文本（USER_REQUEST 之前）。
            var systemText = inner["systemInstruction"]!["parts"]!.AsArray()[0]!["text"]!.GetValue<string>();
            systemText.Should().StartWith("<identity>\nYou are Antigravity");
            var contentsJson = inner["contents"]!.ToJsonString();
            contentsJson.Should().Contain("Keep original policy", "客户端 system 前置进首条用户文本");
            contentsJson.Should().Contain("hello");
        }
    }

    // ============ Antigravity CLI 封套 ============

    [Fact]
    public void PrepareRequestBody_antigravity_wrap_adds_cli_fields_and_strips_unsupported()
    {
        var anthropicBody = """
        {
          "model": "m",
          "max_tokens": 100,
          "messages": [
            { "role": "user", "content": "hello antigravity" },
            { "role": "assistant", "content": "partial" }
          ]
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "Anthropic", "Gemini", anthropicBody, "claude-sonnet-4-5", enableStreaming: false, targetBaseUrl: AntigravityBaseUrl);

        var envelope = ParseEnvelope(result);
        envelope["userAgent"]!.GetValue<string>().Should().Be("antigravity");
        envelope["requestType"]!.GetValue<string>().Should().Be("agent");
        envelope["requestId"]!.GetValue<string>().Should().StartWith("agent/");

        var request = envelope["request"]!.AsObject();
        // CLI 不发送 safetySettings；采样参数与 stopSequences/penalties 全部剔除（指纹白名单）。
        request.ContainsKey("safetySettings").Should().BeFalse();
        var config = request["generationConfig"]!.AsObject();
        config.ContainsKey("stopSequences").Should().BeFalse();
        config.ContainsKey("presencePenalty").Should().BeFalse();
        config.ContainsKey("frequencyPenalty").Should().BeFalse();
        config.ContainsKey("temperature").Should().BeFalse();
        config.ContainsKey("topP").Should().BeFalse();
        config.ContainsKey("topK").Should().BeFalse();
        config.ContainsKey("seed").Should().BeFalse();
        config["maxOutputTokens"]!.GetValue<int>().Should().Be(262144, "官方 CLI 恒用 262144");

        // sessionId + 全量 labels 注入（指纹对齐：trajectory 为 UUID，与 requestId 一致）。
        request["sessionId"].Should().NotBeNull();
        var labels = request["labels"]!.AsObject();
        labels["model_enum"]!.GetValue<string>().Should().Be("claude-sonnet-4-5", "未验证映射的模型保留 slug");
        labels["used_claude"]!.GetValue<string>().Should().Be("true");
        labels["used_claude_conservative"]!.GetValue<string>().Should().Be("true");
        labels["used_non_gemini_model"]!.GetValue<string>().Should().Be("true");
        labels.ContainsKey("cascade_id").Should().BeTrue();
        labels.ContainsKey("root_cascade_id").Should().BeTrue();
        labels.ContainsKey("request_id").Should().BeTrue();
        Guid.TryParse(labels["trajectory_id"]!.GetValue<string>(), out _).Should().BeTrue("trajectory 为 UUID");
        envelope["requestId"]!.GetValue<string>().Should()
            .EndWith($"/{labels["trajectory_id"]!.GetValue<string>()}/1", "首轮 step=1，轨迹与 labels 一致");
        // toolConfig：不再注入默认 functionCallingConfig（官方抓包未见该默认值）。
        request.ContainsKey("toolConfig").Should().BeFalse();

        // 官方身份词占据 systemInstruction；用户文本以 USER_REQUEST 包装。
        var systemText = request["systemInstruction"]!["parts"]!.AsArray()[0]!["text"]!.GetValue<string>();
        systemText.Should().StartWith("<identity>\nYou are Antigravity");
        var firstUserText = request["contents"]!.AsArray()[0]!["parts"]!.AsArray()
            .Select(p => p!["text"]?.GetValue<string>())
            .FirstOrDefault(t => t?.Contains("<USER_REQUEST>") == true);
        firstUserText.Should().Contain("hello antigravity");
        firstUserText.Should().Contain("<ADDITIONAL_METADATA>");

        // claude 系列不支持预填充：末尾 model 消息剥离。
        var contents = request["contents"]!.AsArray();
        contents[^1]!["role"]!.GetValue<string>().Should().Be("user");
    }

    // ============ 响应方向：Gemini → Anthropic（非流式）============

    [Fact]
    public void BuildAnthropicResponseFromGemini_maps_blocks_usage_and_stop_reason()
    {
        var geminiBody = """
        {
          "response": {
            "candidates": [ {
              "content": { "role": "model", "parts": [
                { "text": "thinking...", "thought": true, "thoughtSignature": "sig-abc" },
                { "text": "answer text" },
                { "functionCall": { "id": "fc_1", "name": "write", "args": { "path": "a.txt", "extra": null } } }
              ] },
              "finishReason": "STOP"
            } ],
            "usageMetadata": { "promptTokenCount": 120, "cachedContentTokenCount": 40, "candidatesTokenCount": 30, "thoughtsTokenCount": 10 }
          }
        }
        """;

        var result = ProxyProtocolBridge.BuildAnthropicResponseFromGemini(geminiBody, "gemini-2.5-pro");
        result.Should().NotBeNull();
        var root = JsonNode.Parse(result!)!.AsObject();
        root["type"]!.GetValue<string>().Should().Be("message");
        root["stop_reason"]!.GetValue<string>().Should().Be("tool_use");

        var content = root["content"]!.AsArray();
        content.Should().HaveCount(3);
        content[0]!["type"]!.GetValue<string>().Should().Be("thinking");
        content[0]!["thoughtSignature"]!.GetValue<string>().Should().Be("sig-abc");
        content[1]!["type"]!.GetValue<string>().Should().Be("text");
        content[2]!["type"]!.GetValue<string>().Should().Be("tool_use");
        content[2]!["input"]!["path"]!.GetValue<string>().Should().Be("a.txt");
        content[2]!["input"]!.AsObject().ContainsKey("extra").Should().BeFalse("tool_use 入参中的 null 字段需剔除");
        var usage = root["usage"]!.AsObject();
        usage["input_tokens"]!.GetValue<int>().Should().Be(80);
        usage["cache_read_input_tokens"]!.GetValue<int>().Should().Be(40);
        usage["output_tokens"]!.GetValue<int>().Should().Be(40);
    }

    [Fact]
    public void BuildAnthropicResponseFromGemini_max_tokens_maps_stop_reason()
    {
        var geminiBody = """
        {
          "candidates": [ {
            "content": { "role": "model", "parts": [ { "text": "partial" } ] },
            "finishReason": "MAX_TOKENS"
          } ]
        }
        """;

        var result = ProxyProtocolBridge.BuildAnthropicResponseFromGemini(geminiBody, "m");
        JsonNode.Parse(result!)!["stop_reason"]!.GetValue<string>().Should().Be("max_tokens");
    }

    [Fact]
    public void BuildAnthropicResponseFromGemini_filters_skip_signature_placeholder()
    {
        var geminiBody = """
        {
          "candidates": [ {
            "content": { "role": "model", "parts": [
              { "text": "...", "thoughtSignature": "skip_thought_signature_validator" },
              { "text": "real answer" }
            ] },
            "finishReason": "STOP"
          } ]
        }
        """;

        var result = ProxyProtocolBridge.BuildAnthropicResponseFromGemini(geminiBody, "m");
        var content = JsonNode.Parse(result!)!["content"]!.AsArray();
        content.Should().HaveCount(1);
        content[0]!["text"]!.GetValue<string>().Should().Be("real answer");
    }

    // ============ 响应方向：Gemini → OpenAI（非流式）============

    [Fact]
    public void BuildOpenAiResponseFromGemini_maps_message_and_tool_calls()
    {
        var geminiBody = """
        {
          "response": {
            "candidates": [ {
              "content": { "role": "model", "parts": [
                { "text": "deep thought", "thought": true },
                { "text": "the answer" },
                { "functionCall": { "id": "fc_9", "name": "read", "args": { "path": "x" } } }
              ] },
              "finishReason": "STOP"
            } ],
            "usageMetadata": { "promptTokenCount": 50, "cachedContentTokenCount": 10, "candidatesTokenCount": 5 }
          }
        }
        """;

        var result = ProxyProtocolBridge.BuildOpenAiResponseFromGemini(geminiBody, "gemini-2.5-flash");
        result.Should().NotBeNull();
        var root = JsonNode.Parse(result!)!.AsObject();
        root["object"]!.GetValue<string>().Should().Be("chat.completion");
        var choice = root["choices"]!.AsArray()[0]!.AsObject();
        choice["finish_reason"]!.GetValue<string>().Should().Be("tool_calls");
        var message = choice["message"]!.AsObject();
        message["content"]!.GetValue<string>().Should().Be("the answer");
        message["reasoning_content"]!.GetValue<string>().Should().Be("deep thought");
        message["tool_calls"]!.AsArray()[0]!["function"]!["name"]!.GetValue<string>().Should().Be("read");
        root["usage"]!["prompt_tokens"]!.GetValue<int>().Should().Be(50);
        root["usage"]!["prompt_tokens_details"]!["cached_tokens"]!.GetValue<int>().Should().Be(10);
    }

    // ============ 流式：Gemini SSE → Anthropic 事件 ============

    [Fact]
    public void ConvertGeminiSseChunkToAnthropic_emits_full_event_sequence()
    {
        var state = new ProxyProtocolBridge.GeminiToAnthropicStreamState();
        var output = new System.Text.StringBuilder();

        output.Append(ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(
            """{ "response": { "candidates": [ { "content": { "parts": [ { "text": "let me think", "thought": true } ] } } ] } }""",
            "gemini-2.5-pro", state));
        output.Append(ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(
            """{ "response": { "candidates": [ { "content": { "parts": [ { "text": "final answer" } ] } } ] } }""",
            "gemini-2.5-pro", state));
        output.Append(ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(
            """{ "response": { "candidates": [ { "content": { "parts": [ { "functionCall": { "id": "fc_1", "name": "write", "args": { "path": "a" } } } ] }, "finishReason": "STOP" } ], "usageMetadata": { "promptTokenCount": 30, "cachedContentTokenCount": 5, "candidatesTokenCount": 7 } } }""",
            "gemini-2.5-pro", state));
        output.Append(ProxyProtocolBridge.CompleteGeminiToAnthropicStream(state));

        var text = output.ToString();
        text.Should().Contain("event: message_start");
        text.Should().Contain("\"thinking_delta\"");
        text.Should().Contain("\"text_delta\"");
        text.Should().Contain("\"final answer\"");
        text.Should().Contain("\"tool_use\"");
        text.Should().Contain("\"input_json_delta\"");
        text.Should().Contain("event: content_block_stop");
        text.Should().Contain("event: message_delta");
        text.Should().Contain("event: message_stop");
        // usage：input = 30-5=25，output = 7。
        text.Should().Contain("\"input_tokens\":25");
        text.Should().Contain("\"output_tokens\":7");
        text.Should().Contain("\"cache_read_input_tokens\":5");
        // STOP + tool_use → tool_use 停止原因。
        text.Should().Contain("\"stop_reason\":\"tool_use\"");
    }

    [Fact]
    public void ConvertGeminiSseChunkToAnthropic_splits_thinking_block_on_signature_change()
    {
        var state = new ProxyProtocolBridge.GeminiToAnthropicStreamState();
        var first = ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(
            """{ "candidates": [ { "content": { "parts": [ { "text": "part1", "thought": true, "thoughtSignature": "sig1" } ] } } ] }""",
            "m", state);
        var second = ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(
            """{ "candidates": [ { "content": { "parts": [ { "text": "part2", "thought": true, "thoughtSignature": "sig2" } ] } } ] }""",
            "m", state);

        var firstText = first.ToString();
        var secondText = second.ToString();
        firstText.Should().Contain("\"thoughtSignature\":\"sig1\"");
        secondText.Should().Contain("\"thoughtSignature\":\"sig2\"");
        // 签名变化必须关闭旧块再开新块。
        secondText.Should().Contain("event: content_block_stop", "签名变化时先关闭上一个 thinking 块");
    }

    // ============ 流式：Gemini SSE → OpenAI 聚合 ============

    [Fact]
    public void BuildOpenAiStreamingResponseFromGemini_produces_chunks_with_done()
    {
        var sseText = string.Join("\n\n",
            "data: " + """{ "response": { "candidates": [ { "content": { "parts": [ { "text": "hello " } ] } } ] } }""",
            "data: " + """{ "response": { "candidates": [ { "content": { "parts": [ { "text": "world" } ] }, "finishReason": "STOP" } ], "usageMetadata": { "promptTokenCount": 9, "candidatesTokenCount": 2 } } }""",
            "");

        var result = ProxyProtocolBridge.BuildOpenAiStreamingResponseFromGemini(sseText, "gemini-2.5-flash");
        result.Should().NotBeNull();
        result.Should().Contain("\"content\":\"hello \"");
        result.Should().Contain("\"content\":\"world\"");
        result.Should().Contain("\"finish_reason\":\"stop\"");
        result.Should().Contain("data: [DONE]");
        result.Should().Contain("\"prompt_tokens\":9");
    }

    // ============ 响应分派：AdaptResponseBodyForClient ============

    [Fact]
    public void AdaptResponseBodyForClient_dispatches_gemini_for_all_client_protocols()
    {
        var geminiBody = """
        {
          "candidates": [ { "content": { "role": "model", "parts": [ { "text": "hi" } ] }, "finishReason": "STOP" } ]
        }
        """;

        var anthropic = ProxyProtocolBridge.AdaptResponseBodyForClient("Anthropic", "Gemini", geminiBody, false, "m", 0, 0, 0);
        anthropic.Should().Contain("\"type\":\"message\"");

        var openAi = ProxyProtocolBridge.AdaptResponseBodyForClient("OpenAI", "Gemini", geminiBody, false, "m", 0, 0, 0);
        openAi.Should().Contain("\"chat.completion\"");

        var responses = ProxyProtocolBridge.AdaptResponseBodyForClient("Responses", "Gemini", geminiBody, false, "m", 0, 0, 0);
        responses.Should().Contain("\"status\":\"completed\"", "Responses 客户端经 Anthropic 桥链转为完成态响应");
        responses.Should().Contain("hi");
    }

    [Fact]
    public void AdaptResponseBodyForClient_gemini_stream_aggregates()
    {
        var sseText = string.Join("\n\n",
            "data: " + """{ "candidates": [ { "content": { "parts": [ { "text": "abc" } ] } } ] }""",
            "data: " + """{ "candidates": [ { "content": { "parts": [ { "text": "def" } ] }, "finishReason": "STOP" } ] }""",
            "");

        var anthropic = ProxyProtocolBridge.AdaptResponseBodyForClient("Anthropic", "Gemini", sseText, true, "m", 0, 0, 0);
        anthropic.Should().Contain("event: message_start");
        anthropic.Should().Contain("event: message_stop");

        var openAi = ProxyProtocolBridge.AdaptResponseBodyForClient("OpenAI", "Gemini", sseText, true, "m", 0, 0, 0);
        openAi.Should().Contain("data: [DONE]");
    }

    // ============ usage 提取（Gemini usageMetadata 口径）============

    [Fact]
    public void ExtractUsageFromElement_gemini_returns_fresh_input_and_full_output()
    {
        var usage = JsonSerializer.Deserialize<JsonElement>(
            """{ "promptTokenCount": 200, "cachedContentTokenCount": 60, "candidatesTokenCount": 25, "thoughtsTokenCount": 15 }""");

        var (input, cached, output) = ProxyProtocolBridge.ExtractUsageFromElement(usage, "Gemini");
        input.Should().Be(140);
        cached.Should().Be(60);
        output.Should().Be(40);
    }

    // ============ 修复回归：跨块工具索引 / 空内容兜底 / 签名占位过滤 ============

    [Fact]
    public void ConvertGeminiSseChunkToOpenAi_tool_call_index_increments_across_chunks()
    {
        var state = new ProxyProtocolBridge.GeminiToOpenAiStreamState();
        var first = ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(
            """{ "candidates": [ { "content": { "parts": [ { "functionCall": { "id": "fc_a", "name": "a", "args": {} } } ] } } ] }""",
            "m", "chatcmpl-x", state);
        var second = ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(
            """{ "candidates": [ { "content": { "parts": [ { "functionCall": { "id": "fc_b", "name": "b", "args": {} } } ] } } ] }""",
            "m", "chatcmpl-x", state);

        first.Should().Contain("\"index\":0");
        second.Should().Contain("\"index\":1", "跨块的第二个工具调用不能复用 index 0，否则客户端会把它拼进第一个调用");
    }

    [Fact]
    public void PrepareRequestBody_gemini_whitespace_only_messages_falls_back_to_default_content()
    {
        var anthropicBody = """
        {
          "model": "m",
          "max_tokens": 100,
          "system": "sys",
          "messages": [ { "role": "user", "content": "   " } ]
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "Anthropic", "Gemini", anthropicBody, "gemini-2.5-pro", enableStreaming: false, targetBaseUrl: StandardGeminiBaseUrl);

        var request = ParseEnvelope(result)["request"]!.AsObject();
        var contents = request["contents"]!.AsArray();
        contents.Should().HaveCount(1);
        contents[0]!["parts"]!.AsArray()[0]!["text"]!.GetValue<string>().Should().NotBeNullOrWhiteSpace();
        // 兜底消息存在时 systemInstruction 不受影响。
        request["systemInstruction"].Should().NotBeNull();
    }

    [Fact]
    public void ConvertGeminiSseChunkToOpenAi_tracks_usage_across_chunks()
    {
        var state = new ProxyProtocolBridge.GeminiToOpenAiStreamState();
        ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(
            """{ "candidates": [ { "content": { "parts": [ { "text": "a" } ] } } ], "usageMetadata": { "promptTokenCount": 10, "candidatesTokenCount": 2 } }""",
            "m", "chatcmpl-x", state);
        ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(
            """{ "candidates": [ { "content": { "parts": [] }, "finishReason": "STOP" } ], "usageMetadata": { "promptTokenCount": 30, "cachedContentTokenCount": 6, "candidatesTokenCount": 5 } }""",
            "m", "chatcmpl-x", state);

        state.InputTokens.Should().Be(24);
        state.CachedTokens.Should().Be(6);
        state.OutputTokens.Should().Be(5);
        state.FinishReason.Should().Be("STOP");
    }

    [Fact]
    public void ConvertGeminiSseChunkToOpenAi_preserves_usage_when_later_chunk_is_partial()
    {
        var state = new ProxyProtocolBridge.GeminiToOpenAiStreamState();
        ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(
            """{ "candidates": [ { "content": { "parts": [ { "text": "a" } ] } } ], "usageMetadata": { "promptTokenCount": 30, "cachedContentTokenCount": 6, "candidatesTokenCount": 5, "thoughtsTokenCount": 2 } }""",
            "m", "chatcmpl-x", state);
        ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(
            """{ "candidates": [ { "content": { "parts": [], "role": "model" }, "finishReason": "STOP" } ], "usageMetadata": { "totalTokenCount": 43 } }""",
            "m", "chatcmpl-x", state);

        state.InputTokens.Should().Be(24);
        state.CachedTokens.Should().Be(6);
        state.OutputTokens.Should().Be(7);
        state.FinishReason.Should().Be("STOP");
    }

    [Fact]
    public void ConvertGeminiSseChunkToOpenAi_accepts_string_and_null_usage_values()
    {
        var state = new ProxyProtocolBridge.GeminiToOpenAiStreamState();

        ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(
            """{ "candidates": [ { "content": { "parts": [ { "text": "ok" } ] } } ], "usageMetadata": { "promptTokenCount": "30", "cachedContentTokenCount": null, "candidatesTokenCount": "5", "thoughtsTokenCount": 2 } }""",
            "m", "chatcmpl-x", state);

        state.InputTokens.Should().Be(30);
        state.CachedTokens.Should().Be(0);
        state.OutputTokens.Should().Be(7);
    }

    [Fact]
    public void CompleteGeminiToOpenAiStream_is_idempotent()
    {
        var state = new ProxyProtocolBridge.GeminiToOpenAiStreamState { FinishReason = "STOP" };
        var first = ProxyProtocolBridge.CompleteGeminiToOpenAiStream("m", "chatcmpl-x", state);
        var second = ProxyProtocolBridge.CompleteGeminiToOpenAiStream("m", "chatcmpl-x", state);
        first.Should().Contain("data: [DONE]");
        second.Should().BeNull("收尾块只允许发送一次");
    }

    // ============ 封套与工具 schema清理 ============

    [Fact]
    public void CleanJsonSchemaForGemini_resolves_ref_and_flattens_all_of()
    {
        // 通过 tools 间接验证：$ref 与 allOf 需要被解析/拍平（Code Assist 不支持原样透传）。
        var anthropicBody = """
        {
          "model": "m",
          "max_tokens": 100,
          "messages": [ { "role": "user", "content": "hi" } ],
          "tools": [ { "name": "t", "input_schema": {
            "$defs": { "Path": { "type": "string" } },
            "allOf": [
              { "type": "object", "properties": { "path": { "$ref": "#/$defs/Path" }, "n": { "type": [ "integer", "null" ] } } }
            ]
          } } ]
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "Anthropic", "Gemini", anthropicBody, "gemini-2.5-pro", enableStreaming: false, targetBaseUrl: StandardGeminiBaseUrl);

        var declaration = ParseEnvelope(result)["request"]!["tools"]!.AsArray()[0]!["functionDeclarations"]!.AsArray()[0]!.AsObject();
        var schemaText = declaration["parameters"]!.ToJsonString();
        schemaText.Should().NotContain("$ref", "$ref 需解析后内联");
        schemaText.Should().NotContain("allOf", "allOf 需拍平");
        schemaText.Should().Contain("\"path\"");
        schemaText.Should().Contain("\"n\"");
    }

    [Fact]
    public void CleanJsonSchemaForGemini_rejects_required_properties_that_are_unspecified()
    {
        // 覆盖上游报 requires unspecified property 'title' 场景：
        // 客户端声明了 required: ["title", "validProp"]，但 properties 字典中只有 "validProp"。
        // 桥接层必须自动将不存在的 "title" 从 required 数组中剥离，避免 Google 报 400 INVALID_ARGUMENT。
        var openAiBody = """
        {
          "model": "1M",
          "messages": [ { "role": "user", "content": "hi" } ],
          "tools": [
            {
              "type": "function",
              "function": {
                "name": "deepseek_tool",
                "parameters": {
                  "type": "object",
                  "properties": {
                    "meta": {
                      "type": "object",
                      "properties": {
                        "phases": {
                          "type": "object",
                          "properties": {
                            "items": {
                              "type": "object",
                              "properties": {
                                "description": { "type": "string" }
                              },
                              "required": [ "title", "description" ]
                            }
                          }
                        }
                      }
                    }
                  }
                }
              }
            }
          ]
        }
        """;

        Action act = () => ProxyProtocolBridge.PrepareRequestBody(
            "OpenAI", "Gemini", openAiBody, "gemini-2.5-pro", enableStreaming: false, targetBaseUrl: AntigravityBaseUrl);
        act.Should().Throw<ProtocolConversionException>().WithMessage("*requires an unspecified property*");
    }

    [Fact]
    public void PrepareRequestBody_openai_to_gemini_rejects_malformed_arguments()
    {
        // 历史工具参数损坏时，不能替换成空对象。
        var openAiBody = """
        {
          "model": "1M",
          "messages": [
            { "role": "user", "content": "hello" },
            { "role": "assistant", "content": null, "tool_calls": [
              { "id": "call_1", "type": "function", "function": { "name": "edit", "arguments": "{\"truncated\": \"..." } }
            ] },
            { "role": "tool", "tool_call_id": "call_1", "content": "file updated" },
            { "role": "user", "content": "first user follow up" },
            { "role": "user", "content": "second user follow up" }
          ]
        }
        """;

        Action act = () => ProxyProtocolBridge.PrepareRequestBody(
            "OpenAI", "Gemini", openAiBody, "gemini-3.7-flash-high", enableStreaming: true,
            targetBaseUrl: AntigravityBaseUrl, geminiProjectId: "test-proj");
        act.Should().Throw<ProtocolConversionException>().WithMessage("*invalid JSON*");
    }

    [Fact]
    public void PrepareRequestBody_openai_to_gemini_synchronizes_mismatched_tool_response_names()
    {
        // 客户端在 tool 消息中传错了 name（如 name=read 但对应的 call 为 pwsh），
        // 协议桥自动按 tool_call_id 同步修正 functionResponse.name 为 pwsh。
        var openAiBody = """
        {
          "model": "1M",
          "messages": [
            { "role": "user", "content": "hello" },
            { "role": "assistant", "content": null, "tool_calls": [
              { "id": "call_123", "type": "function", "function": { "name": "pwsh", "arguments": "{}" } }
            ] },
            { "role": "tool", "tool_call_id": "call_123", "name": "read", "content": "executed" },
            { "role": "user", "content": "continue" }
          ]
        }
        """;

        var result = ProxyProtocolBridge.PrepareRequestBody(
            "OpenAI", "Gemini", openAiBody, "gemini-3.7-flash-high", enableStreaming: true,
            targetBaseUrl: AntigravityBaseUrl, geminiProjectId: "test-proj");

        var envelope = ParseEnvelope(result);
        envelope["model"]!.GetValue<string>().Should().Be("gemini-3.7-flash-tiered");
        var contents = envelope["request"]!["contents"]!.AsArray();
        var resp = contents[2]!["parts"]!.AsArray()[0]!["functionResponse"]!.AsObject();
        resp["name"]!.GetValue<string>().Should().Be("pwsh");
    }

    // ============ PC-02/05/07/11：协议语义保真回归（protocol-conversion-assessment-20261122 第一批修复）============

    [Fact]
    public void Developer_role_promotes_to_system_instruction_for_gemini()
    {
        var openAiBody = """
        {
          "model": "m",
          "messages": [
            { "role": "developer", "content": "dev instructions" },
            { "role": "user", "content": "hi" }
          ]
        }
        """;
        var result = ProxyProtocolBridge.BuildGeminiInnerFromOpenAi(JsonNode.Parse(openAiBody)!.AsObject(), "m");
        var system = result["systemInstruction"]!["parts"]!.AsArray();
        system.Should().HaveCount(1);
        system[0]!["text"]!.GetValue<string>().Should().Be("dev instructions");
        // developer 不得再落入 contents 作为 user 消息（指令层级不得降级）。
        result["contents"]!.AsArray().Should().HaveCount(1);
        result["contents"]!.AsArray()[0]!["role"]!.GetValue<string>().Should().Be("user");
    }

    [Fact]
    public void System_and_developer_order_is_preserved_in_gemini_system_instruction()
    {
        var openAiBody = """
        {
          "model": "m",
          "messages": [
            { "role": "system", "content": "first" },
            { "role": "user", "content": "hi" },
            { "role": "developer", "content": "second" }
          ]
        }
        """;
        var result = ProxyProtocolBridge.BuildGeminiInnerFromOpenAi(JsonNode.Parse(openAiBody)!.AsObject(), "m");
        var parts = result["systemInstruction"]!["parts"]!.AsArray();
        parts.Should().HaveCount(2);
        parts[0]!["text"]!.GetValue<string>().Should().Be("first");
        parts[1]!["text"]!.GetValue<string>().Should().Be("second");
    }

    [Fact]
    public void Developer_role_promotes_to_system_field_for_anthropic()
    {
        var openAiBody = """
        {
          "model": "m",
          "messages": [
            { "role": "developer", "content": "dev instructions" },
            { "role": "user", "content": "hi" }
          ]
        }
        """;
        var result = ProxyProtocolBridge.PrepareRequestBody("OpenAI", "Anthropic", openAiBody, "m", enableStreaming: false);
        var root = JsonNode.Parse(result)!.AsObject();
        root["system"]!.GetValue<string>().Should().Be("dev instructions");
        root["messages"]!.AsArray().Should().HaveCount(1);
        root["messages"]!.AsArray()[0]!["role"]!.GetValue<string>().Should().Be("user");
    }

    [Fact]
    public void Streaming_tool_call_completion_finishes_with_tool_calls_reason()
    {
        var state = new ProxyProtocolBridge.GeminiToOpenAiStreamState();
        ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(
            """{ "candidates": [ { "content": { "parts": [ { "functionCall": { "id": "fc_1", "name": "read", "args": { "path": "x" } } } ] }, "finishReason": "STOP" } ] }""",
            "m", "resp_1", state);
        var completion = ProxyProtocolBridge.CompleteGeminiToOpenAiStream("m", "resp_1", state);
        completion.Should().NotBeNull();
        completion.Should().Contain("\"finish_reason\":\"tool_calls\"", "流式工具调用收尾必须与非流式同口径（PC-05）");
    }

    [Fact]
    public void Gemini_request_normalization_preserves_trailing_whitespace()
    {
        var openAiBody = """
        { "model": "m", "messages": [ { "role": "user", "content": "preserve spaces \n\n" } ] }
        """;
        var inner = ProxyProtocolBridge.BuildGeminiInnerFromOpenAi(JsonNode.Parse(openAiBody)!.AsObject(), "m");
        ProxyProtocolBridge.NormalizeGeminiInner(inner, "m");
        var text = inner["contents"]!.AsArray()[0]!["parts"]!.AsArray()[0]!["text"]!.GetValue<string>();
        text.Should().Be("preserve spaces \n\n", "尾部空白是代码/Markdown 语义的一部分，不得清除（PC-07）");
    }

    [Fact]
    public void Whitespace_only_text_delta_is_not_dropped_in_anthropic_stream()
    {
        var state = new ProxyProtocolBridge.GeminiToAnthropicStreamState();
        var output = ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(
            """{ "candidates": [ { "content": { "parts": [ { "text": "line1" } ] } } ] }""", "m", state)
            + ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(
            """{ "candidates": [ { "content": { "parts": [ { "text": " \n    " } ] } } ] }""", "m", state);
        output.Should().Contain("\"text\":\" \\n    \"", "纯空白分片必须产生 text_delta（PC-07）");
    }

    [Fact]
    public void Gemini_error_envelope_is_not_converted_to_empty_success()
    {
        ProxyProtocolBridge.BuildOpenAiResponseFromGemini("""{"error":{"code":500,"message":"oops","status":"INTERNAL"}}""", "m")
            .Should().BeNull("错误封套必须按转换失败处理（调用方保留 fallback），不得包装成空成功响应（PC-11）");
        ProxyProtocolBridge.BuildAnthropicResponseFromGemini("""{"response":{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}}""", "m")
            .Should().BeNull("封套内的 error 同样不得转换为成功 message（PC-11）");
    }

    [Fact]
    public void Gemini_prompt_block_feedback_without_candidates_is_not_converted_to_success()
    {
        ProxyProtocolBridge.BuildOpenAiResponseFromGemini("""{"candidates":[],"promptFeedback":{"blockReason":"SAFETY"}}""", "m")
            .Should().BeNull("内容阻断且无候选不是可转换的成功响应（PC-11）");
    }

    // ============ 指纹级对齐（2026-11-23 批次：CLI 人格/封套/包装/端点统一）============

    [Fact]
    public void BuildOpenAiResponseFromGemini_aggregates_sse_body_into_single_completion()
    {
        const string sse =
            "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"你\"}]}}],\"usageMetadata\":{\"promptTokenCount\":30,\"cachedContentTokenCount\":6,\"candidatesTokenCount\":5}}}\n\n" +
            "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"好\"},{\"functionCall\":{\"id\":\"fc_1\",\"name\":\"read\",\"args\":{\"path\":\"x\"}}}]},\"finishReason\":\"STOP\"}]}}\n\n";

        var result = ProxyProtocolBridge.BuildOpenAiResponseFromGemini(sse, "m");
        result.Should().NotBeNull("SSE 形态的响应体必须自动聚合（非流式客户端消费 alt=sse 上游）");
        var root = JsonNode.Parse(result!)!.AsObject();
        root["object"]!.GetValue<string>().Should().Be("chat.completion");
        var choice = root["choices"]!.AsArray()[0]!.AsObject();
        choice["finish_reason"]!.GetValue<string>().Should().Be("tool_calls", "聚合路径与非流式同口径");
        choice["message"]!["content"]!.GetValue<string>().Should().Be("你好");
        choice["message"]!["tool_calls"]!.AsArray()[0]!["function"]!["name"]!.GetValue<string>().Should().Be("read");
        root["usage"]!["prompt_tokens"]!.GetValue<int>().Should().Be(24);
    }

    [Fact]
    public void BuildAnthropicResponseFromGemini_aggregates_sse_body_into_single_message()
    {
        const string sse =
            "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"answer\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":30,\"cachedContentTokenCount\":6,\"candidatesTokenCount\":5}}}\n\n";

        var result = ProxyProtocolBridge.BuildAnthropicResponseFromGemini(sse, "m");
        result.Should().NotBeNull();
        var root = JsonNode.Parse(result!)!.AsObject();
        root["type"]!.GetValue<string>().Should().Be("message");
        root["stop_reason"]!.GetValue<string>().Should().Be("end_turn");
        root["content"]!.AsArray()[0]!["text"]!.GetValue<string>().Should().Be("answer");
        root["usage"]!["input_tokens"]!.GetValue<int>().Should().Be(24);
    }

    [Fact]
    public void Sse_aggregation_returns_null_for_truncated_stream()
    {
        const string truncated = "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]}}]}}\n\n";
        ProxyProtocolBridge.BuildOpenAiResponseFromGemini(truncated, "m").Should().BeNull("截断流不得聚合为成功响应");
        ProxyProtocolBridge.BuildAnthropicResponseFromGemini(truncated, "m").Should().BeNull();
    }

    [Fact]
    public void MapAntigravityModelEnum_maps_verified_slug_and_falls_back_to_slug()
    {
        ProxyProtocolBridge.MapAntigravityModelEnum("gemini-4-neon-high").Should().Be("MODEL_PLACEHOLDER_M532");
        ProxyProtocolBridge.MapAntigravityModelEnum("gemini-4-neon-xhigh").Should().Be("gemini-4-neon-xhigh", "未验证映射保留 slug");
        ProxyProtocolBridge.MapAntigravityModelEnum(null).Should().Be("MODEL_PLACEHOLDER_UNSPECIFIED");
    }

    [Fact]
    public void Empty_messages_are_rejected_instead_of_placeholder_turn()
    {
        var openAiBody = """{"model":"m","messages":[]}""";
        var act = () => ProxyProtocolBridge.BuildGeminiInnerFromOpenAi(JsonNode.Parse(openAiBody)!.AsObject(), "m");
        act.Should().Throw<ProtocolConversionException>("官方客户端从不合成用户轮次");
    }

    [Fact]
    public void Assistant_first_prefill_is_rejected_for_gemini_upstream()
    {
        var openAiBody = """{"model":"m","messages":[{"role":"assistant","content":"prefill"},{"role":"user","content":"hi"}]}""";
        var inner = ProxyProtocolBridge.BuildGeminiInnerFromOpenAi(JsonNode.Parse(openAiBody)!.AsObject(), "m");
        var act = () => ProxyProtocolBridge.NormalizeGeminiInner(inner, "m");
        act.Should().Throw<ProtocolConversionException>("官方客户端不支持 assistant 开头的预填充");
    }
}

