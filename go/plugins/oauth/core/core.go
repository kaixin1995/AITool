// Package oauthcore G6.1 统一 OAuth 底座（对齐 .NET ForwardCredentialResolver.cs /
// ForwardOAuthInvalidationService.cs / ModelCredentialRecovery.cs / QuotaAccountStateWriter.cs /
// DeviceOAuthRefreshGate + NetworkBoundOAuthClientFactory 的凭证锁面）。
// 发送边界凭据重验 Fail-Closed；失效仅否定实际发送的那份凭据（快照条件写）；
// 配额转换只改启用态、绝不碰凭据或其他禁用原因。
package oauthcore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

// CredentialLease 发送边界凭据租约（对齐 ForwardCredentialLease）。
type CredentialLease struct {
	APIKey       string
	Device       bool
	DeviceVendor string
	Snapshot     *CredentialSnapshot
	Release      func()
}

// CredentialSnapshot 发送凭据快照（失效条件写的全部依据）。
//
// 条件写必须与库内存储逐字节一致：Nullable 列用指针区分 NULL 与空串，
// LastRefreshAtKey 为 LastRefreshAt 列的比较键（本地时钟文本 = 物理存储形态），
// 解析后的 LastRefreshAt 供调用方读取时刻。
type CredentialSnapshot struct {
	Provider      string
	AccountID     string
	SiteID        string
	AccessToken   string
	RefreshToken  *string
	LastRefreshAt *time.Time
	// LastRefreshAtKey LastRefreshAt 列的**比较键**：规范化的本地时钟文本
	// （domain.FormatDbTime 形态 = 物理存储形态）。不能直接用 Scan 读回的文本——
	// modernc 会把 datetime 列格式化成 "…T…Z"，用它做 IS/?= 比较永不匹配。
	LastRefreshAtKey *string
	// accessTokenNull 列为 NULL（AccessToken 因 sentToken 比较保持 string 形态）。
	accessTokenNull bool
}

// CredentialSnapshotEqual 快照等价（供外部构造/比较；不含解析时间）。
func (s *CredentialSnapshot) CredentialSnapshotEqual(other *CredentialSnapshot) bool {
	if s == nil || other == nil {
		return s == other
	}
	return s.Provider == other.Provider && s.AccountID == other.AccountID && s.SiteID == other.SiteID &&
		s.AccessToken == other.AccessToken && s.accessTokenNull == other.accessTokenNull &&
		strPtrEqual(s.RefreshToken, other.RefreshToken) && strPtrEqual(s.LastRefreshAtKey, other.LastRefreshAtKey)
}

// NewCredentialSnapshot 由各专用厂商插件构造发送时快照（accessTokenNull 由空串推断：
// 调用方持有非空 token 时即非 NULL）。lastRefreshAtKey 为 LastRefreshAt 列的比较键
// （FormatDbTime 本地文本形态），可为空表示列为 NULL。
func NewCredentialSnapshot(provider, accountID, siteID, accessToken string, refreshToken *string,
	lastRefreshAt *time.Time, lastRefreshAtKey *string) *CredentialSnapshot {
	return &CredentialSnapshot{
		Provider: provider, AccountID: accountID, SiteID: siteID,
		AccessToken: accessToken, RefreshToken: refreshToken,
		LastRefreshAt: lastRefreshAt, LastRefreshAtKey: lastRefreshAtKey,
		accessTokenNull: accessToken == "",
	}
}

// ForwardRequestInput 发送边界凭据解析输入。
type ForwardRequestInput struct {
	SiteID             string
	TargetAPIKey       string
	TargetBaseURL      string
	ManagedSource      string
	Account            *AccountRef
	AllowNonSiteTarget bool
}

// AccountRef 账号身份。
type AccountRef struct {
	ProviderKey string
	AccountID   string
}

// BlockedError 凭据/站点归属无效（Fail-Closed，code=forward_credential_invalid）。
type BlockedError struct{}

func (BlockedError) Error() string {
	return "The current forwarding credential or site ownership is invalid."
}

