package codex

// Codex 额度查询服务（对齐 .NET CodexQuotaService：ICodexQuotaService + IAccountQuotaProvider）。
// 数据来自 chatgpt.com/backend-api/wham/usage；结果 30s 缓存 + 按账号 single-flight；
// 401 经凭据恢复链刷新一次后重试；成功结果持久化并做自动禁用判定。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// usageEndpoint wham/usage 端点（生产常量；测试可替换）。
var usageEndpoint = "https://chatgpt.com/backend-api/wham/usage"

// QuotaResultCacheTtl 结果缓存时长（防抖：非强制刷新走缓存）。
const QuotaResultCacheTtl = 30 * time.Second

// QuotaInfo 额度查询结果（对齐 CodexQuotaInfo）。上游只暴露 used_percent，无绝对值。
type QuotaInfo struct {
	Success              bool
	UpstreamUnauthorized bool
	// Error 失败原因（Success=false 时）；空串表示无。
	Error        string
	PlanType     string
	Windows      []QuotaWindow
	FiveHourUsed *float64
	WeeklyUsed   *float64
	RawJSON      string
	CheckedAt    time.Time
}

// QuotaService 额度查询服务。
type QuotaService struct {
	Writer *sql.DB
	Reader dbQuerier
	// HTTP 上游请求客户端（nil = http.DefaultClient）。
	HTTP        *http.Client
	Network     netpolicy.BoundClientFactory
	Versions    VersionResolver
	Refresher   *CredentialRefresher
	Invalidator *oauthcore.InvalidationService
	State       *oauthcore.StateWriter
	Logger      *slog.Logger
	Now         func() time.Time
	// Endpoint 用量端点（空 = usageEndpoint；测试可替换）。
	Endpoint string
	// Timeout 单请求预算（0 = 30s）。
	Timeout time.Duration
	// Invalidate 结果持久化/启停变更后的缓存失效钩子（可空）。
	Invalidate func()
	// AutoDisableDisabled 关闭自动禁用（测试/运维用）。
	AutoDisableDisabled bool
	// Pricing 额度周期成本估算用的定价服务（nil = 不估算成本）。
	Pricing PeriodPricing
	// OnQuotaPersisted 真实查询上游额度并完成持久化后的回调（在释放账号 single-flight 锁之后触发，可空）。
	OnQuotaPersisted func(accountID string, info *QuotaInfo, observedAt time.Time)

	mu    sync.Mutex
	cache map[string]quotaCacheEntry
	locks *oauthcore.KeyedLock
}

type quotaCacheEntry struct {
	info    *QuotaInfo
	expires time.Time
}

// NewQuotaService 创建额度服务。
func NewQuotaService(writer *sql.DB, reader dbQuerier, versions VersionResolver, refresher *CredentialRefresher,
	invalidator *oauthcore.InvalidationService, state *oauthcore.StateWriter, logger *slog.Logger) *QuotaService {
	return &QuotaService{
		Writer: writer, Reader: reader, HTTP: http.DefaultClient, Versions: versions, Refresher: refresher,
		Invalidator: invalidator, State: state, Logger: logger,
		cache: map[string]quotaCacheEntry{}, locks: &oauthcore.KeyedLock{}, Timeout: 30 * time.Second,
	}
}

func (s *QuotaService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *QuotaService) invalidate() {
	if s.Invalidate != nil {
		s.Invalidate()
	}
}

// ParseCachedQuota 解析库内缓存的原始响应（对齐 ParseCachedQuota）。
// observedAt 为空时重置时间置空（缓存不知道当时的观测时刻）。
func ParseCachedQuota(rawJSON string, observedAt *time.Time) *QuotaInfo {
	if strings.TrimSpace(rawJSON) == "" {
		return nil
	}
	r := ParseUsage(rawJSON, observedAt)
	if observedAt == nil {
		for i := range r.Windows {
			r.Windows[i].ResetAtUTC = nil
		}
	}
	return &QuotaInfo{
		Success:  len(r.Windows) > 0,
		PlanType: r.PlanType,
		RawJSON:  rawJSON,
		Windows:  r.Windows,
	}
}

