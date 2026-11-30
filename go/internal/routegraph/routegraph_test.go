package routegraph

// 测试搬运自 .NET SiteCascadeDeleterTests / SiteCascadeTransactionIsolationTests
//（涉及 ModelsApiController 与元数据缓存延迟刷新的用例留待对应模块移植时补）。

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type recordingCache struct {
	deletedEntries []string
	modelMetadata  int
	routeTargets   int
}

func (c *recordingCache) InvalidateDeletedRouteEntry(entryName string) {
	c.deletedEntries = append(c.deletedEntries, entryName)
}
func (c *recordingCache) InvalidateModelMetadata() { c.modelMetadata++ }
func (c *recordingCache) reset()                   { *c = recordingCache{} }
func (c *recordingCache) InvalidateRouteTargets()  { c.routeTargets++ }

type fixture struct {
	t     *testing.T
	db    *sql.DB
	cache *recordingCache
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	backend, err := sqlite.Open(filepath.Join(t.TempDir(), "cascade.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, db: backend.Writer(), cache: &recordingCache{}}
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(context.Background(), query, args...); err != nil {
		f.t.Fatalf("exec %s: %v", firstLine(query), err)
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func (f *fixture) count(table, where string, args ...any) int {
	f.t.Helper()
	var n int
	q := "SELECT COUNT(*) FROM " + table
	if where != "" {
		q += " WHERE " + where
	}
	if err := f.db.QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
		f.t.Fatalf("count %s: %v", table, err)
	}
	return n
}

var now = domain.FormatDbTime(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

func (f *fixture) site(id, name string) {
	f.exec(`INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled,
		SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt) VALUES (?, ?, 'https://x', 'standard-root', 'k', 'OpenAI', 'None', 1, 1, 0, 0, ?)`,
		id, name, now)
}

func (f *fixture) key(id, siteID string) {
	f.exec(`INSERT INTO SiteKeys (Id, SiteId, KeyValue, Priority, IsEnabled, CreatedAt) VALUES (?, ?, 'k1', 0, 1, ?)`, id, siteID, now)
}

func (f *fixture) model(id, name string) {
	f.exec(`INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		VALUES (?, ?, ?, 'chat', '', 'None', 1, ?)`, id, name, name, now)
}

func (f *fixture) mapping(id, siteID, modelID, remote string, enabled bool) {
	f.exec(`INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
		VALUES (?, ?, ?, ?, '', 0, ?, 'None')`, id, siteID, modelID, remote, enabled)
}

func (f *fixture) entry(id, name string) {
	f.exec(`INSERT INTO ProxyRouteEntries (Id, EntryName, IsDisabled, CreatedAt) VALUES (?, ?, 0, ?)`, id, name, now)
}

// rule 直接指向站点的规则（TargetKind 缺省 Site）。
func (f *fixture) rule(id, external, siteID, siteModel string, enabled bool) {
	f.exec(`INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority,
		ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
		VALUES (?, ?, ?, 'Site', ?, ?, 0, 0, 0, ?, 'AllDay', '[]')`, id, external, siteModel, siteID, siteModel, enabled)
}

// reference 引用另一入口的规则（哨兵字段 SiteId/SiteModelName 与直接站点规则相同，用于证明 TargetKind 决定归属）。
func (f *fixture) reference(id, external, targetEntryID, targetName, sentinelSiteID, sentinelModel string, enabled bool) {
	f.exec(`INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, TargetRouteEntryId, TargetRouteEntryName,
		SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
		VALUES (?, ?, ?, 'RouteEntry', ?, ?, ?, ?, 0, 0, 0, ?, 'AllDay', '[]')`,
		id, external, sentinelModel, targetEntryID, targetName, sentinelSiteID, sentinelModel, enabled)
}

// seed 对齐 .NET SeedData：站点 + 模型 + 映射 + 入口 + 启用的直接规则。
func (f *fixture) seed(siteID, modelID, modelName, siteName string) {
	f.site(siteID, siteName)
	f.model(modelID, modelName)
	f.mapping("map-"+siteID, siteID, modelID, modelName, true)
	f.entry("entry-"+modelName, modelName)
	f.rule("rule-"+siteID, modelName, siteID, modelName, true)
}

func ctx() context.Context { return context.Background() }

// RemoveSitesAsync_single_site_cascades_mappings_and_rules（附带站点密钥）。
func TestRemoveSitesCascadesMappingsRulesAndKeys(t *testing.T) {
	f := newFixture(t)
	f.seed("site-1", "model-1", "test-model", "test-site")
	f.key("key-1", "site-1")
	d := NewDeleter(f.db, nil)
	deleted, err := d.RemoveSites(ctx(), []string{"site-1"})
	if err != nil || deleted != 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	for _, table := range []string{"Sites", "SiteModelMappings", "ProxyRouteRules", "SiteKeys"} {
		if n := f.count(table, ""); n != 0 {
			t.Errorf("%s 应清空: %d", table, n)
		}
	}
	// 入口失去唯一规则 → 清理。
	if n := f.count("ProxyRouteEntries", ""); n != 0 {
		t.Errorf("空入口应清理: %d", n)
	}
	// 模型库条目不属于站点级联范围。
	if n := f.count("ModelLibraryItems", ""); n != 1 {
		t.Errorf("模型库条目不应被删除: %d", n)
	}
}

// RemoveSitesAsync_cleans_up_empty_route_entries
func TestRemoveSitesCleansUpEmptyEntries(t *testing.T) {
	f := newFixture(t)
	f.entry("e-lonely", "lonely-entry")
	f.site("site-1", "S")
	f.model("model-1", "m")
	f.mapping("map-1", "site-1", "model-1", "m", true)
	f.rule("rule-1", "lonely-entry", "site-1", "m", true)
	if _, err := NewDeleter(f.db, nil).RemoveSites(ctx(), []string{"site-1"}); err != nil {
		t.Fatal(err)
	}
	if n := f.count("ProxyRouteEntries", "EntryName = 'lonely-entry'"); n != 0 {
		t.Fatalf("lonely-entry 的唯一规则被删，入口应被清理: %d", n)
	}
}

// RemoveSitesAsync_keeps_route_entry_with_remaining_rules
func TestRemoveSitesKeepsEntryWithRemainingRules(t *testing.T) {
	f := newFixture(t)
	f.entry("e-shared", "shared-entry")
	f.site("site-a", "A")
	f.site("site-b", "B")
	f.rule("rule-a", "shared-entry", "site-a", "m", true)
	f.rule("rule-b", "shared-entry", "site-b", "m", true)
	if _, err := NewDeleter(f.db, nil).RemoveSites(ctx(), []string{"site-a"}); err != nil {
		t.Fatal(err)
	}
	if n := f.count("ProxyRouteEntries", "EntryName = 'shared-entry'"); n != 1 {
		t.Fatalf("siteB 的规则还在，入口应保留: %d", n)
	}
	if n := f.count("ProxyRouteRules", ""); n != 1 {
		t.Fatalf("剩余规则: %d", n)
	}
}

// RemoveSitesAsync_empty_returns_zero / nonexistent_returns_zero
func TestRemoveSitesEmptyAndNonexistent(t *testing.T) {
	f := newFixture(t)
	d := NewDeleter(f.db, nil)
	if n, err := d.RemoveSites(ctx(), nil); err != nil || n != 0 {
		t.Fatalf("空集合: %d %v", n, err)
	}
	if n, err := d.RemoveSites(ctx(), []string{"nope"}); err != nil || n != 0 {
		t.Fatalf("不存在: %d %v", n, err)
	}
	// 不存在的站点 Id 不应带走以其为 SiteId 的孤儿规则（.NET：sites.Count==0 直接返回）。
	f.rule("orphan-rule", "x", "ghost-site", "m", true)
	if n, err := d.RemoveSites(ctx(), []string{"ghost-site"}); err != nil || n != 0 {
		t.Fatalf("不存在: %d %v", n, err)
	}
	if got := f.count("ProxyRouteRules", ""); got != 1 {
		t.Fatalf("站点不存在时不做任何删除: %d", got)
	}
	// 去重：重复 Id 只按一个站点计。
	f.site("site-d", "D")
	if n, err := d.RemoveSites(ctx(), []string{"site-d", "SITE-D"}); err != nil || n != 1 {
		t.Fatalf("重复 Id（Guid 等值不区分大小写）: %d %v", n, err)
	}
}

// CleanupEmptyRouteEntriesAsync_removes_orphan_entries
func TestCleanupEmptyRouteEntries(t *testing.T) {
	f := newFixture(t)
	f.entry("e-orphan", "orphan")
	f.entry("e-alive", "alive")
	f.rule("rule-alive", "alive", "some-site", "m", true)
	if err := NewDeleter(f.db, nil).CleanupEmptyRouteEntries(ctx(), []string{"orphan", "alive", "alive", "", "  "}); err != nil {
		t.Fatal(err)
	}
	if f.count("ProxyRouteEntries", "EntryName = 'orphan'") != 0 || f.count("ProxyRouteEntries", "EntryName = 'alive'") != 1 {
		t.Fatal("仅清理无规则的入口")
	}
}

// Site_delete_preserves_reference_parent_and_does_not_rebind_recreated_target
func TestSiteDeletePreservesReferenceParent(t *testing.T) {
	f := newFixture(t)
	f.seed("site-1", "model-t", "target", "synthetic")
	f.entry("e-parent", "parent")
	// 哨兵字段故意与直接站点规则一致：证明 TargetKind（而非 SiteId/名称）决定级联归属；停用的断链引用同样保留。
	f.reference("ref-1", "parent", "entry-target", "target", "site-1", "target", false)
	f.rule("direct-1", "parent", "site-1", "target", true)
	d := NewDeleter(f.db, nil)
	if _, err := d.RemoveSites(ctx(), []string{"site-1"}); err != nil {
		t.Fatal(err)
	}
	if err := d.CleanupEmptyRouteEntries(ctx(), []string{"parent"}); err != nil {
		t.Fatal(err)
	}
	if f.count("ProxyRouteEntries", "Id = 'entry-target'") != 0 {
		t.Fatal("target 入口随站点删除")
	}
	if f.count("ProxyRouteEntries", "Id = 'e-parent'") != 1 {
		t.Fatal("parent 入口应保留")
	}
	if n := f.count("ProxyRouteRules", ""); n != 1 {
		t.Fatalf("仅剩引用规则: %d", n)
	}
	var targetID string
	_ = f.db.QueryRow(`SELECT TargetRouteEntryId FROM ProxyRouteRules WHERE Id = 'ref-1'`).Scan(&targetID)
	if targetID != "entry-target" {
		t.Fatalf("引用不应被改绑: %q", targetID)
	}
}

// Cascade_failure_rolls_back_deleted_site_and_graph
func TestCascadeFailureRollsBack(t *testing.T) {
	f := newFixture(t)
	f.seed("site-1", "model-1", "target", "synthetic")
	f.exec(`CREATE TRIGGER reject_entry_delete BEFORE DELETE ON ProxyRouteEntries
		BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END`)
	_, err := NewDeleter(f.db, f.cache).RemoveSites(ctx(), []string{"site-1"})
	if err == nil || !strings.Contains(err.Error(), "synthetic failure") {
		t.Fatalf("应抛出触发器错误: %v", err)
	}
	if f.count("Sites", "Id = 'site-1'") != 1 || f.count("SiteModelMappings", "") != 1 ||
		f.count("ProxyRouteRules", "") != 1 || f.count("ProxyRouteEntries", "") != 1 {
		t.Fatal("失败应回滚站点与图")
	}
	// 回滚后不产生任何缓存失效（未提交）。
	if len(f.cache.deletedEntries) != 0 || f.cache.modelMetadata != 0 || f.cache.routeTargets != 0 {
		t.Fatalf("回滚不应失效缓存: %+v", f.cache)
	}
}

// Cleanup_inside_owned_graph_transaction_does_not_nest_gate_or_transaction
func TestCleanupInsideOwnedTransactionDoesNotNest(t *testing.T) {
	f := newFixture(t)
	f.entry("e-orphan", "orphan")
	release, err := Acquire(ctx())
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := CleanupEmptyRouteEntriesInTx(ctx(), tx, []string{"orphan"}); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	// 释放函数幂等（重复释放不得 panic / 不得多放）。
	release()
	release()
	if f.count("ProxyRouteEntries", "") != 1 {
		t.Fatal("回滚后入口应仍在")
	}
	// 门仍可用：后续图变更能立即取得门。
	ctx2, cancel := context.WithTimeout(ctx(), 2*time.Second)
	defer cancel()
	if err := NewDeleter(f.db, nil).CleanupEmptyRouteEntries(ctx2, []string{"orphan"}); err != nil {
		t.Fatalf("门应可重新获取: %v", err)
	}
	if f.count("ProxyRouteEntries", "") != 0 {
		t.Fatal("orphan 应被清理")
	}
}

// Cascade_failure_rolls_back_mutation_on_transaction_context
func TestExecuteGraphMutationRollsBackMutation(t *testing.T) {
	f := newFixture(t)
	boom := errors.New("cascade failure")
	_, err := ExecuteGraphMutation(ctx(), NewDeleter(f.db, f.cache), func(tx *sql.Tx) (bool, error) {
		if _, err := tx.ExecContext(ctx(), `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation,
			IsEnabled, SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt)
			VALUES ('site-rb', 'rollback', 'https://example.invalid', 'standard-root', 'key', 'OpenAI', 'None', 1, 1, 0, 0, ?)`, now); err != nil {
			return false, err
		}
		return false, boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("应原样返回 mutation 的错误: %v", err)
	}
	if f.count("Sites", "Id = 'site-rb'") != 0 {
		t.Fatal("失败应回滚")
	}
	if f.cache.modelMetadata != 0 || f.cache.routeTargets != 0 {
		t.Fatal("失败不应失效缓存")
	}
}

// 图变更门串行化：第二个变更在第一个提交前不得进入事务。
func TestGraphMutationGateSerializes(t *testing.T) {
	f := newFixture(t)
	d := NewDeleter(f.db, nil)
	entered := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := ExecuteGraphMutation(ctx(), d, func(tx *sql.Tx) (bool, error) {
			close(entered)
			<-releaseFirst
			return true, nil
		})
		firstDone <- err
	}()
	<-entered
	secondEntered := make(chan struct{}, 1)
	secondDone := make(chan error, 1)
	go func() {
		_, err := ExecuteGraphMutation(ctx(), d, func(tx *sql.Tx) (bool, error) {
			secondEntered <- struct{}{}
			return true, nil
		})
		secondDone <- err
	}()
	select {
	case <-secondEntered:
		t.Fatal("第二个变更在第一个提交前进入了事务")
	case <-time.After(150 * time.Millisecond):
	}
	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-secondEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("第一个提交后第二个应进入")
	}
	// 取消等待：等门期间 ctx 取消应返回且不进入 mutation。
	firstHold, _ := Acquire(ctx())
	cancelledCtx, cancel := context.WithCancel(ctx())
	go func() {
		_, _ = ExecuteGraphMutation(cancelledCtx, d, func(tx *sql.Tx) (bool, error) {
			t.Error("取消后不应进入 mutation")
			return true, nil
		})
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	time.Sleep(50 * time.Millisecond)
	firstHold()
}

// 破坏性来源差分：删除入口、删除/改向规则、映射删除/停用/改名都会失效对应入口；无关变更不失效入口。
func TestDestructiveSources(t *testing.T) {
	f := newFixture(t)
	f.site("site-1", "S1")
	f.site("site-2", "S2")
	f.model("model-1", "m-a")
	f.model("model-2", "m-b")
	f.mapping("map-1", "site-1", "model-1", "m-a", true)
	f.mapping("map-2", "site-2", "model-2", "m-b", true)
	f.entry("e-a", "entry-a")
	f.entry("e-b", "entry-b")
	f.entry("e-c", "entry-c")
	f.rule("rule-a", "entry-a", "site-1", "m-a", true)
	f.rule("rule-b", "entry-b", "site-2", "m-b", true)
	f.rule("rule-c", "entry-c", "site-2", "m-b", true)
	d := NewDeleter(f.db, f.cache)

	// 无变更：不失效任何入口，但模型/路由目标缓存仍整体失效。
	if _, err := ExecuteGraphMutation(ctx(), d, func(tx *sql.Tx) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	if len(f.cache.deletedEntries) != 0 || f.cache.modelMetadata != 1 || f.cache.routeTargets != 1 {
		t.Fatalf("无变更: %+v", f.cache)
	}
	f.cache.reset()

	// 删除 site-1：entry-a 的规则被删且变空 → 入口失效；映射被删 → rule-a 对应 entry-a（同一入口）。
	if _, err := d.RemoveSites(ctx(), []string{"site-1"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.cache.deletedEntries, ",") != "entry-a" {
		t.Fatalf("删除站点: %v", f.cache.deletedEntries)
	}
	f.cache.reset()

	// 映射停用：引用 (site-2, m-b) 的直接规则所属入口失效（entry-b、entry-c，按规则出现顺序去重）。
	if _, err := ExecuteGraphMutation(ctx(), d, func(tx *sql.Tx) (bool, error) {
		_, err := tx.ExecContext(ctx(), `UPDATE SiteModelMappings SET IsEnabled = 0 WHERE Id = 'map-2'`)
		return true, err
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.cache.deletedEntries, ",") != "entry-b,entry-c" {
		t.Fatalf("映射停用: %v", f.cache.deletedEntries)
	}
	f.cache.reset()

	// 规则改向（SiteId 变化，Guid 等值不区分大小写）与入口删除。
	if _, err := ExecuteGraphMutation(ctx(), d, func(tx *sql.Tx) (bool, error) {
		if _, err := tx.ExecContext(ctx(), `UPDATE ProxyRouteRules SET SiteId = 'SITE-2' WHERE Id = 'rule-b'`); err != nil {
			return true, err
		}
		// 仅大小写不同的 Guid 文本不算变化。
		if _, err := tx.ExecContext(ctx(), `UPDATE ProxyRouteRules SET TargetKind = 'RouteEntry' WHERE Id = 'rule-c'`); err != nil {
			return true, err
		}
		_, err := tx.ExecContext(ctx(), `DELETE FROM ProxyRouteEntries WHERE Id = 'e-b'`)
		return true, err
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.cache.deletedEntries, ",") != "entry-b,entry-c" {
		t.Fatalf("改向 + 删入口: %v", f.cache.deletedEntries)
	}
}

// IN 分块：超过单块上限的 Id 列表仍全部处理。
func TestWhereInChunking(t *testing.T) {
	f := newFixture(t)
	ids := make([]string, 0, inClauseLimit+25)
	for i := 0; i < inClauseLimit+25; i++ {
		id := "site-" + strings.Repeat("0", 4-len(itoa(i))) + itoa(i)
		ids = append(ids, id)
		f.site(id, "S")
	}
	n, err := NewDeleter(f.db, nil).RemoveSites(ctx(), ids)
	if err != nil || n != len(ids) {
		t.Fatalf("chunked: %d %v", n, err)
	}
	if f.count("Sites", "") != 0 {
		t.Fatal("应全部删除")
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}
