using System.Net.WebSockets;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using AITool.Application.Google;
using AITool.Application.Kimi;
using AITool.Application.Proxy;
using AITool.Application.Sites;
using AITool.Application.UsageLogs;
using AITool.Infrastructure.Proxy;
using AITool.Protocol;
using Microsoft.AspNetCore.Http;
using Microsoft.AspNetCore.Mvc;
using AITool.Web.Services;

namespace AITool.Web.Controllers.Proxy;

/// <summary>
/// 提供 OpenAI 代理入口复用的 WebSocket、SSE、日志和追踪辅助逻辑。
/// </summary>
public sealed partial class OpenAiProxyController
{
    private UpstreamReferenceContext? _referenceOutputContext;
    private UpstreamReferenceException? _referenceOutputError;
    private bool _referenceOutputExposed;
    private bool _nativeReferenceOutput;
    private string? _observedCompletedResponseId;

    /// <summary>
    /// 解析 Responses 未知条目家族策略。缺省/无法识别的值按 warn（放行+告警）处理：可用性优先。
    /// </summary>
    internal static UpstreamUnknownItemPolicy ParseUnknownItemPolicy(string? value)
        => string.Equals(value, "reject", StringComparison.OrdinalIgnoreCase)
            ? UpstreamUnknownItemPolicy.Reject : UpstreamUnknownItemPolicy.Warn;

    /// <summary>未知家族标签摘要（已消毒的协议标识符，无值）：只用于日志。</summary>
    internal static string FormatUnknownFamilies(IReadOnlyList<UpstreamUnknownItemFamily> families)
        => string.Join(";", families.Select(f => $"{f.Type}({string.Join(",", f.Fields)})"));

    private async Task<UpstreamReferenceResolution> ResolveReferencesDetailedAsync(string clientScope, string originalJson,
        UpstreamUnknownItemPolicy unknownItemPolicy, CancellationToken ct)
    {
        if (_referenceGuard is not null)
            return await _referenceGuard.ResolveRequestDetailedAsync(clientScope, originalJson, unknownItemPolicy, ct);
        // Compatibility constructors may omit services, but references must still fail closed.
        var root = JsonNode.Parse(originalJson) as JsonObject;
        if (root?.ContainsKey("previous_response_id") == true || root?.ContainsKey("conversation") == true
            || (root?["input"] is JsonArray items && items.OfType<JsonObject>().Any(i => i["type"]?.ToString() == "item_reference")))
            throw new UpstreamReferenceException("reference_store_unavailable", "Reference ownership verification is unavailable.");
        return UpstreamReferenceResolution.Empty;
    }

    /// <summary>
    /// 未知条目家族只应走 Responses 原生透传——网关不需要理解它看不懂的形状，上游才是协议权威。
    /// 存在原生路由时收敛到原生路由；否则保留全部路由由调用方给出精确的转换不支持错误。
    /// </summary>
    internal static IReadOnlyList<CachedProxyRouteTarget> PreferNativeResponsesRoutes(
        IReadOnlyList<CachedProxyRouteTarget> routes, IReadOnlyList<UpstreamUnknownItemFamily> unknownFamilies)
    {
        if (unknownFamilies.Count == 0) return routes;
        var native = routes.Where(r => string.Equals(r.ResolveProtocolForClient("Responses"), "Responses",
            StringComparison.OrdinalIgnoreCase)).ToList();
        return native.Count > 0 ? native : routes;
    }

    /// <summary>是否存在 Responses 原生路由（决定未知家族是引导还是精确报错）。</summary>
    internal static bool HasNativeResponsesRoute(IReadOnlyList<CachedProxyRouteTarget> routes)
        => routes.Any(r => string.Equals(r.ResolveProtocolForClient("Responses"), "Responses",
            StringComparison.OrdinalIgnoreCase));

    /// <summary>策略=warn 但无原生路由可用：未知家族无法安全转换，给出精确错误并写遥测转储。</summary>
    private async Task<IActionResult> UnknownFamilyConversionError(IReadOnlyList<UpstreamUnknownItemFamily> families,
        string requestBody, string modelName, CancellationToken cancellationToken)
    {
        var type = families[0].Type;
        var correlationId = Guid.NewGuid();
        _logger.LogWarning("Responses unknown item family cannot be converted: CorrelationId={CorrelationId} Families={Families}",
            correlationId, FormatUnknownFamilies(families));
        await TraceGatewayRejectionAsync(correlationId, "Responses", StatusCodes.Status400BadRequest,
            "unsupported_item_type_for_conversion", $"item_type={type}", cancellationToken, requestBody, modelName);
        return new JsonResult(new
        {
            error = new
            {
                type = "invalid_request_error",
                code = "unsupported_item_type_for_conversion",
                message = $"请求包含协议转换不支持的条目类型 \"{type}\"：当前可用站点均不支持 Responses 原生转发。" +
                          "请为该模型配置 Responses 原生站点后重试。"
            }
        })
        { StatusCode = StatusCodes.Status400BadRequest, ContentType = "application/json" };
    }

    /// <summary>未知家族放行遥测转储（unknown_item_allowed）：复用诊断转储管道，为下一版补白名单留弹药。</summary>
    private void TryRecordUnknownItemDump(string protocolType, string requestBody, string modelName,
        IReadOnlyList<UpstreamUnknownItemFamily> families, CancellationToken ct)
    {
        try
        {
            _diagnosticService?.RecordUnknownItemAllowed(new ProxyDiagnosticContext
            {
                RequestId = Guid.NewGuid(),
                ClientProtocol = protocolType,
                RequestSource = ResolveRequestSource(Request),
                RequestPath = Request.Path,
                RequestModel = modelName ?? string.Empty,
                RouteName = "gateway unknown item",
                RawClientRequestBody = requestBody,
                ClientHeaders = ProxyDiagnosticContext.SnapshotHeaders(Request.Headers),
                Result = new ProxyForwardResult
                {
                    Success = true, StatusCode = StatusCodes.Status200OK,
                    ErrorMessage = $"unknown_item_allowed: {FormatUnknownFamilies(families)}"
                }
            });
        }
        catch (Exception ex) { _logger.LogWarning(ex, "Failed to record unknown item dump"); }
    }

    private static int ReferenceFailureStatusCode(UpstreamReferenceException error)
        => error.Code == "reference_store_unavailable" ? StatusCodes.Status503ServiceUnavailable : StatusCodes.Status400BadRequest;

    private IActionResult ReferenceError(UpstreamReferenceException error)
        // Stream helpers may have selected text/event-stream without writing any bytes.
        // Use an explicit JSON result so MVC cannot negotiate that stale SSE type into a 406.
        => new JsonResult(new { error = new { type = "invalid_request_error", code = error.Code, message = error.Message } })
        {
            StatusCode = ReferenceFailureStatusCode(error),
            ContentType = "application/json"
        };

    private readonly Dictionary<CachedProxyRouteTarget, DerivedReferenceOwnerIdentity> _referenceOwners = new();

    private async Task<DerivedReferenceOwnerIdentity> ReferenceOwnerAsync(CachedProxyRouteTarget route, CancellationToken ct)
    {
        if (route.AccountIdentity is not null) return new(route.AccountIdentity, null);
        if (_referenceOwners.TryGetValue(route, out var derived)) return derived;
        if (_sessionIsolation is null)
        {
            if (_referenceGuard is not null)
                throw new UpstreamReferenceException("reference_store_unavailable", "Credential reference ownership verification is unavailable.");
            // Isolated compatibility controllers without either security service never accept
            // references (ResolveReferencesAsync fails closed); they do not persist this identity.
            return new(new("site", route.SiteKeyId ?? route.SiteId), null);
        }
        try
        {
            var templates = BuildReferenceHeaderTemplates(route, route.ResolveProtocolForClient("Responses"));
            derived = await _sessionIsolation.DeriveReferenceOwnerAsync(null, route.SiteId, route.SiteKeyId, route.ApiKey, ct, templates);
        }
        catch (System.Security.Cryptography.CryptographicException)
        {
            throw new UpstreamReferenceException("reference_store_unavailable", "Credential reference ownership verification is unavailable.");
        }
        _referenceOwners.Add(route, derived);
        return derived;
    }

    private async Task<IReadOnlyList<CachedProxyRouteTarget>> RestrictReferenceRoutesAsync(
        IReadOnlyList<CachedProxyRouteTarget> routes, UpstreamReferenceRestriction? restriction, CancellationToken ct)
    {
        if (restriction is null) return routes;
        var matches = new List<CachedProxyRouteTarget>();
        foreach (var route in routes)
            if ((await ReferenceOwnerAsync(route, ct)).Owner == restriction.Owner
                && UpstreamReferenceNamespace.Create(route.BaseUrl, route.ResolveProtocolForClient("Responses")) == restriction.UpstreamNamespace)
                matches.Add(route);
        return matches;
    }

