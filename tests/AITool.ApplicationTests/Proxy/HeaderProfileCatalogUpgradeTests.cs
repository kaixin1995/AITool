using System.Text.Json;
using AITool.Application.Proxy;
using AITool.Domain.Sites;
using AITool.Infrastructure.Proxy;
using FluentAssertions;
using Xunit;

namespace AITool.ApplicationTests.Proxy;

/// <summary>
/// 请求头目录升级与存量回填单元测试。
/// 重点验证 EnsureBuiltInHeaderPresent 对 WorkBuddy 存量档案的补全行为：
/// 仅补缺失键（包括空字典）、非法 JSON/空 HeadersJson 不动且不抛、显式 false 保留。
/// </summary>
public sealed class HeaderProfileCatalogUpgradeTests
{
    [Fact]
    public void Existing_catalog_gets_desktop_profile_without_replacing_edited_cli_profile()
    {
        var cli = new HeaderProfile { Key = ClientEmulationConstants.Antigravity, IsBuiltIn = true, HeadersJson = "{\"User-Agent\":\"custom-cli/1.2.3\"}" };
        var profiles = new List<HeaderProfile> { cli };
        var upgrade = typeof(HeaderProfileCatalogService).GetMethod(
            "EnsureBuiltInDefaults", System.Reflection.BindingFlags.NonPublic | System.Reflection.BindingFlags.Static)!;
        upgrade.Invoke(null, new object[] { profiles });
        upgrade.Invoke(null, new object[] { profiles });

        cli.HeadersJson.Should().Contain("custom-cli/1.2.3");
        var desktop = profiles.Should().ContainSingle(x => x.Key == ClientEmulationConstants.AntigravityDesktop).Subject;
        desktop.IsBuiltIn.Should().BeTrue();
        desktop.IsEnabled.Should().BeTrue();
        JsonSerializer.Deserialize<Dictionary<string, string>>(desktop.HeadersJson!)
            .Should().BeEquivalentTo(ClientEmulationEngine.AntigravityDesktopHeaders());
    }

    [Fact]
    public void Cli_known_untouched_default_upgrades_without_reenabling_or_changing_identity()
    {
        var id = Guid.NewGuid();
        var cli = new HeaderProfile
        {
            Id = id, Key = "Antigravity", IsBuiltIn = true, IsEnabled = false,
            HeadersJson = "{\"user-agent\":\"antigravity/cli/1.1.20 (aidev_client; os_type=windows; arch=amd64; cl=970154694; auth_method=consumer)\"}"
        };
        var profiles = new List<HeaderProfile> { cli };
        var upgrade = typeof(HeaderProfileCatalogService).GetMethod("EnsureBuiltInDefaults", System.Reflection.BindingFlags.NonPublic | System.Reflection.BindingFlags.Static)!;
        upgrade.Invoke(null, new object[] { profiles });
        upgrade.Invoke(null, new object[] { profiles });
        cli.Id.Should().Be(id);
        cli.IsEnabled.Should().BeFalse();
        JsonSerializer.Deserialize<Dictionary<string, string>>(cli.HeadersJson!)
            .Should().BeEquivalentTo(ClientEmulationEngine.AntigravityCliHeaders());
        profiles.Should().ContainSingle(x => x.Key == "Antigravity");
    }

    [Theory]
    [InlineData("{\"User-Agent\":\"antigravity/cli/1.1.20 (aidev_client; os_type=windows; arch=amd64; cl=970154694; auth_method=consumer)\",\"Accept-Encoding\":\"\"}", false)]
    [InlineData("{\"User-Agent\":\"custom-cli/9.0.0\",\"x-goog-api-client\":\"custom\"}", false)]
    [InlineData("{\"User-Agent\":\"antigravity/cli/1.1.20 (aidev_client; os_type=windows; arch=amd64; cl=970154694; auth_method=consumer)\"}", true)]
    [InlineData("{\"User-Agent\":\"antigravity/cli/1.5.15\"}", false)]
    [InlineData("invalid json", false)]
    public void Cli_edited_or_invalid_profile_is_not_replaced(string json, bool explicitlyEdited)
    {
        var profile = new HeaderProfile { Key = "Antigravity", IsBuiltIn = true, HeadersJson = json, UpdatedAt = explicitlyEdited ? DateTimeOffset.UtcNow : null };
        var upgrade = typeof(HeaderProfileCatalogService).GetMethod("EnsureBuiltInDefaults", System.Reflection.BindingFlags.NonPublic | System.Reflection.BindingFlags.Static)!;
        upgrade.Invoke(null, new object[] { new List<HeaderProfile> { profile } });
        profile.HeadersJson.Should().Be(json);
    }

    [Fact]
    public void Edited_desktop_profile_is_not_overwritten_by_legacy_header_heuristic()
    {
        const string headers = """{"User-Agent":"antigravity/hub/2.35.0","x-goog-api-client":"edited"}""";
        var profile = new HeaderProfile { Key = ClientEmulationConstants.AntigravityDesktop, IsBuiltIn = true, HeadersJson = headers };
        var upgrade = typeof(HeaderProfileCatalogService).GetMethod("EnsureBuiltInDefaults", System.Reflection.BindingFlags.NonPublic | System.Reflection.BindingFlags.Static)!;
        upgrade.Invoke(null, new object[] { new List<HeaderProfile> { profile } });
        profile.HeadersJson.Should().Be(headers);
    }

