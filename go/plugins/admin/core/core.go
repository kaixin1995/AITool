// Package core 基础管理插件（G2.1 站点 + G2.4 AccessKey/系统设置/看板）。
// 端点形状以 frontend/src/api/*.ts + .NET 控制器为 golden source（审计基线对齐）；
// 全部写操作后：metadata.Invalidate() + EventBus metadata.changed（300s 缓存契约）。
// G2.2（models）与 G2.3（routes/compatibility）在 admin/models 与 admin/routes 子包。
package core

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/routegraph"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/internal/tlsconfig"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// SiteQuotaHandler 站点额度供应商适配器（Phase 8 sitequota 插件注入）。
type SiteQuotaHandler interface {
	GetOverview(ctx context.Context) (any, error)
	RefreshSite(ctx context.Context, siteID string) (res any, found bool, err error)
}

// Deps 插件依赖（宿主装配时注入）。
type Deps struct {
	Reader *sql.DB
	Writer *sql.DB
	Cache  *metadata.Cache
	Bus    busIface
	// OnOAuthFeatureToggle OAuth 总开关变化回调（开关↔插件状态双向同步，G2.4）。
	OnOAuthFeatureToggle func(enabled bool)
	// UpdateCircuitOptions 运行时熔断阈值与冷却时长热更新回调。
	UpdateCircuitOptions func(blockDuration time.Duration, failThreshold int)
	// Pricing 模型价格服务（nil = 以工作目录 + 内嵌模板懒创建）。
	Pricing *pricing.Service
	// PriceSource 公开模型价格源服务（nil = 默认懒创建）。
	PriceSource *pricing.SourceService
	// AiComplete AI 助手单轮补全回调（供 /api/admin/models/pricing/ai-query 使用）。
	AiComplete func(ctx context.Context, prompt string) (string, error)
	// VendorCatalog 模型厂商目录服务（nil = 以工作目录 + 内嵌模板懒创建）。
	VendorCatalog *vendorcatalog.Service
	// CatalogHTTP 站点目录抓取出站客户端解析器（nil = 使用 http.DefaultClient 并对配置了代理 URL 的站点 Fail-Closed）。
	CatalogHTTP func(ctx context.Context, egressProxyURL string) (*http.Client, func(), error)
	// CatalogTaskLimit 并发批量抓取最大任务数（<=0 默认 16）。
	CatalogTaskLimit int
	// SiteQuota 站点额度服务适配器（nil = /quota/overview 返回空、/quota/refresh 返回 501）。
	SiteQuota SiteQuotaHandler
	// ExtraVendorResolver 可选声明式模型厂商扩展回退（主目录未匹配归类时尝试）。
	ExtraVendorResolver func(modelName string) (vendorcatalog.Definition, bool)
	// TLS 原生 HTTPS 证书与域名绑定管理器（可空）。
	TLS *tlsconfig.Manager
	// Logger 结构化日志器（nil 时回退 slog.Default()）。
	Logger *slog.Logger
}

type busIface interface {
	Publish(topic string, payload any)
}

// Plugin 管理核心插件。
type Plugin struct {
	d               Deps
	pricingOnce     sync.Once
	pricingLazy     *pricing.Service
	priceSourceOnce sync.Once
	priceSourceLazy *pricing.SourceService
	vendorOnce      sync.Once
	vendorLazy      *vendorcatalog.Service
	catalogOnce     sync.Once
	catalogStore    *siteCatalogStore
}

func New(d Deps) *Plugin { return &Plugin{d: d} }

func (p *Plugin) logger() *slog.Logger {
	if p != nil && p.d.Logger != nil {
		return p.d.Logger
	}
	return slog.Default()
}

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID: "aitool.admin.core", Name: "基础管理", Version: "1.0.0",
		Category:       pluginsdk.CategoryAdmin,
		Capabilities:   []pluginsdk.Capability{pluginsdk.CapAdminRoutes, pluginsdk.CapStorageRead, pluginsdk.CapStorageWrite},
		DefaultEnabled: true,
		Description:    "站点/密钥/系统设置/看板管理 API",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/sites", Mount: p.mountSites})
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/access-keys", Mount: p.mountAccessKeys})
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/system", Mount: p.mountSystem})
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/dashboard", Mount: p.mountDashboard})
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/models", Mount: p.mountModels})
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/route-rules", Mount: p.mountRoutes})
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/compatibility-profiles", Mount: p.mountCompatibility})
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/site-catalog", Mount: p.mountSiteCatalog})
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)

// ---- 通用 ----

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func ok(w http.ResponseWriter, data any, message string) {
	writeJSON(w, http.StatusOK, domain.OK[any](data, message))
}

func fail(w http.ResponseWriter, status int, message, code string) {
	// .NET 的失败响应是非泛型 ApiResponse.Fail(...)：没有 data 键。
	writeJSON(w, status, domain.Failure(message, code))
}