    // Only headers generated by the built-in emulation presets or the Codex forwarding
    // allowlist are exempt when absent from the configured snapshot. Names alone cannot
    // identify arbitrary credentials; any new preset header requires an explicit review.
    private static readonly HashSet<string> NonCredentialEmulationHeaders = new(StringComparer.OrdinalIgnoreCase)
    {
        "User-Agent", "x-session-affinity", "x-session-id", "x-opencode-client", "x-opencode-project",
        "X-Claude-Code-Session-Id", "X-Stainless-Arch", "X-Stainless-Lang", "X-Stainless-OS", "X-Stainless-Package-Version",
        "X-Stainless-Retry-Count", "X-Stainless-Runtime", "X-Stainless-Runtime-Version", "X-Stainless-Timeout",
        "anthropic-beta", "anthropic-dangerous-direct-browser-access", "anthropic-version", "anthropic-client-platform", "anthropic-client-version", "x-app", "Originator",
        "Session-Id", "Thread-Id", "X-Client-Request-Id", "X-Codex-Beta-Features", "X-Codex-Turn-Metadata",
        "X-Codex-Window-Id", "X-Oai-Attestation",
        "http-referer", "x-client-language", "x-client-timezone",
        "x-os-category", "x-os-version", "x-platform", "x-release-channel", "x-title",
        "x-zcode-agent", "x-zcode-app-version", "x-zcode-session-type", "Version",
        "Conversation_id", "X-Openai-Internal-Codex-Responses-Lite"
    };

    private static void ValidateOrdinaryReferenceHeaders(IReadOnlyDictionary<string, string>? configuredHeaders,
        IReadOnlyDictionary<string, string> finalHeaders)
    {
        var configured = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        if (configuredHeaders is not null)
            foreach (var pair in configuredHeaders)
                if (!configured.TryAdd(pair.Key, pair.Value))
                    throw new UpstreamReferenceException("invalid_reference_context", "Ambiguous configured headers cannot establish stable reference ownership.");

        var effective = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        foreach (var pair in finalHeaders)
            if (!effective.TryAdd(pair.Key, pair.Value))
                throw new UpstreamReferenceException("invalid_reference_context", "Ambiguous effective headers cannot establish stable reference ownership.");

        foreach (var pair in configured)
            if (AccountSessionIsolationService.IsReferenceIdentityHeader(pair.Key, pair.Value)
                && (!effective.TryGetValue(pair.Key, out var value) || !string.Equals(pair.Value, value, StringComparison.Ordinal)))
                throw new UpstreamReferenceException("invalid_reference_context", "The effective configured headers cannot establish stable reference ownership.");

        foreach (var pair in effective)
            if (!configured.ContainsKey(pair.Key)
                && AccountSessionIsolationService.IsReferenceIdentityHeader(pair.Key)
                && !NonCredentialEmulationHeaders.Contains(pair.Key))
                throw new UpstreamReferenceException("invalid_reference_context", "An unrecognized emulation header cannot establish stable reference ownership.");
    }

    private async Task SetReferenceOutputContextAsync(string scope, CachedProxyRouteTarget route, string protocol,
        UpstreamReferenceRestriction? restriction, IReadOnlyDictionary<string, string> finalHeaders, CancellationToken ct)
    {
        if (route.AccountIdentity is null)
            ValidateOrdinaryReferenceHeaders(BuildReferenceHeaderTemplates(route, protocol), finalHeaders);
        var derived = await ReferenceOwnerAsync(route, ct);
        _referenceOutputContext = new(scope, derived.Owner, UpstreamReferenceNamespace.Create(route.BaseUrl, protocol), restriction, derived.KeyGeneration);
        _nativeReferenceOutput = string.Equals(protocol, "Responses", StringComparison.OrdinalIgnoreCase);
        _referenceOutputError = null;
        _referenceOutputExposed = false;
        _observedCompletedResponseId = null;
    }

    private async Task CommitReferenceOutputAsync(string jsonOrSse, CancellationToken ct)
    {
        if (_referenceOutputError is not null) throw _referenceOutputError;
        if (_referenceOutputContext is null) return;
        IEnumerable<string> payloads = jsonOrSse.TrimStart().StartsWith('{')
            ? new[] { jsonOrSse } : ExtractWebSocketJsonPayloadsFromSseText(jsonOrSse);
        foreach (var payload in payloads)
        {
            if (string.IsNullOrWhiteSpace(payload) || payload == "[DONE]") continue;
            try
            {
                if (_referenceGuard is not null)
                    await _referenceGuard.CommitOutputAsync(_referenceOutputContext, payload, _nativeReferenceOutput, ct);
                var root = JsonNode.Parse(payload) as JsonObject;
                if (root?["type"]?.ToString() == "response.completed")
                    _observedCompletedResponseId = root["response"]?["id"]?.ToString();
            }
            catch (UpstreamReferenceException ex)
            {
                ex.SetHasExposedOutput(_referenceOutputExposed);
                _referenceOutputError = ex;
                throw;
            }
        }
    }

    private static bool HasPreviousResponseReference(string body)
        => JsonNode.Parse(body) is JsonObject root && root.ContainsKey("previous_response_id");

    private static bool HasCompleteLocalTranscript(string body)
    {
        if (JsonNode.Parse(body) is not JsonObject root || root.ContainsKey("conversation")
            || root["input"] is not JsonArray input) return false;
        return input.All(item => item is JsonObject obj
            && obj["type"]?.ToString() != "item_reference"
            && !(obj.ContainsKey("id") && !obj.ContainsKey("type")));
    }

    private static readonly string[] CodexResponsesForwardHeaderNames =
    [
        "Version",
        "X-Codex-Beta-Features",
        "X-Codex-Turn-Metadata",
        "X-Client-Request-Id",
        "X-Codex-Window-Id",
        "Thread-Id",
        "Session-Id",
        "Conversation_id",
        "X-Openai-Internal-Codex-Responses-Lite"
    ];

    /// <summary>
    /// 把缓存路由目标携带的自定义请求头（来自 Site.ExtraHeadersJson）转换为转发请求头字典。
    /// 空或空字典返回新的空字典（大小写不敏感），避免共享缓存实例被修改。
    /// Codex 隐藏 Site 用此机制注入 Originator / Chatgpt-Account-Id / User-Agent。
    /// </summary>
    public static Dictionary<string, string> MergeExtraHeaders(Dictionary<string, string>? extra)
    {
        if (extra == null || extra.Count == 0)
        {
            return new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
        }
        return new Dictionary<string, string>(extra, StringComparer.OrdinalIgnoreCase);
    }

    /// <summary>
    /// 合并 Codex Responses 请求的动态会话头。只接受 Codex 协议需要的白名单头，避免把客户端鉴权、主机和代理身份头带到上游。
    /// </summary>
    public static Dictionary<string, string> MergeCodexResponsesHeaders(
        Dictionary<string, string>? extra,
        IHeaderDictionary? clientHeaders,
        string? preparedRequestBody,
        string? modelName = null,
        string? projectId = null)
    {
        var merged = MergeExtraHeaders(extra);
        if (clientHeaders is not null)
        {
            foreach (var headerName in CodexResponsesForwardHeaderNames)
            {
                if (clientHeaders.TryGetValue(headerName, out var values))
                {
                    var value = values.ToString().Trim();
                    if (!string.IsNullOrWhiteSpace(value))
                    {
                        merged[headerName] = value;
                    }
                }
            }
        }

        var promptCacheKey = TryExtractPromptCacheKey(preparedRequestBody);
        if (!string.IsNullOrWhiteSpace(promptCacheKey))
        {
            merged["Session-Id"] = promptCacheKey;
        }

        var evaluated = new Dictionary<string, string>(merged.Count, StringComparer.OrdinalIgnoreCase);
        foreach (var (k, v) in merged)
        {
            evaluated[k] = ClientEmulationEngine.EvaluatePlaceholders(v, modelName, projectId);
        }

        return evaluated;
    }

    private static string EffectiveEmulation(CachedProxyRouteTarget route, string protocol)
        => ClientEmulationEngine.ResolveEffectivePreset(route.ClientEmulation, protocol, route.ManagedSource);

    private static Dictionary<string, string> BuildReferenceHeaderTemplates(CachedProxyRouteTarget route, string protocol)
    {
        var result = ClientEmulationEngine.GetPresetHeaderTemplates(EffectiveEmulation(route, protocol), route.SiteModelName,
            route.GoogleProjectId, ProxyProtocolBridge.IsAntigravityTarget(route.BaseUrl));
        if (route.ExtraHeaders is not null)
            foreach (var pair in route.ExtraHeaders)
                if (!string.IsNullOrWhiteSpace(pair.Key)) result[pair.Key] = pair.Value ?? string.Empty;
        return result;
    }

