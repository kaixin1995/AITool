using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using AITool.Domain.Proxy;

namespace AITool.Protocol;

/// <summary>
/// Gemini GenerateContent 协议桥（请求方向）。移植自 gcli2api
/// （reference-projects/gcli2api/src/converter/anthropic2gemini.py、openai2gemini.py、gemini_fix.py、antigravity_fix.py）。
/// <para>
/// 上游为 Google Code Assist 的 v1internal 接口：Antigravity（daily-cloudcode-pa.googleapis.com）
/// 使用 GenerateContent 语义并需要 CLI 封套（project/requestId/labels/sessionId 等）。本文件产出最终上游请求体：
/// Anthropic/OpenAI 客户端请求 → 内层 GenerateContent → 规范化 → CLI 封套。
/// </para>
/// </summary>
public static partial class ProxyProtocolBridge
{
    /// <summary>
    /// Provider-specific placeholder used for converted function calls without a trusted signature.
    /// It is not proof of universal Gemini support; some providers may reject it. Real opaque
    /// thought signatures are deliberately not replayed across accounts or providers.
    /// </summary>
    public const string SkipThoughtSignatureValidator = "skip_thought_signature_validator";

    /// <summary>
    /// 官方 Antigravity 客户端身份系统提示词（&lt;identity&gt; 段，2026-11-21 官方 CLI 1.5.14 抓包原文逐字）。
    /// 指纹对齐：官方请求的 systemInstruction 恒为官方身份词；客户端传入的 system 不丢弃，
    /// 降级前置到首条用户消息文本（USER_REQUEST 包装之前），信息保留但不再占据 system 层。
    /// </summary>
    public const string AntigravityOfficialSystemInstruction =
        "<identity>\nYou are Antigravity, a powerful agentic AI assistant designed by the Google Deepmind team.\n"
        + "You are working with a USER to solve their task.\n"
        + "The USER will send you requests, which you must always prioritize addressing. User requests are enclosed within <USER_REQUEST> tags.\n"
        + "</identity>";

    /// <summary>
    /// 已验证的模型 slug → 内部枚举映射（labels.model_enum 用；来源：同一请求内 model 与 model_enum 并存的抓包实证）。
    /// 未验证的模型保留 slug（发错枚举可能触发 model↔model_enum 一致性校验，比保留 slug 更危险）。
    /// </summary>
    public static string MapAntigravityModelEnum(string? modelSlug)
    {
        if (string.IsNullOrEmpty(modelSlug))
        {
            return "MODEL_PLACEHOLDER_UNSPECIFIED";
        }

        return modelSlug.Trim().ToLowerInvariant() switch
        {
            "gemini-4-neon-high" => "MODEL_PLACEHOLDER_M532",
            _ => modelSlug
        };
    }

    /// <summary>
    /// 构建 Anthropic Messages 请求对应的 Gemini 内层 GenerateContent 请求。
    /// 输出未做规范化与封套，供 NormalizeGeminiInner / WrapGeminiUpstreamBody 继续处理。
    /// </summary>
    public static JsonObject BuildGeminiInnerFromAnthropic(JsonObject anthropic, string targetModelName)
    {
        var contents = ConvertAnthropicMessagesToGeminiContents(anthropic["messages"] as JsonArray);
        contents = ReorganizeGeminiToolMessages(contents);
        var inner = new JsonObject
        {
            ["contents"] = contents,
            ["generationConfig"] = BuildGeminiGenerationConfigFromAnthropic(anthropic),
        };

        var systemInstruction = BuildGeminiSystemInstructionFromAnthropic(anthropic["system"]);
        if (systemInstruction is not null)
        {
            inner["systemInstruction"] = systemInstruction;
        }

        var tools = ConvertAnthropicToolsToGemini(anthropic["tools"] as JsonArray);
        if (tools is { Count: > 0 })
        {
            inner["tools"] = tools;
        }

        var toolConfig = ConvertAnthropicToolChoiceToGemini(anthropic["tool_choice"]);
        if (toolConfig is not null)
        {
            inner["toolConfig"] = toolConfig;
        }

        return inner;
    }

    /// <summary>
    /// 构建 OpenAI Chat Completions 请求对应的 Gemini 内层 GenerateContent 请求。
    /// </summary>
    public static JsonObject BuildGeminiInnerFromOpenAi(JsonObject openAi, string targetModelName)
    {
        var contents = ConvertOpenAiMessagesToGeminiContents(openAi["messages"] as JsonArray);
        var generationConfig = BuildGeminiGenerationConfigFromOpenAi(openAi);

        // response_format → responseMimeType / responseSchema。
        if (openAi["response_format"] is JsonObject responseFormat)
        {
            var formatType = responseFormat["type"]?.GetValue<string>();
            if (string.Equals(formatType, "json_schema", StringComparison.OrdinalIgnoreCase)
                && responseFormat["json_schema"]?["schema"] is JsonObject schema)
            {
                if (responseFormat["json_schema"]?["strict"]?.GetValue<bool>() == true)
                    throw new ProtocolConversionException("Strict JSON Schema cannot be guaranteed by the Gemini bridge.");
                generationConfig["responseSchema"] = PrepareGeminiOutputSchema(schema);
                generationConfig["responseMimeType"] = "application/json";
            }
            else if (string.Equals(formatType, "json_object", StringComparison.OrdinalIgnoreCase))
            {
                generationConfig["responseMimeType"] = "application/json";
            }
            else if (string.Equals(formatType, "text", StringComparison.OrdinalIgnoreCase))
            {
                generationConfig["responseMimeType"] = "text/plain";
            }
            else throw new ProtocolConversionException("Unsupported or invalid Chat response_format for Gemini.");
        }

        if (contents.Count == 0)
        {
            // 官方客户端从不合成用户轮次（指纹+语义）：空 contents 属客户端错误，显式拒绝而非伪造占位轮次。
            throw new ProtocolConversionException("Gemini upstream requires at least one message; refusing to synthesize a placeholder turn.");
        }

        var inner = new JsonObject
        {
            ["contents"] = contents,
            ["generationConfig"] = generationConfig,
        };

        var systemInstruction = BuildGeminiSystemInstructionFromOpenAi(openAi["messages"] as JsonArray);
        if (systemInstruction is not null)
        {
            inner["systemInstruction"] = systemInstruction;
        }

        var tools = ConvertOpenAiToolsToGemini(openAi["tools"] as JsonArray);
        if (tools is { Count: > 0 })
        {
            inner["tools"] = tools;
        }

        var toolConfig = ConvertOpenAiToolChoiceToGemini(openAi["tool_choice"]);
        if (toolConfig is not null)
        {
            inner["toolConfig"] = toolConfig;
        }

        return inner;
    }

    // Unlike the tool compatibility cleaner, output schemas must not silently lose constraints.
    private static JsonObject PrepareGeminiOutputSchema(JsonObject schema)
    {
        EnsureGeminiOutputSchemaIsRepresentable(schema);
        return (JsonObject)schema.DeepClone();
    }

    private static void EnsureGeminiOutputSchemaIsRepresentable(JsonNode? node, int depth = 0)
    {
        if (depth > 64) throw new ProtocolConversionException("Gemini output schema exceeds safe depth.");
        if (node is JsonArray array)
        {
            foreach (var item in array) EnsureGeminiOutputSchemaIsRepresentable(item, depth + 1);
            return;
        }
        if (node is not JsonObject obj) return;
        string[] representable = ["type", "description", "title", "properties", "required", "items", "enum", "format"];
        foreach (var (key, value) in obj)
        {
            if (!representable.Contains(key, StringComparer.Ordinal) || (key == "type" && value is JsonArray))
                throw new ProtocolConversionException($"Gemini output schema constraint '{key}' cannot be safely converted.");
            // Property names and enum values are data, not schema keywords.
            if (key == "properties" && value is JsonObject properties)
            {
                foreach (var property in properties) EnsureGeminiOutputSchemaIsRepresentable(property.Value, depth + 1);
            }
            else if (key == "items") EnsureGeminiOutputSchemaIsRepresentable(value, depth + 1);
        }
    }

    private static void ApplyResponsesFormatToGemini(JsonObject config, JsonObject format)
    {
        var type = format["type"]?.ToString();
        if (type == "text") { config["responseMimeType"] = "text/plain"; return; }
        if (type == "json_object") { config["responseMimeType"] = "application/json"; return; }
        if (type == "json_schema")
        {
            var schemaFormat = format["json_schema"] as JsonObject ?? format;
            if (schemaFormat["strict"]?.GetValue<bool>() == true)
                throw new ProtocolConversionException("Strict JSON Schema cannot be guaranteed by the Gemini bridge.");
            if (schemaFormat["schema"] is not JsonObject schema)
                throw new ProtocolConversionException("Responses json_schema requires a schema.");
            config["responseSchema"] = PrepareGeminiOutputSchema(schema);
            config["responseMimeType"] = "application/json";
            return;
        }
        throw new ProtocolConversionException("Unsupported Responses text format for Gemini.");
    }

