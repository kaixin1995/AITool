using AITool.Application.Networking;
using System.Diagnostics;
using System.Net.Http.Headers;
using System.Text;
using System.Text.Json;
using AITool.Application.Proxy;
using AITool.Application.Sites;
using AITool.Application.UsageLogs;
using AITool.Infrastructure.Google;
using AITool.Infrastructure.Persistence;
using AITool.Infrastructure.Proxy;
using AITool.Protocol;
using AITool.Web.Services;
using Microsoft.AspNetCore.Http.Features;
using Microsoft.AspNetCore.Mvc;

namespace AITool.Web.Controllers.Admin;

/// <summary>
/// 调试对话页的模型选择项，包含模型标识、显示名称和可用站点数量。
/// </summary>
public sealed class ChatModelItem
{
    /// <summary>
    /// 模型标识。
    /// </summary>
    public Guid ModelId { get; set; }
    /// <summary>
    /// 显示名称。
    /// </summary>
    public string DisplayName { get; set; } = string.Empty;
    /// <summary>
    /// 可用站点数量。
    /// </summary>
    public int AvailableSiteCount { get; set; }
}

/// <summary>
/// 聊天页模型下的候选站点模型项。
/// </summary>
public sealed class ChatModelTargetItem
{
    /// <summary>
    /// 站点模型映射标识。
    /// </summary>
    public Guid MappingId { get; set; }
    /// <summary>
    /// 模型标识。
    /// </summary>
    public Guid ModelId { get; set; }
    /// <summary>
    /// 模型显示名称。
    /// </summary>
    public string ModelDisplayName { get; set; } = string.Empty;
    /// <summary>
    /// 站点名称。
    /// </summary>
    public string SiteName { get; set; } = string.Empty;
    /// <summary>
    /// 站点模型名称。
    /// </summary>
    public string SiteModelName { get; set; } = string.Empty;
}

/// <summary>
/// 单次路由尝试的结果，记录该次尝试调用的站点、模型、状态和 Token 用量。
/// </summary>
public sealed class ChatAttemptResult
{
    /// <summary>
    /// 尝试序号。
    /// </summary>
    public int AttemptIndex { get; set; }
    /// <summary>
    /// 站点名称。
    /// </summary>
    public string SiteName { get; set; } = string.Empty;
    /// <summary>
    /// 尝试调用的模型名称。
    /// </summary>
    public string AttemptedModel { get; set; } = string.Empty;
    /// <summary>
    /// 站点侧模型名称。
    /// </summary>
    public string SiteModelName { get; set; } = string.Empty;
    /// <summary>
    /// 请求状态。
    /// </summary>
    public string Status { get; set; } = string.Empty;
    /// <summary>
    /// 错误信息。
    /// </summary>
    public string ErrorMessage { get; set; } = string.Empty;
    /// <summary>
    /// 是否为最终结果。
    /// </summary>
    public bool IsFinalResult { get; set; }
    /// <summary>
    /// 是否流式返回。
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
    /// Token 总数。
    /// </summary>
    public int TotalTokens { get; set; }
    /// <summary>
    /// 首 Token 延迟（毫秒）。
    /// </summary>
    public int FirstTokenLatencyMs { get; set; }
    /// <summary>
    /// 总耗时（毫秒）。
    /// </summary>
    public int TotalDurationMs { get; set; }
    /// <summary>
    /// 请求体内容。
    /// </summary>
    public string RequestBody { get; set; } = string.Empty;
    /// <summary>
    /// 响应体内容。
    /// </summary>
    public string ResponseBody { get; set; } = string.Empty;
}

/// <summary>
/// 发送调试对话消息的请求参数，指定目标模型、消息内容和输出模式。
/// </summary>
public sealed class ChatSendRequest
{
    /// <summary>
    /// 支持的思考强度选项。
    /// </summary>
    public static readonly string[] ValidReasoningEfforts = ["low", "medium", "high", "xhigh","max"];

    /// <summary>
    /// 模型标识。
    /// </summary>
    public Guid ModelId { get; set; }
    /// <summary>
    /// 选中的站点模型映射标识。
    /// </summary>
    public Guid MappingId { get; set; }
    /// <summary>
    /// 用户消息内容。
    /// </summary>
    public string Message { get; set; } = string.Empty;
    /// <summary>
    /// 是否开启思考。
    /// </summary>
    public bool EnableReasoning { get; set; }
    /// <summary>
    /// 是否开启流式输出。
    /// </summary>
    public bool EnableStreaming { get; set; }
    /// <summary>
    /// 思考强度。
    /// </summary>
    public string ReasoningEffort { get; set; } = "high";
}

/// <summary>
/// 调试对话请求的最终响应，包含返回内容、思考内容、Token 用量和所有尝试详情。
/// </summary>
public sealed class ChatSendResult
{
    /// <summary>
    /// 是否成功。
    /// </summary>
    public bool Success { get; set; }
    /// <summary>
    /// 请求标识。
    /// </summary>
    public Guid? RequestId { get; set; }
    /// <summary>
    /// 返回内容。
    /// </summary>
    public string Content { get; set; } = string.Empty;
    /// <summary>
    /// 思考内容。
    /// </summary>
    public string ReasoningContent { get; set; } = string.Empty;
    /// <summary>
    /// 错误信息。
    /// </summary>
    public string? Error { get; set; }
    /// <summary>
    /// 耗时（毫秒）。
    /// </summary>
    public long DurationMs { get; set; }
    /// <summary>
    /// 是否启用思考。
    /// </summary>
    public bool ReasoningEnabled { get; set; }
    /// <summary>
    /// 是否流式返回。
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
    /// Token 总数。
    /// </summary>
    public int TotalTokens { get; set; }
    /// <summary>
    /// 首 Token 延迟（毫秒）。
    /// </summary>
    public int FirstTokenLatencyMs { get; set; }
    /// <summary>
    /// 总耗时（毫秒）。
    /// </summary>
    public int TotalDurationMs { get; set; }
    /// <summary>
    /// 尝试详情。
    /// </summary>
    public List<ChatAttemptResult> Attempts { get; set; } = [];
}

/// <summary>
/// 流式对话转发的内部结果，记录流式响应的拼接内容、Token 用量和原始请求/响应体。
/// </summary>
internal sealed class ChatStreamForwardResult
{
    /// <summary>
    /// 是否成功。
    /// </summary>
    public bool Success { get; set; }
    /// <summary>
    /// 是否收到过有效内容。
    /// </summary>
    public bool HadAnyContent { get; set; }
    /// <summary>
    /// 返回内容。
    /// </summary>
    public string Content { get; set; } = string.Empty;
    /// <summary>
    /// 思考内容。
    /// </summary>
    public string ReasoningContent { get; set; } = string.Empty;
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
    /// 首 Token 延迟（毫秒）。
    /// </summary>
    public int FirstTokenLatencyMs { get; set; }
    /// <summary>
    /// 总耗时（毫秒）。
    /// </summary>
    public int TotalDurationMs { get; set; }
    /// <summary>
    /// 错误信息。
    /// </summary>
    public string ErrorMessage { get; set; } = string.Empty;
    /// <summary>
    /// 状态码。
    /// </summary>
    public int StatusCode { get; set; }
    /// <summary>
    /// 请求体内容。
    /// </summary>
    public string RequestBody { get; set; } = string.Empty;
    /// <summary>
    /// 响应体内容。
    /// </summary>
    public string ResponseBody { get; set; } = string.Empty;
}

/// <summary>
/// 调试对话控制器，提供模型选择和非流式/流式调试请求功能。
/// </summary>
[ApiController]
[Route("api/admin/chat")]
public sealed class ChatApiController : ControllerBase
{
    /// <summary>
    /// 数据库上下文。
    /// </summary>
    private readonly AppDbContext _dbContext;
    /// <summary>
    /// 代理转发服务。
    /// </summary>
    private readonly IProxyForwardService _forwardService;
    /// <summary>
    /// 路由熔断状态存储。
    /// </summary>
    private readonly RouteCircuitStateStore _circuitStore;
    /// <summary>
    /// 用量日志服务。
    /// </summary>
    private readonly IUsageLogService _usageLogService;
    /// <summary>
    /// 代理元数据缓存。
    /// </summary>
    private readonly ProxyRequestMetadataCache _metadataCache;
    /// <summary>
    /// HttpClient 工厂。
    /// </summary>
    private readonly IHttpClientFactory _httpClientFactory;
    /// <summary>
    /// 模型并发限制器。
    /// </summary>
    private readonly ModelConcurrencyLimiter _concurrencyLimiter;
    private readonly GoogleCredentialRefreshService _googleCredentialRefreshService;
    private readonly IForwardNetworkPolicyResolver? _networkPolicies;
    private readonly INetworkTransport? _networkTransport;
    private readonly AccountSessionIsolationService? _sessionIsolation;
    private AccountSessionIsolationContext? _sessionContext;

    /// <summary>
    /// 创建调试对话控制器。
    /// </summary>
    public ChatApiController(
        AppDbContext dbContext,
        IProxyForwardService forwardService,
        RouteCircuitStateStore circuitStore,
        IUsageLogService usageLogService,
        ProxyRequestMetadataCache metadataCache,
        IHttpClientFactory httpClientFactory,
        ModelConcurrencyLimiter concurrencyLimiter,
        GoogleCredentialRefreshService googleCredentialRefreshService,
        IForwardNetworkPolicyResolver? networkPolicies = null,
        INetworkTransport? networkTransport = null,
        AccountSessionIsolationService? sessionIsolation = null)
    {
        _dbContext = dbContext;
        _forwardService = forwardService;
        _circuitStore = circuitStore;
        _usageLogService = usageLogService;
        _metadataCache = metadataCache;
        _httpClientFactory = httpClientFactory;
        _concurrencyLimiter = concurrencyLimiter;
        _googleCredentialRefreshService = googleCredentialRefreshService;
        _networkPolicies = networkPolicies;
        _networkTransport = networkTransport;
        _sessionIsolation = sessionIsolation;
    }

    private void CaptureSession(string originalBody)
    {
        var scope = "admin:" + (User?.FindFirst("sub")?.Value
            ?? User?.FindFirst(global::System.Security.Claims.ClaimTypes.NameIdentifier)?.Value ?? "admin");
        _sessionContext = AccountSessionIsolationService.Capture(scope,
            HttpContext?.Request.Headers ?? new HeaderDictionary(), originalBody, Guid.NewGuid().ToString("N"));
    }