    private Dictionary<string, string> BuildForwardHeaders(
        CachedProxyRouteTarget route,
        string actualProtocolType,
        string? preparedRequestBody)
    {
        var isAntigravity = ProxyProtocolBridge.IsAntigravityTarget(route.BaseUrl);
        var resolvedHeaders = ClientEmulationEngine.ResolveHeaders(
            EffectiveEmulation(route, actualProtocolType),
            route.ExtraHeaders,
            route.SiteModelName,
            route.GoogleProjectId,
            isAntigravity);

        if (string.Equals(route.ManagedSource, "Codex", StringComparison.OrdinalIgnoreCase)
            && string.Equals(actualProtocolType, "Responses", StringComparison.OrdinalIgnoreCase))
        {
            return MergeCodexResponsesHeaders(resolvedHeaders, Request.Headers, preparedRequestBody, route.SiteModelName, route.GoogleProjectId);
        }

        return resolvedHeaders;
    }

    /// <summary>
    /// 解析 Gemini 上游的目标路径：统一走 streamGenerateContent?alt=sse（对齐官方 CLI 抓包——
    /// 官方客户端从不调用 generateContent；非流式客户端由协议桥聚合 SSE 为完整响应）。
    /// </summary>
    private static string ResolveGeminiTargetPath(bool enableStreaming)
        => "/v1internal:streamGenerateContent?alt=sse";

    /// <summary>
    /// 仅为托管隐藏站点绑定实时凭证刷新回调（Codex / Google / Kimi），普通站点的 401 不触发 OAuth 刷新。
    /// </summary>
    private Func<string, CancellationToken, Task<string?>>? CreateCredentialRefreshCallback(
        CachedProxyRouteTarget route)
    {
        if (string.Equals(route.ManagedSource, "Codex", StringComparison.OrdinalIgnoreCase))
        {
            return (staleToken, cancellationToken) => _codexCredentialRefreshService.RefreshAsync(
                route.SiteId,
                staleToken,
                cancellationToken);
        }

        if (string.Equals(route.ManagedSource, "Google", StringComparison.OrdinalIgnoreCase))
        {
            return (staleToken, cancellationToken) => _googleCredentialRefreshService.RefreshAsync(
                route.SiteId,
                staleToken,
                cancellationToken);
        }

        if (string.Equals(route.ManagedSource, KimiConstants.ManagedSource, StringComparison.OrdinalIgnoreCase))
        {
            return (staleToken, cancellationToken) => _kimiCredentialRefreshService.RefreshAsync(
                route.SiteId,
                staleToken,
                cancellationToken);
        }

        if (string.Equals(route.ManagedSource, DeviceOAuthAccountProvisioner.ManagedSource, StringComparison.OrdinalIgnoreCase))
        {
            return (staleToken, cancellationToken) => _deviceOAuthCredentialRefreshService.RefreshAsync(
                route.SiteId,
                staleToken,
                cancellationToken);
        }

        return null;
    }

    private Func<string, object?, CancellationToken, Task>? CreateCredentialInvalidationCallback(CachedProxyRouteTarget route)
    {
        if (!new[] { "Codex", "Google", "kimi_oauth", "xai_oauth", "device_oauth" }
            .Contains(route.ManagedSource, StringComparer.OrdinalIgnoreCase)) return null;
        return (token, snapshot, ct) => HttpContext.RequestServices.GetRequiredService<ForwardOAuthInvalidationService>()
            .InvalidateAsync(token, snapshot, ct);
    }

    private Func<CancellationToken, Task>? CreateCredentialDisableCallback(
        CachedProxyRouteTarget route)
    {
        if (string.Equals(route.ManagedSource, "Google", StringComparison.OrdinalIgnoreCase))
        {
            return cancellationToken => _googleCredentialRefreshService.DisableAsync(
                route.SiteId,
                "proxy-403",
                cancellationToken);
        }

        return null;
    }

    private static string? TryExtractPromptCacheKey(string? preparedRequestBody)
    {
        if (string.IsNullOrWhiteSpace(preparedRequestBody))
        {
            return null;
        }

        try
        {
            using var document = JsonDocument.Parse(preparedRequestBody);
            if (document.RootElement.ValueKind == JsonValueKind.Object
                && document.RootElement.TryGetProperty("prompt_cache_key", out var promptCacheKey)
                && promptCacheKey.ValueKind == JsonValueKind.String)
            {
                var value = promptCacheKey.GetString()?.Trim();
                return string.IsNullOrWhiteSpace(value) ? null : value;
            }
        }
        catch (JsonException)
        {
        }

        return null;
    }
    /// <summary>
    /// 接收一条完整的 WebSocket 文本消息。
    /// </summary>
    /// <param name="webSocket">已经建立的下游 WebSocket 连接。</param>
    /// <param name="cancellationToken">用于中断接收过程的取消令牌。</param>
    /// <returns>返回完整文本消息；如果客户端关闭连接则返回空值。</returns>
    private static async Task<string?> ReceiveWebSocketTextMessageAsync(WebSocket webSocket, CancellationToken cancellationToken)
    {
        var buffer = new byte[16 * 1024];
        var builder = new StringBuilder();
        while (webSocket.State == WebSocketState.Open)
        {
            var result = await webSocket.ReceiveAsync(new ArraySegment<byte>(buffer), cancellationToken);
            if (result.MessageType == WebSocketMessageType.Close)
            {
                return null;
            }

            builder.Append(Encoding.UTF8.GetString(buffer, 0, result.Count));
            if (result.EndOfMessage)
            {
                return builder.ToString();
            }
        }

        return null;
    }

    /// <summary>
    /// 归一化 Responses WebSocket 请求，兼容 response.create 与 response.append。
    /// </summary>
    /// <param name="rawRequestJson">客户端当前发送的原始 WebSocket JSON 文本。</param>
    /// <param name="lastRequestJson">上一轮已经归一化的 Responses 请求 JSON。</param>
    /// <param name="lastResponseOutputJson">上一轮 response.completed 中的 output 数组 JSON。</param>
    /// <param name="normalizedRequestJson">输出可直接转发到上游 Responses 链路的 JSON 请求体。</param>
    /// <param name="errorMessage">输出归一化失败时的错误说明。</param>
    /// <returns>如果请求可以归一化并继续处理则返回 true。</returns>
    private static bool TryNormalizeResponsesWebSocketRequest(
        string rawRequestJson,
        string lastRequestJson,
        string lastResponseOutputJson,
        out string? normalizedRequestJson,
        out string? errorMessage)
    {
        normalizedRequestJson = null;
        errorMessage = null;
        try
        {
            var root = JsonNode.Parse(rawRequestJson) as JsonObject;
            if (root is null)
            {
                errorMessage = "WebSocket 请求体格式无效，请检查是否为合法的 JSON";
                return false;
            }

            var requestType = root["type"]?.GetValue<string>()?.Trim();
            if (!string.Equals(requestType, "response.create", StringComparison.OrdinalIgnoreCase)
                && !string.Equals(requestType, "response.append", StringComparison.OrdinalIgnoreCase))
            {
                errorMessage = $"unsupported websocket request type: {requestType}";
                return false;
            }

            if (string.IsNullOrWhiteSpace(lastRequestJson))
            {
                // 首轮请求必须自带 model，后续 append 才能继承上一轮上下文。
                root.Remove("type");
                root["stream"] = true;
                root["input"] ??= new JsonArray();
                var modelName = root["model"]?.GetValue<string>()?.Trim();
                if (string.IsNullOrWhiteSpace(modelName))
                {
                    errorMessage = "missing model in response.create request";
                    return false;
                }

                normalizedRequestJson = root.ToJsonString();
                return true;
            }

            var lastRoot = JsonNode.Parse(lastRequestJson) as JsonObject;
            if (lastRoot is null)
            {
                errorMessage = "invalid previous websocket request state";
                return false;
            }

            var nextInput = root["input"] as JsonArray;
            if (nextInput is null)
            {
                errorMessage = "websocket request requires array field: input";
                return false;
            }

            var hasPreviousResponse = root.ContainsKey("previous_response_id");
            root.Remove("type");
            root.Remove("previous_response_id");
            root["stream"] = true;
            root["model"] ??= lastRoot["model"]?.DeepClone();
            root["instructions"] ??= lastRoot["instructions"]?.DeepClone();
            root["tools"] ??= lastRoot["tools"]?.DeepClone();
            root["tool_choice"] ??= lastRoot["tool_choice"]?.DeepClone();

            if (!hasPreviousResponse && ShouldReplaceResponsesWebSocketTranscript(root, nextInput))
            {
                normalizedRequestJson = root.ToJsonString();
                return true;
            }

            // append 默认只带新增输入，这里补回上一轮请求和上一轮输出，维持连续会话。
            var mergedInput = new JsonArray();
            if (lastRoot["input"] is JsonArray lastInput)
            {
                foreach (var item in lastInput)
                {
                    mergedInput.Add(item?.DeepClone());
                }
            }

            if (JsonNode.Parse(lastResponseOutputJson) is JsonArray lastOutput)
            {
                foreach (var item in lastOutput)
                {
                    mergedInput.Add(item?.DeepClone());
                }
            }

            foreach (var item in nextInput)
            {
                mergedInput.Add(item?.DeepClone());
            }

            root["input"] = DeduplicateResponsesWebSocketInputItems(mergedInput);
            normalizedRequestJson = root.ToJsonString();
            return true;
        }
        catch (Exception ex)
        {
            errorMessage = ex.Message;
            return false;
        }
    }

