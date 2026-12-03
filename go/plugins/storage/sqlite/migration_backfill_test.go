package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

func TestStartupBackfillsLegacyRouteEntriesAndEmptyDbTimeStrings(t *testing.T) {
	b, err := Open(filepath.Join(t.TempDir(), "legacy.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	ctx := context.Background()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}

	// 模拟老库纯规则入口 1M（TargetKind 为空且无 ProxyRouteEntries）+ 账号可空时间列脏空串
	if _, err := b.Writer().ExecContext(ctx, `INSERT INTO ProxyRouteRules
		(Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
		VALUES ('r-legacy-1m', '1M', 'claude', '', 'SITE-1', 'claude', 0, 0, 0, 1, 'AllDay', '[]')`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Writer().ExecContext(ctx, `INSERT INTO CodexAccounts
		(Id, DisplayName, IsDisplayNameCustom, Email, AccessToken, RefreshToken, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, LastQuotaCheckedAt, CreatedAt)
		VALUES ('ACC-1', 'c1', 0, 'a@b.c', 'at', 'rt', 'SITE-1', 1, 0, 0, 0, 0, '', '2026-12-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}

	// 二次启动初始化必须幂等补齐 ProxyRouteEntries、归一化 TargetKind、清洗空时间串
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("second InitializeDatabase: %v", err)
	}

	var kind string
	if err := b.Reader().QueryRowContext(ctx, `SELECT TargetKind FROM ProxyRouteRules WHERE Id = 'r-legacy-1m'`).Scan(&kind); err != nil || kind != "Site" {
		t.Fatalf("want TargetKind=Site, got %q err=%v", kind, err)
	}
	var entryCnt int
	if err := b.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM ProxyRouteEntries WHERE EntryName = '1M'`).Scan(&entryCnt); err != nil || entryCnt != 1 {
		t.Fatalf("want 1 backfilled ProxyRouteEntries for 1M, got %d err=%v", entryCnt, err)
	}
	var accs []domain.CodexAccount
	if err := storage.QueryAll(ctx, b.Reader(), &accs, `1=1`); err != nil || len(accs) != 1 || accs[0].LastQuotaCheckedAt != nil {
		t.Fatalf("CodexAccount empty datetime scan failed: err=%v accs=%+v", err, accs)
	}
}
