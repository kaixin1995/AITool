package chat

import (
	"encoding/json"
	"strings"
)

// NormalizeReasoningEffort 规范化思考等级（仅接受 low/medium/high/xhigh/max，默认 high）。
func NormalizeReasoningEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(strings.TrimSpace(effort))
	default:
		return "high"
	}
}

// BuildChatRequestBody 构建调试对话上游请求体，并返回匹配的 ClientProtocol（Anthropic 原生 / 其余走 OpenAI 形态由入站桥转 Responses/Gemini）。
func BuildChatRequestBody(proto, modelName, message string, enableReasoning, enableStreaming bool, reasoningEffort string) (body []byte, clientProto string) {
	effort := NormalizeReasoningEffort(reasoningEffort)

	if strings.EqualFold(strings.TrimSpace(proto), "Anthropic") {
		payload := map[string]any{
			"model": modelName,
			"messages": []map[string]any{
				{"role": "user", "content": message},
			},
			"stream":     enableStreaming,
			"max_tokens": 4096,
		}
		if enableReasoning {
			budget := 8192
			switch effort {
			case "low":
				budget = 1024
			case "medium":
				budget = 4096
			}
			payload["thinking"] = map[string]any{
				"type":          "enabled",
				"budget_tokens": budget,
			}
		}
		b, _ := json.Marshal(payload)
		return b, "Anthropic"
	}

	payload := map[string]any{
		"model": modelName,
		"messages": []map[string]any{
			{"role": "user", "content": message},
		},
		"stream":     enableStreaming,
		"max_tokens": 4096,
	}
	if enableStreaming {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if enableReasoning {
		payload["reasoning_effort"] = effort
	}
	b, _ := json.Marshal(payload)
	return b, "OpenAI"
}

// ExtractChatPayload 从非流式响应体提取正文与思考内容（优先解析已适配后的标准形态，兜底解析原文或原始 JSON 文本）。
func ExtractChatPayload(adaptedBody, rawBody []byte, clientProto, actualProto string) (content, reasoning string) {
	candidates := [][]byte{}
	if len(adaptedBody) > 0 {
		candidates = append(candidates, adaptedBody)
	}
	if len(rawBody) > 0 && string(rawBody) != string(adaptedBody) {
		candidates = append(candidates, rawBody)
	}

	for idx, body := range candidates {
		proto := clientProto
		if idx > 0 {
			proto = actualProto
		}
		c, r, ok := parseChatPayload(body, proto)
		if ok {
			return c, r
		}
	}
	if len(rawBody) > 0 {
		return string(rawBody), ""
	}
	return string(adaptedBody), ""
}

func parseChatPayload(body []byte, proto string) (string, string, bool) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil || root == nil {
		return "", "", false
	}
	var contentParts, reasoningParts []string

	if strings.EqualFold(proto, "Anthropic") {
		if arr, ok := root["content"].([]any); ok {
			for _, item := range arr {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				typ, _ := m["type"].(string)
				if strings.EqualFold(typ, "thinking") {
					if t := extractMapText(m, "thinking", "text", "content"); t != "" {
						reasoningParts = append(reasoningParts, t)
					}
					continue
				}
				if t := extractMapText(m, "text", "content"); t != "" {
					contentParts = append(contentParts, t)
				}
			}
			c := strings.TrimSpace(strings.Join(contentParts, "\n"))
			r := strings.TrimSpace(strings.Join(reasoningParts, "\n"))
			if c != "" || r != "" {
				return c, r, true
			}
		}
	}

	// OpenAI choices[0].message
	if choices, ok := root["choices"].([]any); ok && len(choices) > 0 {
		if first, ok := choices[0].(map[string]any); ok {
			if msg, ok := first["message"].(map[string]any); ok {
				if r := extractReasoningFromMap(msg); strings.TrimSpace(r) != "" {
					reasoningParts = append(reasoningParts, strings.TrimSpace(r))
				}
				switch v := msg["content"].(type) {
				case string:
					if strings.TrimSpace(v) != "" {
						contentParts = append(contentParts, strings.TrimSpace(v))
					}
				case []any:
					for _, item := range v {
						m, ok := item.(map[string]any)
						if !ok {
							continue
						}
						typ, _ := m["type"].(string)
						if strings.EqualFold(typ, "reasoning") || strings.EqualFold(typ, "thinking") {
							if r := extractReasoningFromMap(m); strings.TrimSpace(r) != "" {
								reasoningParts = append(reasoningParts, strings.TrimSpace(r))
							}
							continue
						}
						if t := extractMapText(m, "text", "content"); strings.TrimSpace(t) != "" {
							contentParts = append(contentParts, strings.TrimSpace(t))
						}
					}
				}
				c := strings.TrimSpace(strings.Join(contentParts, "\n"))
				r := strings.TrimSpace(strings.Join(reasoningParts, "\n"))
				if c != "" || r != "" {
					return c, r, true
				}
			}
		}
	}

	// Responses 非流式输出数组回退解析
	if output, ok := root["output"].([]any); ok && len(output) > 0 {
		for _, item := range output {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			if strings.EqualFold(typ, "reasoning") {
				if r := extractReasoningFromMap(m); strings.TrimSpace(r) != "" {
					reasoningParts = append(reasoningParts, strings.TrimSpace(r))
				}
				continue
			}
			if arr, ok := m["content"].([]any); ok {
				for _, part := range arr {
					pm, ok := part.(map[string]any)
					if !ok {
						continue
					}
					if t := extractMapText(pm, "text", "output_text", "content"); strings.TrimSpace(t) != "" {
						contentParts = append(contentParts, strings.TrimSpace(t))
					}
				}
			}
		}
		c := strings.TrimSpace(strings.Join(contentParts, "\n"))
		r := strings.TrimSpace(strings.Join(reasoningParts, "\n"))
		if c != "" || r != "" {
			return c, r, true
		}
	}

	return "", "", false
}

