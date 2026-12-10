package pools

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

// BootstrapReport 一键组池前自动补齐缺失模型映射的汇总报告。
type BootstrapReport struct {
	BootstrappedAccounts int      `json:"bootstrappedAccounts"`
	BootstrappedSites    int      `json:"bootstrappedSites"`
	ImportedModels       int      `json:"importedModels"`
	Warnings             []string `json:"warnings"`
}

// ModelBootstrapper 自动为尚未配置启用模型映射的已启用账号和普通站点拉取并导入模型映射。
type ModelBootstrapper interface {
	BootstrapMissingMappings(ctx context.Context) (BootstrapReport, error)
}

// AutoPoolPreviewOptions 一键组池预览选项。
type AutoPoolPreviewOptions struct {
	AutoImportModels    bool   `json:"autoImportModels"`
	PriorityMode        string `json:"priorityMode"`
	ClaimExistingRoutes bool   `json:"claimExistingRoutes"`
}

// AutoPoolMemberPreview 预览中的单个候选成员。
type AutoPoolMemberPreview struct {
	AccountID   string `json:"accountId"`
	DisplayName string `json:"displayName"`
	SourceKind  string `json:"sourceKind"`
	HasMappings bool   `json:"hasMappings"`
}

// AutoPoolPreviewItem 预览中的单个厂商号池计划。
type AutoPoolPreviewItem struct {
	VendorKey           string                  `json:"vendorKey"`
	VendorLabel         string                  `json:"vendorLabel"`
	Action              string                  `json:"action"` // "create" | "update"
	ExistingPoolID      *string                 `json:"existingPoolId"`
	PoolName            string                  `json:"poolName"`
	OAuthCount          int                     `json:"oauthCount"`
	SiteCount           int                     `json:"siteCount"`
	UnmappedCount       int                     `json:"unmappedCount"`
	ModelCount          int                     `json:"modelCount"`
	ClaimableRouteCount int                     `json:"claimableRouteCount"`
	ConflictRouteCount  int                     `json:"conflictRouteCount"`
	Members             []AutoPoolMemberPreview `json:"members"`
}

// UnmappedSiteInfo 尚未配置启用模型映射的普通中转站点。
type UnmappedSiteInfo struct {
	SiteID   string `json:"siteId"`
	SiteName string `json:"siteName"`
}

// AutoPoolPreviewResult 一键组池预览返回载荷。
type AutoPoolPreviewResult struct {
	Items                   []AutoPoolPreviewItem `json:"items"`
	UnclassifiedUnmappedSites []UnmappedSiteInfo  `json:"unclassifiedUnmappedSites"`
}

// AutoGenerateRequest 一键生成/更新号池请求参数。
type AutoGenerateRequest struct {
	VendorKeys          []string `json:"vendorKeys"`
	AutoImportModels    *bool    `json:"autoImportModels"`
	PriorityMode        string   `json:"priorityMode"`
	ClaimExistingRoutes *bool    `json:"claimExistingRoutes"`
}

// AutoGeneratePoolItem 单个号池的生成/更新结果。
type AutoGeneratePoolItem struct {
	PoolID      string     `json:"poolId"`
	Name        string     `json:"name"`
	VendorKey   string     `json:"vendorKey"`
	VendorLabel string     `json:"vendorLabel"`
	Action      string     `json:"action"` // "created" | "updated"
	OAuthCount  int        `json:"oauthCount"`
	SiteCount   int        `json:"siteCount"`
	Sync        SyncResult `json:"sync"`
}

// AutoGenerateResult 一键生成/更新号池汇总结果。
type AutoGenerateResult struct {
	CreatedCount int                    `json:"createdCount"`
	UpdatedCount int                    `json:"updatedCount"`
	Pools        []AutoGeneratePoolItem `json:"pools"`
	Bootstrap    BootstrapReport        `json:"bootstrap"`
}

