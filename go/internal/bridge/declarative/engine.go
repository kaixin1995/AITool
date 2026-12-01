// Package declarative 实现 Tier 2 声明式热加载插件引擎（G9.3）：
// 扫描 plugins/*/plugin.toml，免编译支持 5 类扩展（客户端请求头预设、兼容字段改写、
// 站点余额查询规则、模型厂商正则目录、HTTP/MCP 自定义工具），支持 POST /api/admin/plugins/reload 热重载。
package declarative

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

// Manifest 单份 plugin.toml 的声明式结构。
type Manifest struct {
	ID             string            `toml:"id" json:"id"`
	Name           string            `toml:"name" json:"name"`
	Version        string            `toml:"version" json:"version"`
	Description    string            `toml:"description" json:"description"`
	Enabled        *bool             `toml:"enabled" json:"enabled"`
	HeaderProfiles []HeaderPreset    `toml:"header_profiles" json:"headerProfiles,omitempty"`
	CompatRules    []CompatRuleSet   `toml:"compat_rules" json:"compatRules,omitempty"`
	SiteQuotaRules []SiteQuotaRule   `toml:"site_quota_rules" json:"siteQuotaRules,omitempty"`
	VendorPatterns []VendorPattern   `toml:"vendor_patterns" json:"vendorPatterns,omitempty"`
	Tools          []DeclaredTool    `toml:"tools" json:"tools,omitempty"`
}

type HeaderPreset struct {
	Key         string            `toml:"key" json:"key"`
	Name        string            `toml:"name" json:"name"`
	Description string            `toml:"description" json:"description"`
	Headers     map[string]string `toml:"headers" json:"headers"`
}

type CompatRuleSpec struct {
	Op     string `toml:"op" json:"op"`
	Target string `toml:"target" json:"target"`
	From   string `toml:"from" json:"from"`
	To     string `toml:"to" json:"to"`
	Key    string `toml:"key" json:"key"`
	Value  string `toml:"value" json:"value"`
	Scope  string `toml:"scope" json:"scope"`
}

type CompatRuleSet struct {
	ModelPattern string           `toml:"model_pattern" json:"modelPattern"`
	Rules        []CompatRuleSpec `toml:"rules" json:"rules"`
	compiled     *regexp.Regexp
}

type SiteQuotaRule struct {
	Key        string            `toml:"key" json:"key"`
	Label      string            `toml:"label" json:"label"`
	MatchHost  string            `toml:"match_host" json:"matchHost"`
	URL        string            `toml:"url" json:"url"`
	Method     string            `toml:"method" json:"method"`
	Expression string            `toml:"expression" json:"expression"`
	Currency   string            `toml:"currency" json:"currency"`
	Headers    map[string]string `toml:"headers" json:"headers,omitempty"`
}

type VendorPattern struct {
	Vendor      string `toml:"vendor" json:"vendor"`
	DisplayName string `toml:"display_name" json:"displayName"`
	Icon        string `toml:"icon" json:"icon"`
	Regex       string `toml:"regex" json:"regex"`
	compiled    *regexp.Regexp
}

type DeclaredTool struct {
	Name        string `toml:"name" json:"name"`
	Description string `toml:"description" json:"description"`
	URL         string `toml:"url" json:"url"`
	Method      string `toml:"method" json:"method"`
	InputSchema string `toml:"input_schema" json:"inputSchema"`
}

// Snapshot 编译后的全量声明式规则不可变快照。
type Snapshot struct {
	Packs      []PackState
	Errors     map[string]string // file path -> parse/validation error
	DigestHex  string
}

type PackState struct {
	SourcePath string
	Manifest   Manifest
}

// RegistrarHost 允许声明式引擎向微内核动态同步插件（注册/激活/卸载）。
type RegistrarHost interface {
	RegisterDynamic(p pluginsdk.Plugin) error
	UnregisterDynamic(id string) error
	Activate(ctx context.Context, id string) error
}

// Engine Tier 2 plugin.toml 热加载引擎。
type Engine struct {
	mu       sync.RWMutex
	dir      string
	host     RegistrarHost
	client   *http.Client
	logger   *slog.Logger
	snap     *Snapshot
	mounted  map[string]struct{} // 已动态注册到 Kernel 的 plugin ID
}

