package inbound

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
)

// prepareCandidateRequest 构造目标上游协议的请求体与端点路径。
func prepareCandidateRequest(
	clientProtocol string,
	actualProtocol string,
	rawBody []byte,
	cand *metadata.RouteTarget,
	enableStreaming bool,
	reasoningEffort string,
	isEmbeddings bool,
	isCompletions bool,
	isCompact bool,
	summarizeCompact bool,
	plainSummary bool,
	converters *protocore.ConverterRegistry,
	extraCompat ...protocore.CompatibilityRule,
) (preparedBody []byte, targetPath string, upstreamStreaming bool, bridgeMode bool, convErr error) {
	isPassthrough := strings.EqualFold(clientProtocol, actualProtocol)
	bodyForBridge := rawBody

	if isEmbeddings {
		in := &protocore.TransformRequestInput{
			ClientProtocol:     clientProtocol,
			TargetProtocol:     actualProtocol,
			RequestBody:        rawBody,
			TargetModelName:    cand.SiteModelName,
			TargetBaseURL:      cand.BaseUrl,
			CompatibilityRules: append(protocore.RulesFromJSON(cand.CompatibilityRulesJson), extraCompat...),
			IsPassthrough:      true,
			Converters:         converters,
		}
		prepared, err := protocore.PrepareRequestBodyE(in)
		if err != nil {
			return nil, "embeddings", false, false, err
		}
		return prepared, "embeddings", false, false, nil
	}

	// Legacy /v1/completions 先规整为 Chat 请求再参与路由协议矩阵转换。
	if isCompletions && strings.EqualFold(clientProtocol, "OpenAI") {
		if converted := convertLegacyCompletionsRequestToChat(rawBody, cand.SiteModelName, enableStreaming); len(converted) > 0 {
			bodyForBridge = converted
		}
	}

	// 非 passthrough 压缩端点：展开本地压缩标记后再走摘要改写。
	if converters != nil && converters.Compact != nil && !(isCompact && isPassthrough) {
		if expanded := converters.Compact.ExpandLocalCompact(bodyForBridge); len(expanded) > 0 {
			bodyForBridge = expanded
		}
	}

	upstreamStreaming = enableStreaming
	if summarizeCompact && converters != nil && converters.Compact != nil {
		upstreamStreaming = false
		var summaryBody []byte
		var err error
		if plainSummary && converters.Compact.PreparePlainSummary != nil {
			summaryBody, err = converters.Compact.PreparePlainSummary(bodyForBridge)
		} else if converters.Compact.PrepareCompactSummary != nil {
			summaryBody, err = converters.Compact.PrepareCompactSummary(bodyForBridge)
		}
		if err == nil && len(summaryBody) > 0 {
			bodyForBridge = summaryBody
		}
	} else if isCompact && isPassthrough {
		upstreamStreaming = false
	}

	in := &protocore.TransformRequestInput{
		ClientProtocol:          clientProtocol,
		TargetProtocol:          actualProtocol,
		RequestBody:             bodyForBridge,
		TargetModelName:         cand.SiteModelName,
		EnableStreaming:         upstreamStreaming,
		OverrideReasoningEffort: firstNonEmptyStr(cand.OverrideReasoningEffort, reasoningEffort),
		TargetBaseURL:           cand.BaseUrl,
		CompatibilityRules:      append(protocore.RulesFromJSON(cand.CompatibilityRulesJson), extraCompat...),
		IsPassthrough:           isPassthrough,
		IsCompact:               isCompact && isPassthrough && !summarizeCompact,
		GeminiProjectID:         cand.GoogleProjectId,
		Converters:              converters,
	}
	preparedBody, convErr = protocore.PrepareRequestBodyE(in)
	if convErr != nil {
		return nil, "", false, !isPassthrough || isCompletions || summarizeCompact, convErr
	}

	// OpenAI Codex 目标（chatgpt.com / backend-api/codex）Responses 强制流式上游聚合。
	if !summarizeCompact && !(isCompact && isPassthrough) && strings.EqualFold(actualProtocol, "Responses") && protocore.IsCodexTarget(cand.BaseUrl) {
		upstreamStreaming = true
	}

	targetPath = resolveTargetPath(actualProtocol, isEmbeddings, isCompact && isPassthrough && !summarizeCompact)
	bridgeMode = !isPassthrough || isCompletions || summarizeCompact
	return preparedBody, targetPath, upstreamStreaming, bridgeMode, nil
}

