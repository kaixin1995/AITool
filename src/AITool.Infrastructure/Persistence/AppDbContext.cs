using System.Data;
using System.Linq.Expressions;
using AITool.Domain.Codex;
using AITool.Domain.Detection;
using AITool.Domain.Google;
using AITool.Domain.Kimi;
using AITool.Domain.Models;
using AITool.Domain.Operations;
using AITool.Domain.Proxy;
using AITool.Domain.SiteCatalog;
using AITool.Domain.Sites;
using AITool.Domain.Xai;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.Logging;
using SqlSugar;

namespace AITool.Infrastructure.Persistence;

/// <summary>
/// 基于 SqlSugar 的数据访问入口，替代原 EF Core 的 AppDbContext。
/// <para>
/// 内部持有一个 <see cref="SqlSugarScope"/>（线程安全的单例客户端），
/// 对外暴露与原 DbSet 同名的 <see cref="ISugarQueryable{T}"/> 便捷访问器，
/// 业务代码从 <c>dbContext.Sites</c> 改为 <c>dbContext.Sites</c>（保持属性名不变），
/// 底层换成 SqlSugar 的查询/插入/删除能力。
/// </para>
/// </summary>
public sealed class AppDbContext : IDisposable, IAsyncDisposable
{
    private readonly ISqlSugarClient _client;
    /// <summary>
    /// 后台 DB 操作串行化锁。仅 <see cref="SerialExecuteAsync"/> 使用，
    /// 供后台服务（巡检/批量写/冷却恢复）彼此串行，避免与代理热路径的批量写踩 SqlSugarScope 竞态。
    /// <para>
    /// 注意：Web 请求路径（控制器的 Insert/Update/Delete）<b>不</b>走此锁——它们依赖
    /// SqlSugarScope 自身的线程安全性 + SQLite WAL 模式 + busy_timeout 处理写冲突。
    /// 给所有写加全局锁会严重拖慢并发，且管理后台写并发量低，无需如此。
    /// </para>
    /// <para>
    /// 后台服务 DB 访问规则（违反会产生 SqliteConnection 并发竞态："Collection was modified" /
    /// "SafeHandle cannot be null"）：后台服务的所有 DB 操作必须 <b>二选一</b>——
    /// <c>Client.CopyNew()</c> 独立连接链（刷新循环/启动期扫描首选），或包进 <see cref="SerialExecuteAsync"/>。
    /// 根因：SqlSugarScope 按 AsyncLocal 分发 per-context 客户端，而启动流程上首次 DB 操作设置的
    /// AsyncLocal 会被 Host 后续启动的所有 BackgroundService 继承——后台服务彼此共享同一条连接链，
    /// 并发操作即同一条 SqliteConnection 被多线程同时开关。Web 请求是 Kestrel 全新执行流，各自独立，不受影响。
    /// </para>
    /// </summary>
    private readonly SemaphoreSlim _dbLock;

    /// <summary>
    /// 释放资源。注意：底层 SqlSugarScope 是 DI 管理的单例，这里不真正释放它；
    /// 此方法仅为兼容原 EF 代码中 dbContext.Dispose()/await using 的调用模式（空操作）。
    /// </summary>
    public void Dispose() { }
    public ValueTask DisposeAsync() => ValueTask.CompletedTask;

    /// <summary>
    /// 底层 SqlSugar 客户端，供需要高级操作（事务、原生 SQL）的代码使用。
    /// </summary>
    public ISqlSugarClient Client => _client;

    /// <summary>
    /// 在后台 DB 串行化锁内执行一次完整的 DB 访问块。
    /// <b>仅供后台服务</b>（巡检/批量写/冷却恢复）使用，确保彼此串行，避免与代理热路径批量写踩 SqlSugarScope 竞态。
    /// Web 请求路径（控制器）<b>不要</b>调用此方法——会破坏并发性能，且 Web 写并发量低无需串行。
    /// 调用方需把"从查到写"的完整逻辑作为委托传入。
    /// </summary>
    public async Task<T> SerialExecuteAsync<T>(Func<Task<T>> action, CancellationToken cancellationToken = default)
    {
        await _dbLock.WaitAsync(cancellationToken);
        try
        {
            return await action();
        }
        finally
        {
            _dbLock.Release();
        }
    }

