package openaianthropic

// 非流式响应互转（G4.2，对齐 .NET ResponseConvert.cs 两主方向）。

import (
	"encoding/json"
	"strings"
	"time"
)

// BuildOpenAIResponseFromAnthropic Anthropic 响应 → OpenAI chat.completion。
func BuildOpenAIResponseFromAnthropic(body []byte, model string, inputTokens, cachedTokens, outputTokens int64) ([]byte, error) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return body, nil
	}
	toolCalls := []any{}
	textParts := []string{}
	for _, b := range arr(root["content"]) {
		bi := obj(b)
		if bi == nil {
			continue
		}
		switch str(bi["type"]) {
		case "text":
			if t, ok := bi["text"].(string); ok {
				textParts = append(textParts, t)
			}
		case "tool_use":
			toolCalls = append(toolCalls, map[string]any{
				"id":   bi["id"],
				"type": "function",
				"function": map[string]any{
					"name":      bi["name"],
					"arguments": jsonOf(bi["input"]),
				},
			})
		}
	}
	message := map[string]any{"role": "assistant", "content": strings.Join(textParts, "\n")}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	finish := "stop"
	switch str(root["stop_reason"]) {
	case "max_tokens":
		finish = "length"
	case "tool_use":
		finish = "tool_calls"
	}
	input := inputTokens
	output := outputTokens
	cached := cachedTokens
	if input == 0 || output == 0 || cached == 0 {
		if u, ok := root["usage"].(map[string]any); ok {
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
	}
	prompt := input + cached
	out := map[string]any{
		"id":      orDefault(str(root["id"]), "chatcmpl-anthropic"),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":  model,
		"choices": []any{map[string]any{
			"index": 0, "message": message, "finish_reason": finish,
		}},
		"usage": map[string]any{
			"prompt_tokens":     prompt,
			"completion_tokens": output,
			"total_tokens":      prompt + output,
			"prompt_tokens_details": map[string]any{
				"cached_tokens":          cached,
				"cached_creation_tokens": int64(0),
			},
		},
	}
	return json.Marshal(out)
}

// BuildAnthropicResponseFromOpenAI OpenAI 响应 → Anthropic messages 响应。
func BuildAnthropicResponseFromOpenAI(body []byte, model string, inputTokens, cachedTokens, outputTokens int64) ([]byte, error) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return body, nil
	}
	var message map[string]any
	_ = time.Now
	if choices := arr(root["choices"]); len(choices) > 0 {
		message = obj(obj(choices[0])["message"])
	}
	if message == nil {
		message = map[string]any{"role": "assistant", "content": ""}
	}
	contentBlocks := []any{}
	if reasoning, ok := message["reasoning_content"].(string); ok && strings.TrimSpace(reasoning) != "" {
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
	if tcs := arr(message["tool_calls"]); len(tcs) > 0 {
		for _, tc := range tcs {
			tcObj := obj(tc)
			if tcObj == nil {
				continue
			}
			fn := obj(tcObj["function"])
			var input any
			args := str(fn["arguments"])
			if json.Unmarshal([]byte(args), &input) != nil {
				input = map[string]any{}
			}
			contentBlocks = append(contentBlocks, map[string]any{
				"type": "tool_use", "id": str(tcObj["id"]), "name": str(fn["name"]), "input": input,
			})
		}
	}
	if len(contentBlocks) == 0 {
		contentBlocks = append(contentBlocks, map[string]any{"type": "text", "text": ""})
	}
	finish := str(obj(arr(root["choices"])[0])["finish_reason"])
	stopReason := mapFinishReason(finish)
	usage := mapOf(root["usage"])
	prompt := num(usage["prompt_tokens"])
	completion := num(usage["completion_tokens"])
	if prompt == 0 && inputTokens > 0 {
		prompt = float64(inputTokens + cachedTokens)
	}
	if completion == 0 && outputTokens > 0 {
		completion = float64(outputTokens)
	}
	out := map[string]any{
		"id":          orDefault(str(root["id"]), "msg_anthropic"),
		"type":        "message",
		"created":     time.Now().Unix(),
		"role":        "assistant",
		"model":       model,
		"content":     contentBlocks,
		"stop_reason": stopReason,
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":                prompt,
			"cache_creation_input_tokens": int64(0),
			"cache_read_input_tokens":     int64(0),
			"output_tokens":               completion,
		},
	}
	return json.Marshal(out)
}

func mapFinishReason(fr string) string {
	switch fr {
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	default:
		return "end_turn"
	}
}

var _ = time.Now

func mapOf(v any) map[string]any { m, _ := v.(map[string]any); return m }
