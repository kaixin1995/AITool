package codex

// Codex 凭据持久化与刷新（对齐 .NET CodexCredentialPersistence / CodexCredentialRefreshService /
// CodexTokenRefreshService）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// ---- 凭据落库（写序合同，788394c 八轮反审确立）----
//
// 发布轮换后的凭证：账号五列先独立事务落库，站点 ApiKey 同步随后独立提交。
// 偏态永远落在可自愈的「账号新 / site 旧」侧——site 写失败只保留旧值并告警，
// 账号凭证绝不回滚丢失（下一次 401 刷新会重写 site）。
// 绝不能改成单事务原子提交：那会把失败推向「凭证丢失」的不可自愈侧。

// credentialColumns 账号凭证五列。
const credentialColumns = "AccessToken, RefreshToken, IdToken, TokenExpiresAt, LastRefreshAt"

// SaveCredentials 按写序合同落库。返回 siteSynced=false 表示站点 ApiKey 同步失败
// （账号凭证已安全落库，偏态可自愈），不返回错误。
// recoverReauth：登录恢复「需重新授权」账号时，同事务恢复启用态（凭证已先提交）。
func SaveCredentials(ctx context.Context, writer *sql.DB, accountID string, account *domain.CodexAccount,
	recoverReauth bool, logger *slog.Logger) (siteSynced bool, err error) {
	if account == nil || accountID == "" {
		return false, errors.New("codex: SaveCredentials 缺账号")
	}
	// 第一段：账号凭证五列（独立事务，先行提交；失败回滚并上抛）。
	if err := saveAccountCredentials(ctx, writer, accountID, account); err != nil {
		return false, err
	}
	// 第二段：站点 ApiKey 同步（独立事务；失败不抛——可自愈偏态）。
	if err := syncLinkedSite(ctx, writer, accountID, account, recoverReauth); err != nil {
		if logger != nil {
			logger.Warn("Codex linked site ApiKey sync failed for account; site keeps the old key (self-healing on next refresh)",
				"accountId", accountID, "error", err)
		}
		return false, nil
	}
	return true, nil
}

