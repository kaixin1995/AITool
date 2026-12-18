package codex

// Codex 周额度刷新时间自动固定服务（简短会话锚定）：
// Codex 周额度窗口（weekly，604800s）采用首次会话激活的滚动窗口机制——周额度刷新后
//（包括原定周期到期刷新、官方突然提前刷新或存量闲置未激活账号），若一直无实际会话，
// 上游返回的 used_percent=0 且 reset_at 会持续随查询时刻顺延为 now+7d。
//
// 本服务通过两条通道自动发现顺延态并发送一次极简 Responses 会话，将下一次周刷新时间锚定：
//   1) 后台准点监控与兜底巡航（weekly-anchor-watch，每 60s 心跳）：
//      - 已知 weekly.ResetAtUTC 到期时在 1 分钟内准点穿透缓存刷新并固定（零顺延）；
//      - 存量已处于未锚定顺延态的启用账号立即复核并固定；
//      - 未开启常规自动巡检或开启长缓存时，按兜底周期（≥30m）主动查额度以捕获官方突然刷新。
//   2) 真实额度查询联动钩子（OnQuotaPersisted）：
//      - 常规巡检、40-60 分钟恢复复查或手动刷新额度一旦查到官方突然刷新进入顺延态，
//        经去重异步队列立即跟进固定，不阻塞调用方也不与 QuotaService 锁重入。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	// WeeklyAnchorWatchInterval 后台准点监控与兜底巡航心跳间隔。
	WeeklyAnchorWatchInterval = time.Minute

	weeklyAnchorFreshWindowTolerance = 300 * time.Second
	weeklyAnchorSameResetTolerance   = 300 * time.Second
	weeklyAnchorMinAutoInterval      = 10 * time.Minute
	weeklyAnchorFailBackoff          = 5 * time.Minute
	weeklyAnchorFallbackPollMin      = 30 * time.Minute
	weeklyAnchorUsageGrace           = 2 * time.Minute
	weeklyAnchorDefaultTimeoutSec    = 45
	weeklyAnchorMaxCandidates        = 2
	weeklyAnchorErrorMaxRunes        = 500
	weeklyAnchorUsageSource          = "codex-weekly-anchor"
	weeklyAnchorReenableHysteresis   = 8
)

// AnchorSessionRequest 极简锚定会话转发入参（解耦 proxy/inbound）。
type AnchorSessionRequest struct {
	Target                   *metadata.RouteTarget
	RawBody                  []byte
	TimeoutSeconds           int
	StreamIdleTimeoutSeconds int
}

// AnchorSessionResponse 极简锚定会话转发结果。
type AnchorSessionResponse struct {
	Success             bool
	StatusCode          int
	ErrorMessage        string
	InputTokens         int64
	CachedTokens        int64
	OutputTokens        int64
	IsStreamInterrupted bool
	FirstTokenMs        int64
	StreamDurationMs    int64
	TotalDurationMs     int64
}

// AnchorSessionExecutor 单目标会话转发端口（由 internal/proxywiring 基于 inbound.ForwardTarget 适配）。
type AnchorSessionExecutor interface {
	ExecuteAnchorSession(ctx context.Context, req AnchorSessionRequest) AnchorSessionResponse
}

// WeeklyAnchorService Codex 周额度刷新时间自动固定服务。
type WeeklyAnchorService struct {
	Writer        *sql.DB
	Reader        dbQuerier
	Quota         *QuotaService
	ModelFetcher  *ModelFetcher
	ModelRecovery *oauthcore.ModelRefetch
	Catalog       *ModelCatalog
	Executor      AnchorSessionExecutor
	RecordUsage   func(entry *domain.ProxyUsageLog)
	Network       netpolicy.BoundClientFactory
	Invalidate    func()
	Logger        *slog.Logger
	Now           func() time.Time

	locks oauthcore.KeyedLock

	failMu         sync.Mutex
	failAt         map[string]time.Time
	pollCooldownAt map[string]time.Time
	queueMu        sync.Mutex
	queued         map[string]struct{}
	queueCh        chan string

	workerMu     sync.Mutex
	workerCancel context.CancelFunc
}

// NewWeeklyAnchorService 构造周额度锚定服务。
func NewWeeklyAnchorService(
	writer *sql.DB,
	reader dbQuerier,
	quota *QuotaService,
	models *ModelFetcher,
	recovery *oauthcore.ModelRefetch,
	executor AnchorSessionExecutor,
	recordUsage func(entry *domain.ProxyUsageLog),
	network netpolicy.BoundClientFactory,
	invalidate func(),
	logger *slog.Logger,
) *WeeklyAnchorService {
	if logger == nil {
		logger = slog.Default()
	}
	return &WeeklyAnchorService{
		Writer:        writer,
		Reader:        reader,
		Quota:         quota,
		ModelFetcher:  models,
		ModelRecovery: recovery,
		Catalog:       NewModelCatalog(nil),
		Executor:      executor,
		RecordUsage:   recordUsage,
		Network:       network,
		Invalidate:    invalidate,
		Logger:         logger,
		failAt:         map[string]time.Time{},
		pollCooldownAt: map[string]time.Time{},
		queued:         map[string]struct{}{},
		queueCh:        make(chan string, 64),
	}
}

func (s *WeeklyAnchorService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *WeeklyAnchorService) invalidateCache() {
	if s.Invalidate != nil {
		s.Invalidate()
	}
}

// Start 启动异步响应额度查询钩子的后台 worker（幂等）。
func (s *WeeklyAnchorService) Start(ctx context.Context) {
	s.workerMu.Lock()
	if s.workerCancel != nil {
		s.workerMu.Unlock()
		return
	}
	wctx, cancel := context.WithCancel(ctx)
	s.workerCancel = cancel
	s.workerMu.Unlock()

	go func() {
		for {
			select {
			case <-wctx.Done():
				return
			case accountID := <-s.queueCh:
				s.clearQueued(accountID)
				s.processQueuedAccount(wctx, accountID)
			}
		}
	}()
}

