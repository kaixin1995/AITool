package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/decimal"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const (
	maxSourceFetchIDs  = 300
	maxPricingAiTargets = 80
	maxPricingAiBatch  = 10
)

type sourceFetchPricingRequest struct {
	Ids []string `json:"ids"`
}

type aiUpdatePricingRequest struct {
	IncludeExisting bool `json:"includeExisting"`
}

type aiQueryPricingRequest struct {
	Queries []aiQueryItem `json:"queries"`
}

type aiQueryItem struct {
	Id      string              `json:"id"`
	Current *aiPriceSnapshotDTO `json:"current"`
}

type aiPlanTargetDTO struct {
	Id         string              `json:"id"`
	IsExisting bool                `json:"isExisting"`
	Current    *aiPriceSnapshotDTO `json:"current"`
}

type aiPriceSnapshotDTO struct {
	Input      decimal.Decimal `json:"input"`
	Output     decimal.Decimal `json:"output"`
	CacheRead  decimal.Decimal `json:"cacheRead"`
	CacheWrite decimal.Decimal `json:"cacheWrite"`
}

type aiPriceEntryDTO struct {
	Id          string          `json:"id"`
	DisplayName string          `json:"displayName"`
	Input       decimal.Decimal `json:"input"`
	Output      decimal.Decimal `json:"output"`
	CacheRead   decimal.Decimal `json:"cacheRead"`
	CacheWrite  decimal.Decimal `json:"cacheWrite"`
}

// flexDecimal 允许 AI 返回 JSON 数字或字符串数字（对齐 AllowReadingFromString）。
type flexDecimal decimal.Decimal

func (f *flexDecimal) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = flexDecimal(decimal.Zero)
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var raw string
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		s = strings.TrimSpace(raw)
		if s == "" {
			*f = flexDecimal(decimal.Zero)
			return nil
		}
	}
	d, err := decimal.Parse(s)
	if err != nil {
		return err
	}
	*f = flexDecimal(d)
	return nil
}

type aiPriceEntryRaw struct {
	Id          string      `json:"id"`
	DisplayName string      `json:"displayName"`
	Input       flexDecimal `json:"input"`
	Output      flexDecimal `json:"output"`
	CacheRead   flexDecimal `json:"cacheRead"`
	CacheWrite  flexDecimal `json:"cacheWrite"`
}

func (p *Plugin) priceSourceSvc() *pricing.SourceService {
	if p.d.PriceSource != nil {
		return p.d.PriceSource
	}
	p.priceSourceOnce.Do(func() {
		p.priceSourceLazy = pricing.NewSourceService(nil)
	})
	return p.priceSourceLazy
}

func clampNonNegativePrice(d decimal.Decimal) decimal.Decimal {
	if d.Sign() < 0 {
		return decimal.Zero
	}
	return d
}

// pricingSourceFetch POST /api/admin/models/pricing/source-fetch
func (p *Plugin) pricingSourceFetch(w http.ResponseWriter, r *http.Request) {
	var in sourceFetchPricingRequest
	if bindBody(w, r, &in) == bodyInvalid {
		return
	}
	ids := make([]string, 0, len(in.Ids))
	seen := make(map[string]struct{}, len(in.Ids))
	for _, raw := range in.Ids {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		ids = append(ids, trimmed)
		if len(ids) >= maxSourceFetchIDs {
			break
		}
	}
	if len(ids) == 0 {
		ok(w, map[string]any{"success": false, "error": "没有要查询的模型 ID"}, "")
		return
	}

	res := p.priceSourceSvc().Lookup(r.Context(), ids)
	if !res.Success {
		ok(w, map[string]any{"success": false, "error": res.Error}, "")
		return
	}

	entries := make([]aiPriceEntryDTO, 0, len(res.Matched))
	for _, id := range ids {
		e, exists := res.Matched[id]
		if !exists {
			continue
		}
		entries = append(entries, aiPriceEntryDTO{
			Id:          id,
			DisplayName: e.Key,
			Input:       clampNonNegativePrice(e.Input),
			Output:      clampNonNegativePrice(e.Output),
			CacheRead:   clampNonNegativePrice(e.CacheRead),
			CacheWrite:  clampNonNegativePrice(e.CacheWrite),
		})
	}
	ok(w, map[string]any{
		"success":   true,
		"entries":   entries,
		"unmatched": res.Unmatched,
		"sources":   res.Sources,
	}, "")
}