// dbArg 可空字符串列。
func dbArg(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// dbTimeArg 可空时间列（.NET DateTimeOffset 落库文本）。
func dbTimeArg(t *domain.DbTime) any {
	if t == nil {
		return nil
	}
	return domain.FormatDbTime(t.Time)
}

func saveAccountCredentials(ctx context.Context, writer *sql.DB, accountID string, account *domain.CodexAccount) error {
	conn, err := writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	res, err := conn.ExecContext(ctx,
		"UPDATE CodexAccounts SET AccessToken=?, RefreshToken=?, IdToken=?, TokenExpiresAt=?, LastRefreshAt=? WHERE Id=? COLLATE NOCASE",
		storage.SealArg(dbArg(account.AccessToken)), storage.SealArg(dbArg(account.RefreshToken)), storage.SealArg(dbArg(account.IdToken)),
		dbTimeArg(account.TokenExpiresAt), dbTimeArg(account.LastRefreshAt), accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("Codex account no longer exists.")
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// syncLinkedSite 站点 ApiKey 同步；recoverReauth 时同事务恢复账号启用态。
func syncLinkedSite(ctx context.Context, writer *sql.DB, accountID string, account *domain.CodexAccount, recoverReauth bool) error {
	conn, err := writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	if recoverReauth {
		// 写优先：先抢 SQLite 写锁（与配额/手动切换串行化），再读取最新状态。
		if _, err := conn.ExecContext(ctx, "UPDATE CodexAccounts SET IsEnabled=IsEnabled WHERE 1=0"); err != nil {
			return err
		}
	}
	siteKey := ""
	if account.AccessToken != nil {
		siteKey = *account.AccessToken
	}
	res, err := conn.ExecContext(ctx, "UPDATE Sites SET ApiKey=? WHERE Id=? COLLATE NOCASE", storage.SealText(siteKey), account.LinkedSiteId)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("Codex linked site no longer exists.")
	}
	if recoverReauth {
		if err := recoverAccountState(ctx, conn, accountID, account); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// recoverAccountState 凭证已先提交；恢复状态与站点启停同事务，读取最新的手动禁用和冷却状态。
//
// datetime 列的文本比较口径：物理存储 = 写入时的本地时钟文本（domain.FormatDbTime）；
// Scan 成字符串时 modernc 会格式化成 "…T…Z"（仅是读取呈现，不能拿来做比较）。
// 因此条件写参数用 FormatDbTime 形态，读回值只用于解析成时间比较。
func recoverAccountState(ctx context.Context, conn *sql.Conn, accountID string, account *domain.CodexAccount) error {
	var accessToken, refreshToken, lastRefresh sql.NullString
	var requiresReauth, manuallyDisabled, featureDisabled, quotaCooling int
	err := conn.QueryRowContext(ctx, `SELECT AccessToken, RefreshToken, LastRefreshAt, RequiresReauth, ManuallyDisabled, DisabledByFeatureToggle, IsQuotaCooling
		FROM CodexAccounts WHERE Id=? COLLATE NOCASE`, accountID).
		Scan(&accessToken, &refreshToken, &lastRefresh, &requiresReauth, &manuallyDisabled, &featureDisabled, &quotaCooling)
	if err != nil {
		return fmt.Errorf("Codex credentials changed before account recovery: %w", err)
	}
	if accessToken.String != derefStr(account.AccessToken) || refreshToken.String != derefStr(account.RefreshToken) ||
		!sameDbTime(lastRefresh, account.LastRefreshAt) {
		return errors.New("Codex credentials changed before account recovery.")
	}
	if requiresReauth == 0 {
		return nil
	}
	var featuresEnabled int
	if err := conn.QueryRowContext(ctx,
		"SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&featuresEnabled); err != nil {
		return err
	}
	featureOff := featureDisabled == 1 || featuresEnabled == 0
	enabled := manuallyDisabled == 0 && !featureOff && quotaCooling == 0
	enabledInt := boolToInt(enabled)
	featureOffInt := boolToInt(featureOff)
	res, err := conn.ExecContext(ctx, `UPDATE CodexAccounts SET RequiresReauth=0, IsEnabled=?, DisabledByFeatureToggle=?
		WHERE Id=? COLLATE NOCASE AND RequiresReauth=1 AND AccessToken IS ? AND RefreshToken IS ? AND LastRefreshAt IS ?`,
		enabledInt, featureOffInt, accountID, storage.SealArg(dbArg(account.AccessToken)), storage.SealArg(dbArg(account.RefreshToken)), dbTimeArg(account.LastRefreshAt))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("Codex account state changed before recovery.")
	}
	res, err = conn.ExecContext(ctx, "UPDATE Sites SET IsEnabled=? WHERE Id=? COLLATE NOCASE", enabledInt, account.LinkedSiteId)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("Codex linked site no longer exists.")
	}
	return nil
}

// sameDbTime 读回文本（驱动格式化形态）解析后与期望时刻按落库 100ns 刻度比较，
// 避免 Linux 1ns 时钟在 FormatDbTime 7 位小数截断后与内存 time.Now() 出现亚 100ns 偏差。
func sameDbTime(stored sql.NullString, want *domain.DbTime) bool {
	if !stored.Valid || strings.TrimSpace(stored.String) == "" {
		return want == nil
	}
	if want == nil {
		return false
	}
	got, err := domain.ParseDbStoredText(stored.String)
	return err == nil && domain.FormatDbTime(got.Time) == domain.FormatDbTime(want.Time)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---- 实时刷新（代理命中 401）----

// emptyGUID .NET Guid.Empty。
const emptyGUID = "00000000-0000-0000-0000-000000000000"

// dbQuerier 只读查询面（*sql.DB 满足；测试可注入带副作用的实现）。
type dbQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// RefreshSafetyTimeout 关键段上限：覆盖「刷新请求发出 → 响应落盘」全过程，防止站点锁被长时间占用。
const RefreshSafetyTimeout = 30 * time.Second

// credentialLocks 按账号的凭证锁：覆盖读取、上游轮换和落盘（与后台续期共用，同账号 single-flight）。
var credentialLocks = &oauthcore.KeyedLock{}

// serialDB 数据库串行锁（对齐 .NET db.SerialExecuteAsync）：写库用串行锁包裹，避免并发竞态；
// 不覆盖 HTTP。
var serialDB sync.Mutex

// applyTokens 把 token 端点响应应用到账号：仅在上游返回非空值时覆盖
// （OpenAI 会轮换 refresh_token，但某些响应不返回新值；保留旧值避免被清空导致永久无法刷新）。
func applyTokens(account *domain.CodexAccount, tokens *TokenSet, now time.Time) {
	if tokens.AccessToken != "" {
		account.AccessToken = strPtr(tokens.AccessToken)
	}
	if tokens.RefreshToken != "" {
		account.RefreshToken = strPtr(tokens.RefreshToken)
	}
	if tokens.IDToken != "" {
		account.IdToken = strPtr(tokens.IDToken)
	}
	expiresIn := int64(tokens.ExpiresIn)
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	expiresAt := domain.NewDbTime(now.Add(time.Duration(expiresIn) * time.Second))
	account.TokenExpiresAt = &expiresAt
	lastRefresh := domain.NewDbTime(now)
	account.LastRefreshAt = &lastRefresh
}

// CredentialRefresher 在实时代理请求命中 Codex 上游 401 时立即刷新账号凭证并同步隐藏站点。
type CredentialRefresher struct {
	Writer  *sql.DB
	Reader  dbQuerier
	OAuth   *OAuthClient
	Network netpolicy.BoundClientFactory
	Logger  *slog.Logger
	Now     func() time.Time
	// Invalidate 凭据更新后的缓存失效钩子（可空）。
	Invalidate func()
}

// ProviderKey 实现 oauthcore.RefreshProvider（凭据恢复链按厂商查找刷新器）。
func (r *CredentialRefresher) ProviderKey() string { return "codex" }

// RefreshForAccount 返回可用的 AccessToken：
// 账号不存在/无 refresh_token → ""；令牌已被其他请求刷新 → 直接返回新令牌（不重复刷新）；
// 刷新失败上抛错误（拒绝类为 *oauthcore.RefreshRefusedError）。
func (r *CredentialRefresher) RefreshForAccount(ctx context.Context, accountID, staleAccessToken string) (string, error) {
	release, err := credentialLocks.Acquire(ctx, "codex:"+strings.ToLower(accountID))
	if err != nil {
		return "", err
	}
	defer release()

	account, err := loadCodexAccount(ctx, r.Reader, accountID)
	if err != nil || account == nil {
		return "", err
	}
	if account.RefreshToken == nil || strings.TrimSpace(*account.RefreshToken) == "" {
		return "", nil
	}
	if account.AccessToken == nil || *account.AccessToken != staleAccessToken {
		if account.AccessToken == nil {
			return "", nil
		}
		return *account.AccessToken, nil
	}
	// 关键段独立预算（不随调用方过早取消而留下半写状态）。
	coreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), RefreshSafetyTimeout)
	defer cancel()
	return r.refreshAndPersist(coreCtx, account)
}

// RefreshBySite 按隐藏站点刷新：站点无唯一账号 → ""；刷新异常 → "" 并告警
// （NetworkPolicy 语义的出口策略错误由 ctx/客户端层体现，此处统一吞并为空结果）。
func (r *CredentialRefresher) RefreshBySite(ctx context.Context, linkedSiteID, staleAccessToken string) string {
	if linkedSiteID == "" || linkedSiteID == emptyGUID {
		return ""
	}
	if err := ctx.Err(); err != nil {
		return ""
	}
	rows, err := r.Reader.QueryContext(ctx, "SELECT Id FROM CodexAccounts WHERE LinkedSiteId=? COLLATE NOCASE", linkedSiteID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) != 1 {
		return ""
	}
	token, err := r.RefreshForAccount(ctx, ids[0], staleAccessToken)
	if err != nil {
		// 调用方主动取消不算故障；其余异常（含拒绝）吞并为空结果交由上游流程处理。
		if ctx.Err() == nil && r.Logger != nil {
			r.Logger.Warn("Unable to refresh Codex token for linked site", "siteId", linkedSiteID, "error", err)
		}
		return ""
	}
	return token
}

func parseDbTimePtr(v sql.NullString) *domain.DbTime {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	t, err := domain.ParseDbStoredText(v.String)
	if err != nil {
		return nil
	}
	return &t
}

func (r *CredentialRefresher) refreshAndPersist(ctx context.Context, account *domain.CodexAccount) (string, error) {
	oauth := r.OAuth
	if r.Network != nil {
		rt := r.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: VendorKey, AccountID: account.Id}, "token-refresh")
		oauth = oauth.WithTransport(rt)
	}
	tokens, err := oauth.RefreshToken(ctx, *account.RefreshToken)
	if err != nil {
		return "", err
	}
	now := r.now()
	serialDB.Lock()
	_, saveErr := SaveCredentials(ctx, r.Writer, account.Id, applyTokensCopy(account, tokens, now), false, r.Logger)
	serialDB.Unlock()
	if saveErr != nil {
		return "", saveErr
	}
	if r.Invalidate != nil {
		r.Invalidate()
	}
	if r.Logger != nil {
		r.Logger.Info("Codex account token refreshed after upstream unauthorized", "accountId", account.Id)
	}
	return tokens.AccessToken, nil
}

