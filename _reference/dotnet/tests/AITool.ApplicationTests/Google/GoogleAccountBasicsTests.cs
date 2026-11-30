using AITool.Application.Google;
using AITool.Application.Proxy;
using AITool.Infrastructure.Common;
using AITool.Infrastructure.Google;
using FluentAssertions;

namespace AITool.ApplicationTests.Google;

/// <summary>
/// Google 账号常量（接入方式/端点/scopes）、额度解析与协议解析器 Gemini 支持的单元测试。
/// </summary>
public sealed class GoogleAccountKindsTests
{
    [Fact]
    public void Normalize_maps_kind_names()
    {
        GoogleAccountKinds.Normalize("Antigravity").Should().Be(GoogleAccountKinds.Antigravity);
        GoogleAccountKinds.Normalize("antigravity").Should().Be(GoogleAccountKinds.Antigravity);
        GoogleAccountKinds.Normalize(null).Should().Be(GoogleAccountKinds.Antigravity);
        GoogleAccountKinds.Normalize("bogus").Should().Be(GoogleAccountKinds.Antigravity);
        GoogleAccountKinds.IsValid("Antigravity").Should().BeTrue();
        GoogleAccountKinds.IsValid("bogus").Should().BeFalse();
    }

    [Fact]
    public void GetBaseUrl_returns_antigravity_endpoint()
    {
        GoogleAccountKinds.GetBaseUrl().Should().Be("https://daily-cloudcode-pa.googleapis.com");
    }

    [Fact]
    public void GetScopes_antigravity_includes_scopes()
    {
        var antigravity = GoogleAccountKinds.GetScopes();
        antigravity.Should().HaveCount(5);
        antigravity.Should().Contain("https://www.googleapis.com/auth/cclog");
        antigravity.Should().Contain("https://www.googleapis.com/auth/experimentsandconfigs");
    }
}

public sealed class GoogleQuotaParserTests
{
    [Fact]
    public void Parse_maps_remaining_fraction_to_used_percent_windows()
    {
        var raw = """
        {
          "models": {
            "gemini-3-pro-preview": { "quotaInfo": { "remainingFraction": 0.85, "resetTime": "2026-08-20T02:30:00Z" } },
            "claude-sonnet-4-6": { "quotaInfo": { "remainingFraction": 0.05, "resetTime": "2026-08-19T10:00:00Z" } },
            "no-quota-model": { "enabled": true }
          }
        }
        """;

        var windows = GoogleQuotaParser.Parse(raw);
        windows.Should().NotBeNull();
        windows.Should().HaveCount(2, "真实额度聚合为 Claude/GPT-OSS 与 Gemini 两桶");

        var gemini = windows!.Single(w => w.Id == GoogleQuotaParser.GeminiBucketId);
        gemini.UsedPercent.Should().BeApproximately(15d, 0.01);
        gemini.ResetAtUtc.Should().NotBeNull();
        gemini.ResetLabel.Should().NotBe("N/A");

        var claude = windows.Single(w => w.Id == GoogleQuotaParser.ClaudeGptOssBucketId);
        claude.UsedPercent.Should().BeApproximately(95d, 0.01);
    }

    [Fact]
    public void Parse_returns_null_when_no_models_or_invalid_json()
    {
        GoogleQuotaParser.Parse("""{ "models": {} }""").Should().BeNull();
        GoogleQuotaParser.Parse("""{ "models": { "a": { "quotaInfo": {} } } }""").Should().BeNull();
        GoogleQuotaParser.Parse("not json").Should().BeNull();
        GoogleQuotaParser.Parse("").Should().BeNull();
    }