    /// <summary>
    /// 对内层 GenerateContent 请求做 gcli2api normalize_gemini_request 同款规范化：
    /// safetySettings 覆盖（BLOCK_NONE）、thinkingConfig 归一（gemini-3 用 thinkingLevel）、
    /// 缺失输出上限时默认 maxOutputTokens=64000，保留显式采样参数；清理无效 part 与异常 text 字段。
    /// </summary>
    public static void NormalizeGeminiInner(JsonObject inner, string model)
    {
        // —— thinkingConfig 归一 ——
        NormalizeGeminiThinking(inner, model);

        // —— safetySettings：全部 BLOCK_NONE，避免 Claude Code 场景被安全策略拦截 ——
        var liteModel = model.Contains("gemini-2.5-flash-lite", StringComparison.OrdinalIgnoreCase);
        string[] liteCategories =
        [
            "HARM_CATEGORY_HATE_SPEECH",
            "HARM_CATEGORY_SEXUALLY_EXPLICIT",
            "HARM_CATEGORY_HARASSMENT",
            "HARM_CATEGORY_DANGEROUS_CONTENT"
        ];
        string[] defaultCategories =
        [
            "HARM_CATEGORY_HARASSMENT",
            "HARM_CATEGORY_HATE_SPEECH",
            "HARM_CATEGORY_SEXUALLY_EXPLICIT",
            "HARM_CATEGORY_DANGEROUS_CONTENT",
            "HARM_CATEGORY_CIVIC_INTEGRITY",
            "HARM_CATEGORY_IMAGE_HATE",
            "HARM_CATEGORY_IMAGE_DANGEROUS_CONTENT",
            "HARM_CATEGORY_IMAGE_HARASSMENT",
            "HARM_CATEGORY_IMAGE_SEXUALLY_EXPLICIT",
            "HARM_CATEGORY_JAILBREAK"
        ];
        var categories = liteModel ? liteCategories : defaultCategories;
        var safety = new JsonArray();
        foreach (var category in categories)
        {
            safety.Add(new JsonObject { ["category"] = category, ["threshold"] = "BLOCK_NONE" });
        }

        inner["safetySettings"] = safety;

        // —— 保留客户端的输出预算及采样参数，仅补默认输出上限 ——
        if (inner["generationConfig"] is JsonObject config)
        {
            // Explicit client limits and sampling settings are semantic input, not fingerprint material.
            if (!config.ContainsKey("maxOutputTokens")) config["maxOutputTokens"] = 64000;
        }

        // —— part 清理：移除全空 part；text 非 string 时转字符串。文本内容原样保留（含尾部空白）——
        if (inner["contents"] is JsonArray contents)
        {
            for (var i = contents.Count - 1; i >= 0; i--)
            {
                if (contents[i] is not JsonObject content || content["parts"] is not JsonArray parts)
                {
                    continue;
                }

                for (var p = parts.Count - 1; p >= 0; p--)
                {
                    if (parts[p] is not JsonObject part || !HasGeminiPartValue(part))
                    {
                        parts.RemoveAt(p);
                    }
                    else if (part["text"] is { } textNode && textNode.GetValueKind() != JsonValueKind.String)
                    {
                        part["text"] = textNode.ToJsonString();
                    }
                }

                if (parts.Count == 0)
                {
                    contents.RemoveAt(i);
                }
            }

            // —— 轮次归一：合并连续相同 role 的轮次，保证严格交替（user → model → user ...） ——
            var mergedContents = new JsonArray();
            foreach (var contentNode in contents)
            {
                if (contentNode is not JsonObject content || content["parts"] is not JsonArray parts || parts.Count == 0)
                {
                    continue;
                }

                var role = string.Equals(content["role"]?.GetValue<string>(), "model", StringComparison.OrdinalIgnoreCase)
                    ? "model"
                    : "user";

                if (mergedContents.Count > 0
                    && string.Equals(mergedContents[^1]?["role"]?.GetValue<string>(), role, StringComparison.OrdinalIgnoreCase)
                    && mergedContents[^1]?["parts"] is JsonArray prevParts)
                {
                    foreach (var part in parts)
                    {
                        if (part is not null)
                        {
                            prevParts.Add(part.DeepClone());
                        }
                    }
                }
                else
                {
                    mergedContents.Add(new JsonObject
                    {
                        ["role"] = role,
                        ["parts"] = (JsonArray)parts.DeepClone()
                    });
                }
            }

            // 首轮必须为 user 角色（Google Gemini API 规范）。官方客户端不支持以 model 轮开头的预填充：
            // 显式拒绝而非合成占位用户轮次（指纹+语义对齐）。
            if (mergedContents.Count > 0 && string.Equals(mergedContents[0]?["role"]?.GetValue<string>(), "model", StringComparison.OrdinalIgnoreCase))
            {
                throw new ProtocolConversionException("Gemini upstream does not support assistant-first (prefill) conversations.");
            }

            // —— 孤儿 functionResponse 校验与修复 ——
            // 在 Gemini 协议中，user 轮次中的每个 functionResponse 必须在紧邻的前一 model 轮次中有对应的 functionCall；
            // 若前一轮次非 model 或无匹配的 functionCall，Gemini 会报 400 INVALID_ARGUMENT。
            for (var i = 0; i < mergedContents.Count; i++)
            {
                if (mergedContents[i] is not JsonObject current
                    || !string.Equals(current["role"]?.GetValue<string>(), "user", StringComparison.OrdinalIgnoreCase)
                    || current["parts"] is not JsonArray currentParts)
                {
                    continue;
                }

                var precedingCallsById = new Dictionary<string, string>(StringComparer.Ordinal);
                var precedingCallNames = new HashSet<string>(StringComparer.Ordinal);
                if (i > 0
                    && mergedContents[i - 1] is JsonObject preceding
                    && string.Equals(preceding["role"]?.GetValue<string>(), "model", StringComparison.OrdinalIgnoreCase)
                    && preceding["parts"] is JsonArray precedingParts)
                {
                    foreach (var pNode in precedingParts)
                    {
                        if (pNode is JsonObject p && p["functionCall"] is JsonObject fc)
                        {
                            var name = fc["name"]?.GetValue<string>();
                            if (!string.IsNullOrEmpty(name))
                            {
                                precedingCallNames.Add(name);
                                if (fc["id"]?.GetValue<string>() is { Length: > 0 } id)
                                {
                                    precedingCallsById[id] = name;
                                }
                            }
                        }
                    }
                }

                for (var p = 0; p < currentParts.Count; p++)
                {
                    if (currentParts[p] is JsonObject part && part["functionResponse"] is JsonObject fr)
                    {
                        var respId = fr["id"]?.GetValue<string>();
                        var respName = fr["name"]?.GetValue<string>() ?? "tool";

                        bool isMatched;
                        if (!string.IsNullOrEmpty(respId) && precedingCallsById.TryGetValue(respId, out var actualCallName))
                        {
                            // 修正名称与前一轮 functionCall 完全一致，避免上游 400（name mismatch）。
                            fr["name"] = actualCallName;
                            isMatched = true;
                        }
                        else
                        {
                            isMatched = precedingCallNames.Contains(respName);
                        }

                        if (!isMatched)
                        {
                            // 孤儿 functionResponse 降级为普通 text part，保留上下文内容同时避免 400。
                            var respContent = fr["response"]?["result"]?.GetValue<string>()
                                ?? fr["response"]?["output"]?.GetValue<string>()
                                ?? fr["response"]?.ToJsonString()
                                ?? string.Empty;

                            currentParts[p] = new JsonObject
                            {
                                ["text"] = $"[工具结果: {respName}]\n{respContent}"
                            };
                        }
                    }
                }
            }

            inner["contents"] = mergedContents;
        }
    }

