// Package proxycore 代理核心插件（G3.2 路由策略组件集）。
// CircuitStore：熔断 + 分级冷却（quota/limit/other 三类 Rest，配额按站点全局互斥）
// ——对齐 .NET RouteCircuitStateStore 语义。
package proxycore

import (
	"strings"
	"sync"
	"time"
)

// CircuitRouteMeta 熔断归属展示元数据（面板反查站点/模型）。
type CircuitRouteMeta struct {
	SiteId        string
	SiteName      string
	SiteModel     string
	UpstreamModel string
}

// RouteRestKind 冷却归属（分级冷却：配额封顶 8 天/429 封顶 1 小时/其余走熔断）。
type RouteRestKind int

const (
	RestOther RouteRestKind = iota
	RestQuota
	RestLimit
)

// restEntry 单 (Kind,SiteId) 归属的冷却条目。
type restEntry struct {
	until   time.Time
	reason  string
	meta    *CircuitRouteMeta
	version int64
}

// CircuitStore 进程内熔断/冷却状态（重启丢失——内存态语义与 .NET 一致）。
// 并发模型：全局 mu（临界区极小，热路径 IsBlocked 无锁走 blocked map 的 RWMutex）。
type CircuitStore struct {
	mu            sync.RWMutex
	blockDuration time.Duration
	failThreshold int
	Now           func() time.Time

	failCounts map[[16]byte]int
	blocked    map[[16]byte]time.Time
	meta       map[[16]byte]*CircuitRouteMeta

	rests        map[[16]byte]map[restOwner]restEntry
	restVersion  int64
	quotaVersion map[string]int64 // siteId → 最近配额 Rest 版本
}

type restOwner struct {
	kind   RouteRestKind
	siteID string
}

// NewCircuitStore 默认阈值 5 次/2 分钟窗口（对齐 .NET 构造默认）。
func NewCircuitStore(blockDuration time.Duration, failThreshold int) *CircuitStore {
	if blockDuration <= 0 {
		blockDuration = 2 * time.Minute
	}
	if failThreshold <= 0 {
		failThreshold = 5
	}
	return &CircuitStore{
		blockDuration: blockDuration,
		failThreshold: failThreshold,
		failCounts:    map[[16]byte]int{},
		blocked:       map[[16]byte]time.Time{},
		meta:          map[[16]byte]*CircuitRouteMeta{},
		rests:         map[[16]byte]map[restOwner]restEntry{},
		quotaVersion:  map[string]int64{},
	}
}

// UpdateOptions 运行时改参（系统设置修改时）。
func (s *CircuitStore) UpdateOptions(blockDuration time.Duration, failThreshold int) {
	s.mu.Lock()
	s.blockDuration = blockDuration
	s.failThreshold = failThreshold
	s.mu.Unlock()
}

// IsBlocked 熔断或任一 Rest 未到期（热路径；读锁）。
func (s *CircuitStore) IsBlocked(key [16]byte) bool {
	now := s.currentNow()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if until, ok := s.blocked[key]; ok {
		if now.Before(until) {
			return true
		}
	}
	if rests, ok := s.rests[key]; ok {
		for _, e := range rests {
			if now.Before(e.until) {
				return true
			}
		}
	}
	return false
}

// Block 失败计数累计；达阈值写熔断窗口（已熔断不重复计数；熔断窗口自然过期后重置旧计数）。
func (s *CircuitStore) Block(key [16]byte, meta *CircuitRouteMeta) {
	now := s.currentNow()
	s.mu.Lock()
	defer s.mu.Unlock()
	if until, ok := s.blocked[key]; ok {
		if now.Before(until) {
			return // 已熔断
		}
		delete(s.blocked, key)
		s.failCounts[key] = 0
	}
	s.failCounts[key]++
	if meta != nil {
		s.meta[key] = meta
	}
	if s.failCounts[key] >= s.failThreshold {
		s.blocked[key] = now.Add(s.blockDuration)
	}
}