    private async Task<ProxyForwardRequest> PrepareForwardAsync(ProxyForwardRequest request, CancellationToken ct)
    {
        request.RefreshTargetApiKeyAsync = CreateCredentialRefreshCallback(request.ManagedSource, request.SiteId);
        request.InvalidateTargetCredentialAsync = CreateCredentialInvalidationCallback(request.ManagedSource);
        if (_sessionIsolation is null) return request;
        if (_sessionContext is null) CaptureSession(request.RequestBody);
        var isolated = await _sessionIsolation.ApplyAsync(_sessionContext!, request.AccountIdentity,
            request.ProtocolType, ProxyProtocolBridge.IsAntigravityTarget(request.TargetBaseUrl),
            request.PreparedRequestBody ?? request.RequestBody, request.ForwardHeaders, ct);
        request.PreparedRequestBody = isolated.PreparedRequestBody;
        request.ForwardHeaders = isolated.ForwardHeaders;
        return request;
    }

    private Func<string, CancellationToken, Task<string?>>? CreateCredentialRefreshCallback(string? source, Guid? siteId)
    {
        if (siteId is not { } id || id == Guid.Empty) return null;
        if (string.Equals(source, "Codex", StringComparison.OrdinalIgnoreCase))
            return (token, ct) => HttpContext.RequestServices.GetRequiredService<CodexCredentialRefreshService>().RefreshAsync(id, token, ct);
        if (string.Equals(source, "Google", StringComparison.OrdinalIgnoreCase))
            return (token, ct) => _googleCredentialRefreshService.RefreshAsync(id, token, ct);
        if (string.Equals(source, "kimi_oauth", StringComparison.OrdinalIgnoreCase))
            return (token, ct) => HttpContext.RequestServices.GetRequiredService<KimiCredentialRefreshService>().RefreshAsync(id, token, ct);
        if (string.Equals(source, "device_oauth", StringComparison.OrdinalIgnoreCase))
            return (token, ct) => HttpContext.RequestServices.GetRequiredService<DeviceOAuthCredentialRefreshService>().RefreshAsync(id, token, ct);
        return null;
    }

    private Func<string, object?, CancellationToken, Task>? CreateCredentialInvalidationCallback(string? source)
    {
        if (!new[] { "Codex", "Google", "kimi_oauth", "xai_oauth", "device_oauth" }
            .Contains(source, StringComparer.OrdinalIgnoreCase)) return null;
        return (token, snapshot, ct) => HttpContext.RequestServices.GetRequiredService<ForwardOAuthInvalidationService>()
            .InvalidateAsync(token, snapshot, ct);
    }

    private Func<CancellationToken, Task>? CreateCredentialDisableCallback(
        string managedSource,
        Guid siteId)
    {
        if (string.Equals(managedSource, "Google", StringComparison.OrdinalIgnoreCase))
        {
            return cancellationToken => _googleCredentialRefreshService.DisableAsync(
                siteId,
                "chat-403",
                cancellationToken);
        }

        return null;
    }

    /// <summary>
    /// 获取可调试的模型列表。
    /// </summary>
    [HttpGet("models")]
    public async Task<IActionResult> GetModels(CancellationToken cancellationToken)
    {
        var models = await _metadataCache.GetChatModelsAsync(cancellationToken);
        return Ok(models);
    }

    /// <summary>
    /// 获取聊天页可选的全部站点模型候选。
    /// </summary>
    [HttpGet("targets")]
    public async Task<IActionResult> GetTargets(CancellationToken cancellationToken)
    {
        var targets = await _metadataCache.GetChatTargetsAsync(cancellationToken);
        return Ok(targets.Select(x => new ChatModelTargetItem
        {
            MappingId = x.MappingId,
            ModelId = x.ModelId,
            ModelDisplayName = x.ModelDisplayName,
            SiteName = x.SiteName,
            SiteModelName = x.SiteModelName
        }));
    }

    /// <summary>
    /// 获取指定模型下可选的站点模型候选。
    /// </summary>
    [HttpGet("models/{modelId:guid}/targets")]
    public async Task<IActionResult> GetModelTargets(Guid modelId, CancellationToken cancellationToken)
    {
        var targets = await _metadataCache.GetChatTargetsAsync(modelId, cancellationToken);
        return Ok(targets.Select(x => new ChatModelTargetItem
        {
            MappingId = x.MappingId,
            ModelId = x.ModelId,
            ModelDisplayName = x.ModelDisplayName,
            SiteName = x.SiteName,
            SiteModelName = x.SiteModelName
        }));
    }

    /// <summary>
    /// 发送非流式调试请求。
    /// </summary>
    [HttpPost("send")]
    public async Task<IActionResult> Send([FromBody] ChatSendRequest request, CancellationToken cancellationToken)
    {
        CaptureSession(JsonSerializer.Serialize(request));
        if (string.IsNullOrWhiteSpace(request.Message))
            return BadRequest(new { message = "消息不能为空" });

        if (request.ModelId == Guid.Empty)
            return BadRequest(new { message = "请选择模型" });

        var sw = Stopwatch.StartNew();
        var model = await _metadataCache.GetEnabledModelAsync(request.ModelId, cancellationToken);

        if (model is null)
            return Ok(new ChatSendResult { Success = false, Error = "模型不存在或已禁用", ReasoningEnabled = request.EnableReasoning });

        var runtimeSettings = await _metadataCache.GetRuntimeSettingsAsync(cancellationToken);
        var allRoutes = await _metadataCache.GetRouteTargetsForModelAsync(model.ModelName, cancellationToken);
        var concurrencyMode = (ConcurrencyAcquireMode)runtimeSettings.ConcurrencyMode;
        var concurrencyQueueTimeout = TimeSpan.FromSeconds(runtimeSettings.ConcurrencyQueueTimeoutSeconds);

        if (request.MappingId != Guid.Empty)
        {
            var selectedTarget = await ResolveSelectedTargetAsync(request.ModelId, request.MappingId, cancellationToken);
            if (selectedTarget is null)
            {
                return Ok(new ChatSendResult { Success = false, Error = "所选站点模型不存在或已禁用", ReasoningEnabled = request.EnableReasoning });
            }

            return await SendSingleTargetAsync(request, model, runtimeSettings, concurrencyMode, concurrencyQueueTimeout, selectedTarget, cancellationToken);
        }

        if (allRoutes.Count > 0)
        {
            var requestId = Guid.NewGuid();
            var attemptIndex = 0;
            var routeIndex = -1;
            var attempts = new List<ChatAttemptResult>();

            foreach (var route in allRoutes)
            {
                routeIndex++;
                if (_circuitStore.IsBlocked(route.CircuitKey))
                    continue;

                attemptIndex++;
                // 调试对话与代理主链路共用同一套并发占用统计，确保调试页看到的是全局真实占用。
                using var concurrencyHandle = await _concurrencyLimiter.AcquireAsync(
                    HttpContext.RequestServices,
                    route.SiteKeyId ?? route.SiteId,
                    route.SiteModelName,
                    concurrencyMode,
                    concurrencyQueueTimeout,
                    cancellationToken,
                    displaySiteId: route.SiteId);

                if (!concurrencyHandle.Acquired)
                {
                    continue;
                }

                var requestBody = BuildChatRequestBody(route.ProtocolType, route.SiteModelName, request.Message, request.EnableReasoning, false, request.ReasoningEffort);
                // Responses 协议（如 Codex）需按目标 URL 剔除上游不接受的参数。
                // 注意：Normalize 后 Codex 请求体的 stream 会被强制改成 true（上游要求），
                // 但客户端是非流式调用。RequestBody 必须保留 Normalize 前的原始请求体（stream=false），
                // 否则 ForwardAsync 的 IsStreamingRequest 会误判为流式，走流式路径导致非流式调用拿不到聚合结果。
                string preparedRequestBody = requestBody;
                var isGeminiRoute = string.Equals(route.ProtocolType, "Gemini", StringComparison.OrdinalIgnoreCase);
                if (string.Equals(route.ProtocolType, "Responses", StringComparison.OrdinalIgnoreCase))
                {
                    preparedRequestBody = ProxyProtocolBridge.NormalizeResponsesBody(requestBody, ProxyProtocolBridge.IsCodexTarget(route.BaseUrl));
                }
                else if (isGeminiRoute)
                {
                    // Gemini 上游：OpenAI 形态请求体经协议桥转换为 v1internal 封套。
                    preparedRequestBody = ProxyProtocolBridge.PrepareRequestBody(
                        "OpenAI", "Gemini", requestBody, route.SiteModelName, false,
                        null, route.BaseUrl, null, isPassthrough: false, isCompact: false,
                        geminiProjectId: route.GoogleProjectId);
                }
                var isAntigravity = ProxyProtocolBridge.IsAntigravityTarget(route.BaseUrl);
                var effectiveEmulation = !string.IsNullOrWhiteSpace(route.ClientEmulation) && !string.Equals(route.ClientEmulation, Domain.Sites.ClientEmulationConstants.None, StringComparison.OrdinalIgnoreCase)
                    ? route.ClientEmulation
                    : (isGeminiRoute ? Domain.Sites.ClientEmulationConstants.Antigravity : Domain.Sites.ClientEmulationConstants.None);

                var chatForwardHeaders = ClientEmulationEngine.ResolveHeaders(
                    effectiveEmulation,
                    route.ExtraHeaders,
                    route.SiteModelName,
                    route.GoogleProjectId,
                    isAntigravity);

                var forwardResult = await _forwardService.ForwardAsync(await PrepareForwardAsync(new ProxyForwardRequest
                {
                    TargetBaseUrl = route.BaseUrl,
                    TargetEndpointPathMode = route.EndpointPathMode,
                    TargetApiKey = route.ApiKey,
                    ProtocolType = route.ProtocolType,
                    TargetModelName = route.SiteModelName,
                    RequestBody = requestBody,
                    PreparedRequestBody = preparedRequestBody,
                    EnableStreaming = false,
                    RequestTimeoutSeconds = runtimeSettings.ProxyRequestTimeoutSeconds,
                    RetryCount = runtimeSettings.ProxyRetryCount,
                    RateLimitRetryCount = runtimeSettings.RateLimitRetryCount,
                    ForwardHeaders = chatForwardHeaders,
                    EgressProxyUrl = route.EgressProxyUrl,
                    AccountIdentity = route.AccountIdentity,
                    SiteId = route.SiteId, ManagedSource = route.ManagedSource,
                    DisableTargetCredentialAsync = CreateCredentialDisableCallback(route.ManagedSource, route.SiteId),
                    TargetPath = isGeminiRoute
                        ? "/v1internal:streamGenerateContent?alt=sse"
                        : string.Equals(route.ProtocolType, "Responses", StringComparison.OrdinalIgnoreCase)
                            ? SiteEndpointPathResolver.ResolvePath(route.EndpointPathMode, "responses")
                            : null
                }, cancellationToken), cancellationToken);

                attempts.Add(BuildAttemptResult(attemptIndex, route.SiteName, route.UpstreamModelName, route.SiteModelName, forwardResult, forwardResult.Success, requestBody, forwardResult.ResponseBody ?? ""));
                var canFallback = !forwardResult.Success
                    && allRoutes.Skip(routeIndex + 1).Any(candidate => !_circuitStore.IsBlocked(candidate.CircuitKey));

                await _usageLogService.LogAsync(new UsageLogEntry
                {
                    RequestId = requestId,
                    ProtocolType = route.ProtocolType,
                    ForwardingMode = "direct",
                    RequestModel = model.ModelName,
                    AttemptedModel = route.UpstreamModelName,
                    TargetSiteId = route.SiteId,
                    Status = forwardResult.Success ? "success" : "fail",
                    Source = "chat",
                    RetryCount = forwardResult.Success ? attemptIndex - 1 : attemptIndex,
                    RateLimitRetries = forwardResult.RateLimitRetryCount,
                    AttemptIndex = attemptIndex,
                    IsFinalResult = forwardResult.Success || !canFallback,
                    FallbackTriggered = canFallback,
                    ErrorMessage = forwardResult.Success ? string.Empty : (forwardResult.ErrorMessage ?? string.Empty),
                    HttpStatusCode = forwardResult.StatusCode > 0 ? forwardResult.StatusCode : null,
                    InputTokens = forwardResult.InputTokens,
                    CachedTokens = forwardResult.CachedTokens,
                    OutputTokens = forwardResult.OutputTokens,
                    IsStreaming = false,
                    FirstTokenLatencyMs = forwardResult.FirstTokenLatencyMs,
                    StreamDurationMs = forwardResult.StreamDurationMs,
                    TotalDurationMs = forwardResult.TotalDurationMs,
                    ReasoningEffort = request.EnableReasoning ? request.ReasoningEffort : string.Empty,
                    RequestedAt = DateTimeOffset.UtcNow
                }, cancellationToken);

                if (forwardResult.Success)
                {
                    sw.Stop();
                    _circuitStore.Succeed(route.CircuitKey);
                    var payload = ExtractChatPayload(forwardResult.ResponseBody ?? string.Empty, route.ProtocolType);
                    return Ok(BuildSuccessResult(requestId, payload.Content, payload.ReasoningContent, request.EnableReasoning, false, forwardResult, attempts, sw.ElapsedMilliseconds));
                }

                _circuitStore.Block(route.CircuitKey, new CircuitRouteMeta(route.SiteName, route.SiteModelName));
            }

            sw.Stop();
            return Ok(new ChatSendResult
            {
                Success = false,
                RequestId = requestId,
                Error = "所有路由站点均请求失败",
                DurationMs = sw.ElapsedMilliseconds,
                ReasoningEnabled = request.EnableReasoning,
                IsStreaming = false,
                Attempts = attempts
            });
        }

        return await SendFallback(request, model, runtimeSettings, concurrencyMode, concurrencyQueueTimeout, cancellationToken);
    }