    /// <summary>
    /// 把内层 GenerateContent 请求包成最终上游请求体（{model, project, request} 封套）。
    /// Antigravity 上游额外应用 CLI 封套字段（requestId/labels/sessionId/toolConfig/userAgent 等），
    /// 与 gcli2api wrap_cli_request 一致；非 Antigravity 的历史上游保持纯封套。
    /// </summary>
    public static string WrapGeminiUpstreamBody(JsonObject inner, string model, string? projectId, bool isAntigravity)
    {
        var upstreamModel = model;
        string? antigravityRequestId = null;
        if (isAntigravity)
        {
            // Antigravity 模型别名与废弃对齐（对齐 Google fetchAvailableModels / deprecatedModelIds）
            if (string.Equals(upstreamModel, "gemini-3.7-flash-high", StringComparison.OrdinalIgnoreCase)
                || string.Equals(upstreamModel, "gemini-3.7-flash", StringComparison.OrdinalIgnoreCase))
            {
                upstreamModel = "gemini-3.7-flash-tiered";
            }
            else if (string.Equals(upstreamModel, "gemini-3.1-pro-high", StringComparison.OrdinalIgnoreCase))
            {
                upstreamModel = "gemini-pro-agent";
            }

            // 指纹对齐（官方 CLI 抓包）：trajectoryId 同请求内与 labels/requestId 一致；
            // step 取用户轮数（≥1，逐轮递增的确定值）；托管账号路径由会话隔离服务覆写为会话稳定轨迹。
            var trajectoryId = Guid.NewGuid().ToString("D");
            var step = Math.Max(1, CountGeminiUserTurns(inner));
            ApplyAntigravityCliWrap(inner, upstreamModel, trajectoryId, step);
            antigravityRequestId = $"agent/{Guid.NewGuid():D}/{DateTimeOffset.UtcNow.ToUnixTimeMilliseconds()}/{trajectoryId}/{step}";
        }

        JsonObject payload;
        if (isAntigravity)
        {
            // 封套键序对齐官方抓包：project → requestId → model → userAgent → requestType → request。
            payload = new JsonObject();
            if (!string.IsNullOrWhiteSpace(projectId))
            {
                payload["project"] = projectId;
            }

            payload["requestId"] = antigravityRequestId;
            payload["model"] = upstreamModel;
            payload["userAgent"] = "antigravity";
            payload["requestType"] = upstreamModel.Contains("image", StringComparison.OrdinalIgnoreCase) ? "image_gen" : "agent";
            payload["request"] = inner;
        }
        else
        {
            payload = new JsonObject
            {
                ["model"] = upstreamModel,
                ["request"] = inner,
            };
            if (!string.IsNullOrWhiteSpace(projectId))
            {
                payload["project"] = projectId;
            }
        }

        return payload.ToJsonString();
    }

    /// <summary>
    /// 在内层请求上覆盖思考等级（用户受保护功能：思考等级强覆盖）。
    /// gemini-3 系列用 thinkingLevel 表达；2.5 系列用 thinkingBudget 表达。
    /// </summary>
    private static bool GeminiUsesThinkingLevel(string model) =>
        model.StartsWith("gemini-3", StringComparison.OrdinalIgnoreCase)
        || model.StartsWith("gemini-4", StringComparison.OrdinalIgnoreCase);

    public static void ApplyGeminiThinkingEffort(JsonObject inner, string effort, string model)
    {
        var normalized = effort.Trim().ToLowerInvariant();
        var config = inner["generationConfig"] as JsonObject ?? new JsonObject();
        inner["generationConfig"] = config;

        var baseModel = GetGeminiBaseModelName(model);
        if (GeminiUsesThinkingLevel(baseModel))
        {
            var level = normalized switch
            {
                "low" or "minimal" => "low",
                "medium" => baseModel.Contains("flash", StringComparison.OrdinalIgnoreCase) ? "medium" : null,
                _ => "high"
            };
            var thinking = new JsonObject { ["includeThoughts"] = level is not null };
            if (level is not null)
            {
                thinking["thinkingLevel"] = level;
            }

            config["thinkingConfig"] = thinking;
            return;
        }

        var budget = normalized switch
        {
            "minimal" => baseModel.Contains("flash", StringComparison.OrdinalIgnoreCase) ? 0 : 128,
            "low" => 1024,
            "medium" => 8192,
            "high" => 16000,
            "xhigh" => baseModel.Contains("flash", StringComparison.OrdinalIgnoreCase) ? 24576 : 32768,
            "max" => baseModel.Contains("flash", StringComparison.OrdinalIgnoreCase) ? 24576 : 32768,
            _ => 16000
        };
        config["thinkingConfig"] = new JsonObject
        {
            ["thinkingBudget"] = budget,
            ["includeThoughts"] = budget > 0
        };
    }

    /// <summary>
    /// 思考配置归一：gemini-3 系列不支持 thinkingBudget（转 thinkingLevel）；
    /// 思考模型确保 thinkingConfig 存在且 includeThoughts 有值（默认 true，对齐 gcli2api return_thoughts 默认开）。
    /// </summary>
    private static void NormalizeGeminiThinking(JsonObject inner, string model)
    {
        var baseModel = GetGeminiBaseModelName(model);
        var config = inner["generationConfig"] as JsonObject;
        var thinking = config?["thinkingConfig"] as JsonObject;

        if (thinking is not null && thinking["thinkingBudget"] is { } budgetNode && budgetNode.GetValueKind() == JsonValueKind.Number)
        {
            var budget = budgetNode.GetValue<int>();
            if (GeminiUsesThinkingLevel(baseModel))
            {
                // gemini-3：预算转等级（pro 不支持 medium，回落默认）。
                string? level = budget <= 0 ? null
                    : budget < 8192 ? "low"
                    : budget < 16000 ? (baseModel.Contains("flash", StringComparison.OrdinalIgnoreCase) ? "medium" : null)
                    : "high";
                thinking.Remove("thinkingBudget");
                if (level is not null)
                {
                    thinking["thinkingLevel"] = level;
                }

                thinking["includeThoughts"] = level is not null;
            }
            else if (!thinking.ContainsKey("includeThoughts"))
            {
                thinking["includeThoughts"] = budget > 0;
            }

            return;
        }

        var isThinkingModel = baseModel.Contains("think", StringComparison.OrdinalIgnoreCase)
            || baseModel.Contains("pro", StringComparison.OrdinalIgnoreCase);
        if (!isThinkingModel)
        {
            return;
        }

        config ??= new JsonObject();
        inner["generationConfig"] = config;
        thinking ??= new JsonObject();
        config["thinkingConfig"] = thinking;
        if (!thinking.ContainsKey("includeThoughts"))
        {
            thinking["includeThoughts"] = true;
        }
    }

    /// <summary>
    /// Antigravity CLI 封套（对齐 gcli2api wrap_cli_request + normalize_antigravity_request 的上游侧差异）：
    /// 移除 CLI 不发送的字段（safetySettings / stopSequences / presencePenalty / frequencyPenalty）、
    /// 注入 sessionId 与 labels、toolConfig 默认 VALIDATED、opus/sonnet 系列剥离末尾 model 消息（不支持预填充）。
    /// </summary>
    private static void ApplyAntigravityCliWrap(JsonObject inner, string model, string trajectoryId, int step)
    {
        inner.Remove("safetySettings");
        if (inner["generationConfig"] is JsonObject config)
        {
            // 指纹对齐（官方 CLI 抓包）：generationConfig 仅含 maxOutputTokens / thinkingConfig
            // （结构化输出的 responseMimeType/responseSchema 为功能字段，保留）。
            // 官方客户端不发采样参数；maxOutputTokens 恒为 262144。
            config.Remove("stopSequences");
            config.Remove("presencePenalty");
            config.Remove("frequencyPenalty");
            config.Remove("temperature");
            config.Remove("topP");
            config.Remove("topK");
            config.Remove("seed");
            config.Remove("candidateCount");
            config["maxOutputTokens"] = 262144;

            if (GeminiUsesThinkingLevel(GetGeminiBaseModelName(model)))
            {
                // Normalization/effort overrides already selected the supported level.
                // Never replace it with the old CLI-only -1 budget sentinel.
                NormalizeGeminiThinking(inner, model);
                if (config["thinkingConfig"] is JsonObject thinking)
                    thinking.Remove("thinkingBudget");
            }
            else if (config["thinkingConfig"] is JsonObject budgetThinking)
            {
                budgetThinking.Remove("thinkingLevel");
            }
        }

        // 指纹对齐：官方身份词占据 systemInstruction；客户端 system 降级前置到首条用户文本；
        // 用户文本以 <USER_REQUEST>/<ADDITIONAL_METADATA> 包装（官方抓包逐字格式）。
        ApplyAntigravityUserFraming(inner);

        // sessionId：复用已有值，否则用首条用户文本哈希生成（对齐 gcli2api；托管账号由会话隔离服务覆写）。
        var sessionId = inner["sessionId"]?.GetValue<string>();
        if (string.IsNullOrWhiteSpace(sessionId))
        {
            var firstUserText = ExtractFirstGeminiUserText(inner["contents"] as JsonArray);
            if (!string.IsNullOrEmpty(firstUserText))
            {
                var digest = SHA256.HashData(Encoding.UTF8.GetBytes(firstUserText));
                var value = System.Buffers.Binary.BinaryPrimitives.ReadInt64BigEndian(digest);
                sessionId = value.ToString(System.Globalization.CultureInfo.InvariantCulture);
            }
            else
            {
                sessionId = (Random.Shared.NextInt64(0, 9_000_000_000_000_000_000L)).ToString();
            }
        }

        inner["sessionId"] = sessionId;
        var usedClaude = model.Contains("claude", StringComparison.OrdinalIgnoreCase).ToString().ToLowerInvariant();
        var usedNonGemini = (!model.Contains("gemini", StringComparison.OrdinalIgnoreCase)).ToString().ToLowerInvariant();
        // labels 全量 9 键（键序对齐官方抓包字母序）。
        inner["labels"] = new JsonObject
        {
            ["cascade_id"] = trajectoryId,
            ["last_step_index"] = (step - 1).ToString(System.Globalization.CultureInfo.InvariantCulture),
            ["model_enum"] = MapAntigravityModelEnum(model),
            ["request_id"] = $"{trajectoryId}-{step - 1}",
            ["root_cascade_id"] = trajectoryId,
            ["trajectory_id"] = trajectoryId,
            ["used_claude"] = usedClaude,
            ["used_claude_conservative"] = usedClaude,
            ["used_non_gemini_model"] = usedNonGemini
        };

        // toolConfig：不再注入默认 functionCallingConfig（官方抓包未见该默认值；
        // 客户端显式 tool_choice 映射出的配置保留）。toolConfig 缺省时整体省略。
        if (inner["toolConfig"] is JsonObject toolConfig
            && toolConfig["functionCallingConfig"] is JsonObject functionConfig
            && !functionConfig.ContainsKey("mode"))
        {
            functionConfig["mode"] = "VALIDATED";
        }

        // 不支持预填充的模型：循环移除末尾 model 消息，保证以用户消息结尾。
        var lower = model.ToLowerInvariant();
        if (lower.Contains("opus") || lower.Contains("sonnet") || lower.Contains("gemini-3.6") || lower.Contains("gemini-3.7"))
        {
            if (inner["contents"] is JsonArray contents)
            {
                while (contents.Count > 0
                       && contents[^1] is JsonObject last
                       && string.Equals(last["role"]?.GetValue<string>(), "model", StringComparison.OrdinalIgnoreCase))
                {
                    contents.RemoveAt(contents.Count - 1);
                }
            }
        }
    }

