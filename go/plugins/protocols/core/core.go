// Package core 协议转换公共底座（G4.1，对齐 .NET ProxyProtocolBridge.Core.cs）：
// PrepareRequestBody 分发矩阵 + 后处理链（ReasoningEffort → Responses 归一 →
// 兼容规则集）+ IsCodexTarget + CodexUnsupportedParameters + 规则引擎
// （strip 路径/rename/default；keep_reasoning 由各桥接器消费）。
// 失败约定：非流式转换失败返回原体/空由调用方判定（保留 fallback 资格）。
package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/kaixin1995/AITool/go/plugins/protocols/codextools"
)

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

func toFloat64(v any) (float64, bool) {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case float64:
		return t, true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	}
	return 0, false
}

// CodexUnsupportedParameters Codex 目标剔除参数（对齐 .NET 常量顺序）。
var CodexUnsupportedParameters = []string{
	"metadata", "temperature", "top_p", "max_output_tokens", "max_completion_tokens",
	"truncation", "user", "previous_response_id", "prompt_cache_retention",
	"safety_identifier", "stream_options", "context_management",
}

// CompatibilityRule 规则 DTO（与 domain 版本字段一致；转换层独立定义避免依赖环）。
type CompatibilityRule struct {
	Op     string `json:"op"`
	Target string `json:"target"`
	From   string `json:"from"`
	To     string `json:"to"`
	Key    string `json:"key"`
	Value  string `json:"value"`
	Scope  string `json:"scope"`
}

