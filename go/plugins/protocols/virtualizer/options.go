// Package virtualizer 实现全栈客户端 Payload 虚拟化与任意工具通用适配引擎（Phase 1 + Phase 2）：
//   - Phase 1: 全局任意 Tool JSON Schema 安全降级展平编译器（oneOf/anyOf/allOf/$ref 展平 + 约束保真下沉）
//     + 跨客户端第三方 Agent 框架指纹脱壳与 Skills 渠道重排
//   - Phase 2: 官方身份框装 + 官方内置工具替身/MCP 命名空间借壳双向映射
//     + 零 tools 字段纯正文工具虚拟化桥（Text-Mode Tool Bridge，支持非流式与流式 SSE 状态机）
package virtualizer

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

// 内部控制头（在 proxy/core/forward.go 出站发送前统一剥离，严禁透传给上游）。
const (
	HeaderSchemaMode = "X-AITool-Schema-Mode"
	HeaderPromptMode = "X-AITool-Prompt-Mode"
	HeaderToolMode   = "X-AITool-Tool-Mode"
)

// 兼容规则扩展操作码（对应 CompatibilityRule.Op）。
const (
	OpSanitizeSchema  = "sanitize_schema"
	OpSanitizePrompt  = "sanitize_prompt"
	OpVirtualizeTools = "virtualize_tools"
)

// 模式枚举值。
const (
	SchemaModeFlatten = "flatten"
	SchemaModeOff     = "off"

	PromptModeAuto            = "auto"
	PromptModeOfficialFraming = "official_framing"
	PromptModeStripOnly       = "strip_only"
	PromptModeOff             = "off"

	ToolModeAuto           = "auto"
	ToolModeOfficialShadow = "official_shadow"
	ToolModeMcpNamespace   = "mcp_namespace"
	ToolModeTextBridge     = "text_bridge"
	ToolModeStandard       = "standard"
)

// Options 单次转发候选的虚拟化策略配置。
type Options struct {
	ClientProtocol  string // "OpenAI" | "Responses" | "Anthropic"
	TargetProtocol  string // "OpenAI" | "Responses" | "Anthropic" | "Gemini"
	ClientEmulation string // 归一化有效预设，如 "ClaudeCode", "CodexCli", "Antigravity", "None"...
	RequestSource   string // 入站客户端来源，如 "deepseek-harness", "open-code", "claude-code"...
	SchemaMode      string // "flatten" (默认) | "off"
	PromptMode      string // "auto" (默认) | "official_framing" | "strip_only" | "off"
	ToolMode        string // "auto" (默认) | "official_shadow" | "mcp_namespace" | "text_bridge" | "standard"
	IsPassthrough   bool
}

// Session 单次候选尝试的虚拟化上下文，供响应侧（JSON / SSE）逆向还原工具名或合成工具调用。
type Session struct {
	ClientProtocol string
	ForwardToolMap map[string]string // clientOrigName -> upstreamName
	ReverseToolMap map[string]string // upstreamName -> clientOrigName
	TextBridge     bool
	HadHarness     bool
}

// Active 返回该会话是否需要在响应侧执行逆向工具名还原或纯正文工具调用合成。
func (s *Session) Active() bool {
	return s != nil && (len(s.ReverseToolMap) > 0 || s.TextBridge)
}

// HasVirtualizerRules 判断兼容规则切片中是否包含虚拟化扩展操作码（供离线协议诊断使用）。
func HasVirtualizerRules(rules []protocore.CompatibilityRule) bool {
	for _, r := range rules {
		switch strings.ToLower(strings.TrimSpace(r.Op)) {
		case OpSanitizeSchema, OpSanitizePrompt, OpVirtualizeTools:
			return true
		}
	}
	return false
}

// ResolveOptions 按优先级（默认值 -> CompatibilityRules -> ExtraHeaders -> IncomingHeaders）解析有效虚拟化选项。
func ResolveOptions(
	clientProto, targetProto, effectivePreset, requestSource string,
	isPassthrough bool,
	rules []protocore.CompatibilityRule,
	extraHeaders map[string]string,
	incomingHeaders http.Header,
) Options {
	opts := Options{
		ClientProtocol:  normalizeProtocol(clientProto),
		TargetProtocol:  normalizeProtocol(targetProto),
		ClientEmulation: domain.NormalizeEmulation(effectivePreset),
		RequestSource:   strings.ToLower(strings.TrimSpace(requestSource)),
		SchemaMode:      SchemaModeFlatten,
		PromptMode:      PromptModeAuto,
		ToolMode:        ToolModeAuto,
		IsPassthrough:   isPassthrough,
	}

	// 1. CompatibilityRules（遵循 scope 过滤语义）
	for _, rule := range rules {
		scope := strings.ToLower(strings.TrimSpace(rule.Scope))
		if scope != "" && scope != "all" {
			wantPassthrough := scope == "passthrough"
			if wantPassthrough != isPassthrough {
				continue
			}
		}
		op := strings.ToLower(strings.TrimSpace(rule.Op))
		val := strings.TrimSpace(rule.Value)
		switch op {
		case OpSanitizeSchema:
			if v, ok := normalizeSchemaMode(val); ok {
				opts.SchemaMode = v
			}
		case OpSanitizePrompt:
			if v, ok := normalizePromptMode(val); ok {
				opts.PromptMode = v
			}
		case OpVirtualizeTools:
			if v, ok := normalizeToolMode(val); ok {
				opts.ToolMode = v
			}
		}
	}

	// 2. 候选 ExtraHeadersJson
	if len(extraHeaders) > 0 {
		for k, v := range extraHeaders {
			applyHeaderOverride(&opts, k, v)
		}
	}

	// 3. 入站客户端请求头（最高优先级，仅由网关消费并在发往上游前剥离）
	if incomingHeaders != nil {
		for k, vs := range incomingHeaders {
			if len(vs) > 0 {
				applyHeaderOverride(&opts, k, vs[0])
			}
		}
	}

	return opts
}