    /// <summary>
    /// 在全局 SQLite 串行化锁内执行无返回值的 DB 访问块（重载）。
    /// </summary>
    public async Task SerialExecuteAsync(Func<Task> action, CancellationToken cancellationToken = default)
    {
        await _dbLock.WaitAsync(cancellationToken);
        try
        {
            await action();
        }
        finally
        {
            _dbLock.Release();
        }
    }

    // —— 与原 DbSet 同名的便捷查询访问器 ——
    public ISugarQueryable<Site> Sites => _client.Queryable<Site>();
    public ISugarQueryable<SiteKey> SiteKeys => _client.Queryable<SiteKey>();
    public ISugarQueryable<CodexAccount> CodexAccounts => _client.Queryable<CodexAccount>();
    public ISugarQueryable<CodexQuotaPeriod> CodexQuotaPeriods => _client.Queryable<CodexQuotaPeriod>();
    public ISugarQueryable<GoogleAccount> GoogleAccounts => _client.Queryable<GoogleAccount>();
    public ISugarQueryable<KimiAccount> KimiAccounts => _client.Queryable<KimiAccount>();
    public ISugarQueryable<XaiAccount> XaiAccounts => _client.Queryable<XaiAccount>();
    public ISugarQueryable<Domain.OAuth.DeviceOAuthAccount> DeviceOAuthAccounts => _client.Queryable<Domain.OAuth.DeviceOAuthAccount>();
    public ISugarQueryable<ModelLibraryItem> ModelLibraryItems => _client.Queryable<ModelLibraryItem>();
    public ISugarQueryable<SiteModelMapping> SiteModelMappings => _client.Queryable<SiteModelMapping>();
    public ISugarQueryable<DetectionTask> DetectionTasks => _client.Queryable<DetectionTask>();
    public ISugarQueryable<DetectionTaskExecution> DetectionTaskExecutions => _client.Queryable<DetectionTaskExecution>();
    public ISugarQueryable<ProxyRouteEntry> ProxyRouteEntries => _client.Queryable<ProxyRouteEntry>();
    public ISugarQueryable<ProxyRouteRule> ProxyRouteRules => _client.Queryable<ProxyRouteRule>();
    public ISugarQueryable<Domain.Proxy.AccountPool> AccountPools => _client.Queryable<Domain.Proxy.AccountPool>();
    public ISugarQueryable<Domain.Proxy.AccountPoolMember> AccountPoolMembers => _client.Queryable<Domain.Proxy.AccountPoolMember>();
    public ISugarQueryable<ProxyAccessKey> ProxyAccessKeys => _client.Queryable<ProxyAccessKey>();
    public ISugarQueryable<ProxyUsageLog> ProxyUsageLogs => _client.Queryable<ProxyUsageLog>();
    public ISugarQueryable<ModelHealthMonitor> ModelHealthMonitors => _client.Queryable<ModelHealthMonitor>();
    public ISugarQueryable<SystemRuntimeSettings> SystemRuntimeSettings => _client.Queryable<SystemRuntimeSettings>();
    public ISugarQueryable<CompatibilityProfile> CompatibilityProfiles => _client.Queryable<CompatibilityProfile>();
    public ISugarQueryable<SqlMigrationExecution> SqlMigrationExecutions => _client.Queryable<SqlMigrationExecution>();
    public ISugarQueryable<QuotaRecheckSchedule> QuotaRecheckSchedules => _client.Queryable<QuotaRecheckSchedule>();
    public ISugarQueryable<AccountNetworkPolicy> AccountNetworkPolicies => _client.Queryable<AccountNetworkPolicy>();
    public ISugarQueryable<SessionIsolationKey> SessionIsolationKeys => _client.Queryable<SessionIsolationKey>();
    public ISugarQueryable<ProxyProfile> ProxyProfiles => _client.Queryable<ProxyProfile>();