func firstWindowByID(windows []QuotaWindow, id string) *float64 {
	for i := range windows {
		if windows[i].ID == id {
			return windows[i].UsedPercent
		}
	}
	return nil
}

// Query 按账号查询额度：非强制刷新先走 30s 缓存，未命中则按账号 single-flight 请求上游。
func (s *QuotaService) Query(ctx context.Context, accountID string, forceRefresh bool) (*QuotaInfo, error) {
	account, err := loadCodexAccount(ctx, s.Reader, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return &QuotaInfo{Success: false, Error: "账号不存在", CheckedAt: s.now()}, nil
	}
	return s.QueryAccount(ctx, account, forceRefresh)
}

// QueryAccount 对已加载的账号查询额度（account 可能来自元数据缓存的旧快照：
// 持久化只写本次变更的两列，不整行回写，避免把后台刷新刚写入的令牌回滚成旧值）。
func (s *QuotaService) QueryAccount(ctx context.Context, account *domain.CodexAccount, forceRefresh bool) (*QuotaInfo, error) {
	cacheKey := "codex-quota-" + strings.ToLower(account.Id)
	if !forceRefresh {
		if info := s.cached(cacheKey); info != nil {
			return info, nil
		}
	}
	release, err := s.locks.Acquire(ctx, cacheKey)
	if err != nil {
		return nil, err
	}
	locked := true
	unlock := func() {
		if locked {
			locked = false
			release()
		}
	}
	defer unlock()
	// 二次检查缓存（等待期间可能已被并发填充）。
	if !forceRefresh {
		if info := s.cached(cacheKey); info != nil {
			return info, nil
		}
	}

	info := s.queryUpstream(ctx, account, true)

	// 失败响应不覆盖上一次成功额度，避免「刷新时间已更新但额度窗口为空」。
	var persistedAt time.Time
	persisted := false
	if info.Success {
		persistedAt = s.persist(ctx, account, info)
		persisted = !persistedAt.IsZero()
	}
	if info.UpstreamUnauthorized {
		// 401 必须清除旧成功结果，避免后续查询继续使用失效凭证的额度。
		s.mu.Lock()
		delete(s.cache, cacheKey)
		s.mu.Unlock()
	} else {
		s.mu.Lock()
		s.cache[cacheKey] = quotaCacheEntry{info: info, expires: s.now().Add(QuotaResultCacheTtl)}
		s.mu.Unlock()
	}
	unlock()
	if persisted && s.OnQuotaPersisted != nil {
		s.OnQuotaPersisted(account.Id, info, persistedAt)
	}
	return info, nil
}

func (s *QuotaService) cached(key string) *QuotaInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.cache[key]
	if !ok || !s.now().Before(e.expires) {
		return nil
	}
	return e.info
}