// Stop 停止异步 worker。
func (s *WeeklyAnchorService) Stop() {
	s.workerMu.Lock()
	cancel := s.workerCancel
	s.workerCancel = nil
	s.workerMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// NotifyQuotaObserved 在真实额度查询落盘后被调用：快速预判周窗口是否处于 0% 完整倒计时顺延态，
// 命中时向去重队列异步投递（不阻塞调用方，不与 QuotaService 单飞锁重入）。
func (s *WeeklyAnchorService) NotifyQuotaObserved(accountID string, info *QuotaInfo, observedAt time.Time) {
	if s == nil || info == nil || !info.Success || strings.TrimSpace(accountID) == "" {
		return
	}
	w := findWeeklyWindow(info)
	if w == nil || !isFreshIdleWeeklyWindow(w, observedAt) {
		return
	}
	s.enqueue(accountID)
}

// TriggerCheckAsync 异步触发对指定账号的周额度锚定检查（账号设置切换为开启后调用）。
func (s *WeeklyAnchorService) TriggerCheckAsync(accountID string) {
	if s == nil || strings.TrimSpace(accountID) == "" {
		return
	}
	s.enqueue(accountID)
}

func (s *WeeklyAnchorService) enqueue(accountID string) {
	key := strings.ToLower(strings.TrimSpace(accountID))
	if key == "" {
		return
	}
	s.queueMu.Lock()
	if _, dup := s.queued[key]; dup {
		s.queueMu.Unlock()
		return
	}
	s.queued[key] = struct{}{}
	s.queueMu.Unlock()

	select {
	case s.queueCh <- accountID:
	default:
		s.clearQueued(accountID)
	}
}

func (s *WeeklyAnchorService) clearQueued(accountID string) {
	key := strings.ToLower(strings.TrimSpace(accountID))
	s.queueMu.Lock()
	delete(s.queued, key)
	s.queueMu.Unlock()
}

func (s *WeeklyAnchorService) processQueuedAccount(ctx context.Context, accountID string) {
	if ctx.Err() != nil || s.Executor == nil || s.Quota == nil {
		return
	}
	attemptCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	settings, ok, err := s.loadRuntimeSettings(attemptCtx)
	if err != nil || !ok || !settings.CodexFeaturesEnabled {
		return
	}
	acct, err := loadAccountById(attemptCtx, s.Reader, accountID)
	if err != nil || acct == nil {
		return
	}
	now := s.now()
	if !isAccountEligibleForAutoAnchor(acct, settings, now) || s.inFailBackoff(acct.Id, now) {
		return
	}

	var info *QuotaInfo
	var observedAt time.Time
	if acct.LastQuotaRawJson != nil && acct.LastQuotaCheckedAt != nil && now.Sub(acct.LastQuotaCheckedAt.Time) <= 2*time.Minute {
		obs := acct.LastQuotaCheckedAt.Time.UTC()
		info = ParseCachedQuota(*acct.LastQuotaRawJson, &obs)
		observedAt = obs
	}
	if info == nil || !info.Success {
		fresh, qerr := s.Quota.QueryAccount(attemptCtx, acct, false)
		if qerr != nil || fresh == nil || !fresh.Success {
			return
		}
		info = fresh
		observedAt = fresh.CheckedAt.UTC()
	}
	s.tryRecoverQuotaDisabledAccount(attemptCtx, acct, info, settings)
	_, _, _ = s.AnchorIfNeeded(attemptCtx, acct.Id, info, observedAt, false)
}

// WatchTick 后台每分钟心跳：
//   - 分支 A：已知周窗口 ResetAtUTC 已到期 → 准点穿透缓存刷新额度，必要时恢复额度自动禁用，立即锚定；
//   - 分支 B：本地最新快照已显示未锚定顺延态 → 真实复核并锚定；
//   - 分支 C：无快照或距上次查额度超过兜底巡航间隔（≥30m）→ 主动查额度以发现官方突然刷新。
func (s *WeeklyAnchorService) WatchTick(ctx context.Context) error {
	if s == nil || s.Executor == nil || s.Quota == nil {
		return nil
	}
	settings, ok, err := s.loadRuntimeSettings(ctx)
	if err != nil || !ok || !settings.CodexFeaturesEnabled {
		return err
	}
	accounts, err := listProvisionAccounts(ctx, s.Reader)
	if err != nil {
		return err
	}
	now := s.now()
	fallbackPoll := time.Duration(settings.CodexInspectionIntervalSeconds) * time.Second
	if fallbackPoll < weeklyAnchorFallbackPollMin {
		fallbackPoll = weeklyAnchorFallbackPollMin
	}

	for _, acct := range accounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isAccountEligibleForAutoAnchor(acct, settings, now) || s.inFailBackoff(acct.Id, now) || s.inPollCooldown(acct.Id, now) {
			continue
		}

		var cachedInfo *QuotaInfo
		var cachedWeekly *QuotaWindow
		var knownResetAt *time.Time
		if acct.LastQuotaRawJson != nil && strings.TrimSpace(*acct.LastQuotaRawJson) != "" && acct.LastQuotaCheckedAt != nil {
			obs := acct.LastQuotaCheckedAt.Time.UTC()
			cachedInfo = ParseCachedQuota(*acct.LastQuotaRawJson, &obs)
			cachedWeekly = findWeeklyWindow(cachedInfo)
			if cachedWeekly != nil && cachedWeekly.ResetAtUTC != nil {
				t := cachedWeekly.ResetAtUTC.UTC()
				knownResetAt = &t
			}
		}
		// 仅在无有效缓存快照时回退使用历史 AnchoredWeeklyResetAt；
		// 若有效缓存快照已明确不含周窗口，则不再用过期历史锚点反复触发 scheduled-reset-due。
		hasValidCachedSnapshot := cachedInfo != nil && cachedInfo.Success
		if knownResetAt == nil && !hasValidCachedSnapshot && acct.AnchoredWeeklyResetAt != nil {
			t := acct.AnchoredWeeklyResetAt.Time.UTC()
			knownResetAt = &t
		}

		// 分支 A：原定周额度刷新时刻已到 → 准点强制拉取最新额度并固定。
		if knownResetAt != nil && !knownResetAt.After(now) {
			s.refreshAndAnchor(ctx, acct, settings, now, "scheduled-reset-due")
			continue
		}

		// 分支 B：已有近期快照且显示处于未锚定顺延态（例如刚开启开关或首次导入后查过额度）。
		if cachedInfo != nil && acct.LastQuotaCheckedAt != nil {
			threshold := effectiveDisableThreshold(acct, settings)
			dec, _ := s.evaluateWeeklyWindowNeed(ctx, acct, cachedInfo, acct.LastQuotaCheckedAt.Time.UTC(), threshold, now)
			if dec == anchorExecute {
				s.refreshAndAnchor(ctx, acct, settings, now, "idle-drift-detected")
				continue
			}
			if dec == anchorAbsorbExistingUsage && cachedWeekly != nil && cachedWeekly.ResetAtUTC != nil {
				_ = s.persistAbsorbedReset(ctx, acct.Id, cachedWeekly.ResetAtUTC.UTC())
				continue
			}
		}

		// 分支 C：无快照或距上次查额度超过兜底巡航间隔 → 主动查额度捕获官方突然刷新。
		if acct.LastQuotaCheckedAt == nil || now.Sub(acct.LastQuotaCheckedAt.Time.UTC()) >= fallbackPoll {
			s.refreshAndAnchor(ctx, acct, settings, now, "sudden-reset-poll")
		}
	}
	return nil
}