// applyTokensCopy 在副本上应用，避免原地修改加载的实体（调用方可能仍持有）。
func applyTokensCopy(account *domain.CodexAccount, tokens *TokenSet, now time.Time) *domain.CodexAccount {
	copy := *account
	applyTokens(&copy, tokens, now)
	return &copy
}

func (r *CredentialRefresher) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// ---- 后台续期 ----

const (
	// RenewalScanInterval 扫描周期。
	RenewalScanInterval = 5 * time.Minute
	// RenewalLead 提前刷新量（Codex access_token 有效期约 10-15 天，剩 1 天即刷新）。
	RenewalLead = 24 * time.Hour
	// RenewalMinInterval 同一账号两次成功刷新的最小间隔：限制短有效期 token 的刷新频率。
	RenewalMinInterval = 30 * time.Minute
	// RenewalInterAccountDelay 同轮内每两次刷新间的小延迟，错峰避免瞬时打满上游。
	RenewalInterAccountDelay = 500 * time.Millisecond
	// RenewalFailureBackoff 上游明确拒绝刷新时的临时退避：避免每轮重复请求失效账号。
	RenewalFailureBackoff = time.Hour
)

// TokenRefresher 周期扫描临期的 Codex 账号，用 refresh_token 刷新 access_token，
// 写回 CodexAccount + LinkedSite.ApiKey 并失效路由缓存。无后台循环：
// 由宿主按 RenewalScanInterval 调度 RefreshDueAccounts（插件禁用即停）。
type TokenRefresher struct {
	Writer  *sql.DB
	Reader  dbQuerier
	OAuth   *OAuthClient
	Network netpolicy.BoundClientFactory
	Logger  *slog.Logger
	Now     func() time.Time
	Delay   func(d time.Duration) // 错峰（测试可置空）
	// Invalidate 任一账号更新后的缓存失效钩子（可空）。
	Invalidate func()

	mu      sync.Mutex
	retryAt map[string]time.Time
}

