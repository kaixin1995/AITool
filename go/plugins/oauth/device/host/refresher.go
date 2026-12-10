package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/clientversion"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/device/vendors"
)

const (
	renewalScanInterval  = 5 * time.Minute
	minRefreshInterval   = 5 * time.Minute
	refreshFailureBackoff = 30 * time.Minute
	refreshSafetyTimeout = 30 * time.Second
)

// Refresher 按本地账号 ID 单飞刷新凭据（实现 oauthcore.RefreshProvider 接口，供代理 401/模型目录/额度共用）。
type Refresher struct {
	Writer   *sql.DB
	Reader   *sql.DB
	Registry *vendors.Registry
	Factory  *vendors.BoundVendorFactory
	Cache    CacheInvalidator
	Logger   *slog.Logger
	Now      func() time.Time
}

// NewRefresher 构造凭据刷新器。
func NewRefresher(writer, reader *sql.DB, reg *vendors.Registry, factory *vendors.BoundVendorFactory, cache CacheInvalidator, logger *slog.Logger) *Refresher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Refresher{
		Writer:   writer,
		Reader:   reader,
		Registry: reg,
		Factory:  factory,
		Cache:    cache,
		Logger:   logger,
		Now:      time.Now,
	}
}

func (r *Refresher) ProviderKey() string { return ProviderKey }

func (r *Refresher) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// RefreshForAccount 按账号 ID 强制单飞刷新（实现 oauthcore.RefreshProvider）。
func (r *Refresher) RefreshForAccount(ctx context.Context, accountID, staleAccessToken string) (string, error) {
	return r.refreshCore(ctx, accountID, "", staleAccessToken, true, false, false, nil, nil, "")
}

// RefreshForSite 代理侧按站点 ID 查找唯一拥有账号并刷新。
func (r *Refresher) RefreshForSite(ctx context.Context, linkedSiteID, staleAccessToken string) (string, error) {
	if linkedSiteID == "" || linkedSiteID == emptyGUID {
		return "", nil
	}
	var owners []domain.DeviceOAuthAccount
	if err := storage.QueryAll(ctx, r.Reader, &owners, `LOWER(LinkedSiteId) = LOWER(?) AND IsDeleted = 0`, linkedSiteID); err != nil {
		return "", err
	}
	if len(owners) != 1 {
		return "", nil
	}
	return r.refreshCore(ctx, owners[0].Id, linkedSiteID, staleAccessToken, false, false, false, nil, nil, "")
}

// EnsureFresh fetch-models 前确保凭据未过期并在刷新门下校验一致性。
func (r *Refresher) EnsureFresh(ctx context.Context, accountID string, forceRefresh bool) (vendors.TokenSet, error) {
	initial, err := loadAccount(ctx, r.Reader, accountID)
	if err != nil {
		return vendors.TokenSet{}, err
	}
	if initial == nil || initial.IsDeleted {
		return vendors.TokenSet{}, ErrAccountGone
	}
	stale := ""
	if initial.AccessToken != nil {
		stale = *initial.AccessToken
	}
	access, err := r.refreshCore(ctx, accountID, "", stale, true, !forceRefresh, true, initial.RefreshToken, initial.LastRefreshAt, initial.LinkedSiteId)
	if err != nil {
		return vendors.TokenSet{}, err
	}
	if strings.TrimSpace(access) == "" {
		return vendors.TokenSet{}, errors.New("OAuth credential refresh did not produce an access token.")
	}
	current, err := loadAccount(ctx, r.Reader, accountID)
	if err != nil {
		return vendors.TokenSet{}, err
	}
	if current == nil || current.IsDeleted {
		return vendors.TokenSet{}, ErrAccountGone
	}
	curAT := ""
	if current.AccessToken != nil {
		curAT = *current.AccessToken
	}
	if current.LinkedSiteId != initial.LinkedSiteId || curAT != access {
		return vendors.TokenSet{}, errors.New("OAuth account credential changed while being read.")
	}
	var exp *time.Time
	if current.TokenExpiresAt != nil {
		t := current.TokenExpiresAt.Time
		exp = &t
	}
	return vendors.TokenSet{AccessToken: curAT, RefreshToken: current.RefreshToken, ExpiresAt: exp}, nil
}