func NewEngine(dir string, host RegistrarHost, client *http.Client, logger *slog.Logger) *Engine {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		dir:     dir,
		host:    host,
		client:  client,
		logger:  logger,
		snap:    &Snapshot{Errors: map[string]string{}},
		mounted: map[string]struct{}{},
	}
}

func (e *Engine) SetHost(host RegistrarHost) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.host = host
}

func (e *Engine) Snapshot() *Snapshot {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.snap
}

// Reload 扫描 <dir>/*/plugin.toml 并原子替换规则快照与动态内核插件。
func (e *Engine) Reload(ctx context.Context) (*Snapshot, error) {
	newSnap := e.scanDisk()

	e.mu.Lock()
	oldMounted := make(map[string]struct{}, len(e.mounted))
	for k := range e.mounted {
		oldMounted[k] = struct{}{}
	}
	e.snap = newSnap
	e.mu.Unlock()

	if e.host == nil {
		return newSnap, nil
	}

	nextIDs := make(map[string]struct{}, len(newSnap.Packs))
	for _, pack := range newSnap.Packs {
		nextIDs[pack.Manifest.ID] = struct{}{}
	}

	// 卸载已从磁盘删除的插件
	for id := range oldMounted {
		if _, keep := nextIDs[id]; !keep {
			_ = e.host.UnregisterDynamic(id)
		}
	}

	// 注册/更新当前插件
	newMounted := make(map[string]struct{}, len(newSnap.Packs))
	for _, pack := range newSnap.Packs {
		_ = e.host.UnregisterDynamic(pack.Manifest.ID)
		plug := newDeclarativePlugin(pack, e.client)
		if err := e.host.RegisterDynamic(plug); err != nil {
			newSnap.Errors[pack.SourcePath] = err.Error()
			continue
		}
		newMounted[pack.Manifest.ID] = struct{}{}
		enabled := true
		if pack.Manifest.Enabled != nil {
			enabled = *pack.Manifest.Enabled
		}
		if enabled {
			if err := e.host.Activate(ctx, pack.Manifest.ID); err != nil {
				newSnap.Errors[pack.SourcePath] = err.Error()
			}
		}
	}

	e.mu.Lock()
	e.mounted = newMounted
	e.mu.Unlock()
	return newSnap, nil
}

func (e *Engine) scanDisk() *Snapshot {
	snap := &Snapshot{Errors: map[string]string{}}
	if strings.TrimSpace(e.dir) == "" {
		return snap
	}
	entries, err := os.ReadDir(e.dir)
	if err != nil {
		return snap
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	hasher := sha256.New()

	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		tomlPath := filepath.Join(e.dir, ent.Name(), "plugin.toml")
		raw, rerr := os.ReadFile(tomlPath)
		if rerr != nil {
			if !os.IsNotExist(rerr) {
				snap.Errors[tomlPath] = rerr.Error()
			}
			continue
		}
		var mf Manifest
		if uerr := toml.Unmarshal(raw, &mf); uerr != nil {
			snap.Errors[tomlPath] = fmt.Sprintf("plugin.toml 解析失败: %v", uerr)
			continue
		}
		if err := validateManifest(&mf, ent.Name()); err != nil {
			snap.Errors[tomlPath] = err.Error()
			continue
		}
		_, _ = hasher.Write([]byte(tomlPath))
		_, _ = hasher.Write(raw)
		snap.Packs = append(snap.Packs, PackState{SourcePath: tomlPath, Manifest: mf})
	}
	snap.DigestHex = hex.EncodeToString(hasher.Sum(nil))
	return snap
}