func readBody(w http.ResponseWriter, r *http.Request, dest any) bool {
	defer func() { _ = r.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil || json.Unmarshal(data, dest) != nil {
		fail(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return false
	}
	return true
}

// changed 写后失效钩子。
func (p *Plugin) changed() {
	if p.d.Cache != nil {
		p.d.Cache.Invalidate()
	}
	if p.d.Bus != nil {
		p.d.Bus.Publish("metadata.changed", pluginsdk.MetadataChangedEvent{Domains: []string{"sites"}})
	}
}

// maskKey 脱敏：保留前 4 后 4，短值全遮。
func maskKey(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if len(v) <= 8 {
		return strings.Repeat("*", len(v))
	}
	return v[:4] + "***" + v[len(v)-4:]
}

// ---- 站点管理（/api/admin/sites） ----

func (p *Plugin) mountSites(r chi.Router) {
	r.Get("/", p.listSites)
	r.Post("/", p.createSite)
	r.Get("/{id}", p.getSite)
	r.Put("/{id}", p.updateSite)
	r.Post("/{id}/toggle", p.toggleSite)
	r.Delete("/{id}", p.deleteSite)
	r.Post("/bulk-delete", p.bulkDeleteSites)
	r.Get("/export", p.exportSites)
	r.Post("/import", p.importSites)
	r.Get("/quota/overview", p.quotaOverview)
	r.Post("/{id}/quota/refresh", p.quotaRefresh)
	r.Get("/{id}/keys", p.listSiteKeys)
	r.Post("/{id}/keys", p.createSiteKey)
	r.Put("/{id}/keys/{keyId}", p.updateSiteKey)
	r.Delete("/{id}/keys/{keyId}", p.deleteSiteKey)
	r.Post("/{id}/keys/{keyId}/toggle", p.toggleSiteKey)
}

type sitePayload struct {
	Name              string  `json:"name"`
	BaseUrl           string  `json:"baseUrl"`
	EndpointPathMode  string  `json:"endpointPathMode"`
	ApiKey            string  `json:"apiKey"`
	ProtocolType      string  `json:"protocolType"`
	SupportsOpenAi    bool    `json:"supportsOpenAi"`
	SupportsAnthropic bool    `json:"supportsAnthropic"`
	SupportsResponses bool    `json:"supportsResponses"`
	ClientEmulation   string  `json:"clientEmulation"`
	ExtraHeadersJson  string  `json:"extraHeadersJson"`
	EgressProxyUrl    string  `json:"egressProxyUrl"`
	QuotaBalanceJson  *string `json:"quotaBalanceJson"`
	IsEnabled         *bool   `json:"isEnabled"`
	Keys              []struct {
		KeyValue  string `json:"keyValue"`
		Remark    string `json:"remark"`
		Priority  int    `json:"priority"`
		IsEnabled *bool  `json:"isEnabled"`
	} `json:"keys"`
}

func normalizeSitePayload(in *sitePayload) domain.Site {
	suppResp := metadata.SupportsResponses(in.SupportsOpenAi, in.SupportsAnthropic, in.SupportsResponses, in.ProtocolType)
	proto := metadata.ResolveSiteProtocolType(in.SupportsOpenAi, in.SupportsAnthropic, suppResp, in.ProtocolType)
	s := domain.Site{
		Name:              strings.TrimSpace(in.Name),
		BaseUrl:           strings.TrimSpace(in.BaseUrl),
		EndpointPathMode:  in.EndpointPathMode,
		ApiKey:            strings.TrimSpace(in.ApiKey),
		ProtocolType:      proto,
		SupportsOpenAi:    in.SupportsOpenAi,
		SupportsAnthropic: in.SupportsAnthropic,
		SupportsResponses: suppResp,
		ClientEmulation:   metadata.NormalizeEmulationPreservingCustom(in.ClientEmulation),
	}
	if s.EndpointPathMode == "" {
		s.EndpointPathMode = "standard-root"
	}
	if in.ExtraHeadersJson != "" {
		s.ExtraHeadersJson = &in.ExtraHeadersJson
	}
	if in.EgressProxyUrl != "" {
		s.EgressProxyUrl = &in.EgressProxyUrl
	}
	if in.QuotaBalanceJson != nil {
		if t := strings.TrimSpace(*in.QuotaBalanceJson); t != "" {
			s.QuotaBalanceJson = &t
		}
	}
	s.IsEnabled = in.IsEnabled == nil || *in.IsEnabled
	return s
}

func primarySiteKey(keys []domain.SiteKey, fallback string) string {
	for _, k := range keys {
		if k.IsEnabled && strings.TrimSpace(k.KeyValue) != "" {
			return k.KeyValue
		}
	}
	for _, k := range keys {
		if strings.TrimSpace(k.KeyValue) != "" {
			return k.KeyValue
		}
	}
	return fallback
}

func (p *Plugin) listSites(w http.ResponseWriter, r *http.Request) {
	includeManaged := r.URL.Query().Get("includeManaged") == "true"
	var sites []domain.Site
	q := "1=1 ORDER BY Name ASC"
	if !includeManaged {
		q = "(ManagedSource IS NULL OR ManagedSource = '') ORDER BY Name ASC"
	}
	if err := storage.QueryAll(r.Context(), p.d.Reader, &sites, q); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	// 全量 Key 分组（大小写无关 SiteId，统计全部 Key 并解析主 Key 脱敏展示）
	keysBySite := map[string][]domain.SiteKey{}
	var keys []domain.SiteKey
	if err := storage.QueryAll(r.Context(), p.d.Reader, &keys, `1=1`); err == nil {
		for _, k := range keys {
			sid := strings.ToLower(k.SiteId)
			keysBySite[sid] = append(keysBySite[sid], k)
		}
		for sid := range keysBySite {
			sortKeysByPriority(keysBySite[sid])
		}
	}
	items := make([]map[string]any, 0, len(sites))
	for _, s := range sites {
		sKeys := keysBySite[strings.ToLower(s.Id)]
		items = append(items, map[string]any{
			"id": s.Id, "name": s.Name, "baseUrl": s.BaseUrl,
			"endpointPathMode": s.EndpointPathMode, "apiKeyMasked": maskKey(primarySiteKey(sKeys, s.ApiKey)),
			"keyCount":       len(sKeys),
			"supportsOpenAi": s.SupportsOpenAi, "supportsAnthropic": s.SupportsAnthropic,
			"supportsResponses": metadata.SupportsResponses(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType),
			"protocolType":      metadata.ResolveSiteProtocolType(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType),
			"clientEmulation":   s.ClientEmulation,
			"extraHeadersJson":  deref(s.ExtraHeadersJson), "egressProxyUrl": deref(s.EgressProxyUrl),
			"quotaBalanceJson":  deref(s.QuotaBalanceJson),
			"isEnabled":         s.IsEnabled, "createdAt": domain.FormatDbTimeJSON(s.CreatedAt.Time),
		})
	}
	ok(w, items, "")
}

func (p *Plugin) createSite(w http.ResponseWriter, r *http.Request) {
	var in sitePayload
	if !readBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.BaseUrl) == "" {
		fail(w, 400, "站点名称与 BaseUrl 必填", domain.ErrValidation)
		return
	}
	if err := clientemulation.ValidateHeadersJSON(in.ExtraHeadersJson); err != nil {
		fail(w, 400, "extraHeadersJson 非法: "+err.Error(), domain.ErrValidation)
		return
	}
	s := normalizeSitePayload(&in)
	s.Id = newGUID()
	s.CreatedAt = domain.NowDbTime()
	if err := storage.Insert(r.Context(), p.d.Writer, &s); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	// ApiKey 种子 → Priority 0 默认 SiteKey（对齐 .NET 迁移语义）
	if strings.TrimSpace(in.ApiKey) != "" {
		k := &domain.SiteKey{Id: newGUID(), SiteId: s.Id, KeyValue: strings.TrimSpace(in.ApiKey), Priority: 0,
			IsEnabled: true, CreatedAt: domain.NowDbTime()}
		if err := storage.Insert(r.Context(), p.d.Writer, k); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}
	for _, kv := range in.Keys {
		if kv.KeyValue == "" {
			continue
		}
		k := &domain.SiteKey{Id: newGUID(), SiteId: s.Id, KeyValue: kv.KeyValue,
			Priority: kv.Priority, IsEnabled: kv.IsEnabled == nil || *kv.IsEnabled, CreatedAt: domain.NowDbTime()}
		if kv.Remark != "" {
			k.Remark = &kv.Remark
		}
		if err := storage.Insert(r.Context(), p.d.Writer, k); err != nil {
			fail(w, 500, err.Error(), domain.ErrInternal)
			return
		}
	}
	p.changed()
	ok(w, map[string]any{"id": s.Id}, "创建成功")
}

func (p *Plugin) getSite(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var s domain.Site
	found, err := storage.QueryFirst(r.Context(), p.d.Reader, &s, `LOWER(Id) = LOWER(?)`, id)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found || (s.ManagedSource != nil && strings.TrimSpace(*s.ManagedSource) != "") {
		fail(w, 404, "站点不存在", domain.ErrNotFound)
		return
	}
	var keys []domain.SiteKey
	if err := storage.QueryAll(r.Context(), p.d.Reader, &keys, `LOWER(SiteId) = LOWER(?)`, s.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	sortKeysByPriority(keys)
	keyItems := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		keyItems = append(keyItems, map[string]any{
			"id": k.Id, "keyValueMasked": maskKey(k.KeyValue),
			"remark": deref(k.Remark), "priority": k.Priority,
			"isEnabled": k.IsEnabled, "createdAt": domain.FormatDbTimeJSON(k.CreatedAt.Time),
		})
	}
	ok(w, map[string]any{
		"id": s.Id, "name": s.Name, "baseUrl": s.BaseUrl, "endpointPathMode": s.EndpointPathMode,
		"supportsOpenAi": s.SupportsOpenAi, "supportsAnthropic": s.SupportsAnthropic,
		"supportsResponses": metadata.SupportsResponses(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType),
		"protocolType":      metadata.ResolveSiteProtocolType(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType),
		"clientEmulation":   s.ClientEmulation, "extraHeadersJson": deref(s.ExtraHeadersJson),
		"egressProxyUrl": deref(s.EgressProxyUrl), "quotaBalanceJson": deref(s.QuotaBalanceJson), "isEnabled": s.IsEnabled,
		"createdAt": domain.FormatDbTimeJSON(s.CreatedAt.Time),
		"keys":      keyItems,
	}, "")
}

func (p *Plugin) updateSite(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var in sitePayload
	if !readBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.BaseUrl) == "" {
		fail(w, 400, "站点名称与 BaseUrl 必填", domain.ErrValidation)
		return
	}
	if err := clientemulation.ValidateHeadersJSON(in.ExtraHeadersJson); err != nil {
		fail(w, 400, "extraHeadersJson 非法: "+err.Error(), domain.ErrValidation)
		return
	}
	var s domain.Site
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &s, `LOWER(Id) = LOWER(?)`, id)
	if !found || (s.ManagedSource != nil && strings.TrimSpace(*s.ManagedSource) != "") {
		fail(w, 404, "站点不存在", domain.ErrNotFound)
		return
	}
	updated := normalizeSitePayload(&in)
	updated.Id = s.Id
	updated.CreatedAt = s.CreatedAt
	updated.ManagedSource = s.ManagedSource
	if in.QuotaBalanceJson != nil {
		if t := strings.TrimSpace(*in.QuotaBalanceJson); t != "" {
			updated.QuotaBalanceJson = &t
		} else {
			updated.QuotaBalanceJson = nil
		}
	} else {
		updated.QuotaBalanceJson = s.QuotaBalanceJson
	}
	newAPIKey := strings.TrimSpace(in.ApiKey)
	if newAPIKey == "" {
		updated.ApiKey = s.ApiKey
	} else {
		updated.ApiKey = newAPIKey
	}
	if err := storage.Update(r.Context(), p.d.Writer, &updated, `LOWER(Id) = LOWER(?)`, s.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	// 同步主 SiteKey（对齐 .NET SitesApiController.Update）
	if newAPIKey != "" {
		var keys []domain.SiteKey
		if err := storage.QueryAll(r.Context(), p.d.Reader, &keys, `LOWER(SiteId) = LOWER(?)`, s.Id); err == nil {
			sortKeysByPriority(keys)
			if len(keys) > 0 {
				primary := keys[0]
				for _, k := range keys {
					if k.IsEnabled {
						primary = k
						break
					}
				}
				primary.KeyValue = newAPIKey
				_ = storage.Update(r.Context(), p.d.Writer, &primary, `LOWER(Id) = LOWER(?)`, primary.Id)
			} else {
				_ = storage.Insert(r.Context(), p.d.Writer, &domain.SiteKey{
					Id: newGUID(), SiteId: s.Id, KeyValue: newAPIKey, Priority: 0,
					IsEnabled: true, CreatedAt: domain.NowDbTime(),
				})
			}
		}
	}
	p.changed()
	ok(w, nil, "保存成功")
}

