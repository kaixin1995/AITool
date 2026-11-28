using AITool.Application.Proxy;
using AITool.Application.Networking;
using System.Net.Http.Headers;
using System.Text;
using System.Text.Json;
using AITool.Application.Accounts;
using AITool.Application.Google;
using AITool.Domain.Google;
using AITool.Domain.Operations;
using SqlSugar;
using AITool.Infrastructure.Common;
using AITool.Infrastructure.Google;
using AITool.Infrastructure.Persistence;
using Microsoft.Extensions.Caching.Memory;

namespace AITool.Web.Services;

/// <summary>
/// Google 账号额度主动查询实现（IAccountQuotaProvider，ProviderKey="google"）。
/// <para>
/// Antigravity：并行查询 <c>v1internal:fetchAvailableModels</c>（模型级剩余比例，兼容回退）与
/// <c>v1internal:retrieveUserQuotaSummary</c>（含 5 小时与周配额双桶，需 ProjectId），合并解析并持久化。
/// </para>
/// </summary>
public sealed class GoogleAccountQuotaService : IAccountQuotaProvider
{
    private static readonly TimeSpan ResultCacheTtl = TimeSpan.FromSeconds(30);

    private readonly NetworkBoundOAuthClientFactory? _networkFactory;
    private readonly HttpClient _httpClient;
    private readonly AntigravityDesktopHeaders _headers;
    private readonly AppDbContext _dbContext;
    private readonly ProxyRequestMetadataCache _metadataCache;
    private readonly IMemoryCache _resultCache;
    private readonly GoogleCredentialRefreshService _credentialRefreshService;
    private readonly ILogger<GoogleAccountQuotaService> _logger;
    private readonly IQuotaRecheckScheduleStore? _scheduleStore;

    /// <summary>single-flight：同 accountId 并发只一次真实请求。KeyedAsyncLock 会在账号不再使用时回收锁条目。</summary>
    private static readonly KeyedAsyncLock Locks = new();

    public GoogleAccountQuotaService(
        HttpClient httpClient,
        AppDbContext dbContext,
        ProxyRequestMetadataCache metadataCache,
        IMemoryCache resultCache,
        GoogleCredentialRefreshService credentialRefreshService,
        ILogger<GoogleAccountQuotaService> logger,
        IQuotaRecheckScheduleStore? scheduleStore = null,
        NetworkBoundOAuthClientFactory? networkFactory = null,
        IHeaderProfileCatalogService? profiles = null)
    {
        _networkFactory = networkFactory;
        _httpClient = httpClient;
        _headers = new AntigravityDesktopHeaders(profiles);
        _dbContext = dbContext;
        _metadataCache = metadataCache;
        _resultCache = resultCache;
        _credentialRefreshService = credentialRefreshService;
        _logger = logger;
        _scheduleStore = scheduleStore;
    }

    public string ProviderKey => "google";

    /// <summary>
    /// 自动禁用/恢复仅看 Gemini 系列窗口（含 5 小时与周配额，任一达到阈值即触发禁用）；
    /// Claude/GPT-OSS 桶耗尽不禁用。
    /// </summary>
    public double? SelectDisablePercent(AccountQuotaSnapshot snapshot)
    {
        var geminiPercents = snapshot.Windows
            .Where(window => GoogleQuotaParser.IsGeminiBucket(window.Id) && window.UsedPercent.HasValue)
            .Select(window => window.UsedPercent!.Value)
            .ToList();
        return geminiPercents.Count == 0 ? null : geminiPercents.Max();
    }

    /// <summary>额度查询结果（内部口径）。</summary>
    private sealed record GoogleQuotaInfo
    {
        public bool Success { get; init; }
        public string? Error { get; init; }
        public bool UpstreamUnauthorized { get; init; }
        public string? PlanType { get; init; }
        public string RawJson { get; init; } = string.Empty;
        public DateTimeOffset CheckedAt { get; init; } = DateTimeOffset.UtcNow;
        public IReadOnlyList<GoogleQuotaWindow> Windows { get; init; } = [];
    }

