using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using AITool.Application.Accounts;
using AITool.Application.OAuth;
using AITool.Domain.Sites;

namespace AITool.Infrastructure.OAuth;

/// <summary>
/// WorkBuddy（腾讯 CodeBuddy 桌面版 Agent 计划）厂商定义（VendorKey=workbuddy-cn / workbuddy-global）。
/// <para>
/// 端点与风控头对齐 workbuddy-manager（ithtelab）与 magpie 社区插件的逆向（同源 workbuddy2api）：
/// 登录为<b>纯轮询式</b>——POST {chat}/v2/plugin/auth/state?platform=CLI 发码（返回 authUrl 扫码页），
/// 轮询 GET {chat}/v2/plugin/auth/token?state= 拿令牌，GET {chat}/v2/plugin/login/account 取账号信息
///（无需本地回调端口，服务器部署天然适配）；刷新走 POST {chat}/v2/plugin/auth/token/refresh，
/// refresh_token 放 <c>X-Refresh-Token</c> 头（Authorization 仍带旧 access，<c>X-Auth-Refresh-Source: plugin</c>
/// 为官方客户端渠道标识）；额度走 billing 域 get-user-resource（个人）与 get-enterprise-user-usage（企业），
/// 余额为积分制（无百分比，窗口只展示套餐到期时刻，不参与自动禁用——空 UsedPercent 的窗口天然被巡检忽略）。
/// 聊天为 OpenAI 兼容（{chat}/v2）；转发请求带全套官方客户端指纹头（x-stainless / X-IDE / X-Agent /
/// X-Conversation 等对齐真实抓包，版本常量见 WorkBuddyClientConstants）；每账号稳定设备指纹头
/// （X-Machine-ID/X-Session-ID = sha256("wb2a:{purpose}:{uid}")[:36]）与身份头（X-User-Id/X-Domain）
/// 在登录时算好并写入站点头。
/// </para>
/// </summary>
public sealed class WorkBuddyOAuthVendor : IDeviceOAuthVendor
{
    private const string ClientVersion = WorkBuddyClientConstants.ClientVersion;
    private const string CliVersion = WorkBuddyClientConstants.CliVersion;

    private sealed record SiteSpec(string Key, string Label, string ChatBase, string BillingBase, string Origin, string Language, string PlatformSegment)
    {
        public static SiteSpec China { get; } = new(
            "workbuddy-cn", "WorkBuddy",
            "https://copilot.tencent.com", "https://www.codebuddy.cn",
            "https://www.codebuddy.cn", "zh-CN", "WorkBuddy");

        public static SiteSpec Global { get; } = new(
            "workbuddy-global", "WorkBuddy AI（国际版）",
            "https://www.workbuddy.ai", "https://www.workbuddy.ai",
            "https://www.workbuddy.ai", "en-US", "WorkBuddy AI");
    }

    private readonly HttpClient _httpClient;
    private readonly SiteSpec _site;

    public WorkBuddyOAuthVendor(HttpClient httpClient, bool global = false)
    {
        _httpClient = httpClient;
        _site = global ? SiteSpec.Global : SiteSpec.China;
    }

    public string VendorKey => _site.Key;

    public string Label => _site.Label;

    /// <summary>聊天 UA 三段式（WorkBuddy/&lt;ver&gt; &lt;平台&gt;/&lt;ver&gt; CLI/&lt;cli&gt;，平台段随版本变）。</summary>
    private string ChatUserAgent => $"WorkBuddy/{ClientVersion} {_site.PlatformSegment}/{ClientVersion} CLI/{CliVersion}";

    /// <summary>billing 域 UA 单段式（官方客户端在白名单接口显式覆写）。</summary>
    private const string BillingUserAgent = "WorkBuddy/" + ClientVersion;

    public IReadOnlyList<(string Slug, string DisplayName)> DefaultModels { get; } =
    [
        ("deepseek-v4.1", "DeepSeek V4.1 (WorkBuddy)"),
        ("kimi-k2.8-preview", "Kimi K2.8 Preview (WorkBuddy)"),
        ("hy4-preview", "Hunyuan HY4 Preview (WorkBuddy)"),
    ];

    /// <summary>聊天站点：OpenAI 兼容 + 官方客户端全套指纹头；每账号头（指纹/身份）由供给器从 ExtraJson.chatHeaders 合并。</summary>
    public bool SupportsModelFetch => true;

    public DeviceOAuthChatSiteConfig? ChatSiteConfig => new(
        _site.ChatBase + "/v2",
        "OpenAI",
        SupportsOpenAi: true,
        SupportsAnthropic: false,
        SupportsResponses: false,
        new Dictionary<string, string>
        {
            // 官方客户端静态指纹（对齐 5.9.3 / CLI 2.165.0 真实抓包，渠道校验 code 11128 要求完整客户端形态）。
            ["User-Agent"] = ChatUserAgent,
            ["Accept-Language"] = _site.Language,
            ["X-Requested-With"] = "XMLHttpRequest",
            ["X-Agent-Intent"] = "craft",
            ["X-Agent-Purpose"] = "conversation",
            ["X-Agent-Runtime"] = "local-agent",
            ["X-Agent-Type"] = "main",
            ["X-CodeBuddy-Request"] = "1",
            ["X-Conversation-ID"] = "${guid}",
            ["X-Conversation-Message-ID"] = "${guid}",
            ["X-Conversation-Request-ID"] = "${guid}",
            ["X-Root-Request-ID"] = "${guid}",
            ["acp-connection-id"] = "${guid}",
            ["X-IDE-Type"] = _site.PlatformSegment,
            ["X-IDE-Name"] = _site.PlatformSegment,
            ["X-IDE-Version"] = ClientVersion,
            ["X-Product"] = "SaaS",
            ["X-Request-ID"] = "${guid}",
            ["x-stainless-arch"] = "x64",
            ["x-stainless-lang"] = "js",
            ["x-stainless-os"] = "Windows",
            ["x-stainless-package-version"] = WorkBuddyClientConstants.StainlessPackageVersion,
            ["x-stainless-retry-count"] = "0",
            ["x-stainless-runtime"] = "node",
            ["x-stainless-runtime-version"] = WorkBuddyClientConstants.StainlessRuntimeVersion,
            ["Origin"] = _site.Origin,
            ["Referer"] = _site.Origin + "/",
            // 上游只接受流式请求（code 11101「Non-stream chat request is currently not supported」）。
            // 转发层识别此标记后强制 stream:true，并在客户端非流式时把 SSE 聚合回完整 JSON。
            ["X-AITool-Force-Stream"] = "true",
            // 渠道校验（code 11128）是内容审查：转发层识别此标记后按 WorkBuddyChatAdapter
            // 改写请求体（已知官方客户端提示词整行替换 + 拼写修正 + 首消息补 system）。内部标记，不透传。
            ["X-AITool-Rewrite-Channel"] = "workbuddy",
        })
    {
        DomainIdentityHeaderName = "X-Domain",
    };

    public async Task<DeviceOAuthStartResult> StartSignInAsync(CancellationToken cancellationToken)
    {
        var (status, body) = await CallAsync(HttpMethod.Post, _site.ChatBase + "/v2/plugin/auth/state?platform=CLI",
            headers: ChatHeaders(), body: "{}", cancellationToken: cancellationToken);
        if (status != 200)
        {
            throw new InvalidOperationException($"WorkBuddy 发码失败：HTTP {status}");
        }

        var envelope = JsonDocument.Parse(body).RootElement.Clone();
        var (code, data) = UnwrapEnvelope(envelope);
        var state = data.ValueKind == JsonValueKind.Object ? GetString(data, "state") : null;
        var authUrl = data.ValueKind == JsonValueKind.Object ? GetString(data, "authUrl") : null;
        if (string.IsNullOrWhiteSpace(state) || string.IsNullOrWhiteSpace(authUrl))
        {
            throw new InvalidOperationException($"WorkBuddy 发码响应不完整（code={code}）");
        }

        var session = JsonSerializer.Serialize(new WorkBuddySession
        {
            State = state!,
            DeadlineUtc = DateTimeOffset.UtcNow.AddMinutes(15),
        });
        return new DeviceOAuthStartResult(authUrl!, null, "请在打开的页面扫码授权 WorkBuddy 账号", session);
    }

