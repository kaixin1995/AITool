package core

// G2.3 路由规则（/api/admin/route-rules）+ 兼容规则集（/api/admin/compatibility-profiles）。
// save 为事务整存（删旧插新，优先级按序写 0..n）；pool-queue 乐观并发
//（expected* 四元组与当前不符 → 409）；引用有效性：目标入口存在且启用且非池托管。

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/routegraph"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

func (p *Plugin) mountRoutes(r chi.Router) {
	r.Get("/entries", p.routeEntries)
	r.Post("/entries", p.createRouteEntry)
	r.Post("/entries/enabled", p.setRouteEntryEnabled)
	r.Post("/entries/delete", p.deleteRouteEntry)
	r.Get("/site-instances", p.routeSiteInstances)
	r.Get("/models", p.routeModels)
	r.Get("/discover-sites", p.routeDiscoverSites)
	r.Get("/list", p.routeRulesList)
	r.Post("/save", p.saveRouteRules)
	r.Post("/pool-queue", p.savePoolQueue)
	r.Get("/reference-targets", p.routeReferenceTargets)
	r.Post("/toggle/{ruleId}", p.toggleRouteRule)
	r.Post("/delete/{ruleId}", p.deleteRouteRule)
}

func (p *Plugin) mountCompatibility(r chi.Router) {
	r.Get("/", p.listCompatProfiles)
	r.Post("/", p.createCompatProfile)
	r.Get("/{id}", p.getCompatProfile)
	r.Put("/{id}", p.updateCompatProfile)
	r.Post("/{id}/toggle", p.toggleCompatProfile)
	r.Delete("/{id}", p.deleteCompatProfile)
}

// ---- 路由入口 ----

// routeEntries 入口列表（对齐 .NET GetRouteEntriesAsync：合并 ProxyRouteEntries 与 ProxyRouteRules.ExternalModelName，
// 避免历史纯规则入口如老库迁移入口缺失；统计全部规则数、回填模型库 DisplayName 并按入口名排序）。
func (p *Plugin) routeEntries(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var entries []domain.ProxyRouteEntry
	if err := storage.QueryAll(ctx, p.d.Reader, &entries, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var allRules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, p.d.Reader, &allRules, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, p.d.Reader, &models, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}

	entriesByName := make(map[string]domain.ProxyRouteEntry, len(entries))
	nameSet := make(map[string]struct{}, len(entries)+len(allRules))
	for _, e := range entries {
		entriesByName[e.EntryName] = e
		nameSet[e.EntryName] = struct{}{}
	}
	countByModel := map[string]int{}
	refsByModel := map[string]bool{}
	for _, rule := range allRules {
		countByModel[rule.ExternalModelName]++
		nameSet[rule.ExternalModelName] = struct{}{}
		if isRouteEntryRef(rule) {
			refsByModel[rule.ExternalModelName] = true
		}
	}
	displayByModel := make(map[string]string, len(models))
	for _, m := range models {
		if m.DisplayName != "" {
			displayByModel[m.ModelName] = m.DisplayName
		}
	}

	entryNames := make([]string, 0, len(nameSet))
	for name := range nameSet {
		if strings.TrimSpace(name) == "" {
			continue
		}
		entryNames = append(entryNames, name)
	}
	sort.Strings(entryNames)

	items := make([]map[string]any, 0, len(entryNames))
	for _, name := range entryNames {
		var entryID any
		var managedByPoolID any
		isDisabled := false
		if e, exists := entriesByName[name]; exists {
			entryID = e.Id
			managedByPoolID = e.ManagedByPoolId
			isDisabled = e.IsDisabled
		}
		var displayName any
		if dn, okDN := displayByModel[name]; okDN {
			displayName = dn
		}
		items = append(items, map[string]any{
			"entryId":            entryID,
			"managedByPoolId":    managedByPoolID,
			"hasRouteReferences": refsByModel[name],
			"isDisabled":         isDisabled,
			"entryName":          name,
			"displayName":        displayName,
			"candidateCount":     countByModel[name],
		})
	}
	ok(w, items, "")
}

func isRouteEntryRef(r domain.ProxyRouteRule) bool {
	return strings.EqualFold(strings.TrimSpace(r.TargetKind), "RouteEntry")
}

func normalizeRuleTargetKind(kind string) string {
	trimmed := strings.TrimSpace(kind)
	if trimmed == "" {
		return "Site"
	}
	return trimmed
}

func computeReferenceStatus(rule domain.ProxyRouteRule, entryById map[string]domain.ProxyRouteEntry, allRules []domain.ProxyRouteRule) any {
	if !isRouteEntryRef(rule) {
		if normalizeRuleTargetKind(rule.TargetKind) == "Site" {
			return nil
		}
		return "Invalid"
	}
	tid := strings.ToLower(strings.TrimSpace(deref(rule.TargetRouteEntryId)))
	if tid == "" {
		return "Missing"
	}
	src, exists := entryById[tid]
	if !exists {
		return "Missing"
	}
	if src.IsDisabled {
		return "Disabled"
	}
	if src.EntryName == rule.ExternalModelName {
		return "Invalid"
	}
	for _, other := range allRules {
		if other.ExternalModelName == src.EntryName && normalizeRuleTargetKind(other.TargetKind) != "Site" {
			return "Nested"
		}
	}
	return "Valid"
}