    [Fact]
    public void EnsureBuiltInHeaderPresent_Adds_Key_When_Missing_And_Preserves_Other_Headers()
    {
        var original = new Dictionary<string, string>
        {
            ["User-Agent"] = "WorkBuddy/Custom-UA",
            ["X-IDE-Name"] = "WorkBuddy"
        };
        var profile = new HeaderProfile
        {
            Key = ClientEmulationConstants.WorkBuddy,
            IsBuiltIn = true,
            HeadersJson = JsonSerializer.Serialize(original)
        };

        var modified = HeaderProfileCatalogService.EnsureBuiltInHeaderPresent(
            profile,
            ProxyForwardService.ForceStreamHeader,
            "true");

        modified.Should().BeTrue();
        var parsed = JsonSerializer.Deserialize<Dictionary<string, string>>(profile.HeadersJson);
        parsed.Should().NotBeNull();
        parsed![ProxyForwardService.ForceStreamHeader].Should().Be("true");
        parsed["User-Agent"].Should().Be("WorkBuddy/Custom-UA");
        parsed["X-IDE-Name"].Should().Be("WorkBuddy");
    }

    [Fact]
    public void EnsureBuiltInHeaderPresent_Does_Not_Modify_When_Key_Already_Exists_With_Explicit_False()
    {
        var original = new Dictionary<string, string>
        {
            ["User-Agent"] = "WorkBuddy/Custom-UA",
            [ProxyForwardService.ForceStreamHeader] = "false"
        };
        var originalJson = JsonSerializer.Serialize(original);
        var profile = new HeaderProfile
        {
            Key = ClientEmulationConstants.WorkBuddy,
            IsBuiltIn = true,
            HeadersJson = originalJson
        };

        var modified = HeaderProfileCatalogService.EnsureBuiltInHeaderPresent(
            profile,
            ProxyForwardService.ForceStreamHeader,
            "true");

        modified.Should().BeFalse();
        profile.HeadersJson.Should().Be(originalJson);
        var parsed = JsonSerializer.Deserialize<Dictionary<string, string>>(profile.HeadersJson);
        parsed![ProxyForwardService.ForceStreamHeader].Should().Be("false");
    }

    [Fact]
    public void EnsureBuiltInHeaderPresent_Adds_ForceStream_To_Empty_Dictionary()
    {
        var profile = new HeaderProfile
        {
            Key = ClientEmulationConstants.WorkBuddy,
            IsBuiltIn = true,
            HeadersJson = "{}"
        };

        var modified = HeaderProfileCatalogService.EnsureBuiltInHeaderPresent(
            profile,
            ProxyForwardService.ForceStreamHeader,
            "true");

        modified.Should().BeTrue();
        var parsed = JsonSerializer.Deserialize<Dictionary<string, string>>(profile.HeadersJson);
        parsed.Should().ContainSingle()
            .Which.Should().Be(new KeyValuePair<string, string>(ProxyForwardService.ForceStreamHeader, "true"));

        var upgradedJson = profile.HeadersJson;
        HeaderProfileCatalogService.EnsureBuiltInHeaderPresent(
            profile, ProxyForwardService.ForceStreamHeader, "true").Should().BeFalse();
        profile.HeadersJson.Should().Be(upgradedJson);
    }

    [Fact]
    public void EnsureBuiltInDefaults_Upgrades_Existing_Empty_WorkBuddy_Profile()
    {
        var profile = new HeaderProfile
        {
            Key = ClientEmulationConstants.WorkBuddy,
            IsBuiltIn = true,
            HeadersJson = "{}"
        };
        var profiles = new List<HeaderProfile> { profile };
        var upgrade = typeof(HeaderProfileCatalogService).GetMethod(
            "EnsureBuiltInDefaults", System.Reflection.BindingFlags.NonPublic | System.Reflection.BindingFlags.Static);

        upgrade.Should().NotBeNull();
        upgrade!.Invoke(null, new object[] { profiles });

        var parsed = JsonSerializer.Deserialize<Dictionary<string, string>>(profile.HeadersJson);
        parsed.Should().ContainSingle()
            .Which.Should().Be(new KeyValuePair<string, string>(ProxyForwardService.ForceStreamHeader, "true"));
    }

    [Fact]
    public void EnsureBuiltInHeaderPresent_Ignores_Invalid_Json_Without_Throwing()
    {
        const string badJson = "not a valid json {";
        var profile = new HeaderProfile
        {
            Key = ClientEmulationConstants.WorkBuddy,
            IsBuiltIn = true,
            HeadersJson = badJson
        };

        var modified = HeaderProfileCatalogService.EnsureBuiltInHeaderPresent(
            profile,
            ProxyForwardService.ForceStreamHeader,
            "true");

        modified.Should().BeFalse();
        profile.HeadersJson.Should().Be(badJson);
    }

    [Fact]
    public void EnsureBuiltInHeaderPresent_Ignores_Null_Or_Empty_HeadersJson()
    {
        var profileNull = new HeaderProfile { Key = ClientEmulationConstants.WorkBuddy, HeadersJson = null };
        var modifiedNull = HeaderProfileCatalogService.EnsureBuiltInHeaderPresent(
            profileNull,
            ProxyForwardService.ForceStreamHeader,
            "true");
        modifiedNull.Should().BeFalse();

        var profileEmpty = new HeaderProfile { Key = ClientEmulationConstants.WorkBuddy, HeadersJson = "   " };
        var modifiedEmpty = HeaderProfileCatalogService.EnsureBuiltInHeaderPresent(
            profileEmpty,
            ProxyForwardService.ForceStreamHeader,
            "true");
        modifiedEmpty.Should().BeFalse();
    }
}