// persist 持久化（仅两列）+ 自动禁用判定；成功落库返回持久化时刻，失败返回零值。
func (s *QuotaService) persist(ctx context.Context, account *domain.CodexAccount, info *QuotaInfo) time.Time {
	checkedAt := s.now()
	if _, err := s.Writer.ExecContext(ctx,
		"UPDATE CodexAccounts SET LastQuotaRawJson=?, LastQuotaCheckedAt=? WHERE Id=? COLLATE NOCASE",
		info.RawJSON, domain.FormatDbTime(checkedAt), account.Id); err != nil {
		s.warn("Persist codex quota result failed for account", "accountId", account.Id, "error", err)
		return time.Time{}
	}
	// 额度周期观察：失败只告警不影响额度结果；取消照常上抛（对齐 .NET catch 过滤）。
	if err := ObserveQuotaPeriods(ctx, s.Writer, account.Id, account.LinkedSiteId, info, checkedAt, s.Pricing); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			s.warn("Codex quota period observation canceled", "accountId", account.Id, "error", err)
		} else {
			s.warn("保存 Codex 额度周期失败", "accountId", account.Id, "error", err)
		}
	}
	// 额度快照已变更，失效账号列表缓存，避免巡检读到旧 LastQuotaCheckedAt 导致缓存策略误判。
	s.invalidate()

	if s.AutoDisableDisabled || !account.IsEnabled {
		return checkedAt
	}
	// 任一额度窗口达到阈值都应触发禁用：取所有窗口中的最大值。
	maxPercent := maxUsedPercent(info)
	if maxPercent == nil {
		return checkedAt
	}
	var threshold int
	if err := s.Reader.QueryRowContext(ctx, "SELECT CodexAutoDisableThresholdPercent FROM SystemRuntimeSettings WHERE Id=1").Scan(&threshold); err != nil {
		s.warn("Read auto-disable threshold failed", "error", err)
		return checkedAt
	}
	if *maxPercent >= float64(threshold) {
		reason := fmt.Sprintf("额度使用 %.1f%% 达到全局阈值 %d", *maxPercent, threshold)
		s.SetEnabled(ctx, account, false, "quota-threshold")
		s.warn("Codex account auto-disabled", "accountId", account.Id, "reason", reason)
	}
	return checkedAt
}

func maxUsedPercent(info *QuotaInfo) *float64 {
	var best *float64
	for i := range info.Windows {
		p := info.Windows[i].UsedPercent
		if p == nil {
			continue
		}
		if best == nil || *p > *best {
			best = p
		}
	}
	return best
}

// queryUpstream 请求上游额度；401 时经凭据恢复链刷新一次后重试（allowTokenRefresh=false 防递归）。
func (s *QuotaService) queryUpstream(ctx context.Context, account *domain.CodexAccount, allowTokenRefresh bool) *QuotaInfo {
	info := &QuotaInfo{CheckedAt: s.now()}
	if account.AccessToken == nil || *account.AccessToken == "" {
		info.Error = "账号无 access_token"
		return info
	}
	var version VersionInfo
	if s.Versions != nil {
		version, _ = s.Versions.Resolve(ctx)
	}
	endpoint := s.Endpoint
	if endpoint == "" {
		endpoint = usageEndpoint
	}
	body, status, err := s.do(ctx, endpoint, account, version)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	if status == http.StatusUnauthorized {
		if allowTokenRefresh && account.RefreshToken != nil && *account.RefreshToken != "" {
			refreshed, rerr := s.Refresher.RefreshForAccount(ctx, account.Id, *account.AccessToken)
			if rerr != nil {
				// 刷新被确定性拒绝 → 失效这份凭据（对齐 .NET OAuthRefreshRefusedException 分支）。
				var refused *oauthcore.RefreshRefusedError
				if errors.As(rerr, &refused) {
					s.invalidateCredential(ctx, account)
				}
				info.UpstreamUnauthorized = true
				info.Error = "上游 HTTP 401，凭证刷新失败，请检查后重试：" + rerr.Error()
				return info
			}
			if refreshed == "" {
				info.UpstreamUnauthorized = true
				info.Error = "凭证刷新未完成，请稍后重试"
				return info
			}
			current, lerr := loadCodexAccount(ctx, s.Reader, account.Id)
			if lerr != nil || current == nil || current.AccessToken == nil || *current.AccessToken != refreshed {
				info.UpstreamUnauthorized = true
				info.Error = "上游 HTTP 401，账号凭证已更新，请重试"
				return info
			}
			return s.queryUpstream(ctx, current, false)
		}
		// 无法刷新（或重试后仍 401）：失效这份凭据。
		info.UpstreamUnauthorized = true
		s.invalidateCredential(ctx, account)
		info.Error = "上游返回 401"
		return info
	}
	if status < 200 || status >= 300 {
		// 非 401 失败：保留原始响应体供面板诊断。
		info.RawJSON = body
		info.Error = fmt.Sprintf("上游返回 %d", status)
		return info
	}
	info.RawJSON = body
	observed := info.CheckedAt
	r := ParseUsage(body, &observed)
	info.PlanType = r.PlanType
	info.Windows = r.Windows
	info.FiveHourUsed = firstWindowByID(r.Windows, "five-hour")
	info.WeeklyUsed = firstWindowByID(r.Windows, "weekly")
	info.Success = true
	return info
}

