package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

// CacheDuration 300s 兜底 TTL（主失效 = 管理写后的显式 Invalidate，对齐 .NET 2026-09 调优）。
const CacheDuration = 300 * time.Second

// Cache 热路径元数据缓存（300s TTL + 显式失效 + singleflight 防击穿 + 代际防脏写）。
type Cache struct {
	reader *sql.DB
	logger *slog.Logger
	g      singleflight.Group

	mu         sync.Mutex
	gen        uint64
	accessKeys map[string]domain.ProxyAccessKey // 大写 hash → key
	routeIndex map[string][]*RouteTarget        // externalModel → 已排序候选
	entries    map[string]domain.ProxyRouteEntry
	settings   *domain.SystemRuntimeSettings
	limits     map[string]int // "siteKeyId或siteId|siteModel" → 上限
	expiry     time.Time
}

// NewCache 构建（reader 为读连接）。
func NewCache(reader *sql.DB, logger *slog.Logger) *Cache {
	if logger == nil {
		logger = discardLogger()
	}
	c := &Cache{reader: reader, logger: logger}
	c.mu.Lock()
	c.resetLocked(time.Time{})
	c.mu.Unlock()
	return c
}

// RouteTarget 展开后的路由候选（对齐 .NET CachedProxyRouteTarget）。
type RouteTarget struct {
	RouteId                 string
	SiteId                  string
	SiteKeyId               string // 空 = 站点级 ApiKey
	ApiKey                  string
	CircuitKey              CircuitKey
	SiteName                string
	ManagedSource           string
	ProtocolType            string // 已解析
	SupportsOpenAi          bool
	SupportsAnthropic       bool
	SupportsResponses       bool
	EndpointPathMode        string
	BaseUrl                 string
	ExternalModelName       string
	UpstreamModelName       string
	SiteModelName           string
	ExtraHeadersJson        string
	ClientEmulation         string
	EgressProxyUrl          string
	ModelPriority           int
	InstancePriority        int
	Priority                int
	OverrideReasoningEffort string
	CompatibilityRulesJson  string
	AvailabilityMode        string
	TimeRangesJson          string
	FallbackGroupId         string
	FallbackGroupOrder      int
	SourceRouteEntryId      string
	SourceRouteEntryName    string
	SourcePoolId            string
	ParentAvailabilityMode  string
	ParentTimeRangesJson    string
	MaxConcurrency          int
	GoogleProjectId         string
	AccountIdentity         *netpolicy.AccountIdentity
}

// ResolveProtocolForClient 按客户端入站协议挑选当前候选最优的上游协议（对齐 ProxyProtocolResolver）。
func (t *RouteTarget) ResolveProtocolForClient(clientProtocol string) string {
	return ResolveProtocolForClient(clientProtocol, t.ProtocolType, t.SupportsOpenAi, t.SupportsAnthropic, t.SupportsResponses, t.ProtocolType)
}

// Invalidate 显式失效（任何管理写后调用；毫秒级重建）。
func (c *Cache) Invalidate() {
	c.mu.Lock()
	c.resetLocked(time.Time{})
	c.mu.Unlock()
}

// InvalidationBus 最小事件接口（kernel.EventBus 满足；避免 import kernel）。
type InvalidationBus interface {
	Subscribe(topics []string, handler func(ctx context.Context, topic string, payload any) error) func()
}

// AttachInvalidations 订阅 metadata.changed 自动失效；返回退订函数。
func AttachInvalidations(bus InvalidationBus, c *Cache) func() {
	return bus.Subscribe([]string{"metadata.changed"}, func(ctx context.Context, topic string, payload any) error {
		c.Invalidate()
		return nil
	})
}

func (c *Cache) resetLocked(expiry time.Time) {
	c.gen++
	c.accessKeys = nil
	c.routeIndex = nil
	c.entries = nil
	c.settings = nil
	c.limits = nil
	c.expiry = expiry
}

func (c *Cache) ensureExpiryLocked() {
	if c.expiry.IsZero() {
		c.expiry = time.Now().Add(CacheDuration)
	}
}

// expiredExpired TTL 兜底：过期即整体重建（主失效路径仍是显式 Invalidate）。
func (c *Cache) expiredLocked() bool {
	return !c.expiry.IsZero() && time.Now().After(c.expiry)
}

