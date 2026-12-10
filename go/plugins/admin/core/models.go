package core

// 模型库管理（/api/admin/models）：CRUD/映射/并发，厂商目录与价格表见 models_catalog.go，
// 公开源/AI 查价端点见 models_pricing.go。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/routegraph"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

func (p *Plugin) mountModels(r chi.Router) {
	r.Get("/", p.listModels)
	r.Post("/", p.createModel)
	r.Post("/clear-all", p.clearAllModels)
	r.Post("/batch-delete", p.batchDeleteModels)
	r.Get("/vendor-catalog", p.getVendorCatalog)
	r.Put("/vendor-catalog", p.saveVendorCatalog)
	r.Get("/pricing", p.getModelPricing)
	r.Put("/pricing", p.saveModelPricing)
	r.Post("/pricing/source-fetch", p.pricingSourceFetch)
	r.Post("/pricing/ai-plan", p.pricingAiPlan)
	r.Post("/pricing/ai-query", p.pricingAiQuery)
	r.Post("/apply-header-preset", p.applyModelHeaderPreset)
	r.Get("/{id}", p.getModelDetail)
	r.Put("/{id}", p.updateModel)
	r.Post("/{id}/toggle", p.toggleModel)
	r.Delete("/{id}", p.deleteModel)
	r.Post("/{id}/mappings", p.addModelMapping)
	r.Delete("/{id}/mappings/{mappingId}", p.deleteModelMapping)
	r.Put("/mappings/{mappingId}", p.updateModelMapping)
	r.Put("/mappings/{mappingId}/concurrency", p.updateMappingConcurrency)
}

// optionalNullableString 区分 JSON 字段缺失 vs 显式 null/""（支持解绑可空外键）。
type optionalNullableString struct {
	Set   bool
	Value *string
}

