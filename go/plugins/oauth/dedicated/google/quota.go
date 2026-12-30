package google

// Google 账号额度主动查询（对齐 .NET GoogleAccountQuotaService，ProviderKey="google"）：
// 并行查询 v1internal:fetchAvailableModels（模型级剩余比例，兼容回退）与 v1internal:retrieveUserQuotaSummary
// （含 5 小时与周配额双桶，需 ProjectId），合并解析并持久化；30s 结果缓存 + 按账号 single-flight。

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

// QuotaResultCacheTtl 结果缓存时长（防抖：非强制刷新走缓存）。
const QuotaResultCacheTtl = 30 * time.Second

// QuotaWindow 单个额度窗口（内部口径）。
type QuotaWindow struct {
	ID                 string
	Label              string
	UsedPercent        float64
	ResetLabel         string
	ResetAtUtc         *time.Time
	LimitWindowSeconds *float64
}

// QuotaInfo 额度查询结果（内部口径）。
type QuotaInfo struct {
	Success              bool
	Error                *string
	UpstreamUnauthorized bool
	PlanType             *string
	RawJson              string
	CheckedAt            time.Time
	Windows              []QuotaWindow
}

// SelectDisablePercent 自动禁用/恢复仅看 Gemini 系列窗口（5 小时与周配额任一达到阈值即触发）；
// Claude/GPT-OSS 桶耗尽不禁用；无 Gemini 窗口 → nil（不做禁用判定）。
func SelectDisablePercent(windows []QuotaWindow) *float64 {
	var best *float64
	for _, w := range windows {
		if !IsGeminiBucket(w.ID) {
			continue
		}
		v := w.UsedPercent
		if best == nil || v > *best {
			best = &v
		}
	}
	return best
}

// QuotaService Google 账号额度服务。
type QuotaService struct {
	Writer *sql.DB
	Reader dbQuerier
	// HTTP 额度端点请求客户端（nil = http.DefaultClient）。
	HTTP    *http.Client
	Network netpolicy.BoundClientFactory
	Headers *DesktopHeaders
	State   *oauthcore.StateWriter
	// Refresher 401 恢复链的刷新器。
	Refresher *CredentialRefresher
	// Invalidator 凭据失效服务（刷新被拒时标记账号需重新授权）。
	Invalidator *oauthcore.InvalidationService
	// Pricing 额度周期成本估算（可空）。
	Pricing PeriodPricing
	Logger  *slog.Logger
	Now         func() time.Time
	// Endpoint 端点根（空 = BaseURL()；测试可替换）。
	Endpoint string
	// Timeout 单请求预算（0 = 30s）。
	Timeout time.Duration
	// Invalidate 结果持久化 / 启停变更后的缓存失效钩子（可空）。
	Invalidate func()
	// AutoDisableDisabled 关闭自动禁用（测试 / 运维用）。
	AutoDisableDisabled bool

	mu    sync.Mutex
	cache map[string]quotaCacheEntry
	locks *oauthcore.KeyedLock
}

type quotaCacheEntry struct {
	info    *QuotaInfo
	expires time.Time
}

func NewQuotaService(writer *sql.DB, reader dbQuerier, refresher *CredentialRefresher, invalidator *oauthcore.InvalidationService,
	state *oauthcore.StateWriter, logger *slog.Logger) *QuotaService {
	return &QuotaService{Writer: writer, Reader: reader, HTTP: http.DefaultClient, Headers: &DesktopHeaders{}, State: state,
		Refresher: refresher, Invalidator: invalidator, Logger: logger, cache: map[string]quotaCacheEntry{}, locks: &oauthcore.KeyedLock{},
		Timeout: 30 * time.Second}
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

func (s *QuotaService) warn(msg string, args ...any) {
	if s.Logger != nil {
		s.Logger.Warn(msg, args...)
	}
}

// ParseCachedQuota 解析缓存快照；无可用额度数据 → nil。
func ParseCachedQuota(rawJson string) *QuotaInfo {
	windows := Parse(rawJson)
	if windows == nil {
		return nil
	}
	return toQuotaInfo(rawJson, windows, nil)
}

func toQuotaInfo(rawJson string, windows []Window, planType *string) *QuotaInfo {
	info := &QuotaInfo{Success: true, RawJson: rawJson, PlanType: planType, CheckedAt: time.Now(), Windows: []QuotaWindow{}}
	for _, w := range windows {
		info.Windows = append(info.Windows, QuotaWindow{ID: w.Id, Label: w.Label, UsedPercent: w.UsedPercent, ResetLabel: w.ResetLabel,
			ResetAtUtc: w.ResetAtUtc, LimitWindowSeconds: w.LimitWindowSeconds})
	}
	return info
}

// Query 查询额度：非强制刷新先走 30s 缓存；同账号并发只一次真实请求。
func (s *QuotaService) Query(ctx context.Context, account *domain.GoogleAccount, forceRefresh bool) (*QuotaInfo, error) {
	cacheKey := "google-quota-" + strings.ToLower(strings.ReplaceAll(account.Id, "-", ""))
	if !forceRefresh {
		if cached := s.cached(cacheKey); cached != nil {
			return cached, nil
		}
	}
	release, err := s.locks.Acquire(ctx, strings.ToLower(strings.ReplaceAll(account.Id, "-", "")))
	if err != nil {
		return nil, err
	}
	defer release()
	if !forceRefresh {
		if cached := s.cached(cacheKey); cached != nil {
			return cached, nil
		}
	}
	info := s.queryUpstream(ctx, account, true)
	if info.Success {
		s.persist(ctx, account, info)
	}
	s.mu.Lock()
	if info.UpstreamUnauthorized {
		delete(s.cache, cacheKey)
	} else {
		s.cache[cacheKey] = quotaCacheEntry{info: info, expires: s.now().Add(QuotaResultCacheTtl)}
	}
	s.mu.Unlock()
	return info, nil
}

func (s *QuotaService) cached(key string) *QuotaInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.cache[key]
	if !ok || s.now().After(entry.expires) {
		return nil
	}
	return entry.info
}