    public async Task<DeviceOAuthPollResult> PollSignInAsync(string sessionJson, CancellationToken cancellationToken)
    {
        var session = JsonSerializer.Deserialize<WorkBuddySession>(sessionJson)
            ?? throw new InvalidOperationException("登录会话无效，请重新发起");
        if (DateTimeOffset.UtcNow >= session.DeadlineUtc)
        {
            return new DeviceOAuthPollResult { IsExpired = true, Error = "二维码已过期，请重新发起" };
        }

        // ① 轮询令牌：未授权前业务码非 0 / 无 accessToken → pending。
        var (status, body) = await CallAsync(HttpMethod.Get,
            _site.ChatBase + "/v2/plugin/auth/token?state=" + Uri.EscapeDataString(session.State),
            headers: ChatHeaders(), cancellationToken: cancellationToken);
        if (status != 200)
        {
            return new DeviceOAuthPollResult { IsPending = true };
        }

        var (_, data) = UnwrapEnvelope(JsonDocument.Parse(body).RootElement.Clone());
        var accessToken = data.ValueKind == JsonValueKind.Object ? GetString(data, "accessToken") : null;
        if (string.IsNullOrWhiteSpace(accessToken))
        {
            return new DeviceOAuthPollResult { IsPending = true };
        }

        // ② 账号信息（uid/昵称/企业 id）。
        string uid;
        string? nickname = null;
        string? enterpriseId = null;
        try
        {
            var (acctStatus, acctBody) = await CallAsync(HttpMethod.Get,
                _site.ChatBase + "/v2/plugin/login/account?state=" + Uri.EscapeDataString(session.State),
                headers: ChatHeaders(accessToken!), cancellationToken: cancellationToken);
            var (_, acct) = acctStatus == 200
                ? UnwrapEnvelope(JsonDocument.Parse(acctBody).RootElement.Clone())
                : (0, default(JsonElement));
            uid = acct.ValueKind == JsonValueKind.Object ? GetString(acct, "uid") ?? string.Empty : string.Empty;
            nickname = acct.ValueKind == JsonValueKind.Object ? GetString(acct, "nickname") : null;
            enterpriseId = acct.ValueKind == JsonValueKind.Object ? GetString(acct, "enterpriseId") : null;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            uid = string.Empty; // 账号信息失败不阻断登录（uid 影响指纹头，缺失时上游按匿名处理）
        }

        if (string.IsNullOrEmpty(uid))
        {
            return new DeviceOAuthPollResult { IsPending = true, Error = "已授权，正在获取账号信息" };
        }

        // ③ 每账号稳定设备指纹（sha256("wb2a:{purpose}:{uid}")[:36]，跨重启恒定、账号间互异）+ 身份头。
        var chatHeaders = new Dictionary<string, string>
        {
            ["X-Machine-ID"] = DeriveFingerprint("machine", uid),
            ["X-Session-ID"] = DeriveFingerprint("session", uid),
            ["X-User-Id"] = uid,
        };
        var extra = new Dictionary<string, object>
        {
            ["realm"] = _site.Key,
            ["uid"] = uid,
            ["chatHeaders"] = chatHeaders,
        };
        if (!string.IsNullOrWhiteSpace(enterpriseId))
        {
            extra["enterpriseId"] = enterpriseId!;
        }

        var domain = data.ValueKind == JsonValueKind.Object ? GetString(data, "domain") : null;
        if (!string.IsNullOrWhiteSpace(domain))
        {
            extra["domain"] = domain!;
            // 官方客户端聊天请求携带账号域身份头（X-Domain），渠道校验的一部分。
            chatHeaders["X-Domain"] = domain!;
        }

        return new DeviceOAuthPollResult
        {
            Tokens = new DeviceOAuthTokenSet
            {
                AccessToken = accessToken!,
                RefreshToken = GetString(data, "refreshToken"),
                ExpiresAt = DateTimeOffset.UtcNow.AddSeconds(GetNumber(data, "expiresIn") is > 0 and { } loginSeconds ? loginSeconds : 3600),
            },
            ExternalUserId = uid,
            DisplayName = nickname,
            ExtraJson = JsonSerializer.Serialize(extra),
        };
    }

    /// <summary>刷新：refresh_token 走 X-Refresh-Token 头，Authorization 仍带旧 access（官方客户端形态）。</summary>
    public async Task<DeviceOAuthTokenSet> RefreshTokenAsync(DeviceOAuthTokenSet current, string? extraJson, CancellationToken cancellationToken)
    {
        var refresh = current.RefreshToken?.Trim();
        if (string.IsNullOrWhiteSpace(refresh))
        {
            throw new DeviceOAuthRefreshRefusedException("该账号没有 refreshToken（只能重新扫码登录）");
        }

        var headers = ChatHeaders(string.IsNullOrWhiteSpace(current.AccessToken) ? null : current.AccessToken!.Trim());
        headers["X-Refresh-Token"] = refresh!;
        headers["X-Auth-Refresh-Source"] = "plugin";
        var uid = ReadStringExtra(extraJson, "uid");
        if (!string.IsNullOrWhiteSpace(uid))
        {
            // 指纹头与身份头同发（对齐参考实现 _hdr(realm, token, uid)：uid 已知却不带指纹是风控关联信号）。
            headers["X-User-Id"] = uid!;
            headers["X-Machine-ID"] = DeriveFingerprint("machine", uid!);
            headers["X-Session-ID"] = DeriveFingerprint("session", uid!);
        }

        var enterpriseId = ReadStringExtra(extraJson, "enterpriseId");
        if (!string.IsNullOrWhiteSpace(enterpriseId))
        {
            headers["X-Enterprise-Id"] = enterpriseId!;
        }

        var (status, body) = await CallAsync(HttpMethod.Post,
            _site.ChatBase + "/v2/plugin/auth/token/refresh", headers: headers, body: "{}", cancellationToken: cancellationToken);
        if (status != 200)
        {
            if (status is >= 400 and < 500)
            {
                // 12153/会话死亡等：登录态已失效，重试无意义。
                throw new DeviceOAuthRefreshRefusedException("WorkBuddy 登录态已失效，请重新扫码登录");
            }

            throw new InvalidOperationException($"WorkBuddy 刷新暂时失败：HTTP {status}");
        }

        var envelope = JsonDocument.Parse(body).RootElement.Clone();
        var (code, data) = UnwrapEnvelope(envelope);
        // 两种形态都认：{code,data} 信封或裸 token 对象（对齐参考实现）。
        if (data.ValueKind is not JsonValueKind.Object)
        {
            data = envelope;
        }

        var newAccess = GetString(data, "accessToken");
        if (string.IsNullOrWhiteSpace(newAccess))
        {
            // 业务码 12153（会话死亡）：登录态失效，重试无意义 → 需重登而非无限退避重试。
            if (code == 12153)
            {
                throw new DeviceOAuthRefreshRefusedException("WorkBuddy 登录态已失效（code 12153），请重新扫码登录");
            }

            throw new InvalidOperationException("WorkBuddy 刷新响应缺少 accessToken");
        }

        return new DeviceOAuthTokenSet
        {
            AccessToken = newAccess!,
            // 上游可能不回传新 refreshToken/expiresIn：缺省保留旧值。
            RefreshToken = (data.ValueKind == JsonValueKind.Object ? GetString(data, "refreshToken") : null) ?? refresh,
            ExpiresAt = GetNumber(data, "expiresIn") is > 0 and < 315_360_000 and { } seconds
                ? DateTimeOffset.UtcNow.AddSeconds(seconds)
                : current.ExpiresAt,
        };
    }

    public Task<DeviceOAuthTokenSet> RefreshTokenAsync(string refreshToken, string? extraJson, CancellationToken cancellationToken)
        => RefreshTokenAsync(new DeviceOAuthTokenSet { AccessToken = string.Empty, RefreshToken = refreshToken }, extraJson, cancellationToken);

    public Task<DeviceOAuthTokenSet> RefreshTokenAsync(string refreshToken, CancellationToken cancellationToken)
        => RefreshTokenAsync(refreshToken, null, cancellationToken);

    /// <summary>
    /// 模型目录两级取数（对齐 workbuddy-manager fetch_models）：企业端点与 /v3/config 并发请求，
    /// 合并时 v3 为主、企业补缺。国内版按各路非空 agents(name=cli) 白名单过滤合并结果；国内两路
    /// 都剔除非对话模型（nes-/completion-/codewise- 前缀、输出 ≤256、text-to-image）；国际版取全量。
    /// </summary>
    private sealed record ModelProbeResult(JsonElement? Data, string? Error);

    /// <summary>
    /// 按候选路径顺序取一路模型数据（如 Global 的 /v2 失败时回退 /console）。
    /// 仅本路内部串行尝试路径；企业目录与 /v3/config 两路由调用方并发执行。
    /// </summary>
    private async Task<ModelProbeResult> ProbeModelEndpointAsync(
        IReadOnlyList<string> paths,
        Dictionary<string, string> headers,
        CancellationToken cancellationToken)
    {
        string? lastError = null;
        foreach (var path in paths)
        {
            try
            {
                var (status, body) = await CallAsync(
                    HttpMethod.Get,
                    _site.ChatBase + path,
                    headers: headers,
                    cancellationToken: cancellationToken, preserveUnauthorized: true);
                if (status == 401 && headers.ContainsKey("Authorization"))
                    throw new AITool.Infrastructure.Codex.ModelAccessTokenUnauthorizedException();
                if (status != 200)
                {
                    lastError = "HTTP " + status;
                    continue;
                }

                using var document = JsonDocument.Parse(body);
                var (code, root) = UnwrapEnvelope(document.RootElement);
                if (code != 0)
                {
                    lastError = "code=" + code;
                    continue;
                }

                if (root.ValueKind is JsonValueKind.Object or JsonValueKind.Array)
                {
                    return new ModelProbeResult(root.Clone(), null);
                }

                lastError = "响应 data 不是模型目录对象或数组";
            }
            catch (OperationCanceledException)
            {
                throw;
            }
            catch (AITool.Infrastructure.Codex.ModelAccessTokenUnauthorizedException)
            {
                throw;
            }
            catch (Exception ex)
            {
                lastError = ex.Message;
            }
        }

        return new ModelProbeResult(null, lastError ?? "未知错误");
    }