// RulesFromJSON 解析规则集 JSON。
func RulesFromJSON(raw string) []CompatibilityRule {
	var out []CompatibilityRule
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

// IsCodexTarget chatgpt.com/backend-api 上游判定。
func IsCodexTarget(targetBaseURL string) bool {
	return targetBaseURL != "" &&
		strings.Contains(strings.ToLower(targetBaseURL), "chatgpt.com/backend-api")
}

// IsAntigravityTarget Antigravity 上游判定（对齐 .NET URL 含 daily-cloudcode-pa / antigravity 相关域名）。
func IsAntigravityTarget(targetBaseURL string) bool {
	if targetBaseURL == "" {
		return false
	}
	l := strings.ToLower(targetBaseURL)
	return strings.Contains(l, "daily-cloudcode-pa") ||
		strings.Contains(l, "antigravity") ||
		strings.Contains(l, "autopush-aiplatform")
}

// TransformRequestInput 请求转换入参（对齐 .NET PrepareRequestBody 形参族）。
type TransformRequestInput struct {
	ClientProtocol          string
	TargetProtocol          string
	RequestBody             []byte
	TargetModelName         string
	EnableStreaming         bool
	OverrideReasoningEffort string
	TargetBaseURL           string
	ManagedSource           string
	CompatibilityRules      []CompatibilityRule
	IsPassthrough           bool
	IsCompact               bool
	CodexResponsesLite      bool
	GeminiProjectID         string
	// Converters 桥接函数注册表（G4.2~G4.5 各桥接器注入；nil = 未实现桥 → 原样透传）。
	Converters *ConverterRegistry
}

func isAntigravityInput(in *TransformRequestInput) bool {
	if in == nil {
		return false
	}
	return IsAntigravityTarget(in.TargetBaseURL) || strings.EqualFold(strings.TrimSpace(in.ManagedSource), "Google")
}

// ConverterRegistry 桥接函数注册表（各协议插件贡献）。
type ConverterRegistry struct {
	// ChatToResponses / ResponsesToChat keepReasoning 语义由桥内部处理
	ChatToResponses       func(body []byte, model string, streaming bool) ([]byte, error)
	ResponsesToChat       func(body []byte, model string, streaming bool, keepReasoning bool) ([]byte, error)
	OpenAIToAnthropic     func(body []byte, model string, streaming bool, keepReasoning bool) ([]byte, error)
	AnthropicToOpenAI     func(body []byte, model string, streaming bool, keepReasoning bool) ([]byte, error)
	AnthropicToResponses  func(body []byte, model string, streaming bool) ([]byte, error)
	ResponsesToAnthropic  func(body []byte, model string, streaming bool) ([]byte, error)
	GeminiInnerFromOpenAI func(body []byte, model string) ([]byte, error)
	// GeminiInnerFromResponses Responses 请求直转 Gemini 内层（保结构化输出，不经 a2r 抛错路径）。
	GeminiInnerFromResponses func(body []byte, model string) ([]byte, error)
	// AdaptResponse 响应适配（client, upstream, body, streaming, model, in, cached, out, originalRequest）。
	AdaptResponse         func(client, upstream string, body []byte, streaming bool, model string, inTokens, cachedTokens, outTokens int64, originalRequest []byte) ([]byte, error)
	GeminiInnerFromAnthro func(body []byte, model string) ([]byte, error)
	WrapGeminiUpstream    func(inner []byte, model, projectID string, antigravity bool) ([]byte, error)
	ApplyGeminiThinking   func(inner []byte, effort, model string) ([]byte, error)

	// NewStreamSession 流式事件转换状态机工厂（G4.2~G4.5 聚合注入；nil = 透传）。
	NewStreamSession func(clientProtocol, upstreamProtocol, model string, originalRequest []byte) StreamSession
	// SSEBlockToCompletions Chat SSE 块转 Legacy Completions SSE 块。
	SSEBlockToCompletions func(block string) string
	// ChatResponseToComp Chat Completions 非流式响应转 Legacy Text Completion 响应。
	ChatResponseToComp func(chatRespBody []byte) []byte
	// Compact Codex 本地/远程压缩钩子（G4.6 注入；解耦 proxy/inbound 与 codextools）。
	Compact *CompactHooks
}

// StreamSession 跨协议流式事件状态机统一契约（解耦 proxy/inbound 与具体协议插件）。
type StreamSession interface {
	// Start 发送流首部（如 Anthropic message_start）；无首部时返回空串。
	Start(model string) string
	// Feed 消费单条上游 SSE 事件并输出 0..N 个客户端 SSE 块（已含 event:/data:/\n\n）。
	Feed(eventName, payloadJSON string) string
	// Complete 上游流结束时刷写收尾事件（未发送完成的收尾块）。
	Complete() string
	// Usage 返回累计四元组分量（in 不含 cached）。
	Usage() (inTokens, cachedTokens, outTokens int64)
	// ConversionFailed 是否在首字节写出前发生不可恢复的转换失败。
	ConversionFailed() bool
	// Completed 是否已观测到终端完成事件。
	Completed() bool
}

// CompactHooks Responses 压缩与本地展开钩子集（G4.6 注入）。
type CompactHooks struct {
	HasCompactionTrigger  func(requestBody []byte) bool
	ContainsOpaqueCompact func(requestBody []byte) bool
	ExpandLocalCompact    func(requestBody []byte) []byte
	PrepareCompactSummary func(requestBody []byte) ([]byte, error)
	PreparePlainSummary   func(requestBody []byte) ([]byte, error)
	BuildCompactResponse  func(responseBody []byte) ([]byte, error)
	BuildLocalCompactResp func(requestBody []byte) ([]byte, error)
	CompactResponseAsSse  func(responseBody []byte) ([]byte, error)
	ShortenCallID         func(id string) string
}

// PrepareRequestBody 请求转换分发矩阵（兼容旧无 error 签名，转换失败回退原体；网关新路径请调用 PrepareRequestBodyE）。
func PrepareRequestBody(in *TransformRequestInput) []byte {
	out, err := PrepareRequestBodyE(in)
	if err != nil {
		return in.RequestBody
	}
	return out
}

// PrepareRequestBodyE 请求转换分发矩阵（对齐 .NET PrepareRequestBody：显式返回协议转换错误以支持候选回退）。
func PrepareRequestBodyE(in *TransformRequestInput) ([]byte, error) {
	body := in.RequestBody
	isCodex := IsCodexTarget(in.TargetBaseURL)

	if strings.EqualFold(in.TargetProtocol, "Gemini") {
		if isAntigravityInput(in) {
			if err := rejectUnsupportedAntigravityParams(body); err != nil {
				return nil, err
			}
		}
		return transformToGeminiE(in)
	}

	var result []byte
	var convErr error
	switch {
	case sameProtocol(in.ClientProtocol, in.TargetProtocol):
		if strings.EqualFold(in.ClientProtocol, "OpenAI") {
			result = replaceOpenAIModelAndEnsureStreamUsage(body, in.TargetModelName, in.EnableStreaming)
		} else {
			result = replaceModelName(body, in.TargetModelName)
		}
	case eq(in.ClientProtocol, "OpenAI") && eq(in.TargetProtocol, "Responses"):
		if in.Converters != nil && in.Converters.ChatToResponses != nil {
			result, convErr = in.Converters.ChatToResponses(body, in.TargetModelName, in.EnableStreaming)
		} else {
			result = body
		}
	case eq(in.ClientProtocol, "Responses") && eq(in.TargetProtocol, "OpenAI"):
		keep := hasKeepReasoning(in.CompatibilityRules)
		if in.Converters != nil && in.Converters.ResponsesToChat != nil {
			result, convErr = in.Converters.ResponsesToChat(body, in.TargetModelName, in.EnableStreaming, keep)
		} else {
			result = body
		}
	case eq(in.ClientProtocol, "Responses") && eq(in.TargetProtocol, "Anthropic"):
		if in.Converters != nil && in.Converters.ResponsesToAnthropic != nil {
			result, convErr = in.Converters.ResponsesToAnthropic(body, in.TargetModelName, in.EnableStreaming)
		} else {
			result = body
		}
	default:
		keep := hasKeepReasoning(in.CompatibilityRules)
		if eq(in.ClientProtocol, "Anthropic") && eq(in.TargetProtocol, "Responses") &&
			in.Converters != nil && in.Converters.AnthropicToResponses != nil {
			result, convErr = in.Converters.AnthropicToResponses(body, in.TargetModelName, in.EnableStreaming)
		} else if eq(in.ClientProtocol, "Anthropic") && in.Converters != nil && in.Converters.AnthropicToOpenAI != nil {
			result, convErr = in.Converters.AnthropicToOpenAI(body, in.TargetModelName, in.EnableStreaming, keep)
		} else if in.Converters != nil && in.Converters.OpenAIToAnthropic != nil {
			result, convErr = in.Converters.OpenAIToAnthropic(body, in.TargetModelName, in.EnableStreaming, keep)
		} else {
			result = body
		}
	}
	if convErr != nil {
		return nil, convErr
	}

	if strings.TrimSpace(in.OverrideReasoningEffort) != "" {
		var rerr error
		result, rerr = ApplyReasoningEffortE(result, in.OverrideReasoningEffort, in.TargetProtocol)
		if rerr != nil {
			return nil, rerr
		}
	}
	if eq(in.TargetProtocol, "Responses") {
		result = NormalizeResponsesBody(result, isCodex, in.IsCompact)
		if isCodex && in.CodexResponsesLite {
			result = EnsureCodexResponsesLiteParallelToolCallsFalse(result)
		}
	}
	if len(in.CompatibilityRules) > 0 {
		result = ApplyCompatibilityProfile(result, in.CompatibilityRules, in.IsPassthrough)
	}
	return result, nil
}

func rejectUnsupportedAntigravityParams(body []byte) error {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return nil
	}
	for _, k := range []string{"stop", "stop_sequences", "presence_penalty", "frequency_penalty"} {
		if v, ok := root[k]; ok && v != nil {
			if arr, isArr := v.([]any); isArr && len(arr) == 0 {
				continue
			}
			if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
				continue
			}
			return fmt.Errorf("Antigravity Gemini target does not support parameter %q", k)
		}
	}
	return nil
}

