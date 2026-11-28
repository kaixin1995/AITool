using System.Collections.Concurrent;
using AITool.Domain.SiteCatalog;
using AITool.Infrastructure.Health;
using AITool.Infrastructure.Persistence;
using AITool.Web.Services;
using Microsoft.AspNetCore.Mvc;

namespace AITool.Web.Controllers.Admin;

/// <summary>
/// 单个站点映射的探测结果，记录探测状态、耗时和可能的错误信息。
/// </summary>
public sealed class ProbeResultItem
{
    /// <summary>
    /// 映射标识。
    /// </summary>
    public Guid MappingId { get; set; }
    /// <summary>
    /// 站点名称。
    /// </summary>
    public string SiteName { get; set; } = string.Empty;
    /// <summary>
    /// 远端模型名称。
    /// </summary>
    public string RemoteModelName { get; set; } = string.Empty;
    /// <summary>
    /// 探测状态。
    /// </summary>
    public string Status { get; set; } = string.Empty;
    /// <summary>
    /// 耗时（毫秒）。
    /// </summary>
    public int? DurationMs { get; set; }
    /// <summary>
    /// 错误信息。
    /// </summary>
    public string? Error { get; set; }
}

/// <summary>
/// 批量探测任务的进度信息，用于前端轮询展示任务完成状态和各映射的探测结果。
/// </summary>
public sealed class ProbeProgress
{
    /// <summary>
    /// 任务标识。
    /// </summary>
    public string TaskId { get; set; } = string.Empty;
    /// <summary>
    /// 总任务数。
    /// </summary>
    public int Total { get; set; }
    /// <summary>
    /// 已完成任务数。
    /// </summary>
    public int Completed { get; set; }
    /// <summary>
    /// 是否已完成。
    /// </summary>
    public bool IsCompleted { get; set; }
    /// <summary>
    /// 全部探测结果。
    /// </summary>
    public List<ProbeResultItem> AllResults { get; set; } = [];
    /// <summary>
    /// 上次已返回的结果数。
    /// </summary>
    public int LastReportedCount { get; set; }

    /// <summary>
    /// 任务创建时间，用于清理失联任务。
    /// </summary>
    public DateTimeOffset CreatedAt { get; set; } = DateTimeOffset.UtcNow;

    /// <summary>
    /// 任务完成时间，用于保留最终进度一段时间。
    /// </summary>
    public DateTimeOffset? CompletedAt { get; set; }

    /// <summary>
    /// 追加一条结果并推进进度。
    /// </summary>
    public void AddResult(ProbeResultItem result)
    {
        lock (this)
        {
            AllResults.Add(result);
            Completed++;
        }
    }

    /// <summary>
    /// 取出自上次轮询以来新增的结果。
    /// </summary>
    public IReadOnlyList<ProbeResultItem> TakeNewResults()
    {
        lock (this)
        {
            var newResults = AllResults.Skip(LastReportedCount).ToList();
            LastReportedCount = AllResults.Count;
            return newResults;
        }
    }
}

/// <summary>
/// 模型探测控制器，提供单个映射探测、按模型批量探测和全量探测功能。
/// </summary>
[ApiController]
[Route("api/admin/detection")]
public sealed class DetectionApiController : ControllerBase
{
    /// <summary>
    /// 服务作用域工厂。
    /// </summary>
    private readonly IServiceScopeFactory _scopeFactory;
    /// <summary>
    /// 管理后台长任务队列。
    /// </summary>
    private readonly AdminBackgroundTaskQueue _taskQueue;
    /// <summary>
    /// 探测进度缓存。
    /// </summary>
    private static readonly ConcurrentDictionary<string, ProbeProgress> _progressStore = new();

    /// <summary>
    /// 创建模型探测控制器。
    /// </summary>
    public DetectionApiController(IServiceScopeFactory scopeFactory, AdminBackgroundTaskQueue taskQueue)
    {
        _scopeFactory = scopeFactory;
        _taskQueue = taskQueue;
    }

