package codex

// Codex 模型目录（对齐 .NET AITool.Infrastructure/Codex/CodexModelCatalog.cs）。
// 分层列表数据源自 CPA models.json 的 codex-free/-team/-plus/-pro 键。
// 进程内可刷新：内置静态分层仅作启动兜底；按需从 CPA 同源远端拉取最新分层，
// 校验通过后原子替换内存快照，失败保留现状。无后台服务（「拉取模型」入口触发）。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// RemoteCatalogURLs 远端目录来源（CPA model_updater.go 同源，双 URL 回退）。
var RemoteCatalogURLs = []string{
	"https://models.router-for.me/models.json",
	"https://raw.githubusercontent.com/router-for-me/models/refs/heads/main/models.json",
}

// Builtins builtin 图片模型（CPA WithCodexBuiltins 注入逻辑）。
var Builtins = []string{"gpt-image-1.5", "gpt-image-2"}

// CatalogSnapshot 不可变分层快照；刷新时整体替换。
type CatalogSnapshot struct {
	Free []string
	Team []string
	Plus []string
	Pro  []string
}

// initialSnapshot 内置静态分层（快照自 CPA models.json，2026-12 校对）。
var initialSnapshot = CatalogSnapshot{
	Free: []string{"gpt-6-chat-thinking", "gpt-6-luna", "gpt-5.6-terra", "gpt-5.6-luna", "codex-auto-review"},
	Team: []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-astra", "gpt-6-sol", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-luna", "gpt-6-chat-thinking", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "codex-auto-review"},
	Plus: []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-astra", "gpt-6-sol", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-luna", "gpt-6-chat-thinking", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "codex-auto-review"},
	Pro:  []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-astra", "gpt-6-sol", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-luna", "gpt-6-chat-thinking", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "codex-auto-review"},
}

// CatalogRefreshResult 刷新结果。
type CatalogRefreshResult struct {
	Success bool
	Changed bool
	Source  string
	Error   string
}

// ModelCatalog 模型目录。状态由 catalogState 承载：生产用进程级共享实例，
// 测试可注入独立实例实现状态隔离。
type ModelCatalog struct {
	HTTP  *http.Client
	state *catalogState
	// RemoteURLs 远端来源（生产为 RemoteCatalogURLs；测试可替换）。
	RemoteURLs []string
	// Logf 日志钩子（可空）。
	Logf func(format string, args ...any)
}

// catalogState 目录状态容器。读侧取快照局部引用无锁；刷新整体替换。
type catalogState struct {
	mu        sync.RWMutex
	snapshot  CatalogSnapshot
	planCache map[string][]string
}

// sharedState 进程级共享状态（对齐 .NET SharedState）。
var sharedState = newCatalogState()

func newCatalogState() *catalogState {
	// 初始快照 = 内置静态分层（启动兜底；对齐 .NET `_snapshot = InitialSnapshot`）。
	// 各层切片共享只读：任何变更都走整体替换，不原地修改。
	return &catalogState{snapshot: initialSnapshot, planCache: map[string][]string{}}
}

// NewModelCatalog 创建使用进程级共享状态的目录。
func NewModelCatalog(httpClient *http.Client) *ModelCatalog {
	return NewModelCatalogWithState(httpClient, sharedState)
}

// NewModelCatalogWithState 创建使用独立状态的目录（测试隔离）。
func NewModelCatalogWithState(httpClient *http.Client, state *catalogState) *ModelCatalog {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if state == nil {
		state = newCatalogState()
	}
	return &ModelCatalog{HTTP: httpClient, state: state, RemoteURLs: RemoteCatalogURLs}
}

// GetModelsForPlan 按 plan（free/plus/team/pro）返回对应分层的模型名列表 + builtin 图片模型
// （去重保序）；未知/空返回 pro 分层（对应 CPA default）。返回副本，调用方可修改。
func (c *ModelCatalog) GetModelsForPlan(planType string) []string {
	key := strings.ToLower(planType)
	c.state.mu.RLock()
	cached, ok := c.state.planCache[key]
	snapshot := c.state.snapshot
	c.state.mu.RUnlock()
	if ok {
		return append([]string(nil), cached...)
	}
	models := computeModels(key, snapshot)
	c.state.mu.Lock()
	// 双检：并发下以先写入者为准（读侧每次调用取当前引用，无锁竞争）。
	if existing, ok := c.state.planCache[key]; ok {
		cached = existing
	} else {
		c.state.planCache[key] = models
		cached = models
	}
	c.state.mu.Unlock()
	return append([]string(nil), cached...)
}