// GetAccessKeys 全部启用访问密钥。
func (c *Cache) GetAccessKeys(ctx context.Context) (map[string]domain.ProxyAccessKey, error) {
	c.mu.Lock()
	if c.accessKeys != nil && !c.expiredLocked() {
		m := c.accessKeys
		c.mu.Unlock()
		return m, nil
	}
	c.mu.Unlock()

	v, err, _ := c.g.Do("access_keys", func() (any, error) {
		c.mu.Lock()
		startGen := c.gen
		c.mu.Unlock()
		var keys []domain.ProxyAccessKey
		if err := storage.QueryAll(ctx, c.reader, &keys, `IsEnabled = 1`); err != nil {
			return nil, err
		}
		m := make(map[string]domain.ProxyAccessKey, len(keys))
		for _, k := range keys {
			k.PlainKey = "" // 热路径缓存不保留明文密钥
			m[strings.ToUpper(k.AccessKeyHash)] = k // 双侧归一大写（.NET ToHexString 存储）
		}
		c.mu.Lock()
		if c.gen == startGen {
			c.accessKeys = m
			c.ensureExpiryLocked()
		}
		c.mu.Unlock()
		return m, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(map[string]domain.ProxyAccessKey), nil
}

// ValidateAccessKey 明文 token → 密钥行（SHA256 大写 hex 查表）；未命中 nil。
func (c *Cache) ValidateAccessKey(ctx context.Context, accessToken string) (*domain.ProxyAccessKey, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, nil
	}
	keys, err := c.GetAccessKeys(ctx)
	if err != nil {
		return nil, err
	}
	if k, ok := keys[AccessKeyHash(accessToken)]; ok {
		return &k, nil
	}
	return nil, nil
}

// GetRuntimeSettings 单行运行时设置。
func (c *Cache) GetRuntimeSettings(ctx context.Context) (*domain.SystemRuntimeSettings, error) {
	c.mu.Lock()
	if c.settings != nil && !c.expiredLocked() {
		s := c.settings
		c.mu.Unlock()
		return s, nil
	}
	c.mu.Unlock()

	v, err, _ := c.g.Do("settings", func() (any, error) {
		c.mu.Lock()
		startGen := c.gen
		c.mu.Unlock()
		var s domain.SystemRuntimeSettings
		found, err := storage.QueryFirst(ctx, c.reader, &s, `Id = 1`)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("metadata: SystemRuntimeSettings 未初始化")
		}
		s.NormalizeDefaults()
		c.mu.Lock()
		if c.gen == startGen {
			c.settings = &s
			c.ensureExpiryLocked()
		}
		c.mu.Unlock()
		return &s, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*domain.SystemRuntimeSettings), nil
}

// EnabledRouteModel 对外可调用路由模型摘要（对齐 .NET /v1/models：来自启用路由入口，含 1M 等自定义入口）。
type EnabledRouteModel struct {
	ModelName   string
	DisplayName string
	CreatedAt   time.Time
}

// GetEnabledRouteModels 返回所有已展开的有效启用路由入口（按入口名升序），并从模型库/入口表回填显示名与创建时间。
func (c *Cache) GetEnabledRouteModels(ctx context.Context) ([]EnabledRouteModel, error) {
	idx, entries, err := c.buildRouteIndex(ctx)
	if err != nil {
		return nil, err
	}
	var models []domain.ModelLibraryItem
	_ = storage.QueryAll(ctx, c.reader, &models, `1=1`)
	modelByName := make(map[string]domain.ModelLibraryItem, len(models))
	for _, m := range models {
		modelByName[m.ModelName] = m
	}
	names := make([]string, 0, len(idx))
	for name, targets := range idx {
		if len(targets) == 0 || strings.TrimSpace(name) == "" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	now := time.Now().UTC()
	out := make([]EnabledRouteModel, 0, len(names))
	for _, name := range names {
		item := EnabledRouteModel{
			ModelName:   name,
			DisplayName: name,
			CreatedAt:   now,
		}
		if m, ok := modelByName[name]; ok {
			if strings.TrimSpace(m.DisplayName) != "" {
				item.DisplayName = m.DisplayName
			}
			if !m.CreatedAt.Time.IsZero() {
				item.CreatedAt = m.CreatedAt.Time
			}
		} else if e, ok := entries[name]; ok && !e.CreatedAt.Time.IsZero() {
			item.CreatedAt = e.CreatedAt.Time
		}
		out = append(out, item)
	}
	return out, nil
}

// IterateEnabledModels 遍历启用模型（保留兼容）。
func (c *Cache) IterateEnabledModels(ctx context.Context, fn func(m domain.ModelLibraryItem)) error {
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, c.reader, &models, `IsEnabled = 1`); err != nil {
		return err
	}
	for _, m := range models {
		fn(m)
	}
	return nil
}

// RouteEntryState 引用入口状态。
func (c *Cache) RouteEntryState(ctx context.Context, entryName string) (domain.ProxyRouteEntry, bool, error) {
	_, entries, err := c.buildRouteIndex(ctx)
	if err != nil {
		return domain.ProxyRouteEntry{}, false, err
	}
	e, ok := entries[entryName]
	return e, ok, nil
}

// GetRouteTargets 某入口的有效候选（已排序；调用方再做时间窗过滤）。
func (c *Cache) GetRouteTargets(ctx context.Context, externalModel string) ([]*RouteTarget, error) {
	idx, _, err := c.buildRouteIndex(ctx)
	if err != nil {
		return nil, err
	}
	targets := idx[externalModel]
	out := make([]*RouteTarget, len(targets))
	copy(out, targets)
	return out, nil
}

// GetModelConcurrencyLimit 映射并发上限（siteKey 优先回退 site 维度；0=不限）。
func (c *Cache) GetModelConcurrencyLimit(ctx context.Context, siteID, siteKeyID, siteModel string) (int, error) {
	idx, _, err := c.buildRouteIndex(ctx)
	if err != nil {
		return 0, err
	}
	_ = idx
	c.mu.Lock()
	limits := c.limits
	c.mu.Unlock()
	id := siteID
	if siteKeyID != "" {
		id = siteKeyID
	}
	return limits[strings.ToLower(id)+"|"+strings.ToLower(siteModel)], nil
}

// buildRouteIndex 构建全量路由索引（singleflight + 代际防脏写）。
func (c *Cache) buildRouteIndex(ctx context.Context) (map[string][]*RouteTarget, map[string]domain.ProxyRouteEntry, error) {
	c.mu.Lock()
	if c.routeIndex != nil && !c.expiredLocked() {
		idx, entries := c.routeIndex, c.entries
		c.mu.Unlock()
		return idx, entries, nil
	}
	c.mu.Unlock()

	type routeSnap struct {
		idx     map[string][]*RouteTarget
		entries map[string]domain.ProxyRouteEntry
	}
	v, err, _ := c.g.Do("routes", func() (any, error) {
		c.mu.Lock()
		startGen := c.gen
		c.mu.Unlock()
		idx, entries, limits, err := c.expandAll(ctx)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.gen == startGen {
			c.routeIndex = idx
			c.entries = entries
			c.limits = limits
			c.ensureExpiryLocked()
		}
		c.mu.Unlock()
		return routeSnap{idx: idx, entries: entries}, nil
	})
	if err != nil {
		return nil, nil, err
	}
	snap := v.(routeSnap)
	return snap.idx, snap.entries, nil
}

// expandAll 展开核心（对齐 .NET 两阶段：物理叶 → 有效候选）。
func (c *Cache) expandAll(ctx context.Context) (map[string][]*RouteTarget, map[string]domain.ProxyRouteEntry, map[string]int, error) {
	// 并行载入基础数据（单连接顺序查询足够快，毫秒级）
	var routes []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, c.reader, &routes, `IsEnabled = 1`); err != nil {
		return nil, nil, nil, err
	}
	var allRules []domain.ProxyRouteRule // 含禁用规则（引用有效性判定需要）
	if err := storage.QueryAll(ctx, c.reader, &allRules, ``); err != nil {
		return nil, nil, nil, err
	}
	var entries []domain.ProxyRouteEntry
	if err := storage.QueryAll(ctx, c.reader, &entries, ``); err != nil {
		return nil, nil, nil, err
	}
	var sites []domain.Site
	if err := storage.QueryAll(ctx, c.reader, &sites, ``); err != nil {
		return nil, nil, nil, err
	}
	var siteKeys []domain.SiteKey
	if err := storage.QueryAll(ctx, c.reader, &siteKeys, `IsEnabled = 1`); err != nil {
		return nil, nil, nil, err
	}
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, c.reader, &mappings, `IsEnabled = 1`); err != nil {
		return nil, nil, nil, err
	}
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, c.reader, &models, `IsEnabled = 1`); err != nil {
		return nil, nil, nil, err
	}
	googleProjectsBySite, accountOwners := loadSiteAccountMetadata(ctx, c.reader)

	siteById := make(map[string]domain.Site, len(sites))
	for _, s := range sites {
		siteById[strings.ToLower(s.Id)] = s
	}
	entryById := make(map[string]domain.ProxyRouteEntry, len(entries))
	entryByName := make(map[string]domain.ProxyRouteEntry, len(entries))
	disabledEntries := map[string]bool{}
	for _, e := range entries {
		entryById[strings.ToLower(e.Id)] = e
		entryByName[e.EntryName] = e
		if e.IsDisabled {
			disabledEntries[e.EntryName] = true
		}
	}
	keysBySite := map[string][]domain.SiteKey{}
	for _, k := range siteKeys {
		sk := strings.ToLower(k.SiteId)
		keysBySite[sk] = append(keysBySite[sk], k)
	}
	modelById := make(map[string]domain.ModelLibraryItem, len(models))
	modelByName := make(map[string]domain.ModelLibraryItem, len(models))
	for _, m := range models {
		modelById[strings.ToLower(m.Id)] = m
		modelByName[strings.ToLower(m.ModelName)] = m
	}
	profileRules := map[string]string{}
	{
		var profiles []domain.CompatibilityProfile
		if err := storage.QueryAll(ctx, c.reader, &profiles, `IsEnabled = 1`); err != nil {
			return nil, nil, nil, err
		}
		for i := range profiles {
			profileRules[strings.ToLower(profiles[i].Id)] = profiles[i].RulesJson
		}
	}
	mappingBySiteRemote := map[string]domain.SiteModelMapping{}
	mappingBySiteModel := map[string]domain.SiteModelMapping{}
	limits := map[string]int{}
	for _, m := range mappings {
		msid := strings.ToLower(m.SiteId)
		mmid := strings.ToLower(m.ModelLibraryItemId)
		rmLower := strings.ToLower(m.RemoteModelName)
		mappingBySiteRemote[msid+"|"+rmLower] = m
		mappingBySiteModel[msid+"|"+mmid] = m
		if m.MaxConcurrency > 0 {
			limits[msid+"|"+rmLower] = m.MaxConcurrency
			for _, sk := range keysBySite[msid] {
				limits[strings.ToLower(sk.Id)+"|"+rmLower] = m.MaxConcurrency
			}
		}
	}
	entryHasRef := make(map[string]bool, len(allRules))
	for _, r := range allRules {
		if isRouteEntryReference(r) {
			entryHasRef[r.ExternalModelName] = true
		}
	}

	// ---- 阶段一：物理叶（仅 Site 直连规则；多 Key 展开）----
	expanded := make([]*RouteTarget, 0, 64)
	for _, r := range routes {
		if !isSiteTarget(r) {
			continue
		}
		rsid := strings.ToLower(r.SiteId)
		site, ok := siteById[rsid]
		if !ok || !site.IsEnabled {
			continue
		}
		siteKey := strings.ToLower(site.Id)
		var modelItem *domain.ModelLibraryItem
		if mi, okM := modelByName[strings.ToLower(r.UpstreamModelName)]; okM {
			mCopy := mi
			modelItem = &mCopy
		}
		mapping := mappingBySiteRemote[siteKey+"|"+strings.ToLower(r.SiteModelName)]
		if mapping.Id == "" && modelItem != nil {
			mapping = mappingBySiteModel[siteKey+"|"+strings.ToLower(modelItem.Id)]
		}
		if mapping.Id == "" {
			// 经映射模型维度反查（SiteId + RemoteModelName 兜底）
			for _, m := range mappings {
				if strings.EqualFold(m.SiteId, r.SiteId) && strings.EqualFold(m.RemoteModelName, r.SiteModelName) {
					mapping = m
					break
				}
			}
		}
		if modelItem == nil && mapping.Id != "" {
			if mi, ok2 := modelById[strings.ToLower(mapping.ModelLibraryItemId)]; ok2 {
				mCopy := mi
				modelItem = &mCopy
			}
		}
		clientEmulation := ResolveClientEmulation(mapping.ClientEmulation, emulationOf(modelItem), site.ClientEmulation, derefS(site.ManagedSource))
		override := strings.TrimSpace(derefS(mapping.OverrideReasoningEffort))
		if override == "" && modelItem != nil {
			override = strings.TrimSpace(modelItem.OverrideReasoningEffort)
		}
		var compatRules string
		if modelItem != nil && modelItem.CompatibilityProfileId != nil {
			compatRules = profileRules[strings.ToLower(*modelItem.CompatibilityProfileId)]
		}
		for _, cand := range resolveSiteKeyCandidates(site.ApiKey, keysBySite[siteKey]) {
			egress := selectEgress(mapping.EgressProxyUrl, cand.EgressProxyUrl, site.EgressProxyUrl)
			expanded = append(expanded, &RouteTarget{
				RouteId: r.Id, SiteId: site.Id, SiteKeyId: cand.id, ApiKey: cand.apiKey,
				CircuitKey: BuildCircuitKey(site.Id, cand.id, r.SiteModelName),
				SiteName:   site.Name, ManagedSource: derefS(site.ManagedSource),
				ProtocolType:      ResolveSiteProtocolType(site.SupportsOpenAi, site.SupportsAnthropic, site.SupportsResponses, site.ProtocolType),
				SupportsOpenAi:    site.SupportsOpenAi,
				SupportsAnthropic: site.SupportsAnthropic,
				SupportsResponses: SupportsResponses(site.SupportsOpenAi, site.SupportsAnthropic, site.SupportsResponses, site.ProtocolType),
				EndpointPathMode:  site.EndpointPathMode, BaseUrl: site.BaseUrl,
				ExternalModelName: r.ExternalModelName, UpstreamModelName: r.UpstreamModelName,
				SiteModelName:    r.SiteModelName,
				ExtraHeadersJson: MergeExtraHeaders(site.ExtraHeadersJson, modelItem, mapping),
				ClientEmulation:  clientEmulation,
				EgressProxyUrl:   egress,
				ModelPriority:    r.ModelPriority, InstancePriority: r.InstancePriority, Priority: r.Priority,
				OverrideReasoningEffort: override,
				CompatibilityRulesJson:  compatRules,
				AvailabilityMode:        NormalizeAvailabilityMode(r.AvailabilityMode),
				TimeRangesJson:          NormalizeTimeRangesJson(r.AvailabilityMode, r.TimeRangesJson),
				MaxConcurrency:          mapping.MaxConcurrency,
				GoogleProjectId:         googleProjectsBySite[siteKey],
				AccountIdentity:         accountOwners[siteKey],
			})
		}
	}

	// ---- 阶段二：有效候选（入口分组 + 单层引用展开 + 防深层扁平化）----
	leavesByRule := map[string][]*RouteTarget{}
	leavesByExternal := map[string][]*RouteTarget{}
	for _, t := range expanded {
		leavesByRule[t.RouteId] = append(leavesByRule[t.RouteId], t)
		leavesByExternal[t.ExternalModelName] = append(leavesByExternal[t.ExternalModelName], t)
	}
	enabledByRoot := map[string][]domain.ProxyRouteRule{}
	for _, r := range routes {
		enabledByRoot[r.ExternalModelName] = append(enabledByRoot[r.ExternalModelName], r)
	}
	idx := make(map[string][]*RouteTarget, len(enabledByRoot))
	for root, rules := range enabledByRoot {
		if disabledEntries[root] {
			continue
		}
		sort.SliceStable(rules, func(i, j int) bool { return rules[i].Priority < rules[j].Priority })
		hasReference := false
		for _, r := range rules {
			if isRouteEntryReference(r) {
				hasReference = true
				break
			}
		}
		var effective []*RouteTarget
		for groupOrder, rule := range rules {
			if isSiteTarget(rule) {
				for _, leaf := range leavesByRule[rule.Id] {
					t := *leaf
					if hasReference {
						t.FallbackGroupId = rule.Id
						t.FallbackGroupOrder = groupOrder
					}
					effective = append(effective, &t)
				}
				continue
			}
			// RouteEntry 引用：目标入口存在且启用；源叶不得已带引用元数据（只展一层）
			if !isRouteEntryReference(rule) || rule.TargetRouteEntryId == nil {
				continue
			}
			src, ok := entryById[strings.ToLower(*rule.TargetRouteEntryId)]
			if !ok || src.IsDisabled || src.EntryName == root || entryHasRef[src.EntryName] {
				continue
			}
			sourceLeaves := leavesByExternal[src.EntryName]
			if len(sourceLeaves) == 0 || sourceHasReferenceExpansion(sourceLeaves) {
				continue
			}
			for _, leaf := range sortTargets(sourceLeaves) {
				t := *leaf
				t.ExternalModelName = root
				t.FallbackGroupId = rule.Id
				t.FallbackGroupOrder = groupOrder
				t.SourceRouteEntryId = src.Id
				t.SourceRouteEntryName = src.EntryName
				t.SourcePoolId = derefS(src.ManagedByPoolId)
				t.ParentAvailabilityMode = NormalizeAvailabilityMode(rule.AvailabilityMode)
				t.ParentTimeRangesJson = NormalizeTimeRangesJson(rule.AvailabilityMode, rule.TimeRangesJson)
				effective = append(effective, &t)
			}
		}
		if len(effective) > 0 {
			idx[root] = sortTargets(effective)
		}
	}
	entriesByName := make(map[string]domain.ProxyRouteEntry, len(entries))
	for _, e := range entries {
		entriesByName[e.EntryName] = e
	}
	return idx, entriesByName, limits, nil
}

