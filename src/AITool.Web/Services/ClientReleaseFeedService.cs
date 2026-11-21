using System.Collections.Concurrent;
using System.Text;
using System.Text.Json;
using System.Text.RegularExpressions;

namespace AITool.Web.Services;

/// <summary>
/// 客户端官方发布源查询服务：按请求头模板档案的 Key 拉取官方发布页数据
/// （GitHub Releases / npm registry），输出事实清单供 AI 总结最新版本。
/// <para>
/// 确定性数据优先、AI 只做归纳，而不是让 AI 凭训练记忆猜版本号。
/// 没有公开发布源的档案返回失败；Antigravity 仅采信官方对应产品板块。
/// 查询结果按档案 Key 进程级缓存 30 分钟（GitHub 未认证配额 60 次/小时，手动低频按钮足够）。
/// </para>
/// </summary>
public sealed partial class ClientReleaseFeedService
{
    public sealed record DesktopVersionSource(string Key, string Label, string? Version, string? Error);

    /// <summary>Independent sources: a failure in one does not hide the others.</summary>
    public async Task<IReadOnlyList<DesktopVersionSource>> LookupClaudeDesktopAsync(CancellationToken ct)
    {
        var sources = new[]
        {
            (Key: "cli", Label: "Claude Code 官方更新日志", Url: "https://code.claude.com/docs/en/changelog"),
            (Key: "npm", Label: "Claude Code npm latest", Url: "https://registry.npmjs.org/@anthropic-ai/claude-code/latest"),
            (Key: "desktop", Label: "aiticker Desktop（第三方，平台需核实）", Url: "https://aiticker.site/tools/claude-desktop/releases/")
        };
        var client = _httpClientFactory.CreateClient("ReleaseFeed");
        async Task<DesktopVersionSource> Read((string Key, string Label, string Url) source)
        {
            try
            {
                using var request = new HttpRequestMessage(HttpMethod.Get, source.Url);
                request.Headers.UserAgent.ParseAdd("Mozilla/5.0 AI-Tool-Admin");
                using var response = await client.SendAsync(request, ct);
                response.EnsureSuccessStatusCode();
                var body = await response.Content.ReadAsStringAsync(ct);
                var version = source.Key switch
                {
                    "cli" => ParseClaudeChangelogVersion(body),
                    "npm" => ParseNpmVersion(body),
                    _ => ParseClaudeDesktopVersion(body)
                };
                return new(source.Key, source.Label, version, version is null ? "未能从来源识别版本" : null);
            }
            catch (OperationCanceledException) when (ct.IsCancellationRequested) { throw; }
            catch (Exception ex)
            {
                _logger.LogWarning(ex, "Fetch Claude release source failed: {Source}", source.Key);
                return new(source.Key, source.Label, null, "来源查询失败");
            }
        }
        return await Task.WhenAll(sources.Select(Read));
    }

    public static string? ParseClaudeChangelogVersion(string html)
    {
        var match = Regex.Match(html, "<div\\b[^>]*\\bclass=\"[^\"]*\\bupdate-container\\b[^\"]*\"[^>]*\\bid=\"(?<v>\\d+-\\d+-\\d+)\"", RegexOptions.IgnoreCase);
        return match.Success ? match.Groups["v"].Value.Replace('-', '.') : null;
    }

    public static string? ParseClaudeDesktopVersion(string html)
    {
        var match = Regex.Match(html, "<ul\\b[^>]*class=\"[^\"]*\\brel-list\\b[^\"]*\"[^>]*>\\s*<li>\\s*<a\\b[^>]*>\\s*<code>v(?<v>\\d+\\.\\d+\\.\\d+)</code>", RegexOptions.IgnoreCase);
        return match.Success ? match.Groups["v"].Value : null;
    }