// NewTokenRefresher 创建续期器（初始化退避表）。
func NewTokenRefresher(writer *sql.DB, reader dbQuerier, oauth *OAuthClient, logger *slog.Logger) *TokenRefresher {
	return &TokenRefresher{Writer: writer, Reader: reader, OAuth: oauth, Logger: logger, retryAt: map[string]time.Time{}}
}

// RenewalOutcome 单轮结果（测试与可观测用）。
type RenewalOutcome struct {
	Considered int
	Refreshed  int
}

// RefreshDueAccounts 刷新一轮到期账号。尊重 Codex 功能总开关：关闭时跳过本轮。
func (t *TokenRefresher) RefreshDueAccounts(ctx context.Context) (RenewalOutcome, error) {
	var outcome RenewalOutcome
	var featuresEnabled int
	err := t.Reader.QueryRowContext(ctx, "SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&featuresEnabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return outcome, err
	}
	if featuresEnabled != 1 {
		return outcome, nil
	}
	rows, err := t.Reader.QueryContext(ctx,
		`SELECT Id, AccessToken, RefreshToken, TokenExpiresAt, LastRefreshAt FROM CodexAccounts
		 WHERE RequiresReauth=0 AND RefreshToken IS NOT NULL AND RefreshToken<>''`)
	if err != nil {
		return outcome, err
	}
	var due []renewalCandidate
	for rows.Next() {
		var c renewalCandidate
		var accessToken sql.NullString
		var expiresAt, lastRefresh sql.NullString
		if err := rows.Scan(&c.id, &accessToken, &c.refreshToken, &expiresAt, &lastRefresh); err != nil {
			rows.Close()
			return outcome, err
		}
		c.accessToken = accessToken.String
		c.expiresAt = parseTimePtr(expiresAt)
		c.lastRefresh = parseTimePtr(lastRefresh)
		// 临期：无到期时间 或 到期时间 ≤ now+lead。
		if c.expiresAt != nil && c.expiresAt.After(t.now().Add(RenewalLead)) {
			continue
		}
		due = append(due, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return outcome, err
	}
	// 按到期时间排序（无到期时间的排最前：最急需）。
	sort.SliceStable(due, func(i, j int) bool {
		a, b := due[i].expiresAt, due[j].expiresAt
		if a == nil {
			return b != nil
		}
		if b == nil {
			return false
		}
		return a.Before(*b)
	})

	now := t.now()
	recentFloor := now.Add(-RenewalMinInterval)
	var selected []renewalCandidate
	for _, c := range due {
		// 上游拒绝刷新时暂时跳过该账号，避免每个扫描周期重复触发同一个失败请求。
		if t.shouldBackoff(c.id, now) {
			continue
		}
		// 防刷新风暴：若上游返回的 expires_in 短于提前量，账号会每轮都「临期」。
		// 30 分钟内成功刷新过且尚未真正过期的账号本轮跳过；已过期账号不受限（转发链路急需）。
		if c.expiresAt != nil && c.expiresAt.After(now) && c.lastRefresh != nil && c.lastRefresh.After(recentFloor) {
			continue
		}
		selected = append(selected, c)
	}
	outcome.Considered = len(selected)
	if len(selected) == 0 {
		return outcome, nil
	}

	anyUpdated := false
	for i, c := range selected {
		if err := ctx.Err(); err != nil {
			break
		}
		if i > 0 {
			t.delay(RenewalInterAccountDelay)
		}
		if t.refreshOne(ctx, c) {
			anyUpdated = true
			outcome.Refreshed++
		}
	}
	if anyUpdated && t.Invalidate != nil {
		t.Invalidate()
	}
	return outcome, nil
}

func (t *TokenRefresher) delay(d time.Duration) {
	if t.Delay != nil {
		t.Delay(d)
		return
	}
	time.Sleep(d)
}

func (t *TokenRefresher) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// refreshOne 刷新单个账号。账号凭证锁覆盖重读、上游轮换和落库；数据库串行锁不覆盖 HTTP。
func (t *TokenRefresher) refreshOne(ctx context.Context, c renewalCandidate) bool {
	release, err := credentialLocks.Acquire(ctx, "codex:"+strings.ToLower(c.id))
	if err != nil {
		return false
	}
	defer release()

	updated := false
	func() {
		current, err := loadCodexAccount(ctx, t.Reader, c.id)
		if err != nil || current == nil {
			return
		}
		// 锁内重读：若令牌已被实时代理刷新（与扫描时不同）则本轮跳过。
		if current.RequiresReauth || current.RefreshToken == nil || *current.AccessToken != c.accessToken {
			return
		}
		oauth := t.OAuth
		if t.Network != nil {
			rt := t.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: VendorKey, AccountID: current.Id}, "token-refresh")
			oauth = oauth.WithTransport(rt)
		}
		tokens, err := oauth.RefreshToken(ctx, *current.RefreshToken)
		if err != nil {
			t.classifyFailure(c.id, err)
			return
		}
		serialDB.Lock()
		_, saveErr := SaveCredentials(ctx, t.Writer, c.id, applyTokensCopy(current, tokens, t.now()), false, t.Logger)
		serialDB.Unlock()
		if saveErr != nil {
			if t.Logger != nil {
				t.Logger.Warn("Codex token refresh persist failed", "accountId", c.id, "error", saveErr)
			}
			return
		}
		t.clearBackoff(c.id)
		if t.Logger != nil {
			t.Logger.Info("Codex account token refreshed", "accountId", c.id)
		}
		updated = true
	}()
	return updated
}

