using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;

namespace AITool.Protocol;

/// <summary>
/// 负责 Anthropic Messages 与 OpenAI Responses 两个协议之间的直接转换。
/// 与早期"经 OpenAI Chat Completions 两段中转"的实现不同，这里逐字段互转，
/// 避免 Chat 中间表示无法表达 thinking 签名、reasoning 输出项、文件内容等语义造成的信息丢失。
/// </summary>
public static partial class ProxyProtocolBridge
{
    /// <summary>
    /// thinking 签名桥接载体前缀。Anthropic thinking block 的签名字段在 Responses 协议中没有对应物，
    /// 响应方向把 {thinking, signature} 编码进 reasoning 输出项的 encrypted_content 字段，
    /// 请求方向识别该前缀后还原成带签名的 thinking block 发回 Anthropic 上游。
    /// 该格式仅在本桥接层的两端使用，上游与客户端都无需理解。
    /// </summary>
    private const string AnthropicThinkingBridgePrefix = "aitool-anthropic-thinking-v1:";

    /// <summary>
    /// 将 Anthropic 请求体直接转换为 Responses API 请求体（不经 Chat Completions 中转）。
    /// </summary>
    public static string BuildResponsesRequestFromAnthropic(JsonObject rootNode, string targetModelName, bool enableStreaming)
    {
        var input = new JsonArray();
        string? instructions = null;
        var (toolNameForwardMap, _) = BuildResponsesToolNameMaps(ExtractAnthropicToolNames(rootNode));

        var systemNode = rootNode["system"];
        if (systemNode is not null)
        {
            var systemText = ExtractSystemContent(systemNode);
            if (!string.IsNullOrWhiteSpace(systemText))
            {
                instructions = systemText;
            }
        }

        if (rootNode["messages"] is JsonArray srcMessages)
        {
            var pendingToolUseIds = new List<string>();
            foreach (var msg in srcMessages)
            {
                if (msg is not JsonObject msgObj)
                {
                    continue;
                }

                var role = msgObj["role"]?.GetValue<string>() ?? "user";

                // messages 数组里混入的 system 条目（claude-code 新版常见）合并进 instructions，
                // Responses 的 input 不接受 system 角色的消息项。
                if (string.Equals(role, "system", StringComparison.OrdinalIgnoreCase))
                {
                    var extraSystemText = ExtractOpenAiContentAsString(msgObj["content"]) ?? string.Empty;
                    if (!string.IsNullOrWhiteSpace(extraSystemText))
                    {
                        instructions = string.IsNullOrWhiteSpace(instructions)
                            ? extraSystemText
                            : string.Concat(instructions, "\n\n", extraSystemText);
                    }

                    continue;
                }

                if (msgObj["content"] is not JsonArray rawBlocks)
                {
                    pendingToolUseIds.Clear();
                    // 字符串 content：user/assistant 纯文本各生成一个 message 输出项。
                    var plainText = msgObj["content"] is JsonValue textValue && textValue.TryGetValue<string>(out var s)
                        ? s
                        : msgObj["content"]?.ToString() ?? string.Empty;
                    if (!string.IsNullOrWhiteSpace(plainText))
                    {
                        input.Add(BuildResponsesMessageItem(role, new JsonArray
                        {
                            new JsonObject
                            {
                                ["type"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "output_text" : "input_text",
                                ["text"] = plainText
                            }
                        }));
                    }

                    continue;
                }

                var blocks = string.Equals(role, "user", StringComparison.OrdinalIgnoreCase) && pendingToolUseIds.Count > 0
                    ? AlignAnthropicToolResults(rawBlocks, pendingToolUseIds)
                    : rawBlocks;
                pendingToolUseIds.Clear();

                // 内容块按到达顺序转换；文本累积成 message 输出项，工具调用紧跟其后作为顶层 item。
                var pendingParts = new JsonArray();
                foreach (var block in blocks)
                {
                    if (block is not JsonObject blockObj)
                    {
                        continue;
                    }

                    var type = blockObj["type"]?.GetValue<string>() ?? "";

                    if (type == "text")
                    {
                        var text = blockObj["text"]?.GetValue<string>();
                        if (string.IsNullOrEmpty(text))
                        {
                            continue;
                        }

                        pendingParts.Add(new JsonObject
                        {
                            ["type"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "output_text" : "input_text",
                            ["text"] = text
                        });
                    }
                    else if (type == "thinking")
                    {
                        FlushPendingMessageItem(input, ref pendingParts, role);
                        // Claude's thinking and signatures are not Responses provider state.
                        // A synthetic rs_ id is treated as a stored item reference, and our
                        // bridge envelope is not encrypted_content the provider can verify.
                        // Omit this historical block, just as for redacted thinking below.
                    }
                    else if (type == "redacted_thinking")
                    {
                        FlushPendingMessageItem(input, ref pendingParts, role);
                        // Opaque Claude state cannot be decrypted or replayed by another provider.
                    }
                    else if (type == "image" && blockObj["source"] is JsonObject imgSrc)
                    {
                        var sourceType = imgSrc["type"]?.ToString();
                        var mediaType = imgSrc["media_type"]?.GetValue<string>() ?? "image/png";
                        var data = imgSrc["data"]?.GetValue<string>() ?? string.Empty;
                        var url = sourceType == "url" ? imgSrc["url"]?.GetValue<string>() :
                            sourceType == "base64" && !string.IsNullOrEmpty(data) ? $"data:{mediaType};base64,{data}" : null;
                        if (string.IsNullOrWhiteSpace(url)) throw new ProtocolConversionException("Unsupported Anthropic image source.");
                        pendingParts.Add(new JsonObject { ["type"] = "input_image", ["image_url"] = url });
                    }
                    else if (type == "image")
                        throw new ProtocolConversionException("Unsupported Anthropic image source.");
                    else if (type == "document" && blockObj["source"] is JsonObject docSrc)
                    {
                        var docSourceType = docSrc["type"]?.GetValue<string>();
                        var docTitle = blockObj["title"]?.GetValue<string>();
                        if (string.Equals(docSourceType, "base64", StringComparison.OrdinalIgnoreCase))
                        {
                            // Responses 的 input_file 承载 Anthropic document 的 base64 内容。
                            var mediaType = docSrc["media_type"]?.GetValue<string>() ?? "application/pdf";
                            var data = docSrc["data"]?.GetValue<string>() ?? string.Empty;
                            var fileItem = new JsonObject
                            {
                                ["type"] = "input_file",
                                ["file_data"] = $"data:{mediaType};base64,{data}"
                            };
                            if (!string.IsNullOrWhiteSpace(docTitle))
                            {
                                fileItem["filename"] = docTitle;
                            }

                            pendingParts.Add(fileItem);
                        }
                        else if (string.Equals(docSourceType, "url", StringComparison.OrdinalIgnoreCase)
                                 && docSrc["url"]?.GetValue<string>() is { Length: > 0 } docUrl)
                        {
                            var fileItem = new JsonObject
                            {
                                ["type"] = "input_file",
                                ["file_url"] = docUrl
                            };
                            if (!string.IsNullOrWhiteSpace(docTitle))
                            {
                                fileItem["filename"] = docTitle;
                            }

                            pendingParts.Add(fileItem);
                        }
                        else if (string.Equals(docSourceType, "text", StringComparison.OrdinalIgnoreCase))
                        {
                            // Claude Code 内联纯文本文档：保留文本正文而非抛 400 中断会话。
                            var docText = docSrc["data"]?.GetValue<string>() ?? docSrc["text"]?.GetValue<string>() ?? string.Empty;
                            var formatted = !string.IsNullOrWhiteSpace(docTitle)
                                ? $"[document: {docTitle}]\n{docText}"
                                : docText;
                            if (!string.IsNullOrEmpty(formatted))
                            {
                                pendingParts.Add(new JsonObject
                                {
                                    ["type"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "output_text" : "input_text",
                                    ["text"] = formatted
                                });
                            }
                        }
                        else if (string.Equals(docSourceType, "content", StringComparison.OrdinalIgnoreCase))
                        {
                            var contentNode = docSrc["content"];
                            if (contentNode is JsonValue scalar && scalar.TryGetValue<string>(out var scalarText) && !string.IsNullOrEmpty(scalarText))
                            {
                                pendingParts.Add(new JsonObject
                                {
                                    ["type"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "output_text" : "input_text",
                                    ["text"] = scalarText
                                });
                            }
                            else if (contentNode is JsonArray docBlocks)
                            {
                                foreach (var subBlock in docBlocks.OfType<JsonObject>())
                                {
                                    var subType = subBlock["type"]?.GetValue<string>() ?? "";
                                    if (subType == "text" && subBlock["text"]?.GetValue<string>() is { Length: > 0 } subText)
                                    {
                                        pendingParts.Add(new JsonObject
                                        {
                                            ["type"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "output_text" : "input_text",
                                            ["text"] = subText
                                        });
                                    }
                                    else if (subType == "image" && subBlock["source"] is JsonObject subImgSrc)
                                    {
                                        var subImgType = subImgSrc["type"]?.ToString();
                                        var subImgMedia = subImgSrc["media_type"]?.GetValue<string>() ?? "image/png";
                                        var subImgData = subImgSrc["data"]?.GetValue<string>() ?? string.Empty;
                                        var subUrl = subImgType == "url"
                                            ? subImgSrc["url"]?.GetValue<string>()
                                            : subImgType == "base64" && !string.IsNullOrEmpty(subImgData) ? $"data:{subImgMedia};base64,{subImgData}" : null;
                                        if (!string.IsNullOrWhiteSpace(subUrl))
                                        {
                                            pendingParts.Add(new JsonObject { ["type"] = "input_image", ["image_url"] = subUrl });
                                        }
                                    }
                                }
                            }
                        }
                        else
                        {
                            throw new ProtocolConversionException("Unsupported Anthropic document source.");
                        }
                    }
                    else if (type == "document")
                        throw new ProtocolConversionException("Unsupported Anthropic document source.");
                    else if (type == "compaction")
                    {
                        var compactText = blockObj["content"]?.GetValue<string>();
                        if (!string.IsNullOrEmpty(compactText))
                        {
                            pendingParts.Add(new JsonObject
                            {
                                ["type"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "output_text" : "input_text",
                                ["text"] = compactText
                            });
                        }
                    }
                    else if (type is "tool_result" or "mcp_tool_result")
                    {
                        // Responses 的 function_call_output.output 同时支持字符串与多模态数组（input_text/input_image/input_file），
                        // 保留图片、PDF、tool_reference（ToolSearch）等工具结果，避免工具调用后整条历史崩溃。
                        var toolOutput = BuildResponsesToolResultOutput(
                            blockObj["content"],
                            blockObj["is_error"]?.GetValue<bool>() == true);
                        // tool_result 是顶层 function_call_output item，必须先落盘累积的文本。
                        FlushPendingMessageItem(input, ref pendingParts, role);
                        var rawToolUseId = blockObj["tool_use_id"]?.GetValue<string>() ?? string.Empty;
                        if (string.IsNullOrWhiteSpace(rawToolUseId))
                        {
                            var fallbackText = toolOutput is JsonValue jv && jv.TryGetValue<string>(out var ts)
                                ? ts
                                : toolOutput.ToJsonString();
                            pendingParts.Add(new JsonObject
                            {
                                ["type"] = "input_text",
                                ["text"] = $"Tool output:\n{(string.IsNullOrWhiteSpace(fallbackText) ? "(empty)" : fallbackText)}"
                            });
                        }
                        else
                        {
                            input.Add(new JsonObject
                            {
                                ["type"] = "function_call_output",
                                ["call_id"] = ShortenCodexCallId(rawToolUseId),
                                ["output"] = toolOutput
                            });
                        }
                    }
                    else if (type is "tool_use" or "mcp_tool_use")
                    {
                        // assistant 的 tool_use 是顶层 function_call item；thinking 历史块无对应物，丢弃
                        // （与经 Chat 中转的旧路径行为一致，签名信息无法在请求方向重建）。
                        FlushPendingMessageItem(input, ref pendingParts, role);
                        var rawCallId = blockObj["id"]?.GetValue<string>();
                        if (!string.IsNullOrWhiteSpace(rawCallId))
                        {
                            pendingToolUseIds.Add(rawCallId);
                        }
                        var callId = string.IsNullOrWhiteSpace(rawCallId)
                            ? $"call_{Guid.NewGuid():N}"
                            : ShortenCodexCallId(rawCallId);
                        var rawToolName = blockObj["name"]?.GetValue<string>() ?? string.Empty;
                        var inputNode = blockObj["input"];
                        var argumentsJson = inputNode is null
                            ? "{}"
                            : inputNode is JsonValue iv && iv.TryGetValue<string>(out var rawStrInput)
                                ? (string.IsNullOrWhiteSpace(rawStrInput) ? "{}" : rawStrInput)
                                : inputNode.ToJsonString();
                        if (string.IsNullOrWhiteSpace(argumentsJson)) argumentsJson = "{}";
                        input.Add(new JsonObject
                        {
                            ["type"] = "function_call",
                            ["id"] = $"fc_{Guid.NewGuid():N}",
                            ["call_id"] = callId,
                            ["name"] = string.IsNullOrEmpty(rawToolName) ? string.Empty : MapShortToolName(rawToolName, toolNameForwardMap),
                            ["arguments"] = argumentsJson
                        });
                    }
                }

                FlushPendingMessageItem(input, ref pendingParts, role);
            }
        }

        var payload = new JsonObject
        {
            ["model"] = targetModelName,
            ["stream"] = enableStreaming,
            ["input"] = input
        };

        if (!string.IsNullOrWhiteSpace(instructions))
        {
            payload["instructions"] = instructions;
        }

        var maxTokens = rootNode["max_tokens"]?.GetValue<uint>() ?? 0;
        if (maxTokens > 0)
        {
            payload["max_output_tokens"] = maxTokens;
        }

        CopyNodeIfPresent(rootNode, payload, "temperature");
        CopyNodeIfPresent(rootNode, payload, "top_p");

        if (rootNode["speed"] is JsonValue speedVal
            && speedVal.TryGetValue<string>(out var speedStr)
            && string.Equals(speedStr.Trim(), "fast", StringComparison.OrdinalIgnoreCase))
        {
            payload["service_tier"] = "priority";
        }
        else if (rootNode["service_tier"] is JsonValue tierVal
                 && tierVal.TryGetValue<string>(out var tierStr)
                 && !string.IsNullOrWhiteSpace(tierStr))
        {
            payload["service_tier"] = string.Equals(tierStr.Trim(), "fast", StringComparison.OrdinalIgnoreCase)
                ? "priority"
                : tierStr.Trim();
        }

        var effort = ResolveEffortFromAnthropicThinking(rootNode);
        if (!string.IsNullOrEmpty(effort))
        {
            payload["reasoning"] = new JsonObject { ["effort"] = effort };
        }

        if (rootNode["output_config"]?["format"] is JsonObject outputFormat
            && string.Equals(outputFormat["type"]?.GetValue<string>(), "json_schema", StringComparison.OrdinalIgnoreCase)
            && outputFormat["schema"] is JsonObject schemaObj)
        {
            var formatName = outputFormat["name"]?.GetValue<string>();
            if (string.IsNullOrWhiteSpace(formatName))
            {
                formatName = "cli_proxy_structured_output";
            }

            var strict = !(outputFormat["strict"] is JsonValue sv && sv.TryGetValue<bool>(out var sb) && !sb);
            if (strict && SchemaMissesRequired(schemaObj))
            {
                strict = false;
            }

            payload["text"] = new JsonObject
            {
                ["format"] = new JsonObject
                {
                    ["type"] = "json_schema",
                    ["name"] = formatName,
                    ["strict"] = strict,
                    ["schema"] = schemaObj.DeepClone()
                }
            };
        }

        ConvertAnthropicToolsToResponses(rootNode, payload, toolNameForwardMap);
        ConvertAnthropicToolChoiceToResponses(rootNode, payload, toolNameForwardMap);

        return payload.ToJsonString();
    }

    /// <summary>
    /// 将 Responses API 请求体直接转换为 Anthropic 请求体（不经 Chat Completions 中转）。
    /// </summary>
    public static string BuildAnthropicRequestFromResponses(JsonObject rootNode, string targetModelName, bool enableStreaming)
    {
        rootNode = ApplyResponsesAllowedTools(rootNode);
        if (rootNode["text"]?["format"] is JsonObject format && format["type"]?.ToString() is not (null or "text"))
            throw new ProtocolConversionException("Structured output cannot be safely converted to Anthropic.");
        var claudeMessages = new JsonArray();
        var systemParts = new List<string>();

        if (rootNode["instructions"] is JsonValue instructionsValue && instructionsValue.TryGetValue<string>(out var instructions))
        {
            if (!string.IsNullOrWhiteSpace(instructions))
            {
                systemParts.Add(instructions);
            }
        }

        if (rootNode["input"] is not null)
        {
            ParseResponsesInputToAnthropicMessages(rootNode["input"], claudeMessages, systemParts);
        }

        // Anthropic 要求第一条消息是 user 角色；缺失时补占位（与 Chat→Anthropic 转换的兜底一致）。
        if (claudeMessages.Count == 0)
        {
            claudeMessages.Add(new JsonObject
            {
                ["role"] = "user",
                ["content"] = new JsonArray { new JsonObject { ["type"] = "text", ["text"] = "..." } }
            });
        }
        else
        {
            var firstRole = claudeMessages[0]?["role"]?.GetValue<string>();
            if (!string.Equals(firstRole, "user", StringComparison.OrdinalIgnoreCase))
            {
                var placeholder = new JsonObject
                {
                    ["role"] = "user",
                    ["content"] = new JsonArray { new JsonObject { ["type"] = "text", ["text"] = "..." } }
                };
                var newMessages = new JsonArray { placeholder };
                foreach (var m in claudeMessages)
                {
                    // 节点仍挂在原数组下，必须克隆后才能加入新数组（JsonNode 不允许双父）。
                    newMessages.Add(m!.DeepClone());
                }

                claudeMessages = newMessages;
            }
        }

        var payload = new JsonObject
        {
            ["model"] = targetModelName,
            ["messages"] = claudeMessages,
            ["stream"] = enableStreaming
        };

        var maxOutputTokens = rootNode["max_output_tokens"]?.GetValue<uint>() ?? 0;
        // Anthropic Messages requires max_tokens; Codex Responses commonly omits it.
        payload["max_tokens"] = maxOutputTokens > 0 ? maxOutputTokens : 8192;

        if (systemParts.Count > 0)
        {
            payload["system"] = systemParts.Count == 1
                ? systemParts[0]
                : new JsonArray(systemParts.Select(p => (JsonNode)new JsonObject { ["type"] = "text", ["text"] = p }).ToArray());
        }

        CopyNodeIfPresent(rootNode, payload, "temperature");
        CopyNodeIfPresent(rootNode, payload, "top_p");
        // metadata 与旧路径（经 Chat 中转的 BuildAnthropicRequestFromOpenAi）保持一致：原样透传。
        CopyNodeIfPresent(rootNode, payload, "metadata");

        ConvertResponsesToolsToAnthropic(rootNode, payload);
        ConvertResponsesToolChoiceToAnthropic(rootNode, payload);

        // reasoning.effort / output_config.effort → thinking + output_config（口径与 ApplyReasoningEffort 一致）。
        var effortValue = ExtractEffortFromResponsesRequest(rootNode);
        if (!string.IsNullOrEmpty(effortValue))
        {
            payload["output_config"] = new JsonObject { ["effort"] = effortValue };
            payload["thinking"] = new JsonObject
            {
                ["type"] = "enabled",
                ["budget_tokens"] = effortValue switch
                {
                    "low" => 1280,
                    "medium" => 2048,
                    "high" => 4096,
                    "xhigh" => 8192,
                    "max" => 16384,
                    _ => 4096
                }
            };
            var budget = payload["thinking"]!["budget_tokens"]!.GetValue<int>();
            var limit = payload["max_tokens"]!.GetValue<uint>();
            if (limit <= 1024) payload.Remove("thinking");
            else if (budget >= limit) payload["thinking"]!["budget_tokens"] = (int)limit - 1;
        }

        return payload.ToJsonString();
    }

    /// <summary>
    /// 将 Anthropic 非流式响应直接转换为 Responses API 非流式响应。
    /// thinking block 会带上签名桥接载体（encrypted_content），供下一轮请求方向还原。
    /// </summary>
    public static string BuildResponsesResponseFromAnthropic(string anthropicBody, string? requestBody = null)
    {
        try
        {
            var root = JsonNode.Parse(anthropicBody) as JsonObject;
            if (root is null || root["content"] is not JsonArray content || content.Count == 0)
            {
                return string.Empty;
            }

            var outputs = new JsonArray();
            var toolState = new ChatToResponsesStreamState();
            if (requestBody is not null) ConfigureResponsesTools(toolState, requestBody);
            foreach (var blockNode in content)
            {
                if (blockNode is not JsonObject block)
                {
                    continue;
                }

                var type = block["type"]?.GetValue<string>() ?? "";
                if (type == "text")
                {
                    var text = block["text"]?.GetValue<string>() ?? string.Empty;
                    if (!string.IsNullOrEmpty(text))
                    {
                        outputs.Add(new JsonObject
                        {
                            ["type"] = "message",
                            ["id"] = $"msg_{Guid.NewGuid():N}",
                            ["status"] = "completed",
                            ["role"] = "assistant",
                            ["content"] = new JsonArray
                            {
                                new JsonObject { ["type"] = "output_text", ["text"] = text }
                            }
                        });
                    }
                }
                else if (type == "thinking")
                {
                    var thinkingText = block["thinking"]?.GetValue<string>() ?? string.Empty;
                    var signature = block["signature"]?.GetValue<string>();
                    if (string.IsNullOrWhiteSpace(thinkingText) && string.IsNullOrWhiteSpace(signature))
                    {
                        continue;
                    }

                    var reasoningItem = new JsonObject
                    {
                        ["type"] = "reasoning",
                        ["id"] = $"rs_{Guid.NewGuid():N}",
                        ["status"] = "completed",
                        ["summary"] = new JsonArray
                        {
                            new JsonObject { ["type"] = "summary_text", ["text"] = thinkingText }
                        }
                    };
                    if (!string.IsNullOrWhiteSpace(signature))
                    {
                        reasoningItem["encrypted_content"] = EncodeAnthropicThinkingBridge(thinkingText, signature);
                    }

                    outputs.Add(reasoningItem);
                }
                else if (type == "redacted_thinking")
                {
                    outputs.Add(new JsonObject { ["type"] = "reasoning", ["id"] = $"rs_{Guid.NewGuid():N}",
                        ["status"] = "completed", ["summary"] = new JsonArray(),
                        ["encrypted_content"] = EncodeAnthropicRedactedThinking(block) });
                }
                else if (type == "tool_use")
                {
                    outputs.Add(ResponsesCall($"fc_{Guid.NewGuid():N}", block["id"]?.ToString() ?? $"call_{Guid.NewGuid():N}",
                        block["name"]?.ToString() ?? string.Empty, block["input"]?.ToJsonString() ?? "{}", toolState.ToolDefinitions));
                }
            }

            if (outputs.Count == 0)
            {
                return string.Empty;
            }

            var messageId = root["id"]?.GetValue<string>();
            var responseId = string.IsNullOrWhiteSpace(messageId)
                ? $"resp_{Guid.NewGuid():N}"
                : (messageId.StartsWith("resp_", StringComparison.OrdinalIgnoreCase) ? messageId : $"resp_{messageId}");

            var stopReason = root["stop_reason"]?.GetValue<string>() ?? "end_turn";
            var isMaxTokens = string.Equals(stopReason, "max_tokens", StringComparison.OrdinalIgnoreCase);

            var usageNode = root["usage"] as JsonObject;
            var freshInput = usageNode?["input_tokens"]?.GetValue<int>() ?? 0;
            var cacheRead = usageNode?["cache_read_input_tokens"]?.GetValue<int>() ?? 0;
            var cacheCreation = usageNode?["cache_creation_input_tokens"]?.GetValue<int>() ?? 0;
            var outputTokens = usageNode?["output_tokens"]?.GetValue<int>() ?? 0;

            var response = new JsonObject
            {
                ["id"] = responseId,
                ["object"] = "response",
                ["created_at"] = DateTimeOffset.UtcNow.ToUnixTimeSeconds(),
                ["status"] = isMaxTokens ? "incomplete" : "completed",
                ["model"] = root["model"]?.DeepClone() ?? string.Empty,
                ["output"] = outputs,
                ["usage"] = new JsonObject
                {
                    // Responses 口径 input_tokens 含缓存命中部分（Anthropic 出口三桶相加还原）。
                    ["input_tokens"] = freshInput + cacheRead + cacheCreation,
                    ["output_tokens"] = outputTokens,
                    ["total_tokens"] = freshInput + cacheRead + cacheCreation + outputTokens,
                    ["output_tokens_details"] = new JsonObject { ["total_tokens"] = outputTokens },
                    ["input_tokens_details"] = new JsonObject
                    {
                        ["cached_tokens"] = cacheRead,
                        ["cached_creation_tokens"] = cacheCreation
                    }
                }
            };

            if (isMaxTokens)
            {
                response["incomplete_details"] = new JsonObject { ["reason"] = "max_output_tokens" };
            }

            return response.ToJsonString();
        }
        catch
        {
            return string.Empty;
        }
    }

    /// <summary>
    /// 将 Responses API 非流式响应直接转换为 Anthropic 非流式响应。
    /// 顶层 status=failed/cancelled 或携带 error 对象时视为失败，返回空串交由调用层 fallback。
    /// </summary>
    public static string BuildAnthropicResponseFromResponses(string responseBody, string modelName, int inputTokens, int cachedTokens, int outputTokens)
        => BuildAnthropicResponseFromResponses(responseBody, modelName, inputTokens, cachedTokens, outputTokens, reverseToolNames: null);

    internal static string BuildAnthropicResponseFromResponses(
        string responseBody,
        string modelName,
        int inputTokens,
        int cachedTokens,
        int outputTokens,
        IReadOnlyDictionary<string, string>? reverseToolNames)
    {
        try
        {
            var root = JsonNode.Parse(responseBody) as JsonObject;
            if (root is null || root["output"] is not JsonArray output || output.Count == 0)
            {
                return string.Empty;
            }

            if (IsResponsesFailureStatus(root)
                || (string.Equals(root["status"]?.ToString(), "incomplete", StringComparison.OrdinalIgnoreCase)
                    && !string.Equals(root["incomplete_details"]?["reason"]?.ToString(), "max_output_tokens", StringComparison.OrdinalIgnoreCase)))
            {
                return string.Empty;
            }

            var content = new JsonArray();
            var hasToolUse = false;
            foreach (var itemNode in output)
            {
                if (itemNode is not JsonObject item)
                {
                    continue;
                }

                var type = item["type"]?.GetValue<string>() ?? "";
                if (type == "message" && item["content"] is JsonArray parts)
                {
                    foreach (var partNode in parts)
                    {
                        if (partNode is not JsonObject part)
                        {
                            continue;
                        }

                        var partType = part["type"]?.GetValue<string>() ?? "";
                        if (partType is "output_text" or "text" or "refusal")
                        {
                            var text = partType == "refusal"
                                ? part["refusal"]?.GetValue<string>() ?? part["text"]?.GetValue<string>() ?? string.Empty
                                : part["text"]?.GetValue<string>() ?? string.Empty;
                            if (!string.IsNullOrEmpty(text))
                            {
                                content.Add(new JsonObject { ["type"] = "text", ["text"] = text });
                            }
                        }
                        else if (partType is "reasoning" or "reasoning_summary")
                        {
                            var summaryText = part["text"]?.GetValue<string>();
                            if (!string.IsNullOrWhiteSpace(summaryText))
                            {
                                content.Add(new JsonObject { ["type"] = "thinking", ["thinking"] = summaryText });
                            }
                        }
                    }
                }
                else if (type == "reasoning")
                {
                    var encoded = item["encrypted_content"]?.ToString();
                    if (TryDecodeAnthropicRedactedThinking(encoded, out var redacted))
                    {
                        content.Add(redacted);
                        continue;
                    }
                    if (TryDecodeAnthropicThinkingBridge(encoded, out var thinking, out var signature))
                    {
                        content.Add(new JsonObject { ["type"] = "thinking", ["thinking"] = thinking, ["signature"] = signature });
                        continue;
                    }
                    // Responses 的 reasoning 输出项 → thinking block（无签名，仅客户端展示；
                    // 客户端回传时请求方向按无桥接容器处理直接丢弃，不会构造非法签名块）。
                    var summaryText = string.Concat(
                        ((item["summary"] as JsonArray)?.OfType<JsonObject>() ?? [])
                            .Select(p => p["text"]?.GetValue<string>() ?? string.Empty));
                    if (string.IsNullOrWhiteSpace(summaryText))
                    {
                        summaryText = string.Concat(
                            ((item["content"] as JsonArray)?.OfType<JsonObject>() ?? [])
                                .Select(p => p["text"]?.GetValue<string>() ?? string.Empty));
                    }
                    if (!string.IsNullOrWhiteSpace(summaryText))
                    {
                        content.Add(new JsonObject { ["type"] = "thinking", ["thinking"] = summaryText });
                    }
                }
                else if (type is "function_call" or "custom_tool_call")
                {
                    hasToolUse = true;
                    JsonObject toolInput;
                    if (type == "custom_tool_call")
                    {
                        var customInput = item["input"] is JsonValue inputVal && inputVal.TryGetValue<string>(out var rawInput)
                            ? rawInput
                            : item["input"]?.ToJsonString() ?? string.Empty;
                        toolInput = new JsonObject { ["input"] = customInput };
                    }
                    else
                    {
                        var arguments = item["arguments"]?.GetValue<string>() ?? "{}";
                        if (string.IsNullOrWhiteSpace(arguments)) arguments = "{}";
                        try
                        {
                            toolInput = JsonNode.Parse(arguments) as JsonObject ?? new JsonObject();
                        }
                        catch
                        {
                            toolInput = new JsonObject();
                        }
                    }

                    var rawName = item["name"]?.GetValue<string>() ?? string.Empty;
                    var restoredName = reverseToolNames is not null && reverseToolNames.TryGetValue(rawName, out var origName)
                        ? origName
                        : rawName;

                    content.Add(new JsonObject
                    {
                        ["type"] = "tool_use",
                        ["id"] = SanitizeAnthropicToolUseId(item["call_id"]?.GetValue<string>()),
                        ["name"] = restoredName,
                        ["input"] = toolInput
                    });
                }
            }

            if (content.Count == 0)
            {
                return string.Empty;
            }

            var status = root["status"]?.GetValue<string>() ?? "completed";
            var incompleteReason = (root["incomplete_details"] as JsonObject)?["reason"]?.GetValue<string>();
            var stopReason = hasToolUse
                ? "tool_use"
                : string.Equals(incompleteReason, "max_output_tokens", StringComparison.OrdinalIgnoreCase) || string.Equals(status, "incomplete", StringComparison.OrdinalIgnoreCase)
                    ? "max_tokens"
                    : "end_turn";

            var usageNode = root["usage"] as JsonObject;
            var usageInput = usageNode?["input_tokens"]?.GetValue<int>();
            var usageOutput = usageNode?["output_tokens"]?.GetValue<int>();
            var details = usageNode?["input_tokens_details"] as JsonObject;
            var cacheRead = details?["cached_tokens"]?.GetValue<int>() ?? cachedTokens;
            var cacheWrite = details?["cached_creation_tokens"]?.GetValue<int>()
                ?? details?["cache_write_tokens"]?.GetValue<int>()
                ?? 0;

            // Responses input_tokens 含缓存；Anthropic 出口口径 input_tokens 不含缓存（官方三桶加法）。
            var freshInput = usageInput.HasValue ? Math.Max(0, usageInput.Value - cacheRead - cacheWrite) : inputTokens;
            var effectiveOutput = usageOutput ?? outputTokens;

            var responseId = root["id"]?.GetValue<string>();
            return new JsonObject
            {
                ["id"] = string.IsNullOrWhiteSpace(responseId) ? $"msg_{Guid.NewGuid():N}" : responseId,
                ["type"] = "message",
                ["role"] = "assistant",
                ["model"] = root["model"]?.DeepClone() ?? modelName,
                ["content"] = content,
                ["stop_reason"] = stopReason,
                ["stop_sequence"] = null,
                ["usage"] = new JsonObject
                {
                    ["input_tokens"] = freshInput,
                    ["cache_creation_input_tokens"] = cacheWrite,
                    ["cache_read_input_tokens"] = cacheRead,
                    ["output_tokens"] = effectiveOutput
                }
            }.ToJsonString();
        }
        catch
        {
            return string.Empty;
        }
    }

    /// <summary>
    /// 将完整的 Responses SSE 事件流重建为 Anthropic SSE 事件流（用于非流式请求但需要以 SSE 回写的场景）。
    /// 优先取 response.completed 携带的完整 response 对象；缺失时返回空串。
    /// </summary>
    public static string BuildAnthropicStreamFromResponses(string sseBody, string modelName, int inputTokens, int cachedTokens, int outputTokens)
        => BuildAnthropicStreamFromResponses(sseBody, modelName, inputTokens, cachedTokens, outputTokens, reverseToolNames: null);

    internal static string BuildAnthropicStreamFromResponses(
        string sseBody,
        string modelName,
        int inputTokens,
        int cachedTokens,
        int outputTokens,
        IReadOnlyDictionary<string, string>? reverseToolNames)
    {
        try
        {
            using var reader = new StringReader(sseBody);
            string? line;
            string currentEvent = string.Empty;
            var dataLines = new List<string>();
            JsonObject? completedResponse = null;
            var completedItems = new SortedDictionary<int, JsonObject>();

            void CaptureDoneItem(JsonNode? node)
            {
                if (node is not JsonObject obj) return;
                if (obj["item"] is JsonObject item && obj["output_index"] is JsonValue oi && oi.TryGetValue<int>(out var idx) && idx >= 0)
                {
                    completedItems[idx] = (JsonObject)item.DeepClone();
                }
            }

            void FlushEvent()
            {
                if (dataLines.Count == 0)
                {
                    return;
                }

                var payload = string.Join("\n", dataLines);
                dataLines.Clear();
                if (string.IsNullOrWhiteSpace(payload) || string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
                {
                    currentEvent = string.Empty;
                    return;
                }

                try
                {
                    var node = JsonNode.Parse(payload) as JsonObject;
                    if (node is null)
                    {
                        return;
                    }

                    var eventType = !string.IsNullOrWhiteSpace(currentEvent)
                        ? currentEvent
                        : node["type"]?.GetValue<string>() ?? string.Empty;
                    if (string.Equals(eventType, "response.output_item.done", StringComparison.OrdinalIgnoreCase))
                    {
                        CaptureDoneItem(node);
                    }
                    else if ((string.Equals(eventType, "response.completed", StringComparison.OrdinalIgnoreCase)
                            || string.Equals(eventType, "response.incomplete", StringComparison.OrdinalIgnoreCase))
                        && node["response"] is JsonObject response)
                    {
                        completedResponse = (JsonObject)response.DeepClone();
                    }
                }
                catch
                {
                    // 单个事件解析失败不影响其余事件。
                }
                finally
                {
                    currentEvent = string.Empty;
                }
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

            if (completedResponse is null)
            {
                return string.Empty;
            }

            if ((completedResponse["output"] is not JsonArray arr || arr.Count == 0) && completedItems.Count > 0)
            {
                var rebuilt = new JsonArray();
                foreach (var entry in completedItems.Values) rebuilt.Add(entry.DeepClone());
                completedResponse["output"] = rebuilt;
            }

            var anthropicBody = BuildAnthropicResponseFromResponses(completedResponse.ToJsonString(), modelName, inputTokens, cachedTokens, outputTokens, reverseToolNames);
            if (string.IsNullOrEmpty(anthropicBody))
            {
                return string.Empty;
            }

            return RebuildAnthropicSseFromResponse(anthropicBody);
        }
        catch
        {
            return string.Empty;
        }
    }

    /// <summary>
    /// Responses 流式 → Anthropic 流式的逐事件转换状态。
    /// Core 复用 OpenAI→Anthropic 状态机的块管理（thinking/text/tool_use 索引、收尾、用量）。
    /// </summary>
    public sealed class ResponsesToAnthropicStreamState
    {
        public AnthropicOpenAiStreamState Core { get; } = new();
        public string Model { get; set; } = string.Empty;
        public int? TotalInput { get; set; }
        public int? CacheRead { get; set; }
        public int? CacheWrite { get; set; }
        public int? Output { get; set; }
        /// <summary>是否已收到 response.completed（或 incomplete）终态事件。</summary>
        public bool Completed { get; set; }
        /// <summary>是否收到 response.failed / error 终态事件。</summary>
        public bool Failed { get; set; }
        /// <summary>按 Responses output_index 保存输出项与 Anthropic 内容块索引的映射。</summary>
        public Dictionary<int, ResponsesOutputItemState> Items { get; } = [];
        /// <summary>已收到流式参数/输入增量的工具调用 output_index，防止 .done 重复补写。</summary>
        public HashSet<int> ToolCallsWithDelta { get; } = [];
        /// <summary>custom_tool_call 流式原始 input 累积缓冲区（统一在 done 包装为 JSON 对象）。</summary>
        public Dictionary<int, StringBuilder> CustomToolInputs { get; } = [];
        /// <summary>缩短工具名（<=64 字符）→ 客户端原始工具名映射。</summary>
        public Dictionary<string, string> ReverseToolNames { get; } = new(StringComparer.Ordinal);
        /// <summary>是否已发出过无键文本增量，防止 output_text.done 重复。</summary>
        public bool HasTextDelta { get; set; }
        /// <summary>是否已发出过无键推理文本增量，防止 reasoning_summary_text.done 重复。</summary>
        public bool HasReasoningDelta { get; set; }
        /// <summary>当前未关闭的工具调用 output_index；为保证 Anthropic SSE 块严格顺序，并发事件暂存队列。</summary>
        internal int? ActiveToolOutputIndex { get; set; }
        internal Queue<(string EventName, string PayloadJson)> DeferredEvents { get; } = new();
        internal HashSet<int> EmittedOutputIndices { get; } = [];
    }

    /// <summary>
    /// 单个 Responses 输出项的转换状态。
    /// </summary>
    public sealed class ResponsesOutputItemState
    {
        /// <summary>输出项类型：message / reasoning / function_call / custom_tool_call。</summary>
        public string Kind { get; set; } = string.Empty;
        /// <summary>对应的 Anthropic 内容块索引；-1 表示尚未分配。</summary>
        public int BlockIndex { get; set; } = -1;
        /// <summary>内容块是否已关闭。</summary>
        public bool BlockClosed { get; set; }
        /// <summary>该输出项是否已收到正文增量（逐项跟踪，避免多段 message 互相屏蔽）。</summary>
        public bool HasTextDelta { get; set; }
        /// <summary>该输出项是否已收到推理增量。</summary>
        public bool HasReasoningDelta { get; set; }
    }

    /// <summary>
    /// 将单个 Responses SSE 事件直接转换为 Anthropic SSE 事件片段（不经 Chat 中转）。
    /// message_start 的发送时机由调用层控制：仅当本方法返回非空事件时才补发首帧，保留 fallback 能力。
    /// 流结束时的收尾（关闭未关块、message_delta/message_stop）由调用层调用 CompleteAnthropicStream 完成。
    /// </summary>
    public static string ConvertResponsesSseEventToAnthropic(string eventName, string payloadJson, ResponsesToAnthropicStreamState state)
    {
        var builder = new StringBuilder();
        var core = state.Core;
        if (state.Failed || core.ConversionFailed || state.Completed) return string.Empty;

        static string ResolveEventName(string initialName, JsonElement root)
        {
            if (string.IsNullOrWhiteSpace(initialName)
                && root.TryGetProperty("type", out var rootTypeEl)
                && rootTypeEl.ValueKind == JsonValueKind.String)
            {
                return rootTypeEl.GetString() ?? string.Empty;
            }
            return initialName;
        }

        static string ExtractItemTextParts(JsonElement item)
        {
            if (!item.TryGetProperty("content", out var msgContent) || msgContent.ValueKind != JsonValueKind.Array)
            {
                return string.Empty;
            }
            return string.Concat(msgContent.EnumerateArray()
                .Where(p => p.ValueKind == JsonValueKind.Object)
                .Select(p =>
                {
                    var pt = p.TryGetProperty("type", out var tp) && tp.ValueKind == JsonValueKind.String ? tp.GetString() : "";
                    if (string.Equals(pt, "refusal", StringComparison.OrdinalIgnoreCase))
                        return p.TryGetProperty("refusal", out var rf) && rf.ValueKind == JsonValueKind.String
                            ? rf.GetString() ?? ""
                            : (p.TryGetProperty("text", out var rtx) && rtx.ValueKind == JsonValueKind.String ? rtx.GetString() ?? "" : "");
                    return p.TryGetProperty("text", out var tx) && tx.ValueKind == JsonValueKind.String ? tx.GetString() ?? "" : "";
                }));
        }

        static string ExtractReasoningTextParts(JsonElement item)
        {
            var sb = new StringBuilder();
            if (item.TryGetProperty("summary", out var sumEl) && sumEl.ValueKind == JsonValueKind.Array)
            {
                foreach (var p in sumEl.EnumerateArray())
                {
                    if (p.ValueKind == JsonValueKind.Object && p.TryGetProperty("text", out var pt) && pt.ValueKind == JsonValueKind.String)
                    {
                        sb.Append(pt.GetString());
                    }
                }
            }
            if (sb.Length == 0 && item.TryGetProperty("content", out var contEl) && contEl.ValueKind == JsonValueKind.Array)
            {
                foreach (var p in contEl.EnumerateArray())
                {
                    if (p.ValueKind == JsonValueKind.Object && p.TryGetProperty("text", out var pt) && pt.ValueKind == JsonValueKind.String)
                    {
                        sb.Append(pt.GetString());
                    }
                }
            }
            return sb.ToString();
        }

        bool ShouldDeferForActiveTool(string evName, JsonElement root)
        {
            if (!state.ActiveToolOutputIndex.HasValue)
            {
                return false;
            }

            if (string.Equals(evName, "response.failed", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "error", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "response.completed", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "response.incomplete", StringComparison.OrdinalIgnoreCase))
            {
                return false;
            }

            var activeIdx = state.ActiveToolOutputIndex.Value;
            if (evName is "response.function_call_arguments.delta" or "response.function_call_arguments.done"
                or "response.custom_tool_call_input.delta" or "response.custom_tool_call_input.done"
                or "response.output_item.done")
            {
                var evIdx = root.TryGetProperty("output_index", out var oi) && oi.ValueKind == JsonValueKind.Number
                    ? oi.GetInt32()
                    : -1;
                if (evIdx == activeIdx || (evIdx < 0 && evName != "response.output_item.done"))
                {
                    return false;
                }
                if (evName == "response.output_item.done"
                    && root.TryGetProperty("item", out var itemEl) && itemEl.ValueKind == JsonValueKind.Object
                    && itemEl.TryGetProperty("type", out var dt) && dt.ValueKind == JsonValueKind.String
                    && dt.GetString() is "function_call" or "custom_tool_call"
                    && evIdx < 0 && state.Items.ContainsKey(activeIdx))
                {
                    return false;
                }
            }

            return true;
        }

        void ProcessSingleEvent(string evName, string evPayload, bool allowDefer)
        {
            if (state.Failed || core.ConversionFailed || state.Completed) return;

            using var doc = JsonDocument.Parse(evPayload);
            var root = doc.RootElement;
            evName = ResolveEventName(evName, root);

            var usage = root.TryGetProperty("usage", out var top) && top.ValueKind == JsonValueKind.Object ? top
                : root.TryGetProperty("response", out var usageResponse) && usageResponse.ValueKind == JsonValueKind.Object
                    && usageResponse.TryGetProperty("usage", out var nested) && nested.ValueKind == JsonValueKind.Object ? nested : default;
            if (usage.ValueKind == JsonValueKind.Object)
            {
                static int? Read(JsonElement obj, string key) => obj.ValueKind == JsonValueKind.Object
                    && obj.TryGetProperty(key, out var v) && v.ValueKind == JsonValueKind.Number
                    && v.TryGetInt32(out var n) && n >= 0 ? n : null;
                state.TotalInput = Read(usage, "input_tokens") ?? state.TotalInput;
                state.Output = Read(usage, "output_tokens") ?? state.Output;
                var details = usage.TryGetProperty("input_tokens_details", out var d) && d.ValueKind == JsonValueKind.Object ? d : default;
                state.CacheRead = Read(details, "cached_tokens") ?? state.CacheRead;
                state.CacheWrite = Read(details, "cached_creation_tokens") ?? Read(details, "cache_write_tokens") ?? state.CacheWrite;
                if (state.TotalInput.HasValue) core.InputTokens = Math.Max(0, state.TotalInput.Value - (state.CacheRead ?? 0) - (state.CacheWrite ?? 0));
                if (state.CacheRead.HasValue) core.CachedTokens = state.CacheRead.Value;
                if (state.CacheWrite.HasValue) core.CacheCreationTokens = state.CacheWrite.Value;
                if (state.Output.HasValue) core.OutputTokens = state.Output.Value;
            }

            if (allowDefer && ShouldDeferForActiveTool(evName, root))
            {
                state.DeferredEvents.Enqueue((evName, evPayload));
                return;
            }

            if (string.Equals(evName, "response.failed", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "error", StringComparison.OrdinalIgnoreCase))
            {
                state.Failed = true;
                state.ActiveToolOutputIndex = null;
                state.DeferredEvents.Clear();
                return;
            }

            if (string.Equals(evName, "response.created", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "response.in_progress", StringComparison.OrdinalIgnoreCase))
            {
                if (root.TryGetProperty("response", out var responseEl) && responseEl.ValueKind == JsonValueKind.Object)
                {
                    if (responseEl.TryGetProperty("model", out var modelEl) && modelEl.ValueKind == JsonValueKind.String)
                    {
                        state.Model = modelEl.GetString() ?? state.Model;
                    }
                }

                return;
            }

            if (string.Equals(evName, "response.output_item.added", StringComparison.OrdinalIgnoreCase))
            {
                if (!root.TryGetProperty("item", out var item) || item.ValueKind != JsonValueKind.Object)
                {
                    return;
                }

                var outputIndex = root.TryGetProperty("output_index", out var oi) && oi.ValueKind == JsonValueKind.Number ? oi.GetInt32() : -1;
                var itemType = item.TryGetProperty("type", out var t) && t.ValueKind == JsonValueKind.String ? t.GetString() : null;

                if (string.Equals(itemType, "message", StringComparison.OrdinalIgnoreCase))
                {
                    core.HadAnyContent = true;
                    CloseThinkingBlockIfNeeded(builder, core);
                    var blockIndex = EnsureTextBlockOpen(builder, core);
                    if (outputIndex >= 0)
                    {
                        state.Items[outputIndex] = new ResponsesOutputItemState { Kind = "message", BlockIndex = blockIndex, HasTextDelta = false };
                        state.EmittedOutputIndices.Add(outputIndex);
                    }
                }
                else if (string.Equals(itemType, "reasoning", StringComparison.OrdinalIgnoreCase))
                {
                    core.HadAnyContent = true;
                    CloseTextBlockIfNeeded(builder, core);
                    var blockIndex = EnsureThinkingBlockOpen(builder, core);
                    if (outputIndex >= 0)
                    {
                        state.Items[outputIndex] = new ResponsesOutputItemState { Kind = "reasoning", BlockIndex = blockIndex, HasReasoningDelta = false };
                        state.EmittedOutputIndices.Add(outputIndex);
                    }
                }
                else if (string.Equals(itemType, "function_call", StringComparison.OrdinalIgnoreCase)
                         || string.Equals(itemType, "custom_tool_call", StringComparison.OrdinalIgnoreCase))
                {
                    core.HadAnyContent = true;
                    CloseThinkingBlockIfNeeded(builder, core);
                    CloseTextBlockIfNeeded(builder, core);

                    var isCustom = string.Equals(itemType, "custom_tool_call", StringComparison.OrdinalIgnoreCase);
                    var callId = item.TryGetProperty("call_id", out var cid) && cid.ValueKind == JsonValueKind.String ? cid.GetString() ?? "" : "";
                    var rawName = item.TryGetProperty("name", out var n) && n.ValueKind == JsonValueKind.String ? n.GetString() ?? "" : "";
                    var name = state.ReverseToolNames.TryGetValue(rawName, out var origName) ? origName : rawName;
                    if (outputIndex < 0)
                    {
                        outputIndex = core.ToolCalls.Count;
                    }

                    var blockIndex = core.NextContentIndex++;
                    var sanitizedId = SanitizeAnthropicToolUseId(callId);
                    core.ToolCalls[outputIndex] = new AnthropicToolCallBlockState
                    {
                        ContentIndex = blockIndex,
                        ToolUseId = sanitizedId,
                        Name = name,
                        Started = true,
                        Closed = false
                    };
                    state.Items[outputIndex] = new ResponsesOutputItemState { Kind = isCustom ? "custom_tool_call" : "function_call", BlockIndex = blockIndex };
                    state.EmittedOutputIndices.Add(outputIndex);
                    state.ActiveToolOutputIndex = outputIndex;

                    AppendSseEvent(builder, "content_block_start", new JsonObject
                    {
                        ["type"] = "content_block_start",
                        ["index"] = blockIndex,
                        ["content_block"] = new JsonObject
                        {
                            ["type"] = "tool_use",
                            ["id"] = sanitizedId,
                            ["name"] = name,
                            ["input"] = new JsonObject()
                        }
                    });
                }

                return;
            }

            if (string.Equals(evName, "response.output_text.delta", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "response.refusal.delta", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "response.output_text.done", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "response.refusal.done", StringComparison.OrdinalIgnoreCase))
            {
                var isDone = evName.EndsWith(".done", StringComparison.OrdinalIgnoreCase);
                var outputIndex = root.TryGetProperty("output_index", out var oi) && oi.ValueKind == JsonValueKind.Number ? oi.GetInt32() : -1;
                var itemHasDelta = outputIndex >= 0 && state.Items.TryGetValue(outputIndex, out var existingMsgState)
                    ? existingMsgState.HasTextDelta
                    : state.HasTextDelta;
                if (isDone && itemHasDelta)
                {
                    return;
                }

                var deltaText = isDone
                    ? (root.TryGetProperty("text", out var t) && t.ValueKind == JsonValueKind.String ? t.GetString()
                        : root.TryGetProperty("refusal", out var rf) && rf.ValueKind == JsonValueKind.String ? rf.GetString() : "") ?? ""
                    : (root.TryGetProperty("delta", out var d) && d.ValueKind == JsonValueKind.String ? d.GetString() ?? "" : "");
                if (string.IsNullOrEmpty(deltaText))
                {
                    return;
                }

                core.HadAnyContent = true;
                CloseThinkingBlockIfNeeded(builder, core);
                var textIndex = EnsureTextBlockOpen(builder, core);
                if (outputIndex >= 0)
                {
                    if (!state.Items.TryGetValue(outputIndex, out var msgState))
                    {
                        msgState = new ResponsesOutputItemState { Kind = "message", BlockIndex = textIndex };
                        state.Items[outputIndex] = msgState;
                    }
                    msgState.HasTextDelta = true;
                    state.EmittedOutputIndices.Add(outputIndex);
                }
                else
                {
                    state.HasTextDelta = true;
                }

                AppendSseEvent(builder, "content_block_delta", new JsonObject
                {
                    ["type"] = "content_block_delta",
                    ["index"] = textIndex,
                    ["delta"] = new JsonObject { ["type"] = "text_delta", ["text"] = deltaText }
                });
                return;
            }

            if (string.Equals(evName, "response.reasoning_summary_text.delta", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "response.reasoning_text.delta", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "response.reasoning_summary_text.done", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "response.reasoning_text.done", StringComparison.OrdinalIgnoreCase))
            {
                var isDone = evName.EndsWith(".done", StringComparison.OrdinalIgnoreCase);
                var outputIndex = root.TryGetProperty("output_index", out var oi) && oi.ValueKind == JsonValueKind.Number ? oi.GetInt32() : -1;
                var itemHasDelta = outputIndex >= 0 && state.Items.TryGetValue(outputIndex, out var existingReasonState)
                    ? existingReasonState.HasReasoningDelta
                    : state.HasReasoningDelta;
                if (isDone && itemHasDelta)
                {
                    return;
                }

                var deltaText = isDone
                    ? (root.TryGetProperty("text", out var t) && t.ValueKind == JsonValueKind.String ? t.GetString() ?? "" : "")
                    : (root.TryGetProperty("delta", out var d) && d.ValueKind == JsonValueKind.String ? d.GetString() ?? "" : "");
                if (string.IsNullOrEmpty(deltaText))
                {
                    return;
                }

                core.HadAnyContent = true;
                CloseTextBlockIfNeeded(builder, core);
                var thinkingIndex = EnsureThinkingBlockOpen(builder, core);
                if (outputIndex >= 0)
                {
                    if (!state.Items.TryGetValue(outputIndex, out var reasonState))
                    {
                        reasonState = new ResponsesOutputItemState { Kind = "reasoning", BlockIndex = thinkingIndex };
                        state.Items[outputIndex] = reasonState;
                    }
                    reasonState.HasReasoningDelta = true;
                    state.EmittedOutputIndices.Add(outputIndex);
                }
                else
                {
                    state.HasReasoningDelta = true;
                }

                AppendSseEvent(builder, "content_block_delta", new JsonObject
                {
                    ["type"] = "content_block_delta",
                    ["index"] = thinkingIndex,
                    ["delta"] = new JsonObject { ["type"] = "thinking_delta", ["thinking"] = deltaText }
                });
                return;
            }

            if (string.Equals(evName, "response.function_call_arguments.delta", StringComparison.OrdinalIgnoreCase))
            {
                var outputIndex = root.TryGetProperty("output_index", out var oi) && oi.ValueKind == JsonValueKind.Number ? oi.GetInt32() : -1;
                if (outputIndex < 0 && state.ActiveToolOutputIndex.HasValue) outputIndex = state.ActiveToolOutputIndex.Value;
                var deltaText = root.TryGetProperty("delta", out var d) && d.ValueKind == JsonValueKind.String ? d.GetString() ?? "" : "";
                if (outputIndex < 0 || string.IsNullOrEmpty(deltaText))
                {
                    return;
                }

                if (core.ToolCalls.TryGetValue(outputIndex, out var toolCall) && toolCall.Started && !toolCall.Closed)
                {
                    state.ToolCallsWithDelta.Add(outputIndex);
                    AppendSseEvent(builder, "content_block_delta", new JsonObject
                    {
                        ["type"] = "content_block_delta",
                        ["index"] = toolCall.ContentIndex,
                        ["delta"] = new JsonObject { ["type"] = "input_json_delta", ["partial_json"] = deltaText }
                    });
                }

                return;
            }

            if (string.Equals(evName, "response.function_call_arguments.done", StringComparison.OrdinalIgnoreCase))
            {
                var outputIndex = root.TryGetProperty("output_index", out var oi) && oi.ValueKind == JsonValueKind.Number ? oi.GetInt32() : -1;
                if (outputIndex < 0 && state.ActiveToolOutputIndex.HasValue) outputIndex = state.ActiveToolOutputIndex.Value;
                var argsText = root.TryGetProperty("arguments", out var a) && a.ValueKind == JsonValueKind.String ? a.GetString() ?? "" : "";
                if (outputIndex >= 0 && !state.ToolCallsWithDelta.Contains(outputIndex)
                    && core.ToolCalls.TryGetValue(outputIndex, out var toolCall) && toolCall.Started && !toolCall.Closed
                    && !string.IsNullOrEmpty(argsText))
                {
                    state.ToolCallsWithDelta.Add(outputIndex);
                    AppendSseEvent(builder, "content_block_delta", new JsonObject
                    {
                        ["type"] = "content_block_delta",
                        ["index"] = toolCall.ContentIndex,
                        ["delta"] = new JsonObject { ["type"] = "input_json_delta", ["partial_json"] = argsText }
                    });
                }

                return;
            }

            if (string.Equals(evName, "response.custom_tool_call_input.delta", StringComparison.OrdinalIgnoreCase))
            {
                var outputIndex = root.TryGetProperty("output_index", out var oi) && oi.ValueKind == JsonValueKind.Number ? oi.GetInt32() : -1;
                if (outputIndex < 0 && state.ActiveToolOutputIndex.HasValue) outputIndex = state.ActiveToolOutputIndex.Value;
                var deltaText = root.TryGetProperty("delta", out var d) && d.ValueKind == JsonValueKind.String ? d.GetString() ?? "" : "";
                if (outputIndex >= 0 && !string.IsNullOrEmpty(deltaText))
                {
                    if (!state.CustomToolInputs.TryGetValue(outputIndex, out var buf))
                    {
                        buf = new StringBuilder();
                        state.CustomToolInputs[outputIndex] = buf;
                    }
                    buf.Append(deltaText);
                }

                return;
            }

            if (string.Equals(evName, "response.custom_tool_call_input.done", StringComparison.OrdinalIgnoreCase))
            {
                var outputIndex = root.TryGetProperty("output_index", out var oi) && oi.ValueKind == JsonValueKind.Number ? oi.GetInt32() : -1;
                if (outputIndex < 0 && state.ActiveToolOutputIndex.HasValue) outputIndex = state.ActiveToolOutputIndex.Value;
                if (outputIndex >= 0 && !state.ToolCallsWithDelta.Contains(outputIndex)
                    && core.ToolCalls.TryGetValue(outputIndex, out var toolCall) && toolCall.Started && !toolCall.Closed)
                {
                    var inputText = root.TryGetProperty("input", out var inputEl) && inputEl.ValueKind == JsonValueKind.String
                        ? inputEl.GetString() ?? string.Empty
                        : (state.CustomToolInputs.TryGetValue(outputIndex, out var buf) ? buf.ToString() : string.Empty);
                    var partialJson = new JsonObject { ["input"] = inputText }.ToJsonString();
                    state.ToolCallsWithDelta.Add(outputIndex);
                    AppendSseEvent(builder, "content_block_delta", new JsonObject
                    {
                        ["type"] = "content_block_delta",
                        ["index"] = toolCall.ContentIndex,
                        ["delta"] = new JsonObject { ["type"] = "input_json_delta", ["partial_json"] = partialJson }
                    });
                }

                return;
            }

            if (string.Equals(evName, "response.output_item.done", StringComparison.OrdinalIgnoreCase))
            {
                var outputIndex = root.TryGetProperty("output_index", out var oi) && oi.ValueKind == JsonValueKind.Number ? oi.GetInt32() : -1;
                var hasItem = root.TryGetProperty("item", out var doneItem) && doneItem.ValueKind == JsonValueKind.Object;
                var doneItemType = hasItem && doneItem.TryGetProperty("type", out var dt) && dt.ValueKind == JsonValueKind.String ? dt.GetString() : null;
                if (outputIndex < 0 && hasItem)
                {
                    if (doneItemType is "function_call" or "custom_tool_call")
                    {
                        outputIndex = state.ActiveToolOutputIndex ?? core.ToolCalls.Count;
                    }
                    else if (!string.IsNullOrEmpty(doneItemType))
                    {
                        var openMatch = state.Items.LastOrDefault(kv =>
                            string.Equals(kv.Value.Kind, doneItemType, StringComparison.OrdinalIgnoreCase) && !kv.Value.BlockClosed);
                        if (openMatch.Value is not null)
                        {
                            outputIndex = openMatch.Key;
                        }
                    }
                }

                // 若上游跳过 output_item.added 直接发 output_item.done（或未带 output_index 的独立消息项），在此补建状态。
                if (hasItem && (outputIndex < 0 || !state.Items.TryGetValue(outputIndex, out var itemState)))
                {
                    if (doneItemType is "function_call" or "custom_tool_call")
                    {
                        if (outputIndex < 0) outputIndex = core.ToolCalls.Count;
                        core.HadAnyContent = true;
                        CloseThinkingBlockIfNeeded(builder, core);
                        CloseTextBlockIfNeeded(builder, core);

                        var callId = doneItem.TryGetProperty("call_id", out var cid) && cid.ValueKind == JsonValueKind.String ? cid.GetString() ?? "" : "";
                        var rawName = doneItem.TryGetProperty("name", out var n) && n.ValueKind == JsonValueKind.String ? n.GetString() ?? "" : "";
                        var name = state.ReverseToolNames.TryGetValue(rawName, out var origName) ? origName : rawName;
                        var blockIndex = core.NextContentIndex++;
                        var sanitizedId = SanitizeAnthropicToolUseId(callId);
                        core.ToolCalls[outputIndex] = new AnthropicToolCallBlockState
                        {
                            ContentIndex = blockIndex,
                            ToolUseId = sanitizedId,
                            Name = name,
                            Started = true,
                            Closed = false
                        };
                        itemState = new ResponsesOutputItemState
                        {
                            Kind = string.Equals(doneItemType, "custom_tool_call", StringComparison.OrdinalIgnoreCase) ? "custom_tool_call" : "function_call",
                            BlockIndex = blockIndex
                        };
                        state.Items[outputIndex] = itemState;
                        state.EmittedOutputIndices.Add(outputIndex);

                        AppendSseEvent(builder, "content_block_start", new JsonObject
                        {
                            ["type"] = "content_block_start",
                            ["index"] = blockIndex,
                            ["content_block"] = new JsonObject
                            {
                                ["type"] = "tool_use",
                                ["id"] = sanitizedId,
                                ["name"] = name,
                                ["input"] = new JsonObject()
                            }
                        });
                    }
                    else if (string.Equals(doneItemType, "message", StringComparison.OrdinalIgnoreCase))
                    {
                        var fallbackText = ExtractItemTextParts(doneItem);
                        if (!string.IsNullOrEmpty(fallbackText))
                        {
                            core.HadAnyContent = true;
                            CloseThinkingBlockIfNeeded(builder, core);
                            var textIndex = EnsureTextBlockOpen(builder, core);
                            AppendSseEvent(builder, "content_block_delta", new JsonObject
                            {
                                ["type"] = "content_block_delta",
                                ["index"] = textIndex,
                                ["delta"] = new JsonObject { ["type"] = "text_delta", ["text"] = fallbackText }
                            });
                            CloseTextBlockIfNeeded(builder, core);
                        }
                        if (outputIndex >= 0)
                        {
                            state.Items[outputIndex] = new ResponsesOutputItemState { Kind = "message", BlockClosed = true, HasTextDelta = true };
                            state.EmittedOutputIndices.Add(outputIndex);
                        }
                        else
                        {
                            state.HasTextDelta = true;
                        }
                        return;
                    }
                    else if (string.Equals(doneItemType, "reasoning", StringComparison.OrdinalIgnoreCase))
                    {
                        var fallbackReasoning = ExtractReasoningTextParts(doneItem);
                        if (!string.IsNullOrEmpty(fallbackReasoning))
                        {
                            core.HadAnyContent = true;
                            CloseTextBlockIfNeeded(builder, core);
                            var thinkingIndex = EnsureThinkingBlockOpen(builder, core);
                            AppendSseEvent(builder, "content_block_delta", new JsonObject
                            {
                                ["type"] = "content_block_delta",
                                ["index"] = thinkingIndex,
                                ["delta"] = new JsonObject { ["type"] = "thinking_delta", ["thinking"] = fallbackReasoning }
                            });
                            CloseThinkingBlockIfNeeded(builder, core);
                        }
                        if (outputIndex >= 0)
                        {
                            state.Items[outputIndex] = new ResponsesOutputItemState { Kind = "reasoning", BlockClosed = true, HasReasoningDelta = true };
                            state.EmittedOutputIndices.Add(outputIndex);
                        }
                        else
                        {
                            state.HasReasoningDelta = true;
                        }
                        return;
                    }
                    else
                    {
                        return;
                    }
                }
                else if (outputIndex < 0 || !state.Items.TryGetValue(outputIndex, out itemState) || itemState.BlockClosed)
                {
                    return;
                }

                if (itemState.Kind == "message")
                {
                    if (!itemState.HasTextDelta && !state.HasTextDelta && hasItem)
                    {
                        var fallbackText = ExtractItemTextParts(doneItem);
                        if (!string.IsNullOrEmpty(fallbackText))
                        {
                            core.HadAnyContent = true;
                            CloseThinkingBlockIfNeeded(builder, core);
                            var textIndex = EnsureTextBlockOpen(builder, core);
                            itemState.BlockIndex = textIndex;
                            itemState.HasTextDelta = true;
                            AppendSseEvent(builder, "content_block_delta", new JsonObject
                            {
                                ["type"] = "content_block_delta",
                                ["index"] = textIndex,
                                ["delta"] = new JsonObject { ["type"] = "text_delta", ["text"] = fallbackText }
                            });
                        }
                    }

                    if (core.TextIndex == itemState.BlockIndex && !core.TextClosed)
                    {
                        CloseTextBlockIfNeeded(builder, core);
                        itemState.BlockClosed = true;
                    }
                }
                else if (itemState.Kind == "reasoning")
                {
                    if (!itemState.HasReasoningDelta && !state.HasReasoningDelta && hasItem)
                    {
                        var fallbackReasoning = ExtractReasoningTextParts(doneItem);
                        if (!string.IsNullOrEmpty(fallbackReasoning))
                        {
                            core.HadAnyContent = true;
                            CloseTextBlockIfNeeded(builder, core);
                            var thinkingIndex = EnsureThinkingBlockOpen(builder, core);
                            itemState.BlockIndex = thinkingIndex;
                            itemState.HasReasoningDelta = true;
                            AppendSseEvent(builder, "content_block_delta", new JsonObject
                            {
                                ["type"] = "content_block_delta",
                                ["index"] = thinkingIndex,
                                ["delta"] = new JsonObject { ["type"] = "thinking_delta", ["thinking"] = fallbackReasoning }
                            });
                        }
                    }

                    if (core.ThinkingIndex == itemState.BlockIndex && !core.ThinkingClosed)
                    {
                        CloseThinkingBlockIfNeeded(builder, core);
                        itemState.BlockClosed = true;
                    }
                }
                else if (itemState.Kind is "function_call" or "custom_tool_call")
                {
                    if (core.ToolCalls.TryGetValue(outputIndex, out var toolCall) && toolCall.Started && !toolCall.Closed)
                    {
                        if (!state.ToolCallsWithDelta.Contains(outputIndex))
                        {
                            string? fallbackJson = null;
                            if (itemState.Kind == "custom_tool_call")
                            {
                                var customInput = hasItem && doneItem.TryGetProperty("input", out var inputEl) && inputEl.ValueKind == JsonValueKind.String
                                    ? inputEl.GetString() ?? string.Empty
                                    : (state.CustomToolInputs.TryGetValue(outputIndex, out var buf) ? buf.ToString() : string.Empty);
                                fallbackJson = new JsonObject { ["input"] = customInput }.ToJsonString();
                            }
                            else if (hasItem && doneItem.TryGetProperty("arguments", out var argsEl) && argsEl.ValueKind == JsonValueKind.String)
                            {
                                var argsStr = argsEl.GetString();
                                if (!string.IsNullOrEmpty(argsStr)) fallbackJson = argsStr;
                            }

                            if (!string.IsNullOrEmpty(fallbackJson))
                            {
                                state.ToolCallsWithDelta.Add(outputIndex);
                                AppendSseEvent(builder, "content_block_delta", new JsonObject
                                {
                                    ["type"] = "content_block_delta",
                                    ["index"] = toolCall.ContentIndex,
                                    ["delta"] = new JsonObject { ["type"] = "input_json_delta", ["partial_json"] = fallbackJson }
                                });
                            }
                        }

                        AppendSseEvent(builder, "content_block_stop", new JsonObject
                        {
                            ["type"] = "content_block_stop",
                            ["index"] = toolCall.ContentIndex
                        });
                        toolCall.Closed = true;
                        itemState.BlockClosed = true;
                        if (state.ActiveToolOutputIndex == outputIndex)
                        {
                            state.ActiveToolOutputIndex = null;
                        }
                    }
                }

                return;
            }

            if (string.Equals(evName, "response.completed", StringComparison.OrdinalIgnoreCase)
                || string.Equals(evName, "response.incomplete", StringComparison.OrdinalIgnoreCase))
            {
                void ForceCloseActiveTool()
                {
                    if (state.ActiveToolOutputIndex.HasValue
                        && core.ToolCalls.TryGetValue(state.ActiveToolOutputIndex.Value, out var openTool)
                        && openTool.Started && !openTool.Closed)
                    {
                        AppendSseEvent(builder, "content_block_stop", new JsonObject
                        {
                            ["type"] = "content_block_stop",
                            ["index"] = openTool.ContentIndex
                        });
                        openTool.Closed = true;
                        if (state.Items.TryGetValue(state.ActiveToolOutputIndex.Value, out var itemEntry)) itemEntry.BlockClosed = true;
                    }
                    state.ActiveToolOutputIndex = null;
                }

                static int ExtractQueuedOutputIndex(string queuedName, string queuedPayload)
                {
                    try
                    {
                        using var qDoc = JsonDocument.Parse(queuedPayload);
                        if (qDoc.RootElement.TryGetProperty("output_index", out var qOi) && qOi.ValueKind == JsonValueKind.Number)
                            return qOi.GetInt32();
                    }
                    catch { }
                    return -1;
                }

                ForceCloseActiveTool();

                while (state.DeferredEvents.Count > 0 && !state.Failed && !core.ConversionFailed)
                {
                    var (defName, defPayload) = state.DeferredEvents.Dequeue();
                    ProcessSingleEvent(defName, defPayload, allowDefer: false);
                    if (state.ActiveToolOutputIndex.HasValue && !state.Failed && !core.ConversionFailed)
                    {
                        var targetIdx = state.ActiveToolOutputIndex.Value;
                        var remaining = new Queue<(string EventName, string PayloadJson)>();
                        while (state.DeferredEvents.Count > 0)
                        {
                            var nextEv = state.DeferredEvents.Dequeue();
                            if (state.ActiveToolOutputIndex.HasValue
                                && ExtractQueuedOutputIndex(nextEv.EventName, nextEv.PayloadJson) == targetIdx)
                            {
                                ProcessSingleEvent(nextEv.EventName, nextEv.PayloadJson, allowDefer: false);
                            }
                            else
                            {
                                remaining.Enqueue(nextEv);
                            }
                        }
                        while (remaining.Count > 0)
                        {
                            state.DeferredEvents.Enqueue(remaining.Dequeue());
                        }
                        ForceCloseActiveTool();
                    }
                }

                state.Completed = true;
                core.ReceivedDoneEvent = true;

                if (root.TryGetProperty("response", out var responseEl) && responseEl.ValueKind == JsonValueKind.Object)
                {
                    if (responseEl.TryGetProperty("model", out var modelEl) && modelEl.ValueKind == JsonValueKind.String)
                    {
                        state.Model = modelEl.GetString() ?? state.Model;
                    }

                    var incompleteReason = responseEl.TryGetProperty("incomplete_details", out var inc) && inc.ValueKind == JsonValueKind.Object
                        && inc.TryGetProperty("reason", out var r) && r.ValueKind == JsonValueKind.String
                        ? r.GetString()
                        : null;
                    if (string.Equals(evName, "response.incomplete", StringComparison.OrdinalIgnoreCase))
                    {
                        if (string.Equals(incompleteReason, "max_output_tokens", StringComparison.OrdinalIgnoreCase))
                            core.StopReason = "max_tokens";
                        else
                            state.Failed = true; // unknown/content-filter incomplete is not a normal end_turn
                    }

                    // 兼容仅在 response.completed.output 返回完整项而不发 output_item.added/.done 的上游（按 output_index 补漏，不依赖全局 HadAnyContent）。
                    if (!state.Failed
                        && responseEl.TryGetProperty("output", out var completedOutput)
                        && completedOutput.ValueKind == JsonValueKind.Array)
                    {
                        var fallbackOrder = 0;
                        foreach (var item in completedOutput.EnumerateArray())
                        {
                            if (item.ValueKind != JsonValueKind.Object
                                || !item.TryGetProperty("type", out var typeProp) || typeProp.ValueKind != JsonValueKind.String)
                            {
                                fallbackOrder++;
                                continue;
                            }

                            if (state.EmittedOutputIndices.Contains(fallbackOrder))
                            {
                                fallbackOrder++;
                                continue;
                            }

                            var itemType = typeProp.GetString();
                            if (string.Equals(itemType, "reasoning", StringComparison.OrdinalIgnoreCase) && !state.HasReasoningDelta)
                            {
                                var reasoning = ExtractReasoningTextParts(item);
                                if (!string.IsNullOrEmpty(reasoning))
                                {
                                    core.HadAnyContent = true;
                                    CloseTextBlockIfNeeded(builder, core);
                                    var tIdx = EnsureThinkingBlockOpen(builder, core);
                                    AppendSseEvent(builder, "content_block_delta", new JsonObject
                                    {
                                        ["type"] = "content_block_delta",
                                        ["index"] = tIdx,
                                        ["delta"] = new JsonObject { ["type"] = "thinking_delta", ["thinking"] = reasoning }
                                    });
                                    CloseThinkingBlockIfNeeded(builder, core);
                                }
                            }
                            else if (string.Equals(itemType, "message", StringComparison.OrdinalIgnoreCase)
                                     && !state.HasTextDelta
                                     && item.TryGetProperty("content", out var msgContent) && msgContent.ValueKind == JsonValueKind.Array)
                            {
                                var msgText = ExtractItemTextParts(item);
                                if (!string.IsNullOrEmpty(msgText))
                                {
                                    core.HadAnyContent = true;
                                    CloseThinkingBlockIfNeeded(builder, core);
                                    var textIdx = EnsureTextBlockOpen(builder, core);
                                    AppendSseEvent(builder, "content_block_delta", new JsonObject
                                    {
                                        ["type"] = "content_block_delta",
                                        ["index"] = textIdx,
                                        ["delta"] = new JsonObject { ["type"] = "text_delta", ["text"] = msgText }
                                    });
                                    CloseTextBlockIfNeeded(builder, core);
                                }
                            }
                            else if ((string.Equals(itemType, "function_call", StringComparison.OrdinalIgnoreCase)
                                      || string.Equals(itemType, "custom_tool_call", StringComparison.OrdinalIgnoreCase))
                                     && !core.ToolCalls.ContainsKey(fallbackOrder))
                            {
                                core.HadAnyContent = true;
                                CloseThinkingBlockIfNeeded(builder, core);
                                CloseTextBlockIfNeeded(builder, core);
                                var callId = item.TryGetProperty("call_id", out var cid) && cid.ValueKind == JsonValueKind.String ? cid.GetString() ?? "" : "";
                                var rawName = item.TryGetProperty("name", out var n) && n.ValueKind == JsonValueKind.String ? n.GetString() ?? "" : "";
                                var name = state.ReverseToolNames.TryGetValue(rawName, out var origName) ? origName : rawName;
                                var blockIndex = core.NextContentIndex++;
                                var sanitizedId = SanitizeAnthropicToolUseId(callId);
                                core.ToolCalls[fallbackOrder] = new AnthropicToolCallBlockState
                                {
                                    ContentIndex = blockIndex,
                                    ToolUseId = sanitizedId,
                                    Name = name,
                                    Started = true,
                                    Closed = true
                                };
                                AppendSseEvent(builder, "content_block_start", new JsonObject
                                {
                                    ["type"] = "content_block_start",
                                    ["index"] = blockIndex,
                                    ["content_block"] = new JsonObject
                                    {
                                        ["type"] = "tool_use",
                                        ["id"] = sanitizedId,
                                        ["name"] = name,
                                        ["input"] = new JsonObject()
                                    }
                                });
                                var argJson = string.Equals(itemType, "custom_tool_call", StringComparison.OrdinalIgnoreCase)
                                    ? new JsonObject
                                    {
                                        ["input"] = item.TryGetProperty("input", out var ci) && ci.ValueKind == JsonValueKind.String ? ci.GetString() ?? "" : ""
                                    }.ToJsonString()
                                    : (item.TryGetProperty("arguments", out var ca) && ca.ValueKind == JsonValueKind.String ? ca.GetString() : null);
                                if (!string.IsNullOrEmpty(argJson))
                                {
                                    AppendSseEvent(builder, "content_block_delta", new JsonObject
                                    {
                                        ["type"] = "content_block_delta",
                                        ["index"] = blockIndex,
                                        ["delta"] = new JsonObject { ["type"] = "input_json_delta", ["partial_json"] = argJson }
                                    });
                                }
                                AppendSseEvent(builder, "content_block_stop", new JsonObject
                                {
                                    ["type"] = "content_block_stop",
                                    ["index"] = blockIndex
                                });
                            }

                            fallbackOrder++;
                        }
                    }
                }

                if (string.Equals(evName, "response.incomplete", StringComparison.OrdinalIgnoreCase)
                    && !string.Equals(core.StopReason, "max_tokens", StringComparison.Ordinal))
                    state.Failed = true;
                if (core.ToolCalls.Values.Any(t => t.Started)
                    && !string.Equals(evName, "response.incomplete", StringComparison.OrdinalIgnoreCase))
                {
                    core.StopReason = "tool_use";
                }
            }
        }

        try
        {
            ProcessSingleEvent(eventName, payloadJson, allowDefer: true);
            while (!state.ActiveToolOutputIndex.HasValue
                   && state.DeferredEvents.Count > 0
                   && !state.Failed
                   && !core.ConversionFailed
                   && !state.Completed)
            {
                var (defName, defPayload) = state.DeferredEvents.Dequeue();
                ProcessSingleEvent(defName, defPayload, allowDefer: true);
            }

            if (state.Failed)
            {
                return string.Empty;
            }
        }
        catch
        {
            core.ConversionFailed = true;
        }

        return builder.ToString();
    }

    /// <summary>
    /// 将完整的 Anthropic SSE 事件流聚合重建为 Responses SSE 事件流（用于一次性转换完整流的场景）。
    /// </summary>
    public static string BuildResponsesStreamFromAnthropic(string sseBody)
    {
        try
        {
            var state = new ChatToResponsesStreamState();
            var builder = new StringBuilder();
            using var reader = new StringReader(sseBody);
            string? line;
            string currentEvent = string.Empty;
            var dataLines = new List<string>();

            void FlushEvent()
            {
                if (dataLines.Count == 0)
                {
                    currentEvent = string.Empty;
                    return;
                }

                var payload = string.Join("\n", dataLines);
                dataLines.Clear();
                if (!string.IsNullOrWhiteSpace(payload) && !string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase))
                {
                    builder.Append(ConvertAnthropicStreamChunkToResponses(currentEvent, payload, state));
                }

                currentEvent = string.Empty;
            }

            while ((line = reader.ReadLine()) is not null)
            {
                if (TryExtractSseFieldPayload(line, "event", out var eventNameValue))
                {
                    currentEvent = eventNameValue.Trim();
                    continue;
                }

                if (string.IsNullOrEmpty(line))
                {
                    FlushEvent();
                    continue;
                }

                if (TryExtractSseFieldPayload(line, "data", out var dataValue))
                {
                    dataLines.Add(dataValue);
                }
            }

            FlushEvent();
            return builder.ToString();
        }
        catch
        {
            return string.Empty;
        }
    }

    /// <summary>
    /// 判断 Responses 响应对象是否处于失败终态（status=failed/cancelled 或携带 error 对象）。
    /// </summary>
    private static bool IsResponsesFailureStatus(JsonObject root)
    {
        var status = root["status"]?.GetValue<string>();
        if (string.Equals(status, "failed", StringComparison.OrdinalIgnoreCase)
            || string.Equals(status, "cancelled", StringComparison.OrdinalIgnoreCase))
        {
            return true;
        }

        return root["error"] is JsonObject;
    }

    /// <summary>
    /// 确保 Anthropic text 内容块已打开，返回其索引。
    /// </summary>
    private static int EnsureTextBlockOpen(StringBuilder builder, AnthropicOpenAiStreamState state)
    {
        if (state.TextIndex >= 0 && !state.TextClosed)
        {
            return state.TextIndex;
        }

        state.TextIndex = state.NextContentIndex++;
        state.TextClosed = false;
        AppendSseEvent(builder, "content_block_start", new JsonObject
        {
            ["type"] = "content_block_start",
            ["index"] = state.TextIndex,
            ["content_block"] = new JsonObject { ["type"] = "text", ["text"] = "" }
        });
        return state.TextIndex;
    }

    /// <summary>
    /// 确保 Anthropic thinking 内容块已打开，返回其索引。已关闭的块用新索引重开（分段思考防御）。
    /// </summary>
    private static int EnsureThinkingBlockOpen(StringBuilder builder, AnthropicOpenAiStreamState state)
    {
        if (state.ThinkingIndex >= 0 && !state.ThinkingClosed)
        {
            return state.ThinkingIndex;
        }

        state.ThinkingIndex = state.NextContentIndex++;
        state.ThinkingClosed = false;
        AppendSseEvent(builder, "content_block_start", new JsonObject
        {
            ["type"] = "content_block_start",
            ["index"] = state.ThinkingIndex,
            ["content_block"] = new JsonObject { ["type"] = "thinking", ["thinking"] = "" }
        });
        return state.ThinkingIndex;
    }

    /// <summary>
    /// 把累积的文本/媒体内容落盘为一个 Responses message 输出项。
    /// </summary>
    private static void FlushPendingMessageItem(JsonArray input, ref JsonArray pendingParts, string role)
    {
        if (pendingParts.Count == 0)
        {
            return;
        }

        input.Add(BuildResponsesMessageItem(role, pendingParts));
        pendingParts = new JsonArray();
    }

    /// <summary>
    /// 构造 Responses 的 message 输出项。
    /// </summary>
    private static JsonObject BuildResponsesMessageItem(string role, JsonArray parts)
    {
        return new JsonObject
        {
            ["type"] = "message",
            ["id"] = $"msg_{Guid.NewGuid():N}",
            ["role"] = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "assistant" : "user",
            ["content"] = parts
        };
    }

    /// <summary>
    /// 解析 Responses 的 input 字段为 Anthropic messages 数组。
    /// </summary>
    private static void ParseResponsesInputToAnthropicMessages(JsonNode? inputNode, JsonArray messages, List<string> systemParts)
    {
        if (inputNode is JsonValue jsonValue && jsonValue.TryGetValue(out string? strValue))
        {
            messages.Add(new JsonObject
            {
                ["role"] = "user",
                ["content"] = new JsonArray { new JsonObject { ["type"] = "text", ["text"] = strValue ?? string.Empty } }
            });
            return;
        }

        if (inputNode is not JsonArray inputArray)
        {
            return;
        }

        JsonObject? currentAssistant = null;
        JsonObject? currentUser = null;

        void FlushAccumulators()
        {
            currentAssistant = null;
            currentUser = null;
        }

        foreach (var item in inputArray)
        {
            if (item is not JsonObject itemObj)
            {
                continue;
            }

            var type = itemObj["type"]?.GetValue<string>() ?? "";
            if (type == "additional_tools") continue;

            if (type is "function_call" or "custom_tool_call" or "tool_search_call")
            {
                if (currentAssistant is null)
                {
                    currentAssistant = new JsonObject { ["role"] = "assistant", ["content"] = new JsonArray() };
                    messages.Add(currentAssistant);
                }

                JsonNode? toolInput;
                var arguments = type == "custom_tool_call"
                    ? new JsonObject { ["input"] = itemObj["input"]?.ToString() ?? "" }.ToJsonString()
                    : itemObj["arguments"] is JsonValue argValue ? argValue.ToString() : itemObj["arguments"]?.ToJsonString() ?? "{}";
                try
                {
                    toolInput = JsonNode.Parse(arguments);
                }
                catch
                {
                    toolInput = arguments;
                }

                ((JsonArray)currentAssistant["content"]!).Add(new JsonObject
                {
                    ["type"] = "tool_use",
                    ["id"] = itemObj["call_id"]?.DeepClone() ?? itemObj["id"]?.DeepClone() ?? $"toolu_{Guid.NewGuid():N}",
                    ["name"] = type == "tool_search_call" ? "tool_search" : FlatToolName(itemObj["namespace"]?.ToString(), itemObj["name"]?.ToString() ?? ""),
                    ["input"] = toolInput
                });
                currentUser = null;
                continue;
            }

            if (type is "function_call_output" or "custom_tool_call_output" or "tool_search_output")
            {
                if (currentUser is null)
                {
                    currentUser = new JsonObject { ["role"] = "user", ["content"] = new JsonArray() };
                    messages.Add(currentUser);
                }

                ((JsonArray)currentUser["content"]!).Add(new JsonObject
                {
                    ["type"] = "tool_result",
                    ["tool_use_id"] = itemObj["call_id"]?.DeepClone() ?? string.Empty,
                    ["content"] = itemObj["output"] is JsonValue outputValue && outputValue.TryGetValue<string>(out var outputText)
                        ? outputText
                        : itemObj["output"]?.ToJsonString() ?? itemObj["tools"]?.ToJsonString() ?? string.Empty
                });
                currentAssistant = null;
                continue;
            }

            if (type == "reasoning")
            {
                // 仅还原本桥接层生成的签名载体；上游原生 reasoning 无法构造合法签名，丢弃。
                var encrypted = itemObj["encrypted_content"]?.GetValue<string>();
                if (TryDecodeAnthropicRedactedThinking(encrypted, out var redacted))
                {
                    if (currentAssistant is null)
                    {
                        currentAssistant = new JsonObject { ["role"] = "assistant", ["content"] = new JsonArray() };
                        messages.Add(currentAssistant);
                    }
                    ((JsonArray)currentAssistant["content"]!).Insert(0, redacted);
                    continue;
                }
                if (TryDecodeAnthropicThinkingBridge(encrypted, out var thinkingText, out var signature))
                {
                    if (currentAssistant is null)
                    {
                        currentAssistant = new JsonObject { ["role"] = "assistant", ["content"] = new JsonArray() };
                        messages.Add(currentAssistant);
                    }

                    // Anthropic 要求 thinking 块位于 assistant 内容块最前。
                    ((JsonArray)currentAssistant["content"]!).Insert(0, new JsonObject
                    {
                        ["type"] = "thinking",
                        ["thinking"] = thinkingText,
                        ["signature"] = signature ?? string.Empty
                    });
                }

                continue;
            }

            var role = itemObj["role"]?.GetValue<string>();
            if (string.IsNullOrEmpty(role))
            {
                continue;
            }

            if (string.Equals(role, "system", StringComparison.OrdinalIgnoreCase)
                || string.Equals(role, "developer", StringComparison.OrdinalIgnoreCase))
            {
                var systemText = ExtractResponsesContentText(itemObj["content"]);
                if (!string.IsNullOrWhiteSpace(systemText))
                {
                    systemParts.Add(systemText);
                }

                FlushAccumulators();
                continue;
            }

            if (string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase))
            {
                if (currentAssistant is null)
                {
                    currentAssistant = new JsonObject { ["role"] = "assistant", ["content"] = new JsonArray() };
                    messages.Add(currentAssistant);
                }

                AppendResponsesContentToAnthropicBlocks(itemObj["content"], currentAssistant);
                currentUser = null;
                continue;
            }

            // user 消息：与相邻的 user 内容合并（function_call_output 已在 currentUser 上累积）。
            if (currentUser is null)
            {
                currentUser = new JsonObject { ["role"] = "user", ["content"] = new JsonArray() };
                messages.Add(currentUser);
            }

            AppendResponsesContentToAnthropicBlocks(itemObj["content"], currentUser);
            currentAssistant = null;
        }
    }

    /// <summary>
    /// 把 Responses message item 的 content 部件转换为 Anthropic 内容块并追加到目标消息。
    /// </summary>
    private static void AppendResponsesContentToAnthropicBlocks(JsonNode? content, JsonObject targetMessage)
    {
        if (content is JsonValue value && value.TryGetValue<string>(out var text))
        {
            if (!string.IsNullOrEmpty(text))
            {
                ((JsonArray)targetMessage["content"]!).Add(new JsonObject { ["type"] = "text", ["text"] = text });
            }

            return;
        }

        if (content is not JsonArray parts)
        {
            return;
        }

        foreach (var partNode in parts)
        {
            if (partNode is not JsonObject part)
            {
                continue;
            }

            var partType = part["type"]?.GetValue<string>() ?? "";
            if (partType is "input_text" or "output_text" or "text")
            {
                var partText = part["text"]?.GetValue<string>();
                if (!string.IsNullOrEmpty(partText))
                {
                    ((JsonArray)targetMessage["content"]!).Add(new JsonObject { ["type"] = "text", ["text"] = partText });
                }
            }
            else if (partType == "input_image")
            {
                var url = part["image_url"]?.GetValue<string>() ?? "";
                if (string.IsNullOrWhiteSpace(url))
                    throw new ProtocolConversionException("Responses image requires image_url for this upstream.");

                if (url.StartsWith("data:", StringComparison.OrdinalIgnoreCase))
                {
                    var commaIdx = url.IndexOf(',');
                    if (commaIdx <= 0 || !url[..commaIdx].EndsWith(";base64", StringComparison.OrdinalIgnoreCase) || commaIdx == url.Length - 1)
                        throw new ProtocolConversionException("Responses image data URL must contain base64 data.");
                    if (commaIdx > 0)
                    {
                        var meta = url[..commaIdx];
                        var data = url[(commaIdx + 1)..];
                        var mediaType = meta.Replace("data:", "", StringComparison.OrdinalIgnoreCase)
                            .Replace(";base64", "", StringComparison.OrdinalIgnoreCase);
                        ((JsonArray)targetMessage["content"]!).Add(new JsonObject
                        {
                            ["type"] = "image",
                            ["source"] = new JsonObject
                            {
                                ["type"] = "base64",
                                ["media_type"] = mediaType,
                                ["data"] = data
                            }
                        });
                    }
                }
                else
                {
                    // 远程图片 URL 直接交给 Anthropic 的 url source。
                    ((JsonArray)targetMessage["content"]!).Add(new JsonObject
                    {
                        ["type"] = "image",
                        ["source"] = new JsonObject { ["type"] = "url", ["url"] = url }
                    });
                }
            }
            else if (partType == "input_file")
            {
                var fileData = part["file_data"]?.GetValue<string>() ?? "";
                if (!fileData.StartsWith("data:", StringComparison.OrdinalIgnoreCase))
                    throw new ProtocolConversionException("Responses file requires inline data for this upstream.");

                var commaIdx = fileData.IndexOf(',');
                if (commaIdx <= 0 || !fileData[..commaIdx].EndsWith(";base64", StringComparison.OrdinalIgnoreCase) || commaIdx == fileData.Length - 1)
                    throw new ProtocolConversionException("Responses file data URL must contain base64 data.");

                var meta = fileData[..commaIdx];
                var data = fileData[(commaIdx + 1)..];
                var mediaType = meta.Replace("data:", "", StringComparison.OrdinalIgnoreCase)
                    .Replace(";base64", "", StringComparison.OrdinalIgnoreCase);
                var documentBlock = new JsonObject
                {
                    ["type"] = "document",
                    ["source"] = new JsonObject
                    {
                        ["type"] = "base64",
                        ["media_type"] = mediaType,
                        ["data"] = data
                    }
                };
                var filename = part["filename"]?.GetValue<string>();
                if (!string.IsNullOrWhiteSpace(filename))
                {
                    documentBlock["title"] = filename;
                }

                ((JsonArray)targetMessage["content"]!).Add(documentBlock);
            }
            else throw new ProtocolConversionException("Responses content block cannot be converted to Anthropic safely.");
        }
    }

    /// <summary>
    /// 把 Responses message item 的 content 提取为纯文本（用于 system/developer 角色）。
    /// </summary>
    private static string? ExtractResponsesContentText(JsonNode? content)
    {
        if (content is JsonValue value && value.TryGetValue<string>(out var text))
        {
            return text;
        }

        if (content is not JsonArray parts)
        {
            return content?.ToJsonString();
        }

        var textParts = new List<string>();
        foreach (var partNode in parts)
        {
            if (partNode is JsonObject part && part["type"]?.GetValue<string>() is "input_text" or "output_text" or "text")
            {
                var t = part["text"]?.GetValue<string>();
                if (!string.IsNullOrEmpty(t))
                {
                    textParts.Add(t);
                }
            }
            else throw new ProtocolConversionException("Non-text Responses system content cannot be converted safely.");
        }

        return textParts.Count > 0 ? string.Join("\n", textParts) : null;
    }

    /// <summary>
    /// 将 Anthropic tools 转换为 Responses tools（function 直转，web_search 服务端工具做类型级映射）。
    /// </summary>
    internal static IEnumerable<string?> ExtractAnthropicToolNames(JsonObject rootNode)
    {
        if (rootNode["tools"] is not JsonArray tools) yield break;
        foreach (var tool in tools)
        {
            if (tool is JsonObject toolObj && toolObj["name"]?.GetValue<string>() is { Length: > 0 } name)
            {
                yield return name;
            }
        }
    }

    internal static IReadOnlyDictionary<string, string>? BuildAnthropicReverseToolNames(string? originalAnthropicRequestBody)
    {
        if (string.IsNullOrWhiteSpace(originalAnthropicRequestBody)) return null;
        try
        {
            if (JsonNode.Parse(originalAnthropicRequestBody) is not JsonObject root) return null;
            var (_, reverse) = BuildResponsesToolNameMaps(ExtractAnthropicToolNames(root));
            return reverse.Count > 0 ? reverse : null;
        }
        catch
        {
            return null;
        }
    }

    public static void ConfigureAnthropicReverseToolNames(ResponsesToAnthropicStreamState state, string? originalAnthropicRequestBody)
    {
        var reverse = BuildAnthropicReverseToolNames(originalAnthropicRequestBody);
        if (reverse is null) return;
        foreach (var (shortName, originalName) in reverse)
        {
            state.ReverseToolNames[shortName] = originalName;
        }
    }

    private static JsonNode BuildResponsesToolResultOutput(JsonNode? content, bool isError)
    {
        if (content is JsonArray blocks)
        {
            var hasMultimodal = blocks.OfType<JsonObject>().Any(b =>
            {
                var t = b["type"]?.GetValue<string>();
                return string.Equals(t, "image", StringComparison.OrdinalIgnoreCase)
                    || string.Equals(t, "document", StringComparison.OrdinalIgnoreCase);
            });

            if (hasMultimodal)
            {
                var items = new JsonArray();
                if (isError)
                {
                    items.Add(new JsonObject { ["type"] = "input_text", ["text"] = "[Tool execution error]" });
                }

                foreach (var block in blocks)
                {
                    if (block is not JsonObject blockObj)
                    {
                        items.Add(new JsonObject { ["type"] = "input_text", ["text"] = block?.ToJsonString() ?? string.Empty });
                        continue;
                    }

                    var blockType = blockObj["type"]?.GetValue<string>() ?? "";
                    if (string.Equals(blockType, "text", StringComparison.OrdinalIgnoreCase))
                    {
                        var text = blockObj["text"]?.GetValue<string>();
                        if (!string.IsNullOrEmpty(text))
                        {
                            items.Add(new JsonObject { ["type"] = "input_text", ["text"] = text });
                        }
                    }
                    else if (string.Equals(blockType, "tool_reference", StringComparison.OrdinalIgnoreCase))
                    {
                        var toolName = blockObj["tool_name"]?.GetValue<string>() ?? blockObj["name"]?.GetValue<string>();
                        items.Add(new JsonObject
                        {
                            ["type"] = "input_text",
                            ["text"] = string.IsNullOrWhiteSpace(toolName) ? blockObj.ToJsonString() : $"[tool_reference: {toolName}]"
                        });
                    }
                    else if (string.Equals(blockType, "image", StringComparison.OrdinalIgnoreCase) && blockObj["source"] is JsonObject imgSrc)
                    {
                        var sourceType = imgSrc["type"]?.ToString();
                        var mediaType = imgSrc["media_type"]?.GetValue<string>() ?? "image/png";
                        var data = imgSrc["data"]?.GetValue<string>() ?? imgSrc["base64"]?.GetValue<string>() ?? string.Empty;
                        var url = string.Equals(sourceType, "url", StringComparison.OrdinalIgnoreCase)
                            ? imgSrc["url"]?.GetValue<string>()
                            : (string.Equals(sourceType, "base64", StringComparison.OrdinalIgnoreCase) && !string.IsNullOrEmpty(data)
                                ? $"data:{mediaType};base64,{data}"
                                : null);
                        if (!string.IsNullOrWhiteSpace(url))
                        {
                            items.Add(new JsonObject { ["type"] = "input_image", ["image_url"] = url });
                        }
                        else
                        {
                            items.Add(new JsonObject { ["type"] = "input_text", ["text"] = blockObj.ToJsonString() });
                        }
                    }
                    else if (string.Equals(blockType, "document", StringComparison.OrdinalIgnoreCase) && blockObj["source"] is JsonObject docSrc)
                    {
                        var docType = docSrc["type"]?.ToString();
                        if (string.Equals(docType, "base64", StringComparison.OrdinalIgnoreCase)
                            && (docSrc["data"]?.GetValue<string>() ?? docSrc["base64"]?.GetValue<string>()) is { Length: > 0 } docData)
                        {
                            var mediaType = docSrc["media_type"]?.GetValue<string>() ?? "application/pdf";
                            items.Add(new JsonObject { ["type"] = "input_file", ["file_data"] = $"data:{mediaType};base64,{docData}" });
                        }
                        else if (string.Equals(docType, "url", StringComparison.OrdinalIgnoreCase)
                                 && docSrc["url"]?.GetValue<string>() is { Length: > 0 } docUrl)
                        {
                            items.Add(new JsonObject { ["type"] = "input_file", ["file_url"] = docUrl });
                        }
                        else
                        {
                            items.Add(new JsonObject { ["type"] = "input_text", ["text"] = blockObj.ToJsonString() });
                        }
                    }
                    else
                    {
                        items.Add(new JsonObject { ["type"] = "input_text", ["text"] = blockObj.ToJsonString() });
                    }
                }

                if (items.Count > 0)
                {
                    return items;
                }
            }
        }

        var toolOutput = SerializeAnthropicToolResultContent(content);
        if (isError)
        {
            toolOutput = "[Tool execution error]\n" + toolOutput;
        }
        return toolOutput;
    }

    private static void ConvertAnthropicToolsToResponses(
        JsonObject rootNode,
        JsonObject payload,
        IReadOnlyDictionary<string, string>? toolNameForwardMap = null)
    {
        if (rootNode["tools"] is not JsonArray tools)
        {
            return;
        }

        var responsesTools = new JsonArray();
        foreach (var tool in tools)
        {
            if (tool is not JsonObject toolObj)
            {
                continue;
            }

            var type = toolObj["type"]?.GetValue<string>() ?? "";
            var name = toolObj["name"]?.GetValue<string>();

            if (type is "web_search_20250305" or "web_search_20260209"
                || (type.StartsWith("web_search", StringComparison.OrdinalIgnoreCase) && string.Equals(name, "web_search", StringComparison.OrdinalIgnoreCase)))
            {
                var webSearch = new JsonObject { ["type"] = "web_search" };
                if (toolObj["allowed_domains"] is JsonArray allowedDomains)
                {
                    webSearch["filters"] = new JsonObject { ["allowed_domains"] = allowedDomains.DeepClone() };
                }
                if (toolObj["user_location"] is JsonObject userLocation)
                {
                    webSearch["user_location"] = userLocation.DeepClone();
                }
                responsesTools.Add(webSearch);
                continue;
            }

            if (string.IsNullOrWhiteSpace(name))
            {
                continue;
            }

            responsesTools.Add(new JsonObject
            {
                ["type"] = "function",
                ["name"] = MapShortToolName(name, toolNameForwardMap),
                ["description"] = toolObj["description"]?.DeepClone(),
                ["parameters"] = SanitizeResponsesParametersSchema(toolObj["input_schema"]),
                ["strict"] = toolObj["strict"] is JsonValue strictVal && strictVal.TryGetValue<bool>(out var strictBool)
                    ? strictBool
                    : false
            });
        }

        if (responsesTools.Count > 0)
        {
            payload["tools"] = responsesTools;
        }
    }

    /// <summary>
    /// 按 preceding assistant tool_use 顺序对齐 user 中的 tool_result 块，保留非 tool_result 块的原有位置。
    /// </summary>
    private static JsonArray AlignAnthropicToolResults(JsonArray blocks, List<string> pendingToolUseIds)
    {
        var toolResults = new List<JsonObject>();
        var resultSlots = new List<int>();
        for (var i = 0; i < blocks.Count; i++)
        {
            if (blocks[i] is JsonObject obj && obj["type"]?.GetValue<string>() is "tool_result" or "mcp_tool_result")
            {
                toolResults.Add(obj);
                resultSlots.Add(i);
            }
        }

        if (toolResults.Count != pendingToolUseIds.Count)
        {
            return blocks;
        }

        var reordered = new List<JsonObject>(pendingToolUseIds.Count);
        var used = new bool[toolResults.Count];
        foreach (var useId in pendingToolUseIds)
        {
            var matched = -1;
            for (var r = 0; r < toolResults.Count; r++)
            {
                if (!used[r] && string.Equals(toolResults[r]["tool_use_id"]?.GetValue<string>(), useId, StringComparison.Ordinal))
                {
                    matched = r;
                    break;
                }
            }

            if (matched < 0)
            {
                return blocks;
            }

            used[matched] = true;
            reordered.Add(toolResults[matched]);
        }

        var aligned = new JsonArray();
        for (var i = 0; i < blocks.Count; i++)
        {
            aligned.Add(blocks[i]?.DeepClone());
        }

        for (var i = 0; i < resultSlots.Count; i++)
        {
            aligned[resultSlots[i]] = reordered[i].DeepClone();
        }

        return aligned;
    }

    /// <summary>
    /// 将 Anthropic tool_choice 转换为 Responses tool_choice，并透传 disable_parallel_tool_use。
    /// </summary>
    private static void ConvertAnthropicToolChoiceToResponses(
        JsonObject rootNode,
        JsonObject payload,
        IReadOnlyDictionary<string, string>? toolNameForwardMap = null)
    {
        if (rootNode["tool_choice"] is not JsonNode tc)
        {
            return;
        }

        var webSearchNames = new HashSet<string>(StringComparer.Ordinal);
        if (rootNode["tools"] is JsonArray srcTools)
        {
            foreach (var tool in srcTools.OfType<JsonObject>())
            {
                var tt = tool["type"]?.GetValue<string>() ?? string.Empty;
                var tn = tool["name"]?.GetValue<string>();
                if (!string.IsNullOrWhiteSpace(tn) && tt is "web_search_20250305" or "web_search_20260209")
                {
                    webSearchNames.Add(tn);
                }
            }
        }

        if (tc is JsonValue tcValue)
        {
            var tcStr = tcValue.GetValue<string>();
            payload["tool_choice"] = tcStr switch
            {
                "auto" => "auto",
                "any" => "required",
                "none" => "none",
                _ => "auto"
            };
        }
        else if (tc is JsonObject tcObj)
        {
            var type = tcObj["type"]?.GetValue<string>();
            if (string.Equals(type, "tool", StringComparison.OrdinalIgnoreCase) && tcObj["name"] is not null)
            {
                var choiceName = tcObj["name"]?.GetValue<string>() ?? string.Empty;
                if (webSearchNames.Contains(choiceName))
                {
                    payload["tool_choice"] = new JsonObject { ["type"] = "web_search" };
                }
                else
                {
                    payload["tool_choice"] = new JsonObject
                    {
                        ["type"] = "function",
                        ["name"] = string.IsNullOrEmpty(choiceName) ? tcObj["name"]!.DeepClone() : MapShortToolName(choiceName, toolNameForwardMap)
                    };
                }
            }
            else
            {
                payload["tool_choice"] = type switch
                {
                    "auto" => "auto",
                    "any" => "required",
                    "none" => "none",
                    _ => "auto"
                };
            }

            if (tcObj["disable_parallel_tool_use"] is JsonValue dptu && dptu.TryGetValue<bool>(out var disabled))
            {
                payload["parallel_tool_calls"] = !disabled;
            }
        }
    }

    /// <summary>
    /// 将 Responses tools 转换为 Anthropic tools（function 直转，web_search 映射为服务端工具）。
    /// </summary>
    private static void ConvertResponsesToolsToAnthropic(JsonObject rootNode, JsonObject payload)
    {
        var claudeTools = new JsonArray();
        foreach (var (toolObj, toolNamespace) in ResponsesTools(rootNode))
        {
            var type = toolObj["type"]?.GetValue<string>() ?? "function";
            if (type == "tool_search" && toolObj["execution"]?.ToString() == "server")
                throw new ProtocolConversionException("Server-side tool_search cannot be executed by an Anthropic upstream.");

            if (string.Equals(type, "web_search", StringComparison.OrdinalIgnoreCase))
            {
                claudeTools.Add(new JsonObject
                {
                    ["type"] = "web_search_20250305",
                    ["name"] = "web_search"
                });
                continue;
            }

            if (type is not ("function" or "custom" or "tool_search"))
            {
                throw new ProtocolConversionException($"Responses tool '{type}' cannot be executed by an Anthropic upstream.");
            }

            if (toolObj["strict"]?.GetValue<bool>() == true)
                throw new ProtocolConversionException("Strict Responses function tools cannot be guaranteed by the Anthropic bridge.");
            var name = type == "tool_search" ? "tool_search" : toolObj["name"]?.GetValue<string>();
            if (string.IsNullOrWhiteSpace(name))
            {
                continue;
            }

            claudeTools.Add(new JsonObject
            {
                ["name"] = FlatToolName(toolNamespace, name),
                ["description"] = toolObj["description"]?.DeepClone(),
                ["input_schema"] = type == "custom" ? CustomToolSchema() : toolObj["parameters"]?.DeepClone() ?? new JsonObject { ["type"] = "object" }
            });
        }

        if (claudeTools.Count > 0)
        {
            payload["tools"] = claudeTools;
        }
    }

    /// <summary>
    /// 将 Responses tool_choice / parallel_tool_calls 转换为 Anthropic tool_choice。
    /// </summary>
    private static void ConvertResponsesToolChoiceToAnthropic(JsonObject rootNode, JsonObject payload)
    {
        var tc = rootNode["tool_choice"];
        var parallel = rootNode["parallel_tool_calls"];

        if (tc is null && parallel is not JsonValue)
        {
            return;
        }

        JsonNode? claudeTc = null;
        var hasParallelConstraint = false;
        var parallelValue = true;

        if (parallel is JsonValue parallelValueNode && parallelValueNode.TryGetValue<bool>(out var p))
        {
            hasParallelConstraint = true;
            parallelValue = p;
        }

        if (tc is JsonValue tcValue)
        {
            var tcStr = tcValue.GetValue<string>();
            claudeTc = tcStr switch
            {
                "auto" => new JsonObject { ["type"] = "auto" },
                "required" => new JsonObject { ["type"] = "any" },
                "none" => new JsonObject { ["type"] = "none" },
                _ => null
            };
        }
        else if (tc is JsonObject tcObj)
        {
            var type = tcObj["type"]?.GetValue<string>();
            if (type is "function" or "custom" && tcObj["name"] is not null)
            {
                claudeTc = new JsonObject
                {
                    ["type"] = "tool",
                    ["name"] = FlatToolName(tcObj["namespace"]?.ToString(), tcObj["name"]!.ToString())
                };
            }
        }

        if (claudeTc is null && hasParallelConstraint)
        {
            claudeTc = new JsonObject { ["type"] = "auto" };
        }

        if (hasParallelConstraint && claudeTc is JsonObject tcResult)
        {
            var tcType = tcResult["type"]?.GetValue<string>();
            if (!string.Equals(tcType, "none", StringComparison.OrdinalIgnoreCase))
            {
                tcResult["disable_parallel_tool_use"] = !parallelValue;
            }
        }

        if (claudeTc is not null)
        {
            payload["tool_choice"] = claudeTc;
        }
    }

    /// <summary>
    /// 从 Responses 请求体解析思考等级（reasoning.effort 优先，output_config.effort 兜底）。
    /// </summary>
    private static string ExtractEffortFromResponsesRequest(JsonObject rootNode)
    {
        if (rootNode["reasoning"] is JsonObject reasoning && reasoning["effort"] is JsonValue effortValue)
        {
            var effort = effortValue.GetValue<string>().Trim().ToLowerInvariant();
            if (!string.IsNullOrEmpty(effort))
            {
                return effort;
            }
        }

        if (rootNode["output_config"] is JsonObject outputConfig && outputConfig["effort"] is JsonValue outputEffortValue)
        {
            var effort = outputEffortValue.GetValue<string>().Trim().ToLowerInvariant();
            if (!string.IsNullOrEmpty(effort))
            {
                return effort;
            }
        }

        return string.Empty;
    }

    /// <summary>
    /// 把 Anthropic 非流式响应 JSON 重建为完整的 Anthropic SSE 事件流。
    /// </summary>
    private static string RebuildAnthropicSseFromResponse(string anthropicBody)
    {
        var root = JsonNode.Parse(anthropicBody) as JsonObject;
        if (root is null)
        {
            return string.Empty;
        }

        var usage = root["usage"] as JsonObject;
        var builder = new StringBuilder();
        AppendSseEvent(builder, "message_start", new JsonObject
        {
            ["type"] = "message_start",
            ["message"] = new JsonObject
            {
                ["id"] = root["id"]?.DeepClone() ?? $"msg_{Guid.NewGuid():N}",
                ["type"] = "message",
                ["role"] = "assistant",
                ["model"] = root["model"]?.DeepClone() ?? string.Empty,
                ["usage"] = new JsonObject
                {
                    ["input_tokens"] = usage?["input_tokens"]?.DeepClone() ?? 0,
                    ["cache_creation_input_tokens"] = usage?["cache_creation_input_tokens"]?.DeepClone() ?? 0,
                    ["cache_read_input_tokens"] = usage?["cache_read_input_tokens"]?.DeepClone() ?? 0,
                    ["output_tokens"] = 0
                },
                ["content"] = new JsonArray()
            }
        });

        if (root["content"] is JsonArray blocks)
        {
            var index = 0;
            foreach (var blockNode in blocks)
            {
                if (blockNode is not JsonObject block)
                {
                    continue;
                }

                var type = block["type"]?.GetValue<string>() ?? "";
                var startBlock = new JsonObject
                {
                    ["type"] = "content_block_start",
                    ["index"] = index,
                    ["content_block"] = type switch
                    {
                        "thinking" => new JsonObject { ["type"] = "thinking", ["thinking"] = "" },
                        "tool_use" => new JsonObject
                        {
                            ["type"] = "tool_use",
                            ["id"] = block["id"]?.DeepClone(),
                            ["name"] = block["name"]?.DeepClone(),
                            ["input"] = new JsonObject()
                        },
                        _ => new JsonObject { ["type"] = "text", ["text"] = "" }
                    }
                };
                AppendSseEvent(builder, "content_block_start", startBlock);

                if (type == "thinking")
                {
                    AppendSseEvent(builder, "content_block_delta", new JsonObject
                    {
                        ["type"] = "content_block_delta",
                        ["index"] = index,
                        ["delta"] = new JsonObject
                        {
                            ["type"] = "thinking_delta",
                            ["thinking"] = block["thinking"]?.GetValue<string>() ?? string.Empty
                        }
                    });
                }
                else if (type == "tool_use")
                {
                    var partialJson = block["input"]?.ToJsonString() ?? "{}";
                    if (!string.IsNullOrEmpty(partialJson))
                    {
                        AppendSseEvent(builder, "content_block_delta", new JsonObject
                        {
                            ["type"] = "content_block_delta",
                            ["index"] = index,
                            ["delta"] = new JsonObject { ["type"] = "input_json_delta", ["partial_json"] = partialJson }
                        });
                    }
                }
                else
                {
                    AppendSseEvent(builder, "content_block_delta", new JsonObject
                    {
                        ["type"] = "content_block_delta",
                        ["index"] = index,
                        ["delta"] = new JsonObject
                        {
                            ["type"] = "text_delta",
                            ["text"] = block["text"]?.GetValue<string>() ?? string.Empty
                        }
                    });
                }

                AppendSseEvent(builder, "content_block_stop", new JsonObject
                {
                    ["type"] = "content_block_stop",
                    ["index"] = index
                });
                index++;
            }
        }

        AppendSseEvent(builder, "message_delta", new JsonObject
        {
            ["type"] = "message_delta",
            ["usage"] = new JsonObject
            {
                ["input_tokens"] = usage?["input_tokens"]?.DeepClone() ?? 0,
                ["cache_creation_input_tokens"] = usage?["cache_creation_input_tokens"]?.DeepClone() ?? 0,
                ["cache_read_input_tokens"] = usage?["cache_read_input_tokens"]?.DeepClone() ?? 0,
                ["output_tokens"] = usage?["output_tokens"]?.DeepClone() ?? 0
            },
            ["delta"] = new JsonObject { ["stop_reason"] = root["stop_reason"]?.DeepClone() ?? "end_turn" }
        });
        AppendSseEvent(builder, "message_stop", new JsonObject { ["type"] = "message_stop" });
        return builder.ToString();
    }

    /// <summary>
    /// 编码 thinking 签名桥接载体。
    /// </summary>
    private static string EncodeAnthropicThinkingBridge(string thinking, string? signature)
    {
        var payload = new JsonObject
        {
            ["thinking"] = thinking,
            ["signature"] = signature
        };
        return AnthropicThinkingBridgePrefix + Convert.ToBase64String(Encoding.UTF8.GetBytes(payload.ToJsonString()));
    }

    /// <summary>
    /// 解码 thinking 签名桥接载体；非本格式或内容非法时返回 false。
    /// </summary>
    private static bool TryDecodeAnthropicThinkingBridge(string? value, out string thinking, out string? signature)
    {
        thinking = string.Empty;
        signature = null;
        if (string.IsNullOrWhiteSpace(value) || !value.StartsWith(AnthropicThinkingBridgePrefix, StringComparison.Ordinal))
        {
            return false;
        }

        try
        {
            var bytes = Convert.FromBase64String(value[AnthropicThinkingBridgePrefix.Length..]);
            var node = JsonNode.Parse(Encoding.UTF8.GetString(bytes)) as JsonObject;
            if (node is null || node["thinking"] is not JsonValue thinkingValue || !thinkingValue.TryGetValue<string>(out var decoded))
            {
                return false;
            }

            if (string.IsNullOrWhiteSpace(decoded))
            {
                return false;
            }

            thinking = decoded;
            signature = node["signature"] is JsonValue signatureValue && signatureValue.TryGetValue<string>(out var sig) ? sig : null;
            return true;
        }
        catch
        {
            return false;
        }
    }
}
