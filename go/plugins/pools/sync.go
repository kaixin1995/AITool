// Package pools 实现生成式账号池同步、后台对账与管理端点（G7.3）。
package pools

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/routegraph"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

// Errors 对齐 .NET 语义错误。
var (
	ErrPoolNotFound   = errors.New("号池不存在")
	ErrSyncRejected   = errors.New("sync_rejected")
	ErrClaimRejected  = errors.New("claim_rejected")
)

type RejectedError struct{ Msg string }

func (e RejectedError) Error() string { return e.Msg }

// CacheInvalidator 元数据缓存失效钩子。
type CacheInvalidator interface {
	InvalidateDeletedRouteEntry(entryName string)
	InvalidateRouteTargets()
	InvalidateModelMetadata()
}

// VendorDescriptor 号池可选择的厂商元信息。
type VendorDescriptor struct {
	VendorKey string
	Label     string
}

// Candidate 厂商下的可选账号/中转站候选。
type Candidate struct {
	AccountID    string `json:"accountId"`
	DisplayName  string `json:"displayName"`
	LinkedSiteID string `json:"linkedSiteId"`
	SourceKind   string `json:"sourceKind,omitempty"`
}

// MemberInput 更新池成员时的单项输入。
type MemberInput struct {
	AccountRefID string `json:"accountRefId"`
	Excluded     bool   `json:"excluded"`
}

// SyncResult 单次同步结果摘要。
type SyncResult struct {
	PoolID        string   `json:"poolId"`
	Name          string   `json:"name"`
	MemberCount   int      `json:"memberCount"`
	ModelCount    int      `json:"modelCount"`
	RuleCount     int      `json:"ruleCount"`
	SkippedModels []string `json:"skippedModels"`
}

// SyncService 生成式号池同步引擎（全量复用 ProxyRouteEntries / ProxyRouteRules）。
type SyncService struct {
	Writer         *sql.DB
	Reader         *sql.DB
	Cache          CacheInvalidator
	Logger         *slog.Logger
	Now            func() time.Time
	VendorResolver VendorResolver
	Bootstrapper   ModelBootstrapper

	gate sync.Mutex
}

func (s *SyncService) vendorResolver() VendorResolver {
	if s != nil && s.VendorResolver != nil {
		return s.VendorResolver
	}
	return defaultVendorResolver()
}

// NewSyncService 构造号池同步服务。
func NewSyncService(writer, reader *sql.DB, cache CacheInvalidator, logger *slog.Logger) *SyncService {
	if logger == nil {
		logger = slog.Default()
	}
	return &SyncService{Writer: writer, Reader: reader, Cache: cache, Logger: logger, Now: time.Now}
}

