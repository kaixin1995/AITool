package pricing

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/decimal"
)

const (
	// ModelsDevURL models.dev 公开模型价格 JSON 源（单位：USD / 百万 tokens）。
	ModelsDevURL = "https://models.dev/api.json"
	// LiteLLMURL LiteLLM 公开模型价格 JSON 源（单位：USD / 单 token，解析时统一乘 1e6）。
	LiteLLMURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"

	maxPriceSourceBodyBytes = 64 << 20 // 公开目录可达十数 MB；封顶防异常响应耗尽内存
)

// PriceSourceEntry 公开价格源中单条模型的价格（已统一换算为 USD / 百万 tokens）。
type PriceSourceEntry struct {
	Key        string
	Provider   string
	Input      decimal.Decimal
	Output     decimal.Decimal
	CacheRead  decimal.Decimal
	CacheWrite decimal.Decimal
}

// SourceLookupResult 公开价格源查询结果（Success=false 表示双源均不可达）。
type SourceLookupResult struct {
	Success   bool
	Error     string
	Sources   []string
	Matched   map[string]PriceSourceEntry
	Unmatched []string
}

var preferredPriceProviders = []string{
	"openai", "anthropic", "google", "google-vertex", "deepseek", "zai", "zhipuai",
	"alibaba", "qwen", "dashscope", "moonshotai", "moonshot", "xai", "mistral",
	"minimax", "meta", "sensenova", "baidu", "bytedance", "doubao", "cohere",
	"azure", "azure_ai", "amazon-bedrock", "vertex", "openrouter",
}

var stripPriceSuffixes = []string{"-thinking", "-high", "-low", "-medium"}

// TryMatchPriceSource 按 .NET ModelPriceSourceMatcher 规则从索引中匹配模型 ID。
// index 键为全小写。匹配顺序：完整 ID -> 去前缀裸 ID -> 裸 ID 剥单层推理档位后缀；
// 同层级优先精确键，其次 "/candidate" 后缀键（+1 惩罚），同优先级按厂商第一方排序表裁决。
func TryMatchPriceSource(modelID string, index map[string][]PriceSourceEntry) (PriceSourceEntry, string, bool) {
	id := strings.TrimSpace(modelID)
	if id == "" || len(index) == 0 {
		return PriceSourceEntry{}, "", false
	}

	var prefix string
	if idx := strings.IndexByte(id, '/'); idx >= 0 {
		prefix = id[:idx]
	}
	bare := id
	if idx := strings.LastIndexByte(id, '/'); idx >= 0 {
		bare = id[idx+1:]
	}
	baseName := stripTrailingPriceSuffix(bare)

	candidates := []string{id}
	if !strings.EqualFold(bare, id) {
		candidates = append(candidates, bare)
	}
	if baseName != "" && !strings.EqualFold(baseName, bare) {
		candidates = append(candidates, baseName)
	}

	for _, cand := range candidates {
		if entry, matchedKey, ok := pickBestPriceCandidate(index, cand, prefix); ok {
			return entry, matchedKey, true
		}
	}
	return PriceSourceEntry{}, "", false
}

func stripTrailingPriceSuffix(name string) string {
	lower := strings.ToLower(name)
	for _, suffix := range stripPriceSuffixes {
		if len(name) > len(suffix) && strings.HasSuffix(lower, suffix) {
			return name[:len(name)-len(suffix)]
		}
	}
	return ""
}

func pickBestPriceCandidate(index map[string][]PriceSourceEntry, candidate, queryPrefix string) (PriceSourceEntry, string, bool) {
	candLower := strings.ToLower(candidate)
	var bestEntry PriceSourceEntry
	var bestKey string
	bestRank := int(^uint(0) >> 1)
	found := false

	if exactList, ok := index[candLower]; ok {
		for _, item := range exactList {
			rank := providerPriceRank(item.Provider, queryPrefix)
			if rank < bestRank {
				bestRank = rank
				bestEntry = item
				bestKey = candLower
				found = true
			}
		}
	}

	suffixKey := "/" + candLower
	for key, list := range index {
		if !strings.HasSuffix(key, suffixKey) {
			continue
		}
		for _, item := range list {
			rank := providerPriceRank(item.Provider, queryPrefix) + 1
			if rank < bestRank {
				bestRank = rank
				bestEntry = item
				bestKey = key
				found = true
			}
		}
	}

	return bestEntry, bestKey, found
}