    /// <summary>
    /// 判断当前 WebSocket 请求是否已经携带完整转录内容，从而替换本地缓存上下文。
    /// </summary>
    /// <param name="requestRoot">当前已经移除 WebSocket 类型字段的请求根对象。</param>
    /// <param name="nextInput">当前请求携带的 input 数组。</param>
    /// <returns>如果当前 input 已经代表完整上下文则返回 true。</returns>
    private static bool ShouldReplaceResponsesWebSocketTranscript(JsonObject requestRoot, JsonArray nextInput)
    {
        var previousResponseId = requestRoot["previous_response_id"]?.GetValue<string>()?.Trim();
        if (!string.IsNullOrWhiteSpace(previousResponseId))
        {
            return false;
        }

        foreach (var item in nextInput)
        {
            if (item is not JsonObject itemObject)
            {
                continue;
            }

            var itemType = itemObject["type"]?.GetValue<string>()?.Trim();
            if (string.Equals(itemType, "function_call", StringComparison.OrdinalIgnoreCase)
                || string.Equals(itemType, "custom_tool_call", StringComparison.OrdinalIgnoreCase)
                || string.Equals(itemType, "compaction", StringComparison.OrdinalIgnoreCase)
                || string.Equals(itemType, "compaction_summary", StringComparison.OrdinalIgnoreCase))
            {
                return true;
            }

            if (string.Equals(itemType, "message", StringComparison.OrdinalIgnoreCase))
            {
                var role = itemObject["role"]?.GetValue<string>()?.Trim();
                if (string.Equals(role, "assistant", StringComparison.OrdinalIgnoreCase))
                {
                    return true;
                }
            }
        }

        return false;
    }

    /// <summary>
    /// 收集 WebSocket Responses 流中各输出项及完成数组：当上游（如 Codex）在
    /// response.completed 中返回空 output: [] 时，回退使用 response.output_item.done 与文本增量重建上下文。
    /// </summary>
    private sealed class ResponsesWsOutputCollector
    {
        private readonly SortedDictionary<int, JsonObject> _completedItems = new();
        private readonly StringBuilder _deltaText = new();

        public bool Observe(string payload, out string outputJson)
        {
            outputJson = "[]";
            try
            {
                using var doc = JsonDocument.Parse(payload);
                var root = doc.RootElement;
                if (!root.TryGetProperty("type", out var typeElement) || typeElement.ValueKind != JsonValueKind.String)
                {
                    return false;
                }

                var eventType = typeElement.GetString();
                if (string.Equals(eventType, "response.output_text.delta", StringComparison.OrdinalIgnoreCase)
                    && root.TryGetProperty("delta", out var deltaElement)
                    && deltaElement.ValueKind == JsonValueKind.String)
                {
                    _deltaText.Append(deltaElement.GetString());
                    return false;
                }

                if (string.Equals(eventType, "response.output_item.done", StringComparison.OrdinalIgnoreCase))
                {
                    CaptureCompletedItem(root);
                    return false;
                }

                if (eventType is not ("response.completed" or "response.incomplete"))
                {
                    return false;
                }

                if (root.TryGetProperty("response", out var responseElement)
                    && responseElement.TryGetProperty("output", out var outputElement)
                    && outputElement.ValueKind == JsonValueKind.Array)
                {
                    if (outputElement.GetArrayLength() > 0)
                    {
                        if (_completedItems.Count > 0
                            && JsonNode.Parse(outputElement.GetRawText()) is JsonArray completedOutputArray)
                        {
                            var hydrated = false;
                            for (var i = 0; i < completedOutputArray.Count; i++)
                            {
                                if (completedOutputArray[i] is JsonObject outItem
                                    && string.IsNullOrWhiteSpace(outItem["id"]?.ToString())
                                    && _completedItems.TryGetValue(i, out var cachedItem)
                                    && cachedItem["id"]?.ToString() is { Length: > 0 } cachedId)
                                {
                                    outItem["id"] = cachedId;
                                    hydrated = true;
                                }
                            }

                            if (hydrated)
                            {
                                outputJson = completedOutputArray.ToJsonString();
                                return true;
                            }
                        }

                        outputJson = outputElement.GetRawText();
                        return true;
                    }

                    if (_completedItems.Count > 0)
                    {
                        var items = new JsonArray();
                        foreach (var item in _completedItems.Values)
                        {
                            items.Add(item.DeepClone());
                        }

                        outputJson = items.ToJsonString();
                        return true;
                    }

                    if (_deltaText.Length > 0)
                    {
                        var synthetic = new JsonArray(new JsonObject
                        {
                            ["type"] = "message",
                            ["role"] = "assistant",
                            ["content"] = new JsonArray(new JsonObject
                            {
                                ["type"] = "output_text",
                                ["text"] = _deltaText.ToString()
                            })
                        });
                        outputJson = synthetic.ToJsonString();
                        return true;
                    }

                    outputJson = "[]";
                    return true;
                }
            }
            catch
            {
            }

            return false;
        }

        private void CaptureCompletedItem(JsonElement root)
        {
            if (!root.TryGetProperty("item", out var item) || item.ValueKind != JsonValueKind.Object
                || !root.TryGetProperty("output_index", out var index) || index.ValueKind != JsonValueKind.Number
                || !index.TryGetInt32(out var order) || order < 0
                || !item.TryGetProperty("type", out var kind) || kind.ValueKind != JsonValueKind.String)
            {
                return;
            }

            var type = kind.GetString();
            var valid = type switch
            {
                "message" => item.TryGetProperty("content", out var content) && content.ValueKind == JsonValueKind.Array
                    && content.EnumerateArray().Any(part => part.ValueKind == JsonValueKind.Object
                        && part.TryGetProperty("type", out var contentType) && contentType.ValueKind == JsonValueKind.String
                        && contentType.GetString() is "output_text" or "text" or "refusal"),
                "function_call" => HasNonEmpty(item, "call_id") && HasNonEmpty(item, "name") && HasStringProp(item, "arguments"),
                "custom_tool_call" => HasNonEmpty(item, "call_id") && HasNonEmpty(item, "name") && HasStringProp(item, "input"),
                "compaction" or "compaction_summary" => HasNonEmpty(item, "encrypted_content"),
                "reasoning" => (item.TryGetProperty("summary", out var s) && s.ValueKind == JsonValueKind.Array) || HasNonEmpty(item, "encrypted_content"),
                "web_search_call" => item.TryGetProperty("action", out var action) && action.ValueKind == JsonValueKind.Object,
                "tool_search_call" => HasNonEmpty(item, "call_id") && item.TryGetProperty("arguments", out _),
                "tool_search_output" => HasNonEmpty(item, "call_id") && item.TryGetProperty("tools", out var tools) && tools.ValueKind == JsonValueKind.Array,
                "local_shell_call" or "shell_call" => HasNonEmpty(item, "call_id") && item.TryGetProperty("action", out var act) && act.ValueKind == JsonValueKind.Object,
                "apply_patch_call" => HasNonEmpty(item, "call_id") && item.TryGetProperty("operation", out var op) && op.ValueKind == JsonValueKind.Object,
                _ => false
            };
            if (valid && JsonNode.Parse(item.GetRawText()) is JsonObject completed)
            {
                _completedItems[order] = completed;
            }
        }

        private static bool HasNonEmpty(JsonElement obj, string prop)
            => obj.TryGetProperty(prop, out var value) && value.ValueKind == JsonValueKind.String && !string.IsNullOrWhiteSpace(value.GetString());

        private static bool HasStringProp(JsonElement obj, string prop)
            => obj.TryGetProperty(prop, out var value) && value.ValueKind == JsonValueKind.String;
    }

    /// <summary>
    /// 按 input item 的 id 去重，保留最后一次出现的同 id 项。
    /// </summary>
    /// <param name="source">合并上一轮请求、上一轮输出和本轮输入后的 input 数组。</param>
    /// <returns>返回按 id 去重后的 input 数组。</returns>
    private static JsonArray DeduplicateResponsesWebSocketInputItems(JsonArray source)
    {
        // 先记录每个 id 最后出现的位置，后面按原顺序过滤旧项。
        var lastIndexById = new Dictionary<string, int>(StringComparer.Ordinal);
        for (var index = 0; index < source.Count; index++)
        {
            if (source[index] is not JsonObject itemObject)
            {
                continue;
            }

            var itemId = itemObject["id"]?.GetValue<string>()?.Trim();
            if (!string.IsNullOrWhiteSpace(itemId))
            {
                lastIndexById[itemId] = index;
            }
        }

        var deduped = new JsonArray();
        for (var index = 0; index < source.Count; index++)
        {
            var node = source[index];
            if (node is not JsonObject itemObject)
            {
                deduped.Add(node?.DeepClone());
                continue;
            }

            var itemId = itemObject["id"]?.GetValue<string>()?.Trim();
            if (!string.IsNullOrWhiteSpace(itemId) && lastIndexById[itemId] != index)
            {
                continue;
            }

            deduped.Add(node.DeepClone());
        }

        return deduped;
    }