    /// <summary>
    /// 由 DI 注入的 SqlSugar 客户端构造。
    /// </summary>
    /// <param name="client">SqlSugar 单例客户端。</param>
    /// <param name="dbLock">全局 SQLite 串行化锁，供 SerialExecuteAsync 使用。</param>
    public AppDbContext(ISqlSugarClient client, SemaphoreSlim dbLock)
    {
        _client = client;
        _dbLock = dbLock;
    }

    // —— 增删改便捷方法（替代 EF 的 Add/Remove + SaveChanges）——
    // SqlSugar 的写操作是立即执行的，不需要单独 SaveChanges。提供这些方法让业务层迁移时改动最小。

    /// <summary>插入单条实体（替代 EF Add + SaveChanges）。</summary>
    public Task<int> InsertAsync<T>(T entity, CancellationToken cancellationToken = default) where T : class, new()
    {
        return _client.Insertable(entity).ExecuteCommandAsync(cancellationToken);
    }

    /// <summary>批量插入（替代 EF AddRange + SaveChanges）。</summary>
    public Task<int> InsertRangeAsync<T>(IEnumerable<T> entities, CancellationToken cancellationToken = default) where T : class, new()
    {
        return _client.Insertable(entities.ToList()).ExecuteCommandAsync(cancellationToken);
    }

    /// <summary>更新单条实体。</summary>
    public Task<int> UpdateAsync<T>(T entity, CancellationToken cancellationToken = default) where T : class, new()
    {
        return _client.Updateable(entity).ExecuteCommandAsync(cancellationToken);
    }

    /// <summary>批量更新实体。</summary>
    public Task<int> UpdateRangeAsync<T>(IEnumerable<T> entities, CancellationToken cancellationToken = default) where T : class, new()
    {
        return _client.Updateable(entities.ToList()).ExecuteCommandAsync(cancellationToken);
    }

    /// <summary>按主键删除单条实体。</summary>
    public Task<int> DeleteAsync<T>(T entity, CancellationToken cancellationToken = default) where T : class, new()
    {
        return _client.Deleteable(entity).ExecuteCommandAsync(cancellationToken);
    }

    /// <summary>批量删除。</summary>
    public Task<int> DeleteRangeAsync<T>(IEnumerable<T> entities, CancellationToken cancellationToken = default) where T : class, new()
    {
        return _client.Deleteable(entities.ToList()).ExecuteCommandAsync(cancellationToken);
    }

    /// <summary>
    /// 按条件删除（替代 EF 的 Where + RemoveRange + SaveChanges）。
    /// SqlSugar 删除查询结果要用 Deleteable.Where(predicate)，不能在 Queryable 上 Delete。
    /// </summary>
    public Task<int> DeleteAsync<T>(Expression<Func<T, bool>> predicate, CancellationToken cancellationToken = default) where T : class, new()
    {
        return _client.Deleteable<T>().Where(predicate).ExecuteCommandAsync(cancellationToken);
    }
}