// pricingAiPlan POST /api/admin/models/pricing/ai-plan
func (p *Plugin) pricingAiPlan(w http.ResponseWriter, r *http.Request) {
	var in aiUpdatePricingRequest
	if bindBody(w, r, &in) == bodyInvalid {
		return
	}
	catalog := p.pricingSvc().Catalog(r.Context())
	existingByID := make(map[string]pricing.PriceEntry, len(catalog.Models))
	existingOrder := make([]string, 0, len(catalog.Models))
	for _, m := range catalog.Models {
		id := strings.TrimSpace(m.Id)
		if id == "" {
			continue
		}
		lower := strings.ToLower(id)
		if _, dup := existingByID[lower]; dup {
			continue
		}
		existingByID[lower] = m
		existingOrder = append(existingOrder, id)
	}

	var libItems []domain.ModelLibraryItem
	if err := storage.QueryAll(r.Context(), p.d.Reader, &libItems, `IsEnabled = 1`); err != nil {
		fail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}

	missing := make([]string, 0)
	seenMissing := make(map[string]struct{})
	for _, item := range libItems {
		name := strings.TrimSpace(item.ModelName)
		if name == "" {
			continue
		}
		lower := strings.ToLower(name)
		if _, exists := existingByID[lower]; exists {
			continue
		}
		if _, dup := seenMissing[lower]; dup {
			continue
		}
		seenMissing[lower] = struct{}{}
		missing = append(missing, name)
	}

	targets := make([]aiPlanTargetDTO, 0, minInt(maxPricingAiTargets, len(missing)+len(existingOrder)))
	for _, id := range missing {
		if len(targets) >= maxPricingAiTargets {
			break
		}
		targets = append(targets, aiPlanTargetDTO{Id: id, IsExisting: false, Current: nil})
	}
	if in.IncludeExisting {
		for _, id := range existingOrder {
			if len(targets) >= maxPricingAiTargets {
				break
			}
			m := existingByID[strings.ToLower(id)]
			targets = append(targets, aiPlanTargetDTO{
				Id:         id,
				IsExisting: true,
				Current: &aiPriceSnapshotDTO{
					Input:      m.Input,
					Output:     m.Output,
					CacheRead:  m.CacheRead,
					CacheWrite: m.CacheWrite,
				},
			})
		}
	}

	totalCandidates := len(missing)
	if in.IncludeExisting {
		totalCandidates += len(existingOrder)
	}
	ok(w, map[string]any{
		"targets":   targets,
		"truncated": totalCandidates > len(targets),
	}, "")
}

