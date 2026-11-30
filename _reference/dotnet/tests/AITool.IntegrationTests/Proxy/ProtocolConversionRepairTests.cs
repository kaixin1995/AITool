using System.Text.Json.Nodes;
using AITool.Protocol;
using FluentAssertions;

namespace AITool.IntegrationTests.Proxy;

public sealed class ProtocolConversionRepairTests
{
    [Fact]
    public void Gemini_stream_error_after_finish_is_not_success()
    {
        var chat = new ProxyProtocolBridge.GeminiToOpenAiStreamState();
        var anthropic = new ProxyProtocolBridge.GeminiToAnthropicStreamState();
        const string completed = """{"candidates":[{"content":{"parts":[{"text":"partial"}]},"finishReason":"STOP"}]}""";
        const string error = """{"error":{"code":500,"message":"oops"}}""";
        ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(completed, "m", "id", chat);
        ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(error, "m", "id", chat);
        ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(completed, "m", anthropic);
        ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(error, "m", anthropic);
        chat.ConversionFailed.Should().BeTrue();
        anthropic.ConversionFailed.Should().BeTrue();
        var sse = $"data: {completed}\n\ndata: {error}\n\n";
        ProxyProtocolBridge.BuildOpenAiStreamingResponseFromGemini(sse, "m").Should().BeNull();
        ProxyProtocolBridge.BuildAnthropicStreamingResponseFromGemini(sse, "m").Should().BeNull();
    }

    [Theory]
    [InlineData("{\"promptFeedback\":{\"blockReason\":\"SAFETY\"}}")]
    [InlineData("{\"candidates\":[{\"finishReason\":\"MALFORMED_FUNCTION_CALL\"}]}")]
    [InlineData("{invalid")]
    [InlineData("[]")]
    public void Gemini_invalid_or_blocked_stream_fails_without_success_terminal(string payload)
    {
        var chat = new ProxyProtocolBridge.GeminiToOpenAiStreamState();
        var anthropic = new ProxyProtocolBridge.GeminiToAnthropicStreamState();
        ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(payload, "m", "id", chat);
        ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(payload, "m", anthropic);
        chat.ConversionFailed.Should().BeTrue();
        anthropic.ConversionFailed.Should().BeTrue();
        ProxyProtocolBridge.BuildOpenAiStreamingResponseFromGemini($"data: {payload}\n\n", "m").Should().BeNull();
        ProxyProtocolBridge.BuildAnthropicStreamingResponseFromGemini($"data: {payload}\n\n", "m").Should().BeNull();
    }

    [Fact]
    public void Partial_usage_preserves_prompt_total_for_both_streams()
    {
        var chat = new ProxyProtocolBridge.GeminiToOpenAiStreamState();
        var anthropic = new ProxyProtocolBridge.GeminiToAnthropicStreamState();
        const string prompt = """{"usageMetadata":{"promptTokenCount":50}}""";
        const string cache = """{"usageMetadata":{"cachedContentTokenCount":10,"candidatesTokenCount":5},"candidates":[{"finishReason":"STOP"}]}""";
        foreach (var chunk in new[] { prompt, cache })
        {
            ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(chunk, "m", "id", chat);
            ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(chunk, "m", anthropic);
        }
        chat.InputTokens.Should().Be(40);
        anthropic.InputTokens.Should().Be(40);
        chat.CachedTokens.Should().Be(10);
        var terminal = ProxyProtocolBridge.CompleteGeminiToOpenAiStream("m", "id", chat)!;
        terminal.Should().Contain("\"prompt_tokens\":50").And.Contain("\"total_tokens\":55");
    }

    [Fact]
    public void Missing_stream_usage_is_not_fabricated_as_zero()
    {
        var state = new ProxyProtocolBridge.GeminiToOpenAiStreamState { FinishReason = "STOP" };
        ProxyProtocolBridge.CompleteGeminiToOpenAiStream("m", "id", state).Should().Contain("\"usage\":null");
    }