// ---- 辅助（对齐 .NET 语义） ----

func isSiteTarget(r domain.ProxyRouteRule) bool {
	return r.TargetKind == "" || r.TargetKind == "Site"
}

func isRouteEntryReference(r domain.ProxyRouteRule) bool {
	return r.TargetKind == "RouteEntry"
}

// sourceHasReferenceExpansion 源叶带引用元数据 → 不扁平化（.NET 保护语义）。
func sourceHasReferenceExpansion(leaves []*RouteTarget) bool {
	for _, l := range leaves {
		if l.FallbackGroupId != "" {
			return true
		}
	}
	return false
}

// sortTargets 优先级排序（分组序 FallbackGroupOrder 优先 → ModelPriority → InstancePriority → Priority，稳定；对齐 .NET SortRouteTargets）。
func sortTargets(ts []*RouteTarget) []*RouteTarget {
	out := make([]*RouteTarget, len(ts))
	copy(out, ts)
	sort.SliceStable(out, func(i, j int) bool {
		gi, gj := out[i].ModelPriority, out[j].ModelPriority
		if out[i].FallbackGroupId != "" {
			gi = out[i].FallbackGroupOrder
		}
		if out[j].FallbackGroupId != "" {
			gj = out[j].FallbackGroupOrder
		}
		if gi != gj {
			return gi < gj
		}
		if out[i].ModelPriority != out[j].ModelPriority {
			return out[i].ModelPriority < out[j].ModelPriority
		}
		if out[i].InstancePriority != out[j].InstancePriority {
			return out[i].InstancePriority < out[j].InstancePriority
		}
		return out[i].Priority < out[j].Priority
	})
	return out
}

