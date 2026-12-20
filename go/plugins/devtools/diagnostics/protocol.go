// Package diagnostics 实现离线协议转换诊断、AI 失败归因分析与多轮协议自愈闭环插件（G9.2 devtools.diagnostics）。
package diagnostics

import (
	"encoding/json"
	"fmt"
	"strings"

	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/virtualizer"
)

const (
	AdminPrefix           = "/api/admin/developer/invocations"
	PluginID              = "aitool.devtools.diagnostics"
	maxDiagnosticPayload  = 512 * 1024
)

// TrialRule 前端试运行兼容规则 DTO。
type TrialRule struct {
	Op     string `json:"op"`
	Target string `json:"target,omitempty"`
	From   string `json:"from,omitempty"`
	To     string `json:"to,omitempty"`
	Key    string `json:"key,omitempty"`
	Value  string `json:"value,omitempty"`
	Scope  string `json:"scope"`
}

// ProtocolDiagnosticsRequest 离线协议诊断入参。
type ProtocolDiagnosticsRequest struct {
	Direction               string      `json:"direction"`
	SourceProtocol          string      `json:"sourceProtocol"`
	TargetProtocol          string      `json:"targetProtocol"`
	Streaming               bool        `json:"streaming"`
	ModelName               string      `json:"modelName"`
	Payload                 string      `json:"payload"`
	EventName               string      `json:"eventName,omitempty"`
	OverrideReasoningEffort string      `json:"overrideReasoningEffort,omitempty"`
	InputTokens             int64       `json:"inputTokens,omitempty"`
	CachedTokens            int64       `json:"cachedTokens,omitempty"`
	OutputTokens            int64       `json:"outputTokens,omitempty"`
	Rules                   []TrialRule `json:"rules,omitempty"`
}

type FieldMappingInfo struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Note   string `json:"note,omitempty"`
}

type ChainStage struct {
	Kind     string `json:"kind"`
	Label    string `json:"label"`
	Protocol string `json:"protocol"`
	Function string `json:"function,omitempty"`
	Note     string `json:"note,omitempty"`
	IsBridge bool   `json:"isBridge"`
}

type EventMappingInfo struct {
	SourceEvent string `json:"sourceEvent"`
	TargetEvent string `json:"targetEvent"`
	Note        string `json:"note,omitempty"`
}

type ChainInfo struct {
	Mode          string             `json:"mode"`
	Stages        []ChainStage       `json:"stages"`
	EventMappings []EventMappingInfo `json:"eventMappings,omitempty"`
}

type ProtocolDiagnosticsResult struct {
	Direction          string             `json:"direction"`
	SourceProtocol     string             `json:"sourceProtocol"`
	TargetProtocol     string             `json:"targetProtocol"`
	Streaming          bool               `json:"streaming"`
	ConvertedPayload   string             `json:"convertedPayload"`
	EventCount         int                `json:"eventCount"`
	CompletionDetected bool               `json:"completionDetected"`
	ConversionFailed   bool               `json:"conversionFailed"`
	ConversionPath     string             `json:"conversionPath,omitempty"`
	FailureReason      *string            `json:"failureReason,omitempty"`
	InputSummary       map[string]any     `json:"inputSummary,omitempty"`
	FieldMappings      []FieldMappingInfo `json:"fieldMappings,omitempty"`
	MissingFields      []string           `json:"missingFields,omitempty"`
	Chain              ChainInfo          `json:"chain"`
	RulesApplied       bool               `json:"rulesApplied"`
}

