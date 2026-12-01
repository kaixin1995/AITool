package proxywiring

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/bridge/declarative"
	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	"github.com/kaixin1995/AITool/go/plugins/devtools/headers"
	"github.com/kaixin1995/AITool/go/plugins/devtools/trace"
	"github.com/kaixin1995/AITool/go/plugins/gateway/enhancements"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/sitequota"
)

// TraceConcurrencyAdapter 将 ConcurrencyLimiter 适配为 trace.ConcurrencyReader。
type TraceConcurrencyAdapter struct {
	Limiter *coreproxy.ConcurrencyLimiter
}

func (a *TraceConcurrencyAdapter) ListRecent() []trace.ConcurrencyEntry {
	if a == nil || a.Limiter == nil {
		return nil
	}
	active := a.Limiter.ListActive()
	out := make([]trace.ConcurrencyEntry, 0, len(active))
	for _, it := range active {
		siteID, modelName := "", ""
		parts := strings.SplitN(it.Key, "|", 3)
		if len(parts) >= 1 {
			siteID = parts[0]
		}
		if len(parts) == 3 {
			modelName = parts[2]
		}
		out = append(out, trace.ConcurrencyEntry{
			SiteID:         siteID,
			ConcurrencyKey: it.Key,
			ModelName:      modelName,
			ActiveCount:    it.ActiveCount,
			Max:            it.Max,
			QueueCount:     it.QueueCount,
		})
	}
	return out
}

// TraceCircuitAdapter 将 CircuitStore 适配为 trace.CircuitManager。
type TraceCircuitAdapter struct {
	Store *coreproxy.CircuitStore
}

func (a *TraceCircuitAdapter) ListStates() []trace.CircuitStateView {
	if a == nil || a.Store == nil {
		return nil
	}
	snaps := a.Store.Snapshot()
	out := make([]trace.CircuitStateView, 0, len(snaps))
	for _, s := range snaps {
		var blockedUntil = s.BlockedUntil
		var untilPtr = &blockedUntil
		if !s.Blocked {
			untilPtr = nil
		}
		siteName, siteModel := "", ""
		if s.Meta != nil {
			siteName = s.Meta.SiteName
			siteModel = s.Meta.SiteModel
		}
		out = append(out, trace.CircuitStateView{
			KeyBytes:     s.Key,
			CircuitKey:   hex.EncodeToString(s.Key[:]),
			IsBlocked:    s.Blocked,
			BlockedUntil: untilPtr,
			SiteName:     siteName,
			SiteModel:    siteModel,
		})
	}
	return out
}

func (a *TraceCircuitAdapter) ResetByKey(key [16]byte) bool {
	if a == nil || a.Store == nil {
		return false
	}
	wasBlocked := a.Store.IsBlocked(key)
	a.Store.Reset(key)
	return wasBlocked
}

func (a *TraceCircuitAdapter) ResetAll() int {
	if a == nil || a.Store == nil {
		return 0
	}
	snaps := a.Store.Snapshot()
	a.Store.ResetAll()
	return len(snaps)
}

// DiagnosticsExecutorAdapter 将 inbound.Plugin 适配为 diagnostics.TargetExecutor。
type DiagnosticsExecutorAdapter struct {
	Inbound *inbound.Plugin
}

func (a *DiagnosticsExecutorAdapter) Forward(ctx context.Context, clientProto, actualProto string, target *metadata.RouteTarget, rawBody []byte, timeoutSec int) (bool, int, []byte, int64, string) {
	if a == nil || a.Inbound == nil || target == nil {
		return false, http.StatusServiceUnavailable, nil, 0, "inbound executor unavailable"
	}
	res := a.Inbound.ForwardTarget(ctx, inbound.TargetExecInput{
		ClientProtocol: clientProto,
		ActualProtocol: actualProto,
		Candidate:      target,
		RawBody:        rawBody,
		TimeoutSeconds: timeoutSec,
		EgressPurpose:  "proxy",
	})
	if res.Forward == nil {
		return false, http.StatusBadGateway, nil, 0, "empty forward result"
	}
	body := res.AdaptedBody
	if len(body) == 0 {
		body = res.Forward.Body
	}
	return res.Forward.Success, res.Forward.StatusCode, body, res.Forward.TotalDurationMs, res.Forward.ErrorMessage
}

// NewHeadersAiCompleter 返回调用系统已启用 AI 模型完成轻量文本补全的函数。
func NewHeadersAiCompleter(cache *metadata.Cache, inPlugin *inbound.Plugin) headers.AiCompleter {
	return func(ctx context.Context, prompt string) (string, error) {
		if cache == nil || inPlugin == nil {
			return "", errors.New("ai assistant unavailable")
		}
		targets, err := cache.GetChatTargets(ctx, "")
		if err != nil || len(targets) == 0 {
			return "", errors.New("no enabled chat model configured")
		}
		var lastErr string
		for _, opt := range targets {
			if opt.Target == nil {
				continue
			}
			reqJSON, _ := json.Marshal(map[string]any{
				"model":       opt.Target.SiteModelName,
				"stream":      false,
				"temperature": 0,
				"messages": []map[string]any{
					{"role": "user", "content": prompt},
				},
			})
			res := inPlugin.ForwardTarget(ctx, inbound.TargetExecInput{
				ClientProtocol: "OpenAI",
				ActualProtocol: opt.Target.ProtocolType,
				Candidate:      opt.Target,
				RawBody:        reqJSON,
				TimeoutSeconds: 45,
				EgressPurpose:  "proxy",
			})
			if res.Forward != nil && res.Forward.Success {
				if txt := extractAssistantText(res.AdaptedBody); txt != "" {
					return txt, nil
				}
				if txt := extractAssistantText(res.Forward.Body); txt != "" {
					return txt, nil
				}
			}
			if res.Forward != nil && res.Forward.ErrorMessage != "" {
				lastErr = res.Forward.ErrorMessage
			}
		}
		if lastErr == "" {
			lastErr = "ai completion failed"
		}
		return "", errors.New(lastErr)
	}
}