    private sealed record GoogleQuotaWindow
    {
        public string Id { get; init; } = string.Empty;
        public string Label { get; init; } = string.Empty;
        public double UsedPercent { get; init; }
        public string ResetLabel { get; init; } = "N/A";
        public DateTimeOffset? ResetAtUtc { get; init; }
        public double? LimitWindowSeconds { get; init; }
    }

    public async Task<IReadOnlyList<AccountQuotaTarget>> GetAccountsAsync(CancellationToken cancellationToken)
    {
        using var client = _dbContext.Client.CopyNew();
        var accounts = await client.Queryable<GoogleAccount>()
            .Where(a => !a.DisabledByFeatureToggle && !a.DisabledByUpstream)
            .OrderBy(a => a.LastQuotaCheckedAt)
            .ToListAsync(cancellationToken);

        return accounts.Select(ToQuotaTarget).ToList();
    }

    public async Task<AccountQuotaTarget?> GetAccountAsync(Guid accountId, CancellationToken cancellationToken)
    {
        var account = await _dbContext.GoogleAccounts
            .Where(a => a.Id == accountId && !a.DisabledByFeatureToggle && !a.DisabledByUpstream).FirstAsync(cancellationToken);
        return account is null ? null : ToQuotaTarget(account);
    }

    public async Task<IReadOnlyList<AccountQuotaTarget>> FindByLinkedSiteIdsAsync(
        IReadOnlyList<Guid> siteIds,
        CancellationToken cancellationToken)
    {
        var accounts = await _dbContext.GoogleAccounts
            .Where(a => siteIds.Contains(a.LinkedSiteId))
            .ToListAsync(cancellationToken);
        return accounts.Select(ToQuotaTarget).ToList();
    }

    public AccountQuotaSnapshot? ParseCachedQuota(string rawJson)
    {
        if (string.IsNullOrWhiteSpace(rawJson))
        {
            return null;
        }

        try
        {
            var windows = GoogleQuotaParser.Parse(rawJson);
            if (windows is null)
            {
                return null;
            }

            return new AccountQuotaSnapshot
            {
                Success = true,
                RawJson = rawJson,
                Windows = windows.Select(ToQuotaWindow).ToList(),
            };
        }
        catch
        {
            return null;
        }
    }

    public async Task<AccountQuotaSnapshot> QueryAsync(
        AccountQuotaTarget account,
        bool forceRefresh,
        CancellationToken cancellationToken)
    {
        var current = (await _dbContext.GoogleAccounts
            .Where(a => a.Id == account.AccountId)
            .ToListAsync(cancellationToken))
            .FirstOrDefault();

        if (current is null)
        {
            return new AccountQuotaSnapshot
            {
                Success = false,
                Error = "账号不存在",
                CheckedAt = DateTimeOffset.UtcNow,
            };
        }

        var info = await QueryAsync(current, forceRefresh, cancellationToken);
        return ToQuotaSnapshot(info);
    }