func (s *WeeklyAnchorService) refreshAndAnchor(ctx context.Context, acct *domain.CodexAccount, settings weeklyAnchorSettings, now time.Time, reason string) {
	attemptCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	fresh, err := s.Quota.QueryAccount(attemptCtx, acct, true)
	if err != nil || fresh == nil || !fresh.Success {
		s.recordFailure(acct.Id, now)
		if s.Logger != nil {
			errMsg := ""
			if err != nil {
				errMsg = err.Error()
			} else if fresh != nil {
				errMsg = fresh.Error
			}
			s.Logger.Warn("Codex 周额度锚定前查询额度失败", "accountId", acct.Id, "reason", reason, "error", errMsg)
		}
		return
	}

	// 若账号此前因额度达阈值被自动禁用且当前额度已恢复低于滞回阈值，同步恢复启用。
	s.tryRecoverQuotaDisabledAccount(attemptCtx, acct, fresh, settings)

	freshNow := s.now()
	freshWeekly := findWeeklyWindow(fresh)
	if freshWeekly == nil {
		if acct.AnchoredWeeklyResetAt != nil && !acct.AnchoredWeeklyResetAt.Time.UTC().After(freshNow) {
			if cerr := s.clearExpiredAnchoredReset(attemptCtx, acct.Id); cerr != nil && s.Logger != nil {
				s.Logger.Warn("清理已过期失效的 Codex 周额度锚点失败", "accountId", acct.Id, "error", cerr)
			}
		}
		s.recordPollCooldown(acct.Id, freshNow)
		return
	}
	if freshWeekly.ResetAtUTC == nil || !freshWeekly.ResetAtUTC.UTC().After(freshNow) {
		// 上游重置存在延迟（返回的 reset_at 仍在当前时刻或过去），写入短期轮询冷却避免每分钟高频穿透上游，不污染错误字段。
		s.recordPollCooldown(acct.Id, freshNow)
		return
	}

	_, _, _ = s.AnchorIfNeeded(attemptCtx, acct.Id, fresh, fresh.CheckedAt.UTC(), false)
}

// tryRecoverQuotaDisabledAccount 若账号处于额度自动禁用态且最新额度低于滞回阈值，同步恢复启用。
func (s *WeeklyAnchorService) tryRecoverQuotaDisabledAccount(
	ctx context.Context,
	acct *domain.CodexAccount,
	info *QuotaInfo,
	settings weeklyAnchorSettings,
) bool {
	if s == nil || s.Quota == nil || acct == nil || info == nil || !info.Success {
		return false
	}
	if acct.IsEnabled || acct.ManuallyDisabled || acct.DisabledByFeatureToggle || acct.RequiresReauth || acct.IsQuotaCooling {
		return false
	}
	maxPct := maxUsedPercent(info)
	if maxPct == nil {
		return false
	}
	threshold := effectiveDisableThreshold(acct, settings)
	reenableThreshold := threshold - weeklyAnchorReenableHysteresis
	if reenableThreshold < 1 {
		reenableThreshold = 1
	}
	if *maxPct >= reenableThreshold {
		return false
	}
	s.Quota.SetEnabled(ctx, acct, true, "quota-recovered")
	acct.IsEnabled = true
	return true
}

// AnchorManual 手动立即触发简短会话固定指定 Codex 账号的周刷新时间。
func (s *WeeklyAnchorService) AnchorManual(ctx context.Context, accountID string) (*domain.CodexAccount, error) {
	if s == nil || s.Executor == nil || s.Quota == nil {
		return nil, errors.New("周额度锚定服务未装配")
	}
	acct, err := loadAccountById(ctx, s.Reader, accountID)
	if err != nil {
		return nil, err
	}
	if acct == nil {
		return nil, ErrAccountNotFound
	}
	if acct.RequiresReauth {
		return nil, errors.New("账号登录状态已失效，请先重新授权")
	}
	if acct.AccessToken == nil || strings.TrimSpace(*acct.AccessToken) == "" {
		return nil, errors.New("账号无有效 access_token")
	}
	fresh, err := s.Quota.QueryAccount(ctx, acct, true)
	if err != nil {
		return nil, fmt.Errorf("查询最新额度失败：%w", err)
	}
	if fresh == nil || !fresh.Success {
		msg := "查询最新额度失败"
		if fresh != nil && strings.TrimSpace(fresh.Error) != "" {
			msg = "查询最新额度失败：" + fresh.Error
		}
		return nil, errors.New(msg)
	}
	if findWeeklyWindow(fresh) == nil {
		return nil, errors.New("当前账号未返回周额度窗口，无需固定周刷新时间")
	}
	updated, _, err := s.AnchorIfNeeded(ctx, accountID, fresh, fresh.CheckedAt.UTC(), true)
	return updated, err
}