// transformToGeminiE Gemini 封套链（内层构建 → effort → 封套 → 规则；错误显式上抛）。
func transformToGeminiE(in *TransformRequestInput) ([]byte, error) {
	if in.Converters == nil {
		return in.RequestBody, nil
	}
	var inner []byte
	var err error
	switch {
	case eq(in.ClientProtocol, "Anthropic") && in.Converters.GeminiInnerFromAnthro != nil:
		inner, err = in.Converters.GeminiInnerFromAnthro(in.RequestBody, in.TargetModelName)
	case eq(in.ClientProtocol, "OpenAI") && in.Converters.GeminiInnerFromOpenAI != nil:
		inner, err = in.Converters.GeminiInnerFromOpenAI(in.RequestBody, in.TargetModelName)
	case in.Converters.GeminiInnerFromResponses != nil:
		inner, err = in.Converters.GeminiInnerFromResponses(in.RequestBody, in.TargetModelName)
	case in.Converters.ResponsesToAnthropic != nil && in.Converters.GeminiInnerFromAnthro != nil:
		var mid []byte
		mid, err = in.Converters.ResponsesToAnthropic(in.RequestBody, in.TargetModelName, in.EnableStreaming)
		if err == nil {
			inner, err = in.Converters.GeminiInnerFromAnthro(mid, in.TargetModelName)
		}
	default:
		return in.RequestBody, nil
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.OverrideReasoningEffort) != "" && in.Converters.ApplyGeminiThinking != nil {
		out, e := in.Converters.ApplyGeminiThinking(inner, strings.TrimSpace(strings.ToLower(in.OverrideReasoningEffort)), in.TargetModelName)
		if e != nil {
			return nil, e
		}
		inner = out
	}
	if in.Converters.WrapGeminiUpstream == nil {
		return inner, nil
	}
	isAntigravity := isAntigravityInput(in)
	result, err := in.Converters.WrapGeminiUpstream(inner, in.TargetModelName, in.GeminiProjectID, isAntigravity)
	if err != nil {
		return nil, err
	}
	if len(in.CompatibilityRules) > 0 {
		result = applyCompatibilityProfile(result, in.CompatibilityRules, false, isAntigravity)
	}
	return result, nil
}

