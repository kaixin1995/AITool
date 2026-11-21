using System.Text.Json;
using System.Text.Json.Nodes;
using AITool.Application.Common;
using Microsoft.AspNetCore.Http;

namespace AITool.Web.Services;

/// <summary>
/// 开发者调用跟踪存储。
/// </summary>
public sealed class DeveloperInvocationTraceStore
{
    /// <summary>
    /// 最大保留记录数。
    /// </summary>
    private const int MaxEntryCount = 40;
    /// <summary>
    /// 调用记录保留时长。
    /// </summary>
    private static readonly TimeSpan EntryRetention = TimeSpan.FromMinutes(20);
    /// <summary>
    /// 单个报文在跟踪存储中的最大字符数（约 256KB 内存）。
    /// 大上下文请求可达数 MB，40 条记录 × 多个报文不封顶时是无界内存项；
    /// 截断仅影响调用追踪页展示，完整报文始终由诊断 dump 落盘兜底。
    /// </summary>
    private const int MaxStoredBodyChars = 128 * 1024;
    /// <summary>
    /// 并发访问锁对象。
    /// </summary>
    private readonly object _gate = new();
    /// <summary>
    /// 调用跟踪记录列表。
    /// </summary>
    private readonly LinkedList<DeveloperInvocationTraceEntry> _entries = [];
    /// <summary>
    /// 调用跟踪节点索引。
    /// </summary>
    private readonly Dictionary<Guid, LinkedListNode<DeveloperInvocationTraceEntry>> _nodes = [];

    /// <summary>
    /// 添加调用请求记录。
    /// </summary>
    public Guid AddRequest(DeveloperInvocationTraceRequest request)
    {
        var entry = new DeveloperInvocationTraceEntry
        {
            TraceId = Guid.NewGuid(),
            RequestId = request.RequestId,
            CreatedAt = DateTimeOffset.UtcNow,
            UpdatedAt = DateTimeOffset.UtcNow,
            Source = request.Source,
            UserAgent = request.UserAgent,
            ClientIp = request.ClientIp,
            ProtocolType = request.ProtocolType,
            RequestPath = request.RequestPath,
            RequestModel = request.RequestModel,
            RequestBody = CapBody(request.RequestBody),
            RequestHeaders = RedactHeaders(request.RequestHeaders),
            Status = "pending"
        };

        lock (_gate)
        {
            PurgeExpiredUnsafe();
            var node = _entries.AddFirst(entry);
            _nodes[entry.TraceId] = node;
            TrimUnsafe();
            return entry.TraceId;
        }
    }

    /// <summary>Complete a gateway-level failure without inventing an upstream attempt.</summary>
    public void CompleteRequestFailure(Guid traceId, int statusCode, string errorMessage, string responseBody)
    {
        lock (_gate)
        {
            PurgeExpiredUnsafe();
            if (!_nodes.TryGetValue(traceId, out var node)) return;
            node.Value.Status = "failed";
            node.Value.Stage = "completed";
            node.Value.StatusCode = statusCode;
            node.Value.ErrorMessage = errorMessage;
            node.Value.ResponseBody = CapBody(responseBody);
            node.Value.ResponseContentType = "application/json";
            node.Value.UpdatedAt = DateTimeOffset.UtcNow;
        }
    }

    /// <summary>Track route admission without counting it as an upstream attempt.</summary>
    public void MarkAcquiringSlot(Guid traceId, Guid siteId, string siteName, string model)
    {
        lock (_gate)
        {
            PurgeExpiredUnsafe();
            if (!_nodes.TryGetValue(traceId, out var node)) return;
            node.Value.Status = "pending";
            node.Value.Stage = "acquiring_slot";
            node.Value.StageStartedAt = DateTimeOffset.UtcNow;
            node.Value.TargetSiteId = siteId;
            node.Value.TargetSiteName = siteName;
            node.Value.AttemptedModel = model;
            node.Value.UpdatedAt = DateTimeOffset.UtcNow;
        }
    }

