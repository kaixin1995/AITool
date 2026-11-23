using System.IO.Compression;
using System.Net;
using System.Net.Http.Headers;
using System.Text.Json;
using AITool.Application.Proxy;
using AITool.Domain.Sites;
using AITool.Infrastructure.Proxy;

namespace AITool.Infrastructure.Google;

/// <summary>
/// Antigravity 上游发送边界：为转发与 OAuth 探测统一应用客户端特征头。
/// 默认解析 CLI（agy）人格档案——对齐 2026-11-21 官方 CLI 抓包；Desktop 档案仍可显式选择。
/// </summary>
public sealed class AntigravityDesktopHeaders(IHeaderProfileCatalogService? catalog = null)
{
    private static readonly HashSet<string> ReservedHeaders = new(StringComparer.OrdinalIgnoreCase)
    {
        "Authorization", "Proxy-Authorization", "X-Api-Key", "Cookie", "Host", "Content-Length", "Transfer-Encoding",
        "Connection", "Keep-Alive", "Upgrade", "TE", "Trailer", "X-Sidecar-Token", "X-Codeium-Csrf-Token"
    };

    public async Task<Dictionary<string, string>> ResolveAsync(CancellationToken ct = default)
    {
        var defaults = ClientEmulationEngine.AntigravityCliHeaders();
        if (catalog is null) return defaults;
        var profile = await catalog.GetByKeyAsync(ClientEmulationConstants.Antigravity, ct);
        if (profile is not { IsEnabled: true } || string.IsNullOrWhiteSpace(profile.HeadersJson)) return defaults;
        try
        {
            var custom = JsonSerializer.Deserialize<Dictionary<string, string>>(profile.HeadersJson);
            if (custom is null) return defaults;
            var headers = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
            foreach (var (key, value) in custom)
                if (!ReservedHeaders.Contains(key)) headers[key] = ClientEmulationEngine.EvaluatePlaceholders(value);
            if (!headers.TryGetValue("User-Agent", out var userAgent) || string.IsNullOrWhiteSpace(userAgent))
                headers["User-Agent"] = defaults["User-Agent"];
            if (!headers.TryGetValue("Content-Type", out var type) || !MediaTypeHeaderValue.TryParse(type, out _))
                headers["Content-Type"] = defaults["Content-Type"];
            return headers;
        }
        catch (JsonException) { return defaults; }
    }

    /// <summary>Shared send boundary for proxy forwarding and the admin chat streaming transport.</summary>
    public async Task<bool> ApplyForwardAsync(HttpRequestMessage request, IReadOnlyDictionary<string, string> headers,
        bool googleAccount, string apiKey, CancellationToken ct = default)
    {
        if (!googleAccount) return ConfigureCliRequest(request, headers);
        RemoveLegacyHeaders(request);
        request.Headers.Authorization = string.IsNullOrEmpty(apiKey) ? null : new AuthenticationHeaderValue("Bearer", apiKey);
        await ApplyAsync(request, ct);
        return true;
    }

    internal static void RemoveLegacyHeaders(HttpRequestMessage request)
    {
        foreach (var key in request.Headers.Select(h => h.Key).ToArray())
            if (ReservedHeaders.Contains(key)) request.Headers.Remove(key);
        request.Headers.Remove("requestId");
        request.Headers.Remove("requestType");
        request.Headers.Remove("x-goog-api-client");
    }

