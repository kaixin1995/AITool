package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动（零 CGO）

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/secretcodec"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// Backend 读写分离后端：writer 串行写（杜绝 SQLITE_BUSY 竞争），
// reader 有界读 + 空闲释放（促发 WAL checkpoint 归还页缓存）。
// cache 算术红线：cache_size 为每连接值——writer 1×2MB + reader ≤2×1MB ≤ 4MB（热页由 OS Page Cache 兜底）。
type Backend struct {
	writer *sql.DB
	reader *sql.DB
	path   string
	logger *slog.Logger
}

// dsn 组装 PRAGMA 连接参数（按连接指定页缓存大小 KB），开启 secure_delete 以自动清零被覆盖/删除的页单元。
func dsn(path string, cacheKB int) string {
	return fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=cache_size(-%d)&_pragma=foreign_keys(0)&_pragma=secure_delete(ON)", path, cacheKB)
}

// Open 打开读写双连接（不启用数据库字段加解密；供测试与无需加密的场景使用）。
func Open(path string, logger *slog.Logger) (*Backend, error) {
	return OpenWithVault(path, nil, logger)
}

// OpenWithVault 打开读写双连接；若传入非 nil codec，则在 SQLite 驱动层透明解密带前缀的敏感列。
func OpenWithVault(path string, codec secretcodec.SecretCodec, logger *slog.Logger) (*Backend, error) {
	b := &Backend{path: path, logger: logger}
	var err error
	openConn := func(cacheKB int) (*sql.DB, error) {
		dsnStr := dsn(path, cacheKB)
		if codec != nil {
			c, cerr := newUnsealingConnector(dsnStr, codec)
			if cerr != nil {
				return nil, cerr
			}
			return sql.OpenDB(c), nil
		}
		return sql.Open("sqlite", dsnStr)
	}
	if b.writer, err = openConn(2048); err != nil {
		return nil, fmt.Errorf("sqlite: 打开写连接失败: %w", err)
	}
	b.writer.SetMaxOpenConns(1) // 写串行：彻底规避 SQLITE_BUSY
	b.writer.SetMaxIdleConns(1)
	b.writer.SetConnMaxIdleTime(2 * 60 * 1e9) // 空闲 2 分钟释放写连接页缓存

	if b.reader, err = openConn(1024); err != nil {
		_ = b.writer.Close()
		return nil, fmt.Errorf("sqlite: 打开读连接失败: %w", err)
	}
	b.reader.SetMaxOpenConns(2) // cache 算术红线：reader 连接数受 §7 RSS 预算约束
	b.reader.SetMaxIdleConns(2)
	b.reader.SetConnMaxIdleTime(2 * 60 * 1e9) // 空闲 2 分钟释放连接 → 归还页缓存

	// WAL checkpoint 触发：写连接定期被动 checkpoint（PASSIVE，忙时跳过）
	return b, nil
}

// ShrinkMemory 空闲期回收 SQLite 内部页缓存并尝试被动 WAL checkpoint（不阻塞读写）。
func (b *Backend) ShrinkMemory(ctx context.Context) {
	if b == nil {
		return
	}
	if b.reader != nil {
		_, _ = b.reader.ExecContext(ctx, "PRAGMA shrink_memory")
	}
	if b.writer != nil {
		_, _ = b.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)")
		_, _ = b.writer.ExecContext(ctx, "PRAGMA shrink_memory")
	}
}

// Writer 写连接（串行）。
func (b *Backend) Writer() *sql.DB { return b.writer }

// Reader 读连接（有界并发）。
func (b *Backend) Reader() *sql.DB { return b.reader }

// ---- pluginsdk.StorageBackend ----

// DB 返回读连接（通用查询面；写操作经 Writer()）。
func (b *Backend) DB() *sql.DB { return b.reader }

func (b *Backend) Name() string { return "sqlite(" + b.path + ")" }

