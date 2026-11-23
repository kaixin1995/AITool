using AITool.Web.Services;
using FluentAssertions;
using Microsoft.Extensions.Configuration;

namespace AITool.IntegrationTests.Services;

public sealed class ServerBindSettingsTests
{
    private static IConfiguration Build(params (string Key, string? Value)[] values) =>
        new ConfigurationBuilder().AddInMemoryCollection(values.ToDictionary(x => x.Key, x => x.Value)).Build();

    [Fact]
    public void Legacy_port_only_configuration_retains_all_ipv4_interfaces()
    {
        var configuration = Build(("Server:Port", "5029"));
        ServerBindSettings.ResolveAddress(configuration).Should().Be("0.0.0.0");
        ServerBindSettings.ResolveDefaultUrl(configuration, 5029).Should().Be("http://0.0.0.0:5029");
    }

    [Theory]
    [InlineData("127.0.0.1")]
    [InlineData("192.168.3.8")]
    public void Explicit_address_remains_supported(string address)
    {
        var configuration = Build(("Server:BindAddress", address));
        ServerBindSettings.ResolveDefaultUrl(configuration, 5029).Should().Be($"http://{address}:5029");
    }

    [Fact]
    public void Explicit_aspnet_urls_are_not_overridden()
    {
        var configuration = Build(("urls", "http://127.0.0.1:5030"), ("Server:BindAddress", "0.0.0.0"));
        ServerBindSettings.ResolveDefaultUrl(configuration, 5029).Should().BeNull();
    }
}