func (s *SyncService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// SyncPool 同步单个池（自动物化成员 + 生成路由规则 + 碰撞保护）。
func (s *SyncService) SyncPool(ctx context.Context, poolID string) (SyncResult, error) {
	var res SyncResult
	err := s.mutate(ctx, poolID, func(tx *sql.Tx) error {
		var serr error
		res, serr = s.syncPoolCore(ctx, tx, poolID)
		return serr
	})
	return res, err
}

// CreatePool 创建号池并同步首轮成员与路由。
func (s *SyncService) CreatePool(ctx context.Context, pool *domain.AccountPool, memberIDs []string) (SyncResult, error) {
	if pool.Id == "" {
		pool.Id = newGUID()
	}
	now := domain.NewDbTime(s.now().UTC())
	if pool.CreatedAt.IsZero() {
		pool.CreatedAt = now
	}
	if pool.UpdatedAt.IsZero() {
		pool.UpdatedAt = now
	}
	var res SyncResult
	err := s.mutate(ctx, pool.Id, func(tx *sql.Tx) error {
		cnt, err := storage.Count(ctx, tx, domain.AccountPool{}, `Name = ?`, pool.Name)
		if err != nil {
			return err
		}
		if cnt > 0 {
			return RejectedError{fmt.Sprintf("池名「%s」已被使用", pool.Name)}
		}
		if err := storage.Insert(ctx, tx, pool); err != nil {
			return err
		}
		if !pool.AutoIncludeMembers && len(memberIDs) > 0 {
			inputs := make([]MemberInput, 0, len(memberIDs))
			for _, id := range memberIDs {
				inputs = append(inputs, MemberInput{AccountRefID: id})
			}
			if err := s.replaceMemberRows(ctx, tx, pool, inputs); err != nil {
				return err
			}
		}
		var serr error
		res, serr = s.syncPoolCore(ctx, tx, pool.Id)
		return serr
	})
	return res, err
}

// ReplaceMembers 整体替换池成员并重同步。
func (s *SyncService) ReplaceMembers(ctx context.Context, poolID string, members []MemberInput) (SyncResult, error) {
	var res SyncResult
	err := s.mutate(ctx, poolID, func(tx *sql.Tx) error {
		pool, err := findPool(ctx, tx, poolID)
		if err != nil {
			return err
		}
		if err := s.replaceMemberRows(ctx, tx, pool, members); err != nil {
			return err
		}
		res, err = s.syncPoolCore(ctx, tx, poolID)
		return err
	})
	return res, err
}

// UpdateModels 更新池托管模型白名单并重同步。
func (s *SyncService) UpdateModels(ctx context.Context, poolID string, exposedModelsJSON *string) (SyncResult, error) {
	var res SyncResult
	err := s.mutate(ctx, poolID, func(tx *sql.Tx) error {
		pool, err := findPool(ctx, tx, poolID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE AccountPools SET ExposedModelsJson=? WHERE Id=? COLLATE NOCASE`, exposedModelsJSON, pool.Id); err != nil {
			return err
		}
		res, err = s.syncPoolCore(ctx, tx, pool.Id)
		return err
	})
	return res, err
}

// ClaimLegacyEntry 管理员确认后认领旧入口及其同模型直连规则。
func (s *SyncService) ClaimLegacyEntry(ctx context.Context, poolID, entryID string, observedRuleIDs, claimRuleIDs []string) error {
	return s.mutate(ctx, poolID, func(tx *sql.Tx) error {
		pool, err := findPool(ctx, tx, poolID)
		if err != nil {
			return err
		}
		var entry domain.ProxyRouteEntry
		found, err := storage.QueryFirst(ctx, tx, &entry, `Id = ? COLLATE NOCASE`, entryID)
		if err != nil {
			return err
		}
		if !found || entry.ManagedByPoolId != nil {
			return RejectedError{"入口不存在或已被号池托管，请重新检查"}
		}
		var rules []domain.ProxyRouteRule
		if err := storage.QueryAll(ctx, tx, &rules, `ExternalModelName = ?`, entry.EntryName); err != nil {
			return err
		}
		obsSet := toLowerGuidSet(observedRuleIDs)
		selSet := toLowerGuidSet(claimRuleIDs)
		if len(obsSet) != len(observedRuleIDs) || len(selSet) != len(claimRuleIDs) || len(selSet) == 0 {
			return RejectedError{"规则快照已变化或选择无效，请重新检查"}
		}
		ruleSet := map[string]domain.ProxyRouteRule{}
		for _, r := range rules {
			ruleSet[strings.ToLower(r.Id)] = r
		}
		if len(obsSet) != len(ruleSet) {
			return RejectedError{"规则快照已变化或选择无效，请重新检查"}
		}
		for k := range obsSet {
			if _, exists := ruleSet[k]; !exists {
				return RejectedError{"规则快照已变化或选择无效，请重新检查"}
			}
		}
		for k := range selSet {
			if !obsSet[k] {
				return RejectedError{"规则快照已变化或选择无效，请重新检查"}
			}
			r := ruleSet[k]
			if r.ManagedByPoolId != nil || r.ManagedPoolMemberSiteId != nil ||
				(r.TargetKind != "" && r.TargetKind != "Site") ||
				r.UpstreamModelName != entry.EntryName || r.SiteModelName != entry.EntryName {
				return RejectedError{"只能认领未托管的同模型直连规则"}
			}
		}
		for _, r := range rules {
			if r.ManagedByPoolId != nil {
				return RejectedError{"入口下有其他托管规则，不能认领"}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ProxyRouteEntries SET ManagedByPoolId=? WHERE Id=? COLLATE NOCASE`, pool.Id, entry.Id); err != nil {
			return err
		}
		for k := range selSet {
			r := ruleSet[k]
			if _, err := tx.ExecContext(ctx,
				`UPDATE ProxyRouteRules SET ManagedByPoolId=?, ManagedPoolMemberSiteId=? WHERE Id=? COLLATE NOCASE`,
				pool.Id, r.SiteId, r.Id,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// SyncAll 同步全部号池；任一池失败汇总报错。
func (s *SyncService) SyncAll(ctx context.Context) ([]SyncResult, error) {
	var all []domain.AccountPool
	if err := storage.QueryAll(ctx, s.Reader, &all, `1=1`); err != nil {
		return nil, err
	}
	results := make([]SyncResult, 0, len(all))
	var failed []string
	for _, p := range all {
		res, err := s.SyncPool(ctx, p.Id)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			failed = append(failed, p.Id)
			s.Logger.Warn("Account pool sync failed", "poolId", p.Id, "error", err)
			continue
		}
		results = append(results, res)
	}
	if len(failed) > 0 {
		return nil, RejectedError{fmt.Sprintf("号池同步失败（后台将继续重试）：%s", strings.Join(failed, ", "))}
	}
	return results, nil
}

// DeletePool 删除号池及该池生成的托管规则；仍含其余规则的入口释放回手工入口。
func (s *SyncService) DeletePool(ctx context.Context, poolID string) error {
	return s.mutate(ctx, poolID, func(tx *sql.Tx) error {
		pool, err := findPool(ctx, tx, poolID)
		if err != nil {
			return err
		}
		var ownedEntries []domain.ProxyRouteEntry
		if err := storage.QueryAll(ctx, tx, &ownedEntries, `ManagedByPoolId = ? COLLATE NOCASE`, pool.Id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM AccountPoolMembers WHERE PoolId=? COLLATE NOCASE`, pool.Id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM AccountPools WHERE Id=? COLLATE NOCASE`, pool.Id); err != nil {
			return err
		}
		_ = deletePoolPriorityModeTx(ctx, tx, pool.Id, s.now())
		if _, err := tx.ExecContext(ctx, `DELETE FROM ProxyRouteRules WHERE ManagedByPoolId=? COLLATE NOCASE`, pool.Id); err != nil {
			return err
		}
		for _, entry := range ownedEntries {
			cnt, err := storage.Count(ctx, tx, domain.ProxyRouteRule{}, `ExternalModelName = ?`, entry.EntryName)
			if err != nil {
				return err
			}
			if cnt > 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE ProxyRouteEntries SET ManagedByPoolId=NULL WHERE Id=? COLLATE NOCASE`, entry.Id); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `DELETE FROM ProxyRouteEntries WHERE Id=? COLLATE NOCASE`, entry.Id); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *SyncService) mutate(ctx context.Context, poolID string, fn func(tx *sql.Tx) error) error {
	s.gate.Lock()
	defer s.gate.Unlock()

	releaseGraph, err := routegraph.Acquire(ctx)
	if err != nil {
		return err
	}
	defer releaseGraph()

	conn, err := s.Writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if _, err := tx.ExecContext(ctx, `UPDATE AccountPools SET Id=Id WHERE 0`); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var beforeEntries []domain.ProxyRouteEntry
	_ = storage.QueryAll(ctx, tx, &beforeEntries, `ManagedByPoolId = ? COLLATE NOCASE`, poolID)
	var beforeRules []domain.ProxyRouteRule
	_ = storage.QueryAll(ctx, tx, &beforeRules, `ManagedByPoolId = ? COLLATE NOCASE`, poolID)

	if err := fn(tx); err != nil {
		return classifyContention(err)
	}

	var remainingEntries []domain.ProxyRouteEntry
	_ = storage.QueryAll(ctx, tx, &remainingEntries, `ManagedByPoolId = ? COLLATE NOCASE`, poolID)
	remEntrySet := map[string]bool{}
	for _, e := range remainingEntries {
		remEntrySet[strings.ToLower(e.Id)] = true
	}
	var remainingRules []domain.ProxyRouteRule
	_ = storage.QueryAll(ctx, tx, &remainingRules, `ManagedByPoolId = ? COLLATE NOCASE`, poolID)
	remRuleSet := map[string]bool{}
	for _, r := range remainingRules {
		remRuleSet[strings.ToLower(r.Id)] = true
	}

	destructive := map[string]bool{}
	for _, e := range beforeEntries {
		if !remEntrySet[strings.ToLower(e.Id)] {
			destructive[e.EntryName] = true
		}
	}
	for _, r := range beforeRules {
		if !remRuleSet[strings.ToLower(r.Id)] {
			destructive[r.ExternalModelName] = true
		}
	}

	if err := tx.Commit(); err != nil {
		return classifyContention(err)
	}
	committed = true

	if s.Cache != nil {
		for name := range destructive {
			s.Cache.InvalidateDeletedRouteEntry(name)
		}
		s.Cache.InvalidateRouteTargets()
		s.Cache.InvalidateModelMetadata()
	}
	return nil
}

func (s *SyncService) replaceMemberRows(ctx context.Context, tx *sql.Tx, pool *domain.AccountPool, members []MemberInput) error {
	cands, err := s.listVendorAccountsTx(ctx, tx, pool.VendorKey, pool.PlanType)
	if err != nil {
		return err
	}
	byID := make(map[string]Candidate, len(cands))
	for _, c := range cands {
		byID[strings.ToLower(c.AccountID)] = c
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM AccountPoolMembers WHERE PoolId=? COLLATE NOCASE`, pool.Id); err != nil {
		return err
	}
	now := domain.NewDbTime(s.now().UTC())
	seen := map[string]bool{}
	priority := 0
	for _, m := range members {
		k := strings.ToLower(strings.TrimSpace(m.AccountRefID))
		cand, exists := byID[k]
		if !exists || seen[k] {
			continue
		}
		seen[k] = true
		row := domain.AccountPoolMember{
			Id:           newGUID(),
			PoolId:       pool.Id,
			AccountRefId: cand.AccountID,
			LinkedSiteId: cand.LinkedSiteID,
			Priority:     priority,
			Excluded:     m.Excluded,
			AddedAt:      now,
		}
		priority++
		if err := storage.Insert(ctx, tx, &row); err != nil {
			return err
		}
	}
	return nil
}

func (s *SyncService) syncPoolCore(ctx context.Context, tx *sql.Tx, poolID string) (SyncResult, error) {
	pool, err := findPool(ctx, tx, poolID)
	if err != nil {
		return SyncResult{}, err
	}
	if err := s.materializeMembers(ctx, tx, pool); err != nil {
		return SyncResult{}, err
	}
	var allMembers []domain.AccountPoolMember
	if err := storage.QueryAll(ctx, tx, &allMembers, `PoolId = ? COLLATE NOCASE AND Excluded = 0 ORDER BY Priority ASC, AddedAt ASC`, pool.Id); err != nil {
		return SyncResult{}, err
	}
	members := allMembers

	siteSet := map[string]bool{}
	var siteIDs []string
	for _, m := range members {
		k := strings.ToLower(m.LinkedSiteId)
		if !siteSet[k] {
			siteSet[k] = true
			siteIDs = append(siteIDs, m.LinkedSiteId)
		}
	}

	sitesByID, err := loadSitesMapTx(ctx, tx)
	if err != nil {
		return SyncResult{}, err
	}
	resolver := s.vendorResolver()
	priorityMode := loadPoolPriorityMode(ctx, tx, pool.Id)

	hasOAuthMember := false
	hasRelayMember := false
	isRelaySiteID := func(siteID string) bool {
		st, ok := sitesByID[strings.ToLower(siteID)]
		return ok && isPlainRelaySite(st)
	}
	for _, m := range members {
		if isRelaySiteID(m.LinkedSiteId) {
			hasRelayMember = true
		} else {
			hasOAuthMember = true
		}
	}
	memberTierOf := func(siteID string) int {
		if !(hasOAuthMember && hasRelayMember) || priorityMode == PriorityEqual {
			return 0
		}
		isRelay := isRelaySiteID(siteID)
		if priorityMode == PrioritySiteFirst {
			if isRelay {
				return 0
			}
			return 1
		}
		if isRelay {
			return 1
		}
		return 0
	}

	mappingsBySite := map[string][]domain.SiteModelMapping{}
	if len(siteIDs) > 0 {
		var allMappings []domain.SiteModelMapping
		if err := storage.QueryAll(ctx, tx, &allMappings, `IsEnabled = 1`); err != nil {
			return SyncResult{}, err
		}
		for _, mp := range allMappings {
			if siteSet[strings.ToLower(mp.SiteId)] {
				mappingsBySite[strings.ToLower(mp.SiteId)] = append(mappingsBySite[strings.ToLower(mp.SiteId)], mp)
			}
		}
	}

	wl := ParseModelsJSON(pool.ExposedModelsJson)
	var exposedModels []string
	seenModels := map[string]bool{}
	for _, sid := range siteIDs {
		relaySite := isRelaySiteID(sid)
		for _, mp := range mappingsBySite[strings.ToLower(sid)] {
			name := strings.TrimSpace(mp.RemoteModelName)
			if name == "" || seenModels[name] {
				continue
			}
			if len(wl) == 0 && relaySite && !modelMatchesPoolVendor(resolver, pool.VendorKey, name) {
				continue
			}
			seenModels[name] = true
			exposedModels = append(exposedModels, name)
		}
	}
	if len(wl) > 0 {
		wanted := map[string]bool{}
		for _, m := range wl {
			wanted[m] = true
		}
		filtered := exposedModels[:0]
		for _, m := range exposedModels {
			if wanted[m] {
				filtered = append(filtered, m)
			}
		}
		exposedModels = filtered
	}

	var allEntries []domain.ProxyRouteEntry
	if err := storage.QueryAll(ctx, tx, &allEntries, `1=1`); err != nil {
		return SyncResult{}, err
	}
	entryByName := map[string]domain.ProxyRouteEntry{}
	var poolOwnedEntries []domain.ProxyRouteEntry
	poolOwnedNames := map[string]bool{}
	for _, e := range allEntries {
		entryByName[e.EntryName] = e
		if e.ManagedByPoolId != nil && strings.EqualFold(*e.ManagedByPoolId, pool.Id) {
			poolOwnedEntries = append(poolOwnedEntries, e)
			poolOwnedNames[e.EntryName] = true
		}
	}

	var allRules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, tx, &allRules, `1=1`); err != nil {
		return SyncResult{}, err
	}
	rulesByEntry := map[string][]domain.ProxyRouteRule{}
	for _, r := range allRules {
		rulesByEntry[r.ExternalModelName] = append(rulesByEntry[r.ExternalModelName], r)
	}

	var skippedModels, keptModels []string
	keptSet := map[string]bool{}
	for _, modelName := range exposedModels {
		ex, hasEntry := entryByName[modelName]
		ownedByThis := hasEntry && ex.ManagedByPoolId != nil && strings.EqualFold(*ex.ManagedByPoolId, pool.Id)
		occupied := !ownedByThis && (len(rulesByEntry[modelName]) > 0 || hasEntry)
		if occupied {
			skippedModels = append(skippedModels, modelName)
		} else {
			keptModels = append(keptModels, modelName)
			keptSet[modelName] = true
		}
	}

	var staleEntries []domain.ProxyRouteEntry
	for _, oe := range poolOwnedEntries {
		if !keptSet[oe.EntryName] {
			staleEntries = append(staleEntries, oe)
		}
	}

	cands, err := s.listVendorAccountsTx(ctx, tx, pool.VendorKey, pool.PlanType)
	if err != nil {
		return SyncResult{}, err
	}
	accountNames := map[string]string{}
	for _, c := range cands {
		accountNames[strings.ToLower(c.AccountID)] = c.DisplayName
	}

	type ruleModelPrioUpdate struct {
		ruleID        string
		modelPriority int
	}
	var newRules []domain.ProxyRouteRule
	var obsoleteRuleIDs []string
	var prioUpdates []ruleModelPrioUpdate
	ruleCount := 0

	for _, modelName := range keptModels {
		var eligible []domain.AccountPoolMember
		eligibleSites := map[string]bool{}
		for _, m := range members {
			hasModel := false
			for _, mp := range mappingsBySite[strings.ToLower(m.LinkedSiteId)] {
				if mp.RemoteModelName == modelName {
					hasModel = true
					break
				}
			}
			if hasModel {
				eligible = append(eligible, m)
				eligibleSites[strings.ToLower(m.LinkedSiteId)] = true
			}
		}

		var existing []domain.ProxyRouteRule
		if poolOwnedNames[modelName] {
			existing = rulesByEntry[modelName]
		}
		var retained []domain.ProxyRouteRule
		for _, r := range existing {
			ownedByPool := r.ManagedByPoolId != nil && strings.EqualFold(*r.ManagedByPoolId, pool.Id)
			keep := !ownedByPool || (r.ManagedPoolMemberSiteId != nil && eligibleSites[strings.ToLower(*r.ManagedPoolMemberSiteId)])
			if keep {
				retained = append(retained, r)
			} else {
				obsoleteRuleIDs = append(obsoleteRuleIDs, r.Id)
			}
		}

		existingSites := map[string]bool{}
		maxPrio, minUnmanagedModelPrio, maxUnmanagedModelPrio, maxInstPrio := -1, 0, -1, -1
		hasUnmanagedModelRule := false
		hasUnmanagedRule := false
		for _, r := range retained {
			if r.Priority > maxPrio {
				maxPrio = r.Priority
			}
			ownedByPool := r.ManagedByPoolId != nil && strings.EqualFold(*r.ManagedByPoolId, pool.Id)
			if !ownedByPool {
				hasUnmanagedRule = true
				if r.ModelPriority > maxUnmanagedModelPrio {
					maxUnmanagedModelPrio = r.ModelPriority
				}
				if r.UpstreamModelName == modelName {
					if !hasUnmanagedModelRule || r.ModelPriority < minUnmanagedModelPrio {
						minUnmanagedModelPrio = r.ModelPriority
					}
					hasUnmanagedModelRule = true
				}
			}
			if r.UpstreamModelName == modelName && r.InstancePriority > maxInstPrio {
				maxInstPrio = r.InstancePriority
			}
			if ownedByPool && r.ManagedPoolMemberSiteId != nil {
				existingSites[strings.ToLower(*r.ManagedPoolMemberSiteId)] = true
			}
			if r.ManagedByPoolId == nil && (r.TargetKind == "" || r.TargetKind == "Site") && r.UpstreamModelName == modelName && r.SiteModelName == modelName {
				existingSites[strings.ToLower(r.SiteId)] = true
			}
		}
		nextPriority := maxPrio + 1
		if len(retained) == 0 {
			nextPriority = 0
		}
		baseModelPriority := 0
		if hasUnmanagedModelRule {
			baseModelPriority = minUnmanagedModelPrio
		} else if hasUnmanagedRule {
			baseModelPriority = maxUnmanagedModelPrio + 1
		}
		nextInstPriority := maxInstPrio + 1
		if len(retained) == 0 {
			nextInstPriority = 0
		}

		// 校准已有托管规则的 ModelPriority（匹配当前混合梯队策略）。
		for _, r := range retained {
			ownedByPool := r.ManagedByPoolId != nil && strings.EqualFold(*r.ManagedByPoolId, pool.Id)
			if !ownedByPool {
				continue
			}
			wantMP := baseModelPriority + memberTierOf(r.SiteId)
			if r.ModelPriority != wantMP {
				prioUpdates = append(prioUpdates, ruleModelPrioUpdate{ruleID: r.Id, modelPriority: wantMP})
			}
		}

		var toAdd []domain.AccountPoolMember
		for _, m := range eligible {
			if !existingSites[strings.ToLower(m.LinkedSiteId)] {
				toAdd = append(toAdd, m)
			}
		}
		sort.Slice(toAdd, func(i, j int) bool {
			ti, tj := memberTierOf(toAdd[i].LinkedSiteId), memberTierOf(toAdd[j].LinkedSiteId)
			if ti != tj {
				return ti < tj
			}
			ni := accountNames[strings.ToLower(toAdd[i].AccountRefId)]
			nj := accountNames[strings.ToLower(toAdd[j].AccountRefId)]
			if !strings.EqualFold(ni, nj) {
				return strings.ToLower(ni) < strings.ToLower(nj)
			}
			if ni != nj {
				return ni < nj
			}
			return toAdd[i].AccountRefId < toAdd[j].AccountRefId
		})

		pid := pool.Id
		for _, m := range toAdd {
			msite := m.LinkedSiteId
			newRules = append(newRules, domain.ProxyRouteRule{
				Id:                      newGUID(),
				ExternalModelName:       modelName,
				UpstreamModelName:       modelName,
				TargetKind:              "Site",
				ManagedByPoolId:         &pid,
				ManagedPoolMemberSiteId: &msite,
				SiteId:                  m.LinkedSiteId,
				SiteModelName:           modelName,
				Priority:                nextPriority,
				ModelPriority:           baseModelPriority + memberTierOf(m.LinkedSiteId),
				InstancePriority:        nextInstPriority,
				IsEnabled:               true,
				AvailabilityMode:        "AllDay",
				TimeRangesJson:          "[]",
			})
			nextPriority++
			nextInstPriority++
		}
		ruleCount += len(retained) + len(toAdd)
	}

	for _, stale := range staleEntries {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ProxyRouteRules WHERE ExternalModelName=? AND ManagedByPoolId=? COLLATE NOCASE`, stale.EntryName, pool.Id); err != nil {
			return SyncResult{}, err
		}
		hasOther := false
		for _, r := range rulesByEntry[stale.EntryName] {
			if r.ManagedByPoolId == nil || !strings.EqualFold(*r.ManagedByPoolId, pool.Id) {
				hasOther = true
				break
			}
		}
		if hasOther {
			if _, err := tx.ExecContext(ctx, `UPDATE ProxyRouteEntries SET ManagedByPoolId=NULL WHERE Id=? COLLATE NOCASE`, stale.Id); err != nil {
				return SyncResult{}, err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM ProxyRouteEntries WHERE Id=? COLLATE NOCASE`, stale.Id); err != nil {
				return SyncResult{}, err
			}
		}
	}

	for _, rid := range obsoleteRuleIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ProxyRouteRules WHERE Id=? COLLATE NOCASE`, rid); err != nil {
			return SyncResult{}, err
		}
	}
	for _, up := range prioUpdates {
		if _, err := tx.ExecContext(ctx, `UPDATE ProxyRouteRules SET ModelPriority=? WHERE Id=? COLLATE NOCASE`, up.modelPriority, up.ruleID); err != nil {
			return SyncResult{}, err
		}
	}
	now := domain.NewDbTime(s.now().UTC())
	pid := pool.Id
	for _, modelName := range keptModels {
		if _, exists := entryByName[modelName]; !exists {
			ent := domain.ProxyRouteEntry{
				Id:              newGUID(),
				EntryName:       modelName,
				IsDisabled:      false,
				ManagedByPoolId: &pid,
				CreatedAt:       now,
			}
			if err := storage.Insert(ctx, tx, &ent); err != nil {
				return SyncResult{}, err
			}
		}
	}
	for i := range newRules {
		if err := storage.Insert(ctx, tx, &newRules[i]); err != nil {
			return SyncResult{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE AccountPools SET UpdatedAt=? WHERE Id=? COLLATE NOCASE`, domain.FormatDbTime(s.now().UTC()), pool.Id); err != nil {
		return SyncResult{}, err
	}
	if skippedModels == nil {
		skippedModels = []string{}
	}
	return SyncResult{
		PoolID:        pool.Id,
		Name:          pool.Name,
		MemberCount:   len(members),
		ModelCount:    len(keptModels),
		RuleCount:     ruleCount,
		SkippedModels: skippedModels,
	}, nil
}

func (s *SyncService) materializeMembers(ctx context.Context, tx *sql.Tx, pool *domain.AccountPool) error {
	cands, err := s.listVendorAccountsTx(ctx, tx, pool.VendorKey, pool.PlanType)
	if err != nil {
		return err
	}
	byAcc := make(map[string]Candidate, len(cands))
	for _, c := range cands {
		byAcc[strings.ToLower(c.AccountID)] = c
	}

	var rows []domain.AccountPoolMember
	if err := storage.QueryAll(ctx, tx, &rows, `PoolId = ? COLLATE NOCASE`, pool.Id); err != nil {
		return err
	}
	var alive []domain.AccountPoolMember
	for _, r := range rows {
		k := strings.ToLower(r.AccountRefId)
		cand, exists := byAcc[k]
		if !exists {
			if _, err := tx.ExecContext(ctx, `DELETE FROM AccountPoolMembers WHERE Id=? COLLATE NOCASE`, r.Id); err != nil {
				return err
			}
			continue
		}
		if !strings.EqualFold(r.LinkedSiteId, cand.LinkedSiteID) {
			if _, err := tx.ExecContext(ctx, `UPDATE AccountPoolMembers SET LinkedSiteId=? WHERE Id=? COLLATE NOCASE`, cand.LinkedSiteID, r.Id); err != nil {
				return err
			}
			r.LinkedSiteId = cand.LinkedSiteID
		}
		alive = append(alive, r)
	}

	if !pool.AutoIncludeMembers {
		return nil
	}
	present := map[string]bool{}
	maxPrio := -1
	for _, r := range alive {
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

// ListVendorAccounts 列出指定厂商（+套餐）下的候选账号与匹配的中转站点。
func (s *SyncService) ListVendorAccounts(ctx context.Context, vendorKey string, planType *string) ([]Candidate, error) {
	return s.listVendorAccountsTx(ctx, s.Reader, vendorKey, planType)
}

func (s *SyncService) listVendorAccountsTx(ctx context.Context, q storage.DBTX, vendorKey string, planType *string) ([]Candidate, error) {
	return listVendorAccountsDB(ctx, q, vendorKey, planType, s.vendorResolver(), false)
}

func loadSitesMapTx(ctx context.Context, q storage.DBTX) (map[string]domain.Site, error) {
	var sites []domain.Site
	if err := storage.QueryAll(ctx, q, &sites, `1=1`); err != nil {
		return nil, err
	}
	out := make(map[string]domain.Site, len(sites))
	for _, st := range sites {
		out[strings.ToLower(st.Id)] = st
	}
	return out, nil
}

func listVendorAccountsDB(ctx context.Context, q storage.DBTX, vendorKey string, planType *string, resolve VendorResolver, preferMiniMaxGlobal bool) ([]Candidate, error) {
	key := strings.ToLower(strings.TrimSpace(vendorKey))
	ptFilter := ""
	if planType != nil {
		ptFilter = strings.TrimSpace(*planType)
	}
	var out []Candidate
	switch key {
	case "codex":
		var list []domain.CodexAccount
		if err := storage.QueryAll(ctx, q, &list, `1=1`); err != nil {
			return nil, err
		}
		for _, a := range list {
			if planType != nil && ptFilter != "" {
				if a.PlanType == nil || !strings.EqualFold(*a.PlanType, ptFilter) {
					continue
				}
			}
			out = append(out, Candidate{AccountID: a.Id, DisplayName: a.DisplayName, LinkedSiteID: a.LinkedSiteId, SourceKind: SourceKindOAuth})
		}
	case "antigravity":
		var list []domain.GoogleAccount
		if err := storage.QueryAll(ctx, q, &list, `1=1`); err != nil {
			return nil, err
		}
		for _, a := range list {
			out = append(out, Candidate{AccountID: a.Id, DisplayName: a.DisplayName, LinkedSiteID: a.LinkedSiteId, SourceKind: SourceKindOAuth})
		}
	case "kimi":
		var list []domain.KimiAccount
		if err := storage.QueryAll(ctx, q, &list, `IsDeleted = 0`); err != nil {
			return nil, err
		}
		for _, a := range list {
			dn := firstNonEmpty(a.DisplayName, ptrDeref(a.Email), a.Id)
			out = append(out, Candidate{AccountID: a.Id, DisplayName: dn, LinkedSiteID: a.LinkedSiteId, SourceKind: SourceKindOAuth})
		}
	case "xai":
		var list []domain.XaiAccount
		if err := storage.QueryAll(ctx, q, &list, `IsDeleted = 0`); err != nil {
			return nil, err
		}
		for _, a := range list {
			dn := firstNonEmpty(a.DisplayName, ptrDeref(a.Email), a.Id)
			out = append(out, Candidate{AccountID: a.Id, DisplayName: dn, LinkedSiteID: a.LinkedSiteId, SourceKind: SourceKindOAuth})
		}
	default:
		if _, isExtra := extraSiteVendorLabels[key]; !isExtra {
			var list []domain.DeviceOAuthAccount
			if err := storage.QueryAll(ctx, q, &list, `IsDeleted = 0 AND VendorKey = ? COLLATE NOCASE`, key); err != nil {
				return nil, err
			}
			for _, a := range list {
				out = append(out, Candidate{AccountID: a.Id, DisplayName: a.DisplayName, LinkedSiteID: a.LinkedSiteId, SourceKind: SourceKindOAuth})
			}
		}
	}

	// 当未按 OAuth 套餐细分过滤时，纳入持有匹配该厂商模型映射的已启用普通中转站点。
	if ptFilter == "" {
		relayCands, err := listMatchingRelaySitesDB(ctx, q, key, resolve, preferMiniMaxGlobal)
		if err != nil {
			return nil, err
		}
		out = append(out, relayCands...)
	}
	return out, nil
}

func listMatchingRelaySitesDB(ctx context.Context, q storage.DBTX, vendorKey string, resolve VendorResolver, _ bool) ([]Candidate, error) {
	var sites []domain.Site
	if err := storage.QueryAll(ctx, q, &sites, `IsEnabled = 1 AND (ManagedSource IS NULL OR TRIM(ManagedSource) = '') ORDER BY Name ASC`); err != nil {
		return nil, err
	}
	if len(sites) == 0 {
		return nil, nil
	}
	relayByID := make(map[string]domain.Site, len(sites))
	for _, st := range sites {
		relayByID[strings.ToLower(st.Id)] = st
	}
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, q, &mappings, `IsEnabled = 1`); err != nil {
		return nil, err
	}
	matched := map[string]bool{}
	for _, mp := range mappings {
		sk := strings.ToLower(mp.SiteId)
		if _, isRelay := relayByID[sk]; !isRelay || matched[sk] {
			continue
		}
		if modelMatchesPoolVendor(resolve, vendorKey, mp.RemoteModelName) {
			matched[sk] = true
		}
	}
	var out []Candidate
	for _, st := range sites {
		if matched[strings.ToLower(st.Id)] {
			out = append(out, Candidate{
				AccountID:    st.Id,
				DisplayName:  formatRelaySiteDisplayName(st.Name),
				LinkedSiteID: st.Id,
				SourceKind:   SourceKindSite,
			})
		}
	}
	return out, nil
}

func findPool(ctx context.Context, q storage.DBTX, poolID string) (*domain.AccountPool, error) {
	var p domain.AccountPool
	found, err := storage.QueryFirst(ctx, q, &p, `Id = ? COLLATE NOCASE`, poolID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrPoolNotFound
	}
	return &p, nil
}

// ParseModelsJSON 解析白名单 JSON；空/非法返回 nil（不限）。
func ParseModelsJSON(raw *string) []string {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	var list []string
	if err := json.Unmarshal([]byte(*raw), &list); err != nil || len(list) == 0 {
		return nil
	}
	return list
}

func classifyContention(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "database is locked") || strings.Contains(msg, "unique constraint failed") {
		return RejectedError{"号池操作与其他数据库写入冲突，请重试"}
	}
	return err
}

func toLowerGuidSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, s := range items {
		trimmed := strings.ToLower(strings.TrimSpace(s))
		if trimmed != "" {
			out[trimmed] = true
		}
	}
	return out
}

func ptrDeref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func newGUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
