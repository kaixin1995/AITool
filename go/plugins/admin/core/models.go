package core

// G2.2 模型库管理（/api/admin/models）：CRUD/映射/并发/厂商目录/价格表。
// 厂商目录与价格表存本地 JSON（对齐 .NET model-vendor-catalog.json /
// model-pricing.json；热刷新语义）。source-fetch/ai-plan/ai-query 为 Phase 9
//（ModelPriceSourceService/AiAssistantService）占位。

import (
	"encoding/json"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

func (p *Plugin) mountModels(r chi.Router) {
	r.Get("/", p.listModels)
	r.Post("/", p.createModel)
	r.Post("/clear-all", p.clearAllModels)
	r.Get("/vendor-catalog", p.getVendorCatalog)
	r.Put("/vendor-catalog", p.saveVendorCatalog)
	r.Get("/pricing", p.getModelPricing)
	r.Put("/pricing", p.saveModelPricing)
	r.Post("/pricing/source-fetch", p.pricingSourceFetch)
	r.Post("/pricing/ai-plan", p.pricingAiPlan)
	r.Post("/pricing/ai-query", p.pricingAiQuery)
	r.Get("/{id}", p.getModelDetail)
	r.Put("/{id}", p.updateModel)
	r.Post("/{id}/toggle", p.toggleModel)
	r.Delete("/{id}", p.deleteModel)
	r.Post("/{id}/mappings", p.addModelMapping)
	r.Delete("/{id}/mappings/{mappingId}", p.deleteModelMapping)
	r.Put("/mappings/{mappingId}", p.updateModelMapping)
	r.Put("/mappings/{mappingId}/concurrency", p.updateMappingConcurrency)
}

// modelListItemDto 前端 ModelListItem（siteCount = 启用映射数）。
func (p *Plugin) listModels(w http.ResponseWriter, r *http.Request) {
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(r.Context(), p.d.Reader, &models, `1=1`); err != nil {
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
	catalog := p.loadVendorCatalog()
	type groupOut struct {
		VendorName       string           `json:"vendorName"`
		IconSvgBody      string           `json:"iconSvgBody"`
		HeaderBackground string           `json:"headerBackground"`
		Models           []map[string]any `json:"models"`
	}
	groups := map[string]*groupOut{}
	var order []string
	unmatched := []*groupOut{}
	for i := range models {
		m := models[i]
		vendor := matchVendor(catalog, m.ModelName)
		g := groups[vendor]
		if g == nil {
			g = &groupOut{VendorName: vendor}
			if v := catalogVendor(catalog, vendor); v != nil {
				g.IconSvgBody = v.IconSvgBody
				g.HeaderBackground = v.HeaderBackground
			}
			groups[vendor] = g
			order = append(order, vendor)
			_ = unmatched
		}
		g.Models = append(g.Models, map[string]any{
			"id": m.Id, "modelName": m.ModelName, "displayName": m.DisplayName,
			"isEnabled": m.IsEnabled, "overrideReasoningEffort": m.OverrideReasoningEffort,
			"compatibilityProfileId": m.CompatibilityProfileId,
			"siteCount":              countByModel[m.Id],
		})
	}
	sort.SliceStable(order, func(i, j int) bool { return order[i] < order[j] })
	out := make([]groupOut, 0, len(order))
	for _, v := range order {
		out = append(out, *groups[v])
	}
	ok(w, map[string]any{"vendorGroups": out}, "")
}

type vendorCatalogFile struct {
	Vendors []struct {
		VendorName       string `json:"vendorName"`
		IconSvgBody      string `json:"iconSvgBody"`
		HeaderBackground string `json:"headerBackground"`
		SortOrder        int    `json:"sortOrder"`
	} `json:"vendors"`
	Rules []struct {
		VendorName string `json:"vendorName"`
		MatchType  string `json:"matchType"`
		Pattern    string `json:"pattern"`
		Priority   int    `json:"priority"`
	} `json:"rules"`
}

func (p *Plugin) vendorCatalogPath() string { return "model-vendor-catalog.json" }

func (p *Plugin) loadVendorCatalog() *vendorCatalogFile {
	data, err := os.ReadFile(p.vendorCatalogPath())
	if err != nil {
		return &vendorCatalogFile{}
	}
	var c vendorCatalogFile
	if json.Unmarshal(data, &c) != nil {
		return &vendorCatalogFile{}
	}
	return &c
}

func catalogVendor(c *vendorCatalogFile, name string) *struct {
	VendorName       string `json:"vendorName"`
	IconSvgBody      string `json:"iconSvgBody"`
	HeaderBackground string `json:"headerBackground"`
	SortOrder        int    `json:"sortOrder"`
} {
	for i := range c.Vendors {
		if c.Vendors[i].VendorName == name {
			return &c.Vendors[i]
		}
	}
	return nil
}

// matchVendor 厂商正则/前缀匹配（Priority 小者先；无匹配 → 模型名首段）。
func matchVendor(c *vendorCatalogFile, modelName string) string {
	for _, rule := range c.Rules {
		switch strings.ToLower(rule.MatchType) {
		case "prefix":
			if strings.HasPrefix(strings.ToLower(modelName), strings.ToLower(rule.Pattern)) {
				return rule.VendorName
			}
		case "regex", "contains":
			// contains 简化实现（regex 引擎在 Phase 9 目录服务重构时统一）
			if strings.Contains(strings.ToLower(modelName), strings.ToLower(strings.Trim(rule.Pattern, "^$.*"))) {
				return rule.VendorName
			}
		}
	}
	if i := strings.Index(modelName, "/"); i > 0 {
		return modelName[:i]
	}
	if i := strings.Index(modelName, "-"); i > 0 {
		return modelName[:i]
	}
	return modelName
}

func (p *Plugin) getVendorCatalog(w http.ResponseWriter, r *http.Request) {
	c := p.loadVendorCatalog()
	ok(w, c, "")
}

func (p *Plugin) saveVendorCatalog(w http.ResponseWriter, r *http.Request) {
	var in vendorCatalogFile
	if !readBody(w, r, &in) {
		return
	}
	data, err := json.MarshalIndent(in, "", "  ")
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if err := atomicWriteJSON(p.vendorCatalogPath(), data); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	ok(w, nil, "已保存")
}

// ---- 模型 CRUD ----

type modelPayload struct {
	ModelName               string  `json:"modelName"`
	DisplayName             string  `json:"displayName"`
	IsEnabled               *bool   `json:"isEnabled"`
	OverrideReasoningEffort string  `json:"overrideReasoningEffort"`
	CompatibilityProfileId  *string `json:"compatibilityProfileId"`
	ClientEmulation         string  `json:"clientEmulation"`
	ExtraHeadersJson        string  `json:"extraHeadersJson"`
}

func (p *Plugin) createModel(w http.ResponseWriter, r *http.Request) {
	var in modelPayload
	if !readBody(w, r, &in) || strings.TrimSpace(in.ModelName) == "" {
		fail(w, 400, "modelName 必填", domain.ErrValidation)
		return
	}
	m := domain.ModelLibraryItem{
		Id: newGUID(), ModelName: strings.TrimSpace(in.ModelName),
		DisplayName: orDefault(in.DisplayName, in.ModelName),
		ModelType:   "chat", OverrideReasoningEffort: in.OverrideReasoningEffort,
		ClientEmulation: domain.NormalizeEmulation(orDefault(in.ClientEmulation, domain.EmulationNone)),
		IsEnabled:       in.IsEnabled == nil || *in.IsEnabled,
		CreatedAt:       domain.NowDbTime(),
	}
	if in.CompatibilityProfileId != nil && *in.CompatibilityProfileId != "" {
		m.CompatibilityProfileId = in.CompatibilityProfileId
	}
	if in.ExtraHeadersJson != "" {
		m.ExtraHeadersJson = &in.ExtraHeadersJson
	}
	if err := storage.Insert(r.Context(), p.d.Writer, &m); err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "UNIQUE") {
			status = http.StatusConflict
		}
		fail(w, status, "模型名已存在", "duplicate_model_name")
		return
	}
	p.changed()
	ok(w, map[string]any{"id": m.Id}, "创建成功")
}

