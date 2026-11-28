using System.Text.Json;
using AITool.Application.Proxy;
using AITool.Application.UsageLogs;
using AITool.Domain.Detection;
using AITool.Domain.Models;
using AITool.Domain.Operations;
using AITool.Domain.Proxy;
using AITool.Domain.SiteCatalog;
using AITool.Domain.Sites;
using AITool.Infrastructure.Health;
using AITool.Infrastructure.Persistence;
using AITool.Infrastructure.Scheduling;
using AITool.Infrastructure.Sites;
using AITool.Web.Controllers.Admin;
using AITool.Web.Services;
using FluentAssertions;
using Microsoft.AspNetCore.Mvc;
using Microsoft.Extensions.DependencyInjection;
using SqlSugar;

namespace AITool.IntegrationTests.Services;

/// <summary>
/// 验证模型检测页（/detection 与 /detection#tasks）不受站点禁用（Site.IsEnabled = false）限制，
/// 同时严格保持模型启用、映射启用及正常路由/聊天转发对禁用站点的原有过滤口径。
/// </summary>
public sealed class DetectionPageDisabledSiteTests
{
    private static readonly JsonSerializerOptions WebJson = new(JsonSerializerDefaults.Web);

    [Fact]
    public async Task Matrix_and_probe_include_disabled_site_while_keeping_mapping_model_and_routing_filters()
    {
        using var fixture = new TestFixture();
        await fixture.SeedAsync();

        var matrixController = new DetectionApiController(
            fixture.Provider.GetRequiredService<IServiceScopeFactory>(),
            fixture.Provider.GetRequiredService<AdminBackgroundTaskQueue>());

        var matrixResult = await matrixController.GetMatrix(CancellationToken.None);
        var ok = matrixResult.Should().BeOfType<OkObjectResult>().Subject;
        using var matrixJson = JsonDocument.Parse(JsonSerializer.Serialize(ok.Value, WebJson));

        var modelGroups = matrixJson.RootElement.GetProperty("modelGroups").EnumerateArray().ToList();
        modelGroups.Should().ContainSingle("仅已启用模型应出现在检测矩阵中");

        var sites = modelGroups[0].GetProperty("sites").EnumerateArray().ToList();
        sites.Should().HaveCount(2, "已启用映射在启用站点和已禁用站点均应显示，但禁用的映射不得显示");

        var enabledRow = sites.Single(s => s.GetProperty("siteName").GetString() == "Enabled Site");
        enabledRow.GetProperty("siteIsEnabled").GetBoolean().Should().BeTrue();

        var disabledRow = sites.Single(s => s.GetProperty("siteName").GetString() == "Disabled Site");
        disabledRow.GetProperty("siteIsEnabled").GetBoolean().Should().BeFalse();
        disabledRow.GetProperty("mappingId").GetGuid().Should().Be(fixture.DisabledSiteEnabledMappingId);

        // 对已禁用站点的启用映射执行实时探测应正常发出上游请求并回填状态，同时不自动开启该站点。
        var probeAction = await matrixController.ProbeSingle(fixture.DisabledSiteEnabledMappingId, CancellationToken.None);
        var probeOk = probeAction.Should().BeOfType<OkObjectResult>().Subject;
        var probeItem = probeOk.Value.Should().BeOfType<ProbeResultItem>().Subject;
        probeItem.Status.Should().Be("success");
        probeItem.SiteName.Should().Be("Disabled Site");

        fixture.Forwarder.Requests.Should().ContainSingle();
        fixture.Forwarder.Requests[0].TargetBaseUrl.Should().Be("https://disabled.example.invalid");

        using (var verifyScope = fixture.Provider.CreateScope())
        {
            var verifyDb = verifyScope.ServiceProvider.GetRequiredService<AppDbContext>();
            var disabledSite = await verifyDb.Sites.FirstAsync(s => s.Id == fixture.DisabledSiteId, CancellationToken.None);
            disabledSite!.IsEnabled.Should().BeFalse("探测成功不应擅自改变站点启用开关");
            var probedMapping = await verifyDb.SiteModelMappings.FirstAsync(m => m.Id == fixture.DisabledSiteEnabledMappingId, CancellationToken.None);
            probedMapping!.LastStatus.Should().Be("success");
        }

        // 范围守卫：代理路由与聊天测试列表依然不得包含已禁用站点。
        var cache = fixture.Provider.GetRequiredService<ProxyRequestMetadataCache>();
        var chatTargets = await cache.GetChatTargetsAsync(CancellationToken.None);
        chatTargets.Select(t => t.SiteId).Should().BeEquivalentTo([fixture.EnabledSiteId]);
        var routeTargets = await cache.GetAllRouteTargetsAsync(CancellationToken.None);
        routeTargets.Select(t => t.SiteId).Should().BeEquivalentTo([fixture.EnabledSiteId]);
    }

