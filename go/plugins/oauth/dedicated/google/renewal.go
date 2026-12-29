package google

// Google 后台凭据续期（对齐 .NET GoogleTokenRefreshService）：周期扫描临期账号，用 refresh_token 刷新 access_token。

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	// RenewalScanInterval 扫描周期。
	RenewalScanInterval = 5 * time.Minute
	// renewalRefreshLead 提前刷新量：到期前 10 分钟即刷新（Google access_token 约 1 小时）。
	renewalRefreshLead = 10 * time.Minute
	// renewalMinRefreshInterval 5 分钟内成功刷新过且尚未真正过期的账号本轮跳过（防刷新风暴）。
	renewalMinRefreshInterval = 5 * time.Minute
	// renewalInterAccountDelay 同轮内每两次刷新间的小延迟。
	renewalInterAccountDelay = 500 * time.Millisecond
	// renewalFailureBackoff 上游拒绝刷新时的临时退避。
	renewalFailureBackoff = 30 * time.Minute
)

// RenewalOutcome 单轮结果（测试与可观测用）。
type RenewalOutcome struct {
	Considered int
	Refreshed  int
}

// TokenRefresher 周期扫描临期的 Google 账号。无后台循环：由宿主按 RenewalScanInterval 调度。
type TokenRefresher struct {
	Writer  *sql.DB
	Reader  dbQuerier
	OAuth   *OAuthClient
	Network netpolicy.BoundClientFactory
	Cache   CacheInvalidator
	Logger  *slog.Logger
	Now     func() time.Time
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

// RefreshDueAccounts 刷新一轮到期账号。尊重 OAuth 总开关：关闭时跳过本轮。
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
	// 跳过手动停用（含桌面端 AIToolManager 独占账号）与上游已封禁账号，避免服务端 IP 在后台静默刷新与本机撞车。
	rows, err := t.Reader.QueryContext(ctx, `SELECT `+renewalColumns+` FROM GoogleAccounts
		WHERE RequiresReauth=0 AND ManuallyDisabled=0 AND DisabledByUpstream=0
		  AND RefreshToken IS NOT NULL AND RefreshToken<>''
		  AND (TokenExpiresAt IS NULL OR TokenExpiresAt<=?)
		ORDER BY TokenExpiresAt`, domain.FormatDbTime(now.Add(renewalRefreshLead)))
	if err != nil {
		return outcome, err
	}
	due, err := collectRenewalRows(rows)
	if err != nil {
		return outcome, err
	}
	// 上游拒绝刷新时暂时跳过该账号；5 分钟内成功刷新过且尚未真正过期的账号本轮跳过。
	recentFloor := now.Add(-renewalMinRefreshInterval)
	var selected []*renewalRow
	for _, account := range due {
		if t.shouldBackoff(strings.ToLower(account.id), now) {
			continue
		}
		if !account.expiresAt.IsZero() && account.expiresAt.After(now) && account.lastRefreshAt != nil && account.lastRefreshAt.After(recentFloor) {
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
		t.Cache.InvalidateGoogleAccounts()
	}
	return outcome, nil
}

const renewalColumns = `Id, DisplayName, Email, AccessToken, RefreshToken, TokenExpiresAt, LastRefreshAt`

type renewalRow struct {
	id, displayName, email    string
	accessToken, refreshToken *string
	expiresAt, lastRefreshAt  *time.Time
}

func collectRenewalRows(rows *sql.Rows) ([]*renewalRow, error) {
	defer rows.Close()
	var out []*renewalRow
	for rows.Next() {
		var r renewalRow
		var display, email, access, refresh sql.NullString
		var expires, last sql.NullString
		if err := rows.Scan(&r.id, &display, &email, &access, &refresh, &expires, &last); err != nil {
			return nil, err
		}
		r.displayName, r.email = display.String, email.String
		r.accessToken, r.refreshToken = nullStrPtr(access), nullStrPtr(refresh)
		if expires.Valid {
			if t, err := domain.ParseDbStoredText(expires.String); err == nil {
				r.expiresAt = &t.Time
			}
		}
		if last.Valid {
			if t, err := domain.ParseDbStoredText(last.String); err == nil {
				r.lastRefreshAt = &t.Time
			}
		}
		out = append(out, &r)
	}
	return out, rows.Err()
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

func (t *TokenRefresher) refreshOne(ctx context.Context, account *renewalRow) bool {
	updated, err := func() (bool, error) {
		release, err := LockCredentials(ctx, account.id)
		if err != nil {
			return false, err
		}
		defer release()
		current, err := loadAccount(ctx, t.Reader, account.id)
		if err != nil {
			return false, err
		}
		if current == nil || current.RequiresReauth || current.ManuallyDisabled || current.DisabledByUpstream || deref(current.AccessToken) != deref(account.accessToken) {
			return false, nil
		}
		if isBlankPtr(current.RefreshToken) {
			return false, nil
		}
		// Once sent, the upstream may consume the old refresh token even if the caller stops.
		safety, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		oauth := t.OAuth
		if t.Network != nil {
			rt := t.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: current.Id}, "token-refresh")
			oauth = t.OAuth.WithTransport(rt, 30*time.Second)
		}
		tokens, err := oauth.RefreshToken(safety, current.AccountKind, deref(current.RefreshToken))
		if err != nil {
			return false, err
		}
		p := &Provisioner{Writer: t.Writer, Cache: t.Cache, Logger: t.Logger, Now: t.Now}
		if _, err := p.persistRotationValues(safety, current.Id, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt(t.now())); err != nil {
			return false, err
		}
		t.mu.Lock()
		delete(t.retryAt, strings.ToLower(current.Id))
		t.mu.Unlock()
		if t.Logger != nil {
			t.Logger.Info("Google account token refreshed", "accountId", current.Id)
		}
		return true, nil
	}()
	if err == nil {
		return updated
	}
	name := account.displayName
	if isBlank(name) {
		name = account.email
	}
	if isBlank(name) {
		name = account.id
	}
	reason, invalidGrant := InvalidGrantFailure(err)
	switch {
	case ctx.Err() != nil && errors.Is(err, ctx.Err()):
		return false
	case invalidGrant:
		retryAt := t.now().Add(renewalFailureBackoff)
		t.setBackoff(strings.ToLower(account.id), retryAt)
		t.warn("Google 账号 Token 刷新失败，已暂停重试", "name", name, "accountId", account.id, "reason", reason, "retryAt", retryAt)
	case IsForbiddenRefreshFailure(err):
		retryAt := t.now().Add(renewalFailureBackoff)
		t.setBackoff(strings.ToLower(account.id), retryAt)
		t.warn("Google 账号 Token 刷新被上游拒绝 (403 Forbidden)，已暂时跳过重试", "name", name, "accountId", account.id, "retryAt", retryAt)
	default:
		if t.Logger != nil {
			t.Logger.Warn("Google 账号 Token 刷新异常", "name", name, "accountId", account.id, "error", err)
		}
	}
	return false
}

