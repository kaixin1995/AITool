package sqlite

import (
	"context"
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
	// 30 张 .NET 表 + PluginStates
	var n int
	if err := b.reader.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 31 {
		t.Fatalf("表数应为 31（30+PluginStates）, got %d", n)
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
	// 明文密钥清洗
	var postPlain int
	if err := b.reader.QueryRow(`SELECT COUNT(*) FROM ProxyAccessKeys WHERE PlainKey <> ''`).Scan(&postPlain); err != nil {
		t.Fatal(err)
	}
	if postPlain != 0 {
		t.Fatalf("PlainKey 未清洗: %d 行仍有明文", postPlain)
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
