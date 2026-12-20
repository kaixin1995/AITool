package openaianthropic

// 非流式响应互转（G4.2，对齐 .NET ResponseConvert.cs 两主方向）。

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// BuildOpenAIResponseFromAnthropic Anthropic 响应 → OpenAI chat.completion。
func BuildOpenAIResponseFromAnthropic(body []byte, model string, inputTokens, cachedTokens, outputTokens int64) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil {
		return body, nil
	}
	toolCalls := []any{}
	textParts := []string{}
	thinkingParts := []string{}
	for _, b := range arr(root["content"]) {
		bi := obj(b)
		if bi == nil {
			continue
		}
		switch str(bi["type"]) {
		case "thinking":
			if t, ok := bi["thinking"].(string); ok && t != "" {
				thinkingParts = append(thinkingParts, t)
			}
		case "text":
			if t, ok := bi["text"].(string); ok {
				textParts = append(textParts, t)
			}
		case "tool_use":
			callID := orDefault(str(bi["id"]), "call_"+randHex12())
			toolCalls = append(toolCalls, map[string]any{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      bi["name"],
					"arguments": jsonOf(bi["input"]),
				},
			})
		}
	}
	message := map[string]any{"role": "assistant", "content": strings.Join(textParts, "\n")}
	if len(thinkingParts) > 0 {
		message["reasoning_content"] = strings.Join(thinkingParts, "")
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	finish := "stop"
	switch str(root["stop_reason"]) {
	case "max_tokens":
		finish = "length"
	case "tool_use":
		finish = "tool_calls"
	case "refusal":
		finish = "content_filter"
	case "stop_sequence", "end_turn":
		finish = "stop"
	}
	input := inputTokens
	output := outputTokens
	cached := cachedTokens
	var cacheCreation int64
	if u, ok := root["usage"].(map[string]any); ok {
		cacheCreation = int64(num(u["cache_creation_input_tokens"]))
		if input == 0 {
			input = int64(num(u["input_tokens"]))
		}
		if output == 0 {
			output = int64(num(u["output_tokens"]))
		}
		if cached == 0 {
			cached = int64(num(u["cache_read_input_tokens"]) + num(u["cache_creation_input_tokens"]))
		}
	}
	prompt := input + cached
	out := map[string]any{
		"id":      orDefault(str(root["id"]), "chatcmpl-anthropic"),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index": 0, "message": message, "finish_reason": finish,
		}},
		"usage": map[string]any{
			"prompt_tokens":     prompt,
			"completion_tokens": output,
			"total_tokens":      prompt + output,
			"prompt_tokens_details": map[string]any{
				"cached_tokens":          cached,
				"cached_creation_tokens": cacheCreation,
			},
		},
	}
	return json.Marshal(out)
}