    /// <summary>
    /// 从 Responses SSE 文本中提取适合发送给 WebSocket 客户端的 JSON 消息。
    /// </summary>
    /// <param name="sseText">Responses SSE 文本，可以包含多个事件块。</param>
    /// <returns>返回可直接写入 WebSocket 的 JSON 负载列表。</returns>
    private static List<string> ExtractWebSocketJsonPayloadsFromSseText(string sseText)
    {
        var payloads = new List<string>();
        if (string.IsNullOrWhiteSpace(sseText))
        {
            return payloads;
        }

        var blocks = sseText.Replace("\r\n", "\n", StringComparison.Ordinal).Split("\n\n", StringSplitOptions.RemoveEmptyEntries);
        foreach (var block in blocks)
        {
            var lines = block.Split('\n', StringSplitOptions.RemoveEmptyEntries).ToList();
            if (!TryExtractSseDataPayload(lines, out var payload))
            {
                continue;
            }

            if (string.Equals(payload, "[DONE]", StringComparison.OrdinalIgnoreCase) || string.IsNullOrWhiteSpace(payload))
            {
                // WebSocket 客户端只需要 JSON 事件，SSE 结束标记不作为消息发送。
                continue;
            }

            payloads.Add(payload);
        }

        return payloads;
    }

    /// <summary>
    /// 从 Responses 完成事件中提取 response.output 数组，供下一轮 append 合并上下文。
    /// </summary>
    /// <param name="payload">单个 Responses SSE data 负载 JSON。</param>
    /// <param name="outputJson">输出 response.completed 中的 response.output 数组 JSON。</param>
    /// <returns>如果成功提取 output 数组则返回 true。</returns>
    private static bool TryExtractResponsesCompletedOutput(string payload, out string outputJson)
    {
        outputJson = "[]";
        try
        {
            using var doc = JsonDocument.Parse(payload);
            var root = doc.RootElement;
            if (!root.TryGetProperty("type", out var typeElement)
                || typeElement.GetString() is not ("response.completed" or "response.incomplete"))
            {
                return false;
            }

            // response.completed 的 output 是下一轮 append 合并 assistant 历史的唯一可靠来源。
            if (root.TryGetProperty("response", out var responseElement)
                && responseElement.TryGetProperty("output", out var outputElement)
                && outputElement.ValueKind == JsonValueKind.Array)
            {
                outputJson = outputElement.GetRawText();
                return true;
            }
        }
        catch
        {
        }

        return false;
    }

    /// <summary>
    /// 发送单条 WebSocket JSON 消息。
    /// </summary>
    /// <param name="webSocket">已经建立的下游 WebSocket 连接。</param>
    /// <param name="payload">准备发送给客户端的 JSON 文本。</param>
    /// <param name="cancellationToken">用于中断发送过程的取消令牌。</param>
    /// <returns>返回 WebSocket 发送操作的异步任务。</returns>
    private Task SendWebSocketJsonPayloadAsync(WebSocket webSocket, string payload, CancellationToken cancellationToken)
    {
        var bytes = Encoding.UTF8.GetBytes(payload);
        var context = HttpContext.RequestServices.GetService<GatewayRequestContext>();
        if (context?.Enabled == true) context.ResponseBytes += bytes.Length;
        return webSocket.SendAsync(new ArraySegment<byte>(bytes), WebSocketMessageType.Text, true, cancellationToken);
    }

    /// <summary>
    /// 向 Responses WebSocket 客户端返回统一错误消息。
    /// </summary>
    /// <param name="webSocket">已经建立的下游 WebSocket 连接。</param>
    /// <param name="statusCode">需要回传给客户端的 HTTP 语义状态码。</param>
    /// <param name="message">错误消息文本。</param>
    /// <param name="cancellationToken">用于中断发送过程的取消令牌。</param>
    /// <returns>返回 WebSocket 错误消息发送操作的异步任务。</returns>
    private Task WriteResponsesWebSocketErrorAsync(WebSocket webSocket, int statusCode, string message, CancellationToken cancellationToken)
    {
        var payload = new JsonObject
        {
            ["type"] = "error",
            ["status"] = statusCode,
            ["error"] = new JsonObject
            {
                ["type"] = "server_error",
                ["message"] = string.IsNullOrWhiteSpace(message) ? "Unknown websocket error" : message
            }
        }.ToJsonString();

        return SendWebSocketJsonPayloadAsync(webSocket, payload, cancellationToken);
    }

    /// <summary>
    /// 根据显式来源标记和 User-Agent 推断请求来源。
    /// </summary>
    /// <param name="request">当前代理入口收到的 HTTP 请求。</param>
    /// <returns>返回用于日志和追踪的请求来源标识。</returns>
    private static string ResolveRequestSource(HttpRequest request)
    {
        var explicitSource = request.Headers.TryGetValue("X-AITool-Source", out var sourceHeader)
            ? sourceHeader.ToString().Trim()
            : string.Empty;
        if (!string.IsNullOrWhiteSpace(explicitSource))
        {
            // 统一显式来源的大小写，确保写入、展示和筛选使用同一口径。
            return explicitSource.ToLowerInvariant();
        }

        var userAgent = request.Headers.UserAgent.ToString();
        if (string.IsNullOrWhiteSpace(userAgent))
        {
            return "proxy";
        }

        var normalizedUserAgent = userAgent.ToLowerInvariant();
        if (normalizedUserAgent.Contains("claude"))
        {
            return "claude-code";
        }

        if (normalizedUserAgent.Contains("codex"))
        {
            return "codex";
        }

        if (normalizedUserAgent.Contains("open-code") || normalizedUserAgent.Contains("opencode"))
        {
            return "open-code";
        }

        if (normalizedUserAgent.Contains("zcode"))
        {
            return "zcode";
        }

        if (normalizedUserAgent.Contains("deepseek-harness"))
        {
            return "deepseek-harness";
        }

        return "proxy";
    }

    /// <summary>
    /// 从一组 SSE 行中提取合并后的 data 负载。
    /// </summary>
    /// <param name="sseLines">同一个 SSE 事件块内的原始文本行。</param>
    /// <param name="payload">输出合并后的 data 负载文本。</param>
    /// <returns>如果当前事件块包含 data 行则返回 true。</returns>
    private static bool TryExtractSseDataPayload(List<string> sseLines, out string payload)
    {
        payload = string.Empty;
        if (sseLines.Count == 0)
        {
            return false;
        }

        var dataLines = new List<string>();
        foreach (var line in sseLines)
        {
            if (!line.StartsWith("data:", StringComparison.OrdinalIgnoreCase))
            {
                continue;
            }

            var data = line.Length > 5 ? line[5..] : string.Empty;
            if (data.StartsWith(' '))
            {
                data = data[1..];
            }

            dataLines.Add(data);
        }

        if (dataLines.Count == 0)
        {
            return false;
        }

        payload = string.Join("\n", dataLines);
        return true;
    }

    /// <summary>
    /// 从一组 Anthropic SSE 行中提取事件名和 data 负载。
    /// </summary>
    /// <param name="sseLines">同一个 Anthropic SSE 事件块内的原始文本行。</param>
    /// <param name="eventName">输出 event 行中的事件名称。</param>
    /// <param name="payload">输出合并后的 data 负载文本。</param>
    /// <returns>如果当前事件块包含 data 行则返回 true。</returns>
    private static bool TryExtractSseEventPayload(List<string> sseLines, out string eventName, out string payload)
    {
        eventName = string.Empty;
        payload = string.Empty;
        if (sseLines.Count == 0)
        {
            return false;
        }

        var dataLines = new List<string>();
        foreach (var line in sseLines)
        {
            if (line.StartsWith("event:", StringComparison.OrdinalIgnoreCase))
            {
                eventName = line.Length > 6 ? line[6..].Trim() : string.Empty;
                continue;
            }

            if (!line.StartsWith("data:", StringComparison.OrdinalIgnoreCase))
            {
                continue;
            }

            var data = line.Length > 5 ? line[5..] : string.Empty;
            if (data.StartsWith(' '))
            {
                data = data[1..];
            }

            dataLines.Add(data);
        }

        if (dataLines.Count == 0)
        {
            return false;
        }

        payload = string.Join("\n", dataLines);
        return true;
    }