type keyCandidate struct {
	id             string
	apiKey         string
	EgressProxyUrl *string
}

// resolveSiteKeyCandidates 多 Key 展开：启用 Key 按优先级；无 Key 时始终回退站点 ApiKey（兼容无密钥本地站与 OAuth 租约站，对齐 .NET）。
func resolveSiteKeyCandidates(fallbackAPIKey string, keys []domain.SiteKey) []keyCandidate {
	if len(keys) > 0 {
		sorted := make([]domain.SiteKey, len(keys))
		copy(sorted, keys)
		sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Priority < sorted[j].Priority })
		out := make([]keyCandidate, 0, len(sorted))
		for i := range sorted {
			out = append(out, keyCandidate{id: sorted[i].Id, apiKey: sorted[i].KeyValue, EgressProxyUrl: sorted[i].EgressProxyUrl})
		}
		return out
	}
	return []keyCandidate{{id: "", apiKey: fallbackAPIKey}}
}

// NormalizeEmulationPreservingCustom 归一化已知客户端模拟预设；
// 空串、"none" 及历史哨兵 "default" 归为 None；其余自定义请求头档案 Key 保留原值（仅去首尾空白）。
func NormalizeEmulationPreservingCustom(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return domain.EmulationNone
	}
	cleaned := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(trimmed))
	if cleaned == "" || cleaned == "none" || cleaned == "default" {
		return domain.EmulationNone
	}
	if norm := domain.NormalizeEmulation(trimmed); norm != domain.EmulationNone {
		return norm
	}
	return trimmed
}