/// <summary>
/// SqlSugar 的 DI 注册与初始化扩展。
/// </summary>
public static class SqlSugarSetup
{
    /// <summary>
    /// 注册 SqlSugarScope（线程安全单例）和 <see cref="AppDbContext"/>（Scoped 适配），
    /// 并在连接级别保持与原 EF 配置一致的 SQLite PRAGMA（WAL、cache_size、busy_timeout）。
    /// </summary>
    public static IServiceCollection AddSqlSugar(this IServiceCollection services, string connectionString)
    {
        var sqlSugar = new SqlSugarScope(new ConnectionConfig
        {
            ConnectionString = connectionString,
            DbType = SqlSugar.DbType.Sqlite,
            // 保持自动关闭连接=true（项目里 27 个文件、141 处执行点都依赖它自动开关连接，改成 false 需全部手动 Open/Close）。
            // SQLite 多线程并发竞态：后台批量写走 AppDbContext.SerialExecuteAsync 串行；
            // Web 请求路径依赖 SqlSugarScope 自身线程安全 + WAL + busy_timeout，不加全局锁以保并发性能。
            IsAutoCloseConnection = true,
            MoreSettings = new ConnMoreSettings
            {
                IsAutoRemoveDataCache = true
            }
        },
        config =>
        {
            // SqlSugar 存储 DateTimeOffset 时只存时钟值（不带 offset），读取时配本地时区 offset。
            // 若写入的是 UTC（+00:00），读回配 +08:00 会导致瞬时偏移（时钟值不变但 offset 变了）。
            // 这里在写入前把所有 DateTimeOffset 转为本地时区，使存储的时钟值与读回的 offset 一致，
            // 保证往返瞬时正确。
            config.Aop.DataExecuting = (oldValue, entityInfo) =>
            {
                if (entityInfo.OperationType == DataFilterType.InsertByObject
                    || entityInfo.OperationType == DataFilterType.UpdateByObject)
                {
                    if (oldValue is DateTimeOffset dto)
                    {
                        entityInfo.SetValue(dto.ToLocalTime());
                    }
                }
            };

            // 查询参数侧的对称修复：DataExecuting 只作用于实体写入，不作用于 Where 条件参数。
            // 若查询参数是 UTC（如 DateTimeOffset.UtcNow）而存储值是本地时钟，SQLite 按字符串比较
            // 会导致所有时间过滤系统性偏移一个时区（UTC+8 部署下即 8 小时：token 刷新判定、冷却恢复、
            // 日志保留清理等全部延后）。这里在命令执行前把所有 DateTimeOffset 参数统一转本地时钟，
            // 与存储侧对齐；对已是本地时区的参数（前端传入的本地时间）ToLocalTime 是幂等操作。
            config.Aop.OnExecutingChangeSql = (sql, pars) =>
            {
                if (pars is { Length: > 0 })
                {
                    foreach (var parameter in pars)
                    {
                        if (parameter?.Value is DateTimeOffset dto)
                        {
                            parameter.Value = dto.ToLocalTime();
                        }
                    }
                }

                return new KeyValuePair<string, SugarParameter[]>(sql, pars);
            };
        });

        // WAL 模式是持久化的，但首次建库时仍需确保设置一次；在 InitTables 阶段执行。
        services.AddSingleton<ISqlSugarClient>(sqlSugar);
        // 全局 SQLite 串行化锁（单例），供 AppDbContext.SerialExecuteAsync 串行化后台 DB 操作。
        services.AddSingleton<SemaphoreSlim>(_ => new SemaphoreSlim(1, 1));
        // AppDbContext 作为 Scoped 暴露给业务代码，与原 EF 的 Scoped 生命周期一致。
        services.AddScoped<AppDbContext>();

        return services;
    }