    /// <summary>
    /// 获取模型检测矩阵（按模型分组，展示每个站点映射的最新检测状态）。
    /// 迁移自 Detection/Index.cshtml.cs 的 OnGetAsync。
    /// 数据源：ProxyUsageLogs 中 IsFinalResult=true 的记录，按 (TargetSiteId, RequestModel) 取最新。
    /// </summary>
    [HttpGet("matrix")]
    public async Task<IActionResult> GetMatrix(CancellationToken cancellationToken)
    {
        using var scope = _scopeFactory.CreateScope();
        var dbContext = scope.ServiceProvider.GetRequiredService<AppDbContext>();

        // 只取最近 7 天的最终结果日志（避免全表加载），按 (站点, 请求模型) 取最新一条。
        var recentCutoff = DateTimeOffset.UtcNow.AddDays(-7);
        // 矩阵只需要以下字段，避免加载日志中的请求体、错误详情等大字段。
        var recentLogs = await dbContext.ProxyUsageLogs
            .Where(x => x.IsFinalResult && x.RequestedAt >= recentCutoff)
            .Select(x => new
            {
                x.TargetSiteId,
                x.RequestModel,
                x.Status,
                x.RequestedAt,
                x.TotalDurationMs
            })
            .ToListAsync(cancellationToken);
        var latestLogs = recentLogs
            .GroupBy(d => (d.TargetSiteId, d.RequestModel))
            .ToDictionary(g => g.Key, g => g.OrderByDescending(d => d.RequestedAt).First());

        // 只加载启用的模型与启用的映射；站点不受 IsEnabled 限制，
        // 以便在模型检测页先探测已禁用站点的可用性后再决定是否开启站点。
        var models = (await dbContext.ModelLibraryItems
            .Where(m => m.IsEnabled)
            .ToListAsync(cancellationToken))
            .ToDictionary(m => m.Id);
        var sites = (await dbContext.Sites
            .ToListAsync(cancellationToken))
            .ToDictionary(s => s.Id);
        var mappings = await dbContext.SiteModelMappings
            .Where(m => m.IsEnabled)
            .ToListAsync(cancellationToken);

        // 静默丢弃孤儿映射（指向已删除模型或站点），不解绑不删除。
        var modelGroups = mappings
            .Where(m => models.ContainsKey(m.ModelLibraryItemId) && sites.ContainsKey(m.SiteId))
            .GroupBy(m => m.ModelLibraryItemId)
            .Select(g =>
            {
                var model = models[g.Key];
                return new
                {
                    modelLibraryItemId = g.Key,
                    modelName = model.ModelName,
                    displayName = model.ModelName,
                    sites = g.Select(m =>
                    {
                        latestLogs.TryGetValue((m.SiteId, model.ModelName), out var log);
                        var site = sites[m.SiteId];
                        return new
                        {
                            mappingId = m.Id,
                            siteName = site.Name,
                            siteIsEnabled = site.IsEnabled,
                            remoteModelName = m.RemoteModelName,
                            lastStatus = log?.Status ?? m.LastStatus,
                            lastCheckedAt = log?.RequestedAt,
                            lastDurationMs = log?.TotalDurationMs
                        };
                    }).OrderBy(s => s.siteName).ToList()
                };
            })
            .OrderBy(g => g.displayName)
            .ToList();

        var filterModels = modelGroups
            .Select(g => new { id = g.modelLibraryItemId, displayName = g.displayName })
            .OrderBy(m => m.displayName)
            .ToList();

        return Ok(new { modelGroups, filterModels });
    }

    /// <summary>
    /// 探测单个映射。
    /// </summary>
    [HttpPost("probe/{mappingId}")]
    public async Task<IActionResult> ProbeSingle(Guid mappingId, CancellationToken cancellationToken)
    {
        using var scope = _scopeFactory.CreateScope();
        var requestService = scope.ServiceProvider.GetRequiredService<ModelHealthRequestService>();

        var result = await requestService.ProbeMappingAsync(mappingId, "detection-manual", cancellationToken);
        if (result.MappingId == Guid.Empty || (result.Status == "fail" && string.Equals(result.ErrorMessage, "映射不存在", StringComparison.Ordinal)))
        {
            return NotFound(new { message = "映射不存在" });
        }

        return Ok(new ProbeResultItem
        {
            MappingId = result.MappingId,
            SiteName = result.SiteName,
            RemoteModelName = result.RemoteModelName,
            Status = result.Status,
            DurationMs = result.DurationMs,
            Error = result.ErrorMessage
        });
    }

    /// <summary>
    /// 探测指定模型的全部映射。
    /// </summary>
    [HttpPost("probe-model/{modelId}")]
    public IActionResult ProbeModel(Guid modelId)
    {
        PurgeExpiredProgress();
        var taskId = Guid.NewGuid().ToString("N")[..8];

        using var scope = _scopeFactory.CreateScope();
        var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        var mappings = db.SiteModelMappings
            .Where(m => m.ModelLibraryItemId == modelId)
            .ToList();

        var progress = new ProbeProgress
        {
            TaskId = taskId,
            Total = mappings.Count
        };
        _progressStore[taskId] = progress;

        var scopeFactory = _scopeFactory;
        var mappingSnapshot = mappings.ToArray();
        if (!_taskQueue.TryQueue(queueCancellationToken => RunProbeAsync(
                scopeFactory,
                taskId,
                mappingSnapshot,
                queueCancellationToken)))
        {
            _progressStore.TryRemove(taskId, out _);
            return StatusCode(StatusCodes.Status429TooManyRequests, new { message = "后台探测任务较多，请稍后重试" });
        }

        return Ok(new { taskId });
    }

