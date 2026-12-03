package sitequota

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	PluginID    = "aitool.sitequota"
	ServiceName = "sitequota"
)

// Deps 站点额度服务依赖。
type Deps struct {
	Writer        *sql.DB
	Reader        *sql.DB
	Providers     []Provider
	ResolveClient ClientResolver
	BalanceLookup func(baseURL string) *BalanceConfig
	DefaultHTTP   *http.Client
	Now           func() time.Time
	Logger        *slog.Logger
}

// Service 站点套餐额度编排服务（同时满足 admincore.SiteQuotaHandler）。
type Service struct {
	d     Deps
	locks oauthcore.KeyedLock
	slots chan struct{}
}

// DefaultProviders 返回内置三大站点额度供应商（Zhipu / DeepSeek / CustomBalance）。
func DefaultProviders() []Provider {
	return []Provider{
		&CustomBalanceProvider{},
		&ZhipuProvider{},
		&DeepSeekProvider{},
	}
}

// NewService 构造站点额度编排服务。
func NewService(d Deps) *Service {
	if len(d.Providers) == 0 {
		d.Providers = DefaultProviders()
	}
	if d.Now == nil {
		d.Now = func() time.Time { return time.Now().UTC() }
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.DefaultHTTP == nil {
		d.DefaultHTTP = &http.Client{Timeout: 20 * time.Second}
	}
	return &Service{
		d:     d,
		slots: make(chan struct{}, 8),
	}
}

// GetOverview 读取全部匹配供应商的站点及已落库密钥缓存（不触发上游查询）。
func (s *Service) GetOverview(ctx context.Context) (any, error) {
	return s.GetOverviewDTOs(ctx)
}

// GetOverviewDTOs 类型化总览查询。
func (s *Service) GetOverviewDTOs(ctx context.Context) ([]SiteDTO, error) {
	var sites []domain.Site
	if err := storage.QueryAll(ctx, s.d.Reader, &sites, "1=1 ORDER BY Name ASC"); err != nil {
		return nil, err
	}
	keysBySite, err := s.loadKeysGrouped(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SiteDTO, 0)
	for _, site := range sites {
		prov := s.matchProvider(site)
		if prov == nil {
			continue
		}
		out = append(out, s.toSiteDTO(site, prov, keysBySite[strings.ToLower(site.Id)]))
	}
	return out, nil
}

// RefreshSite 串行锁定单站、限 8 槽位实查所有密钥并持久化缓存，满足 admincore.SiteQuotaHandler。
func (s *Service) RefreshSite(ctx context.Context, siteID string) (any, bool, error) {
	dto, found, err := s.RefreshSiteDTO(ctx, siteID)
	return dto, found, err
}

// RefreshSiteDTO 类型化单站额度刷新。
func (s *Service) RefreshSiteDTO(ctx context.Context, siteID string) (*SiteDTO, bool, error) {
	var site domain.Site
	found, err := storage.QueryFirst(ctx, s.d.Reader, &site, "LOWER(Id) = LOWER(?)", siteID)
	if err != nil || !found {
		return nil, false, err
	}
	prov := s.matchProvider(site)
	if prov == nil {
		return nil, false, nil
	}

	lockKey := strings.ToLower(strings.ReplaceAll(site.Id, "-", ""))
	release, lerr := s.locks.Acquire(ctx, lockKey)
	if lerr != nil {
		return nil, true, lerr
	}
	defer release()

	var keys []domain.SiteKey
	if err := storage.QueryAll(ctx, s.d.Reader, &keys, "LOWER(SiteId) = LOWER(?)", site.Id); err != nil {
		return nil, true, err
	}
	sortSiteKeys(keys)

	baseCtx := SiteContext{
		SiteID:         site.Id,
		BaseURL:        site.BaseUrl,
		Balance:        s.effectiveBalance(site),
		EgressProxyURL: derefPtr(site.EgressProxyUrl),
		ResolveClient:  s.d.ResolveClient,
		DefaultHTTP:    s.d.DefaultHTTP,
	}

	results := make([]QueryResult, len(keys))
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			select {
			case s.slots <- struct{}{}:
				defer func() { <-s.slots }()
			case <-ctx.Done():
				msg := ctx.Err().Error()
				results[idx] = QueryResult{Error: &msg}
				return
			}
			k := keys[idx]
			kCtx := baseCtx
			kCtx.SiteKeyID = k.Id
			if k.EgressProxyUrl != nil && strings.TrimSpace(*k.EgressProxyUrl) != "" {
				kCtx.EgressProxyURL = strings.TrimSpace(*k.EgressProxyUrl)
			}
			results[idx] = prov.Query(ctx, kCtx, k.KeyValue)
		}(i)
	}
	wg.Wait()

	for i := range keys {
		s.persistKeyResult(ctx, &keys[i], results[i])
	}
	dto := s.toSiteDTO(site, prov, keys)
	return &dto, true, nil
}

