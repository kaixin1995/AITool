package inspection

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const tickInterval = 10 * time.Second

// Service OAuth 多窗口配额统一巡检调度器。
type Service struct {
	Providers    []QuotaProvider
	Schedules    *RecheckScheduleStore
	UsageTracker *SiteUsageTracker
	RoutePolicy  RoutePolicy
	LoadSettings func(ctx context.Context) (InspectionSettings, error)
	Now          func() time.Time
	Logger       *slog.Logger

	running              atomic.Bool
	nextGlobalAtUtcTicks atomic.Int64
	nextSchedAtUtcTicks  atomic.Int64

	stateMu      sync.Mutex
	recheckTimes map[string]time.Time
	lastRun      *RunResult

	logsMu sync.Mutex
	logs   []LogEntry
}

// NewService 构造巡检服务。
func NewService(
	providers []QuotaProvider,
	schedules *RecheckScheduleStore,
	tracker *SiteUsageTracker,
	routePolicy RoutePolicy,
	loadSettings func(ctx context.Context) (InspectionSettings, error),
	logger *slog.Logger,
) *Service {
	if tracker == nil {
		tracker = NewSiteUsageTracker()
	}
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{
		Providers:    providers,
		Schedules:    schedules,
		UsageTracker: tracker,
		RoutePolicy:  routePolicy,
		LoadSettings: loadSettings,
		Now:          func() time.Time { return time.Now().UTC() },
		Logger:       logger,
		recheckTimes: map[string]time.Time{},
	}
	s.addLog("system", "OAuth 账号额度巡检服务已启动")
	return s
}

func (s *Service) nowUTC() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Tick 单次 10 秒心跳（后台任务或确定性单测直接调用）。
func (s *Service) Tick(ctx context.Context) error {
	if !s.running.CompareAndSwap(false, true) {
		return nil
	}
	defer s.running.Store(false)

	cfg, err := s.LoadSettings(ctx)
	if err != nil {
		return err
	}
	if !cfg.OAuthFeaturesEnabled || !cfg.OAuthInspectionEnabled {
		s.nextSchedAtUtcTicks.Store(0)
		s.nextGlobalAtUtcTicks.Store(0)
		return nil
	}
	nowTicks := toUtcTicks(s.nowUTC())
	nextGlobal := s.nextGlobalAtUtcTicks.Load()
	globalDue := nextGlobal == 0 || nowTicks >= nextGlobal
	if !globalDue && s.Schedules == nil {
		return nil
	}

	if _, err := s.runInspection(ctx, cfg, false, true, globalDue); err != nil {
		return err
	}
	if globalDue {
		sec := cfg.OAuthInspectionIntervalSeconds
		if sec < 30 {
			sec = 30
		}
		s.nextGlobalAtUtcTicks.Store(toUtcTicks(s.nowUTC().Add(time.Duration(sec) * time.Second)))
	}
	s.publishNextScheduledAt()
	return nil
}

// RunManual 手动触发全量巡检。
func (s *Service) RunManual(ctx context.Context, forceRefresh bool) (RunResult, error) {
	if !s.running.CompareAndSwap(false, true) {
		if lr := s.GetLastRun(); lr != nil {
			return *lr, nil
		}
		now := s.nowUTC()
		return RunResult{FinishedAt: &now, Accounts: []AccountResult{}}, nil
	}
	defer s.running.Store(false)

	cfg, err := s.LoadSettings(ctx)
	if err != nil {
		return RunResult{}, err
	}
	return s.runInspection(ctx, cfg, forceRefresh, false, true)
}

// GetStatus 返回巡检运行状态、下次调度时间和上次完成时间。
func (s *Service) GetStatus() StatusResponse {
	s.stateMu.Lock()
	var lastFin *time.Time
	if s.lastRun != nil && s.lastRun.FinishedAt != nil {
		t := *s.lastRun.FinishedAt
		lastFin = &t
	}
	s.stateMu.Unlock()

	var nextAt *time.Time
	if ticks := s.nextSchedAtUtcTicks.Load(); ticks != 0 {
		t := fromUtcTicks(ticks)
		nextAt = &t
	}
	return StatusResponse{
		IsRunning:       s.running.Load(),
		NextScheduledAt: nextAt,
		LastFinishedAt:  lastFin,
	}
}