// RefreshProvider 各专用厂商的按账号单飞刷新（G6.2~G6.5/Phase 7 注入实现）。
type RefreshProvider interface {
	ProviderKey() string
	// RefreshForAccount 返回刷新后的 AccessToken；拒绝类失败返回 *RefreshRefusedError。
	RefreshForAccount(ctx context.Context, accountID, staleAccessToken string) (string, error)
}

// RefreshRefusedError 刷新被上游确定性拒绝（凭据失效：IsCredentialRejection 命中）。
// StatusCode 为上游 HTTP 状态（400/401/403），供后台续期按状态分类退避。
type RefreshRefusedError struct {
	Reason     string
	StatusCode int
	Cause      error
}

// Error 消息原样透出（对齐 .NET OAuthRefreshRefusedException(message) 的 Message）。
func (e *RefreshRefusedError) Error() string { return e.Reason }

// Unwrap 保留底层哨兵错误，确保 errors.Is 与 errors.As 同时成立。
func (e *RefreshRefusedError) Unwrap() error { return e.Cause }

// CredentialLocks 各专用厂商共用的按账号凭证锁（对齐 NetworkBoundOAuthClientFactory.LockCredentialsAsync 的静态
// KeyedAsyncLock）：实时刷新、后台续期、导入与凭证编辑持有同一把锁。
var CredentialLocks = &KeyedLock{}

// LockCredentials 按厂商 + 账号的凭证锁（账号 Id 不区分大小写）。
func LockCredentials(ctx context.Context, provider, accountID string) (func(), error) {
	return CredentialLocks.Acquire(ctx, provider+":"+strings.ToLower(accountID))
}

// IsCredentialRejection 对齐 .NET OAuthRefreshRefusedException.IsCredentialRejection：
// 仅 400/401/403 且响应体 error（字符串或对象的 code）属于确定性凭据失效错误码。
// 其余（5xx、其他错误码、非 JSON）不是凭据失效的证据，不得据此禁用账号。
// 各专用厂商（Codex/Google/Kimi/xAI/设备 OAuth）刷新端点共用。
func IsCredentialRejection(status int, body string) bool {
	if status != 400 && status != 401 && status != 403 {
		return false
	}
	var root map[string]any
	if json.Unmarshal([]byte(body), &root) != nil || root == nil {
		return false
	}
	raw, has := root["error"]
	if !has {
		return false
	}
	// error 为对象时取其 code；对象无 code → 非拒绝。
	if obj, isObj := raw.(map[string]any); isObj {
		raw, has = obj["code"]
		if !has {
			return false
		}
	}
	code, isStr := raw.(string)
	if !isStr {
		return false
	}
	switch strings.ToLower(code) {
	case "invalid_grant", "invalid_token", "refresh_token_expired", "refresh_token_revoked", "refresh_token_reused":
		return true
	}
	return false
}

// KeyedLock 按键互斥锁（对齐 KeyedAsyncLock：同账号刷新/失效 single-flight，
// 所有权转移信号量模型——同键严格串行，跨键并行）。
type KeyedLock struct {
	mu    sync.Mutex
	locks map[string]*keySem
}

type keySem struct {
	waiters []chan struct{}
}

// Acquire 获取键锁；同键调用者排队等待所有权转移。
func (l *KeyedLock) Acquire(ctx context.Context, key string) (func(), error) {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]*keySem{}
	}
	sem, ok := l.locks[key]
	if !ok {
		sem = &keySem{}
		l.locks[key] = sem
		l.mu.Unlock()
		return func() { l.release(key, sem) }, nil
	}
	ready := make(chan struct{})
	sem.waiters = append(sem.waiters, ready)
	l.mu.Unlock()
	select {
	case <-ctx.Done():
		l.mu.Lock()
		transferred := false
		for i, ch := range sem.waiters {
			if ch == ready {
				sem.waiters = append(sem.waiters[:i], sem.waiters[i+1:]...)
				transferred = true
				break
			}
		}
		l.mu.Unlock()
		// 已被转移通知但取消抢先返回：立即转交下一等待者（否则锁永久悬挂）。
		if !transferred {
			l.release(key, sem)
		}
		return nil, ctx.Err()
	case <-ready:
		return func() { l.release(key, sem) }, nil
	}
}