func (s *Service) persistKeyResult(ctx context.Context, k *domain.SiteKey, res QueryResult) {
	now := s.d.Now().UTC()
	dbNow := domain.NewDbTime(now)
	k.LastQuotaCheckedAt = &dbNow
	status := "error"
	if res.Success {
		status = "ok"
	} else if res.CredentialInvalid {
		status = "invalid_credential"
	}
	k.LastQuotaStatus = &status
	if res.Success {
		k.LastQuotaError = nil
		raw := res.RawJSON
		k.LastQuotaRawJson = &raw
	} else {
		k.LastQuotaError = res.Error
	}

	rawVal := any(nil)
	if k.LastQuotaRawJson != nil {
		rawVal = *k.LastQuotaRawJson
	}
	errVal := any(nil)
	if k.LastQuotaError != nil {
		errVal = *k.LastQuotaError
	}
	if _, err := s.d.Writer.ExecContext(ctx,
		`UPDATE SiteKeys SET LastQuotaRawJson=?, LastQuotaCheckedAt=?, LastQuotaStatus=?, LastQuotaError=? WHERE Id=? COLLATE NOCASE`,
		rawVal, domain.FormatDbTime(now), status, errVal, k.Id,
	); err != nil && s.d.Logger != nil {
		s.d.Logger.Warn("Persist site key quota failed", "keyId", k.Id, "error", err)
	}
}

func (s *Service) effectiveBalance(site domain.Site) *BalanceConfig {
	if bal := ParseBalanceConfig(site.QuotaBalanceJson); bal != nil {
		return bal
	}
	if s.d.BalanceLookup != nil {
		return s.d.BalanceLookup(site.BaseUrl)
	}
	return nil
}

func (s *Service) matchProvider(site domain.Site) Provider {
	bal := s.effectiveBalance(site)
	sc := SiteContext{SiteID: site.Id, BaseURL: site.BaseUrl, Balance: bal}
	// 自定义余额显式配置优先于域名识别。
	if bal != nil {
		for _, p := range s.d.Providers {
			if strings.EqualFold(p.ProviderKey(), "custom-balance") {
				return p
			}
		}
	}
	for _, p := range s.d.Providers {
		if strings.EqualFold(p.ProviderKey(), "custom-balance") {
			continue
		}
		if p.MatchesSite(sc) {
			return p
		}
	}
	return nil
}

func (s *Service) loadKeysGrouped(ctx context.Context) (map[string][]domain.SiteKey, error) {
	var all []domain.SiteKey
	if err := storage.QueryAll(ctx, s.d.Reader, &all, "1=1"); err != nil {
		return nil, err
	}
	out := map[string][]domain.SiteKey{}
	for _, k := range all {
		sid := strings.ToLower(k.SiteId)
		out[sid] = append(out[sid], k)
	}
	for sid := range out {
		sortSiteKeys(out[sid])
	}
	return out, nil
}

func sortSiteKeys(keys []domain.SiteKey) {
	sort.SliceStable(keys, func(i, j int) bool {
		if keys[i].Priority != keys[j].Priority {
			return keys[i].Priority < keys[j].Priority
		}
		if !keys[i].CreatedAt.Time.Equal(keys[j].CreatedAt.Time) {
			return keys[i].CreatedAt.Time.Before(keys[j].CreatedAt.Time)
		}
		return keys[i].Id < keys[j].Id
	})
}

func (s *Service) toSiteDTO(site domain.Site, prov Provider, keys []domain.SiteKey) SiteDTO {
	kDTOs := make([]KeyDTO, 0, len(keys))
	for _, k := range keys {
		kDTOs = append(kDTOs, s.toKeyDTO(k, prov))
	}
	return SiteDTO{
		SiteID:        site.Id,
		SiteName:      site.Name,
		BaseURL:       site.BaseUrl,
		ProviderKey:   prov.ProviderKey(),
		ProviderLabel: prov.ProviderLabel(),
		Keys:          kDTOs,
	}
}

func (s *Service) toKeyDTO(k domain.SiteKey, prov Provider) KeyDTO {
	status := "never"
	if k.LastQuotaCheckedAt != nil && k.LastQuotaStatus != nil && *k.LastQuotaStatus != "" {
		switch *k.LastQuotaStatus {
		case "ok", "invalid_credential", "error":
			status = *k.LastQuotaStatus
		default:
			status = "error"
		}
	}
	var checkedAt *time.Time
	if k.LastQuotaCheckedAt != nil && !k.LastQuotaCheckedAt.Time.IsZero() {
		u := k.LastQuotaCheckedAt.Time.UTC()
		checkedAt = &u
	}
	var parsed *QueryResult
	if k.LastQuotaRawJson != nil && *k.LastQuotaRawJson != "" {
		parsed = prov.ParseCached(*k.LastQuotaRawJson)
	}
	wins := []Window{}
	bals := []BalanceInfo{}
	var level *string
	if parsed != nil {
		level = parsed.Level
		if len(parsed.Windows) > 0 {
			wins = parsed.Windows
		}
		if len(parsed.Balances) > 0 {
			bals = parsed.Balances
		}
	}
	return KeyDTO{
		KeyID:          k.Id,
		KeyValueMasked: MaskAPIKey(k.KeyValue),
		Remark:         k.Remark,
		Priority:       k.Priority,
		IsEnabled:      k.IsEnabled,
		Status:         status,
		Level:          level,
		Error:          k.LastQuotaError,
		CheckedAtUtc:   checkedAt,
		Windows:        wins,
		Balances:       bals,
	}
}

func derefPtr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Plugin 将站点额度服务注册至微内核 ServiceBus。
type Plugin struct {
	svc *Service
}

func NewPlugin(d Deps) *Plugin { return &Plugin{svc: NewService(d)} }

func (p *Plugin) Service() *Service { return p.svc }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "站点套餐额度",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryAdmin,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapNetworkOutbound,
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
		},
		DefaultEnabled: true,
		Description:    "支持智谱 GLM（含团队版回退）、DeepSeek 官方余额与自定义 JSON 表达式余额查询。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	_ = reg.ProvideService(ServiceName, p.svc)
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)
