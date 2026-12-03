package metadata

import (
	"context"
	"sort"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

// ChatModelSummary 在线对话可用模型摘要（对齐 .NET CachedChatModel）。
type ChatModelSummary struct {
	ModelID            string `json:"modelId"`
	DisplayName        string `json:"displayName"`
	AvailableSiteCount int    `json:"availableSiteCount"`
}

// ChatTargetOption 在线对话单条站点-密钥直发候选（对齐 .NET CachedChatTarget）。
type ChatTargetOption struct {
	MappingID        string `json:"mappingId"`
	ModelID          string `json:"modelId"`
	ModelDisplayName string `json:"modelDisplayName"`
	SiteName         string `json:"siteName"`
	SiteModelName    string `json:"siteModelName"`
	Target           *RouteTarget `json:"-"`
}

// GetChatModels 查询所有启用模型及其启用站点映射数（按模型名升序）。
func (c *Cache) GetChatModels(ctx context.Context) ([]ChatModelSummary, error) {
	models, err := loadEnabledModelMap(ctx, c.reader)
	if err != nil {
		return nil, err
	}
	mappings, err := loadEnabledMappings(ctx, c.reader)
	if err != nil {
		return nil, err
	}
	sites, err := loadEnabledSiteMap(ctx, c.reader)
	if err != nil {
		return nil, err
	}

	counts := make(map[string]int, len(models))
	for _, mp := range mappings {
		mid := strings.ToLower(mp.ModelLibraryItemId)
		if _, ok := models[mid]; !ok {
			continue
		}
		if _, ok := sites[strings.ToLower(mp.SiteId)]; !ok {
			continue
		}
		counts[mid]++
	}

	out := make([]ChatModelSummary, 0, len(counts))
	for mid, cnt := range counts {
		if cnt <= 0 {
			continue
		}
		m := models[mid]
		out = append(out, ChatModelSummary{
			ModelID:            m.Id,
			DisplayName:        m.ModelName,
			AvailableSiteCount: cnt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].DisplayName) < strings.ToLower(out[j].DisplayName)
	})
	return out, nil
}

// GetChatTargets 查询启用站点-模型候选并按启用 SiteKey 展开；modelID 非空时仅返回该模型候选。
func (c *Cache) GetChatTargets(ctx context.Context, modelID string) ([]ChatTargetOption, error) {
	models, err := loadEnabledModelMap(ctx, c.reader)
	if err != nil {
		return nil, err
	}
	mappings, err := loadEnabledMappings(ctx, c.reader)
	if err != nil {
		return nil, err
	}
	sites, err := loadEnabledSiteMap(ctx, c.reader)
	if err != nil {
		return nil, err
	}
	keysBySite, err := loadEnabledKeysBySite(ctx, c.reader)
	if err != nil {
		return nil, err
	}
	profileRules, err := loadProfileRuleMap(ctx, c.reader)
	if err != nil {
		return nil, err
	}
	googleProjectsBySite, accountOwners := loadSiteAccountMetadata(ctx, c.reader)

	out := make([]ChatTargetOption, 0, 16)
	filterModel := strings.TrimSpace(modelID)
	for _, mp := range mappings {
		if filterModel != "" && !strings.EqualFold(mp.ModelLibraryItemId, filterModel) {
			continue
		}
		siteKey := strings.ToLower(mp.SiteId)
		site, ok := sites[siteKey]
		if !ok {
			continue
		}
		modelItem, ok := models[strings.ToLower(mp.ModelLibraryItemId)]
		if !ok {
			continue
		}
		cands := resolveSiteKeyCandidates(site.ApiKey, keysBySite[siteKey])
		if len(cands) == 0 {
			// 保留站点回退语义：即使站点 ApiKey 为空，部分托管站由 OAuth 租约填充，仍产出一个候选条目。
			cands = []keyCandidate{{id: "", apiKey: site.ApiKey}}
		}
		ms := derefS(site.ManagedSource)
		chatEmul := ResolveClientEmulation(mp.ClientEmulation, modelItem.ClientEmulation, site.ClientEmulation, ms)
		override := strings.TrimSpace(derefS(mp.OverrideReasoningEffort))
		if override == "" && modelItem.Id != "" {
			override = modelItem.OverrideReasoningEffort
		}
		var compatRules string
		if modelItem.CompatibilityProfileId != nil {
			compatRules = profileRules[strings.ToLower(*modelItem.CompatibilityProfileId)]
		}
		extraJSON := MergeExtraHeaders(site.ExtraHeadersJson, &modelItem, mp)
		proto := ResolveSiteProtocolType(site.SupportsOpenAi, site.SupportsAnthropic, site.SupportsResponses, site.ProtocolType)
		suppResp := SupportsResponses(site.SupportsOpenAi, site.SupportsAnthropic, site.SupportsResponses, site.ProtocolType)

		for _, keyCand := range cands {
			eg := selectEgress(mp.EgressProxyUrl, keyCand.EgressProxyUrl, site.EgressProxyUrl)
			out = append(out, ChatTargetOption{
				MappingID:        mp.Id,
				ModelID:          modelItem.Id,
				ModelDisplayName: modelItem.ModelName,
				SiteName:         site.Name,
				SiteModelName:    mp.RemoteModelName,
				Target: &RouteTarget{
					SiteId:                  site.Id,
					SiteKeyId:               keyCand.id,
					ApiKey:                  keyCand.apiKey,
					CircuitKey:              BuildCircuitKey(site.Id, keyCand.id, mp.RemoteModelName),
					SiteName:                site.Name,
					ManagedSource:           ms,
					ProtocolType:            proto,
					SupportsOpenAi:          site.SupportsOpenAi,
					SupportsAnthropic:       site.SupportsAnthropic,
					SupportsResponses:       suppResp,
					EndpointPathMode:        site.EndpointPathMode,
					BaseUrl:                 site.BaseUrl,
					ExternalModelName:       modelItem.ModelName,
					UpstreamModelName:       mp.RemoteModelName,
					SiteModelName:           mp.RemoteModelName,
					ExtraHeadersJson:        extraJSON,
					ClientEmulation:         chatEmul,
					EgressProxyUrl:          eg,
					OverrideReasoningEffort: override,
					CompatibilityRulesJson:  compatRules,
					MaxConcurrency:          mp.MaxConcurrency,
					GoogleProjectId:         googleProjectsBySite[siteKey],
					AccountIdentity:         accountOwners[siteKey],
				},
			})
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		if a, b := strings.ToLower(out[i].ModelDisplayName), strings.ToLower(out[j].ModelDisplayName); a != b {
			return a < b
		}
		if a, b := strings.ToLower(out[i].SiteName), strings.ToLower(out[j].SiteName); a != b {
			return a < b
		}
		return strings.ToLower(out[i].SiteModelName) < strings.ToLower(out[j].SiteModelName)
	})
	return out, nil
}

