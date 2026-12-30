package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
)

func openTemp(t *testing.T) (*Backend, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	b, err := Open(path, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b, path
}

func TestInitializeDatabaseFresh(t *testing.T) {
	b, _ := openTemp(t)
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 30 张 .NET 表 + PluginStates + ClientSyncClients + ClientSyncAuditLogs + GoogleQuotaPeriods
	var n int
	if err := b.reader.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 34 {
		t.Fatalf("表数应为 34（30+PluginStates+ClientSync*+GoogleQuotaPeriods）, got %d", n)
	}
	// 幂等：二次初始化不报错
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatalf("幂等初始化失败: %v", err)
	}
	// 运行时设置种子存在且值正确
	var timeout int
	if err := b.reader.QueryRow(`SELECT ProxyRequestTimeoutSeconds FROM SystemRuntimeSettings WHERE Id=1`).Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout != 60 {
		t.Fatalf("种子超时应 60, got %d", timeout)
	}
}

// G1.3 DoD：脱敏老库副本启动冒烟——用 .NET 真实样例库跑 InitializeDatabase，
// 断言数据完好 + PluginStates 增补 + 明文密钥清洗迁移生效。
func TestInitializeDatabaseOnLegacyDotnetDB(t *testing.T) {
	src := "../../test/fixtures/dotnet-sample-db.sqlite"
	if _, err := os.Stat(src); err != nil {
		t.Skipf("样例库缺失: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.db")
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	// 记录迁移前状态
	b0, err := Open(path, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	var preSites, preLogs int
	if err := b0.reader.QueryRow(`SELECT COUNT(*) FROM Sites`).Scan(&preSites); err != nil {
		t.Fatal(err)
	}
	if err := b0.reader.QueryRow(`SELECT COUNT(*) FROM ProxyUsageLogs`).Scan(&preLogs); err != nil {
		t.Fatal(err)
	}
	var prePlain int
	_ = b0.reader.QueryRow(`SELECT COUNT(*) FROM ProxyAccessKeys WHERE PlainKey <> ''`).Scan(&prePlain)
	_ = b0.Close()

	b, err := Open(path, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatalf("老库初始化失败: %v", err)
	}
	// 数据完好
	var postSites int
	if err := b.reader.QueryRow(`SELECT COUNT(*) FROM Sites`).Scan(&postSites); err != nil {
		t.Fatal(err)
	}
	if postSites != preSites {
		t.Fatalf("老库数据被改动: sites %d → %d", preSites, postSites)
	}
	// PluginStates 已增补
	if _, err := b.reader.Query(`SELECT Id, Enabled FROM PluginStates LIMIT 1`); err != nil {
		t.Fatalf("PluginStates 未创建: %v", err)
	}
	// 老库自动补齐 ResponsesUnknownItemPolicy 列且可空扫描兼容
	var policyPtr *string
	if err := b.reader.QueryRow(`SELECT ResponsesUnknownItemPolicy FROM SystemRuntimeSettings WHERE Id=1`).Scan(&policyPtr); err != nil {
		t.Fatalf("ResponsesUnknownItemPolicy 老库补列缺失或扫描失败: %v", err)
	}
	// PlainKey 启动迁移不再清空（由 dbsecret:"1" + SealPlaintextSecrets 静态加密存储，保留原有行）
	var postPlain int
	if err := b.reader.QueryRow(`SELECT COUNT(*) FROM ProxyAccessKeys WHERE PlainKey <> ''`).Scan(&postPlain); err != nil {
		t.Fatal(err)
	}
	if postPlain != prePlain {
		t.Fatalf("PlainKey 不应在启动迁移中被清空: pre=%d post=%d", prePlain, postPlain)
	}
	_ = preLogs
}

// DbTime 兼容层：写格式与 .NET SqlSugar 实测格式逐字节一致 + 读侧多形态兼容。
func TestDbTimeFormatCompat(t *testing.T) {
	// .NET 样例库实测值：本地时钟、无时区、可变小数位
	cases := []string{
		"2026-11-29 15:30:45.123",
		"2026-11-29 15:30:45.1232026",
		"2026-11-29 15:30:45",
	}
	for _, c := range cases {
		d, err := domain.ParseDbTime(c)
		if err != nil {
			t.Fatalf("解析 %q: %v", c, err)
		}
		// 带小数位的样本往返一致（截断样本除外）
		if c != "2026-11-29 15:30:45" && domain.FormatDbTime(d.Time) != c {
			t.Fatalf("往返不一致: %q → %q", c, domain.FormatDbTime(d.Time))
		}
	}
	// 整秒样本写出无小数点
	d, _ := domain.ParseDbTime("2026-11-29 15:30:45")
	if got := domain.FormatDbTime(d.Time); got != "2026-11-29 15:30:45" {
		t.Fatalf("整秒写出应无小数位: %q", got)
	}
	// 带时区形态读取兼容
	if _, err := domain.ParseDbTime("2026-11-29 15:30:45.5+08:00"); err != nil {
		t.Fatalf("带时区读取: %v", err)
	}
	if _, err := domain.ParseDbTime("2026-11-29T15:30:45Z"); err != nil {
		t.Fatalf("RFC3339 读取: %v", err)
	}
}

func TestDbTimeRoundtripInDB(t *testing.T) {
	b, _ := openTemp(t)
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	id := "11111111-2222-3333-4444-555555555555"
	siteId := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	ts := domain.NewDbTime(timeNowFixed())
	_, err := b.writer.Exec(`INSERT INTO DetectionTaskExecutions (Id, DetectionTaskId, Status, Summary, StartedAt) VALUES (?,?,?,?,?)`,
		id, siteId, "running", "s", ts)
	if err != nil {
		t.Fatal(err)
	}
	// 读回：时间等值（瞬时比较）
	var back domain.DbTime
	if err := b.reader.QueryRow(`SELECT StartedAt FROM DetectionTaskExecutions WHERE Id=?`, id).Scan(&back); err != nil {
		t.Fatal(err)
	}
	if !back.Equal(ts.Time) {
		t.Fatalf("时间往返不等: %v vs %v", back.Time, ts.Time)
	}
	// 存储文本为本地时钟格式
	var raw string
	if err := b.reader.QueryRow(`SELECT CAST(StartedAt AS TEXT) FROM DetectionTaskExecutions WHERE Id=?`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if want := domain.FormatDbTime(ts.Time); raw != want {
		t.Fatalf("存储文本应 %q, got %q", want, raw)
	}
	// WHERE 参数走同一 Valuer 转换 → 文本相等可比
	var n int
	if err := b.reader.QueryRow(`SELECT COUNT(*) FROM DetectionTaskExecutions WHERE StartedAt = ?`, ts).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("等值查询应命中 1 行, got %d", n)
	}
}

func timeNowFixed() time.Time {
	tm, _ := time.ParseInLocation("2006-01-02 15:04:05.999999", "2026-11-29 15:30:45.123456", time.Local)
	return tm
}

// 模拟 .NET SqlSugar 老库升级历史：旧表缺列由 ALTER TABLE ADD COLUMN 补出并留下 NULL，
// 断言 InitializeDatabase 无损回填 .NET 默认值且保留全部既有非空数据。
func TestLegacyNullColumnsBackfill(t *testing.T) {
	b, _ := openTemp(t)
	ctx := context.Background()

	// 用精简版旧表结构模拟 .NET 早期建表（无 SupportsResponses / ClientEmulation / IsDisplayNameCustom / OverrideReasoningEffort）
	legacyStmts := []string{
		`CREATE TABLE "Sites"(
			"Id" uniqueidentifier NOT NULL PRIMARY KEY,
			"Name" varchar(200) NOT NULL,
			"BaseUrl" varchar(500) NOT NULL,
			"ApiKey" varchar(500) NOT NULL,
			"ProtocolType" varchar(50) NOT NULL,
			"SupportsOpenAi" bit NOT NULL,
			"SupportsAnthropic" bit NOT NULL,
			"IsEnabled" bit NOT NULL,
			"CreatedAt" datetime NOT NULL,
			"SupportsResponses" bit NULL,
			"ClientEmulation" varchar(50) NULL,
			"EndpointPathMode" varchar(50) NULL)`,
		`INSERT INTO "Sites" ("Id","Name","BaseUrl","ApiKey","ProtocolType","SupportsOpenAi","SupportsAnthropic","IsEnabled","CreatedAt","SupportsResponses","ClientEmulation","EndpointPathMode")
		 VALUES ('11111111-1111-1111-1111-111111111111','LegacySite','https://api.example.com','sk-legacy','OpenAI',1,0,1,'2026-01-01 00:00:00',NULL,NULL,NULL)`,
		`CREATE TABLE "CodexAccounts"(
			"Id" uniqueidentifier NOT NULL PRIMARY KEY,
			"DisplayName" varchar(200) NOT NULL,
			"IsDisplayNameCustom" bit NULL,
			"LinkedSiteId" uniqueidentifier NOT NULL,
			"IsEnabled" bit NOT NULL,
			"CreatedAt" datetime NOT NULL)`,
		`INSERT INTO "CodexAccounts" ("Id","DisplayName","IsDisplayNameCustom","LinkedSiteId","IsEnabled","CreatedAt")
		 VALUES ('22222222-2222-2222-2222-222222222222','LegacyCodex',NULL,'11111111-1111-1111-1111-111111111111',1,'2026-01-01 00:00:00')`,
		`CREATE TABLE "ModelLibraryItems"(
			"Id" uniqueidentifier NOT NULL PRIMARY KEY,
			"ModelName" varchar(200) NOT NULL,
			"DisplayName" varchar(200) NOT NULL,
			"ModelType" varchar(50) NULL,
			"OverrideReasoningEffort" varchar(50) NULL,
			"ClientEmulation" varchar(50) NULL,
			"IsEnabled" bit NOT NULL,
			"CreatedAt" datetime NOT NULL)`,
		`INSERT INTO "ModelLibraryItems" ("Id","ModelName","DisplayName","ModelType","OverrideReasoningEffort","ClientEmulation","IsEnabled","CreatedAt")
		 VALUES ('33333333-3333-3333-3333-333333333333','gpt-5','GPT 5',NULL,NULL,NULL,1,'2026-01-01 00:00:00')`,
		`CREATE TABLE "KimiAccounts"(
			"Id" uniqueidentifier NOT NULL PRIMARY KEY,
			"DisplayName" varchar(200) NOT NULL,
			"LinkedSiteId" uniqueidentifier NOT NULL,
			"IsEnabled" bit NOT NULL,
			"CreatedAt" datetime NOT NULL,
			"UpdatedAt" datetime NULL)`,
		`INSERT INTO "KimiAccounts" ("Id","DisplayName","LinkedSiteId","IsEnabled","CreatedAt","UpdatedAt")
		 VALUES ('44444444-4444-4444-4444-444444444444','LegacyKimi','11111111-1111-1111-1111-111111111111',1,'2026-02-03 04:05:06',NULL)`,
	}
	for _, s := range legacyStmts {
		if _, err := b.writer.ExecContext(ctx, s); err != nil {
			t.Fatalf("seed legacy stmt failed: %v\n%s", err, s)
		}
	}

	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("InitializeDatabase on legacy NULL DB failed: %v", err)
	}

	var name, emul, epMode string
	var suppResp bool
	if err := b.reader.QueryRow(`SELECT Name, SupportsResponses, ClientEmulation, EndpointPathMode FROM Sites WHERE Id='11111111-1111-1111-1111-111111111111'`).
		Scan(&name, &suppResp, &emul, &epMode); err != nil {
		t.Fatalf("scan Sites after backfill failed: %v", err)
	}
	if name != "LegacySite" || suppResp != false || emul != "None" || epMode != "standard-root" {
		t.Fatalf("Sites backfill mismatch: name=%q suppResp=%v emul=%q epMode=%q", name, suppResp, emul, epMode)
	}

	var custom bool
	var reauth, manDis, cooling bool
	if err := b.reader.QueryRow(`SELECT IsDisplayNameCustom, RequiresReauth, ManuallyDisabled, IsQuotaCooling FROM CodexAccounts WHERE Id='22222222-2222-2222-2222-222222222222'`).
		Scan(&custom, &reauth, &manDis, &cooling); err != nil {
		t.Fatalf("scan CodexAccounts after backfill failed: %v", err)
	}
	if custom || reauth || manDis || cooling {
		t.Fatalf("CodexAccounts bool defaults expected false, got custom=%v reauth=%v manDis=%v cooling=%v", custom, reauth, manDis, cooling)
	}

	var mType, effort, mEmul string
	if err := b.reader.QueryRow(`SELECT ModelType, OverrideReasoningEffort, ClientEmulation FROM ModelLibraryItems WHERE Id='33333333-3333-3333-3333-333333333333'`).
		Scan(&mType, &effort, &mEmul); err != nil {
		t.Fatalf("scan ModelLibraryItems after backfill failed: %v", err)
	}
	if mType != "chat" || effort != "" || mEmul != "None" {
		t.Fatalf("ModelLibraryItems backfill mismatch: type=%q effort=%q emul=%q", mType, effort, mEmul)
	}

	var kimiUpdated string
	if err := b.reader.QueryRow(`SELECT CAST(UpdatedAt AS TEXT) FROM KimiAccounts WHERE Id='44444444-4444-4444-4444-444444444444'`).
		Scan(&kimiUpdated); err != nil {
		t.Fatalf("scan KimiAccounts.UpdatedAt failed: %v", err)
	}
	if kimiUpdated != "2026-02-03 04:05:06" {
		t.Fatalf("KimiAccounts.UpdatedAt should inherit CreatedAt, got %q", kimiUpdated)
	}

	// 二次初始化幂等
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("second InitializeDatabase failed: %v", err)
	}
}