    /// <summary>
    /// 官方用户轮次包装：systemInstruction 换为官方身份词（客户端 system 前置进首条用户文本），
    /// 每条用户文本 part 以 &lt;USER_REQUEST&gt;/&lt;ADDITIONAL_METADATA&gt; 包裹（对齐官方 CLI 抓包格式）。
    /// </summary>
    private static void ApplyAntigravityUserFraming(JsonObject inner)
    {
        var clientSystem = ExtractGeminiSystemText(inner["systemInstruction"] as JsonObject);
        inner["systemInstruction"] = new JsonObject
        {
            ["parts"] = new JsonArray(new JsonObject { ["text"] = AntigravityOfficialSystemInstruction })
        };

        var metadata = $"\n<ADDITIONAL_METADATA>\nThe current local time is: {DateTimeOffset.Now:yyyy-MM-ddTHH:mm:sszzz}.\n</ADDITIONAL_METADATA>";
        var firstUserTextSeen = false;
        if (inner["contents"] is JsonArray contents)
        {
            foreach (var contentNode in contents)
            {
                if (contentNode is not JsonObject content
                    || content["parts"] is not JsonArray parts
                    || !string.Equals(content["role"]?.GetValue<string>(), "user", StringComparison.OrdinalIgnoreCase))
                {
                    continue;
                }

                foreach (var partNode in parts)
                {
                    if (partNode is not JsonObject part
                        || part["thought"]?.GetValueKind() == JsonValueKind.True
                        || part["text"] is not JsonValue textValue
                        || textValue.GetValueKind() != JsonValueKind.String)
                    {
                        continue;
                    }

                    var text = textValue.GetValue<string>();
                    if (text.Length == 0)
                    {
                        continue;
                    }

                    var prefix = !firstUserTextSeen && !string.IsNullOrEmpty(clientSystem)
                        ? clientSystem + "\n\n"
                        : null;
                    part["text"] = $"{prefix}<USER_REQUEST>\n{text}\n</USER_REQUEST>{metadata}";
                    firstUserTextSeen = true;
                }
            }
        }
    }

    private static string? ExtractGeminiSystemText(JsonObject? systemInstruction)
    {
        if (systemInstruction?["parts"] is not JsonArray parts)
        {
            return null;
        }

        var builder = new StringBuilder();
        foreach (var partNode in parts)
        {
            if (partNode is JsonObject part
                && part["text"] is JsonValue text
                && text.GetValueKind() == JsonValueKind.String)
            {
                if (builder.Length > 0)
                {
                    builder.Append('\n');
                }

                builder.Append(text.GetValue<string>());
            }
        }

        return builder.Length > 0 ? builder.ToString() : null;
    }

    private static int CountGeminiUserTurns(JsonObject inner)
    {
        var count = 0;
        if (inner["contents"] is JsonArray contents)
        {
            foreach (var contentNode in contents)
            {
                if (contentNode is JsonObject content
                    && string.Equals(content["role"]?.GetValue<string>(), "user", StringComparison.OrdinalIgnoreCase))
                {
                    count++;
                }
            }
        }

        return count;
    }

    /// <summary>
    /// 剥离模型名的思考/搜索后缀，得到上游真实模型名（对齐 gcli2api get_base_model_name）。
    /// </summary>
    public static string GetGeminiBaseModelName(string modelName)
    {
        var suffixes = new[]
        {
            "-maxthinking", "-nothinking", "-minimal", "-medium", "-search", "-think", "-high", "-max", "-low"
        };
        var result = modelName;
        bool changed;
        do
        {
            changed = false;
            foreach (var suffix in suffixes)
            {
                if (result.EndsWith(suffix, StringComparison.OrdinalIgnoreCase))
                {
                    result = result[..^suffix.Length];
                    changed = true;
                }
            }
        }
        while (changed);

        return result;
    }

    private static string? ExtractFirstGeminiUserText(JsonArray? contents)
    {
        if (contents is null)
        {
            return null;
        }

        foreach (var content in contents)
        {
            if (content is not JsonObject item
                || !string.Equals(item["role"]?.GetValue<string>(), "user", StringComparison.OrdinalIgnoreCase)
                || item["parts"] is not JsonArray parts)
            {
                continue;
            }

            foreach (var partNode in parts)
            {
                if (partNode is JsonObject part
                    && part["text"]?.GetValue<string>() is { Length: > 0 } text)
                {
                    return text;
                }
            }
        }

        return null;
    }

    private static bool HasGeminiPartValue(JsonObject part)
    {
        foreach (var (key, value) in part)
        {
            if (string.Equals(key, "thought", StringComparison.Ordinal))
            {
                continue;
            }

            if (value is null)
            {
                continue;
            }

            if (value.GetValueKind() == JsonValueKind.String)
            {
                if (!string.IsNullOrEmpty(value.GetValue<string>()))
                {
                    return true;
                }
            }
            else if (value.GetValueKind() is JsonValueKind.Object or JsonValueKind.Array)
            {
                return true;
            }
            else
            {
                return true;
            }
        }

        return false;
    }

    // —— Anthropic → Gemini：messages / system / tools / tool_choice / generationConfig ——