// PreviewAutoPools 纯只读扫描当前已有 OAuth 账号与普通中转站，输出可一键生成/更新的号池计划。
func (s *SyncService) PreviewAutoPools(ctx context.Context, deviceVendors []VendorDescriptor, opts AutoPoolPreviewOptions) (AutoPoolPreviewResult, error) {
	result := AutoPoolPreviewResult{
		Items:                     []AutoPoolPreviewItem{},
		UnclassifiedUnmappedSites: []UnmappedSiteInfo{},
	}
	var allPools []domain.AccountPool
	if err := storage.QueryAll(ctx, s.Reader, &allPools, `1=1 ORDER BY CreatedAt ASC`); err != nil {
		return result, err
	}
	var allSites []domain.Site
	if err := storage.QueryAll(ctx, s.Reader, &allSites, `1=1`); err != nil {
		return result, err
	}
	var allMappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, s.Reader, &allMappings, `IsEnabled = 1`); err != nil {
		return result, err
	}
	var allEntries []domain.ProxyRouteEntry
	if err := storage.QueryAll(ctx, s.Reader, &allEntries, `1=1`); err != nil {
		return result, err
	}
	var allRules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, s.Reader, &allRules, `1=1`); err != nil {
		return result, err
	}

	mappingsBySite := map[string][]domain.SiteModelMapping{}
	for _, mp := range allMappings {
		if strings.TrimSpace(mp.RemoteModelName) == "" {
			continue
		}
		k := strings.ToLower(mp.SiteId)
		mappingsBySite[k] = append(mappingsBySite[k], mp)
	}
	siteByID := map[string]domain.Site{}
	for _, st := range allSites {
		siteByID[strings.ToLower(st.Id)] = st
	}
	entryByName := map[string]domain.ProxyRouteEntry{}
	for _, e := range allEntries {
		entryByName[e.EntryName] = e
	}
	rulesByEntry := map[string][]domain.ProxyRouteRule{}
	for _, r := range allRules {
		rulesByEntry[r.ExternalModelName] = append(rulesByEntry[r.ExternalModelName], r)
	}

	// 识别尚未配置任何启用映射的已启用普通中转站。
	for _, st := range allSites {
		if !st.IsEnabled || !isPlainRelaySite(st) {
			continue
		}
		if len(mappingsBySite[strings.ToLower(st.Id)]) == 0 {
			result.UnclassifiedUnmappedSites = append(result.UnclassifiedUnmappedSites, UnmappedSiteInfo{
				SiteID:   st.Id,
				SiteName: st.Name,
			})
		}
	}
	sort.Slice(result.UnclassifiedUnmappedSites, func(i, j int) bool {
		return strings.ToLower(result.UnclassifiedUnmappedSites[i].SiteName) < strings.ToLower(result.UnclassifiedUnmappedSites[j].SiteName)
	})

	usedNames := map[string]bool{}
	existingPoolByVendor := map[string]domain.AccountPool{}
	hasMiniMaxCNPool := false
	hasMiniMaxGlobalPool := false
	for _, p := range allPools {
		usedNames[strings.ToLower(strings.TrimSpace(p.Name))] = true
		lk := strings.ToLower(strings.TrimSpace(p.VendorKey))
		if lk == "minimax-cn" {
			hasMiniMaxCNPool = true
		} else if lk == "minimax-global" {
			hasMiniMaxGlobalPool = true
		}
		if p.PlanType == nil || strings.TrimSpace(*p.PlanType) == "" {
			if _, exists := existingPoolByVendor[lk]; !exists {
				existingPoolByVendor[lk] = p
			}
		}
	}
	preferMiniMaxGlobal := hasMiniMaxGlobalPool && !hasMiniMaxCNPool

	orderedVendors := buildOrderedAutoVendors(deviceVendors)
	resolver := s.vendorResolver()

	for _, vd := range orderedVendors {
		vk := strings.ToLower(strings.TrimSpace(vd.VendorKey))
		cands, err := listVendorAccountsDB(ctx, s.Reader, vk, nil, resolver, preferMiniMaxGlobal)
		if err != nil {
			return result, err
		}
		if len(cands) == 0 {
			continue
		}

		// 若 minimax-cn / minimax-global 仅因普通中转站命中，只归入偏好的一侧，避免同一个中转站被建两个 MiniMax 池。
		if (vk == "minimax-cn" && preferMiniMaxGlobal) || (vk == "minimax-global" && !preferMiniMaxGlobal) {
			hasOAuth := false
			for _, c := range cands {
				if c.SourceKind != SourceKindSite {
					hasOAuth = true
					break
				}
			}
			if !hasOAuth {
				if _, hasExisting := existingPoolByVendor[vk]; !hasExisting {
					continue
				}
			}
		}

		existingPool, hasExisting := existingPoolByVendor[vk]
		action := "create"
		var existingID *string
		poolName := ""
		if hasExisting {
			action = "update"
			idCopy := existingPool.Id
			existingID = &idCopy
			poolName = existingPool.Name
		} else {
			poolName = allocateAutoPoolName(vd.Label, usedNames)
			usedNames[strings.ToLower(poolName)] = true
		}

		oauthCount := 0
		siteCount := 0
		unmappedCount := 0
		modelSet := map[string]bool{}
		memberPreviews := make([]AutoPoolMemberPreview, 0, len(cands))
		for _, c := range cands {
			if c.SourceKind == SourceKindSite {
				siteCount++
			} else {
				oauthCount++
			}
			siteMaps := mappingsBySite[strings.ToLower(c.LinkedSiteID)]
			st, hasSite := siteByID[strings.ToLower(c.LinkedSiteID)]
			plainSite := c.SourceKind == SourceKindSite || (hasSite && isPlainRelaySite(st))
			memberHasMappings := false
			for _, mp := range siteMaps {
				name := strings.TrimSpace(mp.RemoteModelName)
				if name == "" {
					continue
				}
				if plainSite && !modelMatchesPoolVendor(resolver, vk, name) {
					continue
				}
				memberHasMappings = true
				modelSet[name] = true
			}
			if !memberHasMappings {
				unmappedCount++
			}
			sk := c.SourceKind
			if sk == "" {
				sk = SourceKindOAuth
			}
			memberPreviews = append(memberPreviews, AutoPoolMemberPreview{
				AccountID:   c.AccountID,
				DisplayName: c.DisplayName,
				SourceKind:  sk,
				HasMappings: memberHasMappings,
			})
		}

		claimableCount := 0
		conflictCount := 0
		for modelName := range modelSet {
			ex, hasEntry := entryByName[modelName]
			ownedByThis := hasExisting && hasEntry && ex.ManagedByPoolId != nil && strings.EqualFold(*ex.ManagedByPoolId, existingPool.Id)
			if ownedByThis {
				continue
			}
			rules := rulesByEntry[modelName]
			occupied := hasEntry || len(rules) > 0
			if !occupied {
				continue
			}
			if isEntryAutoClaimable(ex, hasEntry, rules, modelName) {
				claimableCount++
			} else {
				conflictCount++
			}
		}

		result.Items = append(result.Items, AutoPoolPreviewItem{
			VendorKey:           vk,
			VendorLabel:         vd.Label,
			Action:              action,
			ExistingPoolID:      existingID,
			PoolName:            poolName,
			OAuthCount:          oauthCount,
			SiteCount:           siteCount,
			UnmappedCount:       unmappedCount,
			ModelCount:          len(modelSet),
			ClaimableRouteCount: claimableCount,
			ConflictRouteCount:  conflictCount,
			Members:             memberPreviews,
		})
	}
	return result, nil
}