func (b *Backend) Close() error {
	err1 := b.reader.Close()
	err2 := b.writer.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

// InitializeDatabase 幂等初始化：PRAGMA → 30 表 IF NOT EXISTS → 老库补列 → 索引 → 数据迁移 → 种子。
func (b *Backend) InitializeDatabase(ctx context.Context) error {
	// 1) 建表（IF NOT EXISTS；老库跳过）
	for _, ddl := range schemaDDL {
		if _, err := b.writer.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("sqlite: 建表失败: %w\nDDL: %s", err, firstLine(ddl))
		}
	}
	// 2) 老库补列（只增不删，对齐 .NET CodeFirst 差量语义）
	if err := b.ensureColumns(ctx); err != nil {
		return err
	}
	// 2.5) 老库 NOT NULL 列历史 NULL 值无损回填（.NET SqlSugar CodeFirst ALTER ADD COLUMN 会在旧行留下 NULL，
	// C# 读侧静默转 default(T)，Go database/sql 强类型扫描会报错；启动期一次性 COALESCE 回填为 .NET 等价默认值）。
	if err := b.backfillNotNullColumns(ctx); err != nil {
		return err
	}
	// 3) 索引
	for _, idx := range indexDDL {
		if _, err := b.writer.ExecContext(ctx, idx); err != nil {
			return fmt.Errorf("sqlite: 建索引失败: %w", err)
		}
	}
	// 4) 启动期数据迁移
	for _, mig := range startupMigrations {
		if _, err := b.writer.ExecContext(ctx, mig); err != nil {
			return fmt.Errorf("sqlite: 启动迁移失败: %w\nSQL: %s", err, mig)
		}
	}
	// 4.5) 补全历史纯规则入口到 ProxyRouteEntries（对齐 .NET AppDbContext.cs，使引用目标与管理端一致可见）
	if err := b.backfillRouteEntries(ctx); err != nil {
		return err
	}
	// 4.6) 补全 OAuth 托管站点与模型映射的默认客户端请求头预设（仅补空值/None，保留用户自定义选择）
	if err := b.backfillOAuthClientEmulations(ctx); err != nil {
		return err
	}
	// 5) SystemRuntimeSettings 单行种子（Id=1；仅空表插入）
	if _, err := b.writer.ExecContext(ctx, `INSERT INTO SystemRuntimeSettings (
 Id, ProxyRequestTimeoutSeconds, ProxyStreamIdleTimeoutSeconds, ProxyRetryCount, RateLimitRetryCount,
 DetectionRequestTimeoutSeconds, DetectionRetryCount, DetectionConcurrency,
 CircuitBreakerFailureThreshold, CircuitBreakerRecoveryMinutes,
 UsageLogRetentionDays, UsageLogAutoCleanupEnabled,
 DeveloperFeaturesEnabled, DeveloperTraceEnabled, DeveloperFailureDumpEnabled, DeveloperSimulatorEnabled,
 DeveloperProtocolDiagnosticsEnabled, DeveloperSqlMigrationsEnabled, DeveloperProxyProfilesEnabled,
 ConcurrencyMode, ConcurrencyQueueTimeoutSeconds,
 RouteQuotaOrderingEnabled, SessionAffinityEnabled, TieredRouteCooldownEnabled,
 StrictClientErrorFallbackEnabled, StreamHeadBufferEnabled,
 LastUsageLogPrunedCount, CodexFeaturesEnabled, CodexInspectionEnabled,
 CodexInspectionIntervalSeconds, CodexQuotaMaxCacheHours, CodexAutoDisableThresholdPercent, CodexInspectionCacheEnabled, ResponsesUnknownItemPolicy)
SELECT 1, 60, 300, 1, 0, 60, 0, 1, 5, 2, 7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 120, 0, 0, 0, 0, 0, 0, 0, 0, 1800, 6, 95, 0, 'warn'
WHERE NOT EXISTS (SELECT 1 FROM SystemRuntimeSettings WHERE Id = 1)`); err != nil {
		return fmt.Errorf("sqlite: 运行时设置种子失败: %w", err)
	}
	// 6) 清理账号表里无法解析的 LastQuotaCheckedAt 脏值（对齐 SqlSugarSetup.SanitizeAccountQuotaTimestamps）
	b.sanitizeAccountQuotaTimestamps(ctx)
	return nil
}

