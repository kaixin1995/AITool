using System.Text.Json.Nodes;
using System.Text;

namespace AITool.Protocol;

public sealed record ResponsesToolDefinition(string Name, string? Namespace, bool Custom, bool Search = false);

public static partial class ProxyProtocolBridge
{
    private const string CompactPrefix = "aitool-compact-v1:";
    private const string RedactedThinkingPrefix = "aitool-anthropic-redacted-v1:";

    private static string EncodeAnthropicRedactedThinking(JsonObject block) =>
        RedactedThinkingPrefix + Convert.ToBase64String(Encoding.UTF8.GetBytes(block.ToJsonString()));

    private static bool TryDecodeAnthropicRedactedThinking(string? value, out JsonObject? block)
    {
        block = null;
        if (value is null || !value.StartsWith(RedactedThinkingPrefix, StringComparison.Ordinal)) return false;
        try
        {
            block = JsonNode.Parse(Encoding.UTF8.GetString(Convert.FromBase64String(value[RedactedThinkingPrefix.Length..]))) as JsonObject;
            return block?["type"]?.ToString() == "redacted_thinking" && block["data"] is not null;
        }
        catch { return false; }
    }

    public static string ExpandLocalCompactions(string requestBody)
    {
        if (JsonNode.Parse(requestBody) is not JsonObject root || root["input"] is not JsonArray input) return requestBody;
        for (var i = 0; i < input.Count; i++)
        {
            if (input[i] is not JsonObject item || item["type"]?.ToString() is not ("compaction" or "compaction_summary")) continue;
            var encrypted = item["encrypted_content"]?.ToString() ?? "";
            var prefix = encrypted.StartsWith(CompactPrefix, StringComparison.Ordinal) ? CompactPrefix
                : encrypted.StartsWith("magpie1:", StringComparison.Ordinal) ? "magpie1:" : null;
            if (prefix is null) continue;
            var summary = Encoding.UTF8.GetString(Convert.FromBase64String(encrypted[prefix.Length..]));
            input[i] = new JsonObject { ["type"] = "message", ["role"] = "user", ["content"] =
                $"Earlier conversation summary. Continue the task using this context:\n{summary}" };
        }
        return root.ToJsonString();
    }

    public static bool ContainsOpaqueCompaction(string requestBody) =>
        JsonNode.Parse(requestBody) is JsonObject root && root["input"] is JsonArray input
        && input.OfType<JsonObject>().Any(i => i["type"]?.ToString() is "compaction" or "compaction_summary");

    public static bool HasCompactionTrigger(string requestBody) =>
        JsonNode.Parse(requestBody) is JsonObject root && root["input"] is JsonArray input
        && input.OfType<JsonObject>().Any(i => i["type"]?.ToString() == "compaction_trigger");

    public static string PrepareCompactSummaryRequest(string requestBody)
    {
        var root = JsonNode.Parse(requestBody)!.AsObject();
        root.Remove("tools");
        root.Remove("tool_choice");
        root["stream"] = false;
        if (root["input"] is JsonArray input)
            for (var i = input.Count - 1; i >= 0; i--)
                if (input[i] is JsonObject item && item["type"]?.ToString() is "compaction_trigger" or "additional_tools") input.RemoveAt(i);
        var prompt = "Summarize the conversation for continuation. Preserve the user's goals, decisions, relevant files, changes, errors and remaining work. Do not call tools.";
        root["instructions"] = (root["instructions"]?.ToString() ?? "") + "\n" + prompt;
        return root.ToJsonString();
    }

    public static string PreparePlainCompactSummaryRequest(string requestBody)
    {
        var root = JsonNode.Parse(PrepareCompactSummaryRequest(requestBody))!.AsObject();
        var transcript = CompactTranscript(root, 120_000, 12_000);
        root.Remove("previous_response_id");
        root.Remove("conversation");
        root["input"] = new JsonArray(new JsonObject { ["type"] = "message", ["role"] = "user",
            ["content"] = "Conversation to summarize:\n" + transcript });
        return root.ToJsonString();
    }

    private static string CompactTranscript(JsonObject root, int maximum, int perItem)
    {
        var parts = new List<string>();
        if (root["input"] is JsonValue scalar) parts.Add(scalar.ToString());
        else if (root["input"] is JsonArray input)
            foreach (var item in input.OfType<JsonObject>())
            {
                var type = item["type"]?.ToString() ?? "message";
                if (type is "compaction_trigger" or "additional_tools" or "reasoning" or "compaction" or "compaction_summary") continue;
                var text = type switch
                {
                    "message" => item["content"] is JsonArray content
                        ? string.Join("\n", content.OfType<JsonObject>().Where(p => p["type"]?.ToString() is "input_text" or "output_text" or "text").Select(p => p["text"]?.ToString()))
                        : item["content"]?.ToString(),
                    "function_call" or "custom_tool_call" => $"{item["name"]}: {item["arguments"] ?? item["input"]}",
                    "function_call_output" or "custom_tool_call_output" => item["output"]?.ToString(),
                    "tool_search_output" => item["tools"]?.ToJsonString(),
                    "web_search_call" => item["action"]?.ToJsonString(),
                    _ => null
                };
                if (!string.IsNullOrWhiteSpace(text)) parts.Add($"[{item["role"]?.ToString() ?? type}] {Truncate(text, perItem)}");
            }
        var result = string.Join("\n", parts);
        return result.Length <= maximum ? result : "[Earlier conversation omitted]\n" + result[^maximum..];
    }

    private static string Truncate(string text, int max) => text.Length <= max ? text : text[..max] + "\n[truncated]";

    public static string? BuildLocalCompactResponse(string requestBody)
    {
        var root = JsonNode.Parse(requestBody)!.AsObject();
        var transcript = CompactTranscript(root, 80_000, 8_000);
        if (string.IsNullOrWhiteSpace(transcript)) return null;
        var summary = "No model-generated summary was available. The following is an excerpt of the original conversation; earlier or long content may have been omitted.\n" + transcript;
        var response = new JsonObject { ["id"] = $"resp_{Guid.NewGuid():N}", ["object"] = "response", ["status"] = "completed",
            ["output"] = new JsonArray(new JsonObject { ["type"] = "message", ["role"] = "assistant", ["content"] =
                new JsonArray(new JsonObject { ["type"] = "output_text", ["text"] = summary }) }) };
        return BuildCompactResponse(response.ToJsonString());
    }