    /// <summary>Settle only unfinished work; retain completed upstream attempts and their results.</summary>
    public void CompletePendingRequest(Guid traceId, string status, int statusCode, string errorMessage)
    {
        lock (_gate)
        {
            PurgeExpiredUnsafe();
            if (!_nodes.TryGetValue(traceId, out var node)) return;
            var entry = node.Value;
            foreach (var attempt in entry.Attempts.Where(a => a.Status == "pending"))
            {
                attempt.Status = status;
                attempt.StatusCode = statusCode;
                attempt.ErrorMessage = errorMessage;
                attempt.UpdatedAt = DateTimeOffset.UtcNow;
            }
            if (entry.Status != "pending" && status != "canceled") return;
            entry.Status = status;
            entry.StatusCode = statusCode;
            entry.ErrorMessage = errorMessage;
            entry.Stage = "completed";
            entry.UpdatedAt = DateTimeOffset.UtcNow;
        }
    }

    /// <summary>
    /// 添加调用尝试记录。
    /// </summary>
    public Guid AddAttempt(Guid traceId, DeveloperInvocationAttempt attempt)
    {
        lock (_gate)
        {
            PurgeExpiredUnsafe();
            if (!_nodes.TryGetValue(traceId, out var node))
            {
                return Guid.Empty;
            }

            var traceAttempt = new DeveloperInvocationTraceAttempt
            {
                AttemptId = Guid.NewGuid(),
                CreatedAt = DateTimeOffset.UtcNow,
                UpdatedAt = DateTimeOffset.UtcNow,
                AttemptedModel = attempt.AttemptedModel,
                UpstreamProtocolType = attempt.UpstreamProtocolType,
                ForwardingMode = attempt.ForwardingMode,
                TargetSiteId = attempt.TargetSiteId,
                TargetSiteName = attempt.TargetSiteName,
                SourceRouteEntryId = attempt.SourceRouteEntryId,
                SourceRouteEntryName = attempt.SourceRouteEntryName,
                SourcePoolId = attempt.SourcePoolId,
                FallbackGroupId = attempt.FallbackGroupId,
                // 格式化转换后请求体，便于在调用追踪页与原始请求体并排对比，定位上游参数错误。
                PreparedRequestBody = CapBody(FormatBody(attempt.PreparedRequestBody)),
                PreparedRequestHeaders = attempt.PreparedRequestHeaders != null
                    ? RedactHeaders(attempt.PreparedRequestHeaders)
                    : [],
                Status = "pending"
            };
            node.Value.Stage = "forwarding";
            node.Value.StageStartedAt = DateTimeOffset.UtcNow;
            node.Value.Status = "pending";
            node.Value.Attempts.Add(traceAttempt);
            node.Value.AttemptedModel = traceAttempt.AttemptedModel;
            node.Value.UpstreamProtocolType = traceAttempt.UpstreamProtocolType;
            node.Value.TargetSiteId = traceAttempt.TargetSiteId;
            node.Value.TargetSiteName = traceAttempt.TargetSiteName;
            node.Value.PreparedRequestHeaders = RedactHeaders(traceAttempt.PreparedRequestHeaders);
            node.Value.UpdatedAt = DateTimeOffset.UtcNow;
            return traceAttempt.AttemptId;
        }
    }

    /// <summary>
    /// 完成一次调用尝试并回写结果。
    /// </summary>
    public void CompleteAttempt(Guid traceId, Guid attemptId, DeveloperInvocationResult result)
    {
        lock (_gate)
        {
            PurgeExpiredUnsafe();
            if (!_nodes.TryGetValue(traceId, out var node))
            {
                return;
            }

            var attempt = node.Value.Attempts.FirstOrDefault(x => x.AttemptId == attemptId);
            if (attempt is null)
            {
                return;
            }

            attempt.Status = result.Status;
            attempt.StatusCode = result.StatusCode;
            attempt.ErrorMessage = result.ErrorMessage;
            attempt.ResponseBody = CapBody(result.ResponseBody);
            attempt.ResponseContentType = result.ResponseContentType;
            attempt.IsStreaming = result.IsStreaming;
            attempt.InputTokens = result.InputTokens;
            attempt.CachedTokens = result.CachedTokens;
            attempt.OutputTokens = result.OutputTokens;
            attempt.TotalDurationMs = result.TotalDurationMs;
            attempt.UpdatedAt = DateTimeOffset.UtcNow;

            node.Value.AttemptedModel = attempt.AttemptedModel;
            node.Value.UpstreamProtocolType = attempt.UpstreamProtocolType;
            node.Value.TargetSiteId = attempt.TargetSiteId;
            node.Value.TargetSiteName = attempt.TargetSiteName;
            node.Value.Stage = "completed";
            node.Value.Status = result.Status;
            node.Value.StatusCode = result.StatusCode;
            node.Value.ErrorMessage = result.ErrorMessage;
            node.Value.ResponseBody = CapBody(result.ResponseBody);
            node.Value.ResponseContentType = result.ResponseContentType;
            node.Value.IsStreaming = result.IsStreaming;
            node.Value.InputTokens = result.InputTokens;
            node.Value.CachedTokens = result.CachedTokens;
            node.Value.OutputTokens = result.OutputTokens;
            node.Value.TotalDurationMs = result.TotalDurationMs;
            node.Value.UpdatedAt = DateTimeOffset.UtcNow;
        }
    }