func (l *KeyedLock) release(key string, sem *keySem) {
	l.mu.Lock()
	if len(sem.waiters) > 0 {
		next := sem.waiters[0]
		sem.waiters = sem.waiters[1:]
		l.mu.Unlock()
		close(next) // 所有权转移
		return
	}
	// 无等待者：摘除条目（后续 Acquire 重新建条目）。
	if cur, ok := l.locks[key]; ok && cur == sem {
		delete(l.locks, key)
	}
	l.mu.Unlock()
}

// Resolver 发送边界凭据重验（站点归属 + 设备 OAuth 凭据快照）。
type Resolver struct {
	Reader *sql.DB
	// DeviceLock 设备账号刷新门（仅 device-oauth 路径获取）。
	DeviceLock *KeyedLock
	Now        func() time.Time
}

const emptyGUID = "00000000-0000-0000-0000-000000000000"

// credentialSnapshotQuery 单语句快照：站点 + 全 owner 表 + 令牌。
// 参数序：前三块（AccessToken/RefreshToken/LastRefreshAt）各 1 provider + 4 账号参数
// （device-oauth 分支走 JOIN 列无参数）；第四块（ExpectedCount）device-oauth 分支
// 自带 o.Id=?，故为 1 provider + 5 账号参数；末尾 JOIN 账号 + siteId。合计 23。
const credentialSnapshotQuery = `
	SELECT s.ManagedSource, s.BaseUrl, d.VendorKey AS DeviceVendorKey,
		CASE ?
			WHEN 'codex' THEN (SELECT c.AccessToken FROM CodexAccounts c WHERE c.Id=? COLLATE NOCASE AND c.LinkedSiteId=s.Id COLLATE NOCASE)
			WHEN 'google' THEN (SELECT g.AccessToken FROM GoogleAccounts g WHERE g.Id=? COLLATE NOCASE AND g.LinkedSiteId=s.Id COLLATE NOCASE)
			WHEN 'kimi' THEN (SELECT k.AccessToken FROM KimiAccounts k WHERE k.Id=? COLLATE NOCASE AND k.LinkedSiteId=s.Id COLLATE NOCASE)
			WHEN 'xai' THEN (SELECT x.AccessToken FROM XaiAccounts x WHERE x.Id=? COLLATE NOCASE AND x.LinkedSiteId=s.Id COLLATE NOCASE)
			WHEN 'device-oauth' THEN d.AccessToken END AS AccessToken,
		CASE ?
			WHEN 'codex' THEN (SELECT c.RefreshToken FROM CodexAccounts c WHERE c.Id=? COLLATE NOCASE)
			WHEN 'google' THEN (SELECT g.RefreshToken FROM GoogleAccounts g WHERE g.Id=? COLLATE NOCASE)
			WHEN 'kimi' THEN (SELECT k.RefreshToken FROM KimiAccounts k WHERE k.Id=? COLLATE NOCASE)
			WHEN 'xai' THEN (SELECT x.RefreshToken FROM XaiAccounts x WHERE x.Id=? COLLATE NOCASE)
			WHEN 'device-oauth' THEN d.RefreshToken END AS RefreshToken,
		CASE ?
			WHEN 'codex' THEN (SELECT c.LastRefreshAt FROM CodexAccounts c WHERE c.Id=? COLLATE NOCASE)
			WHEN 'google' THEN (SELECT g.LastRefreshAt FROM GoogleAccounts g WHERE g.Id=? COLLATE NOCASE)
			WHEN 'kimi' THEN (SELECT k.LastRefreshAt FROM KimiAccounts k WHERE k.Id=? COLLATE NOCASE)
			WHEN 'xai' THEN (SELECT x.LastRefreshAt FROM XaiAccounts x WHERE x.Id=? COLLATE NOCASE)
			WHEN 'device-oauth' THEN d.LastRefreshAt END AS LastRefreshAt,
		(SELECT COUNT(*) FROM CodexAccounts c WHERE c.LinkedSiteId=s.Id COLLATE NOCASE) +
		(SELECT COUNT(*) FROM GoogleAccounts g WHERE g.LinkedSiteId=s.Id COLLATE NOCASE) +
		(SELECT COUNT(*) FROM KimiAccounts k WHERE k.LinkedSiteId=s.Id COLLATE NOCASE AND k.IsDeleted=0) +
		(SELECT COUNT(*) FROM XaiAccounts x WHERE x.LinkedSiteId=s.Id COLLATE NOCASE AND x.IsDeleted=0) +
		(SELECT COUNT(*) FROM DeviceOAuthAccounts o WHERE o.LinkedSiteId=s.Id COLLATE NOCASE AND o.IsDeleted=0) AS OwnerCount,
		CASE ?
			WHEN 'codex' THEN (SELECT COUNT(*) FROM CodexAccounts c WHERE c.LinkedSiteId=s.Id COLLATE NOCASE AND c.Id=? COLLATE NOCASE)
			WHEN 'google' THEN (SELECT COUNT(*) FROM GoogleAccounts g WHERE g.LinkedSiteId=s.Id COLLATE NOCASE AND g.Id=? COLLATE NOCASE)
			WHEN 'kimi' THEN (SELECT COUNT(*) FROM KimiAccounts k WHERE k.LinkedSiteId=s.Id COLLATE NOCASE AND k.Id=? COLLATE NOCASE AND k.IsDeleted=0)
			WHEN 'xai' THEN (SELECT COUNT(*) FROM XaiAccounts x WHERE x.LinkedSiteId=s.Id COLLATE NOCASE AND x.Id=? COLLATE NOCASE AND x.IsDeleted=0)
			WHEN 'device-oauth' THEN (SELECT COUNT(*) FROM DeviceOAuthAccounts o WHERE o.LinkedSiteId=s.Id COLLATE NOCASE AND o.Id=? COLLATE NOCASE AND o.IsDeleted=0)
			ELSE 0 END AS ExpectedCount
	FROM Sites s
	LEFT JOIN DeviceOAuthAccounts d ON d.LinkedSiteId=s.Id COLLATE NOCASE AND d.Id=? COLLATE NOCASE AND d.IsDeleted=0
	WHERE s.Id=? COLLATE NOCASE`