func (p *Plugin) updateModel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in modelPayload
	if !readBody(w, r, &in) {
		return
	}
	var m domain.ModelLibraryItem
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &m, `Id = ?`, id)
	if !found {
		fail(w, 404, "模型不存在", domain.ErrNotFound)
		return
	}
	if strings.TrimSpace(in.ModelName) != "" {
		m.ModelName = strings.TrimSpace(in.ModelName)
	}
	if in.DisplayName != "" {
		m.DisplayName = in.DisplayName
	}
	if in.IsEnabled != nil {
		m.IsEnabled = *in.IsEnabled
	}
	m.OverrideReasoningEffort = in.OverrideReasoningEffort
	if in.CompatibilityProfileId != nil {
		if *in.CompatibilityProfileId == "" {
			m.CompatibilityProfileId = nil
		} else {
			m.CompatibilityProfileId = in.CompatibilityProfileId
		}
	}
	if in.ClientEmulation != "" {
		m.ClientEmulation = domain.NormalizeEmulation(in.ClientEmulation)
	}
	if in.ExtraHeadersJson != "" {
		m.ExtraHeadersJson = &in.ExtraHeadersJson
	}
	if err := storage.Update(r.Context(), p.d.Writer, &m, `Id = ?`, id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, nil, "已保存")
}

