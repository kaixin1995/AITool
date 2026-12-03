// Package routegraph 路由图变更串行门 + 站点级联删除（对齐 .NET RouteGraphMutationGate.cs /
// SiteCascadeDeleter.cs）。
//
// 路由图（ProxyRouteEntries / ProxyRouteRules / SiteModelMappings）被 Sites、Models、Routes、号池与
// 各 OAuth 供给器共同修改。所有「读快照 → 校验 → 写」的变更必须先取图变更门再开事务（严禁持事务等门，
// 否则与其它路径形成锁序倒置），并在同一事务内完成；提交后按前后差分失效受影响入口的缓存。
package routegraph

import (
	"context"
	"database/sql"
	"strings"
	"sync"
)

// Gate 图变更串行门（对齐静态 SemaphoreSlim(1,1)）。Acquire 返回的释放函数幂等（对齐 Lease 的 Interlocked 防重入释放）。
type Gate struct {
	sem chan struct{}
}

// NewGate 创建独立的门（测试隔离用）；生产路径用包级 Acquire 共享进程级默认门。
func NewGate() *Gate { return &Gate{sem: make(chan struct{}, 1)} }

// Acquire 在打开变更事务之前获取；提交并完成缓存失效后释放。
func (g *Gate) Acquire(ctx context.Context) (func(), error) {
	select {
	case g.sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-g.sem }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var defaultGate = NewGate()

// Acquire 进程级默认门（对齐 RouteGraphMutationGate.AcquireAsync）。
func Acquire(ctx context.Context) (func(), error) { return defaultGate.Acquire(ctx) }

// CacheInvalidator 级联删除后的元数据缓存失效钩子（对齐 ProxyRequestMetadataCache 的分域失效方法；
// 可为 nil）。
type CacheInvalidator interface {
	// InvalidateDeletedRouteEntry 入口被删除或其候选规则发生破坏性变更（删除/改向/映射被删或停用）。
	InvalidateDeletedRouteEntry(entryName string)
	InvalidateModelMetadata()
	InvalidateRouteTargets()
}

// Deleter 站点级联删除器：在独立连接的事务内执行，绝不接管调用方的事务。
type Deleter struct {
	writer *sql.DB
	cache  CacheInvalidator
}

// NewDeleter 创建级联删除器。writer 为写连接池；cache 可为 nil。
func NewDeleter(writer *sql.DB, cache CacheInvalidator) *Deleter {
	return &Deleter{writer: writer, cache: cache}
}

// ExecuteGraphMutation 取得图变更门 → 独立连接开事务 → 执行 mutation → 提交 → 失效缓存。
// mutation 内应使用包级 *InTx 函数（它们不再取门、不再开事务）。返回 mutation 的结果；
// mutation 出错时回滚并把错误原样返回。
func ExecuteGraphMutation[T any](ctx context.Context, d *Deleter, mutation func(tx *sql.Tx) (T, error)) (T, error) {
	// 严禁在持事务时等门：调用方必须先取门（本函数在最外层取门）。
	release, err := Acquire(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	defer release()
	tx, err := d.writer.BeginTx(ctx, nil)
	if err != nil {
		var zero T
		return zero, err
	}
	rollback := func() { _ = tx.Rollback() }
	committed := false
	defer func() {
		if !committed {
			rollback()
		}
	}()
	before, err := snapshotGraph(ctx, tx)
	if err != nil {
		var zero T
		return zero, err
	}
	result, err := mutation(tx)
	if err != nil {
		var zero T
		return zero, err
	}
	destructive, err := destructiveSources(ctx, tx, before)
	if err != nil {
		var zero T
		return zero, err
	}
	if err := tx.Commit(); err != nil {
		var zero T
		return zero, err
	}
	committed = true
	if d.cache != nil {
		for _, name := range destructive {
			d.cache.InvalidateDeletedRouteEntry(name)
		}
		d.cache.InvalidateModelMetadata()
		d.cache.InvalidateRouteTargets()
	}
	return result, nil
}

// RemoveSites 删除指定站点及其关联映射、路由规则、站点密钥，并清理由此变空的路由入口。返回删除的站点数量。
func (d *Deleter) RemoveSites(ctx context.Context, siteIDs []string) (int, error) {
	return ExecuteGraphMutation(ctx, d, func(tx *sql.Tx) (int, error) {
		return RemoveSitesInTx(ctx, tx, siteIDs)
	})
}

// CleanupEmptyRouteEntries 删除失去全部候选规则的路由入口（供 Models 删除模型/映射后复用）。
func (d *Deleter) CleanupEmptyRouteEntries(ctx context.Context, entryNames []string) error {
	_, err := ExecuteGraphMutation(ctx, d, func(tx *sql.Tx) (struct{}, error) {
		return struct{}{}, CleanupEmptyRouteEntriesInTx(ctx, tx, entryNames)
	})
	return err
}

// ---- 事务内实现（调用方必须已持有图变更门并拥有当前事务）----

// RemoveSitesInTx 对齐 RemoveSitesCoreAsync。
func RemoveSitesInTx(ctx context.Context, tx *sql.Tx, siteIDs []string) (int, error) {
	ids := distinctKeys(siteIDs, strings.ToLower)
	if len(ids) == 0 {
		return 0, nil
	}
	lowerIDs := make([]string, len(ids))
	for i, id := range ids {
		lowerIDs[i] = strings.ToLower(id)
	}
	siteCount, err := countWhereIn(ctx, tx, `SELECT COUNT(*) FROM Sites WHERE LOWER(Id) IN (`, lowerIDs)
	if err != nil {
		return 0, err
	}
	if siteCount == 0 {
		return 0, nil
	}
	if _, err := execWhereIn(ctx, tx, `DELETE FROM SiteModelMappings WHERE LOWER(SiteId) IN (`, lowerIDs); err != nil {
		return 0, err
	}
	// 仅直接指向站点的规则属于级联范围；TargetKind 决定归属，SiteId/名称哨兵字段不算（兼容旧库空白 TargetKind）。
	affected, err := queryWhereIn(ctx, tx, `SELECT DISTINCT ExternalModelName FROM ProxyRouteRules
		WHERE (TargetKind = 'Site' OR TargetKind IS NULL OR trim(TargetKind) = '') AND LOWER(SiteId) IN (`, lowerIDs)
	if err != nil {
		return 0, err
	}
	if _, err := execWhereIn(ctx, tx, `DELETE FROM ProxyRouteRules WHERE (TargetKind = 'Site' OR TargetKind IS NULL OR trim(TargetKind) = '') AND LOWER(SiteId) IN (`, lowerIDs); err != nil {
		return 0, err
	}
	// 级联删除站点的所有密钥，避免遗留孤儿 SiteKey。
	if _, err := execWhereIn(ctx, tx, `DELETE FROM SiteKeys WHERE LOWER(SiteId) IN (`, lowerIDs); err != nil {
		return 0, err
	}
	if _, err := execWhereIn(ctx, tx, `DELETE FROM Sites WHERE LOWER(Id) IN (`, lowerIDs); err != nil {
		return 0, err
	}
	if err := CleanupEmptyRouteEntriesInTx(ctx, tx, affected); err != nil {
		return 0, err
	}
	return siteCount, nil
}

// CleanupEmptyRouteEntriesInTx 对齐 CleanupEmptyRouteEntriesAsyncCore：入口名去空白去重，
// 仍有规则的保留，其余入口删除（被引用为目标不构成保留理由——断链引用按设计保留）。
func CleanupEmptyRouteEntriesInTx(ctx context.Context, tx *sql.Tx, entryNames []string) error {
	names := make([]string, 0, len(entryNames))
	for _, name := range entryNames {
		if strings.TrimSpace(name) != "" {
			names = append(names, name)
		}
	}
	names = distinctKeys(names, func(s string) string { return s })
	if len(names) == 0 {
		return nil
	}
	remaining, err := queryWhereIn(ctx, tx, `SELECT DISTINCT ExternalModelName FROM ProxyRouteRules
		WHERE ExternalModelName IN (`, names)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, r := range remaining {
		keep[r] = true
	}
	empty := make([]string, 0, len(names))
	for _, name := range names {
		if !keep[name] {
			empty = append(empty, name)
		}
	}
	if len(empty) == 0 {
		return nil
	}
	_, err = execWhereIn(ctx, tx, `DELETE FROM ProxyRouteEntries WHERE EntryName IN (`, empty)
	return err
}

// ---- 图快照与破坏性来源差分 ----

type graphEntry struct{ id, entryName string }

type graphRule struct {
	id, externalModelName, targetKind, siteID, siteModelName string
}

type graphMapping struct {
	id, siteID, remoteModelName string
	isEnabled                   bool
}

type graphSnapshot struct {
	entries  []graphEntry
	rules    []graphRule
	mappings []graphMapping
}

func snapshotGraph(ctx context.Context, tx *sql.Tx) (graphSnapshot, error) {
	var snap graphSnapshot
	rows, err := tx.QueryContext(ctx, `SELECT Id, EntryName FROM ProxyRouteEntries`)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var e graphEntry
		if err := rows.Scan(&e.id, &e.entryName); err != nil {
			rows.Close()
			return snap, err
		}
		snap.entries = append(snap.entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return snap, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT Id, ExternalModelName, COALESCE(TargetKind, ''), SiteId, SiteModelName FROM ProxyRouteRules`)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var r graphRule
		if err := rows.Scan(&r.id, &r.externalModelName, &r.targetKind, &r.siteID, &r.siteModelName); err != nil {
			rows.Close()
			return snap, err
		}
		snap.rules = append(snap.rules, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return snap, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT Id, SiteId, RemoteModelName, IsEnabled FROM SiteModelMappings`)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var m graphMapping
		if err := rows.Scan(&m.id, &m.siteID, &m.remoteModelName, &m.isEnabled); err != nil {
			rows.Close()
			return snap, err
		}
		snap.mappings = append(snap.mappings, m)
	}
	rows.Close()
	return snap, rows.Err()
}

// destructiveSources 对齐 ExecuteGraphMutationAsync 的前后差分：被删除入口的名称，以及被删除/改向
// （TargetKind、SiteId、SiteModelName 变化）或其直接站点映射被删除/停用/改名的规则的对外模型名。
func destructiveSources(ctx context.Context, tx *sql.Tx, before graphSnapshot) ([]string, error) {
	after, err := snapshotGraph(ctx, tx)
	if err != nil {
		return nil, err
	}
	remainingEntries := map[string]bool{}
	for _, e := range after.entries {
		remainingEntries[strings.ToLower(e.id)] = true
	}
	afterRules := map[string]graphRule{}
	for _, r := range after.rules {
		afterRules[strings.ToLower(r.id)] = r
	}
	afterMappings := map[string]graphMapping{}
	for _, m := range after.mappings {
		afterMappings[strings.ToLower(m.id)] = m
	}
	var removedMappings []graphMapping
	for _, m := range before.mappings {
		a, ok := afterMappings[strings.ToLower(m.id)]
		if !ok || (m.isEnabled && !a.isEnabled) || m.remoteModelName != a.remoteModelName {
			removedMappings = append(removedMappings, m)
		}
	}
	sources := []string{}
	seen := map[string]bool{}
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			sources = append(sources, name)
		}
	}
	for _, e := range before.entries {
		if !remainingEntries[strings.ToLower(e.id)] {
			add(e.entryName)
		}
	}
	for _, r := range before.rules {
		a, ok := afterRules[strings.ToLower(r.id)]
		removedMappingHit := false
		if r.targetKind == "Site" || strings.TrimSpace(r.targetKind) == "" {
			for _, m := range removedMappings {
				// Guid 等值比较（不区分文本大小写）。
				if strings.EqualFold(m.siteID, r.siteID) && m.remoteModelName == r.siteModelName {
					removedMappingHit = true
					break
				}
			}
		}
		if !ok || a.targetKind != r.targetKind || !strings.EqualFold(a.siteID, r.siteID) ||
			a.siteModelName != r.siteModelName || removedMappingHit {
			add(r.externalModelName)
		}
	}
	return sources, nil
}