    public async Task<IReadOnlyList<DeviceOAuthRemoteModel>> FetchModelsAsync(DeviceOAuthTokenSet token, string? extraJson, CancellationToken cancellationToken)
    {
        if (string.IsNullOrWhiteSpace(token.AccessToken))
            throw new InvalidOperationException("WorkBuddy 模型目录请求缺少 access token");
        var uid = ReadStringExtra(extraJson, "uid");
        var headers = ChatHeaders(token.AccessToken.Trim());
        if (!string.IsNullOrWhiteSpace(uid))
        {
            headers["X-Machine-ID"] = DeriveFingerprint("machine", uid!);
            headers["X-Session-ID"] = DeriveFingerprint("session", uid!);
            headers["X-User-Id"] = uid!;
        }

        var enterprisePaths = _site == SiteSpec.Global
            ? new[] { "/v2/enterprises/personal/models", "/console/enterprises/personal/models" }
            : new[] { "/console/enterprises/personal/models" };

        // 企业目录与 v3/config 相互独立；并发请求使等待时间约等于较慢的一路，而不是两路延迟相加。
        var enterpriseTask = ProbeModelEndpointAsync(enterprisePaths, headers, cancellationToken);
        var v3Task = ProbeModelEndpointAsync(["/v3/config"], headers, cancellationToken);
        var results = await Task.WhenAll(enterpriseTask, v3Task);
        var enterprise = results[0];
        var v3 = results[1];
        if (enterprise.Data is null && v3.Data is null)
        {
            throw new InvalidOperationException($"模型接口全部失败：企业目录 {enterprise.Error ?? "未知错误"}；/v3/config {v3.Error ?? "未知错误"}");
        }

        var merged = new List<DeviceOAuthRemoteModel>();
        var seen = new HashSet<string>(StringComparer.OrdinalIgnoreCase);
        // 收集各来源的 CLI 白名单及非对话模型，再统一约束合并结果。
        // 空白名单沿用全量回退；多个非空白名单同时生效。
        var cliLists = new List<HashSet<string>>();
        var nonChatIds = new HashSet<string>(StringComparer.OrdinalIgnoreCase);
        if (_site == SiteSpec.China)
        {
            foreach (var data in new[] { enterprise.Data, v3.Data })
            {
                if (data is not { } payload) continue;
                var cliIds = GetCliModelIds(payload);
                if (cliIds.Count > 0) cliLists.Add(cliIds);
                var chatIds = ParseModelPayload(payload, false, true)
                    .Select(model => model.Slug).ToHashSet(StringComparer.OrdinalIgnoreCase);
                foreach (var model in ParseModelPayload(payload, false, false))
                {
                    if (!chatIds.Contains(model.Slug)) nonChatIds.Add(model.Slug);
                }
            }
        }
        // v3 配置优先（字段更完整），企业目录只补充 v3 没有的模型。
        if (v3.Data is { } v3Data)
        {
            foreach (var model in ParseModelPayload(
                         v3Data,
                         applyCliFilter: false,
                         applyNonChatFilter: _site == SiteSpec.China))
            {
                if (seen.Add(model.Slug)) merged.Add(model);
            }
        }

        if (enterprise.Data is { } enterpriseData)
        {
            foreach (var model in ParseModelPayload(
                         enterpriseData,
                         applyCliFilter: false,
                         applyNonChatFilter: _site == SiteSpec.China))
            {
                if (seen.Add(model.Slug)) merged.Add(model);
            }
        }

        if (_site == SiteSpec.China)
        {
            merged.RemoveAll(model => nonChatIds.Contains(model.Slug) || cliLists.Any(ids => !ids.Contains(model.Slug)));
        }

        if (merged.Count == 0)
        {
            throw new InvalidOperationException("模型接口未返回任何可用模型");
        }

        return merged;
    }

    /// <summary>
    /// 解析单路响应为模型列表（对象列表与字符串窄表两种形态）。
    /// applyCliFilter 仅控制 CN 企业目录的 agents.cli 白名单；applyNonChatFilter 控制国内版两路共有的非对话过滤。
    /// </summary>
    private static HashSet<string> GetCliModelIds(JsonElement data)
    {
        var ids = new HashSet<string>(StringComparer.OrdinalIgnoreCase);
        if (data.ValueKind != JsonValueKind.Object || !data.TryGetProperty("agents", out var agents)
            || agents.ValueKind != JsonValueKind.Array) return ids;
        foreach (var agent in agents.EnumerateArray())
        {
            if (agent.ValueKind != JsonValueKind.Object || !agent.TryGetProperty("name", out var name)
                || name.ValueKind != JsonValueKind.String || !string.Equals(name.GetString(), "cli", StringComparison.OrdinalIgnoreCase)) continue;
            if (agent.TryGetProperty("models", out var models) && models.ValueKind == JsonValueKind.Array)
            {
                foreach (var model in models.EnumerateArray())
                    if (model.ValueKind == JsonValueKind.String && !string.IsNullOrWhiteSpace(model.GetString()))
                        ids.Add(model.GetString()!.Trim());
            }
            break;
        }
        return ids;
    }

    private static bool HasNonChatPrefix(string id) =>
        id.StartsWith("nes-", StringComparison.OrdinalIgnoreCase)
        || id.StartsWith("completion-", StringComparison.OrdinalIgnoreCase)
        || id.StartsWith("codewise-", StringComparison.OrdinalIgnoreCase);

    internal static IReadOnlyList<DeviceOAuthRemoteModel> ParseModelPayload(JsonElement data, bool applyCliFilter, bool applyNonChatFilter)
    {
        var outModels = new List<DeviceOAuthRemoteModel>();
        if (data.ValueKind == JsonValueKind.Array)
        {
            var seen = new HashSet<string>(StringComparer.OrdinalIgnoreCase);
            foreach (var item in data.EnumerateArray())
            {
                if (item.ValueKind != JsonValueKind.String) continue;
                var mid = item.GetString()!.Trim();
                if (mid.Length > 0 && (!applyNonChatFilter || !HasNonChatPrefix(mid)) && seen.Add(mid))
                    outModels.Add(new DeviceOAuthRemoteModel(mid, mid));
            }
            return outModels;
        }

        if (data.ValueKind != JsonValueKind.Object) return outModels;
        if (!data.TryGetProperty("models", out var models) || models.ValueKind != JsonValueKind.Array) return outModels;

        // CN：agents(name=cli) 的 models 列表为白名单（为空=全量回退）。
        var cliIds = new List<string>();
        if (applyCliFilter && data.TryGetProperty("agents", out var agents) && agents.ValueKind == JsonValueKind.Array)
        {
            foreach (var agent in agents.EnumerateArray())
            {
                if (agent.ValueKind != JsonValueKind.Object) continue;
                var isCli = false;
                if (agent.TryGetProperty("name", out var nameEl) && nameEl.ValueKind == JsonValueKind.String
                    && string.Equals(nameEl.GetString(), "cli", StringComparison.OrdinalIgnoreCase))
                {
                    isCli = true;
                }
                if (!isCli) continue;
                if (agent.TryGetProperty("models", out var ids) && ids.ValueKind == JsonValueKind.Array)
                {
                    foreach (var id in ids.EnumerateArray())
                    {
                        if (id.ValueKind == JsonValueKind.String && !string.IsNullOrWhiteSpace(id.GetString()))
                        {
                            cliIds.Add(id.GetString()!.Trim());
                        }
                    }
                }
                break;
            }
        }

        var info = new Dictionary<string, (string Name, bool Disabled, double MaxOutput, List<string> Tags)>(StringComparer.OrdinalIgnoreCase);
        foreach (var m in models.EnumerateArray())
        {
            if (m.ValueKind != JsonValueKind.Object) continue;
            var mid = GetString(m, "id");
            if (string.IsNullOrWhiteSpace(mid)) continue;
            var maxOutput = GetNumber(m, "maxOutputTokens") ?? 0;
            var tags = new List<string>();
            if (m.TryGetProperty("tags", out var tagsEl) && tagsEl.ValueKind == JsonValueKind.Array)
            {
                foreach (var tag in tagsEl.EnumerateArray())
                {
                    if (tag.ValueKind == JsonValueKind.String) tags.Add(tag.GetString() ?? string.Empty);
                }
            }

            var disabled = m.TryGetProperty("disabled", out var disEl) && disEl.ValueKind == JsonValueKind.True;
            info[mid!] = (GetString(m, "name") ?? mid!, disabled, maxOutput, tags);
        }

        var idsToEmit = cliIds.Count > 0 ? cliIds : info.Keys.ToList();
        var emitted = new HashSet<string>(StringComparer.OrdinalIgnoreCase);
        foreach (var id in idsToEmit)
        {
            if (!info.TryGetValue(id, out var entry) || entry.Disabled) continue;
            if (applyNonChatFilter)
            {
                var low = id.ToLowerInvariant();
                var isNonChat = low.StartsWith("nes-") || low.StartsWith("completion-") || low.StartsWith("codewise-")
                    || (entry.MaxOutput > 0 && entry.MaxOutput <= 256)
                    || entry.Tags.Any(t => t.Equals("text-to-image", StringComparison.OrdinalIgnoreCase));
                if (isNonChat) continue;
            }
            if (emitted.Add(id))
            {
                outModels.Add(new DeviceOAuthRemoteModel(id, entry.Name));
            }
        }

        return outModels;
    }