// persist 两列落库 + 自动禁用判定（任一 Gemini 窗口达到全局阈值）。
func (s *QuotaService) persist(ctx context.Context, account *domain.GoogleAccount, info *QuotaInfo) {
	defer func() {
		if r := recover(); r != nil {
			s.warn("Persist google quota result failed", "accountId", account.Id, "panic", r)
		}
	}()
	checkedAt := s.now()
	checked := domain.FormatDbTime(checkedAt)
	if _, err := s.Writer.ExecContext(ctx, `UPDATE GoogleAccounts SET LastQuotaRawJson=?, LastQuotaCheckedAt=? WHERE Id=? COLLATE NOCASE`,
		info.RawJson, checked, account.Id); err != nil {
		s.warn("Persist google quota result failed", "accountId", account.Id, "error", err)
		return
	}
	if err := ObserveQuotaPeriods(ctx, s.Writer, account.Id, account.LinkedSiteId, info, checkedAt, s.Pricing); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			s.warn("Google quota period observation canceled", "accountId", account.Id, "error", err)
		} else {
			s.warn("保存 Google 额度周期失败", "accountId", account.Id, "error", err)
		}
	}
	s.invalidate()
	if s.AutoDisableDisabled || !account.IsEnabled {
		return
	}
	var threshold int
	if err := s.Reader.QueryRowContext(ctx, `SELECT CodexAutoDisableThresholdPercent FROM SystemRuntimeSettings WHERE Id=1`).Scan(&threshold); err != nil {
		s.warn("Read auto-disable threshold failed", "error", err)
		return
	}
	geminiPercent := SelectDisablePercent(info.Windows)
	if geminiPercent != nil && *geminiPercent >= float64(threshold) {
		s.SetEnabled(ctx, account, false, "quota-threshold")
		s.warn("Google account auto-disabled", "accountId", account.Id,
			"reason", fmt.Sprintf("Gemini 额度使用 %.1f%% 达到全局阈值 %v", *geminiPercent, float64(threshold)))
	}
}

// SetEnabled 启停账号（对齐 SetEnabledAsync 的 reason 分支）。
func (s *QuotaService) SetEnabled(ctx context.Context, account *domain.GoogleAccount, enabled bool, reason string) {
	lower := strings.ToLower(reason)
	switch {
	case enabled && lower == "quota-recovered", !enabled && lower == "quota-threshold":
		if _, err := s.State.Change(ctx, ProviderKey, account.Id, enabled, ""); err != nil {
			s.warn("Quota state change failed", "accountId", account.Id, "error", err)
			return
		}
		s.invalidate()
		return
	case enabled:
		if _, err := s.State.Enable(ctx, ProviderKey, account.Id, lower == "feature-toggle-on", false); err != nil {
			s.warn("Enable failed", "accountId", account.Id, "error", err)
			return
		}
		s.invalidate()
		return
	}
	var disabledByFeature int
	if lower == "feature-toggle-off" && account.IsEnabled {
		disabledByFeature = 1
	}
	if _, err := s.Writer.ExecContext(ctx, `UPDATE GoogleAccounts SET IsEnabled=?, DisabledByFeatureToggle=? WHERE Id=? COLLATE NOCASE`,
		boolToInt(enabled), disabledByFeature, account.Id); err != nil {
		s.warn("SetEnabled failed", "accountId", account.Id, "error", err)
		return
	}
	s.setLinkedSiteEnabled(ctx, account.LinkedSiteId, enabled)
	s.invalidate()
}