    [Fact]
    public void Parse_merged_summary_extracts_five_hour_and_weekly_gemini_windows()
    {
        var modelsJson = """
        {
          "models": {
            "gemini-3-pro-preview": { "quotaInfo": { "remainingFraction": 0.0, "resetTime": "2099-01-07T00:00:00Z" } },
            "claude-sonnet-4-6": { "quotaInfo": { "remainingFraction": 0.75, "resetTime": "2099-01-01T05:00:00Z" } }
          }
        }
        """;
        var summaryJson = """
        {
          "groups": [
            {
              "displayName": "Gemini Models",
              "buckets": [
                { "bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 0.46, "resetTime": "2099-01-07T00:00:00Z" },
                { "bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.63, "resetTime": "2099-01-01T04:00:00Z" },
                { "bucketId": "gemini-disabled", "window": "5h", "disabled": true, "remainingFraction": 0.0 }
              ]
            },
            {
              "displayName": "Claude and GPT models",
              "buckets": [
                { "bucketId": "3p-5h", "window": "5h", "remainingFraction": 1.0 }
              ]
            }
          ]
        }
        """;

        var merged = GoogleQuotaParser.MergeQuotaPayloads(modelsJson, summaryJson);
        var windows = GoogleQuotaParser.Parse(merged);

        windows.Should().NotBeNull();
        windows.Should().HaveCount(3);

        var fiveHour = windows!.Single(w => w.Id == GoogleQuotaParser.GeminiFiveHourBucketId);
        fiveHour.Label.Should().Be("Gemini 5H");
        fiveHour.UsedPercent.Should().BeApproximately(37d, 0.01);
        fiveHour.LimitWindowSeconds.Should().Be(GoogleQuotaParser.FiveHourWindowSeconds);
        GoogleQuotaParser.IsGeminiBucket(fiveHour.Id).Should().BeTrue();

        var weekly = windows.Single(w => w.Id == GoogleQuotaParser.GeminiWeeklyBucketId);
        weekly.Label.Should().Be("Gemini 周配额");
        weekly.UsedPercent.Should().BeApproximately(54d, 0.01);
        weekly.LimitWindowSeconds.Should().Be(GoogleQuotaParser.WeeklyWindowSeconds);
        GoogleQuotaParser.IsGeminiBucket(weekly.Id).Should().BeTrue();

        var claude = windows.Single(w => w.Id == GoogleQuotaParser.ClaudeGptOssBucketId);
        claude.UsedPercent.Should().BeApproximately(25d, 0.01);
        GoogleQuotaParser.IsGeminiBucket(claude.Id).Should().BeFalse();
    }

    [Fact]
    public void Parse_summary_treats_omitted_remaining_fraction_with_reset_time_as_exhausted()
    {
        var summaryJson = """
        {
          "groups": [
            {
              "displayName": "Gemini Models",
              "buckets": [
                { "bucketId": "gemini-5h", "window": "5h", "resetTime": "2099-01-01T04:00:00Z" },
                { "bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 0.8, "resetTime": "2099-01-07T00:00:00Z" }
              ]
            }
          ]
        }
        """;

        var windows = GoogleQuotaParser.Parse(summaryJson);

        windows.Should().NotBeNull();
        var fiveHour = windows!.Single(w => w.Id == GoogleQuotaParser.GeminiFiveHourBucketId);
        fiveHour.UsedPercent.Should().BeApproximately(100d, 0.01);

        var weekly = windows.Single(w => w.Id == GoogleQuotaParser.GeminiWeeklyBucketId);
        weekly.UsedPercent.Should().BeApproximately(20d, 0.01);
    }

    [Fact]
    public void Parse_summary_weekly_only_does_not_fabricate_five_hour_window()
    {
        var modelsJson = """
        {
          "models": {
            "gemini-3-flash": { "quotaInfo": { "remainingFraction": 0.4, "resetTime": "2099-01-07T00:00:00Z" } }
          }
        }
        """;
        var summaryJson = """
        {
          "groups": [
            {
              "displayName": "Gemini Models",
              "buckets": [
                { "bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 0.4, "resetTime": "2099-01-07T00:00:00Z" }
              ]
            }
          ]
        }
        """;

        var merged = GoogleQuotaParser.MergeQuotaPayloads(modelsJson, summaryJson);
        var windows = GoogleQuotaParser.Parse(merged);

        windows.Should().NotBeNull();
        windows.Should().ContainSingle();
        windows![0].Id.Should().Be(GoogleQuotaParser.GeminiWeeklyBucketId);
        windows[0].Label.Should().Be("Gemini 周配额");
        windows[0].UsedPercent.Should().BeApproximately(60d, 0.01);
    }

    [Fact]
    public void MergeQuotaPayloads_returns_models_json_when_summary_is_missing_or_unrelated()
    {
        const string modelsJson = """{"models":{"gemini-3-pro":{"quotaInfo":{"remainingFraction":0.9}}}}""";

        GoogleQuotaParser.MergeQuotaPayloads(modelsJson, null).Should().Be(modelsJson);
        GoogleQuotaParser.MergeQuotaPayloads(modelsJson, "{}").Should().Be(modelsJson);
        GoogleQuotaParser.MergeQuotaPayloads(modelsJson, """{"candidates":[]}""").Should().Be(modelsJson);
        GoogleQuotaParser.MergeQuotaPayloads(modelsJson, "invalid json").Should().Be(modelsJson);
    }
}

