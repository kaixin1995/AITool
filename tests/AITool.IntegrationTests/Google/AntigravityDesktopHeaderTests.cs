using System.Net;
using System.Text;
using System.Text.Json;
using AITool.Application.Google;
using AITool.Application.Networking;
using AITool.Application.Proxy;
using AITool.Domain.Sites;
using AITool.Infrastructure.Google;
using AITool.Infrastructure.Proxy;
using AITool.Web.Services;
using Microsoft.Extensions.Logging.Abstractions;

namespace AITool.IntegrationTests.Google;

public sealed class AntigravityDesktopHeaderTests
{
    [Theory]
    [InlineData("models")]
    [InlineData("profile")]
    [InlineData("forward")]
    [InlineData("stream")]
    [InlineData("gzip-models")]
    [InlineData("gzip-profile")]
    [InlineData("gzip-forward")]
    [InlineData("gzip-stream")]
    public async Task All_operations_read_live_desktop_profile_and_keep_account_token(string operation)
    {
        var catalog = new MutableDesktopCatalog();
        var handler = new RecordingHandler { Gzip = operation.StartsWith("gzip-") };
        operation = operation.Replace("gzip-", "");
        using var http = new HttpClient(handler);
        var models = new GoogleModelFetcher(http, catalog);
        var oauth = new GoogleOAuthClient(http, catalog);
        var forward = new ProxyForwardService(http, NullLogger<ProxyForwardService>.Instance,
            networkPolicyResolver: new DirectPolicy(), credentialResolver: new AccountCredential(), headerProfiles: catalog);
        var request = new ProxyForwardRequest
        {
            ManagedSource = "Google", TargetApiKey = "live-account-token", TargetBaseUrl = "https://daily-cloudcode-pa.googleapis.com",
            TargetPath = "v1internal:generateContent", ProtocolType = "Gemini",
            RequestBody = "{}", RequestTimeoutSeconds = 10,
            ForwardHeaders = new(StringComparer.OrdinalIgnoreCase)
            {
                ["User-Agent"] = "antigravity/cli/legacy", ["Authorization"] = "Bearer stale",
                ["requestType"] = "agent", ["requestId"] = "legacy", ["x-goog-api-client"] = "legacy"
            }
        };
        async Task Send()
        {
            switch (operation)
            {
                case "models": await models.FetchAsync("Antigravity", "live-account-token", default); break;
                case "profile": await oauth.LoadCodeAssistProfileAsync("Antigravity", "live-account-token", default); break;
                case "stream":
                    request.TargetPath = "v1internal:streamGenerateContent?alt=sse";
                    handler.Streaming = true;
                    var streamed = await forward.ForwardStreamingAsync(request, (_, _) => Task.CompletedTask, default);
                    Assert.True(streamed.Success, streamed.ErrorMessage);
                    break;
                default:
                    var result = await forward.ForwardAsync(request, default);
                    Assert.True(result.Success, result.ErrorMessage);
                    break;
            }
        }
        await Send();
        AssertCaptured(handler.Last!, "antigravity/hub/2.34.0 (aidev_client; os_type=windows; arch=amd64; cl=1026637980)");
        catalog.SetHeaders(new() { ["user-agent"] = "antigravity/hub/2.35.0 (aidev_client; cl=1026637980)", ["Accept-Encoding"] = "gzip", ["X-Test-Live"] = "${guid}" });
        await Send();
        AssertCaptured(handler.Last!, "antigravity/hub/2.35.0 (aidev_client; cl=1026637980)");
        Assert.True(Guid.TryParse(handler.Last!.Headers["X-Test-Live"], out _));
        catalog.SetHeaders(new() { ["User-Agent"] = "antigravity/hub/2.36.0" });
        await Send();
        Assert.Equal("antigravity/hub/2.36.0", handler.Last!.Headers["User-Agent"]);
        Assert.False(handler.Last.Headers.ContainsKey("X-Test-Live"));
        Assert.False(handler.Last.Headers.ContainsKey("Accept-Encoding"));
        Assert.Equal("application/json", handler.Last.ContentType);
        Assert.Equal("Bearer live-account-token", handler.Last.Headers["Authorization"]);
    }