func (p *Plugin) toggleSite(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var s domain.Site
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &s, `LOWER(Id) = LOWER(?)`, id)
	if !found || (s.ManagedSource != nil && strings.TrimSpace(*s.ManagedSource) != "") {
		fail(w, 404, "站点不存在", domain.ErrNotFound)
		return
	}
	s.IsEnabled = !s.IsEnabled
	if err := storage.Update(r.Context(), p.d.Writer, &s, `LOWER(Id) = LOWER(?)`, s.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"isEnabled": s.IsEnabled}, "")
}

// deleteSite 删除单个站点（含级联清理 mappings / rules / 空路由入口）。托管站点禁止从此接口删除。
func (p *Plugin) deleteSite(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var site domain.Site
	found, err := storage.QueryFirst(r.Context(), p.d.Reader, &site, `LOWER(Id) = LOWER(?)`, id)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		fail(w, http.StatusNotFound, "站点不存在", "site_not_found")
		return
	}
	if site.ManagedSource != nil && *site.ManagedSource != "" {
		fail(w, http.StatusBadRequest, fmt.Sprintf("该站点为 %s 托管站点，请到对应账号管理页删除", *site.ManagedSource), "managed_site_protected")
		return
	}
	if _, err := p.cascadeDeleteSites(r.Context(), []string{site.Id}); err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	// 删站点会级联删除 SiteModelMappings，需同时失效模型元数据缓存，避免 /v1/models 短时残留。
	p.changed()
	// .NET：ApiResponse.Ok("站点已删除")（非泛型，无 data 键）。
	writeJSON(w, http.StatusOK, domain.Status("站点已删除"))
}

type bulkDeleteRequest struct {
	SiteIds []string `json:"siteIds"`
}

// bulkDeleteSites 批量删除站点（仅删除用户自建站点，托管站点自动跳过）。
func (p *Plugin) bulkDeleteSites(w http.ResponseWriter, r *http.Request) {
	var in bulkDeleteRequest
	switch bindBody(w, r, &in) {
	case bodyInvalid:
		return
	case bodyNull:
		fail(w, http.StatusBadRequest, "请先选择要删除的站点", "no_selection")
		return
	}
	if len(in.SiteIds) == 0 {
		fail(w, http.StatusBadRequest, "请先选择要删除的站点", "no_selection")
		return
	}
	// 仅删除用户自建站点（托管 Site 只能经 Codex 账号删除，避免 CodexAccount 成孤儿）。
	// .NET 以 Guid 集合 Contains 匹配（不区分文本大小写）。
	siteIds, err := p.selectUnmanagedSiteIds(r.Context(), in.SiteIds)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	if len(siteIds) == 0 {
		ok(w, map[string]any{"deletedCount": 0}, "没有可删除的站点")
		return
	}
	deletedCount, err := p.cascadeDeleteSites(r.Context(), siteIds)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"deletedCount": deletedCount}, fmt.Sprintf("已批量删除 %d 个站点", deletedCount))
}