func ValidateDiagnosticsRequest(req ProtocolDiagnosticsRequest) (string, string) {
	dir := strings.ToLower(strings.TrimSpace(req.Direction))
	src := normalizeProto(req.SourceProtocol)
	dst := normalizeProto(req.TargetProtocol)
	if dir != "request" && dir != "response" {
		return "direction 只支持 request 或 response", "invalid_direction"
	}
	if src == "" || dst == "" {
		return "协议只支持 OpenAI、Anthropic、Responses 和 Gemini", "invalid_protocol"
	}
	if strings.TrimSpace(req.Payload) == "" {
		return "payload 不能为空", "empty_payload"
	}
	if len(req.Payload) > maxDiagnosticPayload {
		return "payload 超过 512 KB 限制", "payload_too_large"
	}
	if !req.Streaming {
		var obj map[string]any
		if json.Unmarshal([]byte(req.Payload), &obj) != nil || obj == nil {
			return "非流式 payload 必须是合法 JSON 对象", "invalid_json"
		}
		return "", ""
	}
	if dir == "request" && src == "Anthropic" && dst == "Responses" && strings.TrimSpace(req.EventName) == "" {
		return "Anthropic 流式诊断需要 eventName", "missing_event_name"
	}
	if !isSupportedStreamDirection(dir, src, dst) {
		return "当前流式协议方向暂未提供离线状态转换", "unsupported_stream_direction"
	}
	if src == dst {
		return "", ""
	}
	if src == "Responses" || (src == "Anthropic" && dir == "response" && dst == "OpenAI") {
		if !hasValidSSEPayload(req.Payload) {
			return src + " 流式 payload 必须是完整 SSE 事件块，且 data 必须是 JSON 对象", "invalid_stream_payload"
		}
		return "", ""
	}
	if src == "OpenAI" && !(dir == "response" && dst == "Anthropic") {
		trim := strings.TrimSpace(req.Payload)
		if strings.HasPrefix(strings.ToLower(trim), "data:") || strings.Contains(strings.ToLower(req.Payload), "event:") {
			return "OpenAI 流式 payload 只接受 data 后的原始 JSON", "invalid_stream_payload"
		}
	}
	if src == "OpenAI" || (src == "Anthropic" && dir == "request" && dst == "Responses") {
		var obj map[string]any
		if json.Unmarshal([]byte(req.Payload), &obj) != nil || obj == nil {
			return "流式 payload 必须是合法 JSON 对象", "invalid_stream_payload"
		}
	}
	return "", ""
}