    private static JsonArray ConvertAnthropicMessagesToGeminiContents(JsonArray? messages)
    {
        var contents = new JsonArray();

        // 第一遍：tool_use_id → 工具名映射（tool_result 可能不带 name）。
        var toolNamesById = new Dictionary<string, string>(StringComparer.Ordinal);
        if (messages is not null)
        {
            foreach (var messageNode in messages)
            {
                if (messageNode?["content"] is not JsonArray blocks)
                {
                    continue;
                }

                foreach (var blockNode in blocks)
                {
                    if (blockNode is JsonObject block
                        && string.Equals(block["type"]?.GetValue<string>(), "tool_use", StringComparison.OrdinalIgnoreCase)
                        && block["id"]?.GetValue<string>() is { Length: > 0 } id
                        && block["name"]?.GetValue<string>() is { Length: > 0 } name)
                    {
                        toolNamesById[id] = name;
                    }
                }
            }
        }

        if (messages is null)
        {
            return contents;
        }

        foreach (var messageNode in messages)
        {
            if (messageNode is not JsonObject message)
            {
                continue;
            }

            var role = message["role"]?.GetValue<string>();
            if (string.Equals(role, "system", StringComparison.OrdinalIgnoreCase))
            {
                continue;
            }

            var geminiRole = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase)
                || string.Equals(role, "model", StringComparison.OrdinalIgnoreCase)
                ? "model"
                : "user";

            var parts = new JsonArray();
            var content = message["content"];
            if (content is JsonArray blocks)
            {
                foreach (var blockNode in blocks)
                {
                    if (blockNode is not JsonObject block)
                    {
                        if (blockNode?.GetValueKind() == JsonValueKind.String
                            && !string.IsNullOrWhiteSpace(blockNode.GetValue<string>()))
                        {
                            parts.Add(new JsonObject { ["text"] = blockNode.GetValue<string>() });
                        }
                        continue;
                    }

                    var blockType = block["type"]?.GetValue<string>();
                    if (string.Equals(blockType, "thinking", StringComparison.OrdinalIgnoreCase)
                        || string.Equals(blockType, "redacted_thinking", StringComparison.OrdinalIgnoreCase))
                    {
                        // 客户端回传的 thinking 块（含签名）不送回 Google，中转/换号后极易 Corrupted thought signature。
                        continue;
                    }

                    if (string.Equals(blockType, "text", StringComparison.OrdinalIgnoreCase))
                    {
                        var text = block["text"]?.GetValue<string>();
                        if (!string.IsNullOrWhiteSpace(text))
                        {
                            parts.Add(new JsonObject { ["text"] = text });
                        }
                    }
                    else if (string.Equals(blockType, "image", StringComparison.OrdinalIgnoreCase))
                    {
                        var source = block["source"] as JsonObject;
                        if (source is not null
                            && string.Equals(source["type"]?.GetValue<string>(), "base64", StringComparison.OrdinalIgnoreCase)
                            && !string.IsNullOrWhiteSpace(source["data"]?.ToString()))
                        {
                            parts.Add(new JsonObject
                            {
                                ["inlineData"] = new JsonObject
                                {
                                    ["mimeType"] = source["media_type"]?.GetValue<string>() ?? "image/png",
                                    ["data"] = source["data"]?.GetValue<string>() ?? string.Empty
                                }
                            });
                        }
                        else throw new ProtocolConversionException("Gemini requires inline image data for this bridge.");
                    }
                    else if (string.Equals(blockType, "document", StringComparison.OrdinalIgnoreCase))
                        throw new ProtocolConversionException("Anthropic document cannot be converted to Gemini safely.");
                    else if (string.Equals(blockType, "tool_use", StringComparison.OrdinalIgnoreCase))
                    {
                        var functionCall = new JsonObject
                        {
                            ["name"] = block["name"]?.GetValue<string>(),
                            ["args"] = block["input"]?.DeepClone() ?? new JsonObject()
                        };
                        var id = block["id"]?.GetValue<string>();
                        if (!string.IsNullOrEmpty(id))
                        {
                            functionCall["id"] = id;
                        }

                        parts.Add(new JsonObject
                        {
                            ["functionCall"] = functionCall,
                            // 官方跳过校验占位符：真实签名经客户端往返后不可信。
                            ["thoughtSignature"] = SkipThoughtSignatureValidator
                        });
                    }
                    else if (string.Equals(blockType, "tool_result", StringComparison.OrdinalIgnoreCase))
                    {
                        var output = ExtractAnthropicToolResultOutput(block["content"]);
                        if (block["is_error"]?.GetValue<bool>() == true) output = "[Tool execution error]\n" + output;
                        var toolUseId = block["tool_use_id"]?.GetValue<string>() ?? string.Empty;
                        var functionName = toolNamesById.TryGetValue(toolUseId, out var resolved)
                            ? resolved
                            : "unknown_function";
                        var functionResponse = new JsonObject
                        {
                            ["name"] = functionName,
                            ["response"] = new JsonObject { ["output"] = output }
                        };
                        if (!string.IsNullOrEmpty(toolUseId))
                        {
                            functionResponse["id"] = toolUseId;
                        }

                        parts.Add(new JsonObject { ["functionResponse"] = functionResponse });
                    }
                }
            }
            else if (content?.GetValueKind() == JsonValueKind.String)
            {
                var text = content.GetValue<string>();
                if (!string.IsNullOrWhiteSpace(text))
                {
                    parts.Add(new JsonObject { ["text"] = text });
                }
            }

            if (parts.Count == 0)
            {
                continue;
            }

            contents.Add(new JsonObject { ["role"] = geminiRole, ["parts"] = parts });
        }

