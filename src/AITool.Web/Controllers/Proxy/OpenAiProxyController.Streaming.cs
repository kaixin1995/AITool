using System.Net.WebSockets;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using AITool.Application.Proxy;
using AITool.Application.Sites;
using AITool.Application.UsageLogs;
using AITool.Infrastructure.Proxy;
using Microsoft.AspNetCore.Mvc;
using AITool.Protocol;
using AITool.Web.Services;

namespace AITool.Web.Controllers.Proxy;

/// <summary>
/// 承载 OpenAI 代理流式转发、SSE 透传和跨协议流式桥接逻辑。
/// </summary>
public sealed partial class OpenAiProxyController
{
    /// <summary>
    /// 透传 OpenAI Responses SSE，并逐条转换成 WebSocket JSON 消息返回给客户端。
    /// </summary>
    /// <param name="webSocket">已经完成鉴权并接受的下游 WebSocket 连接。</param>
    /// <param name="forwardRequest">已经完成路由选择和请求体准备的上游转发请求。</param>
    /// <param name="cancellationToken">用于中断当前 WebSocket 转发的取消令牌。</param>
    /// <param name="payloadConverter">可选的上游 SSE 数据转换器，用于将 Chat Completions 事件转换为 Responses 事件。</param>
    /// <param name="responsesState">可选的 Chat 转换状态，用于流结束时输出已等待用量的终态。</param>
    /// <returns>返回本轮 WebSocket 流式转发结果和可用于续传的输出内容。</returns>
    private async Task<StreamForwardOutcome> ForwardOpenAiResponsesAsWebSocketAsync(
        WebSocket webSocket,
        ProxyForwardRequest forwardRequest,
        CancellationToken cancellationToken,
        Func<string, string>? payloadConverter = null,
        ChatToResponsesStreamState? responsesState = null)
    {
        var responseBuilder = new StringBuilder();
        var pendingSseLines = new List<string>();
        var startedWriting = false;
        var completedOutputJson = "[]";
        var inputTokens = 0;
        var cachedTokens = 0;
        var outputTokens = 0;
        var mergedUsage = new ResponsesUsageAccumulator();
        var receivedDoneEvent = false;
        var receivedErrorEvent = false;
        var outputCollector = new ResponsesWsOutputCollector();

        async Task FlushSseBlockAsync(CancellationToken token)
        {
            // 上游 SSE 以空行作为事件边界，这里按完整事件块转成一条 WebSocket 消息。
            if (pendingSseLines.Count == 0)
            {
                return;
            }

            if (receivedErrorEvent)
            {
                pendingSseLines.Clear();
                return;
            }

            if (TryExtractSseDataPayload(pendingSseLines, out var payload))
            {
                if (string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase) && payloadConverter is null)
                {
                    receivedDoneEvent = true;
                }
                else
                {
                    try
                    {
                        using var errorDoc = JsonDocument.Parse(payload);
                        var root = errorDoc.RootElement;
                        receivedErrorEvent = root.ValueKind == JsonValueKind.Object
                            && ((root.TryGetProperty("error", out var error) && error.ValueKind == JsonValueKind.Object)
                                || (root.TryGetProperty("type", out var type) && type.ValueKind == JsonValueKind.String
                                    && type.GetString() is "error" or "response.failed"));
                    }
                    catch (JsonException) { }
                    if (receivedErrorEvent && payloadConverter is not null)
                    {
                        if (responsesState is not null) { responsesState.ConversionFailed = true; responsesState.StopReason = "error"; }
                        pendingSseLines.Clear();
                        return;
                    }
                    mergedUsage.Observe(payload);
                    cachedTokens = (mergedUsage.CacheRead ?? 0) + (mergedUsage.CacheWrite ?? 0);
                    if (mergedUsage.TotalInput.HasValue) inputTokens = Math.Max(0, mergedUsage.TotalInput.Value - cachedTokens);
                    outputTokens = mergedUsage.Output ?? outputTokens;
                    var responsePayload = payloadConverter is null ? payload : payloadConverter(payload);
                    if (payloadConverter is not null && responsePayload.Contains("event: response.failed", StringComparison.Ordinal))
                        receivedDoneEvent = false;
                    if (string.IsNullOrWhiteSpace(responsePayload))
                    {
                        pendingSseLines.Clear();
                        return;
                    }

                    IEnumerable<string> responsePayloads = payloadConverter is null
                        ? [responsePayload]
                        : ExtractWebSocketJsonPayloadsFromSseText(responsePayload);
                    foreach (var convertedPayload in responsePayloads)
                    {
                        if (outputCollector.Observe(convertedPayload, out var outputJson))
                        {
                            // 保存完整 output（若上游 response.completed.output 为空，则由 output_item.done / delta 重建）。
                            completedOutputJson = outputJson;
                            receivedDoneEvent = true;
                        }

                        if (responseBuilder.Length < ProxyForwardConstants.MaxStreamBodyCaptureChars) { responseBuilder.AppendLine(convertedPayload); }
                        await CommitReferenceOutputAsync(convertedPayload, token);
                        startedWriting = true;
                        await SendWebSocketJsonPayloadAsync(webSocket, convertedPayload, token);
                        _referenceOutputExposed = true;
                    }
                }
            }

            pendingSseLines.Clear();
        }

        var result = await _forwardService.ForwardStreamingAsync(
            forwardRequest,
            async (line, token) =>
            {
                if (string.IsNullOrEmpty(line))
                {
                    await FlushSseBlockAsync(token);
                    return;
                }

                pendingSseLines.Add(line);
            },
            cancellationToken);

        if (pendingSseLines.Count > 0)
        {
            await FlushSseBlockAsync(cancellationToken);
        }