    /// <summary>
    /// 初始化数据库：CodeFirst 建表 + 持久化 PRAGMA（WAL、synchronous）。
    /// 等价于原 EF 的 EnsureCreated + 启动期 PRAGMA。
    /// </summary>
    public static void InitializeDatabase(ISqlSugarClient db, ILogger? logger = null)
    {
        // 持久化 PRAGMA：WAL 模式与 synchronous=NORMAL 设置一次永久生效。
        // 连接级 PRAGMA：cache_size、busy_timeout 在每次连接生命周期内生效（SqlSugarScope 单例 + 连接池复用）。
        try
        {
            db.Ado.ExecuteCommand("PRAGMA journal_mode=WAL;");
            db.Ado.ExecuteCommand("PRAGMA synchronous=NORMAL;");
            db.Ado.ExecuteCommand("PRAGMA cache_size=-65536;");
            db.Ado.ExecuteCommand("PRAGMA busy_timeout=5000;");
        }
        catch (Exception ex)
        {
            // PRAGMA 失败会影响并发/锁行为，记录告警便于定位；不抛出以放行建表。
            logger?.LogWarning(ex, "Failed to apply SQLite PRAGMA during database initialization");
        }

        // CodeFirst 建表（表已存在时只增不删，自动补齐缺失列）。
        // 旧设备账号无法区分默认名与用户改名；加列时原子地以 1 回填，保护存量名称。
        // 已有该列的库不再改写，以保留新账号的非自定义标记。
        var needsDeviceNameFlag = db.Ado.GetInt("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'DeviceOAuthAccounts' COLLATE NOCASE AND NOT EXISTS (SELECT 1 FROM pragma_table_info('DeviceOAuthAccounts') WHERE name = 'IsDisplayNameCustom' COLLATE NOCASE);") > 0;
        if (needsDeviceNameFlag)
        {
            try
            {
                db.Ado.ExecuteCommand("ALTER TABLE DeviceOAuthAccounts ADD COLUMN IsDisplayNameCustom INTEGER NOT NULL DEFAULT 1;");
            }
            catch
            {
                // 另一个进程可能已加列；其他失败必须阻止启动，不能让 CodeFirst 用默认 false 加列。
                if (db.Ado.GetInt("SELECT COUNT(*) FROM pragma_table_info('DeviceOAuthAccounts') WHERE name = 'IsDisplayNameCustom' COLLATE NOCASE;") == 0)
                    throw;
            }
        }

        // 未加标记的旧 Codex 名称来源不明，保守回填为自定义；已有标记的库不改写。
        var needsCodexNameFlag = db.Ado.GetInt("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'CodexAccounts' COLLATE NOCASE AND NOT EXISTS (SELECT 1 FROM pragma_table_info('CodexAccounts') WHERE name = 'IsDisplayNameCustom' COLLATE NOCASE);") > 0;
        if (needsCodexNameFlag)
        {
            try
            {
                db.Ado.ExecuteCommand("ALTER TABLE CodexAccounts ADD COLUMN IsDisplayNameCustom INTEGER NOT NULL DEFAULT 1;");
            }
            catch
            {
                // 并发启动可能已加列；列仍缺失时必须阻止 CodeFirst 以 false 建列。
                if (db.Ado.GetInt("SELECT COUNT(*) FROM pragma_table_info('CodexAccounts') WHERE name = 'IsDisplayNameCustom' COLLATE NOCASE;") == 0)
                    throw;
            }
        }

        db.CodeFirst.InitTables(
            typeof(Site),
            typeof(SiteKey),
            typeof(CodexAccount),
            typeof(CodexQuotaPeriod),
            typeof(GoogleAccount),
            typeof(KimiAccount),
            typeof(XaiAccount),
            typeof(Domain.OAuth.DeviceOAuthAccount),
            typeof(ModelLibraryItem),
            typeof(SiteModelMapping),
            typeof(DetectionTask),
            typeof(DetectionTaskExecution),
            typeof(ProxyRouteEntry),
            typeof(ProxyRouteRule),
            typeof(UpstreamReferenceOwner),
            typeof(Domain.Proxy.AccountPool),
            typeof(Domain.Proxy.AccountPoolMember),
            typeof(ProxyAccessKey),
            typeof(ProxyUsageLog),
            typeof(GatewayRequestMetric),
            typeof(ModelHealthMonitor),
            typeof(SystemRuntimeSettings),
            typeof(CompatibilityProfile),
            typeof(SqlMigrationExecution),
            typeof(QuotaRecheckSchedule),
            typeof(AccountNetworkPolicy),
            typeof(SessionIsolationKey),
            typeof(SessionIsolationKeyMetadata),
            typeof(ProxyProfile),
            typeof(AITool.Domain.Auth.RefreshTokenRecord));

        // Gateway validation uses AccessKeyHash only. Remove retrievable plaintext from legacy rows
        // without changing IDs, hashes, or permissions (including keys in existing clients).
        db.Ado.ExecuteCommand("UPDATE ProxyAccessKeys SET PlainKey = '' WHERE PlainKey IS NOT NULL AND PlainKey <> '';");
        // Legacy admin refresh records were plaintext base64; the new format is a keyed 64-char hex digest.
        db.Ado.ExecuteCommand("DELETE FROM RefreshToken WHERE length(Token) <> 64 OR Token GLOB '*[^0-9A-F]*';");

        // CodeFirst does not reliably add new indexes to existing SQLite tables.
        db.Ado.ExecuteCommand("CREATE INDEX IF NOT EXISTS IX_ProxyRouteEntries_ManagedByPoolId ON ProxyRouteEntries (ManagedByPoolId);");
        db.Ado.ExecuteCommand("CREATE INDEX IF NOT EXISTS IX_ProxyRouteRules_ManagedByPoolId ON ProxyRouteRules (ManagedByPoolId);");
        db.Ado.ExecuteCommand("UPDATE ProxyRouteEntries SET IsDisabled = 0 WHERE IsDisabled IS NULL;");

        // SQLite CodeFirst may add boolean columns as NULL on populated legacy tables.
        foreach (var table in new[] { "CodexAccounts", "GoogleAccounts", "KimiAccounts" })
            db.Ado.ExecuteCommand($"UPDATE {table} SET RequiresReauth = 0 WHERE RequiresReauth IS NULL;");

        // 统一模型名称：将历史库中可能残留的 DisplayName 同步对齐为 ModelName。
        try
        {
            db.Ado.ExecuteCommand("UPDATE ModelLibraryItems SET DisplayName = ModelName WHERE DisplayName != ModelName OR DisplayName IS NULL;");
        }
        catch (Exception ex)
        {
            logger?.LogWarning(ex, "Failed to align ModelLibraryItems DisplayName with ModelName");
        }

        // CodeFirst supplies the Site default when adding the discriminator to populated legacy tables.
        // Normalize pre-release/null values too, then give legacy rule-only names a stable identity once.
        db.Ado.ExecuteCommand("UPDATE ProxyRouteRules SET TargetKind = 'Site' WHERE TargetKind IS NULL OR trim(TargetKind) = '';");
        var existingNames = db.Queryable<ProxyRouteEntry>().ToList()
            .Select(x => x.EntryName).ToHashSet(StringComparer.Ordinal);
        var legacyNames = db.Queryable<ProxyRouteRule>().Select(x => x.ExternalModelName).ToList();
        foreach (var name in legacyNames.Distinct(StringComparer.Ordinal))
        {
            if (!string.IsNullOrWhiteSpace(name) && existingNames.Add(name))
                db.Insertable(new ProxyRouteEntry { EntryName = name }).ExecuteCommand();
        }

        SanitizeAccountQuotaTimestamps(db, logger);
    }