func credentialSnapshotArgs(provider, accountID, siteID string) []any {
	args := make([]any, 0, 23)
	for block := 0; block < 3; block++ {
		args = append(args, provider, accountID, accountID, accountID, accountID)
	}
	// ExpectedCount 块：device-oauth 分支自带 o.Id=?，多一个账号参数。
	args = append(args, provider, accountID, accountID, accountID, accountID, accountID)
	return append(args, accountID, siteID)
}

// Resolve 站点归属与凭据快照单语句校验（语句与连接在调用方发起网络 IO 前结束）。
func (r *Resolver) Resolve(ctx context.Context, input ForwardRequestInput) (*CredentialLease, error) {
	if input.SiteID == "" || input.SiteID == emptyGUID {
		// 非站点目标：仅允许普通站点密钥直发（无账号/无托管来源）。
		if !input.AllowNonSiteTarget || input.Account != nil || strings.TrimSpace(input.ManagedSource) != "" {
			return nil, BlockedError{}
		}
		return &CredentialLease{APIKey: input.TargetAPIKey}, nil
	}
	var managedSource, siteBaseURL sql.NullString
	err := r.Reader.QueryRowContext(ctx, "SELECT ManagedSource, BaseUrl FROM Sites WHERE Id=? COLLATE NOCASE", input.SiteID).
		Scan(&managedSource, &siteBaseURL)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, BlockedError{}
		}
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(nullStr(managedSource)), strings.TrimSpace(input.ManagedSource)) {
		return nil, BlockedError{}
	}
	if !managedSource.Valid || strings.TrimSpace(managedSource.String) == "" {
		if input.Account != nil {
			return nil, BlockedError{}
		}
		return &CredentialLease{APIKey: input.TargetAPIKey}, nil
	}
	provider := providerFor(managedSource.String)
	if provider == "" || input.Account == nil || input.Account.AccountID == "" ||
		input.Account.AccountID == emptyGUID ||
		!strings.EqualFold(input.Account.ProviderKey, provider) ||
		!sameAddress(siteBaseURL.String, input.TargetBaseURL) {
		return nil, BlockedError{}
	}
	isDevice := provider == "device-oauth"
	// 设备 OAuth 账号：发送前拿按账号刷新门，与后台刷新/401 刷新 single-flight，
	// 保证读到的令牌不会在发送途中被刷新替换（租约随返回的 lease.Release 归还）。
	var deviceRelease func()
	if isDevice && r.DeviceLock != nil {
		release, gerr := r.DeviceLock.Acquire(ctx, "device-oauth:"+strings.ToLower(input.Account.AccountID))
		if gerr != nil {
			return nil, gerr
		}
		deviceRelease = release
	}
	releasedOnErr := false
	releaseOnErr := func() {
		if deviceRelease != nil && !releasedOnErr {
			releasedOnErr = true
			deviceRelease()
		}
	}

	accountID := strings.ToLower(input.Account.AccountID)
	var snapManaged, snapBase, deviceVendor sql.NullString
	var accessToken, refreshToken, lastRefreshText sql.NullString
	var ownerCount, expectedCount int64
	err = r.Reader.QueryRowContext(ctx, credentialSnapshotQuery,
		credentialSnapshotArgs(provider, accountID, input.SiteID)...,
	).Scan(&snapManaged, &snapBase, &deviceVendor, &accessToken, &refreshToken, &lastRefreshText, &ownerCount, &expectedCount)
	if err != nil {
		releaseOnErr()
		return nil, BlockedError{}
	}
	if !strings.EqualFold(strings.TrimSpace(nullStr(snapManaged)), strings.TrimSpace(managedSource.String)) ||
		!sameAddress(snapBase.String, input.TargetBaseURL) ||
		ownerCount != 1 || expectedCount != 1 ||
		(isDevice && (!accessToken.Valid || strings.TrimSpace(accessToken.String) == "")) {
		releaseOnErr()
		return nil, BlockedError{}
	}
	snapshot := &CredentialSnapshot{
		Provider:        provider,
		AccountID:       accountID,
		SiteID:          strings.ToLower(input.SiteID),
		AccessToken:     accessToken.String,
		RefreshToken:    nullStrPtr(refreshToken),
		accessTokenNull: !accessToken.Valid,
	}
	// 读回文本解析为时刻；比较键取其本地时钟文本（物理存储形态）。
	if dbt, perr := domain.ParseDbStoredText(lastRefreshText.String); lastRefreshText.Valid && perr == nil {
		t := dbt.Time
		snapshot.LastRefreshAt = &t
		snapshot.LastRefreshAtKey = strPtr(domain.FormatDbTime(t))
	}
	lease := &CredentialLease{Device: isDevice, DeviceVendor: nullStr(deviceVendor), Snapshot: snapshot, Release: deviceRelease}
	if isDevice {
		lease.APIKey = accessToken.String
	} else {
		lease.APIKey = input.TargetAPIKey
	}
	return lease, nil
}