// AutoGeneratePools 一键根据当前（及自动补齐映射后的）OAuth 账号与普通中转站点生成或增量更新号池。
func (s *SyncService) AutoGeneratePools(ctx context.Context, deviceVendors []VendorDescriptor, req AutoGenerateRequest) (AutoGenerateResult, error) {
	autoImport := true
	if req.AutoImportModels != nil {
		autoImport = *req.AutoImportModels
	}
	claimExisting := true
	if req.ClaimExistingRoutes != nil {
		claimExisting = *req.ClaimExistingRoutes
	}
	priorityMode := NormalizePriorityMode(req.PriorityMode)

	out := AutoGenerateResult{
		Pools: []AutoGeneratePoolItem{},
		Bootstrap: BootstrapReport{
			Warnings: []string{},
		},
	}

	if autoImport && s.Bootstrapper != nil {
		rep, err := s.Bootstrapper.BootstrapMissingMappings(ctx)
		if rep.Warnings == nil {
			rep.Warnings = []string{}
		}
		out.Bootstrap = rep
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			out.Bootstrap.Warnings = append(out.Bootstrap.Warnings, "部分缺失模型自动拉取异常："+err.Error())
		}
	}

	preview, err := s.PreviewAutoPools(ctx, deviceVendors, AutoPoolPreviewOptions{
		AutoImportModels:    false,
		PriorityMode:        priorityMode,
		ClaimExistingRoutes: claimExisting,
	})
	if err != nil {
		return out, err
	}

	var filterSet map[string]bool
	if len(req.VendorKeys) > 0 {
		filterSet = map[string]bool{}
		for _, vk := range req.VendorKeys {
			t := strings.ToLower(strings.TrimSpace(vk))
			if t != "" {
				filterSet[t] = true
			}
		}
	}

	for _, item := range preview.Items {
		if filterSet != nil && !filterSet[strings.ToLower(item.VendorKey)] {
			continue
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		poolItem, err := s.upsertAutoPool(ctx, item, priorityMode, claimExisting)
		if err != nil {
			return out, err
		}
		if poolItem.Action == "created" {
			out.CreatedCount++
		} else {
			out.UpdatedCount++
		}
		out.Pools = append(out.Pools, poolItem)
	}
	return out, nil
}