// RunProtocolDiagnostics 使用协议核/Composite ConverterRegistry 执行离线请求/响应/流式/规则试运行。
func RunProtocolDiagnostics(req ProtocolDiagnosticsRequest, reg *protocore.ConverterRegistry) ProtocolDiagnosticsResult {
	dir := strings.ToLower(strings.TrimSpace(req.Direction))
	src := normalizeProto(req.SourceProtocol)
	dst := normalizeProto(req.TargetProtocol)
	modelName := strings.TrimSpace(req.ModelName)
	if modelName == "" {
		modelName = "test"
	}
	isPassthrough := src == dst
	clientProto, upstreamProto := src, dst
	if dir == "response" {
		clientProto, upstreamProto = dst, src
	}

	chain := buildChain(clientProto, upstreamProto, req.Streaming)
	res := ProtocolDiagnosticsResult{
		Direction:      dir,
		SourceProtocol: src,
		TargetProtocol: dst,
		Streaming:      req.Streaming,
		ConversionPath: buildConversionPath(dir, src, dst, req.Streaming),
		InputSummary:   extractInputSummary(dir, src, req.Streaming, req.Payload, req.EventName),
		FieldMappings:  getFieldMappings(src, dst),
		MissingFields:  getMissingFields(dir, src, req.Streaming, req.Payload),
		Chain:          chain,
	}

	if reg == nil {
		msg := "协议转换注册表不可用"
		res.ConversionFailed = true
		res.FailureReason = &msg
		return res
	}

	if !req.Streaming {
		if dir == "request" {
			var rules []protocore.CompatibilityRule
			if len(req.Rules) > 0 {
				rules = make([]protocore.CompatibilityRule, 0, len(req.Rules))
				for _, tr := range req.Rules {
					rules = append(rules, protocore.CompatibilityRule{
						Op: tr.Op, Target: tr.Target, From: tr.From, To: tr.To, Key: tr.Key, Value: tr.Value, Scope: tr.Scope,
					})
				}
			}
			inputBody := []byte(req.Payload)
			if virtualizer.HasVirtualizerRules(rules) {
				vOpts := virtualizer.ResolveOptions(src, dst, "", "", isPassthrough, rules, nil, nil)
				inputBody, _ = virtualizer.PrepareRequest(inputBody, vOpts)
				res.RulesApplied = true
			}
			out := protocore.PrepareRequestBody(&protocore.TransformRequestInput{
				ClientProtocol:          src,
				TargetProtocol:          dst,
				RequestBody:             inputBody,
				TargetModelName:         modelName,
				EnableStreaming:         false,
				OverrideReasoningEffort: req.OverrideReasoningEffort,
				IsPassthrough:           isPassthrough,
				Converters:              reg,
			})
			if len(out) == 0 {
				msg := "转换结果为空，请检查输入协议与字段结构是否符合源协议要求"
				res.ConversionFailed = true
				res.FailureReason = &msg
				return res
			}
			if len(rules) > 0 {
				out = protocore.ApplyCompatibilityProfile(out, rules, isPassthrough)
				res.RulesApplied = true
			}
			res.ConvertedPayload = string(out)
			res.EventCount = 1
			return res
		}

		// 响应非流式（src 为上游协议，dst 为客户端协议）
		if isPassthrough {
			res.ConvertedPayload = req.Payload
			res.EventCount = 1
			return res
		}
		if reg.AdaptResponse == nil {
			msg := "未注册响应适配函数"
			res.ConversionFailed = true
			res.FailureReason = &msg
			return res
		}
		out, err := reg.AdaptResponse(dst, src, []byte(req.Payload), false, modelName, req.InputTokens, req.CachedTokens, req.OutputTokens, nil)
		if err != nil || len(out) == 0 {
			msg := "转换结果为空，请检查输入协议与字段结构是否符合源协议要求"
			if err != nil {
				msg = err.Error()
			}
			res.ConversionFailed = true
			res.FailureReason = &msg
			return res
		}
		res.ConvertedPayload = string(out)
		res.EventCount = 1
		return res
	}

	// 流式离线诊断（协议诊断中 sourceProtocol 始终为输入事件格式，targetProtocol 始终为期望输出格式）
	if isPassthrough {
		res.ConvertedPayload = req.Payload
		res.EventCount = countSSEEvents(req.Payload)
		res.CompletionDetected = strings.Contains(strings.ToLower(req.Payload), "[done]") || strings.Contains(strings.ToLower(req.Payload), "message_stop")
		return res
	}

	if reg.NewStreamSession == nil {
		msg := "流式会话工厂不可用"
		res.ConversionFailed = true
		res.FailureReason = &msg
		return res
	}
	sess := reg.NewStreamSession(dst, src, modelName, nil)
	if sess == nil {
		if dir == "response" && reg.AdaptResponse != nil {
			out, err := reg.AdaptResponse(dst, src, []byte(req.Payload), true, modelName, req.InputTokens, req.CachedTokens, req.OutputTokens, nil)
			if err != nil || len(out) == 0 {
				msg := "转换结果为空"
				if err != nil {
					msg = err.Error()
				}
				res.ConversionFailed = true
				res.FailureReason = &msg
				return res
			}
			res.ConvertedPayload = string(out)
			res.EventCount = countSSEEvents(res.ConvertedPayload)
			res.CompletionDetected = strings.Contains(strings.ToLower(res.ConvertedPayload), "[done]") || strings.Contains(res.ConvertedPayload, "finish_reason")
			return res
		}
		msg := fmt.Sprintf("暂不支持 %s → %s 流式离线转换", src, dst)
		res.ConversionFailed = true
		res.FailureReason = &msg
		return res
	}

	var outBuilder strings.Builder
	if startChunk := sess.Start(modelName); startChunk != "" {
		outBuilder.WriteString(startChunk)
	}
	blocks := splitSSEBlocks(req.Payload, req.EventName)
	for _, blk := range blocks {
		if chunk := sess.Feed(blk.eventName, blk.data); chunk != "" {
			outBuilder.WriteString(chunk)
		}
	}
	if !sess.Completed() {
		if rem := sess.Complete(); rem != "" {
			outBuilder.WriteString(rem)
		}
	}
	outText := outBuilder.String()
	res.ConvertedPayload = outText
	res.EventCount = countSSEEvents(outText)
	res.CompletionDetected = sess.Completed() || strings.Contains(outText, "[DONE]") || strings.Contains(outText, "message_stop")
	if sess.ConversionFailed() {
		msg := fmt.Sprintf("%s → %s 流式状态机转换失败", src, dst)
		res.ConversionFailed = true
		res.FailureReason = &msg
	}
	return res
}

