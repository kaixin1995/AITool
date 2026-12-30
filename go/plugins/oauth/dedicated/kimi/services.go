package kimi

// Kimi 凭据刷新（对齐 .NET KimiCredentialRefreshService）/ 额度查询（KimiQuotaService）/ 后台续期（KimiTokenRefreshService）。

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
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// QuotaResultCacheTtl 结果缓存时长（防抖：非强制刷新走缓存）。
const QuotaResultCacheTtl = 30 * time.Second

// Renewal 常量（对齐 KimiTokenRefreshService；Kimi access_token 实际 TTL 约 15 分钟，
// 提前量须大于扫描周期 5m 以保证到期前完成续期，且小于 TTL-扫描周期 10m 以避免每轮 5 分钟空转刷新）。
const (
	RenewalScanInterval       = 5 * time.Minute
	renewalRefreshLead        = 6 * time.Minute
	renewalMinRefreshInterval = 5 * time.Minute
	renewalInterAccountDelay  = 500 * time.Millisecond
	renewalFailureBackoff     = 30 * time.Minute
)

// CredentialRefresher 账号级凭据刷新。
type CredentialRefresher struct {
	Writer         *sql.DB
	Reader         dbQuerier
	OAuth          *OAuthClient
	NetworkFactory netpolicy.BoundClientFactory
	Cache          CacheInvalidator
	Logger         *slog.Logger
	Now            func() time.Time
}

func (r *CredentialRefresher) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *CredentialRefresher) invalidate() {
	if r.Cache != nil {
		r.Cache.InvalidateRouteTargets()
		r.Cache.InvalidateKimiAccounts()
	}
}

func (r *CredentialRefresher) warn(msg string, args ...any) {
	if r.Logger != nil {
		r.Logger.Warn(msg, args...)
	}
}

func (r *CredentialRefresher) info(msg string, args ...any) {
	if r.Logger != nil {
		r.Logger.Info(msg, args...)
	}
}

// ProviderKey 实现 oauthcore.RefreshProvider。
func (r *CredentialRefresher) ProviderKey() string { return ProviderKey }

// RefreshForAccount 在账号凭证锁内刷新（无 refresh_token / 已删除 → ""；令牌已被其他请求刷新 → 直接返回新令牌）。
func (r *CredentialRefresher) RefreshForAccount(ctx context.Context, accountID, staleAccessToken string) (string, error) {
	release, err := LockCredentials(ctx, accountID)
	if err != nil {
		return "", err
	}
	defer release()
	account, err := loadAccountT(ctx, r.Reader, accountID)
	if err != nil {
		return "", err
	}
	if account == nil || account.IsDeleted || isBlankPtr(account.RefreshToken) {
		return "", nil
	}
	// 令牌已被其他请求刷新 → 直接复用新令牌，避免重复轮换。
	if deref(account.AccessToken) != staleAccessToken {
		return deref(account.AccessToken), nil
	}
	return r.refreshInternal(ctx, account)
}

// RefreshBySite 按隐藏站点刷新（转发链路 401 入口）；除策略类错误与调用方取消外失败一律 ""。
func (r *CredentialRefresher) RefreshBySite(ctx context.Context, linkedSiteID, staleAccessToken string) string {
	if linkedSiteID == "" || linkedSiteID == emptyGUID {
		return ""
	}
	rows, err := r.Reader.QueryContext(ctx, accountColumnsSQL+` WHERE LinkedSiteId=? COLLATE NOCASE AND IsDeleted=0`, linkedSiteID)
	if err != nil {
		return ""
	}
	accounts, err := collectAccounts(rows)
	if err != nil || len(accounts) != 1 {
		return ""
	}
	token, err := r.RefreshForAccount(ctx, accounts[0].Id, staleAccessToken)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return ""
		}
		r.warn("Unable to refresh Kimi token for linked site", "siteId", linkedSiteID, "error", err)
		return ""
	}
	return token
}