func (s *SyncService) upsertAutoPool(ctx context.Context, item AutoPoolPreviewItem, priorityMode string, claimExisting bool) (AutoGeneratePoolItem, error) {
	targetPoolID := ""
	if item.ExistingPoolID != nil && strings.TrimSpace(*item.ExistingPoolID) != "" {
		targetPoolID = *item.ExistingPoolID
	} else {
		targetPoolID = newGUID()
	}

	var syncRes SyncResult
	action := "updated"
	finalName := item.PoolName

	err := s.mutate(ctx, targetPoolID, func(tx *sql.Tx) error {
		var pool *domain.AccountPool
		if item.ExistingPoolID != nil && strings.TrimSpace(*item.ExistingPoolID) != "" {
			p, err := findPool(ctx, tx, *item.ExistingPoolID)
			if err == nil {
				pool = p
			}
		}
		if pool == nil {
			// 二次在写事务内按 vendorKey 查全量池防并发重复建池。
			var sameVendor []domain.AccountPool
			if err := storage.QueryAll(ctx, tx, &sameVendor, `VendorKey = ? COLLATE NOCASE ORDER BY CreatedAt ASC`, item.VendorKey); err != nil {
				return err
			}
			for i := range sameVendor {
				if sameVendor[i].PlanType == nil || strings.TrimSpace(*sameVendor[i].PlanType) == "" {
					p := sameVendor[i]
					pool = &p
					break
				}
			}
		}

		now := s.now().UTC()
		if pool == nil {
			action = "created"
			// 事务内分配唯一池名
			var allPools []domain.AccountPool
			if err := storage.QueryAll(ctx, tx, &allPools, `1=1`); err != nil {
				return err
			}
			used := map[string]bool{}
			for _, p := range allPools {
				used[strings.ToLower(strings.TrimSpace(p.Name))] = true
			}
			finalName = allocateAutoPoolName(item.VendorLabel, used)
			created := domain.AccountPool{
				Id:                 targetPoolID,
				Name:               finalName,
				VendorKey:          item.VendorKey,
				PlanType:           nil,
				AutoIncludeMembers: true,
				ExposedModelsJson:  nil,
				CreatedAt:          domain.NewDbTime(now),
				UpdatedAt:          domain.NewDbTime(now),
			}
			if err := storage.Insert(ctx, tx, &created); err != nil {
				return err
			}
			pool = &created
		} else {
			action = "updated"
			targetPoolID = pool.Id
			finalName = pool.Name
			// 手动模式已有池在「一键更新」时也增量追加新发现成员，同时保留原有成员与 Excluded 位。
			if !pool.AutoIncludeMembers {
				if err := s.appendMissingMembersTx(ctx, tx, pool); err != nil {
					return err
				}
			}
		}

		if err := savePoolPriorityModeTx(ctx, tx, pool.Id, priorityMode, now); err != nil {
			return err
		}

		// 先物化成员，再按需安全收编同名未托管直连路由。
		if err := s.materializeMembers(ctx, tx, pool); err != nil {
			return err
		}
		if claimExisting {
			if err := s.claimEligibleEntriesTx(ctx, tx, pool); err != nil {
				return err
			}
		}

		var serr error
		syncRes, serr = s.syncPoolCore(ctx, tx, pool.Id)
		return serr
	})
	if err != nil {
		return AutoGeneratePoolItem{}, err
	}
	return AutoGeneratePoolItem{
		PoolID:      targetPoolID,
		Name:        finalName,
		VendorKey:   item.VendorKey,
		VendorLabel: item.VendorLabel,
		Action:      action,
		OAuthCount:  item.OAuthCount,
		SiteCount:   item.SiteCount,
		Sync:        syncRes,
	}, nil
}

