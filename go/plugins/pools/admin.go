package pools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

// AdminRoutePrefix 号池管理路由前缀。
const AdminRoutePrefix = "/api/admin/account-pools"

var verticalVendors = map[string]string{
	"codex":       "Codex",
	"antigravity": "Antigravity",
	"kimi":        "Kimi",
	"xai":         "xAI",
}

// AdminAPI 号池管理 HTTP 端点。
type AdminAPI struct {
	sync           *SyncService
	reconcile      *ReconciliationService
	deviceVendors  func() []VendorDescriptor
	featureEnabled func(ctx context.Context) (bool, error)
	logger         *slog.Logger
}

// NewAdminAPI 创建管理端点。
func NewAdminAPI(syncSvc *SyncService, rec *ReconciliationService, deviceVendors func() []VendorDescriptor, featureEnabled func(ctx context.Context) (bool, error), logger *slog.Logger) *AdminAPI {
	if logger == nil {
		logger = slog.Default()
	}
	return &AdminAPI{
		sync:           syncSvc,
		reconcile:      rec,
		deviceVendors:  deviceVendors,
		featureEnabled: featureEnabled,
		logger:         logger,
	}
}

// Mount 挂载全部号池端点。
func (a *AdminAPI) Mount(r chi.Router) {
	r.Get("/", a.getPools)
	r.Get("/sync-status", a.getSyncStatus)
	r.Get("/candidates", a.getCandidates)
	r.Post("/", a.createPool)
	r.Post("/auto-preview", a.autoPreview)
	r.Post("/auto-generate", a.autoGenerate)
	r.Put("/{id}/members", a.replaceMembers)
	r.Post("/{id}/sync", a.syncPool)
	r.Post("/{id}/claim-legacy-entry", a.claimLegacyEntry)
	r.Post("/models-preview", a.previewModels)
	r.Put("/{id}/models", a.updateModels)
	r.Post("/sync-all", a.syncAll)
	r.Delete("/{id}", a.deletePool)
}

func (a *AdminAPI) featureOn(w http.ResponseWriter, r *http.Request) bool {
	if a.featureEnabled == nil {
		return true
	}
	on, err := a.featureEnabled(r.Context())
	if err != nil {
		writeFailure(w, 500, err.Error(), domain.ErrInternal)
		return false
	}
	if !on {
		writeFailure(w, http.StatusNotFound, "OAuth 功能未启用", "oauth_disabled")
		return false
	}
	return true
}

