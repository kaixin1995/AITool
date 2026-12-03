package proxywiring

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/core/inspection"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/codex"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/google"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/kimi"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/xai"
	devicehost "github.com/kaixin1995/AITool/go/plugins/oauth/device/host"
	"github.com/kaixin1995/AITool/go/plugins/oauth/device/vendors"
	"github.com/kaixin1995/AITool/go/plugins/pools"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
)

// CacheInvalidatorAdapter 将 metadata.Cache 统一适配为 OAuth/Device/Pools 所需缓存失效接口。
type CacheInvalidatorAdapter struct {
	Cache *metadata.Cache
}

func (a *CacheInvalidatorAdapter) InvalidateRouteTargets() {
	if a != nil && a.Cache != nil {
		a.Cache.Invalidate()
	}
}

func (a *CacheInvalidatorAdapter) InvalidateModelMetadata() {
	if a != nil && a.Cache != nil {
		a.Cache.Invalidate()
	}
}

func (a *CacheInvalidatorAdapter) InvalidateCodexAccounts() {
	if a != nil && a.Cache != nil {
		a.Cache.Invalidate()
	}
}

func (a *CacheInvalidatorAdapter) InvalidateDeletedRouteEntry(string) {
	if a != nil && a.Cache != nil {
		a.Cache.Invalidate()
	}
}

// RoutePolicyAdapter 将 proxy/core.CandidatePolicy + CircuitStore 适配为 inspection.RoutePolicy。
type RoutePolicyAdapter struct {
	Policy *coreproxy.CandidatePolicy
}

func (a *RoutePolicyAdapter) CaptureQuotaRestToken(siteID string) (int64, bool) {
	if a == nil || a.Policy == nil || a.Policy.Circuits == nil || strings.TrimSpace(siteID) == "" {
		return 0, false
	}
	tok := a.Policy.Circuits.CaptureQuotaRestToken(siteID)
	return tok.Version, true
}

func (a *RoutePolicyAdapter) TryRunQuotaRecovery(siteID string, version int64, recovery func() error) bool {
	if a == nil || a.Policy == nil || a.Policy.Circuits == nil || recovery == nil {
		return false
	}
	var recoveryErr error
	ok := a.Policy.Circuits.TryRunQuotaRecovery(coreproxy.QuotaRestReleaseToken{
		SiteID:  siteID,
		Version: version,
	}, func() {
		recoveryErr = recovery()
	})
	return ok && recoveryErr == nil
}

func (a *RoutePolicyAdapter) OnAccountQuotaRecovered(siteID string, version int64) {
	if a == nil || a.Policy == nil || strings.TrimSpace(siteID) == "" {
		return
	}
	a.Policy.OnAccountQuotaRecovered(coreproxy.QuotaRestReleaseToken{
		SiteID:  siteID,
		Version: version,
	})
}

// LoadInspectionSettings 从 SystemRuntimeSettings(Id=1) 读取巡检配置参数。
func LoadInspectionSettings(ctx context.Context, reader *sql.DB) (inspection.InspectionSettings, error) {
	var row domain.SystemRuntimeSettings
	found, err := storage.QueryFirst(ctx, reader, &row, "Id = 1")
	if err != nil {
		return inspection.InspectionSettings{}, err
	}
	if !found {
		return inspection.InspectionSettings{}, nil
	}
	return inspection.InspectionSettings{
		OAuthFeaturesEnabled:             row.CodexFeaturesEnabled,
		OAuthInspectionEnabled:           row.CodexInspectionEnabled,
		OAuthInspectionIntervalSeconds:   row.CodexInspectionIntervalSeconds,
		OAuthQuotaMaxCacheHours:          row.CodexQuotaMaxCacheHours,
		OAuthAutoDisableThresholdPercent: row.CodexAutoDisableThresholdPercent,
		OAuthInspectionCacheEnabled:      row.CodexInspectionCacheEnabled,
	}, nil
}