    [Fact]
    public async Task Detection_tasks_include_disabled_site_targets_and_preserve_bound_task_mapping()
    {
        using var fixture = new TestFixture();
        await fixture.SeedAsync();

        var taskId = Guid.NewGuid();
        using (var seedScope = fixture.Provider.CreateScope())
        {
            var db = seedScope.ServiceProvider.GetRequiredService<AppDbContext>();
            await db.InsertAsync(new DetectionTask
            {
                Id = taskId,
                Name = "Monitor disabled site",
                IntervalSeconds = 60,
                IsEnabled = true,
                SiteModelMappingId = fixture.DisabledSiteEnabledMappingId
            }, CancellationToken.None);
        }

        using var scope = fixture.Provider.CreateScope();
        var controller = new DetectionTasksApiController(
            scope.ServiceProvider.GetRequiredService<AppDbContext>(),
            scope.ServiceProvider.GetRequiredService<DetectionTaskSchedulerService>());

        var listResult = await controller.List(CancellationToken.None);
        var ok = listResult.Should().BeOfType<OkObjectResult>().Subject;
        using var listJson = JsonDocument.Parse(JsonSerializer.Serialize(ok.Value, WebJson));
        var data = listJson.RootElement.GetProperty("data");

        var targets = data.GetProperty("availableTargets").EnumerateArray().ToList();
        targets.Should().HaveCount(2);
        var disabledTarget = targets.Single(t => t.GetProperty("mappingId").GetGuid() == fixture.DisabledSiteEnabledMappingId);
        disabledTarget.GetProperty("siteName").GetString().Should().Be("Disabled Site");
        disabledTarget.GetProperty("siteIsEnabled").GetBoolean().Should().BeFalse();

        var taskDto = data.GetProperty("tasks").EnumerateArray().Single(t => t.GetProperty("id").GetGuid() == taskId);
        taskDto.GetProperty("siteModelMappingId").GetGuid().Should().Be(fixture.DisabledSiteEnabledMappingId,
            "加载检测任务列表时不得因为站点处于禁用状态就误清空任务绑定的映射");
        taskDto.GetProperty("siteName").GetString().Should().Be("Disabled Site");
        taskDto.GetProperty("siteIsEnabled").GetBoolean().Should().BeFalse();

        var persistedTask = await scope.ServiceProvider.GetRequiredService<AppDbContext>()
            .DetectionTasks.InSingleAsync(taskId);
        persistedTask!.SiteModelMappingId.Should().Be(fixture.DisabledSiteEnabledMappingId);
    }

    private sealed class TestFixture : IDisposable
    {
        private readonly string _dbPath = Path.Combine(Path.GetTempPath(), $"aitool-detection-disabled-{Guid.NewGuid():N}.db");
        private readonly SqlSugarClient _client;
        private readonly SemaphoreSlim _writeLock = new(1, 1);
        public ServiceProvider Provider { get; }
        public RecordingForwardService Forwarder { get; } = new();
        public CapturingUsageLogService UsageLogs { get; } = new();

        public Guid EnabledSiteId { get; } = Guid.NewGuid();
        public Guid DisabledSiteId { get; } = Guid.NewGuid();
        public Guid EnabledModelId { get; } = Guid.NewGuid();
        public Guid DisabledModelId { get; } = Guid.NewGuid();
        public Guid EnabledSiteMappingId { get; } = Guid.NewGuid();
        public Guid DisabledSiteEnabledMappingId { get; } = Guid.NewGuid();
        public Guid DisabledSiteDisabledMappingId { get; } = Guid.NewGuid();

        public TestFixture()
        {
            _client = new SqlSugarClient(new ConnectionConfig
            {
                ConnectionString = $"Data Source={_dbPath};Pooling=False",
                DbType = DbType.Sqlite,
                IsAutoCloseConnection = true
            });
            SqlSugarSetup.InitializeDatabase(_client);

            var services = new ServiceCollection();
            services.AddLogging();
            services.AddMemoryCache();
            services.AddSingleton<ISqlSugarClient>(_client);
            services.AddSingleton(_writeLock);
            services.AddScoped<AppDbContext>();
            services.AddSingleton<ProxyRequestMetadataCache>();
            services.AddScoped<SiteKeySelector>();
            services.AddSingleton<IProxyForwardService>(Forwarder);
            services.AddSingleton<IUsageLogService>(UsageLogs);
            services.AddScoped<ModelHealthRequestService>();
            services.AddSingleton<AdminBackgroundTaskQueue>();
            services.AddSingleton<DetectionTaskSchedulerService>();
            Provider = services.BuildServiceProvider();
        }