        return contents;
    }

    /// <summary>
    /// 重排 tool 消息满足上游约束：每个 functionCall 独立成 model 轮，紧随其对应的 functionResponse 作为 user 轮。
    /// </summary>
    private static JsonArray ReorganizeGeminiToolMessages(JsonArray contents)
    {
        var responsesById = new Dictionary<string, JsonObject>();
        foreach (var contentNode in contents)
        {
            if (contentNode?["parts"] is not JsonArray parts)
            {
                continue;
            }

            foreach (var partNode in parts)
            {
                if (partNode is JsonObject part
                    && part["functionResponse"] is JsonObject response
                    && response["id"]?.GetValue<string>() is { Length: > 0 } id)
                {
                    if (!responsesById.TryAdd(id, part))
                        throw new ProtocolConversionException("Gemini bridge received duplicate tool results.");
                }
            }
        }

        var flattened = new List<(string Role, JsonObject Part)>();
        foreach (var contentNode in contents)
        {
            if (contentNode is not JsonObject content || content["parts"] is not JsonArray parts)
            {
                continue;
            }

            var role = content["role"]?.GetValue<string>() ?? "user";
            foreach (var partNode in parts)
            {
                if (partNode is JsonObject part)
                {
                    flattened.Add((role, part));
                }
            }
        }

        var result = new JsonArray();
        var matchedResponses = new HashSet<string>(StringComparer.Ordinal);
        foreach (var (role, part) in flattened)
        {
            if (part.ContainsKey("functionResponse"))
            {
                continue;
            }

            if (part.ContainsKey("functionCall"))
            {
                result.Add(new JsonObject { ["role"] = "model", ["parts"] = new JsonArray(part.DeepClone()) });
                var id = part["functionCall"]?["id"]?.GetValue<string>();
                if (!string.IsNullOrEmpty(id) && responsesById.TryGetValue(id!, out var response))
                {
                    if (!matchedResponses.Add(id!)) throw new ProtocolConversionException("Gemini bridge received duplicate tool calls.");
                    result.Add(new JsonObject { ["role"] = "user", ["parts"] = new JsonArray(response.DeepClone()) });
                }

                continue;
            }

            result.Add(new JsonObject { ["role"] = role, ["parts"] = new JsonArray(part.DeepClone()) });
        }

        if (flattened.Count(x => x.Part.ContainsKey("functionResponse")) != matchedResponses.Count)
            throw new ProtocolConversionException("Gemini bridge cannot safely pair all tool results.");
        return result;
    }

    private static JsonObject? BuildGeminiSystemInstructionFromAnthropic(JsonNode? system)
    {
        var parts = new JsonArray();
        if (system is JsonArray blocks)
        {
            foreach (var blockNode in blocks)
            {
                if (blockNode is JsonObject block
                    && string.Equals(block["type"]?.GetValue<string>(), "text", StringComparison.OrdinalIgnoreCase)
                    && block["text"]?.GetValue<string>() is { Length: > 0 } text)
                {
                    parts.Add(new JsonObject { ["text"] = text });
                }
            }
        }
        else if (system?.GetValueKind() == JsonValueKind.String && system.GetValue<string>() is { Length: > 0 } text)
        {
            parts.Add(new JsonObject { ["text"] = text });
        }

        return parts.Count > 0 ? new JsonObject { ["parts"] = parts } : null;
    }

    private static JsonObject BuildGeminiGenerationConfigFromAnthropic(JsonObject anthropic)
    {
        // 与 gcli2api build_generation_config 一致：默认温度 0.4、candidateCount 1、内置默认停止序列。
        var config = new JsonObject
        {
            ["topP"] = 1,
            ["candidateCount"] = 1,
            ["temperature"] = 0.4
        };

        if (anthropic["temperature"] is { } temperature)
        {
            config["temperature"] = temperature.DeepClone();
        }

        if (anthropic["top_p"] is { } topP)
        {
            config["topP"] = topP.DeepClone();
        }

        if (anthropic["top_k"] is { } topK)
        {
            config["topK"] = topK.DeepClone();
        }

        if (anthropic["max_tokens"] is { } maxTokens)
        {
            config["maxOutputTokens"] = maxTokens.DeepClone();
        }

        if (anthropic["thinking"] is JsonObject thinking)
        {
            var thinkingType = thinking["type"]?.GetValue<string>();
            if (string.Equals(thinkingType, "enabled", StringComparison.OrdinalIgnoreCase))
            {
                config["thinkingConfig"] = new JsonObject
                {
                    // 无 budget 时给较大默认值（对齐 gcli2api 计划模式默认 48000）。
                    ["thinkingBudget"] = thinking["budget_tokens"]?.DeepClone() ?? 48000,
                    ["includeThoughts"] = true
                };
            }
            else if (string.Equals(thinkingType, "disabled", StringComparison.OrdinalIgnoreCase))
            {
                config["thinkingConfig"] = new JsonObject { ["includeThoughts"] = false };
            }
        }

        // plan 模式（thinking enabled 且无自定义停止序列）清空默认停止序列，避免计划生成过早截断。
        var hasThinking = anthropic["thinking"] is JsonObject t
            && string.Equals(t["type"]?.GetValue<string>(), "enabled", StringComparison.OrdinalIgnoreCase);
        if (anthropic["stop_sequences"] is JsonArray stopSequences && stopSequences.Count > 0)
        {
            var merged = new JsonArray();
            foreach (var legacy in DefaultGeminiStopSequences)
            {
                merged.Add(legacy);
            }

            foreach (var stop in stopSequences)
            {
                if (stop?.GetValueKind() == JsonValueKind.String)
                {
                    merged.Add(stop.GetValue<string>());
                }
            }

            config["stopSequences"] = merged;
        }
        else if (hasThinking)
        {
            config["stopSequences"] = new JsonArray();
        }
        else
        {
            var defaults = new JsonArray();
            foreach (var legacy in DefaultGeminiStopSequences)
            {
                defaults.Add(legacy);
            }

            config["stopSequences"] = defaults;
        }

        // claude-code 新版思考强度字段：output_config.effort → thinkingConfig 预算（未显式 thinking 时兜底）。
        if (config["thinkingConfig"] is null
            && anthropic["output_config"] is JsonObject outputConfig
            && outputConfig["effort"]?.GetValue<string>() is { Length: > 0 } effort)
        {
            config["thinkingConfig"] = new JsonObject
            {
                ["thinkingBudget"] = effort.Trim().ToLowerInvariant() switch
                {
                    "low" => 1024,
                    "medium" => 8192,
                    "high" => 16000,
                    _ => 32768
                },
                ["includeThoughts"] = true
            };
        }

        return config;
    }

    private static readonly string[] DefaultGeminiStopSequences =
    [
        "<|user|>",
        "<|bot|>",
        "<|context_request|>",
        "<|endoftext|>",
        "<|end_of_turn|>"
    ];

    private static JsonArray? ConvertAnthropicToolsToGemini(JsonArray? tools)
    {
        if (tools is null || tools.Count == 0)
        {
            return null;
        }

        var declarations = new JsonArray();
        foreach (var toolNode in tools)
        {
            if (toolNode is not JsonObject tool)
            {
                continue;
            }

            if (tool["type"]?.ToString() is { Length: > 0 } toolType && toolType != "custom")
                throw new ProtocolConversionException($"Anthropic built-in tool '{toolType}' cannot be executed by the Gemini bridge.");
            var name = tool["name"]?.GetValue<string>() ?? "nameless_function";
            var declaration = new JsonObject
            {
                ["name"] = name,
                ["description"] = tool["description"]?.GetValue<string>() ?? string.Empty,
            };

            if (tool["input_schema"] is JsonObject schema)
            {
                var cleanedSchema = CleanJsonSchemaForGemini(schema.DeepClone(), schema);
                declaration["parameters"] = cleanedSchema;
            }

            declarations.Add(declaration);
        }

        if (declarations.Count == 0)
        {
            return null;
        }

        return new JsonArray(new JsonObject { ["functionDeclarations"] = declarations });
    }

    private static JsonObject? ConvertAnthropicToolChoiceToGemini(JsonNode? toolChoice)
    {
        if (toolChoice is not JsonObject choice)
        {
            return null;
        }

        var choiceType = choice["type"]?.GetValue<string>();
        if (string.Equals(choiceType, "auto", StringComparison.OrdinalIgnoreCase))
        {
            return new JsonObject { ["functionCallingConfig"] = new JsonObject { ["mode"] = "AUTO" } };
        }

        if (string.Equals(choiceType, "none", StringComparison.OrdinalIgnoreCase))
            return new JsonObject { ["functionCallingConfig"] = new JsonObject { ["mode"] = "NONE" } };

        if (string.Equals(choiceType, "any", StringComparison.OrdinalIgnoreCase))
        {
            return new JsonObject { ["functionCallingConfig"] = new JsonObject { ["mode"] = "ANY" } };
        }

        if (string.Equals(choiceType, "tool", StringComparison.OrdinalIgnoreCase)
            && choice["name"]?.GetValue<string>() is { Length: > 0 } name)
        {
            return new JsonObject
            {
                ["functionCallingConfig"] = new JsonObject
                {
                    ["mode"] = "ANY",
                    ["allowedFunctionNames"] = new JsonArray(name)
                }
            };
        }

        return null;
    }

    private static string ExtractAnthropicToolResultOutput(JsonNode? content)
    {
        if (content is JsonArray blocks)
        {
            if (blocks.Count == 0)
            {
                return string.Empty;
            }

            var texts = new List<string>();
            foreach (var node in blocks)
            {
                if (node is not JsonObject item || item["type"]?.ToString() != "text")
                    throw new ProtocolConversionException("Non-text tool result cannot be converted to Gemini safely.");
                texts.Add(item["text"]?.ToString() ?? string.Empty);
            }
            return string.Join("\n", texts);
        }

        if (content is null)
        {
            return string.Empty;
        }

        return content.GetValueKind() == JsonValueKind.String ? content.GetValue<string>() : content.ToJsonString();
    }

    // —— OpenAI → Gemini：messages / system / tools / tool_choice / generationConfig ——

    private static JsonArray ConvertOpenAiMessagesToGeminiContents(JsonArray? messages)
    {
        var contents = new JsonArray();
        if (messages is null)
        {
            return contents;
        }

        // tool_call_id → (name, id) 映射（tool 消息可能不带 name）。
        var toolCallsById = new Dictionary<string, (string Name, string Id)>(StringComparer.Ordinal);
        foreach (var messageNode in messages)
        {
            if (messageNode?["tool_calls"] is not JsonArray toolCalls)
            {
                continue;
            }

            foreach (var callNode in toolCalls)
            {
                if (callNode?["id"]?.GetValue<string>() is { Length: > 0 } id
                    && callNode["function"]?["name"]?.GetValue<string>() is { Length: > 0 } name)
                {
                    toolCallsById[id] = (name, id);
                }
            }
        }

        var pendingToolParts = new JsonArray();
        foreach (var messageNode in messages)
        {
            if (messageNode is not JsonObject message)
            {
                continue;
            }

            var role = message["role"]?.GetValue<string>() ?? "user";
            // system 与 developer 都是系统级指令（OpenAI 新命名），统一进 systemInstruction，不落入 contents。
            if (string.Equals(role, "system", StringComparison.OrdinalIgnoreCase)
                || string.Equals(role, "developer", StringComparison.OrdinalIgnoreCase))
            {
                continue;
            }

            if (string.Equals(role, "tool", StringComparison.OrdinalIgnoreCase))
            {
                var toolCallId = message["tool_call_id"]?.GetValue<string>() ?? string.Empty;
                string? functionName = null;
                if (toolCallsById.TryGetValue(toolCallId, out var mapped))
                {
                    functionName = mapped.Name;
                }
                functionName ??= message["name"]?.GetValue<string>() ?? "unknown_function";

                JsonObject responseData;
                var content = message["content"];
                if (content?.GetValueKind() == JsonValueKind.String)
                {
                    try
                    {
                        responseData = JsonNode.Parse(content.GetValue<string>()) as JsonObject ?? new JsonObject { ["result"] = content.GetValue<string>() };
                    }
                    catch
                    {
                        responseData = new JsonObject { ["result"] = content.GetValue<string>() };
                    }
                }
                else if (content is JsonObject contentObject)
                {
                    responseData = contentObject;
                }
                else
                {
                    responseData = new JsonObject { ["result"] = content?.ToJsonString() ?? string.Empty };
                }

                var functionResponse = new JsonObject
                {
                    ["name"] = functionName,
                    ["response"] = responseData.DeepClone()
                };
                if (!string.IsNullOrEmpty(toolCallId))
                {
                    functionResponse["id"] = toolCallId;
                }

                pendingToolParts.Add(new JsonObject { ["functionResponse"] = functionResponse });
                continue;
            }

            if (pendingToolParts.Count > 0)
            {
                // 非工具消息前先 flush 累积的 functionResponse parts（Gemini 要求连续 user 轮聚合）。
                contents.Add(new JsonObject { ["role"] = "user", ["parts"] = pendingToolParts });
                pendingToolParts = new JsonArray();
            }

            var geminiRole = string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase) ? "model" : "user";
            var parts = new JsonArray();

            if (message["tool_calls"] is JsonArray calls)
            {
                AppendOpenAiTextParts(parts, message["content"]);
                foreach (var callNode in calls)
                {
                    if (callNode?["function"] is not JsonObject function)
                    {
                        continue;
                    }

                    var functionName = function["name"]?.GetValue<string>();
                    if (string.IsNullOrEmpty(functionName))
                    {
                        continue;
                    }

                    JsonObject? args = null;
                    var argumentsNode = function["arguments"];
                    if (argumentsNode?.GetValueKind() == JsonValueKind.String
                        && argumentsNode.GetValue<string>() is { } argumentsJson)
                    {
                        try
                        {
                            args = JsonNode.Parse(argumentsJson) as JsonObject;
                        }
                        catch (JsonException)
                        {
                            throw new ProtocolConversionException("Chat tool arguments contain invalid JSON and cannot be converted to Gemini.");
                        }
                        if (args is null)
                            throw new ProtocolConversionException("Chat tool arguments must be a JSON object for Gemini.");
                    }
                    else if (function["arguments"] is JsonObject argsObject)
                    {
                        args = (JsonObject)argsObject.DeepClone();
                    }
                    else if (argumentsNode is not null)
                    {
                        throw new ProtocolConversionException("Chat tool arguments must be a JSON object for Gemini.");
                    }

                    var functionCall = new JsonObject
                    {
                        ["name"] = functionName,
                        ["args"] = args ?? new JsonObject()
                    };
                    var id = callNode["id"]?.GetValue<string>();
                    if (!string.IsNullOrEmpty(id))
                    {
                        functionCall["id"] = id;
                    }

                    parts.Add(new JsonObject
                    {
                        ["functionCall"] = functionCall,
                        ["thoughtSignature"] = SkipThoughtSignatureValidator
                    });
                }
            }
            else if (message["content"] is { } content)
            {
                AppendOpenAiTextParts(parts, content);
            }

            if (parts.Count > 0)
            {
                contents.Add(new JsonObject { ["role"] = geminiRole, ["parts"] = parts });
            }
        }

        if (pendingToolParts.Count > 0)
        {
            contents.Add(new JsonObject { ["role"] = "user", ["parts"] = pendingToolParts });
        }

        return contents;
    }

    private static void AppendOpenAiTextParts(JsonArray parts, JsonNode? content)
    {
        if (content is null)
        {
            return;
        }

        if (content.GetValueKind() == JsonValueKind.String)
        {
            var text = content.GetValue<string>();
            if (!string.IsNullOrEmpty(text))
            {
                parts.Add(new JsonObject { ["text"] = text });
            }

            return;
        }

        if (content is JsonArray blocks)
        {
            foreach (var blockNode in blocks)
            {
                if (blockNode is not JsonObject block)
                    throw new ProtocolConversionException("Chat content block cannot be converted to Gemini safely.");

                var blockType = block["type"]?.GetValue<string>();
                if (string.Equals(blockType, "text", StringComparison.OrdinalIgnoreCase)
                    && block["text"]?.GetValue<string>() is { Length: > 0 } text)
                {
                    parts.Add(new JsonObject { ["text"] = text });
                }
                else if (string.Equals(blockType, "image_url", StringComparison.OrdinalIgnoreCase))
                {
                    // data:image/png;base64,xxx → inlineData。
                    var url = block["image_url"]?["url"]?.GetValue<string>();
                    if (url?.StartsWith("data:", StringComparison.OrdinalIgnoreCase) == true)
                    {
                        var metaSeparator = url.IndexOf(',', StringComparison.Ordinal);
                        if (metaSeparator <= 5 || metaSeparator == url.Length - 1 || !url[..metaSeparator].EndsWith(";base64", StringComparison.OrdinalIgnoreCase))
                            throw new ProtocolConversionException("Chat image data URL must contain base64 data.");
                        if (metaSeparator > 5 && metaSeparator < url.Length - 1)
                        {
                            var meta = url[5..metaSeparator];
                            var mime = meta.Contains(';') ? meta[..meta.IndexOf(';')] : meta;
                            parts.Add(new JsonObject
                            {
                                ["inlineData"] = new JsonObject
                                {
                                    ["mimeType"] = mime,
                                    ["data"] = url[(metaSeparator + 1)..]
                                }
                            });
                        }
                    }
                    else throw new ProtocolConversionException("Gemini requires inline image data for this bridge.");
                }
                else if (!string.Equals(blockType, "text", StringComparison.OrdinalIgnoreCase))
                    throw new ProtocolConversionException("Chat content block cannot be converted to Gemini safely.");
            }
        }
        else if (content is JsonObject { } contentObject && contentObject["text"]?.GetValue<string>() is { Length: > 0 } objectText)
        {
            parts.Add(new JsonObject { ["text"] = objectText });
        }
    }

    private static JsonObject? BuildGeminiSystemInstructionFromOpenAi(JsonArray? messages)
    {
        var parts = new JsonArray();
        if (messages is not null)
        {
            foreach (var messageNode in messages)
            {
                // developer 是 OpenAI 对 system 的正式更名：与 system 同级进入 systemInstruction，保留消息顺序。
                if (messageNode is JsonObject message
                    && (string.Equals(message["role"]?.GetValue<string>(), "system", StringComparison.OrdinalIgnoreCase)
                        || string.Equals(message["role"]?.GetValue<string>(), "developer", StringComparison.OrdinalIgnoreCase)))
                {
                    AppendOpenAiTextParts(parts, message["content"]);
                }
            }
        }

        return parts.Count > 0 ? new JsonObject { ["parts"] = parts } : null;
    }

    private static JsonObject BuildGeminiGenerationConfigFromOpenAi(JsonObject openAi)
    {
        var config = new JsonObject();
        if (openAi["temperature"] is { } temperature)
        {
            config["temperature"] = temperature.DeepClone();
        }

        if (openAi["top_p"] is { } topP)
        {
            config["topP"] = topP.DeepClone();
        }

        if (openAi["top_k"] is { } topK)
        {
            config["topK"] = topK.DeepClone();
        }

        var maxOutputTokens = openAi["max_completion_tokens"] ?? openAi["max_tokens"];
        if (maxOutputTokens is not null)
        {
            config["maxOutputTokens"] = maxOutputTokens.DeepClone();
        }

        if (openAi["stop"] is { } stop)
        {
            if (stop.GetValueKind() == JsonValueKind.String)
            {
                config["stopSequences"] = new JsonArray(stop.GetValue<string>());
            }
            else if (stop is JsonArray stopArray)
            {
                config["stopSequences"] = stopArray.DeepClone();
            }
        }

        if (openAi["frequency_penalty"] is { } frequencyPenalty)
        {
            config["frequencyPenalty"] = frequencyPenalty.DeepClone();
        }

        if (openAi["presence_penalty"] is { } presencePenalty)
        {
            config["presencePenalty"] = presencePenalty.DeepClone();
        }

        if (openAi["seed"] is { } seed)
        {
            config["seed"] = seed.DeepClone();
        }

        // OpenAI reasoning_effort → thinkingConfig（effort 语义与 Anthropic 覆盖一致）。
        if (openAi["reasoning_effort"]?.GetValue<string>() is { Length: > 0 } effort)
        {
            config["thinkingConfig"] = new JsonObject
            {
                ["thinkingBudget"] = effort.Trim().ToLowerInvariant() switch
                {
                    "low" or "minimal" => 1024,
                    "medium" => 8192,
                    "high" => 16000,
                    _ => 32768
                },
                ["includeThoughts"] = true
            };
        }

        return config;
    }

    private static JsonArray? ConvertOpenAiToolsToGemini(JsonArray? tools)
    {
        if (tools is null || tools.Count == 0)
        {
            return null;
        }

        var declarations = new JsonArray();
        foreach (var toolNode in tools)
        {
            // 防御：type/name/description 可能非标量，GetValueKind 守卫避免 InvalidOperationException。
            if (toolNode is not JsonObject tool
                || tool["type"]?.GetValueKind() != JsonValueKind.String
                || !string.Equals(tool["type"]!.GetValue<string>(), "function", StringComparison.OrdinalIgnoreCase)
                || tool["function"] is not JsonObject function
                || function["name"]?.GetValueKind() != JsonValueKind.String
                || function["name"]!.GetValue<string>() is not { Length: > 0 } name)
            {
                throw new ProtocolConversionException("Only valid function tools can be converted to Gemini.");
            }

            var description = function["description"]?.GetValueKind() == JsonValueKind.String
                ? function["description"]!.GetValue<string>()
                : string.Empty;

            var declaration = new JsonObject
            {
                ["name"] = name,
                ["description"] = description,
            };

            if (function["strict"]?.GetValue<bool>() == true)
                throw new ProtocolConversionException("Strict function tools cannot be guaranteed by the Gemini bridge.");
            if (function["parameters"] is JsonObject schema)
            {
                var cleanedSchema = CleanJsonSchemaForGemini(schema.DeepClone(), schema);
                declaration["parameters"] = cleanedSchema;
            }

            declarations.Add(declaration);
        }

        if (declarations.Count == 0)
        {
            return null;
        }

        return new JsonArray(new JsonObject { ["functionDeclarations"] = declarations });
    }

    private static JsonObject? ConvertOpenAiToolChoiceToGemini(JsonNode? toolChoice)
    {
        if (toolChoice?.GetValueKind() == JsonValueKind.String)
        {
            return toolChoice.GetValue<string>() switch
            {
                "auto" => new JsonObject { ["functionCallingConfig"] = new JsonObject { ["mode"] = "AUTO" } },
                "required" => new JsonObject { ["functionCallingConfig"] = new JsonObject { ["mode"] = "ANY" } },
                "none" => new JsonObject { ["functionCallingConfig"] = new JsonObject { ["mode"] = "NONE" } },
                _ => null
            };
        }

        if (toolChoice is JsonObject choice
            && choice["function"]?["name"]?.GetValue<string>() is { Length: > 0 } name)
        {
            return new JsonObject
            {
                ["functionCallingConfig"] = new JsonObject
                {
                    ["mode"] = "ANY",
                    ["allowedFunctionNames"] = new JsonArray(name)
                }
            };
        }

        return null;
    }

    /// <summary>
    /// 清理工具参数 JSON Schema 以适配 Code Assist 的 parametersJsonSchema：
    /// 解析 $ref（递归，含 ~0/~1 转义）、拍平 allOf、移除不支持字段、type 数组取首个非 null、
    /// nullable/校验信息并入 description（对齐 gcli2api clean_json_schema + _clean_parameters_json_schema）。
    /// </summary>
    private static JsonObject CleanJsonSchemaForGemini(JsonNode? node, JsonObject root)
        => CleanJsonSchemaForGemini(node, root, new HashSet<string>(StringComparer.Ordinal), 0, new[] { 0 });

    private static JsonObject CleanJsonSchemaForGemini(JsonNode? node, JsonObject root, HashSet<string> activeRefs, int depth, int[] visited)
    {
        if (depth > 64 || ++visited[0] > 10000)
            throw new ProtocolConversionException("Gemini schema exceeds safe expansion limits.");
        var result = new JsonObject();
        if (node is not JsonObject schema)
        {
            return result;
        }

        // $ref 解析：取被引用对象，保留本地 description/default 覆盖。
        // 防御：$ref/ref 可能是非标量（嵌套对象等），GetValueKind 守卫避免 InvalidOperationException。
        JsonObject effective = schema;
        var refName = (schema["$ref"]?.GetValueKind() == JsonValueKind.String ? schema["$ref"]!.GetValue<string>() : null)
            ?? (schema["ref"]?.GetValueKind() == JsonValueKind.String ? schema["ref"]!.GetValue<string>() : null);
        if (refName == "#")
            throw new ProtocolConversionException("Gemini schema contains a recursive reference.");
        if (refName is not null && !refName.StartsWith("#/", StringComparison.Ordinal))
            throw new ProtocolConversionException("Gemini schema contains an unsupported reference.");
        if (refName?.StartsWith("#/", StringComparison.Ordinal) == true)
        {
            // JSON Schema permits validation keywords alongside $ref. Dropping them
            // silently broadens the accepted arguments; only annotations are safe to ignore.
            if (schema.Any(pair => pair.Key is not ("$ref" or "ref" or "title" or "description" or "$comment" or "default" or "examples" or "example" or "$defs" or "definitions")))
                throw new ProtocolConversionException("Gemini schema reference has additional constraints that cannot be converted safely.");
            if (!activeRefs.Add(refName))
                throw new ProtocolConversionException("Gemini schema contains a recursive reference.");
            var resolved = ResolveSchemaRef(root, refName);
            if (resolved is null) throw new ProtocolConversionException("Gemini schema contains an unresolved reference.");
            // A reference-to-reference must be traversed while its ancestors remain active,
            // otherwise mutual cycles collapse to an empty schema.
            if (resolved.ContainsKey("$ref") || resolved.ContainsKey("ref"))
            {
                var chained = CleanJsonSchemaForGemini(resolved, root, activeRefs, depth + 1, visited);
                activeRefs.Remove(refName);
                return chained;
            }
            effective = resolved;
        }

        // Flatten only the representable object intersection; arbitrary allOf merging
        // would silently discard constraints or change overlapping properties.
        if (effective["allOf"] is JsonArray allOf)
        {
            var merged = new JsonObject();
            var properties = new JsonObject();
            var required = new HashSet<string>(StringComparer.Ordinal);
            void MergeObject(JsonObject item, bool outer)
            {
                foreach (var (key, value) in item)
                {
                    if (key == "allOf" && outer) continue;
                    if (key is "$defs" or "definitions" && outer) { merged[key] = value?.DeepClone(); continue; }
                    if (key == "type" && value?.ToString() == "object") { merged["type"] = "object"; continue; }
                    if (key == "properties" && value is JsonObject props)
                    {
                        foreach (var (name, schemaValue) in props)
                        {
                            if (properties.ContainsKey(name)) throw new ProtocolConversionException("Gemini allOf has overlapping properties.");
                            properties[name] = schemaValue?.DeepClone();
                        }
                        continue;
                    }
                    if (key == "required" && value is JsonArray req)
                    {
                        foreach (var entry in req)
                        {
                            if (entry is not JsonValue v || !v.TryGetValue<string>(out var name) || string.IsNullOrEmpty(name))
                                throw new ProtocolConversionException("Gemini allOf has an invalid required property.");
                            required.Add(name);
                        }
                        continue;
                    }
                    if (key is "description" or "title" or "$schema" or "$id")
                    {
                        if (!merged.ContainsKey(key)) merged[key] = value?.DeepClone();
                        continue;
                    }
                    throw new ProtocolConversionException("Gemini allOf cannot be converted safely.");
                }
            }
            foreach (var item in allOf)
            {
                if (item is not JsonObject obj) throw new ProtocolConversionException("Gemini allOf has an invalid branch.");
                MergeObject(obj, false);
            }
            MergeObject(effective, true);
            if (properties.Count > 0) merged["properties"] = properties;
            if (required.Count > 0) merged["required"] = new JsonArray(required.Select(x => (JsonNode?)JsonValue.Create(x)).ToArray());
            effective = merged;
        }

        // Alternatives cannot be silently removed: that changes the accepted tool arguments.
        if (effective.ContainsKey("oneOf") || effective.ContainsKey("anyOf"))
            throw new ProtocolConversionException("Gemini schema alternatives cannot be converted safely.");
        string[] unsupportedKeys =
        [
            "$schema", "$id", "$ref", "ref", "$defs", "definitions", "title",
            "example", "examples", "readOnly", "writeOnly", "default",
            "exclusiveMaximum", "exclusiveMinimum", "oneOf", "anyOf",
            "const", "additionalItems", "contains", "patternProperties",
            "dependencies", "propertyNames", "if", "then", "else",
            "contentEncoding", "contentMediaType", "nullable", "additionalProperties"
        ];
        string[] validationFields = ["minLength", "maxLength", "minimum", "maximum", "minItems", "maxItems"];

        var validations = new List<string>();
        foreach (var field in validationFields)
        {
            if (effective.ContainsKey(field) && effective[field] is { } value)
            {
                validations.Add($"{field}: {value.ToJsonString()}");
            }
        }

        foreach (var (key, value) in effective)
        {
            if (unsupportedKeys.Contains(key, StringComparer.Ordinal)
                || validationFields.Contains(key, StringComparer.Ordinal))
            {
                continue;
            }

            if (string.Equals(key, "type", StringComparison.Ordinal) && value is JsonArray typeArray)
            {
                var nonNull = typeArray
                    .Where(t => t?.GetValueKind() == JsonValueKind.String)
                    .Select(t => t!.GetValue<string>())
                    .FirstOrDefault(t => !string.Equals(t, "null", StringComparison.OrdinalIgnoreCase));
                result[key] = nonNull ?? "string";
                continue;
            }

            if (string.Equals(key, "description", StringComparison.Ordinal) && validations.Count > 0)
            {
                // 防御：description 可能非字符串（数字/对象），守卫后回退空串。
                var description = value?.GetValueKind() == JsonValueKind.String
                    ? value.GetValue<string>()
                    : value?.ToJsonString() ?? string.Empty;
                result[key] = $"{description} ({string.Join(", ", validations)})";
                continue;
            }

            if (value is JsonObject childObject)
            {
                result[key] = CleanJsonSchemaForGemini(childObject, root, activeRefs, depth + 1, visited);
            }
            else if (value is JsonArray childArray)
            {
                var cleaned = new JsonArray();
                foreach (var itemNode in childArray)
                {
                    cleaned.Add(itemNode is JsonObject itemObject
                        ? CleanJsonSchemaForGemini(itemObject, root, activeRefs, depth + 1, visited)
                        : itemNode?.DeepClone());
                }

                result[key] = cleaned;
            }
            else
            {
                result[key] = value?.DeepClone();
            }
        }

        if (validations.Count > 0 && !result.ContainsKey("description"))
        {
            result["description"] = $"Validation: {string.Join(", ", validations)}";
        }

        // 有 properties 但没有显式 type 时补 object。
        if (result.ContainsKey("properties") && !result.ContainsKey("type"))
        {
            result["type"] = "object";
        }

        // Gemini cannot express required properties absent from properties. Reject rather
        // than silently weaken the caller's schema and change tool-call semantics.
        if (result.TryGetPropertyValue("required", out var reqNode) && reqNode is JsonArray reqArr)
        {
            var propObj = result["properties"] as JsonObject;
            for (var i = reqArr.Count - 1; i >= 0; i--)
            {
                // Invalid entries are rejected as controlled conversion errors.
                var reqPropName = reqArr[i]?.GetValueKind() == JsonValueKind.String
                    ? reqArr[i]!.GetValue<string>()
                    : null;
                if (string.IsNullOrEmpty(reqPropName) || propObj == null || !propObj.ContainsKey(reqPropName))
                {
                    throw new ProtocolConversionException("Gemini schema requires an unspecified property.");
                }
            }

            if (reqArr.Count == 0)
            {
                result.Remove("required");
            }
        }

        if (refName?.StartsWith("#/", StringComparison.Ordinal) == true) activeRefs.Remove(refName);
        return result;
    }

    /// <summary>
    /// 按 JSON Pointer（#/definitions/Foo 形式）从根 schema 解析引用节点。
    /// </summary>
    private static JsonObject? ResolveSchemaRef(JsonObject root, string reference)
    {
        JsonNode? node = root;
        foreach (var raw in reference[2..].Split('/'))
        {
            var segment = raw.Replace("~1", "/").Replace("~0", "~");
            if (node is not JsonObject current || !current.TryGetPropertyValue(segment, out node))
            {
                return null;
            }
        }

        return node as JsonObject;
    }
}