    /// <summary>
    /// 清理三张账号表的 <c>LastQuotaCheckedAt</c> 脏值（置 NULL）。
    /// <para>
    /// 背景：该列为 DateTimeOffset?，SQLite 中以本地时钟文本存储（如 <c>2026-09-08 13:33:01</c>）。
    /// 历史数据中一旦混入无法解析的文本（异常写入/手工编辑），SqlSugar 的 DataReader 实体绑定会
    /// 整表抛「XX绑定到XXAccount失败」，导致额度巡检无法列出该类任何账号。用 datetime() 可解析性
    /// 判定，正常值与带 offset 的历史格式都保留，仅清掉确实无法解析的行；置 NULL 无副作用
    /// （只影响巡检排序优先级，下一轮额度查询会重新写入）。
    /// </para>
    /// </summary>
    public static void SanitizeAccountQuotaTimestamps(ISqlSugarClient db, ILogger? logger = null)
    {
        foreach (var table in new[] { "GoogleAccounts", "CodexAccounts", "KimiAccounts" })
        {
            try
            {
                var affected = db.Ado.ExecuteCommand(
                    $"UPDATE {table} SET LastQuotaCheckedAt = NULL " +
                    "WHERE LastQuotaCheckedAt IS NOT NULL AND LastQuotaCheckedAt != '' " +
                    "AND datetime(LastQuotaCheckedAt) IS NULL;");
                if (affected > 0)
                {
                    logger?.LogWarning("Sanitized {Count} invalid LastQuotaCheckedAt value(s) in {Table}", affected, table);
                }
            }
            catch (Exception ex)
            {
                logger?.LogWarning(ex, "Failed to sanitize LastQuotaCheckedAt in {Table}", table);
            }
        }
    }
}