func (o *optionalNullableString) UnmarshalJSON(data []byte) error {
	o.Set = true
	if strings.TrimSpace(string(data)) == "null" {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}

// ---- 模型 CRUD ----

type modelPayload struct {
	ModelName               string                 `json:"modelName"`
	DisplayName             string                 `json:"displayName"`
	IsEnabled               *bool                  `json:"isEnabled"`
	OverrideReasoningEffort string                 `json:"overrideReasoningEffort"`
	CompatibilityProfileId  optionalNullableString `json:"compatibilityProfileId"`
	ClientEmulation         string                 `json:"clientEmulation"`
	ExtraHeadersJson        *string                `json:"extraHeadersJson"`
}

func (p *Plugin) createModel(w http.ResponseWriter, r *http.Request) {
	var in modelPayload
	if !readBody(w, r, &in) || strings.TrimSpace(in.ModelName) == "" {
		fail(w, 400, "modelName 必填", domain.ErrValidation)
		return
	}
	if in.ExtraHeadersJson != nil {
		if err := clientemulation.ValidateHeadersJSON(*in.ExtraHeadersJson); err != nil {
			fail(w, 400, "extraHeadersJson 非法: "+err.Error(), domain.ErrValidation)
			return
		}
	}
	modelName := strings.TrimSpace(in.ModelName)
	displayName := strings.TrimSpace(in.DisplayName)
	if displayName == "" {
		displayName = modelName
	}
	m := domain.ModelLibraryItem{
		Id: newGUID(), ModelName: modelName,
		DisplayName: displayName,
		ModelType:   "chat", OverrideReasoningEffort: strings.TrimSpace(in.OverrideReasoningEffort),
		ClientEmulation: metadata.NormalizeEmulationPreservingCustom(in.ClientEmulation),
		IsEnabled:       in.IsEnabled == nil || *in.IsEnabled,
		CreatedAt:       domain.NowDbTime(),
	}
	if in.CompatibilityProfileId.Set && in.CompatibilityProfileId.Value != nil {
		if t := strings.TrimSpace(*in.CompatibilityProfileId.Value); t != "" {
			m.CompatibilityProfileId = &t
		}
	}
	if in.ExtraHeadersJson != nil && strings.TrimSpace(*in.ExtraHeadersJson) != "" {
		trimmed := strings.TrimSpace(*in.ExtraHeadersJson)
		m.ExtraHeadersJson = &trimmed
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
	modelName := strings.TrimSpace(in.ModelName)
	if modelName == "" {
		fail(w, 400, "模型名称不能为空", domain.ErrValidation)
		return
	}
	if in.ExtraHeadersJson != nil {
		if err := clientemulation.ValidateHeadersJSON(*in.ExtraHeadersJson); err != nil {
			fail(w, 400, "extraHeadersJson 非法: "+err.Error(), domain.ErrValidation)
			return
		}
	}
	var m domain.ModelLibraryItem
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &m, `LOWER(Id) = LOWER(?)`, id)
	if !found {
		fail(w, 404, "模型不存在", domain.ErrNotFound)
		return
	}
	m.ModelName = modelName
	if disp := strings.TrimSpace(in.DisplayName); disp == "" {
		m.DisplayName = modelName
	} else {
		m.DisplayName = disp
	}
	if in.IsEnabled != nil {
		m.IsEnabled = *in.IsEnabled
	}
	m.OverrideReasoningEffort = strings.TrimSpace(in.OverrideReasoningEffort)
	if in.CompatibilityProfileId.Set {
		if in.CompatibilityProfileId.Value == nil || strings.TrimSpace(*in.CompatibilityProfileId.Value) == "" {
			m.CompatibilityProfileId = nil
		} else {
			t := strings.TrimSpace(*in.CompatibilityProfileId.Value)
			m.CompatibilityProfileId = &t
		}
	}
	if strings.TrimSpace(in.ClientEmulation) != "" {
		m.ClientEmulation = metadata.NormalizeEmulationPreservingCustom(in.ClientEmulation)
	}
	if in.ExtraHeadersJson != nil {
		if trimmed := strings.TrimSpace(*in.ExtraHeadersJson); trimmed == "" {
			m.ExtraHeadersJson = nil
		} else {
			m.ExtraHeadersJson = &trimmed
		}
	}
	if err := storage.Update(r.Context(), p.d.Writer, &m, `LOWER(Id) = LOWER(?)`, m.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, nil, "已保存")
}

func (p *Plugin) toggleModel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var m domain.ModelLibraryItem
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &m, `LOWER(Id) = LOWER(?)`, id)
	if !found {
		fail(w, 404, "模型不存在", domain.ErrNotFound)
		return
	}
	m.IsEnabled = !m.IsEnabled
	if err := storage.Update(r.Context(), p.d.Writer, &m, `LOWER(Id) = LOWER(?)`, m.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"isEnabled": m.IsEnabled}, "")
}

// deleteDirectRulesForMappingTx 删除指向单个 (SiteId, RemoteModelName) 的直连路由规则并收集受影响入口名。
func deleteDirectRulesForMappingTx(ctx context.Context, tx *sql.Tx, siteID, remoteModelName string, affected map[string]struct{}) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT ExternalModelName FROM ProxyRouteRules
		WHERE (TargetKind = 'Site' OR TargetKind IS NULL OR trim(TargetKind) = '') AND LOWER(SiteId) = LOWER(?) AND SiteModelName = ?`,
		siteID, remoteModelName)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		if strings.TrimSpace(name) != "" {
			affected[name] = struct{}{}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM ProxyRouteRules
		WHERE (TargetKind = 'Site' OR TargetKind IS NULL OR trim(TargetKind) = '') AND LOWER(SiteId) = LOWER(?) AND SiteModelName = ?`,
		siteID, remoteModelName)
	return err
}