    public async Task<DeviceOAuthQuotaResult> QueryQuotaAsync(DeviceOAuthTokenSet token, string? extraJson, CancellationToken cancellationToken)
    {
        var enterpriseId = ReadStringExtra(extraJson, "enterpriseId");
        var effectiveBillingBase = ResolveAccountEndpoint(_site.ChatBase, extraJson);
        try
        {
            // billing 域头：单段 UA + 身份头（X-User-Id / X-Domain / X-Product / X-IDE-Type / 指纹）。
            var headers = BillingHeaders(token.AccessToken.Trim(), extraJson);
            if (!string.IsNullOrWhiteSpace(enterpriseId))
            {
                return await QueryEnterpriseQuotaAsync(headers, effectiveBillingBase, cancellationToken);
            }

            // 优先走 get-user-resource-summary（对齐 magpie workbuddy 插件：拆出「积分 / 额外积分 / 积分合计」三段进度）。
            var summaryCandidates = BuildBillingEndpointCandidates(
                effectiveBillingBase,
                _site.BillingBase,
                "/billing/meter/get-user-resource-summary",
                "/v2/billing/meter/get-user-resource-summary");

            var summaryEndpointFailedWith404 = true;
            foreach (var endpoint in summaryCandidates)
            {
                var (status, responseBody) = await CallAsync(HttpMethod.Post, endpoint,
                    headers: headers, body: "{}", cancellationToken: cancellationToken, preserveUnauthorized: true);
                if (status == 404)
                {
                    continue;
                }

                summaryEndpointFailedWith404 = false;
                if (status is 401 or 403)
                {
                    return new DeviceOAuthQuotaResult { Success = false, Error = "登录态已失效，请重新扫码", CredentialInvalid = true, UpstreamUnauthorized = status == 401, AccessTokenUnauthorized = status == 401 };
                }

                if (status != 200)
                {
                    return new DeviceOAuthQuotaResult { Success = false, Error = $"额度查询 HTTP {status}" };
                }

                if (WorkBuddyQuotaParser.TryExtractSummaryRoot(responseBody, out var summaryData))
                {
                    var detailPackages = await FetchDetailPackagesBestEffortAsync(headers, effectiveBillingBase, cancellationToken);
                    var parsedSummary = WorkBuddyQuotaParser.ParseSummary(
                        summaryData,
                        detailPackages,
                        isGlobal: _site == SiteSpec.Global,
                        DateTimeOffset.UtcNow);
                    if (parsedSummary is not null)
                    {
                        return parsedSummary with
                        {
                            RawJson = WorkBuddyQuotaParser.SerializeSnapshot(_site.Key, parsedSummary.PlanType, parsedSummary.Windows),
                        };
                    }
                }

                // 若上游返回的是旧版 get-user-resource Accounts 形态，回退到旧个人资源包端点解析。
                var fallbackInline = WorkBuddyQuotaParser.ParsePersonal(responseBody);
                if (fallbackInline is not null)
                {
                    return fallbackInline with
                    {
                        RawJson = WorkBuddyQuotaParser.SerializeSnapshot(_site.Key, fallbackInline.PlanType, fallbackInline.Windows),
                    };
                }

                break;
            }

            // 旧版兼容路径：仅当 summary 端点全部 404 时继续尝试 get-user-resource。
            if (!summaryEndpointFailedWith404)
            {
                return new DeviceOAuthQuotaResult { Success = false, Error = "额度响应无法解析" };
            }

            var body = JsonSerializer.Serialize(new
            {
                PageNumber = 1,
                PageSize = 100,
                ProductCode = "p_tcaca",
                Status = new[] { 0, 3 },
                PackageEndTimeRangeBegin = DateTimeOffset.Now.ToString("yyyy-MM-dd HH:mm:ss"),
                PackageEndTimeRangeEnd = DateTimeOffset.Now.AddYears(101).ToString("yyyy-MM-dd HH:mm:ss"),
            });

            // 国内版只有 /v2 前缀；国际版无前缀优先、404 回落 /v2（对齐 workbuddy-manager billing_paths）。
            string[] paths = _site == SiteSpec.China
                ? ["/v2/billing/meter/get-user-resource"]
                : ["/billing/meter/get-user-resource", "/v2/billing/meter/get-user-resource"];

            foreach (var path in paths)
            {
                var (status, responseBody) = await CallAsync(HttpMethod.Post, _site.BillingBase + path,
                    headers: headers, body: body, cancellationToken: cancellationToken, preserveUnauthorized: true);
                if (status == 404 && path != paths[^1])
                {
                    continue;
                }

                if (status is 401 or 403)
                {
                    return new DeviceOAuthQuotaResult { Success = false, Error = "登录态已失效，请重新扫码", CredentialInvalid = true, UpstreamUnauthorized = status == 401, AccessTokenUnauthorized = status == 401 };
                }

                if (status != 200)
                {
                    return new DeviceOAuthQuotaResult { Success = false, Error = $"额度查询 HTTP {status}" };
                }

                var parsed = WorkBuddyQuotaParser.ParsePersonal(responseBody);
                if (parsed is null)
                {
                    return new DeviceOAuthQuotaResult { Success = false, Error = "额度响应无法解析" };
                }

                return parsed with
                {
                    RawJson = WorkBuddyQuotaParser.SerializeSnapshot(_site.Key, parsed.PlanType, parsed.Windows),
                };
            }

            return new DeviceOAuthQuotaResult { Success = false, Error = "额度端点不可达" };
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            return new DeviceOAuthQuotaResult { Success = false, Error = "额度查询失败：" + ex.Message };
        }
    }

    private async Task<IReadOnlyList<JsonElement>> FetchDetailPackagesBestEffortAsync(
        Dictionary<string, string> headers,
        string chatOrEnterpriseBase,
        CancellationToken cancellationToken)
    {
        try
        {
            var beijingNow = DateTimeOffset.UtcNow.ToOffset(TimeSpan.FromHours(8));
            var day = beijingNow.ToString("yyyy-MM-dd");
            var paidBody = JsonSerializer.Serialize(new
            {
                PageNumber = 1,
                PageSize = 200,
                Status = new[] { 0, 3 },
                PackageCodes = WorkBuddyQuotaParser.PaidPackageCodes,
                NeedRenewInfo = true,
            });
            var freeBody = JsonSerializer.Serialize(new
            {
                PageNumber = 1,
                PageSize = 200,
                Status = new[] { 0, 3 },
                PackageCodes = WorkBuddyQuotaParser.FreePackageCodes,
                SlicePeriodStartTime = day + " 00:00:00",
                SlicePeriodEndTime = day + " 23:59:59",
            });

            var paidTask = FetchPackageListBestEffortAsync(
                headers,
                BuildBillingEndpointCandidates(
                    chatOrEnterpriseBase,
                    _site.BillingBase,
                    "/billing/meter/get-user-resource-paid-packages",
                    "/v2/billing/meter/get-user-resource-paid-packages"),
                paidBody,
                cancellationToken);
            var freeTask = FetchPackageListBestEffortAsync(
                headers,
                BuildBillingEndpointCandidates(
                    chatOrEnterpriseBase,
                    _site.BillingBase,
                    "/billing/meter/get-user-resource-free-packages",
                    "/v2/billing/meter/get-user-resource-free-packages"),
                freeBody,
                cancellationToken);

            var lists = await Task.WhenAll(paidTask, freeTask);
            var combined = new List<JsonElement>(lists[0].Count + lists[1].Count);
            combined.AddRange(lists[0]);
            combined.AddRange(lists[1]);
            return combined;
        }
        catch (Exception ex) when (ex is not OperationCanceledException)
        {
            return [];
        }
    }

    private async Task<IReadOnlyList<JsonElement>> FetchPackageListBestEffortAsync(
        Dictionary<string, string> headers,
        IReadOnlyList<string> endpoints,
        string body,
        CancellationToken cancellationToken)
    {
        foreach (var endpoint in endpoints)
        {
            try
            {
                var (status, responseBody) = await CallAsync(HttpMethod.Post, endpoint,
                    headers: headers, body: body, cancellationToken: cancellationToken, preserveUnauthorized: true);
                if (status == 404)
                {
                    continue;
                }

                if (status != 200)
                {
                    return [];
                }

                using var doc = JsonDocument.Parse(responseBody);
                var (code, data) = UnwrapEnvelope(doc.RootElement);
                if (code != 0 || data.ValueKind != JsonValueKind.Object)
                {
                    return [];
                }

                if (data.TryGetProperty("Accounts", out var accounts) && accounts.ValueKind == JsonValueKind.Array)
                {
                    return accounts.EnumerateArray()
                        .Where(x => x.ValueKind == JsonValueKind.Object)
                        .Select(x => x.Clone())
                        .ToList();
                }

                return [];
            }
            catch (Exception ex) when (ex is not OperationCanceledException)
            {
                return [];
            }
        }

        return [];
    }

    private static IReadOnlyList<string> BuildBillingEndpointCandidates(
        string chatOrEnterpriseBase,
        string legacyBillingBase,
        string primaryPath,
        string v2Path)
    {
        var list = new List<string>(2) { chatOrEnterpriseBase.TrimEnd('/') + primaryPath };
        var fallback = legacyBillingBase.TrimEnd('/') + v2Path;
        if (!string.Equals(list[0], fallback, StringComparison.OrdinalIgnoreCase))
        {
            list.Add(fallback);
        }

        return list;
    }

    private static string ResolveAccountEndpoint(string defaultBase, string? extraJson)
    {
        var domain = ReadStringExtra(extraJson, "domain")?.Trim().ToLowerInvariant();
        if (string.IsNullOrEmpty(domain)
            || domain is "tencent.sso.copilot.tencent.com" or "tencent.sso.codebuddy.cn")
        {
            return defaultBase;
        }

        if (domain.EndsWith(".sso.copilot.tencent.com", StringComparison.Ordinal)
            || domain.EndsWith(".copilot.qq.com", StringComparison.Ordinal)
            || domain.EndsWith(".sso.codebuddy.cn", StringComparison.Ordinal))
        {
            return "https://" + domain;
        }

        return defaultBase;
    }