func (a *AdminAPI) getPools(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	var pools []domain.AccountPool
	if err := storage.QueryAll(r.Context(), a.sync.Reader, &pools, `1=1 ORDER BY CreatedAt ASC`); err != nil {
		writeFailure(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var members []domain.AccountPoolMember
	if len(pools) > 0 {
		_ = storage.QueryAll(r.Context(), a.sync.Reader, &members, `1=1 ORDER BY Priority ASC`)
	}
	managedCounts := map[string]int{}
	var entries []domain.ProxyRouteEntry
	if err := storage.QueryAll(r.Context(), a.sync.Reader, &entries, `ManagedByPoolId IS NOT NULL`); err == nil {
		for _, e := range entries {
			if e.ManagedByPoolId != nil {
				managedCounts[strings.ToLower(*e.ManagedByPoolId)]++
			}
		}
	}
	names, sourceKinds := a.resolveMemberMetadata(r.Context(), members)
	priorityModes := loadPoolPriorityModes(r.Context(), a.sync.Reader)

	type memberSummary struct {
		AccountRefID string  `json:"accountRefId"`
		DisplayName  *string `json:"displayName"`
		LinkedSiteID string  `json:"linkedSiteId"`
		SourceKind   string  `json:"sourceKind,omitempty"`
		Priority     int     `json:"priority"`
		Excluded     bool    `json:"excluded"`
	}
	type poolSummary struct {
		ID                 string          `json:"id"`
		Name               string          `json:"name"`
		VendorKey          string          `json:"vendorKey"`
		VendorLabel        string          `json:"vendorLabel"`
		PlanType           *string         `json:"planType"`
		PriorityMode       string          `json:"priorityMode"`
		AutoIncludeMembers bool            `json:"autoIncludeMembers"`
		ExposedModels      []string        `json:"exposedModels"`
		ManagedEntryCount  int             `json:"managedEntryCount"`
		CreatedAt          string          `json:"createdAt"`
		UpdatedAt          string          `json:"updatedAt"`
		Members            []memberSummary `json:"members"`
	}

	out := make([]poolSummary, 0, len(pools))
	for _, p := range pools {
		pMembers := make([]memberSummary, 0)
		for _, m := range members {
			if !strings.EqualFold(m.PoolId, p.Id) {
				continue
			}
			var dn *string
			if n, ok := names[strings.ToLower(m.AccountRefId)]; ok {
				s := n
				dn = &s
			}
			sk := sourceKinds[strings.ToLower(m.AccountRefId)]
			if sk == "" {
				sk = SourceKindOAuth
			}
			pMembers = append(pMembers, memberSummary{
				AccountRefID: m.AccountRefId,
				DisplayName:  dn,
				LinkedSiteID: m.LinkedSiteId,
				SourceKind:   sk,
				Priority:     m.Priority,
				Excluded:     m.Excluded,
			})
		}
		pm := priorityModes[strings.ToLower(p.Id)]
		if pm == "" {
			pm = PriorityOAuthFirst
		}
		out = append(out, poolSummary{
			ID:                 p.Id,
			Name:               p.Name,
			VendorKey:          p.VendorKey,
			VendorLabel:        a.vendorLabelOf(p.VendorKey),
			PlanType:           p.PlanType,
			PriorityMode:       pm,
			AutoIncludeMembers: p.AutoIncludeMembers,
			ExposedModels:      ParseModelsJSON(p.ExposedModelsJson),
			ManagedEntryCount:  managedCounts[strings.ToLower(p.Id)],
			CreatedAt:          p.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
			UpdatedAt:          p.UpdatedAt.Time.UTC().Format(time.RFC3339Nano),
			Members:            pMembers,
		})
	}
	writeOK(w, out)
}

func (a *AdminAPI) getSyncStatus(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	writeOK(w, a.reconcile.GetStatus())
}

func (a *AdminAPI) getCandidates(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	vk := strings.TrimSpace(r.URL.Query().Get("vendorKey"))
	if vk == "" {
		writeFailure(w, http.StatusBadRequest, "缺少厂商参数", "missing_vendor")
		return
	}
	var pt *string
	if raw := strings.TrimSpace(r.URL.Query().Get("planType")); raw != "" {
		pt = &raw
	}
	cands, err := a.sync.ListVendorAccounts(r.Context(), vk, pt)
	if err != nil {
		writeFailure(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if cands == nil {
		cands = []Candidate{}
	}
	writeOK(w, cands)
}

func (a *AdminAPI) createPool(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	var req struct {
		Name               string   `json:"name"`
		VendorKey          string   `json:"vendorKey"`
		PlanType           *string  `json:"planType"`
		AutoIncludeMembers bool     `json:"autoIncludeMembers"`
		MemberAccountIds   []string `json:"memberAccountIds"`
		ExposedModels      []string `json:"exposedModels"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeFailure(w, http.StatusBadRequest, "请填写池名", "missing_name")
		return
	}
	vk := strings.TrimSpace(req.VendorKey)
	if vk == "" {
		writeFailure(w, http.StatusBadRequest, "请选择厂商", "missing_vendor")
		return
	}
	if !a.isValidVendor(vk) {
		writeFailure(w, http.StatusBadRequest, "未知厂商", "unknown_vendor")
		return
	}
	cnt, err := storage.Count(r.Context(), a.sync.Reader, domain.AccountPool{}, `Name = ?`, name)
	if err != nil {
		writeFailure(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if cnt > 0 {
		writeFailure(w, http.StatusBadRequest, fmt.Sprintf("池名「%s」已被使用", name), "name_taken")
		return
	}
	var pt *string
	if req.PlanType != nil && strings.TrimSpace(*req.PlanType) != "" {
		s := strings.TrimSpace(*req.PlanType)
		pt = &s
	}
	pool := domain.AccountPool{
		Id:                 newGUID(),
		Name:               name,
		VendorKey:          vk,
		PlanType:           pt,
		AutoIncludeMembers: req.AutoIncludeMembers,
		ExposedModelsJson:  serializeModelsJSON(req.ExposedModels),
	}
	res, err := a.sync.CreatePool(r.Context(), &pool, req.MemberAccountIds)
	if err != nil {
		var rej RejectedError
		if errors.As(err, &rej) {
			writeFailure(w, http.StatusBadRequest, rej.Msg, "sync_rejected")
			return
		}
		writeFailure(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	writeOK(w, map[string]any{"poolId": pool.Id, "sync": res})
}

func (a *AdminAPI) replaceMembers(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var req struct {
		Members []MemberInput `json:"members"`
	}
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeFailure(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return
	}
	res, err := a.sync.ReplaceMembers(r.Context(), id, req.Members)
	if err != nil {
		handleSyncError(w, err)
		return
	}
	writeOK(w, map[string]any{"sync": res})
}

func (a *AdminAPI) syncPool(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	res, err := a.sync.SyncPool(r.Context(), id)
	if err != nil {
		handleSyncError(w, err)
		return
	}
	writeOK(w, map[string]any{"sync": res})
}

func (a *AdminAPI) claimLegacyEntry(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var req struct {
		Confirm         bool     `json:"confirm"`
		EntryID         string   `json:"entryId"`
		ObservedRuleIDs []string `json:"observedRuleIds"`
		ClaimRuleIDs    []string `json:"claimRuleIds"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if !req.Confirm || req.ObservedRuleIDs == nil || req.ClaimRuleIDs == nil {
		writeFailure(w, http.StatusBadRequest, "必须确认并提供完整规则快照和要认领的规则", "confirmation_required")
		return
	}
	entryID, ok := mvcbind.ParseGuid(req.EntryID)
	if !ok {
		writeFailure(w, http.StatusBadRequest, "无效的入口 Id", domain.ErrValidation)
		return
	}
	err := a.sync.ClaimLegacyEntry(r.Context(), id, entryID, req.ObservedRuleIDs, req.ClaimRuleIDs)
	if err != nil {
		if errors.Is(err, ErrPoolNotFound) {
			writeFailure(w, http.StatusNotFound, "号池不存在", "pool_not_found")
			return
		}
		var rej RejectedError
		if errors.As(err, &rej) {
			writeFailure(w, http.StatusBadRequest, rej.Msg, "claim_rejected")
			return
		}
		writeFailure(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	writeOK(w, map[string]any{"claimed": true})
}

func (a *AdminAPI) previewModels(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	var req struct {
		VendorKey        string   `json:"vendorKey"`
		PlanType         *string  `json:"planType"`
		MemberAccountIds []string `json:"memberAccountIds"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	vk := strings.TrimSpace(req.VendorKey)
	if vk == "" {
		writeFailure(w, http.StatusBadRequest, "缺少厂商参数", "missing_vendor")
		return
	}
	cands, err := a.sync.ListVendorAccounts(r.Context(), vk, req.PlanType)
	if err != nil {
		writeFailure(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if req.MemberAccountIds != nil {
		wanted := toLowerGuidSet(req.MemberAccountIds)
		filtered := cands[:0]
		for _, c := range cands {
			if wanted[strings.ToLower(c.AccountID)] {
				filtered = append(filtered, c)
			}
		}
		cands = filtered
	}
	siteSet := map[string]bool{}
	relaySites := map[string]bool{}
	for _, c := range cands {
		lk := strings.ToLower(c.LinkedSiteID)
		siteSet[lk] = true
		if c.SourceKind == SourceKindSite {
			relaySites[lk] = true
		}
	}
	resolver := a.sync.vendorResolver()
	models := []string{}
	if len(siteSet) > 0 {
		var mappings []domain.SiteModelMapping
		if err := storage.QueryAll(r.Context(), a.sync.Reader, &mappings, `IsEnabled = 1`); err == nil {
			seen := map[string]bool{}
			for _, m := range mappings {
				sk := strings.ToLower(m.SiteId)
				if !siteSet[sk] {
					continue
				}
				name := strings.TrimSpace(m.RemoteModelName)
				if name == "" || seen[name] {
					continue
				}
				if relaySites[sk] && !modelMatchesPoolVendor(resolver, vk, name) {
					continue
				}
				seen[name] = true
				models = append(models, name)
			}
		}
	}
	writeOK(w, models)
}

func (a *AdminAPI) autoPreview(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	var req AutoPoolPreviewOptions
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeFailure(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return
	}
	var devVendors []VendorDescriptor
	if a.deviceVendors != nil {
		devVendors = a.deviceVendors()
	}
	res, err := a.sync.PreviewAutoPools(r.Context(), devVendors, req)
	if err != nil {
		writeFailure(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	writeOK(w, res)
}

func (a *AdminAPI) autoGenerate(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	var req AutoGenerateRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeFailure(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return
	}
	var devVendors []VendorDescriptor
	if a.deviceVendors != nil {
		devVendors = a.deviceVendors()
	}
	res, err := a.sync.AutoGeneratePools(r.Context(), devVendors, req)
	if err != nil {
		handleSyncError(w, err)
		return
	}
	writeOK(w, res)
}

func (a *AdminAPI) updateModels(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var req struct {
		ExposedModels []string `json:"exposedModels"`
	}
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeFailure(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return
	}
	res, err := a.sync.UpdateModels(r.Context(), id, serializeModelsJSON(req.ExposedModels))
	if err != nil {
		handleSyncError(w, err)
		return
	}
	writeOK(w, map[string]any{"sync": res})
}

func (a *AdminAPI) syncAll(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	results, err := a.sync.SyncAll(r.Context())
	if err != nil {
		handleSyncError(w, err)
		return
	}
	writeOK(w, map[string]any{"results": results})
}

func (a *AdminAPI) deletePool(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	if err := a.sync.DeletePool(r.Context(), id); err != nil {
		handleSyncError(w, err)
		return
	}
	writeOK(w, map[string]any{"deleted": true})
}

func (a *AdminAPI) isValidVendor(vk string) bool {
	lk := strings.ToLower(strings.TrimSpace(vk))
	if _, ok := verticalVendors[lk]; ok {
		return true
	}
	if _, ok := extraSiteVendorLabels[lk]; ok {
		return true
	}
	if a.deviceVendors != nil {
		for _, v := range a.deviceVendors() {
			if strings.EqualFold(v.VendorKey, lk) {
				return true
			}
		}
	}
	return false
}

func (a *AdminAPI) vendorLabelOf(vk string) string {
	lk := strings.ToLower(strings.TrimSpace(vk))
	if l, ok := verticalVendors[lk]; ok {
		return l
	}
	if l, ok := extraSiteVendorLabels[lk]; ok {
		return l
	}
	if a.deviceVendors != nil {
		for _, v := range a.deviceVendors() {
			if strings.EqualFold(v.VendorKey, lk) {
				return v.Label
			}
		}
	}
	return vk
}

func (a *AdminAPI) resolveMemberMetadata(ctx context.Context, members []domain.AccountPoolMember) (map[string]string, map[string]string) {
	names := map[string]string{}
	kinds := map[string]string{}
	if len(members) == 0 {
		return names, kinds
	}
	wanted := map[string]bool{}
	for _, m := range members {
		wanted[strings.ToLower(m.AccountRefId)] = true
	}
	var codex []domain.CodexAccount
	if storage.QueryAll(ctx, a.sync.Reader, &codex, `1=1`) == nil {
		for _, acc := range codex {
			k := strings.ToLower(acc.Id)
			if wanted[k] {
				names[k] = acc.DisplayName
				kinds[k] = SourceKindOAuth
			}
		}
	}
	var goog []domain.GoogleAccount
	if storage.QueryAll(ctx, a.sync.Reader, &goog, `1=1`) == nil {
		for _, acc := range goog {
			k := strings.ToLower(acc.Id)
			if wanted[k] {
				names[k] = acc.DisplayName
				kinds[k] = SourceKindOAuth
			}
		}
	}
	var kimi []domain.KimiAccount
	if storage.QueryAll(ctx, a.sync.Reader, &kimi, `1=1`) == nil {
		for _, acc := range kimi {
			k := strings.ToLower(acc.Id)
			if wanted[k] {
				names[k] = firstNonEmpty(acc.DisplayName, ptrDeref(acc.Email), acc.Id)
				kinds[k] = SourceKindOAuth
			}
		}
	}
	var xaiAcc []domain.XaiAccount
	if storage.QueryAll(ctx, a.sync.Reader, &xaiAcc, `1=1`) == nil {
		for _, acc := range xaiAcc {
			k := strings.ToLower(acc.Id)
			if wanted[k] {
				names[k] = firstNonEmpty(acc.DisplayName, ptrDeref(acc.Email), acc.Id)
				kinds[k] = SourceKindOAuth
			}
		}
	}
	var dev []domain.DeviceOAuthAccount
	if storage.QueryAll(ctx, a.sync.Reader, &dev, `1=1`) == nil {
		for _, acc := range dev {
			k := strings.ToLower(acc.Id)
			if wanted[k] {
				names[k] = acc.DisplayName
				kinds[k] = SourceKindOAuth
			}
		}
	}
	var sites []domain.Site
	if storage.QueryAll(ctx, a.sync.Reader, &sites, `ManagedSource IS NULL OR TRIM(ManagedSource) = ''`) == nil {
		for _, st := range sites {
			k := strings.ToLower(st.Id)
			if wanted[k] {
				names[k] = formatRelaySiteDisplayName(st.Name)
				kinds[k] = SourceKindSite
			}
		}
	}
	return names, kinds
}

func serializeModelsJSON(models []string) *string {
	if len(models) == 0 {
		return nil
	}
	b, _ := json.Marshal(models)
	s := string(b)
	return &s
}

func handleSyncError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrPoolNotFound) {
		writeFailure(w, http.StatusNotFound, "号池不存在", "pool_not_found")
		return
	}
	var rej RejectedError
	if errors.As(err, &rej) {
		writeFailure(w, http.StatusBadRequest, rej.Msg, "sync_rejected")
		return
	}
	writeFailure(w, 500, err.Error(), domain.ErrInternal)
}

func parseID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeFailure(w, http.StatusBadRequest, "无效的号池 Id", domain.ErrValidation)
		return "", false
	}
	return id, true
}

func readJSON(w http.ResponseWriter, r *http.Request, dest any) bool {
	defer func() { _ = r.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil || json.Unmarshal(data, dest) != nil {
		writeFailure(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return false
	}
	return true
}

func decodeOptionalJSON(r *http.Request, dest any) error {
	defer func() { _ = r.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) == "" {
		return nil
	}
	return json.Unmarshal(data, dest)
}

func writeOK(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(domain.OK[any](data))
}

func writeFailure(w http.ResponseWriter, status int, msg, code string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(domain.Failure(msg, code))
}