// Rest 分级冷却（quota 类按站点互斥串行化——对齐 .NET QuotaGate 语义；始终加 s.mu 保护 map 状态）。
func (s *CircuitStore) Rest(key [16]byte, until time.Time, reason string, meta *CircuitRouteMeta, kind RouteRestKind, siteID string) {
	if kind == RestQuota && siteID != "" {
		quotaMu.Lock()
		defer quotaMu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restCore(key, until, reason, meta, kind, siteID)
}

var quotaMu sync.Mutex

func (s *CircuitStore) restCore(key [16]byte, until time.Time, reason string, meta *CircuitRouteMeta, kind RouteRestKind, siteID string) {
	if !until.After(s.currentNow()) {
		return
	}
	normSite := strings.ToLower(siteID)
	s.restVersion++
	if kind == RestQuota && normSite != "" {
		s.quotaVersion[normSite] = s.restVersion
	}
	rests, ok := s.rests[key]
	if !ok {
		rests = map[restOwner]restEntry{}
		s.rests[key] = rests
	}
	owner := restOwner{kind, normSite}
	prev, existed := rests[owner]
	if !existed || until.After(prev.until) {
		r := reason
		if r == "" && existed {
			r = prev.reason
		}
		m := meta
		if m == nil && existed {
			m = prev.meta
		}
		rests[owner] = restEntry{until: until, reason: r, meta: m, version: s.restVersion}
	} else {
		rests[owner] = restEntry{until: prev.until, reason: prev.reason, meta: prev.meta, version: s.restVersion}
	}
	delete(s.failCounts, key) // Rest 清空失败计数
}

// Succeed 成功清计数与归属元数据（不清 Rest——配额冷却不受单次成功影响）。
func (s *CircuitStore) Succeed(key [16]byte) {
	s.mu.Lock()
	delete(s.failCounts, key)
	delete(s.meta, key)
	s.mu.Unlock()
}

// Reset 手动解除单键（调试面板）。
func (s *CircuitStore) Reset(key [16]byte) {
	s.mu.Lock()
	delete(s.blocked, key)
	delete(s.failCounts, key)
	delete(s.rests, key)
	delete(s.meta, key)
	s.mu.Unlock()
}

// ResetAll 全清。
func (s *CircuitStore) ResetAll() {
	s.mu.Lock()
	s.blocked = map[[16]byte]time.Time{}
	s.failCounts = map[[16]byte]int{}
	s.rests = map[[16]byte]map[restOwner]restEntry{}
	s.meta = map[[16]byte]*CircuitRouteMeta{}
	s.mu.Unlock()
}

// QuotaRestReleaseToken 配额恢复令牌（版本栅栏：捕获版本后如有新 Rest 则恢复作废）。
type QuotaRestReleaseToken struct {
	SiteID  string
	Version int64
}

// CaptureQuotaRestToken 捕获站点配额版本。
func (s *CircuitStore) CaptureQuotaRestToken(siteID string) QuotaRestReleaseToken {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return QuotaRestReleaseToken{SiteID: strings.ToLower(siteID), Version: s.restVersion}
}

// TryRunQuotaRecovery 版本未被超越时执行恢复（回调由调用方注入）。
func (s *CircuitStore) TryRunQuotaRecovery(token QuotaRestReleaseToken, recovery func()) bool {
	normSite := strings.ToLower(token.SiteID)
	s.mu.Lock()
	if s.quotaVersion[normSite] > token.Version {
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()
	recovery()
	return true
}

// ClearQuotaRest 释放指定站点在 captured version 之前创建的配额 Rest（版本推进后作废）。
func (s *CircuitStore) ClearQuotaRest(token QuotaRestReleaseToken) bool {
	normSite := strings.ToLower(token.SiteID)
	if normSite == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.quotaVersion[normSite] > token.Version {
		return false
	}
	owner := restOwner{kind: RestQuota, siteID: normSite}
	for k, rests := range s.rests {
		if e, ok := rests[owner]; ok && e.version <= token.Version {
			delete(rests, owner)
			if len(rests) == 0 {
				delete(s.rests, k)
			}
		}
	}
	return true
}

// Snapshot 面板观测（熔断+冷却+未达阈值活跃失败计数全量）。
type SnapshotEntry struct {
	Key          [16]byte
	Blocked      bool
	BlockedUntil time.Time
	FailureCount int
	Rests        []RestView
	Meta         *CircuitRouteMeta
}

type RestView struct {
	Kind   RouteRestKind
	SiteID string
	Until  time.Time
	Reason string
}

func (s *CircuitStore) Snapshot() []SnapshotEntry {
	now := s.currentNow()
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := map[[16]byte]bool{}
	out := []SnapshotEntry{}
	for k, until := range s.blocked {
		if now.Before(until) {
			out = append(out, SnapshotEntry{
				Key:          k,
				Blocked:      true,
				BlockedUntil: until,
				FailureCount: s.failCounts[k],
				Meta:         s.meta[k],
			})
			seen[k] = true
		}
	}
	for k, rests := range s.rests {
		if seen[k] {
			continue
		}
		e := SnapshotEntry{Key: k, FailureCount: s.failCounts[k], Meta: s.meta[k]}
		for owner, re := range rests {
			if now.Before(re.until) {
				e.Rests = append(e.Rests, RestView{Kind: owner.kind, SiteID: owner.siteID, Until: re.until, Reason: re.reason})
			}
		}
		if len(e.Rests) > 0 {
			out = append(out, e)
			seen[k] = true
		}
	}
	for k, cnt := range s.failCounts {
		if seen[k] || cnt <= 0 {
			continue
		}
		if until, wasBlocked := s.blocked[k]; wasBlocked && !now.Before(until) {
			continue
		}
		out = append(out, SnapshotEntry{
			Key:          k,
			Blocked:      false,
			FailureCount: cnt,
			Meta:         s.meta[k],
		})
		seen[k] = true
	}
	return out
}

func (s *CircuitStore) currentNow() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