    /// <summary>Merge cumulative Responses usage fields without confusing missing with zero.</summary>
    private sealed class ResponsesUsageAccumulator
    {
        public int? TotalInput { get; private set; }
        public int? CacheRead { get; private set; }
        public int? CacheWrite { get; private set; }
        public int? Output { get; private set; }
        public void Observe(string json)
        {
            try
            {
                using var doc = JsonDocument.Parse(json);
                var root = doc.RootElement;
                if (root.ValueKind != JsonValueKind.Object) return;
                var usage = root.TryGetProperty("usage", out var top) && top.ValueKind == JsonValueKind.Object ? top
                    : root.TryGetProperty("response", out var response) && response.ValueKind == JsonValueKind.Object
                        && response.TryGetProperty("usage", out var nested) && nested.ValueKind == JsonValueKind.Object ? nested : default;
                if (usage.ValueKind != JsonValueKind.Object) return;
                static int? Read(JsonElement obj, string name) => obj.TryGetProperty(name, out var value)
                    && value.ValueKind == JsonValueKind.Number && value.TryGetInt32(out var count) && count >= 0 ? count : null;
                TotalInput = Read(usage, "input_tokens") ?? Read(usage, "prompt_tokens") ?? TotalInput;
                Output = Read(usage, "output_tokens") ?? Read(usage, "completion_tokens") ?? Output;
                var details = usage.TryGetProperty("input_tokens_details", out var input) && input.ValueKind == JsonValueKind.Object ? input
                    : usage.TryGetProperty("prompt_tokens_details", out var prompt) && prompt.ValueKind == JsonValueKind.Object ? prompt : default;
                if (details.ValueKind == JsonValueKind.Object)
                {
                    CacheRead = Read(details, "cached_tokens") ?? CacheRead;
                    CacheWrite = Read(details, "cached_creation_tokens") ?? Read(details, "cache_write_tokens") ?? CacheWrite;
                }
            }
            catch (JsonException) { }
        }
    }

    /// <summary>
    /// 从 Anthropic 用量对象中刷新当前转换状态的 token 统计。
    /// </summary>
    /// <param name="usage">Anthropic 响应事件中的 usage JSON 对象。</param>
    /// <param name="state">正在转换为 OpenAI SSE 的流式状态对象。</param>
    private static void UpdateAnthropicUsageFromElement(JsonElement usage, AnthropicToOpenAiStreamState state)
    {
        // Anthropic 输入、缓存读取和缓存创建是独立的累计分桶。
        if (usage.TryGetProperty("input_tokens", out var inputTokens) && inputTokens.ValueKind == JsonValueKind.Number)
        {
            state.InputTokens = inputTokens.GetInt32();
        }

        if (usage.TryGetProperty("cache_read_input_tokens", out var cachedTokens) && cachedTokens.ValueKind == JsonValueKind.Number)
        {
            state.CachedTokens = cachedTokens.GetInt32();
        }

        if (usage.TryGetProperty("cache_creation_input_tokens", out var cacheCreationTokens) && cacheCreationTokens.ValueKind == JsonValueKind.Number)
        {
            state.CacheCreationTokens = cacheCreationTokens.GetInt32();
        }

        if (usage.TryGetProperty("output_tokens", out var outputTokens) && outputTokens.ValueKind == JsonValueKind.Number)
        {
            state.OutputTokens = outputTokens.GetInt32();
        }


    }

    /// <summary>
    /// 构造一个只包含 delta 内容的 OpenAI SSE 块。
    /// </summary>
    /// <param name="modelName">客户端请求使用的模型名称。</param>
    /// <param name="deltaObject">需要写入 choices.delta 的 JSON 对象。</param>
    /// <returns>返回完整的 OpenAI SSE data 块文本。</returns>
    private static string BuildOpenAiDeltaChunk(string modelName, JsonObject deltaObject)
    {
        return BuildOpenAiChunkCore(modelName, deltaObject, null, null);
    }

    /// <summary>
    /// 构造一个包含 tool_calls 增量内容的 OpenAI SSE 块。
    /// </summary>
    /// <param name="modelName">客户端请求使用的模型名称。</param>
    /// <param name="toolCalls">需要写入 choices.delta.tool_calls 的工具调用数组。</param>
    /// <returns>返回完整的 OpenAI SSE data 块文本。</returns>
    private static string BuildOpenAiToolCallChunk(string modelName, JsonArray toolCalls)
    {
        return BuildOpenAiChunkCore(modelName, new JsonObject
        {
            ["tool_calls"] = toolCalls
        }, null, null);
    }

    /// <summary>
    /// 构造带有结束原因和用量统计的 OpenAI 收尾 SSE 块。
    /// </summary>
    /// <param name="modelName">客户端请求使用的模型名称。</param>
    /// <param name="finishReason">OpenAI choices.finish_reason 字段值。</param>
    /// <param name="inputTokens">本次请求累计输入 token 数。</param>
    /// <param name="cachedTokens">本次请求缓存命中的输入 token 数。</param>
    /// <param name="cacheCreationTokens">本次请求新建缓存消耗的输入 token 数。</param>
    /// <param name="outputTokens">本次请求累计输出 token 数。</param>
    /// <returns>返回带 usage 的 OpenAI SSE 收尾 data 块文本。</returns>
    private static string BuildOpenAiFinishChunk(
        string modelName,
        string finishReason,
        int inputTokens,
        int cachedTokens,
        int cacheCreationTokens,
        int outputTokens)
    {
        return BuildOpenAiChunkCore(
            modelName,
            new JsonObject(),
            finishReason,
            new JsonObject
            {
                ["prompt_tokens"] = inputTokens,
                ["prompt_tokens_details"] = new JsonObject
                {
                    ["cached_tokens"] = cachedTokens,
                    ["cached_creation_tokens"] = cacheCreationTokens
                },
                ["completion_tokens"] = outputTokens,
                ["total_tokens"] = inputTokens + outputTokens
            });
    }

    /// <summary>
    /// 按 OpenAI chat.completion.chunk 结构拼装通用 SSE 负载。
    /// </summary>
    /// <param name="modelName">客户端请求使用的模型名称。</param>
    /// <param name="deltaObject">需要写入 choices.delta 的 JSON 对象。</param>
    /// <param name="finishReason">可选的 OpenAI choices.finish_reason 字段值。</param>
    /// <param name="usage">可选的 OpenAI usage JSON 对象。</param>
    /// <returns>返回完整的 OpenAI SSE data 块文本。</returns>
    private static string BuildOpenAiChunkCore(string modelName, JsonObject deltaObject, string? finishReason, JsonObject? usage)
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
    /// 将 Anthropic 的停止原因映射成 OpenAI 的 finish_reason。
    /// </summary>
    /// <param name="stopReason">Anthropic message_delta.stop_reason 字段值。</param>
    /// <returns>返回 OpenAI 兼容的 finish_reason 字段值。</returns>
    private static string MapAnthropicStopReason(string? stopReason)
    {
        return stopReason?.ToLowerInvariant() switch
        {
            "max_tokens" => "length",
            "tool_use" => "tool_calls",
            "stop_sequence" => "stop",
            "refusal" => "content_filter",
            _ => "stop"
        };
    }

    /// <summary>
    /// 在开发者追踪开启时创建一次请求级追踪记录。
    /// </summary>
    private Guid? TryCreateDeveloperTrace(CachedProxyRuntimeSettings runtimeSettings, string requestSource, string protocolType, string modelName, string requestBody)
    {
        if (!runtimeSettings.DeveloperFeaturesEnabled || !runtimeSettings.DeveloperTraceEnabled)
        {
            return null;
        }

        return _traceStore.AddRequest(new DeveloperInvocationTraceRequest
        {
            RequestId = Guid.NewGuid(),
            Source = requestSource,
            UserAgent = Request.Headers.UserAgent.ToString(),
            ClientIp = HttpContext.Connection.RemoteIpAddress?.ToString() ?? string.Empty,
            ProtocolType = protocolType,
            RequestPath = Request.Path,
            RequestModel = modelName,
            RequestBody = DeveloperInvocationTraceStore.FormatBody(requestBody),
            RequestHeaders = DeveloperInvocationTraceStore.CaptureHeaders(Request.Headers)
        });
    }

