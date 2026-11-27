using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;

namespace AITool.Protocol;

/// <summary>
/// Responses 协议转换所需的流式转换状态。
/// </summary>
public sealed class ResponsesToChatStreamState
{
    /// <summary>
    /// 是否已发送 assistant 角色分片。
    /// </summary>
    public bool RoleChunkSent { get; set; }
    /// <summary>
    /// 是否已发送 response.completed 对应的结束分片。
    /// </summary>
    public bool Completed { get; set; }
    /// <summary>
    /// 是否出现无法解析的上游流片段。
    /// </summary>
    public bool ConversionFailed { get; set; }
    /// <summary>
    /// 当前响应使用的模型名称。
    /// </summary>
    public string Model { get; set; } = string.Empty;
    /// <summary>
    /// 已累积的正文和推理文本。
    /// </summary>
    public StringBuilder ContentText { get; } = new();
    public StringBuilder ReasoningText { get; } = new();
    /// <summary>
    /// 按 output_item 维度跟踪正文增量是否已下发，避免多段 message（commentary/final_answer）互相抑制。
    /// </summary>
    internal Dictionary<string, bool> MessageItemDeltaById { get; } = new(StringComparer.Ordinal);
    internal Dictionary<int, bool> MessageItemDeltaByIndex { get; } = [];
    internal HashSet<string> MessageItemDoneById { get; } = new(StringComparer.Ordinal);
    internal HashSet<int> MessageItemDoneByIndex { get; } = [];
    internal bool SawUnkeyedTextDelta { get; set; }
    internal Dictionary<string, bool> ReasoningItemDeltaById { get; } = new(StringComparer.Ordinal);
    internal Dictionary<int, bool> ReasoningItemDeltaByIndex { get; } = [];
    internal HashSet<string> ReasoningItemDoneById { get; } = new(StringComparer.Ordinal);
    internal HashSet<int> ReasoningItemDoneByIndex { get; } = [];
    internal bool SawUnkeyedReasoningDelta { get; set; }
    /// <summary>
    /// 按 Responses output_index 保存工具调用状态。
    /// </summary>
    public Dictionary<int, ResponsesToolCallState> ToolCalls { get; } = [];
    /// <summary>
    /// 将 Responses output_index 映射为 Chat tool_calls 的连续索引。
    /// </summary>
    public Dictionary<int, int> ToolCallChatIndices { get; } = [];
    /// <summary>
    /// 按 Chat tool index 保存 Responses function_call 输出项标识。
    /// </summary>
    public Dictionary<int, string> ChatToolCallOutputIds { get; } = [];
    /// <summary>
    /// 按 Chat tool index 保存 Responses function_call 输出索引。
    /// </summary>
    public Dictionary<int, int> ChatToolCallOutputIndices { get; } = [];
    /// <summary>
    /// 按 Chat tool index 保存工具调用标识。
    /// </summary>
    public Dictionary<int, string> ChatToolCallIds { get; } = [];
    public int InputTokens { get; set; }
    public int CachedTokens { get; set; }
    public int CacheWriteTokens { get; set; }
    public int OutputTokens { get; set; }
    /// <summary>缩短工具名（<=64 字符）→ 客户端原始工具名映射。</summary>
    public Dictionary<string, string> ReverseToolNames { get; } = new(StringComparer.Ordinal);
}

/// <summary>
/// 保存 Responses 流式 function_call / custom_tool_call 的增量状态。
/// </summary>
public sealed class ResponsesToolCallState
{
    public string Id { get; set; } = string.Empty;
    public string Name { get; set; } = string.Empty;
    public bool IsCustom { get; set; }
    public bool ArgumentsEmitted { get; set; }
    public StringBuilder Arguments { get; } = new();
    public StringBuilder CustomInput { get; } = new();
}

public sealed class ChatToResponsesStreamState
{
    public bool DeferChatCompletion { get; set; }
    public string? PendingChatCompletion { get; set; }
    public int CacheCreationTokens { get; set; }
    public Dictionary<string, ResponsesToolDefinition> ToolDefinitions { get; } = new(StringComparer.Ordinal);
    public Dictionary<int, ResponsesToolCallState> OutputTools { get; } = [];
    public SortedDictionary<int, JsonObject> CompletedItems { get; } = [];
    public string? StopReason { get; set; }
    /// <summary>
    /// 是否已发送 response.created 事件。
    /// </summary>
    public bool ResponseStarted { get; set; }
    /// <summary>
    /// 是否已收到真实输出或结束事件，避免无效首帧启动桥接响应。
    /// </summary>
    public bool SawMeaningfulEvent { get; set; }
    /// <summary>
    /// 是否出现无法解析的上游流片段。
    /// </summary>
    public bool ConversionFailed { get; set; }
    /// <summary>
    /// 是否已创建 message 输出项。
    /// </summary>
    public bool MessageAdded { get; set; }
    /// <summary>
    /// 流式转换是否已完成。
    /// </summary>
    public bool Done { get; set; }
    /// <summary>
    /// 当前 Responses 对象的唯一标识。
    /// </summary>
    public string ResponseId { get; set; } = string.Empty;
    /// <summary>
    /// 当前 message 输出项的唯一标识。
    /// </summary>
    public string MessageId { get; set; } = string.Empty;
    /// <summary>
    /// 模型名称。
    /// </summary>
    public string Model { get; set; } = string.Empty;
    /// <summary>
    /// 创建时间戳。
    /// </summary>
    public long CreatedAt { get; set; }
    /// <summary>
    /// 已累积的输出文本（用 StringBuilder 累积，避免流式 delta 逐次整串复制导致 O(n²)）。
    /// </summary>
    private readonly StringBuilder _outputTextBuilder = new();

    /// <summary>
    /// 已累积的输出文本。
    /// </summary>
    public string OutputText => _outputTextBuilder.ToString();

    /// <summary>
    /// 追加一段输出文本增量。
    /// </summary>
    public void AppendOutputText(string deltaText) => _outputTextBuilder.Append(deltaText);
    /// <summary>
    /// 下一个可分配的工具调用索引。
    /// </summary>
    public int ToolCallIndex { get; set; } = 1;
    /// <summary>
    /// 已发送过的工具调用标识列表。
    /// </summary>
    public List<string> SentToolCallIds { get; } = [];
    /// <summary>
    /// 按 Anthropic 内容块索引保存 Responses function_call 的输出索引。
    /// </summary>
    public Dictionary<int, int> ToolCallOutputIndices { get; } = [];
    /// <summary>
    /// 按 Anthropic 内容块索引保存 Responses function_call 的输出项标识。
    /// </summary>
    public Dictionary<int, string> ToolCallOutputIds { get; } = [];
    /// <summary>
    /// 按 Anthropic 内容块索引保存 Responses function_call 的 call_id。
    /// </summary>
    public Dictionary<int, string> ToolCallCallIds { get; } = [];
    /// <summary>
    /// 按 Chat tool index 保存 Responses function_call 输出项标识。
    /// </summary>
    public Dictionary<int, string> ChatToolCallOutputIds { get; } = [];
    /// <summary>
    /// 按 Chat tool index 保存 Responses function_call 输出索引。
    /// </summary>
    public Dictionary<int, int> ChatToolCallOutputIndices { get; } = [];
    /// <summary>
    /// 按 Chat tool index 保存工具调用标识。
    /// </summary>
    public Dictionary<int, string> ChatToolCallIds { get; } = [];
    /// <summary>
    /// 累积的用量信息。
    /// </summary>
    public (int InputTokens, int CachedTokens, int OutputTokens) Usage { get; set; }
    /// <summary>
    /// message 输出项占用的 output_index（Chat→Responses 恒为 0；Anthropic→Responses 在前面
    /// 额外创建了 reasoning 输出项时会大于 0）。
    /// </summary>
    public int MessageOutputIndex { get; set; }
    /// <summary>
    /// 在 message 之前已分配的输出项数量（reasoning 项），影响后续所有输出项的 output_index 分配。
    /// </summary>
    public int ReservedOutputIndexes { get; set; }
    /// <summary>
    /// 流式 reasoning 输出项 id（Anthropic→Responses 桥接时使用）。
    /// </summary>
    public string? ReasoningItemId { get; set; }
    /// <summary>
    /// reasoning 输出项占用的 output_index。
    /// </summary>
    public int ReasoningItemOutputIndex { get; set; } = -1;
    /// <summary>
    /// reasoning 输出项是否已发送 output_item.added。
    /// </summary>
    public bool ReasoningItemAdded { get; set; }
    /// <summary>
    /// reasoning 输出项是否已发送 output_item.done。
    /// </summary>
    public bool ReasoningItemClosed { get; set; }
    /// <summary>
    /// 累积的 thinking 文本（用于 reasoning 项收口时的 summary 与签名桥接载体）。
    /// </summary>
    public StringBuilder ReasoningText { get; } = new();
    /// <summary>
    /// 累积的 thinking 签名（Anthropic signature_delta 事件）。
    /// </summary>
    public string ReasoningSignature { get; set; } = string.Empty;
}

/// <summary>
/// 负责 OpenAI Responses API 与 Chat Completions API 之间的协议转换。
/// </summary>
public static partial class ProxyProtocolBridge
{
    /// <summary>
    /// 将 Responses API 请求体转换为 Chat Completions 请求体。
    /// 透传场景下（上游是 OpenAI）调用方可直接转发原始请求体，无需调用此方法。
    /// </summary>
    public static string ConvertResponsesRequestToChat(string requestBody, string targetModelName, bool enableStreaming, bool keepReasoning = false)
    {
        var root = JsonNode.Parse(requestBody) as JsonObject;
        if (root is null)
        {
            return requestBody;
        }

        root = ApplyResponsesAllowedTools(root);
        var messages = new JsonArray();

        // instructions → system 消息
        if (root.TryGetPropertyValue("instructions", out var instructionsNode))
        {
            var instructionText = instructionsNode?.ToString();
            if (!string.IsNullOrWhiteSpace(instructionText))
            {
                messages.Add(new JsonObject
                {
                    ["role"] = "system",
                    ["content"] = instructionText
                });
            }
        }

        // input → 消息列表
        if (root.TryGetPropertyValue("input", out var inputNode) && inputNode is not null)
        {
            ParseResponsesInputToMessages(inputNode, messages, keepReasoning);
        }

        var payload = new JsonObject
        {
            ["model"] = targetModelName,
            ["messages"] = messages,
            ["stream"] = enableStreaming
        };

        // 透传通用参数
        CopyIfPresent(root, payload, "temperature");
        CopyIfPresent(root, payload, "top_p");
        CopyIfPresent(root, payload, "user");
        CopyIfPresent(root, payload, "metadata");
        CopyIfPresent(root, payload, "store");

        // Codex 上游要求 store 必须为 false；原始 Chat 请求不携带此字段时强制设置
        if (payload["store"] is null)
        {
            payload["store"] = false;
        }

        // max_output_tokens → max_tokens
        if (root.TryGetPropertyValue("max_output_tokens", out var maxTokens) && maxTokens is not null)
        {
            payload["max_tokens"] = maxTokens.DeepClone();
        }

        // reasoning.effort / output_config.effort → reasoning_effort
        if (root.TryGetPropertyValue("reasoning", out var reasoningNode) && reasoningNode is JsonObject reasoning)
        {
            if (reasoning.TryGetPropertyValue("effort", out var effort) && effort is not null)
            {
                payload["reasoning_effort"] = effort.DeepClone();
            }
        }

        // Claude Code 的 Responses 请求可能通过 output_config.effort 传递思考等级。
        if (payload["reasoning_effort"] is null
            && root.TryGetPropertyValue("output_config", out var outputConfigNode)
            && outputConfigNode is JsonObject outputConfig
            && outputConfig.TryGetPropertyValue("effort", out var outputConfigEffort)
            && outputConfigEffort is not null)
        {
            payload["reasoning_effort"] = outputConfigEffort.DeepClone();
        }

        // tools → 转换扁平结构为 Chat Completions 嵌套结构。
        // Responses 的内置工具由 Responses 上游执行，普通 Chat 上游无法实现，不能原样转发。
        var responsesTools = ResponsesTools(root).ToList();
        if (responsesTools.Count > 0)
        {
            var chatTools = new JsonArray();
            foreach (var (toolObj, toolNamespace) in responsesTools)
            {
                var toolType = toolObj["type"]?.ToString() ?? "function";
                if (toolType == "tool_search" && toolObj["execution"]?.ToString() == "server")
                    throw new ProtocolConversionException("Server-side tool_search cannot be executed by a Chat upstream.");
                if (toolType is "function" or "custom" or "tool_search")
                {
                    var chatTool = new JsonObject { ["type"] = "function" };
                    var function = new JsonObject();
                    if (toolObj.TryGetPropertyValue("name", out var name))
                    {
                        function["name"] = FlatToolName(toolNamespace, name?.ToString() ?? "");
                    }
                    if (toolType == "tool_search") function["name"] = "tool_search";

                    if (toolObj.TryGetPropertyValue("description", out var desc))
                    {
                        function["description"] = desc?.DeepClone();
                    }

                    if (toolObj.TryGetPropertyValue("parameters", out var parameters))
                    {
                        function["parameters"] = parameters?.DeepClone();
                    }
                    if (toolObj.TryGetPropertyValue("strict", out var strict)) function["strict"] = strict?.DeepClone();
                    if (toolType == "custom") function["parameters"] = CustomToolSchema();

                    chatTool["function"] = function;
                    chatTools.Add(chatTool);
                }
                else
                {
                    throw new ProtocolConversionException($"Responses tool '{toolType}' cannot be executed by a Chat upstream.");
                }
            }

            payload["tools"] = chatTools;

            if (root.TryGetPropertyValue("tool_choice", out var toolChoiceNode) && toolChoiceNode is not null)
            {
                payload["tool_choice"] = ConvertResponsesToolChoiceToChat(toolChoiceNode, chatTools);
            }
        }
        else if (root.TryGetPropertyValue("tool_choice", out var toolChoiceNode) && toolChoiceNode is not null)
        {
            payload["tool_choice"] = ConvertResponsesToolChoiceToChat(toolChoiceNode);
        }

        // stream_options
        if (enableStreaming)
        {
            payload["stream_options"] = new JsonObject { ["include_usage"] = true };
        }

        // parallel_tool_calls / service_tier：Responses 与 Chat 同名字段，直接透传。
        CopyIfPresent(root, payload, "parallel_tool_calls");
        CopyIfPresent(root, payload, "service_tier");

        // text.format → response_format（Responses 用 text.format 表达结构化输出）。
        if (root.TryGetPropertyValue("text", out var textNode) && textNode is JsonObject textObj
            && textObj.TryGetPropertyValue("format", out var formatNode) && formatNode is JsonObject format)
        {
            var formatType = format["type"]?.ToString() ?? string.Empty;
            if (string.Equals(formatType, "json_object", StringComparison.OrdinalIgnoreCase))
            {
                payload["response_format"] = new JsonObject { ["type"] = "json_object" };
            }
            else if (string.Equals(formatType, "text", StringComparison.OrdinalIgnoreCase))
            {
                payload["response_format"] = new JsonObject { ["type"] = "text" };
            }
            else if (string.Equals(formatType, "json_schema", StringComparison.OrdinalIgnoreCase))
            {
                // Responses uses a flat {type,name,schema,strict}; support legacy nested fixtures too.
                var schema = format["json_schema"] is JsonObject nested ? (JsonObject)nested.DeepClone() : (JsonObject)format.DeepClone();
                schema.Remove("type");
                if (schema["name"] is null || schema["schema"] is not JsonObject)
                    throw new ProtocolConversionException("Responses json_schema requires name and schema.");
                payload["response_format"] = new JsonObject { ["type"] = "json_schema", ["json_schema"] = schema };
            }
            else throw new ProtocolConversionException("Unsupported Responses text format for Chat.");
        }

        return payload.ToJsonString();
    }