func validateManifest(mf *Manifest, folder string) error {
	if strings.TrimSpace(mf.ID) == "" {
		mf.ID = "declarative." + folder
	}
	if strings.TrimSpace(mf.Name) == "" {
		mf.Name = mf.ID
	}
	if strings.TrimSpace(mf.Version) == "" {
		mf.Version = "1.0.0"
	}
	for i := range mf.CompatRules {
		if p := strings.TrimSpace(mf.CompatRules[i].ModelPattern); p != "" {
			re, err := regexp.Compile(p)
			if err != nil {
				return fmt.Errorf("compat_rules[%d] model_pattern 无效: %w", i, err)
			}
			mf.CompatRules[i].compiled = re
		}
	}
	for i := range mf.VendorPatterns {
		if p := strings.TrimSpace(mf.VendorPatterns[i].Regex); p != "" {
			re, err := regexp.Compile(p)
			if err != nil {
				return fmt.Errorf("vendor_patterns[%d] regex 无效: %w", i, err)
			}
			mf.VendorPatterns[i].compiled = re
		}
	}
	for i, tool := range mf.Tools {
		if strings.TrimSpace(tool.Name) == "" {
			return fmt.Errorf("tools[%d] name 不能为空", i)
		}
		if _, err := url.ParseRequestURI(tool.URL); err != nil {
			return fmt.Errorf("tools[%d] url 无效: %w", i, err)
		}
	}
	return nil
}

// RawHeaderPreset 返回声明式插件包中的原始请求头预设映射（供适配器在热路径再做动态占位符求值）。
func (e *Engine) RawHeaderPreset(presetKey string) (map[string]string, bool) {
	snap := e.Snapshot()
	if snap == nil {
		return nil, false
	}
	for _, pack := range snap.Packs {
		if !isPackEnabled(pack.Manifest) {
			continue
		}
		for _, hp := range pack.Manifest.HeaderProfiles {
			if strings.EqualFold(hp.Key, presetKey) {
				out := make(map[string]string, len(hp.Headers))
				for k, v := range hp.Headers {
					out[k] = v
				}
				return out, true
			}
		}
	}
	return nil, false
}

// ResolveHeaderPreset 按 key 查询声明式请求头预设并展开占位符。
func (e *Engine) ResolveHeaderPreset(presetKey, modelName, projectID string) (map[string]string, bool) {
	snap := e.Snapshot()
	if snap == nil {
		return nil, false
	}
	for _, pack := range snap.Packs {
		if !isPackEnabled(pack.Manifest) {
			continue
		}
		for _, hp := range pack.Manifest.HeaderProfiles {
			if strings.EqualFold(hp.Key, presetKey) {
				out := make(map[string]string, len(hp.Headers))
				for k, v := range hp.Headers {
					ev := clientemulation.EvaluatePlaceholders(v, modelName, projectID)
					if ev != "" {
						out[k] = ev
					}
				}
				return out, true
			}
		}
	}
	return nil, false
}

// CompatRulesForModel 按模型名收集声明式兼容改写规则。
func (e *Engine) CompatRulesForModel(modelName string) []protocore.CompatibilityRule {
	snap := e.Snapshot()
	if snap == nil {
		return nil
	}
	var out []protocore.CompatibilityRule
	for _, pack := range snap.Packs {
		if !isPackEnabled(pack.Manifest) {
			continue
		}
		for _, rs := range pack.Manifest.CompatRules {
			if rs.compiled == nil || rs.compiled.MatchString(modelName) {
				for _, r := range rs.Rules {
					out = append(out, protocore.CompatibilityRule{
						Op: r.Op, Target: r.Target, From: r.From, To: r.To, Key: r.Key, Value: r.Value, Scope: r.Scope,
					})
				}
			}
		}
	}
	return out
}

// MatchVendor 按模型名匹配声明式模型厂商目录条目。
func (e *Engine) MatchVendor(modelName string) (VendorPattern, bool) {
	snap := e.Snapshot()
	if snap == nil {
		return VendorPattern{}, false
	}
	for _, pack := range snap.Packs {
		if !isPackEnabled(pack.Manifest) {
			continue
		}
		for _, vp := range pack.Manifest.VendorPatterns {
			if vp.compiled != nil && vp.compiled.MatchString(modelName) {
				return vp, true
			}
		}
	}
	return VendorPattern{}, false
}

