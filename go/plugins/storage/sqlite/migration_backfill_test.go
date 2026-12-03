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

func TestStartupBackfillsOAuthClientEmulations(t *testing.T) {
	b, err := Open(filepath.Join(t.TempDir(), "oauth_emu.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	ctx := context.Background()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}

	now := "2026-12-03 00:00:00"
	// 预置 5 类 OAuth 站点和对应模型映射（均为 None / AntigravityDesktop）+ 1 条用户手动选定 CodexVsCode 的映射
	setupSQL := []string{
		`INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt) VALUES ('m-1','demo','demo','chat','','None',1,'` + now + `')`,
		`INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, ClientEmulation, ManagedSource, CreatedAt) VALUES ('s-codex','Codex','https://chatgpt.com','versioned-base','k','OpenAI',0,0,1,1,'None','Codex','` + now + `')`,
		`INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, ClientEmulation, ManagedSource, CreatedAt) VALUES ('s-google','Google','https://cloudcode','standard-root','k','Gemini',0,0,0,1,'None','Google','` + now + `')`,
		`INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, ClientEmulation, ManagedSource, CreatedAt) VALUES ('s-wb-cn','WB','https://copilot.tencent.com/v2','versioned-base','k','OpenAI',1,0,0,1,'None','device_oauth','` + now + `')`,
		`INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, ClientEmulation, ManagedSource, CreatedAt) VALUES ('s-wb-gl','WBG','https://www.workbuddy.ai/v2','versioned-base','k','OpenAI',1,0,0,1,'None','device_oauth','` + now + `')`,
		`INSERT INTO DeviceOAuthAccounts (Id, VendorKey, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth, ManuallyDisabled, DisabledByFeatureToggle, IsDeleted, CreatedAt, UpdatedAt) VALUES ('da-1','workbuddy-cn','WB',0,'S-WB-CN',1,0,0,0,0,'` + now + `','` + now + `')`,
		`INSERT INTO DeviceOAuthAccounts (Id, VendorKey, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth, ManuallyDisabled, DisabledByFeatureToggle, IsDeleted, CreatedAt, UpdatedAt) VALUES ('da-2','workbuddy-global','WBG',0,'S-WB-GL',1,0,0,0,0,'` + now + `','` + now + `')`,
		`INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation) VALUES ('mp-codex-def','s-codex','m-1','gpt-5','imported',0,1,'None')`,
		`INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation) VALUES ('mp-codex-custom','s-codex','m-1','gpt-5-mini','imported',0,1,'CodexVsCode')`,
		`INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation) VALUES ('mp-google','s-google','m-1','gemini-3','imported',0,1,'AntigravityDesktop')`,
		`INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation) VALUES ('mp-wb-cn','s-wb-cn','m-1','deepseek-v4.1-flash','imported',0,1,'None')`,
		`INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation) VALUES ('mp-wb-gl','s-wb-gl','m-1','glm-5.3','imported',0,1,'None')`,
	}
	for _, stmt := range setupSQL {
		if _, err := b.Writer().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed failed (%s): %v", stmt, err)
		}
	}

	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("backfill InitializeDatabase: %v", err)
	}

	check := func(table, id, want string) {
		t.Helper()
		var got string
		if err := b.Reader().QueryRowContext(ctx, "SELECT ClientEmulation FROM "+table+" WHERE Id=?", id).Scan(&got); err != nil || got != want {
			t.Fatalf("%s[%s] ClientEmulation want %q got %q err=%v", table, id, want, got, err)
		}
	}
	check("Sites", "s-codex", "CodexCli")
	check("Sites", "s-google", "Antigravity")
	check("Sites", "s-wb-cn", "WorkBuddy")
	check("Sites", "s-wb-gl", "WorkBuddyGlobal")
	check("SiteModelMappings", "mp-codex-def", "CodexCli")
	check("SiteModelMappings", "mp-codex-custom", "CodexVsCode")
	check("SiteModelMappings", "mp-google", "Antigravity")
	check("SiteModelMappings", "mp-wb-cn", "WorkBuddy")
	check("SiteModelMappings", "mp-wb-gl", "WorkBuddyGlobal")
}