func (s *QuotaService) setLinkedSiteEnabled(ctx context.Context, linkedSiteID string, enabled bool) {
	if linkedSiteID == "" {
		return
	}
	if _, err := s.Writer.ExecContext(ctx, `UPDATE Sites SET IsEnabled=? WHERE Id=? COLLATE NOCASE AND IsEnabled<>?`, boolToInt(enabled), linkedSiteID, boolToInt(enabled)); err != nil {
		s.warn("Set linked site enabled failed", "siteId", linkedSiteID, "error", err)
	}
}

// ApplyFeatureToggle OAuth 总开关切换：开 → 按资格恢复并清除需重登账号的特性禁用标记；关 → 全部禁用并标记。
func (s *QuotaService) ApplyFeatureToggle(ctx context.Context, enabled bool) error {
	rows, err := s.Reader.QueryContext(ctx, accountColumnsSQL)
	if err != nil {
		return err
	}
	accounts, err := collectAccounts(rows)
	if err != nil {
		return err
	}
	for _, account := range accounts {
		if enabled {
			if _, err := s.State.Enable(ctx, ProviderKey, account.Id, true, true); err != nil {
				s.warn("Feature restore failed", "accountId", account.Id, "error", err)
			}
			if _, err := s.Writer.ExecContext(ctx, `UPDATE GoogleAccounts SET DisabledByFeatureToggle=0
				WHERE Id=? COLLATE NOCASE AND RequiresReauth=1 AND DisabledByFeatureToggle=1
				  AND (SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1)=1`, account.Id); err != nil {
				s.warn("Feature restore failed", "accountId", account.Id, "error", err)
			}
			continue
		}
		disabledByFeature := boolToInt(account.IsEnabled)
		if _, err := s.Writer.ExecContext(ctx, `UPDATE GoogleAccounts SET IsEnabled=0, DisabledByFeatureToggle=? WHERE Id=? COLLATE NOCASE`, disabledByFeature, account.Id); err != nil {
			s.warn("Feature disable failed", "accountId", account.Id, "error", err)
			continue
		}
		s.setLinkedSiteEnabled(ctx, account.LinkedSiteId, false)
	}
	s.invalidate()
	return nil
}