func TestInitializeDatabase_AddsGoogleDeviceProfileColumnOnLegacyDB(t *testing.T) {
	b, err := Open(filepath.Join(t.TempDir(), "legacy-google.db"), nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer b.Close()

	ctx := context.Background()
	// 模拟老库 GoogleAccounts（尚无 DeviceProfileJson 列）
	if _, err := b.writer.ExecContext(ctx, `CREATE TABLE "GoogleAccounts"(
		"Id" uniqueidentifier NOT NULL PRIMARY KEY,
		"DisplayName" varchar(200) NOT NULL,
		"AccountKind" varchar(50) NOT NULL,
		"LinkedSiteId" uniqueidentifier NOT NULL,
		"IsEnabled" bit NOT NULL,
		"RequiresReauth" bit NOT NULL,
		"DisabledByFeatureToggle" bit NOT NULL,
		"ManuallyDisabled" bit NOT NULL,
		"DisabledByUpstream" bit NOT NULL,
		"IsQuotaCooling" bit NOT NULL,
		"CreatedAt" datetime NOT NULL)`); err != nil {
		t.Fatalf("seed legacy GoogleAccounts: %v", err)
	}
	if _, err := b.writer.ExecContext(ctx, `INSERT INTO "GoogleAccounts"
		("Id","DisplayName","AccountKind","LinkedSiteId","IsEnabled","RequiresReauth","DisabledByFeatureToggle","ManuallyDisabled","DisabledByUpstream","IsQuotaCooling","CreatedAt")
		VALUES ('55555555-5555-5555-5555-555555555555','LegacyG','Antigravity','66666666-6666-6666-6666-666666666666',1,0,0,0,0,0,'2026-01-01 00:00:00')`); err != nil {
		t.Fatalf("insert legacy GoogleAccount: %v", err)
	}

	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("InitializeDatabase on legacy GoogleAccounts failed: %v", err)
	}

	var dp sql.NullString
	var name string
	if err := b.reader.QueryRowContext(ctx, `SELECT DisplayName, DeviceProfileJson FROM GoogleAccounts WHERE Id='55555555-5555-5555-5555-555555555555'`).Scan(&name, &dp); err != nil {
		t.Fatalf("query migrated GoogleAccounts.DeviceProfileJson failed: %v", err)
	}
	if name != "LegacyG" || dp.Valid {
		t.Fatalf("expected preserved row LegacyG with NULL DeviceProfileJson, got name=%q dp=%+v", name, dp)
	}
}