func (t *TokenRefresher) warn(msg string, args ...any) {
	if t.Logger != nil {
		t.Logger.Warn(msg, args...)
	}
}

// InvalidGrantFailure 对齐 IsInvalidGrantFailure（仅 token 端点失败；调用方取消不算）。
func InvalidGrantFailure(err error) (reason string, ok bool) {
	if !isTokenEndpointFailure(err) {
		return "", false
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "invalid_grant"), strings.Contains(message, "expired or revoked"), strings.Contains(message, "401"):
		return "Refresh Token 已失效或被上游撤销 (invalid_grant)", true
	case strings.Contains(message, "400"):
		return "请求参数或凭证无效 (400 Bad Request)", true
	}
	return "", false
}

// IsForbiddenRefreshFailure 对齐 IsForbiddenRefreshFailure：token 端点失败的 403。
func IsForbiddenRefreshFailure(err error) bool {
	if !isTokenEndpointFailure(err) {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "403") || strings.Contains(message, "forbidden")
}

// isTokenEndpointFailure 对齐「exception is InvalidOperationException」：token 端点返回的业务失败
// （普通 TokenEndpointError 与 RefreshRefusedError 皆源于 .NET 的 InvalidOperationException 派生）。
func isTokenEndpointFailure(err error) bool {
	var plain *TokenEndpointError
	if errors.As(err, &plain) {
		return true
	}
	var refused *oauthcore.RefreshRefusedError
	return errors.As(err, &refused)
}