// cleanupEmptyNonPoolEntriesTx 清理失去全部规则的非号池入口。
func cleanupEmptyNonPoolEntriesTx(ctx context.Context, tx *sql.Tx, affected map[string]struct{}) error {
	for entryName := range affected {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ProxyRouteEntries
			WHERE ManagedByPoolId IS NULL AND EntryName = ?
			  AND EntryName NOT IN (SELECT DISTINCT ExternalModelName FROM ProxyRouteRules)`, entryName); err != nil {
			return err
		}
	}
	return nil
}

type deleteModelsSummary struct {
	DeletedModels   int64
	DeletedMappings int64
	DeletedMonitors int64
}

// deleteModelsByIDsTx 在单个事务内按模型 ID 批量级联删除模型、站点映射、健康监控、直连路由规则与空非号池入口，
// 并将检测任务关联外键置空。返回实际删除条数。
func deleteModelsByIDsTx(ctx context.Context, tx *sql.Tx, rawIDs []string) (deleteModelsSummary, error) {
	var summary deleteModelsSummary
	seen := make(map[string]struct{}, len(rawIDs))
	targetModels := make([]domain.ModelLibraryItem, 0, len(rawIDs))
	for _, raw := range rawIDs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		var m domain.ModelLibraryItem
		found, err := storage.QueryFirst(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, trimmed)
		if err != nil {
			return summary, err
		}
		if found {
			targetModels = append(targetModels, m)
		}
	}
	if len(targetModels) == 0 {
		return summary, nil
	}

	affectedEntries := map[string]struct{}{}
	for _, m := range targetModels {
		var mappings []domain.SiteModelMapping
		if err := storage.QueryAll(ctx, tx, &mappings, `LOWER(ModelLibraryItemId) = LOWER(?)`, m.Id); err != nil {
			return summary, err
		}
		for _, mp := range mappings {
			if err := deleteDirectRulesForMappingTx(ctx, tx, mp.SiteId, mp.RemoteModelName, affectedEntries); err != nil {
				return summary, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE DetectionTasks SET SiteModelMappingId = NULL WHERE LOWER(SiteModelMappingId) = LOWER(?)`, mp.Id); err != nil {
				return summary, err
			}
		}
		resMap, err := tx.ExecContext(ctx, `DELETE FROM SiteModelMappings WHERE LOWER(ModelLibraryItemId) = LOWER(?)`, m.Id)
		if err != nil {
			return summary, err
		}
		if n, _ := resMap.RowsAffected(); n > 0 {
			summary.DeletedMappings += n
		}
		resMon, err := tx.ExecContext(ctx, `DELETE FROM ModelHealthMonitors WHERE LOWER(ModelLibraryItemId) = LOWER(?)`, m.Id)
		if err != nil {
			return summary, err
		}
		if n, _ := resMon.RowsAffected(); n > 0 {
			summary.DeletedMonitors += n
		}
		if _, err := tx.ExecContext(ctx, `UPDATE DetectionTasks SET ModelLibraryItemId = NULL WHERE LOWER(ModelLibraryItemId) = LOWER(?)`, m.Id); err != nil {
			return summary, err
		}
		n, err := storage.Delete(ctx, tx, &domain.ModelLibraryItem{}, `LOWER(Id) = LOWER(?)`, m.Id)
		if err != nil {
			return summary, err
		}
		summary.DeletedModels += n
	}

	if err := cleanupEmptyNonPoolEntriesTx(ctx, tx, affectedEntries); err != nil {
		return summary, err
	}
	return summary, nil
}

func (p *Plugin) deleteModel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	release, gerr := routegraph.Acquire(ctx)
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()
	id := chi.URLParam(r, "id")
	var m domain.ModelLibraryItem
	found, err := storage.QueryFirst(ctx, p.d.Reader, &m, `LOWER(Id) = LOWER(?)`, id)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		fail(w, 404, "模型不存在", domain.ErrNotFound)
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

	summary, err := deleteModelsByIDsTx(ctx, tx, []string{m.Id})
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if summary.DeletedModels == 0 {
		fail(w, 404, "模型不存在", domain.ErrNotFound)
		return
	}
	if err := tx.Commit(); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	committed = true
	p.changed()
	ok(w, nil, "已删除")
}

type batchDeleteModelsPayload struct {
	ModelIds []string `json:"modelIds"`
}