    private async Task<DeviceOAuthQuotaResult> QueryEnterpriseQuotaAsync(Dictionary<string, string> headers, string effectiveBillingBase, CancellationToken cancellationToken)
    {
        var (status, body) = await CallAsync(HttpMethod.Post,
            _site.BillingBase + "/v2/billing/meter/get-enterprise-user-usage",
            headers: headers, body: "{}", cancellationToken: cancellationToken, preserveUnauthorized: true);
        if (status == 404)
        {
            (status, body) = await CallAsync(HttpMethod.Post,
                effectiveBillingBase.TrimEnd('/') + "/billing/meter/get-enterprise-user-usage",
                headers: headers, body: "{}", cancellationToken: cancellationToken, preserveUnauthorized: true);
        }

        if (status != 200)
        {
            return status is 401 or 403
                ? new DeviceOAuthQuotaResult { Success = false, Error = "登录态已失效，请重新扫码", CredentialInvalid = true, UpstreamUnauthorized = status == 401, AccessTokenUnauthorized = status == 401 }
                : new DeviceOAuthQuotaResult { Success = false, Error = $"企业额度查询 HTTP {status}" };
        }

        var parsed = WorkBuddyQuotaParser.ParseEnterprise(body);
        if (parsed is null)
        {
            return new DeviceOAuthQuotaResult { Success = false, Error = "企业额度响应无法解析" };
        }

        return parsed with
        {
            RawJson = WorkBuddyQuotaParser.SerializeSnapshot(_site.Key, parsed.PlanType, parsed.Windows),
        };
    }

    public DeviceOAuthQuotaResult? ParseCachedQuota(string rawJson)
        => WorkBuddyQuotaParser.ParseSnapshot(rawJson, _site.Key);

    /// <summary>chat 域通用头（含风控闸门头 X-CodeBuddy-Request 与官方 UA 三段式）。</summary>
    private Dictionary<string, string> ChatHeaders(string? accessToken = null)
    {
        var headers = new Dictionary<string, string>
        {
            ["Content-Type"] = "application/json",
            ["Accept"] = "application/json",
            ["Accept-Language"] = _site.Language,
            ["X-Requested-With"] = "XMLHttpRequest",
            ["X-CodeBuddy-Request"] = "1",
            ["User-Agent"] = ChatUserAgent,
            ["Origin"] = _site.Origin,
            ["Referer"] = _site.Origin + "/",
        };
        if (!string.IsNullOrWhiteSpace(accessToken))
        {
            headers["Authorization"] = "Bearer " + accessToken;
        }

        return headers;
    }

    /// <summary>billing 域头：单段 UA + 账号身份头（指纹/uid/domain/产品标记，对齐 magpie meterAsked）。</summary>
    private Dictionary<string, string> BillingHeaders(string accessToken, string? extraJson)
    {
        var headers = ChatHeaders(accessToken);
        headers["User-Agent"] = BillingUserAgent;
        headers["X-Product"] = "SaaS";
        headers["X-IDE-Type"] = "WorkBuddy";
        var uid = ReadStringExtra(extraJson, "uid");
        if (!string.IsNullOrWhiteSpace(uid))
        {
            headers["X-Machine-ID"] = DeriveFingerprint("machine", uid!);
            headers["X-Session-ID"] = DeriveFingerprint("session", uid!);
            headers["X-User-Id"] = uid!;
        }

        var domain = ReadStringExtra(extraJson, "domain");
        headers["X-Domain"] = !string.IsNullOrWhiteSpace(domain)
            ? domain!
            : new Uri(_site.ChatBase).Host;

        var enterpriseId = ReadStringExtra(extraJson, "enterpriseId");
        if (!string.IsNullOrWhiteSpace(enterpriseId))
        {
            headers["X-Enterprise-Id"] = enterpriseId!;
            headers["X-Tenant-Id"] = enterpriseId!;
        }

        return headers;
    }

    private async Task<(int Status, string Body)> CallAsync(
        HttpMethod method, string url, Dictionary<string, string> headers, string? body = null, CancellationToken cancellationToken = default, bool preserveUnauthorized = false)
    {
        using var request = new HttpRequestMessage(method, url);
        foreach (var (name, value) in headers)
        {
            request.Headers.TryAddWithoutValidation(name, value);
        }

        if (body is not null)
        {
            request.Content = new StringContent(body, Encoding.UTF8, "application/json");
        }

        using var requestBudget = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        if (_httpClient.Timeout != Timeout.InfiniteTimeSpan) requestBudget.CancelAfter(_httpClient.Timeout);
        using var response = await _httpClient.SendAsync(request, preserveUnauthorized ? HttpCompletionOption.ResponseHeadersRead : HttpCompletionOption.ResponseContentRead, requestBudget.Token);
        if (preserveUnauthorized && response.StatusCode is System.Net.HttpStatusCode.Unauthorized or System.Net.HttpStatusCode.Forbidden)
            return ((int)response.StatusCode, string.Empty);
        var text = await response.Content.ReadAsStringAsync(requestBudget.Token);
        return ((int)response.StatusCode, text);
    }

    /// <summary>腾讯统一信封 {code, msg, data}：返回 (code, data)；无信封时按 HTTP 状态处理。</summary>
    private static (int Code, JsonElement Data) UnwrapEnvelope(JsonElement root)
    {
        if (root.ValueKind == JsonValueKind.Object && root.TryGetProperty("code", out var codeEl))
        {
            var code = codeEl.ValueKind == JsonValueKind.Number && codeEl.TryGetInt32(out var c) ? c : -1;
            // data 兼容对象与数组两种形态：模型目录的 /v3/config 存在字符串窄表（data 为数组），
            // 仅认对象会把整路目录丢弃（probe 层本就声明接受数组，见 ProbeModelEndpointAsync）。
            // 其余调用点（发码/轮询/刷新）均以 ValueKind == Object 消费，数组放行不改变其行为。
            var data = root.TryGetProperty("data", out var d) && d.ValueKind is JsonValueKind.Object or JsonValueKind.Array ? d : default;
            return (code, data);
        }

        return (-1, default);
    }

    /// <summary>每账号稳定设备指纹（对齐 workbuddy2api deriveAccountStableID：sha256("wb2a:{purpose}:{uid}") 前 36 字符）。</summary>
    private static string DeriveFingerprint(string purpose, string uid)
        => Convert.ToHexString(SHA256.HashData(Encoding.UTF8.GetBytes($"wb2a:{purpose}:{uid}"))).ToLowerInvariant()[..36];

    internal static string? ReadStringExtra(string? extraJson, string key)
    {
        if (string.IsNullOrWhiteSpace(extraJson)) return null;
        try
        {
            var root = JsonDocument.Parse(extraJson).RootElement;
            return root.TryGetProperty(key, out var value) && value.ValueKind == JsonValueKind.String
                ? value.GetString()
                : null;
        }
        catch (JsonException)
        {
            return null;
        }
    }

    internal static string? GetString(JsonElement element, string name)
        => element.ValueKind == JsonValueKind.Object
           && element.TryGetProperty(name, out var value)
           && value.ValueKind == JsonValueKind.String
           && !string.IsNullOrWhiteSpace(value.GetString())
            ? value.GetString()!.Trim()
            : null;

    internal static double? GetNumber(JsonElement element, string name)
        => element.ValueKind == JsonValueKind.Object
           && element.TryGetProperty(name, out var value)
           && (value.ValueKind == JsonValueKind.Number || (value.ValueKind == JsonValueKind.String && double.TryParse(value.GetString(), out _)))
            ? value.ValueKind == JsonValueKind.Number && value.TryGetDouble(out var d) ? d
                : double.TryParse(value.GetString(), out var s) ? s : null
            : null;

    private sealed class WorkBuddySession
    {
        public string State { get; set; } = string.Empty;
        public DateTimeOffset DeadlineUtc { get; set; }
    }
}

/// <summary>WorkBuddy 额度解析：摘要三段积分（积分 / 额外积分 / 积分合计）、个人资源包（Cycle/Capacity 双口径钳位）与企业周期（limit-credit）。</summary>
public static class WorkBuddyQuotaParser
{
    internal static readonly string[] PaidPackageCodes =
    [
        "TCACA_code_002_AkiJS3ZHF5",
        "TCACA_code_005_maRGyrHhw1",
        "TCACA_code_003_FAnt7lcmRT",
        "TCACA_code_023_4xbGhMrE6q",
        "TCACA_code_026_BaESVICNoi",
        "TCACA_code_027_0FCGVA6vSa",
        "TCACA_code_043_6oIkxT7Z0S",
        "TCACA_code_009_0XmEQc2xOf",
        "TCACA_code_038_OhvqZtiPKr",
        "TCACA_code_036_lupO5WgNdG",
    ];

    internal static readonly string[] FreePackageCodes =
    [
        "TCACA_code_001_PqouKr6QWV",
        "TCACA_code_008_cfWoLwvjU4",
        "TCACA_code_035_ArVxJcGDsm",
        "TCACA_code_006_DbXS0lrypC",
        "TCACA_code_039_KRcQj7wUat",
        "TCACA_code_040_mi9rCYg46x",
        "TCACA_code_007_nzdH5h4Nl0",
        "TCACA_code_028_NtpWi0jzXs",
        "TCACA_code_037_WxOD3MpI2o",
        "TCACA_code_029_6wCGEWquYy",
        "TCACA_code_030_BjSt89qTvr",
    ];