    public static string CompactResponseAsSse(string responseBody)
    {
        var response = JsonNode.Parse(responseBody)!.AsObject();
        var item = response["output"]![0]!.DeepClone();
        var created = new JsonObject { ["id"] = response["id"]?.DeepClone(), ["object"] = "response", ["status"] = "in_progress", ["output"] = new JsonArray() };
        var events = new[]
        {
            new JsonObject { ["type"] = "response.created", ["response"] = created },
            new JsonObject { ["type"] = "response.output_item.added", ["output_index"] = 0, ["item"] = item.DeepClone() },
            new JsonObject { ["type"] = "response.output_item.done", ["output_index"] = 0, ["item"] = item },
            new JsonObject { ["type"] = "response.completed", ["response"] = response }
        };
        return string.Concat(events.Select(e => $"event: {e["type"]}\ndata: {e.ToJsonString()}\n\n"));
    }

    public static string? BuildCompactResponse(string responseBody)
    {
        var root = JsonNode.Parse(responseBody) as JsonObject;
        if (root?["status"]?.ToString() != "completed" || root["output"] is not JsonArray output) return null;
        var text = string.Join("\n", output.OfType<JsonObject>()
            .Where(i => i["type"]?.ToString() == "message")
            .SelectMany(i => (i["content"] as JsonArray ?? []).OfType<JsonObject>())
            .Where(i => i["type"]?.ToString() == "output_text")
            .Select(i => i["text"]?.ToString()).Where(t => !string.IsNullOrWhiteSpace(t)));
        if (string.IsNullOrWhiteSpace(text)) return null;
        root["output"] = new JsonArray(new JsonObject { ["type"] = "compaction", ["id"] = $"cmp_{Guid.NewGuid():N}",
            ["encrypted_content"] = CompactPrefix + Convert.ToBase64String(Encoding.UTF8.GetBytes(text)) });
        return root.ToJsonString();
    }
    private static string FlatToolName(string? ns, string name) =>
        string.IsNullOrEmpty(ns) || ns == "functions" ? name : $"{ns}__{name}";

    /// <summary>
    /// Codex / OpenAI Responses 对 call_id 限制不超过 64 字符；超长时采用确定性 SHA-256 截断，
    /// 保证同一次对话里的 function_call 与 function_call_output 依然一一配对。
    /// </summary>
    internal static string ShortenCodexCallId(string id)
    {
        const int limit = 64;
        if (string.IsNullOrEmpty(id) || id.Length <= limit)
        {
            return id;
        }

        var hash = System.Security.Cryptography.SHA256.HashData(Encoding.UTF8.GetBytes(id));
        var suffix = "_" + Convert.ToHexString(hash.AsSpan(0, 8)).ToLowerInvariant();
        var prefixLen = Math.Max(0, limit - suffix.Length);
        return prefixLen == 0 ? suffix[^limit..] : string.Concat(id.AsSpan(0, prefixLen), suffix);
    }

    /// <summary>
    /// 确保 Anthropic tool_use.id 满足官方正则 ^[a-zA-Z0-9_-]+$。
    /// </summary>
    internal static string SanitizeAnthropicToolUseId(string? id)
    {
        if (string.IsNullOrWhiteSpace(id))
        {
            return $"toolu_{Guid.NewGuid():N}";
        }

        var trimmed = id.Trim();
        var valid = true;
        foreach (var ch in trimmed)
        {
            if (!IsPortableIdChar(ch))
            {
                valid = false;
                break;
            }
        }

        if (valid)
        {
            return trimmed;
        }

        var sb = new StringBuilder(trimmed.Length);
        foreach (var ch in trimmed)
        {
            sb.Append(IsPortableIdChar(ch) ? ch : '_');
        }

        return sb.ToString();
    }