    public async Task SetEnabledAsync(
        AccountQuotaTarget account,
        bool enabled,
        string reason,
        CancellationToken cancellationToken)
    {
        if ((enabled && string.Equals(reason, "quota-recovered", StringComparison.OrdinalIgnoreCase)) ||
            (!enabled && string.Equals(reason, "quota-threshold", StringComparison.OrdinalIgnoreCase)))
        {
            await QuotaAccountStateWriter.ChangeAsync(_dbContext, ProviderKey, account.AccountId, enabled,
                _scheduleStore, _logger, cancellationToken, account.QuotaRecheckLeaseToken);
            _metadataCache.InvalidateRouteTargets();
            _metadataCache.InvalidateGoogleAccounts();
            return;
        }

        if (enabled)
        {
            await QuotaAccountStateWriter.EnableAsync(_dbContext, ProviderKey, account.AccountId,
                string.Equals(reason, "feature-toggle-on", StringComparison.OrdinalIgnoreCase), false, cancellationToken);
            _metadataCache.InvalidateRouteTargets();
            _metadataCache.InvalidateGoogleAccounts();
            return;
        }

        using var client = _dbContext.Client.CopyNew();
        client.Ado.ExecuteCommand("PRAGMA busy_timeout=5000;");
        var current = (await client.Queryable<GoogleAccount>()
            .Where(a => a.Id == account.AccountId)
            .ToListAsync(cancellationToken))
            .FirstOrDefault();
        if (current is null) return;

        if (enabled)
        {
            if (current.RequiresReauth) return;
            current.IsEnabled = true;
            if (string.Equals(reason, "feature-toggle-on", StringComparison.OrdinalIgnoreCase))
            {
                current.DisabledByFeatureToggle = false;
            }
        }
        else
        {
            current.IsEnabled = false;
            if (string.Equals(reason, "feature-toggle-off", StringComparison.OrdinalIgnoreCase))
            {
                current.DisabledByFeatureToggle = account.IsEnabled;
            }
        }

        await client.Updateable(current)
            .UpdateColumns(x => new { x.IsEnabled, x.DisabledByFeatureToggle })
            .ExecuteCommandAsync(cancellationToken);
        await SetLinkedSiteEnabledAsync(client, current.LinkedSiteId, enabled, cancellationToken);
        _metadataCache.InvalidateRouteTargets();
        _metadataCache.InvalidateGoogleAccounts();
    }

    public async Task ApplyFeatureToggleAsync(bool enabled, CancellationToken cancellationToken)
    {
        using var client = _dbContext.Client.CopyNew();
        client.Ado.ExecuteCommand("PRAGMA busy_timeout=5000;");
        var accounts = await client.Queryable<GoogleAccount>().ToListAsync(cancellationToken);

        foreach (var account in accounts)
        {
            if (enabled)
            {
                await QuotaAccountStateWriter.EnableAsync(_dbContext, ProviderKey, account.Id,
                    true, true, cancellationToken);
                await client.Updateable<GoogleAccount>()
                    .SetColumns(x => new GoogleAccount { DisabledByFeatureToggle = false })
                    .Where(x => x.Id == account.Id && x.RequiresReauth && x.DisabledByFeatureToggle)
                    .Where(x => SqlFunc.Subqueryable<SystemRuntimeSettings>().Where(s => s.Id == 1 && s.OAuthFeaturesEnabled).Any())
                    .ExecuteCommandAsync(cancellationToken);
                continue;
            }

            if (!enabled)
            {
                account.DisabledByFeatureToggle = account.IsEnabled;
                account.IsEnabled = false;
                await client.Updateable(account)
                    .UpdateColumns(x => new { x.IsEnabled, x.DisabledByFeatureToggle })
                    .ExecuteCommandAsync(cancellationToken);
                await SetLinkedSiteEnabledAsync(client, account.LinkedSiteId, false, cancellationToken);
            }
        }

        _metadataCache.InvalidateRouteTargets();
        _metadataCache.InvalidateGoogleAccounts();
    }