type sseBlock struct {
	eventName string
	data      string
}

func splitSSEBlocks(payload, defaultEvent string) []sseBlock {
	norm := strings.ReplaceAll(payload, "\r\n", "\n")
	rawBlocks := strings.Split(norm, "\n\n")
	var out []sseBlock
	for _, rb := range rawBlocks {
		rb = strings.TrimSpace(rb)
		if rb == "" {
			continue
		}
		ev := strings.TrimSpace(defaultEvent)
		var datas []string
		hasPrefix := false
		for _, line := range strings.Split(rb, "\n") {
			if strings.HasPrefix(line, "event:") {
				ev = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
				hasPrefix = true
			} else if strings.HasPrefix(line, "data:") {
				datas = append(datas, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
				hasPrefix = true
			}
		}
		if hasPrefix {
			if len(datas) > 0 {
				out = append(out, sseBlock{eventName: ev, data: strings.Join(datas, "\n")})
			}
		} else {
			out = append(out, sseBlock{eventName: ev, data: rb})
		}
	}
	if len(out) == 0 && strings.TrimSpace(payload) != "" {
		out = append(out, sseBlock{eventName: strings.TrimSpace(defaultEvent), data: strings.TrimSpace(payload)})
	}
	return out
}

func countSSEEvents(text string) int {
	if strings.TrimSpace(text) == "" {
		return 0
	}
	cnt := 0
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "data:") {
			cnt++
		}
	}
	if cnt == 0 {
		return 1
	}
	return cnt
}

func normalizeProto(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "openai":
		return "OpenAI"
	case "anthropic":
		return "Anthropic"
	case "responses":
		return "Responses"
	case "gemini":
		return "Gemini"
	default:
		return ""
	}
}

func isSupportedStreamDirection(dir, src, dst string) bool {
	if src == dst {
		return src != "" && dir != ""
	}
	switch dir {
	case "request":
		return (src == "OpenAI" && dst == "Responses") ||
			(src == "Anthropic" && dst == "Responses") ||
			(src == "OpenAI" && dst == "Anthropic")
	case "response":
		return (src == "Responses" && dst == "OpenAI") ||
			(src == "OpenAI" && dst == "Anthropic") ||
			(src == "Anthropic" && dst == "OpenAI") ||
			(src == "Responses" && dst == "Anthropic")
	default:
		return false
	}
}

func hasValidSSEPayload(payload string) bool {
	norm := strings.ReplaceAll(payload, "\r\n", "\n")
	if !strings.Contains(strings.ToLower(norm), "data:") || !strings.Contains(norm, "\n\n") {
		return false
	}
	blocks := splitSSEBlocks(norm, "")
	if len(blocks) == 0 {
		return false
	}
	for _, blk := range blocks {
		if strings.EqualFold(strings.TrimSpace(blk.data), "[DONE]") {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(blk.data), &obj) != nil || obj == nil {
			return false
		}
	}
	return true
}

func buildConversionPath(dir, src, dst string, streaming bool) string {
	mode := "非流式"
	if streaming {
		mode = "流式 SSE"
	}
	return fmt.Sprintf("%s (%s): %s → %s", dir, mode, src, dst)
}