// classifyFailure 上游明确拒绝时按状态分类退避；其他异常不退避（下一轮自然重试）。
func (t *TokenRefresher) classifyFailure(accountID string, err error) {
	status := 0
	var refused *oauthcore.RefreshRefusedError
	var endpoint *TokenEndpointError
	switch {
	case errors.As(err, &refused):
		status = refused.StatusCode
	case errors.As(err, &endpoint):
		status = endpoint.StatusCode
	default:
		if t.Logger != nil {
			t.Logger.Warn("Codex token refresh error", "accountId", accountID, "error", err)
		}
		return
	}
	var reason string
	switch {
	case status == 401 || status == 400:
		if status == 401 {
			reason = "Refresh Token 已失效或被上游撤销 (401 Invalid refresh token)"
		} else {
			reason = "请求参数或凭证无效 (400 Bad Request)"
		}
	case status == 403:
		reason = "Token 刷新被上游拒绝 (403 Forbidden)"
	default:
		// 429/5xx 等瞬时失败不退避。
		if t.Logger != nil {
			t.Logger.Warn("Codex token refresh error", "accountId", accountID, "error", err)
		}
		return
	}
	retryAt := t.now().Add(RenewalFailureBackoff)
	t.mu.Lock()
	if t.retryAt == nil {
		t.retryAt = map[string]time.Time{}
	}
	t.retryAt[strings.ToLower(accountID)] = retryAt
	t.mu.Unlock()
	if t.Logger != nil {
		t.Logger.Warn("Codex 账号 Token 刷新失败，已暂停重试；若需使用请在账号管理中重新授权登录",
			"accountId", accountID, "reason", reason, "retryAt", retryAt)
	}
}