    private async Task<GoogleQuotaInfo> QueryAsync(GoogleAccount account, bool forceRefresh, CancellationToken cancellationToken)
    {
        var cacheKey = "google-quota-" + account.Id.ToString("N");
        if (!forceRefresh && _resultCache.TryGetValue(cacheKey, out GoogleQuotaInfo? cached) && cached != null)
        {
            return cached;
        }

        using (await Locks.WaitAsync(account.Id.ToString("N"), cancellationToken))
        {
            if (!forceRefresh && _resultCache.TryGetValue(cacheKey, out cached) && cached != null)
            {
                return cached;
            }

            var info = await QueryUpstreamAsync(account, cancellationToken, allowTokenRefresh: true);

            if (info.Success)
            {
                try
                {
                    using var writeClient = _dbContext.Client.CopyNew();
                    writeClient.Ado.ExecuteCommand("PRAGMA busy_timeout=5000;");
                    account.LastQuotaRawJson = info.RawJson;
                    account.LastQuotaCheckedAt = DateTimeOffset.UtcNow;
                    await writeClient.Updateable(account)
                        .UpdateColumns(x => new { x.LastQuotaRawJson, x.LastQuotaCheckedAt })
                        .ExecuteCommandAsync(cancellationToken);
                    _metadataCache.InvalidateGoogleAccounts();

                    var runtime = await _metadataCache.GetRuntimeSettingsAsync(cancellationToken);
                    if (account.IsEnabled)
                    {
                        var geminiPercent = GetGeminiUsedPercent(info);
                        var threshold = (double)runtime.OAuthAutoDisableThresholdPercent;
                        if (geminiPercent.HasValue && geminiPercent.Value >= threshold)
                        {
                            await DisableAccountAsync(account, cancellationToken,
                                $"Gemini 额度使用 {geminiPercent.Value:F1}% 达到全局阈值 {threshold}");
                        }
                    }
                }
                catch (Exception ex)
                {
                    _logger.LogWarning(ex, "Persist google quota result failed for account {Id}", account.Id);
                }
            }

            if (info.UpstreamUnauthorized) _resultCache.Remove(cacheKey);
            else _resultCache.Set(cacheKey, info, ResultCacheTtl);
            return info;
        }
    }