func (s *SyncService) appendMissingMembersTx(ctx context.Context, tx *sql.Tx, pool *domain.AccountPool) error {
	cands, err := s.listVendorAccountsTx(ctx, tx, pool.VendorKey, pool.PlanType)
	if err != nil {
		return err
	}
	var rows []domain.AccountPoolMember
	if err := storage.QueryAll(ctx, tx, &rows, `PoolId = ? COLLATE NOCASE`, pool.Id); err != nil {
		return err
	}
	present := map[string]bool{}
	maxPrio := -1
	for _, r := range rows {
		present[strings.ToLower(r.AccountRefId)] = true
		if r.Priority > maxPrio {
			maxPrio = r.Priority
		}
	}
	nextPrio := maxPrio + 1
	now := domain.NewDbTime(s.now().UTC())
	for _, c := range cands {
		k := strings.ToLower(c.AccountID)
		if present[k] {
			continue
		}
		row := domain.AccountPoolMember{
			Id:           newGUID(),
			PoolId:       pool.Id,
			AccountRefId: c.AccountID,
			LinkedSiteId: c.LinkedSiteID,
			Priority:     nextPrio,
			Excluded:     false,
			AddedAt:      now,
		}
		nextPrio++
		if err := storage.Insert(ctx, tx, &row); err != nil {
			return err
		}
	}
	return nil
}