// computeModels 分层选择规则照搬 CPA sdk/cliproxy/service.go。
func computeModels(key string, snapshot CatalogSnapshot) []string {
	var tier []string
	switch key {
	case "pro":
		tier = snapshot.Pro
	case "plus":
		tier = snapshot.Plus
	case "team", "business", "go":
		tier = snapshot.Team
	case "free":
		tier = snapshot.Free
	default:
		tier = snapshot.Pro // 未知/空 default = pro
	}
	// tier + builtins，去重保序（对齐 LINQ Concat(...).Distinct()）。
	seen := map[string]bool{}
	out := make([]string, 0, len(tier)+len(Builtins))
	for _, id := range append(append([]string(nil), tier...), Builtins...) {
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// TryRefreshFromRemote 从远端拉取最新分层目录，通过校验后原子替换内存目录。
// 任何失败保留现状并返回 Success=false（Error 说明原因）。
func (c *ModelCatalog) TryRefreshFromRemote(ctx context.Context) CatalogRefreshResult {
	urls := c.RemoteURLs
	if len(urls) == 0 {
		urls = RemoteCatalogURLs
	}
	for _, url := range urls {
		parsed, err := c.fetchAndParse(ctx, url)
		if err != nil {
			if ctx.Err() != nil {
				// 调用方主动取消才上抛（按 ctx 错误返回，不换下一个来源）。
				return CatalogRefreshResult{Error: ctx.Err().Error()}
			}
			// 该来源失败：换下一个 URL。
			continue
		}
		c.state.mu.RLock()
		current := c.state.snapshot
		c.state.mu.RUnlock()
		changed := !tiersEqual(parsed.Free, current.Free) || !tiersEqual(parsed.Team, current.Team) ||
			!tiersEqual(parsed.Plus, current.Plus) || !tiersEqual(parsed.Pro, current.Pro)
		if changed {
			c.state.mu.Lock()
			c.state.snapshot = *parsed
			// 换新字典使旧的按 plan 缓存整体失效。
			c.state.planCache = map[string][]string{}
			c.state.mu.Unlock()
		}
		if c.Logf != nil {
			if changed {
				c.Logf("Codex model catalog refreshed from %s: free=%s, team=%s, plus=%s, pro=%s",
					url, strings.Join(parsed.Free, ","), strings.Join(parsed.Team, ","),
					strings.Join(parsed.Plus, ","), strings.Join(parsed.Pro, ","))
			} else {
				c.Logf("Codex model catalog refreshed from %s, no changes detected", url)
			}
		}
		return CatalogRefreshResult{Success: true, Changed: changed, Source: url}
	}
	return CatalogRefreshResult{
		Error: "远端模型目录拉取失败（所有来源均不可达或数据无效），沿用本地目录",
	}
}

// fetchAndParse 拉取并解析单个来源；数据无效返回 error（调用方换下一来源）。
func (c *ModelCatalog) fetchAndParse(ctx context.Context, url string) (*CatalogSnapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("codex catalog: %s returned %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	root, err := decodeRoot(string(body))
	if err != nil || root == nil {
		return nil, fmt.Errorf("codex catalog: invalid json from %s", url)
	}
	snapshot := &CatalogSnapshot{
		Free: parseTier(root, "codex-free"),
		Team: parseTier(root, "codex-team"),
		Plus: parseTier(root, "codex-plus"),
		Pro:  parseTier(root, "codex-pro"),
	}
	// 校验（照 CPA validateModelsCatalog 的关键约束）：四层非空、层内无重复、
	// 且至少一层含 gpt-<数字> 系模型（证明是 Codex 客户端目录而非损坏数据）。
	// 不能用具体模型名当锚点：上游目录会进入新代际并移除旧模型。
	if len(snapshot.Free) == 0 || len(snapshot.Team) == 0 || len(snapshot.Plus) == 0 || len(snapshot.Pro) == 0 {
		return nil, fmt.Errorf("codex catalog: %s has empty tier, rejected", url)
	}
	for _, tier := range [][]string{snapshot.Free, snapshot.Team, snapshot.Plus, snapshot.Pro} {
		if hasDuplicatesCaseSensitive(tier) {
			return nil, fmt.Errorf("codex catalog: %s contains duplicate ids, rejected", url)
		}
	}
	if !anyCodexGenerationModel(snapshot) {
		return nil, fmt.Errorf("codex catalog: %s contains no gpt-<digit> generation model, rejected", url)
	}
	return snapshot, nil
}

func parseTier(root map[string]any, section string) []string {
	raw, has := root[section]
	if !has {
		return []string{}
	}
	arr, ok := raw.([]any)
	if !ok {
		return []string{}
	}
	ids := []string{}
	for _, item := range arr {
		var id string
		switch v := item.(type) {
		case map[string]any:
			if s, ok := v["id"].(string); ok {
				id = s
			}
		case string:
			id = v
		}
		if strings.TrimSpace(id) != "" {
			ids = append(ids, strings.TrimSpace(id))
		}
	}
	return ids
}

func tiersEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// isCodexGenerationModel 代际无关的目录锚点：id 形如 gpt-<数字>…。
// gpt-image-* 不算——图片模型是 builtin，不构成「这是 Codex 客户端分层」的证据。
func isCodexGenerationModel(id string) bool {
	return len(id) > 4 && strings.HasPrefix(strings.ToLower(id), "gpt-") && id[4] >= '0' && id[4] <= '9'
}

func anyCodexGenerationModel(snapshot *CatalogSnapshot) bool {
	for _, tier := range [][]string{snapshot.Free, snapshot.Team, snapshot.Plus, snapshot.Pro} {
		for _, id := range tier {
			if isCodexGenerationModel(id) {
				return true
			}
		}
	}
	return false
}

func hasDuplicatesCaseSensitive(items []string) bool {
	seen := make(map[string]bool, len(items))
	for _, id := range items {
		if seen[id] {
			return true
		}
		seen[id] = true
	}
	return false
}
