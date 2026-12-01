// Package inspection 实现通用 OAuth 账号多窗口配额巡检、40–60 分钟排程租约与 8% 滞回恢复（G7.4）。
package inspection

import (
	"context"
	"strings"
	"sync"
	"time"
)

const (
	// ReenableHysteresisPercent 回启滞回带（自动禁用阈值减去 8 个百分点）。
	ReenableHysteresisPercent = 8
	maxInspectionLogs         = 200
)

// QuotaWindow 通用配额窗口（与前端 OAuthQuotaWindow + ResetAtUtc 对齐）。
type QuotaWindow struct {
	ID                 string     `json:"id"`
	Label              string     `json:"label"`
	UsedPercent        *float64   `json:"usedPercent"`
	ResetLabel         *string    `json:"resetLabel"`
	ResetAtUtc         *time.Time `json:"-"`
	LimitWindowSeconds *float64   `json:"-"`
}

// QuotaSnapshot 单次额度查询/缓存快照。
type QuotaSnapshot struct {
	Success              bool
	Error                *string
	UpstreamUnauthorized bool
	PlanType             *string
	RawJSON              string
	CheckedAt            time.Time
	Windows              []QuotaWindow
}

// AccountTarget 待巡检/待恢复的账号状态视图。
type AccountTarget struct {
	ProviderKey             string
	AccountID               string
	DisplayName             string
	LinkedSiteID            string
	IsEnabled               bool
	IsQuotaCooling          bool
	DisabledByFeatureToggle bool
	ManuallyDisabled        bool
	DisabledByUpstream      bool
	TokenExpiresAt          *time.Time
	LastQuotaCheckedAt      *time.Time
	LastQuotaRawJson        string
	QuotaRecheckLeaseToken  string
}

// IsRecoveryEligible 账号是否处于「因配额阈值被自动禁用、等待恢复」状态。
func (a AccountTarget) IsRecoveryEligible() bool {
	return !a.IsEnabled && !a.ManuallyDisabled && !a.DisabledByFeatureToggle &&
		!a.DisabledByUpstream && !a.IsQuotaCooling
}

// QuotaProvider 巡检器消费的统一账号额度提供程序契约（五套 OAuth 栈适配器均满足）。
type QuotaProvider interface {
	ProviderKey() string
	GetAccounts(ctx context.Context) ([]AccountTarget, error)
	GetAccount(ctx context.Context, accountID string) (*AccountTarget, error)
	FindByLinkedSiteIds(ctx context.Context, siteIDs []string) ([]AccountTarget, error)
	ParseCachedQuota(rawJSON string, checkedAt *time.Time) *QuotaSnapshot
	Query(ctx context.Context, account AccountTarget, forceRefresh bool) (QuotaSnapshot, error)
	SelectDisablePercent(snapshot QuotaSnapshot) *float64
	SetEnabled(ctx context.Context, account AccountTarget, enabled bool, reason string) error
}

// RoutePolicy 代理层候选策略与配额休息栅栏契约。
type RoutePolicy interface {
	CaptureQuotaRestToken(siteID string) (version int64, ok bool)
	TryRunQuotaRecovery(siteID string, version int64, recovery func() error) bool
	OnAccountQuotaRecovered(siteID string, version int64)
}

// InspectionSettings 从 SystemRuntimeSettings 读出的巡检运行参数。
type InspectionSettings struct {
	OAuthFeaturesEnabled             bool
	OAuthInspectionEnabled           bool
	OAuthInspectionIntervalSeconds   int
	OAuthQuotaMaxCacheHours          int
	OAuthAutoDisableThresholdPercent int
	OAuthInspectionCacheEnabled      bool
}

// SiteUsageTracker 内存态站点最近使用时间追踪（由 UsageLogWriter.SetSiteUsageHook 写入）。
type SiteUsageTracker struct {
	mu       sync.RWMutex
	lastUsed map[string]time.Time
}

// NewSiteUsageTracker 创建站点最近使用追踪器。
func NewSiteUsageTracker() *SiteUsageTracker {
	return &SiteUsageTracker{lastUsed: map[string]time.Time{}}
}

// Record 记录站点最近请求时间（忽略空站点）。
func (t *SiteUsageTracker) Record(siteID string, at time.Time) {
	if strings.TrimSpace(siteID) == "" || siteID == "00000000-0000-0000-0000-000000000000" {
		return
	}
	key := strings.ToLower(siteID)
	t.mu.Lock()
	if prev, ok := t.lastUsed[key]; !ok || at.After(prev) {
		t.lastUsed[key] = at.UTC()
	}
	t.mu.Unlock()
}

// GetLastUsedAt 查询站点最近调用时刻。
func (t *SiteUsageTracker) GetLastUsedAt(siteID string) *time.Time {
	if strings.TrimSpace(siteID) == "" {
		return nil
	}
	key := strings.ToLower(siteID)
	t.mu.RLock()
	v, ok := t.lastUsed[key]
	t.mu.RUnlock()
	if !ok {
		return nil
	}
	cp := v
	return &cp
}

// AccountResult 单账号巡检结果 DTO。
type AccountResult struct {
	ProviderKey         string        `json:"providerKey"`
	AccountID           string        `json:"accountId"`
	DisplayName         string        `json:"displayName"`
	Action              string        `json:"action"` // keep / disable / enable
	Reason              string        `json:"reason"`
	FromCache           bool          `json:"fromCache"`
	Windows             []QuotaWindow `json:"windows"`
	WeeklyUsedPercent   *float64      `json:"weeklyUsedPercent"`
	FiveHourUsedPercent *float64      `json:"fiveHourUsedPercent"`
	CheckedAt           time.Time     `json:"checkedAt"`
}

// RunResult 一次巡检结果 DTO（对齐前端 OAuthInspectionRunResult）。
type RunResult struct {
	IsRunning        bool            `json:"isRunning"`
	ForcedRefresh    bool            `json:"forcedRefresh"`
	StartedAt        *time.Time      `json:"startedAt"`
	FinishedAt       *time.Time      `json:"finishedAt"`
	Accounts         []AccountResult `json:"accounts"`
	KeepCount        int             `json:"keepCount"`
	DisableCount     int             `json:"disableCount"`
	EnableCount      int             `json:"enableCount"`
	CacheCount       int             `json:"cacheCount"`
	RealRefreshCount int             `json:"realRefreshCount"`
	AutoTriggered    bool            `json:"autoTriggered"`
}

// StatusResponse 巡检状态响应。
type StatusResponse struct {
	IsRunning       bool       `json:"isRunning"`
	NextScheduledAt *time.Time `json:"nextScheduledAt"`
	LastFinishedAt  *time.Time `json:"lastFinishedAt"`
}

// LogEntry 巡检操作日志条目。
type LogEntry struct {
	At       time.Time `json:"at"`
	Category string    `json:"category"`
	Message  string    `json:"message"`
}