func buildChain(clientProto, upstreamProto string, streaming bool) ChainInfo {
	isDirect := strings.EqualFold(clientProto, upstreamProto)
	mode := "bridge"
	if isDirect {
		mode = "direct"
	}
	reqNote := "跨协议转换：请求体整体改写为目标协议"
	if isDirect {
		reqNote = "同协议透传：仅替换 model / 校正 stream 与 store 字段"
	}
	stages := []ChainStage{
		{Kind: "client-request", Label: "客户端请求", Protocol: clientProto, Note: "客户端原始请求体", IsBridge: false},
		{Kind: "transform", Label: "请求转换", Protocol: clientProto + " → " + upstreamProto, Function: buildRequestConversionFn(clientProto, upstreamProto), Note: reqNote, IsBridge: !isDirect},
		{Kind: "upstream", Label: "上游处理", Protocol: upstreamProto, Note: "站点按上游协议处理", IsBridge: false},
		{Kind: "transform-response", Label: "响应转换", Protocol: upstreamProto + " → " + clientProto, Function: buildResponseConversionFn(clientProto, upstreamProto, streaming), Note: buildResponseConversionNote(clientProto, upstreamProto, streaming), IsBridge: !isDirect},
		{Kind: "client-response", Label: "客户端响应", Protocol: clientProto, Note: "客户端按入口协议接收", IsBridge: false},
	}
	events := []EventMappingInfo{}
	if streaming && !isDirect {
		events = buildEventMappings(clientProto, upstreamProto)
	}
	return ChainInfo{Mode: mode, Stages: stages, EventMappings: events}
}

func buildRequestConversionFn(client, upstream string) string {
	if strings.EqualFold(client, upstream) {
		if strings.EqualFold(client, "OpenAI") {
			return "ReplaceOpenAiModelAndEnsureStreamUsage"
		}
		return "ReplaceModelName"
	}
	if strings.EqualFold(upstream, "Gemini") {
		if strings.EqualFold(client, "Anthropic") {
			return "BuildGeminiInnerFromAnthropic + WrapGeminiUpstreamBody"
		}
		if strings.EqualFold(client, "Responses") {
			return "BuildGeminiInnerFromResponses + WrapGeminiUpstreamBody"
		}
		return "BuildGeminiInnerFromOpenAi + WrapGeminiUpstreamBody"
	}
	switch {
	case strings.EqualFold(client, "OpenAI") && strings.EqualFold(upstream, "Responses"):
		return "ConvertChatRequestToResponses"
	case strings.EqualFold(client, "Responses") && strings.EqualFold(upstream, "OpenAI"):
		return "ConvertResponsesRequestToChat"
	case strings.EqualFold(client, "Responses") && strings.EqualFold(upstream, "Anthropic"):
		return "BuildAnthropicRequestFromResponses"
	case strings.EqualFold(client, "Anthropic") && strings.EqualFold(upstream, "Responses"):
		return "BuildResponsesRequestFromAnthropic"
	case strings.EqualFold(client, "Anthropic"):
		return "BuildOpenAiRequestFromAnthropic"
	default:
		return "BuildAnthropicRequestFromOpenAi"
	}
}

func buildResponseConversionFn(client, upstream string, streaming bool) string {
	if strings.EqualFold(client, upstream) {
		return "直接透传"
	}
	if strings.EqualFold(upstream, "Gemini") {
		if strings.EqualFold(client, "Anthropic") {
			if streaming {
				return "ConvertGeminiSseChunkToAnthropic"
			}
			return "ConvertGeminiResponseToAnthropic"
		}
		if streaming {
			return "ConvertGeminiSseChunkToOpenAi"
		}
		return "ConvertGeminiResponseToOpenAi"
	}
	switch {
	case strings.EqualFold(client, "OpenAI") && strings.EqualFold(upstream, "Responses"):
		if streaming {
			return "ConvertResponsesStreamingToChat"
		}
		return "ConvertResponsesResponseToChat"
	case strings.EqualFold(client, "Anthropic") && strings.EqualFold(upstream, "Responses"):
		if streaming {
			return "BuildAnthropicStreamFromResponses"
		}
		return "BuildAnthropicResponseFromResponses"
	case strings.EqualFold(client, "Responses") && strings.EqualFold(upstream, "Anthropic"):
		if streaming {
			return "BuildResponsesStreamFromAnthropic"
		}
		return "BuildResponsesResponseFromAnthropic"
	case strings.EqualFold(client, "Anthropic"):
		if streaming {
			return "BuildAnthropicStreamingResponseFromOpenAi"
		}
		return "BuildAnthropicResponseFromOpenAi"
	default:
		if streaming {
			return "BuildOpenAiStreamingResponseFromAnthropic"
		}
		return "BuildOpenAiResponseFromAnthropic"
	}
}