func providerPriceRank(provider, queryPrefix string) int {
	if queryPrefix != "" && strings.EqualFold(provider, queryPrefix) {
		return 0
	}
	for i, p := range preferredPriceProviders {
		if strings.EqualFold(p, provider) {
			return i + 1
		}
	}
	return 100
}

// SourceService 无状态公开价格源查询服务：每次现拉现解析，不保留进程级静态缓存。
type SourceService struct {
	client       *http.Client
	modelsDevURL string
	liteLLMURL   string
}

// NewSourceService 构建公开价格源查询服务（client=nil 时使用 60s 超时客户端）。
func NewSourceService(client *http.Client) *SourceService {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	return &SourceService{
		client:       client,
		modelsDevURL: ModelsDevURL,
		liteLLMURL:   LiteLLMURL,
	}
}

// NewSourceServiceWithURLs 使用自定义源 URL 构建（测试隔离）。
func NewSourceServiceWithURLs(client *http.Client, modelsDevURL, liteLLMURL string) *SourceService {
	svc := NewSourceService(client)
	if modelsDevURL != "" {
		svc.modelsDevURL = modelsDevURL
	}
	if liteLLMURL != "" {
		svc.liteLLMURL = liteLLMURL
	}
	return svc
}

type indexedPriceKV struct {
	key   string
	entry PriceSourceEntry
}

// Lookup 并发拉取 models.dev 与 LiteLLM 并匹配清单模型（单源失败容忍另一源）。
func (s *SourceService) Lookup(ctx context.Context, modelIDs []string) SourceLookupResult {
	index, sources := s.buildIndex(ctx)
	if len(index) == 0 {
		return SourceLookupResult{
			Success: false,
			Error:   "公开价格源不可达（models.dev 与 LiteLLM 均拉取失败），请稍后重试或改用 AI 查询",
		}
	}

	matched := make(map[string]PriceSourceEntry, len(modelIDs))
	unmatched := make([]string, 0)
	for _, id := range modelIDs {
		if entry, _, ok := TryMatchPriceSource(id, index); ok {
			matched[id] = entry
		} else {
			unmatched = append(unmatched, id)
		}
	}
	return SourceLookupResult{
		Success:   true,
		Sources:   sources,
		Matched:   matched,
		Unmatched: unmatched,
	}
}

func (s *SourceService) buildIndex(ctx context.Context) (map[string][]PriceSourceEntry, []string) {
	type fetchRes struct {
		name    string
		entries []indexedPriceKV
	}
	res := make([]fetchRes, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		res[0] = fetchRes{name: "models.dev", entries: s.fetchOne(ctx, s.modelsDevURL, parseModelsDevSource)}
	}()
	go func() {
		defer wg.Done()
		res[1] = fetchRes{name: "LiteLLM", entries: s.fetchOne(ctx, s.liteLLMURL, parseLiteLLMSource)}
	}()
	wg.Wait()

	index := make(map[string][]PriceSourceEntry)
	sources := make([]string, 0, 2)
	for _, r := range res {
		if len(r.entries) == 0 {
			continue
		}
		sources = append(sources, r.name)
		for _, kv := range r.entries {
			k := strings.ToLower(kv.key)
			index[k] = append(index[k], kv.entry)
		}
	}
	return index, sources
}

func (s *SourceService) fetchOne(ctx context.Context, url string, parser func([]byte) []indexedPriceKV) []indexedPriceKV {
	if strings.TrimSpace(url) == "" || s.client == nil {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPriceSourceBodyBytes))
	if err != nil {
		return nil
	}
	return parser(body)
}

