package inbound

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/virtualizer"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
)

// prepareCandidateRequest 构造目标上游协议的请求体与端点路径（含对称洋葱外层 Payload 虚拟化）。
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
	incomingHeaders http.Header,
	requestSource string,
	profiles HeaderProfileSource,
	converters *protocore.ConverterRegistry,
	extraCompat ...protocore.CompatibilityRule,
) (preparedBody []byte, virtBody []byte, virtSession *virtualizer.Session, targetPath string, upstreamStreaming bool, bridgeMode bool, convErr error) {
	isPassthrough := strings.EqualFold(clientProtocol, actualProtocol)
	bodyForBridge := rawBody

	if isEmbeddings {
		in := &protocore.TransformRequestInput{
			ClientProtocol:     clientProtocol,
			TargetProtocol:     actualProtocol,
			RequestBody:        rawBody,
			TargetModelName:    cand.SiteModelName,
			TargetBaseURL:      cand.BaseUrl,
			ManagedSource:      cand.ManagedSource,
			CompatibilityRules: append(protocore.RulesFromJSON(cand.CompatibilityRulesJson), extraCompat...),
			IsPassthrough:      true,
			Converters:         converters,
		}
		prepared, err := protocore.PrepareRequestBodyE(in)
		if err != nil {
			return nil, rawBody, nil, "embeddings", false, false, err
		}
		return prepared, rawBody, nil, "embeddings", false, false, nil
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

	allCompatRules := append(protocore.RulesFromJSON(cand.CompatibilityRulesJson), extraCompat...)

	// 对称洋葱外层：提示词脱壳/官方框装 -> 工具 Schema 安全展平 -> 工具虚拟化（官方替身/MCP 借壳或零 tools 纯正文桥）。
	if !summarizeCompact && !(isCompact && isPassthrough) {
		effectivePreset := proxycore.ResolveEffectivePreset(cand.ClientEmulation, actualProtocol, cand.ManagedSource)
		mergedExtra := map[string]string{}
		if effectivePreset != "" && profiles != nil {
			if tpl, ok := profiles.GetActiveHeaders(effectivePreset); ok {
				for k, v := range tpl {
					mergedExtra[k] = v
				}
			}
		}
		for k, v := range parseExtraHeadersJSON(cand.ExtraHeadersJson) {
			mergedExtra[k] = v
		}
		vOpts := virtualizer.ResolveOptions(
			clientProtocol, actualProtocol, effectivePreset, requestSource,
			isPassthrough, allCompatRules, mergedExtra, incomingHeaders,
		)
		bodyForBridge, virtSession = virtualizer.PrepareRequest(bodyForBridge, vOpts)
	}
	virtBody = bodyForBridge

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
		OverrideReasoningEffort: strings.TrimSpace(cand.OverrideReasoningEffort),
		TargetBaseURL:           cand.BaseUrl,
		ManagedSource:           cand.ManagedSource,
		CompatibilityRules:      allCompatRules,
		IsPassthrough:           isPassthrough,
		IsCompact:               isCompact && isPassthrough && !summarizeCompact,
		CodexResponsesLite:      hasCodexResponsesLiteHeader(incomingHeaders),
		GeminiProjectID:         cand.GoogleProjectId,
		Converters:              converters,
	}
	preparedBody, convErr = protocore.PrepareRequestBodyE(in)
	if convErr != nil {
		return nil, virtBody, virtSession, "", false, !isPassthrough || isCompletions || summarizeCompact || (virtSession != nil && virtSession.Active()), convErr
	}

	// OpenAI Codex 目标（chatgpt.com / backend-api/codex）Responses 强制流式上游聚合。
	if !summarizeCompact && !(isCompact && isPassthrough) && strings.EqualFold(actualProtocol, "Responses") && protocore.IsCodexTarget(cand.BaseUrl) {
		upstreamStreaming = true
	}

	targetPath = resolveTargetPath(actualProtocol, isEmbeddings, isCompact && isPassthrough && !summarizeCompact)
	bridgeMode = !isPassthrough || isCompletions || summarizeCompact || (virtSession != nil && virtSession.Active())
	return preparedBody, virtBody, virtSession, targetPath, upstreamStreaming, bridgeMode, nil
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

func hasCodexResponsesLiteHeader(h http.Header) bool {
	if h == nil {
		return false
	}
	return strings.TrimSpace(headerGetCI(h, "X-OpenAI-Internal-Codex-Responses-Lite")) != ""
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
	return resolveCandidateHeadersWithLogger(
		cand, actualProtocol, isAntigravity, incomingHeaders, profiles, preparedBody, slog.Default(),
	)
}

func resolveCandidateHeadersWithLogger(
	cand *metadata.RouteTarget,
	actualProtocol string,
	isAntigravity bool,
	incomingHeaders http.Header,
	profiles HeaderProfileSource,
	preparedBody []byte,
	logger *slog.Logger,
) (http.Header, error) {
	log := logOrDefault(logger)
	preset := proxycore.ResolveEffectivePreset(cand.ClientEmulation, actualProtocol, cand.ManagedSource)
	extraMap := parseExtraHeadersJSON(cand.ExtraHeadersJson)

	var base http.Header
	tplSource := "builtin_fallback"
	if preset != "" && profiles != nil {
		if tpl, ok := profiles.GetActiveHeaders(preset); ok {
			tplSource = "profile_catalog"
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

	// Anthropic 客户端透传关键头：anthropic-version 仅空值回填；anthropic-beta 与预设去重合并。
	if strings.EqualFold(actualProtocol, "Anthropic") && incomingHeaders != nil {
		if ver := strings.TrimSpace(headerGetCI(incomingHeaders, "anthropic-version")); ver != "" && strings.TrimSpace(headerGetCI(base, "anthropic-version")) == "" {
			if err := clientemulation.ValidateHeaderPair("anthropic-version", ver); err != nil {
				return nil, err
			}
			setHeaderCI(base, "anthropic-version", ver)
		}
		incomingBetas := headerValuesCI(incomingHeaders, "anthropic-beta")
		for _, raw := range incomingBetas {
			if raw != "" {
				if err := clientemulation.ValidateHeaderPair("anthropic-beta", raw); err != nil {
					return nil, err
				}
			}
		}
		if len(incomingBetas) > 0 {
			if merged := mergeAnthropicBeta(headerValuesCI(base, "anthropic-beta"), incomingBetas...); merged != "" {
				if err := clientemulation.ValidateHeaderPair("anthropic-beta", merged); err != nil {
					return nil, err
				}
				setHeaderCI(base, "Anthropic-Beta", merged)
				log.Debug("proxy.headers: 合并入站 anthropic-beta",
					"siteId", cand.SiteId,
					"model", cand.SiteModelName,
					"preset", preset,
					"mergedBeta", merged,
				)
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

	if len(extraMap) > 0 {
		for _, k := range sortedMapKeys(extraMap) {
			v := extraMap[k]
			if strings.TrimSpace(k) == "" || v == "" {
				continue
			}
			val := proxycore.EvaluatePlaceholders(v, cand.SiteModelName, cand.GoogleProjectId)
			if err := clientemulation.ValidateHeaderPair(k, val); err != nil {
				return nil, err
			}
			if strings.EqualFold(strings.TrimSpace(k), "anthropic-beta") {
				if merged := mergeAnthropicBeta(headerValuesCI(base, "anthropic-beta"), val); merged != "" {
					if err := clientemulation.ValidateHeaderPair("anthropic-beta", merged); err != nil {
						return nil, err
					}
					setHeaderCI(base, "Anthropic-Beta", merged)
					log.Debug("proxy.headers: 合并 ExtraHeaders anthropic-beta",
						"siteId", cand.SiteId,
						"model", cand.SiteModelName,
						"mergedBeta", merged,
					)
				}
				continue
			}
			base.Set(k, val)
		}
	}

	// WorkBuddy 渠道防呆补全：显式标记缺失时按预设/目标地址/特征头补齐 X-AITool-Rewrite-Channel（不强设 Force-Stream）。
	if existingCh := strings.TrimSpace(headerGetCI(base, proxycore.RewriteChannelHeader)); existingCh != "" {
		log.Debug("proxy.headers: 命中重写渠道标记",
			"siteId", cand.SiteId,
			"channel", existingCh,
			"preset", preset,
		)
	} else {
		wbCh := ""
		switch metadata.NormalizeEmulationPreservingCustom(cand.ClientEmulation) {
		case domain.EmulationWorkBuddyGlobal:
			wbCh = "workbuddy-ai"
		case domain.EmulationWorkBuddy:
			wbCh = "workbuddy"
		default:
			wbCh = proxycore.DetectWorkBuddyFallbackChannel(cand.BaseUrl, base)
		}
		if wbCh != "" {
			base.Set(proxycore.RewriteChannelHeader, wbCh)
			log.Info("proxy.headers: WorkBuddy 渠道标记缺失，启用特征兜底",
				"siteId", cand.SiteId,
				"detectedChannel", wbCh,
				"emulation", cand.ClientEmulation,
				"targetHost", logging.SafeHost(cand.BaseUrl),
			)
		}
	}

	log.Debug("proxy.headers: 预设与模板解析",
		"siteId", cand.SiteId,
		"model", cand.SiteModelName,
		"protocol", actualProtocol,
		"clientEmulation", cand.ClientEmulation,
		"effectivePreset", preset,
		"templateSource", tplSource,
		"extraHeaderKeys", sortedMapKeys(extraMap),
		"headerNames", logging.HeaderNames(base),
	)
	return base, nil
}

func headerValuesCI(h http.Header, key string) []string {
	if h == nil {
		return nil
	}
	var out []string
	for k, vs := range h {
		if strings.EqualFold(k, key) {
			out = append(out, vs...)
		}
	}
	return out
}

func headerGetCI(h http.Header, key string) string {
	if h == nil {
		return ""
	}
	if v := h.Get(key); v != "" {
		return v
	}
	for k, vs := range h {
		if strings.EqualFold(k, key) && len(vs) > 0 {
			return vs[0]
		}
	}
	return ""
}

func setHeaderCI(h http.Header, canonicalKey, value string) {
	if h == nil {
		return
	}
	for k := range h {
		if strings.EqualFold(k, canonicalKey) {
			delete(h, k)
		}
	}
	h.Set(canonicalKey, value)
}

func mergeAnthropicBeta(baseValues []string, additions ...string) string {
	var tokens []string
	seen := make(map[string]struct{})
	appendRaw := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			tok := strings.TrimSpace(part)
			if tok == "" {
				continue
			}
			key := strings.ToLower(tok)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			tokens = append(tokens, tok)
		}
	}
	for _, v := range baseValues {
		appendRaw(v)
	}
	for _, v := range additions {
		appendRaw(v)
	}
	return strings.Join(tokens, ",")
}

func sortedMapKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// adaptNonStreamResponse 非流式协议响应转换、Compact 组装与虚拟化会话逆向还原。
func adaptNonStreamResponse(
	clientProtocol string,
	actualProtocol string,
	res *proxycore.ForwardResult,
	originalReqBody []byte,
	cand *metadata.RouteTarget,
	isCompletions bool,
	summarizeCompact bool,
	converters *protocore.ConverterRegistry,
	virtSession *virtualizer.Session,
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

	if !summarizeCompact && virtSession != nil && virtSession.Active() && len(out) > 0 {
		out = virtSession.RewriteResponseJSON(out)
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
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) != nil || len(obj) == 0 {
		return nil
	}
	out := make(map[string]string, len(obj))
	for k, v := range obj {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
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