// ---- 小工具 ----

// inClauseLimit 单条 IN 语句的参数上限（分块，避免触碰 SQLite 变量上限）。
const inClauseLimit = 400

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// distinctKeys 去重保序（key 为比较键；.NET Guid Distinct 等值不区分大小写，字符串 Distinct 区分大小写）。
func distinctKeys(values []string, key func(string) string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, v := range values {
		k := key(v)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, v)
	}
	return out
}

func chunks(ids []string) [][]string {
	var out [][]string
	for start := 0; start < len(ids); start += inClauseLimit {
		end := start + inClauseLimit
		if end > len(ids) {
			end = len(ids)
		}
		out = append(out, ids[start:end])
	}
	return out
}

func execWhereIn(ctx context.Context, tx *sql.Tx, prefix string, ids []string) (int64, error) {
	var total int64
	for _, chunk := range chunks(ids) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		res, err := tx.ExecContext(ctx, prefix+placeholders(len(chunk))+")", args...)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

// queryWhereIn 执行「prefix + 占位符 + )」并把首列按字符串收集。
func queryWhereIn(ctx context.Context, tx *sql.Tx, prefix string, ids []string) ([]string, error) {
	var out []string
	for _, chunk := range chunks(ids) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := tx.QueryContext(ctx, prefix+placeholders(len(chunk))+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, v)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func countWhereIn(ctx context.Context, tx *sql.Tx, prefix string, ids []string) (int, error) {
	total := 0
	for _, chunk := range chunks(ids) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		var n int
		if err := tx.QueryRowContext(ctx, prefix+placeholders(len(chunk))+")", args...).Scan(&n); err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}