// GetLastRun 返回上次巡检结果的深拷贝快照。
func (s *Service) GetLastRun() *RunResult {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.lastRun == nil {
		return nil
	}
	cp := *s.lastRun
	cp.Accounts = make([]AccountResult, len(s.lastRun.Accounts))
	for i, a := range s.lastRun.Accounts {
		a.Windows = append([]QuotaWindow(nil), a.Windows...)
		cp.Accounts[i] = a
	}
	return &cp
}

// GetLogs 返回最近 200 条巡检日志（最新在前）。
func (s *Service) GetLogs() []LogEntry {
	s.logsMu.Lock()
	defer s.logsMu.Unlock()
	out := make([]LogEntry, 0, len(s.logs))
	for i := len(s.logs) - 1; i >= 0; i-- {
		out = append(out, s.logs[i])
	}
	return out
}

func (s *Service) publishNextScheduledAt() {
	next := s.nextGlobalAtUtcTicks.Load()
	s.stateMu.Lock()
	for _, t := range s.recheckTimes {
		ticks := toUtcTicks(t)
		if next == 0 || ticks < next {
			next = ticks
		}
	}
	s.stateMu.Unlock()
	s.nextSchedAtUtcTicks.Store(next)
}

type providerListing struct {
	provider QuotaProvider
	accounts []AccountTarget
	obs      *RecheckObservation
}

