package host

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/device/vendors"
)

const quotaResultCacheTTL = 30 * time.Second

// QuotaTarget 供统一巡检与额度查询使用的设备 OAuth 账号视图。
type QuotaTarget struct {
	ProviderKey             string
	AccountID               string
	DisplayName             string
	LinkedSiteID            string
	IsEnabled               bool
	DisabledByFeatureToggle bool
	ManuallyDisabled        bool
	DisabledByUpstream      bool
	TokenExpiresAt          *time.Time
	LastQuotaCheckedAt      *time.Time
	LastQuotaRawJson        string
}

// QuotaSnapshot 单次额度结果快照。
type QuotaSnapshot struct {
	Success              bool             `json:"success"`
	Error                *string          `json:"error"`
	UpstreamUnauthorized bool             `json:"-"`
	PlanType             *string          `json:"planType"`
	RawJSON              string           `json:"-"`
	CheckedAt            time.Time        `json:"-"`
	Windows              []vendors.Window `json:"windows"`
}

type cachedQuotaEntry struct {
	snap      QuotaSnapshot
	expiresAt time.Time
}

// QuotaService Device OAuth 额度查询/缓存/禁用状态切换服务（ProviderKey="device-oauth"）。
type QuotaService struct {
	Writer      *sql.DB
	Reader      *sql.DB
	Registry    *vendors.Registry
	Factory     *vendors.BoundVendorFactory
	Refresher   *Refresher
	StateWriter *oauthcore.StateWriter
	Invalidator *oauthcore.InvalidationService
	Cache       CacheInvalidator
	Logger      *slog.Logger
	Now         func() time.Time

	locks *oauthcore.KeyedLock
	mu    sync.Mutex
	cache map[string]cachedQuotaEntry
}

// NewQuotaService 构造额度服务。
func NewQuotaService(
	writer, reader *sql.DB,
	reg *vendors.Registry,
	factory *vendors.BoundVendorFactory,
	refresher *Refresher,
	sw *oauthcore.StateWriter,
	inv *oauthcore.InvalidationService,
	cache CacheInvalidator,
	logger *slog.Logger,
) *QuotaService {
	if logger == nil {
		logger = slog.Default()
	}
	return &QuotaService{
		Writer:      writer,
		Reader:      reader,
		Registry:    reg,
		Factory:     factory,
		Refresher:   refresher,
		StateWriter: sw,
		Invalidator: inv,
		Cache:       cache,
		Logger:      logger,
		Now:         time.Now,
		locks:       &oauthcore.KeyedLock{},
		cache:       map[string]cachedQuotaEntry{},
	}
}