// ResolveClientEmulation 三层解析（映射 > 模型 > 站点；Google 托管强制 Antigravity；Codex 托管默认 CodexCli）。
func ResolveClientEmulation(mappingEmulation, modelEmulation, siteEmulation, managedSource string) string {
	if useLiveGoogleHeaders(managedSource) {
		return domain.EmulationAntigravity
	}
	for _, cand := range []string{mappingEmulation, modelEmulation, siteEmulation} {
		normalized := NormalizeEmulationPreservingCustom(cand)
		if normalized == domain.EmulationNone {
			continue
		}
		return normalized
	}
	if strings.EqualFold(strings.TrimSpace(managedSource), domain.ManagedSourceCodex) {
		return domain.EmulationCodexCli
	}
	return domain.EmulationNone
}

func useLiveGoogleHeaders(managedSource string) bool {
	return strings.EqualFold(strings.TrimSpace(managedSource), domain.ManagedSourceGoogle)
}

// selectEgress 出口代理优先级：映射 > 密钥 > 站点。
func selectEgress(mappingEgress, keyEgress, siteEgress *string) string {
	for _, s := range []*string{mappingEgress, keyEgress, siteEgress} {
		if s != nil && strings.TrimSpace(*s) != "" {
			return strings.TrimSpace(*s)
		}
	}
	return ""
}

