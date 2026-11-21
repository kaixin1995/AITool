using System.Net;
using AITool.Web.Services;
using Microsoft.Extensions.Logging.Abstractions;
using FluentAssertions;

namespace AITool.IntegrationTests.Developer;

public sealed class AntigravityReleaseFeedTests
{
    [Fact]
    public async Task Lookup_cli_requests_the_cli_tab_and_ignores_desktop_release()
    {
        using var handler = new CliReleaseHandler();
        using var client = new HttpClient(handler);
        var service = new ClientReleaseFeedService(new ReleaseClientFactory(client), NullLogger<ClientReleaseFeedService>.Instance);
        var result = await service.LookupAsync("Antigravity", CancellationToken.None);
        handler.RequestUri.Should().Be(new Uri("https://antigravity.google/docs/changelog?tab=cli"));
        result.Success.Should().BeTrue();
        result.Facts.Should().Contain("1.5.12").And.NotContain("2.34.0");
    }

    private sealed class ReleaseClientFactory(HttpClient client) : IHttpClientFactory
    {
        public HttpClient CreateClient(string name) => client;
    }

    private sealed class CliReleaseHandler : HttpMessageHandler
    {
        public Uri? RequestUri { get; private set; }
        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken ct)
        {
            RequestUri = request.RequestUri;
            return Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent("""
                    <article id="rel-hub-2.34.0"><time>November 20, 2026</time></article>
                    <article id="rel-cli-1.5.12"><time>November 19, 2026</time></article>
                    """)
            });
        }
    }

    [Fact]
    public void Extracts_only_the_structured_release_rows_for_each_surface()
    {
        const string html = """
            <nav><a href="#rel-hub-99.99.99">v99.99.99</a></nav>
            <div id="panel-hub" role="tabpanel"><h2>Antigravity App</h2>
              <article id="rel-hub-2.34.0"><time>November 20, 2026</time><p>CLI 1.5.12 mentioned in prose.</p></article>
              <article id="rel-hub-2.33.0"><time>November 17, 2026</time><p>Older desktop release.</p></article>
            </div>
            <div id="panel-cli" role="tabpanel"><h2>Antigravity CLI</h2>
              <article id="rel-cli-1.5.12"><time>November 19, 2026</time><p>App 2.34.0 mentioned in prose.</p></article>
              <article id="rel-cli-1.5.11"><time>November 14, 2026</time><p>Older CLI release.</p></article>
            </div>
            <div id="panel-sdk" role="tabpanel"><h2>Antigravity SDK</h2>
              <article id="rel-sdk-8.8.8"><time>Today</time></article>
            </div>
            """;
        ClientReleaseFeedService.ExtractAntigravityChangelogDigest(html, desktop: true).Should().Contain("2.34.0").And.NotContain("99.99.99").And.NotContain("2.33.0");
        ClientReleaseFeedService.ExtractAntigravityChangelogDigest(html, desktop: false).Should().Contain("1.5.12").And.NotContain("2.34.0").And.NotContain("1.5.11");
        ClientReleaseFeedService.ExtractAntigravityChangelogDigest("<nav>v9.9.9</nav><script>rel-hub-8.8.8</script>", desktop: true).Should().BeEmpty();
    }
}
