using System.Security.Cryptography;
using System.Text.Json;
using AITool.Web.Services;
using FluentAssertions;
using Microsoft.Extensions.Configuration;
using Microsoft.Extensions.FileProviders;
using Microsoft.Extensions.Hosting;

namespace AITool.IntegrationTests.Auth;

public sealed class LocalAuthSettingsTests : IDisposable
{
    private readonly string _root = Path.Combine(Path.GetTempPath(), "aitool-auth-test-" + Guid.NewGuid().ToString("N"));
    private string SettingsPath => Path.Combine(_root, ".aitool-auth.json");
    public LocalAuthSettingsTests() => Directory.CreateDirectory(_root);
    private LocalAuthSettings Settings(params (string Key, string? Value)[] values) => new(
        new ConfigurationBuilder().AddInMemoryCollection(values.ToDictionary(x => x.Key, x => x.Value)).Build(), new EnvironmentStub(_root));

    [Fact]
    public void New_deployments_generate_distinct_keys_and_restarts_reuse_the_same_key()
    {
        var first = Settings().ResolveSigningKey();
        first.Length.Should().BeGreaterThanOrEqualTo(32);
        Settings().ResolveSigningKey().Should().Be(first);
        var other = Path.Combine(_root, "other.json");
        Settings(("AuthSecurity:LocalSettingsPath", other)).ResolveSigningKey().Should().NotBe(first);
        if (!OperatingSystem.IsWindows()) File.GetUnixFileMode(SettingsPath).Should().Be(UnixFileMode.UserRead | UnixFileMode.UserWrite);
    }

    [Fact]
    public void Explicit_key_is_honored_and_short_key_is_rejected()
    {
        var key = Convert.ToBase64String(RandomNumberGenerator.GetBytes(48));
        Settings(("Jwt:SigningKey", key)).ResolveSigningKey().Should().Be(key);
        File.Exists(SettingsPath).Should().BeFalse();
        var weak = () => Settings(("Jwt:SigningKey", "weak")).ResolveSigningKey();
        weak.Should().Throw<InvalidOperationException>();
    }

    [Fact]
    public void Corrupt_local_file_fails_closed_without_replacing_the_bytes()
    {
        File.WriteAllText(SettingsPath, "not-json");
        var read = () => Settings().ResolveSigningKey();
        read.Should().Throw<InvalidOperationException>();
        File.ReadAllText(SettingsPath).Should().Be("not-json");
    }

    [Fact]
    public async Task Initialization_is_exclusive_and_never_writes_password_into_distributable_settings()
    {
        File.WriteAllText(Path.Combine(_root, "appsettings.json"), "{}");
        var local = Settings();
        var key = local.ResolveSigningKey();
        var results = await Task.WhenAll(Enumerable.Range(0, 6).Select(_ => Task.Run(() => Settings().TrySetInitialPassword("local-password"))));
        results.Count(x => x).Should().Be(1);
        PasswordHasher.Verify("local-password", Settings().GetPasswordHash(), out _).Should().BeTrue();
        Settings().ResolveSigningKey().Should().Be(key);
        File.ReadAllText(Path.Combine(_root, "appsettings.json")).Should().Be("{}");
    }

    [Fact]
    public void Explicit_deployment_password_hash_takes_precedence_over_local_settings()
    {
        var config = new ConfigurationBuilder().AddInMemoryCollection(new Dictionary<string, string?>
        { ["AdminAuth:PasswordHash"] = "5f4dcc3b5aa765d61d8327deb882cf99" }).Build();
        var local = new LocalAuthSettings(config, new EnvironmentStub(_root));
        local.SavePasswordHash(PasswordHasher.Hash("updated-password"));
        PasswordHasher.Verify("password", local.GetPasswordHash(), out _).Should().BeTrue();
        config["AdminAuth:PasswordHash"].Should().Be("5f4dcc3b5aa765d61d8327deb882cf99");
    }

    public void Dispose() { if (Directory.Exists(_root)) Directory.Delete(_root, recursive: true); }
    private sealed class EnvironmentStub(string root) : IHostEnvironment
    {
        public string EnvironmentName { get; set; } = "Production";
        public string ApplicationName { get; set; } = "AITool.Tests";
        public string ContentRootPath { get; set; } = root;
        public IFileProvider ContentRootFileProvider { get; set; } = new NullFileProvider();
    }
}