        public async Task SeedAsync()
        {
            using var scope = Provider.CreateScope();
            var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();

            db.Sites.AddRange(
                new Site
                {
                    Id = EnabledSiteId,
                    Name = "Enabled Site",
                    BaseUrl = "https://enabled.example.invalid",
                    ApiKey = "sk-enabled",
                    SupportsOpenAi = true,
                    IsEnabled = true
                },
                new Site
                {
                    Id = DisabledSiteId,
                    Name = "Disabled Site",
                    BaseUrl = "https://disabled.example.invalid",
                    ApiKey = "sk-disabled",
                    SupportsOpenAi = true,
                    IsEnabled = false
                });

            db.ModelLibraryItems.AddRange(
                new ModelLibraryItem { Id = EnabledModelId, ModelName = "gpt-test", DisplayName = "gpt-test", IsEnabled = true },
                new ModelLibraryItem { Id = DisabledModelId, ModelName = "gpt-disabled", DisplayName = "gpt-disabled", IsEnabled = false });

            db.SiteModelMappings.AddRange(
                new SiteModelMapping
                {
                    Id = EnabledSiteMappingId,
                    SiteId = EnabledSiteId,
                    ModelLibraryItemId = EnabledModelId,
                    RemoteModelName = "gpt-test-enabled",
                    IsEnabled = true
                },
                new SiteModelMapping
                {
                    Id = DisabledSiteEnabledMappingId,
                    SiteId = DisabledSiteId,
                    ModelLibraryItemId = EnabledModelId,
                    RemoteModelName = "gpt-test-disabled-site",
                    IsEnabled = true
                },
                new SiteModelMapping
                {
                    Id = DisabledSiteDisabledMappingId,
                    SiteId = DisabledSiteId,
                    ModelLibraryItemId = EnabledModelId,
                    RemoteModelName = "gpt-test-disabled-mapping",
                    IsEnabled = false
                },
                new SiteModelMapping
                {
                    SiteId = DisabledSiteId,
                    ModelLibraryItemId = DisabledModelId,
                    RemoteModelName = "gpt-disabled-model",
                    IsEnabled = true
                });

            db.ProxyRouteRules.AddRange(
                new ProxyRouteRule
                {
                    ExternalModelName = "gpt-test",
                    UpstreamModelName = "gpt-test",
                    SiteId = EnabledSiteId,
                    SiteModelName = "gpt-test-enabled",
                    IsEnabled = true
                },
                new ProxyRouteRule
                {
                    ExternalModelName = "gpt-test",
                    UpstreamModelName = "gpt-test",
                    SiteId = DisabledSiteId,
                    SiteModelName = "gpt-test-disabled-site",
                    IsEnabled = true
                });

            db.SystemRuntimeSettings.Add(new SystemRuntimeSettings
            {
                Id = 1,
                DetectionRequestTimeoutSeconds = 10,
                DetectionRetryCount = 0,
                DetectionConcurrency = 2
            });

            await db.SaveChangesAsync();
        }

        public void Dispose()
        {
            Provider.Dispose();
            _client.Dispose();
            _writeLock.Dispose();
            foreach (var suffix in new[] { "", "-wal", "-shm" })
            {
                for (var attempt = 0; ; attempt++)
                {
                    try { File.Delete(_dbPath + suffix); break; }
                    catch (IOException) when (attempt < 20) { Thread.Sleep(50); }
                    catch (UnauthorizedAccessException) when (attempt < 20) { Thread.Sleep(50); }
                }
            }
        }
    }

    private sealed class RecordingForwardService : IProxyForwardService
    {
        public List<ProxyForwardRequest> Requests { get; } = [];

        public Task<ProxyForwardResult> ForwardAsync(ProxyForwardRequest request, CancellationToken cancellationToken = default)
        {
            Requests.Add(request);
            return Task.FromResult(new ProxyForwardResult
            {
                Success = true,
                StatusCode = 200,
                TotalDurationMs = 15,
                ResponseBody = "{\"choices\":[{\"message\":{\"content\":\"ok\"}}]}"
            });
        }

        public Task<ProxyForwardResult> ForwardStreamingAsync(
            ProxyForwardRequest request,
            Func<string, CancellationToken, Task> onSseDataAsync,
            CancellationToken cancellationToken = default) => throw new NotSupportedException();
    }

    private sealed class CapturingUsageLogService : IUsageLogService
    {
        public List<UsageLogEntry> Entries { get; } = [];

        public Task LogAsync(UsageLogEntry entry, CancellationToken cancellationToken = default)
        {
            Entries.Add(entry);
            return Task.CompletedTask;
        }
    }
}