// AnchorIfNeeded 对单个账号串行执行周额度锚定判定与极简会话发送。
// manual=true 时跳过开关与顺延态判定，直接发送简短会话以锚定周刷新时间。
func (s *WeeklyAnchorService) AnchorIfNeeded(ctx context.Context, accountID string, info *QuotaInfo, observedAt time.Time, manual bool) (*domain.CodexAccount, bool, error) {
	if s == nil || s.Executor == nil {
		return nil, false, errors.New("周额度锚定执行器未装配")
	}
	release, err := s.locks.Acquire(ctx, strings.ToLower(strings.TrimSpace(accountID)))
	if err != nil {
		return nil, false, err
	}
	defer release()

	acct, err := loadAccountById(ctx, s.Reader, accountID)
	if err != nil {
		return nil, false, err
	}
	if acct == nil {
		return nil, false, ErrAccountNotFound
	}
	now := s.now()

	if !manual {
		if s.inFailBackoff(acct.Id, now) {
			return acct, false, nil
		}
		settings, ok, err := s.loadRuntimeSettings(ctx)
		if err != nil || !ok || !isAccountEligibleForAutoAnchor(acct, settings, now) {
			return acct, false, err
		}
		if info == nil || !info.Success {
			return acct, false, nil
		}
		threshold := effectiveDisableThreshold(acct, settings)
		decision, weeklyWin := s.evaluateWeeklyWindowNeed(ctx, acct, info, observedAt, threshold, now)
		switch decision {
		case anchorSkip:
			return acct, false, nil
		case anchorAbsorbExistingUsage:
			if weeklyWin != nil && weeklyWin.ResetAtUTC != nil {
				_ = s.persistAbsorbedReset(ctx, acct.Id, weeklyWin.ResetAtUTC.UTC())
				if reloaded, lerr := loadAccountById(ctx, s.Reader, acct.Id); lerr == nil && reloaded != nil {
					return reloaded, false, nil
				}
			}
			return acct, false, nil
		}
	}

	site, err := loadSiteById(ctx, s.Reader, acct.LinkedSiteId)
	if err != nil {
		return acct, false, err
	}
	if site == nil {
		errMsg := "关联托管站点不存在"
		s.persistFailure(ctx, acct.Id, errMsg, now)
		return acct, false, errors.New(errMsg)
	}

	candidates := s.resolveAnchorCandidates(ctx, acct, site)
	if len(candidates) == 0 {
		errMsg := "未找到可用于锚定会话的 Codex 对话模型"
		s.persistFailure(ctx, acct.Id, errMsg, now)
		return acct, false, errors.New(errMsg)
	}

	timeoutSec := weeklyAnchorDefaultTimeoutSec
	if rtTimeout := s.loadRequestTimeoutSeconds(ctx); rtTimeout > 0 && rtTimeout < timeoutSec {
		timeoutSec = rtTimeout
	}

	var lastResp AnchorSessionResponse
	var chosenModel string
	limit := len(candidates)
	if limit > weeklyAnchorMaxCandidates {
		limit = weeklyAnchorMaxCandidates
	}
	for i := 0; i < limit; i++ {
		cand := candidates[i]
		chosenModel = cand.SiteModelName
		resp := s.executeSingleCandidate(ctx, cand, timeoutSec)
		s.recordAnchorUsageLog(ctx, site.Id, cand, resp)
		lastResp = resp
		if resp.Success {
			break
		}
		// 仅模型不可用类 400/404 尝试下一个候选模型；401/403/429/5xx 直接终止。
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
			break
		}
	}

	if !lastResp.Success {
		errMsg := strings.TrimSpace(lastResp.ErrorMessage)
		if errMsg == "" {
			if lastResp.StatusCode > 0 {
				errMsg = fmt.Sprintf("锚定会话请求失败（HTTP %d）", lastResp.StatusCode)
			} else {
				errMsg = "锚定会话请求失败"
			}
		}
		if chosenModel != "" {
			errMsg = fmt.Sprintf("[%s] %s", chosenModel, errMsg)
		}
		s.persistFailure(ctx, acct.Id, errMsg, now)
		return acct, false, errors.New(errMsg)
	}

	finishedAt := s.now()
	// 立即强制刷新一次额度以拿到上游锁定后的最新 weekly.ResetAtUTC 并更新面板与周期历史。
	postResetAt := finishedAt.Add(time.Duration(weekSeconds) * time.Second)
	if s.Quota != nil {
		if latestAcct, lerr := loadAccountById(ctx, s.Reader, acct.Id); lerr == nil && latestAcct != nil {
			if postInfo, qerr := s.Quota.QueryAccount(ctx, latestAcct, true); qerr == nil && postInfo != nil && postInfo.Success {
				if postW := findWeeklyWindow(postInfo); postW != nil && postW.ResetAtUTC != nil {
					postResetAt = postW.ResetAtUTC.UTC()
				}
			}
		}
	}

	if _, err := s.Writer.ExecContext(ctx,
		`UPDATE CodexAccounts SET AnchoredWeeklyResetAt=?, LastWeeklyAnchorAt=?, LastWeeklyAnchorError=NULL WHERE Id=? COLLATE NOCASE`,
		domain.FormatDbTime(postResetAt), domain.FormatDbTime(finishedAt), acct.Id); err != nil {
		if s.Logger != nil {
			s.Logger.Warn("保存 Codex 周额度锚定状态失败", "accountId", acct.Id, "error", err)
		}
		return acct, true, err
	}
	s.clearFailure(acct.Id)
	s.invalidateCache()
	if s.Logger != nil {
		s.Logger.Info("Codex 周额度刷新时间已通过简短会话固定",
			"accountId", acct.Id, "displayName", acct.DisplayName, "model", chosenModel,
			"anchoredResetAt", postResetAt.Format(time.RFC3339), "manual", manual)
	}
	reloaded, lerr := loadAccountById(ctx, s.Reader, acct.Id)
	if lerr != nil || reloaded == nil {
		return acct, true, nil
	}
	return reloaded, true, nil
}

func (s *WeeklyAnchorService) executeSingleCandidate(ctx context.Context, cand *metadata.RouteTarget, timeoutSec int) AnchorSessionResponse {
	idleSec := timeoutSec * 2
	if idleSec < 120 {
		idleSec = 120
	}
	body := buildAnchorSessionBody(cand.SiteModelName, true)
	resp := s.Executor.ExecuteAnchorSession(ctx, AnchorSessionRequest{
		Target:                   cand,
		RawBody:                  body,
		TimeoutSeconds:           timeoutSec,
		StreamIdleTimeoutSeconds: idleSec,
	})
	if !resp.Success && resp.StatusCode == http.StatusBadRequest {
		// 兼容不接受 reasoning.effort 的非推理模型：移除 reasoning 字段后重试一次。
		fallbackBody := buildAnchorSessionBody(cand.SiteModelName, false)
		resp = s.Executor.ExecuteAnchorSession(ctx, AnchorSessionRequest{
			Target:                   cand,
			RawBody:                  fallbackBody,
			TimeoutSeconds:           timeoutSec,
			StreamIdleTimeoutSeconds: idleSec,
		})
	}
	return resp
}