    /// <summary>
    /// 返回当前调用记录列表。
    /// </summary>
    public IReadOnlyList<DeveloperInvocationTraceEntry> List()
    {
        lock (_gate)
        {
            PurgeExpiredUnsafe();
            return _entries.Select(Clone).ToList();
        }
    }

    /// <summary>
    /// 按跟踪标识获取调用记录。
    /// </summary>
    public DeveloperInvocationTraceEntry? Get(Guid traceId)
    {
        lock (_gate)
        {
            PurgeExpiredUnsafe();
            return _nodes.TryGetValue(traceId, out var node) ? Clone(node.Value) : null;
        }
    }

    /// <summary>
    /// 清理过期记录。
    /// </summary>
    private void PurgeExpiredUnsafe()
    {
        var expireBefore = DateTimeOffset.UtcNow - EntryRetention;
        while (_entries.Last is { } last && last.Value.CreatedAt < expireBefore)
        {
            _nodes.Remove(last.Value.TraceId);
            _entries.RemoveLast();
        }
    }

    /// <summary>
    /// 裁剪超出上限的记录。
    /// </summary>
    private void TrimUnsafe()
    {
        while (_entries.Count > MaxEntryCount)
        {
            var last = _entries.Last;
            if (last is null)
            {
                break;
            }

            _nodes.Remove(last.Value.TraceId);
            _entries.RemoveLast();
        }
    }

    /// <summary>
    /// 复制调用记录。
    /// </summary>
    private static DeveloperInvocationTraceEntry Clone(DeveloperInvocationTraceEntry entry)
    {
        return new DeveloperInvocationTraceEntry
        {
            TraceId = entry.TraceId,
            RequestId = entry.RequestId,
            CreatedAt = entry.CreatedAt,
            UpdatedAt = entry.UpdatedAt,
            Source = entry.Source,
            UserAgent = entry.UserAgent,
            ClientIp = entry.ClientIp,
            ProtocolType = entry.ProtocolType,
            UpstreamProtocolType = entry.UpstreamProtocolType,
            RequestPath = entry.RequestPath,
            RequestModel = entry.RequestModel,
            AttemptedModel = entry.AttemptedModel,
            TargetSiteId = entry.TargetSiteId,
            TargetSiteName = entry.TargetSiteName,
            RequestBody = entry.RequestBody,
            RequestHeaders = RedactHeaders(entry.RequestHeaders),
            PreparedRequestHeaders = entry.PreparedRequestHeaders != null
                ? RedactHeaders(entry.PreparedRequestHeaders)
                : [],
            Status = entry.Status,
            Stage = entry.Stage,
            StageStartedAt = entry.StageStartedAt,
            StatusCode = entry.StatusCode,
            ErrorMessage = entry.ErrorMessage,
            ResponseBody = entry.ResponseBody,
            ResponseContentType = entry.ResponseContentType,
            IsStreaming = entry.IsStreaming,
            InputTokens = entry.InputTokens,
            CachedTokens = entry.CachedTokens,
            OutputTokens = entry.OutputTokens,
            TotalDurationMs = entry.TotalDurationMs,
            Attempts = entry.Attempts.Select(CloneAttempt).ToList()
        };
    }

