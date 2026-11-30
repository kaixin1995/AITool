// Package responses G4.3 Chat↔Responses 桥接器（对齐 .NET ProxyProtocolBridge.Responses.cs）。
// 请求双向 + 非流式响应双向 + 流式状态机（ChatToResponsesStreamState / ResponsesToChatStreamState）。
package responses

import (
	"encoding/json"
	"strings"
	"time"

)

// ---- Chat → Responses 请求 ----

// ConvertChatRequestToResponses 对齐 .NET ConvertChatRequestToResponses。
func ConvertChatRequestToResponses(body []byte, model string, streaming bool) ([]byte, error) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return body, nil
	}
	input := []any{}
	sysParts := []string{}
	for _, sm := range arrOf(root["messages"]) {
		msg := mapOf(sm)
		if msg == nil {
			continue
		}
		role := orDef(str(msg["role"]), "user")
		if strings.EqualFold(role, "system") || strings.EqualFold(role, "developer") {
			if t := extractTextContent(msg["content"]); t != "" {
				sysParts = append(sysParts, t)
			}
			continue
		}
		text := extractTextContent(msg["content"])
		if text == "" {
			text = "..."
		}
		_ = text
		contentItems := []any{}
		switch c := msg["content"].(type) {
		case string:
			contentItems = append(contentItems, map[string]any{"type": "input_text", "text": c})
		case []any:
			for _, p := range c {
				pi := mapOf(p)
				if pi == nil {
					continue
				}
				switch pi["type"] {
				case "text":
					if t, ok := pi["text"].(string); ok {
						contentItems = append(contentItems, map[string]any{"type": "input_text", "text": t})
					}
				case "image_url":
					iu := mapOf(pi["image_url"])
					if iu == nil {
						continue
					}
					url := str(iu["url"])
					if strings.HasPrefix(url, "data:") {
						comma := strings.Index(url, ",")
						if comma > 0 {
							mediaType := strings.ReplaceAll(url[:comma], "data:", "")
							contentItems = append(contentItems, map[string]any{
								"type": "input_image", "image_url": url,
								"detail": "auto",
							})
							_ = mediaType
						}
					} else {
						contentItems = append(contentItems, map[string]any{
							"type": "input_image", "image_url": url, "detail": "auto",
						})
					}
				}
			}
		}
		entry := map[string]any{"type": "message", "role": role, "content": contentItems}
		input = append(input, entry)
	}
	payload := map[string]any{
		"model": model, "stream": streaming, "input": input, "store": false,
	}
	if len(sysParts) > 0 {
		payload["instructions"] = strings.Join(sysParts, "\n")
	}
	maxTokens := num(root["max_tokens"])
	if maxTokens > 0 {
		payload["max_output_tokens"] = maxTokens
	}
	copyIf(root, payload, "temperature")
	copyIf(root, payload, "top_p")
	return marshal(payload, body), nil
}

// ---- Responses → Chat 请求 ----

// ConvertResponsesRequestToChat 对齐 .NET ConvertResponsesRequestToChat。
func ConvertResponsesRequestToChat(body []byte, model string, streaming bool, keepReasoning bool) ([]byte, error) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return body, nil
	}
	messages := []any{}
	if sys, ok := root["instructions"].(string); ok && sys != "" {
		messages = append(messages, map[string]any{"role": "system", "content": sys})
	}
	switch inp := root["input"].(type) {
	case string:
		if inp != "" {
			messages = append(messages, map[string]any{"role": "user", "content": inp})
		}
	case []any:
		for _, item := range inp {
			iv := mapOf(item)
			if iv == nil {
				continue
			}
			typ := str(iv["type"])
			if typ != "message" {
				continue
			}
			role := orDef(str(iv["role"]), "user")
			contentItems := arr(iv["content"])
			textParts := []string{}
			for _, ci := range contentItems {
				ciObj := mapOf(ci)
				if ciObj == nil {
					continue
				}
				if str(ciObj["type"]) == "input_text" || str(ciObj["type"]) == "output_text" {
					if t, ok := ciObj["text"].(string); ok {
						textParts = append(textParts, t)
					}
				}
			}
			text := strings.Join(textParts, "")
			if text == "" {
				text = "..."
			}
			messages = append(messages, map[string]any{"role": role, "content": text})
		}
	}
	payload := map[string]any{"model": model, "messages": messages, "stream": streaming, "store": false}
	maxTokens := num(root["max_output_tokens"])
	if maxTokens > 0 {
		payload["max_tokens"] = maxTokens
	}
	copyIf(root, payload, "temperature")
	copyIf(root, payload, "top_p")
	return marshal(payload, body), nil
}

// ---- 非流式响应 ----

// ConvertChatResponseToResponses Chat 响应 → Responses 格式。
func ConvertChatResponseToResponses(chatBody []byte, requestBody []byte) ([]byte, error) {
	var root map[string]any
	if json.Unmarshal(chatBody, &root) != nil {
		return chatBody, nil
	}
	var msg map[string]any
	if choices := arrOf(root["choices"]); len(choices) > 0 {
		msg = mapOf(mapOf(choices[0])["message"])
	}
	if msg == nil {
		msg = map[string]any{"role": "assistant", "content": ""}
	}
	content := []any{}
	if t, ok := msg["content"].(string); ok && t != "" {
		content = append(content, map[string]any{"type": "output_text", "text": t})
	}
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "output_text", "text": ""})
	}
	output := []any{map[string]any{
		"type": "message", "id": genMsgID(), "status": "completed",
		"role": "assistant", "content": content,
	}}
	usage := buildResponsesUsage(root["usage"])
	resp := map[string]any{
		"id": genRespID(), "object": "response", "created_at": timeNowSec(),
		"status": "completed", "model": str(root["model"]),
		"output": output, "usage": usage,
		"incomplete_details": nil, "error": nil,
	}
	return json.Marshal(resp)
}

