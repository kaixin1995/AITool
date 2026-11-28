using System.Text.Json;
using System.Text.Json.Nodes;
using AITool.Infrastructure.Common;

namespace AITool.Infrastructure.Google;

/// <summary>
/// Antigravity 额度响应解析：
/// <list type="bullet">
/// <item><description><c>v1internal:retrieveUserQuotaSummary</c>（含 5 小时 <c>5h</c> 与 7 天 <c>weekly</c> 分组双桶，推荐权威源）</description></item>
/// <item><description><c>v1internal:fetchAvailableModels</c> 的 <c>models[].quotaInfo</c>（旧缓存及摘要接口不可用时回退为两桶聚合）</description></item>
/// </list>
/// </summary>
public static class GoogleQuotaParser
{
    /// <summary>额度桶稳定标识（暴露给前端/巡检展示与禁用判定）。</summary>
    public const string ClaudeGptOssBucketId = "claude-gpt-oss";
    public const string GeminiBucketId = "gemini";
    public const string GeminiFiveHourBucketId = "gemini-5h";
    public const string GeminiWeeklyBucketId = "gemini-weekly";

    public const double FiveHourWindowSeconds = 5d * 3600d;
    public const double WeeklyWindowSeconds = 7d * 24d * 3600d;

    /// <summary>
    /// 单个额度桶窗口。
    /// </summary>
    public sealed record Window(
        string Id,
        string Label,
        double UsedPercent,
        string ResetLabel,
        DateTimeOffset? ResetAtUtc,
        double? LimitWindowSeconds = null);

    private enum QuotaBucket
    {
        ClaudeGptOss,
        Gemini,
    }

    private sealed record SummaryBucketData(
        string BucketId,
        string WindowKind,
        string DisplayName,
        double UsedPercent,
        DateTimeOffset? ResetAtUtc);

    /// <summary>
    /// 把 <c>fetchAvailableModels</c> 与可选的 <c>retrieveUserQuotaSummary</c> 合并为单个落库 JSON 快照。
    /// 若摘要为空或不合法（不含 <c>groups</c> 数组），原样保留 <paramref name="modelsJson"/>。
    /// </summary>
    public static string MergeQuotaPayloads(string modelsJson, string? summaryJson)
    {
        if (string.IsNullOrWhiteSpace(modelsJson) || string.IsNullOrWhiteSpace(summaryJson))
        {
            return modelsJson;
        }

        try
        {
            if (JsonNode.Parse(summaryJson) is not JsonObject summaryObj
                || summaryObj["groups"] is not JsonArray)
            {
                return modelsJson;
            }

            if (JsonNode.Parse(modelsJson) is not JsonObject modelsObj)
            {
                return modelsJson;
            }

            modelsObj["quotaSummary"] = summaryObj;
            return modelsObj.ToJsonString();
        }
        catch (JsonException)
        {
            return modelsJson;
        }
    }

    /// <summary>
    /// 解析缓存或上游原始响应并输出额度窗口列表。返回 null 表示响应中没有可用额度数据。
    /// </summary>
    public static IReadOnlyList<Window>? Parse(string rawJson)
    {
        if (string.IsNullOrWhiteSpace(rawJson))
        {
            return null;
        }

        try
        {
            using var doc = JsonDocument.Parse(rawJson);
            var root = doc.RootElement;
            if (root.ValueKind != JsonValueKind.Object)
            {
                return null;
            }

            var nowUtc = DateTimeOffset.UtcNow;
            var claudeMembers = new List<(double UsedPercent, DateTimeOffset? ResetAt)>();
            var geminiMembers = new List<(double UsedPercent, DateTimeOffset? ResetAt)>();
            ExtractModelMembers(root, claudeMembers, geminiMembers);

            var (summaryGeminiFiveHour, summaryGeminiWeekly, summaryClaudeMax) = ExtractSummaryBuckets(root, nowUtc);

            var windows = new List<Window>();
            if (claudeMembers.Count > 0)
            {
                AppendBucket(windows, ClaudeGptOssBucketId, "Claude/GPT-OSS 系列", claudeMembers, nowUtc);
            }
            else if (summaryClaudeMax is not null)
            {
                windows.Add(CreateWindow(
                    ClaudeGptOssBucketId,
                    "Claude/GPT-OSS 系列",
                    summaryClaudeMax.UsedPercent,
                    summaryClaudeMax.ResetAtUtc,
                    nowUtc));
            }

            if (summaryGeminiFiveHour is not null || summaryGeminiWeekly is not null)
            {
                if (summaryGeminiFiveHour is not null)
                {
                    windows.Add(CreateWindow(
                        GeminiFiveHourBucketId,
                        "Gemini 5H",
                        summaryGeminiFiveHour.UsedPercent,
                        summaryGeminiFiveHour.ResetAtUtc,
                        nowUtc,
                        FiveHourWindowSeconds));
                }

                if (summaryGeminiWeekly is not null)
                {
                    windows.Add(CreateWindow(
                        GeminiWeeklyBucketId,
                        "Gemini 周配额",
                        summaryGeminiWeekly.UsedPercent,
                        summaryGeminiWeekly.ResetAtUtc,
                        nowUtc,
                        WeeklyWindowSeconds));
                }
            }
            else
            {
                AppendBucket(windows, GeminiBucketId, "Gemini 系列", geminiMembers, nowUtc);
            }

            return windows.Count > 0 ? windows : null;
        }
        catch
        {
            return null;
        }
    }