// pricingAiQuery POST /api/admin/models/pricing/ai-query
func (p *Plugin) pricingAiQuery(w http.ResponseWriter, r *http.Request) {
	var in aiQueryPricingRequest
	if bindBody(w, r, &in) == bodyInvalid {
		return
	}
	queries := make([]aiQueryItem, 0, minInt(maxPricingAiBatch, len(in.Queries)))
	seen := make(map[string]struct{}, len(in.Queries))
	requested := make(map[string]struct{}, len(in.Queries))
	for _, q := range in.Queries {
		id := strings.TrimSpace(q.Id)
		if id == "" {
			continue
		}
		lower := strings.ToLower(id)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		requested[lower] = struct{}{}
		q.Id = id
		queries = append(queries, q)
		if len(queries) >= maxPricingAiBatch {
			break
		}
	}
	if len(queries) == 0 {
		ok(w, map[string]any{"success": false, "error": "本批次没有可查询的模型"}, "")
		return
	}
	if p.d.AiComplete == nil {
		ok(w, map[string]any{"success": false, "error": "AI 助手服务不可用"}, "")
		return
	}

	var listBuilder strings.Builder
	for i, q := range queries {
		if i > 0 {
			listBuilder.WriteByte('\n')
		}
		if q.Current == nil {
			fmt.Fprintf(&listBuilder, "- %s（价格表缺失，新条目）", q.Id)
		} else {
			fmt.Fprintf(&listBuilder, "- %s（当前：输入 %s，输出 %s，缓存读 %s）",
				q.Id, q.Current.Input.String(), q.Current.Output.String(), q.Current.CacheRead.String())
		}
	}

	prompt := fmt.Sprintf(`根据你所了解的官方公开定价，给出以下 AI 模型的 API 单价（美元 / 每百万 tokens）。

模型清单：
%s

要求：
1. 只输出一个 JSON 数组，不要输出任何其他文字或代码块围栏，格式：
[{"id":"模型ID原样","displayName":"官方显示名","input":输入单价,"output":输出单价,"cacheRead":缓存读单价,"cacheWrite":缓存写单价}]
2. input / output 必填；cacheRead / cacheWrite 可省略（省略按 0 处理）。
3. 价格单位统一为 USD / 1M tokens；如果你了解的是 per-1K 或 per-1T 价格，请先换算成 per-1M。
4. 只返回你确定官方定价的模型；不确定或不知道的模型直接省略，禁止编造价格。`, listBuilder.String())

	content, err := p.d.AiComplete(r.Context(), prompt)
	if err != nil {
		ok(w, map[string]any{"success": false, "error": err.Error()}, "")
		return
	}

	jsonBlock := extractPricingJSONBlock(content)
	if jsonBlock == "" {
		ok(w, map[string]any{"success": false, "error": "AI 返回内容无法解析为价格数组，本批已跳过"}, "")
		return
	}
	var aiEntries []aiPriceEntryRaw
	if err := json.Unmarshal([]byte(jsonBlock), &aiEntries); err != nil {
		ok(w, map[string]any{"success": false, "error": "AI 返回内容无法解析为价格数组，本批已跳过"}, "")
		return
	}
	if len(aiEntries) == 0 {
		ok(w, map[string]any{"success": false, "error": "AI 未返回本批模型的定价（可能不了解这批模型）"}, "")
		return
	}

	entries := make([]aiPriceEntryDTO, 0, len(aiEntries))
	accepted := make(map[string]struct{}, len(aiEntries))
	for _, ae := range aiEntries {
		id := strings.TrimSpace(ae.Id)
		if id == "" {
			continue
		}
		lower := strings.ToLower(id)
		if _, ok := requested[lower]; !ok {
			continue
		}
		if _, dup := accepted[lower]; dup {
			continue
		}
		accepted[lower] = struct{}{}
		disp := strings.TrimSpace(ae.DisplayName)
		if disp == "" {
			disp = id
		}
		entries = append(entries, aiPriceEntryDTO{
			Id:          id,
			DisplayName: disp,
			Input:       clampNonNegativePrice(decimal.Decimal(ae.Input)),
			Output:      clampNonNegativePrice(decimal.Decimal(ae.Output)),
			CacheRead:   clampNonNegativePrice(decimal.Decimal(ae.CacheRead)),
			CacheWrite:  clampNonNegativePrice(decimal.Decimal(ae.CacheWrite)),
		})
	}
	if len(entries) == 0 {
		ok(w, map[string]any{"success": false, "error": "AI 返回的模型均不在本批清单中，已跳过"}, "")
		return
	}

	ok(w, map[string]any{
		"success": true,
		"entries": entries,
	}, "")
}

func extractPricingJSONBlock(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	lower := strings.ToLower(text)
	if idx := strings.Index(lower, "```json"); idx >= 0 {
		rest := text[idx+7:]
		if end := strings.Index(rest, "```"); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
		return strings.TrimSpace(rest)
	}
	firstObj := strings.IndexByte(text, '{')
	firstArr := strings.IndexByte(text, '[')
	start := -1
	if firstObj >= 0 && (firstArr < 0 || firstObj < firstArr) {
		start = firstObj
	} else {
		start = firstArr
	}
	if start < 0 {
		return ""
	}
	lastObj := strings.LastIndexByte(text, '}')
	lastArr := strings.LastIndexByte(text, ']')
	end := lastObj
	if lastArr > end {
		end = lastArr
	}
	if end > start {
		return strings.TrimSpace(text[start : end+1])
	}
	return ""
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