public sealed class QuotaResetLabelFormatterTests
{
    [Fact]
    public void Format_uses_hours_and_minutes()
    {
        QuotaResetLabelFormatter.Format(TimeSpan.FromHours(20) + TimeSpan.FromMinutes(40))
            .Should().Be("20小时40分后重置");
    }

    [Fact]
    public void Format_carries_days_weeks_and_months()
    {
        QuotaResetLabelFormatter.Format(TimeSpan.FromDays(1) + TimeSpan.FromHours(2))
            .Should().Be("1天2小时后重置");
        QuotaResetLabelFormatter.Format(TimeSpan.FromDays(14))
            .Should().Be("2周后重置");
        QuotaResetLabelFormatter.Format(TimeSpan.FromDays(60))
            .Should().Be("2个月后重置");
    }
}

public sealed class ProxyProtocolResolverGeminiTests
{
    [Fact]
    public void ResolveSiteProtocolType_detects_gemini_site()
    {
        // Gemini 站点：三个 Supports* 全 false，靠 ProtocolType=Gemini 标识。
        ProxyProtocolResolver.ResolveSiteProtocolType(false, false, false, "Gemini")
            .Should().Be(ProxyProtocolResolver.Gemini);

        // 历史行为不受影响：全 false 且无 Gemini 标识仍归为 Responses。
        ProxyProtocolResolver.ResolveSiteProtocolType(false, false, false, null)
            .Should().Be(ProxyProtocolResolver.Responses);
    }

    [Fact]
    public void SupportsProtocol_gemini_only_for_gemini_sites()
    {
        ProxyProtocolResolver.SupportsProtocol("Gemini", false, false, false, "Gemini").Should().BeTrue();
        ProxyProtocolResolver.SupportsProtocol("Gemini", true, true, true, "OpenAI").Should().BeFalse();
    }

    [Fact]
    public void ResolveProtocolForClient_gemini_site_serves_all_client_protocols()
    {
        foreach (var clientProtocol in new[] { ProxyProtocolResolver.OpenAi, ProxyProtocolResolver.Anthropic, ProxyProtocolResolver.Responses })
        {
            ProxyProtocolResolver.ResolveProtocolForClient(clientProtocol, "Gemini", false, false, false, "Gemini")
                .Should().Be(ProxyProtocolResolver.Gemini, $"{clientProtocol} 客户端在 Gemini 站点应桥接到 Gemini");
        }
    }

    [Fact]
    public void ResolveProtocolForClient_non_gemini_sites_unchanged()
    {
        // OpenAI 站点服务 Anthropic 客户端：回落 Anthropic（历史行为）。
        ProxyProtocolResolver.ResolveProtocolForClient("Anthropic", "OpenAI", true, false, false, "OpenAI")
            .Should().Be(ProxyProtocolResolver.OpenAi);
        // Anthropic 站点服务 OpenAI 客户端：转 Anthropic。
        ProxyProtocolResolver.ResolveProtocolForClient("OpenAI", "Anthropic", false, true, false, "Anthropic")
            .Should().Be(ProxyProtocolResolver.Anthropic);
    }

    [Fact]
    public void NormalizeProtocol_includes_gemini()
    {
        ProxyProtocolResolver.NormalizeProtocol("gemini").Should().Be(ProxyProtocolResolver.Gemini);
        ProxyProtocolResolver.NormalizeProtocol("openai").Should().Be(ProxyProtocolResolver.OpenAi);
    }
}

public sealed class GoogleOAuthClientUrlTests
{
    [Fact]
    public void BuildAuthorizeUrl_includes_offline_consent_and_state()
    {
        var client = new GoogleOAuthClient(new HttpClient());
        var session = client.CreateSession();

        var url = client.BuildAuthorizeUrl(GoogleAccountKinds.Antigravity, session);

        url.Should().StartWith("https://accounts.google.com/o/oauth2/auth?");
        url.Should().Contain("response_type=code");
        url.Should().Contain("access_type=offline");
        url.Should().Contain("prompt=consent");
        url.Should().Contain("include_granted_scopes=true");
        url.Should().Contain($"state={Uri.EscapeDataString(session.State)}");
        url.Should().Contain($"client_id={Uri.EscapeDataString(GoogleAccountKinds.GetClientId(GoogleAccountKinds.Antigravity))}");
        url.Should().Contain("scope=");
        // Antigravity 独有 scope 需出现在授权 URL。
        url.Should().Contain(Uri.EscapeDataString("https://www.googleapis.com/auth/cclog"));
    }