    /// <summary>
    /// 发送流式调试请求。
    /// </summary>
    [HttpPost("send-stream")]
    public async Task SendStream([FromBody] ChatSendRequest request, CancellationToken cancellationToken)
    {
        CaptureSession(JsonSerializer.Serialize(request));
        Response.StatusCode = StatusCodes.Status200OK;
        Response.ContentType = "text/event-stream; charset=utf-8";
        Response.Headers.CacheControl = "no-cache, no-transform";
        Response.Headers["X-Accel-Buffering"] = "no";
        HttpContext.Features.Get<IHttpResponseBodyFeature>()?.DisableBuffering();
        await Response.StartAsync(cancellationToken);
        await Response.Body.FlushAsync(cancellationToken);

        if (string.IsNullOrWhiteSpace(request.Message))
        {
            await WriteSseEventAsync("error", new { message = "消息不能为空" }, cancellationToken);
            return;
        }

        if (request.ModelId == Guid.Empty)
        {
            await WriteSseEventAsync("error", new { message = "请选择模型" }, cancellationToken);
            return;
        }

        var model = await _metadataCache.GetEnabledModelAsync(request.ModelId, cancellationToken);

        if (model is null)
        {
            await WriteSseEventAsync("error", new { message = "模型不存在或已禁用" }, cancellationToken);
            return;
        }

        var runtimeSettings = await _metadataCache.GetRuntimeSettingsAsync(cancellationToken);
        var allRoutes = await _metadataCache.GetRouteTargetsForModelAsync(model.ModelName, cancellationToken);
        var concurrencyMode = (ConcurrencyAcquireMode)runtimeSettings.ConcurrencyMode;
        var concurrencyQueueTimeout = TimeSpan.FromSeconds(runtimeSettings.ConcurrencyQueueTimeoutSeconds);

        if (request.MappingId != Guid.Empty)
        {
            var selectedTarget = await ResolveSelectedTargetAsync(request.ModelId, request.MappingId, cancellationToken);
            if (selectedTarget is null)
            {
                await WriteSseEventAsync("error", new { message = "所选站点模型不存在或已禁用" }, cancellationToken);
                return;
            }

            await SendStreamSingleTargetAsync(request, model, runtimeSettings, concurrencyMode, concurrencyQueueTimeout, selectedTarget, cancellationToken);
            return;
        }

        if (allRoutes.Count == 0)
        {
            await SendStreamFallbackAsync(request, model, runtimeSettings, concurrencyMode, concurrencyQueueTimeout, cancellationToken);
            return;
        }

        var requestId = Guid.NewGuid();
        var attemptIndex = 0;
        var routeIndex = -1;
        var attempts = new List<ChatAttemptResult>();

        foreach (var route in allRoutes)
        {
            routeIndex++;
            if (_circuitStore.IsBlocked(route.CircuitKey))
                continue;

            attemptIndex++;
            // 调试对话与代理主链路共用同一套并发占用统计，确保调试页看到的是全局真实占用。
            using var concurrencyHandle = await _concurrencyLimiter.AcquireAsync(
                HttpContext.RequestServices,
                route.SiteKeyId ?? route.SiteId,
                route.SiteModelName,
                concurrencyMode,
                concurrencyQueueTimeout,
                cancellationToken,
                displaySiteId: route.SiteId);

            if (!concurrencyHandle.Acquired)
            {
                continue;
            }

            var streamResult = await ForwardStreamAsync(
                route.ProtocolType,
                route.BaseUrl,
                route.EndpointPathMode,
                route.ApiKey,
                route.SiteModelName,
                request.Message,
                request.EnableReasoning,
                request.ReasoningEffort,
                async chunk => await WriteSseEventAsync("token", new { content = chunk }, cancellationToken),
                async chunk => await WriteSseEventAsync("reasoning", new { content = chunk }, cancellationToken),
                runtimeSettings.ProxyRequestTimeoutSeconds,
                ClientEmulationEngine.ResolveHeaders(
                    route.ClientEmulation,
                    route.ExtraHeaders,
                    route.SiteModelName,
                    route.GoogleProjectId,
                    ProxyProtocolBridge.IsAntigravityTarget(route.BaseUrl)),
                cancellationToken,
                googleProjectId: route.GoogleProjectId,
                egressProxyUrl: route.EgressProxyUrl, accountIdentity: route.AccountIdentity, siteId: route.SiteId, managedSource: route.ManagedSource);

            var attemptResult = BuildAttemptResult(
                attemptIndex,
                route.SiteName,
                route.UpstreamModelName,
                route.SiteModelName,
                new ProxyForwardResult
                {
                    Success = streamResult.Success,
                    InputTokens = streamResult.InputTokens,
                    CachedTokens = streamResult.CachedTokens,
                    OutputTokens = streamResult.OutputTokens,
                    IsStreaming = true,
                    FirstTokenLatencyMs = streamResult.FirstTokenLatencyMs,
                    TotalDurationMs = streamResult.TotalDurationMs,
                    ErrorMessage = streamResult.ErrorMessage,
                    StatusCode = streamResult.StatusCode
                },
                streamResult.Success,
                streamResult.RequestBody,
                streamResult.ResponseBody);
            attempts.Add(attemptResult);
            var canFallback = !streamResult.Success
                && !streamResult.HadAnyContent
                && allRoutes.Skip(routeIndex + 1).Any(candidate => !_circuitStore.IsBlocked(candidate.CircuitKey));

            await _usageLogService.LogAsync(new UsageLogEntry
            {
                RequestId = requestId,
                ProtocolType = route.ProtocolType,
                RequestModel = model.ModelName,
                AttemptedModel = route.UpstreamModelName,
                TargetSiteId = route.SiteId,
                Status = streamResult.Success ? "success" : "fail",
                Source = "chat",
                RetryCount = streamResult.Success ? attemptIndex - 1 : attemptIndex,
                AttemptIndex = attemptIndex,
                IsFinalResult = streamResult.Success || !canFallback,
                FallbackTriggered = canFallback,
                ErrorMessage = streamResult.Success ? string.Empty : streamResult.ErrorMessage,
                HttpStatusCode = streamResult.StatusCode > 0 ? streamResult.StatusCode : null,
                InputTokens = streamResult.InputTokens,
                CachedTokens = streamResult.CachedTokens,
                OutputTokens = streamResult.OutputTokens,
                IsStreaming = true,
                FirstTokenLatencyMs = streamResult.FirstTokenLatencyMs,
                StreamDurationMs = 0,
                TotalDurationMs = streamResult.TotalDurationMs,
                ReasoningEffort = request.EnableReasoning ? request.ReasoningEffort : string.Empty,
                RequestedAt = DateTimeOffset.UtcNow
            }, cancellationToken);

            if (streamResult.Success)
            {
                var finalResult = new ChatSendResult
                {
                    Success = true,
                    RequestId = requestId,
                    Content = streamResult.Content,
                    ReasoningContent = streamResult.ReasoningContent,
                    DurationMs = streamResult.TotalDurationMs,
                    ReasoningEnabled = request.EnableReasoning,
                    IsStreaming = true,
                    InputTokens = streamResult.InputTokens,
                    CachedTokens = streamResult.CachedTokens,
                    OutputTokens = streamResult.OutputTokens,
                    TotalTokens = streamResult.InputTokens + streamResult.CachedTokens + streamResult.OutputTokens,
                    FirstTokenLatencyMs = streamResult.FirstTokenLatencyMs,
                    TotalDurationMs = streamResult.TotalDurationMs,
                    Attempts = attempts
                };
                await WriteSseEventAsync("meta", finalResult, cancellationToken);
                await WriteSseEventAsync("done", new { requestId }, cancellationToken);
                _circuitStore.Succeed(route.CircuitKey);
                return;
            }

            _circuitStore.Block(route.CircuitKey, new CircuitRouteMeta(route.SiteName, route.SiteModelName));
            if (streamResult.HadAnyContent)
            {
                await WriteSseEventAsync("error", new { message = streamResult.ErrorMessage }, cancellationToken);
                return;
            }
        }

        await WriteSseEventAsync("error", new { message = "所有路由站点均请求失败", attempts }, cancellationToken);
    }

