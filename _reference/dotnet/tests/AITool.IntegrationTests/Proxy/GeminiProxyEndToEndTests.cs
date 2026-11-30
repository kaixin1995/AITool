using System.Net;
using System.Security.Cryptography;
using System.Text;
using AITool.Application.Networking;
using AITool.Application.Proxy;
using AITool.Domain.Google;
using AITool.Domain.Models;
using AITool.Domain.Operations;
using AITool.Domain.Proxy;
using AITool.Domain.SiteCatalog;
using AITool.Domain.Sites;
using AITool.Infrastructure.Persistence;
using FluentAssertions;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Mvc.Testing;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.DependencyInjection.Extensions;

namespace AITool.IntegrationTests.Proxy;

/// <summary>
/// Gemini 站点端到端代理链路验证：真实 OpenAiProxyController + 真实 ProxyForwardService + mock HTTP。
/// 覆盖控制器层接线——协议解析（OpenAI 客户端 → Gemini 桥接）、PrepareRequestBody 封套（含 project 注入）、
/// v1internal 目标路径、Antigravity UA 请求头、HasUsableResponse 判定与响应转换（Gemini → OpenAI）。
/// </summary>
public sealed class GeminiProxyEndToEndTests
{
    private const string GeminiUpstreamJson =
        "{\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"你好，来自 Gemini\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":50,\"cachedContentTokenCount\":10,\"candidatesTokenCount\":6,\"thoughtsTokenCount\":2}}}";

    private static readonly Guid SiteId = Guid.Parse("21212121-2121-2121-2121-212121212121");
    private static readonly Guid GoogleAccountId = Guid.Parse("23232323-2323-2323-2323-232323232323");
    private static readonly Guid AccessKeyId = Guid.Parse("35353535-3535-3535-3535-353535353535");
    private static readonly Guid RouteRuleId = Guid.Parse("57575757-5757-5757-5757-575757575757");

    [Fact]
    public async Task Chat_completions_on_gemini_site_converts_request_and_response_end_to_end()
    {
        HttpRequestMessage? captured = null;
        string? capturedBody = null;
        await using var factory = new GeminiProxyWebApplicationFactory(request =>
        {
            captured = request;
            capturedBody = request.Content?.ReadAsStringAsync().GetAwaiter().GetResult();
            return new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(GeminiUpstreamJson, Encoding.UTF8, "application/json")
            };
        });
        using var client = factory.CreateClient();

        using var response = await client.PostAsync(
            "/v1/chat/completions",
            new StringContent(
                """{"model":"auto","messages":[{"role":"user","content":"say hi"}],"stream":false}""",
                Encoding.UTF8,
                "application/json"));
        response.StatusCode.Should().Be(HttpStatusCode.OK);
        var body = await response.Content.ReadAsStringAsync();

        // —— 上游请求断言 ——
        captured.Should().NotBeNull();
        captured!.RequestUri!.AbsolutePath.Should().Be("/v1internal:streamGenerateContent", "Gemini 统一走 alt=sse 端点（指纹对齐官方 CLI）");
        captured.RequestUri.Host.Should().Be("daily-cloudcode-pa.googleapis.com");
        captured.Headers.Authorization?.Scheme.Should().Be("Bearer");
        captured.Headers.Authorization?.Parameter.Should().Be("ya29-upstream-token");
        captured.Headers.TryGetValues("User-Agent", out var ua).Should().BeTrue();
        ua!.First().Should().StartWith("antigravity/", "Antigravity 上游需要客户端仿真 UA");

        using var requestDoc = System.Text.Json.JsonDocument.Parse(capturedBody!);
        var requestRoot = requestDoc.RootElement;
        requestRoot.GetProperty("model").GetString().Should().Be("gemini-2.5-pro");
        requestRoot.GetProperty("project").GetString().Should().Be("e2e-project-123", "路由目标应注入 Google 账号的项目 ID");
        requestRoot.GetProperty("request").GetProperty("contents").GetArrayLength().Should().BeGreaterThan(0);
        requestRoot.GetProperty("request").TryGetProperty("safetySettings", out _).Should().BeFalse("Antigravity 封套剥离 safetySettings");

