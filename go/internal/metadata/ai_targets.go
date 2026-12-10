package metadata

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const (
	// AiTargetKindPool 表示号池托管模型入口目标。
	AiTargetKindPool = "pool"
	// AiTargetKindSingle 表示单个站点模型映射目标。
	AiTargetKindSingle = "single"
	// AiTargetPoolPrefix 存放在 SystemRuntimeSettings.DefaultAiTargetMappingId 中用于标识号池目标。
	AiTargetPoolPrefix = "pool:"
)

// AiAssistantTargetOption 供「系统设置 → AI 助手」筛选与选择的统一目标项（兼容号池模型与单号模型）。
type AiAssistantTargetOption struct {
	Value       string `json:"value"`
	Kind        string `json:"kind"` // "pool" | "single"
	GroupId     string `json:"groupId"`
	GroupName   string `json:"groupName"`
	ModelName   string `json:"modelName"`
	Label       string `json:"label"`
	MemberCount int    `json:"memberCount"`
}

// AiTargetSpec 解析后的默认 AI 助手目标描述符。
type AiTargetSpec struct {
	Kind      string // "" | "pool" | "single"
	PoolID    string
	EntryName string
	MappingID string
}

// FormatPoolAiTargetValue 生成号池模型目标值（pool:<poolId>:<entryName>）。
func FormatPoolAiTargetValue(poolID, entryName string) string {
	return AiTargetPoolPrefix + strings.TrimSpace(poolID) + ":" + strings.TrimSpace(entryName)
}

// ParseAiTargetSpec 解析 DefaultAiTargetMappingId：支持号池前缀 pool:<poolId>:<entryName> 与历史单号映射 GUID。
func ParseAiTargetSpec(raw string) AiTargetSpec {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Trim(trimmed, "0-") == "" {
		return AiTargetSpec{}
	}
	if len(trimmed) > len(AiTargetPoolPrefix) && strings.EqualFold(trimmed[:len(AiTargetPoolPrefix)], AiTargetPoolPrefix) {
		rest := trimmed[len(AiTargetPoolPrefix):]
		sep := strings.IndexByte(rest, ':')
		if sep <= 0 || sep >= len(rest)-1 {
			return AiTargetSpec{}
		}
		poolID := strings.TrimSpace(rest[:sep])
		entryName := strings.TrimSpace(rest[sep+1:])
		if poolID == "" || entryName == "" {
			return AiTargetSpec{}
		}
		return AiTargetSpec{
			Kind:      AiTargetKindPool,
			PoolID:    poolID,
			EntryName: entryName,
		}
	}
	return AiTargetSpec{
		Kind:      AiTargetKindSingle,
		MappingID: trimmed,
	}
}