    /// <summary>
    /// 使用兜底映射发送非流式请求。
    /// </summary>
    private async Task<IActionResult> SendFallback(
        ChatSendRequest request,
        CachedEnabledModel model,
        CachedProxyRuntimeSettings runtimeSettings,
        ConcurrencyAcquireMode concurrencyMode,
        TimeSpan concurrencyQueueTimeout,
        CancellationToken cancellationToken)
    {
        var mapping = await _metadataCache.GetFallbackTargetAsync(request.ModelId, cancellationToken);

        if (mapping is null)
            return Ok(new ChatSendResult { Success = false, Error = "该模型没有可用的站点映射", ReasoningEnabled = request.EnableReasoning });

        return await SendSingleTargetAsync(request, model, runtimeSettings, concurrencyMode, concurrencyQueueTimeout, mapping, cancellationToken);
    }

    /// <summary>
    /// 使用兜底映射发送流式请求。
    /// </summary>
    private async Task SendStreamFallbackAsync(
        ChatSendRequest request,
        CachedEnabledModel model,
        CachedProxyRuntimeSettings runtimeSettings,
        ConcurrencyAcquireMode concurrencyMode,
        TimeSpan concurrencyQueueTimeout,
        CancellationToken cancellationToken)
    {
        var mapping = await _metadataCache.GetFallbackTargetAsync(request.ModelId, cancellationToken);

        if (mapping is null)
        {
            await WriteSseEventAsync("error", new { message = "该模型没有可用的站点映射" }, cancellationToken);
            return;
        }

        await SendStreamSingleTargetAsync(request, model, runtimeSettings, concurrencyMode, concurrencyQueueTimeout, mapping, cancellationToken);
    }

    /// <summary>
    /// 将前端选中的站点模型解析为可直发目标。
    /// </summary>
    private async Task<CachedFallbackTarget?> ResolveSelectedTargetAsync(Guid modelId, Guid mappingId, CancellationToken cancellationToken)
    {
        var targets = await _metadataCache.GetChatTargetsAsync(modelId, cancellationToken);
        var selectedTarget = targets.FirstOrDefault(x => x.MappingId == mappingId);
        if (selectedTarget is null)
        {
            return null;
        }

        return new CachedFallbackTarget
        {
            ModelId = modelId,
            SiteId = selectedTarget.SiteId,
            // 复制多 Key 身份：直发也要用选中 Key 的独立并发额度和熔断身份键。
            SiteKeyId = selectedTarget.SiteKeyId,
            CircuitKey = selectedTarget.CircuitKey,
            SiteName = selectedTarget.SiteName,
            ProtocolType = selectedTarget.ProtocolType,
            BaseUrl = selectedTarget.BaseUrl,
            // EndpointPathMode 必须复制：Codex 隐藏站点为 versioned-base，
            // 缺失会回落到 standard-root，导致 URL 变成 /codex/v1/responses（多出 /v1/，被 Cloudflare 拦截）。
            EndpointPathMode = selectedTarget.EndpointPathMode,
            ApiKey = selectedTarget.ApiKey,
            SiteModelName = selectedTarget.SiteModelName,
            // ExtraHeaders 必须复制：Codex 的 Originator / Chatgpt-Account-Id / User-Agent，
            // 缺失会让上游请求不带任何 Codex 专属头，触发 Cloudflare 拦截页。
            ClientEmulation = selectedTarget.ClientEmulation,
            EgressProxyUrl = selectedTarget.EgressProxyUrl,
            AccountIdentity = selectedTarget.AccountIdentity,
            GoogleProjectId = selectedTarget.GoogleProjectId,
            ManagedSource = selectedTarget.ManagedSource,
            ExtraHeaders = selectedTarget.ExtraHeaders
        };
    }

    /// <summary>
    /// 对单个站点模型执行非流式直发，并保留统一并发统计口径。
    /// </summary>
    private async Task<IActionResult> SendSingleTargetAsync(
        ChatSendRequest request,
        CachedEnabledModel model,
        CachedProxyRuntimeSettings runtimeSettings,
        ConcurrencyAcquireMode concurrencyMode,
        TimeSpan concurrencyQueueTimeout,
        CachedFallbackTarget mapping,
        CancellationToken cancellationToken)
    {
        var sw = Stopwatch.StartNew();
        var requestId = Guid.NewGuid();

        // 直发到指定站点模型时也要进入统一并发统计，避免聊天页与开发者并发检测口径不一致。
        using var concurrencyHandle = await _concurrencyLimiter.AcquireAsync(
            HttpContext.RequestServices,
            mapping.SiteKeyId ?? mapping.SiteId,
            mapping.SiteModelName,
            concurrencyMode,
            concurrencyQueueTimeout,
            cancellationToken,
            displaySiteId: mapping.SiteId);

        if (!concurrencyHandle.Acquired)
        {
            return Ok(new ChatSendResult
            {
                Success = false,
                RequestId = requestId,
                Error = "该模型当前无可用并发槽位",
                DurationMs = sw.ElapsedMilliseconds,
                ReasoningEnabled = request.EnableReasoning,
                IsStreaming = false
            });
        }

        var requestBody = BuildChatRequestBody(mapping.ProtocolType, mapping.SiteModelName, request.Message, request.EnableReasoning, false, request.ReasoningEffort);
        // Responses 协议（如 Codex）需按目标 URL 剔除上游不接受的参数（max_output_tokens / metadata 等），
        // 否则会返回 {"detail":"Unsupported parameter: xxx"}（400）。
        // RequestBody 保留 Normalize 前的原始请求体（stream=false），避免 ForwardAsync 误判为流式。
        string preparedRequestBody = requestBody;
        var isGeminiMapping = string.Equals(mapping.ProtocolType, "Gemini", StringComparison.OrdinalIgnoreCase);
        if (string.Equals(mapping.ProtocolType, "Responses", StringComparison.OrdinalIgnoreCase))
        {
            preparedRequestBody = ProxyProtocolBridge.NormalizeResponsesBody(requestBody, ProxyProtocolBridge.IsCodexTarget(mapping.BaseUrl));
        }
        else if (isGeminiMapping)
        {
            preparedRequestBody = ProxyProtocolBridge.PrepareRequestBody(
                "OpenAI", "Gemini", requestBody, mapping.SiteModelName, false,
                null, mapping.BaseUrl, null, isPassthrough: false, isCompact: false,
                geminiProjectId: mapping.GoogleProjectId);
        }
        var isMappingAntigravity = ProxyProtocolBridge.IsAntigravityTarget(mapping.BaseUrl);
        var effectiveMappingEmulation = !string.IsNullOrWhiteSpace(mapping.ClientEmulation) && !string.Equals(mapping.ClientEmulation, Domain.Sites.ClientEmulationConstants.None, StringComparison.OrdinalIgnoreCase)
            ? mapping.ClientEmulation
            : (isGeminiMapping ? Domain.Sites.ClientEmulationConstants.Antigravity : Domain.Sites.ClientEmulationConstants.None);

        var mappingForwardHeaders = ClientEmulationEngine.ResolveHeaders(
            effectiveMappingEmulation,
            mapping.ExtraHeaders,
            mapping.SiteModelName,
            mapping.GoogleProjectId,
            isMappingAntigravity);

        var forwardResult = await _forwardService.ForwardAsync(await PrepareForwardAsync(new ProxyForwardRequest
        {
            TargetBaseUrl = mapping.BaseUrl,
            TargetEndpointPathMode = mapping.EndpointPathMode,
            TargetApiKey = mapping.ApiKey,
            ProtocolType = mapping.ProtocolType,
            TargetModelName = mapping.SiteModelName,
            RequestBody = requestBody,
            PreparedRequestBody = preparedRequestBody,
            EnableStreaming = false,
            RequestTimeoutSeconds = runtimeSettings.ProxyRequestTimeoutSeconds,
            RetryCount = runtimeSettings.ProxyRetryCount,
                    RateLimitRetryCount = runtimeSettings.RateLimitRetryCount,
            ForwardHeaders = mappingForwardHeaders,
            EgressProxyUrl = mapping.EgressProxyUrl,
            AccountIdentity = mapping.AccountIdentity,
            SiteId = mapping.SiteId, ManagedSource = mapping.ManagedSource,
            DisableTargetCredentialAsync = CreateCredentialDisableCallback(mapping.ManagedSource, mapping.SiteId),
            TargetPath = isGeminiMapping
                ? "/v1internal:streamGenerateContent?alt=sse"
                : string.Equals(mapping.ProtocolType, "Responses", StringComparison.OrdinalIgnoreCase)
                    ? SiteEndpointPathResolver.ResolvePath(mapping.EndpointPathMode, "responses")
                    : null
        }, cancellationToken), cancellationToken);

        sw.Stop();

        await _usageLogService.LogAsync(new UsageLogEntry
        {
            RequestId = requestId,
            ProtocolType = mapping.ProtocolType,
            ForwardingMode = "direct",
            RequestModel = model.ModelName,
            AttemptedModel = mapping.SiteModelName,
            TargetSiteId = mapping.SiteId,
            Status = forwardResult.Success ? "success" : "fail",
            Source = "chat",
            RetryCount = 0,
            AttemptIndex = 1,
            IsFinalResult = true,
            FallbackTriggered = false,
            ErrorMessage = forwardResult.Success ? string.Empty : (forwardResult.ErrorMessage ?? string.Empty),
            HttpStatusCode = forwardResult.StatusCode > 0 ? forwardResult.StatusCode : null,
            InputTokens = forwardResult.InputTokens,
            CachedTokens = forwardResult.CachedTokens,
            OutputTokens = forwardResult.OutputTokens,
            IsStreaming = false,
            FirstTokenLatencyMs = forwardResult.FirstTokenLatencyMs,
            StreamDurationMs = forwardResult.StreamDurationMs,
            TotalDurationMs = forwardResult.TotalDurationMs,
            ReasoningEffort = request.EnableReasoning ? request.ReasoningEffort : string.Empty,
            RequestedAt = DateTimeOffset.UtcNow
        }, cancellationToken);

        var attempts = new List<ChatAttemptResult>
        {
            BuildAttemptResult(1, mapping.SiteName, mapping.SiteModelName, mapping.SiteModelName, forwardResult, true, requestBody, forwardResult.ResponseBody ?? "")
        };

        if (!forwardResult.Success)
        {
            return Ok(new ChatSendResult
            {
                Success = false,
                RequestId = requestId,
                Error = forwardResult.ErrorMessage ?? "上游请求失败",
                DurationMs = sw.ElapsedMilliseconds,
                ReasoningEnabled = request.EnableReasoning,
                IsStreaming = false,
                Attempts = attempts
            });
        }

        var payload = ExtractChatPayload(forwardResult.ResponseBody ?? string.Empty, mapping.ProtocolType);
        return Ok(BuildSuccessResult(requestId, payload.Content, payload.ReasoningContent, request.EnableReasoning, false, forwardResult, attempts, sw.ElapsedMilliseconds));
    }