func (r *Refresher) refreshCore(
	ctx context.Context,
	accountID string,
	expectedSiteID string,
	staleAccessToken string,
	reportFailure bool,
	onlyIfDue bool,
	requireRefreshToken bool,
	initialRefreshToken *string,
	initialRefreshAt *domain.DbTime,
	initialSiteID string,
) (string, error) {
	release, err := oauthcore.LockCredentials(ctx, ProviderKey, accountID)
	if err != nil {
		return "", err
	}
	defer release()

	acc, err := loadAccount(ctx, r.Reader, accountID)
	if err != nil {
		return "", err
	}
	if acc == nil || acc.IsDeleted {
		return "", nil
	}
	if initialSiteID != "" && !strings.EqualFold(acc.LinkedSiteId, initialSiteID) {
		return "", errors.New("OAuth account site changed while refreshing.")
	}
	if expectedSiteID != "" {
		if !strings.EqualFold(acc.LinkedSiteId, expectedSiteID) {
			return "", nil
		}
		var owners []domain.DeviceOAuthAccount
		if err := storage.QueryAll(ctx, r.Reader, &owners, `LOWER(LinkedSiteId) = LOWER(?) AND IsDeleted = 0`, expectedSiteID); err != nil || len(owners) != 1 {
			return "", err
		}
	}

	curAT := ""
	if acc.AccessToken != nil {
		curAT = *acc.AccessToken
	}
	if onlyIfDue {
		if acc.TokenExpiresAt == nil || acc.TokenExpiresAt.Time.After(r.now().UTC().Add(5*time.Minute)) {
			return curAT, nil
		}
	} else if requireRefreshToken {
		if curAT != staleAccessToken || !strPtrEqual(acc.RefreshToken, initialRefreshToken) || !dbTimePtrEqual(acc.LastRefreshAt, initialRefreshAt) {
			return curAT, nil
		}
	}

	if err := reconcileSiteCredential(ctx, r.Writer, r.Cache, acc.Id); err != nil {
		r.Logger.Warn("Device OAuth site credential repair failed", "accountId", acc.Id, "error", err)
		if reportFailure {
			return "", err
		}
		return "", nil
	}

	if !onlyIfDue && curAT != staleAccessToken {
		return curAT, nil
	}
	if acc.RefreshToken == nil || strings.TrimSpace(*acc.RefreshToken) == "" {
		if requireRefreshToken {
			return "", &oauthcore.RefreshRefusedError{Reason: "OAuth reauthorization required."}
		}
		return "", nil
	}

	var remote vendors.Vendor
	if r.Factory != nil {
		remote, err = r.Factory.ForAccount(acc.VendorKey, acc.Id, acc.IsDeleted, "device-oauth-credential-refresh")
		if err != nil {
			// Fail-Closed：出口网络解析失败（含 PolicyError 或其他错误）绝不回落未绑定网络的共享直连实例。
			return "", err
		}
	}
	if remote == nil && r.Factory == nil && r.Registry != nil {
		remote = r.Registry.Find(acc.VendorKey)
	}
	if remote == nil {
		return "", nil
	}

	coreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshSafetyTimeout)
	defer cancel()

	var expPtr *time.Time
	if acc.TokenExpiresAt != nil {
		t := acc.TokenExpiresAt.Time
		expPtr = &t
	}
	tokens, rerr := remote.RefreshToken(coreCtx, vendors.TokenSet{
		AccessToken:  curAT,
		RefreshToken: acc.RefreshToken,
		ExpiresAt:    expPtr,
	}, acc.ExtraJson)
	if rerr != nil {
		var refErr *oauthcore.RefreshRefusedError
		if errors.As(rerr, &refErr) {
			if reportFailure {
				return "", rerr
			}
			_, _ = r.Writer.ExecContext(context.WithoutCancel(ctx),
				`UPDATE DeviceOAuthAccounts SET RequiresReauth=1 WHERE Id=?`, acc.Id)
			return "", nil
		}
		var pe *netpolicy.PolicyError
		if errors.As(rerr, &pe) {
			return "", rerr
		}
		r.Logger.Warn("Device OAuth credential refresh failed", "accountId", acc.Id)
		if reportFailure {
			return "", rerr
		}
		return "", nil
	}
	if strings.TrimSpace(tokens.AccessToken) == "" {
		err := errors.New("OAuth refresh returned an empty access token.")
		if reportFailure {
			return "", err
		}
		return "", nil
	}

	if err := persistAndReconcileRotation(context.WithoutCancel(ctx), r.Writer, r.Cache, acc, tokens, r.now().UTC()); err != nil {
		if reportFailure {
			return "", err
		}
		return "", nil
	}
	return tokens.AccessToken, nil
}