// do 发送额度请求；返回响应体与状态码。
func (s *QuotaService) do(ctx context.Context, endpoint string, account *domain.CodexAccount, version VersionInfo) (string, int, error) {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+*account.AccessToken)
	if version.UserAgent != "" {
		req.Header.Set("User-Agent", version.UserAgent)
	}
	req.Header.Set("Originator", "codex_cli_rs")
	if account.AccountId != nil && *account.AccountId != "" {
		req.Header.Set("Chatgpt-Account-Id", *account.AccountId)
	}
	client := s.HTTP
	if s.Network != nil && strings.TrimSpace(account.Id) != "" {
		client = &http.Client{
			Transport: s.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: VendorKey, AccountID: account.Id}, "quota"),
			Timeout:   timeout,
		}
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("codex quota: 请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return "", resp.StatusCode, fmt.Errorf("codex quota: 读取响应失败: %w", err)
	}
	return string(raw), resp.StatusCode, nil
}

// invalidateCredential 用发送时的令牌失效凭据。底座的条件写以「库内令牌 == 发送时令牌」
// 为前提：若令牌已被刷新替换，条件不匹配、不禁用新凭据（仅否定实际发送的那份）。
func (s *QuotaService) invalidateCredential(ctx context.Context, account *domain.CodexAccount) {
	if s.Invalidator == nil || account.AccessToken == nil {
		return
	}
	// 重新读取以拿当前的 RefreshToken / LastRefreshAtKey（account 可能是旧快照）。
	current, err := loadCodexAccount(ctx, s.Reader, account.Id)
	if err != nil || current == nil {
		return
	}
	snapshot := oauthcore.NewCredentialSnapshot("codex", strings.ToLower(current.Id), strings.ToLower(current.LinkedSiteId),
		*account.AccessToken, current.RefreshToken, dbTimeToTime(current.LastRefreshAt), formatKey(current.LastRefreshAt))
	if err := s.Invalidator.Invalidate(ctx, *account.AccessToken, snapshot); err != nil {
		s.warn("Invalidate codex credential after quota 401 failed", "accountId", account.Id, "error", err)
	}
	s.invalidate()
}

// dbTimeToTime DbTime 指针 → time 指针。
func dbTimeToTime(t *domain.DbTime) *time.Time {
	if t == nil {
		return nil
	}
	v := t.Time
	return &v
}

func formatKey(t *domain.DbTime) *string {
	if t == nil {
		return nil
	}
	s := domain.FormatDbTime(t.Time)
	return &s
}

func (s *QuotaService) warn(msg string, args ...any) {
	if s.Logger != nil {
		s.Logger.Warn(msg, args...)
	}
}