func buildAnchorSessionBody(modelName string, withLowReasoning bool) []byte {
	payload := map[string]any{
		"model":        modelName,
		"instructions": "Reply with OK only.",
		"input": []map[string]any{
			{
				"type": "message",
				"role": "user",
				"content": []map[string]any{
					{"type": "input_text", "text": "Reply with OK"},
				},
			},
		},
		"stream": false,
		"store":  false,
	}
	if withLowReasoning {
		payload["reasoning"] = map[string]any{"effort": "low"}
	}
	b, _ := json.Marshal(payload)
	return b
}

func (s *WeeklyAnchorService) recordAnchorUsageLog(ctx context.Context, siteID string, cand *metadata.RouteTarget, resp AnchorSessionResponse) {
	status := "fail"
	if resp.Success {
		status = "success"
	}
	var httpCode *int
	if resp.StatusCode > 0 {
		c := resp.StatusCode
		httpCode = &c
	}
	errMsg := ""
	if !resp.Success {
		errMsg = truncateRunes(resp.ErrorMessage, weeklyAnchorErrorMaxRunes)
	}
	entry := &domain.ProxyUsageLog{
		Id:                  newGUIDD(),
		RequestId:           newGUIDD(),
		AccessKeyId:         emptyGUID,
		ProtocolType:        metadata.ProtocolResponses,
		RequestModel:        cand.ExternalModelName,
		AttemptedModel:      cand.SiteModelName,
		TargetSiteId:        siteID,
		Status:              status,
		Source:              weeklyAnchorUsageSource,
		AttemptIndex:        1,
		IsFinalResult:       true,
		FallbackTriggered:   false,
		ErrorMessage:        errMsg,
		HttpStatusCode:      httpCode,
		InputTokens:         int(resp.InputTokens),
		CachedTokens:        int(resp.CachedTokens),
		OutputTokens:        int(resp.OutputTokens),
		TotalTokens:         int(resp.InputTokens + resp.CachedTokens + resp.OutputTokens),
		IsStreaming:         false,
		IsStreamInterrupted: resp.IsStreamInterrupted,
		FirstTokenLatencyMs: int(resp.FirstTokenMs),
		StreamDurationMs:    int(resp.StreamDurationMs),
		TotalDurationMs:     int(resp.TotalDurationMs),
		RequestedAt:         domain.NewDbTime(s.now()),
	}
	if s.RecordUsage != nil {
		s.RecordUsage(entry)
		return
	}
	if s.Writer != nil {
		_, _ = s.Writer.ExecContext(ctx, `INSERT INTO ProxyUsageLogs
			(Id, RequestId, AccessKeyId, ProtocolType, RequestModel, AttemptedModel, TargetSiteId, Status, Source, RetryCount, RateLimitRetries,
			 AttemptIndex, IsFinalResult, FallbackTriggered, ErrorMessage, HttpStatusCode, InputTokens, CachedTokens, OutputTokens, TotalTokens,
			 IsStreaming, IsStreamInterrupted, FirstTokenLatencyMs, StreamDurationMs, TotalDurationMs, ReasoningEffort, RequestedAt)
			VALUES (?,?,?,?,?,?,?,?,?,0,0,1,1,0,?,?,?,?,?,?,0,?,?,?,?,?,?)`,
			entry.Id, entry.RequestId, entry.AccessKeyId, entry.ProtocolType, entry.RequestModel, entry.AttemptedModel, entry.TargetSiteId,
			entry.Status, entry.Source, entry.ErrorMessage, entry.HttpStatusCode, entry.InputTokens, entry.CachedTokens, entry.OutputTokens,
			entry.TotalTokens, boolToInt(entry.IsStreamInterrupted), entry.FirstTokenLatencyMs, entry.StreamDurationMs, entry.TotalDurationMs,
			"", domain.FormatDbTime(entry.RequestedAt.Time))
	}
}

// ---- 模型候选解析 ----

func (s *WeeklyAnchorService) resolveAnchorCandidates(ctx context.Context, acct *domain.CodexAccount, site *domain.Site) []*metadata.RouteTarget {
	// 1. 优先从该隐藏站点已启用的模型映射中选轻量对话模型。
	mapped := s.loadMappedAnchorCandidates(ctx, acct, site)
	if len(mapped) > 0 {
		return mapped
	}
	// 2. 账号未导入映射时：尝试拉取上游可用模型，失败则回退本地计划目录。
	var slugs []string
	if remote := s.fetchRemoteAnchorModels(ctx, acct); len(remote) > 0 {
		for _, m := range remote {
			if isAnchorChatModel(m.Slug) {
				slugs = append(slugs, m.Slug)
			}
		}
	}
	if len(slugs) == 0 {
		catalog := s.Catalog
		if catalog == nil {
			catalog = NewModelCatalog(nil)
		}
		for _, slug := range catalog.GetModelsForPlan(deref(acct.PlanType)) {
			if isAnchorChatModel(slug) {
				slugs = append(slugs, slug)
			}
		}
	}
	sort.SliceStable(slugs, func(i, j int) bool {
		return anchorModelPriority(slugs[i]) < anchorModelPriority(slugs[j])
	})
	out := make([]*metadata.RouteTarget, 0, len(slugs))
	seen := map[string]bool{}
	for _, slug := range slugs {
		low := strings.ToLower(slug)
		if seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, buildAnchorRouteTarget(acct, site, slug, slug, "", "", "", ""))
	}
	return out
}