    private static readonly HashSet<string> PlanPackageCodes = new(StringComparer.OrdinalIgnoreCase)
    {
        "TCACA_code_002_AkiJS3ZHF5",
        "TCACA_code_005_maRGyrHhw1",
        "TCACA_code_003_FAnt7lcmRT",
        "TCACA_code_023_4xbGhMrE6q",
        "TCACA_code_026_BaESVICNoi",
        "TCACA_code_027_0FCGVA6vSa",
        "TCACA_code_043_6oIkxT7Z0S",
        "TCACA_code_035_ArVxJcGDsm",
        "TCACA_code_039_KRcQj7wUat",
        "TCACA_code_040_mi9rCYg46x",
    };

    private static readonly HashSet<string> ExtraDetailCodes = new(StringComparer.OrdinalIgnoreCase)
    {
        "TCACA_code_028_NtpWi0jzXs",
        "TCACA_code_037_WxOD3MpI2o",
        "TCACA_code_009_0XmEQc2xOf",
        "TCACA_code_038_OhvqZtiPKr",
        "TCACA_code_036_lupO5WgNdG",
        "TCACA_code_007_nzdH5h4Nl0",
        "TCACA_code_029_6wCGEWquYy",
        "TCACA_code_030_BjSt89qTvr",
    };

    private static readonly HashSet<string> GlobalExtraAddonCodes = new(StringComparer.OrdinalIgnoreCase)
    {
        "TCACA_code_008_cfWoLwvjU4",
        "TCACA_code_006_DbXS0lrypC",
    };

    private const string FreeMonthPackageCode = "TCACA_code_008_cfWoLwvjU4";
    private const string DailySlicePackageCode = "TCACA_code_001_PqouKr6QWV";

    /// <summary>识别 get-user-resource-summary 返回结构；若仅含旧版 Accounts 列表则返回 false 以走旧解析兜底。</summary>
    public static bool TryExtractSummaryRoot(string rawJson, out JsonElement summaryData)
    {
        summaryData = default;
        try
        {
            var root = JsonDocument.Parse(rawJson).RootElement;
            if (root.ValueKind != JsonValueKind.Object) return false;
            var candidate = root.TryGetProperty("data", out var dataEl) && dataEl.ValueKind == JsonValueKind.Object
                ? dataEl
                : root.TryGetProperty("Data", out var upperData) && upperData.ValueKind == JsonValueKind.Object
                    ? upperData
                    : root;

            if (candidate.ValueKind != JsonValueKind.Object) return false;
            var hasSummaryShape = candidate.TryGetProperty("Packages", out _)
                || candidate.TryGetProperty("CreditGroups", out _)
                || candidate.TryGetProperty("IsPaidUser", out _)
                || candidate.TryGetProperty("SubscriptionPackageCode", out _);
            if (!hasSummaryShape) return false;

            summaryData = candidate.Clone();
            return true;
        }
        catch (JsonException)
        {
            return false;
        }
    }

    /// <summary>
    /// 按 magpie workbuddy 逻辑解析摘要 + 明细包，输出「积分 / 额外积分 / 积分合计」三项窗口：
    /// 基础套餐与额外赠送分开计量，同时提供合计窗口，兼容 China 与 Global 站点规则。
    /// </summary>
    public static DeviceOAuthQuotaResult? ParseSummary(
        JsonElement summaryData,
        IReadOnlyList<JsonElement>? detailPackages,
        bool isGlobal,
        DateTimeOffset nowUtc)
    {
        if (summaryData.ValueKind != JsonValueKind.Object) return null;

        var subCode = GetString(summaryData, "SubscriptionPackageCode") ?? string.Empty;
        var subName = GetString(summaryData, "SubscriptionPackageName");
        var isPaidUser = summaryData.TryGetProperty("IsPaidUser", out var paidEl) && paidEl.ValueKind == JsonValueKind.True;
        var planTitle = !string.IsNullOrWhiteSpace(subName)
            ? subName!
            : (isPaidUser ? "Pro" : "Free Plan");

        var planTotal = 0.0;
        var planUsed = 0.0;
        var extraTotal = 0.0;
        var extraUsed = 0.0;
        var summaryCodes = new HashSet<string>(StringComparer.OrdinalIgnoreCase);

        if (summaryData.TryGetProperty("Packages", out var summaryPackagesEl) && summaryPackagesEl.ValueKind == JsonValueKind.Array)
        {
            foreach (var p in summaryPackagesEl.EnumerateArray())
            {
                if (p.ValueKind != JsonValueKind.Object) continue;
                var code = GetString(p, "PackageCode");
                if (!string.IsNullOrWhiteSpace(code)) summaryCodes.Add(code!);
            }
        }

        var usedCreditGroups = false;
        if (summaryData.TryGetProperty("CreditGroups", out var groupsEl) && groupsEl.ValueKind == JsonValueKind.Array)
        {
            foreach (var g in groupsEl.EnumerateArray())
            {
                if (g.ValueKind != JsonValueKind.Object) continue;
                var totalVal = GetNumber(g, "CycleTotalCapacity");
                if (totalVal is null) continue;
                usedCreditGroups = true;
                var usedVal = Math.Max(0, GetNumber(g, "CycleUsedCapacity") ?? 0);
                var kind = GetString(g, "Kind");
                if (string.Equals(kind, "plan_base", StringComparison.OrdinalIgnoreCase))
                {
                    planTotal += Math.Max(0, totalVal.Value);
                    planUsed += usedVal;
                }
                else
                {
                    extraTotal += Math.Max(0, totalVal.Value);
                    extraUsed += usedVal;
                }
            }
        }

        if (!usedCreditGroups && summaryData.TryGetProperty("Packages", out summaryPackagesEl) && summaryPackagesEl.ValueKind == JsonValueKind.Array)
        {
            foreach (var p in summaryPackagesEl.EnumerateArray())
            {
                if (p.ValueKind != JsonValueKind.Object) continue;
                var totalVal = GetNumber(p, "CycleTotalCapacity");
                if (totalVal is null) continue;
                var usedVal = Math.Max(0, GetNumber(p, "CycleUsedCapacity") ?? 0);
                var code = GetString(p, "PackageCode");
                if (IsPlanCode(code, subCode, isGlobal))
                {
                    planTotal += Math.Max(0, totalVal.Value);
                    planUsed += usedVal;
                }
                else
                {
                    extraTotal += Math.Max(0, totalVal.Value);
                    extraUsed += usedVal;
                }
            }
        }

        var packages = detailPackages ?? [];
        (double ExtraTotal, double ExtraUsed, DateTimeOffset? RunsOutAtUtc, double RunsOutAmount)? unlistedExtra = null;
        if (planTotal > 0 && extraTotal <= 0 && packages.Count > 0)
        {
            unlistedExtra = ExtractUnlistedExtra(packages, summaryCodes, isGlobal, nowUtc);
            if (unlistedExtra is { ExtraTotal: > 0 } more)
            {
                extraTotal = more.ExtraTotal;
                extraUsed = more.ExtraUsed;
            }
        }

        var totalLimit = planTotal + extraTotal;
        var totalUsed = planUsed + extraUsed;
        if (totalLimit <= 0 && summaryCodes.Count == 0 && !isPaidUser)
        {
            return null;
        }

        var planCycle = ExtractPlanCycle(packages, subCode, nowUtc);
        var planRunsOut = ExtractSoonestExpiry(
            packages,
            code => summaryCodes.Contains(code) && IsPlanCode(code, subCode, isGlobal),
            nowUtc);
        (DateTimeOffset RunsOutAtUtc, double Amount)? extraRunsOut = unlistedExtra is { RunsOutAtUtc: { } extraExpAt } extraFromList
            ? (extraExpAt, extraFromList.RunsOutAmount)
            : ExtractSoonestExpiry(
                packages,
                code => (summaryCodes.Contains(code) || IsExtraDetailCode(code, isGlobal)) && !IsPlanCode(code, subCode, isGlobal),
                nowUtc);

        (DateTimeOffset RunsOutAtUtc, double Amount)? totalRunsOut = null;
        if (planRunsOut is { } pr && extraRunsOut is { } er)
        {
            totalRunsOut = pr.RunsOutAtUtc == er.RunsOutAtUtc
                ? (pr.RunsOutAtUtc, pr.Amount + er.Amount)
                : (pr.RunsOutAtUtc <= er.RunsOutAtUtc ? pr : er);
        }
        else
        {
            totalRunsOut = planRunsOut ?? extraRunsOut;
        }

        var planRemain = Math.Max(0, planTotal - planUsed);
        var extraRemain = Math.Max(0, extraTotal - extraUsed);
        var sumRemain = Math.Max(0, totalLimit - totalUsed);

        var windows = new List<AccountQuotaWindow>(3)
        {
            new()
            {
                Id = "wb_credits",
                Label = $"积分 · {FormatCredit(planRemain)} / {FormatCredit(planTotal)}",
                UsedPercent = planTotal > 0 ? Math.Clamp(100.0 * planUsed / planTotal, 0, 100) : 0,
                ResetAtUtc = planCycle?.ResetsAtUtc,
                LimitWindowSeconds = planCycle?.SpanSeconds,
                ResetLabel = FormatResetOrExpiryLabel(planCycle?.ResetsAtUtc, planRunsOut),
            },
            new()
            {
                Id = "wb_extra",
                Label = $"额外积分 · {FormatCredit(extraRemain)} / {FormatCredit(extraTotal)}",
                UsedPercent = extraTotal > 0 ? Math.Clamp(100.0 * extraUsed / extraTotal, 0, 100) : 0,
                ResetAtUtc = extraRunsOut?.RunsOutAtUtc,
                ResetLabel = FormatExpiryOnlyLabel(extraRunsOut),
            },
            new()
            {
                Id = "wb_total",
                Label = $"积分合计 · {FormatCredit(sumRemain)} / {FormatCredit(totalLimit)}",
                UsedPercent = totalLimit > 0 ? Math.Clamp(100.0 * totalUsed / totalLimit, 0, 100) : 0,
                ResetAtUtc = planCycle?.ResetsAtUtc ?? totalRunsOut?.RunsOutAtUtc,
                LimitWindowSeconds = planCycle?.SpanSeconds,
                ResetLabel = FormatCombinedResetLabel(planCycle?.ResetsAtUtc, totalRunsOut),
            },
        };

        return new DeviceOAuthQuotaResult
        {
            Success = true,
            PlanType = planTitle,
            Windows = windows,
        };
    }