// InvalidationService 只否定实际发送的那份凭据（快照条件写，非过期响应）。
type InvalidationService struct {
	Writer *sql.DB
	// InvalidateCache 路由/账号缓存失效钩子（宿主注入 metadata cache）。
	InvalidateCache func()
}

// Invalidate 401 失效：五表条件 UPDATE（全快照逐字节匹配）+ 站点禁用。
// 条件不匹配（令牌已被刷新替换）= 本次 401 否定的是旧凭据，不得禁用新凭据。
func (s *InvalidationService) Invalidate(ctx context.Context, sentToken string, snapshot *CredentialSnapshot) error {
	if snapshot == nil || sentToken != snapshot.AccessToken {
		return nil
	}
	table, softDelete := providerTable(snapshot.Provider)
	if table == "" {
		return nil
	}
	conn, err := s.Writer.Conn(ctx)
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
	liveClause := ""
	if softDelete {
		liveClause = " AND IsDeleted=0"
	}
	// IS 语义：NULL 与值统一比较（.NET DateTimeOffset/nullable 列 == 参数的 SqlSugar 生成等价）。
	var accessTokenArg any
	if snapshot.accessTokenNull {
		accessTokenArg = nil
	} else {
		accessTokenArg = snapshot.AccessToken
	}
	command := fmt.Sprintf(`UPDATE %s SET RequiresReauth=1, IsEnabled=0
		WHERE Id=? COLLATE NOCASE AND LinkedSiteId=? COLLATE NOCASE AND AccessToken IS ? AND RefreshToken IS ? AND LastRefreshAt IS ?%s`,
		table, liveClause)
	res, uerr := conn.ExecContext(ctx, command,
		snapshot.AccountID, snapshot.SiteID, storage.SealArg(accessTokenArg),
		storage.SealArg(strArg(snapshot.RefreshToken)), strArg(snapshot.LastRefreshAtKey))
	if uerr != nil {
		return uerr
	}
	changed, _ := res.RowsAffected()
	if changed != 0 {
		if _, serr := conn.ExecContext(ctx, "UPDATE Sites SET IsEnabled=0 WHERE Id=? COLLATE NOCASE", snapshot.SiteID); serr != nil {
			return serr
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	if changed != 0 && s.InvalidateCache != nil {
		s.InvalidateCache()
	}
	return nil
}

// providerTable provider → 账号表 + 软删过滤标记。
func providerTable(provider string) (string, bool) {
	switch strings.ToLower(provider) {
	case "codex":
		return "CodexAccounts", false
	case "google":
		return "GoogleAccounts", false
	case "kimi":
		return "KimiAccounts", true
	case "xai":
		return "XaiAccounts", true
	case "device-oauth":
		return "DeviceOAuthAccounts", true
	}
	return "", false
}

func providerFor(managedSource string) string {
	switch strings.ToLower(strings.TrimSpace(managedSource)) {
	case "codex":
		return "codex"
	case "google":
		return "google"
	case "kimi_oauth":
		return "kimi"
	case "xai_oauth":
		return "xai"
	case "device_oauth":
		return "device-oauth"
	}
	return ""
}

// sameAddress 对齐 .NET SameAddress（scheme/idn host/port/userinfo/path 尾斜杠/query/fragment）。
func sameAddress(a, b string) bool {
	left, err1 := url.Parse(a)
	right, err2 := url.Parse(b)
	if err1 != nil || err2 != nil || !left.IsAbs() || !right.IsAbs() {
		return false
	}
	leftUser, rightUser := "", ""
	if left.User != nil {
		leftUser = left.User.String()
	}
	if right.User != nil {
		rightUser = right.User.String()
	}
	return strings.EqualFold(left.Scheme, right.Scheme) &&
		strings.EqualFold(left.Hostname(), right.Hostname()) &&
		urlPort(left) == urlPort(right) &&
		leftUser == rightUser &&
		strings.TrimSuffix(left.Path, "/") == strings.TrimSuffix(right.Path, "/") &&
		left.RawQuery == right.RawQuery &&
		left.Fragment == right.Fragment
}

func urlPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

// ---- 小工具 ----

func nullStr(v sql.NullString) string {
	if v.Valid {
		return v.String
	}
	return ""
}

// nullStrPtr NULL → nil；值 → 指针（保留空串与 NULL 的区别）。
func nullStrPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

// strPtr 字符串取指针。
func strPtr(s string) *string { return &s }

func strArg(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func strPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
