// Package kernel 实现 AI-Tool Go 微内核：插件注册与 DAG 生命周期、ServiceBus、
// EventBus、atomic.Pointer 热路径快照、后台任务调度与动态路由重建。
// 内核严禁出现任何具体协议/厂商/业务逻辑。
package kernel

import (
	"fmt"
	"sync"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// contributions 单插件向内核登记的全部贡献（禁用/停用时整体摘除）。
type contributions struct {
	hooks          []prioritizedHook
	filters        []pluginsdk.RouteCandidateFilter
	scorers        []pluginsdk.RouteCandidateScorer
	classifiers    []pluginsdk.FallbackErrorClassifier
	transformers   []pluginsdk.ProtocolTransformer
	rewriters      []pluginsdk.ChannelRequestRewriter
	inboundMounts  []pluginsdk.RouteMount
	adminMounts    []pluginsdk.RouteMount
	tools          []pluginsdk.GatewayToolPlugin
	telemetrySinks []pluginsdk.TelemetrySinkPlugin
	quotaProviders []pluginsdk.SiteQuotaPlugin
	oauthProviders []pluginsdk.OAuthProviderPlugin
	storage        pluginsdk.StorageBackend
	vault          pluginsdk.SecretVault
	services       []serviceReg
	eventSubs      []*eventSubscription
	jobs           []string
}

func (c *contributions) empty() bool {
	return len(c.hooks) == 0 && len(c.filters) == 0 && len(c.scorers) == 0 &&
		len(c.classifiers) == 0 && len(c.transformers) == 0 && len(c.rewriters) == 0 &&
		len(c.inboundMounts) == 0 && len(c.adminMounts) == 0 && len(c.tools) == 0 &&
		len(c.telemetrySinks) == 0 && len(c.quotaProviders) == 0 && len(c.oauthProviders) == 0 &&
		c.storage == nil && c.vault == nil && len(c.services) == 0 && len(c.eventSubs) == 0
}

type serviceReg struct {
	name string
	svc  any
}

type prioritizedHook struct {
	priority int
	hook     pluginsdk.ProxyLifecycleHook
}

type eventSubscription struct {
	topics  []string
	handler pluginsdk.EventHandler
	unsubs  []func()
}

// pluginEntry 注册表条目。
type pluginEntry struct {
	plugin        pluginsdk.Plugin
	manifest      pluginsdk.PluginManifest
	state         pluginsdk.PluginState
	config        []byte
	lastError     string
	contributions *contributions
	runtime       *pluginRuntime
}

// Registry 插件注册表（内核单实例）。
type Registry struct {
	mu      sync.RWMutex
	entries map[string]*pluginEntry
	order   []string // 注册顺序（快照构建的确定性基础）
}

func newRegistry() *Registry {
	return &Registry{entries: make(map[string]*pluginEntry)}
}

// Add 发现并登记插件（ID 唯一性校验）。
func (r *Registry) add(p pluginsdk.Plugin) error {
	m := p.Manifest()
	if m.ID == "" {
		return fmt.Errorf("kernel: 插件缺少 ID")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.entries[m.ID]; dup {
		return fmt.Errorf("kernel: 插件 ID 重复注册: %s", m.ID)
	}
	r.entries[m.ID] = &pluginEntry{plugin: p, manifest: m, state: pluginsdk.StateDiscovered}
	r.order = append(r.order, m.ID)
	return nil
}

func (r *Registry) get(id string) (*pluginEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[id]
	return e, ok
}

func (r *Registry) setState(id string, st pluginsdk.PluginState, lastErr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[id]; ok {
		e.state = st
		e.lastError = lastErr
	}
}

func (r *Registry) setStateAndConfig(id string, st pluginsdk.PluginState, lastErr string, cfg []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[id]; ok {
		e.state = st
		e.lastError = lastErr
		if cfg != nil {
			e.config = append([]byte(nil), cfg...)
		}
	}
}

// list 按 order 返回全部条目快照（锁内拷贝指针，条目字段读由调用方持锁与否自行斟酌——
// 为简化并发模型，条目元数据只在 add/setState 时写入，读侧无竞争字段仅 state 需原子可见，
// 这里统一走 mu 保证）。
func (r *Registry) list() []*pluginEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*pluginEntry, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.entries[id])
	}
	return out
}

func (r *Registry) ids() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

// setStateInPlace 供 Activate/Deactivate 已持写锁路径复用。
func (r *Registry) setStateInPlace(id string, st pluginsdk.PluginState, lastErr string) {
	if e, ok := r.entries[id]; ok {
		e.state = st
		e.lastError = lastErr
	}
}

func (r *Registry) remove(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, id)
	kept := r.order[:0]
	for _, x := range r.order {
		if x != id {
			kept = append(kept, x)
		}
	}
	r.order = kept
}