    /// <summary>
    /// 判断额度窗口是否为 Gemini 系列桶（自动禁用与恢复仅看 Gemini 窗口）。
    /// </summary>
    public static bool IsGeminiBucket(string? windowId)
        => string.Equals(windowId, GeminiBucketId, StringComparison.OrdinalIgnoreCase)
           || string.Equals(windowId, GeminiFiveHourBucketId, StringComparison.OrdinalIgnoreCase)
           || string.Equals(windowId, GeminiWeeklyBucketId, StringComparison.OrdinalIgnoreCase);

    private static void ExtractModelMembers(
        JsonElement root,
        List<(double UsedPercent, DateTimeOffset? ResetAt)> claudeMembers,
        List<(double UsedPercent, DateTimeOffset? ResetAt)> geminiMembers)
    {
        if (!root.TryGetProperty("models", out var models) || models.ValueKind != JsonValueKind.Object)
        {
            return;
        }

        foreach (var property in models.EnumerateObject())
        {
            var bucket = ClassifyModel(property.Name);
            if (bucket is null)
            {
                continue;
            }

            if (property.Value.ValueKind != JsonValueKind.Object
                || !property.Value.TryGetProperty("quotaInfo", out var quota)
                || quota.ValueKind != JsonValueKind.Object)
            {
                continue;
            }

            DateTimeOffset? resetAt = null;
            if (quota.TryGetProperty("resetTime", out var resetTime)
                && resetTime.ValueKind == JsonValueKind.String
                && DateTimeOffset.TryParse(resetTime.GetString(), out var parsed))
            {
                resetAt = parsed.ToUniversalTime();
            }

            double remaining;
            if (quota.TryGetProperty("remainingFraction", out var fraction)
                && fraction.ValueKind == JsonValueKind.Number)
            {
                remaining = fraction.GetDouble();
            }
            else if (resetAt is not null)
            {
                // Proto3 JSON 省略值为 0 的标量字段：带有效 resetTime 但缺 remainingFraction 代表剩余 0（已耗尽 100%）。
                remaining = 0d;
            }
            else
            {
                // 既无 remainingFraction 也无有效 resetTime，视为无额度数据（不能默认 100% 触发自动禁用）。
                continue;
            }

            if (double.IsNaN(remaining) || double.IsInfinity(remaining))
            {
                continue;
            }

            var member = (Math.Clamp((1d - remaining) * 100d, 0d, 100d), resetAt);
            if (bucket == QuotaBucket.Gemini)
            {
                geminiMembers.Add(member);
            }
            else
            {
                claudeMembers.Add(member);
            }
        }
    }