func extractDeltaContent(delta map[string]any) string {
	v, exists := delta["content"]
	if !exists || v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var b strings.Builder
		for _, item := range x {
			if m, ok := item.(map[string]any); ok {
				b.WriteString(extractMapTextRaw(m, "text", "content"))
			}
		}
		return b.String()
	default:
		return ""
	}
}

func extractReasoningFromMap(m map[string]any) string {
	if m == nil {
		return ""
	}
	if direct := extractMapTextRaw(m, "reasoning_content", "reasoning", "thinking", "summary_text", "output_text", "text"); strings.TrimSpace(direct) != "" {
		return direct
	}
	if details, exists := m["reasoning_details"]; exists {
		if txt := extractAnyText(details, "text", "content", "value", "summary_text", "output_text"); strings.TrimSpace(txt) != "" {
			return txt
		}
	}
	if summary, exists := m["summary"]; exists {
		if txt := extractAnyText(summary, "text", "content", "value", "summary_text", "output_text"); strings.TrimSpace(txt) != "" {
			return txt
		}
	}
	return ""
}

func extractMapText(m map[string]any, keys ...string) string {
	return strings.TrimSpace(extractMapTextRaw(m, keys...))
}

func extractMapTextRaw(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		val, exists := m[k]
		if !exists || val == nil {
			continue
		}
		if s := extractAnyValue(val, "text", "content", "value"); s != "" {
			return s
		}
	}
	return ""
}

func extractAnyText(v any, keys ...string) string {
	switch x := v.(type) {
	case map[string]any:
		return extractMapTextRaw(x, keys...)
	case []any:
		var parts []string
		for _, item := range x {
			if s := extractAnyValue(item, keys...); strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func extractAnyValue(v any, keys ...string) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, item := range x {
			if s := extractAnyValue(item, keys...); strings.TrimSpace(s) != "" {
				parts = append(parts, strings.TrimSpace(s))
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		return extractMapTextRaw(x, keys...)
	default:
		return ""
	}
}