func collectAccounts(rows *sql.Rows) ([]*domain.GoogleAccount, error) {
	defer rows.Close()
	var out []*domain.GoogleAccount
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// queryUpstream 上游查询 + 401 恢复链（允许一次刷新后重试）。
func (s *QuotaService) queryUpstream(ctx context.Context, account *domain.GoogleAccount, allowTokenRefresh bool) *QuotaInfo {
	if deref(account.AccessToken) == "" {
		return &QuotaInfo{Error: strPtr("账号无 access_token"), Windows: []QuotaWindow{}}
	}
	info := s.doUpstream(ctx, account, allowTokenRefresh)
	if info == nil {
		return &QuotaInfo{Windows: []QuotaWindow{}}
	}
	return info
}

func (s *QuotaService) endpoint() string {
	if s.Endpoint != "" {
		return s.Endpoint
	}
	return BaseURL()
}

// doUpstream 返回 nil 表示内部异常被吞（对齐 catch → Success=false + ex.Message）。
func (s *QuotaService) doUpstream(ctx context.Context, account *domain.GoogleAccount, allowTokenRefresh bool) (result *QuotaInfo) {
	budget, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()
	hasProject := !isBlankPtr(account.ProjectId)
	payload := "{}"
	if hasProject {
		payload = `{"project":` + mustJSONString(deref(account.ProjectId)) + `}`
	}
	modelsCh := make(chan upstreamResult, 1)
	summaryCh := make(chan upstreamResult, 1)
	go func() {
		modelsCh <- s.postInternal(budget, account.Id, s.endpoint()+"/v1internal:fetchAvailableModels", deref(account.AccessToken), payload)
	}()
	if hasProject {
		go func() {
			summaryCh <- s.postInternal(budget, account.Id, s.endpoint()+"/v1internal:retrieveUserQuotaSummary", deref(account.AccessToken), payload)
		}()
	} else {
		summaryCh <- upstreamResult{}
	}
	modelsRes, summaryRes := <-modelsCh, <-summaryCh
	if err := ctx.Err(); err != nil {
		return &QuotaInfo{Error: strPtr(err.Error()), Windows: []QuotaWindow{}}
	}
	if modelsRes.err != nil {
		return &QuotaInfo{Error: strPtr(modelsRes.err.Error()), Windows: []QuotaWindow{}}
	}
	defer modelsRes.close()
	defer summaryRes.close()
	if summaryRes.err != nil {
		s.Logger.Debug("Optional retrieveUserQuotaSummary failed", "accountId", account.Id, "error", summaryRes.err)
	}

	modelsStatus, modelsUnauthorized := modelsRes.status(), modelsRes.status() == http.StatusUnauthorized
	anyUnauthorized := modelsUnauthorized || summaryRes.status() == http.StatusUnauthorized
	if modelsStatus < 200 || modelsStatus >= 300 || anyUnauthorized {
		if modelsStatus == http.StatusForbidden {
			s.Refresher.Disable(ctx, account.LinkedSiteId, "quota-403", account.AccessToken)
		}
		if anyUnauthorized && allowTokenRefresh && !isBlankPtr(account.RefreshToken) {
			refreshed, err := s.Refresher.RefreshForAccount(ctx, account.Id, deref(account.AccessToken))
			if err != nil {
				if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
					return &QuotaInfo{Error: strPtr(err.Error()), UpstreamUnauthorized: true, Windows: []QuotaWindow{}}
				}
				var refused *oauthcore.RefreshRefusedError
				if errors.As(err, &refused) {
					_ = s.Invalidator.Invalidate(ctx, deref(account.AccessToken), credentialSnapshot(account))
				}
				return &QuotaInfo{Success: false, UpstreamUnauthorized: true, Error: strPtr("上游 HTTP 401，凭证刷新失败，请检查后重试：" + err.Error()), Windows: []QuotaWindow{}}
			}
			if !isBlank(refreshed) {
				refreshedAccount, _ := loadAccount(ctx, s.Reader, account.Id)
				if refreshedAccount != nil && deref(refreshedAccount.AccessToken) == refreshed {
					return s.queryUpstream(ctx, refreshedAccount, false)
				}
				return &QuotaInfo{Success: false, UpstreamUnauthorized: true, Error: strPtr("上游 HTTP 401，账号凭证已更新，请重试"), Windows: []QuotaWindow{}}
			}
			return &QuotaInfo{Success: false, UpstreamUnauthorized: true, Error: strPtr("凭证刷新未完成，请稍后重试"), Windows: []QuotaWindow{}}
		}
		if anyUnauthorized {
			_ = s.Invalidator.Invalidate(ctx, deref(account.AccessToken), credentialSnapshot(account))
		}
		errorBody := ""
		if !anyUnauthorized {
			errorBody = modelsRes.body(budget)
		}
		return &QuotaInfo{Success: false, UpstreamUnauthorized: anyUnauthorized, Error: strPtr(fmt.Sprintf("上游返回 %d", modelsStatus)), RawJson: errorBody, Windows: []QuotaWindow{}}
	}
	body := modelsRes.body(budget)
	summaryBody := ""
	if summaryRes.status() >= 200 && summaryRes.status() < 300 {
		summaryBody = summaryRes.body(budget)
	}
	merged := MergeQuotaPayloads(body, summaryBody)
	windows := Parse(merged) //nil → 无窗口
	return toQuotaInfo(merged, windows, account.SubscriptionTier)
}

func (s *QuotaService) timeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return 30 * time.Second
}

type upstreamResult struct {
	resp *http.Response
	err  error
	// read 已读的响应体（postInternal 内直接读完，避免持有响应）
	raw string
}

func (u upstreamResult) status() int {
	if u.resp == nil {
		return 0
	}
	return u.resp.StatusCode
}

func (u upstreamResult) body(context.Context) string { return u.raw }

func (u upstreamResult) close() {
	if u.resp != nil {
		_ = u.resp.Body.Close()
	}
}

// postInternal 带客户端特征头的内部端点 POST（响应透明 gzip 解压并读尽）。
func (s *QuotaService) postInternal(ctx context.Context, accountID, url, accessToken, payload string) upstreamResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		return upstreamResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if err := s.Headers.Apply(req); err != nil {
		return upstreamResult{err: err}
	}
	client := s.HTTP
	if s.Network != nil && strings.TrimSpace(accountID) != "" {
		timeout := s.timeout()
		if client != nil && client.Timeout > 0 {
			timeout = client.Timeout
		}
		client = &http.Client{
			Transport: s.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: accountID}, "quota"),
			Timeout:   timeout,
		}
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return upstreamResult{err: err}
	}
	resp = DecodeResponse(resp)
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return upstreamResult{err: err}
	}
	return upstreamResult{resp: resp, raw: string(raw)}
}

func credentialSnapshot(account *domain.GoogleAccount) *oauthcore.CredentialSnapshot {
	var lastRefreshKey *string
	if account.LastRefreshAt != nil {
		lastRefreshKey = strPtr(domain.FormatDbTime(account.LastRefreshAt.Time))
	}
	return oauthcore.NewCredentialSnapshot(ProviderKey, account.Id, account.LinkedSiteId, deref(account.AccessToken), account.RefreshToken,
		dbTimePtr(account.LastRefreshAt), lastRefreshKey)
}