    /// <summary>
    /// 对单个站点模型执行流式直发，并保留统一并发统计口径。
    /// </summary>
    private async Task SendStreamSingleTargetAsync(
        ChatSendRequest request,
        CachedEnabledModel model,
        CachedProxyRuntimeSettings runtimeSettings,
        ConcurrencyAcquireMode concurrencyMode,
        TimeSpan concurrencyQueueTimeout,
        CachedFallbackTarget mapping,
        CancellationToken cancellationToken)
    {
        var requestId = Guid.NewGuid();

        // 直发到指定站点模型时也要进入统一并发统计，避免聊天页与开发者并发检测口径不一致。
        using var concurrencyHandle = await _concurrencyLimiter.AcquireAsync(
            HttpContext.RequestServices,
            mapping.SiteKeyId ?? mapping.SiteId,
            mapping.SiteModelName,
            concurrencyMode,
            concurrencyQueueTimeout,
            cancellationToken,
            displaySiteId: mapping.SiteId);

        if (!concurrencyHandle.Acquired)
        {
            await WriteSseEventAsync("error", new { message = "该模型当前无可用并发槽位" }, cancellationToken);
            return;
        }

        var streamResult = await ForwardStreamAsync(
            mapping.ProtocolType,
            mapping.BaseUrl,
            mapping.EndpointPathMode,
            mapping.ApiKey,
            mapping.SiteModelName,
            request.Message,
            request.EnableReasoning,
            request.ReasoningEffort,
            async chunk => await WriteSseEventAsync("token", new { content = chunk }, cancellationToken),
            async chunk => await WriteSseEventAsync("reasoning", new { content = chunk }, cancellationToken),
            runtimeSettings.ProxyRequestTimeoutSeconds,
            ClientEmulationEngine.ResolveHeaders(
                mapping.ClientEmulation,
                mapping.ExtraHeaders,
                mapping.SiteModelName,
                mapping.GoogleProjectId,
                ProxyProtocolBridge.IsAntigravityTarget(mapping.BaseUrl)),
            cancellationToken,
            googleProjectId: mapping.GoogleProjectId,
                egressProxyUrl: mapping.EgressProxyUrl, accountIdentity: mapping.AccountIdentity, siteId: mapping.SiteId, managedSource: mapping.ManagedSource);

        var attemptResult = BuildAttemptResult(
            1,
            mapping.SiteName,
            mapping.SiteModelName,
            mapping.SiteModelName,
            new ProxyForwardResult
            {
                Success = streamResult.Success,
                InputTokens = streamResult.InputTokens,
                CachedTokens = streamResult.CachedTokens,
                OutputTokens = streamResult.OutputTokens,
                IsStreaming = true,
                FirstTokenLatencyMs = streamResult.FirstTokenLatencyMs,
                TotalDurationMs = streamResult.TotalDurationMs,
                ErrorMessage = streamResult.ErrorMessage,
                StatusCode = streamResult.StatusCode
            },
            true,
            streamResult.RequestBody,
            streamResult.ResponseBody);
        var attempts = new List<ChatAttemptResult> { attemptResult };

        await _usageLogService.LogAsync(new UsageLogEntry
        {
            RequestId = requestId,
            ProtocolType = mapping.ProtocolType,
            ForwardingMode = "direct",
            RequestModel = model.ModelName,
            AttemptedModel = mapping.SiteModelName,
            TargetSiteId = mapping.SiteId,
            Status = streamResult.Success ? "success" : "fail",
            Source = "chat",
            RetryCount = 0,
            AttemptIndex = 1,
            IsFinalResult = true,
            FallbackTriggered = false,
            ErrorMessage = streamResult.Success ? string.Empty : streamResult.ErrorMessage,
            HttpStatusCode = streamResult.StatusCode > 0 ? streamResult.StatusCode : null,
            InputTokens = streamResult.InputTokens,
            CachedTokens = streamResult.CachedTokens,
            OutputTokens = streamResult.OutputTokens,
            IsStreaming = true,
            FirstTokenLatencyMs = streamResult.FirstTokenLatencyMs,
            StreamDurationMs = 0,
            TotalDurationMs = streamResult.TotalDurationMs,
            ReasoningEffort = request.EnableReasoning ? request.ReasoningEffort : string.Empty,
            RequestedAt = DateTimeOffset.UtcNow
        }, cancellationToken);

        if (!streamResult.Success)
        {
            await WriteSseEventAsync("error", new { message = streamResult.ErrorMessage ?? "上游请求失败", attempts }, cancellationToken);
            return;
        }


        var finalResult = new ChatSendResult
        {
            Success = true,
            RequestId = requestId,
            Content = streamResult.Content,
            ReasoningContent = streamResult.ReasoningContent,
            DurationMs = streamResult.TotalDurationMs,
            ReasoningEnabled = request.EnableReasoning,
            IsStreaming = true,
            InputTokens = streamResult.InputTokens,
            CachedTokens = streamResult.CachedTokens,
            OutputTokens = streamResult.OutputTokens,
            TotalTokens = streamResult.InputTokens + streamResult.CachedTokens + streamResult.OutputTokens,
            FirstTokenLatencyMs = streamResult.FirstTokenLatencyMs,
            TotalDurationMs = streamResult.TotalDurationMs,
            Attempts = attempts
        };

        await WriteSseEventAsync("meta", finalResult, cancellationToken);
        await WriteSseEventAsync("done", new { requestId }, cancellationToken);
    }