    private async Task<GoogleQuotaInfo> QueryUpstreamAsync(GoogleAccount account, CancellationToken ct, bool allowTokenRefresh)
    {
        if (string.IsNullOrEmpty(account.AccessToken))
        {
            return new GoogleQuotaInfo { Success = false, Error = "账号无 access_token" };
        }

        try
        {
            var credential = new ForwardOAuthCredentialSnapshot(ProviderKey, account.Id, account.LinkedSiteId,
                account.AccessToken, account.RefreshToken, account.LastRefreshAt);
            var baseUrl = GoogleAccountKinds.GetBaseUrl(account.AccountKind);
            var hasProject = !string.IsNullOrWhiteSpace(account.ProjectId);
            var payload = hasProject
                ? JsonSerializer.Serialize(new { project = account.ProjectId })
                : "{}";

            using var network = _networkFactory?.CreateForAccount(new AccountIdentity("google", account.Id), "quota");
            if (network is not null) network.HttpClient.Timeout = _httpClient.Timeout;
            var client = network?.HttpClient ?? _httpClient;
            using var requestBudget = CancellationTokenSource.CreateLinkedTokenSource(ct);
            if (_httpClient.Timeout != Timeout.InfiniteTimeSpan) requestBudget.CancelAfter(_httpClient.Timeout);

            var modelsTask = TrySendInternalQuotaPostAsync(
                client, $"{baseUrl}/v1internal:fetchAvailableModels", account.AccessToken, payload, requestBudget.Token);
            var summaryTask = hasProject
                ? TrySendInternalQuotaPostAsync(client, $"{baseUrl}/v1internal:retrieveUserQuotaSummary", account.AccessToken, payload, requestBudget.Token)
                : Task.FromResult<(HttpResponseMessage? Response, Exception? Error)>((null, null));

            await Task.WhenAll(modelsTask, summaryTask);

            var (modelsResponse, modelsException) = modelsTask.Result;
            var (summaryResponse, summaryException) = summaryTask.Result;
            using var ownedModelsResponse = modelsResponse;
            using var ownedSummaryResponse = summaryResponse;

            if (ct.IsCancellationRequested)
            {
                ct.ThrowIfCancellationRequested();
            }

            if (modelsException is not null)
            {
                throw modelsException;
            }

            var response = modelsResponse!;
            if (summaryException is not null)
            {
                _logger.LogDebug(summaryException, "Optional retrieveUserQuotaSummary failed for Google account {Id}", account.Id);
            }

            var anyUnauthorized = response.StatusCode == System.Net.HttpStatusCode.Unauthorized
                || summaryResponse?.StatusCode == System.Net.HttpStatusCode.Unauthorized;

            if (!response.IsSuccessStatusCode || anyUnauthorized)
            {
                if (response.StatusCode == System.Net.HttpStatusCode.Forbidden)
                {
                    await _credentialRefreshService.DisableAsync(account.LinkedSiteId, "quota-403", ct, account.AccessToken);
                }

                if (anyUnauthorized && allowTokenRefresh && !string.IsNullOrWhiteSpace(account.RefreshToken))
                {
                    string? refreshed;
                    try { refreshed = await _credentialRefreshService.RefreshForAccountAsync(account.Id, account.AccessToken, ct); }
                    catch (Exception ex) when (ex is not OperationCanceledException)
                    {
                        if (ex is AITool.Application.OAuth.OAuthRefreshRefusedException)
                            await new ForwardOAuthInvalidationService(_dbContext, _metadataCache).InvalidateAsync(credential.AccessToken!, credential, ct);
                        return new GoogleQuotaInfo { Success = false, UpstreamUnauthorized = true, Error = "上游 HTTP 401，凭证刷新失败，请检查后重试：" + ex.Message };
                    }
                    if (!string.IsNullOrWhiteSpace(refreshed))
                    {
                        var refreshedAccount = await _dbContext.GoogleAccounts.InSingleAsync(account.Id);
                        if (refreshedAccount is not null && refreshedAccount.AccessToken == refreshed)
                            return await QueryUpstreamAsync(refreshedAccount, ct, allowTokenRefresh: false);
                        return new GoogleQuotaInfo { Success = false, UpstreamUnauthorized = true, Error = "上游 HTTP 401，账号凭证已更新，请重试" };
                    }
                    return new GoogleQuotaInfo { Success = false, UpstreamUnauthorized = true, Error = "凭证刷新未完成，请稍后重试" };
                }

                var unauthorized = anyUnauthorized;
                if (unauthorized)
                    await new ForwardOAuthInvalidationService(_dbContext, _metadataCache).InvalidateAsync(credential.AccessToken!, credential, ct);
                var errorBody = unauthorized ? string.Empty : await response.Content.ReadAsStringAsync(requestBudget.Token);
                return new GoogleQuotaInfo { Success = false, UpstreamUnauthorized = unauthorized, Error = $"上游返回 {(int)response.StatusCode}", RawJson = errorBody };
            }

            var body = await response.Content.ReadAsStringAsync(requestBudget.Token);
            string? summaryBody = null;
            if (summaryResponse is { IsSuccessStatusCode: true })
            {
                try
                {
                    summaryBody = await summaryResponse.Content.ReadAsStringAsync(requestBudget.Token);
                }
                catch (OperationCanceledException) when (requestBudget.Token.IsCancellationRequested)
                {
                    // 摘要端点读取超时不阻断主配额接口，降级沿用模型列表结果。
                }
                catch (Exception ex) when (ex is not OperationCanceledException)
                {
                    _logger.LogDebug(ex, "Read retrieveUserQuotaSummary body failed for Google account {Id}", account.Id);
                }
            }

            var mergedJson = GoogleQuotaParser.MergeQuotaPayloads(body, summaryBody);
            var windows = GoogleQuotaParser.Parse(mergedJson);
            return new GoogleQuotaInfo
            {
                Success = true,
                PlanType = account.SubscriptionTier,
                RawJson = mergedJson,
                Windows = (windows ?? []).Select(w => new GoogleQuotaWindow
                {
                    Id = w.Id,
                    Label = w.Label,
                    UsedPercent = w.UsedPercent,
                    ResetLabel = w.ResetLabel,
                    ResetAtUtc = w.ResetAtUtc,
                    LimitWindowSeconds = w.LimitWindowSeconds,
                }).ToList(),
            };
        }
        catch (Exception ex)
        {
            return new GoogleQuotaInfo { Success = false, Error = ex.Message };
        }
    }