    private static (SummaryBucketData? GeminiFiveHour, SummaryBucketData? GeminiWeekly, SummaryBucketData? ClaudeMax) ExtractSummaryBuckets(
        JsonElement root,
        DateTimeOffset nowUtc)
    {
        if (!TryGetSummaryGroups(root, out var groups))
        {
            return (null, null, null);
        }

        var mainGeminiBuckets = new List<SummaryBucketData>();
        var fallbackGeminiBuckets = new List<SummaryBucketData>();
        var thirdPartyBuckets = new List<SummaryBucketData>();

        foreach (var group in groups.EnumerateArray())
        {
            if (group.ValueKind != JsonValueKind.Object)
            {
                continue;
            }

            var groupName = group.TryGetProperty("displayName", out var dn) && dn.ValueKind == JsonValueKind.String
                ? dn.GetString() ?? string.Empty
                : string.Empty;

            if (!group.TryGetProperty("buckets", out var bucketsEl) || bucketsEl.ValueKind != JsonValueKind.Array)
            {
                continue;
            }

            var parsedBuckets = new List<SummaryBucketData>();
            foreach (var bucketEl in bucketsEl.EnumerateArray())
            {
                if (TryParseSummaryBucket(bucketEl) is { } parsed)
                {
                    parsedBuckets.Add(parsed);
                }
            }

            if (parsedBuckets.Count == 0)
            {
                continue;
            }

            var isThirdParty = ContainsAnyCI(groupName, "claude", "gpt", "3p")
                || parsedBuckets.Any(b => ContainsAnyCI(b.BucketId, "3p", "claude", "gpt"));
            if (isThirdParty)
            {
                thirdPartyBuckets.AddRange(parsedBuckets);
                continue;
            }

            var isSeparateArgon = ContainsAnyCI(groupName, "argon", "neon")
                || parsedBuckets.Any(b => ContainsAnyCI(b.BucketId, "argon", "neon"));
            if (isSeparateArgon)
            {
                fallbackGeminiBuckets.AddRange(parsedBuckets);
                continue;
            }

            var isGemini = ContainsAnyCI(groupName, "gemini")
                || parsedBuckets.Any(b => ContainsAnyCI(b.BucketId, "gemini"));
            if (isGemini)
            {
                mainGeminiBuckets.AddRange(parsedBuckets);
            }
        }

        var geminiSource = mainGeminiBuckets.Count > 0 ? mainGeminiBuckets : fallbackGeminiBuckets;
        var (fiveHour, weekly) = SplitGeminiSummaryWindows(geminiSource, nowUtc);
        var claudeMax = thirdPartyBuckets.Count > 0
            ? thirdPartyBuckets.OrderByDescending(b => b.UsedPercent).First()
            : null;
        return (fiveHour, weekly, claudeMax);
    }

    private static bool TryGetSummaryGroups(JsonElement root, out JsonElement groups)
    {
        if (root.TryGetProperty("quotaSummary", out var summary)
            && summary.ValueKind == JsonValueKind.Object
            && summary.TryGetProperty("groups", out groups)
            && groups.ValueKind == JsonValueKind.Array)
        {
            return true;
        }

        if (root.TryGetProperty("groups", out groups) && groups.ValueKind == JsonValueKind.Array)
        {
            return true;
        }

        groups = default;
        return false;
    }

    private static SummaryBucketData? TryParseSummaryBucket(JsonElement bucketEl)
    {
        if (bucketEl.ValueKind != JsonValueKind.Object)
        {
            return null;
        }

        if (bucketEl.TryGetProperty("disabled", out var disabledEl) && disabledEl.ValueKind == JsonValueKind.True)
        {
            return null;
        }

        DateTimeOffset? resetAt = null;
        if (bucketEl.TryGetProperty("resetTime", out var resetTimeEl)
            && resetTimeEl.ValueKind == JsonValueKind.String
            && DateTimeOffset.TryParse(resetTimeEl.GetString(), out var parsedReset))
        {
            resetAt = parsedReset.ToUniversalTime();
        }

        double remaining;
        if (bucketEl.TryGetProperty("remainingFraction", out var fractionEl)
            && fractionEl.ValueKind == JsonValueKind.Number)
        {
            remaining = fractionEl.GetDouble();
        }
        else if (resetAt is not null)
        {
            // Proto3 JSON 省略值为 0 的标量字段：带 resetTime 且缺 remainingFraction 代表已耗尽 0%。
            remaining = 0d;
        }
        else
        {
            return null;
        }

        if (double.IsNaN(remaining) || double.IsInfinity(remaining))
        {
            return null;
        }

        var bucketId = bucketEl.TryGetProperty("bucketId", out var idEl) && idEl.ValueKind == JsonValueKind.String
            ? idEl.GetString() ?? string.Empty
            : string.Empty;
        var windowKind = bucketEl.TryGetProperty("window", out var windowEl) && windowEl.ValueKind == JsonValueKind.String
            ? windowEl.GetString() ?? string.Empty
            : string.Empty;
        var displayName = bucketEl.TryGetProperty("displayName", out var nameEl) && nameEl.ValueKind == JsonValueKind.String
            ? nameEl.GetString() ?? string.Empty
            : string.Empty;

        return new SummaryBucketData(
            bucketId,
            windowKind,
            displayName,
            Math.Clamp((1d - remaining) * 100d, 0d, 100d),
            resetAt);
    }