func (p *Plugin) createRouteEntry(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EntryName string `json:"entryName"`
	}
	if !readBody(w, r, &in) || strings.TrimSpace(in.EntryName) == "" {
		fail(w, 400, "entryName 必填", domain.ErrValidation)
		return
	}
	name := strings.TrimSpace(in.EntryName)
	release, gerr := routegraph.Acquire(r.Context())
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()
	var existingEntry domain.ProxyRouteEntry
	if found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &existingEntry, `EntryName = ?`, name); found {
		fail(w, http.StatusConflict, "入口名已存在", "duplicate_entry_name")
		return
	}
	var existingRule domain.ProxyRouteRule
	if found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &existingRule, `ExternalModelName = ?`, name); found {
		fail(w, http.StatusConflict, "入口名已存在", "duplicate_entry_name")
		return
	}
	e := domain.ProxyRouteEntry{Id: newGUID(), EntryName: name, CreatedAt: domain.NowDbTime()}
	if err := storage.Insert(r.Context(), p.d.Writer, &e); err != nil {
		fail(w, http.StatusConflict, "入口名已存在", "duplicate_entry_name")
		return
	}
	p.changed()
	ok(w, nil, "已创建")
}

func (p *Plugin) setRouteEntryEnabled(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EntryName string `json:"entryName"`
		IsEnabled bool   `json:"isEnabled"`
	}
	if !readBody(w, r, &in) {
		return
	}
	name := strings.TrimSpace(in.EntryName)
	if name == "" {
		fail(w, 400, "entryName 必填", domain.ErrValidation)
		return
	}
	release, gerr := routegraph.Acquire(r.Context())
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()
	var e domain.ProxyRouteEntry
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &e, `EntryName = ?`, name)
	if !found {
		var rule domain.ProxyRouteRule
		hasRules, _ := storage.QueryFirst(r.Context(), p.d.Reader, &rule, `ExternalModelName = ?`, name)
		if !hasRules {
			fail(w, 404, "入口不存在", domain.ErrNotFound)
			return
		}
		e = domain.ProxyRouteEntry{
			Id:         newGUID(),
			EntryName:  name,
			IsDisabled: !in.IsEnabled,
			CreatedAt:  domain.NowDbTime(),
		}
		if err := storage.Insert(r.Context(), p.d.Writer, &e); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
		p.changed()
		ok(w, map[string]any{"entryName": name, "isEnabled": in.IsEnabled}, "已更新")
		return
	}
	e.IsDisabled = !in.IsEnabled
	if err := storage.Update(r.Context(), p.d.Writer, &e, `LOWER(Id) = LOWER(?)`, e.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"entryName": name, "isEnabled": in.IsEnabled}, "已更新")
}

// deleteRouteEntry 引用保护：兼容纯规则历史入口；号池托管入口拒绝删除；被其他入口引用时需 confirmReferenced=true。
func (p *Plugin) deleteRouteEntry(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EntryName         string `json:"entryName"`
		ConfirmReferenced bool   `json:"confirmReferenced"`
	}
	if !readBody(w, r, &in) {
		return
	}
	name := strings.TrimSpace(in.EntryName)
	if name == "" {
		fail(w, 400, "entryName 必填", domain.ErrValidation)
		return
	}
	ctx := r.Context()
	release, gerr := routegraph.Acquire(ctx)
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()
	var entry domain.ProxyRouteEntry
	hasEntry, _ := storage.QueryFirst(ctx, p.d.Reader, &entry, `EntryName = ?`, name)
	var ownRules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, p.d.Reader, &ownRules, `ExternalModelName = ?`, name); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !hasEntry && len(ownRules) == 0 {
		fail(w, 404, "入口不存在", domain.ErrNotFound)
		return
	}
	if hasEntry && entry.ManagedByPoolId != nil {
		fail(w, http.StatusConflict, "号池托管入口不能手工修改", "pool_managed_entry")
		return
	}
	// 引用检查：其他入口的 RouteEntry 规则指向本入口（按 ID 或名称匹配）
	var refs []domain.ProxyRouteRule
	if hasEntry {
		if err := storage.QueryAll(ctx, p.d.Reader, &refs,
			`TargetKind = 'RouteEntry' AND (LOWER(TargetRouteEntryId) = LOWER(?) OR TargetRouteEntryName = ?) AND ExternalModelName <> ?`,
			entry.Id, name, name); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	} else {
		if err := storage.QueryAll(ctx, p.d.Reader, &refs,
			`TargetKind = 'RouteEntry' AND TargetRouteEntryName = ? AND ExternalModelName <> ?`,
			name, name); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}
	if len(refs) > 0 && !in.ConfirmReferenced {
		fail(w, http.StatusConflict, "该入口被其他路由引用，需确认后删除", "entry_referenced")
		return
	}
	tx, err := p.d.Writer.BeginTx(ctx, nil)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if hasEntry {
		if _, err := storage.Delete(ctx, tx, &domain.ProxyRouteEntry{}, `EntryName = ?`, name); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}
	if len(ownRules) > 0 {
		if _, err := storage.Delete(ctx, tx, &domain.ProxyRouteRule{}, `ExternalModelName = ?`, name); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	committed = true
	p.changed()
	ok(w, nil, "已删除")
}

