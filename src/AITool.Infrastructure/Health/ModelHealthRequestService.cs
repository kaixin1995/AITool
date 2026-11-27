using System.Text.Json;
using AITool.Application.Proxy;
using AITool.Application.Sites;
using AITool.Application.UsageLogs;
using AITool.Protocol;
using AITool.Infrastructure.Persistence;
using AITool.Infrastructure.Proxy;
using AITool.Infrastructure.Sites;

namespace AITool.Infrastructure.Health;

/// <summary>
/// 真实请求式模型检测服务，使用与正常调用一致的请求方式并写入 UsageLogs。
/// </summary>
public sealed class ModelHealthRequestService
{
    /// <summary>
    /// 数据库上下文，用于查询映射、站点、模型等数据
    /// </summary>
    private readonly AppDbContext _dbContext;
    /// <summary>
    /// 代理转发服务，用于向目标站点发起真实请求
    /// </summary>
    private readonly IProxyForwardService _forwardService;
    /// <summary>
    /// 使用日志服务，用于记录每次检测的调用结果
    /// </summary>
    private readonly IUsageLogService _usageLogService;
    /// <summary>
    /// 站点密钥选择器，取站点活动密钥（多 Key 站点用优先级最高的启用项）。
    /// </summary>
    private readonly SiteKeySelector _siteKeySelector;
    private readonly IHeaderProfileCatalogService? _headerProfileCatalogService;
    private readonly IAuxiliarySessionPreparation? _sessionPreparation;
    private readonly IHealthCredentialCallbacks? _credentialCallbacks;

    /// <summary>
    /// 注入数据库上下文、代理转发服务、日志服务、站点密钥选择器与请求头目录服务
    /// </summary>
    public ModelHealthRequestService(
        AppDbContext dbContext,
        IProxyForwardService forwardService,
        IUsageLogService usageLogService,
        SiteKeySelector siteKeySelector,
        IHeaderProfileCatalogService? headerProfileCatalogService = null,
        IAuxiliarySessionPreparation? sessionPreparation = null,
        IHealthCredentialCallbacks? credentialCallbacks = null)
    {
        _dbContext = dbContext;
        _forwardService = forwardService;
        _usageLogService = usageLogService;
        _siteKeySelector = siteKeySelector;
        _headerProfileCatalogService = headerProfileCatalogService;
        _sessionPreparation = sessionPreparation;
        _credentialCallbacks = credentialCallbacks;
    }