    [Fact]
    public void Responses_and_chat_structured_formats_and_function_strict_roundtrip()
    {
        const string input = """{"input":"hi","text":{"format":{"type":"json_schema","name":"out","strict":true,"schema":{"type":"object"}}},"tools":[{"type":"function","name":"run","strict":true,"parameters":{"type":"object"}}]}""";
        var chatText = ProxyProtocolBridge.ConvertResponsesRequestToChat(input, "m", false);
        var chat = JsonNode.Parse(chatText)!;
        chat["response_format"]!["json_schema"]!["name"]!.ToString().Should().Be("out");
        chat["response_format"]!["json_schema"]!["strict"]!.GetValue<bool>().Should().BeTrue();
        chat["tools"]![0]!["function"]!["strict"]!.GetValue<bool>().Should().BeTrue();
        var responses = JsonNode.Parse(ProxyProtocolBridge.ConvertChatRequestToResponses(chatText, "m", false))!;
        responses["text"]!["format"]!["type"]!.ToString().Should().Be("json_schema");
        responses["text"]!["format"]!["name"]!.ToString().Should().Be("out");
        responses["text"]!["format"]!["schema"]!["type"]!.ToString().Should().Be("object");
        responses["tools"]![0]!["strict"]!.GetValue<bool>().Should().BeTrue();
    }

    [Fact]
    public void Responses_to_gemini_maps_non_strict_schema_and_rejects_strict()
    {
        const string input = """{"input":"hi","text":{"format":{"type":"json_schema","name":"out","schema":{"type":"object","properties":{"value":{"type":"string"}}}}}}""";
        var result = JsonNode.Parse(ProxyProtocolBridge.PrepareRequestBody("Responses", "Gemini", input, "gemini-3-pro", false))!;
        result["request"]!["generationConfig"]!["responseMimeType"]!.ToString().Should().Be("application/json");
        result["request"]!["generationConfig"]!["responseSchema"]!["properties"]!["value"]!["type"]!.ToString().Should().Be("string");
        var strict = input.Replace("\"name\":\"out\"", "\"name\":\"out\",\"strict\":true");
        Action act = () => ProxyProtocolBridge.PrepareRequestBody("Responses", "Gemini", strict, "gemini-3-pro", false);
        act.Should().Throw<ProtocolConversionException>();
        var constrained = input.Replace("\"type\":\"object\"", "\"type\":\"object\",\"additionalProperties\":false");
        Action constrainedAct = () => ProxyProtocolBridge.PrepareRequestBody("Responses", "Gemini", constrained, "gemini-3-pro", false);
        constrainedAct.Should().Throw<ProtocolConversionException>().WithMessage("*additionalProperties*");
    }

    [Theory]
    [InlineData("OpenAI")]
    [InlineData("Anthropic")]
    [InlineData("Gemini")]
    public void Built_in_responses_tools_are_not_silently_discarded(string target)
    {
        const string input = """{"input":"hi","tools":[{"type":"file_search","vector_store_ids":["vs_1"]}]}""";
        Action act = () => ProxyProtocolBridge.PrepareRequestBody("Responses", target, input, "m", false);
        act.Should().Throw<ProtocolConversionException>();
    }

    [Fact]
    public void Antigravity_rejects_explicit_parameters_the_wrapper_cannot_preserve()
    {
        const string input = """{"messages":[{"role":"user","content":"hi"}],"stop":"END"}""";
        Action act = () => ProxyProtocolBridge.PrepareRequestBody("OpenAI", "Gemini", input, "m", false,
            targetBaseUrl: "https://daily-cloudcode-pa.googleapis.com");
        act.Should().Throw<ProtocolConversionException>().WithMessage("*stop sequences*");
    }

    [Fact]
    public void Chat_to_anthropic_maps_stop_and_validates_budget()
    {
        const string input = """{"messages":[{"role":"user","content":"hi"}],"stop":"END","max_tokens":2048,"reasoning_effort":"high"}""";
        var result = JsonNode.Parse(ProxyProtocolBridge.PrepareRequestBody("OpenAI", "Anthropic", input, "m", false))!;
        result["stop_sequences"]![0]!.ToString().Should().Be("END");
        result["thinking"]!["budget_tokens"]!.GetValue<int>().Should().Be(2047);
        var small = input.Replace("2048", "100");
        Action act = () => ProxyProtocolBridge.PrepareRequestBody("OpenAI", "Anthropic", small, "m", false);
        act.Should().Throw<ProtocolConversionException>();
        var noMax = """{"messages":[{"role":"user","content":"hi"}]}""";
        JsonNode.Parse(ProxyProtocolBridge.PrepareRequestBody("OpenAI", "Anthropic", noMax, "m", false))!["max_tokens"]!.GetValue<int>().Should().Be(8192);
    }
}