// ---- 辅助视图 ----

func (p *Plugin) routeSiteInstances(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, p.d.Reader, &mappings, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var sites []domain.Site
	if err := storage.QueryAll(ctx, p.d.Reader, &sites, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, p.d.Reader, &models, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	siteById := make(map[string]domain.Site, len(sites))
	for _, s := range sites {
		siteById[strings.ToLower(s.Id)] = s
	}
	enabledModel := make(map[string]bool, len(models))
	for _, m := range models {
		enabledModel[strings.ToLower(m.Id)] = true
	}
	type instRow struct {
		siteId, siteName, siteModelName, protocolType string
		siteEnabled                                   bool
	}
	rows := make([]instRow, 0, len(mappings))
	for _, m := range mappings {
		s, okSite := siteById[strings.ToLower(m.SiteId)]
		if !okSite || !s.IsEnabled || !enabledModel[strings.ToLower(m.ModelLibraryItemId)] {
			continue
		}
		rows = append(rows, instRow{
			siteId:        s.Id,
			siteName:      s.Name,
			siteModelName: m.RemoteModelName,
			protocolType:  metadata.ResolveSiteProtocolType(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType),
			siteEnabled:   s.IsEnabled,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].siteName != rows[j].siteName {
			return rows[i].siteName < rows[j].siteName
		}
		return rows[i].siteModelName < rows[j].siteModelName
	})
	items := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		items = append(items, map[string]any{
			"siteId": row.siteId, "siteName": row.siteName, "siteModelName": row.siteModelName,
			"protocolType": row.protocolType, "siteEnabled": row.siteEnabled,
		})
	}
	ok(w, items, "")
}

func (p *Plugin) routeModels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, p.d.Reader, &models, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, p.d.Reader, &mappings, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	countByModel := map[string]int{}
	for _, m := range mappings {
		countByModel[strings.ToLower(m.ModelLibraryItemId)]++
	}
	var rules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, p.d.Reader, &rules, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	hasRules := map[string]bool{}
	for _, rule := range rules {
		hasRules[rule.ExternalModelName] = true
	}
	sort.Slice(models, func(i, j int) bool { return models[i].DisplayName < models[j].DisplayName })
	items := make([]map[string]any, 0, len(models))
	for _, m := range models {
		cnt := countByModel[strings.ToLower(m.Id)]
		if cnt == 0 {
			continue
		}
		items = append(items, map[string]any{
			"modelName": m.ModelName, "displayName": m.DisplayName,
			"siteCount": cnt, "hasRouteRules": hasRules[m.ModelName],
		})
	}
	ok(w, items, "")
}