func (s *Service) runInspection(ctx context.Context, cfg InspectionSettings, forceRefresh, autoTriggered, runRegular bool) (RunResult, error) {
	maxCacheHours := cfg.OAuthQuotaMaxCacheHours
	if maxCacheHours < 1 {
		maxCacheHours = 1
	}
	threshold := cfg.OAuthAutoDisableThresholdPercent
	if threshold < 1 {
		threshold = 1
	} else if threshold > 100 {
		threshold = 100
	}

	started := s.nowUTC()
	res := RunResult{
		IsRunning:     true,
		ForcedRefresh: forceRefresh,
		AutoTriggered: autoTriggered,
		StartedAt:     &started,
		Accounts:      []AccountResult{},
	}

	type workItem struct {
		provider QuotaProvider
		account  AccountTarget
	}
	var listed []workItem
	for _, prov := range s.Providers {
		pl := s.listProviderAccounts(ctx, prov)
		if pl == nil {
			continue
		}
		s.reconcileProvider(ctx, prov, pl, threshold)
		for _, a := range pl.accounts {
			listed = append(listed, workItem{provider: prov, account: a})
		}
	}

	now := s.nowUTC()
	var recovery, regular []workItem
	s.stateMu.Lock()
	for _, it := range listed {
		key := recheckKey(it.provider.ProviderKey(), it.account.AccountID)
		if s.Schedules != nil && it.account.IsRecoveryEligible() {
			nextAt, hasNext := s.recheckTimes[key]
			if (!autoTriggered && forceRefresh) || (hasNext && !nextAt.After(now)) {
				recovery = append(recovery, it)
			}
		} else if runRegular && (s.Schedules == nil || !it.account.IsRecoveryEligible()) {
			regular = append(regular, it)
		}
	}
	sort.Slice(recovery, func(i, j int) bool {
		ti := s.recheckTimes[recheckKey(recovery[i].provider.ProviderKey(), recovery[i].account.AccountID)]
		tj := s.recheckTimes[recheckKey(recovery[j].provider.ProviderKey(), recovery[j].account.AccountID)]
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		if recovery[i].provider.ProviderKey() != recovery[j].provider.ProviderKey() {
			return recovery[i].provider.ProviderKey() < recovery[j].provider.ProviderKey()
		}
		return recovery[i].account.AccountID < recovery[j].account.AccountID
	})
	s.stateMu.Unlock()

	seen := map[string]bool{}
	var work []workItem
	for _, it := range append(recovery, regular...) {
		k := recheckKey(it.provider.ProviderKey(), it.account.AccountID)
		if !seen[k] {
			seen[k] = true
			work = append(work, it)
		}
	}
	if len(work) == 0 && !runRegular {
		s.publishNextScheduledAt()
		return res, nil
	}

	suffix := ""
	if forceRefresh {
		suffix += "（强制真实刷新）"
	}
	if !runRegular {
		suffix += "（到期恢复复查）"
	}
	s.addLog("inspection", "账号额度巡检开始"+suffix)

	touchedProviders := map[string]QuotaProvider{}
	for _, item := range work {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		prov := item.provider
		touchedProviders[prov.ProviderKey()] = prov
		acc := item.account

		recoveryWork := s.Schedules != nil && acc.IsRecoveryEligible()
		if s.Schedules != nil {
			freshAcc, ok := s.getAccountSafe(ctx, prov, acc.AccountID)
			if !ok || freshAcc == nil || freshAcc.IsRecoveryEligible() != recoveryWork {
				continue
			}
			acc = *freshAcc
		}

		var lease *RecheckLease
		if recoveryWork {
			l, err := s.Schedules.TryAcquire(ctx, prov.ProviderKey(), acc.AccountID, !autoTriggered && forceRefresh)
			if err != nil || l == nil {
				continue
			}
			lease = l
			acc.QuotaRecheckLeaseToken = lease.Token
			kind := "到期"
			if !autoTriggered && forceRefresh {
				kind = "手动强制"
			}
			s.addLog("schedule", fmt.Sprintf("账号 %s 开始%s额度恢复复查（绕过缓存）", acc.DisplayName, kind))
		}

		func() {
			attemptCtx := ctx
			var cancel context.CancelFunc
			if lease != nil {
				attemptCtx, cancel = context.WithTimeout(ctx, 2*time.Minute)
			}
			defer func() {
				if cancel != nil {
					cancel()
				}
				if s.Schedules != nil {
					cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
					cur, ok := s.getAccountSafe(cctx, prov, acc.AccountID)
					if lease != nil {
						keep := !ok || (cur != nil && cur.IsRecoveryEligible())
						_ = s.Schedules.Complete(cctx, lease, keep)
						s.addLog("schedule", fmt.Sprintf("账号 %s 额度恢复复查完成（完成后随机间隔）", acc.DisplayName))
					} else if cur != nil && cur.IsRecoveryEligible() {
						_ = s.Schedules.EnsureScheduled(cctx, prov.ProviderKey(), cur.AccountID, cur.LastQuotaCheckedAt)
					}
					ccancel()
				}
			}()

			accRes := s.inspectAccount(attemptCtx, prov, acc, maxCacheHours, cfg.OAuthInspectionCacheEnabled, threshold, forceRefresh || recoveryWork)
			res.Accounts = append(res.Accounts, accRes)
		}()
	}

	if s.Schedules != nil {
		for _, prov := range touchedProviders {
			if pl := s.listProviderAccounts(ctx, prov); pl != nil {
				s.reconcileProvider(ctx, prov, pl, threshold)
			}
		}
	}

	for _, a := range res.Accounts {
		switch a.Action {
		case "keep":
			res.KeepCount++
		case "disable":
			res.DisableCount++
		case "enable":
			res.EnableCount++
		}
		if a.FromCache {
			res.CacheCount++
		} else {
			res.RealRefreshCount++
		}
	}

	res.IsRunning = false
	fin := s.nowUTC()
	res.FinishedAt = &fin

	s.stateMu.Lock()
	cp := res
	cp.Accounts = make([]AccountResult, len(res.Accounts))
	copy(cp.Accounts, res.Accounts)
	s.lastRun = &cp
	s.stateMu.Unlock()
	s.publishNextScheduledAt()

	s.addLog("inspection", fmt.Sprintf(
		"账号额度巡检完成：保留 %d、禁用 %d、启用 %d、缓存命中 %d、真实刷新 %d",
		res.KeepCount, res.DisableCount, res.EnableCount, res.CacheCount, res.RealRefreshCount,
	))
	return res, nil
}