        if (!result.IsCanceled && !cancellationToken.IsCancellationRequested && responsesState?.ConversionFailed == false
            && (result.Success || result.IsStreamInterrupted) && responsesState.PendingChatCompletion is not null)
        {
            foreach (var payload in ExtractWebSocketJsonPayloadsFromSseText(ProxyProtocolBridge.FlushChatResponsesCompletion(responsesState)))
            {
                if (outputCollector.Observe(payload, out var outputJson)) { completedOutputJson = outputJson; receivedDoneEvent = true; }
                await CommitReferenceOutputAsync(payload, cancellationToken);
                await SendWebSocketJsonPayloadAsync(webSocket, payload, cancellationToken);
                if (responseBuilder.Length < ProxyForwardConstants.MaxStreamBodyCaptureChars) responseBuilder.AppendLine(payload);
                startedWriting = true;
                _referenceOutputExposed = true;
            }
        }

        result.RawUpstreamResponseBody ??= result.ResponseBody;
        result.ResponseBody = responseBuilder.ToString();
        result.IsStreaming = true;
        result.HasStartedStreaming = startedWriting;
        if (mergedUsage.CacheRead.HasValue || mergedUsage.CacheWrite.HasValue) result.CachedTokens = cachedTokens;
        if (mergedUsage.TotalInput.HasValue) result.InputTokens = Math.Max(0, mergedUsage.TotalInput.Value - result.CachedTokens);
        if (mergedUsage.Output.HasValue) result.OutputTokens = outputTokens;

        if (receivedErrorEvent)
        {
            receivedDoneEvent = false;
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= "Upstream stream returned an error event.";
        }

        if (responsesState is not null && (responsesState.ConversionFailed || responsesState.StopReason == "error"))
        {
            receivedDoneEvent = false;
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= "The upstream response did not finish successfully.";
        }

        if (result.Success && !receivedDoneEvent)
        {
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= startedWriting
                ? "stream interrupted before response.completed"
                : "stream ended before any response event";
        }

        if (receivedDoneEvent)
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