func (p *Plugin) routeDiscoverSites(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelName := strings.TrimSpace(r.URL.Query().Get("modelName"))
	if modelName == "" {
		ok(w, []any{}, "")
		return
	}
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, p.d.Reader, &mappings, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var sites []domain.Site
	if err := storage.QueryAll(ctx, p.d.Reader, &sites, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, p.d.Reader, &models, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	siteById := make(map[string]domain.Site, len(sites))
	for _, s := range sites {
		siteById[strings.ToLower(s.Id)] = s
	}
	modelNameById := make(map[string]string, len(models))
	for _, m := range models {
		modelNameById[strings.ToLower(m.Id)] = m.ModelName
	}
	seen := map[string]bool{}
	items := make([]map[string]any, 0)
	for _, m := range mappings {
		s, okSite := siteById[strings.ToLower(m.SiteId)]
		if !okSite {
			continue
		}
		libName := modelNameById[strings.ToLower(m.ModelLibraryItemId)]
		if m.RemoteModelName != modelName && libName != modelName {
			continue
		}
		dedupKey := strings.ToLower(s.Id) + "|" + m.RemoteModelName
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true
		items = append(items, map[string]any{
			"siteId": s.Id, "siteName": s.Name, "remoteModelName": m.RemoteModelName,
			"siteEnabled": s.IsEnabled,
		})
	}
	ok(w, items, "")
}

// ---- 规则列表/保存 ----

func (p *Plugin) routeRulesList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	modelName := strings.TrimSpace(r.URL.Query().Get("modelName"))
	var allRules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, p.d.Reader, &allRules, `1=1 ORDER BY Priority ASC`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var rules []domain.ProxyRouteRule
	for _, rule := range allRules {
		if rule.ExternalModelName == modelName {
			rules = append(rules, rule)
		}
	}
	var sites []domain.Site
	if err := storage.QueryAll(ctx, p.d.Reader, &sites, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	siteById := make(map[string]domain.Site, len(sites))
	for _, s := range sites {
		siteById[strings.ToLower(s.Id)] = s
	}
	var entries []domain.ProxyRouteEntry
	if err := storage.QueryAll(ctx, p.d.Reader, &entries, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	entryById := make(map[string]domain.ProxyRouteEntry, len(entries))
	for _, e := range entries {
		entryById[strings.ToLower(e.Id)] = e
	}
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, p.d.Reader, &models, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	modelNames := make(map[string]string, len(models))
	for _, m := range models {
		modelNames[m.ModelName] = m.ModelName
	}
	items := make([]map[string]any, 0, len(rules))
	for _, rule := range rules {
		s, hasSite := siteById[strings.ToLower(rule.SiteId)]
		siteName := "(已删除站点)"
		siteEnabled := false
		if hasSite {
			siteName = s.Name
			siteEnabled = s.IsEnabled
		}
		kind := normalizeRuleTargetKind(rule.TargetKind)
		item := map[string]any{
			"targetKind": kind, "ruleId": rule.Id,
			"siteId": rule.SiteId, "siteName": siteName, "siteEnabled": siteEnabled,
			"upstreamModelName": rule.UpstreamModelName,
			"modelDisplayName":  modelNames[rule.UpstreamModelName],
			"siteModelName":     rule.SiteModelName,
			"priority":          rule.Priority, "modelPriority": rule.ModelPriority,
			"instancePriority": rule.InstancePriority, "isEnabled": rule.IsEnabled,
			"availabilityMode": metadata.NormalizeAvailabilityMode(rule.AvailabilityMode),
			"timeRangesJson":   metadata.NormalizeTimeRangesJson(rule.AvailabilityMode, rule.TimeRangesJson),
		}
		if kind == "RouteEntry" {
			item["targetRouteEntryId"] = rule.TargetRouteEntryId
			targetName := rule.TargetRouteEntryName
			if src, okSrc := entryById[strings.ToLower(deref(rule.TargetRouteEntryId))]; okSrc {
				n := src.EntryName
				targetName = &n
			}
			item["targetRouteEntryName"] = targetName
			item["referenceStatus"] = computeReferenceStatus(rule, entryById, allRules)
		}
		items = append(items, item)
	}
	ok(w, items, "")
}

// saveRouteRules 事务整存：兼容历史纯规则入口（缺失 ProxyRouteEntry 时自动补建）→ 校验引用图 → 删旧插新。
func (p *Plugin) saveRouteRules(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ExternalModelName       string           `json:"externalModelName"`
		Rules                   []routeRuleInput `json:"rules"`
		SupportsRouteReferences bool             `json:"supportsRouteReferences"`
	}
	if !readBody(w, r, &in) || strings.TrimSpace(in.ExternalModelName) == "" {
		fail(w, 400, "externalModelName 必填", domain.ErrValidation)
		return
	}
	entryName := strings.TrimSpace(in.ExternalModelName)
	ctx := r.Context()
	release, gerr := routegraph.Acquire(ctx)
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()

	var allEntries []domain.ProxyRouteEntry
	if err := storage.QueryAll(ctx, p.d.Reader, &allEntries, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var allRules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, p.d.Reader, &allRules, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	entryById := make(map[string]domain.ProxyRouteEntry, len(allEntries))
	var existingEntry *domain.ProxyRouteEntry
	for i := range allEntries {
		entryById[strings.ToLower(allEntries[i].Id)] = allEntries[i]
		if allEntries[i].EntryName == entryName {
			cp := allEntries[i]
			existingEntry = &cp
		}
	}
	if existingEntry != nil && existingEntry.ManagedByPoolId != nil {
		fail(w, http.StatusConflict, "号池托管入口不能手工修改", "pool_managed_entry")
		return
	}
	oldHasRef := false
	oldRefByTarget := map[string]string{}
	for _, old := range allRules {
		if old.ExternalModelName == entryName && isRouteEntryRef(old) {
			oldHasRef = true
			if old.TargetRouteEntryId != nil {
				oldRefByTarget[strings.ToLower(*old.TargetRouteEntryId)] = deref(old.TargetRouteEntryName)
			}
		}
	}
	newHasRef := false
	for _, ri := range in.Rules {
		k := normalizeRuleTargetKind(ri.TargetKind)
		if k != "Site" && k != "RouteEntry" {
			fail(w, 400, "未知目标类型", domain.ErrValidation)
			return
		}
		if k == "RouteEntry" {
			newHasRef = true
		}
	}
	if !in.SupportsRouteReferences && (oldHasRef || newHasRef) {
		fail(w, http.StatusConflict, "客户端不支持入口引用，请升级后重试", "route_references_unsupported")
		return
	}

	var allSites []domain.Site
	if err := storage.QueryAll(ctx, p.d.Reader, &allSites, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	siteExists := make(map[string]bool, len(allSites))
	for _, s := range allSites {
		siteExists[strings.ToLower(s.Id)] = true
	}

	parentEntry := domain.ProxyRouteEntry{
		Id:        newGUID(),
		EntryName: entryName,
		CreatedAt: domain.NowDbTime(),
	}
	if existingEntry != nil {
		parentEntry = *existingEntry
	}

	// 引用有效性预检与嵌套环校验
	parentIsReferenced := false
	if existingEntry != nil {
		for _, r0 := range allRules {
			if isRouteEntryRef(r0) && strings.EqualFold(deref(r0.TargetRouteEntryId), existingEntry.Id) {
				parentIsReferenced = true
				break
			}
		}
	}
	for _, ri := range in.Rules {
		if normalizeRuleTargetKind(ri.TargetKind) == "RouteEntry" {
			if ri.TargetRouteEntryId == nil || strings.TrimSpace(*ri.TargetRouteEntryId) == "" {
				fail(w, 400, "引用规则缺少目标入口", domain.ErrValidation)
				return
			}
			tidLower := strings.ToLower(strings.TrimSpace(*ri.TargetRouteEntryId))
			src, srcFound := entryById[tidLower]
			_, wasOldRef := oldRefByTarget[tidLower]
			if !srcFound && !wasOldRef {
				fail(w, http.StatusBadRequest, "引用目标入口不存在", "invalid_reference_target")
				return
			}
			if srcFound {
				if strings.EqualFold(src.Id, parentEntry.Id) || src.EntryName == entryName {
					fail(w, 400, "入口不能引用自身", domain.ErrValidation)
					return
				}
				if parentIsReferenced {
					fail(w, 400, "被引用入口不能再引用其他入口（不允许嵌套引用）", domain.ErrValidation)
					return
				}
				for _, r0 := range allRules {
					if r0.ExternalModelName == src.EntryName && isRouteEntryRef(r0) {
						fail(w, 400, "不能引用包含入口引用的入口（不允许嵌套引用）", domain.ErrValidation)
						return
					}
				}
			}
		} else {
			if strings.TrimSpace(ri.SiteId) == "" || strings.TrimSpace(ri.SiteModelName) == "" {
				fail(w, 400, "站点规则缺少 siteId/siteModelName", domain.ErrValidation)
				return
			}
			if !siteExists[strings.ToLower(strings.TrimSpace(ri.SiteId))] {
				fail(w, 400, "站点规则包含无效站点", domain.ErrValidation)
				return
			}
		}
	}

	tx, err := p.d.Writer.Begin()
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	defer func() { _ = tx.Rollback() }()

	if existingEntry == nil {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO ProxyRouteEntries (Id, EntryName, IsDisabled, CreatedAt) VALUES (?, ?, 0, ?)`,
			parentEntry.Id, parentEntry.EntryName, parentEntry.CreatedAt); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM ProxyRouteRules WHERE ExternalModelName = ?`, entryName); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	modelOrder := map[string]int{}
	modelCount := map[string]int{}
	for i, ri := range in.Rules {
		kind := normalizeRuleTargetKind(ri.TargetKind)
		var model string
		if kind == "RouteEntry" {
			tidLower := strings.ToLower(strings.TrimSpace(*ri.TargetRouteEntryId))
			if src, okSrc := entryById[tidLower]; okSrc {
				model = src.EntryName
			} else if ri.TargetRouteEntryName != nil && strings.TrimSpace(*ri.TargetRouteEntryName) != "" {
				model = strings.TrimSpace(*ri.TargetRouteEntryName)
			} else {
				model = oldRefByTarget[tidLower]
			}
		} else {
			model = strings.TrimSpace(ri.UpstreamModelName)
			if model == "" {
				model = strings.TrimSpace(ri.SiteModelName)
			}
		}
		mPri, seenM := modelOrder[model]
		if !seenM {
			mPri = len(modelOrder)
			modelOrder[model] = mPri
		}
		instPri := modelCount[model]
		modelCount[model] = instPri + 1

		row := domain.ProxyRouteRule{
			Id: newGUID(), ExternalModelName: entryName,
			UpstreamModelName: model,
			TargetKind:        kind,
			SiteId:            ri.SiteId, SiteModelName: ri.SiteModelName,
			Priority: i, ModelPriority: mPri, InstancePriority: instPri,
			IsEnabled:        ri.IsEnabled,
			AvailabilityMode: metadata.NormalizeAvailabilityMode(orDefault(ri.AvailabilityMode, "AllDay")),
			TimeRangesJson:   metadata.NormalizeTimeRangesJson(orDefault(ri.AvailabilityMode, "AllDay"), ri.TimeRangesJson),
		}
		if kind == "RouteEntry" {
			tid := strings.TrimSpace(*ri.TargetRouteEntryId)
			tname := model
			row.TargetRouteEntryId = &tid
			row.TargetRouteEntryName = &tname
			row.SiteId = "00000000-0000-0000-0000-000000000000" // 引用规则无物理站点（NOT NULL 占位）
			row.SiteModelName = ""
		}
		args := []any{row.Id, row.ExternalModelName, row.UpstreamModelName, row.TargetKind,
			row.TargetRouteEntryId, row.TargetRouteEntryName, row.SiteId, row.SiteModelName,
			row.Priority, row.ModelPriority, row.InstancePriority, row.IsEnabled,
			row.AvailabilityMode, row.TimeRangesJson}
		if _, err := tx.ExecContext(ctx, `INSERT INTO ProxyRouteRules
 (Id, ExternalModelName, UpstreamModelName, TargetKind, TargetRouteEntryId, TargetRouteEntryName, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, args...); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"message": "已保存"}, "已保存")
}

type routeRuleInput struct {
	TargetKind           string  `json:"targetKind"`
	TargetRouteEntryId   *string `json:"targetRouteEntryId"`
	TargetRouteEntryName *string `json:"targetRouteEntryName"`
	SiteId               string  `json:"siteId"`
	SiteModelName        string  `json:"siteModelName"`
	UpstreamModelName    string  `json:"upstreamModelName"`
	IsEnabled            bool    `json:"isEnabled"`
	AvailabilityMode     string  `json:"availabilityMode"`
	TimeRangesJson       string  `json:"timeRangesJson"`
}

// toggleRouteRule / deleteRouteRule 单规则操作（拦截号池托管入口）。
func (p *Plugin) toggleRouteRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	release, gerr := routegraph.Acquire(ctx)
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()
	ruleID := chi.URLParam(r, "ruleId")
	var rule domain.ProxyRouteRule
	found, _ := storage.QueryFirst(ctx, p.d.Reader, &rule, `LOWER(Id) = LOWER(?)`, ruleID)
	if !found {
		fail(w, 404, "规则不存在", domain.ErrNotFound)
		return
	}
	var parent domain.ProxyRouteEntry
	if hasParent, _ := storage.QueryFirst(ctx, p.d.Reader, &parent, `EntryName = ?`, rule.ExternalModelName); hasParent && parent.ManagedByPoolId != nil {
		fail(w, http.StatusConflict, "号池托管入口不能手工修改", "pool_managed_entry")
		return
	}
	rule.IsEnabled = !rule.IsEnabled
	if err := storage.Update(ctx, p.d.Writer, &rule, `LOWER(Id) = LOWER(?)`, rule.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"isEnabled": rule.IsEnabled}, "")
}

func (p *Plugin) deleteRouteRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	release, gerr := routegraph.Acquire(ctx)
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()
	ruleID := chi.URLParam(r, "ruleId")
	var rule domain.ProxyRouteRule
	found, _ := storage.QueryFirst(ctx, p.d.Reader, &rule, `LOWER(Id) = LOWER(?)`, ruleID)
	if !found {
		fail(w, 404, "规则不存在", domain.ErrNotFound)
		return
	}
	var parent domain.ProxyRouteEntry
	if hasParent, _ := storage.QueryFirst(ctx, p.d.Reader, &parent, `EntryName = ?`, rule.ExternalModelName); hasParent && parent.ManagedByPoolId != nil {
		fail(w, http.StatusConflict, "号池托管入口不能手工修改", "pool_managed_entry")
		return
	}
	n, err := storage.Delete(ctx, p.d.Writer, &domain.ProxyRouteRule{}, `LOWER(Id) = LOWER(?)`, rule.Id)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if n == 0 {
		fail(w, 404, "规则不存在", domain.ErrNotFound)
		return
	}
	p.changed()
	ok(w, nil, "")
}

// savePoolQueue 号池托管入口队列编辑（校验入口归属与完整集合 + 乐观并发：expected* 与当前不符 → 409 + 事务写）。
func (p *Plugin) savePoolQueue(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EntryId string `json:"entryId"`
		Rules   []struct {
			RuleId                   string `json:"ruleId"`
			ExpectedPriority         int    `json:"expectedPriority"`
			ExpectedModelPriority    int    `json:"expectedModelPriority"`
			ExpectedInstancePriority int    `json:"expectedInstancePriority"`
			ExpectedIsEnabled        bool   `json:"expectedIsEnabled"`
			IsEnabled                bool   `json:"isEnabled"`
		} `json:"rules"`
	}
	if !readBody(w, r, &in) {
		return
	}
	ctx := r.Context()
	if strings.TrimSpace(in.EntryId) == "" {
		fail(w, 400, "entryId 必填", domain.ErrValidation)
		return
	}
	release, gerr := routegraph.Acquire(ctx)
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()
	var entry domain.ProxyRouteEntry
	foundEntry, _ := storage.QueryFirst(ctx, p.d.Reader, &entry, `LOWER(Id) = LOWER(?)`, strings.TrimSpace(in.EntryId))
	if !foundEntry {
		fail(w, 404, "入口不存在", domain.ErrNotFound)
		return
	}
	if entry.ManagedByPoolId == nil {
		fail(w, http.StatusConflict, "非号池托管入口不支持队列保存", "not_pool_managed_entry")
		return
	}
	var existing []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, p.d.Reader, &existing, `ExternalModelName = ?`, entry.EntryName); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	existingByID := make(map[string]domain.ProxyRouteRule, len(existing))
	for _, er := range existing {
		existingByID[strings.ToLower(er.Id)] = er
	}
	if len(in.Rules) != len(existing) {
		fail(w, http.StatusConflict, "队列已被其他操作修改，请刷新后重试", "queue_conflict")
		return
	}
	seen := make(map[string]bool, len(in.Rules))
	loaded := make([]domain.ProxyRouteRule, 0, len(in.Rules))
	for _, q := range in.Rules {
		key := strings.ToLower(strings.TrimSpace(q.RuleId))
		if key == "" || seen[key] {
			fail(w, http.StatusConflict, "队列已被其他操作修改，请刷新后重试", "queue_conflict")
			return
		}
		seen[key] = true
		rule, okRule := existingByID[key]
		if !okRule || rule.Priority != q.ExpectedPriority || rule.ModelPriority != q.ExpectedModelPriority ||
			rule.InstancePriority != q.ExpectedInstancePriority || rule.IsEnabled != q.ExpectedIsEnabled {
			fail(w, http.StatusConflict, "队列已被其他操作修改，请刷新后重试", "queue_conflict")
			return
		}
		loaded = append(loaded, rule)
	}
	tx, err := p.d.Writer.BeginTx(ctx, nil)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	defer func() { _ = tx.Rollback() }()
	modelOrder := map[string]int{}
	instanceCounts := map[string]int{}
	for i, q := range in.Rules {
		um := loaded[i].UpstreamModelName
		mp, okM := modelOrder[um]
		if !okM {
			mp = len(modelOrder)
			modelOrder[um] = mp
		}
		ip := instanceCounts[um]
		instanceCounts[um] = ip + 1
		if _, err := tx.ExecContext(ctx,
			`UPDATE ProxyRouteRules SET Priority = ?, ModelPriority = ?, InstancePriority = ?, IsEnabled = ? WHERE LOWER(Id) = LOWER(?)`,
			i, mp, ip, q.IsEnabled, loaded[i].Id); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"message": "已保存"}, "已保存")
}

// routeReferenceTargets 引用目标候选（对齐 .NET GetReferenceTargets：允许引用号池入口，拦截禁用/自引用/父为号池/嵌套引用）。
func (p *Plugin) routeReferenceTargets(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	parentName := strings.TrimSpace(r.URL.Query().Get("parentEntryName"))
	var entries []domain.ProxyRouteEntry
	if err := storage.QueryAll(ctx, p.d.Reader, &entries, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var allRules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, p.d.Reader, &allRules, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	countByName := map[string]int{}
	hasOutgoingRef := map[string]bool{}
	var parentEntry *domain.ProxyRouteEntry
	for i := range entries {
		if entries[i].EntryName == parentName {
			cp := entries[i]
			parentEntry = &cp
		}
	}
	parentIsReferenced := false
	for _, rule := range allRules {
		countByName[rule.ExternalModelName]++
		if isRouteEntryRef(rule) {
			hasOutgoingRef[rule.ExternalModelName] = true
			if parentEntry != nil && strings.EqualFold(deref(rule.TargetRouteEntryId), parentEntry.Id) {
				parentIsReferenced = true
			}
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].EntryName < entries[j].EntryName })
	items := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		var reason any
		switch {
		case e.IsDisabled:
			reason = "目标入口已禁用"
		case parentEntry != nil && parentEntry.ManagedByPoolId != nil:
			reason = "号池托管入口不能手工修改"
		case e.EntryName == parentName || (parentEntry != nil && strings.EqualFold(e.Id, parentEntry.Id)):
			reason = "入口不能引用自身"
		case parentIsReferenced:
			reason = "被引用入口不能再引用其他入口（不允许嵌套引用）"
		case hasOutgoingRef[e.EntryName]:
			reason = "不能引用包含入口引用的入口（不允许嵌套引用）"
		}
		items = append(items, map[string]any{
			"entryId":         e.Id,
			"entryName":       e.EntryName,
			"managedByPoolId": e.ManagedByPoolId,
			"candidateCount":  countByName[e.EntryName],
			"canSelect":       reason == nil,
			"reason":          reason,
		})
	}
	ok(w, items, "")
}

// ---- 兼容规则集 ----

func (p *Plugin) listCompatProfiles(w http.ResponseWriter, r *http.Request) {
	var profiles []domain.CompatibilityProfile
	if err := storage.QueryAll(r.Context(), p.d.Reader, &profiles, `1=1 ORDER BY Name ASC`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	items := make([]map[string]any, 0, len(profiles))
	for _, pf := range profiles {
		items = append(items, map[string]any{
			"id": pf.Id, "name": pf.Name, "description": pf.Description,
			"isEnabled": pf.IsEnabled, "ruleCount": countRules(pf.RulesJson),
			"createdAt": domain.FormatDbTimeJSON(pf.CreatedAt.Time),
			"updatedAt": domain.FormatDbTimeJSON(pf.UpdatedAt.Time),
		})
	}
	ok(w, items, "")
}

func countRules(rulesJSON string) int {
	var arr []any
	if json.Unmarshal([]byte(rulesJSON), &arr) != nil {
		return 0
	}
	return len(arr)
}

type compatPayload struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	RulesJson   string `json:"rulesJson"`
	IsEnabled   bool   `json:"isEnabled"`
}

func (p *Plugin) createCompatProfile(w http.ResponseWriter, r *http.Request) {
	var in compatPayload
	if !readBody(w, r, &in) || strings.TrimSpace(in.Name) == "" {
		fail(w, 400, "name 必填", domain.ErrValidation)
		return
	}
	pf := domain.CompatibilityProfile{
		Id: newGUID(), Name: strings.TrimSpace(in.Name), Description: in.Description,
		RulesJson: orDefault(in.RulesJson, "[]"), IsEnabled: in.IsEnabled,
		CreatedAt: domain.NowDbTime(), UpdatedAt: domain.NowDbTime(),
	}
	if err := storage.Insert(r.Context(), p.d.Writer, &pf); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"id": pf.Id}, "已创建")
}

func (p *Plugin) getCompatProfile(w http.ResponseWriter, r *http.Request) {
	var pf domain.CompatibilityProfile
	found, err := storage.QueryFirst(r.Context(), p.d.Reader, &pf, `LOWER(Id) = LOWER(?)`, chi.URLParam(r, "id"))
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		fail(w, 404, "规则集不存在", domain.ErrNotFound)
		return
	}
	ok(w, map[string]any{"id": pf.Id, "name": pf.Name, "description": pf.Description,
		"rulesJson": pf.RulesJson, "isEnabled": pf.IsEnabled}, "")
}

func (p *Plugin) updateCompatProfile(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in compatPayload
	if !readBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		fail(w, 400, "name 必填", domain.ErrValidation)
		return
	}
	var pf domain.CompatibilityProfile
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &pf, `LOWER(Id) = LOWER(?)`, id)
	if !found {
		fail(w, 404, "规则集不存在", domain.ErrNotFound)
		return
	}
	pf.Name = strings.TrimSpace(in.Name)
	pf.Description = in.Description
	pf.RulesJson = orDefault(strings.TrimSpace(in.RulesJson), "[]")
	pf.IsEnabled = in.IsEnabled
	pf.UpdatedAt = domain.NowDbTime()
	if err := storage.Update(r.Context(), p.d.Writer, &pf, `LOWER(Id) = LOWER(?)`, pf.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"id": pf.Id}, "已保存")
}

func (p *Plugin) toggleCompatProfile(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var pf domain.CompatibilityProfile
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &pf, `LOWER(Id) = LOWER(?)`, id)
	if !found {
		fail(w, 404, "规则集不存在", domain.ErrNotFound)
		return
	}
	pf.IsEnabled = !pf.IsEnabled
	pf.UpdatedAt = domain.NowDbTime()
	if err := storage.Update(r.Context(), p.d.Writer, &pf, `LOWER(Id) = LOWER(?)`, pf.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"id": pf.Id, "isEnabled": pf.IsEnabled}, "")
}

func (p *Plugin) deleteCompatProfile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	var pf domain.CompatibilityProfile
	found, err := storage.QueryFirst(ctx, p.d.Reader, &pf, `LOWER(Id) = LOWER(?)`, id)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		fail(w, 404, "规则集不存在", domain.ErrNotFound)
		return
	}
	// 对齐 .NET CompatibilityProfilesApiController.Delete：允许删除已绑定规则集，并同步解绑模型库引用
	if _, err := p.d.Writer.ExecContext(ctx,
		`UPDATE ModelLibraryItems SET CompatibilityProfileId = NULL WHERE LOWER(CompatibilityProfileId) = LOWER(?)`, pf.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if _, err := storage.Delete(ctx, p.d.Writer, &domain.CompatibilityProfile{}, `LOWER(Id) = LOWER(?)`, pf.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, nil, "已删除")
}
