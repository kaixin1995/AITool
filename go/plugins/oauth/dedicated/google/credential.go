package google

// Google 凭证实时刷新与 403 自动禁用（对齐 .NET GoogleCredentialRefreshService）。

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// CredentialRefresher 账号级凭据刷新：转发链路 401 → 刷新并同步隐藏站点 ApiKey；额度 403 → 自动禁用。
type CredentialRefresher struct {
	Writer  *sql.DB
	Reader  *sql.DB
	OAuth   *OAuthClient
	Network netpolicy.BoundClientFactory
	Cache   CacheInvalidator
	Logger  *slog.Logger
	Now     func() time.Time
}

func (r *CredentialRefresher) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// ProviderKey 实现 oauthcore.RefreshProvider。
func (r *CredentialRefresher) ProviderKey() string { return ProviderKey }

func (r *CredentialRefresher) invalidate() {
	if r.Cache != nil {
		r.Cache.InvalidateRouteTargets()
		r.Cache.InvalidateGoogleAccounts()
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

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// RefreshForAccount 在账号凭证锁内刷新：无 refresh_token → ""；令牌已被其他请求刷新 → 直接返回新令牌。
// 拒绝类失败返回 *oauthcore.RefreshRefusedError。
func (r *CredentialRefresher) RefreshForAccount(ctx context.Context, accountID, staleAccessToken string) (string, error) {
	release, err := LockCredentials(ctx, accountID)
	if err != nil {
		return "", err
	}
	defer release()
	account, err := loadAccount(ctx, r.Reader, accountID)
	if err != nil {
		return "", err
	}
	if account == nil || isBlankPtr(account.RefreshToken) {
		return "", nil
	}
	// 令牌已被其他请求刷新 → 直接复用新令牌，避免重复轮换。
	if deref(account.AccessToken) != staleAccessToken {
		return deref(account.AccessToken), nil
	}
	return r.refreshCore(ctx, account.LinkedSiteId, staleAccessToken, accountID)
}

// RefreshAccountSnapshot 刷新后返回最新账号快照（刷新失败 / 被其它请求轮换 → nil）。
func (r *CredentialRefresher) RefreshAccountSnapshot(ctx context.Context, accountID, staleAccessToken string) (*domain.GoogleAccount, error) {
	release, err := LockCredentials(ctx, accountID)
	if err != nil {
		return nil, err
	}
	defer release()
	account, err := loadAccount(ctx, r.Reader, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil || isBlankPtr(account.RefreshToken) {
		return nil, nil
	}
	if deref(account.AccessToken) == staleAccessToken {
		// 仍是指纹里的旧令牌才刷新；已轮换则直接返回最新快照。
		refreshed, err := r.refreshCore(ctx, account.LinkedSiteId, staleAccessToken, accountID)
		if err != nil || isBlank(refreshed) {
			return nil, err
		}
		account, err = loadAccount(ctx, r.Reader, accountID)
		if err != nil {
			return nil, err
		}
		if account == nil || deref(account.AccessToken) != refreshed {
			return nil, nil
		}
	}
	return account, nil
}

// RefreshBySite 按隐藏站点刷新（转发链路 401 入口）：除策略类错误与调用方取消外，失败一律返回 ""。
func (r *CredentialRefresher) RefreshBySite(ctx context.Context, linkedSiteID, staleAccessToken string) string {
	if linkedSiteID == "" || linkedSiteID == emptyGUID {
		return ""
	}
	accounts, err := accountsByLinkedSite(ctx, r.Reader, linkedSiteID)
	if err != nil || len(accounts) != 1 {
		r.warn("Unable to refresh Google token for linked site", "siteId", linkedSiteID, "error", err)
		return ""
	}
	token, err := r.RefreshForAccount(ctx, accounts[0].Id, staleAccessToken)
	if err != nil {
		var pe *netpolicy.PolicyError
		if errors.As(err, &pe) || (ctx.Err() != nil && errors.Is(err, ctx.Err())) {
			r.warn("Unable to refresh Google token for linked site", "siteId", linkedSiteID, "error", err)
			return ""
		}
		r.warn("Unable to refresh Google token for linked site", "siteId", linkedSiteID, "error", err)
		return ""
	}
	return token
}

// Disable 上游 403 后自动禁用账号与隐藏站点。staleAccessToken 非空时只在库内令牌仍一致时生效。
func (r *CredentialRefresher) Disable(ctx context.Context, linkedSiteID, reason string, staleAccessToken *string) bool {
	candidates, err := accountsByLinkedSite(ctx, r.Reader, linkedSiteID)
	if err != nil || len(candidates) != 1 {
		return false
	}
	releaseLock, err := LockCredentials(ctx, candidates[0].Id)
	if err != nil {
		return false
	}
	defer releaseLock()
	releaseRefresh, err := refreshLocks.Acquire(ctx, strings.ToLower(linkedSiteID))
	if err != nil {
		return false
	}
	defer releaseRefresh()

	tx, err := r.Writer.BeginTx(ctx, nil)
	if err != nil {
		r.warn("Unable to auto-disable Google account for linked site", "siteId", linkedSiteID, "error", err)
		return false
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
		r.invalidate()
	}()
	account, err := loadAccount(ctx, tx, candidates[0].Id)
	if err != nil {
		r.warn("Unable to auto-disable Google account for linked site", "siteId", linkedSiteID, "error", err)
		return false
	}
	// Recheck under the canonical lock: the account must still be the site's only account and still hold the sent token.
	if account == nil || !strings.EqualFold(account.Id, candidates[0].Id) || !strings.EqualFold(account.LinkedSiteId, candidates[0].LinkedSiteId) ||
		(staleAccessToken != nil && deref(account.AccessToken) != *staleAccessToken) {
		return false
	}
	if _, err := tx.ExecContext(ctx, `UPDATE GoogleAccounts SET IsEnabled=0, DisabledByUpstream=1 WHERE Id=? COLLATE NOCASE`, account.Id); err != nil {
		r.warn("Unable to auto-disable Google account for linked site", "siteId", linkedSiteID, "error", err)
		return false
	}
	if site, _ := loadSite(ctx, tx, account.LinkedSiteId); site != nil && site.IsEnabled {
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET IsEnabled=0 WHERE Id=? COLLATE NOCASE`, site.Id); err != nil {
			r.warn("Unable to auto-disable Google account for linked site", "siteId", linkedSiteID, "error", err)
			return false
		}
	}
	if err := tx.Commit(); err != nil {
		r.warn("Unable to auto-disable Google account for linked site", "siteId", linkedSiteID, "error", err)
		return false
	}
	committed = true
	r.warn("Google account auto-disabled after upstream 403", "accountId", account.Id, "reason", reason)
	return true
}

// refreshLocks 站点级刷新互斥（对齐静态 RefreshLocks，key 为 LinkedSiteId 的 N 格式）。
var refreshLocks = &oauthcore.KeyedLock{}

// IsForbiddenResponse 上游 403 判定（结构化状态码，或兼容旧错误文案）。
func IsForbiddenResponse(err error) bool {
	if err == nil {
		return false
	}
	var pe *netpolicy.PolicyError
	if errors.As(err, &pe) {
		return false
	}
	var status *HTTPStatusError
	if errors.As(err, &status) && status.StatusCode == http.StatusForbidden {
		return true
	}
	message := strings.ToLower(err.Error())
	if !strings.Contains(message, "403") {
		return false
	}
	for _, token := range []string{"forbidden", "permission_denied", "permission denied", "returned 403"} {
		if strings.Contains(message, token) {
			return true
		}
	}
	return false
}

// refreshCore 真正的刷新：库内令牌已轮换则直接复用；否则上游刷新并先行落盘（独立 30s 超时）。
// 策略类错误原样上抛；调用方取消不视为失败（返回 ""）。
func (r *CredentialRefresher) refreshCore(ctx context.Context, linkedSiteID, staleAccessToken string, accountID string) (string, error) {
	account, err := loadAccount(ctx, r.Reader, accountID)
	if err != nil {
		return "", err
	}
	if account == nil || isBlankPtr(account.RefreshToken) {
		return "", nil
	}
	// 后台服务或其他并发请求已经完成刷新时直接复用新 token，避免重复轮换。
	if deref(account.AccessToken) != staleAccessToken {
		return deref(account.AccessToken), nil
	}
	if err := ctx.Err(); err != nil {
		return "", nil
	}
	// A sent request can rotate the credential even if the original request is cancelled.
	safety, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	oauth := r.OAuth
	if r.Network != nil {
		rt := r.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id}, "token-refresh")
		oauth = r.OAuth.WithTransport(rt, 30*time.Second)
	}
	tokens, err := oauth.RefreshToken(safety, account.AccountKind, deref(account.RefreshToken))
	if err != nil {
		if ctx.Err() != nil {
			return "", nil
		}
		r.warn("Unable to refresh Google token for linked site", "siteId", linkedSiteID, "error", err)
		return "", err
	}
	provisioner := &Provisioner{Writer: r.Writer, Cache: r.Cache, Logger: r.Logger, Now: r.Now}
	if _, err := provisioner.persistRotationValues(safety, account.Id, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt(r.now())); err != nil {
		if ctx.Err() != nil {
			return "", nil
		}
		r.warn("Unable to refresh Google token for linked site", "siteId", linkedSiteID, "error", err)
		return "", err
	}
	r.invalidate()
	r.info("Google account token refreshed after upstream unauthorized", "accountId", account.Id)
	return tokens.AccessToken, nil
}