// MergeExtraHeaders 三层合并（站点 → 模型 → 映射，后者覆盖前者，跳过非字符串历史脏值）。
func MergeExtraHeaders(siteHeaders *string, model *domain.ModelLibraryItem, mapping domain.SiteModelMapping) string {
	merged := map[string]string{}
	for _, raw := range []string{derefS(siteHeaders), modelExtraHeaders(model), derefS(mapping.ExtraHeadersJson)} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(raw), &obj) != nil || len(obj) == 0 {
			continue // 非法 JSON 或空对象跳过（管理面已校验；防御历史脏数据）
		}
		for k, v := range obj {
			if strings.TrimSpace(k) == "" {
				continue
			}
			s, ok := v.(string)
			if !ok {
				continue // 跳过非字符串历史脏值，避免污染整份 JSON 或误删低层合法头
			}
			for ek := range merged {
				if strings.EqualFold(ek, k) {
					delete(merged, ek)
				}
			}
			merged[k] = s
		}
	}
	if len(merged) == 0 {
		return ""
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return ""
	}
	return string(out)
}

func modelExtraHeaders(m *domain.ModelLibraryItem) string {
	if m == nil {
		return ""
	}
	return derefS(m.ExtraHeadersJson)
}

func derefS(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func loadSiteAccountMetadata(ctx context.Context, reader *sql.DB) (googleProjects map[string]string, owners map[string]*netpolicy.AccountIdentity) {
	googleProjects = map[string]string{}
	owners = map[string]*netpolicy.AccountIdentity{}
	if reader == nil {
		return googleProjects, owners
	}
	// 注意：GoogleAccounts 与 CodexAccounts 无 IsDeleted 列（硬删），Kimi/Xai/DeviceOAuth 有 IsDeleted 软删列。
	// 所有 map 键统一转小写以兼容 .NET 大写/混写 GUID。
	if rows, err := reader.QueryContext(ctx, `SELECT Id, LinkedSiteId, ProjectId FROM GoogleAccounts`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var id, siteID string
			var proj sql.NullString
			if rows.Scan(&id, &siteID, &proj) == nil && siteID != "" {
				sk := strings.ToLower(siteID)
				if proj.Valid && strings.TrimSpace(proj.String) != "" {
					googleProjects[sk] = strings.TrimSpace(proj.String)
				}
				idCopy := &netpolicy.AccountIdentity{ProviderKey: "google", AccountID: id}
				owners[sk] = idCopy
			}
		}
	}
	for _, spec := range []struct {
		table      string
		provider   string
		softDelete bool
	}{
		{"CodexAccounts", "codex", false},
		{"KimiAccounts", "kimi", true},
		{"XaiAccounts", "xai", true},
		{"DeviceOAuthAccounts", "device-oauth", true},
	} {
		q := `SELECT Id, LinkedSiteId FROM ` + spec.table
		if spec.softDelete {
			q += ` WHERE IsDeleted=0`
		}
		rows, err := reader.QueryContext(ctx, q)
		if err != nil {
			continue
		}
		for rows.Next() {
			var id, siteID string
			if rows.Scan(&id, &siteID) == nil && siteID != "" {
				sk := strings.ToLower(siteID)
				if _, exists := owners[sk]; !exists {
					owners[sk] = &netpolicy.AccountIdentity{ProviderKey: spec.provider, AccountID: id}
				}
			}
		}
		_ = rows.Close()
	}
	return googleProjects, owners
}