func (s *Service) inspectAccount(ctx context.Context, prov QuotaProvider, acc AccountTarget, maxCacheHours int, cacheEnabled bool, thresholdPct int, forceRefresh bool) AccountResult {
	now := s.nowUTC()
	res := AccountResult{
		ProviderKey: prov.ProviderKey(),
		AccountID:   acc.AccountID,
		DisplayName: acc.DisplayName,
		Action:      "keep",
		Windows:     []QuotaWindow{},
		CheckedAt:   now,
	}
	hasRecent := s.hasRecentUsage(acc.LinkedSiteID, acc.LastQuotaCheckedAt)
	// Google 手动禁用（含桌面独占）账号跳过后台定时续期；若有新调用或手动强制刷新且 access_token 已过期，
	// 放行交由 Query 的 401 按需刷新链更新额度与周期，避免 1 小时后巡检永久卡住；无新调用的闲置账号仍跳过。
	allowOnDemandRefresh := prov.ProviderKey() == "google" && acc.ManuallyDisabled && !acc.DisabledByUpstream && (hasRecent || forceRefresh)
	if acc.TokenExpiresAt != nil && !acc.TokenExpiresAt.After(now) && !allowOnDemandRefresh {
		res.Reason = "access_token 已过期，等待后台刷新，暂不进行额度巡检"
		s.addLog("quota", fmt.Sprintf("账号 %s access_token 已过期，暂不巡检", acc.DisplayName))
		return res
	}

	var cachedSnap *QuotaSnapshot
	if strings.TrimSpace(acc.LastQuotaRawJson) != "" {
		cachedSnap = prov.ParseCachedQuota(acc.LastQuotaRawJson, acc.LastQuotaCheckedAt)
	}

	usedCache := false
	if !forceRefresh && cacheEnabled {
		if ok, why := TryReuseQuota(cachedSnap, acc.LastQuotaCheckedAt, hasRecent, maxCacheHours, now); ok {
			usedCache = true
			res.FromCache = true
			res.Reason = "命中缓存：" + why
			s.addLog("quota", fmt.Sprintf("账号 %s 命中缓存：%s", acc.DisplayName, why))
		}
	}

	var restVersion int64
	var hasRestToken bool
	if s.RoutePolicy != nil && !usedCache && acc.LinkedSiteID != "" {
		restVersion, hasRestToken = s.RoutePolicy.CaptureQuotaRestToken(acc.LinkedSiteID)
	}

	var snap QuotaSnapshot
	var qerr error
	if usedCache && cachedSnap != nil {
		snap = *cachedSnap
	} else {
		snap, qerr = prov.Query(ctx, acc, true)
		if qerr != nil {
			res.Reason = qerr.Error()
			s.addLog("account", fmt.Sprintf("账号 %s 巡检失败：%s", acc.DisplayName, qerr.Error()))
			return res
		}
	}
	if snap.Windows != nil {
		res.Windows = snap.Windows
	}
	if !snap.CheckedAt.IsZero() {
		res.CheckedAt = snap.CheckedAt
	}
	populateSummaryPercents(&res)
	if !snap.Success {
		reason := "额度查询失败"
		if snap.Error != nil && strings.TrimSpace(*snap.Error) != "" {
			reason = *snap.Error
		}
		res.Reason = reason
		s.addLog("quota", fmt.Sprintf("账号 %s 额度查询失败：%s", acc.DisplayName, reason))
		return res
	}
	if len(snap.Windows) == 0 {
		res.Reason = "提供程序未返回可主动检查的额度窗口，本轮不判断恢复"
		s.addLog("quota", fmt.Sprintf("账号 %s %s", acc.DisplayName, res.Reason))
		return res
	}
	if !usedCache {
		res.Reason = "已真实刷新额度"
		s.addLog("quota", fmt.Sprintf("账号 %s 真实刷新成功", acc.DisplayName))
	}

	usedPct := prov.SelectDisablePercent(snap)
	threshold := float64(thresholdPct)
	reenableThreshold := threshold - float64(ReenableHysteresisPercent)
	if reenableThreshold < 1 {
		reenableThreshold = 1
	}

	if usedPct != nil && *usedPct >= threshold && acc.IsEnabled {
		if usedCache {
			s.addLog("quota", fmt.Sprintf("账号 %s 缓存读数达阈值，强制新鲜读数复核", acc.DisplayName))
			fresh, ferr := prov.Query(ctx, acc, true)
			if ferr != nil || !fresh.Success {
				res.Reason = appendReason(res.Reason, "新鲜读数失败，本轮跳过自动禁用")
				s.addLog("quota", fmt.Sprintf("账号 %s 新鲜读数失败，暂不自动禁用", acc.DisplayName))
				return res
			}
			snap = fresh
			if fresh.Windows != nil {
				res.Windows = fresh.Windows
			}
			res.CheckedAt = fresh.CheckedAt
			res.FromCache = false
			populateSummaryPercents(&res)
			usedPct = prov.SelectDisablePercent(fresh)
		}
		if usedPct != nil && *usedPct >= threshold {
			if err := prov.SetEnabled(ctx, acc, false, "quota-threshold"); err == nil {
				res.Action = "disable"
				res.Reason = appendReason(res.Reason, fmt.Sprintf("额度 %.1f%%≥%g，已自动禁用", *usedPct, threshold))
			} else {
				res.Reason = appendReason(res.Reason, "自动禁用写回失败："+err.Error())
			}
		} else {
			v := 0.0
			if usedPct != nil {
				v = *usedPct
			}
			res.Reason = appendReason(res.Reason, fmt.Sprintf("复核读数 %.1f%%，低于阈值，保持启用", v))
		}
	} else if usedPct != nil && !acc.IsEnabled && !acc.IsQuotaCooling && !acc.DisabledByFeatureToggle &&
		!acc.ManuallyDisabled && !acc.DisabledByUpstream && *usedPct < reenableThreshold {
		var recoveryApplied bool
		if s.RoutePolicy == nil {
			if err := prov.SetEnabled(ctx, acc, true, "quota-recovered"); err == nil {
				recoveryApplied = true
			}
		} else if hasRestToken {
			recoveryApplied = s.RoutePolicy.TryRunQuotaRecovery(acc.LinkedSiteID, restVersion, func() error {
				return prov.SetEnabled(ctx, acc, true, "quota-recovered")
			})
		}
		if !recoveryApplied {
			res.Reason = appendReason(res.Reason, "额度快照已过期或来自缓存，本轮不自动启用")
			return res
		}
		if confirmed, ok := s.getAccountSafe(ctx, prov, acc.AccountID); ok && confirmed != nil && confirmed.IsEnabled {
			res.Action = "enable"
			res.Reason = appendReason(res.Reason, fmt.Sprintf("额度已恢复（%.1f%%<回启阈值 %.0f%%），已自动启用", *usedPct, reenableThreshold))
		} else {
			res.Reason = appendReason(res.Reason, "额度已恢复，但账号当前状态不允许自动启用或未能确认启用")
		}
	}

	if s.RoutePolicy != nil && hasRestToken && !usedCache && snap.Success && len(snap.Windows) > 0 &&
		usedPct != nil && *usedPct < reenableThreshold {
		if confirmed, ok := s.getAccountSafe(ctx, prov, acc.AccountID); ok && confirmed != nil &&
			confirmed.IsEnabled && strings.EqualFold(confirmed.LinkedSiteID, acc.LinkedSiteID) &&
			!confirmed.ManuallyDisabled && !confirmed.DisabledByFeatureToggle &&
			!confirmed.DisabledByUpstream && !confirmed.IsQuotaCooling {
			s.RoutePolicy.OnAccountQuotaRecovered(acc.LinkedSiteID, restVersion)
		}
	}
	return res
}