// SiteQuotaRules 返回全部活跃声明式站点额度查询规则。
func (e *Engine) SiteQuotaRules() []SiteQuotaRule {
	snap := e.Snapshot()
	if snap == nil {
		return nil
	}
	var out []SiteQuotaRule
	for _, pack := range snap.Packs {
		if !isPackEnabled(pack.Manifest) {
			continue
		}
		out = append(out, pack.Manifest.SiteQuotaRules...)
	}
	return out
}

func isPackEnabled(mf Manifest) bool {
	return mf.Enabled == nil || *mf.Enabled
}

// declarativePlugin 把一个 plugin.toml 包装为标准微内核 Plugin（携带其全部 DeclaredTool）。
type declarativePlugin struct {
	pack   PackState
	client *http.Client
	tools  []*declaredToolAdapter
}

func newDeclarativePlugin(pack PackState, client *http.Client) *declarativePlugin {
	dp := &declarativePlugin{pack: pack, client: client}
	for _, t := range pack.Manifest.Tools {
		dp.tools = append(dp.tools, &declaredToolAdapter{pack: pack.Manifest, spec: t, client: client})
	}
	return dp
}

func (p *declarativePlugin) Manifest() pluginsdk.PluginManifest {
	def := true
	if p.pack.Manifest.Enabled != nil {
		def = *p.pack.Manifest.Enabled
	}
	return pluginsdk.PluginManifest{
		ID:             p.pack.Manifest.ID,
		Name:           p.pack.Manifest.Name,
		Version:        p.pack.Manifest.Version,
		Category:       pluginsdk.CategoryGateway,
		Source:         "declarative",
		Capabilities:   []pluginsdk.Capability{pluginsdk.CapNetworkOutbound},
		DefaultEnabled: def,
		Description:    "[TOML 声明式插件] " + p.pack.Manifest.Description,
	}
}

func (p *declarativePlugin) Register(reg pluginsdk.Registrar) error {
	for _, t := range p.tools {
		reg.AddGatewayTool(t)
	}
	return nil
}

func (p *declarativePlugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *declarativePlugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *declarativePlugin) Stop(context.Context) error                     { return nil }

type declaredToolAdapter struct {
	pack   Manifest
	spec   DeclaredTool
	client *http.Client
}

func (t *declaredToolAdapter) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{ID: t.pack.ID + "." + t.spec.Name, Name: t.spec.Name, Version: t.pack.Version, Category: pluginsdk.CategoryGateway}
}
func (t *declaredToolAdapter) Register(pluginsdk.Registrar) error              { return nil }
func (t *declaredToolAdapter) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (t *declaredToolAdapter) Reload(context.Context, json.RawMessage) error  { return nil }
func (t *declaredToolAdapter) Stop(context.Context) error                     { return nil }
func (t *declaredToolAdapter) ToolName() string                               { return t.spec.Name }
func (t *declaredToolAdapter) Description() string                            { return t.spec.Description }
func (t *declaredToolAdapter) InputSchema() []byte {
	if strings.TrimSpace(t.spec.InputSchema) == "" {
		return []byte(`{"type":"object"}`)
	}
	return []byte(t.spec.InputSchema)
}

func (t *declaredToolAdapter) Execute(ctx context.Context, _ pluginsdk.Runtime, rawArgs json.RawMessage) (pluginsdk.ToolResult, error) {
	var args map[string]any
	_ = json.Unmarshal(rawArgs, &args)
	targetURL := t.spec.URL
	for k, v := range args {
		targetURL = strings.ReplaceAll(targetURL, "{"+k+"}", url.QueryEscape(fmt.Sprint(v)))
	}
	method := strings.ToUpper(strings.TrimSpace(t.spec.Method))
	if method == "" {
		method = http.MethodGet
	}
	var bodyReader io.Reader
	if method == http.MethodPost || method == http.MethodPut {
		bodyReader = strings.NewReader(string(rawArgs))
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return pluginsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	if bodyReader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return pluginsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return pluginsdk.ToolResult{Content: err.Error(), IsError: true}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return pluginsdk.ToolResult{Content: string(b), IsError: true}, errors.New(resp.Status)
	}
	return pluginsdk.ToolResult{Content: string(b)}, nil
}