func emulationOf(m *domain.ModelLibraryItem) string {
	if m == nil {
		return ""
	}
	return m.ClientEmulation
}

// ---- 时间窗（对齐 .NET NormalizeAvailabilityMode/NormalizeTimeRangesJson/IsAvailableAt） ----

// NormalizeAvailabilityMode 归一（异常值按全天）。
func NormalizeAvailabilityMode(mode string) string {
	if mode == "AvailableOnly" || mode == "Unavailable" {
		return mode
	}
	return "AllDay"
}

type routeTimeRange struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// NormalizeTimeRangesJson 无效范围归一为空（全天）。
func NormalizeTimeRangesJson(mode, timeRangesJSON string) string {
	if NormalizeAvailabilityMode(mode) == "AllDay" || strings.TrimSpace(timeRangesJSON) == "" {
		return ""
	}
	var ranges []routeTimeRange
	if json.Unmarshal([]byte(timeRangesJSON), &ranges) != nil || len(ranges) == 0 {
		return ""
	}
	valid := make([]routeTimeRange, 0, len(ranges))
	for _, rg := range ranges {
		if len(rg.Start) == 5 && len(rg.End) == 5 {
			valid = append(valid, rg)
		}
	}
	if len(valid) == 0 {
		return ""
	}
	out, _ := json.Marshal(valid)
	return string(out)
}