    private static bool IsPortableIdChar(char ch) =>
        (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-';

    private static readonly string[] CodexSchemaMapKeywords =
    [
        "properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies"
    ];

    private static readonly string[] CodexSchemaValueKeywords =
    [
        "items", "prefixItems", "contains", "additionalProperties", "propertyNames",
        "unevaluatedProperties", "unevaluatedItems", "additionalItems", "contentSchema",
        "anyOf", "oneOf", "allOf", "not", "if", "then", "else"
    ];

    private static readonly string[] CodexNumericBoundKeywords =
    [
        "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"
    ];

    internal static bool HasUnsupportedRegexEscape(string pattern)
    {
        for (var i = 0; i < pattern.Length; i++)
        {
            if (pattern[i] != '\\')
            {
                continue;
            }

            if (i + 1 >= pattern.Length)
            {
                break;
            }

            var next = pattern[i + 1];
            if ((next == 'p' || next == 'P') && i + 2 < pattern.Length && pattern[i + 2] == '{')
            {
                return true;
            }

            if (next == '0')
            {
                return true;
            }

            i++;
        }

        return false;
    }

    private static bool IsNumericBoundOutOfInt64(JsonNode? node)
    {
        if (node is not JsonValue)
        {
            return false;
        }

        var raw = node.ToJsonString().Trim();
        if (raw.Length == 0 || raw[0] == '"')
        {
            return false;
        }

        if (!raw.Contains('.') && !raw.Contains('e') && !raw.Contains('E'))
        {
            return !long.TryParse(raw, System.Globalization.NumberStyles.Integer,
                System.Globalization.CultureInfo.InvariantCulture, out _);
        }

        if (decimal.TryParse(raw, System.Globalization.NumberStyles.Float,
                System.Globalization.CultureInfo.InvariantCulture, out var dec))
        {
            return dec < long.MinValue || dec > long.MaxValue;
        }

        if (double.TryParse(raw, System.Globalization.NumberStyles.Float,
                System.Globalization.CultureInfo.InvariantCulture, out var dbl))
        {
            return double.IsInfinity(dbl) || dbl < long.MinValue || dbl > long.MaxValue;
        }

        return true;
    }

    private static bool TryCanonicalSchemaConstKey(JsonNode? val, out string key)
    {
        key = string.Empty;
        if (val is null)
        {
            key = "null";
            return true;
        }

        if (val is not JsonValue jv)
        {
            return false;
        }

        if (jv.TryGetValue<string>(out var s))
        {
            key = "s:" + s;
            return true;
        }

        if (jv.TryGetValue<bool>(out var b))
        {
            key = b ? "b:true" : "b:false";
            return true;
        }

        if (decimal.TryParse(jv.ToJsonString(), System.Globalization.NumberStyles.Float,
                System.Globalization.CultureInfo.InvariantCulture, out var d))
        {
            key = "n:" + d.ToString(System.Globalization.CultureInfo.InvariantCulture);
            return true;
        }

        key = "r:" + jv.ToJsonString().Trim();
        return true;
    }

    private static void SimplifyPureConstUnion(JsonObject schema)
    {
        const int complexUnionBranchThreshold = 8;
        var hasOneOf = schema.ContainsKey("oneOf");
        var hasAnyOf = schema.ContainsKey("anyOf");
        if (hasOneOf == hasAnyOf)
        {
            return;
        }

        var unionName = hasOneOf ? "oneOf" : "anyOf";
        if (schema[unionName] is not JsonArray union || union.Count < complexUnionBranchThreshold)
        {
            return;
        }

        var constValues = new List<JsonNode?>(union.Count);
        var constKeys = new List<string>(union.Count);
        var seen = new HashSet<string>(StringComparer.Ordinal);
        foreach (var branchNode in union)
        {
            if (branchNode is not JsonObject branch || !branch.ContainsKey("const"))
            {
                return;
            }

            foreach (var kv in branch)
            {
                if (kv.Key is not ("const" or "description" or "title"))
                {
                    return;
                }
            }

            var constNode = branch["const"];
            if (!TryCanonicalSchemaConstKey(constNode, out var canonicalKey) || !seen.Add(canonicalKey))
            {
                return;
            }

            constKeys.Add(canonicalKey);
            constValues.Add(constNode?.DeepClone());
        }

        if (schema["enum"] is JsonArray existingEnum)
        {
            if (existingEnum.Count != constKeys.Count)
            {
                return;
            }

            var existingSet = new HashSet<string>(StringComparer.Ordinal);
            foreach (var item in existingEnum)
            {
                if (!TryCanonicalSchemaConstKey(item, out var existingKey) || !existingSet.Add(existingKey))
                {
                    return;
                }
            }

            if (existingSet.SetEquals(seen))
            {
                schema.Remove(unionName);
            }

            return;
        }

        var enumArray = new JsonArray();
        foreach (var val in constValues)
        {
            enumArray.Add(val);
        }

        schema["enum"] = enumArray;
        schema.Remove(unionName);
    }

    private static void CleanSchemaRecursive(JsonNode? node)
    {
        if (node is JsonArray array)
        {
            foreach (var item in array)
            {
                CleanSchemaRecursive(item);
            }

            return;
        }

        if (node is not JsonObject schema)
        {
            return;
        }

        schema.Remove("$schema");
        schema.Remove("$id");
        schema.Remove("uniqueItems");

        if (schema["pattern"] is JsonValue patternVal
            && patternVal.TryGetValue<string>(out var pattern)
            && HasUnsupportedRegexEscape(pattern))
        {
            schema.Remove("pattern");
        }

        foreach (var boundKey in CodexNumericBoundKeywords)
        {
            if (schema.TryGetPropertyValue(boundKey, out var boundNode) && IsNumericBoundOutOfInt64(boundNode))
            {
                schema.Remove(boundKey);
            }
        }

        if (schema["patternProperties"] is JsonObject patternProps)
        {
            foreach (var patternKey in patternProps.Select(kv => kv.Key).ToList())
            {
                if (HasUnsupportedRegexEscape(patternKey))
                {
                    patternProps.Remove(patternKey);
                }
                else
                {
                    CleanSchemaRecursive(patternProps[patternKey]);
                }
            }
        }

        foreach (var mapKey in CodexSchemaMapKeywords)
        {
            if (mapKey == "patternProperties")
            {
                continue;
            }

            if (schema[mapKey] is JsonObject subMap)
            {
                foreach (var kv in subMap)
                {
                    CleanSchemaRecursive(kv.Value);
                }
            }
        }

        foreach (var valKey in CodexSchemaValueKeywords)
        {
            if (schema.TryGetPropertyValue(valKey, out var childNode) && childNode is not null)
            {
                CleanSchemaRecursive(childNode);
            }
        }

        if (schema["properties"] is JsonObject properties)
        {
            foreach (var kv in properties)
            {
                if (kv.Value is JsonObject propObj)
                {
                    SimplifyPureConstUnion(propObj);
                }
            }
        }
    }

    internal static bool SchemaMissesRequired(JsonNode? schemaNode)
    {
        if (schemaNode is JsonArray array)
        {
            return array.Any(SchemaMissesRequired);
        }

        if (schemaNode is not JsonObject schema)
        {
            return false;
        }

        if (schema["properties"] is JsonObject properties && properties.Count > 0)
        {
            if (schema["required"] is not JsonArray required)
            {
                return true;
            }

            var requiredNames = new HashSet<string>(StringComparer.Ordinal);
            foreach (var item in required)
            {
                if (item is JsonValue jv && jv.TryGetValue<string>(out var reqName))
                {
                    requiredNames.Add(reqName);
                }
            }

            foreach (var prop in properties)
            {
                if (!requiredNames.Contains(prop.Key))
                {
                    return true;
                }
            }
        }

        foreach (var keyword in CodexSchemaMapKeywords)
        {
            if (schema[keyword] is JsonObject children && children.Any(kv => SchemaMissesRequired(kv.Value)))
            {
                return true;
            }
        }

        foreach (var keyword in CodexSchemaValueKeywords)
        {
            if (schema.TryGetPropertyValue(keyword, out var child) && child is not null && SchemaMissesRequired(child))
            {
                return true;
            }
        }

        return false;
    }

    /// <summary>
    /// Codex / OpenAI Responses 限制工具名不超过 64 字符：按 mcp__server__tool 末段优先规则
    /// 确定性缩短并去重，同时产出正向/反向映射表以便流式与非流式响应无损还原原名。
    /// </summary>
    internal static (Dictionary<string, string> Forward, Dictionary<string, string> Reverse) BuildResponsesToolNameMaps(IEnumerable<string?> toolNames)
    {
        const int maxLen = 64;
        var forward = new Dictionary<string, string>(StringComparer.Ordinal);
        var reverse = new Dictionary<string, string>(StringComparer.Ordinal);
        var used = new HashSet<string>(StringComparer.Ordinal);

        static string BaseShortName(string name)
        {
            if (name.Length <= maxLen) return name;
            if (name.StartsWith("mcp__", StringComparison.Ordinal))
            {
                var idx = name.LastIndexOf("__", StringComparison.Ordinal);
                if (idx > 0)
                {
                    var candidate = "mcp__" + name[(idx + 2)..];
                    return candidate.Length > maxLen ? candidate[..maxLen] : candidate;
                }
            }
            return name[..maxLen];
        }

        foreach (var raw in toolNames)
        {
            if (string.IsNullOrWhiteSpace(raw) || forward.ContainsKey(raw)) continue;
            var cand = BaseShortName(raw);
            if (!used.Add(cand))
            {
                for (var i = 1; ; i++)
                {
                    var suffix = "_" + i;
                    var prefixLen = Math.Max(0, maxLen - suffix.Length);
                    var numbered = (cand.Length > prefixLen ? cand[..prefixLen] : cand) + suffix;
                    if (used.Add(numbered))
                    {
                        cand = numbered;
                        break;
                    }
                }
            }
            forward[raw] = cand;
            if (!string.Equals(cand, raw, StringComparison.Ordinal))
            {
                reverse[cand] = raw;
            }
        }

        return (forward, reverse);
    }

    internal static string MapShortToolName(string name, IReadOnlyDictionary<string, string>? forwardMap)
    {
        if (forwardMap is not null && forwardMap.TryGetValue(name, out var mapped)) return mapped;
        if (name.Length <= 64) return name;
        if (name.StartsWith("mcp__", StringComparison.Ordinal))
        {
            var idx = name.LastIndexOf("__", StringComparison.Ordinal);
            if (idx > 0)
            {
                var candidate = "mcp__" + name[(idx + 2)..];
                return candidate.Length > 64 ? candidate[..64] : candidate;
            }
        }
        return name[..64];
    }

    internal static JsonObject SanitizeResponsesParametersSchema(JsonNode? schemaNode)
    {
        if (schemaNode is not JsonObject obj)
        {
            return new JsonObject
            {
                ["type"] = "object",
                ["properties"] = new JsonObject()
            };
        }

        var copy = (JsonObject)obj.DeepClone();
        CleanSchemaRecursive(copy);
        if (string.Equals(copy["type"]?.ToString(), "object", StringComparison.OrdinalIgnoreCase)
            && !copy.ContainsKey("properties"))
        {
            copy["properties"] = new JsonObject();
        }
        return copy;
    }

    internal static void NormalizeCodexToolsSchemas(JsonObject root)
    {
        void CleanToolArray(JsonArray? toolsArray)
        {
            if (toolsArray is null)
            {
                return;
            }

            foreach (var toolNode in toolsArray)
            {
                if (toolNode is not JsonObject tool)
                {
                    continue;
                }

                var toolType = tool["type"]?.ToString();
                if (string.Equals(toolType, "namespace", StringComparison.Ordinal))
                {
                    CleanToolArray(tool["tools"] as JsonArray);
                    continue;
                }

                if (toolType is "function" or "custom" && tool["parameters"] is JsonObject)
                {
                    tool["parameters"] = SanitizeResponsesParametersSchema(tool["parameters"]);
                }
            }
        }

        CleanToolArray(root["tools"] as JsonArray);
        if (root["input"] is JsonArray input)
        {
            foreach (var item in input.OfType<JsonObject>())
            {
                if (string.Equals(item["type"]?.ToString(), "additional_tools", StringComparison.Ordinal))
                {
                    CleanToolArray(item["tools"] as JsonArray);
                }
            }
        }
    }

    internal static void NormalizeCodexInputAndRequest(JsonObject root)
    {
        NormalizeCodexBuiltinTools(root);
        NormalizeCodexToolsSchemas(root);

        if (root["tools"] is not JsonArray declaredTools || declaredTools.Count == 0)
        {
            root.Remove("parallel_tool_calls");
        }

        if (root.TryGetPropertyValue("service_tier", out var tierNode))
        {
            var rawTier = tierNode is JsonValue tierVal && tierVal.TryGetValue<string>(out var tierStr)
                ? tierStr.Trim().ToLowerInvariant()
                : string.Empty;
            switch (rawTier)
            {
                case "fast" or "priority":
                    root["service_tier"] = "priority";
                    break;
                case "ultrafast":
                    root["service_tier"] = "ultrafast";
                    break;
                default:
                    root.Remove("service_tier");
                    break;
            }
        }

        if (root["input"] is not JsonArray input)
        {
            return;
        }

        var hasWebSearchHistory = false;
        for (var i = input.Count - 1; i >= 0; i--)
        {
            if (input[i] is not JsonObject item)
            {
                continue;
            }

            var itemType = item["type"]?.ToString() ?? string.Empty;
            if (ShouldDropCodexEncryptedReasoningItem(item, itemType))
            {
                input.RemoveAt(i);
                continue;
            }

            if (string.Equals(itemType, "message", StringComparison.Ordinal)
                && string.Equals(item["role"]?.ToString(), "system", StringComparison.Ordinal))
            {
                item["role"] = "developer";
            }
            else if (string.Equals(itemType, "function_call", StringComparison.Ordinal))
            {
                var argsNode = item["arguments"];
                if (argsNode is null
                    || (argsNode is JsonValue argsVal && argsVal.TryGetValue<string>(out var argsStr) && string.IsNullOrWhiteSpace(argsStr)))
                {
                    item["arguments"] = "{}";
                }
            }
            else if (string.Equals(itemType, "web_search_call", StringComparison.Ordinal))
            {
                hasWebSearchHistory = true;
            }
        }

        if (hasWebSearchHistory)
        {
            EnsureWebSearchToolForHistory(root);
        }

        SanitizeOrphanResponsesToolOutputs(input);
        ShortenCodexInputCallIds(input);
        SanitizeCodexInputItemIDs(input);
    }

    private static string? NormalizeCodexBuiltinWebSearchType(string? type) => type switch
    {
        "web_search_preview" or "web_search_preview_2025_03_11" => "web_search",
        _ => null
    };

    private static void NormalizeCodexBuiltinTools(JsonObject root)
    {
        static void NormalizeToolArray(JsonArray? tools)
        {
            if (tools is null)
            {
                return;
            }

            foreach (var tool in tools.OfType<JsonObject>())
            {
                var normalized = NormalizeCodexBuiltinWebSearchType(tool["type"]?.ToString());
                if (normalized is not null)
                {
                    tool["type"] = normalized;
                }
            }
        }

        NormalizeToolArray(root["tools"] as JsonArray);
        if (root["tool_choice"] is JsonObject choice)
        {
            var normalizedChoice = NormalizeCodexBuiltinWebSearchType(choice["type"]?.ToString());
            if (normalizedChoice is not null)
            {
                choice["type"] = normalizedChoice;
            }

            NormalizeToolArray(choice["tools"] as JsonArray);
        }
    }

    private static void EnsureWebSearchToolForHistory(JsonObject root)
    {
        var tools = root["tools"] as JsonArray;
        if (tools is not null)
        {
            foreach (var t in tools.OfType<JsonObject>())
            {
                var toolType = t["type"]?.ToString()?.Trim();
                if (toolType is "web_search" or "web_search_preview" or "web_search_preview_2025_03_11")
                {
                    return;
                }
            }
        }
        else
        {
            tools = new JsonArray();
            root["tools"] = tools;
        }

        tools.Add(new JsonObject { ["type"] = "web_search" });
    }

    private static string? ExtractExplicitCallId(JsonObject item)
    {
        foreach (var key in new[] { "call_id", "tool_call_id", "callId" })
        {
            if (item[key] is JsonValue val && val.TryGetValue<string>(out var s) && !string.IsNullOrWhiteSpace(s))
            {
                return s.Trim();
            }
        }

        return null;
    }

    private static string? ExtractResponsesPairingCallId(JsonObject item)
    {
        if (ExtractExplicitCallId(item) is { Length: > 0 } explicitId)
        {
            return explicitId;
        }

        if (item["id"] is JsonValue idVal && idVal.TryGetValue<string>(out var idStr) && !string.IsNullOrWhiteSpace(idStr))
        {
            var trimmed = idStr.Trim();
            if (!trimmed.StartsWith("fco_", StringComparison.Ordinal))
            {
                return trimmed;
            }
        }

        return null;
    }

    private static bool IsCodexDelegationToolOutput(JsonObject item) =>
        string.Equals(item["type"]?.ToString()?.Trim(), "function_call_output", StringComparison.Ordinal)
        && string.Equals(item["namespace"]?.ToString()?.Trim(), "codex_app", StringComparison.Ordinal)
        && item["name"]?.ToString()?.Trim() is "create_thread" or "send_message_to_thread";

    private static void SanitizeOrphanResponsesToolOutputs(JsonArray input)
    {
        if (input.Count == 0)
        {
            return;
        }

        var explicitOutputCounts = new Dictionary<string, int>(StringComparer.Ordinal);
        foreach (var item in input.OfType<JsonObject>())
        {
            if (item["type"]?.ToString() is "function_call_output" or "custom_tool_call_output"
                && ExtractResponsesPairingCallId(item) is { Length: > 0 } pairingId)
            {
                explicitOutputCounts[pairingId] = explicitOutputCounts.GetValueOrDefault(pairingId) + 1;
            }
        }

        // First pair outputs missing call_id against preceding unmatched calls.
        var pendingCallIds = new List<string>();
        var pendingCallNames = new Dictionary<string, string>(StringComparer.Ordinal);
        var idx = 0;
        while (idx < input.Count)
        {
            if (input[idx] is not JsonObject item)
            {
                idx++;
                continue;
            }

            var itemType = item["type"]?.ToString();
            if (itemType is "function_call" or "custom_tool_call")
            {
                var cid = ExtractResponsesPairingCallId(item);
                if (!string.IsNullOrEmpty(cid))
                {
                    pendingCallIds.Add(cid);
                    pendingCallNames[cid] = item["name"]?.ToString() ?? string.Empty;
                }
                idx++;
            }
            else if (itemType is "function_call_output" or "custom_tool_call_output")
            {
                var start = idx;
                while (idx < input.Count && input[idx] is JsonObject next
                    && next["type"]?.ToString() is "function_call_output" or "custom_tool_call_output")
                {
                    idx++;
                }

                var outputCount = idx - start;
                if (pendingCallIds.Count > 0)
                {
                    var used = new bool[outputCount];
                    var matchedForPending = Enumerable.Repeat(-1, pendingCallIds.Count).ToArray();

                    for (var p = 0; p < pendingCallIds.Count; p++)
                    {
                        var pendingId = pendingCallIds[p];
                        for (var o = 0; o < outputCount; o++)
                        {
                            if (!used[o] && input[start + o] is JsonObject outObj
                                && string.Equals(ExtractResponsesPairingCallId(outObj), pendingId, StringComparison.Ordinal))
                            {
                                used[o] = true;
                                matchedForPending[p] = o;
                                explicitOutputCounts[pendingId] = Math.Max(0, explicitOutputCounts.GetValueOrDefault(pendingId) - 1);
                                break;
                            }
                        }
                    }

                    for (var p = 0; p < pendingCallIds.Count; p++)
                    {
                        var pendingId = pendingCallIds[p];
                        if (matchedForPending[p] >= 0 || explicitOutputCounts.GetValueOrDefault(pendingId) > 0)
                        {
                            continue;
                        }

                        var expectedName = pendingCallNames.GetValueOrDefault(pendingId, string.Empty);
                        if (string.IsNullOrEmpty(expectedName))
                        {
                            continue;
                        }

                        for (var o = 0; o < outputCount; o++)
                        {
                            if (!used[o] && input[start + o] is JsonObject outObj
                                && string.IsNullOrEmpty(ExtractResponsesPairingCallId(outObj))
                                && !IsCodexDelegationToolOutput(outObj)
                                && string.Equals(outObj["name"]?.ToString()?.Trim(), expectedName, StringComparison.Ordinal))
                            {
                                used[o] = true;
                                matchedForPending[p] = o;
                                break;
                            }
                        }
                    }

                    for (var p = 0; p < pendingCallIds.Count; p++)
                    {
                        var pendingId = pendingCallIds[p];
                        if (matchedForPending[p] >= 0 || explicitOutputCounts.GetValueOrDefault(pendingId) > 0)
                        {
                            continue;
                        }

                        var expectedName = pendingCallNames.GetValueOrDefault(pendingId, string.Empty);
                        for (var o = 0; o < outputCount; o++)
                        {
                            if (!used[o] && input[start + o] is JsonObject outObj
                                && string.IsNullOrEmpty(ExtractResponsesPairingCallId(outObj))
                                && !IsCodexDelegationToolOutput(outObj))
                            {
                                var outName = outObj["name"]?.ToString()?.Trim() ?? string.Empty;
                                if (string.IsNullOrEmpty(outName) || string.IsNullOrEmpty(expectedName)
                                    || string.Equals(outName, expectedName, StringComparison.Ordinal))
                                {
                                    used[o] = true;
                                    matchedForPending[p] = o;
                                    break;
                                }
                            }
                        }
                    }

                    var remainingPending = new List<string>();
                    for (var p = 0; p < pendingCallIds.Count; p++)
                    {
                        var pendingId = pendingCallIds[p];
                        var outIdx = matchedForPending[p];
                        if (outIdx < 0)
                        {
                            remainingPending.Add(pendingId);
                            continue;
                        }

                        if (input[start + outIdx] is JsonObject outObj
                            && !string.Equals(outObj["call_id"]?.ToString(), pendingId, StringComparison.Ordinal))
                        {
                            outObj["call_id"] = pendingId;
                        }
                    }

                    pendingCallIds = remainingPending;
                }
            }
            else
            {
                idx++;
            }
        }

        // Convert any remaining standalone tool outputs lacking call_id into user messages.
        var pendingMissingCallIdOutputType = string.Empty;
        for (var i = 0; i < input.Count; i++)
        {
            if (input[i] is not JsonObject item)
            {
                pendingMissingCallIdOutputType = string.Empty;
                continue;
            }

            var itemType = item["type"]?.ToString()?.Trim() ?? string.Empty;
            if (itemType is "function_call" or "custom_tool_call")
            {
                pendingMissingCallIdOutputType = string.IsNullOrEmpty(ExtractResponsesPairingCallId(item))
                    ? itemType + "_output"
                    : string.Empty;
                continue;
            }

            if (itemType is not ("function_call_output" or "custom_tool_call_output"))
            {
                pendingMissingCallIdOutputType = string.Empty;
                continue;
            }

            if (IsCodexDelegationToolOutput(item))
            {
                pendingMissingCallIdOutputType = string.Empty;
                continue;
            }

            if (ExtractExplicitCallId(item) is { Length: > 0 } resolvedCallId)
            {
                pendingMissingCallIdOutputType = string.Empty;
                if (!string.Equals(item["call_id"]?.ToString()?.Trim(), resolvedCallId, StringComparison.Ordinal))
                {
                    item["call_id"] = resolvedCallId;
                }
                continue;
            }

            if (pendingMissingCallIdOutputType == itemType
                && string.IsNullOrWhiteSpace(item["name"]?.ToString())
                && string.IsNullOrWhiteSpace(item["id"]?.ToString()))
            {
                pendingMissingCallIdOutputType = string.Empty;
                continue;
            }

            pendingMissingCallIdOutputType = string.Empty;
            input[i] = BuildUserMessageFromOrphanToolOutput(item);
        }
    }

    private static JsonObject BuildUserMessageFromOrphanToolOutput(JsonObject item)
    {
        var name = item["name"]?.ToString()?.Trim();
        if (string.IsNullOrEmpty(name))
        {
            name = "tool";
        }

        var textParts = new List<string>();
        var extraParts = new List<JsonNode>();
        var output = item["output"];
        if (output is JsonValue scalar)
        {
            var str = scalar.TryGetValue<string>(out var s) ? s.Trim() : scalar.ToJsonString().Trim();
            if (!string.IsNullOrEmpty(str))
            {
                textParts.Add(str);
            }
        }
        else if (output is JsonArray parts)
        {
            foreach (var part in parts)
            {
                if (part is JsonValue pv && pv.TryGetValue<string>(out var ps))
                {
                    if (!string.IsNullOrWhiteSpace(ps))
                    {
                        textParts.Add(ps.Trim());
                    }
                    continue;
                }

                if (part is not JsonObject partObj)
                {
                    continue;
                }

                var matchedText = false;
                foreach (var key in new[] { "text", "input_text", "output_text" })
                {
                    if (partObj[key] is JsonValue tv && tv.TryGetValue<string>(out var ts))
                    {
                        matchedText = true;
                        if (!string.IsNullOrWhiteSpace(ts))
                        {
                            textParts.Add(ts.Trim());
                        }
                        break;
                    }
                }

                if (!matchedText)
                {
                    extraParts.Add(partObj.DeepClone());
                }
            }
        }
        else if (output is not null)
        {
            var raw = output.ToJsonString().Trim();
            if (!string.IsNullOrEmpty(raw))
            {
                textParts.Add(raw);
            }
        }

        var body = textParts.Count > 0 ? string.Join("\n", textParts) : "(empty)";
        var content = new JsonArray
        {
            new JsonObject { ["type"] = "input_text", ["text"] = $"Tool output from {name}:\n{body}" }
        };
        foreach (var extra in extraParts)
        {
            content.Add(extra);
        }

        return new JsonObject
        {
            ["type"] = "message",
            ["role"] = "user",
            ["content"] = content
        };
    }

    private static void ShortenCodexInputCallIds(JsonArray input)
    {
        foreach (var item in input.OfType<JsonObject>())
        {
            if (item["type"]?.ToString() is "function_call" or "custom_tool_call" or "function_call_output" or "custom_tool_call_output"
                && item["call_id"] is JsonValue callIdVal
                && callIdVal.TryGetValue<string>(out var callId)
                && callId.Length > 64)
            {
                item["call_id"] = ShortenCodexCallId(callId);
            }
        }
    }

    private static bool ShouldDropCodexEncryptedReasoningItem(JsonObject item, string itemType)
    {
        if (!string.Equals(itemType, "reasoning", StringComparison.Ordinal))
        {
            return false;
        }

        if (item["id"] is not JsonValue idVal || !idVal.TryGetValue<string>(out var id) || id.Length <= 64)
        {
            return false;
        }

        return item["encrypted_content"] is JsonValue encVal
            && encVal.TryGetValue<string>(out var enc)
            && !string.IsNullOrEmpty(enc);
    }

    private static void SanitizeCodexInputItemIDs(JsonArray input)
    {
        const int limit = 64;
        static string NormalizePrefix(string itemType, string id)
        {
            if (string.IsNullOrEmpty(id))
            {
                return id;
            }

            switch (itemType)
            {
                case "message":
                    return id.StartsWith("msg", StringComparison.Ordinal) ? id : "msg_" + id;
                case "reasoning":
                    return id.StartsWith("rs", StringComparison.Ordinal) ? id : "rs_" + id;
                case "function_call":
                    return id.StartsWith("fc", StringComparison.Ordinal) ? id : "fc_" + id;
                case "custom_tool_call":
                    return id.StartsWith("ctc", StringComparison.Ordinal) || id.StartsWith("ct_", StringComparison.Ordinal) ? id : "ctc_" + id;
                case "custom_tool_call_output":
                    return id.StartsWith("ctco", StringComparison.Ordinal) ? id : "ctco_" + id;
                case "tool_search_call":
                    if (id.StartsWith("ts_", StringComparison.Ordinal) && id.Length > 3)
                    {
                        return "tsc_" + id[3..];
                    }
                    return id.StartsWith("tsc", StringComparison.Ordinal) ? id : "tsc_" + id;
                default:
                    return id;
            }
        }

        static string SanitizeChars(string id)
        {
            var sb = new StringBuilder(id.Length);
            var changed = false;
            foreach (var ch in id)
            {
                if (IsPortableIdChar(ch))
                {
                    sb.Append(ch);
                }
                else
                {
                    sb.Append('_');
                    changed = true;
                }
            }
            return changed ? sb.ToString() : id;
        }

        static string HashShorten(string id, int attempt)
        {
            var hashInput = attempt > 0 ? $"{id}\0{attempt}" : id;
            var sum = System.Security.Cryptography.SHA256.HashData(Encoding.UTF8.GetBytes(hashInput));
            var suffix = "_" + Convert.ToHexString(sum.AsSpan(0, 8)).ToLowerInvariant();
            var prefixLen = Math.Min(id.Length, limit - suffix.Length);
            return SanitizeChars(id[..prefixLen]) + suffix;
        }

        var used = new HashSet<string>(StringComparer.Ordinal);
        var originalCounts = new Dictionary<string, int>(StringComparer.Ordinal);
        foreach (var item in input.OfType<JsonObject>())
        {
            if (item["id"] is JsonValue idVal && idVal.TryGetValue<string>(out var orig) && !string.IsNullOrEmpty(orig))
            {
                var itemType = item["type"]?.ToString() ?? string.Empty;
                var norm = SanitizeChars(NormalizePrefix(itemType, orig));
                originalCounts[norm] = originalCounts.GetValueOrDefault(norm) + 1;
                if (norm.Length <= limit && string.Equals(norm, orig, StringComparison.Ordinal))
                {
                    used.Add(orig);
                }
            }
        }

        var collisionMapped = new Dictionary<string, string>(StringComparer.Ordinal);
        var overlongMapped = new Dictionary<string, string>(StringComparer.Ordinal);
        foreach (var item in input.OfType<JsonObject>())
        {
            if (item["id"] is not JsonValue idVal || !idVal.TryGetValue<string>(out var orig) || string.IsNullOrEmpty(orig))
            {
                continue;
            }

            var itemType = item["type"]?.ToString() ?? string.Empty;
            var id = NormalizePrefix(itemType, orig);
            if (id.Length <= limit)
            {
                id = SanitizeChars(id);
            }

            if (!string.Equals(id, orig, StringComparison.Ordinal)
                && (used.Contains(id) || originalCounts.GetValueOrDefault(id) > 1))
            {
                var key = $"{id}\0{orig}";
                if (collisionMapped.TryGetValue(key, out var mappedCollision))
                {
                    id = mappedCollision;
                }
                else
                {
                    var rawNorm = NormalizePrefix(itemType, orig);
                    string resolved;
                    for (var attempt = 0; ; attempt++)
                    {
                        resolved = HashShorten(rawNorm, attempt);
                        if (used.Add(resolved))
                        {
                            break;
                        }
                    }
                    collisionMapped[key] = resolved;
                    id = resolved;
                }
            }

            if (id.Length > limit)
            {
                if (!overlongMapped.TryGetValue(id, out var shortened))
                {
                    for (var attempt = 0; ; attempt++)
                    {
                        shortened = HashShorten(id, attempt);
                        if (used.Add(shortened))
                        {
                            break;
                        }
                    }
                    overlongMapped[id] = shortened;
                }
                id = shortened;
            }
            else
            {
                used.Add(id);
            }

            if (!string.Equals(id, orig, StringComparison.Ordinal))
            {
                item["id"] = id;
            }
        }
    }

    private static int NextResponsesOutputIndex(ChatToResponsesStreamState state)
    {
        var indices = state.ChatToolCallOutputIndices.Values.Concat(state.ToolCallOutputIndices.Values)
            .Concat(state.CompletedItems.Keys);
        if (state.MessageAdded && !string.IsNullOrEmpty(state.MessageId)) indices = indices.Append(state.MessageOutputIndex);
        if (state.ReasoningItemAdded) indices = indices.Append(state.ReasoningItemOutputIndex);
        return Math.Max(state.ReservedOutputIndexes, indices.DefaultIfEmpty(-1).Max() + 1);
    }

    private static JsonObject CustomToolSchema() => new()
    {
        ["type"] = "object",
        ["properties"] = new JsonObject { ["input"] = new JsonObject { ["type"] = "string" } },
        ["required"] = new JsonArray("input")
    };

    private static JsonObject ApplyResponsesAllowedTools(JsonObject root)
    {
        if (root["tool_choice"] is not JsonObject choice || choice["type"]?.ToString() != "allowed_tools") return root;
        var mode = choice["mode"]?.ToString();
        if (mode is not ("auto" or "required") || choice["tools"] is not JsonArray allowed)
            throw new ProtocolConversionException("Invalid allowed_tools selection.");
        var names = new HashSet<(string Namespace, string Name, string Type)>();
        foreach (var node in allowed)
        {
            if (node is not JsonObject item || item["type"]?.ToString() is not ("function" or "custom")
                || string.IsNullOrWhiteSpace(item["name"]?.ToString()))
                throw new ProtocolConversionException("Unsupported allowed_tools selection.");
            names.Add((item["namespace"]?.ToString() ?? "", item["name"]!.ToString(), item["type"]!.ToString()));
        }
        var filtered = new JsonArray();
        var matched = new HashSet<(string Namespace, string Name, string Type)>();
        var flattened = new HashSet<string>(StringComparer.Ordinal);
        foreach (var (tool, ns) in ResponsesTools(root))
        {
            if (tool["type"]?.ToString() is not ("function" or "custom")) continue;
            var name = tool["name"]?.ToString();
            if (string.IsNullOrWhiteSpace(name)) continue;
            // Output reconstruction also uses the original definitions. A disallowed tool
            // must not alias an allowed one when both names flatten to the same value.
            if (!flattened.Add(FlatToolName(ns, name))) throw new ProtocolConversionException("Tool names collide after conversion.");
            var identity = (ns ?? "", name, tool["type"]!.ToString());
            if (!names.Contains(identity)) continue;
            matched.Add(identity);
            var copy = (JsonObject)tool.DeepClone();
            copy["name"] = FlatToolName(ns, name);
            filtered.Add(copy);
        }
        if (!matched.SetEquals(names))
            throw new ProtocolConversionException("Allowed tool definitions are missing or unsupported.");
        if (mode == "required" && filtered.Count == 0)
            throw new ProtocolConversionException("Required allowed_tools has no supported matching tool.");
        var clone = (JsonObject)root.DeepClone();
        clone["tools"] = filtered;
        clone["tool_choice"] = filtered.Count == 0 ? "none" : mode;
        if (clone["input"] is JsonArray input)
            foreach (var item in input.OfType<JsonObject>())
                if (item["type"]?.ToString() is "additional_tools" or "tool_search_output") item.Remove("tools");
        return clone;
    }

    private static IEnumerable<(JsonObject Tool, string? Namespace)> ResponsesTools(JsonObject root)
    {
        var arrays = new List<JsonArray>();
        if (root["tools"] is JsonArray top) arrays.Add(top);
        if (root["input"] is JsonArray input)
            foreach (var item in input.OfType<JsonObject>())
                if (item["type"]?.ToString() is "additional_tools" or "tool_search_output" && item["tools"] is JsonArray extra)
                    arrays.Add(extra);
        foreach (var array in arrays)
            foreach (var entry in FlattenResponsesTools(array, null)) yield return entry;
    }

    private static IEnumerable<(JsonObject Tool, string? Namespace)> FlattenResponsesTools(JsonArray tools, string? ns)
    {
        foreach (var tool in tools.OfType<JsonObject>())
        {
            if (tool["type"]?.ToString() == "namespace" && tool["tools"] is JsonArray children)
            {
                foreach (var child in FlattenResponsesTools(children, tool["name"]?.ToString())) yield return child;
            }
            else yield return (tool, ns);
        }
    }

    public static void ConfigureResponsesTools(ChatToResponsesStreamState state, string requestBody)
    {
        if (JsonNode.Parse(requestBody) is not JsonObject root) return;
        foreach (var (tool, ns) in ResponsesTools(root))
        {
            var name = tool["name"]?.ToString();
            var type = tool["type"]?.ToString() ?? "function";
            if (type == "tool_search" && tool["execution"]?.ToString() != "server")
                state.ToolDefinitions["tool_search"] = new("tool_search", null, false, true);
            else if (!string.IsNullOrWhiteSpace(name) && type is "custom" or "function")
                state.ToolDefinitions[FlatToolName(ns, name)] = new(name, ns == "functions" ? null : ns, type == "custom");
        }
    }

    private static JsonObject ResponsesCall(string id, string callId, string name, string arguments,
        IReadOnlyDictionary<string, ResponsesToolDefinition> definitions)
    {
        var item = new JsonObject { ["id"] = id, ["status"] = "completed", ["call_id"] = callId };
        if (definitions.TryGetValue(name, out var definition))
        {
            if (definition.Search)
            {
                item["type"] = "tool_search_call";
                item["execution"] = "client";
                try { item["arguments"] = JsonNode.Parse(arguments) ?? new JsonObject(); }
                catch { item["arguments"] = new JsonObject(); }
                return item;
            }
            item["name"] = definition.Name;
            if (definition.Namespace is not null) item["namespace"] = definition.Namespace;
            if (definition.Custom)
            {
                item["type"] = "custom_tool_call";
                try { item["input"] = (JsonNode.Parse(arguments) as JsonObject)?["input"]?.ToString() ?? arguments; }
                catch { item["input"] = arguments; }
                return item;
            }
        }
        else item["name"] = name;
        item["type"] = "function_call";
        item["arguments"] = arguments;
        return item;
    }

    private static string BuildToolArgumentsDone(JsonObject item, int outputIndex)
    {
        if (item["type"]?.ToString() == "tool_search_call") return string.Empty;
        var custom = item["type"]?.ToString() == "custom_tool_call";
        var type = custom ? "response.custom_tool_call_input.done" : "response.function_call_arguments.done";
        var evt = new JsonObject
        {
            ["type"] = type, ["item_id"] = item["id"]?.DeepClone(), ["output_index"] = outputIndex,
            [custom ? "input" : "arguments"] = item[custom ? "input" : "arguments"]?.DeepClone()
        };
        return $"event: {type}\ndata: {evt.ToJsonString()}\n\n";
    }
}