    /// <summary>
    /// 探测全部映射。
    /// </summary>
    [HttpPost("probe-all")]
    public IActionResult ProbeAll()
    {
        PurgeExpiredProgress();
        var taskId = Guid.NewGuid().ToString("N")[..8];

        using var scope = _scopeFactory.CreateScope();
        var db = scope.ServiceProvider.GetRequiredService<AppDbContext>();
        var mappings = db.SiteModelMappings.ToList();

        var progress = new ProbeProgress
        {
            TaskId = taskId,
            Total = mappings.Count
        };
        _progressStore[taskId] = progress;

        var scopeFactory = _scopeFactory;
        var mappingSnapshot = mappings.ToArray();
        if (!_taskQueue.TryQueue(queueCancellationToken => RunProbeAsync(
                scopeFactory,
                taskId,
                mappingSnapshot,
                queueCancellationToken)))
        {
            _progressStore.TryRemove(taskId, out _);
            return StatusCode(StatusCodes.Status429TooManyRequests, new { message = "后台探测任务较多，请稍后重试" });
        }

        return Ok(new { taskId });
    }

    /// <summary>
    /// 获取探测进度。
    /// </summary>
    [HttpGet("progress/{taskId}")]
    public IActionResult GetProgress(string taskId)
    {
        PurgeExpiredProgress();

        if (!_progressStore.TryGetValue(taskId, out var progress))
        {
            return NotFound(new { message = "任务不存在" });
        }

        // 取出上次报告后新增的结果
        var newResults = progress.TakeNewResults();

        return Ok(new
        {
            progress.TaskId,
            progress.Total,
            progress.Completed,
            progress.IsCompleted,
            NewResults = newResults
        });
    }

    /// <summary>
    /// 保留已完成任务一段时间供前端轮询，并清理失联任务，避免静态字典无限增长。
    /// </summary>
    private static void PurgeExpiredProgress()
    {
        var now = DateTimeOffset.UtcNow;
        var completedCutoff = now.AddMinutes(-10);
        var staleCutoff = now.AddHours(-1);

        foreach (var pair in _progressStore)
        {
            var progress = pair.Value;
            var expired = progress.IsCompleted
                ? progress.CompletedAt is { } completedAt && completedAt <= completedCutoff
                : progress.CreatedAt <= staleCutoff;
            if (expired)
            {
                _progressStore.TryRemove(pair.Key, out _);
            }
        }
    }

    private static async Task RunProbeAsync(
        IServiceScopeFactory scopeFactory,
        string taskId,
        IReadOnlyList<SiteModelMapping> mappings,
        CancellationToken cancellationToken)
    {
        try
        {
            using var workScope = scopeFactory.CreateScope();
            var requestService = workScope.ServiceProvider.GetRequiredService<ModelHealthRequestService>();

            foreach (var mapping in mappings)
            {
                try
                {
                    var result = await requestService.ProbeMappingAsync(mapping.Id, "detection-manual", cancellationToken);
                    AddProbeResult(taskId, new ProbeResultItem
                    {
                        MappingId = result.MappingId,
                        SiteName = result.SiteName,
                        RemoteModelName = result.RemoteModelName,
                        Status = result.Status,
                        DurationMs = result.DurationMs,
                        Error = result.ErrorMessage
                    });
                }
                catch (Exception ex)
                {
                    AddProbeResult(taskId, new ProbeResultItem
                    {
                        MappingId = mapping.Id,
                        RemoteModelName = mapping.RemoteModelName,
                        Status = "fail",
                        Error = ex.Message
                    });
                }
            }
        }
        finally
        {
            if (_progressStore.TryGetValue(taskId, out var progress))
            {
                lock (progress)
                {
                    progress.IsCompleted = true;
                    progress.CompletedAt = DateTimeOffset.UtcNow;
                }
            }
        }
    }

    private static void AddProbeResult(string taskId, ProbeResultItem result)
    {
        if (_progressStore.TryGetValue(taskId, out var progress))
        {
            progress.AddResult(result);
        }
    }
}