func (s *QuotaService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// SelectDisablePercent 计算禁用判定百分比（排除 WorkBuddy 三段积分展示窗口）。
func (s *QuotaService) SelectDisablePercent(snap QuotaSnapshot) *float64 {
	var maxPct *float64
	for _, w := range snap.Windows {
		switch w.ID {
		case "wb_credits", "wb_extra", "wb_total":
			continue
		}
		if w.UsedPercent == nil {
			continue
		}
		v := *w.UsedPercent
		if maxPct == nil || v > *maxPct {
			cp := v
			maxPct = &cp
		}
	}
	return maxPct
}

// GetAccounts 列出未删除且未被特性开关禁用的设备 OAuth 账号（按 LastQuotaCheckedAt 升序）。
func (s *QuotaService) GetAccounts(ctx context.Context) ([]QuotaTarget, error) {
	var accounts []domain.DeviceOAuthAccount
	if err := storage.QueryAll(ctx, s.Reader, &accounts, `IsDeleted = 0 AND DisabledByFeatureToggle = 0 ORDER BY LastQuotaCheckedAt ASC`); err != nil {
		return nil, err
	}
	out := make([]QuotaTarget, 0, len(accounts))
	for i := range accounts {
		out = append(out, toQuotaTarget(&accounts[i]))
	}
	return out, nil
}

// GetAccount 查询单个有效账号。
func (s *QuotaService) GetAccount(ctx context.Context, accountID string) (*QuotaTarget, error) {
	var acc domain.DeviceOAuthAccount
	found, err := storage.QueryFirst(ctx, s.Reader, &acc, `LOWER(Id) = LOWER(?) AND IsDeleted = 0 AND DisabledByFeatureToggle = 0`, accountID)
	if err != nil || !found {
		return nil, err
	}
	t := toQuotaTarget(&acc)
	return &t, nil
}

// FindByLinkedSiteIds 根据站点 ID 反查关联设备 OAuth 账号。
func (s *QuotaService) FindByLinkedSiteIds(ctx context.Context, siteIDs []string) ([]QuotaTarget, error) {
	if len(siteIDs) == 0 {
		return nil, nil
	}
	wanted := map[string]bool{}
	for _, id := range siteIDs {
		wanted[strings.ToLower(id)] = true
	}
	var all []domain.DeviceOAuthAccount
	if err := storage.QueryAll(ctx, s.Reader, &all, `IsDeleted = 0`); err != nil {
		return nil, err
	}
	var out []QuotaTarget
	for i := range all {
		if wanted[strings.ToLower(all[i].LinkedSiteId)] {
			out = append(out, toQuotaTarget(&all[i]))
		}
	}
	return out, nil
}

// ParseCachedQuota 逐厂商尝试解析历史缓存额度 JSON。
func (s *QuotaService) ParseCachedQuota(rawJSON string) *QuotaSnapshot {
	if strings.TrimSpace(rawJSON) == "" || s.Registry == nil {
		return nil
	}
	for _, v := range s.Registry.All() {
		if res := v.ParseCachedQuota(rawJSON); res != nil {
			snap := toQuotaSnapshot(*res, s.now().UTC())
			return &snap
		}
	}
	return nil
}

// Query 按账号查询实时额度（30s TTL 缓存 + 单账号互斥锁 + 401 刷新重试 + 快照落库）。
func (s *QuotaService) Query(ctx context.Context, accountID string, forceRefresh bool) (QuotaSnapshot, error) {
	cacheKey := strings.ToLower(strings.ReplaceAll(accountID, "-", ""))
	if !forceRefresh {
		if cached, ok := s.getCached(cacheKey); ok {
			return cached, nil
		}
	}
	release, err := s.locks.Acquire(ctx, cacheKey)
	if err != nil {
		return QuotaSnapshot{}, err
	}
	defer release()

	if !forceRefresh {
		if cached, ok := s.getCached(cacheKey); ok {
			return cached, nil
		}
	}
	snap := s.queryCore(ctx, accountID, true)
	if snap.Success && snap.RawJSON != "" {
		nowStr := domain.FormatDbTime(s.now().UTC())
		if _, werr := s.Writer.ExecContext(ctx,
			`UPDATE DeviceOAuthAccounts SET LastQuotaRawJson=?, LastQuotaCheckedAt=? WHERE Id=? COLLATE NOCASE`,
			snap.RawJSON, nowStr, accountID,
		); werr != nil {
			s.Logger.Warn("Persist device-oauth quota result failed", "accountId", accountID, "error", werr)
		}
	}
	if snap.UpstreamUnauthorized {
		s.delCached(cacheKey)
	} else {
		s.setCached(cacheKey, snap)
	}
	return snap, nil
}

// ForceRefresh 跳过缓存强制刷新单个账号额度。
func (s *QuotaService) ForceRefresh(ctx context.Context, accountID string) QuotaSnapshot {
	t, err := s.GetAccount(ctx, accountID)
	if err != nil || t == nil {
		msg := "账号不存在"
		return QuotaSnapshot{Success: false, Error: &msg, CheckedAt: s.now().UTC(), Windows: []vendors.Window{}}
	}
	snap, qerr := s.Query(ctx, t.AccountID, true)
	if qerr != nil {
		msg := qerr.Error()
		return QuotaSnapshot{Success: false, Error: &msg, CheckedAt: s.now().UTC(), Windows: []vendors.Window{}}
	}
	return snap
}

func (s *QuotaService) queryCore(ctx context.Context, accountID string, allowTokenRefresh bool) QuotaSnapshot {
	failSnap := func(msg string, unauth bool) QuotaSnapshot {
		return QuotaSnapshot{Success: false, Error: &msg, UpstreamUnauthorized: unauth, CheckedAt: s.now().UTC(), Windows: []vendors.Window{}}
	}
	acc, err := loadAccount(ctx, s.Reader, accountID)
	if err != nil || acc == nil || acc.IsDeleted {
		return failSnap("账号不存在", false)
	}
	if acc.RequiresReauth {
		return failSnap("refresh_token 已失效，请重新登录", false)
	}
	v := s.Registry.Find(acc.VendorKey)
	if v == nil {
		return failSnap("未知厂商 "+acc.VendorKey, false)
	}
	if acc.AccessToken == nil || strings.TrimSpace(*acc.AccessToken) == "" {
		return failSnap("账号无 access_token", false)
	}

	var remote vendors.Vendor
	if s.Factory != nil {
		remote, err = s.Factory.ForAccount(acc.VendorKey, acc.Id, acc.IsDeleted, "device-oauth-quota")
		if err != nil {
			return failSnap("额度查询失败："+err.Error(), false)
		}
	} else {
		remote = v
	}

	makeToken := func(a *domain.DeviceOAuthAccount) vendors.TokenSet {
		var exp *time.Time
		if a.TokenExpiresAt != nil {
			t := a.TokenExpiresAt.Time
			exp = &t
		}
		at := ""
		if a.AccessToken != nil {
			at = *a.AccessToken
		}
		return vendors.TokenSet{AccessToken: at, RefreshToken: a.RefreshToken, ExpiresAt: exp}
	}
	makeSnap := func(a *domain.DeviceOAuthAccount) *oauthcore.CredentialSnapshot {
		at := ""
		if a.AccessToken != nil {
			at = *a.AccessToken
		}
		var lr *time.Time
		var lrKey *string
		if a.LastRefreshAt != nil {
			t := a.LastRefreshAt.Time
			lr = &t
			k := domain.FormatDbTime(t)
			lrKey = &k
		}
		return oauthcore.NewCredentialSnapshot(ProviderKey, a.Id, a.LinkedSiteId, at, a.RefreshToken, lr, lrKey)
	}

	credSnap := makeSnap(acc)
	res, err := remote.QueryQuota(ctx, makeToken(acc), acc.ExtraJson)
	if err != nil {
		return failSnap("额度查询失败："+err.Error(), false)
	}
	if res.CredentialInvalid && allowTokenRefresh && acc.RefreshToken != nil && strings.TrimSpace(*acc.RefreshToken) != "" && s.Refresher != nil {
		refreshedAT, rerr := s.Refresher.RefreshForAccount(ctx, acc.Id, credSnap.AccessToken)
		if rerr != nil {
			var refErr *oauthcore.RefreshRefusedError
			if res.UpstreamUnauthorized && errors.As(rerr, &refErr) && s.Invalidator != nil {
				_ = s.Invalidator.Invalidate(ctx, credSnap.AccessToken, credSnap)
			}
			return failSnap("凭证刷新失败，请检查后重试："+rerr.Error(), res.UpstreamUnauthorized)
		}
		if strings.TrimSpace(refreshedAT) == "" {
			return failSnap("凭证刷新未完成，请稍后重试", res.UpstreamUnauthorized)
		}
		reloaded, rerr2 := loadAccount(ctx, s.Reader, acc.Id)
		if rerr2 != nil || reloaded == nil || reloaded.IsDeleted || reloaded.AccessToken == nil || *reloaded.AccessToken != refreshedAT {
			return failSnap("账号凭证已更新，请重试", res.UpstreamUnauthorized)
		}
		acc = reloaded
		credSnap = makeSnap(acc)
		res, err = remote.QueryQuota(ctx, makeToken(acc), acc.ExtraJson)
		if err != nil {
			return failSnap("额度查询失败："+err.Error(), false)
		}
	}
	if res.UpstreamUnauthorized && res.AccessTokenUnauthorized && s.Invalidator != nil {
		_ = s.Invalidator.Invalidate(ctx, credSnap.AccessToken, credSnap)
	}
	return toQuotaSnapshot(res, s.now().UTC())
}

// SetEnabled 配额启用/禁用与特征开关写回。
func (s *QuotaService) SetEnabled(ctx context.Context, accountID string, currentEnabled bool, enabled bool, reason string, leaseToken string) error {
	if (enabled && strings.EqualFold(reason, "quota-recovered")) || (!enabled && strings.EqualFold(reason, "quota-threshold")) {
		if s.StateWriter != nil {
			if _, err := s.StateWriter.Change(ctx, ProviderKey, accountID, enabled, leaseToken); err != nil {
				return err
			}
			if s.Cache != nil {
				s.Cache.InvalidateRouteTargets()
			}
			return nil
		}
	}
	if enabled && s.StateWriter != nil {
		if _, err := s.StateWriter.Enable(ctx, ProviderKey, accountID, reason == "feature-toggle-on", false); err != nil {
			return err
		}
		if s.Cache != nil {
			s.Cache.InvalidateRouteTargets()
		}
		return nil
	}
	acc, err := loadAccount(ctx, s.Reader, accountID)
	if err != nil || acc == nil || acc.IsDeleted {
		return err
	}
	newEnabled := enabled
	newDisFeature := acc.DisabledByFeatureToggle
	if enabled {
		if acc.RequiresReauth {
			return nil
		}
		if reason == "feature-toggle-on" {
			newDisFeature = false
		}
	} else if reason == "feature-toggle-off" {
		newDisFeature = currentEnabled
	}
	if _, err := s.Writer.ExecContext(ctx,
		`UPDATE DeviceOAuthAccounts SET IsEnabled=?, DisabledByFeatureToggle=? WHERE Id=? COLLATE NOCASE`,
		boolToInt(newEnabled), boolToInt(newDisFeature), accountID,
	); err != nil {
		return err
	}
	if acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID {
		_, _ = s.Writer.ExecContext(ctx, `UPDATE Sites SET IsEnabled=? WHERE Id=? COLLATE NOCASE`, boolToInt(newEnabled), acc.LinkedSiteId)
	}
	if s.Cache != nil {
		s.Cache.InvalidateRouteTargets()
	}
	return nil
}

// ApplyFeatureToggle OAuth 总开关切换时批量更新设备账号（保留配额/手动禁用账号不被误启用）。
func (s *QuotaService) ApplyFeatureToggle(ctx context.Context, enabled bool) error {
	var accounts []domain.DeviceOAuthAccount
	if err := storage.QueryAll(ctx, s.Reader, &accounts, `IsDeleted = 0`); err != nil {
		return err
	}
	for _, acc := range accounts {
		if enabled {
			if s.StateWriter != nil {
				if _, err := s.StateWriter.Enable(ctx, ProviderKey, acc.Id, true, true); err != nil {
					return err
				}
			}
			_, _ = s.Writer.ExecContext(ctx,
				`UPDATE DeviceOAuthAccounts SET DisabledByFeatureToggle=0
				 WHERE Id=? COLLATE NOCASE AND RequiresReauth=1 AND DisabledByFeatureToggle=1
				 AND (SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1)=1`,
				acc.Id,
			)
			continue
		}
		_, _ = s.Writer.ExecContext(ctx,
			`UPDATE DeviceOAuthAccounts SET DisabledByFeatureToggle=CASE WHEN IsEnabled=1 OR DisabledByFeatureToggle=1 THEN 1 ELSE 0 END, IsEnabled=0 WHERE Id=? COLLATE NOCASE`,
			acc.Id,
		)
		if acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID {
			_, _ = s.Writer.ExecContext(ctx, `UPDATE Sites SET IsEnabled=0 WHERE Id=? COLLATE NOCASE`, acc.LinkedSiteId)
		}
	}
	if s.Cache != nil {
		s.Cache.InvalidateRouteTargets()
	}
	return nil
}

func (s *QuotaService) getCached(key string) (QuotaSnapshot, bool) {
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	ent, ok := s.cache[key]
	if !ok || !now.Before(ent.expiresAt) {
		delete(s.cache, key)
		return QuotaSnapshot{}, false
	}
	return ent.snap, true
}

func (s *QuotaService) setCached(key string, snap QuotaSnapshot) {
	s.mu.Lock()
	s.cache[key] = cachedQuotaEntry{snap: snap, expiresAt: s.now().UTC().Add(quotaResultCacheTTL)}
	s.mu.Unlock()
}

func (s *QuotaService) delCached(key string) {
	s.mu.Lock()
	delete(s.cache, key)
	s.mu.Unlock()
}

func toQuotaTarget(a *domain.DeviceOAuthAccount) QuotaTarget {
	var exp, checked *time.Time
	if a.TokenExpiresAt != nil {
		t := a.TokenExpiresAt.Time
		exp = &t
	}
	if a.LastQuotaCheckedAt != nil {
		t := a.LastQuotaCheckedAt.Time
		checked = &t
	}
	raw := ""
	if a.LastQuotaRawJson != nil {
		raw = *a.LastQuotaRawJson
	}
	return QuotaTarget{
		ProviderKey:             ProviderKey,
		AccountID:               a.Id,
		DisplayName:             a.DisplayName,
		LinkedSiteID:            a.LinkedSiteId,
		IsEnabled:               a.IsEnabled,
		DisabledByFeatureToggle: a.DisabledByFeatureToggle,
		ManuallyDisabled:        a.ManuallyDisabled,
		DisabledByUpstream:      a.RequiresReauth,
		TokenExpiresAt:          exp,
		LastQuotaCheckedAt:      checked,
		LastQuotaRawJson:        raw,
	}
}

func toQuotaSnapshot(r vendors.QuotaResult, checkedAt time.Time) QuotaSnapshot {
	wins := r.Windows
	if wins == nil {
		wins = []vendors.Window{}
	}
	return QuotaSnapshot{
		Success:              r.Success,
		Error:                r.Error,
		UpstreamUnauthorized: r.UpstreamUnauthorized,
		PlanType:             r.PlanType,
		RawJSON:              r.RawJSON,
		CheckedAt:            checkedAt,
		Windows:              wins,
	}
}