// GetAiAssistantTargets 返回 AI 助手可用的「号池模型 + 单号模型」合并列表。
// 号池目标排在前面，按号池名 → 模型名排序；单号目标排在后面，按站点名 → 模型名排序。
func (c *Cache) GetAiAssistantTargets(ctx context.Context) ([]AiAssistantTargetOption, error) {
	poolOptions := make([]AiAssistantTargetOption, 0)

	var pools []domain.AccountPool
	if err := storage.QueryAll(ctx, c.reader, &pools, `1=1`); err != nil {
		return nil, err
	}
	poolByID := make(map[string]domain.AccountPool, len(pools))
	for _, pool := range pools {
		poolByID[strings.ToLower(pool.Id)] = pool
	}

	var entries []domain.ProxyRouteEntry
	if err := storage.QueryAll(ctx, c.reader, &entries, `ManagedByPoolId IS NOT NULL AND IsDisabled = 0`); err != nil {
		return nil, err
	}
	seenPoolTargets := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry.ManagedByPoolId == nil {
			continue
		}
		pid := strings.TrimSpace(*entry.ManagedByPoolId)
		entryName := strings.TrimSpace(entry.EntryName)
		if pid == "" || entryName == "" {
			continue
		}
		pool, ok := poolByID[strings.ToLower(pid)]
		if !ok {
			continue
		}
		val := FormatPoolAiTargetValue(pool.Id, entryName)
		dedupeKey := strings.ToLower(val)
		if _, dup := seenPoolTargets[dedupeKey]; dup {
			continue
		}
		routes, rerr := c.GetRouteTargets(ctx, entryName)
		if rerr != nil || len(routes) == 0 {
			continue
		}
		distinctSites := make(map[string]struct{}, len(routes))
		for _, rt := range routes {
			if rt == nil {
				continue
			}
			distinctSites[strings.ToLower(rt.SiteId)] = struct{}{}
		}
		memberCount := len(distinctSites)
		if memberCount == 0 {
			memberCount = len(routes)
		}
		poolName := strings.TrimSpace(pool.Name)
		if poolName == "" {
			poolName = "未命名号池"
		}
		seenPoolTargets[dedupeKey] = struct{}{}
		poolOptions = append(poolOptions, AiAssistantTargetOption{
			Value:       val,
			Kind:        AiTargetKindPool,
			GroupId:     pool.Id,
			GroupName:   poolName,
			ModelName:   entryName,
			Label:       fmt.Sprintf("%s / %s", poolName, entryName),
			MemberCount: memberCount,
		})
	}
	sort.SliceStable(poolOptions, func(i, j int) bool {
		if a, b := strings.ToLower(poolOptions[i].GroupName), strings.ToLower(poolOptions[j].GroupName); a != b {
			return a < b
		}
		return strings.ToLower(poolOptions[i].ModelName) < strings.ToLower(poolOptions[j].ModelName)
	})

	chatTargets, err := c.GetChatTargets(ctx, "")
	if err != nil {
		return nil, err
	}
	singleOptions := make([]AiAssistantTargetOption, 0, len(chatTargets))
	seenMappings := make(map[string]struct{}, len(chatTargets))
	for _, ct := range chatTargets {
		mk := strings.ToLower(ct.MappingID)
		if _, dup := seenMappings[mk]; dup {
			continue
		}
		seenMappings[mk] = struct{}{}
		siteName := strings.TrimSpace(ct.SiteName)
		if siteName == "" {
			siteName = "未命名站点"
		}
		modelLabel := strings.TrimSpace(ct.ModelDisplayName)
		if modelLabel == "" {
			modelLabel = strings.TrimSpace(ct.SiteModelName)
		}
		if modelLabel == "" {
			modelLabel = "未知模型"
		}
		siteID := ""
		if ct.Target != nil {
			siteID = ct.Target.SiteId
		}
		singleOptions = append(singleOptions, AiAssistantTargetOption{
			Value:       ct.MappingID,
			Kind:        AiTargetKindSingle,
			GroupId:     siteID,
			GroupName:   siteName,
			ModelName:   modelLabel,
			Label:       fmt.Sprintf("%s / %s", siteName, modelLabel),
			MemberCount: 1,
		})
	}
	sort.SliceStable(singleOptions, func(i, j int) bool {
		if a, b := strings.ToLower(singleOptions[i].GroupName), strings.ToLower(singleOptions[j].GroupName); a != b {
			return a < b
		}
		return strings.ToLower(singleOptions[i].ModelName) < strings.ToLower(singleOptions[j].ModelName)
	})

	out := make([]AiAssistantTargetOption, 0, len(poolOptions)+len(singleOptions))
	out = append(out, poolOptions...)
	out = append(out, singleOptions...)
	return out, nil
}

// ResolveAiAssistantCandidates 将配置的默认 AI 助手目标解析为有序的可转发候选切片。
// - 号池目标（pool:<poolId>:<entryName>）：返回该号池托管路由入口下所有可用候选，供调用方按序故障转移；
// - 单号目标（mappingId）：返回该映射关联站点的所有可用 Key 候选。
func (c *Cache) ResolveAiAssistantCandidates(ctx context.Context, rawTarget string) ([]*RouteTarget, error) {
	spec := ParseAiTargetSpec(rawTarget)
	if spec.Kind == "" {
		return nil, errors.New("尚未配置默认 AI 站点/模型，请先到「设置 → AI 助手」选择")
	}

	if spec.Kind == AiTargetKindPool {
		var entry domain.ProxyRouteEntry
		found, err := storage.QueryFirst(
			ctx, c.reader, &entry,
			`LOWER(ManagedByPoolId) = LOWER(?) AND EntryName = ? AND IsDisabled = 0`,
			spec.PoolID, spec.EntryName,
		)
		if err != nil {
			return nil, fmt.Errorf("读取默认 AI 号池目标失败: %w", err)
		}
		if !found {
			return nil, errors.New("配置的默认 AI 号池模型已不存在或被禁用，请到「设置 → AI 助手」重新选择")
		}
		routes, err := c.GetRouteTargets(ctx, entry.EntryName)
		if err != nil {
			return nil, fmt.Errorf("读取默认 AI 号池候选失败: %w", err)
		}
		candidates := make([]*RouteTarget, 0, len(routes))
		for _, rt := range routes {
			if rt == nil {
				continue
			}
			candidates = append(candidates, rt)
		}
		if len(candidates) == 0 {
			return nil, errors.New("配置的默认 AI 号池当前没有可用成员账号，请检查号池状态或到「设置 → AI 助手」重新选择")
		}
		return candidates, nil
	}

	targets, err := c.GetChatTargets(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("读取 AI 助手目标失败: %w", err)
	}
	candidates := make([]*RouteTarget, 0, 2)
	for _, opt := range targets {
		if strings.EqualFold(opt.MappingID, spec.MappingID) && opt.Target != nil {
			candidates = append(candidates, opt.Target)
		}
	}
	if len(candidates) == 0 {
		return nil, errors.New("配置的默认 AI 站点/模型已不存在或被禁用，请到「设置 → AI 助手」重新选择")
	}
	return candidates, nil
}
