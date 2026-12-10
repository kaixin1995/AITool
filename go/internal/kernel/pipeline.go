package kernel

import (
	"context"
	"log/slog"
	"sort"
	"sync/atomic"
	"time"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// CompiledPipeline 热路径只读快照：按 priority 排序的钩子链 + 各扩展点切片。
// 由 atomic.Pointer 持有；插件启停时整体重建并原子替换。
// 被禁用的插件根本不在快照中 —— 禁用即 0 分支、0 分配。
type CompiledPipeline struct {
	Generation     int64
	Hooks          []pluginsdk.ProxyLifecycleHook // 已按 priority 升序
	Filters        []pluginsdk.RouteCandidateFilter
	Scorers        []pluginsdk.RouteCandidateScorer
	Classifiers    []pluginsdk.FallbackErrorClassifier
	Transformers   []pluginsdk.ProtocolTransformer
	Rewriters      []pluginsdk.ChannelRequestRewriter
	Inbounds       []pluginsdk.InboundProtocolPlugin
	Tools          []pluginsdk.GatewayToolPlugin
	TelemetrySinks []pluginsdk.TelemetrySinkPlugin
	QuotaProviders []pluginsdk.SiteQuotaPlugin
	OAuthProviders []pluginsdk.OAuthProviderPlugin
	// ActiveIDs 参与构建本快照的插件 ID（控制面/测试观测用）。
	ActiveIDs []string
}

// TransformEdge (src,dst) 有序对。
type TransformEdge struct{ Src, Dst pluginsdk.ProtocolKind }

// TransformerIndex Transformers 的 (src,dst) 索引视图（快照构建时一次性生成）。
func (p *CompiledPipeline) TransformerIndex() map[TransformEdge]pluginsdk.ProtocolTransformer {
	m := make(map[TransformEdge]pluginsdk.ProtocolTransformer, len(p.Transformers))
	for _, t := range p.Transformers {
		for _, src := range allProtocols() {
			for _, dst := range allProtocols() {
				if src == dst {
					continue
				}
				if t.Supports(src, dst) {
					if _, dup := m[TransformEdge{src, dst}]; !dup {
						m[TransformEdge{src, dst}] = t
					}
				}
			}
		}
	}
	return m
}

func allProtocols() []pluginsdk.ProtocolKind {
	return []pluginsdk.ProtocolKind{
		pluginsdk.ProtocolOpenAI, pluginsdk.ProtocolAnthropic,
		pluginsdk.ProtocolResponses, pluginsdk.ProtocolGemini,
	}
}

// PipelineHolder atomic.Pointer 快照容器。
type PipelineHolder struct {
	ptr atomic.Pointer[CompiledPipeline]
}

func (h *PipelineHolder) Load() *CompiledPipeline   { return h.ptr.Load() }
func (h *PipelineHolder) Store(p *CompiledPipeline) { h.ptr.Store(p) }

// buildPipeline 从注册表收集全部 Active 插件的贡献构建新快照。
func (k *Kernel) buildPipeline() *CompiledPipeline {
	cp := &CompiledPipeline{}
	reg := k.registry
	reg.mu.RLock()
	defer reg.mu.RUnlock()

	hooks := make([]prioritizedHook, 0, 16)
	for _, id := range reg.order {
		e := reg.entries[id]
		if e.state != pluginsdk.StateActive || e.contributions == nil {
			continue
		}
		cp.ActiveIDs = append(cp.ActiveIDs, id)
		hooks = append(hooks, e.contributions.hooks...)
		cp.Filters = append(cp.Filters, e.contributions.filters...)
		cp.Scorers = append(cp.Scorers, e.contributions.scorers...)
		cp.Classifiers = append(cp.Classifiers, e.contributions.classifiers...)
		cp.Transformers = append(cp.Transformers, e.contributions.transformers...)
		cp.Rewriters = append(cp.Rewriters, e.contributions.rewriters...)
		cp.Tools = append(cp.Tools, e.contributions.tools...)
		cp.TelemetrySinks = append(cp.TelemetrySinks, e.contributions.telemetrySinks...)
		cp.QuotaProviders = append(cp.QuotaProviders, e.contributions.quotaProviders...)
		cp.OAuthProviders = append(cp.OAuthProviders, e.contributions.oauthProviders...)
	}
	sort.SliceStable(hooks, func(i, j int) bool { return hooks[i].priority < hooks[j].priority })
	cp.Hooks = make([]pluginsdk.ProxyLifecycleHook, len(hooks))
	for i, h := range hooks {
		cp.Hooks[i] = h.hook
	}
	cp.Generation = k.pipelineGen.Add(1)
	return cp
}

// rebuildPipelineAndRouter 构建并原子替换热路径快照与路由树。
func (k *Kernel) rebuildPipelineAndRouter() {
	k.pipeline.Store(k.buildPipeline())
	k.rebuildRouter()
}

// SafeCall 单插件隔离执行：recover + 超时包裹，非关键插件故障绝不拖垮调用方。
// 供热路径钩子、事件处理器与任务执行复用。
func SafeCall(ctx context.Context, logger *slog.Logger, name string, timeout time.Duration, fn func(ctx context.Context) error) error {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resCh := make(chan error, 1)
	go func() {
		var callErr error
		defer func() {
			if r := recover(); r != nil {
				callErr = fmtPanic(name, r)
				if logger != nil {
					logger.Error("kernel: 插件调用 panic", "component", name, "panic", r)
				}
			}
			resCh <- callErr
		}()
		callErr = fn(ctx)
	}()
	select {
	case err := <-resCh:
		return err
	case <-ctx.Done():
		if logger != nil {
			logger.Warn("kernel: 插件调用超时", "component", name, "timeout", timeout)
		}
		return ctx.Err()
	}
}

func fmtPanic(name string, r any) error {
	return &panicError{component: name, value: r}
}

type panicError struct {
	component string
	value     any
}

func (e *panicError) Error() string {
	return "plugin panic in " + e.component
}