func (p *Plugin) batchDeleteModels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in batchDeleteModelsPayload
	if !readBody(w, r, &in) {
		return
	}
	cleanIDs := make([]string, 0, len(in.ModelIds))
	for _, id := range in.ModelIds {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			cleanIDs = append(cleanIDs, trimmed)
		}
	}
	if len(cleanIDs) == 0 {
		fail(w, http.StatusBadRequest, "请至少选择一个要删除的模型", domain.ErrValidation)
		return
	}

	release, gerr := routegraph.Acquire(ctx)
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()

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

	summary, err := deleteModelsByIDsTx(ctx, tx, cleanIDs)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if err := tx.Commit(); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	committed = true
	if summary.DeletedModels > 0 || summary.DeletedMappings > 0 || summary.DeletedMonitors > 0 {
		p.changed()
	}
	ok(w, map[string]any{
		"deletedModels":   summary.DeletedModels,
		"deletedMappings": summary.DeletedMappings,
		"deletedMonitors": summary.DeletedMonitors,
	}, fmt.Sprintf("已删除 %d 个模型", summary.DeletedModels))
}

func (p *Plugin) clearAllModels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	release, gerr := routegraph.Acquire(ctx)
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()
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
	execTx := func(q string) (int64, error) {
		res, e := tx.ExecContext(ctx, q)
		if e != nil {
			return 0, e
		}
		n, _ := res.RowsAffected()
		return n, nil
	}
	if _, err := execTx(`UPDATE DetectionTasks SET ModelLibraryItemId = NULL, SiteModelMappingId = NULL`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	delMappings, err := execTx(`DELETE FROM SiteModelMappings`)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	delMonitors, err := execTx(`DELETE FROM ModelHealthMonitors`)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	delModels, err := execTx(`DELETE FROM ModelLibraryItems`)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if err := tx.Commit(); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	committed = true
	p.changed()
	ok(w, map[string]any{
		"deletedModels":   delModels,
		"deletedMappings": delMappings,
		"deletedMonitors": delMonitors,
	}, "")
}

// ---- 模型详情与映射 ----

func (p *Plugin) getModelDetail(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var m domain.ModelLibraryItem
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &m, `LOWER(Id) = LOWER(?)`, id)
	if !found {
		fail(w, 404, "模型不存在", domain.ErrNotFound)
		return
	}
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(r.Context(), p.d.Reader, &mappings, `LOWER(ModelLibraryItemId) = LOWER(?)`, m.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var sites []domain.Site
	if err := storage.QueryAll(r.Context(), p.d.Reader, &sites, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	siteById := make(map[string]domain.Site, len(sites))
	for _, s := range sites {
		siteById[strings.ToLower(s.Id)] = s
	}
	mappedSiteIDs := make(map[string]bool, len(mappings))
	type mappingRow struct {
		siteName string
		mp       domain.SiteModelMapping
	}
	sortedMappings := make([]mappingRow, 0, len(mappings))
	for _, mp := range mappings {
		sk := strings.ToLower(mp.SiteId)
		mappedSiteIDs[sk] = true
		s := siteById[sk]
		sortedMappings = append(sortedMappings, mappingRow{siteName: s.Name, mp: mp})
	}
	sort.Slice(sortedMappings, func(i, j int) bool {
		if sortedMappings[i].siteName != sortedMappings[j].siteName {
			return sortedMappings[i].siteName < sortedMappings[j].siteName
		}
		return sortedMappings[i].mp.RemoteModelName < sortedMappings[j].mp.RemoteModelName
	})
	items := make([]map[string]any, 0, len(sortedMappings))
	for _, row := range sortedMappings {
		mp := row.mp
		items = append(items, map[string]any{
			"mappingId": mp.Id, "siteId": mp.SiteId, "siteName": row.siteName,
			"remoteModelName": mp.RemoteModelName, "isEnabled": mp.IsEnabled,
			"maxConcurrency": mp.MaxConcurrency, "clientEmulation": metadata.NormalizeEmulationPreservingCustom(mp.ClientEmulation),
			"extraHeadersJson": deref(mp.ExtraHeadersJson), "egressProxyUrl": deref(mp.EgressProxyUrl),
			"overrideReasoningEffort": deref(mp.OverrideReasoningEffort),
		})
	}
	availSites := make([]domain.Site, 0, len(sites))
	for _, s := range sites {
		if s.IsEnabled && !mappedSiteIDs[strings.ToLower(s.Id)] {
			availSites = append(availSites, s)
		}
	}
	sort.Slice(availSites, func(i, j int) bool { return availSites[i].Name < availSites[j].Name })
	available := make([]map[string]any, 0, len(availSites))
	for _, s := range availSites {
		available = append(available, map[string]any{"id": s.Id, "name": s.Name})
	}
	ok(w, map[string]any{
		"id": m.Id, "modelName": m.ModelName, "displayName": m.DisplayName,
		"isEnabled": m.IsEnabled, "overrideReasoningEffort": m.OverrideReasoningEffort,
		"compatibilityProfileId": m.CompatibilityProfileId,
		"clientEmulation":        metadata.NormalizeEmulationPreservingCustom(m.ClientEmulation), "extraHeadersJson": deref(m.ExtraHeadersJson),
		"siteMappings": items, "availableSites": available,
	}, "")
}

func normalizeOptionalTrimmed(s *string, lower bool) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	if t == "" {
		return nil
	}
	if lower {
		t = strings.ToLower(t)
	}
	return &t
}