func (s *Service) reconcileProvider(ctx context.Context, prov QuotaProvider, pl *providerListing, thresholdPct int) {
	if s.Schedules == nil {
		return
	}
	var eligible []AccountTarget
	byID := map[string]AccountTarget{}
	for _, a := range pl.accounts {
		if a.IsRecoveryEligible() {
			eligible = append(eligible, a)
			byID[strings.ToLower(a.AccountID)] = a
		}
	}
	schedules, err := s.Schedules.Reconcile(ctx, prov.ProviderKey(), eligible, pl.obs)
	if err != nil {
		return
	}
	reenableThreshold := float64(thresholdPct - ReenableHysteresisPercent)
	if reenableThreshold < 1 {
		reenableThreshold = 1
	}
	now := s.nowUTC()
	changed := false
	for _, sched := range schedules {
		if sched.IsLeased {
			continue
		}
		acc, ok := byID[strings.ToLower(sched.AccountID)]
		if !ok || strings.TrimSpace(acc.LastQuotaRawJson) == "" || acc.LastQuotaCheckedAt == nil || acc.LastQuotaCheckedAt.After(now) {
			continue
		}
		snap := prov.ParseCachedQuota(acc.LastQuotaRawJson, acc.LastQuotaCheckedAt)
		if snap == nil || !snap.Success {
			continue
		}
		selPct := prov.SelectDisablePercent(*snap)
		if selPct == nil || *selPct < reenableThreshold {
			continue
		}
		var earliestReset *time.Time
		oneYear := now.AddDate(1, 0, 0)
		for _, w := range snap.Windows {
			if w.UsedPercent == nil || *w.UsedPercent < reenableThreshold || w.ResetAtUtc == nil {
				continue
			}
			singlePct := prov.SelectDisablePercent(QuotaSnapshot{Success: true, PlanType: snap.PlanType, Windows: []QuotaWindow{w}})
			if singlePct == nil || *singlePct < reenableThreshold {
				continue
			}
			if w.ResetAtUtc.After(acc.LastQuotaCheckedAt.UTC()) && !w.ResetAtUtc.After(oneYear) {
				if earliestReset == nil || w.ResetAtUtc.Before(*earliestReset) {
					t := *w.ResetAtUtc
					earliestReset = &t
				}
			}
		}
		if earliestReset != nil && (sched.LastResetCheckAt == nil || earliestReset.After(*sched.LastResetCheckAt)) {
			if updated, err := s.Schedules.ScheduleReset(ctx, prov.ProviderKey(), acc.AccountID, *earliestReset, sched.Generation); err == nil && updated {
				changed = true
			}
		}
	}
	if changed {
		if updated, err := s.Schedules.Reconcile(ctx, prov.ProviderKey(), eligible, nil); err == nil {
			schedules = updated
		}
	}

	s.stateMu.Lock()
	prefix := prov.ProviderKey() + ":"
	for k := range s.recheckTimes {
		if strings.HasPrefix(k, prefix) {
			delete(s.recheckTimes, k)
		}
	}
	for _, sched := range schedules {
		s.recheckTimes[recheckKey(prov.ProviderKey(), sched.AccountID)] = sched.NextCheckAt
	}
	s.stateMu.Unlock()
}