    private async Task<(HttpResponseMessage? Response, Exception? Error)> TrySendInternalQuotaPostAsync(
        HttpClient client,
        string url,
        string accessToken,
        string payload,
        CancellationToken ct)
    {
        try
        {
            using var request = new HttpRequestMessage(HttpMethod.Post, url)
            {
                Content = new StringContent(payload, Encoding.UTF8, "application/json")
            };
            request.Headers.Authorization = new AuthenticationHeaderValue("Bearer", accessToken);
            await _headers.ApplyAsync(request, ct);
            var response = AntigravityDesktopHeaders.DecodeResponse(
                await client.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, ct));
            return (response, null);
        }
        catch (Exception ex)
        {
            return (null, ex);
        }
    }

    /// <summary>自动禁用判定：取全部 Gemini 窗口（5H/周配额）的最高已用百分比（Claude/GPT-OSS 桶耗尽不禁用）。</summary>
    private static double? GetGeminiUsedPercent(GoogleQuotaInfo info)
    {
        var values = info.Windows
            .Where(window => GoogleQuotaParser.IsGeminiBucket(window.Id))
            .Select(window => window.UsedPercent)
            .ToList();
        return values.Count == 0 ? null : values.Max();
    }

    private static AccountQuotaTarget ToQuotaTarget(GoogleAccount account) => new()
    {
        ProviderKey = "google",
        AccountId = account.Id,
        DisplayName = account.DisplayName,
        LinkedSiteId = account.LinkedSiteId,
        IsEnabled = account.IsEnabled,
        IsQuotaCooling = account.IsQuotaCooling,
        DisabledByFeatureToggle = account.DisabledByFeatureToggle,
        ManuallyDisabled = account.ManuallyDisabled,
        DisabledByUpstream = account.DisabledByUpstream || account.RequiresReauth,
        TokenExpiresAt = account.TokenExpiresAt,
        LastQuotaCheckedAt = account.LastQuotaCheckedAt,
        LastQuotaRawJson = account.LastQuotaRawJson,
    };

    private static AccountQuotaSnapshot ToQuotaSnapshot(GoogleQuotaInfo info) => new()
    {
        Success = info.Success,
        Error = info.Error,
        UpstreamUnauthorized = info.UpstreamUnauthorized,
        PlanType = info.PlanType,
        RawJson = info.RawJson,
        CheckedAt = info.CheckedAt,
        Windows = info.Windows.Select(ToQuotaWindow).ToList(),
    };

    private static AccountQuotaWindow ToQuotaWindow(GoogleQuotaWindow window) => new()
    {
        Id = window.Id,
        Label = window.Label,
        UsedPercent = window.UsedPercent,
        ResetLabel = window.ResetLabel,
        ResetAtUtc = window.ResetAtUtc,
        LimitWindowSeconds = window.LimitWindowSeconds,
    };

    private static AccountQuotaWindow ToQuotaWindow(GoogleQuotaParser.Window window) => new()
    {
        Id = window.Id,
        Label = window.Label,
        UsedPercent = window.UsedPercent,
        ResetLabel = window.ResetLabel,
        ResetAtUtc = window.ResetAtUtc,
        LimitWindowSeconds = window.LimitWindowSeconds,
    };

    private static async Task SetLinkedSiteEnabledAsync(
        SqlSugar.ISqlSugarClient client,
        Guid linkedSiteId,
        bool enabled,
        CancellationToken cancellationToken)
    {
        var site = await client.Queryable<Domain.Sites.Site>().InSingleAsync(linkedSiteId);
        if (site is null || site.IsEnabled == enabled) return;

        site.IsEnabled = enabled;
        await client.Updateable(site)
            .UpdateColumns(x => new { x.IsEnabled })
            .ExecuteCommandAsync(cancellationToken);
    }

    private async Task DisableAccountAsync(GoogleAccount account, CancellationToken ct, string reason)
    {
        await SetEnabledAsync(ToQuotaTarget(account), false, "quota-threshold", ct);
        _logger.LogWarning("Google account {Id} auto-disabled: {Reason}", account.Id, reason);
    }

}
