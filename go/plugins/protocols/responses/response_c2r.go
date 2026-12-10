package responses

// Chat Completions 响应 → Responses 格式（对齐 .NET ConvertChatResponseToResponses）。
// 失败约定：结构不合法/无可输出内容 → 返回空（.NET string.Empty），调用层回退透传。

import (
	"encoding/json"
	"strings"

	"github.com/kaixin1995/AITool/go/plugins/protocols/a2r"
)

// ConvertChatResponseToResponses Chat 非流式响应 → Responses 格式。
func ConvertChatResponseToResponses(chatBody []byte, requestBody []byte) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(chatBody, &root) != nil || root == nil {
		return nil, nil
	}
	choices, isArr := root["choices"].([]any)
	if !isArr || len(choices) == 0 {
		return nil, nil
	}
	choice, _ := choices[0].(map[string]any)
	message, hasMessage := choice["message"].(map[string]any)
	if !hasMessage {
		// .NET 对 null message 抛 NRE 进 catch → Empty。
		return nil, nil
	}

	var outputs []any
	defs := a2r.ConfigureResponsesToolDefs(requestBody)

	// reasoning 必须作为 Responses 顶层 reasoning 输出项，不能混入 message.content。
	if reasoningText := extractChatReasoningText(message); reasoningText != "" {
		outputs = append(outputs, map[string]any{
			"type": "reasoning", "id": "rs_" + randHex(32),
			"status":  "completed",
			"summary": []any{map[string]any{"type": "summary_text", "text": reasoningText}},
		})
	}

	messageContent := convertChatMessageContentToResponses(message["content"])
	refusal := extractChatRefusal(message)
	if refusal != "" {
		if messageContent == nil {
			messageContent = []any{}
		}
		hasSameRefusal := false
		for _, partNode := range messageContent {
			part, isObj := partNode.(map[string]any)
			if isObj && str(part["type"]) == "refusal" && str(part["refusal"]) == refusal {
				hasSameRefusal = true
				break
			}
		}
		if !hasSameRefusal {
			messageContent = append(messageContent, map[string]any{"type": "refusal", "refusal": refusal})
		}
	}

	if len(messageContent) > 0 {
		outputs = append(outputs, map[string]any{
			"type": "message", "id": "msg_" + randHex(32),
			"status": "completed", "role": "assistant",
			"content": messageContent,
		})
	}

	// 新版 tool_calls 与旧版 function_call 都转换为 Responses function_call 输出项。
	if toolCalls, isArr := message["tool_calls"].([]any); isArr {
		for _, toolCallNode := range toolCalls {
			toolCall, isObj := toolCallNode.(map[string]any)
			if !isObj {
				continue
			}
			call := buildResponsesFunctionCall(toolCall)
			outputs = append(outputs, a2r.ResponsesCall(
				str(call["id"]), str(call["call_id"]), str(call["name"]),
				str(call["arguments"]), defs))
		}
	} else if functionCall, isObj := message["function_call"].(map[string]any); isObj {
		outputs = append(outputs, buildResponsesFunctionCall(functionCall))
	}

	// 没有文本、推理、拒答或工具调用时，不生成空 assistant 成功响应。
	if len(outputs) == 0 {
		return nil, nil
	}

	chatID := ""
	if v, isStr := root["id"].(string); isStr {
		chatID = v
	} else {
		chatID = "chatcmpl-" + randHex(32)
	}
	model := ""
	if v, isStr := root["model"].(string); isStr {
		model = v
	}
	created := timeNowSec()
	if v, ok := int64Of(root["created"]); ok {
		created = v
	}

	chatUsage, _ := root["usage"].(map[string]any)
	var promptTokens, completionTokens, totalTokens, cachedTokens any = 0, 0, 0, 0
	if chatUsage != nil {
		if v, has := chatUsage["prompt_tokens"]; has && v != nil {
			promptTokens = v
		}
		if v, has := chatUsage["completion_tokens"]; has && v != nil {
			completionTokens = v
		}
		if v, has := chatUsage["total_tokens"]; has && v != nil {
			totalTokens = v
		}
		if details, isObj := chatUsage["prompt_tokens_details"].(map[string]any); isObj {
			if v, has := details["cached_tokens"]; has && v != nil {
				cachedTokens = v
			}
		}
	}

	responseID := chatID
	if !hasRespPrefix(chatID) {
		responseID = "resp_" + chatID
	}
	finishReason := ""
	if v, isStr := choice["finish_reason"].(string); isStr {
		finishReason = v
	}
	if finishReason == "error" {
		return nil, nil
	}
	isIncomplete := finishReason == "length"
	incompleteDetails := any(nil)
	if isIncomplete {
		incompleteDetails = map[string]any{"reason": "max_output_tokens"}
	}
	return json.Marshal(map[string]any{
		"id":                 responseID,
		"object":             "response",
		"created_at":         created,
		"status":             map[bool]string{true: "incomplete", false: "completed"}[isIncomplete],
		"incomplete_details": incompleteDetails,
		"model":              model,
		"output":             outputs,
		"usage": map[string]any{
			"input_tokens":  promptTokens,
			"output_tokens": completionTokens,
			"total_tokens":  totalTokens,
			"input_tokens_details": map[string]any{
				"cached_tokens": cachedTokens,
			},
		},
	})
}

