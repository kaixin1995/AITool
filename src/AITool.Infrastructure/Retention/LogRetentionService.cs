using AITool.Application.Common;
using AITool.Domain.Operations;
using AITool.Domain.Proxy;
using AITool.Infrastructure.Persistence;

namespace AITool.Infrastructure.Retention;

/// <summary>
/// 日志保留策略服务实现，按运行时配置清理使用日志并回写结果
/// </summary>
public sealed class LogRetentionService : ILogRetentionService
{
    /// <summary>
    /// 数据库上下文，用于查询和删除过期使用日志
    /// </summary>
    private readonly AppDbContext _dbContext;
    /// <summary>
    /// 当前 UTC 时间提供器，测试时可替换为固定时间
    /// </summary>
    private readonly Func<DateTimeOffset> _utcNowProvider;

    /// <summary>
    /// 注入数据库上下文，使用系统当前 UTC 时间
    /// </summary>
    public LogRetentionService(AppDbContext dbContext)
        : this(dbContext, () => DateTimeOffset.UtcNow)
    {
    }

    /// <summary>
    /// 为测试提供固定时间入口，避免边界场景受当前时间漂移影响
    /// </summary>
    public LogRetentionService(AppDbContext dbContext, Func<DateTimeOffset> utcNowProvider)
    {
        _dbContext = dbContext;
        _utcNowProvider = utcNowProvider;
    }

    /// <summary>
    /// 删除超过保留天数的使用日志，并回写本次清理结果。
    /// SqlSugar 能将 DateTimeOffset 比较下推到 SQLite，无需像 EF 那样全表加载到内存。
    /// </summary>
    public async Task<LogPruneResult> PruneAsync(CancellationToken cancellationToken = default)
    {
        // CopyNew 独立连接链：本方法被后台保留清理服务与管理端点共同调用，
        // 后台调用不得裸用共享 SqlSugarScope（AsyncLocal 启动继承会共享连接）。
        using var client = _dbContext.Client.CopyNew();
        client.Ado.ExecuteCommand("PRAGMA busy_timeout=5000;");

        var settings = await client.Queryable<SystemRuntimeSettings>()
            .FirstAsync(x => x.Id == 1, cancellationToken);
        if (settings is null)
        {
            settings = new SystemRuntimeSettings { Id = 1 };
            await client.Insertable(settings).ExecuteCommandAsync(cancellationToken);
        }

        var now = _utcNowProvider();

        if (!settings.UsageLogAutoCleanupEnabled)
        {
            settings.LastUsageLogPrunedAt = now;
            settings.LastUsageLogPrunedCount = 0;
            await client.Updateable(settings).ExecuteCommandAsync(cancellationToken);
            return new LogPruneResult { UsageLogPrunedCount = 0 };
        }

        var usageCutoff = now.AddDays(-settings.UsageLogRetentionDays);

        // SqlSugar 的 Deleteable.Where 在 SQLite 下可能静默不执行，先查 Id 再 In 删除确保执行。
        var idsToDelete = await client.Queryable<ProxyUsageLog>()
            .Where(l => l.RequestedAt < usageCutoff)
            .Select(l => l.Id)
            .ToListAsync(cancellationToken);
        var prunedCount = idsToDelete.Count;
        if (idsToDelete.Count > 0)
        {
            await client.Deleteable<ProxyUsageLog>()
                .In(idsToDelete)
                .ExecuteCommandAsync(cancellationToken);
        }

        settings.LastUsageLogPrunedAt = now;
        settings.LastUsageLogPrunedCount = prunedCount;
        await client.Updateable(settings).ExecuteCommandAsync(cancellationToken);

        return new LogPruneResult { UsageLogPrunedCount = prunedCount };
    }
}