func (s *WeeklyAnchorService) loadMappedAnchorCandidates(ctx context.Context, acct *domain.CodexAccount, site *domain.Site) []*metadata.RouteTarget {
	rows, err := s.Reader.QueryContext(ctx, `
		SELECT m.RemoteModelName, COALESCE(m.ClientEmulation, ''), COALESCE(m.ExtraHeadersJson, ''), COALESCE(m.EgressProxyUrl, ''),
		       l.ModelName, COALESCE(l.ModelType, 'chat'), COALESCE(l.ClientEmulation, ''), COALESCE(l.ExtraHeadersJson, ''), l.CompatibilityProfileId
		FROM SiteModelMappings m
		INNER JOIN ModelLibraryItems l ON LOWER(l.Id) = LOWER(m.ModelLibraryItemId)
		WHERE LOWER(m.SiteId) = LOWER(?) AND m.IsEnabled = 1 AND l.IsEnabled = 1
	`, site.Id)
	if err != nil {
		return nil
	}
	defer rows.Close()

	type mappedRow struct {
		remoteName, externalName string
		mapEmu, mapHdr, mapProxy string
		libEmu, libHdr           string
		compatProfileID          *string
	}
	var items []mappedRow
	for rows.Next() {
		var r mappedRow
		var modelType string
		var compat sql.NullString
		if err := rows.Scan(&r.remoteName, &r.mapEmu, &r.mapHdr, &r.mapProxy, &r.externalName, &modelType, &r.libEmu, &r.libHdr, &compat); err != nil {
			continue
		}
		if modelType != "" && !strings.EqualFold(modelType, "chat") {
			continue
		}
		if !isAnchorChatModel(r.remoteName) {
			continue
		}
		r.compatProfileID = nullStrPtr(compat)
		items = append(items, r)
	}
	sort.SliceStable(items, func(i, j int) bool {
		return anchorModelPriority(items[i].remoteName) < anchorModelPriority(items[j].remoteName)
	})
	out := make([]*metadata.RouteTarget, 0, len(items))
	for _, it := range items {
		lib := &domain.ModelLibraryItem{ExtraHeadersJson: strPtrIfNonEmpty(it.libHdr)}
		mapping := domain.SiteModelMapping{ExtraHeadersJson: strPtrIfNonEmpty(it.mapHdr)}
		hdrJSON := metadata.MergeExtraHeaders(site.ExtraHeadersJson, lib, mapping)
		emul := metadata.ResolveClientEmulation(it.mapEmu, it.libEmu, site.ClientEmulation, deref(site.ManagedSource))
		compatRules := ""
		if readerDB, ok := s.Reader.(*sql.DB); ok {
			compatRules = metadata.LoadCompatibilityRules(ctx, readerDB, it.compatProfileID)
		}
		out = append(out, buildAnchorRouteTarget(acct, site, it.externalName, it.remoteName, hdrJSON, emul, it.mapProxy, compatRules))
	}
	return out
}

func (s *WeeklyAnchorService) fetchRemoteAnchorModels(ctx context.Context, acct *domain.CodexAccount) []RemoteModel {
	if s.ModelFetcher == nil || acct.AccessToken == nil || strings.TrimSpace(*acct.AccessToken) == "" {
		return nil
	}
	fetcher := s.ModelFetcher
	if s.Network != nil && strings.TrimSpace(acct.Id) != "" {
		fetcher = NewModelFetcher(&http.Client{
			Transport: s.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: VendorKey, AccountID: acct.Id}, "models"),
			Timeout:   modelsBoundTimeout,
		}, s.ModelFetcher.Versions)
	}
	accountID := deref(acct.AccountId)
	if s.ModelRecovery != nil {
		var lastRefreshAt *time.Time
		var lastRefreshKey *string
		if acct.LastRefreshAt != nil {
			t := acct.LastRefreshAt.Time
			lastRefreshAt = &t
			k := domain.FormatDbTime(t)
			lastRefreshKey = &k
		}
		snap := oauthcore.NewCredentialSnapshot(VendorKey, acct.Id, acct.LinkedSiteId, *acct.AccessToken, acct.RefreshToken, lastRefreshAt, lastRefreshKey)
		if res, err := s.ModelRecovery.FetchWithRecovery(ctx, snap, func(fctx context.Context, token string) (any, error) {
			return fetcher.Fetch(fctx, token, accountID)
		}, false); err == nil {
			if list, ok := res.([]RemoteModel); ok {
				return list
			}
		}
		return nil
	}
	list, err := fetcher.Fetch(ctx, *acct.AccessToken, accountID)
	if err != nil {
		return nil
	}
	return list
}

func buildAnchorRouteTarget(acct *domain.CodexAccount, site *domain.Site, externalModel, remoteModel, mergedHeaders, emul, mapProxy, compatRules string) *metadata.RouteTarget {
	if strings.TrimSpace(externalModel) == "" {
		externalModel = remoteModel
	}
	if strings.TrimSpace(mergedHeaders) == "" && site.ExtraHeadersJson != nil {
		mergedHeaders = *site.ExtraHeadersJson
	}
	if strings.TrimSpace(emul) == "" || strings.EqualFold(emul, domain.EmulationNone) {
		emul = metadata.ResolveClientEmulation("", "", site.ClientEmulation, deref(site.ManagedSource))
		if strings.TrimSpace(emul) == "" || strings.EqualFold(emul, domain.EmulationNone) {
			emul = domain.EmulationCodexCli
		}
	}
	egressProxy := deref(site.EgressProxyUrl)
	if strings.TrimSpace(mapProxy) != "" {
		egressProxy = mapProxy
	}
	apiKey := site.ApiKey
	if acct.AccessToken != nil && strings.TrimSpace(*acct.AccessToken) != "" {
		apiKey = *acct.AccessToken
	}
	ms := deref(site.ManagedSource)
	if ms == "" {
		ms = codexManagedSource
	}
	return &metadata.RouteTarget{
		SiteId:                 site.Id,
		ApiKey:                 apiKey,
		CircuitKey:             metadata.BuildCircuitKey(site.Id, "", remoteModel),
		SiteName:               site.Name,
		ManagedSource:          ms,
		ProtocolType:           metadata.ProtocolResponses,
		SupportsOpenAi:         site.SupportsOpenAi,
		SupportsAnthropic:      site.SupportsAnthropic,
		SupportsResponses:      true,
		EndpointPathMode:       site.EndpointPathMode,
		BaseUrl:                site.BaseUrl,
		ExternalModelName:      externalModel,
		UpstreamModelName:      remoteModel,
		SiteModelName:          remoteModel,
		ExtraHeadersJson:       mergedHeaders,
		ClientEmulation:        emul,
		EgressProxyUrl:         egressProxy,
		CompatibilityRulesJson: compatRules,
		AccountIdentity:        &netpolicy.AccountIdentity{ProviderKey: VendorKey, AccountID: acct.Id},
	}
}