    [Fact]
    public void CreateSession_state_is_url_safe_and_unique()
    {
        var client = new GoogleOAuthClient(new HttpClient());
        var first = client.CreateSession();
        var second = client.CreateSession();
        first.State.Should().NotBe(second.State);
        first.State.Should().NotContainAny("+", "/", "=");
        first.IsExpired.Should().BeFalse();
    }
}

public sealed class GoogleModelFetcherDynamicListTests
{
    [Fact]
    public async Task Antigravity_fetch_keeps_slug_and_reads_display_name()
    {
        var handler = new StubHandler(_ => new HttpResponseMessage(System.Net.HttpStatusCode.OK)
        {
            Content = new StringContent(
                 """
                 {"models":{"claude-sonnet-4-6":{"displayName":"Claude Sonnet 4.6"},"gemini-3-pro":{"label":"Gemini 3 Pro"},"name-only":{"name":"models/name-only"}}}
                 """,
                System.Text.Encoding.UTF8,
                "application/json")
        });
        var fetcher = new GoogleModelFetcher(new HttpClient(handler));

        var models = await fetcher.FetchAsync(GoogleAccountKinds.Antigravity, "token", CancellationToken.None);

        models.Should().Contain(("claude-sonnet-4-6", "claude-sonnet-4-6"));
        models.Should().Contain(("gemini-3-pro", "gemini-3-pro"));
        models.Should().Contain(("name-only", "name-only"));
    }

    [Fact]
    public async Task Non_success_body_read_timeout_preserves_received_status()
    {
        var handler = new StubHandler(_ => new HttpResponseMessage(System.Net.HttpStatusCode.Forbidden)
        {
            Content = new ThrowingContent(new TaskCanceledException("simulated read timeout"))
        });
        var fetcher = new GoogleModelFetcher(new HttpClient(handler));

        var ex = await Assert.ThrowsAsync<HttpRequestException>(
            () => fetcher.FetchAsync(GoogleAccountKinds.Antigravity, "token", CancellationToken.None));

        ex.StatusCode.Should().Be(System.Net.HttpStatusCode.Forbidden);
        ex.Message.Should().StartWith("fetchAvailableModels returned 403");
    }

    [Fact]
    public async Task Caller_cancellation_during_error_body_read_propagates()
    {
        using var cts = new CancellationTokenSource();
        var handler = new StubHandler(_ => new HttpResponseMessage(System.Net.HttpStatusCode.Forbidden)
        {
            Content = new ThrowingContent(new OperationCanceledException("caller canceled"), () => cts.Cancel())
        });
        var fetcher = new GoogleModelFetcher(new HttpClient(handler));

        await Assert.ThrowsAnyAsync<OperationCanceledException>(
            () => fetcher.FetchAsync(GoogleAccountKinds.Antigravity, "token", cts.Token));
    }

    [Fact]
    public async Task Non_success_500_with_unreadable_body_preserves_status_code()
    {
        var handler = new StubHandler(_ => new HttpResponseMessage(System.Net.HttpStatusCode.InternalServerError)
        {
            Content = new ThrowingContent(new HttpRequestException("connection reset while reading error body"))
        });
        var fetcher = new GoogleModelFetcher(new HttpClient(handler));

        var ex = await Assert.ThrowsAsync<HttpRequestException>(
            () => fetcher.FetchAsync(GoogleAccountKinds.Antigravity, "token", CancellationToken.None));

        ex.StatusCode.Should().Be(System.Net.HttpStatusCode.InternalServerError);
        ex.Message.Should().StartWith("fetchAvailableModels returned 500");
    }

    private sealed class ThrowingContent : HttpContent
    {
        private readonly Exception _exceptionToThrow;
        private readonly Action? _onRead;

        public ThrowingContent(Exception exceptionToThrow, Action? onRead = null)
        {
            _exceptionToThrow = exceptionToThrow;
            _onRead = onRead;
        }

        protected override Task SerializeToStreamAsync(Stream stream, System.Net.TransportContext? context)
        {
            _onRead?.Invoke();
            return Task.FromException(_exceptionToThrow);
        }

        protected override bool TryComputeLength(out long length)
        {
            length = 0;
            return false;
        }
    }

    private sealed class StubHandler : HttpMessageHandler
    {
        private readonly Func<HttpRequestMessage, HttpResponseMessage> _responder;

        public StubHandler(Func<HttpRequestMessage, HttpResponseMessage> responder)
        {
            _responder = responder;
        }

        protected override Task<HttpResponseMessage> SendAsync(
            HttpRequestMessage request,
            CancellationToken cancellationToken)
            => Task.FromResult(_responder(request));
    }
}