// ConvertResponsesResponseToChat Responses 响应 → Chat 格式。
func ConvertResponsesResponseToChat(body []byte, model string, in, cached, out int64) ([]byte, error) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return body, nil
	}
	text := extractResponsesOutputText(root)
	content := text
	if content == "" {
		content = ""
	}
	finish := "stop"
	if str(root["status"]) == "incomplete" {
		finish = "length"
	}
	usage := mapOf(root["usage"])
	inputTokens := in
	if inputTokens == 0 {
		inputTokens = int64(num(usage["input_tokens"]))
	}
	outputTokens := out
	if outputTokens == 0 {
		outputTokens = int64(num(usage["output_tokens"]))
	}
	cachedT := cached
	if cachedT == 0 {
		if d, ok := usage["input_tokens_details"].(map[string]any); ok {
			cachedT = int64(num(d["cached_tokens"]))
		}
	}
	outObj := map[string]any{
		"id":      orDef(str(root["id"]), "chatcmpl-responses"),
		"object":  "chat.completion",
		"created": timeNowSec(),
		"model":   model,
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": finish,
			"message": map[string]any{"role": "assistant", "content": content},
		}},
		"usage": map[string]any{
			"prompt_tokens":     inputTokens + cachedT,
			"completion_tokens": outputTokens,
			"total_tokens":      inputTokens + cachedT + outputTokens,
			"prompt_tokens_details": map[string]any{
				"cached_tokens":          cachedT,
				"cached_creation_tokens": int64(0),
			},
		},
	}
	return json.Marshal(outObj)
}

// ---- 辅助 ----

func extractTextContent(content any) string {
	if content == nil {
		return ""
	}
	if s, ok := content.(string); ok {
		return s
	}
	parts := arrOf(content)
	textParts := []string{}
	for _, p := range parts {
		pi := mapOf(p)
		if pi == nil {
			continue
		}
		if pi["type"] == "text" {
			if t, ok := pi["text"].(string); ok {
				textParts = append(textParts, t)
			}
		}
	}
	return strings.Join(textParts, "\n")
}

func extractResponsesOutputText(root map[string]any) string {
	for _, o := range arrOf(root["output"]) {
		oi := mapOf(o)
		if oi == nil {
			continue
		}
		for _, c := range arrOf(oi["content"]) {
			ci := mapOf(c)
			if ci == nil {
				continue
			}
			if str(ci["type"]) == "output_text" {
				if t, ok := ci["text"].(string); ok {
					return t
				}
			}
		}
	}
	return ""
}

func buildResponsesUsage(usage any) map[string]any {
	u := mapOf(usage)
	if u == nil {
		u = map[string]any{}
	}
	in := num(u["prompt_tokens"])
	if in == 0 {
		in = num(u["input_tokens"])
	}
	outP := num(u["completion_tokens"])
	if outP == 0 {
		outP = num(u["output_tokens"])
	}
	cached := float64(0)
	if d, ok := u["prompt_tokens_details"].(map[string]any); ok {
		cached = num(d["cached_tokens"])
	}
	if d, ok := u["input_tokens_details"].(map[string]any); ok {
		if cached == 0 {
			cached = num(d["cached_tokens"])
		}
	}
	return map[string]any{
		"prompt_tokens": in, "completion_tokens": outP,
		"total_tokens":      in + outP,
		"input_tokens":      in, "output_tokens": outP,
		"total_output_tokens": outP,
		"input_tokens_details": map[string]any{"cached_tokens": cached},
	}
}

// ---- 小工具 ----

func arrOf(v any) []any     { a, _ := v.([]any); return a }
func mapOf(v any) map[string]any { m, _ := v.(map[string]any); return m }
func str(v any) string      { s, _ := v.(string); return s }
func num(v any) float64     { f, _ := v.(float64); return f }
func orDef(v, d string) string {
	if strings.TrimSpace(v) == "" {
		return d
	}
	return v
}
func copyIf(src, dst map[string]any, key string) {
	if v, ok := src[key]; ok {
		dst[key] = v
	}
}
func marshal(root map[string]any, fallback []byte) []byte {
	out, err := json.Marshal(root)
	if err != nil {
		return fallback
	}
	return out
}
func genMsgID() string  { return "msg_" + randHex(24) }
func genRespID() string { return "resp_" + randHex(24) }
func timeNowSec() int64 { return time.Now().Unix() }

func randHex(n int) string {
	const hexd = "0123456789abcdef"
	b := make([]byte, (n+1)/2)
	_, _ = crandRead(b)
	out := make([]byte, 0, n)
	for _, x := range b {
		out = append(out, hexd[x>>4], hexd[x&0x0f])
	}
	return string(out)[:n]
}

func arr(v any) []any { return arrOf(v) }