    [Fact]
    public async Task Forward_401_retry_reloads_profile_and_uses_rotated_account_token()
    {
        var catalog = new MutableDesktopCatalog();
        var handler = new RecordingHandler();
        using var http = new HttpClient(handler);
        var service = new ProxyForwardService(http, NullLogger<ProxyForwardService>.Instance,
            networkPolicyResolver: new DirectPolicy(), credentialResolver: new AccountCredential(), headerProfiles: catalog);
        handler.UnauthorizedOnce = true;
        var request = new ProxyForwardRequest
        {
            ManagedSource = "Google", TargetApiKey = "live-account-token", TargetBaseUrl = "https://daily-cloudcode-pa.googleapis.com",
            TargetPath = "v1internal:generateContent", ProtocolType = "Gemini", RequestBody = "{}", RequestTimeoutSeconds = 10,
            RefreshTargetApiKeyAsync = (_, _) =>
            {
                catalog.SetHeaders(new() { ["User-Agent"] = "antigravity/hub/2.35.0" });
                return Task.FromResult<string?>("rotated-token");
            }
        };
        var result = await service.ForwardAsync(request, default);
        Assert.True(result.Success, result.ErrorMessage);
        Assert.Equal(2, handler.Calls);
        Assert.Equal("antigravity/hub/2.35.0", handler.Last!.Headers["User-Agent"]);
        Assert.Equal("Bearer rotated-token", handler.Last.Headers["Authorization"]);
    }

    [Theory]
    [InlineData(null, true)]
    [InlineData("invalid json", true)]
    [InlineData("{}", false)]
    public async Task Missing_disabled_or_invalid_profile_falls_back(string? json, bool enabled)
    {
        var catalog = new MutableDesktopCatalog();
        catalog.Profile.HeadersJson = json;
        catalog.Profile.IsEnabled = enabled;
        var headers = await new AntigravityDesktopHeaders(catalog).ResolveAsync();
        Assert.Equal(GoogleAccountKinds.AntigravityDesktopUserAgent, headers["User-Agent"]);
    }

    [Fact]
    public async Task Profile_cannot_override_credentials_or_framing()
    {
        var catalog = new MutableDesktopCatalog();
        catalog.SetHeaders(new()
        {
            ["Authorization"] = "Bearer reusable-secret", ["Cookie"] = "secret", ["Host"] = "wrong.invalid",
            ["Transfer-Encoding"] = "chunked", ["Content-Length"] = "999", ["Content-Type"] = "invalid type"
        });
        using var request = new HttpRequestMessage(HttpMethod.Post, "https://example.invalid") { Content = new StringContent("{}") };
        request.Headers.Authorization = new("Bearer", "account-specific");
        await new AntigravityDesktopHeaders(catalog).ApplyAsync(request);
        Assert.Equal("account-specific", request.Headers.Authorization.Parameter);
        foreach (var name in new[] { "Cookie", "Host", "Transfer-Encoding" }) Assert.False(request.Headers.Contains(name));
        Assert.NotEqual(999, request.Content.Headers.ContentLength);
        Assert.Equal("application/json", request.Content.Headers.ContentType?.MediaType);
    }

    [Theory]
    [InlineData("", null)]
    [InlineData("br, zstd", null)]
    [InlineData("gzip, br", "gzip")]
    public async Task Advertises_only_supported_compression_and_honors_empty_value(string value, string? expected)
    {
        var catalog = new MutableDesktopCatalog();
        catalog.SetHeaders(new() { ["Accept-Encoding"] = value });
        using var request = new HttpRequestMessage(HttpMethod.Get, "https://example.invalid");
        await new AntigravityDesktopHeaders(catalog).ApplyAsync(request);
        var actual = request.Headers.TryGetValues("Accept-Encoding", out var encodings) ? string.Join(",", encodings) : null;
        Assert.Equal(expected, actual);
    }

    [Fact]
    public void Existing_google_mappings_select_desktop_but_ordinary_sites_keep_cli()
    {
        Assert.Equal("AntigravityDesktop", ProxyRequestMetadataCache.ResolveClientEmulation("Antigravity", "Custom", "None", "Google"));
        Assert.Equal("AntigravityDesktop", ClientEmulationConstants.Normalize("antigravity-desktop"));
        Assert.Equal("Antigravity", ProxyRequestMetadataCache.ResolveClientEmulation("Antigravity", null, null));
        Assert.Equal(GoogleAccountKinds.AntigravityUserAgent, ClientEmulationEngine.ResolveHeaders("Antigravity", null)["User-Agent"]);
    }

    private static void AssertCaptured(Captured captured, string userAgent)
    {
        Assert.Equal(userAgent, captured.Headers["User-Agent"]);
        Assert.Equal("Bearer live-account-token", captured.Headers["Authorization"]);
        Assert.Equal("gzip", captured.Headers["Accept-Encoding"]);
        Assert.Equal("application/json", captured.ContentType);
        foreach (var key in new[] { "requestId", "requestType", "x-goog-api-client", "Transfer-Encoding" }) Assert.False(captured.Headers.ContainsKey(key));
    }