// selectUnmanagedSiteIds 请求 Id 中存在且非托管的站点 Id（Guid 等值不区分大小写；按请求顺序）。
func (p *Plugin) selectUnmanagedSiteIds(ctx context.Context, requested []string) ([]string, error) {
	var sites []domain.Site
	if err := storage.QueryAll(ctx, p.d.Reader, &sites, `(ManagedSource IS NULL OR ManagedSource = '')`); err != nil {
		return nil, err
	}
	byKey := make(map[string]string, len(sites))
	for _, s := range sites {
		byKey[strings.ToLower(s.Id)] = s.Id
	}
	out := make([]string, 0, len(requested))
	seen := map[string]bool{}
	for _, id := range requested {
		key := strings.ToLower(strings.TrimSpace(id))
		if key == "" || seen[key] {
			continue
		}
		if siteID, ok := byKey[key]; ok {
			seen[key] = true
			out = append(out, siteID)
		}
	}
	return out, nil
}

// cascadeDeleteSites 站点级联删除（internal/routegraph，对齐 SiteCascadeDeleter）：
// 图变更门 → 独立连接事务 → 映射 / 直接规则 / 站点密钥 / 站点 → 受影响入口中变空者；提交后失效缓存。
func (p *Plugin) cascadeDeleteSites(ctx context.Context, ids []string) (int, error) {
	return routegraph.NewDeleter(p.d.Writer, p).RemoveSites(ctx, ids)
}

// routegraph.CacheInvalidator：Go 元数据缓存按整体失效 + 广播变更事件实现分域失效。
func (p *Plugin) InvalidateDeletedRouteEntry(string) { p.changed() }
func (p *Plugin) InvalidateModelMetadata()           { p.changed() }
func (p *Plugin) InvalidateRouteTargets()            { p.changed() }