    /// <summary>
    /// 复制调用尝试记录。
    /// </summary>
    private static DeveloperInvocationTraceAttempt CloneAttempt(DeveloperInvocationTraceAttempt attempt)
    {
        return new DeveloperInvocationTraceAttempt
        {
            AttemptId = attempt.AttemptId,
            CreatedAt = attempt.CreatedAt,
            UpdatedAt = attempt.UpdatedAt,
            AttemptedModel = attempt.AttemptedModel,
            UpstreamProtocolType = attempt.UpstreamProtocolType,
            ForwardingMode = attempt.ForwardingMode,
            TargetSiteId = attempt.TargetSiteId,
            TargetSiteName = attempt.TargetSiteName,
            SourceRouteEntryId = attempt.SourceRouteEntryId,
            SourceRouteEntryName = attempt.SourceRouteEntryName,
            SourcePoolId = attempt.SourcePoolId,
            FallbackGroupId = attempt.FallbackGroupId,
            PreparedRequestBody = attempt.PreparedRequestBody,
            PreparedRequestHeaders = attempt.PreparedRequestHeaders != null
                ? RedactHeaders(attempt.PreparedRequestHeaders)
                : [],
            Status = attempt.Status,
            StatusCode = attempt.StatusCode,
            ErrorMessage = attempt.ErrorMessage,
            ResponseBody = attempt.ResponseBody,
            ResponseContentType = attempt.ResponseContentType,
            IsStreaming = attempt.IsStreaming,
            InputTokens = attempt.InputTokens,
            CachedTokens = attempt.CachedTokens,
            OutputTokens = attempt.OutputTokens,
            TotalDurationMs = attempt.TotalDurationMs
        };
    }

    /// <summary>
    /// 提取请求头。
    /// </summary>
    public static Dictionary<string, string> CaptureHeaders(IHeaderDictionary headers)
    {
        var safe = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        foreach (var (key, value) in headers)
            if (!string.IsNullOrWhiteSpace(key)) safe[key] = IsSafeHeader(key) ? value.ToString() : "[REDACTED]";
        return safe;
    }

    private static bool IsSafeHeader(string name) => name.Equals("User-Agent", StringComparison.OrdinalIgnoreCase)
        || name.Equals("Content-Type", StringComparison.OrdinalIgnoreCase)
        || name.Equals("Accept", StringComparison.OrdinalIgnoreCase)
        || name.Equals("anthropic-version", StringComparison.OrdinalIgnoreCase);

    public static Dictionary<string, string> RedactHeaders(IReadOnlyDictionary<string, string>? headers)
    {
        var safe = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        if (headers is null) return safe;
        foreach (var (key, value) in headers)
        {
            if (string.IsNullOrWhiteSpace(key)) continue;
            safe[key] = IsSafeHeader(key) ? value : "[REDACTED]";
        }
        return safe;
    }

    /// <summary>
    /// 格式化请求或响应内容。
    /// <para>
    /// 直接存原始报文：缩进重序列化会让正文膨胀 2-3 倍，40 条跟踪记录常驻内存显著偏高；
    /// 展示层（调用追踪页 bodyText / JsonDiffView）已按需解析并缩进展示，非 JSON 文本（SSE 等）两侧行为一致。
    /// </para>
    /// </summary>
    public static string FormatBody(string body)
    {
        if (string.IsNullOrWhiteSpace(body))
        {
            return string.Empty;
        }

        return body;
    }

    /// <summary>
    /// 超过 <see cref="MaxStoredBodyChars"/> 的报文截断存储，末尾附标记指向诊断 dump 取完整报文。
    /// </summary>
    public static string CapBody(string? body)
    {
        if (string.IsNullOrEmpty(body) || body.Length <= MaxStoredBodyChars)
        {
            return body ?? string.Empty;
        }

        return body[..MaxStoredBodyChars]
            + $"\n... [跟踪存储截断：原始 {body.Length} 字符，保留 {MaxStoredBodyChars}；可检查诊断 dump（也可能截断或未保存）]";
    }