    /// <summary>
    /// 将 Chat Completions 请求体转换为 Responses API 请求体。
    /// </summary>
    public static string ConvertChatRequestToResponses(string requestBody, string targetModelName, bool enableStreaming)
    {
        var root = JsonNode.Parse(requestBody) as JsonObject;
        if (root is null)
        {
            return requestBody;
        }

        var payload = new JsonObject
        {
            ["model"] = targetModelName,
            ["stream"] = enableStreaming
        };

        var (toolNameForwardMap, _) = BuildResponsesToolNameMaps(ExtractChatToolNames(root));
        var customToolNames = new HashSet<string>(StringComparer.Ordinal);
        var functionToolNames = new HashSet<string>(StringComparer.Ordinal);
        if (root["tools"] is JsonArray declaredToolList)
        {
            foreach (var declared in declaredToolList.OfType<JsonObject>())
            {
                var t = declared["type"]?.ToString();
                if (string.Equals(t, "function", StringComparison.OrdinalIgnoreCase))
                {
                    var fn = declared["function"]?["name"]?.ToString();
                    if (!string.IsNullOrEmpty(fn)) functionToolNames.Add(fn);
                }
                else if (string.Equals(t, "custom", StringComparison.OrdinalIgnoreCase))
                {
                    var cn = (declared["custom"] as JsonObject ?? declared)["name"]?.ToString();
                    if (!string.IsNullOrEmpty(cn)) customToolNames.Add(cn);
                }
            }

            customToolNames.ExceptWith(functionToolNames);
        }

        var input = new JsonArray();
        string? instructions = null;
        var pendingCalls = new List<(string CallId, string SourceId, bool IsCustom, bool Consumed)>();

        if (root.TryGetPropertyValue("messages", out var messagesNode) && messagesNode is JsonArray messages)
        {
            for (var msgIndex = 0; msgIndex < messages.Count; msgIndex++)
            {
                if (messages[msgIndex] is not JsonObject messageObj)
                {
                    continue;
                }

                var role = messageObj["role"]?.ToString() ?? string.Empty;
                if (string.IsNullOrWhiteSpace(role))
                {
                    continue;
                }

                if (string.Equals(role, "system", StringComparison.OrdinalIgnoreCase))
                {
                    var systemText = ExtractOpenAiContentAsString(messageObj["content"]);
                    if (!string.IsNullOrWhiteSpace(systemText))
                    {
                        instructions = string.IsNullOrWhiteSpace(instructions)
                            ? systemText
                            : string.Concat(instructions, "\n", systemText);
                    }

                    continue;
                }

                if (string.Equals(role, "tool", StringComparison.OrdinalIgnoreCase))
                {
                    var rawToolCallId = messageObj["tool_call_id"]?.ToString() ?? string.Empty;
                    var matchedIdx = -1;
                    for (var p = 0; p < pendingCalls.Count; p++)
                    {
                        var pending = pendingCalls[p];
                        if (pending.Consumed) continue;
                        if (string.IsNullOrWhiteSpace(rawToolCallId)
                            || string.Equals(pending.SourceId, rawToolCallId, StringComparison.Ordinal)
                            || string.Equals(pending.CallId, rawToolCallId, StringComparison.Ordinal))
                        {
                            matchedIdx = p;
                            break;
                        }
                    }

                    var outputContent = ConvertChatToolContentToResponsesOutput(messageObj["content"]);
                    if (matchedIdx >= 0)
                    {
                        var matched = pendingCalls[matchedIdx];
                        pendingCalls[matchedIdx] = matched with { Consumed = true };
                        input.Add(new JsonObject
                        {
                            ["type"] = matched.IsCustom ? "custom_tool_call_output" : "function_call_output",
                            ["call_id"] = matched.CallId,
                            ["output"] = outputContent
                        });
                    }
                    else if (string.IsNullOrWhiteSpace(rawToolCallId))
                    {
                        // 无 call_id 的孤立 tool 消息降级为 user 文本，防止 Codex 返回 400 "call_id is required"。
                        var fallbackText = outputContent is JsonValue jv && jv.TryGetValue<string>(out var ts)
                            ? ts
                            : outputContent.ToJsonString();
                        input.Add(new JsonObject
                        {
                            ["type"] = "message",
                            ["role"] = "user",
                            ["content"] = new JsonArray
                            {
                                new JsonObject { ["type"] = "input_text", ["text"] = $"Tool output:\n{(string.IsNullOrWhiteSpace(fallbackText) ? "(empty)" : fallbackText)}" }
                            }
                        });
                    }
                    else
                    {
                        input.Add(new JsonObject
                        {
                            ["type"] = "function_call_output",
                            ["call_id"] = ShortenCodexCallId(rawToolCallId),
                            ["output"] = outputContent
                        });
                    }
                    continue;
                }

                pendingCalls.Clear();
                var content = ConvertChatContentToResponses(messageObj["content"], role);
                var hasVisibleMessageContent = content is JsonArray contentArray && contentArray.Count > 0;

                // assistant 的 tool_calls 在 Responses/Codex 协议里必须是 top-level function_call，
                // 不能嵌在 message.content[] 中，否则上游会报：
                // Invalid value: 'function_call'. Supported values are ...
                // 另外，如果 assistant 这一轮只有 tool_calls 没有文本，也不能额外生成空 assistant message。
                if (!string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) || hasVisibleMessageContent)
                {
                    input.Add(new JsonObject
                    {
                        ["type"] = "message",
                        ["role"] = role,
                        ["content"] = content
                    });
                }

                if (string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase)
                    && messageObj["tool_calls"] is JsonArray toolCalls)
                {
                    for (var callIdx = 0; callIdx < toolCalls.Count; callIdx++)
                    {
                        if (toolCalls[callIdx] is not JsonObject toolCallObj)
                        {
                            continue;
                        }

                        var sourceCallId = toolCallObj["id"]?.ToString() ?? string.Empty;
                        var responseCallId = string.IsNullOrWhiteSpace(sourceCallId)
                            ? $"call_missing_{msgIndex}_{callIdx}"
                            : ShortenCodexCallId(sourceCallId);

                        var callType = toolCallObj["type"]?.ToString();
                        var isCustomCall = string.Equals(callType, "custom", StringComparison.OrdinalIgnoreCase);
                        var rawToolName = isCustomCall
                            ? toolCallObj["custom"]?["name"]?.ToString() ?? string.Empty
                            : toolCallObj["function"]?["name"]?.ToString() ?? string.Empty;
                        if (!isCustomCall && customToolNames.Contains(rawToolName))
                        {
                            isCustomCall = true;
                        }

                        pendingCalls.Add((responseCallId, sourceCallId, isCustomCall, false));
                        var shortName = string.IsNullOrEmpty(rawToolName) ? string.Empty : MapShortToolName(rawToolName, toolNameForwardMap);

                        if (isCustomCall)
                        {
                            var customInputNode = toolCallObj["custom"]?["input"] ?? toolCallObj["function"]?["arguments"];
                            var customInput = customInputNode is JsonValue cv && cv.TryGetValue<string>(out var rawCustomInput)
                                ? rawCustomInput
                                : customInputNode?.ToJsonString() ?? string.Empty;
                            input.Add(new JsonObject
                            {
                                ["type"] = "custom_tool_call",
                                ["id"] = $"ctc_{Guid.NewGuid():N}",
                                ["call_id"] = responseCallId,
                                ["name"] = shortName,
                                ["input"] = customInput
                            });
                            continue;
                        }

                        // Responses 要求 function_call 的资源 id 使用 fc_ 前缀；
                        // Chat Completions 的 tool call id 通常是 call_，只能作为 call_id 保留。
                        var argsNode = toolCallObj["function"]?["arguments"];
                        var argsStr = argsNode is null
                            ? "{}"
                            : argsNode is JsonValue av && av.TryGetValue<string>(out var rawArgs)
                                ? (string.IsNullOrWhiteSpace(rawArgs) ? "{}" : rawArgs)
                                : argsNode.ToJsonString();
                        input.Add(new JsonObject
                        {
                            ["type"] = "function_call",
                            ["id"] = $"fc_{Guid.NewGuid():N}",
                            ["call_id"] = responseCallId,
                            ["name"] = shortName,
                            ["arguments"] = argsStr
                        });
                    }
                }
            }
        }

        payload["input"] = input;

        if (!string.IsNullOrWhiteSpace(instructions))
        {
            payload["instructions"] = instructions;
        }

        // 透传通用参数（temperature / top_p / user / metadata 对标准 OpenAI Responses 有效；
        // Codex 上游不接受，会在 PrepareRequestBody 出口的 NormalizeResponsesBody 中按目标 URL 剔除）。
        CopyIfPresent(root, payload, "temperature");
        CopyIfPresent(root, payload, "top_p");
        CopyIfPresent(root, payload, "user");
        CopyIfPresent(root, payload, "metadata");
        CopyIfPresent(root, payload, "store");
        CopyIfPresent(root, payload, "service_tier");

        // Codex 上游要求 store 必须为 false；原始 Chat 请求不携带此字段时强制设置
        if (payload["store"] is null)
        {
            payload["store"] = false;
        }

        // max_completion_tokens / max_tokens → max_output_tokens。
        // 标准 OpenAI Responses API 接受此参数；Codex 上游不接受，但会在 PrepareRequestBody
        // 出口的 NormalizeResponsesBody 中按目标 URL 剔除，无需在此处特殊处理。
        if (root.TryGetPropertyValue("max_completion_tokens", out var maxCompletionTokens) && maxCompletionTokens is not null)
        {
            payload["max_output_tokens"] = maxCompletionTokens.DeepClone();
        }
        else if (root.TryGetPropertyValue("max_tokens", out var maxTokens) && maxTokens is not null)
        {
            payload["max_output_tokens"] = maxTokens.DeepClone();
        }

        // null / 空白 / 非字符串 reasoning_effort 一律视为未设置，避免把 "" 或数字透传导致上游 400（对照 CPA 6065b82d）。
        if (root.TryGetPropertyValue("reasoning_effort", out var reasoningEffortNode)
            && reasoningEffortNode is JsonValue effortVal
            && effortVal.TryGetValue<string>(out var effortStr)
            && !string.IsNullOrWhiteSpace(effortStr))
        {
            payload["reasoning"] = new JsonObject
            {
                ["effort"] = effortStr.Trim()
            };
        }

        if (root["response_format"] is JsonObject responseFormat)
        {
            var type = responseFormat["type"]?.ToString();
            JsonObject format;
            if (type == "json_schema")
            {
                if (responseFormat["json_schema"] is not JsonObject schema || schema["name"] is null || schema["schema"] is not JsonObject)
                    throw new ProtocolConversionException("Chat json_schema requires name and schema.");
                format = (JsonObject)schema.DeepClone();
                format["type"] = "json_schema";
            }
            else if (type is "json_object" or "text") format = (JsonObject)responseFormat.DeepClone();
            else throw new ProtocolConversionException("Unsupported Chat response_format.");
            payload["text"] = new JsonObject { ["format"] = format };
        }

        if (root.TryGetPropertyValue("tools", out var toolsNode) && toolsNode is JsonArray toolsArray)
        {
            var responsesTools = new JsonArray();
            foreach (var toolNode in toolsArray)
            {
                if (toolNode is not JsonObject toolObj)
                {
                    continue;
                }

                var toolType = toolObj["type"]?.ToString() ?? "function";
                if (string.Equals(toolType, "custom", StringComparison.OrdinalIgnoreCase))
                {
                    var defObj = toolObj["custom"] as JsonObject ?? toolObj;
                    var customCopy = (JsonObject)defObj.DeepClone();
                    customCopy["type"] = "custom";
                    if (customCopy["name"]?.ToString() is { Length: > 0 } cn)
                    {
                        customCopy["name"] = MapShortToolName(cn, toolNameForwardMap);
                    }
                    responsesTools.Add(customCopy);
                }
                else if (string.Equals(toolType, "function", StringComparison.OrdinalIgnoreCase))
                {
                    var fnName = toolObj["function"]?["name"]?.ToString() ?? string.Empty;
                    var convertedTool = new JsonObject
                    {
                        ["type"] = "function",
                        ["name"] = string.IsNullOrEmpty(fnName) ? string.Empty : MapShortToolName(fnName, toolNameForwardMap),
                        ["description"] = toolObj["function"]?["description"]?.DeepClone(),
                        ["parameters"] = SanitizeResponsesParametersSchema(toolObj["function"]?["parameters"]),
                        // Chat Completions 默认 strict=false，Responses API 省略时默认 strict=true；未显式开启时明确传 false（对照 CPA codex_openai_request.go）。
                        ["strict"] = toolObj["function"]?["strict"]?.DeepClone() ?? JsonValue.Create(false)
                    };
                    responsesTools.Add(convertedTool);
                }
                else
                {
                    responsesTools.Add(toolObj.DeepClone());
                }
            }

            payload["tools"] = responsesTools;
        }

        if (root.TryGetPropertyValue("tool_choice", out var toolChoiceNode) && toolChoiceNode is not null)
        {
            payload["tool_choice"] = ConvertChatToolChoiceToResponses(toolChoiceNode, toolNameForwardMap);
        }

        if (root.TryGetPropertyValue("parallel_tool_calls", out var parallelToolCallsNode)
            && parallelToolCallsNode is JsonValue parallelToolCallsValue
            && parallelToolCallsValue.TryGetValue(out bool parallelToolCalls))
        {
            payload["parallel_tool_calls"] = parallelToolCalls;
        }

        return payload.ToJsonString();
    }

    /// <summary>
    /// 将 Chat Completions 非流式响应转换为 Responses API 非流式响应。
    /// </summary>
    public static string ConvertChatResponseToResponses(string chatResponseBody, string? requestBody = null)
    {
        try
        {
            var root = JsonNode.Parse(chatResponseBody) as JsonObject;
            if (root is null || root["choices"] is not JsonArray choices || choices.Count == 0)
            {
                return string.Empty;
            }

            var choice = choices[0] as JsonObject;
            var message = choice?["message"] as JsonObject;
            if (message is null)
            {
                return string.Empty;
            }

            var outputs = new JsonArray();
            var toolState = new ChatToResponsesStreamState();
            if (requestBody is not null) ConfigureResponsesTools(toolState, requestBody);

            // reasoning 必须作为 Responses 顶层 reasoning 输出项，不能混入 message.content。
            var reasoningText = ExtractChatReasoningText(message);
            if (!string.IsNullOrWhiteSpace(reasoningText))
            {
                outputs.Add(new JsonObject
                {
                    ["type"] = "reasoning",
                    ["id"] = $"rs_{Guid.NewGuid():N}",
                    ["status"] = "completed",
                    ["summary"] = new JsonArray
                    {
                        new JsonObject
                        {
                            ["type"] = "summary_text",
                            ["text"] = reasoningText
                        }
                    }
                });
            }

            var messageContent = ConvertChatMessageContentToResponses(message["content"]);
            var refusal = ExtractChatRefusal(message);
            if (!string.IsNullOrWhiteSpace(refusal))
            {
                messageContent ??= new JsonArray();
                if (!messageContent.Any(part => part is JsonObject partObject
                    && string.Equals(partObject["type"]?.ToString(), "refusal", StringComparison.OrdinalIgnoreCase)
                    && string.Equals(partObject["refusal"]?.ToString(), refusal, StringComparison.Ordinal)))
                {
                    messageContent.Add(new JsonObject
                    {
                        ["type"] = "refusal",
                        ["refusal"] = refusal
                    });
                }
            }

            if (messageContent is JsonArray { Count: > 0 } outputContent)
            {
                outputs.Add(new JsonObject
                {
                    ["type"] = "message",
                    ["id"] = $"msg_{Guid.NewGuid():N}",
                    ["status"] = "completed",
                    ["role"] = "assistant",
                    ["content"] = outputContent
                });
            }

            // 新版 tool_calls 与旧版 function_call 都转换为 Responses function_call 输出项。
            if (message["tool_calls"] is JsonArray toolCalls)
            {
                foreach (var toolCall in toolCalls)
                {
                    if (toolCall is JsonObject toolCallObject)
                    {
                        var call = BuildResponsesFunctionCall(toolCallObject);
                        outputs.Add(ResponsesCall(call["id"]!.ToString(), call["call_id"]!.ToString(),
                            call["name"]!.ToString(), call["arguments"]!.ToString(), toolState.ToolDefinitions));
                    }
                }
            }
            else if (message["function_call"] is JsonObject functionCall)
            {
                outputs.Add(BuildResponsesFunctionCall(functionCall));
            }

            // 没有文本、推理、拒答或工具调用时，不生成空 assistant 成功响应。
            if (outputs.Count == 0)
            {
                return string.Empty;
            }

            var chatId = root["id"]?.ToString() ?? $"chatcmpl-{Guid.NewGuid():N}";
            var model = root["model"]?.ToString() ?? string.Empty;
            var created = root["created"]?.GetValue<long>() ?? DateTimeOffset.UtcNow.ToUnixTimeSeconds();

            var chatUsage = root["usage"] as JsonObject;
            var responsesUsage = new JsonObject
            {
                ["input_tokens"] = chatUsage?["prompt_tokens"]?.DeepClone() ?? 0,
                ["output_tokens"] = chatUsage?["completion_tokens"]?.DeepClone() ?? 0,
                ["total_tokens"] = chatUsage?["total_tokens"]?.DeepClone() ?? 0,
                ["input_tokens_details"] = new JsonObject
                {
                    ["cached_tokens"] = (chatUsage?["prompt_tokens_details"] as JsonObject)?["cached_tokens"]?.DeepClone() ?? 0
                }
            };

            var responseId = chatId.StartsWith("resp_", StringComparison.OrdinalIgnoreCase)
                ? chatId
                : $"resp_{chatId}";
            var finishReason = choice?["finish_reason"]?.ToString();
            if (finishReason == "error") return string.Empty;
            var isIncomplete = finishReason == "length";
            return new JsonObject
            {
                ["id"] = responseId,
                ["object"] = "response",
                ["created_at"] = created,
                ["status"] = isIncomplete ? "incomplete" : "completed",
                ["incomplete_details"] = isIncomplete ? new JsonObject { ["reason"] = "max_output_tokens" } : null,
                ["model"] = model,
                ["output"] = outputs,
                ["usage"] = responsesUsage
            }.ToJsonString();
        }
        catch
        {
            // 转换失败必须返回空结果，由调用层触发 fallback，而不是伪装成空响应成功。
            return string.Empty;
        }
    }

    /// <summary>
    /// 将 Chat message.content 的字符串或内容数组转换为 Responses 输出文本块。
    /// </summary>
    private static JsonArray? ConvertChatMessageContentToResponses(JsonNode? content)
    {
        if (content is null)
        {
            return null;
        }

        if (content is JsonValue nullValue && nullValue.ToJsonString() == "null")
        {
            return null;
        }

        var result = new JsonArray();
        if (content is JsonValue stringValue)
        {
            if (stringValue.TryGetValue<string>(out var text) && !string.IsNullOrEmpty(text))
            {
                result.Add(new JsonObject { ["type"] = "output_text", ["text"] = text });
            }

            return result;
        }

        if (content is not JsonArray parts)
        {
            return result;
        }

        foreach (var part in parts)
        {
            if (part is not JsonObject partObject)
            {
                continue;
            }

            var type = partObject["type"]?.ToString() ?? string.Empty;
            if (string.Equals(type, "text", StringComparison.OrdinalIgnoreCase)
                || string.Equals(type, "output_text", StringComparison.OrdinalIgnoreCase))
            {
                var text = partObject["text"]?.ToString();
                if (!string.IsNullOrEmpty(text))
                {
                    result.Add(new JsonObject { ["type"] = "output_text", ["text"] = text });
                }
            }
            else if (string.Equals(type, "refusal", StringComparison.OrdinalIgnoreCase))
            {
                var refusal = partObject["refusal"]?.ToString() ?? partObject["text"]?.ToString();
                if (!string.IsNullOrEmpty(refusal))
                {
                    result.Add(new JsonObject { ["type"] = "refusal", ["refusal"] = refusal });
                }
            }
        }

        return result;
    }

    /// <summary>
    /// 提取 Chat message 上的 reasoning/refusal 兼容字段。
    /// </summary>
    private static string ExtractChatReasoningText(JsonObject message)
    {
        foreach (var propertyName in new[] { "reasoning_content", "reasoning", "thinking" })
        {
            if (message[propertyName] is JsonNode value)
            {
                var text = value is JsonValue
                    ? value.ToString()
                    : value["text"]?.ToString() ?? value["content"]?.ToString() ?? value["summary_text"]?.ToString();
                if (!string.IsNullOrWhiteSpace(text))
                {
                    return text;
                }
            }
        }

        return string.Empty;
    }

    /// <summary>
    /// 提取 message-level 或 content block 中的拒答文本。
    /// </summary>
    private static string ExtractChatRefusal(JsonObject message)
    {
        var refusal = message["refusal"]?.ToString();
        if (!string.IsNullOrWhiteSpace(refusal))
        {
            return refusal;
        }

        if (message["content"] is JsonArray parts)
        {
            foreach (var part in parts.OfType<JsonObject>())
            {
                if (string.Equals(part["type"]?.ToString(), "refusal", StringComparison.OrdinalIgnoreCase))
                {
                    var text = part["refusal"]?.ToString() ?? part["text"]?.ToString();
                    if (!string.IsNullOrWhiteSpace(text))
                    {
                        return text;
                    }
                }
            }
        }

        return string.Empty;
    }

    /// <summary>
    /// 构造 Responses function_call 输出项，兼容 tool_calls.function 与 legacy function_call 两种形态。
    /// </summary>
    private static JsonObject BuildResponsesFunctionCall(JsonObject source)
    {
        var function = source["function"] as JsonObject ?? source;
        var callId = source["id"]?.ToString();
        var arguments = function["arguments"];
        return new JsonObject
        {
            ["type"] = "function_call",
            ["id"] = $"fc_{Guid.NewGuid():N}",
            ["status"] = "completed",
            ["call_id"] = string.IsNullOrWhiteSpace(callId) ? $"call_{Guid.NewGuid():N}" : callId,
            ["name"] = function["name"]?.DeepClone() ?? string.Empty,
            ["arguments"] = arguments is null ? "{}" : arguments is JsonValue ? arguments.ToString() : arguments.ToJsonString()
        };
    }

    /// <summary>
    /// 将 Anthropic 非流式响应转换为 Responses API 非流式响应（直转，不经 Chat 中转）。
    /// </summary>
    public static string ConvertAnthropicResponseToResponses(string anthropicBody, string? requestBody = null)
    {
        return BuildResponsesResponseFromAnthropic(anthropicBody, requestBody);
    }

    /// <summary>
    /// 将单个 Chat Completions 流式 SSE 数据块转换为 Responses API 流式事件。
    /// </summary>
    public static string ConvertChatStreamChunkToResponses(string sseJsonText, ChatToResponsesStreamState state)
    {
        var builder = new StringBuilder();

        try
        {
            if (sseJsonText == "[DONE]")
                return FlushChatResponsesCompletion(state);
            using var doc = JsonDocument.Parse(sseJsonText);
            var root = doc.RootElement;

            // 真实 OpenAI 流式分片会携带 usage:null，只有对象值才能提取用量。
            if (root.TryGetProperty("usage", out var usageEl)
                && usageEl.ValueKind == JsonValueKind.Object)
            {
                var input = usageEl.TryGetProperty("prompt_tokens", out var pt) ? pt.GetInt32() : 0;
                var output = usageEl.TryGetProperty("completion_tokens", out var ct) ? ct.GetInt32() : 0;
                var cached = 0;
                if (usageEl.TryGetProperty("prompt_tokens_details", out var ptd)
                    && ptd.ValueKind == JsonValueKind.Object
                    && ptd.TryGetProperty("cached_tokens", out var cachedEl))
                {
                    cached = cachedEl.GetInt32();
                }

                state.Usage = (input, cached, output);
                if (state.DeferChatCompletion && state.PendingChatCompletion is not null)
                    return FlushChatResponsesCompletion(state);
            }

            if (state.DeferChatCompletion && !state.Done && state.PendingChatCompletion is null && root.TryGetProperty("choices", out var pendingChoices)
                && pendingChoices.ValueKind == JsonValueKind.Array && pendingChoices.GetArrayLength() > 0
                && pendingChoices[0].TryGetProperty("finish_reason", out var pendingFinish)
                && pendingFinish.ValueKind == JsonValueKind.String && !string.IsNullOrEmpty(pendingFinish.GetString()))
            {
                // Keep deltas in a finish chunk, but emit the terminal event only after
                // the separate usage chunk (or [DONE]) arrives.
                var pendingRoot = JsonNode.Parse(sseJsonText)!.AsObject();
                var choiceNode = pendingRoot["choices"]![0]!.AsObject();
                var finish = choiceNode["finish_reason"]!.ToString();
                choiceNode["finish_reason"] = null;
                var partial = ConvertChatStreamChunkToResponses(pendingRoot.ToJsonString(), state);
                choiceNode["delta"] = new JsonObject();
                choiceNode["finish_reason"] = finish;
                pendingRoot.Remove("usage");
                state.PendingChatCompletion = pendingRoot.ToJsonString();
                return partial;
            }

            // 只有真实输出或完成事件才启动 Responses 响应，避免 role/usage-only 分片制造空响应。
            var hasChoices = root.TryGetProperty("choices", out var availableChoices)
                && availableChoices.ValueKind == JsonValueKind.Array
                && availableChoices.GetArrayLength() > 0;
            var hasMeaningfulChoice = false;
            if (hasChoices)
            {
                foreach (var availableChoice in availableChoices.EnumerateArray())
                {
                    if (availableChoice.TryGetProperty("finish_reason", out var finishReasonElement)
                        && finishReasonElement.ValueKind == JsonValueKind.String
                        && !string.IsNullOrWhiteSpace(finishReasonElement.GetString()))
                    {
                        hasMeaningfulChoice = true;
                        break;
                    }

                    if (!availableChoice.TryGetProperty("delta", out var availableDelta)
                        || availableDelta.ValueKind != JsonValueKind.Object)
                    {
                        continue;
                    }

                    if (ExtractDeltaContent(availableDelta) is { Length: > 0 }
                        || ExtractReasoningFromElement(availableDelta).Length > 0
                        || (availableDelta.TryGetProperty("tool_calls", out var availableToolCalls)
                            && availableToolCalls.ValueKind == JsonValueKind.Array
                            && availableToolCalls.GetArrayLength() > 0))
                    {
                        hasMeaningfulChoice = true;
                        break;
                    }
                }
            }

            if (!hasMeaningfulChoice)
            {
                return builder.ToString();
            }

            // 首次发送 response.created + response.in_progress
            if (!state.ResponseStarted)
            {
                state.ResponseStarted = true;
                // 上游流式首帧可能没有可用 id，这里统一补成可落库的 responseId。
                var rawResponseId = root.TryGetProperty("id", out var idEl) ? idEl.GetString() : null;
                state.ResponseId = string.IsNullOrWhiteSpace(rawResponseId)
                    ? $"resp_{Guid.NewGuid():N}"
                    : (rawResponseId.StartsWith("resp_") ? rawResponseId : $"resp_{rawResponseId}");
                state.Model = root.TryGetProperty("model", out var modelEl) ? modelEl.GetString() ?? "" : "";
                state.CreatedAt = root.TryGetProperty("created", out var createdEl) ? createdEl.GetInt64() : DateTimeOffset.UtcNow.ToUnixTimeSeconds();

                builder.Append(BuildResponsesEvent("response.created", new JsonObject
                {
                    ["id"] = state.ResponseId,
                    ["object"] = "response",
                    ["created_at"] = state.CreatedAt,
                    ["status"] = "in_progress",
                    ["model"] = state.Model,
                    ["output"] = new JsonArray(),
                    ["usage"] = null
                }));

                builder.Append(BuildResponsesEvent("response.in_progress", new JsonObject
                {
                    ["id"] = state.ResponseId,
                    ["object"] = "response",
                    ["created_at"] = state.CreatedAt,
                    ["status"] = "in_progress",
                    ["model"] = state.Model,
                    ["output"] = new JsonArray(),
                    ["usage"] = null
                }));
            }

            if (!root.TryGetProperty("choices", out var choices)
                || choices.ValueKind != JsonValueKind.Array
                || choices.GetArrayLength() == 0)
            {
                return builder.ToString();
            }

            var choice = choices[0];
            var delta = choice.TryGetProperty("delta", out var d) ? d : default;

            // 角色标记 → 创建 message 输出项
            if (delta.ValueKind != JsonValueKind.Undefined && delta.TryGetProperty("role", out var roleEl)
                && roleEl.GetString() == "assistant" && !state.MessageAdded)
            {
                state.MessageOutputIndex = NextResponsesOutputIndex(state);
                state.MessageAdded = true;
                state.MessageId = $"msg_{Guid.NewGuid():N}";

                builder.Append(BuildResponsesEvent("response.output_item.added", new JsonObject
                {
                    ["type"] = "message",
                    ["id"] = state.MessageId,
                    ["status"] = "in_progress",
                    ["role"] = "assistant",
                    ["content"] = new JsonArray()
                }, outputIndex: state.MessageOutputIndex));

                builder.Append(BuildResponsesEvent("response.content_part.added", new JsonObject
                {
                    ["type"] = "output_text",
                    ["text"] = ""
                }, outputIndex: state.MessageOutputIndex, contentIndex: 0));
            }

            // 文本增量
            if (delta.ValueKind != JsonValueKind.Undefined
                && delta.TryGetProperty("content", out var contentEl)
                && contentEl.ValueKind == JsonValueKind.String)
            {
                var deltaText = contentEl.GetString() ?? string.Empty;
                if (!string.IsNullOrEmpty(deltaText))
                {
                    CloseReasoningItemIfNeeded(state, builder);
                    EnsureMessageStarted(state, builder);
                    builder.Append(BuildResponsesEvent("response.output_text.delta",
                        deltaText, outputIndex: state.MessageOutputIndex, contentIndex: 0, itemId: state.MessageId));
                    state.AppendOutputText(deltaText);
                }
            }

            // reasoning 增量：兼容 reasoning_content / reasoning / thinking 三种字段（DeepSeek/OpenRouter/Anthropic 风格）。
            if (delta.ValueKind == JsonValueKind.Object)
            {
                var reasoningText = ExtractReasoningFromElement(delta);
                if (!string.IsNullOrEmpty(reasoningText))
                {
                    if (state.ReasoningItemClosed)
                    {
                        state.ReasoningItemAdded = false;
                        state.ReasoningItemClosed = false;
                        state.ReasoningText.Clear();
                        state.ReasoningSignature = string.Empty;
                    }
                    EnsureReasoningItemStarted(state, builder);
                    state.ReasoningText.Append(reasoningText);
                    builder.Append(BuildResponsesEvent("response.reasoning_summary_text.delta", reasoningText,
                        outputIndex: state.ReasoningItemOutputIndex, itemId: state.ReasoningItemId));
                }
            }

            // 工具调用增量
            if (delta.ValueKind != JsonValueKind.Undefined
                && delta.TryGetProperty("tool_calls", out var toolCallsEl)
                && toolCallsEl.ValueKind == JsonValueKind.Array)
            {
                CloseReasoningItemIfNeeded(state, builder);
                foreach (var tc in toolCallsEl.EnumerateArray())
                {
                    var callId = tc.TryGetProperty("id", out var tcIdEl) ? tcIdEl.GetString() ?? "" : "";
                    var idx = tc.TryGetProperty("index", out var tcIdxEl) ? tcIdxEl.GetInt32() : state.ToolCallIndex;
                    var funcName = tc.TryGetProperty("function", out var funcEl)
                        ? (funcEl.TryGetProperty("name", out var fnEl) ? fnEl.GetString() ?? "" : "")
                        : "";
                    var funcArgs = tc.TryGetProperty("function", out var funcEl2)
                        ? (funcEl2.TryGetProperty("arguments", out var faEl) ? faEl.GetString() ?? "" : "")
                        : "";

                    if (!state.ChatToolCallOutputIndices.TryGetValue(idx, out var outputIndex))
                    {
                        outputIndex = NextResponsesOutputIndex(state);
                        state.ChatToolCallOutputIndices[idx] = outputIndex;
                    }

                    if (string.IsNullOrEmpty(callId) && state.ChatToolCallIds.TryGetValue(idx, out var existingCallId))
                    {
                        callId = existingCallId;
                    }

                    if (string.IsNullOrEmpty(callId))
                    {
                        callId = $"call_{Guid.NewGuid():N}";
                    }

                    if (!state.ChatToolCallOutputIds.TryGetValue(idx, out var itemId))
                    {
                        itemId = $"fc_{Guid.NewGuid():N}";
                        state.ChatToolCallOutputIds[idx] = itemId;
                        state.ChatToolCallIds[idx] = callId;
                        state.OutputTools[idx] = new ResponsesToolCallState { Id = callId, Name = funcName };
                        state.SentToolCallIds.Add(callId);
                        state.ToolCallIndex = Math.Max(state.ToolCallIndex, idx + 1);

                        var added = ResponsesCall(itemId, callId, funcName, "", state.ToolDefinitions);
                        added["status"] = "in_progress";
                        builder.Append(BuildResponsesEvent("response.output_item.added", added, outputIndex: outputIndex));
                    }

                    var toolState = state.OutputTools[idx];
                    if (!string.IsNullOrEmpty(funcName)) toolState.Name = funcName;
                    if (!string.IsNullOrEmpty(funcArgs)) toolState.Arguments.Append(funcArgs);

                    if (!string.IsNullOrEmpty(funcArgs) && !(state.ToolDefinitions.TryGetValue(toolState.Name, out var definition) && (definition.Custom || definition.Search)))
                    {
                        builder.Append(BuildResponsesEvent("response.function_call_arguments.delta",
                            funcArgs, outputIndex: outputIndex, itemId: itemId));
                    }
                }
            }

            // 结束原因
            if (choice.TryGetProperty("finish_reason", out var finishEl)
                && finishEl.ValueKind == JsonValueKind.String
                && !string.IsNullOrEmpty(finishEl.GetString()))
            {
                // 幂等守卫：部分上游会连发多个带 finish_reason 的分片，完成事件只能发送一次。
                if (state.Done)
                {
                    return builder.ToString();
                }

                CloseReasoningItemIfNeeded(state, builder);

                // 关闭 message 输出项
                if (state.MessageAdded)
                {
                    // 只取一次最终文本，避免 StringBuilder 支撑的属性多次 ToString 重复分配。
                    var outputText = state.OutputText;
                    builder.Append(BuildResponsesEvent("response.output_text.done",
                        outputText, outputIndex: state.MessageOutputIndex, contentIndex: 0, itemId: state.MessageId));

                    builder.Append(BuildResponsesEvent("response.content_part.done", new JsonObject
                    {
                        ["type"] = "output_text",
                        ["text"] = outputText
                    }, outputIndex: state.MessageOutputIndex, contentIndex: 0));

                    var messageItem = new JsonObject
                    {
                        ["type"] = "message",
                        ["id"] = state.MessageId,
                        ["status"] = "completed",
                        ["role"] = "assistant",
                        ["content"] = new JsonArray
                        {
                            new JsonObject { ["type"] = "output_text", ["text"] = outputText }
                        }
                    };
                    state.CompletedItems[state.MessageOutputIndex] = (JsonObject)messageItem.DeepClone();
                    builder.Append(BuildResponsesEvent("response.output_item.done", messageItem, outputIndex: state.MessageOutputIndex));
                }

                // 关闭工具调用输出项，保持 Chat tool index 与输出索引的一致映射。
                foreach (var toolCall in state.ChatToolCallOutputIndices.OrderBy(pair => pair.Value))
                {
                    var chatIndex = toolCall.Key;
                    var outputIndex = toolCall.Value;
                    var callId = state.ChatToolCallIds.TryGetValue(chatIndex, out var mappedCallId)
                        ? mappedCallId
                        : string.Empty;
                    var tool = state.OutputTools[chatIndex];
                    var item = ResponsesCall(state.ChatToolCallOutputIds[chatIndex], callId, tool.Name,
                        tool.Arguments.Length == 0 ? "{}" : tool.Arguments.ToString(), state.ToolDefinitions);
                    builder.Append(BuildToolArgumentsDone(item, outputIndex));
                    state.CompletedItems[outputIndex] = (JsonObject)item.DeepClone();
                    builder.Append(BuildResponsesEvent("response.output_item.done", item, outputIndex: outputIndex));
                }

                // 完成
                var (inp, cached, outp) = state.Usage;
                var reason = finishEl.GetString();
                state.StopReason = reason;
                var incomplete = reason == "length";
                var failed = reason == "error";
                builder.Append(BuildResponsesEvent(failed ? "response.failed" : incomplete ? "response.incomplete" : "response.completed", new JsonObject
                {
                    ["id"] = state.ResponseId,
                    ["object"] = "response",
                    ["created_at"] = state.CreatedAt,
                    ["status"] = failed ? "failed" : incomplete ? "incomplete" : "completed",
                    ["incomplete_details"] = incomplete ? new JsonObject { ["reason"] = "max_output_tokens" } : null,
                    ["error"] = failed ? new JsonObject { ["code"] = "upstream_error", ["message"] = "The upstream reported an error." } : null,
                    ["model"] = state.Model,
                    ["output"] = new JsonArray(state.CompletedItems.Values.Select(x => x.DeepClone()).ToArray()),
                    ["usage"] = new JsonObject
                    {
                        ["prompt_tokens"] = inp,
                        ["completion_tokens"] = outp,
                        ["total_tokens"] = inp + outp,
                        ["prompt_tokens_details"] = new JsonObject { ["cached_tokens"] = cached },
                        // Responses 协议的 usage 字段名（Codex CLI 等客户端按 input_tokens 读取）。
                        // Chat 方向的 inp 取自 prompt_tokens（已含缓存），与 prompt_tokens 同值即可。
                        ["input_tokens"] = inp,
                        ["output_tokens"] = outp,
                        ["total_output_tokens"] = outp,
                        ["input_tokens_details"] = new JsonObject { ["cached_tokens"] = cached }
                    }
                }));

                state.Done = true;
            }
        }
        catch
        {
            state.ConversionFailed = true;
        }

        return builder.ToString();
    }

    public static string FlushChatResponsesCompletion(ChatToResponsesStreamState state)
    {
        if (state.PendingChatCompletion is not { } pending) return string.Empty;
        state.PendingChatCompletion = null;
        var defer = state.DeferChatCompletion;
        state.DeferChatCompletion = false;
        try { return ConvertChatStreamChunkToResponses(pending, state); }
        finally { state.DeferChatCompletion = defer; }
    }

    /// <summary>
    /// 将 Anthropic SSE 事件流实时转换为 Responses API 流式事件。
    /// </summary>
    public static string ConvertAnthropicStreamChunkToResponses(
        string eventName,
        string payloadJson,
        ChatToResponsesStreamState state)
    {
        var builder = new StringBuilder();

        try
        {
            using var doc = JsonDocument.Parse(payloadJson);
            var root = doc.RootElement;

            // 只有已知的 Anthropic 事件才参与转换，未知事件不能制造空 Responses 流。
            var isMessageStart = string.Equals(eventName, "message_start", StringComparison.OrdinalIgnoreCase);
            var isContentBlockStart = string.Equals(eventName, "content_block_start", StringComparison.OrdinalIgnoreCase);
            var isContentBlockDelta = string.Equals(eventName, "content_block_delta", StringComparison.OrdinalIgnoreCase);
            var isMessageDelta = string.Equals(eventName, "message_delta", StringComparison.OrdinalIgnoreCase);
            var isMessageStop = string.Equals(eventName, "message_stop", StringComparison.OrdinalIgnoreCase);
            if (!isMessageStart && !isContentBlockStart && !isContentBlockDelta && !isMessageDelta && !isMessageStop)
            {
                return string.Empty;
            }

            if (root.ValueKind != JsonValueKind.Object)
            {
                state.ConversionFailed = true;
                return string.Empty;
            }

            // 在确认存在可转换输出时才创建 Responses 生命周期，保留尚未写出时的 fallback 能力。
            void EnsureResponseStarted()
            {
                if (state.ResponseStarted)
                {
                    return;
                }

                state.ResponseStarted = true;
                state.ResponseId = $"resp_{Guid.NewGuid():N}";
                state.CreatedAt = DateTimeOffset.UtcNow.ToUnixTimeSeconds();

                builder.Append(BuildResponsesEvent("response.created", new JsonObject
                {
                    ["id"] = state.ResponseId,
                    ["object"] = "response",
                    ["created_at"] = state.CreatedAt,
                    ["status"] = "in_progress",
                    ["model"] = state.Model,
                    ["output"] = new JsonArray(),
                    ["usage"] = null
                }));

                builder.Append(BuildResponsesEvent("response.in_progress", new JsonObject
                {
                    ["id"] = state.ResponseId,
                    ["object"] = "response",
                    ["created_at"] = state.CreatedAt,
                    ["status"] = "in_progress",
                    ["model"] = state.Model,
                    ["output"] = new JsonArray(),
                    ["usage"] = null
                }));
            }

            // message_start 仅提供元数据，不能单独启动空的 Responses 流。
            if (isMessageStart)
            {
                if (root.TryGetProperty("message", out var message))
                {
                    if (message.TryGetProperty("model", out var modelEl))
                    {
                        state.Model = modelEl.GetString() ?? state.Model;
                    }

                    if (message.TryGetProperty("usage", out var usageEl))
                    {
                        state.Usage = (
                            usageEl.TryGetProperty("input_tokens", out var it) ? it.GetInt32() : 0,
                            usageEl.TryGetProperty("cache_read_input_tokens", out var ct) ? ct.GetInt32() : 0,
                            0
                        );
                        state.CacheCreationTokens = usageEl.TryGetProperty("cache_creation_input_tokens", out var creation) && creation.ValueKind == JsonValueKind.Number ? creation.GetInt32() : 0;
                    }
                }
            }

            // content_block_start → 如果是 text 类型则创建 message 输出项
            if (isContentBlockStart)
            {
                if (root.TryGetProperty("content_block", out var block) && block.ValueKind == JsonValueKind.Object)
                {
                    var blockType = block.TryGetProperty("type", out var bt) ? bt.GetString() : null;

                    if (blockType is "text" or "tool_use" or "thinking" or "redacted_thinking")
                    {
                        state.SawMeaningfulEvent = true;
                        EnsureResponseStarted();
                    }

                    if (blockType == "redacted_thinking")
                    {
                        CloseReasoningItemIfNeeded(state, builder);
                        var index = NextResponsesOutputIndex(state);
                        var item = new JsonObject { ["type"] = "reasoning", ["id"] = $"rs_{Guid.NewGuid():N}",
                            ["status"] = "completed", ["summary"] = new JsonArray(),
                            ["encrypted_content"] = EncodeAnthropicRedactedThinking(JsonNode.Parse(block.GetRawText())!.AsObject()) };
                        state.CompletedItems[index] = (JsonObject)item.DeepClone();
                        builder.Append(BuildResponsesEvent("response.output_item.added", (JsonObject)item.DeepClone(), outputIndex: index));
                        builder.Append(BuildResponsesEvent("response.output_item.done", item, outputIndex: index));
                    }

                    // thinking 块 → reasoning 输出项；分段思考（上一项已关闭）时开新项。
                    if (blockType == "thinking")
                    {
                        if (state.ReasoningItemAdded && state.ReasoningItemClosed)
                        {
                            state.ReasoningItemAdded = false;
                            state.ReasoningItemClosed = false;
                            state.ReasoningItemId = null;
                            state.ReasoningItemOutputIndex = -1;
                            state.ReasoningText.Clear();
                            state.ReasoningSignature = string.Empty;
                        }

                        EnsureReasoningItemStarted(state, builder);
                    }

                    if (blockType == "text" && !state.MessageAdded)
                    {
                        CloseReasoningItemIfNeeded(state, builder);
                        state.MessageOutputIndex = NextResponsesOutputIndex(state);
                        state.MessageAdded = true;
                        state.MessageId = $"msg_{Guid.NewGuid():N}";

                        builder.Append(BuildResponsesEvent("response.output_item.added", new JsonObject
                        {
                            ["type"] = "message",
                            ["id"] = state.MessageId,
                            ["status"] = "in_progress",
                            ["role"] = "assistant",
                            ["content"] = new JsonArray()
                        }, outputIndex: state.MessageOutputIndex));

                        builder.Append(BuildResponsesEvent("response.content_part.added", new JsonObject
                        {
                            ["type"] = "output_text",
                            ["text"] = ""
                        }, outputIndex: state.MessageOutputIndex, contentIndex: 0));
                    }

                    // tool_use → 创建 function_call 输出项
                    if (blockType == "tool_use")
                    {
                        CloseReasoningItemIfNeeded(state, builder);
                        // 使用 Anthropic content block index 关联后续 input_json_delta，避免多个工具调用串线。
                        var blockIndex = root.TryGetProperty("index", out var indexEl) && indexEl.ValueKind == JsonValueKind.Number
                            ? indexEl.GetInt32()
                            : state.ToolCallOutputIndices.Count;
                        var callId = block.TryGetProperty("id", out var idEl) ? idEl.GetString() ?? "" : "";
                        var name = block.TryGetProperty("name", out var nameEl) ? nameEl.GetString() ?? "" : "";
                        var outputIndex = NextResponsesOutputIndex(state);
                        var itemId = $"fc_{Guid.NewGuid():N}";

                        if (string.IsNullOrEmpty(callId))
                        {
                            callId = $"call_{Guid.NewGuid():N}";
                        }

                        state.SentToolCallIds.Add(callId);
                        state.ToolCallOutputIndices[blockIndex] = outputIndex;
                        state.ToolCallOutputIds[blockIndex] = itemId;
                        state.ToolCallCallIds[blockIndex] = callId;
                        state.OutputTools[blockIndex] = new ResponsesToolCallState { Id = callId, Name = name };

                        var added = ResponsesCall(itemId, callId, name, "", state.ToolDefinitions);
                        added["status"] = "in_progress";
                        builder.Append(BuildResponsesEvent("response.output_item.added", added, outputIndex: outputIndex));
                    }
                }
            }

            // content_block_delta → 文本/推理/工具参数增量
            if (isContentBlockDelta)
            {
                if (root.TryGetProperty("delta", out var delta) && delta.ValueKind == JsonValueKind.Object)
                {
                    var deltaType = delta.TryGetProperty("type", out var dt) ? dt.GetString() : null;
                    var deltaText = delta.TryGetProperty("text", out var dtEl) ? dtEl.GetString() ?? "" : "";
                    // Anthropic 的思维链增量在 delta.thinking 字段（delta.text 只是正文）；
                    // 兼容个别把 thinking 放 text 的中间层，thinking 优先、text 兜底。
                    var thinkingText = delta.TryGetProperty("thinking", out var thinkingEl) && thinkingEl.ValueKind == JsonValueKind.String
                        ? thinkingEl.GetString() ?? ""
                        : string.Empty;
                    var effectiveThinkingText = thinkingText.Length > 0 ? thinkingText : deltaText;
                    var partialJson = delta.TryGetProperty("partial_json", out var pjEl) ? pjEl.GetString() ?? "" : "";
                    var signatureText = delta.TryGetProperty("signature", out var sigEl) && sigEl.ValueKind == JsonValueKind.String
                        ? sigEl.GetString() ?? ""
                        : string.Empty;

                    if ((deltaType == "text_delta" && !string.IsNullOrEmpty(deltaText))
                        || (deltaType == "thinking_delta" && !string.IsNullOrEmpty(effectiveThinkingText))
                        || (deltaType == "signature_delta" && !string.IsNullOrEmpty(signatureText))
                        || (deltaType == "input_json_delta" && !string.IsNullOrEmpty(partialJson)))
                    {
                        state.SawMeaningfulEvent = true;
                        EnsureResponseStarted();
                    }

                    if (deltaType == "text_delta" && !string.IsNullOrEmpty(deltaText))
                    {
                        CloseReasoningItemIfNeeded(state, builder);
                        EnsureMessageStarted(state, builder);
                        builder.Append(BuildResponsesEvent("response.output_text.delta",
                            deltaText, outputIndex: state.MessageOutputIndex, contentIndex: 0, itemId: state.MessageId));
                        state.AppendOutputText(deltaText);
                    }
                    else if (deltaType == "thinking_delta" && !string.IsNullOrEmpty(effectiveThinkingText))
                    {
                        EnsureReasoningItemStarted(state, builder);
                        state.ReasoningText.Append(effectiveThinkingText);
                        builder.Append(BuildResponsesEvent("response.reasoning_summary_text.delta", effectiveThinkingText,
                            outputIndex: state.ReasoningItemOutputIndex, itemId: state.ReasoningItemId));
                    }
                    else if (deltaType == "signature_delta" && !string.IsNullOrEmpty(signatureText))
                    {
                        // Anthropic thinking 签名增量：累积后在 reasoning 项收口时编码进桥接载体。
                        state.ReasoningSignature += signatureText;
                    }
                    else if (deltaType == "input_json_delta" && !string.IsNullOrEmpty(partialJson))
                    {
                        var blockIndex = root.TryGetProperty("index", out var indexEl) && indexEl.ValueKind == JsonValueKind.Number
                            ? indexEl.GetInt32()
                            : -1;
                        if (blockIndex >= 0 && state.ToolCallOutputIndices.TryGetValue(blockIndex, out var outputIndex))
                        {
                            state.ToolCallOutputIds.TryGetValue(blockIndex, out var itemId);
                            var tool = state.OutputTools[blockIndex];
                            tool.Arguments.Append(partialJson);
                            if (!(state.ToolDefinitions.TryGetValue(tool.Name, out var definition) && (definition.Custom || definition.Search)))
                                builder.Append(BuildResponsesEvent("response.function_call_arguments.delta",
                                    partialJson, outputIndex: outputIndex, itemId: itemId));
                        }
                    }
                }
            }

            // message_delta → 提取用量和停止原因
            if (isMessageDelta)
            {
                if (root.TryGetProperty("delta", out var messageDelta) && messageDelta.ValueKind == JsonValueKind.Object
                    && messageDelta.TryGetProperty("stop_reason", out var stop) && stop.ValueKind == JsonValueKind.String)
                    state.StopReason = stop.GetString();
                if (root.TryGetProperty("usage", out var usageEl))
                {
                    var input = usageEl.TryGetProperty("input_tokens", out var it) && it.ValueKind == JsonValueKind.Number ? it.GetInt32() : state.Usage.InputTokens;
                    var cached = usageEl.TryGetProperty("cache_read_input_tokens", out var ct) && ct.ValueKind == JsonValueKind.Number ? ct.GetInt32() : state.Usage.CachedTokens;
                    var outTokens = usageEl.TryGetProperty("output_tokens", out var ot) && ot.ValueKind == JsonValueKind.Number ? ot.GetInt32() : state.Usage.OutputTokens;
                    if (usageEl.TryGetProperty("cache_creation_input_tokens", out var creation) && creation.ValueKind == JsonValueKind.Number)
                        state.CacheCreationTokens = creation.GetInt32();
                    state.Usage = (input, cached, outTokens);
                }
            }

            // message_stop → 完成整个响应
            if (isMessageStop)
            {
                if (!state.SawMeaningfulEvent)
                {
                    state.ConversionFailed = true;
                    return string.Empty;
                }

                EnsureResponseStarted();

                // reasoning 项先于 message 项关闭，保持 Responses 事件序与 Anthropic 块序一致。
                CloseReasoningItemIfNeeded(state, builder);

                if (state.MessageAdded)
                {
                    // 只取一次最终文本，避免 StringBuilder 支撑的属性多次 ToString 重复分配。
                    var outputText = state.OutputText;
                    builder.Append(BuildResponsesEvent("response.output_text.done",
                        outputText, outputIndex: state.MessageOutputIndex, contentIndex: 0, itemId: state.MessageId));

                    builder.Append(BuildResponsesEvent("response.content_part.done", new JsonObject
                    {
                        ["type"] = "output_text",
                        ["text"] = outputText
                    }, outputIndex: state.MessageOutputIndex, contentIndex: 0));

                    var messageItem = new JsonObject
                    {
                        ["type"] = "message",
                        ["id"] = state.MessageId,
                        ["status"] = "completed",
                        ["role"] = "assistant",
                        ["content"] = new JsonArray
                        {
                            new JsonObject { ["type"] = "output_text", ["text"] = outputText }
                        }
                    };
                    state.CompletedItems[state.MessageOutputIndex] = (JsonObject)messageItem.DeepClone();
                    builder.Append(BuildResponsesEvent("response.output_item.done", messageItem, outputIndex: state.MessageOutputIndex));
                }

                foreach (var toolCall in state.ToolCallOutputIndices.OrderBy(pair => pair.Value))
                {
                    var blockIndex = toolCall.Key;
                    var outputIndex = toolCall.Value;
                    var callId = state.ToolCallCallIds.TryGetValue(blockIndex, out var mappedCallId)
                        ? mappedCallId
                        : state.SentToolCallIds.ElementAtOrDefault(outputIndex - (state.MessageAdded ? 1 : 0)) ?? string.Empty;
                    var tool = state.OutputTools[blockIndex];
                    var item = ResponsesCall(state.ToolCallOutputIds[blockIndex], callId, tool.Name,
                        tool.Arguments.Length == 0 ? "{}" : tool.Arguments.ToString(), state.ToolDefinitions);
                    builder.Append(BuildToolArgumentsDone(item, outputIndex));
                    state.CompletedItems[outputIndex] = (JsonObject)item.DeepClone();
                    builder.Append(BuildResponsesEvent("response.output_item.done", item, outputIndex: outputIndex));
                }

                var (inp, cached, outp) = state.Usage;
                var incomplete = state.StopReason == "max_tokens";
                builder.Append(BuildResponsesEvent(incomplete ? "response.incomplete" : "response.completed", new JsonObject
                {
                    ["id"] = state.ResponseId,
                    ["object"] = "response",
                    ["created_at"] = state.CreatedAt,
                    ["status"] = incomplete ? "incomplete" : "completed",
                    ["incomplete_details"] = incomplete ? new JsonObject { ["reason"] = "max_output_tokens" } : null,
                    ["model"] = state.Model,
                    ["output"] = new JsonArray(state.CompletedItems.Values.Select(x => x.DeepClone()).ToArray()),
                    ["usage"] = new JsonObject
                    {
                        ["prompt_tokens"] = inp + cached + state.CacheCreationTokens,
                        ["completion_tokens"] = outp,
                        ["total_tokens"] = inp + cached + state.CacheCreationTokens + outp,
                        ["prompt_tokens_details"] = new JsonObject { ["cached_tokens"] = cached },
                        // Responses 协议的 usage 字段名（Codex CLI 等客户端按 input_tokens 读取）。
                        // Anthropic input_tokens 是新输入，Responses 输入需包含缓存读写。
                        ["input_tokens"] = inp + cached + state.CacheCreationTokens,
                        ["output_tokens"] = outp,
                        ["total_output_tokens"] = outp,
                        ["input_tokens_details"] = new JsonObject { ["cached_tokens"] = cached, ["cached_creation_tokens"] = state.CacheCreationTokens }
                    }
                }));

                state.Done = true;
            }
        }
        catch
        {
            state.ConversionFailed = true;
        }

        return builder.ToString();
    }

    /// <summary>
    /// 将 Responses API 非流式响应转换为 Chat Completions 非流式响应。
    /// </summary>
    public static string ConvertResponsesResponseToChat(string responseBody, string modelName, int inputTokens, int cachedTokens, int outputTokens)
        => ConvertResponsesResponseToChat(responseBody, modelName, inputTokens, cachedTokens, outputTokens, reverseToolNames: null);

    internal static string ConvertResponsesResponseToChat(
        string responseBody,
        string modelName,
        int inputTokens,
        int cachedTokens,
        int outputTokens,
        IReadOnlyDictionary<string, string>? reverseToolNames)
    {
        try
        {
            using var doc = JsonDocument.Parse(responseBody);
            var root = doc.RootElement;
            if (root.ValueKind != JsonValueKind.Object
                || !root.TryGetProperty("output", out var output)
                || output.ValueKind != JsonValueKind.Array)
            {
                return string.Empty;
            }

            // 终态校验：status=failed/cancelled 或携带 error 对象的 2xx 响应不能当成功空回答转换，
            // 返回空串交由调用层触发 fallback（部分上游失败响应仍会带非空 output）。
            var isIncompleteLength = false;
            if (root.TryGetProperty("status", out var statusEl) && statusEl.ValueKind == JsonValueKind.String)
            {
                var statusValue = statusEl.GetString();
                if (string.Equals(statusValue, "failed", StringComparison.OrdinalIgnoreCase)
                    || string.Equals(statusValue, "cancelled", StringComparison.OrdinalIgnoreCase))
                {
                    return string.Empty;
                }

                if (string.Equals(statusValue, "incomplete", StringComparison.OrdinalIgnoreCase))
                {
                    var incReason = root.TryGetProperty("incomplete_details", out var incEl)
                        && incEl.ValueKind == JsonValueKind.Object
                        && incEl.TryGetProperty("reason", out var incReasonEl)
                        && incReasonEl.ValueKind == JsonValueKind.String
                        ? incReasonEl.GetString()
                        : null;
                    if (string.Equals(incReason, "max_output_tokens", StringComparison.OrdinalIgnoreCase)
                        || string.Equals(incReason, "max_tokens", StringComparison.OrdinalIgnoreCase))
                    {
                        isIncompleteLength = true;
                    }
                    else
                    {
                        return string.Empty;
                    }
                }
            }

            if (root.TryGetProperty("error", out var errorEl) && errorEl.ValueKind == JsonValueKind.Object)
            {
                return string.Empty;
            }

            var responseId = root.TryGetProperty("id", out var idEl) && idEl.ValueKind == JsonValueKind.String
                ? idEl.GetString() ?? $"chatcmpl-{Guid.NewGuid():N}"
                : $"chatcmpl-{Guid.NewGuid():N}";
            var responseModel = root.TryGetProperty("model", out var modelEl) && modelEl.ValueKind == JsonValueKind.String
                ? modelEl.GetString() ?? modelName
                : modelName;
            var createdAt = root.TryGetProperty("created_at", out var createdAtEl) && createdAtEl.ValueKind == JsonValueKind.Number
                ? createdAtEl.GetInt64()
                : DateTimeOffset.UtcNow.ToUnixTimeSeconds();

            string? contentText = null;
            string? reasoningText = null;
            var toolCalls = new JsonArray();
            var finishReason = "stop";

            foreach (var item in output.EnumerateArray())
            {
                if (!item.TryGetProperty("type", out var itemTypeEl) || itemTypeEl.ValueKind != JsonValueKind.String)
                {
                    continue;
                }

                var itemType = itemTypeEl.GetString();
                if (string.Equals(itemType, "message", StringComparison.OrdinalIgnoreCase))
                {
                    if (item.TryGetProperty("content", out var contentEl) && contentEl.ValueKind == JsonValueKind.Array)
                    {
                        var textParts = new List<string>();
                        foreach (var part in contentEl.EnumerateArray())
                        {
                            if (!part.TryGetProperty("type", out var partTypeEl) || partTypeEl.ValueKind != JsonValueKind.String)
                            {
                                continue;
                            }

                            var partType = partTypeEl.GetString();
                            if ((string.Equals(partType, "output_text", StringComparison.OrdinalIgnoreCase)
                                    || string.Equals(partType, "text", StringComparison.OrdinalIgnoreCase))
                                && part.TryGetProperty("text", out var textEl)
                                && textEl.ValueKind == JsonValueKind.String)
                            {
                                textParts.Add(textEl.GetString() ?? string.Empty);
                            }
                            else if (string.Equals(partType, "refusal", StringComparison.OrdinalIgnoreCase))
                            {
                                var refusal = part.TryGetProperty("refusal", out var refusalEl)
                                    && refusalEl.ValueKind == JsonValueKind.String
                                    ? refusalEl.GetString() ?? string.Empty
                                    : part.TryGetProperty("text", out var refusalTextEl)
                                      && refusalTextEl.ValueKind == JsonValueKind.String
                                        ? refusalTextEl.GetString() ?? string.Empty
                                        : string.Empty;
                                if (!string.IsNullOrEmpty(refusal))
                                {
                                    textParts.Add(refusal);
                                }
                            }
                            else if ((string.Equals(partType, "reasoning", StringComparison.OrdinalIgnoreCase)
                                      || string.Equals(partType, "reasoning_summary", StringComparison.OrdinalIgnoreCase))
                                     && part.TryGetProperty("text", out var reasoningEl)
                                     && reasoningEl.ValueKind == JsonValueKind.String)
                            {
                                reasoningText = string.Concat(reasoningText, reasoningEl.GetString() ?? string.Empty);
                            }
                        }

                        if (textParts.Count > 0)
                        {
                            contentText = string.Concat(contentText, string.Join(string.Empty, textParts));
                        }
                    }
                }
                else if (string.Equals(itemType, "reasoning", StringComparison.OrdinalIgnoreCase))
                {
                    if (item.TryGetProperty("summary", out var summaryEl) && summaryEl.ValueKind == JsonValueKind.Array)
                    {
                        foreach (var summaryItem in summaryEl.EnumerateArray())
                        {
                            if (summaryItem.ValueKind == JsonValueKind.Object
                                && summaryItem.TryGetProperty("text", out var sumTextEl)
                                && sumTextEl.ValueKind == JsonValueKind.String)
                            {
                                var text = sumTextEl.GetString();
                                if (!string.IsNullOrEmpty(text))
                                {
                                    reasoningText = string.Concat(reasoningText, text);
                                }
                            }
                        }
                    }

                    if (item.TryGetProperty("content", out var reasonContentEl) && reasonContentEl.ValueKind == JsonValueKind.Array)
                    {
                        foreach (var reasonPart in reasonContentEl.EnumerateArray())
                        {
                            if (reasonPart.ValueKind == JsonValueKind.Object
                                && reasonPart.TryGetProperty("text", out var reasonTextEl)
                                && reasonTextEl.ValueKind == JsonValueKind.String)
                            {
                                var text = reasonTextEl.GetString();
                                if (!string.IsNullOrEmpty(text))
                                {
                                    reasoningText = string.Concat(reasoningText, text);
                                }
                            }
                        }
                    }
                }
                else if (string.Equals(itemType, "function_call", StringComparison.OrdinalIgnoreCase)
                         || string.Equals(itemType, "custom_tool_call", StringComparison.OrdinalIgnoreCase))
                {
                    var isCustom = string.Equals(itemType, "custom_tool_call", StringComparison.OrdinalIgnoreCase);
                    var callId = item.TryGetProperty("call_id", out var callIdEl) && callIdEl.ValueKind == JsonValueKind.String
                        ? callIdEl.GetString() ?? string.Empty
                        : string.Empty;
                    var rawToolName = item.TryGetProperty("name", out var nameEl) && nameEl.ValueKind == JsonValueKind.String
                        ? nameEl.GetString() ?? string.Empty
                        : string.Empty;
                    var toolName = RestoreToolName(rawToolName, reverseToolNames);
                    string arguments;
                    if (isCustom)
                    {
                        var customInput = item.TryGetProperty("input", out var inputEl)
                            ? (inputEl.ValueKind == JsonValueKind.String ? inputEl.GetString() ?? string.Empty : inputEl.GetRawText())
                            : string.Empty;
                        arguments = new JsonObject { ["input"] = customInput }.ToJsonString();
                    }
                    else
                    {
                        arguments = item.TryGetProperty("arguments", out var argsEl)
                            ? argsEl.ValueKind == JsonValueKind.String ? argsEl.GetString() ?? "{}" : argsEl.GetRawText()
                            : "{}";
                        if (string.IsNullOrWhiteSpace(arguments)) arguments = "{}";
                    }

                    toolCalls.Add(new JsonObject
                    {
                        ["id"] = string.IsNullOrWhiteSpace(callId) ? $"call_{Guid.NewGuid():N}" : callId,
                        ["type"] = "function",
                        ["function"] = new JsonObject
                        {
                            ["name"] = toolName,
                            ["arguments"] = arguments
                        }
                    });
                    if (!isIncompleteLength)
                    {
                        finishReason = "tool_calls";
                    }
                }
            }

            if (isIncompleteLength)
            {
                finishReason = "length";
            }

            var promptTokens = inputTokens;
            var completionTokens = outputTokens;
            var inputTokensFromUsage = false;
            if (root.TryGetProperty("usage", out var usageEl) && usageEl.ValueKind == JsonValueKind.Object)
            {
                if (usageEl.TryGetProperty("input_tokens", out var inputEl) && inputEl.ValueKind == JsonValueKind.Number)
                {
                    promptTokens = inputEl.GetInt32();
                    inputTokensFromUsage = true;
                }

                if (usageEl.TryGetProperty("output_tokens", out var usageOutputTokensEl) && usageOutputTokensEl.ValueKind == JsonValueKind.Number)
                {
                    completionTokens = usageOutputTokensEl.GetInt32();
                }

                if (usageEl.TryGetProperty("input_tokens_details", out var detailsEl)
                    && detailsEl.ValueKind == JsonValueKind.Object
                    && detailsEl.TryGetProperty("cached_tokens", out var cachedEl)
                    && cachedEl.ValueKind == JsonValueKind.Number)
                {
                    cachedTokens = cachedEl.GetInt32();
                }
            }

            // OpenAI 协议的 prompt_tokens 含缓存命中部分。响应体未提供 input_tokens 时，
            // 传入参数是不含缓存的新输入，必须还原为 新输入+缓存 再输出，避免客户端计费低估。
            if (!inputTokensFromUsage)
            {
                promptTokens = promptTokens + cachedTokens;
            }

            if (toolCalls.Count == 0 && string.IsNullOrWhiteSpace(contentText) && string.IsNullOrWhiteSpace(reasoningText))
            {
                return string.Empty;
            }

            var messageObject = new JsonObject
            {
                ["role"] = "assistant",
                ["content"] = contentText ?? string.Empty
            };

            if (!string.IsNullOrWhiteSpace(reasoningText))
            {
                messageObject["reasoning_content"] = reasoningText;
            }

            if (toolCalls.Count > 0)
            {
                messageObject["tool_calls"] = toolCalls;
            }

            return new JsonObject
            {
                ["id"] = responseId,
                ["object"] = "chat.completion",
                ["created"] = createdAt,
                ["model"] = responseModel,
                ["choices"] = new JsonArray
                {
                    new JsonObject
                    {
                        ["index"] = 0,
                        ["message"] = messageObject,
                        ["finish_reason"] = finishReason
                    }
                },
                ["usage"] = new JsonObject
                {
                    ["prompt_tokens"] = promptTokens,
                    ["prompt_tokens_details"] = new JsonObject
                    {
                        ["cached_tokens"] = cachedTokens,
                        ["cached_creation_tokens"] = 0
                    },
                    ["completion_tokens"] = completionTokens,
                    ["total_tokens"] = promptTokens + completionTokens
                }
            }.ToJsonString();
        }
        catch
        {
            return string.Empty;
        }
    }

    /// <summary>
    /// 将 Responses SSE 事件流整体转换为 Chat Completions SSE。
    /// </summary>
    public static string ConvertResponsesStreamingToChat(string responseBody, string modelName, int inputTokens, int cachedTokens, int outputTokens)
        => ConvertResponsesStreamingToChat(responseBody, modelName, inputTokens, cachedTokens, outputTokens, reverseToolNames: null);

    internal static string ConvertResponsesStreamingToChat(
        string responseBody,
        string modelName,
        int inputTokens,
        int cachedTokens,
        int outputTokens,
        IReadOnlyDictionary<string, string>? reverseToolNames)
    {
        var state = new ResponsesToChatStreamState
        {
            Model = modelName,
            InputTokens = inputTokens,
            CachedTokens = cachedTokens,
            OutputTokens = outputTokens
        };
        if (reverseToolNames is not null)
        {
            foreach (var (k, v) in reverseToolNames) state.ReverseToolNames[k] = v;
        }
        return ConvertResponsesStreamingToChat(responseBody, state);
    }

    /// <summary>
    /// 将单个 Responses SSE 事件转换为 Chat Completions SSE，并复用同一转换状态。
    /// </summary>
    public static string ConvertResponsesStreamingToChat(string responseBody, ResponsesToChatStreamState state)
    {
        try
        {
            var contentText = state.ContentText;
            var reasoningText = state.ReasoningText;
            var toolCalls = state.ToolCalls;
            var builder = new StringBuilder();
            var finishReason = "stop";

            if (state.Completed || state.ConversionFailed)
            {
                return string.Empty;
            }

            static bool TryGetMessageItemKey(JsonElement root, JsonElement itemEl, out string itemId, out int outputIndex)
            {
                itemId = string.Empty;
                if (itemEl.ValueKind == JsonValueKind.Object
                    && itemEl.TryGetProperty("id", out var idEl) && idEl.ValueKind == JsonValueKind.String)
                {
                    itemId = idEl.GetString() ?? string.Empty;
                }
                else if (root.TryGetProperty("item_id", out var itemIdEl) && itemIdEl.ValueKind == JsonValueKind.String)
                {
                    itemId = itemIdEl.GetString() ?? string.Empty;
                }

                outputIndex = root.TryGetProperty("output_index", out var oiEl) && oiEl.ValueKind == JsonValueKind.Number
                    && oiEl.TryGetInt32(out var oi)
                    ? oi
                    : -1;
                return !string.IsNullOrEmpty(itemId) || outputIndex >= 0;
            }

            void MarkMessageItemDelta(string itemId, int outputIndex)
            {
                if (!string.IsNullOrEmpty(itemId)) state.MessageItemDeltaById[itemId] = true;
                if (outputIndex >= 0) state.MessageItemDeltaByIndex[outputIndex] = true;
                if (string.IsNullOrEmpty(itemId) && outputIndex < 0) state.SawUnkeyedTextDelta = true;
            }

            bool HasMessageItemDelta(string itemId, int outputIndex)
            {
                if (!string.IsNullOrEmpty(itemId) && state.MessageItemDeltaById.GetValueOrDefault(itemId)) return true;
                if (outputIndex >= 0 && state.MessageItemDeltaByIndex.GetValueOrDefault(outputIndex)) return true;
                return state.SawUnkeyedTextDelta;
            }

            void MarkMessageItemDone(string itemId, int outputIndex)
            {
                if (!string.IsNullOrEmpty(itemId)) state.MessageItemDoneById.Add(itemId);
                if (outputIndex >= 0) state.MessageItemDoneByIndex.Add(outputIndex);
            }

            bool WasMessageItemHandled(string itemId, int outputIndex)
            {
                if (state.SawUnkeyedTextDelta) return true;
                if (!string.IsNullOrEmpty(itemId) && (state.MessageItemDoneById.Contains(itemId) || state.MessageItemDeltaById.GetValueOrDefault(itemId))) return true;
                if (outputIndex >= 0 && (state.MessageItemDoneByIndex.Contains(outputIndex) || state.MessageItemDeltaByIndex.GetValueOrDefault(outputIndex))) return true;
                return false;
            }

            void MarkReasoningItemDelta(string itemId, int outputIndex)
            {
                if (!string.IsNullOrEmpty(itemId)) state.ReasoningItemDeltaById[itemId] = true;
                if (outputIndex >= 0) state.ReasoningItemDeltaByIndex[outputIndex] = true;
                if (string.IsNullOrEmpty(itemId) && outputIndex < 0) state.SawUnkeyedReasoningDelta = true;
            }

            bool HasReasoningItemDelta(string itemId, int outputIndex)
            {
                if (!string.IsNullOrEmpty(itemId) && state.ReasoningItemDeltaById.GetValueOrDefault(itemId)) return true;
                if (outputIndex >= 0 && state.ReasoningItemDeltaByIndex.GetValueOrDefault(outputIndex)) return true;
                return state.SawUnkeyedReasoningDelta;
            }

            void MarkReasoningItemDone(string itemId, int outputIndex)
            {
                if (!string.IsNullOrEmpty(itemId)) state.ReasoningItemDoneById.Add(itemId);
                if (outputIndex >= 0) state.ReasoningItemDoneByIndex.Add(outputIndex);
            }

            bool WasReasoningItemHandled(string itemId, int outputIndex)
            {
                if (state.SawUnkeyedReasoningDelta) return true;
                if (!string.IsNullOrEmpty(itemId) && (state.ReasoningItemDoneById.Contains(itemId) || state.ReasoningItemDeltaById.GetValueOrDefault(itemId))) return true;
                if (outputIndex >= 0 && (state.ReasoningItemDoneByIndex.Contains(outputIndex) || state.ReasoningItemDeltaByIndex.GetValueOrDefault(outputIndex))) return true;
                return false;
            }

            void EmitAssistantText(string deltaText)
            {
                if (string.IsNullOrEmpty(deltaText)) return;
                if (!state.RoleChunkSent)
                {
                    builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                    {
                        ["role"] = "assistant",
                        ["content"] = string.Empty
                    }, null, null));
                    state.RoleChunkSent = true;
                }

                contentText.Append(deltaText);
                builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                {
                    ["content"] = deltaText
                }, null, null));
            }

            void EmitAssistantReasoning(string deltaText)
            {
                if (string.IsNullOrEmpty(deltaText)) return;
                if (!state.RoleChunkSent)
                {
                    builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                    {
                        ["role"] = "assistant",
                        ["content"] = string.Empty
                    }, null, null));
                    state.RoleChunkSent = true;
                }

                reasoningText.Append(deltaText);
                builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                {
                    ["reasoning_content"] = deltaText
                }, null, null));
            }

            using var reader = new StringReader(responseBody);
            string? line;
            string currentEvent = string.Empty;
            var dataLines = new List<string>();

            void FlushEvent()
            {
                if (state.Completed || state.ConversionFailed)
                {
                    dataLines.Clear();
                    currentEvent = string.Empty;
                    return;
                }
                if (dataLines.Count == 0)
                {
                    currentEvent = string.Empty;
                    return;
                }

                var payload = string.Join("\n", dataLines);
                dataLines.Clear();

                if (string.IsNullOrWhiteSpace(payload) || string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
                {
                    currentEvent = string.Empty;
                    return;
                }

                using var doc = JsonDocument.Parse(payload);
                var root = doc.RootElement;
                var eventType = !string.IsNullOrWhiteSpace(currentEvent)
                    ? currentEvent
                    : (root.TryGetProperty("type", out var typeEl) && typeEl.ValueKind == JsonValueKind.String
                        ? typeEl.GetString() ?? string.Empty
                        : string.Empty);

                if (string.Equals(eventType, "response.failed", StringComparison.OrdinalIgnoreCase)
                    || string.Equals(eventType, "error", StringComparison.OrdinalIgnoreCase))
                {
                    state.ConversionFailed = true;
                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.created", StringComparison.OrdinalIgnoreCase)
                    || string.Equals(eventType, "response.in_progress", StringComparison.OrdinalIgnoreCase))
                {
                    if (root.TryGetProperty("response", out var responseEl)
                        && responseEl.ValueKind == JsonValueKind.Object
                        && responseEl.TryGetProperty("model", out var modelEl)
                        && modelEl.ValueKind == JsonValueKind.String)
                    {
                        state.Model = modelEl.GetString() ?? state.Model;
                    }

                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.output_text.delta", StringComparison.OrdinalIgnoreCase)
                    || string.Equals(eventType, "response.output_text.done", StringComparison.OrdinalIgnoreCase))
                {
                    TryGetMessageItemKey(root, default, out var msgItemId, out var msgOutIdx);
                    var isDone = string.Equals(eventType, "response.output_text.done", StringComparison.OrdinalIgnoreCase);
                    if (!isDone || !HasMessageItemDelta(msgItemId, msgOutIdx))
                    {
                        var deltaText = root.TryGetProperty(isDone ? "text" : "delta", out var deltaEl) && deltaEl.ValueKind == JsonValueKind.String
                            ? deltaEl.GetString() ?? string.Empty
                            : string.Empty;
                        if (!string.IsNullOrEmpty(deltaText))
                        {
                            EmitAssistantText(deltaText);
                            MarkMessageItemDelta(msgItemId, msgOutIdx);
                        }
                    }

                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.refusal.delta", StringComparison.OrdinalIgnoreCase)
                    || string.Equals(eventType, "response.refusal.done", StringComparison.OrdinalIgnoreCase))
                {
                    TryGetMessageItemKey(root, default, out var msgItemId, out var msgOutIdx);
                    var isDone = string.Equals(eventType, "response.refusal.done", StringComparison.OrdinalIgnoreCase);
                    if (!isDone || !HasMessageItemDelta(msgItemId, msgOutIdx))
                    {
                        var deltaText = root.TryGetProperty("delta", out var deltaEl) && deltaEl.ValueKind == JsonValueKind.String
                            ? deltaEl.GetString() ?? string.Empty
                            : root.TryGetProperty("refusal", out var refusalEl) && refusalEl.ValueKind == JsonValueKind.String
                                ? refusalEl.GetString() ?? string.Empty
                                : string.Empty;
                        if (!string.IsNullOrEmpty(deltaText))
                        {
                            EmitAssistantText(deltaText);
                            MarkMessageItemDelta(msgItemId, msgOutIdx);
                        }
                    }

                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.output_item.added", StringComparison.OrdinalIgnoreCase)
                    && root.TryGetProperty("item", out var messageItemEl)
                    && messageItemEl.ValueKind == JsonValueKind.Object
                    && messageItemEl.TryGetProperty("type", out var messageItemTypeEl)
                    && messageItemTypeEl.ValueKind == JsonValueKind.String
                    && string.Equals(messageItemTypeEl.GetString(), "message", StringComparison.OrdinalIgnoreCase))
                {
                    TryGetMessageItemKey(root, messageItemEl, out var addedMsgId, out var addedMsgIdx);
                    if (!string.IsNullOrEmpty(addedMsgId)) state.MessageItemDeltaById[addedMsgId] = false;
                    if (addedMsgIdx >= 0) state.MessageItemDeltaByIndex[addedMsgIdx] = false;

                    if (messageItemEl.TryGetProperty("content", out var messageContentEl)
                        && messageContentEl.ValueKind == JsonValueKind.Array)
                    {
                        var extractedTexts = new List<string>();
                        foreach (var contentPart in messageContentEl.EnumerateArray())
                        {
                            if (!contentPart.TryGetProperty("type", out var contentPartTypeEl)
                                || contentPartTypeEl.ValueKind != JsonValueKind.String)
                            {
                                continue;
                            }

                            var contentPartType = contentPartTypeEl.GetString();
                            if ((string.Equals(contentPartType, "output_text", StringComparison.OrdinalIgnoreCase)
                                    || string.Equals(contentPartType, "text", StringComparison.OrdinalIgnoreCase))
                                && contentPart.TryGetProperty("text", out var contentPartTextEl)
                                && contentPartTextEl.ValueKind == JsonValueKind.String)
                            {
                                extractedTexts.Add(contentPartTextEl.GetString() ?? string.Empty);
                            }
                        }

                        var inlineText = string.Concat(extractedTexts);
                        if (!string.IsNullOrEmpty(inlineText))
                        {
                            EmitAssistantText(inlineText);
                            MarkMessageItemDelta(addedMsgId, addedMsgIdx);
                        }
                    }

                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.output_item.done", StringComparison.OrdinalIgnoreCase)
                    && root.TryGetProperty("item", out var doneMsgOrReasoningEl)
                    && doneMsgOrReasoningEl.ValueKind == JsonValueKind.Object
                    && doneMsgOrReasoningEl.TryGetProperty("type", out var doneMsgTypeEl)
                    && doneMsgTypeEl.ValueKind == JsonValueKind.String
                    && string.Equals(doneMsgTypeEl.GetString(), "message", StringComparison.OrdinalIgnoreCase))
                {
                    TryGetMessageItemKey(root, doneMsgOrReasoningEl, out var doneMsgId, out var doneMsgIdx);
                    if (!HasMessageItemDelta(doneMsgId, doneMsgIdx)
                        && doneMsgOrReasoningEl.TryGetProperty("content", out var doneContentEl)
                        && doneContentEl.ValueKind == JsonValueKind.Array)
                    {
                        var fallbackParts = new List<string>();
                        foreach (var part in doneContentEl.EnumerateArray())
                        {
                            if (part.ValueKind != JsonValueKind.Object || !part.TryGetProperty("type", out var ptEl) || ptEl.ValueKind != JsonValueKind.String)
                                continue;
                            var pt = ptEl.GetString();
                            if ((string.Equals(pt, "output_text", StringComparison.OrdinalIgnoreCase) || string.Equals(pt, "text", StringComparison.OrdinalIgnoreCase))
                                && part.TryGetProperty("text", out var txEl) && txEl.ValueKind == JsonValueKind.String)
                            {
                                fallbackParts.Add(txEl.GetString() ?? string.Empty);
                            }
                            else if (string.Equals(pt, "refusal", StringComparison.OrdinalIgnoreCase))
                            {
                                var rf = part.TryGetProperty("refusal", out var rfEl) && rfEl.ValueKind == JsonValueKind.String
                                    ? rfEl.GetString() ?? string.Empty
                                    : (part.TryGetProperty("text", out var rtxEl) && rtxEl.ValueKind == JsonValueKind.String ? rtxEl.GetString() ?? string.Empty : string.Empty);
                                if (!string.IsNullOrEmpty(rf)) fallbackParts.Add(rf);
                            }
                        }

                        var fallbackText = string.Concat(fallbackParts);
                        if (!string.IsNullOrEmpty(fallbackText))
                        {
                            EmitAssistantText(fallbackText);
                            MarkMessageItemDelta(doneMsgId, doneMsgIdx);
                        }
                    }

                    MarkMessageItemDone(doneMsgId, doneMsgIdx);
                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.output_item.done", StringComparison.OrdinalIgnoreCase)
                    && root.TryGetProperty("item", out var doneReasoningEl)
                    && doneReasoningEl.ValueKind == JsonValueKind.Object
                    && doneReasoningEl.TryGetProperty("type", out var doneReasonTypeEl)
                    && doneReasonTypeEl.ValueKind == JsonValueKind.String
                    && string.Equals(doneReasonTypeEl.GetString(), "reasoning", StringComparison.OrdinalIgnoreCase))
                {
                    TryGetMessageItemKey(root, doneReasoningEl, out var doneReasonId, out var doneReasonIdx);
                    if (!HasReasoningItemDelta(doneReasonId, doneReasonIdx))
                    {
                        var reasonSb = new StringBuilder();
                        if (doneReasoningEl.TryGetProperty("summary", out var sumArr) && sumArr.ValueKind == JsonValueKind.Array)
                        {
                            foreach (var sp in sumArr.EnumerateArray())
                            {
                                if (sp.ValueKind == JsonValueKind.Object && sp.TryGetProperty("text", out var st) && st.ValueKind == JsonValueKind.String)
                                    reasonSb.Append(st.GetString());
                            }
                        }
                        if (doneReasoningEl.TryGetProperty("content", out var contArr) && contArr.ValueKind == JsonValueKind.Array)
                        {
                            foreach (var cp in contArr.EnumerateArray())
                            {
                                if (cp.ValueKind == JsonValueKind.Object && cp.TryGetProperty("text", out var ct) && ct.ValueKind == JsonValueKind.String)
                                    reasonSb.Append(ct.GetString());
                            }
                        }

                        if (reasonSb.Length > 0)
                        {
                            EmitAssistantReasoning(reasonSb.ToString());
                            MarkReasoningItemDelta(doneReasonId, doneReasonIdx);
                        }
                    }

                    MarkReasoningItemDone(doneReasonId, doneReasonIdx);
                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.reasoning_summary_text.delta", StringComparison.OrdinalIgnoreCase)
                    || string.Equals(eventType, "response.reasoning_text.delta", StringComparison.OrdinalIgnoreCase)
                    || string.Equals(eventType, "response.reasoning_summary_text.done", StringComparison.OrdinalIgnoreCase)
                    || string.Equals(eventType, "response.reasoning_text.done", StringComparison.OrdinalIgnoreCase))
                {
                    TryGetMessageItemKey(root, default, out var rItemId, out var rOutIdx);
                    var isDone = eventType.EndsWith(".done", StringComparison.OrdinalIgnoreCase);
                    if (!isDone || !HasReasoningItemDelta(rItemId, rOutIdx))
                    {
                        var deltaText = root.TryGetProperty(isDone ? "text" : "delta", out var deltaEl) && deltaEl.ValueKind == JsonValueKind.String
                            ? deltaEl.GetString() ?? string.Empty
                            : string.Empty;
                        if (!string.IsNullOrEmpty(deltaText))
                        {
                            EmitAssistantReasoning(deltaText);
                            MarkReasoningItemDelta(rItemId, rOutIdx);
                        }
                    }

                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.output_item.added", StringComparison.OrdinalIgnoreCase)
                    && root.TryGetProperty("item", out var itemEl)
                    && itemEl.ValueKind == JsonValueKind.Object
                    && itemEl.TryGetProperty("type", out var itemTypeEl)
                    && itemTypeEl.ValueKind == JsonValueKind.String
                    && (string.Equals(itemTypeEl.GetString(), "function_call", StringComparison.OrdinalIgnoreCase)
                        || string.Equals(itemTypeEl.GetString(), "custom_tool_call", StringComparison.OrdinalIgnoreCase)))
                {
                    var isCustom = string.Equals(itemTypeEl.GetString(), "custom_tool_call", StringComparison.OrdinalIgnoreCase);
                    var index = root.TryGetProperty("output_index", out var indexEl) && indexEl.ValueKind == JsonValueKind.Number
                        ? indexEl.GetInt32()
                        : toolCalls.Count;
                    var callId = itemEl.TryGetProperty("call_id", out var callIdEl) && callIdEl.ValueKind == JsonValueKind.String
                        ? callIdEl.GetString() ?? string.Empty
                        : string.Empty;
                    var rawName = itemEl.TryGetProperty("name", out var nameEl) && nameEl.ValueKind == JsonValueKind.String
                        ? nameEl.GetString() ?? string.Empty
                        : string.Empty;
                    var name = RestoreToolName(rawName, state.ReverseToolNames);

                    if (!state.ToolCallChatIndices.TryGetValue(index, out var chatIndex))
                    {
                        chatIndex = state.ToolCallChatIndices.Count;
                        state.ToolCallChatIndices[index] = chatIndex;
                    }

                    if (!toolCalls.TryGetValue(index, out var toolCall))
                    {
                        toolCall = new ResponsesToolCallState { IsCustom = isCustom };
                        toolCalls[index] = toolCall;
                    }
                    else if (isCustom)
                    {
                        toolCall.IsCustom = true;
                    }

                    if (!string.IsNullOrWhiteSpace(callId))
                    {
                        toolCall.Id = callId;
                    }
                    else if (string.IsNullOrWhiteSpace(toolCall.Id))
                    {
                        toolCall.Id = $"call_{Guid.NewGuid():N}";
                    }

                    if (!string.IsNullOrWhiteSpace(name))
                    {
                        toolCall.Name = name;
                    }

                    if (!state.RoleChunkSent)
                    {
                        builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                        {
                            ["role"] = "assistant",
                            ["content"] = string.Empty
                        }, null, null));
                        state.RoleChunkSent = true;
                    }

                    builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                    {
                        ["tool_calls"] = new JsonArray
                        {
                            new JsonObject
                            {
                                ["index"] = chatIndex,
                                ["id"] = toolCall.Id,
                                ["type"] = "function",
                                ["function"] = new JsonObject
                                {
                                    ["name"] = toolCall.Name,
                                    ["arguments"] = string.Empty
                                }
                            }
                        }
                    }, null, null));

                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.function_call_arguments.delta", StringComparison.OrdinalIgnoreCase))
                {
                    var outputIndex = root.TryGetProperty("output_index", out var indexEl) && indexEl.ValueKind == JsonValueKind.Number
                        ? indexEl.GetInt32()
                        : -1;
                    var deltaText = root.TryGetProperty("delta", out var deltaEl) && deltaEl.ValueKind == JsonValueKind.String
                        ? deltaEl.GetString() ?? string.Empty
                        : string.Empty;
                    if (outputIndex >= 0 && !string.IsNullOrEmpty(deltaText))
                    {
                        if (!toolCalls.TryGetValue(outputIndex, out var toolCall))
                        {
                            toolCall = new ResponsesToolCallState
                            {
                                Id = $"call_{Guid.NewGuid():N}"
                            };
                            toolCalls[outputIndex] = toolCall;
                        }

                        toolCall.Arguments.Append(deltaText);
                        toolCall.ArgumentsEmitted = true;

                        if (!state.ToolCallChatIndices.TryGetValue(outputIndex, out var chatIndex))
                        {
                            chatIndex = state.ToolCallChatIndices.Count;
                            state.ToolCallChatIndices[outputIndex] = chatIndex;
                        }

                        if (!state.RoleChunkSent)
                        {
                            builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                            {
                                ["role"] = "assistant",
                                ["content"] = string.Empty
                            }, null, null));
                            state.RoleChunkSent = true;
                        }

                        builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                        {
                            ["tool_calls"] = new JsonArray
                            {
                                new JsonObject
                                {
                                    ["index"] = chatIndex,
                                    ["function"] = new JsonObject
                                    {
                                        ["arguments"] = deltaText
                                    }
                                }
                            }
                        }, null, null));
                    }

                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.function_call_arguments.done", StringComparison.OrdinalIgnoreCase))
                {
                    var outputIndex = root.TryGetProperty("output_index", out var indexEl) && indexEl.ValueKind == JsonValueKind.Number
                        ? indexEl.GetInt32()
                        : -1;
                    var fullArgs = root.TryGetProperty("arguments", out var argsEl) && argsEl.ValueKind == JsonValueKind.String
                        ? argsEl.GetString() ?? string.Empty
                        : string.Empty;
                    if (outputIndex >= 0
                        && toolCalls.TryGetValue(outputIndex, out var toolCall) && !toolCall.ArgumentsEmitted)
                    {
                        var normalizedArgs = string.IsNullOrWhiteSpace(fullArgs) ? "{}" : fullArgs;
                        toolCall.Arguments.Append(normalizedArgs);
                        toolCall.ArgumentsEmitted = true;

                        if (!state.ToolCallChatIndices.TryGetValue(outputIndex, out var chatIndex))
                        {
                            chatIndex = state.ToolCallChatIndices.Count;
                            state.ToolCallChatIndices[outputIndex] = chatIndex;
                        }

                        if (!state.RoleChunkSent)
                        {
                            builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                            {
                                ["role"] = "assistant",
                                ["content"] = string.Empty
                            }, null, null));
                            state.RoleChunkSent = true;
                        }

                        builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                        {
                            ["tool_calls"] = new JsonArray
                            {
                                new JsonObject
                                {
                                    ["index"] = chatIndex,
                                    ["function"] = new JsonObject
                                    {
                                        ["arguments"] = normalizedArgs
                                    }
                                }
                            }
                        }, null, null));
                    }

                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.custom_tool_call_input.delta", StringComparison.OrdinalIgnoreCase))
                {
                    var outputIndex = root.TryGetProperty("output_index", out var indexEl) && indexEl.ValueKind == JsonValueKind.Number
                        ? indexEl.GetInt32()
                        : -1;
                    var deltaText = root.TryGetProperty("delta", out var deltaEl) && deltaEl.ValueKind == JsonValueKind.String
                        ? deltaEl.GetString() ?? string.Empty
                        : string.Empty;
                    if (outputIndex >= 0 && !string.IsNullOrEmpty(deltaText))
                    {
                        if (!toolCalls.TryGetValue(outputIndex, out var toolCall))
                        {
                            toolCall = new ResponsesToolCallState { Id = $"call_{Guid.NewGuid():N}", IsCustom = true };
                            toolCalls[outputIndex] = toolCall;
                        }
                        toolCall.IsCustom = true;
                        toolCall.CustomInput.Append(deltaText);
                    }

                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.custom_tool_call_input.done", StringComparison.OrdinalIgnoreCase))
                {
                    var outputIndex = root.TryGetProperty("output_index", out var indexEl) && indexEl.ValueKind == JsonValueKind.Number
                        ? indexEl.GetInt32()
                        : -1;
                    if (outputIndex >= 0 && toolCalls.TryGetValue(outputIndex, out var toolCall) && !toolCall.ArgumentsEmitted)
                    {
                        var customInput = root.TryGetProperty("input", out var inputEl) && inputEl.ValueKind == JsonValueKind.String
                            ? inputEl.GetString() ?? string.Empty
                            : toolCall.CustomInput.ToString();
                        var jsonArgs = new JsonObject { ["input"] = customInput }.ToJsonString();
                        toolCall.Arguments.Append(jsonArgs);
                        toolCall.ArgumentsEmitted = true;

                        if (!state.ToolCallChatIndices.TryGetValue(outputIndex, out var chatIndex))
                        {
                            chatIndex = state.ToolCallChatIndices.Count;
                            state.ToolCallChatIndices[outputIndex] = chatIndex;
                        }

                        if (!state.RoleChunkSent)
                        {
                            builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                            {
                                ["role"] = "assistant",
                                ["content"] = string.Empty
                            }, null, null));
                            state.RoleChunkSent = true;
                        }

                        builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                        {
                            ["tool_calls"] = new JsonArray
                            {
                                new JsonObject
                                {
                                    ["index"] = chatIndex,
                                    ["function"] = new JsonObject
                                    {
                                        ["arguments"] = jsonArgs
                                    }
                                }
                            }
                        }, null, null));
                    }

                    currentEvent = string.Empty;
                    return;
                }

                if (string.Equals(eventType, "response.output_item.done", StringComparison.OrdinalIgnoreCase)
                    && root.TryGetProperty("item", out var doneItemEl)
                    && doneItemEl.ValueKind == JsonValueKind.Object
                    && doneItemEl.TryGetProperty("type", out var doneTypeEl)
                    && doneTypeEl.ValueKind == JsonValueKind.String
                    && (string.Equals(doneTypeEl.GetString(), "function_call", StringComparison.OrdinalIgnoreCase)
                        || string.Equals(doneTypeEl.GetString(), "custom_tool_call", StringComparison.OrdinalIgnoreCase)))
                {
                    var isCustom = string.Equals(doneTypeEl.GetString(), "custom_tool_call", StringComparison.OrdinalIgnoreCase);
                    var outputIndex = root.TryGetProperty("output_index", out var indexEl) && indexEl.ValueKind == JsonValueKind.Number
                        ? indexEl.GetInt32()
                        : toolCalls.Count;
                    var callId = doneItemEl.TryGetProperty("call_id", out var callIdEl) && callIdEl.ValueKind == JsonValueKind.String
                        ? callIdEl.GetString() ?? string.Empty
                        : string.Empty;
                    var rawName = doneItemEl.TryGetProperty("name", out var nameEl) && nameEl.ValueKind == JsonValueKind.String
                        ? nameEl.GetString() ?? string.Empty
                        : string.Empty;
                    var name = RestoreToolName(rawName, state.ReverseToolNames);

                    if (!state.ToolCallChatIndices.TryGetValue(outputIndex, out var chatIndex))
                    {
                        chatIndex = state.ToolCallChatIndices.Count;
                        state.ToolCallChatIndices[outputIndex] = chatIndex;
                    }

                    if (!toolCalls.TryGetValue(outputIndex, out var toolCall))
                    {
                        toolCall = new ResponsesToolCallState
                        {
                            Id = string.IsNullOrWhiteSpace(callId) ? $"call_{Guid.NewGuid():N}" : callId,
                            Name = name,
                            IsCustom = isCustom
                        };
                        toolCalls[outputIndex] = toolCall;

                        if (!state.RoleChunkSent)
                        {
                            builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                            {
                                ["role"] = "assistant",
                                ["content"] = string.Empty
                            }, null, null));
                            state.RoleChunkSent = true;
                        }

                        builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                        {
                            ["tool_calls"] = new JsonArray
                            {
                                new JsonObject
                                {
                                    ["index"] = chatIndex,
                                    ["id"] = toolCall.Id,
                                    ["type"] = "function",
                                    ["function"] = new JsonObject
                                    {
                                        ["name"] = toolCall.Name,
                                        ["arguments"] = string.Empty
                                    }
                                }
                            }
                        }, null, null));
                    }

                    if (!toolCall.ArgumentsEmitted)
                    {
                        string? fallbackArgs = null;
                        if (isCustom)
                        {
                            var customInput = doneItemEl.TryGetProperty("input", out var inputEl) && inputEl.ValueKind == JsonValueKind.String
                                ? inputEl.GetString() ?? string.Empty
                                : toolCall.CustomInput.ToString();
                            fallbackArgs = new JsonObject { ["input"] = customInput }.ToJsonString();
                        }
                        else if (doneItemEl.TryGetProperty("arguments", out var argsEl))
                        {
                            fallbackArgs = argsEl.ValueKind == JsonValueKind.String
                                ? argsEl.GetString() ?? "{}"
                                : argsEl.GetRawText();
                            if (string.IsNullOrWhiteSpace(fallbackArgs)) fallbackArgs = "{}";
                        }
                        else
                        {
                            fallbackArgs = "{}";
                        }

                        if (!string.IsNullOrEmpty(fallbackArgs))
                        {
                            toolCall.Arguments.Append(fallbackArgs);
                            toolCall.ArgumentsEmitted = true;
                            builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                            {
                                ["tool_calls"] = new JsonArray
                                {
                                    new JsonObject
                                    {
                                        ["index"] = chatIndex,
                                        ["function"] = new JsonObject
                                        {
                                            ["arguments"] = fallbackArgs
                                        }
                                    }
                                }
                            }, null, null));
                        }
                    }

                    currentEvent = string.Empty;
                    return;
                }

                if ((string.Equals(eventType, "response.completed", StringComparison.OrdinalIgnoreCase)
                    || string.Equals(eventType, "response.incomplete", StringComparison.OrdinalIgnoreCase))
                    && root.TryGetProperty("response", out var completedResponse)
                    && completedResponse.ValueKind == JsonValueKind.Object)
                {
                    var incomplete = string.Equals(eventType, "response.incomplete", StringComparison.OrdinalIgnoreCase);
                    if (incomplete && !(completedResponse.TryGetProperty("incomplete_details", out var incompleteDetails)
                        && incompleteDetails.ValueKind == JsonValueKind.Object
                        && incompleteDetails.TryGetProperty("reason", out var incompleteReason)
                        && incompleteReason.ValueKind == JsonValueKind.String
                        && string.Equals(incompleteReason.GetString(), "max_output_tokens", StringComparison.OrdinalIgnoreCase)))
                    {
                        state.ConversionFailed = true;
                        return;
                    }
                    if (completedResponse.TryGetProperty("model", out var modelEl) && modelEl.ValueKind == JsonValueKind.String)
                    {
                        state.Model = modelEl.GetString() ?? state.Model;
                    }

                    if (completedResponse.TryGetProperty("output", out var completedOutputEl)
                        && completedOutputEl.ValueKind == JsonValueKind.Array)
                    {
                        var extractedTexts = new List<string>();
                        var completedIdx = -1;
                        foreach (var outputItem in completedOutputEl.EnumerateArray())
                        {
                            completedIdx++;
                            if (!outputItem.TryGetProperty("type", out var outputItemTypeEl)
                                || outputItemTypeEl.ValueKind != JsonValueKind.String)
                            {
                                continue;
                            }

                            var completedItemId = outputItem.TryGetProperty("id", out var cidEl) && cidEl.ValueKind == JsonValueKind.String
                                ? cidEl.GetString() ?? string.Empty
                                : string.Empty;
                            var outputItemType = outputItemTypeEl.GetString();
                            if (string.Equals(outputItemType, "message", StringComparison.OrdinalIgnoreCase)
                                && !WasMessageItemHandled(completedItemId, completedIdx)
                                && outputItem.TryGetProperty("content", out var outputContentEl)
                                && outputContentEl.ValueKind == JsonValueKind.Array)
                            {
                                foreach (var outputContentPart in outputContentEl.EnumerateArray())
                                {
                                    if (!outputContentPart.TryGetProperty("type", out var outputContentTypeEl)
                                        || outputContentTypeEl.ValueKind != JsonValueKind.String)
                                    {
                                        continue;
                                    }

                                    var outputContentType = outputContentTypeEl.GetString();
                                    if ((string.Equals(outputContentType, "output_text", StringComparison.OrdinalIgnoreCase)
                                            || string.Equals(outputContentType, "text", StringComparison.OrdinalIgnoreCase))
                                        && outputContentPart.TryGetProperty("text", out var outputContentTextEl)
                                        && outputContentTextEl.ValueKind == JsonValueKind.String)
                                    {
                                        extractedTexts.Add(outputContentTextEl.GetString() ?? string.Empty);
                                    }
                                    else if (string.Equals(outputContentType, "refusal", StringComparison.OrdinalIgnoreCase))
                                    {
                                        var rfText = outputContentPart.TryGetProperty("refusal", out var rfEl) && rfEl.ValueKind == JsonValueKind.String
                                            ? rfEl.GetString() ?? string.Empty
                                            : (outputContentPart.TryGetProperty("text", out var rtxEl) && rtxEl.ValueKind == JsonValueKind.String ? rtxEl.GetString() ?? string.Empty : string.Empty);
                                        if (!string.IsNullOrEmpty(rfText)) extractedTexts.Add(rfText);
                                    }
                                    else if ((string.Equals(outputContentType, "reasoning", StringComparison.OrdinalIgnoreCase)
                                              || string.Equals(outputContentType, "reasoning_summary", StringComparison.OrdinalIgnoreCase))
                                             && outputContentPart.TryGetProperty("text", out var outputReasoningTextEl)
                                             && outputReasoningTextEl.ValueKind == JsonValueKind.String
                                             && !WasReasoningItemHandled(completedItemId, completedIdx))
                                    {
                                        var completedReasoning = outputReasoningTextEl.GetString() ?? string.Empty;
                                        EmitAssistantReasoning(completedReasoning);
                                    }
                                }
                            }
                            else if (string.Equals(outputItemType, "reasoning", StringComparison.OrdinalIgnoreCase)
                                     && !WasReasoningItemHandled(completedItemId, completedIdx))
                            {
                                var completedReasoningSb = new StringBuilder();
                                if (outputItem.TryGetProperty("summary", out var summaryEl)
                                    && summaryEl.ValueKind == JsonValueKind.Array)
                                {
                                    foreach (var summaryPart in summaryEl.EnumerateArray())
                                    {
                                        if (summaryPart.ValueKind == JsonValueKind.Object
                                            && summaryPart.TryGetProperty("text", out var summaryTextEl)
                                            && summaryTextEl.ValueKind == JsonValueKind.String)
                                            completedReasoningSb.Append(summaryTextEl.GetString());
                                    }
                                }
                                if (outputItem.TryGetProperty("content", out var reasonContEl)
                                    && reasonContEl.ValueKind == JsonValueKind.Array)
                                {
                                    foreach (var reasonPart in reasonContEl.EnumerateArray())
                                    {
                                        if (reasonPart.ValueKind == JsonValueKind.Object
                                            && reasonPart.TryGetProperty("text", out var reasonTextEl)
                                            && reasonTextEl.ValueKind == JsonValueKind.String)
                                            completedReasoningSb.Append(reasonTextEl.GetString());
                                    }
                                }
                                if (completedReasoningSb.Length > 0)
                                {
                                    EmitAssistantReasoning(completedReasoningSb.ToString());
                                }
                            }
                            else if (string.Equals(outputItemType, "function_call", StringComparison.OrdinalIgnoreCase)
                                     || string.Equals(outputItemType, "custom_tool_call", StringComparison.OrdinalIgnoreCase))
                            {
                                var isCustom = string.Equals(outputItemType, "custom_tool_call", StringComparison.OrdinalIgnoreCase);
                                var index = outputItem.TryGetProperty("output_index", out var outputIndexEl)
                                    && outputIndexEl.ValueKind == JsonValueKind.Number
                                    ? outputIndexEl.GetInt32()
                                    : completedOutputEl.EnumerateArray().ToList().IndexOf(outputItem);
                                var callId = outputItem.TryGetProperty("call_id", out var callIdEl)
                                    && callIdEl.ValueKind == JsonValueKind.String
                                    ? callIdEl.GetString() ?? string.Empty
                                    : string.Empty;
                                var rawName = outputItem.TryGetProperty("name", out var nameEl)
                                    && nameEl.ValueKind == JsonValueKind.String
                                    ? nameEl.GetString() ?? string.Empty
                                    : string.Empty;
                                var name = RestoreToolName(rawName, state.ReverseToolNames);
                                string arguments;
                                if (isCustom)
                                {
                                    var customInput = outputItem.TryGetProperty("input", out var inputEl)
                                        ? (inputEl.ValueKind == JsonValueKind.String ? inputEl.GetString() ?? string.Empty : inputEl.GetRawText())
                                        : string.Empty;
                                    arguments = new JsonObject { ["input"] = customInput }.ToJsonString();
                                }
                                else
                                {
                                    arguments = outputItem.TryGetProperty("arguments", out var argumentsEl)
                                        ? argumentsEl.ValueKind == JsonValueKind.String
                                            ? argumentsEl.GetString() ?? "{}"
                                            : argumentsEl.GetRawText()
                                        : "{}";
                                    if (string.IsNullOrWhiteSpace(arguments)) arguments = "{}";
                                }

                                if (!state.ToolCallChatIndices.TryGetValue(index, out var chatIndex))
                                {
                                    chatIndex = state.ToolCallChatIndices.Count;
                                    state.ToolCallChatIndices[index] = chatIndex;
                                }

                                if (!toolCalls.TryGetValue(index, out var toolCall))
                                {
                                    toolCall = new ResponsesToolCallState
                                    {
                                        Id = string.IsNullOrWhiteSpace(callId) ? $"call_{Guid.NewGuid():N}" : callId,
                                        Name = name,
                                        IsCustom = isCustom
                                    };
                                    toolCalls[index] = toolCall;

                                    if (!state.RoleChunkSent)
                                    {
                                        builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                                        {
                                            ["role"] = "assistant",
                                            ["content"] = string.Empty
                                        }, null, null));
                                        state.RoleChunkSent = true;
                                    }

                                    builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                                    {
                                        ["tool_calls"] = new JsonArray
                                        {
                                            new JsonObject
                                            {
                                                ["index"] = chatIndex,
                                                ["id"] = toolCall.Id,
                                                ["type"] = "function",
                                                ["function"] = new JsonObject
                                                {
                                                    ["name"] = toolCall.Name,
                                                    ["arguments"] = string.Empty
                                                }
                                            }
                                        }
                                    }, null, null));
                                }

                                if (!string.IsNullOrEmpty(arguments) && !toolCall.ArgumentsEmitted && toolCall.Arguments.Length == 0)
                                {
                                    toolCall.Arguments.Append(arguments);
                                    toolCall.ArgumentsEmitted = true;
                                    builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject
                                    {
                                        ["tool_calls"] = new JsonArray
                                        {
                                            new JsonObject
                                            {
                                                ["index"] = chatIndex,
                                                ["function"] = new JsonObject
                                                {
                                                    ["arguments"] = arguments
                                                }
                                            }
                                        }
                                    }, null, null));
                                }
                            }
                        }

                        if (extractedTexts.Count > 0)
                        {
                            EmitAssistantText(string.Concat(extractedTexts));
                        }
                    }

                    var inputTokensFromUsage = false;
                    if (completedResponse.TryGetProperty("usage", out var usageEl) && usageEl.ValueKind == JsonValueKind.Object)
                    {
                        if (usageEl.TryGetProperty("input_tokens", out var inputEl) && inputEl.ValueKind == JsonValueKind.Number)
                        {
                            state.InputTokens = inputEl.GetInt32();
                            inputTokensFromUsage = true;
                        }

                        if (usageEl.TryGetProperty("output_tokens", out var outputEl) && outputEl.ValueKind == JsonValueKind.Number)
                        {
                            state.OutputTokens = outputEl.GetInt32();
                        }

                        if (usageEl.TryGetProperty("input_tokens_details", out var detailsEl)
                            && detailsEl.ValueKind == JsonValueKind.Object
                            && detailsEl.TryGetProperty("cached_tokens", out var cachedEl)
                            && cachedEl.ValueKind == JsonValueKind.Number)
                        {
                            state.CachedTokens = cachedEl.GetInt32();
                        }
                        if (usageEl.TryGetProperty("input_tokens_details", out var writeDetails) && writeDetails.ValueKind == JsonValueKind.Object)
                        {
                            if (writeDetails.TryGetProperty("cached_creation_tokens", out var written) && written.ValueKind == JsonValueKind.Number)
                                state.CacheWriteTokens = written.GetInt32();
                            else if (writeDetails.TryGetProperty("cache_write_tokens", out written) && written.ValueKind == JsonValueKind.Number)
                                state.CacheWriteTokens = written.GetInt32();
                        }
                    }

                    finishReason = incomplete ? "length" : toolCalls.Count > 0 ? "tool_calls" : "stop";
                    state.Completed = true;
                    // OpenAI 协议的 prompt_tokens 含缓存命中部分。completed 未提供 input_tokens 时，
                    // state.InputTokens 是调用方 seeding 的"不含缓存的新输入"，必须还原为 新输入+缓存
                    // 再输出，否则客户端侧按 prompt_tokens 计费会低估。
                    var promptTokens = inputTokensFromUsage ? state.InputTokens : state.InputTokens + state.CachedTokens + state.CacheWriteTokens;
                    builder.Append(BuildChatCompletionChunk(state.Model, new JsonObject(), finishReason, new JsonObject
                    {
                        ["prompt_tokens"] = promptTokens,
                        ["prompt_tokens_details"] = new JsonObject
                        {
                            ["cached_tokens"] = state.CachedTokens,
                            ["cached_creation_tokens"] = state.CacheWriteTokens
                        },
                        ["completion_tokens"] = state.OutputTokens,
                        ["total_tokens"] = promptTokens + state.OutputTokens
                    }));
                    builder.Append("data: [DONE]\n\n");
                }

                currentEvent = string.Empty;
            }

            while ((line = reader.ReadLine()) is not null)
            {
                if (line.StartsWith("event:", StringComparison.OrdinalIgnoreCase))
                {
                    currentEvent = line.Length > 6 ? line[6..].Trim() : string.Empty;
                    continue;
                }

                if (string.IsNullOrEmpty(line))
                {
                    FlushEvent();
                    continue;
                }

                if (line.StartsWith("data:", StringComparison.OrdinalIgnoreCase))
                {
                    var data = line.Length > 5 ? line[5..] : string.Empty;
                    if (data.StartsWith(' '))
                    {
                        data = data[1..];
                    }

                    dataLines.Add(data);
                }
            }

            FlushEvent();
            return builder.ToString();
        }
        catch
        {
            // 转换失败不能把原始 Responses SSE 当作 Chat SSE 返回。
            state.ConversionFailed = true;
            return string.Empty;
        }
    }

    /// <summary>
    /// 转换 Chat 消息内容为 Responses content 数组。
    /// </summary>
    private static JsonNode? ConvertChatContentToResponses(JsonNode? content, string role)
    {
        if (content is null)
        {
            return new JsonArray();
        }

        if (content is JsonValue value && value.TryGetValue(out string? stringContent))
        {
            return new JsonArray
            {
                new JsonObject
                {
                    ["type"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "output_text" : "input_text",
                    ["text"] = stringContent ?? string.Empty
                }
            };
        }

        if (content is not JsonArray contentArray)
        {
            return content.DeepClone();
        }

        var result = new JsonArray();
        foreach (var part in contentArray)
        {
            if (part is JsonValue textScalar && textScalar.TryGetValue(out string? rawScalar) && rawScalar is not null)
            {
                result.Add(new JsonObject
                {
                    ["type"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "output_text" : "input_text",
                    ["text"] = rawScalar
                });
                continue;
            }
            if (part is not JsonObject partObj) continue;

            var type = partObj["type"]?.ToString() ?? string.Empty;
            if (string.Equals(type, "text", StringComparison.OrdinalIgnoreCase)
                || string.Equals(type, "input_text", StringComparison.OrdinalIgnoreCase)
                || string.Equals(type, "output_text", StringComparison.OrdinalIgnoreCase))
            {
                result.Add(new JsonObject
                {
                    ["type"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "output_text" : "input_text",
                    ["text"] = partObj["text"]?.DeepClone() ?? string.Empty
                });
                continue;
            }

            if (string.Equals(type, "refusal", StringComparison.OrdinalIgnoreCase))
            {
                var refusalText = partObj["refusal"]?.ToString() ?? partObj["text"]?.ToString() ?? string.Empty;
                if (!string.IsNullOrEmpty(refusalText))
                {
                    result.Add(string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase)
                        ? new JsonObject { ["type"] = "refusal", ["refusal"] = refusalText }
                        : new JsonObject { ["type"] = "input_text", ["text"] = refusalText });
                }
                continue;
            }

            if (string.Equals(type, "image_url", StringComparison.OrdinalIgnoreCase))
            {
                if (string.IsNullOrWhiteSpace(partObj["image_url"]?["url"]?.ToString()))
                    throw new ProtocolConversionException("Chat image requires a URL.");
                result.Add(new JsonObject
                {
                    ["type"] = "input_image",
                    ["image_url"] = partObj["image_url"]?["url"]?.DeepClone() ?? string.Empty
                });
                continue;
            }

            if (string.Equals(type, "input_image", StringComparison.OrdinalIgnoreCase)
                && !string.IsNullOrWhiteSpace(partObj["image_url"]?.ToString()))
            {
                result.Add(new JsonObject
                {
                    ["type"] = "input_image",
                    ["image_url"] = partObj["image_url"]!.DeepClone()
                });
                continue;
            }

            if (string.Equals(type, "file", StringComparison.OrdinalIgnoreCase) && partObj["file"] is JsonObject fileObj)
            {
                var inputFile = new JsonObject { ["type"] = "input_file" };
                if (fileObj["file_data"]?.ToString() is { Length: > 0 } fd) inputFile["file_data"] = fd;
                if (fileObj["file_url"]?.ToString() is { Length: > 0 } fu) inputFile["file_url"] = fu;
                if (fileObj["file_id"]?.ToString() is { Length: > 0 } fi) inputFile["file_id"] = fi;
                if (fileObj["filename"]?.ToString() is { Length: > 0 } fn) inputFile["filename"] = fn;
                if (inputFile.Count > 1) result.Add(inputFile);
                continue;
            }

            if (string.Equals(type, "input_file", StringComparison.OrdinalIgnoreCase))
            {
                result.Add(partObj.DeepClone());
                continue;
            }

            if (string.Equals(type, "thinking", StringComparison.OrdinalIgnoreCase)
                || string.Equals(type, "reasoning", StringComparison.OrdinalIgnoreCase))
            {
                continue;
            }

            if (partObj["text"]?.ToString() is { Length: > 0 } fallbackText)
            {
                result.Add(new JsonObject
                {
                    ["type"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "output_text" : "input_text",
                    ["text"] = fallbackText
                });
            }
        }

        return result;
    }

    /// <summary>
    /// 转换 Chat tool_choice 为 Responses tool_choice。
    /// </summary>
    private static JsonNode? ConvertChatToolChoiceToResponses(JsonNode toolChoice, IReadOnlyDictionary<string, string>? toolNameForwardMap = null)
    {
        if (toolChoice is JsonValue value && value.TryGetValue(out string? stringValue))
        {
            return stringValue;
        }

        if (toolChoice is JsonObject obj)
        {
            var typeValue = obj["type"]?.ToString() ?? string.Empty;
            if (string.Equals(typeValue, "function", StringComparison.OrdinalIgnoreCase))
            {
                var functionName = obj["function"]?["name"]?.ToString();
                if (!string.IsNullOrWhiteSpace(functionName))
                {
                    return new JsonObject
                    {
                        ["type"] = "function",
                        ["name"] = MapShortToolName(functionName, toolNameForwardMap)
                    };
                }
            }
        }

        return toolChoice.DeepClone();
    }

    internal static IEnumerable<string?> ExtractChatToolNames(JsonObject root)
    {
        if (root["tools"] is not JsonArray tools) yield break;
        foreach (var toolNode in tools)
        {
            if (toolNode is JsonObject toolObj
                && string.Equals(toolObj["type"]?.ToString() ?? "function", "function", StringComparison.OrdinalIgnoreCase)
                && toolObj["function"]?["name"]?.ToString() is { Length: > 0 } name)
            {
                yield return name;
            }
        }
    }

    internal static IReadOnlyDictionary<string, string>? BuildChatReverseToolNames(string? originalChatRequestBody)
    {
        if (string.IsNullOrWhiteSpace(originalChatRequestBody)) return null;
        try
        {
            if (JsonNode.Parse(originalChatRequestBody) is not JsonObject root) return null;
            var (_, reverse) = BuildResponsesToolNameMaps(ExtractChatToolNames(root));
            return reverse.Count > 0 ? reverse : null;
        }
        catch
        {
            return null;
        }
    }

    public static void ConfigureChatReverseToolNames(ResponsesToChatStreamState state, string? originalChatRequestBody)
    {
        var reverse = BuildChatReverseToolNames(originalChatRequestBody);
        if (reverse is null) return;
        foreach (var (shortName, originalName) in reverse)
        {
            state.ReverseToolNames[shortName] = originalName;
        }
    }

    private static string RestoreToolName(string name, IReadOnlyDictionary<string, string>? reverseMap)
        => reverseMap is not null && reverseMap.TryGetValue(name, out var original) ? original : name;

    private static JsonNode ConvertChatToolContentToResponsesOutput(JsonNode? content)
    {
        if (content is null) return string.Empty;
        if (content is JsonValue value)
        {
            return value.TryGetValue<string>(out var s) ? s : value.ToJsonString();
        }
        if (content is not JsonArray array)
        {
            return content.ToJsonString();
        }

        var hasMultimodal = array.OfType<JsonObject>().Any(p =>
            p["type"]?.ToString() is "image_url" or "input_image" or "file" or "input_file");
        if (!hasMultimodal)
        {
            var texts = new List<string>();
            foreach (var part in array)
            {
                if (part is JsonObject obj && obj["type"]?.ToString() is "text" or "input_text")
                {
                    var text = obj["text"]?.ToString();
                    if (text is not null) texts.Add(text);
                }
                else
                {
                    texts.Add(part?.ToJsonString() ?? string.Empty);
                }
            }
            return string.Join("\n", texts);
        }

        var items = new JsonArray();
        foreach (var part in array)
        {
            if (part is not JsonObject obj)
            {
                items.Add(new JsonObject { ["type"] = "input_text", ["text"] = part?.ToJsonString() ?? string.Empty });
                continue;
            }
            var type = obj["type"]?.ToString() ?? string.Empty;
            if (string.Equals(type, "text", StringComparison.OrdinalIgnoreCase)
                || string.Equals(type, "input_text", StringComparison.OrdinalIgnoreCase))
            {
                items.Add(new JsonObject { ["type"] = "input_text", ["text"] = obj["text"]?.ToString() ?? string.Empty });
            }
            else if (string.Equals(type, "image_url", StringComparison.OrdinalIgnoreCase)
                     && obj["image_url"]?["url"]?.ToString() is { Length: > 0 } imageUrl)
            {
                items.Add(new JsonObject { ["type"] = "input_image", ["image_url"] = imageUrl });
            }
            else if (string.Equals(type, "input_image", StringComparison.OrdinalIgnoreCase)
                     && obj["image_url"]?.ToString() is { Length: > 0 } directUrl)
            {
                items.Add(new JsonObject { ["type"] = "input_image", ["image_url"] = directUrl });
            }
            else if (string.Equals(type, "file", StringComparison.OrdinalIgnoreCase) && obj["file"] is JsonObject fileObj)
            {
                var inputFile = new JsonObject { ["type"] = "input_file" };
                if (fileObj["file_data"]?.ToString() is { Length: > 0 } fd) inputFile["file_data"] = fd;
                if (fileObj["file_url"]?.ToString() is { Length: > 0 } fu) inputFile["file_url"] = fu;
                if (fileObj["file_id"]?.ToString() is { Length: > 0 } fi) inputFile["file_id"] = fi;
                if (fileObj["filename"]?.ToString() is { Length: > 0 } fn) inputFile["filename"] = fn;
                items.Add(inputFile.Count > 1 ? inputFile : new JsonObject { ["type"] = "input_text", ["text"] = obj.ToJsonString() });
            }
            else if (string.Equals(type, "input_file", StringComparison.OrdinalIgnoreCase))
            {
                items.Add(obj.DeepClone());
            }
            else
            {
                items.Add(new JsonObject { ["type"] = "input_text", ["text"] = obj.ToJsonString() });
            }
        }
        return items.Count > 0 ? items : string.Empty;
    }

    /// <summary>
    /// 构造单个 Chat Completions SSE 数据块。
    /// </summary>
    private static string BuildChatCompletionChunk(string modelName, JsonObject deltaObject, string? finishReason, JsonObject? usage)
    {
        var payload = new JsonObject
        {
            ["id"] = $"chatcmpl-{Guid.NewGuid():N}",
            ["object"] = "chat.completion.chunk",
            ["created"] = DateTimeOffset.UtcNow.ToUnixTimeSeconds(),
            ["model"] = modelName,
            ["choices"] = new JsonArray
            {
                new JsonObject
                {
                    ["index"] = 0,
                    ["delta"] = deltaObject,
                    ["finish_reason"] = finishReason is null ? null : JsonValue.Create(finishReason)
                }
            }
        };

        if (usage is not null)
        {
            payload["usage"] = usage;
        }

        return $"data: {payload.ToJsonString()}\n\n";
    }

    /// <summary>
    /// 从 Responses 请求体中提取模型名称。
    /// </summary>
    public static string ExtractResponsesModel(string requestBody)
    {
        try
        {
            using var doc = JsonDocument.Parse(requestBody);
            return doc.RootElement.TryGetProperty("model", out var modelEl)
                ? modelEl.GetString() ?? string.Empty
                : string.Empty;
        }
        catch
        {
            return string.Empty;
        }
    }

    /// <summary>
    /// 从 Responses 请求体中判断是否启用流式。
    /// </summary>
    public static bool ExtractResponsesStream(string requestBody)
    {
        try
        {
            using var doc = JsonDocument.Parse(requestBody);
            return doc.RootElement.TryGetProperty("stream", out var streamEl)
                && streamEl.ValueKind == JsonValueKind.True;
        }
        catch
        {
            return false;
        }
    }

    /// <summary>
    /// 从 Responses 请求体中提取 reasoning effort。
    /// </summary>
    public static string ExtractResponsesReasoningEffort(string requestBody)
    {
        try
        {
            using var doc = JsonDocument.Parse(requestBody);
            if (doc.RootElement.TryGetProperty("reasoning", out var reasoning)
                && reasoning.ValueKind == JsonValueKind.Object
                && reasoning.TryGetProperty("effort", out var reasoningEffort)
                && reasoningEffort.ValueKind == JsonValueKind.String)
            {
                return reasoningEffort.GetString()?.Trim().ToLowerInvariant() ?? string.Empty;
            }

            if (doc.RootElement.TryGetProperty("output_config", out var outputConfig)
                && outputConfig.ValueKind == JsonValueKind.Object
                && outputConfig.TryGetProperty("effort", out var outputConfigEffort)
                && outputConfigEffort.ValueKind == JsonValueKind.String)
            {
                return outputConfigEffort.GetString()?.Trim().ToLowerInvariant() ?? string.Empty;
            }
        }
        catch
        {
        }

        return string.Empty;
    }

    /// <summary>
    /// 解析 Responses 的 input 字段为 Chat Completions 的 messages 数组。
    /// </summary>
    private static void ParseResponsesInputToMessages(JsonNode inputNode, JsonArray messages, bool keepReasoning)
    {
        // 纯字符串 → 单条 user 消息
        if (inputNode is JsonValue jsonValue && jsonValue.TryGetValue(out string? strValue))
        {
            messages.Add(new JsonObject { ["role"] = "user", ["content"] = strValue });
            return;
        }

        // 数组
        if (inputNode is not JsonArray inputArray)
        {
            return;
        }

        JsonObject? lastAssistant = null;
        var pendingReasoning = new StringBuilder();

        foreach (var item in inputArray)
        {
            if (item is not JsonObject itemObj)
            {
                continue;
            }

            var type = itemObj["type"]?.ToString() ?? "";
            if (type == "additional_tools") continue;

            if (type == "reasoning" && keepReasoning)
            {
                if (itemObj["summary"] is JsonArray summary)
                    foreach (var part in summary.OfType<JsonObject>()) pendingReasoning.Append(part["text"]?.ToString());
                continue;
            }

            // function_call_output → tool 消息
            if (type is "function_call_output" or "custom_tool_call_output" or "tool_search_output")
            {
                messages.Add(new JsonObject
                {
                    ["role"] = "tool",
                    ["tool_call_id"] = itemObj["call_id"]?.DeepClone() ?? "",
                    ["content"] = itemObj["output"]?.DeepClone() ?? itemObj["tools"]?.ToJsonString() ?? ""
                });
                lastAssistant = null;
                continue;
            }

            // function_call → 合并到 assistant 消息的 tool_calls
            if (type is "function_call" or "custom_tool_call" or "tool_search_call")
            {
                if (lastAssistant is null)
                {
                    lastAssistant = new JsonObject { ["role"] = "assistant", ["content"] = "" };
                    if (pendingReasoning.Length > 0) { lastAssistant["reasoning_content"] = pendingReasoning.ToString(); pendingReasoning.Clear(); }
                    messages.Add(lastAssistant);
                }

                if (lastAssistant["tool_calls"] is not JsonArray)
                {
                    lastAssistant["tool_calls"] = new JsonArray();
                }

                ((JsonArray)lastAssistant["tool_calls"]!).Add(new JsonObject
                {
                    ["id"] = itemObj["call_id"]?.DeepClone() ?? itemObj["id"]?.DeepClone() ?? "",
                    ["type"] = "function",
                    ["function"] = new JsonObject
                    {
                        ["name"] = type == "tool_search_call" ? "tool_search" : FlatToolName(itemObj["namespace"]?.ToString(), itemObj["name"]?.ToString() ?? ""),
                        ["arguments"] = type == "custom_tool_call"
                            ? new JsonObject { ["input"] = itemObj["input"]?.ToString() ?? "" }.ToJsonString()
                            : itemObj["arguments"] is JsonValue av ? av.ToString() : itemObj["arguments"]?.ToJsonString() ?? "{}"
                    }
                });
                continue;
            }

            // 带角色的普通消息
            var role = itemObj["role"]?.ToString();
            if (!string.IsNullOrEmpty(role))
            {
                var content = ConvertResponsesContentToChat(itemObj["content"], role);
                var msg = new JsonObject { ["role"] = role, ["content"] = content };
                if (role == "assistant" && pendingReasoning.Length > 0)
                {
                    msg["reasoning_content"] = pendingReasoning.ToString();
                    pendingReasoning.Clear();
                }
                else if (role != "assistant") pendingReasoning.Clear();
                messages.Add(msg);
                lastAssistant = role == "assistant" ? msg : null;
            }
        }
    }

    /// <summary>
    /// 转换 Responses 内容格式为 Chat Completions 内容格式。
    /// </summary>
    private static JsonNode? ConvertResponsesContentToChat(JsonNode? content, string role)
    {
        if (content is null)
        {
            return "";
        }

        if (content is JsonValue sv && sv.TryGetValue(out string? str))
        {
            return str;
        }

        if (content is not JsonArray contentArray)
        {
            return content.DeepClone();
        }

        var result = new JsonArray();
        foreach (var item in contentArray)
        {
            if (item is not JsonObject itemObj)
            {
                continue;
            }

            var type = itemObj["type"]?.ToString() ?? "";
            switch (type)
            {
                case "input_text":
                case "output_text":
                    result.Add(new JsonObject { ["type"] = "text", ["text"] = itemObj["text"]?.DeepClone() ?? "" });
                    break;
                case "input_image":
                    if (string.IsNullOrWhiteSpace(itemObj["image_url"]?.ToString()))
                        throw new ProtocolConversionException("Responses image requires image_url for Chat upstream.");
                    result.Add(new JsonObject
                    {
                        ["type"] = "image_url",
                        ["image_url"] = new JsonObject { ["url"] = itemObj["image_url"]?.DeepClone() ?? "" }
                    });
                    break;
                case "input_file":
                    throw new ProtocolConversionException("Responses file input cannot be converted to Chat safely.");
                default:
                    throw new ProtocolConversionException("Responses content block cannot be converted to Chat safely.");
            }
        }

        return result.Count == 1 && result[0]?["type"]?.ToString() == "text"
            ? result[0]!["text"]?.DeepClone() ?? ""
            : result;
    }

    /// <summary>
    /// 转换 Responses 的 tool_choice 格式为 Chat Completions 格式。
    /// </summary>
    private static JsonNode? ConvertResponsesToolChoiceToChat(
        JsonNode toolChoice,
        JsonArray? availableTools = null)
    {
        if (toolChoice is JsonValue jv && jv.TryGetValue(out string? sv))
        {
            // 内置工具被过滤后，required 已无法满足，改为不强制调用工具，避免上游再次拒绝请求。
            return string.Equals(sv, "required", StringComparison.OrdinalIgnoreCase)
                && availableTools is not null
                && availableTools.Count == 0
                ? "none"
                : sv;
        }

        if (toolChoice is JsonObject obj)
        {
            var typeVal = obj["type"]?.ToString() ?? string.Empty;
            if (typeVal is "function" or "custom"
                && obj.ContainsKey("name"))
            {
                var functionName = FlatToolName(obj["namespace"]?.ToString(), obj["name"]?.ToString() ?? string.Empty);
                var functionExists = availableTools is null
                    || availableTools
                        .OfType<JsonObject>()
                        .Any(tool => string.Equals(
                            tool["type"]?.ToString(),
                            "function",
                            StringComparison.OrdinalIgnoreCase)
                            && string.Equals(
                                tool["function"]?["name"]?.ToString(),
                                functionName,
                                StringComparison.Ordinal));
                return functionExists
                    ? new JsonObject
                    {
                        ["type"] = "function",
                        ["function"] = new JsonObject { ["name"] = functionName }
                    }
                    : "none";
            }

            // Responses 内置工具的 tool_choice 在 Chat 上游没有对应能力。
            return "none";
        }

        return toolChoice.DeepClone();
    }

    /// <summary>
    /// 确保 reasoning 输出项已创建（Anthropic→Responses 流式桥接）。
    /// thinking 增量在 Responses 协议必须挂在一个 reasoning 输出项下，客户端才能跨轮回传。
    /// </summary>
    private static void EnsureReasoningItemStarted(ChatToResponsesStreamState state, StringBuilder builder)
    {
        if (state.ReasoningItemAdded)
        {
            return;
        }

        state.ReasoningItemOutputIndex = NextResponsesOutputIndex(state);
        state.ReasoningItemAdded = true;
        state.ReasoningItemId = $"rs_{Guid.NewGuid():N}";
        state.ReservedOutputIndexes = Math.Max(state.ReservedOutputIndexes, state.ReasoningItemOutputIndex + 1);

        builder.Append(BuildResponsesEvent("response.output_item.added", new JsonObject
        {
            ["type"] = "reasoning",
            ["id"] = state.ReasoningItemId,
            ["status"] = "in_progress",
            ["summary"] = new JsonArray()
        }, outputIndex: state.ReasoningItemOutputIndex));
        var part = new JsonObject { ["type"] = "response.reasoning_summary_part.added", ["item_id"] = state.ReasoningItemId,
            ["output_index"] = state.ReasoningItemOutputIndex, ["summary_index"] = 0,
            ["part"] = new JsonObject { ["type"] = "summary_text", ["text"] = "" } };
        builder.Append($"event: response.reasoning_summary_part.added\ndata: {part.ToJsonString()}\n\n");
    }

    /// <summary>
    /// 关闭 reasoning 输出项；携带签名时把签名编码进 encrypted_content 桥接载体，
    /// 下一轮请求方向（BuildAnthropicRequestFromResponses）识别后还原带签名的 thinking block。
    /// </summary>
    private static void CloseReasoningItemIfNeeded(ChatToResponsesStreamState state, StringBuilder builder)
    {
        if (!state.ReasoningItemAdded || state.ReasoningItemClosed)
        {
            return;
        }

        state.ReasoningItemClosed = true;
        var reasoningText = state.ReasoningText.ToString();
        var item = new JsonObject
        {
            ["type"] = "reasoning",
            ["id"] = state.ReasoningItemId,
            ["status"] = "completed",
            ["summary"] = new JsonArray()
        };
        if (reasoningText.Length > 0)
        {
            ((JsonArray)item["summary"]!).Add(new JsonObject { ["type"] = "summary_text", ["text"] = reasoningText });
        }

        if (!string.IsNullOrEmpty(state.ReasoningSignature))
        {
            item["encrypted_content"] = EncodeAnthropicThinkingBridge(reasoningText, state.ReasoningSignature);
        }

        builder.Append(BuildResponsesEvent("response.reasoning_summary_text.done", reasoningText,
            outputIndex: state.ReasoningItemOutputIndex, itemId: state.ReasoningItemId));
        var partDone = new JsonObject { ["type"] = "response.reasoning_summary_part.done", ["item_id"] = state.ReasoningItemId,
            ["output_index"] = state.ReasoningItemOutputIndex, ["summary_index"] = 0,
            ["part"] = new JsonObject { ["type"] = "summary_text", ["text"] = reasoningText } };
        builder.Append($"event: response.reasoning_summary_part.done\ndata: {partDone.ToJsonString()}\n\n");

        state.CompletedItems[state.ReasoningItemOutputIndex] = (JsonObject)item.DeepClone();
        builder.Append(BuildResponsesEvent("response.output_item.done", item, outputIndex: state.ReasoningItemOutputIndex));
    }

    /// <summary>
    /// 确保 message 输出项已创建。
    /// </summary>
    private static void EnsureMessageStarted(ChatToResponsesStreamState state, StringBuilder builder)
    {
        if (state.MessageAdded)
        {
            return;
        }

        state.MessageOutputIndex = NextResponsesOutputIndex(state);
        state.MessageAdded = true;
        state.MessageId = $"msg_{Guid.NewGuid():N}";

        builder.Append(BuildResponsesEvent("response.output_item.added", new JsonObject
        {
            ["type"] = "message",
            ["id"] = state.MessageId,
            ["status"] = "in_progress",
            ["role"] = "assistant",
            ["content"] = new JsonArray()
        }, outputIndex: state.MessageOutputIndex));

        builder.Append(BuildResponsesEvent("response.content_part.added", new JsonObject
        {
            ["type"] = "output_text",
            ["text"] = ""
        }, outputIndex: state.MessageOutputIndex, contentIndex: 0));
    }

    /// <summary>
    /// 构造单个 Responses SSE 事件，参数为 JSON 对象。
    /// </summary>
    private static string BuildResponsesEvent(string eventType, JsonObject data, int outputIndex = -1, int contentIndex = -1, string? itemId = null)
    {
        var evt = new JsonObject { ["type"] = eventType };
        if (outputIndex >= 0)
        {
            evt["output_index"] = outputIndex;
        }
        if (contentIndex >= 0)
        {
            evt["content_index"] = contentIndex;
        }
        if (itemId is not null)
        {
            evt["item_id"] = itemId;
        }

        // 把 data 中的字段合并到事件对象
        if (string.Equals(eventType, "response.created", StringComparison.OrdinalIgnoreCase)
            || string.Equals(eventType, "response.in_progress", StringComparison.OrdinalIgnoreCase)
            || string.Equals(eventType, "response.completed", StringComparison.OrdinalIgnoreCase)
            || string.Equals(eventType, "response.incomplete", StringComparison.OrdinalIgnoreCase)
            || string.Equals(eventType, "response.failed", StringComparison.OrdinalIgnoreCase))
        {
            evt["response"] = data;
        }
        else if (string.Equals(eventType, "response.output_item.added", StringComparison.OrdinalIgnoreCase)
            || string.Equals(eventType, "response.output_item.done", StringComparison.OrdinalIgnoreCase))
        {
            evt["item"] = data;
        }
        else if (string.Equals(eventType, "response.content_part.added", StringComparison.OrdinalIgnoreCase)
            || string.Equals(eventType, "response.content_part.done", StringComparison.OrdinalIgnoreCase))
        {
            evt["part"] = data;
        }
        else
        {
            // delta 类型事件，data 直接是字符串
            return $"event: {eventType}\ndata: {data.ToJsonString()}\n\n";
        }

        return $"event: {eventType}\ndata: {evt.ToJsonString()}\n\n";
    }

    /// <summary>
    /// 构造单个 Responses SSE 事件，参数为纯文本 delta。
    /// </summary>
    private static string BuildResponsesEvent(string eventType, string deltaText, int outputIndex = -1, int contentIndex = -1, string? itemId = null)
    {
        var evt = new JsonObject { ["type"] = eventType,
            [eventType.EndsWith(".done", StringComparison.Ordinal) ? "text" : "delta"] = deltaText };
        if (outputIndex >= 0)
        {
            evt["output_index"] = outputIndex;
        }
        if (contentIndex >= 0)
        {
            evt["content_index"] = contentIndex;
        }
        if (itemId is not null)
        {
            evt["item_id"] = itemId;
        }
        if (eventType.StartsWith("response.reasoning_summary_text.", StringComparison.Ordinal)) evt["summary_index"] = 0;

        return $"event: {eventType}\ndata: {evt.ToJsonString()}\n\n";
    }

    private static void CopyIfPresent(JsonObject source, JsonObject target, string propertyName)
    {
        if (source.TryGetPropertyValue(propertyName, out var value) && value is not null)
        {
            target[propertyName] = value.DeepClone();
        }
    }
}
