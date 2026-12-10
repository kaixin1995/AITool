package gemini

// v1internal 上游封套（对齐 .NET WrapGeminiUpstreamBody + ApplyAntigravityCliWrap +
// ApplyAntigravityUserFraming + MapAntigravityModelEnum）。
// Antigravity 封套顶层键序按官方抓包固定：project → requestId → model → userAgent → requestType → request，
// 以 bytes.Buffer 手工按序拼接（字节级对齐，防上游键序指纹检测）；labels 九键由 map 序列化天然字母序。

import (
	crand "crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// MapAntigravityModelEnum 已验证的模型 slug → 内部枚举映射（未验证保留 slug）。
func MapAntigravityModelEnum(modelSlug string) string {
	if modelSlug == "" {
		return "MODEL_PLACEHOLDER_UNSPECIFIED"
	}
	trimmed := strings.ToLower(strings.TrimSpace(modelSlug))
	if trimmed == "gemini-4-neon-high" {
		return "MODEL_PLACEHOLDER_M532"
	}
	return modelSlug
}

// WrapGeminiUpstreamBody 内层请求 → 最终上游请求体（{model, project, request} 封套）。
func WrapGeminiUpstreamBody(body []byte, model, projectID string, isAntigravity bool) ([]byte, error) {
	var inner map[string]any
	if unmarshalJSON(body, &inner) != nil || inner == nil {
		return body, nil
	}
	return wrapGeminiUpstreamBodyNode(inner, model, projectID, isAntigravity)
}

func wrapGeminiUpstreamBodyNode(inner map[string]any, model, projectID string, isAntigravity bool) ([]byte, error) {
	upstreamModel := model
	antigravityRequestID := ""
	if isAntigravity {
		// Antigravity 模型别名与废弃对齐（fetchAvailableModels / deprecatedModelIds）。
		lower := strings.ToLower(upstreamModel)
		if lower == "gemini-3.7-flash-high" || lower == "gemini-3.7-flash" {
			upstreamModel = "gemini-3.7-flash-tiered"
		} else if lower == "gemini-3.1-pro-high" {
			upstreamModel = "gemini-pro-agent"
		}
		// 指纹对齐：trajectoryId 同请求内与 labels/requestId 一致；step 取用户轮数（≥1）。
		trajectoryID := newUUID()
		step := countGeminiUserTurns(inner)
		if step < 1 {
			step = 1
		}
		if err := applyAntigravityCliWrap(inner, upstreamModel, trajectoryID, step); err != nil {
			return nil, err
		}
		antigravityRequestID = fmt.Sprintf("agent/%s/%d/%s/%d", newUUID(), time.Now().UnixMilli(), trajectoryID, step)
	}

	if isAntigravity {
		// 封套键序对齐官方抓包：project → requestId → model → userAgent → requestType → request。
		var sb strings.Builder
		sb.WriteByte('{')
		first := true
		sep := func() {
			if !first {
				sb.WriteByte(',')
			}
			first = false
		}
		if strings.TrimSpace(projectID) != "" {
			sep()
			sb.WriteString(`"project":`)
			sb.Write(mustJSON(projectID))
		}
		sep()
		sb.WriteString(`"requestId":`)
		sb.Write(mustJSON(antigravityRequestID))
		sep()
		sb.WriteString(`"model":`)
		sb.Write(mustJSON(upstreamModel))
		sep()
		sb.WriteString(`"userAgent":"antigravity"`)
		sep()
		requestType := "agent"
		if strings.Contains(strings.ToLower(upstreamModel), "image") {
			requestType = "image_gen"
		}
		sb.WriteString(`"requestType":`)
		sb.Write(mustJSON(requestType))
		sep()
		sb.WriteString(`"request":`)
		sb.Write(mustJSON(inner))
		sb.WriteByte('}')
		return []byte(sb.String()), nil
	}

	// 非 Antigravity 历史上游保持纯封套（.NET 插入序 model → request → project）。
	stripOrphanGeminiToolConfig(inner, "upstream_wrap", upstreamModel)
	var sb strings.Builder
	sb.WriteString(`{"model":`)
	sb.Write(mustJSON(upstreamModel))
	sb.WriteString(`,"request":`)
	sb.Write(mustJSON(inner))
	if strings.TrimSpace(projectID) != "" {
		sb.WriteString(`,"project":`)
		sb.Write(mustJSON(projectID))
	}
	sb.WriteByte('}')
	return []byte(sb.String()), nil
}

// applyAntigravityCliWrap CLI 封套：移除 CLI 不发送字段、注入 sessionId/labels、
// toolConfig 默认 VALIDATED、opus/sonnet 系列剥离末尾 model 消息。
func applyAntigravityCliWrap(inner map[string]any, model, trajectoryID string, step int) error {
	delete(inner, "safetySettings")
	if config, isObj := inner["generationConfig"].(map[string]any); isObj {
		// 指纹对齐（官方 CLI 抓包）：generationConfig 仅含 maxOutputTokens / thinkingConfig
		//（结构化输出的 responseMimeType/responseSchema 为功能字段，保留）。
		for _, key := range []string{"stopSequences", "presencePenalty", "frequencyPenalty",
			"temperature", "topP", "topK", "seed", "candidateCount"} {
			delete(config, key)
		}
		config["maxOutputTokens"] = 262144

		if geminiUsesThinkingLevel(model) {
			// 归一/effort 覆盖已选出支持等级；不回退旧 CLI -1 预算哨兵。
			normalizeGeminiThinking(inner, model)
			if thinking, tObj := config["thinkingConfig"].(map[string]any); tObj {
				delete(thinking, "thinkingBudget")
			}
		} else if budgetThinking, tObj := config["thinkingConfig"].(map[string]any); tObj {
			delete(budgetThinking, "thinkingLevel")
		}
	}

	// 指纹对齐：官方身份词占据 systemInstruction；客户端 system 前置进首条用户文本。
	applyAntigravityUserFraming(inner)

	// sessionId：复用已有值，否则用首条用户文本哈希生成（对齐 gcli2api）。
	sessionID := str(inner["sessionId"])
	if strings.TrimSpace(sessionID) == "" {
		firstUserText := extractFirstGeminiUserText(inner["contents"])
		if firstUserText != "" {
			sessionID = sha256SessionID(firstUserText)
		} else {
			sessionID = newRandomInt64String()
		}
	}
	inner["sessionId"] = sessionID

	usedClaude := "false"
	if strings.Contains(strings.ToLower(model), "claude") {
		usedClaude = "true"
	}
	usedNonGemini := "false"
	if !strings.Contains(strings.ToLower(model), "gemini") {
		usedNonGemini = "true"
	}
	// labels 全量 9 键（map 序列化天然字母序，与官方抓包键序一致）。
	inner["labels"] = map[string]any{
		"cascade_id":               trajectoryID,
		"last_step_index":          fmt.Sprintf("%d", step-1),
		"model_enum":               MapAntigravityModelEnum(model),
		"request_id":               fmt.Sprintf("%s-%d", trajectoryID, step-1),
		"root_cascade_id":          trajectoryID,
		"trajectory_id":            trajectoryID,
		"used_claude":              usedClaude,
		"used_claude_conservative": usedClaude,
		"used_non_gemini_model":    usedNonGemini,
	}

	// toolConfig：无有效 tools 时清理孤儿 toolConfig；否则客户端显式 tool_choice 映射出的配置保留，缺 mode 时补 VALIDATED。
	if !stripOrphanGeminiToolConfig(inner, "antigravity_wrap", model) {
		if toolConfig, isObj := inner["toolConfig"].(map[string]any); isObj {
			if functionConfig, fcObj := toolConfig["functionCallingConfig"].(map[string]any); fcObj {
				if _, has := functionConfig["mode"]; !has {
					functionConfig["mode"] = "VALIDATED"
					slog.Default().Debug("gemini: applied default toolConfig mode",
						"protocol", "gemini",
						"stage", "antigravity_wrap",
						"model", model,
						"mode", "VALIDATED",
					)
				}
			}
		}
	}

	// 不支持预填充的模型：循环移除末尾 model 消息，保证以用户消息结尾。
	lower := strings.ToLower(model)
	if strings.Contains(lower, "opus") || strings.Contains(lower, "sonnet") ||
		strings.Contains(lower, "gemini-3.6") || strings.Contains(lower, "gemini-3.7") {
		if contents, isArr := inner["contents"].([]any); isArr {
			for len(contents) > 0 {
				last, isObj := contents[len(contents)-1].(map[string]any)
				if !isObj || !strings.EqualFold(str(last["role"]), "model") {
					break
				}
				contents = contents[:len(contents)-1]
			}
			inner["contents"] = contents
		}
	}
	return nil
}

// applyAntigravityUserFraming 官方用户轮次包装：systemInstruction 换官方身份词，
// 每条用户文本 part 以 <USER_REQUEST>/<ADDITIONAL_METADATA> 包裹（官方抓包逐字格式）。
func applyAntigravityUserFraming(inner map[string]any) {
	clientSystem := ""
	if si, isObj := inner["systemInstruction"].(map[string]any); isObj {
		clientSystem = extractGeminiSystemText(si)
	}
	inner["systemInstruction"] = map[string]any{
		"parts": []any{map[string]any{"text": AntigravityOfficialSystemInstruction}},
	}

	metadata := fmt.Sprintf("\n<ADDITIONAL_METADATA>\nThe current local time is: %s.\n</ADDITIONAL_METADATA>", time.Now().Format("2006-01-02T15:04:05Z07:00"))
	firstUserTextSeen := false
	if contents, isArr := inner["contents"].([]any); isArr {
		for _, contentNode := range contents {
			content, isObj := contentNode.(map[string]any)
			if !isObj || !strings.EqualFold(str(content["role"]), "user") {
				continue
			}
			parts, partsArr := content["parts"].([]any)
			if !partsArr {
				continue
			}
			for _, partNode := range parts {
				part, isPartObj := partNode.(map[string]any)
				if !isPartObj {
					continue
				}
				if b, isBool := part["thought"].(bool); isBool && b {
					continue
				}
				text, isStr := part["text"].(string)
				if !isStr {
					continue
				}
				if len(text) == 0 {
					continue
				}
				prefix := ""
				if !firstUserTextSeen && clientSystem != "" {
					prefix = clientSystem + "\n\n"
				}
				part["text"] = fmt.Sprintf("%s<USER_REQUEST>\n%s\n</USER_REQUEST>%s", prefix, text, metadata)
				firstUserTextSeen = true
			}
		}
	}
}

func extractGeminiSystemText(systemInstruction map[string]any) string {
	if systemInstruction == nil {
		return ""
	}
	parts, isArr := systemInstruction["parts"].([]any)
	if !isArr {
		return ""
	}
	var sb strings.Builder
	for _, partNode := range parts {
		part, isObj := partNode.(map[string]any)
		if !isObj {
			continue
		}
		if text, isStr := part["text"].(string); isStr {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(text)
		}
	}
	return sb.String()
}

func countGeminiUserTurns(inner map[string]any) int {
	count := 0
	if contents, isArr := inner["contents"].([]any); isArr {
		for _, contentNode := range contents {
			content, isObj := contentNode.(map[string]any)
			if isObj && strings.EqualFold(str(content["role"]), "user") {
				count++
			}
		}
	}
	return count
}

func extractFirstGeminiUserText(contents any) string {
	arr, isArr := contents.([]any)
	if !isArr {
		return ""
	}
	for _, contentNode := range arr {
		item, isObj := contentNode.(map[string]any)
		if !isObj || !strings.EqualFold(str(item["role"]), "user") {
			continue
		}
		parts, partsArr := item["parts"].([]any)
		if !partsArr {
			continue
		}
		for _, partNode := range parts {
			part, isPartObj := partNode.(map[string]any)
			if !isPartObj {
				continue
			}
			if text, isStr := part["text"].(string); isStr && len(text) > 0 {
				return text
			}
		}
	}
	return ""
}

// newUUID 32 位 hex 无连字符？否——Antigravity 轨迹 id 为带连字符 GUID（"D" 格式）。
func newUUID() string {
	b := make([]byte, 16)
	_, _ = crandRead(b)
	// RFC 4122 version/variant 位（Guid.NewGuid() 语义）。
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func crandRead(b []byte) (int, error) { return crand.Read(b) }

func newRandomInt64String() string {
	b := make([]byte, 8)
	_, _ = crandRead(b)
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	v &= 0x7fffffffffffffff
	return fmt.Sprintf("%d", v)
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return b
}

func jsonUnmarshalInto(data []byte, target *map[string]any) error {
	return unmarshalJSON(data, target)
}