    /// <summary>
    /// 对指定映射发起一次真实请求式检测，并记录到 UsageLogs。
    /// </summary>
    public async Task<ModelHealthProbeResult> ProbeMappingAsync(Guid mappingId, string source, CancellationToken cancellationToken)
    {
        var mapping = await _dbContext.SiteModelMappings
            .FirstAsync(x => x.Id == mappingId, cancellationToken);
        if (mapping is null)
        {
            return new ModelHealthProbeResult
            {
                MappingId = mappingId,
                Status = "fail",
                ErrorMessage = "映射不存在"
            };
        }

        var site = await _dbContext.Sites.FirstAsync(x => x.Id == mapping.SiteId, cancellationToken);
        var model = await _dbContext.ModelLibraryItems.FirstAsync(x => x.Id == mapping.ModelLibraryItemId, cancellationToken);
        if (site is null || model is null)
        {
            return new ModelHealthProbeResult
            {
                MappingId = mapping.Id,
                SiteName = site?.Name ?? string.Empty,
                RemoteModelName = mapping.RemoteModelName,
                Status = "fail",
                ErrorMessage = "站点或模型不存在"
            };
        }

        var protocolType = ProxyProtocolResolver.ResolveSiteProtocolType(
            site.SupportsOpenAi,
            site.SupportsAnthropic,
            site.SupportsResponses,
            site.ProtocolType);
        var runtimeSettings = await _dbContext.SystemRuntimeSettings
            .FirstAsync(x => x.Id == 1, cancellationToken)
            ?? new AITool.Domain.Operations.SystemRuntimeSettings();
        var forwardResult = await PrepareAndForwardAsync();

        async Task<ProxyForwardResult> PrepareAndForwardAsync()
        {
            try
            {
                var originalRequestBody = BuildProbeRequestBody(protocolType, mapping.RemoteModelName, BuildRandomMathPrompt());
                var requestBody = originalRequestBody;
                // Codex 上游（Responses 协议）不接受 max_output_tokens，会返回
                // {"detail":"Unsupported parameter: max_output_tokens"}（400）。
                // BuildProbeRequestBody 对 Responses 会设 max_output_tokens，此处按需剔除。
                if (string.Equals(protocolType, "Responses", StringComparison.OrdinalIgnoreCase)
                    && !string.IsNullOrWhiteSpace(site.BaseUrl)
                    && ProxyProtocolBridge.IsCodexTarget(site.BaseUrl))
                {
                    requestBody = StripCodexUnsupportedFields(requestBody);
                }

                // 级联解析自定义请求头与客户端仿真特征（Mapping > Model > Site）
                Dictionary<string, string> extraHeaders = new(StringComparer.OrdinalIgnoreCase);
                var isAntigravity = ProxyProtocolBridge.IsAntigravityTarget(site.BaseUrl);
                var isGoogleManaged = string.Equals(site.ManagedSource, "Google", StringComparison.OrdinalIgnoreCase);
                var effectiveEmulation = isGoogleManaged
                    ? Domain.Sites.ClientEmulationConstants.AntigravityDesktop
                    : ClientEmulationEngine.ResolveEffectivePreset(
                        ResolveClientEmulation(mapping.ClientEmulation, model.ClientEmulation, site.ClientEmulation, protocolType, isAntigravity),
                        protocolType,
                        site.ManagedSource);

                // 命中请求头模板方案（内置预设被编辑 / 自定义 Key）时作为最底层注入，显式 Site/Model/Mapping 头仍可覆盖。
                if (!isGoogleManaged && !string.IsNullOrWhiteSpace(effectiveEmulation) && _headerProfileCatalogService != null)
                {
                    var headerProfile = await _headerProfileCatalogService.GetByKeyAsync(effectiveEmulation, cancellationToken);
                    if (headerProfile?.IsEnabled == true && !string.IsNullOrWhiteSpace(headerProfile.HeadersJson))
                    {
                        MergeHeadersJson(extraHeaders, headerProfile.HeadersJson);
                    }
                }

                MergeHeadersJson(extraHeaders, site.ExtraHeadersJson);
                MergeHeadersJson(extraHeaders, model.ExtraHeadersJson);
                MergeHeadersJson(extraHeaders, mapping.ExtraHeadersJson);

                // Keep selectors unresolved: the shared forwarding resolver validates current policy at send time.
                var credential = await _siteKeySelector.GetActiveCredentialAsync(site.Id, cancellationToken);
                var effectiveProxyUrl = !string.IsNullOrWhiteSpace(mapping.EgressProxyUrl)
                    ? mapping.EgressProxyUrl : credential.EgressProxyUrl ?? site.EgressProxyUrl;
                string? googleProjectId = null;
                // Only the managed Antigravity route uses the v1internal envelope. Preserve the
                // existing probe semantics for ordinary Gemini-compatible sites.
                var managedAntigravity = isAntigravity
                    && string.Equals(site.ManagedSource, "Google", StringComparison.OrdinalIgnoreCase)
                    && string.Equals(protocolType, "Gemini", StringComparison.OrdinalIgnoreCase);
                if (managedAntigravity)
                {
                    var googleAccount = await _dbContext.GoogleAccounts.FirstAsync(x => x.LinkedSiteId == site.Id, cancellationToken);
                    googleProjectId = googleAccount?.ProjectId;
                    requestBody = ProxyProtocolBridge.PrepareRequestBody(
                        "OpenAI", "Gemini", originalRequestBody, mapping.RemoteModelName, false,
                        null, site.BaseUrl, null, isPassthrough: false, isCompact: false,
                        geminiProjectId: googleProjectId);
                }

                var forwardHeaders = ClientEmulationEngine.ResolveHeaders(
                    effectiveEmulation,
                    extraHeaders,
                    mapping.RemoteModelName,
                    googleProjectId,
                    isAntigravity);

                // Missing owner lookup must not silently turn a managed probe into an ordinary request.
                if (!string.IsNullOrWhiteSpace(site.ManagedSource) && credential.AccountIdentity is null)
                    throw new AITool.Application.Networking.NetworkPolicyException(
                        "managed_account_identity_unavailable", "Managed account identity is unavailable.");

                if (credential.AccountIdentity is { } account)
                {
                    var sessionPreparation = _sessionPreparation ?? throw new AITool.Application.Networking.NetworkPolicyException(
                        "account_session_preparation_unavailable", "Managed account session preparation is unavailable.");
                    var session = await sessionPreparation.PrepareAsync("admin:health", account, protocolType,
                        isAntigravity, originalRequestBody, requestBody, forwardHeaders, cancellationToken);
                    requestBody = session.PreparedRequestBody;
                    forwardHeaders = session.ForwardHeaders;
                }

                // 取站点活动密钥：多 Key 站点用优先级最高的启用项，没有 SiteKey 时回退 site.ApiKey（兼容 Codex/未迁移）。
                var activeApiKey = credential.ApiKey;
                if (string.IsNullOrEmpty(activeApiKey))
                {
                    activeApiKey = site.ApiKey;
                }

                var forwardRequest = new ProxyForwardRequest
                {
                    TargetBaseUrl = site.BaseUrl,
                    TargetEndpointPathMode = site.EndpointPathMode,
                    TargetApiKey = activeApiKey,
                    ProtocolType = protocolType,
                    TargetModelName = mapping.RemoteModelName,
                    RequestBody = originalRequestBody,
                    PreparedRequestBody = requestBody,
                    EnableStreaming = false,
                    RequestTimeoutSeconds = runtimeSettings.DetectionRequestTimeoutSeconds,
                    RetryCount = runtimeSettings.DetectionRetryCount,
                    ForwardHeaders = forwardHeaders,
                    EgressProxyUrl = effectiveProxyUrl,
                    SiteId = site.Id,
                    ManagedSource = site.ManagedSource,
                    AccountIdentity = credential.AccountIdentity,
                    TargetPath = managedAntigravity
                        ? "/v1internal:streamGenerateContent?alt=sse"
                        : string.Equals(protocolType, "Responses", StringComparison.OrdinalIgnoreCase)
                            ? SiteEndpointPathResolver.ResolvePath(site.EndpointPathMode, "responses")
                            : null
                };
                if (!string.IsNullOrWhiteSpace(site.ManagedSource))
                    _credentialCallbacks?.Configure(forwardRequest);
                var result = await _forwardService.ForwardAsync(forwardRequest, cancellationToken);
                cancellationToken.ThrowIfCancellationRequested();
                // A transport interruption may set IsCanceled even when the caller did not
                // cancel. Only the caller's token can cancel the batch; all other failures are
                // safe single-item failures and must not expose transport/response text.
                if (!result.Success || result.IsCanceled)
                    return new ProxyForwardResult
                    {
                        Success = false,
                        StatusCode = result.StatusCode,
                        TotalDurationMs = result.TotalDurationMs,
                        RateLimitRetryCount = result.RateLimitRetryCount,
                        InputTokens = result.InputTokens,
                        CachedTokens = result.CachedTokens,
                        OutputTokens = result.OutputTokens,
                        IsStreamInterrupted = result.IsStreamInterrupted,
                        FirstTokenLatencyMs = result.FirstTokenLatencyMs,
                        StreamDurationMs = result.StreamDurationMs,
                        ErrorMessage = "检测请求失败"
                    };
                return result;
            }
            catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
            {
                throw;
            }
            catch (Exception)
            {
                // Owner lookup, session key storage and forwarding dependencies can fail with
                // arbitrary exceptions. Do not expose their messages (which may contain secrets).
                cancellationToken.ThrowIfCancellationRequested();
                return new ProxyForwardResult
                {
                    Success = false,
                    StatusCode = 503,
                    ErrorMessage = "检测因账号或网络安全处理失败"
                };
            }
        }

        var status = forwardResult.Success ? "success" : "fail";
        mapping.LastStatus = status;
        await _dbContext.UpdateAsync(mapping, cancellationToken);

        await _usageLogService.LogAsync(new UsageLogEntry
        {
            RequestId = Guid.NewGuid(),
            AccessKeyId = Guid.Empty,
            ProtocolType = protocolType,
            RequestModel = model.ModelName,
            AttemptedModel = mapping.RemoteModelName,
            TargetSiteId = site.Id,
            Status = status,
            Source = source,
            RetryCount = 0,
            RateLimitRetries = forwardResult.RateLimitRetryCount,
            AttemptIndex = 1,
            IsFinalResult = true,
            FallbackTriggered = false,
            ErrorMessage = forwardResult.Success ? string.Empty : (forwardResult.ErrorMessage ?? string.Empty),
            HttpStatusCode = forwardResult.StatusCode > 0 ? forwardResult.StatusCode : null,
            InputTokens = forwardResult.InputTokens,
            CachedTokens = forwardResult.CachedTokens,
            OutputTokens = forwardResult.OutputTokens,
            IsStreaming = false,
            IsStreamInterrupted = forwardResult.IsStreamInterrupted,
            FirstTokenLatencyMs = forwardResult.FirstTokenLatencyMs,
            StreamDurationMs = forwardResult.StreamDurationMs,
            TotalDurationMs = forwardResult.TotalDurationMs,
            ReasoningEffort = string.Empty
        }, cancellationToken);

        return new ModelHealthProbeResult
        {
            MappingId = mapping.Id,
            SiteName = site.Name,
            RemoteModelName = mapping.RemoteModelName,
            Status = status,
            DurationMs = forwardResult.TotalDurationMs,
            ErrorMessage = forwardResult.Success ? null : forwardResult.ErrorMessage
        };
    }

