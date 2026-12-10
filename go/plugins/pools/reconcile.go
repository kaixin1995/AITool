package pools

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const reconcileInterval = 5 * time.Second

// ReconciliationStatus 号池后台对账的最近错误观测视图。
type ReconciliationStatus struct {
	ScanFailure  *string           `json:"scanFailure"`
	PoolFailures map[string]string `json:"poolFailures"`
}

// ReconciliationService 每 5 秒按提交态指纹对账号池并修复未同步变更。
type ReconciliationService struct {
	Sync   *SyncService
	Logger *slog.Logger

	mu          sync.Mutex
	completed   map[string]string
	failures    map[string]string
	scanFailure *string
}

// NewReconciliationService 构造对账服务。
func NewReconciliationService(s *SyncService, logger *slog.Logger) *ReconciliationService {
	if logger == nil {
		logger = slog.Default()
	}
	return &ReconciliationService{
		Sync:      s,
		Logger:    logger,
		completed: map[string]string{},
		failures:  map[string]string{},
	}
}

// GetStatus 返回未解决的对账失败信息。
func (r *ReconciliationService) GetStatus() ReconciliationStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make(map[string]string, len(r.failures))
	for k, v := range r.failures {
		cp[k] = v
	}
	var sf *string
	if r.scanFailure != nil {
		s := *r.scanFailure
		sf = &s
	}
	return ReconciliationStatus{ScanFailure: sf, PoolFailures: cp}
}

// RunOnce 执行单轮全量签名检查并对变化/上次失败的池调用 SyncPool。
func (r *ReconciliationService) RunOnce(ctx context.Context) error {
	var pools []domain.AccountPool
	if err := storage.QueryAll(ctx, r.Sync.Reader, &pools, `1=1`); err != nil {
		msg := err.Error()
		r.mu.Lock()
		r.scanFailure = &msg
		r.mu.Unlock()
		r.Logger.Error("Account pool reconciliation scan failed", "error", err)
		return err
	}
	var members []domain.AccountPoolMember
	if err := storage.QueryAll(ctx, r.Sync.Reader, &members, `1=1`); err != nil {
		msg := err.Error()
		r.mu.Lock()
		r.scanFailure = &msg
		r.mu.Unlock()
		return err
	}
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, r.Sync.Reader, &mappings, `1=1`); err != nil {
		msg := err.Error()
		r.mu.Lock()
		r.scanFailure = &msg
		r.mu.Unlock()
		return err
	}

	aliveIDs := make(map[string]bool, len(pools))
	for _, p := range pools {
		aliveIDs[p.Id] = true
	}
	r.mu.Lock()
	for id := range r.completed {
		if !aliveIDs[id] {
			delete(r.completed, id)
		}
	}
	for id := range r.failures {
		if !aliveIDs[id] {
			delete(r.failures, id)
		}
	}
	r.scanFailure = nil
	r.mu.Unlock()

	priorityModes := loadPoolPriorityModes(ctx, r.Sync.Reader)

	for _, pool := range pools {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cands, err := r.Sync.ListVendorAccounts(ctx, pool.VendorKey, pool.PlanType)
		if err != nil {
			r.setPoolFailure(pool.Id, err)
			continue
		}
		sort.Slice(cands, func(i, j int) bool { return cands[i].AccountID < cands[j].AccountID })

		var poolMembers []domain.AccountPoolMember
		sites := map[string]bool{}
		for _, c := range cands {
			sites[strings.ToLower(c.LinkedSiteID)] = true
		}
		for _, m := range members {
			if strings.EqualFold(m.PoolId, pool.Id) {
				poolMembers = append(poolMembers, m)
				sites[strings.ToLower(m.LinkedSiteId)] = true
			}
		}
		sort.Slice(poolMembers, func(i, j int) bool { return poolMembers[i].AccountRefId < poolMembers[j].AccountRefId })

		var siteMappings []domain.SiteModelMapping
		for _, mp := range mappings {
			if sites[strings.ToLower(mp.SiteId)] {
				siteMappings = append(siteMappings, mp)
			}
		}
		sort.Slice(siteMappings, func(i, j int) bool {
			if siteMappings[i].SiteId != siteMappings[j].SiteId {
				return siteMappings[i].SiteId < siteMappings[j].SiteId
			}
			return siteMappings[i].RemoteModelName < siteMappings[j].RemoteModelName
		})

		sig := buildPoolSignature(pool, priorityModes[strings.ToLower(pool.Id)], cands, poolMembers, siteMappings)

		r.mu.Lock()
		prev, ok := r.completed[pool.Id]
		_, hasFail := r.failures[pool.Id]
		r.mu.Unlock()
		if ok && prev == sig && !hasFail {
			continue
		}

		if _, err := r.Sync.SyncPool(ctx, pool.Id); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.setPoolFailure(pool.Id, err)
			r.Logger.Error("Account pool reconciliation failed", "poolId", pool.Id, "error", err)
			continue
		}
		r.mu.Lock()
		r.completed[pool.Id] = sig
		delete(r.failures, pool.Id)
		r.mu.Unlock()
	}
	return nil
}

func (r *ReconciliationService) setPoolFailure(poolID string, err error) {
	r.mu.Lock()
	r.failures[poolID] = err.Error()
	r.mu.Unlock()
}

func buildPoolSignature(pool domain.AccountPool, priorityMode string, cands []Candidate, members []domain.AccountPoolMember, mappings []domain.SiteModelMapping) string {
	type memSig struct {
		AccountRefID string `json:"a"`
		LinkedSiteID string `json:"s"`
		Priority     int    `json:"p"`
		Excluded     bool   `json:"e"`
		AddedAt      string `json:"t"`
	}
	type mapSig struct {
		SiteID          string `json:"s"`
		RemoteModelName string `json:"r"`
		IsEnabled       bool   `json:"e"`
	}
	mems := make([]memSig, 0, len(members))
	for _, m := range members {
		mems = append(mems, memSig{
			AccountRefID: m.AccountRefId,
			LinkedSiteID: m.LinkedSiteId,
			Priority:     m.Priority,
			Excluded:     m.Excluded,
			AddedAt:      domain.FormatDbTime(m.AddedAt.Time),
		})
	}
	maps := make([]mapSig, 0, len(mappings))
	for _, mp := range mappings {
		maps = append(maps, mapSig{SiteID: mp.SiteId, RemoteModelName: mp.RemoteModelName, IsEnabled: mp.IsEnabled})
	}
	b, _ := json.Marshal(struct {
		VendorKey          string      `json:"v"`
		PlanType           *string     `json:"pt"`
		PriorityMode       string      `json:"pm"`
		AutoIncludeMembers bool        `json:"auto"`
		ExposedModelsJSON  *string     `json:"em"`
		Candidates         []Candidate `json:"c"`
		Members            []memSig    `json:"m"`
		Mappings           []mapSig    `json:"mp"`
	}{
		VendorKey: pool.VendorKey, PlanType: pool.PlanType, PriorityMode: NormalizePriorityMode(priorityMode), AutoIncludeMembers: pool.AutoIncludeMembers,
		ExposedModelsJSON: pool.ExposedModelsJson, Candidates: cands, Members: mems, Mappings: maps,
	})
	return string(b)
}