func buildResponseConversionNote(client, upstream string, streaming bool) string {
	if strings.EqualFold(client, upstream) {
		return "同协议透传：上游响应原样返回客户端"
	}
	if strings.EqualFold(client, "Responses") && strings.EqualFold(upstream, "Anthropic") {
		return "Anthropic → Responses 直转：thinking 签名经 encrypted_content 桥接载体保留"
	}
	if streaming {
		return "流式：逐事件转换（下方为事件对应关系）"
	}
	return "非流式：响应体整体改写为客户端协议"
}

func buildEventMappings(client, upstream string) []EventMappingInfo {
	switch {
	case strings.EqualFold(client, "OpenAI") && strings.EqualFold(upstream, "Responses"):
		return []EventMappingInfo{
			{SourceEvent: "response.created", TargetEvent: "chat.completion.chunk", Note: "首块：role=assistant"},
			{SourceEvent: "response.output_text.delta", TargetEvent: "chat.completion.chunk", Note: "delta.content"},
			{SourceEvent: "response.reasoning_summary_text.delta", TargetEvent: "chat.completion.chunk", Note: "delta.reasoning_content"},
			{SourceEvent: "response.function_call_arguments.delta", TargetEvent: "chat.completion.chunk", Note: "delta.tool_calls"},
			{SourceEvent: "response.completed", TargetEvent: "chat.completion.chunk + [DONE]", Note: "finish_reason + usage"},
		}
	case strings.EqualFold(client, "Anthropic") && strings.EqualFold(upstream, "Responses"):
		return []EventMappingInfo{
			{SourceEvent: "response.created", TargetEvent: "message_start", Note: "会话起始"},
			{SourceEvent: "response.output_item.added", TargetEvent: "content_block_start", Note: "text → 文本块；function_call → tool_use"},
			{SourceEvent: "response.output_text.delta", TargetEvent: "content_block_delta", Note: "delta.type=text_delta"},
			{SourceEvent: "response.reasoning_summary_text.delta", TargetEvent: "content_block_delta", Note: "delta.type=thinking_delta"},
			{SourceEvent: "response.function_call_arguments.delta", TargetEvent: "content_block_delta", Note: "delta.type=input_json_delta"},
			{SourceEvent: "response.completed", TargetEvent: "message_delta + message_stop", Note: "stop_reason + 结束"},
		}
	case strings.EqualFold(client, "Anthropic") && strings.EqualFold(upstream, "OpenAI"):
		return []EventMappingInfo{
			{SourceEvent: "chat.completion.chunk（首块）", TargetEvent: "message_start", Note: "会话起始 + usage"},
			{SourceEvent: "chat.completion.chunk（delta.content）", TargetEvent: "content_block_delta", Note: "delta.type=text_delta"},
			{SourceEvent: "chat.completion.chunk（delta.reasoning_content）", TargetEvent: "content_block_delta", Note: "delta.type=thinking_delta"},
			{SourceEvent: "chat.completion.chunk（delta.tool_calls）", TargetEvent: "content_block_start + content_block_delta", Note: "tool_use + input_json_delta"},
			{SourceEvent: "[DONE]", TargetEvent: "message_delta + message_stop", Note: "stop_reason + 结束"},
		}
	case strings.EqualFold(client, "OpenAI") && strings.EqualFold(upstream, "Anthropic"):
		return []EventMappingInfo{
			{SourceEvent: "message_start", TargetEvent: "chat.completion.chunk", Note: "首块：role=assistant"},
			{SourceEvent: "content_block_delta（text_delta）", TargetEvent: "chat.completion.chunk", Note: "delta.content"},
			{SourceEvent: "content_block_delta（thinking_delta）", TargetEvent: "chat.completion.chunk", Note: "delta.reasoning_content"},
			{SourceEvent: "content_block_start + content_block_delta（input_json_delta）", TargetEvent: "chat.completion.chunk", Note: "delta.tool_calls"},
			{SourceEvent: "message_delta", TargetEvent: "chat.completion.chunk", Note: "finish_reason"},
			{SourceEvent: "message_stop", TargetEvent: "[DONE]", Note: "流结束"},
		}
	case strings.EqualFold(client, "OpenAI") && strings.EqualFold(upstream, "Gemini"):
		return []EventMappingInfo{
			{SourceEvent: "generateContent (parts.text)", TargetEvent: "chat.completion.chunk", Note: "delta.content"},
			{SourceEvent: "generateContent (parts.thought)", TargetEvent: "chat.completion.chunk", Note: "delta.reasoning_content (深度思考)"},
			{SourceEvent: "generateContent (parts.functionCall)", TargetEvent: "chat.completion.chunk", Note: "delta.tool_calls"},
			{SourceEvent: "generateContent (usageMetadata)", TargetEvent: "chat.completion.chunk", Note: "usage (promptTokenCount / candidatesTokenCount)"},
			{SourceEvent: "generateContent (finishReason)", TargetEvent: "chat.completion.chunk + [DONE]", Note: "finish_reason"},
		}
	case strings.EqualFold(client, "Anthropic") && strings.EqualFold(upstream, "Gemini"):
		return []EventMappingInfo{
			{SourceEvent: "generateContent (parts.text)", TargetEvent: "content_block_delta", Note: "delta.type=text_delta"},
			{SourceEvent: "generateContent (parts.thought)", TargetEvent: "content_block_delta", Note: "delta.type=thinking_delta"},
			{SourceEvent: "generateContent (parts.functionCall)", TargetEvent: "content_block_start + content_block_delta", Note: "tool_use + input_json_delta"},
			{SourceEvent: "generateContent (usageMetadata)", TargetEvent: "message_delta", Note: "usage (input_tokens / output_tokens)"},
			{SourceEvent: "generateContent (finishReason)", TargetEvent: "message_delta + message_stop", Note: "stop_reason + 结束"},
		}
	default:
		return []EventMappingInfo{
			{SourceEvent: upstream + " SSE", TargetEvent: client + " SSE", Note: "状态机流式桥接"},
		}
	}
}