    public async Task ApplyAsync(HttpRequestMessage request, CancellationToken ct = default)
    {
        // 头顺序对齐官方 CLI 抓包（Host→User-Agent→(Transfer-Encoding)→Authorization→Content-Type→Accept-Encoding）。
        // Host/TE/Content-Length 由 HTTP 栈控制；这里对可控请求头按抓包顺序重排：UA 最前、Authorization 次之、
        // Accept-Encoding 收尾（Content-Type 是内容头，由 HTTP 栈在请求头之后写出，无法穿插，为已知残余差异）。
        var authorization = request.Headers.Authorization;
        request.Headers.Authorization = null;
        request.Headers.Remove("User-Agent");
        request.Headers.Remove("Accept-Encoding");
        var resolved = await ResolveAsync(ct);
        string? acceptEncoding = null;
        foreach (var (key, value) in resolved)
        {
            if (key.Any(char.IsControl) || value.Any(c => c is '\r' or '\n' or '\0'))
                throw new InvalidOperationException("A client header contains prohibited control characters.");
            if (key.Equals("Content-Type", StringComparison.OrdinalIgnoreCase))
            {
                if (request.Content is not null && MediaTypeHeaderValue.TryParse(value, out var contentType))
                    request.Content.Headers.ContentType = contentType;
                continue;
            }
            // This client supports gzip, not arbitrary editable encodings such as br/zstd.
            if (key.Equals("Accept-Encoding", StringComparison.OrdinalIgnoreCase))
            {
                if (value.Split(',').Any(v => v.Trim().Equals("gzip", StringComparison.OrdinalIgnoreCase)))
                    acceptEncoding = "gzip";
                continue;
            }
            request.Headers.Remove(key);
            request.Headers.TryAddWithoutValidation(key, value);
        }

        if (authorization is not null)
        {
            request.Headers.Authorization = authorization;
        }
        if (acceptEncoding is not null)
        {
            request.Headers.TryAddWithoutValidation("Accept-Encoding", acceptEncoding);
        }
    }

    /// <summary>CLI sites retain their selected profile; only normalize supported compression/content headers.</summary>
    internal static bool ConfigureCliRequest(HttpRequestMessage request, IReadOnlyDictionary<string, string> headers)
    {
        if (!request.Headers.TryGetValues("User-Agent", out var agents)
            || !agents.Any(x => x.TrimStart().StartsWith("antigravity/cli/", StringComparison.OrdinalIgnoreCase))) return false;
        var acceptsGzip = request.Headers.TryGetValues("Accept-Encoding", out var encodings)
            && encodings.SelectMany(x => x.Split(',')).Any(x => x.Trim().Equals("gzip", StringComparison.OrdinalIgnoreCase));
        request.Headers.Remove("Accept-Encoding");
        if (acceptsGzip) request.Headers.TryAddWithoutValidation("Accept-Encoding", "gzip");
        var type = headers.FirstOrDefault(x => x.Key.Equals("Content-Type", StringComparison.OrdinalIgnoreCase)).Value;
        if (request.Content is not null && MediaTypeHeaderValue.TryParse(type, out var contentType))
            request.Content.Headers.ContentType = contentType;
        return true;
    }

    /// <summary>Decode only Google responses; preserve streaming and content/transport lease ownership.</summary>
    public static HttpResponseMessage DecodeResponse(HttpResponseMessage response)
    {
        if (response.Content.Headers.ContentEncoding.Count == 1
            && response.Content.Headers.ContentEncoding.Single().Equals("gzip", StringComparison.OrdinalIgnoreCase))
            response.Content = new GzipContent(response.Content);
        return response;
    }

    private sealed class GzipContent : HttpContent
    {
        private readonly HttpContent _inner;
        public GzipContent(HttpContent inner)
        {
            _inner = inner;
            foreach (var header in inner.Headers)
                if (!header.Key.Equals("Content-Encoding", StringComparison.OrdinalIgnoreCase)
                    && !header.Key.Equals("Content-Length", StringComparison.OrdinalIgnoreCase))
                    Headers.TryAddWithoutValidation(header.Key, header.Value);
        }
        protected override bool TryComputeLength(out long length) { length = 0; return false; }
        protected override Task<Stream> CreateContentReadStreamAsync() => CreateContentReadStreamAsync(CancellationToken.None);
        protected override async Task<Stream> CreateContentReadStreamAsync(CancellationToken ct) =>
            new GZipStream(await _inner.ReadAsStreamAsync(ct), CompressionMode.Decompress);
        protected override Task SerializeToStreamAsync(Stream stream, TransportContext? context) =>
            SerializeToStreamAsync(stream, context, CancellationToken.None);
        protected override async Task SerializeToStreamAsync(Stream stream, TransportContext? context, CancellationToken ct)
        {
            using var decoded = await CreateContentReadStreamAsync(ct);
            await decoded.CopyToAsync(stream, ct);
        }
        protected override void Dispose(bool disposing)
        {
            try { if (disposing) _inner.Dispose(); }
            finally { base.Dispose(disposing); }
        }
    }
}