func (p *Plugin) toggleModel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var m domain.ModelLibraryItem
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &m, `Id = ?`, id)
	if !found {
		fail(w, 404, "模型不存在", domain.ErrNotFound)
		return
	}
	m.IsEnabled = !m.IsEnabled
	if err := storage.Update(r.Context(), p.d.Writer, &m, `Id = ?`, id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"isEnabled": m.IsEnabled}, "")
}

func (p *Plugin) deleteModel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	modelName := ""
	{
		var m domain.ModelLibraryItem
		if found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &m, `Id = ?`, id); found {
			modelName = m.ModelName
		}
	}
	for _, q := range []struct {
		sql string
		arg string
	}{
		{`DELETE FROM SiteModelMappings WHERE ModelLibraryItemId = ?`, id},
		{`DELETE FROM ModelHealthMonitors WHERE ModelLibraryItemId = ?`, id},
		{`DELETE FROM ProxyRouteRules WHERE ExternalModelName = ?`, modelName},
	} {
		if _, err := p.d.Writer.ExecContext(r.Context(), q.sql, q.arg); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}
	n, err := storage.Delete(r.Context(), p.d.Writer, &domain.ModelLibraryItem{}, `Id = ?`, id)
	if err != nil || n == 0 {
		fail(w, 404, "模型不存在", domain.ErrNotFound)
		return
	}
	// 孤儿入口清理（模型名入口无规则则删）
	_, _ = p.d.Writer.ExecContext(r.Context(), `DELETE FROM ProxyRouteEntries
 WHERE ManagedByPoolId IS NULL AND EntryName = ? AND EntryName NOT IN (SELECT DISTINCT ExternalModelName FROM ProxyRouteRules)`, modelName)
	p.changed()
	ok(w, nil, "已删除")
}

func (p *Plugin) clearAllModels(w http.ResponseWriter, r *http.Request) {
	exec := func(q string) int64 {
		res, err := p.d.Writer.ExecContext(r.Context(), q)
		if err != nil {
			return 0
		}
		n, _ := res.RowsAffected()
		return n
	}
	delMappings := exec(`DELETE FROM SiteModelMappings`)
	delMonitors := exec(`DELETE FROM ModelHealthMonitors`)
	delRules := exec(`DELETE FROM ProxyRouteRules WHERE ManagedByPoolId IS NULL`)
	delModels := exec(`DELETE FROM ModelLibraryItems`)
	_, _ = p.d.Writer.ExecContext(r.Context(), `DELETE FROM ProxyRouteEntries WHERE ManagedByPoolId IS NULL`)
	p.changed()
	ok(w, map[string]any{"deletedModels": delModels, "deletedMappings": delMappings,
		"deletedMonitors": delMonitors, "deletedRules": delRules}, "")
}

// ---- 模型详情与映射 ----