// RefreshCredential 编辑路径：替换（可选）refresh_token 后立即刷新校验（不落旧状态）。
// 账号不存在 → ErrAccountGone；无 refresh_token → ErrNoRefreshToken；上游失败原样上抛。
func (r *CredentialRefresher) RefreshCredential(ctx context.Context, accountID string, replacementRefreshToken *string) (*domain.KimiAccount, error) {
	release, err := LockCredentials(ctx, accountID)
	if err != nil {
		return nil, err
	}
	defer release()
	account, err := loadAccountT(ctx, r.Reader, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, ErrAccountGone
	}
	if !isBlankPtr(replacementRefreshToken) {
		account.RefreshToken = strPtr(strings.TrimSpace(*replacementRefreshToken))
	}
	if isBlankPtr(account.RefreshToken) {
		return nil, ErrNoRefreshToken
	}
	if _, err := r.refreshInternal(ctx, account); err != nil {
		return nil, err
	}
	return loadAccountT(ctx, r.Reader, accountID)
}

// refreshInternal 上游刷新 + 五列落库 + 站点 ApiKey 同步（先账号后站点，站点失败不回滚账号）。
func (r *CredentialRefresher) refreshInternal(ctx context.Context, account *domain.KimiAccount) (string, error) {
	oauth := r.OAuth
	if r.NetworkFactory != nil && strings.TrimSpace(account.Id) != "" {
		rt := r.NetworkFactory.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id}, "token-refresh")
		oauth = oauth.WithTransport(rt)
	}
	tokens, err := oauth.RefreshToken(ctx, deref(account.RefreshToken), deref(account.DeviceId))
	if err != nil {
		return "", err
	}
	now := r.now()
	access := tokens.AccessToken
	if access == "" {
		access = deref(account.AccessToken)
	}
	refresh := tokens.RefreshToken
	if refresh == "" {
		refresh = deref(account.RefreshToken)
	}
	if _, err := r.Writer.ExecContext(ctx, `UPDATE KimiAccounts SET AccessToken=?, RefreshToken=?, TokenExpiresAt=?, LastRefreshAt=?, UpdatedAt=? WHERE Id=? COLLATE NOCASE`,
		storage.SealText(access), storage.SealText(refresh), timeArg(dbTimePtrOrNil(tokens.ExpiresAt)), domain.FormatDbTime(now), domain.FormatDbTime(now), account.Id); err != nil {
		return "", err
	}
	// 站点同步（条件写：Access/Refresh 与读取时一致才生效，防覆盖并发轮换）。
	site, err := loadSiteT(ctx, r.Reader, account.LinkedSiteId)
	if site != nil && err == nil && access != "" {
		if _, err := r.Writer.ExecContext(ctx, `UPDATE Sites SET ApiKey=? WHERE Id=? COLLATE NOCASE`, storage.SealText(access), site.Id); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	r.invalidate()
	r.info("Kimi account token refreshed successfully", "accountId", account.Id, "displayName", account.DisplayName)
	return access, nil
}

// ---- 额度服务 ----