// isAnchorChatModel 过滤图片生成与专用审查等非普通对话模型。
func isAnchorChatModel(slug string) bool {
	low := strings.ToLower(strings.TrimSpace(slug))
	if low == "" {
		return false
	}
	if strings.Contains(low, "image") || strings.Contains(low, "audio") || strings.Contains(low, "tts") ||
		strings.Contains(low, "whisper") || strings.Contains(low, "embedding") || strings.Contains(low, "auto-review") ||
		strings.Contains(low, "moderation") {
		return false
	}
	return true
}

// anchorModelPriority 数值越小越优先选择（优先轻量/低消耗模型）。
func anchorModelPriority(slug string) int {
	low := strings.ToLower(strings.TrimSpace(slug))
	switch {
	case strings.Contains(low, "mini") || strings.Contains(low, "nano"):
		return 10
	case strings.Contains(low, "5.6-luna") || strings.Contains(low, "luna"):
		return 20
	case strings.Contains(low, "5.6-terra") || strings.Contains(low, "terra"):
		return 30
	case strings.Contains(low, "5.6-sol") || strings.Contains(low, "sol"):
		return 40
	case strings.Contains(low, "chat"):
		return 50
	default:
		return 100
	}
}

// ---- 判定逻辑与辅助读写 ----

type anchorDecision int

const (
	anchorSkip anchorDecision = iota
	anchorAbsorbExistingUsage
	anchorExecute
)

type weeklyAnchorSettings struct {
	CodexFeaturesEnabled             bool
	CodexInspectionEnabled           bool
	CodexInspectionIntervalSeconds   int
	CodexAutoDisableThresholdPercent int
	CodexWeeklyAnchorEnabled         bool
}

func (s *WeeklyAnchorService) loadRuntimeSettings(ctx context.Context) (weeklyAnchorSettings, bool, error) {
	var st weeklyAnchorSettings
	var feat, insp, anchor int
	err := s.Reader.QueryRowContext(ctx,
		`SELECT CodexFeaturesEnabled, CodexInspectionEnabled, CodexInspectionIntervalSeconds, CodexAutoDisableThresholdPercent, CodexWeeklyAnchorEnabled
		 FROM SystemRuntimeSettings WHERE Id = 1`).
		Scan(&feat, &insp, &st.CodexInspectionIntervalSeconds, &st.CodexAutoDisableThresholdPercent, &anchor)
	if errors.Is(err, sql.ErrNoRows) {
		return st, false, nil
	}
	if err != nil {
		return st, false, err
	}
	st.CodexFeaturesEnabled = feat != 0
	st.CodexInspectionEnabled = insp != 0
	st.CodexWeeklyAnchorEnabled = anchor != 0
	return st, true, nil
}

func (s *WeeklyAnchorService) loadRequestTimeoutSeconds(ctx context.Context) int {
	var sec int
	if err := s.Reader.QueryRowContext(ctx, `SELECT DetectionRequestTimeoutSeconds FROM SystemRuntimeSettings WHERE Id = 1`).Scan(&sec); err == nil && sec > 0 {
		return sec
	}
	return weeklyAnchorDefaultTimeoutSec
}

// EffectiveWeeklyAnchorEnabled 计算单个 Codex 账号是否启用了周刷新时间自动固定。
func EffectiveWeeklyAnchorEnabled(acct *domain.CodexAccount, globalEnabled bool) bool {
	if acct == nil {
		return false
	}
	switch acct.WeeklyAnchorMode {
	case domain.WeeklyAnchorModeEnabled:
		return true
	case domain.WeeklyAnchorModeDisabled:
		return false
	default:
		return globalEnabled
	}
}

func isAccountEligibleForAutoAnchor(acct *domain.CodexAccount, settings weeklyAnchorSettings, now time.Time) bool {
	if acct == nil || !settings.CodexFeaturesEnabled {
		return false
	}
	if !EffectiveWeeklyAnchorEnabled(acct, settings.CodexWeeklyAnchorEnabled) {
		return false
	}
	if acct.ManuallyDisabled || acct.DisabledByFeatureToggle || acct.RequiresReauth {
		return false
	}
	if acct.IsQuotaCooling && acct.QuotaCoolingUntil != nil && acct.QuotaCoolingUntil.Time.After(now) {
		return false
	}
	if acct.AccessToken == nil || strings.TrimSpace(*acct.AccessToken) == "" {
		return false
	}
	return true
}

func effectiveDisableThreshold(acct *domain.CodexAccount, settings weeklyAnchorSettings) float64 {
	if acct != nil && acct.AutoDisableThreshold != nil && *acct.AutoDisableThreshold >= 1 && *acct.AutoDisableThreshold <= 100 {
		return *acct.AutoDisableThreshold
	}
	if settings.CodexAutoDisableThresholdPercent >= 1 && settings.CodexAutoDisableThresholdPercent <= 100 {
		return float64(settings.CodexAutoDisableThresholdPercent)
	}
	return 95
}

func findWeeklyWindow(info *QuotaInfo) *QuotaWindow {
	if info == nil {
		return nil
	}
	for i := range info.Windows {
		if info.Windows[i].ID == "weekly" {
			return &info.Windows[i]
		}
	}
	return nil
}

// isFreshIdleWeeklyWindow 判定 weekly 窗口是否处于「0% 且重置倒计时贴近完整 7 天」的未激活顺延态。
func isFreshIdleWeeklyWindow(w *QuotaWindow, observedAt time.Time) bool {
	if w == nil || w.UsedPercent == nil || *w.UsedPercent > 1e-6 {
		return false
	}
	if w.ResetAtUTC == nil || w.LimitWindowSeconds == nil || *w.LimitWindowSeconds <= 0 {
		return false
	}
	duration := time.Duration(*w.LimitWindowSeconds * float64(time.Second))
	inferredStart := w.ResetAtUTC.UTC().Add(-duration)
	return math.Abs(inferredStart.Sub(observedAt.UTC()).Seconds()) <= weeklyAnchorFreshWindowTolerance.Seconds()
}