    /// <summary>
    /// 精简调用详情正文：保留 JSON 结构，仅收缩超长字符串值，供调试页面展示使用。
    /// </summary>
    public static string SummarizeBody(string body)
    {
        if (string.IsNullOrWhiteSpace(body))
        {
            return string.Empty;
        }

        try
        {
            var node = JsonNode.Parse(body);
            SummarizeJsonNode(node);
            return node?.ToJsonString(JsonSerializerPresets.WriteIndented) ?? body;
        }
        catch
        {
            // 非 JSON 响应体保持原样，避免精简展示破坏文本、SSE 等诊断内容。
            return body;
        }
    }

    private static void SummarizeJsonNode(JsonNode? node)
    {
        switch (node)
        {
            case JsonObject jsonObject:
                foreach (var property in jsonObject.ToList())
                {
                    if (TrySummarizeString(property.Value, out var summarized))
                    {
                        jsonObject[property.Key] = summarized;
                        continue;
                    }

                    SummarizeJsonNode(property.Value);
                }
                break;
            case JsonArray jsonArray:
                for (var index = 0; index < jsonArray.Count; index++)
                {
                    var item = jsonArray[index];
                    if (TrySummarizeString(item, out var summarized))
                    {
                        jsonArray[index] = summarized;
                        continue;
                    }

                    SummarizeJsonNode(item);
                }
                break;
        }
    }

    private static bool TrySummarizeString(JsonNode? node, out string summarized)
    {
        summarized = string.Empty;
        if (node is not JsonValue value
            || !value.TryGetValue<string>(out var text)
            || text.Length <= 200)
        {
            return false;
        }

        summarized = $"{text[..100]}…(省略{text.Length - 120}字符){text[^20..]}";
        return true;
    }
}

/// <summary>
/// 开发者调用请求信息。
/// </summary>
public sealed class DeveloperInvocationTraceRequest
{
    /// <summary>
    /// 请求标识。
    /// </summary>
    public Guid RequestId { get; set; }
    /// <summary>
    /// 来源。
    /// </summary>
    public string Source { get; set; } = string.Empty;
    /// <summary>
    /// 用户代理。
    /// </summary>
    public string UserAgent { get; set; } = string.Empty;
    /// <summary>
    /// 客户端 IP。
    /// </summary>
    public string ClientIp { get; set; } = string.Empty;
    /// <summary>
    /// 协议类型。
    /// </summary>
    public string ProtocolType { get; set; } = string.Empty;
    /// <summary>
    /// 请求路径。
    /// </summary>
    public string RequestPath { get; set; } = string.Empty;
    /// <summary>
    /// 请求模型名称。
    /// </summary>
    public string RequestModel { get; set; } = string.Empty;
    /// <summary>
    /// 请求体。
    /// </summary>
    public string RequestBody { get; set; } = string.Empty;
    /// <summary>
    /// 请求头。
    /// </summary>
    public Dictionary<string, string> RequestHeaders { get; set; } = [];
}

/// <summary>
/// 开发者调用尝试信息。
/// </summary>
public sealed class DeveloperInvocationAttempt
{
    /// <summary>
    /// 尝试调用的模型。
    /// </summary>
    public string AttemptedModel { get; set; } = string.Empty;
    /// <summary>
    /// 上游协议类型。
    /// </summary>
    public string UpstreamProtocolType { get; set; } = string.Empty;
    /// <summary>
    /// 转发模式。
    /// </summary>
    public string ForwardingMode { get; set; } = string.Empty;
    /// <summary>
    /// 目标站点标识。
    /// </summary>
    public Guid? TargetSiteId { get; set; }
    /// <summary>
    /// 目标站点名称。
    /// </summary>
    public string TargetSiteName { get; set; } = string.Empty;
    /// <summary>Referenced route entry identity, without forwarding credentials.</summary>
    public Guid? SourceRouteEntryId { get; set; }
    public string? SourceRouteEntryName { get; set; }
    public Guid? SourcePoolId { get; set; }
    public Guid? FallbackGroupId { get; set; }
    /// <summary>
    /// 转换后实际发给上游的请求体（兼容中转场景的最终 payload）。
    /// 透传场景下与原始请求体基本一致；转换场景下是协议转换后的结果，排查上游参数错误（如 1210）的关键。
    /// </summary>
    public string PreparedRequestBody { get; set; } = string.Empty;
    /// <summary>
    /// 重写/模拟后实际发往上游站点的请求头。
    /// </summary>
    public IReadOnlyDictionary<string, string>? PreparedRequestHeaders { get; set; }
}