// exportSites 导出（站点 + 密钥回灌形态，含 id / apiKey / quotaBalanceJson 对齐前端选择与重新导入校验）。
func (p *Plugin) exportSites(w http.ResponseWriter, r *http.Request) {
	var sites []domain.Site
	if err := storage.QueryAll(r.Context(), p.d.Reader, &sites, "(ManagedSource IS NULL OR ManagedSource = '') ORDER BY Name ASC"); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var keys []domain.SiteKey
	if err := storage.QueryAll(r.Context(), p.d.Reader, &keys, `1=1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	keysBySite := map[string][]domain.SiteKey{}
	for _, k := range keys {
		sid := strings.ToLower(k.SiteId)
		keysBySite[sid] = append(keysBySite[sid], k)
	}
	out := make([]map[string]any, 0, len(sites))
	for _, s := range sites {
		siteKeys := keysBySite[strings.ToLower(s.Id)]
		sortKeysByPriority(siteKeys)
		keyArr := make([]map[string]any, 0, len(siteKeys))
		for _, k := range siteKeys {
			keyArr = append(keyArr, map[string]any{
				"keyValue": k.KeyValue, "remark": deref(k.Remark), "priority": k.Priority, "isEnabled": k.IsEnabled,
			})
		}
		out = append(out, map[string]any{
			"id": s.Id, "name": s.Name, "baseUrl": s.BaseUrl, "endpointPathMode": s.EndpointPathMode,
			"apiKey":            primarySiteKey(siteKeys, s.ApiKey),
			"supportsOpenAi":    s.SupportsOpenAi, "supportsAnthropic": s.SupportsAnthropic,
			"supportsResponses": metadata.SupportsResponses(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType),
			"clientEmulation":   s.ClientEmulation,
			"extraHeadersJson":  deref(s.ExtraHeadersJson), "egressProxyUrl": deref(s.EgressProxyUrl),
			"quotaBalanceJson":  deref(s.QuotaBalanceJson),
			"isEnabled":         s.IsEnabled, "keys": keyArr,
		})
	}
	ok(w, out, "")
}

// importSites 导入（按导出形态回灌；空数组拒绝，无 keys 时自动用 apiKey 生成默认 SiteKey）。
func (p *Plugin) importSites(w http.ResponseWriter, r *http.Request) {
	var items []sitePayload
	if !readBody(w, r, &items) {
		return
	}
	if len(items) == 0 {
		fail(w, 400, "导入站点列表不能为空", "empty_input")
		return
	}
	imported := 0
	for _, in := range items {
		if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.BaseUrl) == "" || clientemulation.ValidateHeadersJSON(in.ExtraHeadersJson) != nil {
			continue
		}
		hasAnyKey := strings.TrimSpace(in.ApiKey) != ""
		for _, kv := range in.Keys {
			if strings.TrimSpace(kv.KeyValue) != "" {
				hasAnyKey = true
				break
			}
		}
		if !hasAnyKey {
			continue
		}
		s := normalizeSitePayload(&in)
		if s.ApiKey == "" {
			for _, kv := range in.Keys {
				if strings.TrimSpace(kv.KeyValue) != "" {
					s.ApiKey = strings.TrimSpace(kv.KeyValue)
					break
				}
			}
		}
		s.Id = newGUID()
		s.CreatedAt = domain.NowDbTime()
		if err := storage.Insert(r.Context(), p.d.Writer, &s); err != nil {
			continue // 单条失败不中断（对齐 .NET 批量语义）
		}
		imported++
		insertedKeys := 0
		for _, kv := range in.Keys {
			if strings.TrimSpace(kv.KeyValue) == "" {
				continue
			}
			k := &domain.SiteKey{Id: newGUID(), SiteId: s.Id, KeyValue: strings.TrimSpace(kv.KeyValue),
				Priority: kv.Priority, IsEnabled: kv.IsEnabled == nil || *kv.IsEnabled, CreatedAt: domain.NowDbTime()}
			if kv.Remark != "" {
				k.Remark = &kv.Remark
			}
			if err := storage.Insert(r.Context(), p.d.Writer, k); err != nil {
				break
			}
			insertedKeys++
		}
		if insertedKeys == 0 && s.ApiKey != "" {
			_ = storage.Insert(r.Context(), p.d.Writer, &domain.SiteKey{
				Id: newGUID(), SiteId: s.Id, KeyValue: s.ApiKey, Priority: 0,
				IsEnabled: true, CreatedAt: domain.NowDbTime(),
			})
		}
	}
	p.changed()
	ok(w, map[string]any{"importedCount": imported}, "")
}

// ---- 站点密钥 ----

func (p *Plugin) loadEditableSite(ctx context.Context, siteID string) (domain.Site, bool, error) {
	var s domain.Site
	found, err := storage.QueryFirst(ctx, p.d.Reader, &s, `LOWER(Id) = LOWER(?)`, siteID)
	if err != nil || !found {
		return domain.Site{}, false, err
	}
	if s.ManagedSource != nil && strings.TrimSpace(*s.ManagedSource) != "" {
		return domain.Site{}, false, nil
	}
	return s, true, nil
}

func (p *Plugin) listSiteKeys(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	site, found, err := p.loadEditableSite(r.Context(), id)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		fail(w, 404, "站点不存在", domain.ErrNotFound)
		return
	}
	var keys []domain.SiteKey
	if err := storage.QueryAll(r.Context(), p.d.Reader, &keys, `LOWER(SiteId) = LOWER(?)`, site.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	sortKeysByPriority(keys)
	items := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		items = append(items, map[string]any{
			"id": k.Id, "keyValueMasked": maskKey(k.KeyValue), "remark": deref(k.Remark),
			"priority": k.Priority, "isEnabled": k.IsEnabled,
			"createdAt": domain.FormatDbTimeJSON(k.CreatedAt.Time),
		})
	}
	ok(w, items, "")
}

func (p *Plugin) createSiteKey(w http.ResponseWriter, r *http.Request) {
	siteID := chi.URLParam(r, "id")
	site, found, err := p.loadEditableSite(r.Context(), siteID)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		fail(w, 404, "站点不存在", domain.ErrNotFound)
		return
	}
	var in struct {
		KeyValue  string `json:"keyValue"`
		Remark    string `json:"remark"`
		Priority  int    `json:"priority"`
		IsEnabled *bool  `json:"isEnabled"`
	}
	if !readBody(w, r, &in) || strings.TrimSpace(in.KeyValue) == "" {
		fail(w, 400, "keyValue 必填", domain.ErrValidation)
		return
	}
	k := &domain.SiteKey{Id: newGUID(), SiteId: site.Id, KeyValue: strings.TrimSpace(in.KeyValue), Priority: in.Priority,
		IsEnabled: in.IsEnabled == nil || *in.IsEnabled, CreatedAt: domain.NowDbTime()}
	if strings.TrimSpace(in.Remark) != "" {
		rm := strings.TrimSpace(in.Remark)
		k.Remark = &rm
	}
	if err := storage.Insert(r.Context(), p.d.Writer, k); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"id": k.Id}, "已添加")
}

func (p *Plugin) updateSiteKey(w http.ResponseWriter, r *http.Request) {
	siteID := chi.URLParam(r, "id")
	keyID := chi.URLParam(r, "keyId")
	site, foundSite, err := p.loadEditableSite(r.Context(), siteID)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !foundSite {
		fail(w, 404, "站点不存在", domain.ErrNotFound)
		return
	}
	var in struct {
		KeyValue  string  `json:"keyValue"`
		Remark    *string `json:"remark"`
		Priority  int     `json:"priority"`
		IsEnabled *bool   `json:"isEnabled"`
	}
	if !readBody(w, r, &in) {
		return
	}
	var k domain.SiteKey
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &k, `LOWER(Id) = LOWER(?) AND LOWER(SiteId) = LOWER(?)`, keyID, site.Id)
	if !found {
		fail(w, 404, "密钥不存在", domain.ErrNotFound)
		return
	}
	if strings.TrimSpace(in.KeyValue) != "" {
		k.KeyValue = strings.TrimSpace(in.KeyValue)
	}
	if in.Remark != nil {
		if rm := strings.TrimSpace(*in.Remark); rm != "" {
			k.Remark = &rm
		} else {
			k.Remark = nil
		}
	}
	k.Priority = in.Priority
	if in.IsEnabled != nil {
		k.IsEnabled = *in.IsEnabled
	}
	if err := storage.Update(r.Context(), p.d.Writer, &k, `LOWER(Id) = LOWER(?)`, k.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, nil, "已保存")
}

func (p *Plugin) deleteSiteKey(w http.ResponseWriter, r *http.Request) {
	siteID := chi.URLParam(r, "id")
	keyID := chi.URLParam(r, "keyId")
	site, foundSite, err := p.loadEditableSite(r.Context(), siteID)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !foundSite {
		fail(w, 404, "站点不存在", domain.ErrNotFound)
		return
	}
	n, err := storage.Delete(r.Context(), p.d.Writer, &domain.SiteKey{}, `LOWER(Id) = LOWER(?) AND LOWER(SiteId) = LOWER(?)`, keyID, site.Id)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if n == 0 {
		fail(w, 404, "密钥不存在", domain.ErrNotFound)
		return
	}
	p.changed()
	ok(w, nil, "已删除")
}

func (p *Plugin) toggleSiteKey(w http.ResponseWriter, r *http.Request) {
	siteID := chi.URLParam(r, "id")
	keyID := chi.URLParam(r, "keyId")
	site, foundSite, err := p.loadEditableSite(r.Context(), siteID)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !foundSite {
		fail(w, 404, "站点不存在", domain.ErrNotFound)
		return
	}
	var k domain.SiteKey
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &k, `LOWER(Id) = LOWER(?) AND LOWER(SiteId) = LOWER(?)`, keyID, site.Id)
	if !found {
		fail(w, 404, "密钥不存在", domain.ErrNotFound)
		return
	}
	k.IsEnabled = !k.IsEnabled
	if err := storage.Update(r.Context(), p.d.Writer, &k, `LOWER(Id) = LOWER(?)`, k.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"isEnabled": k.IsEnabled}, "")
}

// ---- 站点额度（Phase 8 sitequota 插件接入后返回真实数据） ----

func (p *Plugin) quotaOverview(w http.ResponseWriter, r *http.Request) {
	if p.d.SiteQuota == nil {
		ok(w, []map[string]any{}, "")
		return
	}
	overview, err := p.d.SiteQuota.GetOverview(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

func (p *Plugin) quotaRefresh(w http.ResponseWriter, r *http.Request) {
	if p.d.SiteQuota == nil {
		fail(w, http.StatusNotImplemented, "站点余额供应商将在 Phase 8 提供", "not_implemented")
		return
	}
	id := chi.URLParam(r, "id")
	res, found, err := p.d.SiteQuota.RefreshSite(r.Context(), id)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		fail(w, http.StatusNotFound, "站点不存在或不支持额度查询", "site_not_found")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func sortKeysByPriority(keys []domain.SiteKey) {
	sort.SliceStable(keys, func(i, j int) bool {
		if keys[i].Priority != keys[j].Priority {
			return keys[i].Priority < keys[j].Priority
		}
		if !keys[i].CreatedAt.Time.Equal(keys[j].CreatedAt.Time) {
			return keys[i].CreatedAt.Time.Before(keys[j].CreatedAt.Time)
		}
		return strings.ToLower(keys[i].Id) < strings.ToLower(keys[j].Id)
	})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ---- AccessKey 管理（/api/admin/access-keys） ----

func (p *Plugin) mountAccessKeys(r chi.Router) {
	r.Get("/", p.listAccessKeys)
	r.Get("/{keyId}/plain", p.accessKeyPlain)
	r.Post("/bind-plain/{keyId}", p.bindAccessKeyPlain)
	r.Post("/create", p.createAccessKey)
	r.Post("/toggle/{keyId}", p.toggleAccessKey)
	r.Post("/delete/{keyId}", p.deleteAccessKey)
	r.Post("/update-routes/{keyId}", p.updateAccessKeyRoutes)
}

func (p *Plugin) listAccessKeys(w http.ResponseWriter, r *http.Request) {
	var keys []domain.ProxyAccessKey
	if err := storage.QueryAll(r.Context(), p.d.Reader, &keys, `1=1 ORDER BY KeyName ASC`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	items := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		items = append(items, map[string]any{
			"id": k.Id, "keyName": k.KeyName, "maskedValue": k.MaskedValue,
			"isEnabled": k.IsEnabled, "allowedRouteNames": parseRouteNames(k.AllowedRouteNames),
			"hasPlainKey": strings.TrimSpace(k.PlainKey) != "",
		})
	}
	ok(w, items, "")
}

func parseRouteNames(jsonStr string) []string {
	if strings.TrimSpace(jsonStr) == "" {
		return []string{}
	}
	var arr []string
	if json.Unmarshal([]byte(jsonStr), &arr) != nil {
		return []string{}
	}
	if arr == nil {
		arr = []string{}
	}
	return arr
}

func normalizeAllowedRouteNames(names []string) string {
	if len(names) == 0 {
		return ""
	}
	seen := map[string]bool{}
	clean := make([]string, 0, len(names))
	for _, n := range names {
		t := strings.TrimSpace(n)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		clean = append(clean, t)
	}
	if len(clean) == 0 {
		return ""
	}
	b, _ := json.Marshal(clean)
	return string(b)
}

func (p *Plugin) createAccessKey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		KeyName           string   `json:"keyName"`
		AllowedRouteNames []string `json:"allowedRouteNames"`
	}
	if !readBody(w, r, &in) || strings.TrimSpace(in.KeyName) == "" {
		fail(w, 400, "keyName 必填", domain.ErrValidation)
		return
	}
	plain := "sk-" + newGUID() + newGUID()[:8]
	hash := metadata.AccessKeyHash(plain)
	masked := plain[:7] + "***" + plain[len(plain)-4:]
	routesJSON := normalizeAllowedRouteNames(in.AllowedRouteNames)
	k := &domain.ProxyAccessKey{Id: newGUID(), KeyName: strings.TrimSpace(in.KeyName), PlainKey: plain,
		AccessKeyHash: hash, MaskedValue: masked, IsEnabled: true, AllowedRouteNames: routesJSON}
	if err := storage.Insert(r.Context(), p.d.Writer, k); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"plainKey": plain, "keyId": k.Id, "keyName": k.KeyName, "isEnabled": k.IsEnabled, "hasPlainKey": true}, "密钥已创建（已加密保存，后续可随时查看或复制）")
}

// accessKeyPlain 按需返回已加密保存的密钥明文；旧版仅保留哈希且未补录的历史行返回 410 Gone。
func (p *Plugin) accessKeyPlain(w http.ResponseWriter, r *http.Request) {
	keyID := chi.URLParam(r, "keyId")
	var k domain.ProxyAccessKey
	found, err := storage.QueryFirst(r.Context(), p.d.Reader, &k, `LOWER(Id) = LOWER(?)`, keyID)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		fail(w, 404, "密钥不存在", domain.ErrNotFound)
		return
	}
	if strings.TrimSpace(k.PlainKey) == "" {
		fail(w, http.StatusGone, "该历史密钥在旧版创建时未保存密文，无法从哈希反推；若您手头留有原密钥，可点击「补录密钥」校验后加密保存", "plain_key_gone")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ok(w, map[string]any{"plainKey": k.PlainKey}, "")
}

// bindAccessKeyPlain 校验用户补录的原密钥与既有 AccessKeyHash 一致后，加密持久化以便后续查看/复制。
func (p *Plugin) bindAccessKeyPlain(w http.ResponseWriter, r *http.Request) {
	keyID := chi.URLParam(r, "keyId")
	var in struct {
		PlainKey string `json:"plainKey"`
	}
	if !readBody(w, r, &in) {
		return
	}
	plain := strings.TrimSpace(in.PlainKey)
	if plain == "" {
		fail(w, 400, "plainKey 必填", domain.ErrValidation)
		return
	}
	var k domain.ProxyAccessKey
	found, err := storage.QueryFirst(r.Context(), p.d.Reader, &k, `LOWER(Id) = LOWER(?)`, keyID)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		fail(w, 404, "密钥不存在", domain.ErrNotFound)
		return
	}
	actualHash := strings.ToUpper(metadata.AccessKeyHash(plain))
	expectedHash := strings.ToUpper(strings.TrimSpace(k.AccessKeyHash))
	if len(actualHash) != len(expectedHash) || subtle.ConstantTimeCompare([]byte(actualHash), []byte(expectedHash)) != 1 {
		fail(w, 400, "输入的密钥与当前记录不匹配，请确认粘贴的是对应的原密钥", "plain_key_mismatch")
		return
	}
	k.PlainKey = plain
	if err := storage.Update(r.Context(), p.d.Writer, &k, `LOWER(Id) = LOWER(?)`, k.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"hasPlainKey": true}, "原密钥校验通过并已加密保存")
}

func (p *Plugin) toggleAccessKey(w http.ResponseWriter, r *http.Request) {
	keyID := chi.URLParam(r, "keyId")
	var k domain.ProxyAccessKey
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &k, `LOWER(Id) = LOWER(?)`, keyID)
	if !found {
		fail(w, 404, "密钥不存在", domain.ErrNotFound)
		return
	}
	k.IsEnabled = !k.IsEnabled
	if err := storage.Update(r.Context(), p.d.Writer, &k, `LOWER(Id) = LOWER(?)`, k.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, map[string]any{"isEnabled": k.IsEnabled}, "")
}

func (p *Plugin) deleteAccessKey(w http.ResponseWriter, r *http.Request) {
	keyID := chi.URLParam(r, "keyId")
	n, err := storage.Delete(r.Context(), p.d.Writer, &domain.ProxyAccessKey{}, `LOWER(Id) = LOWER(?)`, keyID)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if n == 0 {
		fail(w, 404, "密钥不存在", domain.ErrNotFound)
		return
	}
	p.changed()
	ok(w, nil, "已删除")
}

func (p *Plugin) updateAccessKeyRoutes(w http.ResponseWriter, r *http.Request) {
	keyID := chi.URLParam(r, "keyId")
	var in struct {
		AllowedRouteNames []string `json:"allowedRouteNames"`
	}
	if !readBody(w, r, &in) {
		return
	}
	var k domain.ProxyAccessKey
	found, _ := storage.QueryFirst(r.Context(), p.d.Reader, &k, `LOWER(Id) = LOWER(?)`, keyID)
	if !found {
		fail(w, 404, "密钥不存在", domain.ErrNotFound)
		return
	}
	k.AllowedRouteNames = normalizeAllowedRouteNames(in.AllowedRouteNames)
	if err := storage.Update(r.Context(), p.d.Writer, &k, `LOWER(Id) = LOWER(?)`, k.Id); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	p.changed()
	ok(w, nil, "已更新")
}

// ---- 系统设置（/api/admin/system） ----

func (p *Plugin) mountSystem(r chi.Router) {
	r.Get("/settings", p.getSettings)
	r.Put("/settings", p.putSettings)
	r.Post("/clear-usage-logs", p.clearUsageLogs)
	r.Get("/tls", p.getTLSStatus)
	r.Put("/tls", p.putTLSSettings)
	r.Post("/tls/reload-cert", p.reloadTLSCert)
}

func enrichTLSStatusEntryURL(st tlsconfig.Status, r *http.Request) tlsconfig.Status {
	if st.EntryURL == "" && r != nil {
		port := st.ListenPort
		if port <= 0 {
			port = tlsconfig.ParseListenPort(r.Host)
		}
		st.EntryURL = tlsconfig.BuildEntryURL(st.ActiveScheme, r.Host, port)
	}
	return st
}

func (p *Plugin) getTLSStatus(w http.ResponseWriter, r *http.Request) {
	if p.d.TLS == nil {
		st := tlsconfig.Status{
			Settings:     tlsconfig.Settings{Mode: tlsconfig.ModeHTTP},
			ActiveScheme: tlsconfig.ModeHTTP,
		}
		ok(w, enrichTLSStatusEntryURL(st, r), "")
		return
	}
	ok(w, enrichTLSStatusEntryURL(p.d.TLS.Status(), r), "")
}

func (p *Plugin) putTLSSettings(w http.ResponseWriter, r *http.Request) {
	if p.d.TLS == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用原生 HTTPS 管理模块", "tls_unavailable")
		return
	}
	var in tlsconfig.Settings
	if !readBody(w, r, &in) {
		return
	}
	prevMode := p.d.TLS.CurrentSettings().Mode
	st, err := p.d.TLS.Update(in)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error(), "tls_update_failed")
		return
	}
	// 单端口 HTTP ↔ HTTPS 切换完成后关闭当前旧协议 keep-alive 连接，便于客户端立即按新协议重连。
	if prevMode != st.Settings.Mode {
		w.Header().Set("Connection", "close")
	}
	ok(w, enrichTLSStatusEntryURL(st, r), "协议与域名配置已生效")
}

func (p *Plugin) reloadTLSCert(w http.ResponseWriter, r *http.Request) {
	if p.d.TLS == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用原生 HTTPS 管理模块", "tls_unavailable")
		return
	}
	if _, err := p.d.TLS.ReloadCertificate(); err != nil {
		fail(w, http.StatusBadRequest, "证书重载失败："+err.Error(), "tls_reload_failed")
		return
	}
	ok(w, enrichTLSStatusEntryURL(p.d.TLS.Status(), r), "证书已热重载生效")
}

func (p *Plugin) ensureRuntimeSettings(ctx context.Context) (domain.SystemRuntimeSettings, error) {
	var s domain.SystemRuntimeSettings
	found, err := storage.QueryFirst(ctx, p.d.Reader, &s, `Id = 1`)
	if err != nil {
		return s, err
	}
	if !found {
		s = domain.SystemRuntimeSettings{
			Id:                               1,
			ProxyRequestTimeoutSeconds:       60,
			ProxyStreamIdleTimeoutSeconds:    300,
			ProxyRetryCount:                  1,
			RateLimitRetryCount:              0,
			DetectionRequestTimeoutSeconds:   60,
			DetectionRetryCount:              0,
			DetectionConcurrency:             1,
			CircuitBreakerFailureThreshold:   5,
			CircuitBreakerRecoveryMinutes:    2,
			UsageLogRetentionDays:            7,
			ConcurrencyQueueTimeoutSeconds:   120,
			CodexInspectionIntervalSeconds:   1800,
			CodexQuotaMaxCacheHours:          6,
			CodexAutoDisableThresholdPercent: 95,
		}
		warn := "warn"
		s.ResponsesUnknownItemPolicy = &warn
		if ierr := storage.Insert(ctx, p.d.Writer, &s); ierr != nil {
			return s, ierr
		}
	}
	s.NormalizeDefaults()
	return s, nil
}

func (p *Plugin) getSettings(w http.ResponseWriter, r *http.Request) {
	s, err := p.ensureRuntimeSettings(r.Context())
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	ok(w, s, "")
}

// putSettings 更新（先读取当前设置再叠加 JSON 字段，避免未传开关被重置为 false；对齐 .NET 钳制与 EMPTY_GUID→NULL）。
func (p *Plugin) putSettings(w http.ResponseWriter, r *http.Request) {
	cur, err := p.ensureRuntimeSettings(r.Context())
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	in := cur
	// 指针字段独立拷贝，避免 json.Unmarshal 原地覆盖 cur 的指针内容
	var origPolicy *string
	if cur.ResponsesUnknownItemPolicy != nil {
		v := *cur.ResponsesUnknownItemPolicy
		origPolicy = &v
		cp := v
		in.ResponsesUnknownItemPolicy = &cp
	}
	if cur.DefaultAiTargetMappingId != nil {
		v := *cur.DefaultAiTargetMappingId
		in.DefaultAiTargetMappingId = &v
	}
	if !readBody(w, r, &in) {
		return
	}
	in.Id = 1
	clampSettings(&in)
	// 前端清空默认 AI 目标时会传 EMPTY_GUID（00000000-...），归一化为 NULL（对齐 .NET SystemRuntimeSettingsService）
	if in.DefaultAiTargetMappingId != nil {
		t := strings.TrimSpace(*in.DefaultAiTargetMappingId)
		if t == "" || t == "00000000-0000-0000-0000-000000000000" {
			in.DefaultAiTargetMappingId = nil
		} else {
			in.DefaultAiTargetMappingId = &t
		}
	}
	// Responses 未知条目家族策略：仅接受白名单值 ("warn" / "reject")，其余（含 nil/空）保持现值。
	if in.ResponsesUnknownItemPolicy != nil && (*in.ResponsesUnknownItemPolicy == "warn" || *in.ResponsesUnknownItemPolicy == "reject") {
		v := *in.ResponsesUnknownItemPolicy
		in.ResponsesUnknownItemPolicy = &v
	} else {
		in.ResponsesUnknownItemPolicy = origPolicy
	}
	// 不可经 API 修改的字段保持原值
	in.LastUsageLogPrunedAt = cur.LastUsageLogPrunedAt
	in.LastUsageLogPrunedCount = cur.LastUsageLogPrunedCount
	if err := storage.Update(r.Context(), p.d.Writer, &in, `Id = 1`); err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if p.d.UpdateCircuitOptions != nil {
		p.d.UpdateCircuitOptions(time.Duration(in.CircuitBreakerRecoveryMinutes)*time.Minute, in.CircuitBreakerFailureThreshold)
	}
	// OAuth 总开关 ↔ 插件组同步（G2.4 双向契约；回调由宿主装配）
	oauthChanged := cur.CodexFeaturesEnabled != in.CodexFeaturesEnabled
	if oauthChanged && p.d.OnOAuthFeatureToggle != nil {
		p.d.OnOAuthFeatureToggle(in.CodexFeaturesEnabled)
	}
	if p.d.Cache != nil {
		p.d.Cache.Invalidate()
	}
	if p.d.Bus != nil {
		p.d.Bus.Publish("metadata.changed", pluginsdk.MetadataChangedEvent{Domains: []string{"settings"}})
	}
	ok(w, nil, "已保存")
}

// clampSettings 数值钳制（对齐 .NET SystemRuntimeSettingsService.UpdateAsync：允许 ProxyStreamIdleTimeoutSeconds=0 禁用空闲超时）。
func clampSettings(s *domain.SystemRuntimeSettings) {
	clampInt := func(v, lo, hi int) int {
		if v < lo {
			return lo
		}
		if v > hi {
			return hi
		}
		return v
	}
	if s.ProxyRequestTimeoutSeconds < 1 {
		s.ProxyRequestTimeoutSeconds = 1
	}
	s.ProxyStreamIdleTimeoutSeconds = clampInt(s.ProxyStreamIdleTimeoutSeconds, 0, 86400)
	s.ProxyRetryCount = clampInt(s.ProxyRetryCount, 0, 10)
	s.RateLimitRetryCount = clampInt(s.RateLimitRetryCount, 0, 10)
	if s.DetectionRequestTimeoutSeconds < 1 {
		s.DetectionRequestTimeoutSeconds = 1
	}
	s.DetectionRetryCount = clampInt(s.DetectionRetryCount, 0, 5)
	s.DetectionConcurrency = clampInt(s.DetectionConcurrency, 1, 32)
	s.CircuitBreakerFailureThreshold = clampInt(s.CircuitBreakerFailureThreshold, 1, 100)
	s.CircuitBreakerRecoveryMinutes = clampInt(s.CircuitBreakerRecoveryMinutes, 1, 120)
	s.UsageLogRetentionDays = clampInt(s.UsageLogRetentionDays, 1, 365)
	s.ConcurrencyMode = clampInt(s.ConcurrencyMode, 0, 1)
	s.ConcurrencyQueueTimeoutSeconds = clampInt(s.ConcurrencyQueueTimeoutSeconds, 5, 3600)
	s.CodexInspectionIntervalSeconds = clampInt(s.CodexInspectionIntervalSeconds, 30, 86400)
	s.CodexQuotaMaxCacheHours = clampInt(s.CodexQuotaMaxCacheHours, 1, 168)
	s.CodexAutoDisableThresholdPercent = clampInt(s.CodexAutoDisableThresholdPercent, 1, 100)
}

func (p *Plugin) clearUsageLogs(w http.ResponseWriter, r *http.Request) {
	clearAll := r.URL.Query().Get("clearAll") == "true"
	var in struct {
		Source    string `json:"source"`
		StartTime string `json:"startTime"`
		EndTime   string `json:"endTime"`
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
		if raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)); err != nil {
			fail(w, http.StatusBadRequest, "请求体读取失败", domain.ErrInvalidBody)
			return
		} else if trimmed := strings.TrimSpace(string(raw)); trimmed != "" && trimmed != "null" {
			if json.Unmarshal(raw, &in) != nil {
				fail(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
				return
			}
		}
	}
	var q string
	var args []any
	if clearAll {
		q = `1=1`
	} else {
		conds := []string{"1=1"}
		if in.Source != "" {
			conds = append(conds, `Source = ?`)
			args = append(args, in.Source)
		}
		if in.StartTime != "" {
			if t, err := domain.ParseDbTime(in.StartTime); err == nil {
				conds = append(conds, `RequestedAt >= ?`)
				args = append(args, t)
			}
		}
		if in.EndTime != "" {
			if t, err := domain.ParseDbTime(in.EndTime); err == nil {
				conds = append(conds, `RequestedAt < ?`)
				args = append(args, t)
			}
		}
		q = strings.Join(conds, " AND ")
	}
	res, err := p.d.Writer.ExecContext(r.Context(), `DELETE FROM ProxyUsageLogs WHERE `+q, args...)
	if err != nil {
		fail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	n, _ := res.RowsAffected()
	now := domain.NowDbTime()
	_, _ = p.d.Writer.ExecContext(r.Context(),
		`UPDATE SystemRuntimeSettings SET LastUsageLogPrunedAt = ?, LastUsageLogPrunedCount = ? WHERE Id = 1`,
		now, n)
	p.changed()
	ok(w, map[string]any{"deletedCount": n}, "")
}

// ---- 看板（/api/admin/dashboard） ----

func (p *Plugin) mountDashboard(r chi.Router) {
	r.Get("/stats", p.dashboardStats)
}

func (p *Plugin) dashboardStats(w http.ResponseWriter, r *http.Request) {
	count := func(q string, args ...any) int {
		var n int
		_ = p.d.Reader.QueryRowContext(r.Context(), q, args...).Scan(&n)
		return n
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	base := scheme + "://" + r.Host
	ok(w, map[string]any{
		"siteCount":          count(`SELECT COUNT(*) FROM Sites WHERE IsEnabled = 1`),
		"modelCount":         count(`SELECT COUNT(*) FROM ModelLibraryItems`),
		"mappingCount":       count(`SELECT COUNT(*) FROM SiteModelMappings`),
		"routeCount":         count(`SELECT COUNT(*) FROM ProxyRouteRules`),
		"accessKeyCount":     count(`SELECT COUNT(*) FROM ProxyAccessKeys WHERE IsEnabled = 1`),
		"detectionTaskCount": count(`SELECT COUNT(*) FROM DetectionTasks WHERE IsEnabled = 1`),
		"coreBaseUrl":        base,
		"coreStatusText":     "Web API 已就绪",
		"coreSyncStatusText": "前后端直连",
		"coreSyncDetailText": "当前 SPA 直接通过 REST API 管理后台数据",
	}, "")
}

// newGUID 32 位小写 N 格式？—— 对齐 .NET Guid.NewGuid() "D" 格式（带连字符小写）。
func newGUID() string {
	var b [16]byte
	for i := range b {
		b[i] = guidRandByte()
	}
	// RFC 4122 v4 形态（.NET Guid.NewGuid 同样置版本位）
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hexd := "0123456789abcdef"
	out := make([]byte, 0, 36)
	appendHex := func(src ...byte) {
		for _, x := range src {
			out = append(out, hexd[x>>4], hexd[x&0x0f])
		}
	}
	appendHex(b[0], b[1], b[2], b[3])
	out = append(out, '-')
	appendHex(b[4], b[5])
	out = append(out, '-')
	appendHex(b[6], b[7])
	out = append(out, '-')
	appendHex(b[8], b[9])
	out = append(out, '-')
	appendHex(b[10], b[11], b[12], b[13], b[14], b[15])
	return string(out)
}