    private sealed record Captured(Dictionary<string, string> Headers, string? ContentType);
    private sealed class RecordingHandler : HttpMessageHandler
    {
        public Captured? Last;
        public bool Streaming;
        public bool Gzip;
        public bool UnauthorizedOnce;
        public int Calls;
        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken ct)
        {
            Calls++;
            Last = new(request.Headers.ToDictionary(h => h.Key, h => string.Join(",", h.Value), StringComparer.OrdinalIgnoreCase), request.Content?.Headers.ContentType?.MediaType);
            if (UnauthorizedOnce && Calls == 1) return Task.FromResult(new HttpResponseMessage(HttpStatusCode.Unauthorized));
            var content = request.RequestUri!.AbsolutePath.Contains("loadCodeAssist")
                ? "{\"currentTier\":{\"id\":\"pro\"},\"cloudaicompanionProject\":\"aicode-consumers\"}"
                : request.RequestUri.AbsolutePath.Contains("fetchAvailableModels") ? "{\"models\":{\"gemini-test\":{}}}"
                : Streaming ? "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n"
                : "{\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]}}]}}";
            HttpContent responseContent;
            if (Gzip)
            {
                using var buffer = new MemoryStream();
                using (var gzip = new System.IO.Compression.GZipStream(buffer, System.IO.Compression.CompressionMode.Compress, leaveOpen: true))
                    gzip.Write(Encoding.UTF8.GetBytes(content));
                responseContent = new ByteArrayContent(buffer.ToArray());
                responseContent.Headers.ContentEncoding.Add("gzip");
                responseContent.Headers.ContentType = new(Streaming ? "text/event-stream" : "application/json");
            }
            else responseContent = new StringContent(content, Encoding.UTF8, Streaming ? "text/event-stream" : "application/json");
            return Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK) { Content = responseContent });
        }
    }
    private sealed class AccountCredential : IForwardCredentialResolver
    {
        public Task<ForwardCredentialLease> ResolveAsync(ProxyForwardRequest request, CancellationToken cancellationToken = default)
            => Task.FromResult(new ForwardCredentialLease("live-account-token"));
    }
    private sealed class DirectPolicy : IForwardNetworkPolicyResolver
    {
        public Task<ForwardNetworkPolicyResolution> ResolveAsync(ProxyForwardRequest request, CancellationToken cancellationToken = default)
            => Task.FromResult(new ForwardNetworkPolicyResolution(ResolvedNetworkConfiguration.Legacy, "test-google", true));
    }
}

internal sealed class MutableDesktopCatalog : IHeaderProfileCatalogService
{
    public HeaderProfile Profile { get; } = new() { Key = "AntigravityDesktop", IsEnabled = true, HeadersJson = JsonSerializer.Serialize(ClientEmulationEngine.AntigravityDesktopHeaders()) };
    public void SetHeaders(Dictionary<string, string> headers) => Profile.HeadersJson = JsonSerializer.Serialize(headers);
    public Task<HeaderProfile?> GetByKeyAsync(string key, CancellationToken cancellationToken = default)
    {
        Assert.Equal("AntigravityDesktop", key);
        return Task.FromResult<HeaderProfile?>(Profile);
    }
    public Task<IReadOnlyList<HeaderProfile>> GetAllAsync(CancellationToken cancellationToken = default) => Task.FromResult<IReadOnlyList<HeaderProfile>>([Profile]);
    public Task<HeaderProfile?> GetByIdAsync(Guid id, CancellationToken cancellationToken = default) => Task.FromResult<HeaderProfile?>(Profile);
    public Task<IReadOnlyDictionary<string, string>> GetActiveProfilesDictionaryAsync(CancellationToken cancellationToken = default) => throw new NotSupportedException();
    public Task<HeaderProfile> CreateAsync(HeaderProfile profile, CancellationToken cancellationToken = default) => throw new NotSupportedException();
    public Task<HeaderProfile?> UpdateAsync(Guid id, Action<HeaderProfile> updateAction, CancellationToken cancellationToken = default) => throw new NotSupportedException();
    public Task<bool> DeleteAsync(Guid id, CancellationToken cancellationToken = default) => throw new NotSupportedException();
    public Task<IReadOnlyList<HeaderProfile>> ResetBuiltInsAsync(CancellationToken cancellationToken = default) => throw new NotSupportedException();
}