func resolveTargetPath(actualProtocol string, isEmbeddings, isRemoteCompact bool) string {
	switch strings.ToLower(strings.TrimSpace(actualProtocol)) {
	case "anthropic":
		return "messages"
	case "responses":
		if isRemoteCompact {
			return "responses/compact"
		}
		return "responses"
	case "gemini":
		return "v1internal:streamGenerateContent?alt=sse"
	default:
		if isEmbeddings {
			return "embeddings"
		}
		return "chat/completions"
	}
}

var codexResponsesForwardHeaders = []string{
	"Version",
	"X-Codex-Beta-Features",
	"X-Codex-Turn-Metadata",
	"X-Client-Request-Id",
	"X-Codex-Window-Id",
	"Thread-Id",
	"Session-Id",
	"Conversation_id",
	"X-Openai-Internal-Codex-Responses-Lite",
}

// resolveCandidateHeaders 构建目标上游请求头（模板目录 -> 内置预设 -> Codex 会话头 -> 候选 ExtraHeaders）。
func resolveCandidateHeaders(
	cand *metadata.RouteTarget,
	actualProtocol string,
	isAntigravity bool,
	incomingHeaders http.Header,
	profiles HeaderProfileSource,
	preparedBody []byte,
) (http.Header, error) {
	preset := proxycore.ResolveEffectivePreset(cand.ClientEmulation, actualProtocol, cand.ManagedSource)
	extraMap := parseExtraHeadersJSON(cand.ExtraHeadersJson)

	var base http.Header
	if preset != "" && profiles != nil {
		if tpl, ok := profiles.GetActiveHeaders(preset); ok {
			base = make(http.Header, len(tpl))
			for k, v := range tpl {
				evaluated := proxycore.EvaluatePlaceholders(v, cand.SiteModelName, cand.GoogleProjectId)
				if evaluated != "" {
					if err := clientemulation.ValidateHeaderPair(k, evaluated); err != nil {
						return nil, err
					}
					base.Set(k, evaluated)
				}
			}
		}
	}
	if base == nil {
		var err error
		base, err = proxycore.ResolveHeaders(preset, nil, cand.SiteModelName, cand.GoogleProjectId, isAntigravity)
		if err != nil {
			return nil, err
		}
	}

	// Anthropic 客户端透传关键头（如 anthropic-version / anthropic-beta），且不覆盖显式配置。
	if strings.EqualFold(actualProtocol, "Anthropic") && incomingHeaders != nil {
		for _, h := range []string{"anthropic-version", "anthropic-beta"} {
			if val := strings.TrimSpace(incomingHeaders.Get(h)); val != "" && base.Get(h) == "" {
				if err := clientemulation.ValidateHeaderPair(h, val); err != nil {
					return nil, err
				}
				base.Set(h, val)
			}
		}
	}

	// Codex Responses：透传 Codex CLI 会话白名单头，并将 prompt_cache_key 写入 Session-Id。
	if strings.EqualFold(cand.ManagedSource, "Codex") && strings.EqualFold(actualProtocol, "Responses") {
		if incomingHeaders != nil {
			for _, h := range codexResponsesForwardHeaders {
				if val := strings.TrimSpace(incomingHeaders.Get(h)); val != "" {
					if err := clientemulation.ValidateHeaderPair(h, val); err != nil {
						return nil, err
					}
					base.Set(h, val)
				}
			}
		}
		if key := extractPromptCacheKey(preparedBody); key != "" {
			if err := clientemulation.ValidateHeaderPair("Session-Id", key); err != nil {
				return nil, err
			}
			base.Set("Session-Id", key)
		}
	}

	for k, v := range extraMap {
		if strings.TrimSpace(k) != "" && v != "" {
			val := proxycore.EvaluatePlaceholders(v, cand.SiteModelName, cand.GoogleProjectId)
			if err := clientemulation.ValidateHeaderPair(k, val); err != nil {
				return nil, err
			}
			base.Set(k, val)
		}
	}
	return base, nil
}