// ---- 后处理链 ----

// ApplyReasoningEffort 思考等级覆盖（无 error 兼容封装）。
func ApplyReasoningEffort(body []byte, overrideEffort, targetProtocol string) []byte {
	out, err := ApplyReasoningEffortE(body, overrideEffort, targetProtocol)
	if err != nil {
		return body
	}
	return out
}

// ApplyReasoningEffortE 思考等级覆盖（Anthropic max_tokens <= 1024 返回错误，对齐 .NET）。
func ApplyReasoningEffortE(body []byte, overrideEffort, targetProtocol string) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil {
		return body, nil
	}
	normalized := strings.ToLower(strings.TrimSpace(overrideEffort))
	if eq(targetProtocol, "Anthropic") {
		if normalized == "" || normalized == "none" || normalized == "off" || normalized == "disabled" {
			delete(root, "thinking")
			delete(root, "output_config")
		} else {
			anthEffort := normalized
			budget := 4096
			switch normalized {
			case "minimal":
				anthEffort = "low"
				budget = 1280
			case "low":
				budget = 1280
			case "medium":
				budget = 2048
			case "high":
				budget = 4096
			case "xhigh":
				anthEffort = "max"
				budget = 8192
			case "max", "ultra":
				anthEffort = "max"
				budget = 16384
			default:
				anthEffort = "high"
			}
			root["output_config"] = map[string]any{"effort": anthEffort}
			if limit, ok := toFloat64(root["max_tokens"]); ok {
				if limit <= 1024 {
					return nil, errors.New("Anthropic thinking budget requires max_tokens > 1024")
				}
				if float64(budget) > limit-1 {
					budget = int(limit - 1)
				}
			}
			root["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
			delete(root, "temperature")
			delete(root, "top_p")
		}
	} else if eq(targetProtocol, "Responses") {
		reasoning, ok := root["reasoning"].(map[string]any)
		if !ok {
			reasoning = map[string]any{}
		}
		reasoning["effort"] = normalized
		root["reasoning"] = reasoning
	} else {
		root["reasoning_effort"] = normalized
	}
	out, err := json.Marshal(root)
	if err != nil {
		return body, nil
	}
	return out, nil
}

// responsesInputTransientMetaKeys Responses input[] 条目级非标准回传残留元数据键。
// 仅剥离 input[] 内各条目对象顶层的残留元数据，绝不删除请求顶层 root["metadata"]，
// 也不改动 content / arguments / output / tools 内部结构。
var responsesInputTransientMetaKeys = []string{
	"internal_chat_message_metadata_passthrough",
	"metadata",
}