// QuotaWindow 额度窗口（内部口径）。
type QuotaWindow struct {
	ID          string
	Label       string
	UsedPercent float64
	ResetLabel  string
	ResetAtUtc  *time.Time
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

// QuotaService Kimi 额度查询服务（30s 缓存 + 按账号 single-flight + 401 恢复链 + 自动禁用取全窗口最大值）。
type QuotaService struct {
	Writer *sql.DB
	Reader dbQuerier
	// HTTP 额度端点请求客户端（nil = http.DefaultClient）。
	HTTP           *http.Client
	NetworkFactory netpolicy.BoundClientFactory
	Refresher      *CredentialRefresher
	// Invalidator 凭据失效服务（刷新被拒时标记需重新授权）。
	Invalidator *oauthcore.InvalidationService
	State       *oauthcore.StateWriter
	Logger      *slog.Logger
	Now         func() time.Time
	// Endpoint 用量端点（空 = usagesURL；测试可替换）。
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
	return &QuotaService{Writer: writer, Reader: reader, HTTP: http.DefaultClient, Refresher: refresher,
		Invalidator: invalidator, State: state, Logger: logger, cache: map[string]quotaCacheEntry{},
		locks: &oauthcore.KeyedLock{}, Timeout: 30 * time.Second}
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
	info := &QuotaInfo{Success: true, RawJson: rawJson, PlanType: strPtr("Kimi Code"), CheckedAt: time.Now(), Windows: []QuotaWindow{}}
	for _, w := range windows {
		info.Windows = append(info.Windows, QuotaWindow{ID: w.ID, Label: w.Label, UsedPercent: w.UsedPercent, ResetLabel: w.ResetLabel, ResetAtUtc: w.ResetAtUtc})
	}
	return info
}

// Query 查询额度：非强制刷新先走 30s 缓存；同账号并发只一次真实请求。
func (s *QuotaService) Query(ctx context.Context, account *domain.KimiAccount, forceRefresh bool) (*QuotaInfo, error) {
	key := strings.ToLower(strings.ReplaceAll(account.Id, "-", ""))
	cacheKey := "kimi-quota-" + key
	if !forceRefresh {
		if cached := s.cached(cacheKey); cached != nil {
			return cached, nil
		}
	}
	release, err := s.locks.Acquire(ctx, key)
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

// persist 两列落库 + 自动禁用（全部窗口最大值达到全局阈值）。
func (s *QuotaService) persist(ctx context.Context, account *domain.KimiAccount, info *QuotaInfo) {
	defer func() {
		if r := recover(); r != nil {
			s.warn("Persist kimi quota result failed", "accountId", account.Id, "panic", r)
		}
	}()
	checked := domain.FormatDbTime(s.now())
	if _, err := s.Writer.ExecContext(ctx, `UPDATE KimiAccounts SET LastQuotaRawJson=?, LastQuotaCheckedAt=? WHERE Id=? COLLATE NOCASE`,
		info.RawJson, checked, account.Id); err != nil {
		s.warn("Persist kimi quota result failed", "accountId", account.Id, "error", err)
		return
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
	maxPercent := maxUsedPercent(info)
	if maxPercent != nil && *maxPercent >= float64(threshold) {
		s.SetEnabled(ctx, account, false, "quota-threshold")
		s.warn("Kimi account auto-disabled", "accountId", account.Id,
			"reason", fmt.Sprintf("额度使用 %.1f%% 达到全局阈值 %d", *maxPercent, threshold))
	}
}

func maxUsedPercent(info *QuotaInfo) *float64 {
	if len(info.Windows) == 0 {
		return nil
	}
	best := info.Windows[0].UsedPercent
	for _, w := range info.Windows[1:] {
		if w.UsedPercent > best {
			best = w.UsedPercent
		}
	}
	return &best
}

// SetEnabled 启停账号（reason 分支对齐 SetEnabledAsync）。
func (s *QuotaService) SetEnabled(ctx context.Context, account *domain.KimiAccount, enabled bool, reason string) {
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
	if _, err := s.Writer.ExecContext(ctx, `UPDATE KimiAccounts SET IsEnabled=?, DisabledByFeatureToggle=? WHERE Id=? COLLATE NOCASE`,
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

// ApplyFeatureToggle OAuth 总开关切换（仅非删除账号）。
func (s *QuotaService) ApplyFeatureToggle(ctx context.Context, enabled bool) error {
	rows, err := s.Reader.QueryContext(ctx, accountColumnsSQL+` WHERE IsDeleted=0`)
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
			if _, err := s.Writer.ExecContext(ctx, `UPDATE KimiAccounts SET DisabledByFeatureToggle=0
				WHERE Id=? COLLATE NOCASE AND RequiresReauth=1 AND DisabledByFeatureToggle=1
				  AND (SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1)=1`, account.Id); err != nil {
				s.warn("Feature restore failed", "accountId", account.Id, "error", err)
			}
			continue
		}
		disabledByFeature := boolToInt(account.IsEnabled)
		if _, err := s.Writer.ExecContext(ctx, `UPDATE KimiAccounts SET IsEnabled=0, DisabledByFeatureToggle=? WHERE Id=? COLLATE NOCASE`, disabledByFeature, account.Id); err != nil {
			s.warn("Feature disable failed", "accountId", account.Id, "error", err)
			continue
		}
		s.setLinkedSiteEnabled(ctx, account.LinkedSiteId, false)
	}
	s.invalidate()
	return nil
}

func collectAccounts(rows *sql.Rows) ([]*domain.KimiAccount, error) {
	defer rows.Close()
	var out []*domain.KimiAccount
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
func (s *QuotaService) queryUpstream(ctx context.Context, account *domain.KimiAccount, allowTokenRefresh bool) *QuotaInfo {
	if isBlankPtr(account.AccessToken) {
		return &QuotaInfo{Error: strPtr("账号无 access_token"), Windows: []QuotaWindow{}}
	}
	result, err := s.doUpstream(ctx, account, allowTokenRefresh)
	if err != nil {
		return &QuotaInfo{Error: strPtr(err.Error()), Windows: []QuotaWindow{}}
	}
	return result
}

func (s *QuotaService) endpoint() string {
	if s.Endpoint != "" {
		return s.Endpoint
	}
	return usagesURL
}

func (s *QuotaService) timeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return 30 * time.Second
}

// doUpstream 错误不上抛（对齐 catch → Success=false + ex.Message 的返回形态除外）。
func (s *QuotaService) doUpstream(ctx context.Context, account *domain.KimiAccount, allowTokenRefresh bool) (*QuotaInfo, error) {
	budget, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()
	request, err := http.NewRequestWithContext(budget, http.MethodGet, s.endpoint(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(deref(account.AccessToken)))
	// 对齐官方 Kimi CLI 抓包指纹（KimiCLI UA + kimi_cli 平台标识）。
	request.Header.Set("User-Agent", ClientUserAgent)
	request.Header.Set("X-Msh-Platform", "kimi_cli")
	if !isBlankPtr(account.DeviceId) {
		request.Header.Set("X-Msh-Device-Id", strings.TrimSpace(deref(account.DeviceId)))
	}
	client := s.HTTP
	if s.NetworkFactory != nil && strings.TrimSpace(account.Id) != "" {
		client = &http.Client{
			Transport: s.NetworkFactory.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id}, "quota"),
			Timeout:   s.timeout(),
		}
	}
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(response.Body)
	if readErr != nil && response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil, readErr
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		unauthorized := response.StatusCode == http.StatusUnauthorized
		if unauthorized && allowTokenRefresh && !isBlankPtr(account.RefreshToken) {
			refreshed, rerr := s.Refresher.RefreshForAccount(ctx, account.Id, deref(account.AccessToken))
			if rerr != nil {
				if ctx.Err() != nil && errors.Is(rerr, ctx.Err()) {
					return nil, rerr
				}
				var refused *oauthcore.RefreshRefusedError
				if errors.As(rerr, &refused) {
					_ = s.Invalidator.Invalidate(ctx, deref(account.AccessToken), credentialSnapshot(account))
				}
				return &QuotaInfo{Success: false, UpstreamUnauthorized: true,
					Error:   strPtr("上游 HTTP 401，凭证刷新失败，请检查后重试：" + rerr.Error()),
					Windows: []QuotaWindow{}}, nil
			}
			if strings.TrimSpace(refreshed) != "" {
				refreshedAccount, _ := loadAccountT(ctx, s.Reader, account.Id)
				if refreshedAccount != nil && deref(refreshedAccount.AccessToken) == refreshed {
					return s.queryUpstream(ctx, refreshedAccount, false), nil
				}
				return &QuotaInfo{Success: false, UpstreamUnauthorized: true,
					Error: strPtr("上游 HTTP 401，账号凭证已更新，请重试"), Windows: []QuotaWindow{}}, nil
			}
			return &QuotaInfo{Success: false, UpstreamUnauthorized: true,
				Error: strPtr("凭证刷新未完成，请稍后重试"), Windows: []QuotaWindow{}}, nil
		}
		errorBody := ""
		if !unauthorized {
			errorBody = string(body)
		}
		if unauthorized {
			_ = s.Invalidator.Invalidate(ctx, deref(account.AccessToken), credentialSnapshot(account))
		}
		return &QuotaInfo{Success: false, UpstreamUnauthorized: unauthorized,
			Error: strPtr(fmt.Sprintf("上游返回 %d", response.StatusCode)), RawJson: errorBody, Windows: []QuotaWindow{}}, nil
	}
	windows := Parse(string(body))
	if windows == nil {
		return &QuotaInfo{Success: false, Error: strPtr("响应中没有可用额度数据"), RawJson: string(body), Windows: []QuotaWindow{}}, nil
	}
	info := &QuotaInfo{Success: true, PlanType: strPtr("Kimi Code"), RawJson: string(body), CheckedAt: s.now(), Windows: []QuotaWindow{}}
	for _, w := range windows {
		info.Windows = append(info.Windows, QuotaWindow{ID: w.ID, Label: w.Label, UsedPercent: w.UsedPercent, ResetLabel: w.ResetLabel, ResetAtUtc: w.ResetAtUtc})
	}
	return info, nil
}

func credentialSnapshot(account *domain.KimiAccount) *oauthcore.CredentialSnapshot {
	var lastRefreshKey *string
	if account.LastRefreshAt != nil {
		lastRefreshKey = strPtr(domain.FormatDbTime(account.LastRefreshAt.Time))
	}
	return oauthcore.NewCredentialSnapshot(ProviderKey, account.Id, account.LinkedSiteId, deref(account.AccessToken), account.RefreshToken,
		dbTimePtr(account.LastRefreshAt), lastRefreshKey)
}

// ---- 后台续期 ----

// RenewalOutcome 单轮结果。
type RenewalOutcome struct {
	Considered int
	Refreshed  int
}

// TokenRefresher 周期扫描临期的 Kimi 账号（RefreshLead 6 分钟，适配 15 分钟 TTL）。
type TokenRefresher struct {
	Writer         *sql.DB
	Reader         dbQuerier
	OAuth          *OAuthClient
	NetworkFactory netpolicy.BoundClientFactory
	Cache          CacheInvalidator
	Logger         *slog.Logger
	Now            func() time.Time
	// Delay 错峰（测试可置空）。
	Delay func(d time.Duration)

	mu      sync.Mutex
	retryAt map[string]time.Time
}

func NewTokenRefresher(writer *sql.DB, reader dbQuerier, oauth *OAuthClient, cache CacheInvalidator, logger *slog.Logger) *TokenRefresher {
	return &TokenRefresher{Writer: writer, Reader: reader, OAuth: oauth, Cache: cache, Logger: logger, retryAt: map[string]time.Time{}}
}

func (t *TokenRefresher) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// RefreshDueAccounts 刷新一轮到期账号。尊重 OAuth 总开关。
func (t *TokenRefresher) RefreshDueAccounts(ctx context.Context) (RenewalOutcome, error) {
	var outcome RenewalOutcome
	var featuresEnabled int
	if err := t.Reader.QueryRowContext(ctx, "SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&featuresEnabled); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return outcome, err
	}
	if featuresEnabled != 1 {
		return outcome, nil
	}
	now := t.now()
	rows, err := t.Reader.QueryContext(ctx, `SELECT `+accountColumns+` FROM KimiAccounts
		WHERE IsDeleted=0 AND RequiresReauth=0 AND RefreshToken IS NOT NULL AND RefreshToken<>''
		  AND (TokenExpiresAt IS NULL OR TokenExpiresAt<=?)
		ORDER BY TokenExpiresAt`, domain.FormatDbTime(now.Add(renewalRefreshLead)))
	if err != nil {
		return outcome, err
	}
	due, err := collectAccounts(rows)
	if err != nil {
		return outcome, err
	}
	// 上游拒绝刷新时暂时跳过；5 分钟内成功刷新过且尚未真正过期的账号本轮跳过。
	recentFloor := now.Add(-renewalMinRefreshInterval)
	var selected []*domain.KimiAccount
	for _, account := range due {
		if t.shouldBackoff(strings.ToLower(account.Id), now) {
			continue
		}
		expired := account.TokenExpiresAt == nil || !account.TokenExpiresAt.Time.After(now)
		if !expired && account.LastRefreshAt != nil && account.LastRefreshAt.Time.After(recentFloor) {
			continue
		}
		selected = append(selected, account)
	}
	outcome.Considered = len(selected)
	anyUpdated := false
	for i, account := range selected {
		if ctx.Err() != nil {
			break
		}
		if t.refreshOne(ctx, account) {
			anyUpdated = true
			outcome.Refreshed++
		}
		if i < len(selected)-1 && t.Delay != nil {
			t.Delay(renewalInterAccountDelay)
		}
	}
	if anyUpdated && t.Cache != nil {
		t.Cache.InvalidateRouteTargets()
		t.Cache.InvalidateKimiAccounts()
	}
	return outcome, nil
}

func (t *TokenRefresher) shouldBackoff(id string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	retryAt, ok := t.retryAt[id]
	if !ok {
		return false
	}
	if retryAt.After(now) {
		return true
	}
	delete(t.retryAt, id)
	return false
}

func (t *TokenRefresher) setBackoff(id string, until time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.retryAt[id] = until
}

func (t *TokenRefresher) refreshOne(ctx context.Context, account *domain.KimiAccount) bool {
	updated, err := func() (bool, error) {
		release, err := LockCredentials(ctx, account.Id)
		if err != nil {
			return false, err
		}
		defer release()
		current, err := loadAccountT(ctx, t.Reader, account.Id)
		if err != nil {
			return false, err
		}
		if current == nil || current.IsDeleted || current.RequiresReauth || isBlankPtr(current.RefreshToken) ||
			deref(current.AccessToken) != deref(account.AccessToken) {
			return false, nil
		}
		oauth := t.OAuth
		if t.NetworkFactory != nil && strings.TrimSpace(current.Id) != "" {
			rt := t.NetworkFactory.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: current.Id}, "token-refresh")
			oauth = oauth.WithTransport(rt)
		}
		tokens, err := oauth.RefreshToken(ctx, deref(current.RefreshToken), deref(current.DeviceId))
		if err != nil {
			return false, err
		}
		now := t.now()
		access := tokens.AccessToken
		if access == "" {
			access = deref(current.AccessToken)
		}
		refresh := tokens.RefreshToken
		if refresh == "" {
			refresh = deref(current.RefreshToken)
		}
		if _, err := t.Writer.ExecContext(ctx, `UPDATE KimiAccounts SET AccessToken=?, RefreshToken=?, TokenExpiresAt=?, LastRefreshAt=?, UpdatedAt=? WHERE Id=? COLLATE NOCASE`,
			storage.SealText(access), storage.SealText(refresh), timeArg(dbTimePtrOrNil(tokens.ExpiresAt)), domain.FormatDbTime(now), domain.FormatDbTime(now), current.Id); err != nil {
			return false, err
		}
		site, err := loadSiteT(ctx, t.Reader, current.LinkedSiteId)
		if err != nil {
			return false, err
		}
		if site != nil && access != "" {
			if _, err := t.Writer.ExecContext(ctx, `UPDATE Sites SET ApiKey=? WHERE Id=? COLLATE NOCASE`, storage.SealText(access), site.Id); err != nil {
				return false, err
			}
		}
		t.mu.Lock()
		delete(t.retryAt, strings.ToLower(current.Id))
		t.mu.Unlock()
		if t.Logger != nil {
			t.Logger.Info("Kimi account token refreshed", "accountId", current.Id)
		}
		return true, nil
	}()
	if err == nil {
		return updated
	}
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return false
	}
	retryAt := t.now().Add(renewalFailureBackoff)
	t.setBackoff(strings.ToLower(account.Id), retryAt)
	t.warn("Kimi 账号 Token 刷新失败，已暂停重试至退避时刻", "accountId", account.Id, "error", err, "retryAt", retryAt)
	return false
}

// dbTimePtr 可空 DbTime → *time.Time。
func dbTimePtr(t *domain.DbTime) *time.Time {
	if t == nil {
		return nil
	}
	v := t.Time
	return &v
}

func (t *TokenRefresher) warn(msg string, args ...any) {
	if t.Logger != nil {
		t.Logger.Warn(msg, args...)
	}
}