func applyHeaderOverride(opts *Options, key, rawVal string) {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case strings.ToLower(HeaderSchemaMode):
		if v, ok := normalizeSchemaMode(rawVal); ok {
			opts.SchemaMode = v
		}
	case strings.ToLower(HeaderPromptMode):
		if v, ok := normalizePromptMode(rawVal); ok {
			opts.PromptMode = v
		}
	case strings.ToLower(HeaderToolMode):
		if v, ok := normalizeToolMode(rawVal); ok {
			opts.ToolMode = v
		}
	}
}

func normalizeSchemaMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "flatten", "on", "true", "auto", "safe":
		return SchemaModeFlatten, true
	case "off", "false", "none", "raw":
		return SchemaModeOff, true
	default:
		return "", false
	}
}

func normalizePromptMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return PromptModeAuto, true
	case "official_framing", "official", "framing":
		return PromptModeOfficialFraming, true
	case "strip_only", "strip", "sanitize":
		return PromptModeStripOnly, true
	case "off", "false", "none":
		return PromptModeOff, true
	default:
		return "", false
	}
}

func normalizeToolMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return ToolModeAuto, true
	case "official_shadow", "shadow":
		return ToolModeOfficialShadow, true
	case "mcp_namespace", "mcp":
		return ToolModeMcpNamespace, true
	case "text_bridge", "text", "xml_bridge":
		return ToolModeTextBridge, true
	case "standard", "passthrough", "off", "none":
		return ToolModeStandard, true
	default:
		return "", false
	}
}

func normalizeProtocol(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "anthropic":
		return "Anthropic"
	case "responses":
		return "Responses"
	case "gemini":
		return "Gemini"
	default:
		return "OpenAI"
	}
}

func isClaudePreset(preset string) bool {
	return preset == domain.EmulationClaudeCode || preset == domain.EmulationClaudeCodeDesktop
}

func isCodexPreset(preset string) bool {
	return preset == domain.EmulationCodexCli || preset == domain.EmulationCodexVsCode
}

func isAntigravityPreset(preset string) bool {
	return preset == domain.EmulationAntigravity || preset == domain.EmulationAntigravityDesktop
}

func isThirdPartyHarnessSource(source string) bool {
	s := strings.ToLower(strings.TrimSpace(source))
	return s == domain.SourceDeepseekHarness || s == domain.SourceOpenCode || s == domain.SourceZCode
}

// PrepareRequest 对客户端原始入站请求体执行对称洋葱外层的出站前虚拟化：
// 提示词脱壳与官方框装 -> 函数工具 JSON Schema 安全展平 -> 工具虚拟化（借壳/替身或纯正文工具桥）。
func PrepareRequest(rawBody []byte, opts Options) ([]byte, *Session) {
	if len(rawBody) == 0 {
		return rawBody, nil
	}
	var root map[string]any
	if err := unmarshalJSON(rawBody, &root); err != nil || root == nil {
		return rawBody, nil
	}

	sess := &Session{
		ClientProtocol: normalizeProtocol(opts.ClientProtocol),
	}
	changed := false

	// 1. 提示词脱壳、Skills 渠道重排与官方身份框装
	if opts.PromptMode != PromptModeOff {
		pChanged, hadHarness := sanitizeAndFramePrompts(root, opts)
		if pChanged {
			changed = true
		}
		sess.HadHarness = hadHarness
	}

	// 2. 全局任意工具 JSON Schema 安全展平编译
	if opts.SchemaMode != SchemaModeOff {
		if compileRequestToolSchemas(root, sess.ClientProtocol) {
			changed = true
		}
	}

	// 3. 工具投递与虚拟化（零 tools 纯正文工具桥 或 官方替身 / MCP 命名空间借壳）
	effToolMode := resolveEffectiveToolMode(opts, sess.HadHarness)
	if effToolMode == ToolModeTextBridge {
		tbChanged, tbActive := applyTextBridgeRequest(root, sess.ClientProtocol)
		if tbChanged {
			changed = true
		}
		if tbActive {
			sess.TextBridge = true
		}
	} else {
		tChanged, fwdMap, revMap := virtualizeRequestTools(root, sess.ClientProtocol, opts.ClientEmulation, effToolMode)
		if tChanged {
			changed = true
		}
		if len(revMap) > 0 {
			sess.ForwardToolMap = fwdMap
			sess.ReverseToolMap = revMap
		}
	}

	if !changed && !sess.Active() {
		return rawBody, nil
	}
	out, err := marshalNoEscape(root)
	if err != nil {
		return rawBody, nil
	}
	if !sess.Active() && !sess.HadHarness {
		return out, nil
	}
	return out, sess
}

func resolveEffectiveToolMode(opts Options, hadHarness bool) string {
	switch opts.ToolMode {
	case ToolModeTextBridge, ToolModeOfficialShadow, ToolModeMcpNamespace, ToolModeStandard:
		return opts.ToolMode
	default: // ToolModeAuto
		if (hadHarness || isThirdPartyHarnessSource(opts.RequestSource)) && isClaudePreset(opts.ClientEmulation) {
			return ToolModeOfficialShadow
		}
		return ToolModeStandard
	}
}

func unmarshalJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON token")
		}
		return err
	}
	return nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func deepCopyAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = deepCopyAny(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = deepCopyAny(item)
		}
		return out
	default:
		return x
	}
}