// GetFallbackTarget 按模型取兜底候选（按站点名升序取第一个启用映射的主 Key，对齐 .NET GetFallbackMappingsAsync）。
func (c *Cache) GetFallbackTarget(ctx context.Context, modelID string) (*RouteTarget, bool, error) {
	opts, err := c.GetChatTargets(ctx, modelID)
	if err != nil {
		return nil, false, err
	}
	if len(opts) == 0 {
		return nil, false, nil
	}
	return opts[0].Target, true, nil
}

// GetEnabledModelByID 按 ID 查询启用模型（大小写无关 GUID）。
func (c *Cache) GetEnabledModelByID(ctx context.Context, modelID string) (domain.ModelLibraryItem, bool, error) {
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, c.reader, &models, `LOWER(Id) = LOWER(?) AND IsEnabled = 1`, modelID); err != nil {
		return domain.ModelLibraryItem{}, false, err
	}
	if len(models) == 0 {
		return domain.ModelLibraryItem{}, false, nil
	}
	return models[0], true, nil
}

func loadEnabledModelMap(ctx context.Context, r storage.DBTX) (map[string]domain.ModelLibraryItem, error) {
	var rows []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, r, &rows, `IsEnabled = 1`); err != nil {
		return nil, err
	}
	m := make(map[string]domain.ModelLibraryItem, len(rows))
	for _, row := range rows {
		m[strings.ToLower(row.Id)] = row
	}
	return m, nil
}

func loadEnabledMappings(ctx context.Context, r storage.DBTX) ([]domain.SiteModelMapping, error) {
	var rows []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, r, &rows, `IsEnabled = 1`); err != nil {
		return nil, err
	}
	return rows, nil
}

func loadEnabledSiteMap(ctx context.Context, r storage.DBTX) (map[string]domain.Site, error) {
	var rows []domain.Site
	if err := storage.QueryAll(ctx, r, &rows, `IsEnabled = 1`); err != nil {
		return nil, err
	}
	m := make(map[string]domain.Site, len(rows))
	for _, row := range rows {
		m[strings.ToLower(row.Id)] = row
	}
	return m, nil
}

func loadEnabledKeysBySite(ctx context.Context, r storage.DBTX) (map[string][]domain.SiteKey, error) {
	var rows []domain.SiteKey
	if err := storage.QueryAll(ctx, r, &rows, `IsEnabled = 1`); err != nil {
		return nil, err
	}
	m := make(map[string][]domain.SiteKey)
	for _, row := range rows {
		sk := strings.ToLower(row.SiteId)
		m[sk] = append(m[sk], row)
	}
	return m, nil
}

func loadProfileRuleMap(ctx context.Context, r storage.DBTX) (map[string]string, error) {
	var rows []domain.CompatibilityProfile
	if err := storage.QueryAll(ctx, r, &rows, `IsEnabled = 1`); err != nil {
		return nil, err
	}
	m := make(map[string]string, len(rows))
	for _, row := range rows {
		m[strings.ToLower(row.Id)] = row.RulesJson
	}
	return m, nil
}

// LoadCompatibilityRules 查询单条启用的兼容规则集 JSON（缺失/禁用/空 ID 返回空串）。
func LoadCompatibilityRules(ctx context.Context, r storage.DBTX, profileID *string) string {
	if r == nil || profileID == nil || strings.TrimSpace(*profileID) == "" {
		return ""
	}
	var prof domain.CompatibilityProfile
	found, err := storage.QueryFirst(ctx, r, &prof, `LOWER(Id) = LOWER(?) AND IsEnabled = 1`, strings.TrimSpace(*profileID))
	if err != nil || !found {
		return ""
	}
	return prof.RulesJson
}