// IsAvailableAt 单窗口校验。
func IsAvailableAt(nowLocal time.Time, mode, rangesJSON string) bool {
	return isScheduleAvailableAt(nowLocal, mode, rangesJSON)
}

// IsTargetAvailable 双窗口校验（自身 + 引用父窗口）。
func IsTargetAvailable(nowLocal time.Time, t *RouteTarget) bool {
	return isScheduleAvailableAt(nowLocal, t.AvailabilityMode, t.TimeRangesJson) &&
		isScheduleAvailableAt(nowLocal, t.ParentAvailabilityMode, t.ParentTimeRangesJson)
}

func isScheduleAvailableAt(nowLocal time.Time, mode, rangesJSON string) bool {
	mode = NormalizeAvailabilityMode(mode)
	rangesJSON = NormalizeTimeRangesJson(mode, rangesJSON)
	if mode == "AllDay" || rangesJSON == "" {
		return true
	}
	var ranges []routeTimeRange
	if json.Unmarshal([]byte(rangesJSON), &ranges) != nil {
		return true
	}
	cur := nowLocal.Hour()*60 + nowLocal.Minute()
	matched := false
	for _, rg := range ranges {
		s := parseHHMM(rg.Start)
		e := parseHHMM(rg.End)
		if s < 0 || e < 0 {
			continue
		}
		var in bool
		if s <= e {
			in = cur >= s && cur <= e
		} else {
			in = cur >= s || cur <= e // 跨午夜
		}
		if in {
			matched = true
			break
		}
	}
	if mode == "AvailableOnly" {
		return matched
	}
	return !matched // Unavailable
}

func parseHHMM(s string) int {
	if len(s) != 5 || s[2] != ':' {
		return -1
	}
	h := int(s[0]-'0')*10 + int(s[1]-'0')
	m := int(s[3]-'0')*10 + int(s[4]-'0')
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return -1
	}
	return h*60 + m
}

func discardLogger() *slog.Logger { return slog.New(discardHandler{}) }

type discardHandler struct{}

func (discardHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardHandler) Handle(context.Context, slog.Record) error { return nil }
func (d discardHandler) WithAttrs([]slog.Attr) slog.Handler      { return d }
func (d discardHandler) WithGroup(string) slog.Handler           { return d }
