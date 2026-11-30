package core

// G2.3 路由规则（/api/admin/route-rules）+ 兼容规则集（/api/admin/compatibility-profiles）。
// save 为事务整存（删旧插新，优先级按序写 0..n）；pool-queue 乐观并发
//（expected* 四元组与当前不符 → 409）；引用有效性：目标入口存在且启用且非池托管。

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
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

// routeEntries 入口列表（candidateCount=启用规则数；displayName=首个规则上游模型组）。
func (p *Plugin) routeEntries(w http.ResponseWriter, r *http.Request) {
	var entries []domain.ProxyRouteEntry
	if err := storage.QueryAll(r.Context(), p.d.Reader, &entries, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var rules []domain.ProxyRouteRule
	if err := storage.QueryAll(r.Context(), p.d.Reader, &rules, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	countByModel := map[string]int{}
	firstUpstream := map[string]string{}
	refsByModel := map[string]bool{}
	for _, rule := range rules {
		countByModel[rule.ExternalModelName]++
		if _, ok := firstUpstream[rule.ExternalModelName]; !ok {
			firstUpstream[rule.ExternalModelName] = rule.UpstreamModelName
		}
		if rule.TargetKind == "RouteEntry" {
			refsByModel[rule.ExternalModelName] = true
		}
	}
	items := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		displayName := firstUpstream[e.EntryName]
		items = append(items, map[string]any{
			"entryId": e.Id, "managedByPoolId": e.ManagedByPoolId,
			"hasRouteReferences": refsByModel[e.EntryName],
			"isDisabled":         e.IsDisabled, "entryName": e.EntryName,
			"displayName":   &displayName,
			"candidateCount": countByModel[e.EntryName],
		})
	}
	ok(w, items, "")
}

func (p *Plugin) createRouteEntry(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EntryName string `json:"entryName"`
	}
	if !readBody(w, r, &in) || strings.TrimSpace(in.EntryName) == "" {
		fail(w, 400, "entryName 必填", domain.ErrValidation)
		return
	}
	e := domain.ProxyRouteEntry{Id: newGUID(), EntryName: strings.TrimSpace(in.EntryName), CreatedAt: domain.NowDbTime()}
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
	var e domain.ProxyRouteEntry
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &e, `EntryName = ?`, in.EntryName)
	if !found {
		fail(w, 404, "入口不存在", domain.ErrNotFound)
		return
	}
	e.IsDisabled = !in.IsEnabled
	if err := storage.Update(r.Context(), p.d.Writer, &e, `Id = ?`, e.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, nil, "已更新")
}

// deleteRouteEntry 引用保护：被其他入口引用时需 confirmReferenced=true。
func (p *Plugin) deleteRouteEntry(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EntryName         string `json:"entryName"`
		ConfirmReferenced bool   `json:"confirmReferenced"`
	}
	if !readBody(w, r, &in) {
		return
	}
	// 引用检查：其他入口的 RouteEntry 规则指向本入口
	var refs []domain.ProxyRouteRule
	if err := storage.QueryAll(r.Context(), p.d.Reader, &refs, `TargetKind = 'RouteEntry' AND TargetRouteEntryName = ? AND ExternalModelName <> ?`,
		in.EntryName, in.EntryName); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if len(refs) > 0 && !in.ConfirmReferenced {
		fail(w, http.StatusConflict, "该入口被其他路由引用，需确认后删除", "entry_referenced")
		return
	}
	n, err := storage.Delete(r.Context(), p.d.Writer, &domain.ProxyRouteEntry{}, `EntryName = ?`, in.EntryName)
	if err != nil || n == 0 {
		fail(w, 404, "入口不存在", domain.ErrNotFound)
		return
	}
	if _, err := storage.Delete(r.Context(), p.d.Writer, &domain.ProxyRouteRule{}, `ExternalModelName = ?`, in.EntryName); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, nil, "已删除")
}

// ---- 辅助视图 ----