/// <summary>
/// 开发者调用结果。
/// </summary>
public sealed class DeveloperInvocationResult
{
    /// <summary>
    /// 状态。
    /// </summary>
    public string Status { get; set; } = string.Empty;
    /// <summary>
    /// 状态码。
    /// </summary>
    public int StatusCode { get; set; }
    /// <summary>
    /// 错误信息。
    /// </summary>
    public string ErrorMessage { get; set; } = string.Empty;
    /// <summary>
    /// 响应体。
    /// </summary>
    public string ResponseBody { get; set; } = string.Empty;
    /// <summary>
    /// 响应内容类型。
    /// </summary>
    public string ResponseContentType { get; set; } = string.Empty;
    /// <summary>
    /// 是否为流式响应。
    /// </summary>
    public bool IsStreaming { get; set; }
    /// <summary>
    /// 输入 Token 数。
    /// </summary>
    public int InputTokens { get; set; }
    /// <summary>
    /// 缓存 Token 数。
    /// </summary>
    public int CachedTokens { get; set; }
    /// <summary>
    /// 输出 Token 数。
    /// </summary>
    public int OutputTokens { get; set; }
    /// <summary>
    /// 总耗时（毫秒）。
    /// </summary>
    public int TotalDurationMs { get; set; }
}

/// <summary>
/// 开发者调用跟踪条目。
/// </summary>
public sealed class DeveloperInvocationTraceEntry
{
    /// <summary>
    /// 跟踪标识。
    /// </summary>
    public Guid TraceId { get; set; }
    /// <summary>
    /// 请求标识。
    /// </summary>
    public Guid RequestId { get; set; }
    /// <summary>
    /// 创建时间。
    /// </summary>
    public DateTimeOffset CreatedAt { get; set; }
    /// <summary>
    /// 更新时间。
    /// </summary>
    public DateTimeOffset UpdatedAt { get; set; }
    /// <summary>
    /// 来源。
    /// </summary>
    public string Source { get; set; } = string.Empty;
    /// <summary>
    /// 用户代理。
    /// </summary>
    public string UserAgent { get; set; } = string.Empty;
    /// <summary>
    /// 客户端 IP。
    /// </summary>
    public string ClientIp { get; set; } = string.Empty;
    /// <summary>
    /// 协议类型。
    /// </summary>
    public string ProtocolType { get; set; } = string.Empty;
    /// <summary>
    /// 上游协议类型。
    /// </summary>
    public string UpstreamProtocolType { get; set; } = string.Empty;
    /// <summary>
    /// 请求路径。
    /// </summary>
    public string RequestPath { get; set; } = string.Empty;
    /// <summary>
    /// 请求模型名称。
    /// </summary>
    public string RequestModel { get; set; } = string.Empty;
    /// <summary>
    /// 尝试调用的模型。
    /// </summary>
    public string AttemptedModel { get; set; } = string.Empty;
    /// <summary>
    /// 目标站点标识。
    /// </summary>
    public Guid? TargetSiteId { get; set; }
    /// <summary>
    /// 目标站点名称。
    /// </summary>
    public string TargetSiteName { get; set; } = string.Empty;
    /// <summary>
    /// 请求体。
    /// </summary>
    public string RequestBody { get; set; } = string.Empty;
    /// <summary>
    /// 请求头。
    /// </summary>
    public Dictionary<string, string> RequestHeaders { get; set; } = [];
    /// <summary>
    /// 重写/模拟后发往上游的请求头（取自最新尝试）。
    /// </summary>
    public Dictionary<string, string> PreparedRequestHeaders { get; set; } = [];
    /// <summary>
    /// 状态。
    /// </summary>
    public string Status { get; set; } = string.Empty;
    /// <summary>Current request stage, independent of upstream attempts.</summary>
    public string Stage { get; set; } = "received";
    /// <summary>When the current stage started.</summary>
    public DateTimeOffset? StageStartedAt { get; set; }