// responsesInputOmitIfNullKeys Responses input[] 条目级在值为 JSON null 时应省略的可选字段。
// 入口守卫宽容接收客户端序列化出的可选 null 字段，转发到严格上游/多级网关前清理为缺省，
// 防止上游因 "status": null / "id": null 等触发 400 invalid_reference_shape。
var responsesInputOmitIfNullKeys = []string{
	"id",
	"status",
	"phase",
	"channel",
	"end_turn",
	"namespace",
	"reason",
	"encrypted_content",
}

func stripResponsesInputTransientMeta(root map[string]any) {
	items, ok := root["input"].([]any)
	if !ok {
		return
	}
	for _, node := range items {
		item, isObj := node.(map[string]any)
		if !isObj {
			continue
		}
		for _, k := range responsesInputTransientMetaKeys {
			delete(item, k)
		}
		for _, k := range responsesInputOmitIfNullKeys {
			if v, exists := item[k]; exists && v == nil {
				delete(item, k)
			}
		}
	}
}

// NormalizeResponsesBody Responses 体归一：store=false 兜底 + 剥离 input[] 条目级非标准残留元数据；
// Codex 剔 12 参数 + 强制 stream=true（compact 时移除 stream）。
func NormalizeResponsesBody(body []byte, isCodex, isCompact bool) []byte {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return body
	}
	if _, has := root["store"]; !has {
		root["store"] = false
	}
	stripResponsesInputTransientMeta(root)
	if isCodex {
		for _, k := range CodexUnsupportedParameters {
			delete(root, k)
		}
		if isCompact {
			delete(root, "stream")
		} else {
			root["stream"] = true
		}
		codextools.NormalizeCodexInputAndRequest(root)
	}
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return out
}

// EnsureCodexResponsesLiteParallelToolCallsFalse 当请求携带 X-OpenAI-Internal-Codex-Responses-Lite 头时，
// 强制确保请求体顶层 parallel_tool_calls 为 false（满足 Codex Lite 上游强约束）。
func EnsureCodexResponsesLiteParallelToolCallsFalse(body []byte) []byte {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return body
	}
	if v, ok := root["parallel_tool_calls"].(bool); ok && !v {
		return body
	}
	root["parallel_tool_calls"] = false
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return out
}

// ApplyCompatibilityProfile 兼容规则集（strip/rename/default；scope 过滤）。
func ApplyCompatibilityProfile(body []byte, rules []CompatibilityRule, isPassthrough bool) []byte {
	return applyCompatibilityProfile(body, rules, isPassthrough, false)
}

func applyCompatibilityProfile(body []byte, rules []CompatibilityRule, isPassthrough, preserveAntigravityOrder bool) []byte {
	if len(rules) == 0 {
		return body
	}
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return body
	}
	changed := false
	for _, rule := range rules {
		scope := strings.ToLower(strings.TrimSpace(orEmpty(rule.Scope)))
		if scope != "" && scope != "all" {
			wantPassthrough := scope == "passthrough"
			if wantPassthrough != isPassthrough {
				continue
			}
		}
		op := strings.ToLower(strings.TrimSpace(orEmpty(rule.Op)))
		switch op {
		case "strip":
			target := strings.TrimSpace(rule.Target)
			if target != "" {
				if stripPath(root, target) {
					changed = true
				}
				if !strings.ContainsAny(target, ".[") {
					if stripPath(root, "messages[]."+target) {
						changed = true
					}
				}
			}
		case "rename":
			if applyRename(root, rule.From, rule.To) {
				changed = true
			}
		case "default":
			if applyDefault(root, rule.Key, rule.Value) {
				changed = true
			}
		}
	}
	if !changed {
		return body
	}
	var out []byte
	var err error
	if preserveAntigravityOrder {
		out, err = marshalAntigravityEnvelopeOrdered(root)
	} else {
		out, err = json.Marshal(root)
	}
	if err != nil {
		return body
	}
	return out
}