    private static string? ParseNpmVersion(string json)
    {
        try
        {
            using var document = JsonDocument.Parse(json);
            return document.RootElement.TryGetProperty("version", out var v) && v.ValueKind == JsonValueKind.String
                && Regex.IsMatch(v.GetString() ?? "", "^\\d+\\.\\d+\\.\\d+$") ? v.GetString() : null;
        }
        catch (JsonException) { return null; }
    }
    private static readonly TimeSpan CacheTtl = TimeSpan.FromMinutes(30);

    /// <summary>档案 Key → 官方发布源清单（大小写不敏感；有序，前者优先）。</summary>
    private static readonly Dictionary<string, IReadOnlyList<ReleaseSource>> KnownSources = new(StringComparer.OrdinalIgnoreCase)
    {
        ["opencode"] =
        [
            new ReleaseSource("npm", "npm: opencode-ai", "https://registry.npmjs.org/opencode-ai/latest"),
            new ReleaseSource("github", "GitHub Releases: sst/opencode", "https://api.github.com/repos/sst/opencode/releases?per_page=5")
        ],
        ["claudecode"] =
        [
            new ReleaseSource("npm", "npm: @anthropic-ai/claude-code", "https://registry.npmjs.org/@anthropic-ai/claude-code/latest")
        ],
        ["codexcli"] =
        [
            new ReleaseSource("npm", "npm: @openai/codex", "https://registry.npmjs.org/@openai/codex/latest"),
            new ReleaseSource("github", "GitHub Releases: openai/codex", "https://api.github.com/repos/openai/codex/releases?per_page=5")
        ],
        ["codexvscode"] =
        [
            new ReleaseSource("npm", "npm: @openai/codex", "https://registry.npmjs.org/@openai/codex/latest"),
            new ReleaseSource("github", "GitHub Releases: openai/codex", "https://api.github.com/repos/openai/codex/releases?per_page=5")
        ],
        ["kimi"] =
        [
            new ReleaseSource("github", "GitHub Releases: MoonshotAI/kimi-cli", "https://api.github.com/repos/MoonshotAI/kimi-cli/releases?per_page=5")
        ],
        ["zcode"] =
        [
            new ReleaseSource("changelog", "官方更新页: zcode.z.ai/changelog", "https://zcode.z.ai/en/changelog")
        ],
        ["antigravity"] =
        [
            new ReleaseSource("antigravity-cli", "Antigravity CLI 官方更新日志", "https://antigravity.google/docs/changelog?tab=cli")
        ],
        ["antigravitydesktop"] =
        [
            new ReleaseSource("antigravity-app", "Antigravity App/Desktop 官方更新日志", "https://antigravity.google/docs/changelog")
        ],
        ["workbuddy"] =
        [
            // 官方更新日志（服务端渲染，含「x.y.z 版本发布（日期）」倒序列表；CLI 版本不在其中，保持现值）。
            new ReleaseSource("changelog", "官方更新页: workbuddy.cn/docs/workbuddy/Changelog", "https://www.workbuddy.cn/docs/workbuddy/Changelog")
        ]
    };

    private static readonly ConcurrentDictionary<string, (DateTimeOffset At, ReleaseFeedResult Result)> Cache = new();

    private readonly IHttpClientFactory _httpClientFactory;
    private readonly ILogger<ClientReleaseFeedService> _logger;

    public ClientReleaseFeedService(IHttpClientFactory httpClientFactory, ILogger<ClientReleaseFeedService> logger)
    {
        _httpClientFactory = httpClientFactory;
        _logger = logger;
    }

    /// <summary>一个档案的发布源查询结果。Success=false 表示没有已知源或全部拉取失败。</summary>
    public sealed record ReleaseFeedResult(bool Success, string Facts, string SourceLabels);

    private sealed record ReleaseSource(string Kind, string Label, string Url);

    public Task<ReleaseFeedResult> LookupAsync(string profileKey, CancellationToken cancellationToken)
    {
        var key = profileKey?.Trim() ?? string.Empty;
        if (Cache.TryGetValue(key, out var cached) && DateTimeOffset.UtcNow - cached.At < CacheTtl)
        {
            return Task.FromResult(cached.Result);
        }

        return LookupCoreAsync(key, cancellationToken);
    }