    private static string FormatCredit(double value)
        => value.ToString("0.##", System.Globalization.CultureInfo.InvariantCulture);

    private static string FormatResetOrExpiryLabel(DateTimeOffset? resetsAtUtc, (DateTimeOffset? RunsOutAtUtc, double Amount)? runsOut)
    {
        if (resetsAtUtc is { } reset)
        {
            return $"重置于 {reset.ToOffset(TimeSpan.FromHours(8)):yyyy-MM-dd HH:mm}";
        }

        return FormatExpiryOnlyLabel(runsOut);
    }

    private static string FormatExpiryOnlyLabel((DateTimeOffset? RunsOutAtUtc, double Amount)? runsOut)
    {
        if (runsOut is not { RunsOutAtUtc: { } exp, Amount: > 0 })
        {
            return string.Empty;
        }

        return $"{FormatCredit(runsOut.Value.Amount)} 积分将于 {exp.ToOffset(TimeSpan.FromHours(8)):yyyy-MM-dd HH:mm} 过期";
    }

    private static string FormatCombinedResetLabel(DateTimeOffset? resetsAtUtc, (DateTimeOffset? RunsOutAtUtc, double Amount)? runsOut)
    {
        var resetText = resetsAtUtc is { } reset
            ? $"重置于 {reset.ToOffset(TimeSpan.FromHours(8)):yyyy-MM-dd HH:mm}"
            : string.Empty;
        var expiryText = FormatExpiryOnlyLabel(runsOut);
        if (!string.IsNullOrEmpty(resetText) && !string.IsNullOrEmpty(expiryText))
            return resetText + " · " + expiryText;
        return !string.IsNullOrEmpty(resetText) ? resetText : expiryText;
    }

    private static bool IsPlanCode(string? code, string subscriptionPackageCode, bool isGlobal)
    {
        if (string.IsNullOrWhiteSpace(code)) return false;
        if (!string.IsNullOrWhiteSpace(subscriptionPackageCode)
            && string.Equals(code, subscriptionPackageCode, StringComparison.OrdinalIgnoreCase))
        {
            return true;
        }

        if (PlanPackageCodes.Contains(code)) return true;
        return !isGlobal && string.Equals(code, FreeMonthPackageCode, StringComparison.OrdinalIgnoreCase);
    }

    private static bool IsExtraDetailCode(string? code, bool isGlobal)
    {
        if (string.IsNullOrWhiteSpace(code)) return false;
        if (ExtraDetailCodes.Contains(code)) return true;
        return isGlobal && GlobalExtraAddonCodes.Contains(code);
    }

    private static (double ExtraTotal, double ExtraUsed, DateTimeOffset? RunsOutAtUtc, double RunsOutAmount)? ExtractUnlistedExtra(
        IReadOnlyList<JsonElement> packages,
        HashSet<string> summaryCodes,
        bool isGlobal,
        DateTimeOffset nowUtc)
    {
        var total = 0.0;
        var left = 0.0;
        DateTimeOffset? soonest = null;
        var lapsingAmount = 0.0;

        foreach (var p in packages)
        {
            var code = GetString(p, "PackageCode");
            if (string.IsNullOrWhiteSpace(code) || summaryCodes.Contains(code!) || !IsExtraDetailCode(code, isGlobal))
                continue;

            var end = ExtractPackageEndUtc(p);
            if (end is { } e && e <= nowUtc) continue;

            var isSlice = GetCapacityType(p) == "4";
            double pkgTotal = 0;
            double pkgRemain = 0;
            if (isSlice)
            {
                if (p.TryGetProperty("SlicePeriodUsageDetails", out var slices) && slices.ValueKind == JsonValueKind.Array)
                {
                    foreach (var s in slices.EnumerateArray())
                    {
                        pkgTotal = GetNumber(s, "SlicePeriodCapacitySizePrecise") ?? 0;
                        pkgRemain = Math.Min(pkgTotal, GetNumber(s, "SlicePeriodCapacityRemainPrecise") ?? 0);
                        break;
                    }
                }
            }
            else
            {
                pkgTotal = GetNumber(p, "CycleCapacitySizePrecise") ?? GetNumber(p, "CycleCapacitySize") ?? 0;
                pkgRemain = Math.Min(pkgTotal, GetNumber(p, "CycleCapacityRemainPrecise") ?? GetNumber(p, "CycleCapacityRemain") ?? 0);
            }

            if (pkgTotal <= 0) continue;
            total += pkgTotal;
            left += Math.Max(0, pkgRemain);
            if (pkgRemain > 0 && end is { } exp && !isSlice)
            {
                if (soonest is null || exp < soonest.Value)
                {
                    soonest = exp;
                    lapsingAmount = pkgRemain;
                }
                else if (exp == soonest.Value)
                {
                    lapsingAmount += pkgRemain;
                }
            }
        }

        if (total <= 0) return null;
        return (total, Math.Max(0, total - left), soonest, lapsingAmount);
    }

    private static (DateTimeOffset ResetsAtUtc, long? SpanSeconds)? ExtractPlanCycle(
        IReadOnlyList<JsonElement> packages,
        string subscriptionPackageCode,
        DateTimeOffset nowUtc)
    {
        static (DateTimeOffset ResetsAtUtc, long? SpanSeconds)? ReadCycle(JsonElement pkg, DateTimeOffset now)
        {
            var end = ParseUtc8(pkg, "CycleEndTime");
            if (end is null || end.Value <= now) return null;
            var start = ParseUtc8(pkg, "CycleStartTime");
            long? span = start is { } s && s < end.Value
                ? (long)Math.Round((end.Value - s).TotalSeconds)
                : null;
            return (end.Value, span);
        }

        if (!string.IsNullOrWhiteSpace(subscriptionPackageCode))
        {
            foreach (var p in packages)
            {
                if (string.Equals(GetString(p, "PackageCode"), subscriptionPackageCode, StringComparison.OrdinalIgnoreCase))
                {
                    return ReadCycle(p, nowUtc);
                }
            }

            return null;
        }

        foreach (var p in packages)
        {
            if (GetCapacityType(p) == "4")
            {
                var cycle = ReadCycle(p, nowUtc);
                if (cycle is not null) return cycle;
            }
        }

        return null;
    }

    private static (DateTimeOffset RunsOutAtUtc, double Amount)? ExtractSoonestExpiry(
        IReadOnlyList<JsonElement> packages,
        Func<string, bool> includeCode,
        DateTimeOffset nowUtc)
    {
        DateTimeOffset? soonest = null;
        var amount = 0.0;

        foreach (var p in packages)
        {
            var code = GetString(p, "PackageCode") ?? string.Empty;
            if (!includeCode(code) || string.Equals(code, DailySlicePackageCode, StringComparison.OrdinalIgnoreCase) || GetCapacityType(p) == "4")
                continue;

            var remain = GetNumber(p, "CycleCapacityRemainPrecise") ?? GetNumber(p, "CycleCapacityRemain") ?? 0;
            if (remain <= 0) continue;

            var end = ExtractPackageEndUtc(p);
            if (end is null || end.Value <= nowUtc) continue;

            if (soonest is null || end.Value < soonest.Value)
            {
                soonest = end.Value;
                amount = remain;
            }
            else if (end.Value == soonest.Value)
            {
                amount += remain;
            }
        }

        return soonest is { } exp ? (exp, amount) : null;
    }

    private static DateTimeOffset? ExtractPackageEndUtc(JsonElement pkg)
    {
        var ms = GetNumber(pkg, "DeductionEndTime");
        if (ms is > 0)
        {
            return DateTimeOffset.FromUnixTimeMilliseconds((long)ms.Value);
        }

        return ParseUtc8(pkg, "ExpiredTime") ?? ParseUtc8(pkg, "CycleEndTime");
    }

    private static string? GetCapacityType(JsonElement element)
    {
        if (element.ValueKind != JsonValueKind.Object || !element.TryGetProperty("CapacityType", out var el)) return null;
        return el.ValueKind switch
        {
            JsonValueKind.Number => el.GetRawText(),
            JsonValueKind.String => el.GetString()?.Trim(),
            _ => null
        };
    }