func marshalAntigravityEnvelopeOrdered(root map[string]any) ([]byte, error) {
	orderedKeys := []string{"project", "requestId", "model", "userAgent", "requestType", "request"}
	emitted := make(map[string]bool, len(orderedKeys))
	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	writeField := func(k string, v any) error {
		kb, err := json.Marshal(k)
		if err != nil {
			return err
		}
		vb, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
		return nil
	}
	for _, k := range orderedKeys {
		if v, ok := root[k]; ok {
			if err := writeField(k, v); err != nil {
				return nil, err
			}
			emitted[k] = true
		}
	}
	var extra []string
	for k := range root {
		if !emitted[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		if err := writeField(k, root[k]); err != nil {
			return nil, err
		}
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// stripPath 路径剔除（a.b / a[].b / 裸字段=顶层+messages[] 双尝试；对齐 .NET）。
func stripPath(root map[string]any, path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	var segments []string
	for _, part := range strings.Split(path, ".") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.EqualFold(part, "[]") || strings.HasSuffix(part, "[]") {
			name := strings.TrimSuffix(part, "[]")
			if name != "" {
				segments = append(segments, name)
			}
			segments = append(segments, "[]")
		} else {
			segments = append(segments, part)
		}
	}
	if len(segments) == 0 {
		return false
	}
	return stripSegments(root, segments)
}

func stripSegments(node map[string]any, segments []string) bool {
	if len(segments) == 0 {
		return false
	}
	cur := segments[0]
	if cur == "[]" {
		return false
	}
	if len(segments) == 1 {
		if _, exists := node[cur]; exists {
			delete(node, cur)
			return true
		}
		return false
	}
	next := segments[1:]
	if next[0] == "[]" {
		arr, ok := node[cur].([]any)
		if !ok {
			return false
		}
		rest := segments[2:]
		if len(rest) == 0 {
			delete(node, cur)
			return true
		}
		changed := false
		for _, item := range arr {
			if obj, ok := item.(map[string]any); ok {
				if stripSegments(obj, rest) {
					changed = true
				}
			}
		}
		return changed
	}
	if child, ok := node[cur].(map[string]any); ok {
		return stripSegments(child, next)
	}
	return false
}

func applyRename(root map[string]any, from, to string) bool {
	if from == "" || to == "" || from == to {
		return false
	}
	if v, ok := root[from]; ok {
		root[to] = v
		delete(root, from)
		return true
	}
	return false
}

// applyDefault 顶层缺省值（按字面推断类型：true/false/数字/字符串）。
func applyDefault(root map[string]any, key, value string) bool {
	if key == "" {
		return false
	}
	if _, exists := root[key]; exists {
		return false
	}
	trimmed := strings.TrimSpace(value)
	switch strings.ToLower(trimmed) {
	case "true":
		root[key] = true
	case "false":
		root[key] = false
	default:
		var num float64
		if json.Unmarshal([]byte(trimmed), &num) == nil {
			root[key] = json.Number(trimmed)
		} else {
			root[key] = value
		}
	}
	return true
}

// ---- 同协议直通 ----

// replaceOpenAIModelAndEnsureStreamUsage 同协议 OpenAI：改 model + stream 时注
// stream_options.include_usage + 补 messages 兜底。
func replaceOpenAIModelAndEnsureStreamUsage(body []byte, model string, streaming bool) []byte {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil {
		return body
	}
	root["model"] = model
	if streaming {
		so, ok := root["stream_options"].(map[string]any)
		if !ok {
			so = map[string]any{}
		}
		so["include_usage"] = true
		root["stream_options"] = so
	}
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return out
}

func replaceModelName(body []byte, model string) []byte {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil {
		return body
	}
	root["model"] = model
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return out
}

// HasKeepReasoning keep_reasoning 规则判定导出壳（桥接器测试用）。
func HasKeepReasoning(rules []CompatibilityRule) bool { return hasKeepReasoning(rules) }

// hasKeepReasoning keep_reasoning 规则判定（scope all/bridge 生效）。
func hasKeepReasoning(rules []CompatibilityRule) bool {
	for _, r := range rules {
		if strings.EqualFold(strings.TrimSpace(r.Op), "keep_reasoning") {
			scope := strings.ToLower(strings.TrimSpace(orEmpty(r.Scope)))
			if scope == "" || scope == "all" || scope == "bridge" {
				return true
			}
		}
	}
	return false
}

func eq(a, b string) bool { return strings.EqualFold(a, b) }

func sameProtocol(a, b string) bool { return eq(a, b) }
func orEmpty(s string) string {
	if s == "" {
		return ""
	}
	return s
}