    /// <summary>
    /// 将 Anthropic SSE 事件桥接为 Responses WebSocket JSON 消息返回给客户端。
    /// </summary>
    /// <param name="webSocket">已经完成鉴权并接受的下游 WebSocket 连接。</param>
    /// <param name="forwardRequest">已经完成路由选择和 Anthropic 请求体准备的上游转发请求。</param>
    /// <param name="modelName">客户端请求使用的模型名称。</param>
    /// <param name="cancellationToken">用于中断当前 WebSocket 转发的取消令牌。</param>
    /// <returns>返回本轮 WebSocket 流式桥接结果和可用于续传的输出内容。</returns>
    private async Task<StreamForwardOutcome> ForwardAnthropicResponsesAsWebSocketAsync(
        WebSocket webSocket,
        ProxyForwardRequest forwardRequest,
        string modelName,
        CancellationToken cancellationToken)
    {
        var responseBuilder = new StringBuilder();
        var pendingSseLines = new List<string>();
        var startedWriting = false;
        var completedOutputJson = "[]";
        var inputTokens = 0;
        var cachedTokens = 0;
        var cacheReadTokens = 0;
        var cacheCreationTokens = 0;
        var outputTokens = 0;
        var responsesState = new ChatToResponsesStreamState
        {
            Model = forwardRequest.TargetModelName
        };
        ProxyProtocolBridge.ConfigureResponsesTools(responsesState, forwardRequest.RequestBody);

        async Task FlushAnthropicBlockAsync(CancellationToken token)
        {
            // Anthropic SSE 带 event 名称，必须保留事件类型才能转换为 Responses 事件。
            if (!TryExtractSseEventPayload(pendingSseLines, out var eventName, out var payload))
            {
                pendingSseLines.Clear();
                return;
            }

            pendingSseLines.Clear();
            if (string.IsNullOrEmpty(payload) || string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
            {
                return;
            }

            try
            {
                using var doc = JsonDocument.Parse(payload);
                UpdateAnthropicUsageFromSseEvent(eventName, doc.RootElement, ref inputTokens, ref cacheReadTokens, ref cacheCreationTokens, ref outputTokens);
                cachedTokens = cacheReadTokens + cacheCreationTokens;
            }
            catch
            {
            }

            // 累积原始 Anthropic 正文，不受 64KB 诊断副本限制。
            var responsesSse = ProxyProtocolBridge.ConvertAnthropicStreamChunkToResponses(eventName, payload, responsesState);
            if (string.IsNullOrEmpty(responsesSse))
            {
                return;
            }

            foreach (var wsPayload in ExtractWebSocketJsonPayloadsFromSseText(responsesSse))
            {
                // 桥接后的 Responses SSE 需要拆成单条 JSON，再逐条写入 WebSocket。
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

        var result = await _forwardService.ForwardStreamingAsync(
            forwardRequest,
            async (line, token) =>
            {
                if (string.IsNullOrEmpty(line))
                {
                    await FlushAnthropicBlockAsync(token);
                    return;
                }

                pendingSseLines.Add(line);
            },
            cancellationToken);

        if (pendingSseLines.Count > 0)
        {
            await FlushAnthropicBlockAsync(cancellationToken);
        }

        result.RawUpstreamResponseBody ??= result.ResponseBody;
        result.ResponseBody = responseBuilder.ToString();
        result.IsStreaming = true;
        result.HasStartedStreaming = startedWriting;
        result.InputTokens = inputTokens;
        result.CachedTokens = cachedTokens;
        result.OutputTokens = outputTokens;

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

    /// <summary>
    /// 把 Anthropic 流式响应转换为 Responses API 流式事件后返回给客户端。
    /// </summary>
    /// <param name="forwardRequest">已经完成路由选择和 Anthropic 请求体准备的上游转发请求。</param>
    /// <param name="modelName">客户端请求使用的模型名称。</param>
    /// <param name="cancellationToken">用于中断当前流式转发的取消令牌。</param>
    /// <returns>返回 Responses SSE 转换后的流式转发结果。</returns>
    private async Task<StreamForwardOutcome> ForwardAnthropicStreamAsResponsesAsync(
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

        // 先走 Anthropic → OpenAI 的流式转换，收集完整响应后转为 Responses 事件
        var responseBuilder = new StringBuilder();
        var pendingSseLines = new List<string>();
        var startedWriting = false;
        var inputTokens = 0;
        var cachedTokens = 0;
        var cacheReadTokens = 0;
        var cacheCreationTokens = 0;
        var outputTokens = 0;

        // Responses 流式状态
        var responsesState = new ChatToResponsesStreamState
        {
            Model = forwardRequest.TargetModelName
        };
        ProxyProtocolBridge.ConfigureResponsesTools(responsesState, forwardRequest.RequestBody);

        async Task FlushAnthropicSseBlockAsync(CancellationToken token)
        {
            // Responses 桥接依赖 Anthropic 事件名来生成对应的 response.* 事件。
            if (!TryExtractSseEventPayload(pendingSseLines, out var eventName, out var payload))
            {
                pendingSseLines.Clear();
                return;
            }

            pendingSseLines.Clear();
            if (string.IsNullOrEmpty(payload) || string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
            {
                return;
            }

            // 累积原始 Anthropic 正文，不受 64KB 诊断副本限制。
            // 直接把 Anthropic SSE 事件转为 Responses 事件
            var responsesChunk = ProxyProtocolBridge.ConvertAnthropicStreamChunkToResponses(eventName, payload, responsesState);
            if (!string.IsNullOrEmpty(responsesChunk))
            {
                if (responseBuilder.Length < ProxyForwardConstants.MaxStreamBodyCaptureChars) { responseBuilder.Append(responsesChunk); }
                await CommitReferenceOutputAsync(responsesChunk, token);
                startedWriting = true;
                await Response.WriteAsync(responsesChunk, token);
                _referenceOutputExposed = true;
                await Response.Body.FlushAsync(token);
            }

            // 提取用量
            try
            {
                using var doc = JsonDocument.Parse(payload);
                var root = doc.RootElement;
                UpdateAnthropicUsageFromSseEvent(eventName, root, ref inputTokens, ref cacheReadTokens, ref cacheCreationTokens, ref outputTokens);
                cachedTokens = cacheReadTokens + cacheCreationTokens;
            }
            catch
            {
            }
        }

        var result = await _forwardService.ForwardStreamingAsync(
            forwardRequest,
            async (line, token) =>
            {
                if (string.IsNullOrEmpty(line))
                {
                    await FlushAnthropicSseBlockAsync(token);
                    return;
                }

                pendingSseLines.Add(line);
            },
            cancellationToken);

        if (pendingSseLines.Count > 0)
        {
            await FlushAnthropicSseBlockAsync(cancellationToken);
        }

        result.RawUpstreamResponseBody ??= result.ResponseBody;
        result.ResponseBody = responseBuilder.ToString();
        result.IsStreaming = true;
        result.HasStartedStreaming = startedWriting;
        result.InputTokens = inputTokens;
        result.CachedTokens = cachedTokens;
        result.OutputTokens = outputTokens;

        if (result.Success && !responsesState.Done && startedWriting)
        {
            result.Success = false;
            result.IsStreamInterrupted = true;
            result.ErrorMessage ??= "stream interrupted before response.completed";
        }

        // 控制器层检测到 Responses 转换正常完成时，清除基础设施层可能误设的中断标记
        if (responsesState.Done)
        {
            result.IsStreamInterrupted = false;
            result.ErrorMessage = null;
        }

        if (!result.Success && startedWriting)
        {
            result.IsStreamInterrupted = true;
        }

        // 流中断但已开始写入时，向客户端补发终止信号避免挂起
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

    /// <summary>Merge Anthropic cumulative usage buckets without subtracting cache.</summary>
    private static void UpdateAnthropicUsageFromSseEvent(string eventName, JsonElement root,
        ref int inputTokens, ref int cacheReadTokens, ref int cacheCreationTokens, ref int outputTokens)
    {
        var usage = string.Equals(eventName, "message_start", StringComparison.OrdinalIgnoreCase)
            && root.TryGetProperty("message", out var message) && message.ValueKind == JsonValueKind.Object
            && message.TryGetProperty("usage", out var start) && start.ValueKind == JsonValueKind.Object ? start
            : string.Equals(eventName, "message_delta", StringComparison.OrdinalIgnoreCase)
                && root.TryGetProperty("usage", out var delta) && delta.ValueKind == JsonValueKind.Object ? delta : default;
        if (usage.ValueKind != JsonValueKind.Object) return;
        if (usage.TryGetProperty("input_tokens", out var input) && input.ValueKind == JsonValueKind.Number) inputTokens = input.GetInt32();
        if (usage.TryGetProperty("cache_read_input_tokens", out var read) && read.ValueKind == JsonValueKind.Number) cacheReadTokens = read.GetInt32();
        if (usage.TryGetProperty("cache_creation_input_tokens", out var write) && write.ValueKind == JsonValueKind.Number) cacheCreationTokens = write.GetInt32();
        if (usage.TryGetProperty("output_tokens", out var output) && output.ValueKind == JsonValueKind.Number) outputTokens = output.GetInt32();
    }

    /// <summary>
    /// 透传 OpenAI 原生流式响应，并在透传过程中提取用量信息。
    /// </summary>
    /// <param name="forwardRequest">已经完成路由选择和协议准备的上游转发请求。</param>
    /// <param name="cancellationToken">用于中断当前流式转发的取消令牌。</param>
    /// <param name="sseBlockConverter">可选的 SSE 块转换器，用于在写入客户端前改写单个数据块。</param>
    /// <param name="responsesState">Responses 转换状态，用于识别未完成或失败的上游流。</param>
    /// <returns>返回流式转发结果，并标记是否还能继续 fallback 到下一条路由。</returns>
    private async Task<StreamForwardOutcome> ForwardOpenAiStreamPassthroughAsync(
        ProxyForwardRequest forwardRequest,
        CancellationToken cancellationToken,
        Func<string, string>? sseBlockConverter = null,
        ChatToResponsesStreamState? responsesState = null)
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
        var receivedErrorEvent = false;
        var inputTokens = 0;
        var cachedTokens = 0;
        var outputTokens = 0;
        var mergedUsage = new ResponsesUsageAccumulator();
        // 首包蓄流（默认关闭）：扣住开头的热身块，出现内容块才写客户端，扩大可回退窗口。
        var headBuffer = await TryCreateSseHeadBufferAsync(cancellationToken);

        async Task WriteChunkDirectAsync(string chunk, CancellationToken token)
        {
            if (responseBuilder.Length < ProxyForwardConstants.MaxStreamBodyCaptureChars) { responseBuilder.Append(chunk); }
            await CommitReferenceOutputAsync(chunk, token);
            startedWriting = true;
            await Response.WriteAsync(chunk, token);
            _referenceOutputExposed = true;
            await Response.Body.FlushAsync(token);
        }

        async Task WriteRawSseBlockAsync(List<string> lines, CancellationToken token)
        {
            if (lines.Count == 0)
            {
                return;
            }

            var chunkBuilder = new StringBuilder();
            foreach (var line in lines)
            {
                chunkBuilder.Append(line).Append('\n');
            }

            chunkBuilder.Append('\n');
            var chunk = chunkBuilder.ToString();
            if (sseBlockConverter is not null)
            {
                // legacy Completions 复用同一透传链路，只在写出前转换单个 SSE 块。
                chunk = sseBlockConverter(chunk);
            }
            if (string.IsNullOrEmpty(chunk)) return;

            if (headBuffer is not null)
            {
                if (headBuffer.TryHold(chunk))
                {
                    // 扣住：诊断捕获照记，但不写客户端、不置 startedWriting（保留回退窗口）。
                    if (responseBuilder.Length < ProxyForwardConstants.MaxStreamBodyCaptureChars) { responseBuilder.Append(chunk); }
                    return;
                }

                headBuffer.Release();
                foreach (var held in headBuffer.Drain())
                {
                    await WriteChunkDirectAsync(held, token);
                }
            }

            await WriteChunkDirectAsync(chunk, token);
        }

        async Task FlushOpenAiSseBlockAsync(CancellationToken token)
        {
            // 每块不再无条件 JSON 解析：usage 与完成事件都先做子串命中，命中才解析。
            // 语义与逐块解析完全一致（无 "usage" 子串的块本来也提取不到任何统计），
            // 常规增量块的每块开销从"一次全量 Parse"降为"两次 IndexOf 扫描"。
            if (pendingSseLines.Count == 0)
            {
                return;
            }
            if (receivedErrorEvent)
            {
                pendingSseLines.Clear();
                return;
            }

            if (TryExtractSseDataPayload(pendingSseLines, out var payload))
            {
                if (string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
                {
                    receivedDoneEvent = true;
                }
                else
                {
                    try
                    {
                        using var errorDoc = JsonDocument.Parse(payload);
                        var root = errorDoc.RootElement;
                        receivedErrorEvent = root.ValueKind == JsonValueKind.Object
                            && ((root.TryGetProperty("error", out var error) && error.ValueKind == JsonValueKind.Object)
                                || (root.TryGetProperty("type", out var type) && type.ValueKind == JsonValueKind.String
                                    && type.GetString() is "error" or "response.failed"));
                    }
                    catch (JsonException) { }
                    if (payload.Contains("\"usage\"", StringComparison.Ordinal))
                    {
                        mergedUsage.Observe(payload);
                        cachedTokens = (mergedUsage.CacheRead ?? 0) + (mergedUsage.CacheWrite ?? 0);
                        if (mergedUsage.TotalInput.HasValue) inputTokens = Math.Max(0, mergedUsage.TotalInput.Value - cachedTokens);
                        outputTokens = mergedUsage.Output ?? outputTokens;
                    }

                    // 兼容 Responses API：上游可能以 response.completed 事件而非 [DONE] 结束流。
                    if (!receivedDoneEvent && payload.Contains("response.completed", StringComparison.Ordinal))
                    {
                        try
                        {
                            using var doc = JsonDocument.Parse(payload);
                            if (doc.RootElement.TryGetProperty("type", out var typeEl)
                                && string.Equals(typeEl.GetString(), "response.completed", StringComparison.OrdinalIgnoreCase))
                            {
                                receivedDoneEvent = true;
                            }
                        }
                        catch
                        {
                        }
                    }
                }
            }

            // A Chat-to-Responses converter cannot pass a Chat error envelope as a
            // Responses event. Emit a protocol-correct failure and never flush completion.
            if (receivedErrorEvent && responsesState is not null)
            {
                responsesState.ConversionFailed = true;
                responsesState.StopReason = "error";
                if (startedWriting) await WriteChunkDirectAsync(ResponsesStreamFailure(responsesState), token);
                pendingSseLines.Clear();
                return;
            }
            await WriteRawSseBlockAsync(pendingSseLines, token);
            pendingSseLines.Clear();
        }

        var result = await _forwardService.ForwardStreamingAsync(
            forwardRequest,
            async (line, token) =>
            {
                if (string.IsNullOrEmpty(line))
                {
                    await FlushOpenAiSseBlockAsync(token);
                    return;
                }

                pendingSseLines.Add(line);
            },
            cancellationToken);

        if (pendingSseLines.Count > 0)
        {
            await FlushOpenAiSseBlockAsync(cancellationToken);
        }

        if (!result.IsCanceled && !cancellationToken.IsCancellationRequested && responsesState?.ConversionFailed == false
            && (result.Success || result.IsStreamInterrupted) && responsesState.PendingChatCompletion is not null)
        {
            var finalEvent = ProxyProtocolBridge.FlushChatResponsesCompletion(responsesState);
            if (!string.IsNullOrEmpty(finalEvent)) await WriteChunkDirectAsync(finalEvent, cancellationToken);
            receivedDoneEvent = responsesState.Done;
        }

        result.RawUpstreamResponseBody ??= result.ResponseBody;
        result.ResponseBody = responseBuilder.ToString();
        result.IsStreaming = true;
        result.HasStartedStreaming = startedWriting;
        if (mergedUsage.CacheRead.HasValue || mergedUsage.CacheWrite.HasValue) result.CachedTokens = cachedTokens;
        if (mergedUsage.TotalInput.HasValue) result.InputTokens = Math.Max(0, mergedUsage.TotalInput.Value - result.CachedTokens);
        if (mergedUsage.Output.HasValue) result.OutputTokens = outputTokens;

        if (receivedErrorEvent)
        {
            receivedDoneEvent = false;
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= "Upstream stream returned an error event.";
        }

        if (responsesState is not null && (!responsesState.Done || responsesState.ConversionFailed || responsesState.StopReason == "error"))
        {
            receivedDoneEvent = false;
            result.Success = false;
            result.ErrorMessage ??= "The upstream response did not finish successfully.";
        }

        if (result.Success && !receivedDoneEvent)
        {
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= startedWriting
                ? "stream interrupted before [DONE]"
                : "stream ended before any complete SSE event";
        }

        // 控制器层检测到流正常结束时，清除基础设施层可能误设的中断标记
        if (receivedDoneEvent)
        {
            result.IsStreamInterrupted = false;
            result.ErrorMessage = null;
        }

        if (!result.Success && startedWriting)
        {
            result.IsStreamInterrupted = true;
        }

        // 首包蓄流收尾：流最终成功时冲刷扣住的热身块；失败时丢弃——它们从未写给客户端，
        // startedWriting 保持 false，上层 CanFallback 仍为 true，可无感换下一候选。
        if (headBuffer is not null && !headBuffer.Released)
        {
            headBuffer.Release();
            if (result.Success)
            {
                foreach (var held in headBuffer.Drain())
                {
                    await WriteChunkDirectAsync(held, cancellationToken);
                }
            }
            else
            {
                headBuffer.Drain();
            }
        }

        // 流中断但已开始写入时，向客户端补发终止信号避免挂起。
        // 上游 [DONE] 已透传（receivedDoneEvent）后不再补发（其后中断会双发）；
        // IsCanceled（客户端已断开）补发无意义。
        if (result.IsStreamInterrupted && startedWriting && !result.IsCanceled && !receivedDoneEvent && !receivedErrorEvent)
        {
            if (responsesState is not null)
            {
                if (responsesState.StopReason != "error")
                    await Response.TryWriteTerminatorAsync(ResponsesStreamFailure(responsesState), cancellationToken);
            }
            else await Response.TryWriteTerminatorAsync(result.ErrorMessage?.StartsWith("reply_loop:", StringComparison.Ordinal) == true
                ? "data: {\"error\":{\"code\":\"reply_loop\",\"message\":\"Repeated model output was stopped.\"}}\n\ndata: [DONE]\n\n"
                : "data: {\"error\":{\"code\":\"upstream_stream_interrupted\",\"message\":\"Upstream stream ended before completion.\"}}\n\n", cancellationToken);
        }

        return new StreamForwardOutcome
        {
            Result = result,
            CanFallback = !startedWriting && _referenceOutputError is null,
            // 客户端在完成事件后才断开（Codex/DSH 等 CLI 的常态）：上游已按完整输出计费。
            UpstreamCompleted = receivedDoneEvent
        };
    }

    private static string ResponsesStreamFailure(ChatToResponsesStreamState state)
    {
        var failure = new JsonObject { ["type"] = "response.failed", ["response"] = new JsonObject
        {
            ["id"] = state.ResponseId, ["object"] = "response", ["status"] = "failed",
            ["error"] = new JsonObject { ["code"] = "upstream_stream_interrupted", ["message"] = "The upstream stream ended before completion." }
        } };
        return $"event: response.failed\ndata: {failure.ToJsonString()}\n\n";
    }

    /// <summary>
    /// 将一个 OpenAI Chat Completions SSE 块转换为 Responses SSE 事件。
    /// </summary>
    private static string ConvertOpenAiChatSseBlockToResponses(
        string sseBlock,
        ChatToResponsesStreamState responsesState)
    {
        var lines = sseBlock
            .Replace("\r\n", "\n", StringComparison.Ordinal)
            .Split('\n', StringSplitOptions.RemoveEmptyEntries)
            .ToList();
        if (!TryExtractSseDataPayload(lines, out var payload))
        {
            return string.Empty;
        }

        return ProxyProtocolBridge.ConvertChatStreamChunkToResponses(payload, responsesState);
    }

    /// <summary>
    /// 透传 OpenAI 流式响应并转换为 legacy Completions SSE 格式。
    /// </summary>
    /// <param name="forwardRequest">已经完成路由选择和请求体转换的上游转发请求。</param>
    /// <param name="modelName">客户端请求使用的模型名称。</param>
    /// <param name="cancellationToken">用于中断当前流式转发的取消令牌。</param>
    /// <returns>返回 legacy Completions SSE 转换后的流式转发结果。</returns>
    private async Task<StreamForwardOutcome> ForwardOpenAiStreamAsCompletionsAsync(
        ProxyForwardRequest forwardRequest,
        string modelName,
        CancellationToken cancellationToken)
    {
        // 先按 Chat Completions 方式走完整透传链路，再逐块改写为 legacy Completions SSE。
        return await ForwardOpenAiStreamPassthroughAsync(
            forwardRequest,
            cancellationToken,
            ProxyProtocolBridge.ConvertChatCompletionSseToCompletionsSse);
    }

    /// <summary>
    /// 把 Anthropic 流式响应转换成 legacy Completions SSE 格式后返回给客户端。
    /// </summary>
    /// <param name="forwardRequest">已经完成路由选择和请求体转换的上游转发请求。</param>
    /// <param name="modelName">客户端请求使用的模型名称。</param>
    /// <param name="cancellationToken">用于中断当前流式转发的取消令牌。</param>
    /// <returns>返回 legacy Completions SSE 转换后的流式转发结果。</returns>
    private async Task<StreamForwardOutcome> ForwardAnthropicStreamAsCompletionsAsync(
        ProxyForwardRequest forwardRequest,
        string modelName,
        CancellationToken cancellationToken)
    {
        // Anthropic 先桥接成 Chat Completions SSE，再通过块转换器降级为 legacy Completions SSE。
        return await ForwardAnthropicStreamAsOpenAiAsync(
            forwardRequest,
            modelName,
            cancellationToken,
            ProxyProtocolBridge.ConvertChatCompletionSseToCompletionsSse);
    }

    /// <summary>
    /// 将 Responses SSE 事件实时转换为 OpenAI Chat Completions SSE 数据块。
    /// </summary>
    /// <param name="forwardRequest">已经完成路由选择和 Responses 请求体准备的上游转发请求。</param>
    /// <param name="modelName">客户端请求使用的模型名称。</param>
    /// <param name="cancellationToken">用于中断当前流式转发的取消令牌。</param>
    /// <returns>返回转换后的 OpenAI SSE 流式转发结果。</returns>
    private async Task<StreamForwardOutcome> ForwardResponsesStreamAsOpenAiAsync(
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
        var inputTokens = 0;
        var cachedTokens = 0;
        var outputTokens = 0;
        var conversionFailed = false;
        var usage = new ResponsesUsageAccumulator();
        var responsesState = new ResponsesToChatStreamState
        {
            Model = modelName
        };
        ProxyProtocolBridge.ConfigureChatReverseToolNames(responsesState, forwardRequest.RequestBody);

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

        async Task FlushResponsesSseBlockAsync(CancellationToken token)
        {
            if (!TryExtractSseEventPayload(pendingSseLines, out var eventName, out var payload))
            {
                pendingSseLines.Clear();
                return;
            }

            pendingSseLines.Clear();
            if (string.IsNullOrWhiteSpace(payload) || string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
            {
                return;
            }

            usage.Observe(payload);
            inputTokens = usage.TotalInput.HasValue ? Math.Max(0, usage.TotalInput.Value - (usage.CacheRead ?? 0) - (usage.CacheWrite ?? 0)) : inputTokens;
            cachedTokens = (usage.CacheRead ?? 0) + (usage.CacheWrite ?? 0);
            outputTokens = usage.Output ?? outputTokens;
            responsesState.InputTokens = inputTokens;
            responsesState.CachedTokens = usage.CacheRead ?? 0;
            responsesState.CacheWriteTokens = usage.CacheWrite ?? 0;
            responsesState.OutputTokens = outputTokens;
            // 累积原始 Responses 正文，不受 64KB 诊断副本限制。
            var openAiChunk = ProxyProtocolBridge.ConvertResponsesStreamingToChat(
                $"event: {eventName}\ndata: {payload}\n\n",
                responsesState);
            if (!string.IsNullOrEmpty(openAiChunk))
            {
                await WriteChunkAsync(openAiChunk, token);
            }
            else if (responsesState.ConversionFailed)
            {
                conversionFailed = true;
            }

            if (responsesState.Completed)
            {
                receivedDoneEvent = true;
            }
        }

        var result = await _forwardService.ForwardStreamingAsync(
            forwardRequest,
            async (line, token) =>
            {
                if (string.IsNullOrEmpty(line))
                {
                    await FlushResponsesSseBlockAsync(token);
                    return;
                }

                pendingSseLines.Add(line);
            },
            cancellationToken);

        if (pendingSseLines.Count > 0)
        {
            await FlushResponsesSseBlockAsync(cancellationToken);
        }

        result.RawUpstreamResponseBody ??= result.ResponseBody;
        result.ResponseBody = responseBuilder.ToString();
        result.IsStreaming = true;
        result.HasStartedStreaming = startedWriting;
        if (usage.TotalInput.HasValue) result.InputTokens = inputTokens;
        if (usage.CacheRead.HasValue || usage.CacheWrite.HasValue) result.CachedTokens = cachedTokens;
        if (usage.Output.HasValue) result.OutputTokens = outputTokens;

        if (result.Success && conversionFailed)
        {
            result.Success = false;
            result.ErrorMessage ??= "upstream response protocol conversion failed";
            result.IsStreamInterrupted = startedWriting;
        }

        if (result.Success && !responsesState.Completed && !receivedDoneEvent)
        {
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= startedWriting
                ? "stream interrupted before response.completed"
                : "stream ended before any complete SSE event";
        }

        if (!result.Success && startedWriting)
        {
            result.IsStreamInterrupted = true;
        }

        // Responses→Chat 的转换块在 response.completed 时已自带 [DONE]（Protocol 2278）：
        // completed 已到就不再补发（即使其后上游非取消中断，也会双发）；
        // IsCanceled（客户端已断开，多数是读完 [DONE] 正常关闭）补发无意义。
        // 仅「completed 未到 + 非取消的中断」补终止符防客户端挂起。
        if (result.IsStreamInterrupted && startedWriting && !result.IsCanceled && !receivedDoneEvent)
        {
            await Response.TryWriteTerminatorAsync("data: {\"error\":{\"code\":\"upstream_stream_interrupted\",\"message\":\"Upstream stream ended before completion.\"}}\n\n", cancellationToken);
        }

        return new StreamForwardOutcome
        {
            Result = result,
            CanFallback = !startedWriting && _referenceOutputError is null,
            UpstreamCompleted = receivedDoneEvent
        };
    }

    /// <summary>
    /// 将 Anthropic 原生 SSE 事件实时转换为 OpenAI Chat Completions SSE 数据块。
    /// </summary>
    /// <param name="forwardRequest">已经完成路由选择和 Anthropic 请求体准备的上游转发请求。</param>
    /// <param name="modelName">客户端请求使用的模型名称。</param>
    /// <param name="cancellationToken">用于中断当前流式转发的取消令牌。</param>
    /// <param name="sseBlockConverter">可选的 SSE 块转换器，用于复用当前桥接逻辑输出其他 OpenAI 兼容流式格式。</param>
    /// <returns>返回转换后的 OpenAI SSE 流式转发结果。</returns>
    private async Task<StreamForwardOutcome> ForwardAnthropicStreamAsOpenAiAsync(
        ProxyForwardRequest forwardRequest,
        string modelName,
        CancellationToken cancellationToken,
        Func<string, string>? sseBlockConverter = null)
    {
        if (!Response.HasStarted)
        {
            Response.StatusCode = StatusCodes.Status200OK;
            Response.ContentType = "text/event-stream";
            Response.Headers.CacheControl = "no-cache";
            Response.Headers.Connection = "keep-alive";
        }

        var state = new AnthropicToOpenAiStreamState();
        var responseBuilder = new StringBuilder();
        var pendingSseLines = new List<string>();
        var startedWriting = false;

        async Task WriteChunkAsync(string chunk, CancellationToken token)
        {
            if (string.IsNullOrEmpty(chunk))
            {
                return;
            }

            if (sseBlockConverter is not null)
            {
                // 使用可选转换器保持桥接主流程不变，同时支持 legacy Completions 输出格式。
                chunk = sseBlockConverter(chunk);
            }

            if (responseBuilder.Length < ProxyForwardConstants.MaxStreamBodyCaptureChars) { responseBuilder.Append(chunk); }
            await CommitReferenceOutputAsync(chunk, token);
            startedWriting = true;
            await Response.WriteAsync(chunk, token);
            _referenceOutputExposed = true;
            await Response.Body.FlushAsync(token);
        }

        async Task EnsureRoleChunkAsync(CancellationToken token)
        {
            // OpenAI 流式响应需要先声明 assistant 角色，避免部分客户端拿不到首个角色块。
            if (state.RoleChunkSent)
            {
                return;
            }

            // 先发 role chunk，确保下游按标准 OpenAI SSE 增量消费。
            await WriteChunkAsync(BuildOpenAiDeltaChunk(modelName, new JsonObject
            {
                ["role"] = "assistant",
                ["content"] = string.Empty
            }), token);
            state.RoleChunkSent = true;
        }

        async Task FlushAnthropicSseBlockAsync(CancellationToken token)
        {
            // Chat Completions 桥接按事件块实时输出，避免等完整响应结束后才返回。
            if (!TryExtractSseEventPayload(pendingSseLines, out var eventName, out var payload))
            {
                pendingSseLines.Clear();
                return;
            }

            pendingSseLines.Clear();
            if (string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
            {
                return;
            }

            try
            {
                using var document = JsonDocument.Parse(payload);
                var root = document.RootElement;

                // 累积原始 Anthropic 正文，不受 64KB 诊断副本限制。
                if (string.Equals(eventName, "message_start", StringComparison.OrdinalIgnoreCase))
                {
                    if (root.TryGetProperty("message", out var message) &&
                        message.TryGetProperty("usage", out var startUsage))
                    {
                        UpdateAnthropicUsageFromElement(startUsage, state);
                    }

                    await EnsureRoleChunkAsync(token);
                    return;
                }

                if (string.Equals(eventName, "content_block_start", StringComparison.OrdinalIgnoreCase) &&
                    root.TryGetProperty("content_block", out var contentBlock))
                {
                    var blockType = contentBlock.TryGetProperty("type", out var typeElement)
                        ? typeElement.GetString()
                        : null;
                    if (string.Equals(blockType, "tool_use", StringComparison.OrdinalIgnoreCase))
                    {
                        var blockIndex = root.TryGetProperty("index", out var indexElement) && indexElement.ValueKind == JsonValueKind.Number
                            ? indexElement.GetInt32()
                            : state.ToolCalls.Count;
                        if (!state.ToolCalls.TryGetValue(blockIndex, out var toolCallState))
                        {
                            toolCallState = new AnthropicToolCallState { Index = state.ToolCalls.Count };
                            state.ToolCalls[blockIndex] = toolCallState;
                        }

                        toolCallState.Id = contentBlock.TryGetProperty("id", out var idElement) && idElement.ValueKind == JsonValueKind.String
                            ? idElement.GetString() ?? string.Empty
                            : toolCallState.Id;
                        toolCallState.Name = contentBlock.TryGetProperty("name", out var nameElement) && nameElement.ValueKind == JsonValueKind.String
                            ? nameElement.GetString() ?? string.Empty
                            : toolCallState.Name;

                        await EnsureRoleChunkAsync(token);
                        await WriteChunkAsync(BuildOpenAiToolCallChunk(modelName, new JsonArray
                        {
                            new JsonObject
                            {
                                ["index"] = toolCallState.Index,
                                ["id"] = toolCallState.Id,
                                ["type"] = "function",
                                ["function"] = new JsonObject
                                {
                                    ["name"] = toolCallState.Name,
                                    ["arguments"] = string.Empty
                                }
                            }
                        }), token);
                    }

                    return;
                }

                if (string.Equals(eventName, "content_block_delta", StringComparison.OrdinalIgnoreCase) &&
                    root.TryGetProperty("delta", out var delta))
                {
                    var deltaType = delta.TryGetProperty("type", out var deltaTypeElement)
                        ? deltaTypeElement.GetString()
                        : null;
                    if (string.Equals(deltaType, "text_delta", StringComparison.OrdinalIgnoreCase))
                    {
                        var text = delta.TryGetProperty("text", out var textElement) && textElement.ValueKind == JsonValueKind.String
                            ? textElement.GetString()
                            : null;
                        if (!string.IsNullOrEmpty(text))
                        {
                            await EnsureRoleChunkAsync(token);
                            await WriteChunkAsync(BuildOpenAiDeltaChunk(modelName, new JsonObject
                            {
                                ["content"] = text
                            }), token);
                        }

                        return;
                    }

                    if (string.Equals(deltaType, "thinking_delta", StringComparison.OrdinalIgnoreCase))
                    {
                        var thinking = delta.TryGetProperty("thinking", out var thinkingElement) && thinkingElement.ValueKind == JsonValueKind.String
                            ? thinkingElement.GetString()
                            : null;
                        if (!string.IsNullOrEmpty(thinking))
                        {
                            await EnsureRoleChunkAsync(token);
                            await WriteChunkAsync(BuildOpenAiDeltaChunk(modelName, new JsonObject
                            {
                                ["reasoning_content"] = thinking
                            }), token);
                        }

                        return;
                    }

                    if (string.Equals(deltaType, "signature_delta", StringComparison.OrdinalIgnoreCase))
                    {
                        return;
                    }

                    if (string.Equals(deltaType, "input_json_delta", StringComparison.OrdinalIgnoreCase))
                    {
                        var blockIndex = root.TryGetProperty("index", out var indexElement) && indexElement.ValueKind == JsonValueKind.Number
                            ? indexElement.GetInt32()
                            : -1;
                        var partialJson = delta.TryGetProperty("partial_json", out var partialJsonElement) && partialJsonElement.ValueKind == JsonValueKind.String
                            ? partialJsonElement.GetString()
                            : null;
                        if (blockIndex >= 0 &&
                            !string.IsNullOrEmpty(partialJson) &&
                            state.ToolCalls.TryGetValue(blockIndex, out var toolCallState))
                        {
                            await EnsureRoleChunkAsync(token);
                            await WriteChunkAsync(BuildOpenAiToolCallChunk(modelName, new JsonArray
                            {
                                new JsonObject
                                {
                                    ["index"] = toolCallState.Index,
                                    ["function"] = new JsonObject
                                    {
                                        ["arguments"] = partialJson
                                    }
                                }
                            }), token);
                        }

                        return;
                    }
                }

                if (string.Equals(eventName, "message_delta", StringComparison.OrdinalIgnoreCase))
                {
                    if (root.TryGetProperty("delta", out var messageDelta) &&
                        messageDelta.TryGetProperty("stop_reason", out var stopReasonElement) &&
                        stopReasonElement.ValueKind == JsonValueKind.String)
                    {
                        state.StopReason = stopReasonElement.GetString() ?? state.StopReason;
                    }

                    if (root.TryGetProperty("usage", out var deltaUsage))
                    {
                        UpdateAnthropicUsageFromElement(deltaUsage, state);
                    }

                    return;
                }

                if (string.Equals(eventName, "message_stop", StringComparison.OrdinalIgnoreCase))
                {
                    // 收到 Anthropic 结束事件后补齐 OpenAI finish chunk 和 [DONE] 终止标记。
                    state.ReceivedMessageStop = true;
                    await EnsureRoleChunkAsync(token);
                    var totalInputTokens = state.InputTokens + state.CachedTokens + state.CacheCreationTokens;
                    await WriteChunkAsync(BuildOpenAiFinishChunk(
                        modelName,
                        MapAnthropicStopReason(state.StopReason),
                        totalInputTokens,
                        state.CachedTokens,
                        state.CacheCreationTokens,
                        state.OutputTokens), token);
                    await WriteChunkAsync("data: [DONE]\n\n", token);
                }
            }
            catch
            {
            }
        }

        var result = await _forwardService.ForwardStreamingAsync(
            forwardRequest,
            async (line, token) =>
            {
                if (string.IsNullOrEmpty(line))
                {
                    await FlushAnthropicSseBlockAsync(token);
                    return;
                }

                pendingSseLines.Add(line);
            },
            cancellationToken);

        if (pendingSseLines.Count > 0)
        {
            await FlushAnthropicSseBlockAsync(cancellationToken);
        }

        result.RawUpstreamResponseBody ??= result.ResponseBody;
        result.ResponseBody = responseBuilder.ToString();
        result.IsStreaming = true;
        result.HasStartedStreaming = startedWriting;
        // 日志统一语义：InputTokens 为不含缓存的新输入，缓存列合并 cache_read + cache_creation。
        result.InputTokens = state.InputTokens;
        result.CachedTokens = state.CachedTokens + state.CacheCreationTokens;
        result.OutputTokens = state.OutputTokens;

        if (result.Success && !state.ReceivedMessageStop)
        {
            result.Success = false;
            result.IsStreamInterrupted = startedWriting;
            result.ErrorMessage ??= startedWriting
                ? "stream interrupted before message_stop"
                : "stream ended before any complete SSE event";
        }

        if (!result.Success && startedWriting)
        {
            result.IsStreamInterrupted = true;
        }

        // Anthropic→Chat 的转换块在 message_stop 时已自带 [DONE]（见 FlushAnthropicSseBlockAsync）：
        // message_stop 已到就不再补发（即使其后上游非取消中断，也会双发）；
        // IsCanceled（客户端已断开，多数是读完 [DONE] 正常关闭）补发无意义。
        // 仅「message_stop 未到 + 非取消的中断」补终止符防客户端挂起。
        if (result.IsStreamInterrupted && startedWriting && !result.IsCanceled && !state.ReceivedMessageStop)
        {
            await Response.TryWriteTerminatorAsync(result.ErrorMessage?.StartsWith("reply_loop:", StringComparison.Ordinal) == true
                ? "data: {\"error\":{\"code\":\"reply_loop\",\"message\":\"Repeated model output was stopped.\"}}\n\n"
                : "data: {\"error\":{\"code\":\"upstream_stream_interrupted\",\"message\":\"Upstream stream ended before completion.\"}}\n\n", cancellationToken);
        }

        return new StreamForwardOutcome
        {
            Result = result,
            CanFallback = !startedWriting && _referenceOutputError is null,
            UpstreamCompleted = state.ReceivedMessageStop
        };
    }

}