    private async Task<ReleaseFeedResult> LookupCoreAsync(string key, CancellationToken cancellationToken)
    {
        var facts = new List<string>();
        var labels = new List<string>();

        if (KnownSources.TryGetValue(key, out var sources))
        {
            var client = _httpClientFactory.CreateClient("ReleaseFeed");
            foreach (var source in sources)
            {
                try
                {
                    using var request = new HttpRequestMessage(HttpMethod.Get, source.Url);
                    if (source.Kind == "github")
                    {
                        // GitHub API 要求带 User-Agent，否则 403。
                        request.Headers.UserAgent.ParseAdd("AI-Tool-Admin");
                        request.Headers.Accept.ParseAdd("application/vnd.github+json");
                    }
                    else
                    {
                        // 官网更新页按浏览器 UA 访问，避免被基础反爬拦截。
                        request.Headers.UserAgent.ParseAdd("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AI-Tool-Admin");
                    }
                    using var response = await client.SendAsync(request, cancellationToken);
                    response.EnsureSuccessStatusCode();
                    var body = await response.Content.ReadAsStringAsync(cancellationToken);

                    var lines = source.Kind switch
                    {
                        "npm" => ParseNpmLatest(body),
                        "antigravity-app" => WrapDigestAsFacts(ExtractAntigravityChangelogDigest(body, desktop: true)),
                        "antigravity-cli" => WrapDigestAsFacts(ExtractAntigravityChangelogDigest(body, desktop: false)),
                        // changelog 网页只做降噪摘要，版本识别交给 AI（页面结构随时可能改版，不做硬编码解析）。
                        "changelog" => WrapDigestAsFacts(ExtractChangelogDigest(body)),
                        _ => ParseGitHubReleases(body)
                    };
                    if (lines.Count > 0)
                    {
                        facts.AddRange(lines);
                        labels.Add(source.Label);
                    }
                }
                catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
                {
                    throw;
                }
                catch (Exception ex)
                {
                    _logger.LogWarning(ex, "Fetch release feed failed: {Source} {Url}", source.Label, source.Url);
                }
            }
        }

        var result = facts.Count > 0
            ? new ReleaseFeedResult(true, string.Join("\n", facts), string.Join("；", labels))
            : new ReleaseFeedResult(false, string.Empty, string.Empty);
        Cache[key] = (DateTimeOffset.UtcNow, result);
        return result;
    }

    /// <summary>Use structured release rows, not sidebar versions or prose mentioning another product.</summary>
    public static string ExtractAntigravityChangelogDigest(string html, bool desktop)
    {
        html = RegexScriptBlocks().Replace(html, " ");
        var product = desktop ? "hub" : "cli";
        var release = Regex.Match(html,
            $"<article\\b[^>]*\\sid=[\"']rel-{product}-(?<version>\\d+\\.\\d+\\.\\d+)[\"'][^>]*>(?<body>.*?)</article>",
            RegexOptions.IgnoreCase | RegexOptions.Singleline);
        if (!release.Success) return string.Empty;

        // The first stable release row is the site's latest for this product.
        var date = Regex.Match(release.Groups["body"].Value, @"<time\b[^>]*>(?<date>[^<]+)</time>", RegexOptions.IgnoreCase);
        var productName = desktop ? "Antigravity App" : "Antigravity CLI";
        return $"- {productName} 官方正式版：{release.Groups["version"].Value}（{System.Net.WebUtility.HtmlDecode(date.Groups["date"].Value).Trim()}）";
    }

    /// <summary>把摘要文本包装成事实清单（空摘要返回空清单表示该源无数据）。</summary>
    private static List<string> WrapDigestAsFacts(string digest)
        => string.IsNullOrWhiteSpace(digest) ? [] : [digest];