// claimEligibleEntriesTx 自动安全收编与本池目标暴露模型同名的未托管直连入口及池成员规则。
func (s *SyncService) claimEligibleEntriesTx(ctx context.Context, tx *sql.Tx, pool *domain.AccountPool) error {
	var members []domain.AccountPoolMember
	if err := storage.QueryAll(ctx, tx, &members, `PoolId = ? COLLATE NOCASE AND Excluded = 0`, pool.Id); err != nil {
		return err
	}
	if len(members) == 0 {
		return nil
	}
	siteSet := map[string]bool{}
	for _, m := range members {
		siteSet[strings.ToLower(m.LinkedSiteId)] = true
	}

	sitesByID, err := loadSitesMapTx(ctx, tx)
	if err != nil {
		return err
	}
	var allMappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, tx, &allMappings, `IsEnabled = 1`); err != nil {
		return err
	}
	whitelist := ParseModelsJSON(pool.ExposedModelsJson)
	wlSet := map[string]bool{}
	for _, w := range whitelist {
		wlSet[w] = true
	}
	resolver := s.vendorResolver()

	targetModels := map[string]bool{}
	for _, mp := range allMappings {
		sidKey := strings.ToLower(mp.SiteId)
		if !siteSet[sidKey] {
			continue
		}
		modelName := strings.TrimSpace(mp.RemoteModelName)
		if modelName == "" {
			continue
		}
		if len(wlSet) > 0 {
			if !wlSet[modelName] {
				continue
			}
		} else if st, ok := sitesByID[sidKey]; ok && isPlainRelaySite(st) {
			if !modelMatchesPoolVendor(resolver, pool.VendorKey, modelName) {
				continue
			}
		}
		targetModels[modelName] = true
	}
	if len(targetModels) == 0 {
		return nil
	}

	var allEntries []domain.ProxyRouteEntry
	if err := storage.QueryAll(ctx, tx, &allEntries, `1=1`); err != nil {
		return err
	}
	entryByName := map[string]domain.ProxyRouteEntry{}
	for _, e := range allEntries {
		entryByName[e.EntryName] = e
	}
	var allRules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, tx, &allRules, `1=1`); err != nil {
		return err
	}
	rulesByEntry := map[string][]domain.ProxyRouteRule{}
	for _, r := range allRules {
		rulesByEntry[r.ExternalModelName] = append(rulesByEntry[r.ExternalModelName], r)
	}

	now := domain.NewDbTime(s.now().UTC())
	pid := pool.Id
	for modelName := range targetModels {
		ex, hasEntry := entryByName[modelName]
		if hasEntry && ex.ManagedByPoolId != nil {
			continue
		}
		rules := rulesByEntry[modelName]
		if !hasEntry && len(rules) == 0 {
			continue
		}
		if !isEntryAutoClaimable(ex, hasEntry, rules, modelName) {
			continue
		}
		if hasEntry {
			if _, err := tx.ExecContext(ctx, `UPDATE ProxyRouteEntries SET ManagedByPoolId = ? WHERE Id = ? COLLATE NOCASE`, pool.Id, ex.Id); err != nil {
				return err
			}
		} else {
			ent := domain.ProxyRouteEntry{
				Id:              newGUID(),
				EntryName:       modelName,
				IsDisabled:      false,
				ManagedByPoolId: &pid,
				CreatedAt:       now,
			}
			if err := storage.Insert(ctx, tx, &ent); err != nil {
				return err
			}
		}
		for _, r := range rules {
			if siteSet[strings.ToLower(r.SiteId)] {
				if _, err := tx.ExecContext(ctx,
					`UPDATE ProxyRouteRules SET ManagedByPoolId = ?, ManagedPoolMemberSiteId = ? WHERE Id = ? COLLATE NOCASE`,
					pool.Id, r.SiteId, r.Id,
				); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// isEntryAutoClaimable 检查未托管入口是否可安全收编：入口未被其他池托管，且下属全部规则均为未托管同模型直连站点规则。
func isEntryAutoClaimable(entry domain.ProxyRouteEntry, hasEntry bool, rules []domain.ProxyRouteRule, modelName string) bool {
	if hasEntry && entry.ManagedByPoolId != nil {
		return false
	}
	for _, r := range rules {
		if r.ManagedByPoolId != nil || r.ManagedPoolMemberSiteId != nil {
			return false
		}
		if r.TargetKind != "" && r.TargetKind != "Site" {
			return false
		}
		if r.UpstreamModelName != modelName || r.SiteModelName != modelName {
			return false
		}
	}
	return true
}

func buildOrderedAutoVendors(deviceVendors []VendorDescriptor) []VendorDescriptor {
	seen := map[string]bool{}
	out := make([]VendorDescriptor, 0, 20)
	add := func(vk, label string) {
		k := strings.ToLower(strings.TrimSpace(vk))
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		if strings.TrimSpace(label) == "" {
			label = vk
		}
		out = append(out, VendorDescriptor{VendorKey: k, Label: label})
	}
	deviceLabel := map[string]string{}
	for _, dv := range deviceVendors {
		deviceLabel[strings.ToLower(strings.TrimSpace(dv.VendorKey))] = dv.Label
	}
	// 主流高频厂商排在最前
	add("codex", "Codex")
	add("claude", firstNonEmpty(deviceLabel["claude"], "Claude"))
	add("antigravity", "Antigravity")
	add("kimi", "Kimi")
	add("xai", "xAI")
	add("deepseek", "DeepSeek")
	add("qwen", "阿里巴巴 (Qwen)")
	add("zcode", firstNonEmpty(deviceLabel["zcode"], "智谱 (GLM)"))
	add("minimax-cn", firstNonEmpty(deviceLabel["minimax-cn"], "MiniMax"))
	add("minimax-global", firstNonEmpty(deviceLabel["minimax-global"], "MiniMax Global"))
	for _, dv := range deviceVendors {
		add(dv.VendorKey, dv.Label)
	}
	for _, ev := range extraSiteVendors {
		add(ev.VendorKey, ev.Label)
	}
	return out
}

func allocateAutoPoolName(vendorLabel string, usedLower map[string]bool) string {
	base := strings.TrimSpace(vendorLabel)
	if base == "" {
		base = "自动"
	}
	first := base + " 号池"
	if !usedLower[strings.ToLower(first)] {
		return first
	}
	for i := 2; i < 1000; i++ {
		cand := fmt.Sprintf("%s 号池 (%d)", base, i)
		if !usedLower[strings.ToLower(cand)] {
			return cand
		}
	}
	return first + "-" + newGUID()[:8]
}