    /// <summary>
    /// 生成拟真探测提问：多模板随机抽取（四则运算/数列/比较/字符串复述/简单常识），
    /// 全部为秒回难度的简单问题，且每次内容几乎不重复，避免固定请求特征被上游识别。
    /// </summary>
    private static string BuildRandomMathPrompt()
    {
        var template = Random.Shared.Next(0, 5);
        return template switch
        {
            0 => BuildRandomMathQuestion(),
            1 => BuildRandomSequencePrompt(),
            2 => BuildRandomComparePrompt(),
            3 => BuildRandomEchoPrompt(),
            _ => BuildRandomTriviaPrompt()
        };
    }

    /// <summary>随机四则运算题（多问法）。</summary>
    private static string BuildRandomMathQuestion()
    {
        var left = Random.Shared.Next(1, 100);
        var right = Random.Shared.Next(1, 100);
        var operation = Random.Shared.Next(0, 4);
        var style = Random.Shared.Next(0, 3);
        var ask = style switch
        {
            0 => "请直接回答结果，不要解释：",
            1 => "算一下，只回答案：",
            _ => $"这两个数运算一下，只告诉答案（第一个 {left}，第二个 {right}）："
        };
        var expr = operation switch
        {
            0 => $"{left} + {right} = ?",
            1 => $"{left} - {right} = ?",
            2 => $"{left} * {right} = ?",
            _ => $"{left * right} / {right} = ?"
        };
        return ask + expr;
    }