// sanitizeAccountQuotaTimestamps 对齐 SanitizeAccountQuotaTimestamps：该列为 DateTimeOffset?，SQLite 以本地时钟文本存储；
// 历史数据一旦混入无法解析的文本，实体绑定会整表抛「XX绑定到XXAccount失败」，额度巡检无法列出该类任何账号。
// 用 datetime() 可解析性判定：正常值与带 offset 的历史格式保留，仅清掉确实无法解析的行；置 NULL 无副作用
// （只影响巡检排序优先级，下一轮额度查询会重新写入）。失败只告警，不阻断启动。
func (b *Backend) sanitizeAccountQuotaTimestamps(ctx context.Context) {
	for _, table := range []string{"GoogleAccounts", "CodexAccounts", "KimiAccounts", "XaiAccounts", "DeviceOAuthAccounts"} {
		res, err := b.writer.ExecContext(ctx, "UPDATE "+table+" SET LastQuotaCheckedAt = NULL "+
			"WHERE LastQuotaCheckedAt IS NOT NULL AND (trim(LastQuotaCheckedAt) = '' OR datetime(LastQuotaCheckedAt) IS NULL)")
		if err != nil {
			if b.logger != nil {
				b.logger.Warn("清理 LastQuotaCheckedAt 脏值失败", "table", table, "error", err)
			}
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 && b.logger != nil {
			b.logger.Warn("已清理无效的 LastQuotaCheckedAt 值", "count", n, "table", table)
		}
	}
}

// backfillRouteEntries 为 ProxyRouteRules 中存在但 ProxyRouteEntries 缺失的历史入口补建主记录。
func (b *Backend) backfillRouteEntries(ctx context.Context) error {
	rows, err := b.reader.QueryContext(ctx, `
		SELECT DISTINCT r.ExternalModelName
		FROM ProxyRouteRules r
		WHERE trim(COALESCE(r.ExternalModelName, '')) <> ''
		  AND NOT EXISTS (SELECT 1 FROM ProxyRouteEntries e WHERE e.EntryName = r.ExternalModelName)`)
	if err != nil {
		return fmt.Errorf("sqlite: 扫描缺失路由入口失败: %w", err)
	}
	var missing []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		missing = append(missing, name)
	}
	rows.Close()
	if len(missing) == 0 {
		return nil
	}
	nowText := domain.FormatDbTime(time.Now())
	for _, name := range missing {
		if _, err := b.writer.ExecContext(ctx,
			`INSERT OR IGNORE INTO ProxyRouteEntries (Id, EntryName, IsDisabled, CreatedAt) VALUES (?, ?, 0, ?)`,
			uuid.NewString(), name, nowText); err != nil {
			return fmt.Errorf("sqlite: 补建路由入口 %q 失败: %w", name, err)
		}
	}
	if b.logger != nil {
		b.logger.Info("已补建缺失的路由入口记录", "count", len(missing))
	}
	return nil
}