func (p *Plugin) addModelMapping(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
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
	if !readBody(w, r, &in) || strings.TrimSpace(in.SiteId) == "" || strings.TrimSpace(in.RemoteModelName) == "" {
		fail(w, 400, "siteId 与 remoteModelName 必填", domain.ErrValidation)
		return
	}
	if in.ExtraHeadersJson != nil {
		if err := clientemulation.ValidateHeadersJSON(*in.ExtraHeadersJson); err != nil {
			fail(w, 400, "extraHeadersJson 非法: "+err.Error(), domain.ErrValidation)
			return
		}
	}
	var model domain.ModelLibraryItem
	if found, _ := storage.QueryFirst(ctx, p.d.Reader, &model, `LOWER(Id) = LOWER(?)`, modelID); !found {
		fail(w, 404, "模型不存在", domain.ErrNotFound)
		return
	}
	var site domain.Site
	if found, _ := storage.QueryFirst(ctx, p.d.Reader, &site, `LOWER(Id) = LOWER(?)`, strings.TrimSpace(in.SiteId)); !found || !site.IsEnabled {
		fail(w, 400, "所选站点不存在或已禁用", "site_unavailable")
		return
	}
	maxConc := in.MaxConcurrency
	if maxConc < 0 {
		maxConc = 0
	}
	remoteName := strings.TrimSpace(in.RemoteModelName)
	isEnabled := in.IsEnabled == nil || *in.IsEnabled
	emulation := metadata.NormalizeEmulationPreservingCustom(in.ClientEmulation)
	extraHeaders := normalizeOptionalTrimmed(in.ExtraHeadersJson, false)
	egressProxy := normalizeOptionalTrimmed(in.EgressProxyUrl, false)
	overrideEffort := normalizeOptionalTrimmed(in.OverrideReasoningEffort, true)

	var existing domain.SiteModelMapping
	foundExisting, err := storage.QueryFirst(ctx, p.d.Reader, &existing,
		`LOWER(SiteId) = LOWER(?) AND RemoteModelName = ?`, site.Id, remoteName)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if foundExisting {
		existing.ModelLibraryItemId = model.Id
		existing.MaxConcurrency = maxConc
		existing.IsEnabled = isEnabled
		existing.ClientEmulation = emulation
		existing.ExtraHeadersJson = extraHeaders
		existing.EgressProxyUrl = egressProxy
		existing.OverrideReasoningEffort = overrideEffort
		existing.LastStatus = "manual"
		if err := storage.Update(ctx, p.d.Writer, &existing, `LOWER(Id) = LOWER(?)`, existing.Id); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
		p.changed()
		ok(w, map[string]any{"mappingId": existing.Id}, "已添加")
		return
	}

	mp := domain.SiteModelMapping{
		Id:                      newGUID(),
		SiteId:                  site.Id,
		ModelLibraryItemId:      model.Id,
		RemoteModelName:         remoteName,
		LastStatus:              "manual",
		MaxConcurrency:          maxConc,
		IsEnabled:               isEnabled,
		ClientEmulation:         emulation,
		ExtraHeadersJson:        extraHeaders,
		EgressProxyUrl:          egressProxy,
		OverrideReasoningEffort: overrideEffort,
	}
	if err := storage.Insert(ctx, p.d.Writer, &mp); err != nil {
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
	ctx := r.Context()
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
	if in.ExtraHeadersJson != nil {
		if err := clientemulation.ValidateHeadersJSON(*in.ExtraHeadersJson); err != nil {
			fail(w, 400, "extraHeadersJson 非法: "+err.Error(), domain.ErrValidation)
			return
		}
	}
	if strings.TrimSpace(in.ClientEmulation) != "" {
		if err := validateClientEmulationKey(in.ClientEmulation); err != nil {
			fail(w, 400, err.Error(), domain.ErrValidation)
			return
		}
	}
	release, gerr := routegraph.Acquire(ctx)
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()
	var mp domain.SiteModelMapping
	found, _ := storage.QueryFirst(ctx, p.d.Reader, &mp, `LOWER(Id) = LOWER(?)`, mappingID)
	if !found {
		fail(w, 404, "映射不存在", domain.ErrNotFound)
		return
	}
	oldRemote := mp.RemoteModelName
	newRemote := oldRemote
	if in.RemoteModelName != nil && strings.TrimSpace(*in.RemoteModelName) != "" {
		newRemote = strings.TrimSpace(*in.RemoteModelName)
	}
	if newRemote != oldRemote {
		cnt, err := storage.Count(ctx, p.d.Reader, domain.SiteModelMapping{},
			`LOWER(SiteId) = LOWER(?) AND RemoteModelName = ? AND LOWER(Id) <> LOWER(?)`,
			mp.SiteId, newRemote, mp.Id)
		if err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
		if cnt > 0 {
			fail(w, http.StatusConflict, "该站点下已存在同名模型映射", "duplicate_remote_model_name")
			return
		}
	}
	mp.RemoteModelName = newRemote
	if in.IsEnabled != nil {
		mp.IsEnabled = *in.IsEnabled
	}
	if in.MaxConcurrency != nil {
		v := *in.MaxConcurrency
		if v < 0 {
			v = 0
		}
		mp.MaxConcurrency = v
	}
	if strings.TrimSpace(in.ClientEmulation) != "" {
		mp.ClientEmulation = metadata.NormalizeEmulationPreservingCustom(in.ClientEmulation)
	}
	if in.ExtraHeadersJson != nil {
		mp.ExtraHeadersJson = normalizeOptionalTrimmed(in.ExtraHeadersJson, false)
	}
	if in.EgressProxyUrl != nil {
		mp.EgressProxyUrl = normalizeOptionalTrimmed(in.EgressProxyUrl, false)
	}
	if in.OverrideReasoningEffort != nil {
		mp.OverrideReasoningEffort = normalizeOptionalTrimmed(in.OverrideReasoningEffort, true)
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
	if newRemote != oldRemote {
		if _, err := tx.ExecContext(ctx, `UPDATE ProxyRouteRules SET SiteModelName = ?
			WHERE (TargetKind = 'Site' OR TargetKind IS NULL OR trim(TargetKind) = '')
			  AND LOWER(SiteId) = LOWER(?) AND SiteModelName = ?`,
			newRemote, mp.SiteId, oldRemote); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}
	if err := storage.Update(ctx, tx, &mp, `LOWER(Id) = LOWER(?)`, mp.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if err := tx.Commit(); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	committed = true
	p.changed()
	ok(w, map[string]any{
		"id":                      mp.Id,
		"mappingId":               mp.Id,
		"siteId":                  mp.SiteId,
		"modelLibraryItemId":      mp.ModelLibraryItemId,
		"remoteModelName":         mp.RemoteModelName,
		"isEnabled":               mp.IsEnabled,
		"maxConcurrency":          mp.MaxConcurrency,
		"clientEmulation":         mp.ClientEmulation,
		"extraHeadersJson":        deref(mp.ExtraHeadersJson),
		"egressProxyUrl":          deref(mp.EgressProxyUrl),
		"overrideReasoningEffort": deref(mp.OverrideReasoningEffort),
	}, "已保存")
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
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &mp, `LOWER(Id) = LOWER(?)`, mappingID)
	if !found {
		fail(w, 404, "映射不存在", domain.ErrNotFound)
		return
	}
	if in.MaxConcurrency < 0 {
		in.MaxConcurrency = 0
	}
	mp.MaxConcurrency = in.MaxConcurrency
	if err := storage.Update(r.Context(), p.d.Writer, &mp, `LOWER(Id) = LOWER(?)`, mp.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"maxConcurrency": mp.MaxConcurrency}, "")
}

func (p *Plugin) deleteModelMapping(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	release, gerr := routegraph.Acquire(ctx)
	if gerr != nil {
		fail(w, http.StatusServiceUnavailable, gerr.Error(), domain.ErrInternal)
		return
	}
	defer release()
	modelID := strings.TrimSpace(chi.URLParam(r, "id"))
	mappingID := chi.URLParam(r, "mappingId")
	var mp domain.SiteModelMapping
	found, err := storage.QueryFirst(ctx, p.d.Reader, &mp, `LOWER(Id) = LOWER(?)`, mappingID)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found || (modelID != "" && !strings.EqualFold(mp.ModelLibraryItemId, modelID)) {
		fail(w, 404, "映射不存在", domain.ErrNotFound)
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
	affectedEntries := map[string]struct{}{}
	if err := deleteDirectRulesForMappingTx(ctx, tx, mp.SiteId, mp.RemoteModelName, affectedEntries); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	n, err := storage.Delete(ctx, tx, &domain.SiteModelMapping{}, `LOWER(Id) = LOWER(?)`, mp.Id)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if n == 0 {
		fail(w, 404, "映射不存在", domain.ErrNotFound)
		return
	}
	if err := cleanupEmptyNonPoolEntriesTx(ctx, tx, affectedEntries); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if err := tx.Commit(); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	committed = true
	p.changed()
	ok(w, nil, "已删除")
}

// ---- 批量一键配置请求头预设 ----

type applyModelHeaderPresetRequest struct {
	ModelIds         []string `json:"modelIds"`
	ClientEmulation  string   `json:"clientEmulation"`
	ExtraHeadersJson *string  `json:"extraHeadersJson"`
	ApplyMode        string   `json:"applyMode"`
}

type applyModelHeaderPresetItem struct {
	Id               string `json:"id"`
	ModelName        string `json:"modelName"`
	ClientEmulation  string `json:"clientEmulation"`
	ExtraHeadersJson string `json:"extraHeadersJson"`
}

func (p *Plugin) applyModelHeaderPreset(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in applyModelHeaderPresetRequest
	switch bindBody(w, r, &in) {
	case bodyInvalid:
		return
	case bodyNull:
		fail(w, http.StatusBadRequest, "请求体不能为空", domain.ErrValidation)
		return
	}

	modelIDs := make([]string, 0, len(in.ModelIds))
	seenIDs := make(map[string]struct{}, len(in.ModelIds))
	for _, rawID := range in.ModelIds {
		trimmed := strings.TrimSpace(rawID)
		if trimmed == "" {
			continue
		}
		lk := strings.ToLower(trimmed)
		if _, dup := seenIDs[lk]; dup {
			continue
		}
		seenIDs[lk] = struct{}{}
		modelIDs = append(modelIDs, trimmed)
	}
	if len(modelIDs) == 0 {
		fail(w, http.StatusBadRequest, "请至少选择一个模型", domain.ErrValidation)
		return
	}

	mode := strings.ToLower(strings.TrimSpace(in.ApplyMode))
	if mode == "" {
		mode = "replace_emulation_merge_headers"
	}
	switch mode {
	case "replace", "merge_headers", "replace_emulation_merge_headers":
	default:
		fail(w, http.StatusBadRequest, "不支持的 applyMode: "+in.ApplyMode, domain.ErrValidation)
		return
	}

	if mode != "merge_headers" && strings.TrimSpace(in.ClientEmulation) == "" {
		fail(w, http.StatusBadRequest, "clientEmulation 必填（清空请传 None）", domain.ErrValidation)
		return
	}
	if strings.TrimSpace(in.ClientEmulation) != "" {
		if err := validateClientEmulationKey(in.ClientEmulation); err != nil {
			fail(w, http.StatusBadRequest, err.Error(), domain.ErrValidation)
			return
		}
	}
	targetEmulation := metadata.NormalizeEmulationPreservingCustom(in.ClientEmulation)

	var incomingMap map[string]string
	trimmedExtra := ""
	if in.ExtraHeadersJson != nil {
		trimmedExtra = strings.TrimSpace(*in.ExtraHeadersJson)
	}
	if trimmedExtra != "" {
		if err := clientemulation.ValidateHeadersJSON(trimmedExtra); err != nil {
			fail(w, http.StatusBadRequest, "extraHeadersJson 非法: "+err.Error(), domain.ErrValidation)
			return
		}
		if err := json.Unmarshal([]byte(trimmedExtra), &incomingMap); err != nil {
			fail(w, http.StatusBadRequest, "extraHeadersJson 解析失败: "+err.Error(), domain.ErrValidation)
			return
		}
	}
	if mode == "merge_headers" && len(incomingMap) == 0 {
		fail(w, http.StatusBadRequest, "仅合并扩展头模式必须提供至少一个合法请求头", domain.ErrValidation)
		return
	}

	tx, err := p.d.Writer.BeginTx(ctx, nil)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	items := make([]applyModelHeaderPresetItem, 0, len(modelIDs))
	for _, id := range modelIDs {
		var m domain.ModelLibraryItem
		found, qerr := storage.QueryFirst(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, id)
		if qerr != nil {
			fail(w, http.StatusInternalServerError, qerr.Error(), domain.ErrInternal)
			return
		}
		if !found {
			fail(w, http.StatusNotFound, "模型不存在: "+id, domain.ErrNotFound)
			return
		}
		switch mode {
		case "replace":
			m.ClientEmulation = targetEmulation
			if trimmedExtra == "" {
				m.ExtraHeadersJson = nil
			} else {
				val := trimmedExtra
				m.ExtraHeadersJson = &val
			}
		case "merge_headers":
			m.ClientEmulation = metadata.NormalizeEmulationPreservingCustom(m.ClientEmulation)
			m.ExtraHeadersJson = mergeExtraHeadersJSON(m.ExtraHeadersJson, incomingMap)
		case "replace_emulation_merge_headers":
			m.ClientEmulation = targetEmulation
			m.ExtraHeadersJson = mergeExtraHeadersJSON(m.ExtraHeadersJson, incomingMap)
		}
		if err := storage.Update(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, m.Id); err != nil {
			fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
			return
		}
		items = append(items, applyModelHeaderPresetItem{
			Id:               m.Id,
			ModelName:        m.ModelName,
			ClientEmulation:  metadata.NormalizeEmulationPreservingCustom(m.ClientEmulation),
			ExtraHeadersJson: deref(m.ExtraHeadersJson),
		})
	}

	if err := tx.Commit(); err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	committed = true
	p.changed()
	p.logger().Info("admin.models: 应用请求头预设",
		"applyMode", mode,
		"clientEmulation", targetEmulation,
		"updatedCount", len(items),
		"extraHeaderKeys", sortedHeaderKeys(incomingMap),
	)
	ok(w, map[string]any{
		"updatedCount": len(items),
		"items":        items,
	}, "已应用请求头预设")
}

func mergeExtraHeadersJSON(existing *string, incoming map[string]string) *string {
	if len(incoming) == 0 {
		return existing
	}
	base := map[string]string{}
	if existing != nil && strings.TrimSpace(*existing) != "" {
		var raw map[string]any
		if json.Unmarshal([]byte(*existing), &raw) == nil && len(raw) > 0 {
			for k, v := range raw {
				if strings.TrimSpace(k) == "" {
					continue
				}
				if s, ok := v.(string); ok {
					base[k] = s
				}
			}
		}
	}
	for _, k := range sortedHeaderKeys(incoming) {
		for ek := range base {
			if strings.EqualFold(ek, k) {
				delete(base, ek)
			}
		}
		base[k] = incoming[k]
	}
	encoded, err := json.Marshal(base)
	if err != nil {
		return existing
	}
	s := string(encoded)
	return &s
}

func sortedHeaderKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func validateClientEmulationKey(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > 50 {
		return errors.New("clientEmulation 长度不能超过 50 个字符")
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return errors.New("clientEmulation 不能包含控制字符")
		}
	}
	return nil
}

// ---- 小工具 ----

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