func extractAssistantText(raw []byte) string {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return ""
	}
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if msg, ok := c0["message"].(map[string]any); ok {
				if txt, ok := msg["content"].(string); ok {
					return txt
				}
			}
		}
	}
	if txt, ok := obj["output_text"].(string); ok && txt != "" {
		return txt
	}
	if content, ok := obj["content"].([]any); ok {
		var sb strings.Builder
		for _, it := range content {
			if m, ok := it.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok {
					sb.WriteString(txt)
				}
			}
		}
		return sb.String()
	}
	return ""
}

// NewHeadersResolver 返回合并内置预设、自定义请求头及声明式 TOML 预设的求值器。
func NewHeadersResolver(decl *declarative.Engine) headers.HeaderResolver {
	return func(preset string, extra map[string]string, modelName, projectID string, isAntigravity bool) map[string]string {
		mergedExtra := make(map[string]string, len(extra))
		if decl != nil && strings.TrimSpace(preset) != "" {
			if dh, ok := decl.RawHeaderPreset(preset); ok {
				for k, v := range dh {
					mergedExtra[k] = clientemulation.EvaluatePlaceholders(v, modelName, projectID)
				}
			}
		}
		for k, v := range extra {
			mergedExtra[k] = v
		}
		hdr, err := coreproxy.ResolveHeaders(preset, mergedExtra, modelName, projectID, isAntigravity)
		if err != nil {
			return mergedExtra
		}
		out := make(map[string]string, len(hdr))
		for k, vs := range hdr {
			if len(vs) > 0 {
				out[k] = strings.Join(vs, ", ")
			}
		}
		return out
	}
}

// NewLocalChatInvoker 构造进程内直调 /v1/chat/completions 的适配器（供 gateway.enhancements 识图复用）。
func NewLocalChatInvoker(k *kernel.Kernel) enhancements.LocalChatInvoker {
	return func(ctx context.Context, authHeader, sessionID string, body []byte) (int, []byte, error) {
		if k == nil || k.Router() == nil {
			return http.StatusServiceUnavailable, nil, errors.New("gateway router unavailable")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			return http.StatusBadRequest, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		if sessionID != "" {
			req.Header.Set("X-Session-Id", sessionID)
		}
		rec := httptest.NewRecorder()
		k.Router().ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes(), nil
	}
}

// KernelDeclarativeHost 将 kernel.Kernel 适配为 declarative.RegistrarHost。
type KernelDeclarativeHost struct {
	K *kernel.Kernel
}

func (h KernelDeclarativeHost) RegisterDynamic(p pluginsdk.Plugin) error {
	return h.K.Register(p)
}

func (h KernelDeclarativeHost) UnregisterDynamic(id string) error {
	return h.K.Unregister(id)
}

func (h KernelDeclarativeHost) Activate(ctx context.Context, id string) error {
	return h.K.Activate(ctx, id)
}

// SiteQuotaBalanceLookup 按 plugin.toml 里的 [[site_quota_rules]] 为未显式配置 QuotaBalanceJson 的站点提供声明式余额查询规则。
func SiteQuotaBalanceLookup(declFn func() *declarative.Engine) func(baseURL string) *sitequota.BalanceConfig {
	return func(baseURL string) *sitequota.BalanceConfig {
		if declFn == nil {
			return nil
		}
		decl := declFn()
		if decl == nil {
			return nil
		}
		u, err := url.Parse(strings.TrimSpace(baseURL))
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if err != nil || host == "" {
			host = strings.ToLower(strings.TrimSpace(baseURL))
		}
		trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
		for _, rule := range decl.SiteQuotaRules() {
			mh := strings.ToLower(strings.TrimSpace(rule.MatchHost))
			if mh != "" && (host == mh || strings.Contains(host, mh)) {
				targetURL := strings.ReplaceAll(rule.URL, "{baseUrl}", trimmedBase)
				if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
					targetURL = trimmedBase + "/" + strings.TrimLeft(targetURL, "/")
				}
				return &sitequota.BalanceConfig{
					URL:        targetURL,
					Method:     rule.Method,
					Expression: rule.Expression,
					Currency:   rule.Currency,
				}
			}
		}
		return nil
	}
}

// VendorExtraResolver 按 plugin.toml 里的 [[vendor_patterns]] 扩展未分类模型的厂商识别。
func VendorExtraResolver(declFn func() *declarative.Engine) func(modelName string) (vendorcatalog.Definition, bool) {
	return func(modelName string) (vendorcatalog.Definition, bool) {
		if declFn == nil {
			return vendorcatalog.Definition{}, false
		}
		decl := declFn()
		if decl == nil {
			return vendorcatalog.Definition{}, false
		}
		vp, ok := decl.MatchVendor(modelName)
		if !ok {
			return vendorcatalog.Definition{}, false
		}
		name := strings.TrimSpace(vp.DisplayName)
		if name == "" {
			name = vp.Vendor
		}
		return vendorcatalog.Definition{
			VendorName:       name,
			HeaderBackground: "#4b5563",
			SortOrder:        500,
		}, true
	}
}
