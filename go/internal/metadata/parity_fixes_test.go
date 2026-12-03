package metadata

import (
	"context"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

func TestUppercaseGUIDChatAndDevtoolsQueries(t *testing.T) {
	c, b := newCacheDB(t)
	ctx := context.Background()

	upperSite := "AAAA1111-1111-1111-1111-111111111111"
	upperModel := "BBBB2222-2222-2222-2222-222222222222"
	upperProfile := "CCCC3333-3333-3333-3333-333333333333"
	upperKey := "DDDD4444-4444-4444-4444-444444444444"

	insert(t, b, &domain.CompatibilityProfile{
		Id: upperProfile, Name: "prof-1", RulesJson: `[{"type":"strip"}]`, IsEnabled: true,
		CreatedAt: domain.NowDbTime(), UpdatedAt: domain.NowDbTime(),
	})
	insert(t, b, &domain.Site{
		Id: upperSite, Name: "MigratedSite", BaseUrl: "https://s.test", EndpointPathMode: "standard-root",
		ApiKey: "", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true,
		CreatedAt: domain.NowDbTime(), ClientEmulation: domain.EmulationNone,
	})
	insert(t, b, &domain.SiteKey{
		Id: upperKey, SiteId: upperSite, KeyValue: "sk-upper", Priority: 0, IsEnabled: true, CreatedAt: domain.NowDbTime(),
	})
	insert(t, b, &domain.ModelLibraryItem{
		Id: upperModel, ModelName: "gpt-migrated", DisplayName: "GPT Migrated", ModelType: "chat",
		CompatibilityProfileId: &upperProfile, ClientEmulation: domain.EmulationNone, IsEnabled: true,
		CreatedAt: domain.NowDbTime(),
	})
	insert(t, b, &domain.SiteModelMapping{
		Id: "EEEE5555-5555-5555-5555-555555555555", SiteId: upperSite, ModelLibraryItemId: upperModel,
		RemoteModelName: "gpt-migrated", MaxConcurrency: 7, IsEnabled: true, ClientEmulation: domain.EmulationNone,
	})
	insert(t, b, &domain.ProxyRouteRule{
		Id: "FFFF6666-6666-6666-6666-666666666666", ExternalModelName: "1M", UpstreamModelName: "gpt-migrated",
		TargetKind: "Site", SiteId: upperSite, SiteModelName: "gpt-migrated",
		Priority: 0, ModelPriority: 0, InstancePriority: 0, IsEnabled: true, AvailabilityMode: "AllDay",
	})

	// 1) 在线对话模型下拉必须能看到迁移库大写 GUID 模型
	chatModels, err := c.GetChatModels(ctx)
	if err != nil {
		t.Fatalf("GetChatModels: %v", err)
	}
	if len(chatModels) != 1 || chatModels[0].DisplayName != "gpt-migrated" || chatModels[0].AvailableSiteCount != 1 {
		t.Fatalf("GetChatModels unexpected: %+v", chatModels)
	}

	// 2) 开发者调试器模型列表必须能看到 1M
	devModels, err := c.GetDeveloperDebugModels(ctx)
	if err != nil {
		t.Fatalf("GetDeveloperDebugModels: %v", err)
	}
	if len(devModels) != 1 || devModels[0].ModelName != "1M" || devModels[0].RouteCount != 1 {
		t.Fatalf("GetDeveloperDebugModels unexpected: %+v", devModels)
	}

	// 3) 小写 ID 查询大写 DB 主键
	m, ok, err := c.GetEnabledModelByID(ctx, strings.ToLower(upperModel))
	if err != nil || !ok || m.ModelName != "gpt-migrated" {
		t.Fatalf("GetEnabledModelByID lower failed: ok=%v err=%v m=%+v", ok, err, m)
	}
	lowProf := strings.ToLower(upperProfile)
	if rules := LoadCompatibilityRules(ctx, b.Reader(), &lowProf); rules != `[{"type":"strip"}]` {
		t.Fatalf("LoadCompatibilityRules lower failed: %q", rules)
	}

	// 4) /v1/models 路由模型包含自定义入口 1M
	routeModels, err := c.GetEnabledRouteModels(ctx)
	if err != nil {
		t.Fatalf("GetEnabledRouteModels: %v", err)
	}
	if len(routeModels) != 1 || routeModels[0].ModelName != "1M" {
		t.Fatalf("GetEnabledRouteModels unexpected: %+v", routeModels)
	}

	// 5) 多 Key 并发上限按 SiteKeyId 可命中
	lim, err := c.GetModelConcurrencyLimit(ctx, upperSite, strings.ToLower(upperKey), "gpt-migrated")
	if err != nil || lim != 7 {
		t.Fatalf("GetModelConcurrencyLimit want 7, got %d err=%v", lim, err)
	}
}

func TestKeylessSiteProducesTargetAndFallbackGroupOrderPreserved(t *testing.T) {
	c, b := newCacheDB(t)
	ctx := context.Background()

	// 本地无密钥站点（无 SiteKeys 且 ApiKey=""）
	insert(t, b, &domain.Site{
		Id: "site-local", Name: "Ollama", BaseUrl: "http://127.0.0.1:11434", EndpointPathMode: "standard-root",
		ApiKey: "", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true,
		CreatedAt: domain.NowDbTime(), ClientEmulation: domain.EmulationNone,
	})
	insert(t, b, &domain.Site{
		Id: "site-backup", Name: "Backup", BaseUrl: "https://b.test", EndpointPathMode: "standard-root",
		ApiKey: "sk-b", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true,
		CreatedAt: domain.NowDbTime(), ClientEmulation: domain.EmulationNone,
	})
	srcEntryID := "entry-src-1"
	insert(t, b, &domain.ProxyRouteEntry{Id: srcEntryID, EntryName: "src-pool", CreatedAt: domain.NowDbTime()})
	insert(t, b, &domain.ProxyRouteRule{
		Id: "r-src", ExternalModelName: "src-pool", UpstreamModelName: "m-src", TargetKind: "Site",
		SiteId: "site-backup", SiteModelName: "m-src", Priority: 0, ModelPriority: 0, InstancePriority: 0,
		IsEnabled: true, AvailabilityMode: "AllDay",
	})
	// 入口 combo：先直连无 Key 本地站（Priority=0, ModelPriority=5），再引用 src-pool（Priority=1, ModelPriority=0）
	insert(t, b, &domain.ProxyRouteRule{
		Id: "r-direct", ExternalModelName: "combo", UpstreamModelName: "llama3", TargetKind: "Site",
		SiteId: "site-local", SiteModelName: "llama3", Priority: 0, ModelPriority: 5, InstancePriority: 0,
		IsEnabled: true, AvailabilityMode: "AllDay",
	})
	insert(t, b, &domain.ProxyRouteRule{
		Id: "r-ref", ExternalModelName: "combo", UpstreamModelName: "src-pool", TargetKind: "RouteEntry",
		TargetRouteEntryId: &srcEntryID, SiteId: "00000000-0000-0000-0000-000000000000", SiteModelName: "",
		Priority: 1, ModelPriority: 0, InstancePriority: 0, IsEnabled: true, AvailabilityMode: "AllDay",
	})

	targets, err := c.GetRouteTargets(ctx, "combo")
	if err != nil {
		t.Fatalf("GetRouteTargets: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("want 2 targets (including keyless site), got %d", len(targets))
	}
	// FallbackGroupOrder=0 的直连本地站必须排在 FallbackGroupOrder=1 的引用组之前
	if targets[0].SiteId != "site-local" || targets[1].SiteId != "site-backup" {
		t.Fatalf("FallbackGroupOrder broken: [0]=%s [1]=%s", targets[0].SiteId, targets[1].SiteId)
	}
}