func (p *Plugin) getModelDetail(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var m domain.ModelLibraryItem
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &m, `Id = ?`, id)
	if !found {
		fail(w, 404, "模型不存在", domain.ErrNotFound)
		return
	}
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(r.Context(), p.d.Reader, &mappings, `ModelLibraryItemId = ?`, id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var sites []domain.Site
	if err := storage.QueryAll(r.Context(), p.d.Reader, &sites, `IsEnabled = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	siteById := map[string]domain.Site{}
	for _, s := range sites {
		siteById[s.Id] = s
	}
	items := make([]map[string]any, 0, len(mappings))
	for _, mp := range mappings {
		s := siteById[mp.SiteId]
		items = append(items, map[string]any{
			"mappingId": mp.Id, "siteId": mp.SiteId, "siteName": s.Name,
			"remoteModelName": mp.RemoteModelName, "isEnabled": mp.IsEnabled,
			"maxConcurrency": mp.MaxConcurrency, "clientEmulation": mp.ClientEmulation,
			"extraHeadersJson": deref(mp.ExtraHeadersJson), "egressProxyUrl": deref(mp.EgressProxyUrl),
			"overrideReasoningEffort": deref(mp.OverrideReasoningEffort),
		})
	}
	available := make([]map[string]any, 0, len(sites))
	for _, s := range sites {
		available = append(available, map[string]any{"id": s.Id, "name": s.Name})
	}
	ok(w, map[string]any{
		"id": m.Id, "modelName": m.ModelName, "displayName": m.DisplayName,
		"isEnabled": m.IsEnabled, "overrideReasoningEffort": m.OverrideReasoningEffort,
		"compatibilityProfileId": m.CompatibilityProfileId,
		"clientEmulation":        m.ClientEmulation, "extraHeadersJson": deref(m.ExtraHeadersJson),
		"siteMappings": items, "availableSites": available,
	}, "")
}

func (p *Plugin) addModelMapping(w http.ResponseWriter, r *http.Request) {
	modelID := chi.URLParam(r, "id")
	var in struct {
		SiteId                  string  `json:"siteId"`
		RemoteModelName         string  `json:"remoteModelName"`
		MaxConcurrency          int     `json:"maxConcurrency"`
		ClientEmulation         string  `json:"clientEmulation"`
		ExtraHeadersJson        *string `json:"extraHeadersJson"`
		EgressProxyUrl          *string `json:"egressProxyUrl"`
		OverrideReasoningEffort *string `json:"overrideReasoningEffort"`
		IsEnabled               *bool   `json:"isEnabled"`
	}
	if !readBody(w, r, &in) || in.SiteId == "" || in.RemoteModelName == "" {
		fail(w, 400, "siteId 与 remoteModelName 必填", domain.ErrValidation)
		return
	}
	mp := domain.SiteModelMapping{
		Id: newGUID(), SiteId: in.SiteId, ModelLibraryItemId: modelID,
		RemoteModelName: in.RemoteModelName, LastStatus: "unknown",
		MaxConcurrency: in.MaxConcurrency, IsEnabled: in.IsEnabled == nil || *in.IsEnabled,
		ClientEmulation: domain.NormalizeEmulation(orDefault(in.ClientEmulation, domain.EmulationNone)),
	}
	if in.ExtraHeadersJson != nil {
		mp.ExtraHeadersJson = in.ExtraHeadersJson
	}
	if in.EgressProxyUrl != nil {
		mp.EgressProxyUrl = in.EgressProxyUrl
	}
	if in.OverrideReasoningEffort != nil {
		mp.OverrideReasoningEffort = in.OverrideReasoningEffort
	}
	if err := storage.Insert(r.Context(), p.d.Writer, &mp); err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "UNIQUE") {
			status = http.StatusConflict
		}
		fail(w, status, "映射已存在", "duplicate_mapping")
		return
	}
	p.changed()
	ok(w, map[string]any{"mappingId": mp.Id}, "已添加")
}

func (p *Plugin) updateModelMapping(w http.ResponseWriter, r *http.Request) {
	mappingID := chi.URLParam(r, "mappingId")
	var in struct {
		RemoteModelName         *string `json:"remoteModelName"`
		IsEnabled               *bool   `json:"isEnabled"`
		MaxConcurrency          *int    `json:"maxConcurrency"`
		ClientEmulation         string  `json:"clientEmulation"`
		ExtraHeadersJson        *string `json:"extraHeadersJson"`
		EgressProxyUrl          *string `json:"egressProxyUrl"`
		OverrideReasoningEffort *string `json:"overrideReasoningEffort"`
	}
	if !readBody(w, r, &in) {
		return
	}
	var mp domain.SiteModelMapping
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &mp, `Id = ?`, mappingID)
	if !found {
		fail(w, 404, "映射不存在", domain.ErrNotFound)
		return
	}
	if in.RemoteModelName != nil && *in.RemoteModelName != "" {
		mp.RemoteModelName = *in.RemoteModelName
	}
	if in.IsEnabled != nil {
		mp.IsEnabled = *in.IsEnabled
	}
	if in.MaxConcurrency != nil {
		mp.MaxConcurrency = *in.MaxConcurrency
	}
	if in.ClientEmulation != "" {
		mp.ClientEmulation = domain.NormalizeEmulation(in.ClientEmulation)
	}
	mp.ExtraHeadersJson = in.ExtraHeadersJson
	mp.EgressProxyUrl = in.EgressProxyUrl
	mp.OverrideReasoningEffort = in.OverrideReasoningEffort
	if err := storage.Update(r.Context(), p.d.Writer, &mp, `Id = ?`, mappingID); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, mp, "已保存")
}

func (p *Plugin) updateMappingConcurrency(w http.ResponseWriter, r *http.Request) {
	mappingID := chi.URLParam(r, "mappingId")
	var in struct {
		MaxConcurrency int `json:"maxConcurrency"`
	}
	if !readBody(w, r, &in) {
		return
	}
	var mp domain.SiteModelMapping
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &mp, `Id = ?`, mappingID)
	if !found {
		fail(w, 404, "映射不存在", domain.ErrNotFound)
		return
	}
	mp.MaxConcurrency = in.MaxConcurrency
	if err := storage.Update(r.Context(), p.d.Writer, &mp, `Id = ?`, mappingID); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"maxConcurrency": mp.MaxConcurrency}, "")
}

func (p *Plugin) deleteModelMapping(w http.ResponseWriter, r *http.Request) {
	mappingID := chi.URLParam(r, "mappingId")
	n, err := storage.Delete(r.Context(), p.d.Writer, &domain.SiteModelMapping{}, `Id = ?`, mappingID)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if n == 0 {
		fail(w, 404, "映射不存在", domain.ErrNotFound)
		return
	}
	p.changed()
	ok(w, nil, "已删除")
}

// ---- 价格表（本地 JSON 直存直取） ----

func (p *Plugin) pricingPath() string { return "model-pricing.json" }

func (p *Plugin) getModelPricing(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile(p.pricingPath())
	if err != nil {
		ok(w, map[string]any{"usdToCny": 7.2, "models": []any{}}, "")
		return
	}
	var raw map[string]any
	if json.Unmarshal(data, &raw) != nil {
		fail(w, 500, "价格表损坏", domain.ErrInternal)
		return
	}
	ok(w, raw, "")
}

func (p *Plugin) saveModelPricing(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if !readBody(w, r, &in) {
		return
	}
	data, err := json.MarshalIndent(in, "", "  ")
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if err := atomicWriteJSON(p.pricingPath(), data); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	ok(w, nil, "已保存")
}

// ---- 价格源/AI 查价（Phase 9 接入 AiAssistantService/ModelPriceSourceService） ----

func (p *Plugin) pricingSourceFetch(w http.ResponseWriter, r *http.Request) {
	fail(w, http.StatusNotImplemented, "公开价格源查询将在 Phase 9 提供", "not_implemented")
}

func (p *Plugin) pricingAiPlan(w http.ResponseWriter, r *http.Request) {
	fail(w, http.StatusNotImplemented, "AI 查价将在 Phase 9 提供", "not_implemented")
}

func (p *Plugin) pricingAiQuery(w http.ResponseWriter, r *http.Request) {
	fail(w, http.StatusNotImplemented, "AI 查价将在 Phase 9 提供", "not_implemented")
}

// ---- 小工具 ----

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func atomicWriteJSON(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
