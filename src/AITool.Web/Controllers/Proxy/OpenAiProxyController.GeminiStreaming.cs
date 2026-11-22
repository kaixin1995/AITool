using System.Net.WebSockets;
using System.Text;
using System.Text.Json;
using AITool.Application.Proxy;
using AITool.Application.UsageLogs;
using AITool.Infrastructure.Proxy;
using Microsoft.AspNetCore.Mvc;
using AITool.Protocol;
using AITool.Web.Services;

namespace AITool.Web.Controllers.Proxy;

/// <summary>
/// 承载 Gemini 上游（Antigravity）的流式协议桥接逻辑：
/// Gemini SSE → OpenAI Chat / Responses 客户端事件流。
/// </summary>
public sealed partial class OpenAiProxyController
{
    /// <summary>
    /// 把 Gemini 上游流式响应转换为 OpenAI Chat Completions SSE 返回给客户端。
    /// </summary>
    private async Task<StreamForwardOutcome> ForwardGeminiStreamAsOpenAiAsync(
        ProxyForwardRequest forwardRequest,
        string modelName,
        CancellationToken cancellationToken)
    {
        if (!Response.HasStarted)
        {
            Response.StatusCode = StatusCodes.Status200OK;
            Response.ContentType = "text/event-stream";
            Response.Headers.CacheControl = "no-cache";
            Response.Headers.Connection = "keep-alive";
        }

        var responseBuilder = new StringBuilder();
        var pendingSseLines = new List<string>();
        var startedWriting = false;
        var receivedDoneEvent = false;
        var state = new ProxyProtocolBridge.GeminiToOpenAiStreamState();
        var responseId = $"chatcmpl-{Guid.NewGuid():N}";

        async Task WriteChunkAsync(string chunk, CancellationToken token)
        {
            if (string.IsNullOrEmpty(chunk))
            {
                return;
            }

            if (responseBuilder.Length < ProxyForwardConstants.MaxStreamBodyCaptureChars) { responseBuilder.Append(chunk); }
            await CommitReferenceOutputAsync(chunk, token);
            startedWriting = true;
            await Response.WriteAsync(chunk, token);
            _referenceOutputExposed = true;
            await Response.Body.FlushAsync(token);
        }

        async Task FlushGeminiBlockAsync(CancellationToken token)
        {
            if (!TryExtractSseDataPayload(pendingSseLines, out var payload))
            {
                pendingSseLines.Clear();
                return;
            }

            pendingSseLines.Clear();
            if (string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
            {
                receivedDoneEvent = true;
                return;
            }

            var converted = ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(payload, modelName, responseId, state);
            await WriteChunkAsync(converted ?? string.Empty, token);
        }

        var result = await _forwardService.ForwardStreamingAsync(
            forwardRequest,
            async (line, token) =>
            {
                if (string.IsNullOrEmpty(line))
                {
                    await FlushGeminiBlockAsync(token);
                    return;
                }

                pendingSseLines.Add(line);
            },
            cancellationToken);

        if (pendingSseLines.Count > 0)
        {
            await FlushGeminiBlockAsync(cancellationToken);
        }

        // Gemini 通常以 EOF 结束；finishReason 只表示候选结束，不证明后续用量已收齐。
        // 中断/转换失败判定必须先于成功收尾写出：一旦发出 finish_reason+[DONE] 就无法再向客户端表达失败。
        if (result.Success && state.FinishReason is null)
        {
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= startedWriting
                ? "stream interrupted before finishReason"
                : "stream ended before any gemini candidate";
        }

        if (result.Success && state.ConversionFailed)
        {
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= "gemini stream conversion failed";
        }

        if (result.Success)
        {
            await WriteChunkAsync(ProxyProtocolBridge.CompleteGeminiToOpenAiStream(modelName, responseId, state) ?? string.Empty, cancellationToken);
        }

        result.ResponseBody = responseBuilder.ToString();
        result.IsStreaming = true;
        result.HasStartedStreaming = startedWriting;
        result.InputTokens = state.InputTokens;
        result.CachedTokens = state.CachedTokens;
        result.OutputTokens = state.OutputTokens;

        if (!result.Success && startedWriting)
        {
            result.IsStreamInterrupted = true;
        }

        // 正常收尾的 CompleteGeminiToOpenAiStream 已包含 [DONE]；未执行收尾时才补发，
        // 避免正常完成重复发送，同时让中断或完成后取消的客户端不再等待终止符。
        if (startedWriting && !state.Completed)
        {
            if (result.ErrorMessage?.StartsWith("reply_loop:", StringComparison.Ordinal) == true)
                await Response.TryWriteTerminatorAsync("data: {\"error\":{\"code\":\"reply_loop\",\"message\":\"Repeated model output was stopped.\"}}\n\n", cancellationToken);
            else if (!result.Success)
                await Response.TryWriteTerminatorAsync("data: {\"error\":{\"code\":\"stream_interrupted\",\"message\":\"Upstream stream ended before completion.\"}}\n\n", cancellationToken);
            await Response.TryWriteTerminatorAsync("data: [DONE]\n\n", cancellationToken);
        }

        return new StreamForwardOutcome
        {
            Result = result,
            CanFallback = !startedWriting && _referenceOutputError is null,
            // 只有上游明确的流终止符能在取消结果中证明整个响应已结束。
            UpstreamCompleted = receivedDoneEvent
        };
    }

    /// <summary>
    /// 把 Gemini 上游流式响应转换为 Responses API 事件流返回给客户端。
    /// 链路：Gemini SSE →（协议层状态机）→ Anthropic 事件 →（既有桥）→ Responses 事件。
    /// </summary>
    private async Task<StreamForwardOutcome> ForwardGeminiStreamAsResponsesAsync(
        ProxyForwardRequest forwardRequest,
        string modelName,
        CancellationToken cancellationToken)
    {
        if (!Response.HasStarted)
        {
            Response.StatusCode = StatusCodes.Status200OK;
            Response.ContentType = "text/event-stream";
            Response.Headers.CacheControl = "no-cache";
            Response.Headers.Connection = "keep-alive";
        }

        var responseBuilder = new StringBuilder();
        var pendingSseLines = new List<string>();
        var startedWriting = false;
        var geminiState = new ProxyProtocolBridge.GeminiToAnthropicStreamState();
        var responsesState = new ChatToResponsesStreamState
        {
            Model = forwardRequest.TargetModelName
        };
        ProxyProtocolBridge.ConfigureResponsesTools(responsesState, forwardRequest.RequestBody);

        async Task WriteChunkAsync(string chunk, CancellationToken token)
        {
            if (string.IsNullOrEmpty(chunk))
            {
                return;
            }

            if (responseBuilder.Length < ProxyForwardConstants.MaxStreamBodyCaptureChars) { responseBuilder.Append(chunk); }
            await CommitReferenceOutputAsync(chunk, token);
            startedWriting = true;
            await Response.WriteAsync(chunk, token);
            _referenceOutputExposed = true;
            await Response.Body.FlushAsync(token);
        }

        async Task FlushGeminiBlockAsync(CancellationToken token)
        {
            if (!TryExtractSseDataPayload(pendingSseLines, out var payload))
            {
                pendingSseLines.Clear();
                return;
            }

            pendingSseLines.Clear();
            if (string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
            {
                return;
            }

            // 单个 Gemini 块可能产出多个 Anthropic 事件（message_start + block_start + delta...），
            // 逐事件送入既有 Anthropic→Responses 桥。
            var anthropicSse = ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(payload, modelName, geminiState);
            if (string.IsNullOrEmpty(anthropicSse))
            {
                return;
            }

            foreach (var block in anthropicSse.Replace("\r\n", "\n", StringComparison.Ordinal)
                         .Split("\n\n", StringSplitOptions.RemoveEmptyEntries))
            {
                var lines = block.Split('\n', StringSplitOptions.RemoveEmptyEntries).ToList();
                if (!TryExtractSseEventPayload(lines, out var eventName, out var eventPayload))
                {
                    continue;
                }

                var responsesChunk = ProxyProtocolBridge.ConvertAnthropicStreamChunkToResponses(eventName, eventPayload, responsesState);
                if (!string.IsNullOrEmpty(responsesChunk))
                {
                    await WriteChunkAsync(responsesChunk, token);
                }
            }
        }

        var result = await _forwardService.ForwardStreamingAsync(
            forwardRequest,
            async (line, token) =>
            {
                if (string.IsNullOrEmpty(line))
                {
                    await FlushGeminiBlockAsync(token);
                    return;
                }

                pendingSseLines.Add(line);
            },
            cancellationToken);

        if (pendingSseLines.Count > 0)
        {
            await FlushGeminiBlockAsync(cancellationToken);
        }

        // 流结束：仅在成功拿到上游 finishReason 且逐块转换未失败时才补齐 Anthropic 收尾并桥接 response.completed；
        // 无条件合成会使 responsesState.Done 必然为 true，架空下方的中断判定（PC-01）。
        if (result.Success && geminiState.FinishReason is not null && !geminiState.ConversionFailed && !responsesState.ConversionFailed)
        {
            var closing = ProxyProtocolBridge.CompleteGeminiToAnthropicStream(geminiState);
            foreach (var block in closing.Replace("\r\n", "\n", StringComparison.Ordinal)
                         .Split("\n\n", StringSplitOptions.RemoveEmptyEntries))
            {
                var lines = block.Split('\n', StringSplitOptions.RemoveEmptyEntries).ToList();
                if (!TryExtractSseEventPayload(lines, out var eventName, out var eventPayload))
                {
                    continue;
                }

                var responsesChunk = ProxyProtocolBridge.ConvertAnthropicStreamChunkToResponses(eventName, eventPayload, responsesState);
                if (!string.IsNullOrEmpty(responsesChunk))
                {
                    await WriteChunkAsync(responsesChunk, cancellationToken);
                }
            }
        }

        result.ResponseBody = responseBuilder.ToString();
        result.IsStreaming = true;
        result.HasStartedStreaming = startedWriting;
        result.InputTokens = geminiState.InputTokens;
        result.CachedTokens = geminiState.CachedTokens;
        result.OutputTokens = geminiState.OutputTokens;

        if (result.Success && !responsesState.Done)
        {
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= startedWriting
                ? "stream interrupted before response.completed"
                : "stream ended before any response event";
        }

        if (responsesState.Done)
        {
            result.IsStreamInterrupted = false;
            result.ErrorMessage = null;
        }

        if (!result.Success && startedWriting)
        {
            result.IsStreamInterrupted = true;
        }

        if (result.IsStreamInterrupted && startedWriting)
        {
            await Response.TryWriteTerminatorAsync(ResponsesStreamFailure(responsesState), cancellationToken);
        }

        return new StreamForwardOutcome
        {
            Result = result,
            CanFallback = !startedWriting && _referenceOutputError is null
        };
    }

    /// <summary>
    /// 把 Gemini 上游流式响应桥接为 Responses WebSocket JSON 消息返回给客户端。
    /// 链路：Gemini SSE → Anthropic 事件 → Responses 事件 → WebSocket JSON。
    /// </summary>
    private async Task<StreamForwardOutcome> ForwardGeminiResponsesAsWebSocketAsync(
        WebSocket webSocket,
        ProxyForwardRequest forwardRequest,
        string modelName,
        CancellationToken cancellationToken)
    {
        var responseBuilder = new StringBuilder();
        var pendingSseLines = new List<string>();
        var startedWriting = false;
        var completedOutputJson = "[]";
        var geminiState = new ProxyProtocolBridge.GeminiToAnthropicStreamState();
        var responsesState = new ChatToResponsesStreamState
        {
            Model = forwardRequest.TargetModelName
        };
        ProxyProtocolBridge.ConfigureResponsesTools(responsesState, forwardRequest.RequestBody);

        async Task WriteAnthropicEventsAsResponsesAsync(string anthropicSse, CancellationToken token)
        {
            foreach (var block in anthropicSse.Replace("\r\n", "\n", StringComparison.Ordinal)
                         .Split("\n\n", StringSplitOptions.RemoveEmptyEntries))
            {
                var lines = block.Split('\n', StringSplitOptions.RemoveEmptyEntries).ToList();
                if (!TryExtractSseEventPayload(lines, out var eventName, out var eventPayload))
                {
                    continue;
                }

                var responsesChunk = ProxyProtocolBridge.ConvertAnthropicStreamChunkToResponses(eventName, eventPayload, responsesState);
                if (string.IsNullOrEmpty(responsesChunk))
                {
                    continue;
                }

                foreach (var wsPayload in ExtractWebSocketJsonPayloadsFromSseText(responsesChunk))
                {
                    if (TryExtractResponsesCompletedOutput(wsPayload, out var outputJson))
                    {
                        completedOutputJson = outputJson;
                    }

                    if (responseBuilder.Length < ProxyForwardConstants.MaxStreamBodyCaptureChars) { responseBuilder.AppendLine(wsPayload); }
                    await CommitReferenceOutputAsync(wsPayload, token);
                    startedWriting = true;
                    await SendWebSocketJsonPayloadAsync(webSocket, wsPayload, token);
                    _referenceOutputExposed = true;
                }
            }
        }

        async Task FlushGeminiBlockAsync(CancellationToken token)
        {
            if (!TryExtractSseDataPayload(pendingSseLines, out var payload))
            {
                pendingSseLines.Clear();
                return;
            }

            pendingSseLines.Clear();
            if (string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
            {
                return;
            }

            var anthropicSse = ProxyProtocolBridge.ConvertGeminiSseChunkToAnthropic(payload, modelName, geminiState);
            if (!string.IsNullOrEmpty(anthropicSse))
            {
                await WriteAnthropicEventsAsResponsesAsync(anthropicSse, token);
            }
        }

        var result = await _forwardService.ForwardStreamingAsync(
            forwardRequest,
            async (line, token) =>
            {
                if (string.IsNullOrEmpty(line))
                {
                    await FlushGeminiBlockAsync(token);
                    return;
                }

                pendingSseLines.Add(line);
            },
            cancellationToken);

        if (pendingSseLines.Count > 0)
        {
            await FlushGeminiBlockAsync(cancellationToken);
        }

        // 流结束：仅在成功拿到 finishReason 且逐块转换未失败时才补齐收尾并桥接 response.completed（PC-01）。
        // 中断/失败且已向客户端写出内容时，发送 response.failed 终态，不伪装完成；未写出内容则留给外层 fallback；
        // 客户端已断开（取消）时不发送，避免对失效连接抛出发送异常。
        if (result.Success && geminiState.FinishReason is not null && !geminiState.ConversionFailed && !responsesState.ConversionFailed)
        {
            await WriteAnthropicEventsAsResponsesAsync(ProxyProtocolBridge.CompleteGeminiToAnthropicStream(geminiState), cancellationToken);
        }
        else if (startedWriting && !result.IsCanceled)
        {
            foreach (var wsPayload in ExtractWebSocketJsonPayloadsFromSseText(ResponsesStreamFailure(responsesState)))
            {
                await SendWebSocketJsonPayloadAsync(webSocket, wsPayload, cancellationToken);
            }
        }

        result.ResponseBody = responseBuilder.ToString();
        result.IsStreaming = true;
        result.HasStartedStreaming = startedWriting;
        result.InputTokens = geminiState.InputTokens;
        result.CachedTokens = geminiState.CachedTokens;
        result.OutputTokens = geminiState.OutputTokens;

        if (result.Success && !responsesState.Done)
        {
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= startedWriting
                ? "stream interrupted before response.completed"
                : "stream ended before any response event";
        }

        if (responsesState.Done)
        {
            result.IsStreamInterrupted = false;
            result.ErrorMessage = null;
        }

        return new StreamForwardOutcome
        {
            Result = result,
            CanFallback = !startedWriting && _referenceOutputError is null,
            CompletedOutputJson = completedOutputJson
        };
    }
}