    /// <summary>随机等差/翻倍数列下一项。</summary>
    private static string BuildRandomSequencePrompt()
    {
        var start = Random.Shared.Next(1, 20);
        var step = Random.Shared.Next(2, 9);
        var isArithmetic = Random.Shared.Next(0, 2) == 0;
        var items = new List<int> { start };
        for (var i = 0; i < 3; i++)
        {
            items.Add(isArithmetic ? items[^1] + step : items[^1] * 2);
        }

        return $"请直接回答数列的下一个数字，不要解释：{string.Join(", ", items)}, ?";
    }

    /// <summary>随机两数比较大小。</summary>
    private static string BuildRandomComparePrompt()
    {
        var left = Random.Shared.Next(1, 999);
        var right = Random.Shared.Next(1, 999);
        while (right == left)
        {
            right = Random.Shared.Next(1, 999);
        }

        return $"只回答较大的那个数字，不要其他内容：{left} 和 {right} 哪个大？";
    }

    /// <summary>随机短代码复述（测基本指令遵循，秒回）。</summary>
    private static string BuildRandomEchoPrompt()
    {
        const string chars = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789";
        var code = new string(Enumerable.Range(0, 6).Select(_ => chars[Random.Shared.Next(chars.Length)]).ToArray());
        return $"请原样输出这串字符，不要加任何其他内容：{code}";
    }

    /// <summary>简单常识小池子（随机抽取，答案都是常见事实，秒回）。</summary>
    private static string BuildRandomTriviaPrompt()
    {
        string[] pool =
        [
            "水的沸点在标准大气压下是多少摄氏度？只回答数字。",
            "一年有多少个月？只回答数字。",
            "一周有几天？只回答数字。",
            "中国的首都是哪座城市？只回答城市名。",
            "一天有多少个小时？只回答数字。",
            "彩虹通常有几种颜色？只回答数字。",
            "太阳从哪个方向升起？只回答方向。",
            "1、3、5 三个数字哪个最大？只回答数字。"
        ];
        return pool[Random.Shared.Next(pool.Length)];
    }

    /// <summary>
    /// 按站点协议构建一次普通非流式聊天请求。
    /// </summary>
    private static string BuildProbeRequestBody(string protocolType, string modelName, string message)
    {
        if (string.Equals(protocolType, "Anthropic", StringComparison.OrdinalIgnoreCase))
        {
            return JsonSerializer.Serialize(new Dictionary<string, object?>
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
                ["max_tokens"] = 64,
                ["stream"] = false
            });
        }

