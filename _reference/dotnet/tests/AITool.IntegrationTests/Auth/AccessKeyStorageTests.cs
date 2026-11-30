using System.Net;
using System.Net.Http.Json;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using AITool.Infrastructure.Persistence;
using AITool.Web.Controllers.Admin;
using AITool.Web.Services;
using FluentAssertions;
using Microsoft.Extensions.DependencyInjection;

namespace AITool.IntegrationTests.Auth;

public sealed class AccessKeyStorageTests
{
    [Fact]
    public async Task New_access_key_is_returned_once_and_only_hash_is_persisted()
    {
        await using var factory = new AdminAuthWebApplicationFactory(Convert.ToHexString(MD5.HashData(Encoding.UTF8.GetBytes("local-test-password"))).ToLowerInvariant());
        using var client = factory.CreateClient();
        var login = await client.PostAsJsonAsync("/api/auth/login", new { password = "local-test-password" });
        using var auth = JsonDocument.Parse(await login.Content.ReadAsStringAsync());
        client.DefaultRequestHeaders.Authorization = new("Bearer", auth.RootElement.GetProperty("data").GetProperty("accessToken").GetString());
        var result = await client.PostAsJsonAsync("/api/admin/access-keys/create", new { keyName = "created-only-once" });
        result.StatusCode.Should().Be(HttpStatusCode.OK);
        var created = await result.Content.ReadFromJsonAsync<CreateAccessKeyResult>();
        created!.PlainKey.Should().StartWith("sk-");
        using var scope = factory.Services.CreateScope();
        var database = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        var stored = await database.ProxyAccessKeys.InSingleAsync(created.KeyId);
        stored!.PlainKey.Should().BeEmpty();
        stored.AccessKeyHash.Should().Be(Convert.ToHexString(SHA256.HashData(Encoding.UTF8.GetBytes(created.PlainKey))));
        (await scope.ServiceProvider.GetRequiredService<ProxyRequestMetadataCache>()
            .ValidateAccessKeyAsync(created.PlainKey, default)).Should().NotBeNull();
        (await client.GetAsync($"/api/admin/access-keys/{created.KeyId}/plain")).StatusCode.Should().Be(HttpStatusCode.Gone);
        (await client.GetStringAsync("/api/admin/access-keys")).Should().NotContain(created.PlainKey);
    }

    [Fact]
    public void Legacy_startup_migration_removes_plaintext_without_changing_ids_hash_or_permissions()
    {
        var file = Path.Combine(Path.GetTempPath(), "aitool-access-migration-" + Guid.NewGuid().ToString("N") + ".db");
        var services = new ServiceCollection();
        services.AddSqlSugar("Data Source=" + file);
        using var provider = services.BuildServiceProvider();
        var db = provider.GetRequiredService<AppDbContext>();
        SqlSugarSetup.InitializeDatabase(db.Client);
        var key = new AITool.Domain.Proxy.ProxyAccessKey { KeyName = "legacy", PlainKey = "legacy-test-only-key",
            AccessKeyHash = Convert.ToHexString(SHA256.HashData(Encoding.UTF8.GetBytes("legacy-test-only-key"))),
            IsEnabled = false, AllowedRouteNames = "[\"limited\"]" };
        db.ProxyAccessKeys.Add(key);
        SqlSugarSetup.InitializeDatabase(db.Client);
        var stored = db.Client.Queryable<AITool.Domain.Proxy.ProxyAccessKey>().InSingle(key.Id);
        stored.PlainKey.Should().BeEmpty();
        stored.AccessKeyHash.Should().Be(key.AccessKeyHash);
        stored.IsEnabled.Should().BeFalse();
        stored.AllowedRouteNames.Should().Be(key.AllowedRouteNames);
    }
}
