using AITool.Infrastructure.Proxy;
using FluentAssertions;

namespace AITool.ApplicationTests.Proxy;

/// <summary>
/// ClientVersionText 版本提取/比较/替换的契约：
/// 供「请求头模板 AI 查最新版」（对比 + 替换 UA 版本段）与 Codex 客户端版本解析共用。
/// </summary>
public sealed class ClientVersionTextTests
{
    [Theory]
    [InlineData("Codex Desktop/0.153.3 (Windows 10.0.19045; x86_64) unknown (Codex Desktop; 26.818.61809)", "0.153.3")]
    [InlineData("claude-cli/2.1.161 (external, cli)", "2.1.161")]
    [InlineData("opencode/1.15.0", "1.15.0")]
    [InlineData("Codex Desktop/0.149.0-alpha.4.3 (Windows 10.0.19045; x86_64)", "0.149.0-alpha.4.3")]
    [InlineData("Antigravity 1.10.4 something", "1.10.4")]
    [InlineData("Mozilla/5.0", "5.0")]
    public void ExtractVersion_takes_first_name_version_segment(string userAgent, string expected)
    {
        ClientVersionText.ExtractVersion(userAgent).Should().Be(expected);
    }

    [Theory]
    [InlineData(null)]
    [InlineData("")]
    [InlineData("no version here")]
    public void ExtractVersion_returns_null_when_unrecognized(string? text)
    {
        ClientVersionText.ExtractVersion(text).Should().BeNull();
    }

    [Fact]
    public void ReplaceVersion_replaces_only_first_version_and_keeps_rest()
    {
        const string ua = "Codex Desktop/0.153.3 (Windows 10.0.19045; x86_64) unknown (Codex Desktop; 26.818.61809)";
        var replaced = ClientVersionText.ReplaceVersion(ua, "0.160.0");
        replaced.Should().Be("Codex Desktop/0.160.0 (Windows 10.0.19045; x86_64) unknown (Codex Desktop; 26.818.61809)");
    }

    [Fact]
    public void ReplaceVersion_handles_prerelease_and_leading_whitespace()
    {
        ClientVersionText.ReplaceVersion("  claude-cli/2.1.161 (external)", "2.2.0-rc.1")
            .Should().Be("claude-cli/2.2.0-rc.1 (external)");
    }

    [Fact]
    public void ReplaceVersion_returns_original_when_no_version()
    {
        const string text = "no version here";
        ClientVersionText.ReplaceVersion(text, "1.0.0").Should().Be(text);
    }

    [Fact]
    public void Antigravity_cli_version_update_keeps_build_number_and_identity_fields()
    {
        const string ua = "antigravity/cli/1.5.14 (aidev_client; os_type=windows; arch=amd64; cl=1026970498; auth_method=consumer)";
        ClientVersionText.ExtractVersion(ua).Should().Be("1.5.14");
        ClientVersionText.ReplaceProductVersions(ua, "1.5.14", "1.5.15")
            .Should().Be("antigravity/cli/1.5.15 (aidev_client; os_type=windows; arch=amd64; cl=1026970498; auth_method=consumer)");
        ClientVersionText.CompareVersions("1.5.12", "1.5.14").Should().BeNegative("a stale changelog must not propose a downgrade");
    }

    [Fact]
    public void ReplaceProductVersions_replaces_every_product_version_segment_in_workbuddy_ua()
    {
        // WorkBuddy 三段式 UA：产品版本出现两次，CLI 版本段不得误伤。
        const string ua = "WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0";
        ClientVersionText.ReplaceProductVersions(ua, "5.9.3", "5.9.4")
            .Should().Be("WorkBuddy/5.9.4 WorkBuddy/5.9.4 CLI/2.165.0");
    }

    [Fact]
    public void ReplaceProductVersions_keeps_dependency_and_os_versions_untouched()
    {
        const string ua = "Codex Desktop/0.153.3 (Windows 10.0.19045; x86_64) unknown (Codex Desktop; 26.818.61809)";
        ClientVersionText.ReplaceProductVersions(ua, "0.153.3", "0.160.0")
            .Should().Be("Codex Desktop/0.160.0 (Windows 10.0.19045; x86_64) unknown (Codex Desktop; 26.818.61809)");
    }

    [Fact]
    public void ReplaceProductVersions_only_touches_segments_equal_to_current_version()
    {
        const string ua = "WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0";
        // 以 CLI 版本为当前版本时只替换 CLI 段，两个产品版本段原样保留。
        ClientVersionText.ReplaceProductVersions(ua, "2.165.0", "2.166.0")
            .Should().Be("WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.166.0");
        // 完全不匹配任何段时原文返回。
        ClientVersionText.ReplaceProductVersions(ua, "9.9.9", "1.0.0").Should().Be(ua);
    }

    [Theory]
    [InlineData("0.153.3", "0.153.0", 1)]
    [InlineData("0.153.0", "0.153.3", -1)]
    [InlineData("0.153.0", "0.153.0", 0)]
    [InlineData("0.153", "0.153.0", 0)]           // 缺失段按 0 处理
    [InlineData("0.153.0-alpha.1", "0.153.0", -1)] // prerelease 低于正式版
    [InlineData("0.153.0", "0.153.0-alpha.1", 1)]
    [InlineData("v1.2.3", "1.2.3", 0)]             // v 前缀忽略
    [InlineData("1.10.0", "1.9.0", 1)]             // 数值比较，非字符串
    [InlineData(null, "1.0.0", -1)]
    public void CompareVersions_orders_correctly(string? a, string? b, int expectedSign)
    {
        var result = ClientVersionText.CompareVersions(a, b);
        Math.Sign(result).Should().Be(expectedSign);
    }
}