func extractInputSummary(dir, src string, streaming bool, payload, eventName string) map[string]any {
	sum := map[string]any{
		"direction": dir,
		"protocol":  src,
		"streaming": streaming,
		"bytes":     len(payload),
	}
	if eventName != "" {
		sum["eventName"] = eventName
	}
	var obj map[string]any
	if json.Unmarshal([]byte(payload), &obj) == nil && obj != nil {
		if m, ok := obj["model"].(string); ok {
			sum["model"] = m
		}
		if msgs, ok := obj["messages"].([]any); ok {
			sum["messageCount"] = len(msgs)
		}
		if inp, ok := obj["input"].([]any); ok {
			sum["inputItemCount"] = len(inp)
		}
	}
	return sum
}

func getFieldMappings(src, dst string) []FieldMappingInfo {
	if src == dst {
		return []FieldMappingInfo{{Source: "*", Target: "*", Note: "同协议透传保留原始结构"}}
	}
	return []FieldMappingInfo{
		{Source: "model", Target: "model", Note: "按站点映射重写远端模型名"},
		{Source: "messages/input", Target: "messages/input/contents", Note: src + " → " + dst + " 上下文语义映射"},
	}
}

func getMissingFields(dir, src string, streaming bool, payload string) []string {
	if streaming || dir != "request" {
		return []string{}
	}
	var obj map[string]any
	if json.Unmarshal([]byte(payload), &obj) != nil || obj == nil {
		return []string{}
	}
	var missing []string
	if _, ok := obj["model"]; !ok {
		missing = append(missing, "model")
	}
	if (src == "OpenAI" || src == "Anthropic") && obj["messages"] == nil {
		missing = append(missing, "messages")
	}
	if src == "Responses" && obj["input"] == nil {
		missing = append(missing, "input")
	}
	if src == "Gemini" && obj["contents"] == nil {
		missing = append(missing, "contents")
	}
	return missing
}
