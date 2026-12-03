package metadata

import (
	"context"
	"sort"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

// DeveloperDebugModel 开发者调试页面/模拟器可选路由模型摘要（对齐 ClientSimulatorModelItemViewModel）。
type DeveloperDebugModel struct {
	ModelName         string `json:"modelName"`
	RouteCount        int    `json:"routeCount"`
	SupportsOpenAI    bool   `json:"supportsOpenAi"`
	SupportsAnthropic bool   `json:"supportsAnthropic"`
	SupportsResponses bool   `json:"supportsResponses"`
	CanUseOpenAI      bool   `json:"canUseOpenAi"`
	CanUseAnthropic   bool   `json:"canUseAnthropic"`
}

// GetDeveloperDebugModels 返回启用路由规则+启用站点聚合后的可用调试模型清单。
func (c *Cache) GetDeveloperDebugModels(ctx context.Context) ([]DeveloperDebugModel, error) {
	var rules []domain.ProxyRouteRule
	if err := storage.QueryAll(ctx, c.reader, &rules, `IsEnabled = 1`); err != nil {
		return nil, err
	}
	sites, err := loadEnabledSiteMap(ctx, c.reader)
	if err != nil {
		return nil, err
	}

	type agg struct {
		count     int
		openAI    bool
		anthropic bool
		responses bool
	}
	grouped := make(map[string]*agg)
	for _, r := range rules {
		site, ok := sites[strings.ToLower(r.SiteId)]
		if !ok {
			continue
		}
		g := grouped[r.ExternalModelName]
		if g == nil {
			g = &agg{}
			grouped[r.ExternalModelName] = g
		}
		g.count++
		if site.SupportsOpenAi {
			g.openAI = true
		}
		if site.SupportsAnthropic {
			g.anthropic = true
		}
		if SupportsResponses(site.SupportsOpenAi, site.SupportsAnthropic, site.SupportsResponses, site.ProtocolType) {
			g.responses = true
		}
	}

	out := make([]DeveloperDebugModel, 0, len(grouped))
	for name, g := range grouped {
		out = append(out, DeveloperDebugModel{
			ModelName:         name,
			RouteCount:        g.count,
			SupportsOpenAI:    g.openAI,
			SupportsAnthropic: g.anthropic,
			SupportsResponses: g.responses,
			CanUseOpenAI:      g.count > 0,
			CanUseAnthropic:   g.count > 0,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].ModelName) < strings.ToLower(out[j].ModelName)
	})
	return out, nil
}

// GetAllRouteTargets 返回全部展开后的路由候选（供熔断状态面板按 CircuitKey 反查站点/模型元数据）。
func (c *Cache) GetAllRouteTargets(ctx context.Context) ([]*RouteTarget, error) {
	idx, _, err := c.buildRouteIndex(ctx)
	if err != nil {
		return nil, err
	}
	var all []*RouteTarget
	for _, targets := range idx {
		all = append(all, targets...)
	}
	return all, nil
}