// adaptNonStreamResponse 非流式协议响应转换与 Compact 组装。
func adaptNonStreamResponse(
	clientProtocol string,
	actualProtocol string,
	res *proxycore.ForwardResult,
	originalReqBody []byte,
	cand *metadata.RouteTarget,
	isCompletions bool,
	summarizeCompact bool,
	converters *protocore.ConverterRegistry,
) ([]byte, bool, string) {
	if res == nil || !res.Success {
		if res == nil {
			return nil, false, "forward returned nil"
		}
		return res.Body, false, res.ErrorMessage
	}
	isPassthrough := strings.EqualFold(clientProtocol, actualProtocol)
	out := res.Body

	if !isPassthrough || summarizeCompact {
		targetClient := clientProtocol
		if summarizeCompact {
			targetClient = "Responses"
		}
		if converters != nil && converters.AdaptResponse != nil && !strings.EqualFold(targetClient, actualProtocol) {
			adapted, err := converters.AdaptResponse(
				targetClient, actualProtocol, res.Body, false,
				cand.SiteModelName, res.InputTokens, res.CachedTokens, res.OutputTokens, originalReqBody,
			)
			if err != nil || len(adapted) == 0 {
				msg := "upstream response protocol conversion failed"
				if err != nil {
					msg = err.Error()
				}
				return nil, false, msg
			}
			out = adapted
		}
		if summarizeCompact && converters != nil && converters.Compact != nil && converters.Compact.BuildCompactResponse != nil {
			compacted, err := converters.Compact.BuildCompactResponse(out)
			if err != nil || len(compacted) == 0 {
				return nil, false, "Compaction produced no complete summary."
			}
			out = compacted
		}
	}

	if isCompletions && converters != nil && converters.ChatResponseToComp != nil {
		if legacy := converters.ChatResponseToComp(out); len(legacy) > 0 {
			out = legacy
		}
	}
	return out, true, ""
}

// convertLegacyCompletionsRequestToChat Legacy /v1/completions JSON 转 Chat Completions 请求。
func convertLegacyCompletionsRequestToChat(raw []byte, targetModel string, streaming bool) []byte {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return nil
	}
	prompt := ""
	switch v := root["prompt"].(type) {
	case string:
		prompt = v
	case []any:
		var parts []string
		for _, item := range v {
			if s, ok := item.(string); ok {
				parts = append(parts, s)
			}
		}
		prompt = strings.Join(parts, "\n")
	}
	chat := map[string]any{
		"model": firstNonEmptyStr(targetModel, stringValue(root["model"])),
		"messages": []any{
			map[string]any{"role": "user", "content": prompt},
		},
		"stream": streaming,
	}
	for _, k := range []string{"max_tokens", "temperature", "top_p", "stop", "seed", "user", "stream_options", "n", "presence_penalty", "frequency_penalty", "logprobs", "logit_bias"} {
		if v, has := root[k]; has && v != nil {
			chat[k] = v
		}
	}
	b, err := json.Marshal(chat)
	if err != nil {
		return nil
	}
	return b
}

func extractPromptCacheKey(body []byte) string {
	var root struct {
		PromptCacheKey string `json:"prompt_cache_key"`
	}
	if json.Unmarshal(body, &root) != nil {
		return ""
	}
	return strings.TrimSpace(root.PromptCacheKey)
}

func rewriteModelField(raw []byte, modelName string) []byte {
	if strings.TrimSpace(modelName) == "" {
		return raw
	}
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return raw
	}
	root["model"] = modelName
	out, err := json.Marshal(root)
	if err != nil {
		return raw
	}
	return out
}

func parseExtraHeadersJSON(raw string) map[string]string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var m map[string]string
	if json.Unmarshal([]byte(raw), &m) == nil {
		return m
	}
	return nil
}

func isCompactShapeFailure(res *proxycore.ForwardResult) bool {
	if res == nil {
		return false
	}
	switch res.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return true
	}
	return res.StatusCode >= 200 && res.StatusCode < 300 && !res.Success
}