// backfillOAuthClientEmulations 幂等补齐存量 OAuth 托管站点及其模型映射的默认 ClientEmulation 预设：
//   - Codex -> CodexCli (Codex Desktop)
//   - Google/Antigravity -> Antigravity (Google Antigravity CLI；同时归一历史 AntigravityDesktop 默认值)
//   - Kimi -> Kimi
//   - Device OAuth: claude -> ClaudeCodeDesktop, workbuddy-cn -> WorkBuddy, workbuddy-global -> WorkBuddyGlobal, zcode -> ZCode
// 仅补空串或 None（Google 额外归一 AntigravityDesktop），用户手动选定的其他预设原样保留。
func (b *Backend) backfillOAuthClientEmulations(ctx context.Context) error {
	stmts := []string{
		// Codex
		`UPDATE Sites SET ClientEmulation = 'CodexCli'
		 WHERE LOWER(COALESCE(ManagedSource, '')) = 'codex'
		   AND (trim(COALESCE(ClientEmulation, '')) = '' OR LOWER(ClientEmulation) = 'none')`,
		`UPDATE SiteModelMappings SET ClientEmulation = 'CodexCli'
		 WHERE EXISTS (SELECT 1 FROM Sites s WHERE LOWER(s.Id) = LOWER(SiteModelMappings.SiteId) AND LOWER(COALESCE(s.ManagedSource, '')) = 'codex')
		   AND (trim(COALESCE(ClientEmulation, '')) = '' OR LOWER(ClientEmulation) = 'none')`,
		// Google / Antigravity
		`UPDATE Sites SET ClientEmulation = 'Antigravity'
		 WHERE LOWER(COALESCE(ManagedSource, '')) = 'google'
		   AND (trim(COALESCE(ClientEmulation, '')) = '' OR LOWER(ClientEmulation) IN ('none', 'antigravitydesktop'))`,
		`UPDATE SiteModelMappings SET ClientEmulation = 'Antigravity'
		 WHERE EXISTS (SELECT 1 FROM Sites s WHERE LOWER(s.Id) = LOWER(SiteModelMappings.SiteId) AND LOWER(COALESCE(s.ManagedSource, '')) = 'google')
		   AND (trim(COALESCE(ClientEmulation, '')) = '' OR LOWER(ClientEmulation) IN ('none', 'antigravitydesktop'))`,
		// Kimi
		`UPDATE Sites SET ClientEmulation = 'Kimi'
		 WHERE LOWER(COALESCE(ManagedSource, '')) = 'kimi'
		   AND (trim(COALESCE(ClientEmulation, '')) = '' OR LOWER(ClientEmulation) = 'none')`,
		`UPDATE SiteModelMappings SET ClientEmulation = 'Kimi'
		 WHERE EXISTS (SELECT 1 FROM Sites s WHERE LOWER(s.Id) = LOWER(SiteModelMappings.SiteId) AND LOWER(COALESCE(s.ManagedSource, '')) = 'kimi')
		   AND (trim(COALESCE(ClientEmulation, '')) = '' OR LOWER(ClientEmulation) = 'none')`,
		// Device OAuth: claude / workbuddy-cn / workbuddy-global / zcode
		`UPDATE Sites SET ClientEmulation = (
			SELECT CASE LOWER(a.VendorKey)
				WHEN 'claude' THEN 'ClaudeCodeDesktop'
				WHEN 'workbuddy-cn' THEN 'WorkBuddy'
				WHEN 'workbuddy-global' THEN 'WorkBuddyGlobal'
				WHEN 'zcode' THEN 'ZCode'
				ELSE Sites.ClientEmulation
			END
			FROM DeviceOAuthAccounts a
			WHERE LOWER(a.LinkedSiteId) = LOWER(Sites.Id) AND a.IsDeleted = 0
			LIMIT 1
		)
		WHERE LOWER(COALESCE(ManagedSource, '')) = 'device_oauth'
		  AND (trim(COALESCE(ClientEmulation, '')) = '' OR LOWER(ClientEmulation) = 'none')
		  AND EXISTS (
			SELECT 1 FROM DeviceOAuthAccounts a
			WHERE LOWER(a.LinkedSiteId) = LOWER(Sites.Id) AND a.IsDeleted = 0
			  AND LOWER(a.VendorKey) IN ('claude', 'workbuddy-cn', 'workbuddy-global', 'zcode')
		  )`,
		`UPDATE SiteModelMappings SET ClientEmulation = (
			SELECT CASE LOWER(a.VendorKey)
				WHEN 'claude' THEN 'ClaudeCodeDesktop'
				WHEN 'workbuddy-cn' THEN 'WorkBuddy'
				WHEN 'workbuddy-global' THEN 'WorkBuddyGlobal'
				WHEN 'zcode' THEN 'ZCode'
				ELSE SiteModelMappings.ClientEmulation
			END
			FROM DeviceOAuthAccounts a
			WHERE LOWER(a.LinkedSiteId) = LOWER(SiteModelMappings.SiteId) AND a.IsDeleted = 0
			LIMIT 1
		)
		WHERE (trim(COALESCE(ClientEmulation, '')) = '' OR LOWER(ClientEmulation) = 'none')
		  AND EXISTS (
			SELECT 1 FROM DeviceOAuthAccounts a
			WHERE LOWER(a.LinkedSiteId) = LOWER(SiteModelMappings.SiteId) AND a.IsDeleted = 0
			  AND LOWER(a.VendorKey) IN ('claude', 'workbuddy-cn', 'workbuddy-global', 'zcode')
		  )`,
	}
	for _, stmt := range stmts {
		if _, err := b.writer.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("sqlite: 回填 OAuth 默认请求头预设失败: %w", err)
		}
	}
	return nil
}