func decodeJSONObjectUseNumber(body []byte) map[string]any {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil
	}
	return root
}

func parseModelsDevSource(body []byte) []indexedPriceKV {
	root := decodeJSONObjectUseNumber(body)
	if root == nil {
		return nil
	}
	out := make([]indexedPriceKV, 0, 256)
	for provName, provVal := range root {
		provMap, ok := provVal.(map[string]any)
		if !ok {
			continue
		}
		modelsMap, ok := provMap["models"].(map[string]any)
		if !ok {
			continue
		}
		provider := strings.ToLower(provName)
		for modelName, modelVal := range modelsMap {
			modelMap, ok := modelVal.(map[string]any)
			if !ok {
				continue
			}
			costMap, ok := modelMap["cost"].(map[string]any)
			if !ok {
				continue
			}
			input, okIn := extractDecimalField(costMap, "input")
			output, okOut := extractDecimalField(costMap, "output")
			if !okIn || !okOut {
				continue
			}
			cacheRead, _ := extractDecimalField(costMap, "cache_read")
			cacheWrite, _ := extractDecimalField(costMap, "cache_write")
			key := strings.ToLower(modelName)
			entry := PriceSourceEntry{
				Key:        key,
				Provider:   provider,
				Input:      input,
				Output:     output,
				CacheRead:  cacheRead,
				CacheWrite: cacheWrite,
			}
			out = append(out,
				indexedPriceKV{key: provider + "/" + key, entry: entry},
				indexedPriceKV{key: key, entry: entry},
			)
		}
	}
	return out
}

func parseLiteLLMSource(body []byte) []indexedPriceKV {
	root := decodeJSONObjectUseNumber(body)
	if root == nil {
		return nil
	}
	perMillion := decimal.FromInt(1_000_000)
	out := make([]indexedPriceKV, 0, len(root))
	for modelName, modelVal := range root {
		modelMap, ok := modelVal.(map[string]any)
		if !ok {
			continue
		}
		inputRaw, okIn := extractDecimalField(modelMap, "input_cost_per_token")
		outputRaw, okOut := extractDecimalField(modelMap, "output_cost_per_token")
		if !okIn || !okOut {
			continue
		}
		cacheReadRaw, _ := extractDecimalField(modelMap, "cache_read_input_token_cost")
		cacheWriteRaw, _ := extractDecimalField(modelMap, "cache_creation_input_token_cost")

		provider := ""
		if p, ok := modelMap["litellm_provider"].(string); ok {
			provider = strings.ToLower(strings.TrimSpace(p))
		}
		if provider == "" {
			if idx := strings.IndexByte(modelName, '/'); idx >= 0 {
				provider = strings.ToLower(modelName[:idx])
			}
		}

		input, err1 := decimal.Mul(inputRaw, perMillion)
		output, err2 := decimal.Mul(outputRaw, perMillion)
		if err1 != nil || err2 != nil {
			continue
		}
		cacheRead, _ := decimal.Mul(cacheReadRaw, perMillion)
		cacheWrite, _ := decimal.Mul(cacheWriteRaw, perMillion)

		key := strings.ToLower(modelName)
		out = append(out, indexedPriceKV{
			key: key,
			entry: PriceSourceEntry{
				Key:        key,
				Provider:   provider,
				Input:      input,
				Output:     output,
				CacheRead:  cacheRead,
				CacheWrite: cacheWrite,
			},
		})
	}
	return out
}

func extractDecimalField(m map[string]any, key string) (decimal.Decimal, bool) {
	v, exists := m[key]
	if !exists || v == nil {
		return decimal.Zero, false
	}
	switch x := v.(type) {
	case json.Number:
		d, err := decimal.Parse(x.String())
		return d, err == nil
	case string:
		d, err := decimal.Parse(x)
		return d, err == nil
	case float64:
		d, err := decimal.FromFloat64(x)
		return d, err == nil
	default:
		return decimal.Zero, false
	}
}