    /// <summary>个人套餐：remain 逐项钳位再累加（Cycle 优先、Capacity 回退），到期时刻按 UTC+8 墙钟解析。</summary>
    public static DeviceOAuthQuotaResult? ParsePersonal(string rawJson)
    {
        try
        {
            var root = JsonDocument.Parse(rawJson).RootElement;
            var accounts = FindAccounts(root);
            if (accounts is not { } accountList)
            {
                return null;
            }

            var total = 0.0;
            var windows = new List<AccountQuotaWindow>();
            var index = 0;
            foreach (var item in accountList.EnumerateArray())
            {
                if (item.ValueKind != JsonValueKind.Object) continue;
                var remain = PackageRemain(item);
                if (remain <= 0) continue;
                total += remain;
                var expiry = ParseUtc8(item, "CycleEndTime") ?? ParseUtc8(item, "EndTime") ?? ParseUtc8(item, "PackageEndTime");
                windows.Add(new AccountQuotaWindow
                {
                    // 积分制无百分比：UsedPercent 留空 → 不参与自动禁用（巡检对空值不判定）。
                    Id = $"wb_pkg_{index}",
                    Label = $"资源包（剩余 {remain:0.##} 积分）",
                    UsedPercent = null,
                    ResetAtUtc = expiry,
                    ResetLabel = expiry?.ToLocalTime().ToString("yyyy-MM-dd HH:mm") ?? string.Empty,
                });
                index++;
            }

            return new DeviceOAuthQuotaResult
            {
                Success = true,
                PlanType = total > 0 ? $"余额 {total:0.##} 积分" : "无剩余积分",
                Windows = windows,
            };
        }
        catch (JsonException)
        {
            return null;
        }
    }

    /// <summary>企业周期：credit=本周期已用、limitNum=分配额度（-1 不限量），remain = limit - credit。</summary>
    public static DeviceOAuthQuotaResult? ParseEnterprise(string rawJson)
    {
        try
        {
            var root = JsonDocument.Parse(rawJson).RootElement;
            // 严格读信封 data 层（对齐参考实现 data.credit/limitNum；深度搜索会误吞无关嵌套对象的同名字段）。
            var data = root.ValueKind == JsonValueKind.Object && root.TryGetProperty("data", out var d) && d.ValueKind == JsonValueKind.Object
                ? d
                : root;
            if (data.ValueKind is not JsonValueKind.Object)
            {
                return null;
            }

            var used = GetNumber(data, "credit") ?? GetNumber(data, "Credit");
            var limit = GetNumber(data, "limitNum") ?? GetNumber(data, "LimitNum");
            if (used is null || limit is null)
            {
                return null;
            }

            if (limit < 0)
            {
                return new DeviceOAuthQuotaResult { Success = true, PlanType = "企业版（不限量）" };
            }

            var remain = Math.Max(0, limit.Value - used.Value);
            return new DeviceOAuthQuotaResult
            {
                Success = true,
                PlanType = $"企业版（剩余 {remain:0.##} 积分）",
                Windows =
                [
                    new AccountQuotaWindow
                    {
                        Id = "wb_enterprise",
                        Label = $"企业周期（已用 {used:0.##}/{limit:0.##}）",
                        UsedPercent = limit > 0 ? Math.Clamp(100 * used.Value / limit.Value, 0, 100) : null,
                    },
                ],
            };
        }
        catch (JsonException)
        {
            return null;
        }
    }

    /// <summary>落库快照解析（严格校验 vendorKey 标记，防跨厂商误吞）。</summary>
    public static DeviceOAuthQuotaResult? ParseSnapshot(string rawJson, string vendorKey)
    {
        try
        {
            var root = JsonDocument.Parse(rawJson).RootElement;
            if (root.ValueKind != JsonValueKind.Object
                || GetString(root, "vendor") != vendorKey
                || !root.TryGetProperty("windows", out var windowsEl) || windowsEl.ValueKind != JsonValueKind.Array)
            {
                return null;
            }

            var windows = new List<AccountQuotaWindow>();
            foreach (var w in windowsEl.EnumerateArray())
            {
                if (w.ValueKind != JsonValueKind.Object) continue;
                windows.Add(new AccountQuotaWindow
                {
                    Id = GetString(w, "id") ?? string.Empty,
                    Label = GetString(w, "label") ?? string.Empty,
                    UsedPercent = GetNullableNumber(w, "usedPercent"),
                    ResetAtUtc = GetNullableNumber(w, "resetAtUtc") is { } seconds
                        ? DateTimeOffset.FromUnixTimeSeconds((long)seconds)
                        : null,
                    LimitWindowSeconds = GetNullableNumber(w, "limitWindowSeconds") is { } spanSec
                        ? (long)spanSec
                        : null,
                    ResetLabel = GetString(w, "resetLabel") ?? string.Empty,
                });
            }

            return new DeviceOAuthQuotaResult
            {
                Success = true,
                PlanType = GetString(root, "planType"),
                Windows = windows,
            };
        }
        catch (JsonException)
        {
            return null;
        }
    }

    /// <summary>快照序列化（带 vendor 标记）。</summary>
    public static string SerializeSnapshot(string vendorKey, string? planType, IReadOnlyList<AccountQuotaWindow> windows)
        => JsonSerializer.Serialize(new
        {
            vendor = vendorKey,
            planType,
            windows = windows.Select(w => new
            {
                id = w.Id,
                label = w.Label,
                usedPercent = w.UsedPercent,
                resetAtUtc = w.ResetAtUtc?.ToUnixTimeSeconds(),
                limitWindowSeconds = w.LimitWindowSeconds,
                w.ResetLabel,
            }),
        });

    private static JsonElement? FindAccounts(JsonElement root)
    {
        if (root.ValueKind == JsonValueKind.Array) return root.Clone();
        if (root.ValueKind != JsonValueKind.Object) return null;
        // 对齐参考实现 _extract_resource_accounts：沿 Response/Data/data/response 最多四层下钻，
        // 每层都尝试 Accounts/ResourceAccounts/AccountsList/List；腾讯云风格 data.Response.Accounts 也认。
        var current = root;
        for (var depth = 0; depth < 4; depth++)
        {
            foreach (var name in new[] { "Accounts", "ResourceAccounts", "AccountsList", "List" })
            {
                if (current.TryGetProperty(name, out var list) && list.ValueKind == JsonValueKind.Array)
                {
                    return list.Clone();
                }
            }

            JsonElement? next = null;
            foreach (var key in new[] { "Response", "Data", "data", "response" })
            {
                if (current.TryGetProperty(key, out var nested) && nested.ValueKind == JsonValueKind.Object)
                {
                    next = nested;
                    break;
                }
            }

            if (next is null)
            {
                return null;
            }

            current = next.Value;
        }

        return null;
    }

    /// <summary>套餐剩余（对齐 workbuddy-manager _package_remain：Cycle 三字段优先并双向钳位，Capacity 回退）。</summary>
    internal static double PackageRemain(JsonElement item)
    {
        var size = GetNumber(item, "CycleCapacitySize") ?? 0;
        if (size > 0)
        {
            var remain = Math.Clamp(GetNumber(item, "CycleCapacityRemain") ?? 0, 0, size);
            var usedFromRemain = size - remain;
            var cycleUsed = GetNumber(item, "CycleCapacityUsed") ?? 0;
            if (cycleUsed > usedFromRemain && size >= cycleUsed)
            {
                remain = size - cycleUsed;
            }

            return remain;
        }

        return Math.Max(0, GetNumber(item, "CapacityRemain") ?? 0);
    }

    /// <summary>UTC+8 墙钟解析（"yyyy-MM-dd HH:mm:ss"，腾讯固定东八区，与本机时区无关）：
    /// 墙钟按 +08:00 偏移构造再转 UTC，得到绝对时刻（西半球/UTC 容器上不漂移）。</summary>
    private static DateTimeOffset? ParseUtc8(JsonElement item, string name)
    {
        var raw = GetString(item, name);
        if (raw is null) return null;
        if (DateTime.TryParseExact(raw, "yyyy-MM-dd HH:mm:ss",
                System.Globalization.CultureInfo.InvariantCulture,
                System.Globalization.DateTimeStyles.None, out var wall))
        {
            return new DateTimeOffset(wall, TimeSpan.FromHours(8)).ToUniversalTime();
        }

        return null;
    }

    private static double? FindNumber(JsonElement element, string name)
    {
        if (element.ValueKind != JsonValueKind.Object) return null;
        if (element.TryGetProperty(name, out var direct) && direct.ValueKind == JsonValueKind.Number && direct.TryGetDouble(out var d))
        {
            return d;
        }

        foreach (var property in element.EnumerateObject())
        {
            if (property.Value.ValueKind == JsonValueKind.Object)
            {
                var nested = FindNumber(property.Value, name);
                if (nested.HasValue) return nested;
            }
        }

        return null;
    }

    internal static double? GetNumber(JsonElement element, string name)
        => element.ValueKind == JsonValueKind.Object
           && element.TryGetProperty(name, out var value)
           && (value.ValueKind == JsonValueKind.Number || (value.ValueKind == JsonValueKind.String && double.TryParse(value.GetString(), out _)))
            ? value.ValueKind == JsonValueKind.Number && value.TryGetDouble(out var d) ? d
                : double.TryParse(value.GetString(), out var s) ? s : null
            : null;

    private static double? GetNullableNumber(JsonElement element, string name)
        => element.ValueKind == JsonValueKind.Object
           && element.TryGetProperty(name, out var value)
           && value.ValueKind == JsonValueKind.Number
           && value.TryGetDouble(out var d)
            ? d
            : null;

    internal static string? GetString(JsonElement element, string name)
        => element.ValueKind == JsonValueKind.Object
           && element.TryGetProperty(name, out var value)
           && value.ValueKind == JsonValueKind.String
           && !string.IsNullOrWhiteSpace(value.GetString())
            ? value.GetString()!.Trim()
            : null;
}