func (p *Plugin) routeSiteInstances(w http.ResponseWriter, r *http.Request) {
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(r.Context(), p.d.Reader, &mappings, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var sites []domain.Site
	if err := storage.QueryAll(r.Context(), p.d.Reader, &sites, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	siteById := map[string]domain.Site{}
	for _, s := range sites {
		siteById[s.Id] = s
	}
	items := make([]map[string]any, 0, len(mappings))
	for _, m := range mappings {
		s := siteById[m.SiteId]
		items = append(items, map[string]any{
			"siteId": m.SiteId, "siteName": s.Name, "siteModelName": m.RemoteModelName,
			"protocolType": metadata.ResolveSiteProtocolType(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType),
			"siteEnabled":  s.IsEnabled,
		})
	}
	ok(w, items, "")
}

func (p *Plugin) routeModels(w http.ResponseWriter, r *http.Request) {
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(r.Context(), p.d.Reader, &models, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(r.Context(), p.d.Reader, &mappings, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	countByModel := map[string]int{}
	for _, m := range mappings {
		countByModel[m.ModelLibraryItemId]++
	}
	var rules []domain.ProxyRouteRule
	if err := storage.QueryAll(r.Context(), p.d.Reader, &rules, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	hasRules := map[string]bool{}
	for _, rule := range rules {
		hasRules[rule.ExternalModelName] = true
	}
	items := make([]map[string]any, 0, len(models))
	for _, m := range models {
		items = append(items, map[string]any{
			"modelName": m.ModelName, "displayName": m.DisplayName,
			"siteCount": countByModel[m.Id], "hasRouteRules": hasRules[m.ModelName],
		})
	}
	ok(w, items, "")
}

func (p *Plugin) routeDiscoverSites(w http.ResponseWriter, r *http.Request) {
	modelName := r.URL.Query().Get("modelName")
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(r.Context(), p.d.Reader, &mappings, `IsEnabled = 1 AND RemoteModelName = ?`, modelName); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var sites []domain.Site
	if err := storage.QueryAll(r.Context(), p.d.Reader, &sites, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	siteById := map[string]domain.Site{}
	for _, s := range sites {
		siteById[s.Id] = s
	}
	items := make([]map[string]any, 0, len(mappings))
	for _, m := range mappings {
		s := siteById[m.SiteId]
		items = append(items, map[string]any{
			"siteId": m.SiteId, "siteName": s.Name, "remoteModelName": m.RemoteModelName,
			"siteEnabled": s.IsEnabled,
		})
	}
	ok(w, items, "")
}

// ---- 规则列表/保存 ----

func (p *Plugin) routeRulesList(w http.ResponseWriter, r *http.Request) {
	modelName := r.URL.Query().Get("modelName")
	var rules []domain.ProxyRouteRule
	if err := storage.QueryAll(r.Context(), p.d.Reader, &rules, `ExternalModelName = ?`, modelName); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var sites []domain.Site
	if err := storage.QueryAll(r.Context(), p.d.Reader, &sites, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	siteById := map[string]domain.Site{}
	for _, s := range sites {
		siteById[s.Id] = s
	}
	var entries []domain.ProxyRouteEntry
	if err := storage.QueryAll(r.Context(), p.d.Reader, &entries, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	entryById := map[string]domain.ProxyRouteEntry{}
	for _, e := range entries {
		entryById[e.Id] = e
	}
	items := make([]map[string]any, 0, len(rules))
	for _, rule := range rules {
		s := siteById[rule.SiteId]
		item := map[string]any{
			"targetKind": rule.TargetKind, "ruleId": rule.Id,
			"siteId": rule.SiteId, "siteName": s.Name, "siteEnabled": s.IsEnabled,
			"upstreamModelName": rule.UpstreamModelName, "siteModelName": rule.SiteModelName,
			"priority": rule.Priority, "modelPriority": rule.ModelPriority,
			"instancePriority": rule.InstancePriority, "isEnabled": rule.IsEnabled,
			"availabilityMode": rule.AvailabilityMode, "timeRangesJson": rule.TimeRangesJson,
		}
		if rule.TargetKind == "RouteEntry" {
			item["targetRouteEntryId"] = rule.TargetRouteEntryId
			item["targetRouteEntryName"] = rule.TargetRouteEntryName
			status := "Valid"
			src, ok2 := entryById[deref(rule.TargetRouteEntryId)]
			if !ok2 || src.IsDisabled {
				status = "Invalid"
			}
			item["referenceStatus"] = status
		}
		items = append(items, item)
	}
	ok(w, items, "")
}

// saveRouteRules 事务整存：校验入口存在 → 删旧插新（Priority 按序 0..n）→ 更新入口名变更。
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
	ctx := r.Context()
	var entry domain.ProxyRouteEntry
	found, _ := storage.QueryFirst(ctx, p.d.Reader, &entry, `EntryName = ?`, in.ExternalModelName)
	if !found {
		fail(w, 404, "路由入口不存在", domain.ErrNotFound)
		return
	}
	// 引用有效性预检
	for _, ri := range in.Rules {
		if ri.TargetKind == "RouteEntry" {
			if ri.TargetRouteEntryId == nil || *ri.TargetRouteEntryId == "" {
				fail(w, 400, "引用规则缺少目标入口", domain.ErrValidation)
				return
			}
			var src domain.ProxyRouteEntry
			srcFound, _ := storage.QueryFirst(ctx, p.d.Reader, &src, `Id = ?`, *ri.TargetRouteEntryId)
			if !srcFound || src.IsDisabled {
				fail(w, http.StatusBadRequest, "引用目标入口无效或已禁用", "invalid_reference_target")
				return
			}
			if src.Id == entry.Id {
				fail(w, 400, "禁止自引用", domain.ErrValidation)
				return
			}
		} else if ri.SiteId == "" || ri.SiteModelName == "" {
			fail(w, 400, "站点规则缺少 siteId/siteModelName", domain.ErrValidation)
			return
		}
	}
	tx, err := p.d.Writer.Begin()
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM ProxyRouteRules WHERE ExternalModelName = ?`, in.ExternalModelName); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	for i, ri := range in.Rules {
		row := domain.ProxyRouteRule{
			Id: newGUID(), ExternalModelName: in.ExternalModelName,
			UpstreamModelName: orDefault(ri.UpstreamModelName, in.ExternalModelName),
			TargetKind:        orDefault(ri.TargetKind, "Site"),
			SiteId:            ri.SiteId, SiteModelName: ri.SiteModelName,
			Priority: i, ModelPriority: 0, InstancePriority: 0,
			IsEnabled:        ri.IsEnabled,
			AvailabilityMode: metadata.NormalizeAvailabilityMode(orDefault(ri.AvailabilityMode, "AllDay")),
			TimeRangesJson:   ri.TimeRangesJson,
		}
		if row.TargetKind == "RouteEntry" {
			tid := *ri.TargetRouteEntryId
			tname := ""
			if ri.TargetRouteEntryName != nil {
				tname = *ri.TargetRouteEntryName
			}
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
	TargetKind            string   `json:"targetKind"`
	TargetRouteEntryId    *string  `json:"targetRouteEntryId"`
	TargetRouteEntryName  *string  `json:"targetRouteEntryName"`
	SiteId                string   `json:"siteId"`
	SiteModelName         string   `json:"siteModelName"`
	UpstreamModelName     string   `json:"upstreamModelName"`
	IsEnabled             bool     `json:"isEnabled"`
	AvailabilityMode      string   `json:"availabilityMode"`
	TimeRangesJson        string   `json:"timeRangesJson"`
}

// toggleRouteRule / deleteRouteRule 单规则操作。
func (p *Plugin) toggleRouteRule(w http.ResponseWriter, r *http.Request) {
	ruleID := chi.URLParam(r, "ruleId")
	var rule domain.ProxyRouteRule
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &rule, `Id = ?`, ruleID)
	if !found {
		fail(w, 404, "规则不存在", domain.ErrNotFound)
		return
	}
	rule.IsEnabled = !rule.IsEnabled
	if err := storage.Update(r.Context(), p.d.Writer, &rule, `Id = ?`, ruleID); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, nil, "")
}

func (p *Plugin) deleteRouteRule(w http.ResponseWriter, r *http.Request) {
	ruleID := chi.URLParam(r, "ruleId")
	n, err := storage.Delete(r.Context(), p.d.Writer, &domain.ProxyRouteRule{}, `Id = ?`, ruleID)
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

// savePoolQueue 号池托管入口队列编辑（乐观并发：expected* 与当前不符 → 409）。
func (p *Plugin) savePoolQueue(w http.ResponseWriter, r *http.Request) {
	var in struct {
		EntryId string `json:"entryId"`
		Rules   []struct {
			RuleId                 string `json:"ruleId"`
			ExpectedPriority       int    `json:"expectedPriority"`
			ExpectedModelPriority  int    `json:"expectedModelPriority"`
			ExpectedInstancePriority int  `json:"expectedInstancePriority"`
			ExpectedIsEnabled      bool   `json:"expectedIsEnabled"`
			IsEnabled              bool   `json:"isEnabled"`
		} `json:"rules"`
	}
	if !readBody(w, r, &in) {
		return
	}
	ctx := r.Context()
	type stale struct {
		RuleId string
	}
	var staleList []stale
	for _, q := range in.Rules {
		var rule domain.ProxyRouteRule
		found, _ := storage.QueryFirst(ctx, p.d.Reader, &rule, `Id = ?`, q.RuleId)
		if !found || rule.Priority != q.ExpectedPriority || rule.ModelPriority != q.ExpectedModelPriority ||
			rule.InstancePriority != q.ExpectedInstancePriority || rule.IsEnabled != q.ExpectedIsEnabled {
			staleList = append(staleList, stale{RuleId: q.RuleId})
			continue
		}
	}
	if len(staleList) > 0 {
		fail(w, http.StatusConflict, "队列已被其他操作修改，请刷新后重试", "queue_conflict")
		return
	}
	// 重排队：按提交顺序写 Priority
	for i, q := range in.Rules {
		if _, err := p.d.Writer.ExecContext(ctx,
			`UPDATE ProxyRouteRules SET Priority = ?, IsEnabled = ? WHERE Id = ?`, i, q.IsEnabled, q.RuleId); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}
	p.changed()
	ok(w, map[string]any{"message": "已保存"}, "已保存")
}

// routeReferenceTargets 引用目标候选（排除自身与池托管入口；candidateCount 供前端展示）。
func (p *Plugin) routeReferenceTargets(w http.ResponseWriter, r *http.Request) {
	parent := r.URL.Query().Get("parentEntryName")
	var entries []domain.ProxyRouteEntry
	if err := storage.QueryAll(r.Context(), p.d.Reader, &entries, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var rules []domain.ProxyRouteRule
	if err := storage.QueryAll(r.Context(), p.d.Reader, &rules, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	countByName := map[string]int{}
	for _, rule := range rules {
		countByName[rule.ExternalModelName]++
	}
	items := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		if e.EntryName == parent {
			continue
		}
		canSelect := e.ManagedByPoolId == nil && !e.IsDisabled
		reason := ""
		if e.ManagedByPoolId != nil {
			reason = "号池托管入口不可手动引用"
		} else if e.IsDisabled {
			reason = "入口已禁用"
		}
		items = append(items, map[string]any{
			"entryId": e.Id, "entryName": e.EntryName,
			"managedByPoolId": e.ManagedByPoolId,
			"candidateCount":  countByName[e.EntryName],
			"canSelect":       canSelect, "reason": &reason,
		})
	}
	ok(w, items, "")
}

// ---- 兼容规则集 ----

func (p *Plugin) listCompatProfiles(w http.ResponseWriter, r *http.Request) {
	var profiles []domain.CompatibilityProfile
	if err := storage.QueryAll(r.Context(), p.d.Reader, &profiles, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	items := make([]map[string]any, 0, len(profiles))
	for _, pf := range profiles {
		items = append(items, map[string]any{
			"id": pf.Id, "name": pf.Name, "description": pf.Description,
			"isEnabled": pf.IsEnabled, "ruleCount": countRules(pf.RulesJson),
			"createdAt": pf.CreatedAt.Time.Format("2006-01-02T15:04:05.ffffffZ07:00"),
			"updatedAt": pf.UpdatedAt.Time.Format("2006-01-02T15:04:05.ffffffZ07:00"),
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
	ok(w, nil, "已创建")
}

func (p *Plugin) getCompatProfile(w http.ResponseWriter, r *http.Request) {
	var pf domain.CompatibilityProfile
	found, err := storage.QueryFirst(r.Context(), p.d.Reader, &pf, `Id = ?`, chi.URLParam(r, "id"))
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
	var pf domain.CompatibilityProfile
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &pf, `Id = ?`, id)
	if !found {
		fail(w, 404, "规则集不存在", domain.ErrNotFound)
		return
	}
	pf.Name = strings.TrimSpace(in.Name)
	pf.Description = in.Description
	if strings.TrimSpace(in.RulesJson) != "" {
		pf.RulesJson = in.RulesJson
	}
	pf.IsEnabled = in.IsEnabled
	pf.UpdatedAt = domain.NowDbTime()
	if err := storage.Update(r.Context(), p.d.Writer, &pf, `Id = ?`, id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, nil, "已保存")
}

func (p *Plugin) toggleCompatProfile(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var pf domain.CompatibilityProfile
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &pf, `Id = ?`, id)
	if !found {
		fail(w, 404, "规则集不存在", domain.ErrNotFound)
		return
	}
	pf.IsEnabled = !pf.IsEnabled
	pf.UpdatedAt = domain.NowDbTime()
	if err := storage.Update(r.Context(), p.d.Writer, &pf, `Id = ?`, id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, nil, "")
}

func (p *Plugin) deleteCompatProfile(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// 引用检查：模型库绑定
	var bound []domain.ModelLibraryItem
	if err := storage.QueryAll(r.Context(), p.d.Reader, &bound, `CompatibilityProfileId = ?`, id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if len(bound) > 0 {
		fail(w, http.StatusConflict, "规则集被模型绑定，请先解绑", "profile_in_use")
		return
	}
	n, err := storage.Delete(r.Context(), p.d.Writer, &domain.CompatibilityProfile{}, `Id = ?`, id)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if n == 0 {
		fail(w, 404, "规则集不存在", domain.ErrNotFound)
		return
	}
	p.changed()
	ok(w, nil, "已删除")
}