    /// <summary>解析 npm /latest 响应为事实行。解析失败返回空清单。</summary>
    public static List<string> ParseNpmLatest(string body)
    {
        try
        {
            using var doc = JsonDocument.Parse(body);
            var root = doc.RootElement;
            if (root.ValueKind == JsonValueKind.Object
                && root.TryGetProperty("version", out var versionEl)
                && versionEl.ValueKind == JsonValueKind.String)
            {
                return [$"- npm dist-tag latest：{versionEl.GetString()}（正式版）"];
            }
        }
        catch
        {
            // 交给调用方按「该源无数据」处理。
        }
        return [];
    }

    /// <summary>
    /// 从 changelog 网页提取「AI 可读摘要」：剥掉 script/style/标签得到文本行，
    /// 只保留短行（版本号、日期、板块标题、功能标题），丢弃长段落与 JS/CSS 残留，
    /// 并限制总字符预算（适配 AI 上下文）。
    /// <para>
    /// 刻意<strong>不硬编码页面结构</strong>（选择器/配对规则随时可能被官网改版破坏）：
    /// 这里只负责压噪降噪，具体哪一行是版本号、属于哪个产品板块，由 AI 结合客户端身份灵活判断。
    /// </para>
    /// </summary>
    public static string ExtractChangelogDigest(string html, int maxChars = 64000)
    {
        try
        {
            // script/style 块整体移除（内容对版本识别无意义且极占预算）。
            var cleaned = RegexScriptBlocks().Replace(html, " ");
            cleaned = RegexStyleBlocks().Replace(cleaned, " ");
            // 剥标签成文本行 + 解码常见实体。
            var stripped = RegexTags().Replace(cleaned, "\n");
            stripped = System.Net.WebUtility.HtmlDecode(stripped);

            var sb = new StringBuilder();
            var total = 0;
            foreach (var rawLine in stripped.Split('\n'))
            {
                var line = rawLine.Trim();
                if (line.Length == 0 || line.Length > 140) continue;
                if (total + line.Length + 1 > maxChars) break;
                sb.Append(line).Append('\n');
                total += line.Length + 1;
            }
            return sb.ToString().TrimEnd();
        }
        catch
        {
            return string.Empty;
        }
    }

    [GeneratedRegex(@"<script\b[^>]*>[\s\S]*?</script>", RegexOptions.IgnoreCase | RegexOptions.Compiled)]
    private static partial Regex RegexScriptBlocks();

    [GeneratedRegex(@"<style\b[^>]*>[\s\S]*?</style>", RegexOptions.IgnoreCase | RegexOptions.Compiled)]
    private static partial Regex RegexStyleBlocks();

    [GeneratedRegex(@"<[^>]+>", RegexOptions.Compiled)]
    private static partial Regex RegexTags();

    /// <summary>解析 GitHub Releases 清单为事实行（版本 + 日期 + 是否预发布）。解析失败返回空清单。</summary>
    public static List<string> ParseGitHubReleases(string body)    {
        var lines = new List<string>();
        try
        {
            using var doc = JsonDocument.Parse(body);
            var root = doc.RootElement;
            if (root.ValueKind != JsonValueKind.Array) return lines;

            foreach (var release in root.EnumerateArray())
            {
                if (release.ValueKind != JsonValueKind.Object
                    || !release.TryGetProperty("tag_name", out var tagEl)
                    || tagEl.ValueKind != JsonValueKind.String)
                {
                    continue;
                }

                var tag = tagEl.GetString();
                var isPrerelease = release.TryGetProperty("prerelease", out var preEl) && preEl.ValueKind == JsonValueKind.True;
                string dateText = "未知日期";
                if (release.TryGetProperty("published_at", out var dateEl) && dateEl.ValueKind == JsonValueKind.String
                    && DateTimeOffset.TryParse(dateEl.GetString(), out var publishedAt))
                {
                    dateText = publishedAt.ToString("yyyy-MM-dd");
                }

                lines.Add($"- {tag}（发布于 {dateText}，{(isPrerelease ? "预发布" : "正式版")}）");
            }
        }
        catch
        {
            return [];
        }
        return lines;
    }
}