    /// <summary>
    /// 状态码。
    /// </summary>
    public int StatusCode { get; set; }
    /// <summary>
    /// 错误信息。
    /// </summary>
    public string ErrorMessage { get; set; } = string.Empty;
    /// <summary>
    /// 响应体。
    /// </summary>
    public string ResponseBody { get; set; } = string.Empty;
    /// <summary>
    /// 响应内容类型。
    /// </summary>
    public string ResponseContentType { get; set; } = string.Empty;
    /// <summary>
    /// 是否为流式响应。
    /// </summary>
    public bool IsStreaming { get; set; }
    /// <summary>
    /// 输入 Token 数。
    /// </summary>
    public int InputTokens { get; set; }
    /// <summary>
    /// 缓存 Token 数。
    /// </summary>
    public int CachedTokens { get; set; }
    /// <summary>
    /// 输出 Token 数。
    /// </summary>
    public int OutputTokens { get; set; }
    /// <summary>
    /// 总耗时（毫秒）。
    /// </summary>
    public int TotalDurationMs { get; set; }
    /// <summary>
    /// 尝试记录列表。
    /// </summary>
    public List<DeveloperInvocationTraceAttempt> Attempts { get; set; } = [];
}

/// <summary>
/// 开发者调用尝试记录。
/// </summary>
public sealed class DeveloperInvocationTraceAttempt
{
    /// <summary>
    /// 调用尝试标识。
    /// </summary>
    public Guid AttemptId { get; set; }
    /// <summary>
    /// 创建时间。
    /// </summary>
    public DateTimeOffset CreatedAt { get; set; }
    /// <summary>
    /// 更新时间。
    /// </summary>
    public DateTimeOffset UpdatedAt { get; set; }
    /// <summary>
    /// 尝试调用的模型。
    /// </summary>
    public string AttemptedModel { get; set; } = string.Empty;
    /// <summary>
    /// 上游协议类型。
    /// </summary>
    public string UpstreamProtocolType { get; set; } = string.Empty;
    /// <summary>
    /// 转发模式。
    /// </summary>
    public string ForwardingMode { get; set; } = string.Empty;
    /// <summary>
    /// 目标站点标识。
    /// </summary>
    public Guid? TargetSiteId { get; set; }
    /// <summary>
    /// 目标站点名称。
    /// </summary>
    public string TargetSiteName { get; set; } = string.Empty;
    /// <summary>Referenced route entry identity, without forwarding credentials.</summary>
    public Guid? SourceRouteEntryId { get; set; }
    public string? SourceRouteEntryName { get; set; }
    public Guid? SourcePoolId { get; set; }
    public Guid? FallbackGroupId { get; set; }
    /// <summary>
    /// 转换后实际发给上游的请求体（兼容中转场景的最终 payload）。
    /// 透传场景下与原始请求体基本一致；转换场景下是协议转换后的结果，排查上游参数错误（如 1210）的关键。
    /// </summary>
    public string PreparedRequestBody { get; set; } = string.Empty;
    /// <summary>
    /// 重写/模拟后实际发往上游站点的请求头。
    /// </summary>
    public Dictionary<string, string> PreparedRequestHeaders { get; set; } = [];
    /// <summary>
    /// 状态。
    /// </summary>
    public string Status { get; set; } = string.Empty;
    /// <summary>
    /// 状态码。
    /// </summary>
    public int StatusCode { get; set; }
    /// <summary>
    /// 错误信息。
    /// </summary>
    public string ErrorMessage { get; set; } = string.Empty;
    /// <summary>
    /// 响应体。
    /// </summary>
    public string ResponseBody { get; set; } = string.Empty;
    /// <summary>
    /// 响应内容类型。
    /// </summary>
    public string ResponseContentType { get; set; } = string.Empty;
    /// <summary>
    /// 是否为流式响应。
    /// </summary>
    public bool IsStreaming { get; set; }
    /// <summary>
    /// 输入 Token 数。
    /// </summary>
    public int InputTokens { get; set; }
    /// <summary>
    /// 缓存 Token 数。
    /// </summary>
    public int CachedTokens { get; set; }
    /// <summary>
    /// 输出 Token 数。
    /// </summary>
    public int OutputTokens { get; set; }
    /// <summary>
    /// 总耗时（毫秒）。
    /// </summary>
    public int TotalDurationMs { get; set; }
}