// hasRespPrefix 对齐 .NET StartsWith("resp_") 忽略大小写。
func hasRespPrefix(id string) bool {
	return len(id) >= 5 && (id[:5] == "resp_" || id[:5] == "RESP_") ||
		(len(id) >= 5 && id[:5] == "Resp_")
}

// convertChatMessageContentToResponses Chat message.content → Responses 输出文本块数组。
func convertChatMessageContentToResponses(content any) []any {
	if content == nil {
		return nil
	}
	switch t := content.(type) {
	case string:
		var result []any
		if t != "" {
			result = append(result, map[string]any{"type": "output_text", "text": t})
		}
		return result
	case []any:
		var result []any
		for _, partNode := range t {
			part, isObj := partNode.(map[string]any)
			if !isObj {
				continue
			}
			typ := str(part["type"])
			if typ == "text" || typ == "output_text" {
				if text := str(part["text"]); text != "" {
					result = append(result, map[string]any{"type": "output_text", "text": text})
				}
			} else if typ == "refusal" {
				refusal := str(part["refusal"])
				if refusal == "" {
					refusal = str(part["text"])
				}
				if refusal != "" {
					result = append(result, map[string]any{"type": "refusal", "refusal": refusal})
				}
			}
		}
		return result
	default:
		return []any{}
	}
}

// extractChatReasoningText 提取 message 级 reasoning 兼容字段。
func extractChatReasoningText(message map[string]any) string {
	for _, propertyName := range []string{"reasoning_content", "reasoning", "thinking"} {
		value, has := message[propertyName]
		if !has {
			continue
		}
		if s, isStr := value.(string); isStr {
			if strings.TrimSpace(s) != "" {
				return s
			}
			continue
		}
		if obj, isObj := value.(map[string]any); isObj {
			text := ""
			if v, has := obj["text"]; has {
				text = str(v)
			} else if v, has := obj["content"]; has {
				text = str(v)
			} else if v, has := obj["summary_text"]; has {
				text = str(v)
			}
			if strings.TrimSpace(text) != "" {
				return text
			}
		}
	}
	return ""
}

// extractChatRefusal 提取 message 级或 content 块中的拒答文本。
func extractChatRefusal(message map[string]any) string {
	if refusal := str(message["refusal"]); refusal != "" {
		return refusal
	}
	if parts, isArr := message["content"].([]any); isArr {
		for _, partNode := range parts {
			part, isObj := partNode.(map[string]any)
			if !isObj || str(part["type"]) != "refusal" {
				continue
			}
			refusal := str(part["refusal"])
			if refusal == "" {
				refusal = str(part["text"])
			}
			if refusal != "" {
				return refusal
			}
		}
	}
	return ""
}

// buildResponsesFunctionCall 对齐 .NET BuildResponsesFunctionCall。
func buildResponsesFunctionCall(source map[string]any) map[string]any {
	function, _ := source["function"].(map[string]any)
	if function == nil {
		function = source
	}
	callID := str(source["id"])
	if strings.TrimSpace(callID) == "" {
		callID = "call_" + randHex(32)
	}
	name := any("")
	if function["name"] != nil {
		name = function["name"]
	}
	arguments := "{}"
	if argsNode, has := function["arguments"]; has && argsNode != nil {
		if s, isStr := argsNode.(string); isStr {
			arguments = s
		} else {
			b, _ := json.Marshal(argsNode)
			arguments = string(b)
		}
	}
	return map[string]any{
		"type": "function_call", "id": "fc_" + randHex(32),
		"status": "completed", "call_id": callID,
		"name": name, "arguments": arguments,
	}
}

// int64Of 数值提取。
func int64Of(v any) (int64, bool) {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i, true
		}
		if f, err := t.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(t), true
	case int:
		return int64(t), true
	case int64:
		return t, true
	}
	return 0, false
}