// BuildAnthropicResponseFromOpenAI OpenAI 响应 → Anthropic messages 响应。
func BuildAnthropicResponseFromOpenAI(body []byte, model string, inputTokens, cachedTokens, outputTokens int64) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil {
		return nil, errors.New("invalid OpenAI response JSON")
	}
	choices := arr(root["choices"])
	if len(choices) == 0 {
		return nil, errors.New("OpenAI response contains no choices")
	}
	chosen := selectPreferredOpenAIChoice(choices)
	message := obj(chosen["message"])
	if message == nil {
		return nil, errors.New("OpenAI response choice missing message")
	}
	contentBlocks := []any{}
	if reasoning := extractOpenAIReasoning(message); reasoning != "" {
		contentBlocks = append(contentBlocks, map[string]any{"type": "thinking", "thinking": reasoning})
	}
	switch c := message["content"].(type) {
	case string:
		if c != "" {
			contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": c})
		}
	case []any:
		for _, p := range c {
			pi := obj(p)
			if pi == nil {
				continue
			}
			switch pi["type"] {
			case "text":
				if t, ok := pi["text"].(string); ok && t != "" {
					contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": t})
				}
			case "image_url":
				iu := obj(pi["image_url"])
				if iu == nil {
					continue
				}
				url := str(iu["url"])
				if strings.HasPrefix(strings.ToLower(url), "data:") {
					comma := strings.Index(url, ",")
					if comma > 0 {
						mediaType := strings.ReplaceAll(strings.ReplaceAll(url[:comma], "data:", ""), ";base64", "")
						contentBlocks = append(contentBlocks, map[string]any{
							"type":   "image",
							"source": map[string]any{"type": "base64", "media_type": mediaType, "data": url[comma+1:]},
						})
					}
				} else {
					contentBlocks = append(contentBlocks, map[string]any{
						"type":   "image",
						"source": map[string]any{"type": "url", "url": url},
					})
				}
			}
		}
	}
	if refusal, ok := message["refusal"].(string); ok && refusal != "" {
		contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": refusal})
	}
	hasTools := false
	if tcs := arr(message["tool_calls"]); len(tcs) > 0 {
		for _, tc := range tcs {
			tcObj := obj(tc)
			if tcObj == nil {
				continue
			}
			fn := obj(tcObj["function"])
			var input map[string]any
			args := str(fn["arguments"])
			if unmarshalJSON([]byte(args), &input) != nil || input == nil {
				input = map[string]any{}
			}
			hasTools = true
			contentBlocks = append(contentBlocks, map[string]any{
				"type": "tool_use", "id": orDefault(str(tcObj["id"]), "call_"+randHex12()), "name": str(fn["name"]), "input": input,
			})
		}
	} else if legacyFn := obj(message["function_call"]); legacyFn != nil && str(legacyFn["name"]) != "" {
		var input map[string]any
		if unmarshalJSON([]byte(str(legacyFn["arguments"])), &input) != nil || input == nil {
			input = map[string]any{}
		}
		hasTools = true
		contentBlocks = append(contentBlocks, map[string]any{
			"type": "tool_use", "id": "call_" + randHex12(), "name": str(legacyFn["name"]), "input": input,
		})
	}
	if len(contentBlocks) == 0 {
		contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": ""})
	}
	finish := str(chosen["finish_reason"])
	stopReason := mapFinishReason(finish)
	if hasTools && stopReason == "end_turn" {
		stopReason = "tool_use"
	}
	usage := mapOf(root["usage"])
	upstreamInput := int64(num(usage["prompt_tokens"]))
	upstreamOutput := int64(num(usage["completion_tokens"]))
	cacheRead := cachedTokens
	cacheCreation := int64(0)
	if details := mapOf(usage["prompt_tokens_details"]); details != nil {
		if cr := int64(num(details["cached_tokens"])); cr > 0 {
			cacheRead = cr
		}
		if cw := int64(num(details["cached_creation_tokens"])); cw > 0 {
			cacheCreation = cw
		} else if cw2 := int64(num(details["cache_write_tokens"])); cw2 > 0 {
			cacheCreation = cw2
		}
	}
	var netInput int64
	if upstreamInput > 0 {
		netInput = upstreamInput - cacheRead - cacheCreation
		if netInput < 0 {
			netInput = 0
		}
	} else {
		// inputTokens 传入方已是扣除缓存后的净新输入，不可二次减去 cacheRead/cacheCreation。
		netInput = inputTokens
		if netInput < 0 {
			netInput = 0
		}
	}
	effectiveOutput := upstreamOutput
	if effectiveOutput <= 0 {
		effectiveOutput = outputTokens
	}
	out := map[string]any{
		"id":            orDefault(str(root["id"]), "msg_"+randHex12()),
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       contentBlocks,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":                netInput,
			"cache_creation_input_tokens": cacheCreation,
			"cache_read_input_tokens":     cacheRead,
			"output_tokens":               effectiveOutput,
		},
	}
	return json.Marshal(out)
}

func extractOpenAIReasoning(message map[string]any) string {
	for _, k := range []string{"reasoning_content", "reasoning", "thinking"} {
		if s, ok := message[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	if rd, ok := message["reasoning_details"].([]any); ok && len(rd) > 0 {
		var parts []string
		for _, item := range rd {
			if m, ok := item.(map[string]any); ok {
				if s, ok := m["text"].(string); ok && strings.TrimSpace(s) != "" {
					parts = append(parts, s)
				} else if s, ok := m["summary"].(string); ok && strings.TrimSpace(s) != "" {
					parts = append(parts, s)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func mapFinishReason(fr string) string {
	switch fr {
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	case "content_filter":
		return "refusal"
	default:
		return "end_turn"
	}
}

var _ = time.Now

func mapOf(v any) map[string]any { m, _ := v.(map[string]any); return m }

func selectPreferredOpenAIChoice(choices []any) map[string]any {
	var first map[string]any
	for _, item := range choices {
		c := obj(item)
		if c == nil {
			continue
		}
		if first == nil {
			first = c
		}
		msg := obj(c["message"])
		if msg == nil {
			continue
		}
		if extractOpenAIReasoning(msg) != "" || str(msg["refusal"]) != "" || len(arr(msg["tool_calls"])) > 0 || obj(msg["function_call"]) != nil {
			return c
		}
		if s, ok := msg["content"].(string); ok && strings.TrimSpace(s) != "" {
			return c
		}
		if a, ok := msg["content"].([]any); ok && len(a) > 0 {
			return c
		}
	}
	return first
}