// ensureColumns 老库增量补列：对每张表做 pragma_table_info 差集 ALTER ADD COLUMN。
// 长文本列显式 text（规避 .NET 时代 ALTER varchar(max) 陷阱——SQLite 同样不认 max）；
// NOT NULL 列附带与 .NET 实体一致的 DEFAULT 字面量，避免旧行新增列后立即出现 NULL。
func (b *Backend) ensureColumns(ctx context.Context) error {
	for _, ts := range tableSchemaSpecs() {
		table := ts.Table
		rows, err := b.reader.QueryContext(ctx,
			`SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			return fmt.Errorf("sqlite: 读取表结构 %s 失败: %w", table, err)
		}
		existing := map[string]struct{}{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return err
			}
			existing[name] = struct{}{}
		}
		rows.Close()
		if len(existing) == 0 {
			continue // 表不存在（新库已建）或空库
		}
		for _, spec := range ts.Columns {
			col := spec.Name
			if _, ok := existing[col]; ok {
				continue
			}
			stmt := fmt.Sprintf(`ALTER TABLE "%s" ADD COLUMN "%s" %s`, table, col, spec.Type)
			if spec.NotNull && !spec.PrimaryKey {
				lit, _ := columnDefaultLiteralAndValue(table, col, spec.Type)
				stmt += " DEFAULT " + lit
			}
			if _, err := b.writer.ExecContext(ctx, stmt); err != nil {
				// 并发启动可能已加列；列仍缺失时必须报错（对齐 .NET 防御语义）
				chk, _ := b.reader.QueryContext(ctx, `SELECT 1 FROM pragma_table_info(?) WHERE name = ?`, table, col)
				has := false
				if chk != nil {
					for chk.Next() {
						has = true
					}
					chk.Close()
				}
				if !has {
					return fmt.Errorf("sqlite: 补列失败 %s.%s: %w", table, col, err)
				}
			} else if b.logger != nil {
				b.logger.Info("sqlite: 老库补列", "table", table, "column", col)
			}
		}
	}
	return nil
}

// backfillNotNullColumns 扫描全部建表声明中的 NOT NULL 非主键列，若老库存在历史 NULL 值，
// 按 .NET 实体默认值做单次表级 COALESCE 回填（不改写任何已有非空数据，完全无损、幂等）。
func (b *Backend) backfillNotNullColumns(ctx context.Context) error {
	for _, ts := range tableSchemaSpecs() {
		var notNullCols []columnSpec
		for _, c := range ts.Columns {
			if c.NotNull && !c.PrimaryKey {
				notNullCols = append(notNullCols, c)
			}
		}
		if len(notNullCols) == 0 {
			continue
		}
		// 仅针对当前表实际存在的列构造查询（防止极端自定义表缺列报错）
		conds := make([]string, 0, len(notNullCols))
		sets := make([]string, 0, len(notNullCols))
		args := make([]any, 0, len(notNullCols))
		_, hasCreatedAt := ts.ByName["CreatedAt"]
		for _, c := range notNullCols {
			qCol := `"` + c.Name + `"`
			isDateTime := strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.Type)), "datetime")
			if isDateTime {
				conds = append(conds, fmt.Sprintf(`(%s IS NULL OR %s = '')`, qCol, qCol))
			} else {
				conds = append(conds, qCol+` IS NULL`)
			}
			_, defVal := columnDefaultLiteralAndValue(ts.Table, c.Name, c.Type)
			if isDateTime {
				if c.Name == "UpdatedAt" && hasCreatedAt {
					sets = append(sets, fmt.Sprintf(`%s = COALESCE(NULLIF(%s, ''), NULLIF("CreatedAt", ''), ?)`, qCol, qCol))
				} else {
					sets = append(sets, fmt.Sprintf(`%s = COALESCE(NULLIF(%s, ''), ?)`, qCol, qCol))
				}
			} else {
				sets = append(sets, fmt.Sprintf(`%s = COALESCE(%s, ?)`, qCol, qCol))
			}
			args = append(args, defVal)
		}
		whereNull := strings.Join(conds, " OR ")
		var probe int
		err := b.reader.QueryRowContext(ctx, fmt.Sprintf(`SELECT 1 FROM "%s" WHERE %s LIMIT 1`, ts.Table, whereNull)).Scan(&probe)
		if err == sql.ErrNoRows {
			continue // 无任何 NULL，零写入开销
		}
		if err != nil {
			return fmt.Errorf("sqlite: 探测表 %s 历史空值失败: %w", ts.Table, err)
		}
		upd := fmt.Sprintf(`UPDATE "%s" SET %s WHERE %s`, ts.Table, strings.Join(sets, ", "), whereNull)
		res, err := b.writer.ExecContext(ctx, upd, args...)
		if err != nil {
			return fmt.Errorf("sqlite: 回填表 %s NOT NULL 历史空值失败: %w", ts.Table, err)
		}
		if n, _ := res.RowsAffected(); n > 0 && b.logger != nil {
			b.logger.Info("sqlite: 已回填老库 NOT NULL 列历史空值", "table", ts.Table, "rows", n)
		}
	}
	return nil
}

// firstLine DDL 首行（错误摘要用）。
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// StoragePlugin 存储插件（扩展点 9 的宿主；实际 Backend 由宿主按数据库路径装配）。
type StoragePlugin struct {
	backend *Backend
}

// NewStoragePlugin 以既有 Backend 构造。
func NewStoragePlugin(b *Backend) *StoragePlugin { return &StoragePlugin{backend: b} }

func (p *StoragePlugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID: "aitool.storage.sqlite", Name: "SQLite 存储底座", Version: "1.0.0",
		Category: pluginsdk.CategoryStorage, Capabilities: []pluginsdk.Capability{
			pluginsdk.CapStorageRead, pluginsdk.CapStorageWrite,
		},
		DefaultEnabled: true,
	}
}

func (p *StoragePlugin) Register(reg pluginsdk.Registrar) error {
	return reg.ProvideStorage(p.backend)
}

func (p *StoragePlugin) Start(context.Context, pluginsdk.Runtime) error    { return nil }
func (p *StoragePlugin) Reload(_ context.Context, _ json.RawMessage) error { return nil }
func (p *StoragePlugin) Stop(ctx context.Context) error {
	// 优雅停机：WAL checkpoint 后关闭
	if p.backend != nil && p.backend.writer != nil {
		_, _ = p.backend.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	}
	return nil
}

var _ pluginsdk.Plugin = (*StoragePlugin)(nil)