    /// <summary>
    /// 转发流式对话请求。
    /// </summary>
    private async Task<ChatStreamForwardResult> ForwardStreamAsync(
        string protocolType,
        string baseUrl,
        string endpointPathMode,
        string apiKey,
        string targetModelName,
        string message,
        bool enableReasoning,
        string reasoningEffort,
        Func<string, Task> onContentChunk,
        Func<string, Task> onReasoningChunk,
        int requestTimeoutSeconds,
        Dictionary<string, string>? extraHeaders,
        CancellationToken cancellationToken,
        string? googleProjectId = null,
        string? egressProxyUrl = null, AccountIdentity? accountIdentity = null, Guid? siteId = null, string? managedSource = null)
    {
        // 提前构建请求体，供调用方记录到尝试详情
        // BuildChatRequestBody 内部已按协议类型完成转换（Responses 会调用 ConvertChatRequestToResponses），
        // 这里不能再二次转换——否则传入的已是 Responses 体（无 messages 字段），二次转换会得到空 input 数组，
        // 导致上游返回 "One of input or previous_response_id ... must be provided."。
        var requestBody = BuildChatRequestBody(protocolType, targetModelName, message, enableReasoning, true, reasoningEffort);
        // Responses 协议（如 Codex）需按目标 URL 剔除上游不接受的参数。
        var isGeminiStream = string.Equals(protocolType, "Gemini", StringComparison.OrdinalIgnoreCase);
        if (string.Equals(protocolType, "Responses", StringComparison.OrdinalIgnoreCase))
        {
            requestBody = ProxyProtocolBridge.NormalizeResponsesBody(requestBody, ProxyProtocolBridge.IsCodexTarget(baseUrl));
        }
        else if (isGeminiStream)
        {
            // Gemini 上游：OpenAI 形态请求体经协议桥转换为 v1internal 封套（流式端点）。
            requestBody = ProxyProtocolBridge.PrepareRequestBody(
                "OpenAI", "Gemini", requestBody, targetModelName, true,
                null, baseUrl, null, isPassthrough: false, isCompact: false,
                geminiProjectId: googleProjectId);
        }

        using var timeoutCts = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        timeoutCts.CancelAfter(TimeSpan.FromSeconds(Math.Max(1, requestTimeoutSeconds)));
        var stopwatch = Stopwatch.StartNew();
        var refreshAttempted = false;

        try
        {
          while (true)
          {
            var networkRequest = await PrepareForwardAsync(new ProxyForwardRequest
            {
                TargetBaseUrl = baseUrl, TargetEndpointPathMode = endpointPathMode,
                TargetApiKey = apiKey, ProtocolType = protocolType, TargetModelName = targetModelName,
                RequestBody = requestBody, PreparedRequestBody = requestBody, EnableStreaming = true,
                EgressProxyUrl = egressProxyUrl, AccountIdentity = accountIdentity,
                SiteId = siteId, ManagedSource = managedSource,
                ForwardHeaders = extraHeaders ?? new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase)
            }, timeoutCts.Token);
            requestBody = networkRequest.PreparedRequestBody!;
            extraHeaders = networkRequest.ForwardHeaders;
            var credentialResolver = HttpContext.RequestServices.GetService<IForwardCredentialResolver>()
                ?? throw new InvalidOperationException("Forward credential resolver is unavailable.");
            ForwardCredentialLease credential;
            try { credential = await credentialResolver.ResolveAsync(networkRequest, timeoutCts.Token); }
            catch (OperationCanceledException) { throw new OperationCanceledException(timeoutCts.Token); }
            catch (Exception) { throw new NetworkPolicyException("forward_credential_invalid", "Forward credential validation failed."); }
            using var ownedCredential = credential;
            INetworkTransportLease? acquired = null;
            HttpClient? defaultClient = null;
            try
            {
                if (_networkPolicies is not null)
                {
                    var policy = await _networkPolicies.ResolveAsync(networkRequest, timeoutCts.Token);
                    if (!policy.UseDefaultClient)
                        acquired = await (_networkTransport ?? throw new InvalidOperationException("Network transport is unavailable."))
                            .AcquireAsync(policy.Configuration, policy.IsolationKey, "admin-chat-stream", timeoutCts.Token);
                }
                else if (accountIdentity is not null || !string.IsNullOrWhiteSpace(egressProxyUrl))
                    throw new InvalidOperationException("Network policy resolver is unavailable.");
            }
            catch (OperationCanceledException) { throw new OperationCanceledException(timeoutCts.Token); }
            catch (Exception) { throw new NetworkPolicyException("forward_network_policy_failed", "Forward network policy validation failed."); }
            await using var lease = acquired;
            if (lease is null)
            {
                defaultClient = _httpClientFactory.CreateClient();
                defaultClient.Timeout = global::System.Threading.Timeout.InfiniteTimeSpan;
            }
            using var ownedClient = defaultClient;
            var client = lease?.Client ?? defaultClient!;
            var targetUrl = isGeminiStream
                ? $"{baseUrl.TrimEnd('/')}/v1internal:streamGenerateContent?alt=sse"
                : string.Equals(protocolType, "Anthropic", StringComparison.OrdinalIgnoreCase)
                    ? SiteEndpointPathResolver.BuildUrl(baseUrl, endpointPathMode, "messages")
                    : string.Equals(protocolType, "Responses", StringComparison.OrdinalIgnoreCase)
                        ? SiteEndpointPathResolver.BuildUrl(baseUrl, endpointPathMode, "responses")
                        : SiteEndpointPathResolver.BuildUrl(baseUrl, endpointPathMode, "chat/completions");
            using var httpRequest = new HttpRequestMessage(HttpMethod.Post, targetUrl)
            {
                Content = new StringContent(requestBody, Encoding.UTF8, "application/json")
            };

            var googleAccount = string.Equals(networkRequest.ManagedSource, "Google", StringComparison.OrdinalIgnoreCase)
                || string.Equals(networkRequest.AccountIdentity?.ProviderKey, "google", StringComparison.OrdinalIgnoreCase);
            var antigravityHeaders = new AntigravityDesktopHeaders(HttpContext.RequestServices.GetService<IHeaderProfileCatalogService>());
            Task<HttpResponseMessage> sendTask;
            bool decodeGzip;
            var sendKey = credential.UseResolvedApiKey ? credential.ApiKey : apiKey;
            {
                if (protocolType == "Anthropic")
                {
                    foreach (var (name, value) in ProxyForwardService.ResolveAnthropicAuthHeaders(sendKey, networkRequest.ForwardHeaders))
                        httpRequest.Headers.TryAddWithoutValidation(name, value);
                    httpRequest.Headers.Add("anthropic-version", "2023-06-01");
                }
                else
                {
                    httpRequest.Headers.Authorization = new AuthenticationHeaderValue("Bearer", sendKey);
                }

                if (extraHeaders != null)
                {
                    foreach (var header in extraHeaders)
                    {
                        if (credential.IsDeviceOAuth && (string.Equals(header.Key, "authorization", StringComparison.OrdinalIgnoreCase)
                            || string.Equals(header.Key, "x-api-key", StringComparison.OrdinalIgnoreCase))) continue;
                        httpRequest.Headers.TryAddWithoutValidation(header.Key, header.Value);
                    }
                }
                decodeGzip = await antigravityHeaders.ApplyForwardAsync(httpRequest, networkRequest.ForwardHeaders,
                    googleAccount, sendKey, timeoutCts.Token);
                sendTask = client.SendAsync(httpRequest, HttpCompletionOption.ResponseHeadersRead, timeoutCts.Token);
            }
            credential.Dispose(); // The gate protects initiation, not response or SSE consumption.
            using var response = decodeGzip ? AntigravityDesktopHeaders.DecodeResponse(await sendTask) : await sendTask;
            if (!response.IsSuccessStatusCode)
            {
                stopwatch.Stop();
                string errorBody;
                try { errorBody = await response.Content.ReadAsStringAsync(timeoutCts.Token); }
                catch (Exception ex) when (response.StatusCode == System.Net.HttpStatusCode.Unauthorized && ex is not OperationCanceledException && !timeoutCts.Token.IsCancellationRequested) { errorBody = string.Empty; }
                if (response.StatusCode == System.Net.HttpStatusCode.Unauthorized)
                {
                    if (!refreshAttempted && networkRequest.RefreshTargetApiKeyAsync is not null)
                    {
                        // Revalidate the network selection before refresh performs its own I/O.
                        if (_networkPolicies is not null)
                            await _networkPolicies.ResolveAsync(networkRequest, timeoutCts.Token);
                        refreshAttempted = true;
                        // 401 刷新必须与后续重试共享原始请求超时预算，不能传仅代表客户端断开的 cancellationToken。
                        var refreshed = await networkRequest.RefreshTargetApiKeyAsync(sendKey, timeoutCts.Token);
                        if (!string.IsNullOrWhiteSpace(refreshed))
                        {
                            apiKey = refreshed;
                            stopwatch.Start();
                            continue;
                        }
                    }
                    if (networkRequest.InvalidateTargetCredentialAsync is not null)
                    {
                        try { await networkRequest.InvalidateTargetCredentialAsync(sendKey, credential.CredentialSnapshot, timeoutCts.Token); }
                        catch (OperationCanceledException) when (timeoutCts.IsCancellationRequested) { throw; }
                        catch (Exception) { /* Preserve the upstream response if persistence fails. */ }
                    }
                }
                return new ChatStreamForwardResult
                {
                    Success = false,
                    StatusCode = (int)response.StatusCode,
                    TotalDurationMs = (int)Math.Max(0, stopwatch.ElapsedMilliseconds),
                    ErrorMessage = string.IsNullOrWhiteSpace(errorBody) ? $"上游返回 {(int)response.StatusCode}" : errorBody,
                    RequestBody = requestBody,
                    ResponseBody = errorBody
                };
            }

            // Establishment timeout ends at successful headers; each SSE read gets an idle budget.
            timeoutCts.CancelAfter(Timeout.InfiniteTimeSpan);
            using var lifetimeCts = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
            lifetimeCts.CancelAfter(TimeSpan.FromMinutes(30));
            using var idleCts = CancellationTokenSource.CreateLinkedTokenSource(lifetimeCts.Token);
            await using var stream = await response.Content.ReadAsStreamAsync(cancellationToken);
            using var reader = new StreamReader(stream, Encoding.UTF8);
            var contentBuilder = new StringBuilder();
            var reasoningBuilder = new StringBuilder();
            var dataLines = new List<string>();
            var currentEvent = string.Empty;
            var state = new SseBlockProcessState();
            var done = false;

            while (!done)
            {
                idleCts.CancelAfter(TimeSpan.FromSeconds(Math.Max(1, requestTimeoutSeconds)));
                var line = await reader.ReadLineAsync(idleCts.Token);
                idleCts.CancelAfter(Timeout.InfiniteTimeSpan);
                if (line is null)
                {
                    break;
                }
                if (line.Length > 1024 * 1024 || contentBuilder.Length + reasoningBuilder.Length > 8 * 1024 * 1024
                    || dataLines.Sum(x => x.Length) > 2 * 1024 * 1024)
                    throw new InvalidOperationException("Admin chat stream exceeded its bounded response size.");

                if (line.Length == 0)
                {
                    done = await ProcessSseBlockAsync(
                        protocolType,
                        currentEvent,
                        dataLines,
                        stopwatch,
                        onContentChunk,
                        onReasoningChunk,
                        contentBuilder,
                        reasoningBuilder,
                        state,
                        timeoutCts.Token);
                    currentEvent = string.Empty;
                    dataLines.Clear();
                    continue;
                }

                if (line.StartsWith("event:", StringComparison.OrdinalIgnoreCase))
                {
                    currentEvent = line[6..].Trim();
                    continue;
                }

                if (line.StartsWith("data:", StringComparison.OrdinalIgnoreCase))
                {
                    dataLines.Add(line[5..].TrimStart());
                }
            }

            if (!done && dataLines.Count > 0)
            {
                await ProcessSseBlockAsync(
                    protocolType,
                    currentEvent,
                    dataLines,
                    stopwatch,
                    onContentChunk,
                    onReasoningChunk,
                    contentBuilder,
                    reasoningBuilder,
                    state,
                    timeoutCts.Token);
            }

            // Gemini 的最后一块常见为“文本 + finishReason + usageMetadata”：转换器会把
            // usage 放在跨块状态中，但不一定再产生一个带 usage 的 OpenAI chunk。
            // 流结束前显式合并，避免聊天页和 chat 来源 usage log 仍然是全 0。
            if (state.GeminiState is { } geminiState)
            {
                state.InputTokens = Math.Max(state.InputTokens, geminiState.InputTokens);
                state.CachedTokens = Math.Max(state.CachedTokens, geminiState.CachedTokens);
                state.OutputTokens = Math.Max(state.OutputTokens, geminiState.OutputTokens);
            }

            stopwatch.Stop();
            // 流式响应的原始 body 已逐块消费，无法完整保留，用内容摘要替代
            var responseBodySummary = $"[SSE streaming] content={contentBuilder.Length} chars, reasoning={reasoningBuilder.Length} chars, input={state.InputTokens}, output={state.OutputTokens}";
            return new ChatStreamForwardResult
            {
                // 收到 [DONE]（done=true）或收到过内容都算成功
                // Responses 协议的 SSE 格式与 Chat 不同，内容可能无法被 Chat 解析器提取，
                // 但只要流正常结束（收到 [DONE]），就认为成功
                Success = done || state.HadAnyContent || contentBuilder.Length > 0 || reasoningBuilder.Length > 0,
                HadAnyContent = state.HadAnyContent,
                Content = contentBuilder.ToString(),
                ReasoningContent = reasoningBuilder.ToString(),
                InputTokens = state.InputTokens,
                CachedTokens = state.CachedTokens,
                OutputTokens = state.OutputTokens,
                FirstTokenLatencyMs = state.FirstTokenLatencyMs,
                TotalDurationMs = (int)Math.Max(0, stopwatch.ElapsedMilliseconds),
                StatusCode = (int)response.StatusCode,
                ErrorMessage = state.HadAnyContent ? string.Empty : "上游未返回可用内容",
                RequestBody = requestBody,
                ResponseBody = responseBodySummary
            };
          }
        }
        catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
        {
            throw;
        }
        catch (OperationCanceledException ex) when (!cancellationToken.IsCancellationRequested)
        {
            stopwatch.Stop();
            return new ChatStreamForwardResult
            {
                Success = false,
                TotalDurationMs = (int)Math.Max(0, stopwatch.ElapsedMilliseconds),
                ErrorMessage = $"Request timed out after {requestTimeoutSeconds}s: {ex.Message}",
                RequestBody = requestBody
            };
        }
        catch (Exception ex)
        {
            stopwatch.Stop();
            return new ChatStreamForwardResult
            {
                Success = false,
                TotalDurationMs = (int)Math.Max(0, stopwatch.ElapsedMilliseconds),
                ErrorMessage = ex.Message,
                RequestBody = requestBody
            };
        }
    }

    /// <summary>
    /// 组装成功响应结果。
    /// </summary>
    private static ChatSendResult BuildSuccessResult(
        Guid requestId,
        string content,
        string reasoningContent,
        bool reasoningEnabled,
        bool isStreaming,
        ProxyForwardResult forwardResult,
        List<ChatAttemptResult> attempts,
        long durationMs)
    {
        return new ChatSendResult
        {
            Success = true,
            RequestId = requestId,
            Content = content,
            ReasoningContent = reasoningContent,
            DurationMs = durationMs,
            ReasoningEnabled = reasoningEnabled,
            IsStreaming = isStreaming,
            InputTokens = forwardResult.InputTokens,
            CachedTokens = forwardResult.CachedTokens,
            OutputTokens = forwardResult.OutputTokens,
            TotalTokens = forwardResult.InputTokens + forwardResult.CachedTokens + forwardResult.OutputTokens,
            FirstTokenLatencyMs = forwardResult.FirstTokenLatencyMs,
            TotalDurationMs = forwardResult.TotalDurationMs,
            Attempts = attempts
        };
    }

    /// <summary>
    /// 组装单次尝试结果。
    /// </summary>
    private static ChatAttemptResult BuildAttemptResult(
        int attemptIndex,
        string siteName,
        string attemptedModel,
        string siteModelName,
        ProxyForwardResult forwardResult,
        bool isFinalResult,
        string requestBody = "",
        string responseBody = "")
    {
        return new ChatAttemptResult
        {
            AttemptIndex = attemptIndex,
            SiteName = siteName,
            AttemptedModel = attemptedModel,
            SiteModelName = siteModelName,
            Status = forwardResult.Success ? "success" : "fail",
            ErrorMessage = forwardResult.ErrorMessage ?? string.Empty,
            IsFinalResult = isFinalResult,
            IsStreaming = forwardResult.IsStreaming,
            InputTokens = forwardResult.InputTokens,
            CachedTokens = forwardResult.CachedTokens,
            OutputTokens = forwardResult.OutputTokens,
            TotalTokens = forwardResult.InputTokens + forwardResult.CachedTokens + forwardResult.OutputTokens,
            FirstTokenLatencyMs = forwardResult.FirstTokenLatencyMs,
            TotalDurationMs = forwardResult.TotalDurationMs,
            RequestBody = requestBody,
            ResponseBody = responseBody
        };
    }

    /// <summary>
    /// 构建对话请求体。
    /// </summary>
    private static string BuildChatRequestBody(string protocolType, string modelName, string message, bool enableReasoning, bool enableStreaming, string reasoningEffort = "high")
    {
        // 规范化思考等级
        var effort = ChatSendRequest.ValidReasoningEfforts.Contains(reasoningEffort) ? reasoningEffort : "high";

        if (string.Equals(protocolType, "Anthropic", StringComparison.OrdinalIgnoreCase))
        {
            var anthropicPayload = new Dictionary<string, object?>
            {
                ["model"] = modelName,
                ["messages"] = new[]
                {
                    new Dictionary<string, object?>
                    {
                        ["role"] = "user",
                        ["content"] = message
                    }
                },
                ["stream"] = enableStreaming,
                ["max_tokens"] = 4096
            };

            if (enableReasoning)
            {
                // Anthropic 使用 thinking 配置，budget_tokens 按等级映射
                var budgetTokens = effort switch
                {
                    "low" => 1024,
                    "medium" => 4096,
                    _ => 8192
                };
                anthropicPayload["thinking"] = new Dictionary<string, object?>
                {
                    ["type"] = "enabled",
                    ["budget_tokens"] = budgetTokens
                };
            }

            return JsonSerializer.Serialize(anthropicPayload);
        }

        var openAiPayload = new Dictionary<string, object?>
        {
            ["model"] = modelName,
            ["messages"] = new[]
            {
                new Dictionary<string, object?>
                {
                    ["role"] = "user",
                    ["content"] = message
                }
            },
            ["stream"] = enableStreaming,
            ["max_tokens"] = 4096
        };

        if (enableStreaming)
        {
            openAiPayload["stream_options"] = new Dictionary<string, object?>
            {
                ["include_usage"] = true
            };
        }

        if (enableReasoning)
        {
            // OpenAI 兼容协议使用 reasoning_effort 参数
            openAiPayload["reasoning_effort"] = effort;
        }

        var openAiBody = JsonSerializer.Serialize(openAiPayload);
        if (string.Equals(protocolType, "Responses", StringComparison.OrdinalIgnoreCase))
        {
            return ProxyProtocolBridge.ConvertChatRequestToResponses(openAiBody, modelName, enableStreaming);
        }

        return openAiBody;
    }

    /// <summary>
    /// SSE 数据块处理过程中的累积状态，用于跟踪首 Token 延迟和 Token 用量。
    /// </summary>
    private sealed class SseBlockProcessState
    {
        /// <summary>
        /// 首 Token 延迟（毫秒）。
        /// </summary>
        public int FirstTokenLatencyMs { get; set; }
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
        /// 是否收到过有效内容。
        /// </summary>
        public bool HadAnyContent { get; set; }
        /// <summary>
        /// Responses 流式转换的跨事件状态。
        /// </summary>
        public ResponsesToChatStreamState? ResponsesState { get; set; }
        /// <summary>
        /// Gemini 流式转换的跨事件状态（usage 与收尾判定）。
        /// </summary>
        public ProxyProtocolBridge.GeminiToOpenAiStreamState? GeminiState { get; set; }
    }

    /// <summary>
    /// 处理单个 SSE 数据块。
    /// </summary>
    private static async Task<bool> ProcessSseBlockAsync(
        string protocolType,
        string eventName,
        List<string> dataLines,
        Stopwatch stopwatch,
        Func<string, Task> onContentChunk,
        Func<string, Task> onReasoningChunk,
        StringBuilder contentBuilder,
        StringBuilder reasoningBuilder,
        SseBlockProcessState state,
        CancellationToken cancellationToken)
    {
        if (dataLines.Count == 0)
        {
            return false;
        }

        var data = string.Join("\n", dataLines);
        if (data == "[DONE]")
        {
            return true;
        }

        // Gemini 上游流块：先转为 OpenAI chunk 再复用 OpenAI 解析逻辑（收尾块带 usage/finish_reason）。
        if (string.Equals(protocolType, "Gemini", StringComparison.OrdinalIgnoreCase))
        {
            state.GeminiState ??= new ProxyProtocolBridge.GeminiToOpenAiStreamState();
            var geminiConverted = ProxyProtocolBridge.ConvertGeminiSseChunkToOpenAi(
                data, string.Empty, "chatcmpl-debug", state.GeminiState);
            if (string.IsNullOrEmpty(geminiConverted)
                && state.GeminiState.FinishReason is not null
                && !state.GeminiState.Completed)
            {
                // 无内容增量但已收到 finishReason 的收尾块：补发 finish_reason + usage 完成信号。
                geminiConverted = ProxyProtocolBridge.CompleteGeminiToOpenAiStream(
                    string.Empty, "chatcmpl-debug", state.GeminiState);
            }

            if (string.IsNullOrEmpty(geminiConverted))
            {
                return false;
            }

            var payload = geminiConverted.TrimEnd('\n');
            var payloadStart = payload.StartsWith("data: ", StringComparison.Ordinal) ? payload[6..] : payload;
            if (string.Equals(payloadStart, "[DONE]", StringComparison.OrdinalIgnoreCase))
            {
                return true;
            }

            data = payloadStart;
            protocolType = "OpenAI";
        }

        // 部分上游会发送非 JSON 的保活帧（空 data、注释行、纯文本 ping 等），
        // 解析失败只跳过该块继续读流，不能让整次尝试被标记失败（内容可能已正常推给用户）。
        var doc = TryParseSseJson(data);
        if (doc is null)
        {
            return false;
        }

        using (doc)
        {
            var root = doc.RootElement;

        if (protocolType == "Anthropic")
        {
            if (eventName == "message_start" && root.TryGetProperty("message", out var message) && message.TryGetProperty("usage", out var usage))
            {
                // Anthropic 的 input_tokens 已含缓存（cache_read + cache_creation 是其子集），
                // 减去缓存才是"新输入"，缓存单独记入 CachedTokens，避免重复统计。
                var inputTokens = usage.TryGetProperty("input_tokens", out var input) ? input.GetInt32() : state.InputTokens;
                var cachedTokens = 0;
                if (usage.TryGetProperty("cache_read_input_tokens", out var readCache))
                {
                    cachedTokens += readCache.GetInt32();
                }

                if (usage.TryGetProperty("cache_creation_input_tokens", out var createCache))
                {
                    cachedTokens += createCache.GetInt32();
                }

                state.InputTokens = Math.Max(0, inputTokens - cachedTokens);
                state.CachedTokens = cachedTokens;
                state.OutputTokens = usage.TryGetProperty("output_tokens", out var output) ? output.GetInt32() : state.OutputTokens;
            }
            else if (eventName == "message_delta" && root.TryGetProperty("usage", out var deltaUsage))
            {
                state.OutputTokens = deltaUsage.TryGetProperty("output_tokens", out var output) ? output.GetInt32() : state.OutputTokens;
            }
            else if (eventName == "content_block_delta" && root.TryGetProperty("delta", out var delta))
            {
                var deltaType = delta.TryGetProperty("type", out var typeValue) ? typeValue.GetString() : string.Empty;
                if (string.Equals(deltaType, "thinking_delta", StringComparison.OrdinalIgnoreCase))
                {
                    var reasoningChunk = ExtractElementText(delta, "thinking", "text", "content");
                    if (!string.IsNullOrWhiteSpace(reasoningChunk))
                    {
                        if (state.FirstTokenLatencyMs == 0)
                        {
                            state.FirstTokenLatencyMs = (int)Math.Max(0, stopwatch.ElapsedMilliseconds);
                        }
                        reasoningBuilder.Append(reasoningChunk);
                        state.HadAnyContent = true;
                        await onReasoningChunk(reasoningChunk);
                    }
                }
                else
                {
                    var contentChunk = ExtractElementText(delta, "text", "content");
                    if (!string.IsNullOrWhiteSpace(contentChunk))
                    {
                        if (state.FirstTokenLatencyMs == 0)
                        {
                            state.FirstTokenLatencyMs = (int)Math.Max(0, stopwatch.ElapsedMilliseconds);
                        }
                        contentBuilder.Append(contentChunk);
                        state.HadAnyContent = true;
                        await onContentChunk(contentChunk);
                    }
                }
            }

            return false;
        }

        if (protocolType == "Responses")
        {
            state.ResponsesState ??= new ResponsesToChatStreamState
            {
                Model = string.Empty,
                InputTokens = state.InputTokens,
                CachedTokens = state.CachedTokens,
                OutputTokens = state.OutputTokens
            };
            state.ResponsesState.InputTokens = state.InputTokens;
            state.ResponsesState.CachedTokens = state.CachedTokens;
            state.ResponsesState.OutputTokens = state.OutputTokens;
            var openAiSse = ProxyProtocolBridge.ConvertResponsesStreamingToChat(
                $"event: {eventName}\ndata: {data}\n\n",
                state.ResponsesState);
            if (string.IsNullOrEmpty(openAiSse))
            {
                return false;
            }

            foreach (var rawLine in openAiSse.Split('\n'))
            {
                var line = rawLine.TrimEnd('\r');
                if (!line.StartsWith("data: ", StringComparison.OrdinalIgnoreCase))
                {
                    continue;
                }

                var jsonText = line["data: ".Length..];
                if (jsonText == "[DONE]")
                {
                    return true;
                }

                using var openAiDoc = JsonDocument.Parse(jsonText);
                await ProcessOpenAiChunkAsync(openAiDoc.RootElement, stopwatch, onContentChunk, onReasoningChunk, contentBuilder, reasoningBuilder, state, cancellationToken);
            }

            return false;
        }

        await ProcessOpenAiChunkAsync(root, stopwatch, onContentChunk, onReasoningChunk, contentBuilder, reasoningBuilder, state, cancellationToken);
        return false;
        }
    }

    /// <summary>
    /// 安全解析 SSE data 块为 JSON；非 JSON 文本（保活帧等）返回 null，由调用方跳过。
    /// </summary>
    private static JsonDocument? TryParseSseJson(string data)
    {
        try
        {
            return JsonDocument.Parse(data);
        }
        catch (JsonException)
        {
            return null;
        }
    }

    /// <summary>
    /// 提取非流式对话响应内容。
    /// </summary>
    private static (string Content, string ReasoningContent) ExtractChatPayload(string responseBody, string protocolType)
    {
        if (string.Equals(protocolType, "Responses", StringComparison.OrdinalIgnoreCase))
        {
            responseBody = ProxyProtocolBridge.ConvertResponsesResponseToChat(responseBody, string.Empty, 0, 0, 0);
            protocolType = "OpenAI";
        }

        if (string.Equals(protocolType, "Gemini", StringComparison.OrdinalIgnoreCase))
        {
            // Gemini 响应先转为 OpenAI 形态，再复用 OpenAI 解析。
            var converted = ProxyProtocolBridge.BuildOpenAiResponseFromGemini(responseBody, string.Empty);
            if (string.IsNullOrEmpty(converted))
            {
                return (responseBody, string.Empty);
            }

            responseBody = converted;
            protocolType = "OpenAI";
        }

        try
        {
            using var doc = JsonDocument.Parse(responseBody);
            var root = doc.RootElement;
            var contentParts = new List<string>();
            var reasoningParts = new List<string>();

            if (protocolType == "Anthropic")
            {
                if (root.TryGetProperty("content", out var contentArr) && contentArr.ValueKind == JsonValueKind.Array)
                {
                    foreach (var item in contentArr.EnumerateArray())
                    {
                        var type = item.TryGetProperty("type", out var typeValue) ? typeValue.GetString() : string.Empty;
                        if (string.Equals(type, "thinking", StringComparison.OrdinalIgnoreCase))
                        {
                            AppendIfNotEmpty(reasoningParts, ExtractElementText(item, "thinking", "text", "content"));
                            continue;
                        }

                        AppendIfNotEmpty(contentParts, ExtractElementText(item, "text", "content"));
                    }
                }
            }
            else if (root.TryGetProperty("choices", out var choices) && choices.ValueKind == JsonValueKind.Array && choices.GetArrayLength() > 0)
            {
                var first = choices[0];
                if (first.TryGetProperty("message", out var message))
                {
                    AppendIfNotEmpty(reasoningParts, ExtractReasoningText(message));

                    if (message.TryGetProperty("content", out var content))
                    {
                        if (content.ValueKind == JsonValueKind.String)
                        {
                            AppendIfNotEmpty(contentParts, content.GetString());
                        }
                        else if (content.ValueKind == JsonValueKind.Array)
                        {
                            foreach (var item in content.EnumerateArray())
                            {
                                var itemType = item.TryGetProperty("type", out var typeValue) ? typeValue.GetString() : string.Empty;
                                if (string.Equals(itemType, "reasoning", StringComparison.OrdinalIgnoreCase) ||
                                    string.Equals(itemType, "thinking", StringComparison.OrdinalIgnoreCase))
                                {
                                    AppendIfNotEmpty(reasoningParts, ExtractReasoningText(item));
                                    continue;
                                }

                                AppendIfNotEmpty(contentParts, ExtractElementText(item, "text", "content"));
                            }
                        }
                    }
                }
            }

            var contentText = string.Join("\n", contentParts.Where(x => !string.IsNullOrWhiteSpace(x))).Trim();
            var reasoningText = string.Join("\n", reasoningParts.Where(x => !string.IsNullOrWhiteSpace(x))).Trim();
            return (string.IsNullOrWhiteSpace(contentText) ? responseBody : contentText, reasoningText);
        }
        catch
        {
        }

        return (responseBody, string.Empty);
    }

    /// <summary>
    /// 处理单个 OpenAI Chat SSE 数据块。
    /// </summary>
    private static async Task ProcessOpenAiChunkAsync(
        JsonElement root,
        Stopwatch stopwatch,
        Func<string, Task> onContentChunk,
        Func<string, Task> onReasoningChunk,
        StringBuilder contentBuilder,
        StringBuilder reasoningBuilder,
        SseBlockProcessState state,
        CancellationToken cancellationToken)
    {
        // OpenAI 兼容流通常在非统计分片中返回 usage:null，不能对 null 调用 TryGetProperty。
        if (root.TryGetProperty("usage", out var rootUsage)
            && rootUsage.ValueKind == JsonValueKind.Object)
        {
            (state.InputTokens, state.CachedTokens, state.OutputTokens) = ExtractUsageMetrics(rootUsage, state.InputTokens, state.CachedTokens, state.OutputTokens);
        }

        if (root.TryGetProperty("choices", out var choices) && choices.ValueKind == JsonValueKind.Array && choices.GetArrayLength() > 0)
        {
            var first = choices[0];
            if (first.TryGetProperty("delta", out var delta))
            {
                var reasoningChunk = ExtractReasoningText(delta);
                if (!string.IsNullOrWhiteSpace(reasoningChunk))
                {
                    if (state.FirstTokenLatencyMs == 0)
                    {
                        state.FirstTokenLatencyMs = (int)Math.Max(0, stopwatch.ElapsedMilliseconds);
                    }
                    reasoningBuilder.Append(reasoningChunk);
                    state.HadAnyContent = true;
                    await onReasoningChunk(reasoningChunk);
                }

                var contentChunk = ExtractDeltaContent(delta);
                if (!string.IsNullOrWhiteSpace(contentChunk))
                {
                    if (state.FirstTokenLatencyMs == 0)
                    {
                        state.FirstTokenLatencyMs = (int)Math.Max(0, stopwatch.ElapsedMilliseconds);
                    }
                    contentBuilder.Append(contentChunk);
                    state.HadAnyContent = true;
                    await onContentChunk(contentChunk);
                }
            }
        }
    }

    /// <summary>
    /// SSE 序列化选项。
    /// </summary>
    private static readonly JsonSerializerOptions SseJsonOptions = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.CamelCase
    };

    /// <summary>
    /// 写入 SSE 事件。
    /// </summary>
    private async Task WriteSseEventAsync(string eventName, object payload, CancellationToken cancellationToken)
    {
        await Response.WriteAsync($"event: {eventName}\n", cancellationToken);
        await Response.WriteAsync($"data: {JsonSerializer.Serialize(payload, SseJsonOptions)}\n\n", cancellationToken);
        await Response.Body.FlushAsync(cancellationToken);
    }

    /// <summary>
    /// 提取非流式对话响应内容。
    /// </summary>
    private static (int InputTokens, int CachedTokens, int OutputTokens) ExtractUsageMetrics(JsonElement usage, int currentInput, int currentCached, int currentOutput)
    {
        var inputTokens = usage.TryGetProperty("prompt_tokens", out var promptTokens) ? promptTokens.GetInt32() : currentInput;
        var outputTokens = usage.TryGetProperty("completion_tokens", out var completionTokens) ? completionTokens.GetInt32() : currentOutput;
        var cachedTokens = currentCached;

        if (usage.TryGetProperty("prompt_tokens_details", out var promptDetails) &&
            promptDetails.ValueKind == JsonValueKind.Object &&
            promptDetails.TryGetProperty("cached_tokens", out var cached))
        {
            cachedTokens = cached.GetInt32();
        }

        // OpenAI 的 prompt_tokens 已含缓存命中部分，返回的输入统一为"不含缓存的新输入"，
        // 保证 新输入 + 缓存 + 输出 = 总 token 且缓存不重复统计。
        return (Math.Max(0, inputTokens - cachedTokens), cachedTokens, outputTokens);
    }

    /// <summary>
    /// 提取增量内容文本。
    /// </summary>
    private static string ExtractDeltaContent(JsonElement delta)
    {
        if (delta.TryGetProperty("content", out var content))
        {
            if (content.ValueKind == JsonValueKind.String)
            {
                return content.GetString() ?? string.Empty;
            }

            if (content.ValueKind == JsonValueKind.Array)
            {
                var parts = new List<string>();
                foreach (var item in content.EnumerateArray())
                {
                    AppendIfNotEmpty(parts, ExtractElementText(item, "text", "content"));
                }
                return string.Join(string.Empty, parts);
            }
        }

        return string.Empty;
    }

    /// <summary>
    /// 提取思考文本。
    /// </summary>
    private static string ExtractReasoningText(JsonElement element)
    {
        if (element.ValueKind is JsonValueKind.Undefined or JsonValueKind.Null)
        {
            return string.Empty;
        }

        var directText = ExtractElementText(element, "reasoning_content", "reasoning", "thinking", "summary_text", "output_text", "text");
        if (!string.IsNullOrWhiteSpace(directText))
        {
            return directText;
        }

        if (element.TryGetProperty("reasoning_details", out var reasoningDetails))
        {
            var detailText = ExtractElementText(reasoningDetails, "text", "content", "value", "summary_text", "output_text");
            if (!string.IsNullOrWhiteSpace(detailText))
            {
                return detailText;
            }
        }

        if (element.TryGetProperty("summary", out var summary))
        {
            var summaryText = ExtractElementText(summary, "text", "content", "value", "summary_text", "output_text");
            if (!string.IsNullOrWhiteSpace(summaryText))
            {
                return summaryText;
            }
        }

        return string.Empty;
    }

    /// <summary>
    /// 提取节点文本内容。
    /// </summary>
    private static string ExtractElementText(JsonElement element, params string[] propertyNames)
    {
        if (element.ValueKind is JsonValueKind.Undefined or JsonValueKind.Null)
        {
            return string.Empty;
        }

        foreach (var propertyName in propertyNames)
        {
            if (!element.TryGetProperty(propertyName, out var value))
            {
                continue;
            }

            if (value.ValueKind == JsonValueKind.String)
            {
                return value.GetString() ?? string.Empty;
            }

            if (value.ValueKind == JsonValueKind.Array)
            {
                var parts = new List<string>();
                foreach (var item in value.EnumerateArray())
                {
                    AppendIfNotEmpty(parts, ExtractElementText(item, "text", "content", "value"));
                }
                if (parts.Count > 0)
                {
                    return string.Join("\n", parts);
                }
            }

            if (value.ValueKind == JsonValueKind.Object)
            {
                var nested = ExtractElementText(value, "text", "content", "value");
                if (!string.IsNullOrWhiteSpace(nested))
                {
                    return nested;
                }
            }
        }

        return string.Empty;
    }

    /// <summary>
    /// 在非空时追加文本。
    /// </summary>
    private static void AppendIfNotEmpty(List<string> values, string? value)
    {
        if (!string.IsNullOrWhiteSpace(value))
        {
            values.Add(value.Trim());
        }
    }
}