    /// <summary>
    /// 安全地创建开发者追踪，避免追踪失败影响正常代理。
    /// </summary>
    private Guid? TryCreateDeveloperTraceSafely(CachedProxyRuntimeSettings runtimeSettings, string requestSource, string protocolType, string modelName, string requestBody)
    {
        try
        {
            return TryCreateDeveloperTrace(runtimeSettings, requestSource, protocolType, modelName, requestBody);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex,
                "创建开发者调用追踪失败，但请求继续转发。Protocol={Protocol}, RequestModel={RequestModel}",
                protocolType,
                modelName);
            return null;
        }
    }

    /// <summary>
    /// 为当前追踪追加一次路由尝试记录。
    /// </summary>
    /// <param name="traceId">调用追踪 Id（未启用追踪时为 null）。</param>
    /// <param name="route">本次尝试命中的路由目标。</param>
    /// <param name="actualProtocolType">实际发给上游的协议类型（可能因桥接与入口不同）。</param>
    /// <param name="preparedRequestBody">转换后实际发给上游的请求体，用于在调用追踪页排查上游参数错误。</param>
    /// <param name="preparedRequestHeaders">重写/模拟后实际发给上游的请求头。</param>
    private Guid AddDeveloperTraceAttempt(
        Guid? traceId,
        CachedProxyRouteTarget route,
        string actualProtocolType,
        string preparedRequestBody,
        IReadOnlyDictionary<string, string>? preparedRequestHeaders = null)
    {
        if (!traceId.HasValue)
        {
            return Guid.Empty;
        }

        return _traceStore.AddAttempt(traceId.Value, new DeveloperInvocationAttempt
        {
            AttemptedModel = route.UpstreamModelName,
            UpstreamProtocolType = actualProtocolType,
            ForwardingMode = ResolveForwardingMode("OpenAI", actualProtocolType),
            TargetSiteId = route.SiteId,
            TargetSiteName = route.SiteName,
            SourceRouteEntryId = route.SourceRouteEntryId,
            SourceRouteEntryName = route.SourceRouteEntryName,
            SourcePoolId = route.SourcePoolId,
            FallbackGroupId = route.FallbackGroupId,
            PreparedRequestBody = preparedRequestBody,
            PreparedRequestHeaders = preparedRequestHeaders
        });
    }

    /// <summary>
    /// 安全地记录一次路由尝试，避免追踪异常中断主流程。
    /// </summary>
    private Guid AddDeveloperTraceAttemptSafely(
        Guid? traceId,
        CachedProxyRouteTarget route,
        string actualProtocolType,
        string preparedRequestBody,
        IReadOnlyDictionary<string, string>? preparedRequestHeaders = null)
    {
        try
        {
            return AddDeveloperTraceAttempt(traceId, route, actualProtocolType, preparedRequestBody, preparedRequestHeaders);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex,
                "创建开发者调用追踪尝试失败，但请求继续转发。RequestModel={RequestModel}, AttemptedModel={AttemptedModel}",
                route.ExternalModelName,
                route.UpstreamModelName);
            return Guid.Empty;
        }
    }

    /// <summary>
    /// 根据客户端协议和上游协议判断当前是直连还是兼容转发。
    /// </summary>
    private static string ResolveForwardingMode(string clientProtocolType, string upstreamProtocolType)
    {
        return string.Equals(clientProtocolType, upstreamProtocolType, StringComparison.OrdinalIgnoreCase)
            ? "direct"
            : "bridge";
    }

    /// <summary>
    /// 从代理请求体中提取思考等级，兼容不同客户端协议的字段命名。
    /// </summary>
    private static string ResolveReasoningEffort(JsonElement rootElement)
    {
        if (TryGetNormalizedString(rootElement, "reasoning_effort", out var directEffort))
        {
            return directEffort;
        }

        if (TryGetNormalizedString(rootElement, "effort", out var effort))
        {
            return effort;
        }

        if (rootElement.TryGetProperty("reasoning", out var reasoningElement) &&
            reasoningElement.ValueKind == JsonValueKind.Object &&
            TryGetNormalizedString(reasoningElement, "effort", out var nestedEffort))
        {
            return nestedEffort;
        }

        if (rootElement.TryGetProperty("output_config", out var outputConfigElement) &&
            outputConfigElement.ValueKind == JsonValueKind.Object &&
            TryGetNormalizedString(outputConfigElement, "effort", out var outputConfigEffort))
        {
            return outputConfigEffort;
        }

        if (rootElement.TryGetProperty("thinking", out var thinkingElement) &&
            thinkingElement.ValueKind == JsonValueKind.Object &&
            thinkingElement.TryGetProperty("budget_tokens", out var budgetTokensElement) &&
            budgetTokensElement.TryGetInt32(out var budgetTokens))
        {
            return budgetTokens switch
            {
                <= 1280 => "low",
                <= 2048 => "medium",
                _ => "high"
            };
        }

        return string.Empty;
    }

    /// <summary>
    /// 读取并规范化请求体中的字符串字段。
    /// </summary>
    private static bool TryGetNormalizedString(JsonElement rootElement, string propertyName, out string value)
    {
        value = string.Empty;
        if (!rootElement.TryGetProperty(propertyName, out var propertyElement) || propertyElement.ValueKind != JsonValueKind.String)
        {
            return false;
        }

        var rawValue = propertyElement.GetString()?.Trim().ToLowerInvariant();
        if (string.IsNullOrWhiteSpace(rawValue))
        {
            return false;
        }

        value = rawValue;
        return true;
    }

    /// <summary>
    /// 安全地写入用量日志，记录失败时不影响响应返回。
    /// </summary>
    private async Task SafeLogUsageAsync(UsageLogEntry entry, CancellationToken cancellationToken)
    {
        try
        {
            var context = HttpContext.RequestServices.GetService<GatewayRequestContext>();
            var pricing = HttpContext.RequestServices.GetService<AITool.Application.Pricing.IModelPricingService>();
            if (context is not null && pricing is not null)
            {
                try { context.Record(entry, pricing); }
                catch (Exception ex) { _logger.LogWarning(ex, "增强统计记录失败，继续写入原有使用日志"); }
            }
            await _usageLogService.LogAsync(entry, cancellationToken);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex,
                "记录使用日志失败，但请求继续返回。Protocol={Protocol}, RequestModel={RequestModel}, AttemptedModel={AttemptedModel}",
                entry.ProtocolType,
                entry.RequestModel,
                entry.AttemptedModel);
        }
    }

    /// <summary>
    /// 统一记录代理请求诊断信息（失败自动落盘独立复现文件与 error.log，成功采样对比样本）。
    /// </summary>
    private void SafeRecordProxyDiagnostic(
        string clientProtocol,
        string requestSource,
        string modelName,
        CachedProxyRouteTarget route,
        string actualProtocolType,
        string rawRequestBody,
        string preparedRequestBody,
        ProxyForwardResult result,
        Guid requestId,
        Guid? traceId)
    {
        try
        {
            var forwardingMode = ResolveForwardingMode(clientProtocol, actualProtocolType);
            var context = new ProxyDiagnosticContext
            {
                RequestId = requestId,
                TraceId = traceId,
                ClientProtocol = clientProtocol,
                RequestSource = requestSource,
                ClientIp = HttpContext.Connection.RemoteIpAddress?.ToString() ?? string.Empty,
                UserAgent = Request.Headers.UserAgent.ToString(),
                RequestPath = Request.Path,
                RouteName = modelName,
                TargetSiteId = route.SiteId,
                TargetSiteName = route.SiteName,
                TargetBaseUrl = route.BaseUrl,
                RequestModel = modelName,
                AttemptedModel = route.UpstreamModelName,
                UpstreamProtocol = actualProtocolType,
                ForwardingMode = forwardingMode,
                ClientHeaders = ProxyDiagnosticContext.SnapshotHeaders(Request.Headers),
                RawClientRequestBody = rawRequestBody,
                PreparedRequestBody = preparedRequestBody,
                Result = result
            };

            _diagnosticService.RecordDiagnostic(context);

            SafeWriteConsoleProxyLog(
                clientProtocol,
                requestSource,
                modelName,
                actualProtocolType,
                preparedRequestBody,
                result,
                rawRequestBody.Length,
                route.SiteName,
                forwardingMode);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex, "执行代理请求诊断记录异常: Route={Route}, Site={Site}", modelName, route.SiteName);
        }
    }

    /// <summary>
    /// 安全地读取路由熔断状态。
    /// 参数为熔断身份键（多 Key 展开后用合成键，区分同一路由的不同 Key）。
    /// </summary>
    private bool IsRouteBlockedSafely(Guid circuitKey)
    {
        try
        {
            return _circuitStore.IsBlocked(circuitKey);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex,
                "读取熔断状态失败，按未熔断继续转发。CircuitKey={CircuitKey}",
                circuitKey);
            return false;
        }
    }

    /// <summary>
    /// 安全地标记路由调用成功。
    /// 参数为熔断身份键（多 Key 展开后用合成键，区分同一路由的不同 Key）。
    /// </summary>
    private void SafeSucceedRoute(Guid circuitKey)
    {
        try
        {
            _circuitStore.Succeed(circuitKey);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex,
                "更新路由成功状态失败，但请求继续返回。CircuitKey={CircuitKey}",
                circuitKey);
        }
    }

    /// <summary>
    /// 安全地累计路由失败状态。
    /// 参数为熔断身份键（站点+Key+模型维度）；meta 携带站点/模型归属，供面板在候选移除后展示。
    /// </summary>
    private void SafeBlockRoute(Guid circuitKey, CircuitRouteMeta? meta = null)
    {
        try
        {
            _circuitStore.Block(circuitKey, meta);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex,
                "更新路由失败状态失败，但继续尝试后续路由。CircuitKey={CircuitKey}",
                circuitKey);
        }
    }

    /// <summary>
    /// 按策略记录上游失败：分级冷却开启时按失败类型休息（配额→重置点、限流→Retry-After），
    /// 关闭时与直接累计熔断计数完全一致。仅用于「有上游响应状态码」的失败；
    /// 本地错误（协议转换失败等）仍走 <see cref="SafeBlockRoute"/>。
    /// </summary>
    private async Task RecordRouteFailureByPolicyAsync(
        CachedProxyRouteTarget route,
        AITool.Application.Proxy.ProxyForwardResult result,
        CachedProxyRuntimeSettings runtimeSettings)
    {
        try
        {
            await _routeCandidatePolicy.RecordRouteFailureAsync(
                route,
                result.StatusCode,
                result.ResponseBody ?? result.ErrorMessage,
                result.RetryAfterSeconds,
                runtimeSettings.TieredRouteCooldownEnabled,
                new CircuitRouteMeta(route.SiteName, route.SiteModelName),
                CancellationToken.None);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex,
                "按策略记录路由失败状态异常，回退到普通熔断计数。CircuitKey={CircuitKey}",
                route.CircuitKey);
            SafeBlockRoute(route.CircuitKey, new CircuitRouteMeta(route.SiteName, route.SiteModelName));
        }
    }

    /// <summary>
    /// 候选预排序（会话亲和优先，其次配额感知排序）；两个开关都关闭时原样返回，不产生任何开销。
    /// </summary>
    private async Task<System.Collections.Generic.IReadOnlyList<CachedProxyRouteTarget>> PreorderRoutesByPolicyAsync(
        System.Collections.Generic.IReadOnlyList<CachedProxyRouteTarget> routes,
        CachedProxyRuntimeSettings runtimeSettings,
        string? conversationKey,
        CancellationToken cancellationToken)
    {
        if (!runtimeSettings.SessionAffinityEnabled && !runtimeSettings.RouteQuotaOrderingEnabled)
        {
            return routes;
        }

        try
        {
            return await _routeCandidatePolicy.PreorderCandidatesAsync(
                routes, runtimeSettings.RouteQuotaOrderingEnabled, conversationKey, cancellationToken);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex, "候选预排序失败，保持原有顺序");
            return routes;
        }
    }

    /// <summary>
    /// 解析会话指纹（仅会话亲和开启时调用；失败返回 null 不影响请求）。
    /// </summary>
    private static string? ResolveConversationKeySafely(
        CachedProxyRuntimeSettings runtimeSettings,
        Microsoft.AspNetCore.Http.HttpRequest request,
        string? modelName,
        string? requestBody)
    {
        if (!runtimeSettings.SessionAffinityEnabled)
        {
            return null;
        }

        return SessionAffinityService.TryResolveConversationKey(request, modelName, requestBody);
    }

    /// <summary>
    /// 记录会话亲和的成功应答候选（会话键为空时无操作）。
    /// </summary>
    private void RecordSessionAffinitySafely(string? conversationKey, Guid circuitKey)
    {
        if (string.IsNullOrWhiteSpace(conversationKey))
        {
            return;
        }

        try
        {
            _sessionAffinity.RecordSuccess(conversationKey, circuitKey);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex, "记录会话亲和失败，不影响请求");
        }
    }

    /// <summary>
    /// 流式失败回退终结时，把上游错误以非流式形式写回客户端（仅当响应尚未开始时可写）。
    /// </summary>
    private IActionResult WriteStreamFallbackError(AITool.Application.Proxy.ProxyForwardResult result)
    {
        if (!Response.HasStarted)
        {
            var statusCode = result.StatusCode > 0 ? result.StatusCode : 502;
            return StatusCode(statusCode, result.ErrorMessage ?? result.ResponseBody ?? "upstream error");
        }

        return new EmptyResult();
    }

    /// <summary>
    /// 已开始写流的 SSE 连接补发终止符（如引用守卫在流中拒绝输出后），
    /// 避免客户端等待超时；写入失败（客户端已断开）只吞异常。
    /// </summary>
    private async Task TryWriteReferenceFailureAsync(AITool.Application.Proxy.UpstreamReferenceException error, bool responses, CancellationToken cancellationToken)
    {
        var payload = responses
            ? System.Text.Json.JsonSerializer.Serialize(new { type = "response.failed", response = new { status = "failed", error = new { code = error.Code, message = error.Message } } })
            : System.Text.Json.JsonSerializer.Serialize(new { error = new { code = error.Code, message = error.Message, type = "upstream_reference_error" } });
        var text = (responses ? "event: response.failed\n" : "") + "data: " + payload + "\n\n";
        await Response.TryWriteTerminatorAsync(text, cancellationToken);
    }
    /// <summary>
    /// 按运行时设置创建 SSE 首包蓄流器（StreamHeadBufferEnabled 关闭时返回 null，行为与原先完全一致）。
    /// </summary>
    private async Task<AITool.Application.Proxy.SseHeadBuffer?> TryCreateSseHeadBufferAsync(CancellationToken cancellationToken)
    {
        try
        {
            var settings = await _metadataCache.GetRuntimeSettingsAsync(cancellationToken);
            var extended = HttpContext.RequestServices.GetService<GatewayEnhancementSettings>()?.Current.ExtendedHeadBufferEnabled == true;
            return settings.StreamHeadBufferEnabled || extended ? new AITool.Application.Proxy.SseHeadBuffer(extended) : null;
        }
        catch (Exception ex)
        {
            _logger.LogError(ex, "读取流式首包蓄流设置失败，按关闭处理");
            return null;
        }
    }

    /// <summary>
    /// 安全地补全一次开发者追踪尝试记录。
    /// </summary>
    private void SafeCompleteDeveloperTraceAttempt(Guid? traceId, Guid traceAttemptId, DeveloperInvocationResult result)
    {
        try
        {
            CompleteDeveloperTraceAttempt(traceId, traceAttemptId, result);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex,
                "完成开发者调用追踪失败，但请求继续返回。TraceId={TraceId}, AttemptId={AttemptId}",
                traceId,
                traceAttemptId);
        }
    }

    /// <summary>
    /// 安全地记录失败的代理请求明细。
    /// </summary>
    private void SafeLogFailedProxyAttempt(
        string requestSource,
        string modelName,
        CachedProxyRouteTarget route,
        string actualProtocolType,
        string preparedRequestBody,
        ProxyForwardResult result)
    {
        try
        {
            LogFailedProxyAttempt(requestSource, modelName, route, actualProtocolType, preparedRequestBody, result);
        }
        catch (Exception ex)
        {
            _logger.LogError(ex,
                "记录失败代理日志失败，但继续后续流程。RequestModel={RequestModel}, AttemptedModel={AttemptedModel}",
                modelName,
                route.UpstreamModelName);
        }
    }

    /// <summary>
    /// 安全地输出控制台代理摘要日志。
    /// </summary>
    private void SafeWriteConsoleProxyLog(
        string clientProtocol,
        string requestSource,
        string modelName,
        string actualProtocolType,
        string preparedRequestBody,
        ProxyForwardResult result,
        int requestBodyLength,
        string? siteName = null,
        string? forwardingMode = null)
    {
        // 只有异常（失败/中断）才输出到控制台，正常请求不再刷屏
        if (result.Success && !result.IsStreamInterrupted) return;

        try
        {
            Console.WriteLine(ConsoleProxyLogFormatter.BuildSummary(
                clientProtocol,
                requestSource,
                modelName,
                actualProtocolType,
                result.StatusCode,
                result.Success,
                result.IsStreaming,
                result.IsStreamInterrupted,
                result.TotalDurationMs,
                requestBodyLength,
                result.ResponseBody?.Length ?? 0,
                siteName,
                forwardingMode));
        }
        catch
        {
        }
    }

    /// <summary>
    /// 将一次路由尝试的结果写回开发者追踪。
    /// </summary>
    private void CompleteDeveloperTraceAttempt(Guid? traceId, Guid traceAttemptId, DeveloperInvocationResult result)
    {
        if (!traceId.HasValue || traceAttemptId == Guid.Empty)
        {
            return;
        }

        _traceStore.CompleteAttempt(traceId.Value, traceAttemptId, result);
    }

    /// <summary>
    /// 输出一次失败代理尝试的完整上下文日志。
    /// </summary>
    private void LogFailedProxyAttempt(
        string requestSource,
        string modelName,
        CachedProxyRouteTarget route,
        string actualProtocolType,
        string preparedRequestBody,
        ProxyForwardResult result)
    {
        _logger.LogError(
            "代理请求失败\nSource={Source}\nClientProtocol={ClientProtocol}\nUpstreamProtocol={UpstreamProtocol}\nRequestModel={RequestModel}\nAttemptedModel={AttemptedModel}\nSiteName={SiteName}\nBaseUrl={BaseUrl}\nStatusCode={StatusCode}\nIsStreaming={IsStreaming}\nIsStreamInterrupted={IsStreamInterrupted}\nErrorMessage={ErrorMessage}\nRequestBody={RequestBody}\nResponseBody={ResponseBody}",
            requestSource,
            "OpenAI",
            actualProtocolType,
            modelName,
            route.UpstreamModelName,
            route.SiteName,
            route.BaseUrl,
            result.StatusCode,
            result.IsStreaming,
            result.IsStreamInterrupted,
            result.ErrorMessage ?? string.Empty,
            HttpLogFormatter.FormatBody(preparedRequestBody),
            HttpLogFormatter.FormatBody(result.ResponseBody));
    }
}