// SetEnabled 启用/禁用账号并同步隐藏站点。reason 决定走哪条资格路径：
//   - "quota-threshold" / "quota-recovered"：配额状态写入（尊重手动禁用/冷却/需重登等）
//   - "feature-toggle-on"：显式启用并清除特性禁用标记
//   - 其他：直接写启用态（feature-toggle-off 记录 DisabledByFeatureToggle=原启用态）
func (s *QuotaService) SetEnabled(ctx context.Context, account *domain.CodexAccount, enabled bool, reason string) {
	lower := strings.ToLower(reason)
	switch {
	case enabled && lower == "quota-recovered", !enabled && lower == "quota-threshold":
		if _, err := s.State.Change(ctx, "codex", account.Id, enabled, ""); err != nil {
			s.warn("Quota state change failed", "accountId", account.Id, "error", err)
			return
		}
		s.invalidate()
		return
	case enabled:
		if _, err := s.State.Enable(ctx, "codex", account.Id, lower == "feature-toggle-on", false); err != nil {
			s.warn("Enable failed", "accountId", account.Id, "error", err)
			return
		}
		s.invalidate()
		return
	}
	// 直接写。
	var disabledByFeature int
	if lower == "feature-toggle-off" && account.IsEnabled {
		disabledByFeature = 1
	}
	if _, err := s.Writer.ExecContext(ctx,
		"UPDATE CodexAccounts SET IsEnabled=?, DisabledByFeatureToggle=? WHERE Id=? COLLATE NOCASE",
		boolToInt(enabled), disabledByFeature, account.Id); err != nil {
		s.warn("SetEnabled failed", "accountId", account.Id, "error", err)
		return
	}
	s.setLinkedSiteEnabled(ctx, account.LinkedSiteId, enabled)
	s.invalidate()
}

// setLinkedSiteEnabled 站点启停与账号同步（值未变则不写）。
func (s *QuotaService) setLinkedSiteEnabled(ctx context.Context, linkedSiteID string, enabled bool) {
	if linkedSiteID == "" {
		return
	}
	if _, err := s.Writer.ExecContext(ctx,
		"UPDATE Sites SET IsEnabled=? WHERE Id=? COLLATE NOCASE AND IsEnabled<>?", boolToInt(enabled), linkedSiteID, boolToInt(enabled)); err != nil {
		s.warn("Set linked site enabled failed", "siteId", linkedSiteID, "error", err)
	}
}

// ApplyFeatureToggle OAuth 总开关切换：开 → 按资格恢复（特性恢复）；关 → 全部禁用并标记特性禁用。
func (s *QuotaService) ApplyFeatureToggle(ctx context.Context, enabled bool) error {
	rows, err := s.Reader.QueryContext(ctx, "SELECT Id, IsEnabled, LinkedSiteId FROM CodexAccounts")
	if err != nil {
		return err
	}
	type row struct {
		id, linkedSiteID string
		isEnabled        bool
	}
	var accounts []row
	for rows.Next() {
		var r row
		var en int
		if err := rows.Scan(&r.id, &en, &r.linkedSiteID); err != nil {
			rows.Close()
			return err
		}
		r.isEnabled = en == 1
		accounts = append(accounts, r)
	}
	rows.Close()

	for _, a := range accounts {
		if enabled {
			if _, err := s.State.Enable(ctx, "codex", a.id, true, true); err != nil {
				s.warn("Feature restore failed", "accountId", a.id, "error", err)
			}
			// 需重登账号：仅清除特性禁用标记（开关开启时），不启用。
			if _, err := s.Writer.ExecContext(ctx, `UPDATE CodexAccounts SET DisabledByFeatureToggle=0
				WHERE Id=? COLLATE NOCASE AND RequiresReauth=1 AND DisabledByFeatureToggle=1
				  AND (SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1)=1`, a.id); err != nil {
				s.warn("Clear feature flag failed", "accountId", a.id, "error", err)
			}
			continue
		}
		if _, err := s.Writer.ExecContext(ctx,
			"UPDATE CodexAccounts SET IsEnabled=0, DisabledByFeatureToggle=CASE WHEN IsEnabled=1 OR DisabledByFeatureToggle=1 THEN 1 ELSE 0 END WHERE Id=? COLLATE NOCASE", a.id); err != nil {
			s.warn("Feature disable failed", "accountId", a.id, "error", err)
			continue
		}
		s.setLinkedSiteEnabled(ctx, a.linkedSiteID, false)
	}
	s.invalidate()
	return nil
}