    private static (SummaryBucketData? FiveHour, SummaryBucketData? Weekly) SplitGeminiSummaryWindows(
        List<SummaryBucketData> buckets,
        DateTimeOffset nowUtc)
    {
        if (buckets.Count == 0)
        {
            return (null, null);
        }

        var fiveHour = buckets
            .Where(IsFiveHourBucket)
            .OrderByDescending(b => b.UsedPercent)
            .ThenBy(b => b.ResetAtUtc)
            .FirstOrDefault();
        var weekly = buckets
            .Where(IsWeeklyBucket)
            .OrderByDescending(b => b.UsedPercent)
            .ThenBy(b => b.ResetAtUtc)
            .FirstOrDefault();

        foreach (var bucket in buckets)
        {
            if (IsWeeklyBucket(bucket) || IsFiveHourBucket(bucket))
            {
                continue;
            }

            if (bucket.ResetAtUtc is { } resetAt)
            {
                var remaining = resetAt - nowUtc;
                if (remaining > TimeSpan.FromHours(12))
                {
                    if (weekly is null || bucket.UsedPercent > weekly.UsedPercent)
                        weekly = bucket;
                }
                else
                {
                    if (fiveHour is null || bucket.UsedPercent > fiveHour.UsedPercent)
                        fiveHour = bucket;
                }
            }
        }

        return (fiveHour, weekly);
    }

    private static bool IsFiveHourBucket(SummaryBucketData bucket)
        => ContainsAnyCI(bucket.WindowKind, "5h", "hour")
           || ContainsAnyCI(bucket.BucketId, "5h", "hour")
           || ContainsAnyCI(bucket.DisplayName, "5h", "five hour");

    private static bool IsWeeklyBucket(SummaryBucketData bucket)
        => ContainsAnyCI(bucket.WindowKind, "week", "7d", "7_day", "7 day")
           || ContainsAnyCI(bucket.BucketId, "week", "7d", "7_day")
           || ContainsAnyCI(bucket.DisplayName, "week", "7 day");

    private static bool ContainsAnyCI(string source, params string[] tokens)
    {
        if (string.IsNullOrEmpty(source))
        {
            return false;
        }

        foreach (var token in tokens)
        {
            if (source.Contains(token, StringComparison.OrdinalIgnoreCase))
            {
                return true;
            }
        }

        return false;
    }

    private static QuotaBucket? ClassifyModel(string modelName)
    {
        if (modelName.StartsWith("gemini", StringComparison.OrdinalIgnoreCase))
        {
            return QuotaBucket.Gemini;
        }

        if (modelName.StartsWith("claude", StringComparison.OrdinalIgnoreCase)
            || modelName.StartsWith("gpt-oss", StringComparison.OrdinalIgnoreCase))
        {
            return QuotaBucket.ClaudeGptOss;
        }

        // 其余模型的 quotaInfo 属于上游噪声，不参与桶聚合。
        return null;
    }

    private static void AppendBucket(
        List<Window> windows,
        string id,
        string label,
        List<(double UsedPercent, DateTimeOffset? ResetAt)> members,
        DateTimeOffset nowUtc)
    {
        if (members.Count == 0)
        {
            return;
        }

        // 桶内成员共享同一额度，理论上同值；取最大已用（最保守），重置时间优先随该成员，缺省取任一非空值。
        var representative = members[0];
        foreach (var member in members)
        {
            if (member.UsedPercent > representative.UsedPercent
                || (representative.ResetAt is null && member.ResetAt is not null))
            {
                representative = member;
            }
        }

        var resetAt = representative.ResetAt ?? members.FirstOrDefault(m => m.ResetAt is not null).ResetAt;
        windows.Add(CreateWindow(id, label, representative.UsedPercent, resetAt, nowUtc));
    }

    private static Window CreateWindow(
        string id,
        string label,
        double usedPercent,
        DateTimeOffset? resetAt,
        DateTimeOffset nowUtc,
        double? limitWindowSeconds = null)
    {
        var resetLabel = resetAt is not null
            ? QuotaResetLabelFormatter.Format(resetAt.Value - nowUtc)
            : string.Empty;

        return new Window(id, label, usedPercent, resetLabel, resetAt, limitWindowSeconds);
    }
}