        // —— 客户端响应断言（Gemini → OpenAI 转换）——
        using var doc = System.Text.Json.JsonDocument.Parse(body);
        var root = doc.RootElement;
        root.GetProperty("object").GetString().Should().Be("chat.completion");
        var message = root.GetProperty("choices")[0].GetProperty("message");
        message.GetProperty("content").GetString().Should().Be("你好，来自 Gemini");
        root.GetProperty("choices")[0].GetProperty("finish_reason").GetString().Should().Be("stop");
        // Chat prompt_tokens 包含缓存输入；completion_tokens 包含思考用量。
        root.GetProperty("usage").GetProperty("prompt_tokens").GetInt32().Should().Be(50);
        root.GetProperty("usage").GetProperty("prompt_tokens_details").GetProperty("cached_tokens").GetInt32().Should().Be(10);
        root.GetProperty("usage").GetProperty("completion_tokens").GetInt32().Should().Be(8);
    }

    [Fact]
    public async Task Responses_stream_on_gemini_site_preserves_usage_from_partial_final_chunk()
    {
        const string geminiSse =
            "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]}}],\"usageMetadata\":{\"promptTokenCount\":30,\"cachedContentTokenCount\":6,\"candidatesTokenCount\":5,\"thoughtsTokenCount\":2}}}\n\n" +
            "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"totalTokenCount\":43}}}\n\n";
        await using var factory = new GeminiProxyWebApplicationFactory(
            _ => new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(geminiSse, Encoding.UTF8, "text/event-stream")
            },
            accountKind: "Antigravity",
            baseUrl: "https://daily-cloudcode-pa.googleapis.com");
        using var client = factory.CreateClient();

        using var response = await client.PostAsync(
            "/v1/responses",
            new StringContent(
                "{\"model\":\"auto\",\"input\":\"hello\",\"stream\":true}",
                Encoding.UTF8,
                "application/json"));
        var body = await response.Content.ReadAsStringAsync();

        response.StatusCode.Should().Be(HttpStatusCode.OK, body);
        body.Should().Contain("hello");
        body.Should().Contain("response.completed");

        await using var scope = factory.Services.CreateAsyncScope();
        var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        var logs = await db.ProxyUsageLogs.ToListAsync();
        logs.Should().ContainSingle();
        logs[0].InputTokens.Should().Be(24);
        logs[0].CachedTokens.Should().Be(6);
        logs[0].OutputTokens.Should().Be(7);
    }

    [Fact]
    public async Task Chat_stream_reads_final_usage_after_finish_reason_until_eof()
    {
        const string geminiSse =
            "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]},\"finishReason\":\"STOP\"}]}}\n\n" +
            "data: {\"response\":{\"usageMetadata\":{\"promptTokenCount\":30,\"cachedContentTokenCount\":6,\"candidatesTokenCount\":9,\"thoughtsTokenCount\":2}}}\n\n";
        await using var factory = new GeminiProxyWebApplicationFactory(
            _ => new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(geminiSse, Encoding.UTF8, "text/event-stream")
            });
        using var client = factory.CreateClient();
        using var response = await client.PostAsync("/v1/chat/completions",
            new StringContent("{\"model\":\"auto\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}", Encoding.UTF8, "application/json"));
        var body = await response.Content.ReadAsStringAsync();
        response.StatusCode.Should().Be(HttpStatusCode.OK);
        body.Should().Contain("hello").And.Contain("data: [DONE]");
        await using var scope = factory.Services.CreateAsyncScope();
        var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        var logs = await db.ProxyUsageLogs.ToListAsync();
        logs.Should().ContainSingle();
        logs[0].Status.Should().Be("success");
        logs[0].InputTokens.Should().Be(24);
        logs[0].CachedTokens.Should().Be(6);
        logs[0].OutputTokens.Should().Be(11);
    }

    [Theory]
    [InlineData(false, false, "canceled", 7)]
    [InlineData(true, false, "canceled", 11)]
    [InlineData(true, true, "success", 11)]
    public async Task Chat_stream_cancel_is_only_settled_after_upstream_done(
        bool includeFinalUsage, bool includeDone, string expectedStatus, int expectedOutputTokens)
    {
        var forwarder = new ResponsesFakeProxyForwardService
        {
            CancelAfterStreamingCallbacks = true,
            StreamingLines =
            [
                "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"hello\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":30,\"cachedContentTokenCount\":6,\"candidatesTokenCount\":5,\"thoughtsTokenCount\":2}}}", ""
            ]
        };
        if (includeFinalUsage)
        {
            forwarder.StreamingLines.Add("data: {\"response\":{\"usageMetadata\":{\"promptTokenCount\":30,\"cachedContentTokenCount\":6,\"candidatesTokenCount\":9,\"thoughtsTokenCount\":2}}}");
            forwarder.StreamingLines.Add("");
        }
        if (includeDone)
        {
            forwarder.StreamingLines.Add("data: [DONE]");
            forwarder.StreamingLines.Add("");
        }
        await using var factory = new GeminiProxyWebApplicationFactory(
            _ => throw new InvalidOperationException("The fake forwarder must handle the request."),
            forwarder: forwarder);
        using var client = factory.CreateClient();
        using var response = await client.PostAsync("/v1/chat/completions",
            new StringContent("{\"model\":\"auto\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}", Encoding.UTF8, "application/json"));
        response.StatusCode.Should().Be(HttpStatusCode.OK);
        forwarder.Requests.Should().ContainSingle().Which.ProtocolType.Should().Be("Gemini");

        await using var scope = factory.Services.CreateAsyncScope();
        var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        var logs = await db.ProxyUsageLogs.ToListAsync();
        logs.Should().ContainSingle();
        logs[0].Status.Should().Be(expectedStatus);
        logs[0].InputTokens.Should().Be(24);
        logs[0].CachedTokens.Should().Be(6);
        logs[0].OutputTokens.Should().Be(expectedOutputTokens);
    }

    [Fact]
    public async Task Refresh_quota_for_antigravity_account_returns_bucket_windows()
    {
        // Antigravity 额度链路：refresh-quota → fetchAvailableModels → 按前缀聚合为
        // Claude/GPT-OSS 与 Gemini 两个额度桶，持久化并在账号列表回显。
        const string quotaJson =
            "{\"models\":{\"gemini-3-pro-preview\":{\"quotaInfo\":{\"remainingFraction\":0.85,\"resetTime\":\"2026-08-20T02:30:00Z\"}},\"claude-sonnet-4-6\":{\"quotaInfo\":{\"remainingFraction\":0.05,\"resetTime\":\"2026-08-19T10:00:00Z\"}}}}";
        await using var factory = new GeminiProxyWebApplicationFactory(
            request => request.RequestUri!.AbsolutePath.Contains("fetchAvailableModels")
                ? new HttpResponseMessage(HttpStatusCode.OK)
                {
                    Content = new StringContent(quotaJson, Encoding.UTF8, "application/json")
                }
                : new HttpResponseMessage(HttpStatusCode.OK)
                {
                    Content = new StringContent(GeminiUpstreamJson, Encoding.UTF8, "application/json")
                },
            accountKind: "Antigravity",
            baseUrl: "https://daily-cloudcode-pa.googleapis.com");
        using var client = factory.CreateClient();

        using var refreshResponse = await client.PostAsync(
            $"/api/admin/google-accounts/accounts/{GoogleAccountId}/refresh-quota",
            content: null);
        var refreshBody = await refreshResponse.Content.ReadAsStringAsync();
        refreshResponse.StatusCode.Should().Be(HttpStatusCode.OK, refreshBody);
        refreshBody.Should().Contain("\"gemini\"", "额度响应应包含 Gemini 桶窗口");

        using var listResponse = await client.GetAsync("/api/admin/google-accounts/accounts");
        var listBody = await listResponse.Content.ReadAsStringAsync();
        listResponse.StatusCode.Should().Be(HttpStatusCode.OK, listBody);
        using var listDoc = System.Text.Json.JsonDocument.Parse(listBody);
        var account = listDoc.RootElement.EnumerateArray()
            .Single(item => item.GetProperty("id").GetString() == GoogleAccountId.ToString());
        var windows = account.GetProperty("windows");
        windows.GetArrayLength().Should().Be(2, "额度结果应持久化并在账号列表解析为两桶窗口");
        var geminiWindow = windows.EnumerateArray().Single(w => w.GetProperty("id").GetString() == "gemini");
        geminiWindow.GetProperty("usedPercent").GetDouble().Should().BeApproximately(15d, 0.01);
        var claudeWindow = windows.EnumerateArray().Single(w => w.GetProperty("id").GetString() == "claude-gpt-oss");
        claudeWindow.GetProperty("usedPercent").GetDouble().Should().BeApproximately(95d, 0.01);
        account.GetProperty("lastQuotaCheckedAt").GetString().Should().NotBeNullOrEmpty();
    }

    [Fact]
    public async Task Refresh_quota_for_antigravity_account_merges_five_hour_and_weekly_from_summary()
    {
        const string modelsJson =
            "{\"models\":{\"gemini-3-pro-preview\":{\"quotaInfo\":{\"remainingFraction\":0.98,\"resetTime\":\"2099-01-01T04:00:00Z\"}},\"claude-sonnet-4-6\":{\"quotaInfo\":{\"remainingFraction\":0.5,\"resetTime\":\"2099-01-01T04:00:00Z\"}}}}";
        const string summaryJson = """
        {
          "groups": [
            {
              "displayName": "Gemini Models",
              "buckets": [
                { "bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.63, "resetTime": "2099-01-01T04:00:00Z" },
                { "bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 0.46, "resetTime": "2099-01-07T00:00:00Z" }
              ]
            }
          ]
        }
        """;

        string? modelsBody = null;
        string? summaryBody = null;
        await using var factory = new GeminiProxyWebApplicationFactory(
            request =>
            {
                var bodyText = request.Content?.ReadAsStringAsync().GetAwaiter().GetResult();
                if (request.RequestUri!.AbsolutePath.Contains("fetchAvailableModels"))
                {
                    modelsBody = bodyText;
                    return new HttpResponseMessage(HttpStatusCode.OK)
                    {
                        Content = new StringContent(modelsJson, Encoding.UTF8, "application/json")
                    };
                }
                if (request.RequestUri.AbsolutePath.Contains("retrieveUserQuotaSummary"))
                {
                    summaryBody = bodyText;
                    return new HttpResponseMessage(HttpStatusCode.OK)
                    {
                        Content = new StringContent(summaryJson, Encoding.UTF8, "application/json")
                    };
                }
                return new HttpResponseMessage(HttpStatusCode.OK)
                {
                    Content = new StringContent(GeminiUpstreamJson, Encoding.UTF8, "application/json")
                };
            },
            accountKind: "Antigravity",
            baseUrl: "https://daily-cloudcode-pa.googleapis.com");
        using var client = factory.CreateClient();

        using var refreshResponse = await client.PostAsync(
            $"/api/admin/google-accounts/accounts/{GoogleAccountId}/refresh-quota",
            content: null);
        var refreshBody = await refreshResponse.Content.ReadAsStringAsync();
        refreshResponse.StatusCode.Should().Be(HttpStatusCode.OK, refreshBody);
        modelsBody.Should().Contain("e2e-project-123");
        summaryBody.Should().Contain("e2e-project-123");

        using var listResponse = await client.GetAsync("/api/admin/google-accounts/accounts");
        var listBody = await listResponse.Content.ReadAsStringAsync();
        listResponse.StatusCode.Should().Be(HttpStatusCode.OK, listBody);
        using var listDoc = System.Text.Json.JsonDocument.Parse(listBody);
        var account = listDoc.RootElement.EnumerateArray()
            .Single(item => item.GetProperty("id").GetString() == GoogleAccountId.ToString());
        var windows = account.GetProperty("windows");
        windows.GetArrayLength().Should().Be(3);

        var fiveHour = windows.EnumerateArray().Single(w => w.GetProperty("id").GetString() == "gemini-5h");
        fiveHour.GetProperty("label").GetString().Should().Be("Gemini 5H");
        fiveHour.GetProperty("usedPercent").GetDouble().Should().BeApproximately(37d, 0.01);

        var weekly = windows.EnumerateArray().Single(w => w.GetProperty("id").GetString() == "gemini-weekly");
        weekly.GetProperty("label").GetString().Should().Be("Gemini 周配额");
        weekly.GetProperty("usedPercent").GetDouble().Should().BeApproximately(54d, 0.01);
    }

    [Fact]
    public async Task Refresh_quota_degrades_gracefully_without_disabling_when_summary_returns_403()
    {
        const string modelsJson =
            "{\"models\":{\"gemini-3-pro-preview\":{\"quotaInfo\":{\"remainingFraction\":0.85,\"resetTime\":\"2099-01-01T04:00:00Z\"}}}}";

        await using var factory = new GeminiProxyWebApplicationFactory(
            request =>
            {
                if (request.RequestUri!.AbsolutePath.Contains("fetchAvailableModels"))
                {
                    return new HttpResponseMessage(HttpStatusCode.OK)
                    {
                        Content = new StringContent(modelsJson, Encoding.UTF8, "application/json")
                    };
                }
                if (request.RequestUri.AbsolutePath.Contains("retrieveUserQuotaSummary"))
                {
                    return new HttpResponseMessage(HttpStatusCode.Forbidden)
                    {
                        Content = new StringContent("{\"error\":{\"code\":403}}", Encoding.UTF8, "application/json")
                    };
                }
                return new HttpResponseMessage(HttpStatusCode.OK)
                {
                    Content = new StringContent(GeminiUpstreamJson, Encoding.UTF8, "application/json")
                };
            },
            accountKind: "Antigravity",
            baseUrl: "https://daily-cloudcode-pa.googleapis.com");
        using var client = factory.CreateClient();

        using var refreshResponse = await client.PostAsync(
            $"/api/admin/google-accounts/accounts/{GoogleAccountId}/refresh-quota",
            content: null);
        var refreshBody = await refreshResponse.Content.ReadAsStringAsync();
        refreshResponse.StatusCode.Should().Be(HttpStatusCode.OK, refreshBody);

        using var listResponse = await client.GetAsync("/api/admin/google-accounts/accounts");
        var listBody = await listResponse.Content.ReadAsStringAsync();
        listResponse.StatusCode.Should().Be(HttpStatusCode.OK, listBody);
        using var listDoc = System.Text.Json.JsonDocument.Parse(listBody);
        var account = listDoc.RootElement.EnumerateArray()
            .Single(item => item.GetProperty("id").GetString() == GoogleAccountId.ToString());
        account.GetProperty("isEnabled").GetBoolean().Should().BeTrue("仅摘要端点 403 不得禁用账号");
        account.GetProperty("windows").EnumerateArray().Single(w => w.GetProperty("id").GetString() == "gemini")
            .GetProperty("usedPercent").GetDouble().Should().BeApproximately(15d, 0.01);
    }

    [Fact]
    public async Task Import_selected_antigravity_models_disables_unselected_and_stale_mappings()
    {
        await using var factory = new GeminiProxyWebApplicationFactory(
            _ => new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(GeminiUpstreamJson, Encoding.UTF8, "application/json")
            },
            accountKind: "Antigravity",
            baseUrl: "https://daily-cloudcode-pa.googleapis.com");

        await using (var scope = factory.Services.CreateAsyncScope())
        {
            var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
            var staleModel = new ModelLibraryItem
            {
                ModelName = "stale-antigravity-model",
                DisplayName = "Stale Antigravity Model"
            };
            db.ModelLibraryItems.Add(staleModel);
            db.SiteModelMappings.Add(new SiteModelMapping
            {
                SiteId = SiteId,
                ModelLibraryItemId = staleModel.Id,
                RemoteModelName = staleModel.ModelName,
                IsEnabled = true
            });
            await db.SaveChangesAsync();
        }

        using var client = factory.CreateClient();
        using var response = await client.PostAsync(
            $"/api/admin/google-accounts/accounts/{GoogleAccountId}/import-selected-models",
            new StringContent(
                """
                {"models":[
                  {"remoteModelName":"gemini-2.5-pro","displayName":"Gemini 2.5 Pro","selected":false},
                  {"remoteModelName":"new-antigravity-model","displayName":"New Antigravity Model","selected":true}
                ]}
                """,
                Encoding.UTF8,
                "application/json"));
        var responseBody = await response.Content.ReadAsStringAsync();

        response.StatusCode.Should().Be(HttpStatusCode.OK, responseBody);

        await using var verifyScope = factory.Services.CreateAsyncScope();
        var verifyDb = verifyScope.ServiceProvider.GetRequiredService<AppDbContext>();
        var siteId = SiteId;
        var mappings = await verifyDb.SiteModelMappings
            .Where(mapping => mapping.SiteId == siteId)
            .ToListAsync();

        mappings.Single(mapping => mapping.RemoteModelName == "gemini-2.5-pro").IsEnabled.Should().BeFalse();
        mappings.Single(mapping => mapping.RemoteModelName == "stale-antigravity-model").IsEnabled.Should().BeFalse();
        mappings.Single(mapping => mapping.RemoteModelName == "new-antigravity-model").IsEnabled.Should().BeTrue();
    }

    [Fact]
    public async Task Chat_stream_without_finish_reason_is_reported_as_interrupted_not_success()
    {
        // PC-01：上游 HTTP 200 但 SSE 截断（无 finishReason 即 EOF）——客户端必须看到错误终态而非成功收尾。
        const string truncatedSse =
            "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial answer\"}]}}]}}\n\n";
        await using var factory = new GeminiProxyWebApplicationFactory(
            _ => new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(truncatedSse, Encoding.UTF8, "text/event-stream")
            });
        using var client = factory.CreateClient();

        using var response = await client.PostAsync(
            "/v1/chat/completions",
            new StringContent(
                "{\"model\":\"auto\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}",
                Encoding.UTF8,
                "application/json"));
        var body = await response.Content.ReadAsStringAsync();

        body.Should().Contain("partial answer", "中断前已生成的正文必须照常下发");
        body.Should().NotContain("\"finish_reason\":\"stop\"", "无 finishReason 的截断流不得发成功终态");
        body.Should().Contain("stream_interrupted", "截断流必须以错误终态明示客户端");
        body.Should().Contain("data: [DONE]");

        await using var scope = factory.Services.CreateAsyncScope();
        var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        var logs = await db.ProxyUsageLogs.ToListAsync();
        logs.Should().ContainSingle();
        logs[0].Status.Should().Be("fail", "中断流必须按失败入账，不得记成功");
    }

    [Theory]
    [InlineData("/v1/messages", "{\"model\":\"auto\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"max_tokens\":100,\"stream\":true}", "event: error", "event: message_stop")]
    [InlineData("/v1/responses", "{\"model\":\"auto\",\"input\":\"hi\",\"stream\":true}", "response.failed", "response.completed")]
    [InlineData("/v1/chat/completions", "{\"model\":\"auto\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}", "stream_interrupted", "\"finish_reason\":\"stop\"")]
    public async Task Gemini_stream_error_after_finish_is_reported_as_failure(string path, string request, string failure, string success)
    {
        const string sse = "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]},\"finishReason\":\"STOP\"}]}\n\n" +
                           "data: {\"error\":{\"code\":500,\"message\":\"oops\"}}\n\n";
        await using var factory = new GeminiProxyWebApplicationFactory(_ => new HttpResponseMessage(HttpStatusCode.OK)
        {
            Content = new StringContent(sse, Encoding.UTF8, "text/event-stream")
        });
        using var client = factory.CreateClient();
        using var response = await client.PostAsync(path, new StringContent(request, Encoding.UTF8, "application/json"));
        var body = await response.Content.ReadAsStringAsync();
        body.Should().Contain("partial").And.Contain(failure).And.NotContain(success);
        await using var scope = factory.Services.CreateAsyncScope();
        var logs = await scope.ServiceProvider.GetRequiredService<AppDbContext>().ProxyUsageLogs.ToListAsync();
        logs.Should().ContainSingle().Which.Status.Should().Be("fail");
    }

    [Fact]
    public async Task Gemini_responses_websocket_reports_failure_after_partial_stream()
    {
        const string sse = "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"partial\"}]},\"finishReason\":\"STOP\"}]}\n\n" +
                           "data: {\"error\":{\"code\":500,\"message\":\"oops\"}}\n\n";
        await using var factory = new GeminiProxyWebApplicationFactory(_ => new HttpResponseMessage(HttpStatusCode.OK)
        {
            Content = new StringContent(sse, Encoding.UTF8, "text/event-stream")
        });
        using var seedClient = factory.CreateClient();
        var client = factory.Server.CreateWebSocketClient();
        client.ConfigureRequest = request => request.Headers["Authorization"] = "Bearer gemini-e2e-key";
        using var timeout = new CancellationTokenSource(TimeSpan.FromSeconds(15));
        using var socket = await client.ConnectAsync(new Uri("ws://localhost/v1/responses"), timeout.Token);
        var request = Encoding.UTF8.GetBytes("{\"type\":\"response.create\",\"model\":\"auto\",\"input\":\"hi\"}");
        await socket.SendAsync(request, System.Net.WebSockets.WebSocketMessageType.Text, true, timeout.Token);
        var messages = new List<string>();
        var buffer = new byte[8192];
        while (!messages.Any(message => message.Contains("response.failed", StringComparison.Ordinal)))
        {
            using var memory = new MemoryStream();
            System.Net.WebSockets.WebSocketReceiveResult result;
            do
            {
                result = await socket.ReceiveAsync(new ArraySegment<byte>(buffer), timeout.Token);
                if (result.MessageType == System.Net.WebSockets.WebSocketMessageType.Close) break;
                memory.Write(buffer, 0, result.Count);
            } while (!result.EndOfMessage);
            if (result.MessageType == System.Net.WebSockets.WebSocketMessageType.Close) break;
            messages.Add(Encoding.UTF8.GetString(memory.ToArray()));
        }
        messages.Should().Contain(message => message.Contains("partial", StringComparison.Ordinal));
        messages.Should().Contain(message => message.Contains("response.failed", StringComparison.Ordinal));
        messages.Should().NotContain(message => message.Contains("response.completed", StringComparison.Ordinal));
    }

    [Fact]
    public async Task Chat_completions_nonstream_hits_sse_endpoint_and_aggregates()
    {
        // 指纹对齐：非流式客户端也走 streamGenerateContent?alt=sse（官方 CLI 唯一端点），本地聚合回完整 JSON。
        const string geminiSse =
            "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"你好\"}]},\"finishReason\":\"STOP\"}]}}\n\n" +
            "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]}}],\"usageMetadata\":{\"promptTokenCount\":30,\"cachedContentTokenCount\":6,\"candidatesTokenCount\":5}}}\n\n";
        HttpRequestMessage? captured = null;
        await using var factory = new GeminiProxyWebApplicationFactory(request =>
        {
            captured = request;
            return new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent(geminiSse, Encoding.UTF8, "text/event-stream")
            };
        });
        using var client = factory.CreateClient();

        using var response = await client.PostAsync(
            "/v1/chat/completions",
            new StringContent(
                "{\"model\":\"auto\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":false}",
                Encoding.UTF8,
                "application/json"));
        var body = await response.Content.ReadAsStringAsync();

        response.StatusCode.Should().Be(HttpStatusCode.OK, body);
        captured!.RequestUri!.AbsolutePath.Should().Be("/v1internal:streamGenerateContent", "非流式也统一走 alt=sse");
        using var doc = System.Text.Json.JsonDocument.Parse(body);
        var root = doc.RootElement;
        root.GetProperty("object").GetString().Should().Be("chat.completion", "SSE 上游聚合为完整 JSON");
        root.GetProperty("choices")[0].GetProperty("message").GetProperty("content").GetString().Should().Be("你好");
        root.GetProperty("choices")[0].GetProperty("finish_reason").GetString().Should().Be("stop");
        root.GetProperty("usage").GetProperty("prompt_tokens").GetInt32().Should().Be(24);
    }

    private sealed class StubNetworkTransport(Func<HttpRequestMessage, HttpResponseMessage> responder) : INetworkTransport
    {
        public ValueTask<INetworkTransportLease> AcquireAsync(ResolvedNetworkConfiguration configuration,
            string isolationScope, string purpose, CancellationToken cancellationToken = default)
            => ValueTask.FromResult<INetworkTransportLease>(new Lease(new HttpClient(new StubHandler(responder))));

        private sealed class Lease(HttpClient client) : INetworkTransportLease
        {
            public HttpClient Client => client;
            public ValueTask DisposeAsync() { client.Dispose(); return ValueTask.CompletedTask; }
        }
    }

    private sealed class GeminiProxyWebApplicationFactory : WebApplicationFactory<Program>
    {
        private readonly Func<HttpRequestMessage, HttpResponseMessage> _responder;
        private readonly string _accountKind;
        private readonly string _baseUrl;
        private readonly IProxyForwardService? _forwarder;
        private readonly string _databasePath = Path.Combine(Path.GetTempPath(), $"aitool-gemini-e2e-{Guid.NewGuid():N}.db");

        public GeminiProxyWebApplicationFactory(
            Func<HttpRequestMessage, HttpResponseMessage> responder,
            string accountKind = "Antigravity",
            string baseUrl = "https://daily-cloudcode-pa.googleapis.com",
            IProxyForwardService? forwarder = null)
        {
            _responder = responder;
            _accountKind = accountKind;
            _baseUrl = baseUrl;
            _forwarder = forwarder;
        }

        protected override void ConfigureWebHost(IWebHostBuilder builder)
        {
            builder.UseEnvironment("Testing");
            builder.ConfigureServices(services =>
            {
                IntegrationTestDbHelper.ReplaceWithSqlSugar(services, _databasePath);
                if (_forwarder is not null)
                {
                    services.RemoveAll<IProxyForwardService>();
                    services.AddSingleton(_forwarder);
                }

                // 真实 ProxyForwardService + 可控 handler（替换 IHttpClientFactory）。
                var handler = new StubHandler(_responder);
                var httpClient = new HttpClient(handler) { Timeout = System.Threading.Timeout.InfiniteTimeSpan };
                services.RemoveAll<IHttpClientFactory>();
                services.AddSingleton<IHttpClientFactory>(new SingletonHttpClientFactory(httpClient));
                // Account management uses the policy-bound transport, not the old typed-client factory.
                // Keep policy resolution real while every transport send stays in this fixture's stub.
                services.RemoveAll<INetworkTransport>();
                services.AddSingleton<INetworkTransport>(new StubNetworkTransport(_responder));
            });
        }

        protected override void ConfigureClient(HttpClient client)
        {
            base.ConfigureClient(client);
            SeedAsync().GetAwaiter().GetResult();
            client.DefaultRequestHeaders.Authorization = new System.Net.Http.Headers.AuthenticationHeaderValue("Bearer", "gemini-e2e-key");
        }

        private async Task SeedAsync()
        {
            await using var scope = Services.CreateAsyncScope();
            var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
            SqlSugarSetup.InitializeDatabase(db.Client);

            db.Sites.Add(new Site
            {
                Id = SiteId,
                Name = "Gemini Site",
                BaseUrl = _baseUrl,
                ApiKey = "ya29-upstream-token",
                ProtocolType = "Gemini",
                SupportsOpenAi = false,
                SupportsAnthropic = false,
                SupportsResponses = false,
                ManagedSource = "Google",
                IsEnabled = true
            });

            db.GoogleAccounts.Add(new GoogleAccount
            {
                Id = GoogleAccountId,
                DisplayName = "Gemini E2E",
                Email = "e2e@example.com",
                AccountKind = _accountKind,
                ProjectId = "e2e-project-123",
                AccessToken = "ya29-upstream-token",
                RefreshToken = "rt",
                TokenExpiresAt = DateTimeOffset.UtcNow.AddHours(1),
                LinkedSiteId = SiteId,
                IsEnabled = true
            });

            var modelId = Guid.Parse("a1a1a1a1-a1a1-a1a1-a1a1-a1a1a1a1a1a1");
            db.ModelLibraryItems.Add(new ModelLibraryItem
            {
                Id = modelId,
                ModelName = "gemini-2.5-pro",
                DisplayName = "Gemini 2.5 Pro",
                IsEnabled = true
            });
            db.SiteModelMappings.Add(new SiteModelMapping
            {
                Id = Guid.Parse("b2b2b2b2-b2b2-b2b2-b2b2-b2b2b2b2b2b2"),
                SiteId = SiteId,
                ModelLibraryItemId = modelId,
                RemoteModelName = "gemini-2.5-pro",
                IsEnabled = true,
                MaxConcurrency = 0
            });

            if (string.Equals(_accountKind, "Antigravity", StringComparison.OrdinalIgnoreCase))
            {
                var quotaModelDefinitions = new[]
                {
                    (Id: Guid.Parse("c3c3c3c3-c3c3-c3c3-c3c3-c3c3c3c3c3c3"), Name: "gemini-3-pro-preview"),
                    (Id: Guid.Parse("d4d4d4d4-d4d4-d4d4-d4d4-d4d4d4d4d4d4"), Name: "claude-sonnet-4-6")
                };

                foreach (var (id, name) in quotaModelDefinitions)
                {
                    db.ModelLibraryItems.Add(new ModelLibraryItem
                    {
                        Id = id,
                        ModelName = name,
                        DisplayName = name,
                        IsEnabled = true
                    });
                    db.SiteModelMappings.Add(new SiteModelMapping
                    {
                        Id = Guid.NewGuid(),
                        SiteId = SiteId,
                        ModelLibraryItemId = id,
                        RemoteModelName = name,
                        IsEnabled = true,
                        MaxConcurrency = 0
                    });
                }
            }

            var accessKeyRaw = "gemini-e2e-key";
            db.ProxyAccessKeys.Add(new ProxyAccessKey
            {
                Id = AccessKeyId,
                KeyName = "gemini-e2e",
                PlainKey = accessKeyRaw,
                AccessKeyHash = Convert.ToHexString(SHA256.HashData(Encoding.UTF8.GetBytes(accessKeyRaw))),
                MaskedValue = "sk-***e2e",
                IsEnabled = true
            });

            db.ProxyRouteRules.Add(new ProxyRouteRule
            {
                Id = RouteRuleId,
                ExternalModelName = "auto",
                UpstreamModelName = "gemini-2.5-pro",
                SiteId = SiteId,
                SiteModelName = "gemini-2.5-pro",
                Priority = 0,
                ModelPriority = 0,
                InstancePriority = 0,
                IsEnabled = true
            });

            db.Client.Deleteable<SystemRuntimeSettings>().Where(x => x.Id == 1).ExecuteCommand();
            db.SystemRuntimeSettings.Add(new SystemRuntimeSettings
            {
                Id = 1,
                OAuthFeaturesEnabled = true,
                ProxyRequestTimeoutSeconds = 30,
                ProxyRetryCount = 0,
                DetectionRequestTimeoutSeconds = 60,
                DetectionRetryCount = 0,
                DetectionConcurrency = 1,
                CircuitBreakerFailureThreshold = 5,
                CircuitBreakerRecoveryMinutes = 2,
                UsageLogRetentionDays = 7,
                UsageLogAutoCleanupEnabled = true,
                DeveloperFeaturesEnabled = false
            });

            await db.SaveChangesAsync();
        }
    }

    private sealed class StubHandler : HttpMessageHandler
    {
        private readonly Func<HttpRequestMessage, HttpResponseMessage> _responder;
        public StubHandler(Func<HttpRequestMessage, HttpResponseMessage> responder) => _responder = responder;
        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
            => Task.FromResult(_responder(request));
    }

    private sealed class SingletonHttpClientFactory : IHttpClientFactory
    {
        private readonly HttpClient _client;
        public SingletonHttpClientFactory(HttpClient client) => _client = client;
        public HttpClient CreateClient(string name) => _client;
    }
}