func (s *WeeklyAnchorService) evaluateWeeklyWindowNeed(
	ctx context.Context,
	acct *domain.CodexAccount,
	info *QuotaInfo,
	observedAt time.Time,
	disableThreshold float64,
	now time.Time,
) (anchorDecision, *QuotaWindow) {
	w := findWeeklyWindow(info)
	if w == nil {
		return anchorSkip, nil
	}
	// 若其它窗口（如 5 小时窗口）已达自动禁用阈值，暂不发会话。
	if maxPct := maxUsedPercent(info); maxPct != nil && *maxPct >= disableThreshold {
		return anchorSkip, w
	}
	if !isFreshIdleWeeklyWindow(w, observedAt) {
		return anchorSkip, w
	}

	// 护栏 1：若本次 ResetAtUTC 与已锚定周期一致（误差 ≤ 5 分钟），说明未发生新刷新/顺延，直接跳过。
	if acct.AnchoredWeeklyResetAt != nil {
		if math.Abs(w.ResetAtUTC.UTC().Sub(acct.AnchoredWeeklyResetAt.Time.UTC()).Seconds()) <= weeklyAnchorSameResetTolerance.Seconds() {
			return anchorSkip, w
		}
	}

	// 护栏 2：最小自动触发间隔保护（10 分钟），彻底避免异常情况下高频重复请求。
	if acct.LastWeeklyAnchorAt != nil && now.Sub(acct.LastWeeklyAnchorAt.Time.UTC()) < weeklyAnchorMinAutoInterval {
		return anchorSkip, w
	}

	// 护栏 3：检查本新周期起点附近是否已有真实成功调用记录，若有则直接吸收锚点、省去简短会话。
	duration := time.Duration(*w.LimitWindowSeconds * float64(time.Second))
	inferredStart := w.ResetAtUTC.UTC().Add(-duration)
	if s.hasRecentSuccessUsage(ctx, acct.LinkedSiteId, inferredStart.Add(-weeklyAnchorUsageGrace)) {
		return anchorAbsorbExistingUsage, w
	}
	return anchorExecute, w
}

func (s *WeeklyAnchorService) hasRecentSuccessUsage(ctx context.Context, siteID string, since time.Time) bool {
	if strings.TrimSpace(siteID) == "" {
		return false
	}
	var hit int
	err := s.Reader.QueryRowContext(ctx,
		`SELECT 1 FROM ProxyUsageLogs WHERE TargetSiteId = ? COLLATE NOCASE AND Status = 'success' AND RequestedAt >= ? LIMIT 1`,
		siteID, domain.FormatDbTime(since)).Scan(&hit)
	return err == nil && hit == 1
}

func (s *WeeklyAnchorService) persistAbsorbedReset(ctx context.Context, accountID string, resetAt time.Time) error {
	_, err := s.Writer.ExecContext(ctx,
		`UPDATE CodexAccounts SET AnchoredWeeklyResetAt=?, LastWeeklyAnchorError=NULL WHERE Id=? COLLATE NOCASE`,
		domain.FormatDbTime(resetAt), accountID)
	if err == nil {
		s.invalidateCache()
	}
	return err
}

func (s *WeeklyAnchorService) clearExpiredAnchoredReset(ctx context.Context, accountID string) error {
	if s.Writer == nil {
		return nil
	}
	_, err := s.Writer.ExecContext(ctx,
		`UPDATE CodexAccounts SET AnchoredWeeklyResetAt=NULL WHERE Id=? COLLATE NOCASE`,
		accountID)
	if err == nil {
		s.invalidateCache()
	}
	return err
}

func (s *WeeklyAnchorService) persistFailure(ctx context.Context, accountID, errMsg string, now time.Time) {
	msg := truncateRunes(strings.TrimSpace(errMsg), weeklyAnchorErrorMaxRunes)
	if msg == "" {
		msg = "锚定会话失败"
	}
	_, _ = s.Writer.ExecContext(ctx,
		`UPDATE CodexAccounts SET LastWeeklyAnchorError=? WHERE Id=? COLLATE NOCASE`,
		msg, accountID)
	s.recordFailure(accountID, now)
	s.invalidateCache()
	if s.Logger != nil {
		s.Logger.Warn("Codex 周额度锚定简短会话失败", "accountId", accountID, "error", msg)
	}
}

func (s *WeeklyAnchorService) recordFailure(accountID string, now time.Time) {
	key := strings.ToLower(strings.TrimSpace(accountID))
	s.failMu.Lock()
	if s.failAt == nil {
		s.failAt = map[string]time.Time{}
	}
	s.failAt[key] = now
	s.failMu.Unlock()
}

func (s *WeeklyAnchorService) clearFailure(accountID string) {
	key := strings.ToLower(strings.TrimSpace(accountID))
	s.failMu.Lock()
	delete(s.failAt, key)
	delete(s.pollCooldownAt, key)
	s.failMu.Unlock()
}

func (s *WeeklyAnchorService) inFailBackoff(accountID string, now time.Time) bool {
	key := strings.ToLower(strings.TrimSpace(accountID))
	s.failMu.Lock()
	at, ok := s.failAt[key]
	s.failMu.Unlock()
	return ok && now.Sub(at) < weeklyAnchorFailBackoff
}

func (s *WeeklyAnchorService) recordPollCooldown(accountID string, now time.Time) {
	key := strings.ToLower(strings.TrimSpace(accountID))
	s.failMu.Lock()
	if s.pollCooldownAt == nil {
		s.pollCooldownAt = map[string]time.Time{}
	}
	s.pollCooldownAt[key] = now
	s.failMu.Unlock()
}

func (s *WeeklyAnchorService) inPollCooldown(accountID string, now time.Time) bool {
	key := strings.ToLower(strings.TrimSpace(accountID))
	s.failMu.Lock()
	at, ok := s.pollCooldownAt[key]
	s.failMu.Unlock()
	return ok && now.Sub(at) < weeklyAnchorFailBackoff
}

func strPtrIfNonEmpty(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	v := s
	return &v
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