        if (string.Equals(protocolType, "Responses", StringComparison.OrdinalIgnoreCase))
        {
            return JsonSerializer.Serialize(new Dictionary<string, object?>
            {
                ["model"] = modelName,
                ["input"] = new[]
                {
                    new Dictionary<string, object?>
                    {
                        ["type"] = "message",
                        ["role"] = "user",
                        ["content"] = new[]
                        {
                            new Dictionary<string, object?>
                            {
                                ["type"] = "input_text",
                                ["text"] = message
                            }
                        }
                    }
                },
                ["max_output_tokens"] = 64,
                ["stream"] = false,
                // Codex 上游强制要求 store=false，缺失会返回 400 "store must be set to false"。
                ["store"] = false
            });
        }

        return JsonSerializer.Serialize(new Dictionary<string, object?>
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
            ["max_tokens"] = 64,
            ["stream"] = false
        });
    }

    /// <summary>
    /// 剔除 Codex 上游不接受的请求体字段。
    /// Codex（chatgpt.com/backend-api/codex/responses）对参数白名单很严格，
    /// max_output_tokens / temperature / metadata 等任一字段都会触发
    /// {"detail":"Unsupported parameter: xxx"}（400）。
    /// 复用 AITool.Protocol 的 CodexUnsupportedParameters 字段清单，避免与协议层漂移。
    /// </summary>
    private static string StripCodexUnsupportedFields(string requestBody)
    {
        try
        {
            var rootNode = System.Text.Json.Nodes.JsonNode.Parse(requestBody) as System.Text.Json.Nodes.JsonObject;
            if (rootNode is null)
            {
                return requestBody;
            }

            foreach (var field in ProxyProtocolBridge.CodexUnsupportedParameters)
            {
                rootNode.Remove(field);
            }

            if (rootNode["store"] is null)
            {
                rootNode["store"] = false;
            }

            return rootNode.ToJsonString();
        }
        catch
        {
            return requestBody;
        }
    }

    private static void MergeHeadersJson(Dictionary<string, string> target, string? headersJson)
    {
        if (string.IsNullOrWhiteSpace(headersJson)) return;
        try
        {
            var dict = JsonSerializer.Deserialize<Dictionary<string, string>>(headersJson);
            if (dict == null) return;
            foreach (var (k, v) in dict)
            {
                if (!string.IsNullOrWhiteSpace(k))
                {
                    target[k] = v ?? string.Empty;
                }
            }
        }
        catch { }
    }

    private static string ResolveClientEmulation(string? mappingEmulation, string? modelEmulation, string? siteEmulation, string protocolType, bool isAntigravity)
    {
        // 与 ProxyRequestMetadataCache.ResolveClientEmulation 口径一致：
        // 内置预设归一化返回；未知值视为自定义 HeaderProfile Key 原样透传（无匹配档案时引擎不注入任何头，无副作用）。
        foreach (var candidate in new[] { mappingEmulation, modelEmulation, siteEmulation })
        {
            var trimmed = candidate?.Trim();
            if (string.IsNullOrWhiteSpace(trimmed))
            {
                continue;
            }

            var normalized = Domain.Sites.ClientEmulationConstants.Normalize(trimmed);
            if (string.Equals(normalized, Domain.Sites.ClientEmulationConstants.None, StringComparison.OrdinalIgnoreCase))
            {
                continue;
            }

            return normalized;
        }

        if (string.Equals(protocolType, "Gemini", StringComparison.OrdinalIgnoreCase))
        {
            return Domain.Sites.ClientEmulationConstants.Antigravity;
        }

        return Domain.Sites.ClientEmulationConstants.None;
    }
}

/// <summary>
/// 单次真实请求式检测结果。
/// </summary>
public sealed class ModelHealthProbeResult
{
    /// <summary>
    /// 被检测的站点模型映射 ID
    /// </summary>
    public Guid MappingId { get; set; }
    /// <summary>
    /// 站点名称
    /// </summary>
    public string SiteName { get; set; } = string.Empty;
    /// <summary>
    /// 站点上的实际模型名称
    /// </summary>
    public string RemoteModelName { get; set; } = string.Empty;
    /// <summary>
    /// 检测结果状态：success 或 fail
    /// </summary>
    public string Status { get; set; } = string.Empty;
    /// <summary>
    /// 请求耗时（毫秒），可能为空
    /// </summary>
    public int? DurationMs { get; set; }
    /// <summary>
    /// 失败时的错误信息
    /// </summary>
    public string? ErrorMessage { get; set; }
}