func (s *Service) listProviderAccounts(ctx context.Context, prov QuotaProvider) *providerListing {
	var obsPtr *RecheckObservation
	if s.Schedules != nil {
		obs, err := s.Schedules.BeginReconciliation(ctx, prov.ProviderKey())
		if err != nil {
			return nil
		}
		obsPtr = &obs
	}
	accs, err := prov.GetAccounts(ctx)
	if err != nil {
		s.addLog("provider", fmt.Sprintf("提供程序 %s 获取账号失败：%s", prov.ProviderKey(), err.Error()))
		return nil
	}
	return &providerListing{provider: prov, accounts: accs, obs: obsPtr}
}

func (s *Service) getAccountSafe(ctx context.Context, prov QuotaProvider, id string) (*AccountTarget, bool) {
	acc, err := prov.GetAccount(ctx, id)
	if err != nil {
		s.addLog("provider", fmt.Sprintf("提供程序 %s 获取账号失败：%s", prov.ProviderKey(), err.Error()))
		return nil, false
	}
	return acc, true
}

func (s *Service) hasRecentUsage(siteID string, since *time.Time) bool {
	if s.UsageTracker == nil {
		return false
	}
	lastUsed := s.UsageTracker.GetLastUsedAt(siteID)
	if lastUsed == nil {
		return false
	}
	cutoff := s.nowUTC().Add(-24 * time.Hour)
	if since != nil {
		cutoff = since.UTC()
	}
	return lastUsed.After(cutoff)
}

func (s *Service) addLog(category, message string) {
	s.logsMu.Lock()
	s.logs = append(s.logs, LogEntry{At: s.nowUTC(), Category: category, Message: message})
	if len(s.logs) > maxInspectionLogs {
		s.logs = append([]LogEntry(nil), s.logs[len(s.logs)-maxInspectionLogs:]...)
	}
	s.logsMu.Unlock()
}

func populateSummaryPercents(res *AccountResult) {
	for _, w := range res.Windows {
		if w.UsedPercent == nil {
			continue
		}
		switch strings.ToLower(w.ID) {
		case "five_hour", "five-hour", "minimax_interval", "gemini-5h":
			if res.FiveHourUsedPercent == nil {
				v := *w.UsedPercent
				res.FiveHourUsedPercent = &v
			}
		case "weekly_limit", "weekly", "minimax_weekly", "gemini-weekly":
			if res.WeeklyUsedPercent == nil {
				v := *w.UsedPercent
				res.WeeklyUsedPercent = &v
			}
		}
	}
}

func appendReason(cur, add string) string {
	if strings.TrimSpace(cur) == "" {
		return add
	}
	return cur + "；" + add
}

func recheckKey(providerKey, accountID string) string {
	return providerKey + ":" + strings.ToLower(accountID)
}

// ParseBoolParam HTTP 查询参数布尔值解析。
func ParseBoolParam(r *http.Request, key string) bool {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return false
	}
	b, _ := strconv.ParseBool(raw)
	return b
}
