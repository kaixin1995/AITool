package pools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type poolSpyCache struct {
	deletedEntries []string
	routeTargets   int
	modelMeta      int
}

func (c *poolSpyCache) InvalidateDeletedRouteEntry(name string) {
	c.deletedEntries = append(c.deletedEntries, name)
}
func (c *poolSpyCache) InvalidateRouteTargets()  { c.routeTargets++ }
func (c *poolSpyCache) InvalidateModelMetadata() { c.modelMeta++ }

func setupPoolFixture(t *testing.T) (*sqlite.Backend, *poolSpyCache, *Plugin) {
	t.Helper()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "pools.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	cache := &poolSpyCache{}
	p := NewPlugin(PluginDeps{
		Writer: b.Writer(),
		Reader: b.Reader(),
		Cache:  cache,
		DeviceVendors: func() []VendorDescriptor {
			return []VendorDescriptor{{VendorKey: "minimax-cn", Label: "MiniMax Code"}}
		},
	})
	return b, cache, p
}

func seedCodexAccountWithModels(t *testing.T, b *sqlite.Backend, name string, models ...string) (accID, siteID string) {
	t.Helper()
	ctx := context.Background()
	accID = newGUID()
	siteID = newGUID()
	ms := domain.ManagedSourceCodex
	now := domain.NowDbTime()
	if err := storage.Insert(ctx, b.Writer(), &domain.Site{
		Id: siteID, Name: name, BaseUrl: "https://chatgpt.com/backend-api", EndpointPathMode: "versioned-base",
		ProtocolType: "Responses", SupportsResponses: true, ManagedSource: &ms, IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	pt := "plus"
	if err := storage.Insert(ctx, b.Writer(), &domain.CodexAccount{
		Id: accID, DisplayName: name, PlanType: &pt, LinkedSiteId: siteID, IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		var item domain.ModelLibraryItem
		found, _ := storage.QueryFirst(ctx, b.Reader(), &item, `ModelName = ?`, m)
		if !found {
			item = domain.ModelLibraryItem{Id: newGUID(), ModelName: m, DisplayName: m, IsEnabled: true, CreatedAt: now, ClientEmulation: domain.EmulationNone}
			if err := storage.Insert(ctx, b.Writer(), &item); err != nil {
				t.Fatal(err)
			}
		}
		if err := storage.Insert(ctx, b.Writer(), &domain.SiteModelMapping{
			Id: newGUID(), SiteId: siteID, ModelLibraryItemId: item.Id, RemoteModelName: m, IsEnabled: true, ClientEmulation: domain.EmulationNone,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return accID, siteID
}

func TestPoolLifecycleCollisionAndReconciliation(t *testing.T) {
	b, cache, p := setupPoolFixture(t)
	ctx := context.Background()

	_, site1 := seedCodexAccountWithModels(t, b, "AccB", "gpt-5", "gpt-4o")
	acc2, site2 := seedCodexAccountWithModels(t, b, "AccA", "gpt-5")

	// Pre-create manual route on "gpt-4o" -> must be skipped by pool collision check
	manualEntry := domain.ProxyRouteEntry{Id: newGUID(), EntryName: "gpt-4o", CreatedAt: domain.NowDbTime()}
	if err := storage.Insert(ctx, b.Writer(), &manualEntry); err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	router.Route(AdminRoutePrefix, p.Admin().Mount)

	// Create auto pool via HTTP
	createBody, _ := json.Marshal(map[string]any{
		"name":               "codex-pool",
		"vendorKey":          "codex",
		"planType":           "plus",
		"autoIncludeMembers": true,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, AdminRoutePrefix+"/", bytes.NewReader(createBody))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"modelCount":1`) || !strings.Contains(rec.Body.String(), `"ruleCount":2`) || !strings.Contains(rec.Body.String(), `"skippedModels":["gpt-4o"]`) {
		t.Fatalf("unexpected create pool response (%d): %s", rec.Code, rec.Body.String())
	}

	var parsed struct {
		Data struct {
			PoolID string     `json:"poolId"`
			Sync   SyncResult `json:"sync"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	poolID := parsed.Data.PoolID

	// Verify reconciliation skips unchanged and picks up new site mapping
	if err := p.Reconciliation().RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	_, _ = site1, acc2
	item2 := domain.ModelLibraryItem{Id: newGUID(), ModelName: "codex-mini", DisplayName: "codex-mini", IsEnabled: true, CreatedAt: domain.NowDbTime(), ClientEmulation: domain.EmulationNone}
	_ = storage.Insert(ctx, b.Writer(), &item2)
	_ = storage.Insert(ctx, b.Writer(), &domain.SiteModelMapping{
		Id: newGUID(), SiteId: site2, ModelLibraryItemId: item2.Id, RemoteModelName: "codex-mini", IsEnabled: true, ClientEmulation: domain.EmulationNone,
	})
	if err := p.Reconciliation().RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	cnt, _ := storage.Count(ctx, b.Reader(), domain.ProxyRouteEntry{}, `ManagedByPoolId = ?`, poolID)
	if cnt != 2 {
		t.Fatalf("expected 2 managed entries after reconcile, got %d", cnt)
	}

	// Update whitelist -> keep only gpt-5 (codex-mini pruned)
	updBody, _ := json.Marshal(map[string]any{"exposedModels": []string{"gpt-5"}})
	recUpd := httptest.NewRecorder()
	reqUpd := httptest.NewRequest(http.MethodPut, AdminRoutePrefix+"/"+poolID+"/models", bytes.NewReader(updBody))
	reqUpd.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recUpd, reqUpd)
	if recUpd.Code != 200 || !strings.Contains(recUpd.Body.String(), `"modelCount":1`) {
		t.Fatalf("unexpected update models (%d): %s", recUpd.Code, recUpd.Body.String())
	}
	if len(cache.deletedEntries) == 0 {
		t.Fatal("expected deleted entry invalidation for codex-mini")
	}

	// Delete pool -> cleans up generated entries/rules, keeps manual "gpt-4o"
	recDel := httptest.NewRecorder()
	router.ServeHTTP(recDel, httptest.NewRequest(http.MethodDelete, AdminRoutePrefix+"/"+poolID, nil))
	if recDel.Code != 200 {
		t.Fatalf("delete pool failed: %d %s", recDel.Code, recDel.Body.String())
	}
	manualStill, _ := storage.Count(ctx, b.Reader(), domain.ProxyRouteEntry{}, `EntryName = 'gpt-4o'`)
	if manualStill != 1 {
		t.Fatal("manual entry must survive pool delete")
	}
	poolGone, _ := storage.Count(ctx, b.Reader(), domain.ProxyRouteEntry{}, `ManagedByPoolId = ?`, poolID)
	if poolGone != 0 {
		t.Fatalf("expected pool entries deleted, got %d", poolGone)
	}
	_ = time.Second
}

func seedRelaySiteWithModels(t *testing.T, b *sqlite.Backend, name string, models ...string) string {
	t.Helper()
	ctx := context.Background()
	siteID := newGUID()
	now := domain.NowDbTime()
	if err := storage.Insert(ctx, b.Writer(), &domain.Site{
		Id: siteID, Name: name, BaseUrl: "https://relay.example.com", EndpointPathMode: "standard-root",
		ApiKey: "sk-relay", ProtocolType: "OpenAI", SupportsOpenAi: true, SupportsResponses: true,
		IsEnabled: true, ClientEmulation: domain.EmulationNone, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	seedMappingsForSite(t, b, siteID, models...)
	return siteID
}

func seedMappingsForSite(t *testing.T, b *sqlite.Backend, siteID string, models ...string) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowDbTime()
	for _, m := range models {
		var item domain.ModelLibraryItem
		found, _ := storage.QueryFirst(ctx, b.Reader(), &item, `ModelName = ?`, m)
		if !found {
			item = domain.ModelLibraryItem{Id: newGUID(), ModelName: m, DisplayName: m, IsEnabled: true, CreatedAt: now, ClientEmulation: domain.EmulationNone}
			if err := storage.Insert(ctx, b.Writer(), &item); err != nil {
				t.Fatal(err)
			}
		}
		if err := storage.Insert(ctx, b.Writer(), &domain.SiteModelMapping{
			Id: newGUID(), SiteId: siteID, ModelLibraryItemId: item.Id, RemoteModelName: m, IsEnabled: true, ClientEmulation: domain.EmulationNone,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

type fakeBootstrapper struct {
	fn func(ctx context.Context) (BootstrapReport, error)
}

func (f fakeBootstrapper) BootstrapMissingMappings(ctx context.Context) (BootstrapReport, error) {
	return f.fn(ctx)
}

func TestAutoGenerateMixedOAuthAndRelayVendorIsolationAndTiers(t *testing.T) {
	b, _, p := setupPoolFixture(t)
	ctx := context.Background()

	_, oauthSiteID := seedCodexAccountWithModels(t, b, "CodexTeam1", "gpt-5")
	relaySiteID := seedRelaySiteWithModels(t, b, "MegaRelay", "gpt-5", "claude-sonnet-4-6")

	router := chi.NewRouter()
	router.Route(AdminRoutePrefix, p.Admin().Mount)

	// 1. 预览
	recPrev := httptest.NewRecorder()
	router.ServeHTTP(recPrev, httptest.NewRequest(http.MethodPost, AdminRoutePrefix+"/auto-preview", strings.NewReader(`{}`)))
	if recPrev.Code != 200 {
		t.Fatalf("auto-preview failed (%d): %s", recPrev.Code, recPrev.Body.String())
	}
	var prevResp struct {
		Data AutoPoolPreviewResult `json:"data"`
	}
	if err := json.Unmarshal(recPrev.Body.Bytes(), &prevResp); err != nil {
		t.Fatal(err)
	}
	if len(prevResp.Data.Items) != 2 {
		t.Fatalf("expected 2 preview pools (codex & claude), got %+v", prevResp.Data.Items)
	}

	// 2. 一键生成（默认 oauth_first）
	recGen := httptest.NewRecorder()
	router.ServeHTTP(recGen, httptest.NewRequest(http.MethodPost, AdminRoutePrefix+"/auto-generate", strings.NewReader(`{"priorityMode":"oauth_first"}`)))
	if recGen.Code != 200 {
		t.Fatalf("auto-generate failed (%d): %s", recGen.Code, recGen.Body.String())
	}
	var genResp struct {
		Data AutoGenerateResult `json:"data"`
	}
	if err := json.Unmarshal(recGen.Body.Bytes(), &genResp); err != nil {
		t.Fatal(err)
	}
	if genResp.Data.CreatedCount != 2 || genResp.Data.UpdatedCount != 0 {
		t.Fatalf("expected created=2 updated=0, got %+v", genResp.Data)
	}

	var codexPool, claudePool *AutoGeneratePoolItem
	for i := range genResp.Data.Pools {
		if genResp.Data.Pools[i].VendorKey == "codex" {
			codexPool = &genResp.Data.Pools[i]
		}
		if genResp.Data.Pools[i].VendorKey == "claude" {
			claudePool = &genResp.Data.Pools[i]
		}
	}
	if codexPool == nil || claudePool == nil {
		t.Fatalf("missing expected pools: %+v", genResp.Data.Pools)
	}
	// Codex 池应只暴露 gpt-5（绝不包含 claude-sonnet-4-6），且规则数为 2（OAuth + Relay）
	if codexPool.Sync.ModelCount != 1 || codexPool.Sync.RuleCount != 2 {
		t.Fatalf("codex pool sync mismatch: %+v", codexPool.Sync)
	}
	// Claude 池应只暴露 claude-sonnet-4-6，规则数为 1（Relay）
	if claudePool.Sync.ModelCount != 1 || claudePool.Sync.RuleCount != 1 {
		t.Fatalf("claude pool sync mismatch: %+v", claudePool.Sync)
	}

	// 验证 Codex 池下 gpt-5 规则的 ModelPriority：OAuth=0, Relay=1
	var gptRules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, b.Reader(), &gptRules, `ExternalModelName = 'gpt-5'`); err != nil {
		t.Fatal(err)
	}
	if len(gptRules) != 2 {
		t.Fatalf("expected 2 rules for gpt-5, got %d", len(gptRules))
	}
	mpBySite := map[string]int{}
	for _, r := range gptRules {
		mpBySite[strings.ToLower(r.SiteId)] = r.ModelPriority
	}
	if mpBySite[strings.ToLower(oauthSiteID)] != 0 || mpBySite[strings.ToLower(relaySiteID)] != 1 {
		t.Fatalf("expected oauth=0 relay=1 under oauth_first, got %+v", mpBySite)
	}

	// 3. 切换为 site_first 并新增第 2 个 Codex 账号，二次一键更新应幂等增量更新并校准 ModelPriority
	_, oauthSite2ID := seedCodexAccountWithModels(t, b, "CodexTeam2", "gpt-5")
	recGen2 := httptest.NewRecorder()
	router.ServeHTTP(recGen2, httptest.NewRequest(http.MethodPost, AdminRoutePrefix+"/auto-generate", strings.NewReader(`{"priorityMode":"site_first"}`)))
	if recGen2.Code != 200 {
		t.Fatalf("second auto-generate failed (%d): %s", recGen2.Code, recGen2.Body.String())
	}
	var genResp2 struct {
		Data AutoGenerateResult `json:"data"`
	}
	if err := json.Unmarshal(recGen2.Body.Bytes(), &genResp2); err != nil {
		t.Fatal(err)
	}
	if genResp2.Data.CreatedCount != 0 || genResp2.Data.UpdatedCount != 2 {
		t.Fatalf("expected created=0 updated=2 on second run, got %+v", genResp2.Data)
	}
	var gptRules2 []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, b.Reader(), &gptRules2, `ExternalModelName = 'gpt-5'`); err != nil {
		t.Fatal(err)
	}
	if len(gptRules2) != 3 {
		t.Fatalf("expected 3 rules for gpt-5 after adding 2nd oauth account, got %d", len(gptRules2))
	}
	mpBySite2 := map[string]int{}
	for _, r := range gptRules2 {
		mpBySite2[strings.ToLower(r.SiteId)] = r.ModelPriority
	}
	if mpBySite2[strings.ToLower(relaySiteID)] != 0 || mpBySite2[strings.ToLower(oauthSiteID)] != 1 || mpBySite2[strings.ToLower(oauthSite2ID)] != 1 {
		t.Fatalf("expected relay=0 oauth1=1 oauth2=1 under site_first, got %+v", mpBySite2)
	}
}

func TestAutoGenerateBootstrapsUnmappedAndClaimsDirectRoutes(t *testing.T) {
	b, _, p := setupPoolFixture(t)
	ctx := context.Background()

	// 0 映射的 Codex 账号 + 0 映射的普通中转站
	_, oauthSiteID := seedCodexAccountWithModels(t, b, "FreshCodex")
	relaySiteID := seedRelaySiteWithModels(t, b, "FreshRelay")

	// 预先存在两条手工路由：
	// 1) gpt-5 -> 同模型直连（应被自动收编）
	// 2) gpt-5-custom -> 跨模型重写（复杂路由，应安全跳过不被破坏）
	now := domain.NowDbTime()
	if err := storage.Insert(ctx, b.Writer(), &domain.ProxyRouteEntry{Id: newGUID(), EntryName: "gpt-5", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, b.Writer(), &domain.ProxyRouteRule{
		Id: newGUID(), ExternalModelName: "gpt-5", UpstreamModelName: "gpt-5", TargetKind: "Site",
		SiteId: relaySiteID, SiteModelName: "gpt-5", Priority: 0, ModelPriority: 0, InstancePriority: 0,
		IsEnabled: true, AvailabilityMode: "AllDay", TimeRangesJson: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, b.Writer(), &domain.ProxyRouteEntry{Id: newGUID(), EntryName: "gpt-5-custom", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, b.Writer(), &domain.ProxyRouteRule{
		Id: newGUID(), ExternalModelName: "gpt-5-custom", UpstreamModelName: "gpt-5-real", TargetKind: "Site",
		SiteId: relaySiteID, SiteModelName: "gpt-5-real", Priority: 0, ModelPriority: 0, InstancePriority: 0,
		IsEnabled: true, AvailabilityMode: "AllDay", TimeRangesJson: "[]",
	}); err != nil {
		t.Fatal(err)
	}

	p.SetBootstrapper(fakeBootstrapper{
		fn: func(ctx context.Context) (BootstrapReport, error) {
			seedMappingsForSite(t, b, oauthSiteID, "gpt-5", "gpt-5-custom")
			seedMappingsForSite(t, b, relaySiteID, "gpt-5")
			return BootstrapReport{
				BootstrappedAccounts: 1,
				BootstrappedSites:    1,
				ImportedModels:       3,
			}, nil
		},
	})

	// 预览阶段应识别到 1 个未分类 0 映射中转站 + 1 个未映射 Codex 账号
	prev, err := p.Sync().PreviewAutoPools(ctx, nil, AutoPoolPreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(prev.UnclassifiedUnmappedSites) != 1 || prev.UnclassifiedUnmappedSites[0].SiteName != "FreshRelay" {
		t.Fatalf("expected 1 unclassified unmapped site, got %+v", prev.UnclassifiedUnmappedSites)
	}
	if len(prev.Items) != 1 || prev.Items[0].UnmappedCount != 1 {
		t.Fatalf("expected codex preview with unmappedCount=1, got %+v", prev.Items)
	}

	// 一键生成：应自动补齐映射、收编 gpt-5、安全跳过复杂路由 gpt-5-custom
	res, err := p.Sync().AutoGeneratePools(ctx, nil, AutoGenerateRequest{PriorityMode: PriorityOAuthFirst})
	if err != nil {
		t.Fatal(err)
	}
	if res.Bootstrap.BootstrappedAccounts != 1 || res.Bootstrap.BootstrappedSites != 1 {
		t.Fatalf("unexpected bootstrap report: %+v", res.Bootstrap)
	}
	if res.CreatedCount != 1 || len(res.Pools) != 1 {
		t.Fatalf("expected 1 created codex pool, got %+v", res)
	}
	cp := res.Pools[0]
	if cp.OAuthCount != 1 || cp.SiteCount != 1 || cp.Sync.ModelCount != 1 || cp.Sync.RuleCount != 2 {
		t.Fatalf("unexpected codex pool sync result: %+v", cp)
	}
	if len(cp.Sync.SkippedModels) != 1 || cp.Sync.SkippedModels[0] != "gpt-5-custom" {
		t.Fatalf("expected complex route gpt-5-custom skipped, got %+v", cp.Sync.SkippedModels)
	}
	// 验证 gpt-5 入口已被收编托管
	var entry domain.ProxyRouteEntry
	found, err := storage.QueryFirst(ctx, b.Reader(), &entry, `EntryName = 'gpt-5'`)
	if err != nil || !found || entry.ManagedByPoolId == nil || !strings.EqualFold(*entry.ManagedByPoolId, cp.PoolID) {
		t.Fatalf("expected gpt-5 entry claimed by pool %s, got %+v", cp.PoolID, entry)
	}
	// 验证 gpt-5-custom 入口仍保持手工未托管
	var customEntry domain.ProxyRouteEntry
	found, err = storage.QueryFirst(ctx, b.Reader(), &customEntry, `EntryName = 'gpt-5-custom'`)
	if err != nil || !found || customEntry.ManagedByPoolId != nil {
		t.Fatalf("expected gpt-5-custom entry untouched, got %+v", customEntry)
	}
}