// LoadOAuthFeaturesEnabled 读取 SystemRuntimeSettings.CodexFeaturesEnabled（无行默认 false）。
func LoadOAuthFeaturesEnabled(ctx context.Context, reader *sql.DB) (bool, error) {
	var v int
	err := reader.QueryRowContext(ctx, `SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return v == 1, nil
}

// BuildQuotaProviders 为统一巡检调度器构造全五套 OAuth 厂商的 QuotaProvider 适配器。
func BuildQuotaProviders(
	reader *sql.DB,
	state *oauthcore.StateWriter,
	cache *metadata.Cache,
	codexSvc *codex.QuotaService,
	googleSvc *google.QuotaService,
	kimiSvc *kimi.QuotaService,
	xaiSvc *xai.QuotaService,
	deviceSvc *devicehost.QuotaService,
) []inspection.QuotaProvider {
	out := make([]inspection.QuotaProvider, 0, 5)
	if codexSvc != nil {
		out = append(out, &codexQuotaAdapter{reader: reader, state: state, cache: cache, svc: codexSvc})
	}
	if googleSvc != nil {
		out = append(out, &googleQuotaAdapter{reader: reader, state: state, cache: cache, svc: googleSvc})
	}
	if kimiSvc != nil {
		out = append(out, &kimiQuotaAdapter{reader: reader, state: state, cache: cache, svc: kimiSvc})
	}
	if xaiSvc != nil {
		out = append(out, &xaiQuotaAdapter{reader: reader, state: state, cache: cache, svc: xaiSvc})
	}
	if deviceSvc != nil {
		out = append(out, &deviceQuotaAdapter{svc: deviceSvc})
	}
	return out
}

// DeviceVendorsForPools 从 Device OAuth 插件提取号池支持的 12 厂商描述符列表。
func DeviceVendorsForPools(p *devicehost.Plugin) func() []pools.VendorDescriptor {
	return func() []pools.VendorDescriptor {
		if p == nil || p.Registry() == nil {
			return nil
		}
		all := p.Registry().All()
		out := make([]pools.VendorDescriptor, 0, len(all))
		for _, v := range all {
			out = append(out, pools.VendorDescriptor{
				VendorKey: v.VendorKey(),
				Label:     v.Label(),
			})
		}
		return out
	}
}

func maxWindowPercent(snap inspection.QuotaSnapshot) *float64 {
	var best *float64
	for _, w := range snap.Windows {
		if w.UsedPercent == nil {
			continue
		}
		v := *w.UsedPercent
		if best == nil || v > *best {
			cp := v
			best = &cp
		}
	}
	return best
}

func filterBySiteIDs[T any](items []T, siteIDs []string, siteOf func(T) string, conv func(T) inspection.AccountTarget) []inspection.AccountTarget {
	if len(siteIDs) == 0 {
		return nil
	}
	wanted := make(map[string]struct{}, len(siteIDs))
	for _, s := range siteIDs {
		wanted[strings.ToLower(s)] = struct{}{}
	}
	var out []inspection.AccountTarget
	for _, item := range items {
		if _, ok := wanted[strings.ToLower(siteOf(item))]; ok {
			out = append(out, conv(item))
		}
	}
	return out
}

func dbTimeToUTC(t *domain.DbTime) *time.Time {
	if t == nil || t.Time.IsZero() {
		return nil
	}
	u := t.Time.UTC()
	return &u
}

func derefOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func strPtrIfNonEmpty(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	cp := s
	return &cp
}

func applyQuotaStateChange(
	ctx context.Context,
	state *oauthcore.StateWriter,
	cache *metadata.Cache,
	providerKey, accountID string,
	enabled bool,
	leaseToken string,
) (handled bool, err error) {
	if state == nil {
		return false, nil
	}
	changed, err := state.Change(ctx, providerKey, accountID, enabled, leaseToken)
	if err != nil {
		return true, err
	}
	if !changed {
		return true, errors.New("账号状态未通过资格或租约校验")
	}
	if cache != nil {
		cache.Invalidate()
	}
	return true, nil
}

// ---- Codex ----

type codexQuotaAdapter struct {
	reader *sql.DB
	state  *oauthcore.StateWriter
	cache  *metadata.Cache
	svc    *codex.QuotaService
}

func (a *codexQuotaAdapter) ProviderKey() string { return "codex" }

func (a *codexQuotaAdapter) GetAccounts(ctx context.Context) ([]inspection.AccountTarget, error) {
	var rows []domain.CodexAccount
	if err := storage.QueryAll(ctx, a.reader, &rows, "DisabledByFeatureToggle = 0 ORDER BY LastQuotaCheckedAt ASC"); err != nil {
		return nil, err
	}
	out := make([]inspection.AccountTarget, 0, len(rows))
	for i := range rows {
		out = append(out, codexToTarget(rows[i]))
	}
	return out, nil
}

func (a *codexQuotaAdapter) GetAccount(ctx context.Context, accountID string) (*inspection.AccountTarget, error) {
	var row domain.CodexAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?) AND DisabledByFeatureToggle = 0", accountID)
	if err != nil || !found {
		return nil, err
	}
	t := codexToTarget(row)
	return &t, nil
}

func (a *codexQuotaAdapter) FindByLinkedSiteIds(ctx context.Context, siteIDs []string) ([]inspection.AccountTarget, error) {
	var rows []domain.CodexAccount
	if err := storage.QueryAll(ctx, a.reader, &rows, "1=1"); err != nil {
		return nil, err
	}
	return filterBySiteIDs(rows, siteIDs, func(r domain.CodexAccount) string { return r.LinkedSiteId }, codexToTarget), nil
}

func (a *codexQuotaAdapter) ParseCachedQuota(rawJSON string, checkedAt *time.Time) *inspection.QuotaSnapshot {
	info := codex.ParseCachedQuota(rawJSON, checkedAt)
	if info == nil {
		return nil
	}
	snap := codexInfoToSnapshot(info)
	return &snap
}

func (a *codexQuotaAdapter) Query(ctx context.Context, acc inspection.AccountTarget, forceRefresh bool) (inspection.QuotaSnapshot, error) {
	var row domain.CodexAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?)", acc.AccountID)
	if err != nil {
		return inspection.QuotaSnapshot{}, err
	}
	if !found {
		msg := "账号不存在"
		return inspection.QuotaSnapshot{Success: false, Error: &msg, CheckedAt: time.Now().UTC(), Windows: []inspection.QuotaWindow{}}, nil
	}
	info, err := a.svc.QueryAccount(ctx, &row, forceRefresh)
	if err != nil {
		return inspection.QuotaSnapshot{}, err
	}
	return codexInfoToSnapshot(info), nil
}

func (a *codexQuotaAdapter) SelectDisablePercent(snap inspection.QuotaSnapshot) *float64 {
	return maxWindowPercent(snap)
}

func (a *codexQuotaAdapter) SetEnabled(ctx context.Context, acc inspection.AccountTarget, enabled bool, reason string) error {
	if strings.EqualFold(reason, "quota-threshold") || strings.EqualFold(reason, "quota-recovered") {
		if handled, err := applyQuotaStateChange(ctx, a.state, a.cache, "codex", acc.AccountID, enabled, acc.QuotaRecheckLeaseToken); handled {
			return err
		}
	}
	var row domain.CodexAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?)", acc.AccountID)
	if err != nil || !found {
		return err
	}
	a.svc.SetEnabled(ctx, &row, enabled, reason)
	return nil
}

func codexToTarget(r domain.CodexAccount) inspection.AccountTarget {
	return inspection.AccountTarget{
		ProviderKey:             "codex",
		AccountID:               r.Id,
		DisplayName:             r.DisplayName,
		LinkedSiteID:            r.LinkedSiteId,
		IsEnabled:               r.IsEnabled,
		IsQuotaCooling:          r.IsQuotaCooling,
		DisabledByFeatureToggle: r.DisabledByFeatureToggle,
		ManuallyDisabled:        r.ManuallyDisabled,
		DisabledByUpstream:      r.RequiresReauth,
		TokenExpiresAt:          dbTimeToUTC(r.TokenExpiresAt),
		LastQuotaCheckedAt:      dbTimeToUTC(r.LastQuotaCheckedAt),
		LastQuotaRawJson:        derefOrEmpty(r.LastQuotaRawJson),
	}
}

func codexInfoToSnapshot(info *codex.QuotaInfo) inspection.QuotaSnapshot {
	if info == nil {
		return inspection.QuotaSnapshot{}
	}
	wins := make([]inspection.QuotaWindow, 0, len(info.Windows))
	for _, w := range info.Windows {
		wins = append(wins, inspection.QuotaWindow{
			ID:                 w.ID,
			Label:              w.Label,
			UsedPercent:        w.UsedPercent,
			ResetLabel:         strPtrIfNonEmpty(w.ResetLabel),
			ResetAtUtc:         w.ResetAtUTC,
			LimitWindowSeconds: w.LimitWindowSeconds,
		})
	}
	return inspection.QuotaSnapshot{
		Success:              info.Success,
		Error:                strPtrIfNonEmpty(info.Error),
		UpstreamUnauthorized: info.UpstreamUnauthorized,
		PlanType:             strPtrIfNonEmpty(info.PlanType),
		RawJSON:              info.RawJSON,
		CheckedAt:            info.CheckedAt,
		Windows:              wins,
	}
}

// ---- Google Antigravity ----

type googleQuotaAdapter struct {
	reader *sql.DB
	state  *oauthcore.StateWriter
	cache  *metadata.Cache
	svc    *google.QuotaService
}

func (a *googleQuotaAdapter) ProviderKey() string { return "google" }

func (a *googleQuotaAdapter) GetAccounts(ctx context.Context) ([]inspection.AccountTarget, error) {
	var rows []domain.GoogleAccount
	if err := storage.QueryAll(ctx, a.reader, &rows, "DisabledByFeatureToggle = 0 ORDER BY LastQuotaCheckedAt ASC"); err != nil {
		return nil, err
	}
	out := make([]inspection.AccountTarget, 0, len(rows))
	for i := range rows {
		out = append(out, googleToTarget(rows[i]))
	}
	return out, nil
}

func (a *googleQuotaAdapter) GetAccount(ctx context.Context, accountID string) (*inspection.AccountTarget, error) {
	var row domain.GoogleAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?) AND DisabledByFeatureToggle = 0", accountID)
	if err != nil || !found {
		return nil, err
	}
	t := googleToTarget(row)
	return &t, nil
}

func (a *googleQuotaAdapter) FindByLinkedSiteIds(ctx context.Context, siteIDs []string) ([]inspection.AccountTarget, error) {
	var rows []domain.GoogleAccount
	if err := storage.QueryAll(ctx, a.reader, &rows, "1=1"); err != nil {
		return nil, err
	}
	return filterBySiteIDs(rows, siteIDs, func(r domain.GoogleAccount) string { return r.LinkedSiteId }, googleToTarget), nil
}

func (a *googleQuotaAdapter) ParseCachedQuota(rawJSON string, _ *time.Time) *inspection.QuotaSnapshot {
	info := google.ParseCachedQuota(rawJSON)
	if info == nil {
		return nil
	}
	snap := googleInfoToSnapshot(info)
	return &snap
}

func (a *googleQuotaAdapter) Query(ctx context.Context, acc inspection.AccountTarget, forceRefresh bool) (inspection.QuotaSnapshot, error) {
	var row domain.GoogleAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?)", acc.AccountID)
	if err != nil {
		return inspection.QuotaSnapshot{}, err
	}
	if !found {
		msg := "账号不存在"
		return inspection.QuotaSnapshot{Success: false, Error: &msg, CheckedAt: time.Now().UTC(), Windows: []inspection.QuotaWindow{}}, nil
	}
	info, err := a.svc.Query(ctx, &row, forceRefresh)
	if err != nil {
		return inspection.QuotaSnapshot{}, err
	}
	return googleInfoToSnapshot(info), nil
}

func (a *googleQuotaAdapter) SelectDisablePercent(snap inspection.QuotaSnapshot) *float64 {
	wins := make([]google.QuotaWindow, 0, len(snap.Windows))
	for _, w := range snap.Windows {
		pct := 0.0
		if w.UsedPercent != nil {
			pct = *w.UsedPercent
		}
		wins = append(wins, google.QuotaWindow{
			ID:                 w.ID,
			Label:              w.Label,
			UsedPercent:        pct,
			ResetLabel:         derefOrEmpty(w.ResetLabel),
			ResetAtUtc:         w.ResetAtUtc,
			LimitWindowSeconds: w.LimitWindowSeconds,
		})
	}
	return google.SelectDisablePercent(wins)
}

func (a *googleQuotaAdapter) SetEnabled(ctx context.Context, acc inspection.AccountTarget, enabled bool, reason string) error {
	if strings.EqualFold(reason, "quota-threshold") || strings.EqualFold(reason, "quota-recovered") {
		if handled, err := applyQuotaStateChange(ctx, a.state, a.cache, "google", acc.AccountID, enabled, acc.QuotaRecheckLeaseToken); handled {
			return err
		}
	}
	var row domain.GoogleAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?)", acc.AccountID)
	if err != nil || !found {
		return err
	}
	a.svc.SetEnabled(ctx, &row, enabled, reason)
	return nil
}

func googleToTarget(r domain.GoogleAccount) inspection.AccountTarget {
	return inspection.AccountTarget{
		ProviderKey:             "google",
		AccountID:               r.Id,
		DisplayName:             r.DisplayName,
		LinkedSiteID:            r.LinkedSiteId,
		IsEnabled:               r.IsEnabled,
		IsQuotaCooling:          r.IsQuotaCooling,
		DisabledByFeatureToggle: r.DisabledByFeatureToggle,
		ManuallyDisabled:        r.ManuallyDisabled,
		DisabledByUpstream:      r.DisabledByUpstream || r.RequiresReauth,
		TokenExpiresAt:          dbTimeToUTC(r.TokenExpiresAt),
		LastQuotaCheckedAt:      dbTimeToUTC(r.LastQuotaCheckedAt),
		LastQuotaRawJson:        derefOrEmpty(r.LastQuotaRawJson),
	}
}

func googleInfoToSnapshot(info *google.QuotaInfo) inspection.QuotaSnapshot {
	if info == nil {
		return inspection.QuotaSnapshot{}
	}
	wins := make([]inspection.QuotaWindow, 0, len(info.Windows))
	for _, w := range info.Windows {
		pct := w.UsedPercent
		wins = append(wins, inspection.QuotaWindow{
			ID:                 w.ID,
			Label:              w.Label,
			UsedPercent:        &pct,
			ResetLabel:         strPtrIfNonEmpty(w.ResetLabel),
			ResetAtUtc:         w.ResetAtUtc,
			LimitWindowSeconds: w.LimitWindowSeconds,
		})
	}
	return inspection.QuotaSnapshot{
		Success:              info.Success,
		Error:                info.Error,
		UpstreamUnauthorized: info.UpstreamUnauthorized,
		PlanType:             info.PlanType,
		RawJSON:              info.RawJson,
		CheckedAt:            info.CheckedAt,
		Windows:              wins,
	}
}

// ---- Kimi ----

type kimiQuotaAdapter struct {
	reader *sql.DB
	state  *oauthcore.StateWriter
	cache  *metadata.Cache
	svc    *kimi.QuotaService
}

func (a *kimiQuotaAdapter) ProviderKey() string { return "kimi" }

func (a *kimiQuotaAdapter) GetAccounts(ctx context.Context) ([]inspection.AccountTarget, error) {
	var rows []domain.KimiAccount
	if err := storage.QueryAll(ctx, a.reader, &rows, "IsDeleted = 0 AND DisabledByFeatureToggle = 0 ORDER BY LastQuotaCheckedAt ASC"); err != nil {
		return nil, err
	}
	out := make([]inspection.AccountTarget, 0, len(rows))
	for i := range rows {
		out = append(out, kimiToTarget(rows[i]))
	}
	return out, nil
}

func (a *kimiQuotaAdapter) GetAccount(ctx context.Context, accountID string) (*inspection.AccountTarget, error) {
	var row domain.KimiAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?) AND IsDeleted = 0 AND DisabledByFeatureToggle = 0", accountID)
	if err != nil || !found {
		return nil, err
	}
	t := kimiToTarget(row)
	return &t, nil
}

func (a *kimiQuotaAdapter) FindByLinkedSiteIds(ctx context.Context, siteIDs []string) ([]inspection.AccountTarget, error) {
	var rows []domain.KimiAccount
	if err := storage.QueryAll(ctx, a.reader, &rows, "IsDeleted = 0"); err != nil {
		return nil, err
	}
	return filterBySiteIDs(rows, siteIDs, func(r domain.KimiAccount) string { return r.LinkedSiteId }, kimiToTarget), nil
}

func (a *kimiQuotaAdapter) ParseCachedQuota(rawJSON string, _ *time.Time) *inspection.QuotaSnapshot {
	info := kimi.ParseCachedQuota(rawJSON)
	if info == nil {
		return nil
	}
	snap := kimiInfoToSnapshot(info)
	return &snap
}

func (a *kimiQuotaAdapter) Query(ctx context.Context, acc inspection.AccountTarget, forceRefresh bool) (inspection.QuotaSnapshot, error) {
	var row domain.KimiAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?) AND IsDeleted = 0", acc.AccountID)
	if err != nil {
		return inspection.QuotaSnapshot{}, err
	}
	if !found {
		msg := "账号不存在"
		return inspection.QuotaSnapshot{Success: false, Error: &msg, CheckedAt: time.Now().UTC(), Windows: []inspection.QuotaWindow{}}, nil
	}
	info, err := a.svc.Query(ctx, &row, forceRefresh)
	if err != nil {
		return inspection.QuotaSnapshot{}, err
	}
	return kimiInfoToSnapshot(info), nil
}

func (a *kimiQuotaAdapter) SelectDisablePercent(snap inspection.QuotaSnapshot) *float64 {
	return maxWindowPercent(snap)
}

func (a *kimiQuotaAdapter) SetEnabled(ctx context.Context, acc inspection.AccountTarget, enabled bool, reason string) error {
	if strings.EqualFold(reason, "quota-threshold") || strings.EqualFold(reason, "quota-recovered") {
		if handled, err := applyQuotaStateChange(ctx, a.state, a.cache, "kimi", acc.AccountID, enabled, acc.QuotaRecheckLeaseToken); handled {
			return err
		}
	}
	var row domain.KimiAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?) AND IsDeleted = 0", acc.AccountID)
	if err != nil || !found {
		return err
	}
	a.svc.SetEnabled(ctx, &row, enabled, reason)
	return nil
}

func kimiToTarget(r domain.KimiAccount) inspection.AccountTarget {
	return inspection.AccountTarget{
		ProviderKey:             "kimi",
		AccountID:               r.Id,
		DisplayName:             r.DisplayName,
		LinkedSiteID:            r.LinkedSiteId,
		IsEnabled:               r.IsEnabled,
		DisabledByFeatureToggle: r.DisabledByFeatureToggle,
		ManuallyDisabled:        r.ManuallyDisabled,
		DisabledByUpstream:      r.RequiresReauth,
		TokenExpiresAt:          dbTimeToUTC(r.TokenExpiresAt),
		LastQuotaCheckedAt:      dbTimeToUTC(r.LastQuotaCheckedAt),
		LastQuotaRawJson:        derefOrEmpty(r.LastQuotaRawJson),
	}
}

func kimiInfoToSnapshot(info *kimi.QuotaInfo) inspection.QuotaSnapshot {
	if info == nil {
		return inspection.QuotaSnapshot{}
	}
	wins := make([]inspection.QuotaWindow, 0, len(info.Windows))
	for _, w := range info.Windows {
		pct := w.UsedPercent
		wins = append(wins, inspection.QuotaWindow{
			ID:          w.ID,
			Label:       w.Label,
			UsedPercent: &pct,
			ResetLabel:  strPtrIfNonEmpty(w.ResetLabel),
			ResetAtUtc:  w.ResetAtUtc,
		})
	}
	return inspection.QuotaSnapshot{
		Success:              info.Success,
		Error:                info.Error,
		UpstreamUnauthorized: info.UpstreamUnauthorized,
		PlanType:             info.PlanType,
		RawJSON:              info.RawJson,
		CheckedAt:            info.CheckedAt,
		Windows:              wins,
	}
}

// ---- xAI ----

type xaiQuotaAdapter struct {
	reader *sql.DB
	state  *oauthcore.StateWriter
	cache  *metadata.Cache
	svc    *xai.QuotaService
}

func (a *xaiQuotaAdapter) ProviderKey() string { return "xai" }

func (a *xaiQuotaAdapter) GetAccounts(ctx context.Context) ([]inspection.AccountTarget, error) {
	var rows []domain.XaiAccount
	if err := storage.QueryAll(ctx, a.reader, &rows, "IsDeleted = 0 AND DisabledByFeatureToggle = 0 ORDER BY LastQuotaCheckedAt ASC"); err != nil {
		return nil, err
	}
	out := make([]inspection.AccountTarget, 0, len(rows))
	for i := range rows {
		out = append(out, xaiToTarget(rows[i]))
	}
	return out, nil
}

func (a *xaiQuotaAdapter) GetAccount(ctx context.Context, accountID string) (*inspection.AccountTarget, error) {
	var row domain.XaiAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?) AND IsDeleted = 0 AND DisabledByFeatureToggle = 0", accountID)
	if err != nil || !found {
		return nil, err
	}
	t := xaiToTarget(row)
	return &t, nil
}

func (a *xaiQuotaAdapter) FindByLinkedSiteIds(ctx context.Context, siteIDs []string) ([]inspection.AccountTarget, error) {
	var rows []domain.XaiAccount
	if err := storage.QueryAll(ctx, a.reader, &rows, "IsDeleted = 0"); err != nil {
		return nil, err
	}
	return filterBySiteIDs(rows, siteIDs, func(r domain.XaiAccount) string { return r.LinkedSiteId }, xaiToTarget), nil
}

func (a *xaiQuotaAdapter) ParseCachedQuota(rawJSON string, _ *time.Time) *inspection.QuotaSnapshot {
	info := xai.ParseCachedQuota(rawJSON)
	if info == nil {
		return nil
	}
	snap := xaiInfoToSnapshot(info)
	return &snap
}

func (a *xaiQuotaAdapter) Query(ctx context.Context, acc inspection.AccountTarget, forceRefresh bool) (inspection.QuotaSnapshot, error) {
	var row domain.XaiAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?) AND IsDeleted = 0", acc.AccountID)
	if err != nil {
		return inspection.QuotaSnapshot{}, err
	}
	if !found {
		msg := "账号不存在"
		return inspection.QuotaSnapshot{Success: false, Error: &msg, CheckedAt: time.Now().UTC(), Windows: []inspection.QuotaWindow{}}, nil
	}
	info, err := a.svc.Query(ctx, &row, forceRefresh)
	if err != nil {
		return inspection.QuotaSnapshot{}, err
	}
	return xaiInfoToSnapshot(info), nil
}

func (a *xaiQuotaAdapter) SelectDisablePercent(snap inspection.QuotaSnapshot) *float64 {
	return maxWindowPercent(snap)
}

func (a *xaiQuotaAdapter) SetEnabled(ctx context.Context, acc inspection.AccountTarget, enabled bool, reason string) error {
	if strings.EqualFold(reason, "quota-threshold") || strings.EqualFold(reason, "quota-recovered") {
		if handled, err := applyQuotaStateChange(ctx, a.state, a.cache, "xai", acc.AccountID, enabled, acc.QuotaRecheckLeaseToken); handled {
			return err
		}
	}
	var row domain.XaiAccount
	found, err := storage.QueryFirst(ctx, a.reader, &row, "LOWER(Id) = LOWER(?) AND IsDeleted = 0", acc.AccountID)
	if err != nil || !found {
		return err
	}
	a.svc.SetEnabled(ctx, &row, enabled, reason)
	return nil
}

func xaiToTarget(r domain.XaiAccount) inspection.AccountTarget {
	return inspection.AccountTarget{
		ProviderKey:             "xai",
		AccountID:               r.Id,
		DisplayName:             r.DisplayName,
		LinkedSiteID:            r.LinkedSiteId,
		IsEnabled:               r.IsEnabled,
		DisabledByFeatureToggle: r.DisabledByFeatureToggle,
		ManuallyDisabled:        r.ManuallyDisabled,
		DisabledByUpstream:      r.RequiresReauth,
		TokenExpiresAt:          dbTimeToUTC(r.TokenExpiresAt),
		LastQuotaCheckedAt:      dbTimeToUTC(r.LastQuotaCheckedAt),
		LastQuotaRawJson:        derefOrEmpty(r.LastQuotaRawJson),
	}
}

func xaiInfoToSnapshot(info *xai.QuotaInfo) inspection.QuotaSnapshot {
	if info == nil {
		return inspection.QuotaSnapshot{}
	}
	wins := make([]inspection.QuotaWindow, 0, len(info.Windows))
	for _, w := range info.Windows {
		pct := w.UsedPercent
		wins = append(wins, inspection.QuotaWindow{
			ID:          w.ID,
			Label:       w.Label,
			UsedPercent: &pct,
			ResetLabel:  strPtrIfNonEmpty(w.ResetLabel),
			ResetAtUtc:  w.ResetAtUtc,
		})
	}
	return inspection.QuotaSnapshot{
		Success:              info.Success,
		Error:                info.Error,
		UpstreamUnauthorized: info.UpstreamUnauthorized,
		PlanType:             info.PlanType,
		RawJSON:              info.RawJson,
		CheckedAt:            info.CheckedAt,
		Windows:              wins,
	}
}

// ---- Device OAuth (12 厂商通用栈) ----

type deviceQuotaAdapter struct {
	svc *devicehost.QuotaService
}

func (a *deviceQuotaAdapter) ProviderKey() string { return domain.ProviderDeviceOAuth }

func (a *deviceQuotaAdapter) GetAccounts(ctx context.Context) ([]inspection.AccountTarget, error) {
	items, err := a.svc.GetAccounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]inspection.AccountTarget, 0, len(items))
	for _, item := range items {
		out = append(out, deviceTargetToInspection(item))
	}
	return out, nil
}

func (a *deviceQuotaAdapter) GetAccount(ctx context.Context, accountID string) (*inspection.AccountTarget, error) {
	item, err := a.svc.GetAccount(ctx, accountID)
	if err != nil || item == nil {
		return nil, err
	}
	t := deviceTargetToInspection(*item)
	return &t, nil
}

func (a *deviceQuotaAdapter) FindByLinkedSiteIds(ctx context.Context, siteIDs []string) ([]inspection.AccountTarget, error) {
	items, err := a.svc.FindByLinkedSiteIds(ctx, siteIDs)
	if err != nil {
		return nil, err
	}
	out := make([]inspection.AccountTarget, 0, len(items))
	for _, item := range items {
		out = append(out, deviceTargetToInspection(item))
	}
	return out, nil
}

func (a *deviceQuotaAdapter) ParseCachedQuota(rawJSON string, _ *time.Time) *inspection.QuotaSnapshot {
	snap := a.svc.ParseCachedQuota(rawJSON)
	if snap == nil {
		return nil
	}
	out := deviceSnapToInspection(*snap)
	return &out
}

func (a *deviceQuotaAdapter) Query(ctx context.Context, acc inspection.AccountTarget, forceRefresh bool) (inspection.QuotaSnapshot, error) {
	snap, err := a.svc.Query(ctx, acc.AccountID, forceRefresh)
	if err != nil {
		return inspection.QuotaSnapshot{}, err
	}
	return deviceSnapToInspection(snap), nil
}

func (a *deviceQuotaAdapter) SelectDisablePercent(snap inspection.QuotaSnapshot) *float64 {
	return a.svc.SelectDisablePercent(inspectionToDeviceSnap(snap))
}

func (a *deviceQuotaAdapter) SetEnabled(ctx context.Context, acc inspection.AccountTarget, enabled bool, reason string) error {
	return a.svc.SetEnabled(ctx, acc.AccountID, acc.IsEnabled, enabled, reason, acc.QuotaRecheckLeaseToken)
}

func deviceTargetToInspection(t devicehost.QuotaTarget) inspection.AccountTarget {
	return inspection.AccountTarget{
		ProviderKey:             t.ProviderKey,
		AccountID:               t.AccountID,
		DisplayName:             t.DisplayName,
		LinkedSiteID:            t.LinkedSiteID,
		IsEnabled:               t.IsEnabled,
		DisabledByFeatureToggle: t.DisabledByFeatureToggle,
		ManuallyDisabled:        t.ManuallyDisabled,
		DisabledByUpstream:      t.DisabledByUpstream,
		TokenExpiresAt:          t.TokenExpiresAt,
		LastQuotaCheckedAt:      t.LastQuotaCheckedAt,
		LastQuotaRawJson:        t.LastQuotaRawJson,
	}
}

func deviceSnapToInspection(s devicehost.QuotaSnapshot) inspection.QuotaSnapshot {
	wins := make([]inspection.QuotaWindow, 0, len(s.Windows))
	for _, w := range s.Windows {
		var lws *float64
		if w.LimitWindowSeconds != nil {
			f := float64(*w.LimitWindowSeconds)
			lws = &f
		}
		wins = append(wins, inspection.QuotaWindow{
			ID:                 w.ID,
			Label:              w.Label,
			UsedPercent:        w.UsedPercent,
			ResetLabel:         strPtrIfNonEmpty(w.ResetLabel),
			ResetAtUtc:         w.ResetAt(),
			LimitWindowSeconds: lws,
		})
	}
	return inspection.QuotaSnapshot{
		Success:              s.Success,
		Error:                s.Error,
		UpstreamUnauthorized: s.UpstreamUnauthorized,
		PlanType:             s.PlanType,
		RawJSON:              s.RawJSON,
		CheckedAt:            s.CheckedAt,
		Windows:              wins,
	}
}

func inspectionToDeviceSnap(s inspection.QuotaSnapshot) devicehost.QuotaSnapshot {
	out := make([]vendors.Window, 0, len(s.Windows))
	for _, w := range s.Windows {
		item := vendors.Window{
			ID:          w.ID,
			Label:       w.Label,
			UsedPercent: w.UsedPercent,
			ResetLabel:  derefOrEmpty(w.ResetLabel),
		}
		if w.LimitWindowSeconds != nil {
			sec := int64(*w.LimitWindowSeconds)
			item.LimitWindowSeconds = &sec
		}
		out = append(out, item.WithResetAt(w.ResetAtUtc))
	}
	return devicehost.QuotaSnapshot{
		Success:              s.Success,
		Error:                s.Error,
		UpstreamUnauthorized: s.UpstreamUnauthorized,
		PlanType:             s.PlanType,
		RawJSON:              s.RawJSON,
		CheckedAt:            s.CheckedAt,
		Windows:              out,
	}
}