func persistAndReconcileRotation(ctx context.Context, writer *sql.DB, cache CacheInvalidator, acc *domain.DeviceOAuthAccount, tokens vendors.TokenSet, nowUTC time.Time) error {
	rt := acc.RefreshToken
	if tokens.RefreshToken != nil && strings.TrimSpace(*tokens.RefreshToken) != "" {
		s := strings.TrimSpace(*tokens.RefreshToken)
		rt = &s
	}
	var expArg any
	if tokens.ExpiresAt != nil {
		expArg = domain.FormatDbTime(tokens.ExpiresAt.UTC())
	}
	nowStr := domain.FormatDbTime(nowUTC)
	res, err := writer.ExecContext(ctx,
		`UPDATE DeviceOAuthAccounts SET AccessToken=?, RefreshToken=?, TokenExpiresAt=?, LastRefreshAt=?, RequiresReauth=0, UpdatedAt=? WHERE Id=? AND IsDeleted=0`,
		tokens.AccessToken, rt, expArg, nowStr, nowStr, acc.Id,
	)
	if cache != nil {
		cache.InvalidateRouteTargets()
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("Device OAuth account no longer exists.")
	}
	return reconcileSiteCredential(ctx, writer, cache, acc.Id)
}

func reconcileSiteCredential(ctx context.Context, writer *sql.DB, cache CacheInvalidator, accountID string) error {
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	changed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
		if changed && cache != nil {
			cache.InvalidateRouteTargets()
		}
	}()

	if _, err := tx.ExecContext(ctx, `UPDATE DeviceOAuthAccounts SET UpdatedAt=UpdatedAt WHERE 1=0`); err != nil {
		return err
	}
	acc, err := loadAccount(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if acc == nil || acc.IsDeleted {
		return errors.New("Device OAuth account no longer exists.")
	}
	if acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID {
		if acc.AccessToken == nil || strings.TrimSpace(*acc.AccessToken) == "" {
			return errors.New("Device OAuth account has no usable access token.")
		}
		siteID := acc.LinkedSiteId
		var owners []domain.DeviceOAuthAccount
		if err := storage.QueryAll(ctx, tx, &owners, `LOWER(LinkedSiteId) = LOWER(?) AND IsDeleted = 0`, siteID); err != nil {
			return err
		}
		otherOwner, err := hasOtherSiteOwner(ctx, tx, siteID)
		if err != nil {
			return err
		}
		site, err := loadSite(ctx, tx, siteID)
		if err != nil {
			return err
		}
		ms := ""
		if site != nil && site.ManagedSource != nil {
			ms = *site.ManagedSource
		}
		if len(owners) != 1 || !strings.EqualFold(owners[0].Id, accountID) || otherOwner || site == nil || ms != ManagedSource {
			return errors.New("Device OAuth site ownership changed.")
		}
		if site.ApiKey != *acc.AccessToken {
			if _, err := tx.ExecContext(ctx, `UPDATE Sites SET ApiKey=? WHERE Id=? COLLATE NOCASE`, *acc.AccessToken, siteID); err != nil {
				return err
			}
			changed = true
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

func hasOtherSiteOwner(ctx context.Context, q storage.DBTX, siteID string) (bool, error) {
	queries := []string{
		`SELECT EXISTS(SELECT 1 FROM CodexAccounts WHERE LinkedSiteId=? COLLATE NOCASE)`,
		`SELECT EXISTS(SELECT 1 FROM GoogleAccounts WHERE LinkedSiteId=? COLLATE NOCASE)`,
		`SELECT EXISTS(SELECT 1 FROM KimiAccounts WHERE LinkedSiteId=? COLLATE NOCASE AND IsDeleted=0)`,
		`SELECT EXISTS(SELECT 1 FROM XaiAccounts WHERE LinkedSiteId=? COLLATE NOCASE AND IsDeleted=0)`,
	}
	for _, stmt := range queries {
		var exists int
		if err := q.QueryRowContext(ctx, stmt, siteID).Scan(&exists); err != nil {
			return false, err
		}
		if exists != 0 {
			return true, nil
		}
	}
	return false, nil
}

// BackgroundRefresher 5 分钟后台续期巡检与启动期头/名称规范化。
type BackgroundRefresher struct {
	Writer      *sql.DB
	Reader      *sql.DB
	Registry    *vendors.Registry
	Factory     *vendors.BoundVendorFactory
	VendorLocks *oauthcore.KeyedLock
	Cache       CacheInvalidator
	Logger      *slog.Logger
	Now         func() time.Time

	mu      sync.Mutex
	retryAt map[string]time.Time
}

func NewBackgroundRefresher(writer, reader *sql.DB, reg *vendors.Registry, factory *vendors.BoundVendorFactory, vendorLocks *oauthcore.KeyedLock, cache CacheInvalidator, logger *slog.Logger) *BackgroundRefresher {
	if logger == nil {
		logger = slog.Default()
	}
	if vendorLocks == nil {
		vendorLocks = &oauthcore.KeyedLock{}
	}
	return &BackgroundRefresher{
		Writer:      writer,
		Reader:      reader,
		Registry:    reg,
		Factory:     factory,
		VendorLocks: vendorLocks,
		Cache:       cache,
		Logger:      logger,
		Now:         time.Now,
		retryAt:     map[string]time.Time{},
	}
}

func (b *BackgroundRefresher) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// SyncManagedSiteHeaders 启动时将厂商定义头和每账号 chatHeaders 同步到托管站点（含一次性 Claude 迁移）。
func (b *BackgroundRefresher) SyncManagedSiteHeaders(ctx context.Context) error {
	var listed []domain.DeviceOAuthAccount
	if err := storage.QueryAll(ctx, b.Reader, &listed, `IsDeleted = 0 AND LinkedSiteId <> ? AND LinkedSiteId <> ''`, emptyGUID); err != nil {
		return err
	}
	if len(listed) == 0 {
		return nil
	}
	changed := false
	for _, item := range listed {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var release func()
		if strings.EqualFold(item.VendorKey, "claude") {
			rel, lerr := b.VendorLocks.Acquire(ctx, "claude")
			if lerr != nil {
				return lerr
			}
			release = rel
		}
		acc := &item
		if release != nil {
			reloaded, rerr := loadAccount(ctx, b.Reader, item.Id)
			if rerr != nil || reloaded == nil || reloaded.IsDeleted || reloaded.LinkedSiteId == "" || reloaded.LinkedSiteId == emptyGUID {
				release()
				continue
			}
			acc = reloaded
		}
		v := b.Registry.Find(acc.VendorKey)
		if v == nil || v.ChatSiteConfig() == nil {
			if release != nil {
				release()
			}
			continue
		}
		chat := v.ChatSiteConfig()
		expected := ComputeChatHeadersJSON(chat, acc.ExtraJson)
		site, serr := loadSite(ctx, b.Reader, acc.LinkedSiteId)
		if serr != nil || site == nil || site.ManagedSource == nil || *site.ManagedSource != ManagedSource {
			if release != nil {
				release()
			}
			continue
		}

		headers := map[string]string{}
		keyCase := map[string]string{}
		if site.ExtraHeadersJson != nil && strings.TrimSpace(*site.ExtraHeadersJson) != "" {
			var existing map[string]string
			if err := json.Unmarshal([]byte(*site.ExtraHeadersJson), &existing); err == nil {
				for k, val := range existing {
					headers[k] = val
					keyCase[strings.ToLower(k)] = k
				}
			}
		}

		headersChanged := false
		if strings.EqualFold(acc.VendorKey, "claude") {
			_, hasMarker := keyCase["x-aitool-claude-oauth"]
			firstUpgrade := !hasMarker
			if firstUpgrade {
				for _, old := range []struct{ n, val string }{
					{"user-agent", "claude-cli/2.0.14 (external, cli)"},
					{"anthropic-beta", "oauth-2025-04-20"},
				} {
					if actK, ok := keyCase[old.n]; ok && headers[actK] == old.val {
						delete(headers, actK)
						delete(keyCase, old.n)
						headersChanged = true
					}
				}
				if cnt, merr := MigrateClaudeMappingsTx(ctx, b.Writer, site.Id); merr == nil && cnt > 0 {
					changed = true
				}
			}
		}

		if strings.EqualFold(acc.VendorKey, "workbuddy-cn") || strings.EqualFold(acc.VendorKey, "workbuddy-global") {
			for _, old := range []struct{ n, val string }{
				{"origin", "https://www.codebuddy.cn"},
				{"origin", "https://www.workbuddy.ai"},
				{"referer", "https://www.codebuddy.cn/"},
				{"referer", "https://www.workbuddy.ai/"},
				{"user-agent", "WorkBuddy/" + domain.WorkBuddyClientVersion + " WorkBuddy/" + domain.WorkBuddyClientVersion + " CLI/" + domain.WorkBuddyCliVersion},
				{"user-agent", "WorkBuddy/" + domain.WorkBuddyClientVersion + " workbuddy-ai/" + domain.WorkBuddyClientVersion + " CLI/" + domain.WorkBuddyCliVersion},
				{"x-ide-version", domain.WorkBuddyClientVersion},
			} {
				if actK, ok := keyCase[old.n]; ok && headers[actK] == old.val {
					delete(headers, actK)
					delete(keyCase, old.n)
					headersChanged = true
				}
			}
		}
		if strings.EqualFold(acc.VendorKey, "zcode") {
			if actK, ok := keyCase["user-agent"]; ok && strings.HasPrefix(headers[actK], "ZCode/3.9.1") {
				delete(headers, actK)
				delete(keyCase, "user-agent")
				headersChanged = true
			}
		}

		isWorkBuddy := strings.EqualFold(acc.VendorKey, "workbuddy-cn") || strings.EqualFold(acc.VendorKey, "workbuddy-global")
		var managed map[string]string
		if err := json.Unmarshal([]byte(expected), &managed); err == nil {
			for k, val := range managed {
				lk := strings.ToLower(k)
				actK, ok := keyCase[lk]
				if isWorkBuddy && ok && shouldPreserveNewerWorkBuddyHeader(acc.VendorKey, lk, headers[actK], val) {
					continue
				}
				if !ok || headers[actK] != val {
					if ok && actK != k {
						delete(headers, actK)
					}
					keyCase[lk] = k
					headers[k] = val
					headersChanged = true
				}
			}
		}
		if headersChanged {
			nb, _ := json.Marshal(headers)
			if _, err := b.Writer.ExecContext(ctx, `UPDATE Sites SET ExtraHeadersJson=? WHERE Id=?`, string(nb), site.Id); err != nil {
				b.Logger.Warn("Device OAuth managed site header sync failed", "accountId", acc.Id, "error", err)
			} else {
				changed = true
			}
		}
		if release != nil {
			release()
		}
	}
	if changed && b.Cache != nil {
		b.Cache.InvalidateRouteTargets()
		b.Cache.InvalidateModelMetadata()
	}
	return nil
}

// shouldPreserveNewerWorkBuddyHeader 防止重启同步时把用户通过版本升级/自定义头调高的 WorkBuddy 版本回退到内置默认值。
func shouldPreserveNewerWorkBuddyHeader(vendorKey, lowerHeaderKey, existingVal, managedVal string) bool {
	switch lowerHeaderKey {
	case "x-ide-version":
		ev := strings.TrimSpace(existingVal)
		mv := strings.TrimSpace(managedVal)
		return ev != "" && mv != "" && clientversion.CompareVersions(ev, mv) > 0
	case "user-agent":
		if strings.EqualFold(vendorKey, "workbuddy-global") && !strings.Contains(existingVal, "workbuddy-ai/") {
			return false
		}
		if strings.EqualFold(vendorKey, "workbuddy-cn") && !strings.Contains(existingVal, "WorkBuddy/") {
			return false
		}
		ev := clientversion.ExtractVersion(existingVal)
		mv := clientversion.ExtractVersion(managedVal)
		return ev != "" && mv != "" && clientversion.CompareVersions(ev, mv) > 0
	default:
		return false
	}
}

// NormalizeLegacyDefaultNames 将历史默认名精确更新为精简后的当前默认名（保留用户自定义名）。
func (b *BackgroundRefresher) NormalizeLegacyDefaultNames(ctx context.Context) error {
	var accounts []domain.DeviceOAuthAccount
	if err := storage.QueryAll(ctx, b.Reader, &accounts, `IsDeleted = 0`); err != nil {
		return err
	}
	renames := []struct{ vendor, legacy, current string }{
		{"workbuddy-cn", "WorkBuddy（腾讯 CodeBuddy） 账号", "WorkBuddy 账号"},
	}
	changed := false
	for _, acc := range accounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		for _, rn := range renames {
			if !strings.EqualFold(acc.VendorKey, rn.vendor) || acc.DisplayName != rn.legacy {
				continue
			}
			res, err := b.Writer.ExecContext(ctx,
				`UPDATE DeviceOAuthAccounts SET DisplayName=? WHERE Id=? AND IsDeleted=0 AND DisplayName=? AND IsDisplayNameCustom=?`,
				rn.current, acc.Id, rn.legacy, boolToInt(acc.IsDisplayNameCustom),
			)
			if err == nil {
				if n, _ := res.RowsAffected(); n > 0 {
					changed = true
				}
			}
			if acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID {
				sres, serr := b.Writer.ExecContext(ctx,
					`UPDATE Sites SET Name=? WHERE Id=? AND Name=? AND ManagedSource=?`,
					rn.current, acc.LinkedSiteId, rn.legacy, ManagedSource,
				)
				if serr == nil {
					if n, _ := sres.RowsAffected(); n > 0 {
						changed = true
					}
				}
			}
		}
	}
	if changed && b.Cache != nil {
		b.Cache.InvalidateRouteTargets()
	}
	return nil
}

// RefreshDueAccounts 扫描临期账号与凭证差异修复并刷新（受凭据锁与 OAuth 总开关保护）。
func (b *BackgroundRefresher) RefreshDueAccounts(ctx context.Context) error {
	var featuresEnabled int
	if err := b.Reader.QueryRowContext(ctx, "SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&featuresEnabled); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if featuresEnabled != 1 {
		return nil
	}
	now := b.now().UTC()
	var due []domain.DeviceOAuthAccount
	if err := storage.QueryAll(ctx, b.Reader, &due,
		`IsDeleted=0 AND IsEnabled=1 AND RequiresReauth=0 AND RefreshToken IS NOT NULL AND RefreshToken <> ''`); err != nil {
		return err
	}
	siteKeys := map[string]string{}
	for _, acc := range due {
		if acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID {
			if _, loaded := siteKeys[acc.LinkedSiteId]; !loaded {
				if s, serr := loadSite(ctx, b.Reader, acc.LinkedSiteId); serr == nil && s != nil {
					siteKeys[s.Id] = s.ApiKey
				}
			}
		}
	}

	for _, cand := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		candAT := ""
		if cand.AccessToken != nil {
			candAT = *cand.AccessToken
		}
		mayNeedRepair := cand.LinkedSiteId != "" && cand.LinkedSiteId != emptyGUID && candAT != "" && siteKeys[cand.LinkedSiteId] != candAT
		candV := b.Registry.Find(cand.VendorKey)
		if !mayNeedRepair {
			if candV == nil || cand.TokenExpiresAt == nil || cand.TokenExpiresAt.Time.Sub(now) > candV.RefreshLead() {
				continue
			}
			if cand.LastRefreshAt != nil && now.Sub(cand.LastRefreshAt.Time) < minRefreshInterval {
				continue
			}
		}

		release, err := oauthcore.LockCredentials(ctx, ProviderKey, cand.Id)
		if err != nil {
			return err
		}
		func() {
			defer release()
			acc, err := loadAccount(ctx, b.Reader, cand.Id)
			if err != nil || acc == nil || acc.IsDeleted || !acc.IsEnabled || acc.RequiresReauth ||
				acc.RefreshToken == nil || strings.TrimSpace(*acc.RefreshToken) == "" {
				return
			}
			if rerr := reconcileSiteCredential(ctx, b.Writer, b.Cache, acc.Id); rerr != nil {
				b.Logger.Warn("Device OAuth site credential repair failed", "accountId", acc.Id, "error", rerr)
				return
			}
			curAT := ""
			if acc.AccessToken != nil {
				curAT = *acc.AccessToken
			}
			if curAT != candAT || !strPtrEqual(acc.RefreshToken, cand.RefreshToken) {
				return
			}
			v := b.Registry.Find(acc.VendorKey)
			if v == nil || acc.TokenExpiresAt == nil || acc.TokenExpiresAt.Time.Sub(now) > v.RefreshLead() {
				return
			}
			b.mu.Lock()
			nextRetry := b.retryAt[acc.Id]
			b.mu.Unlock()
			if !nextRetry.IsZero() && now.Before(nextRetry) {
				return
			}
			if acc.LastRefreshAt != nil && now.Sub(acc.LastRefreshAt.Time) < minRefreshInterval {
				return
			}

			var remote vendors.Vendor
			if b.Factory != nil {
				var ferr error
				remote, ferr = b.Factory.ForAccount(acc.VendorKey, acc.Id, acc.IsDeleted, "device-oauth-background-refresh")
				if ferr != nil || remote == nil {
					b.Logger.Warn("Device OAuth background refresh blocked by network policy", "vendor", acc.VendorKey, "accountId", acc.Id, "error", ferr)
					return
				}
			} else {
				remote = v
			}
			expT := acc.TokenExpiresAt.Time
			rctx, rcancel := context.WithTimeout(ctx, refreshSafetyTimeout)
			defer rcancel()
			tokens, rerr := remote.RefreshToken(rctx, vendors.TokenSet{
				AccessToken:  curAT,
				RefreshToken: acc.RefreshToken,
				ExpiresAt:    &expT,
			}, acc.ExtraJson)
			if rerr != nil {
				var refErr *oauthcore.RefreshRefusedError
				if errors.As(rerr, &refErr) {
					nowStr := domain.FormatDbTime(b.now().UTC())
					_, _ = b.Writer.ExecContext(context.WithoutCancel(ctx),
						`UPDATE DeviceOAuthAccounts SET RequiresReauth=1, IsEnabled=0, UpdatedAt=? WHERE Id=? COLLATE NOCASE`, nowStr, acc.Id)
					if acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID {
						_, _ = b.Writer.ExecContext(context.WithoutCancel(ctx),
							`UPDATE Sites SET IsEnabled=0 WHERE Id=? COLLATE NOCASE`, acc.LinkedSiteId)
					}
					if b.Cache != nil {
						b.Cache.InvalidateRouteTargets()
					}
				}
				b.mu.Lock()
				b.retryAt[acc.Id] = now.Add(refreshFailureBackoff)
				b.mu.Unlock()
				b.Logger.Warn("Device OAuth background token refresh failed", "vendor", acc.VendorKey, "accountId", acc.Id, "error", rerr)
				return
			}
			if err := persistAndReconcileRotation(context.Background(), b.Writer, b.Cache, acc, tokens, b.now().UTC()); err != nil {
				b.Logger.Warn("Device OAuth persist rotation failed", "accountId", acc.Id, "error", err)
				return
			}
			b.mu.Lock()
			delete(b.retryAt, acc.Id)
			b.mu.Unlock()
		}()
	}
	return nil
}

func strPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func dbTimePtrEqual(a, b *domain.DbTime) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Time.Equal(b.Time)
}