func (t *TokenRefresher) shouldBackoff(accountID string, now time.Time) bool {
	key := strings.ToLower(accountID)
	t.mu.Lock()
	defer t.mu.Unlock()
	retryAt, ok := t.retryAt[key]
	if !ok {
		return false
	}
	if now.Before(retryAt) {
		return true
	}
	delete(t.retryAt, key)
	return false
}

func (t *TokenRefresher) clearBackoff(accountID string) {
	t.mu.Lock()
	delete(t.retryAt, strings.ToLower(accountID))
	t.mu.Unlock()
}

func parseTimePtr(v sql.NullString) *time.Time {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	t, err := domain.ParseDbStoredText(v.String)
	if err != nil {
		return nil
	}
	return &t.Time
}

// renewalCandidate 续期候选账号的扫描快照。
type renewalCandidate struct {
	id, accessToken, refreshToken string
	expiresAt, lastRefresh        *time.Time
}

// derefStr / derefTimeArg 条件写比较用的字符串形态（NULL → ""，与 COALESCE 读取一致）。
func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// loadCodexAccount 读取账号（凭据列 + 启用态）；不存在返回 (nil, nil)。
// 时间列为 .NET DateTimeOffset 文本，经 domain.ParseDbTime 解析。
func loadCodexAccount(ctx context.Context, db dbQuerier, accountID string) (*domain.CodexAccount, error) {
	account := &domain.CodexAccount{}
	var accessToken, refreshToken, idToken, email sql.NullString
	var expiresAt, lastRefresh sql.NullString
	err := db.QueryRowContext(ctx, `SELECT Id, DisplayName, Email, AccessToken, RefreshToken, IdToken, TokenExpiresAt, LastRefreshAt, LinkedSiteId,
		IsEnabled, RequiresReauth FROM CodexAccounts WHERE Id=? COLLATE NOCASE`, accountID).
		Scan(&account.Id, &account.DisplayName, &email, &accessToken, &refreshToken, &idToken,
			&expiresAt, &lastRefresh, &account.LinkedSiteId, &account.IsEnabled, &account.RequiresReauth)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	account.Email = nullStrPtr(email)
	account.AccessToken = nullStrPtr(accessToken)
	account.RefreshToken = nullStrPtr(refreshToken)
	account.IdToken = nullStrPtr(idToken)
	account.TokenExpiresAt = parseDbTimePtr(expiresAt)
	account.LastRefreshAt = parseDbTimePtr(lastRefresh)
	return account, nil
}

// nullStrPtr NULL → nil。
func nullStrPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}
