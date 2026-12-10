package a2r

// G4.4 Anthropic↔Responses 直转桥接器 —— 非流式响应方向。
// 对齐 .NET BuildResponsesResponseFromAnthropic / BuildAnthropicResponseFromResponses。
// 失败约定：返回 errConvFailed（对齐 .NET string.Empty），分发层据此回退原始 body。

import (
	"encoding/json"
	"errors"
	"strings"
)

// errConvFailed 转换失败（结构不合法/空输出/失败状态），调用层回退透传。
var errConvFailed = errors.New("a2r: 响应转换失败（回退透传）")

// responsesToolDef 对齐 .NET ResponsesToolDefinition。
type responsesToolDef struct {
	Name      string
	Namespace *string
	Custom    bool
	Search    bool
}

// configureResponsesTools 对齐 .NET ConfigureResponsesTools：请求体 tools → 定义表。
func configureResponsesTools(requestBody []byte) map[string]responsesToolDef {
	defs := map[string]responsesToolDef{}
	if len(requestBody) == 0 {
		return defs
	}
	var root map[string]any
	if unmarshalJSON(requestBody, &root) != nil {
		return defs
	}
	for _, entry := range responsesToolsIter(root) {
		name := str(entry.tool["name"])
		typ := orDef(str(entry.tool["type"]), "function")
		if typ == "tool_search" && str(entry.tool["execution"]) != "server" {
			defs["tool_search"] = responsesToolDef{Name: "tool_search", Search: true}
		} else if strings.TrimSpace(name) != "" && (typ == "custom" || typ == "function") {
			var ns *string
			if entry.ns != "" && entry.ns != "functions" {
				nsCopy := entry.ns
				ns = &nsCopy
			}
			defs[flatToolName(entry.ns, name)] = responsesToolDef{Name: name, Namespace: ns, Custom: typ == "custom"}
		}
	}
	return defs
}

// responsesCall 对齐 .NET ResponsesCall：tool_use → Responses 顶层工具调用 item。
func responsesCall(id, callID, name, arguments string, defs map[string]responsesToolDef) map[string]any {
	item := map[string]any{"id": id, "status": "completed", "call_id": callID}
	if def, ok := defs[name]; ok {
		if def.Search {
			item["type"] = "tool_search_call"
			item["execution"] = "client"
			item["arguments"] = parseJSONOrEmptyObj(arguments)
			return item
		}
		item["name"] = def.Name
		if def.Namespace != nil {
			item["namespace"] = *def.Namespace
		}
		if def.Custom {
			item["type"] = "custom_tool_call"
			if parsed, ok := parseJSONOrEmptyObj(arguments).(map[string]any); ok {
				if inputStr, isStr := parsed["input"].(string); isStr {
					item["input"] = inputStr
					return item
				}
			}
			item["input"] = arguments
			return item
		}
	} else {
		item["name"] = name
	}
	item["type"] = "function_call"
	item["arguments"] = arguments
	return item
}

func parseJSONOrEmptyObj(s string) any {
	var v any
	if unmarshalJSON([]byte(s), &v) != nil || v == nil {
		return map[string]any{}
	}
	return v
}

// ConvertAnthropicResponseToResponses Anthropic 非流式响应 → Responses 格式
// （对齐 BuildResponsesResponseFromAnthropic；thinking 块带签名桥接载体）。
func ConvertAnthropicResponseToResponses(body []byte, requestBody []byte, model string) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return nil, errConvFailed
	}
	content, isArr := root["content"].([]any)
	if !isArr || len(content) == 0 {
		return nil, errConvFailed
	}

	outputs := []any{}
	toolState := configureResponsesTools(requestBody)
	for _, blk := range content {
		block, isObj := blk.(map[string]any)
		if !isObj {
			continue
		}
		typ := str(block["type"])
		if typ == "text" {
			text := orDef(str(block["text"]), "")
			if text != "" {
				outputs = append(outputs, map[string]any{
					"type": "message", "id": "msg_" + randHex(32),
					"status": "completed", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": text}},
				})
			}
		} else if typ == "thinking" {
			thinkingText := str(block["thinking"])
			signature := str(block["signature"])
			if strings.TrimSpace(thinkingText) == "" && strings.TrimSpace(signature) == "" {
				continue
			}
			reasoningItem := map[string]any{
				"type": "reasoning", "id": "rs_" + randHex(32),
				"status":  "completed",
				"summary": []any{map[string]any{"type": "summary_text", "text": thinkingText}},
			}
			if strings.TrimSpace(signature) != "" {
				reasoningItem["encrypted_content"] = encodeAnthropicThinkingBridge(thinkingText, signature)
			}
			outputs = append(outputs, reasoningItem)
		} else if typ == "redacted_thinking" {
			outputs = append(outputs, map[string]any{
				"type": "reasoning", "id": "rs_" + randHex(32),
				"status": "completed", "summary": []any{},
				"encrypted_content": encodeAnthropicRedactedThinking(block),
			})
		} else if typ == "tool_use" {
			toolID := str(block["id"])
			if toolID == "" {
				toolID = "call_" + randHex(32)
			}
			name := orDef(str(block["name"]), "")
			inputJSON := "{}"
			if block["input"] != nil {
				b, err := json.Marshal(block["input"])
				if err == nil {
					inputJSON = string(b)
				}
			}
			outputs = append(outputs, responsesCall("fc_"+randHex(32), toolID, name, inputJSON, toolState))
		}
	}
	if len(outputs) == 0 {
		return nil, errConvFailed
	}

	messageID := str(root["id"])
	var responseID string
	switch {
	case strings.TrimSpace(messageID) == "":
		responseID = "resp_" + randHex(32)
	case strings.HasPrefix(strings.ToLower(messageID), "resp_"):
		responseID = messageID
	default:
		responseID = "resp_" + messageID
	}

	stopReason := orDef(str(root["stop_reason"]), "end_turn")
	isMaxTokens := strings.EqualFold(stopReason, "max_tokens")

	usage := mapOf(root["usage"])
	freshInput := int64(numOr(usage["input_tokens"], 0))
	cacheRead := int64(numOr(usage["cache_read_input_tokens"], 0))
	cacheCreation := int64(numOr(usage["cache_creation_input_tokens"], 0))
	outputTokens := int64(numOr(usage["output_tokens"], 0))

	response := map[string]any{
		"id":         responseID,
		"object":     "response",
		"created_at": timeNowSec(),
		"status":     "completed",
		"model":      modelOf(root, ""),
		"output":     outputs,
		"usage": map[string]any{
			// Responses 口径 input_tokens 含缓存命中部分（Anthropic 出口三桶相加还原）。
			"input_tokens":  freshInput + cacheRead + cacheCreation,
			"output_tokens": outputTokens,
			"total_tokens":  freshInput + cacheRead + cacheCreation + outputTokens,
			"output_tokens_details": map[string]any{
				"total_tokens": outputTokens,
			},
			"input_tokens_details": map[string]any{
				"cached_tokens":          cacheRead,
				"cached_creation_tokens": cacheCreation,
			},
		},
	}
	if isMaxTokens {
		response["status"] = "incomplete"
		response["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	}
	return json.Marshal(response)
}

// ConvertResponsesResponseToAnthropic Responses 非流式响应 → Anthropic 格式
// （对齐 BuildAnthropicResponseFromResponses；status=failed/cancelled 或 error 对象 → 失败回退）。
func ConvertResponsesResponseToAnthropic(body []byte, model string, in, cached, out int64, reverseToolNames map[string]string) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return nil, errConvFailed
	}
	output, isArr := root["output"].([]any)
	if !isArr || len(output) == 0 {
		return nil, errConvFailed
	}
	if isResponsesFailureStatus(root) {
		return nil, errConvFailed
	}
	incompleteReason := ""
	if id, isObj := root["incomplete_details"].(map[string]any); isObj {
		incompleteReason = str(id["reason"])
	}
	if strings.EqualFold(str(root["status"]), "incomplete") &&
		!strings.EqualFold(incompleteReason, "max_output_tokens") {
		return nil, errConvFailed
	}

	var content []any
	hasToolUse := false
	for _, itemNode := range output {
		item, isObj := itemNode.(map[string]any)
		if !isObj {
			continue
		}
		typ := str(item["type"])
		if typ == "message" {
			parts, partsIsArr := item["content"].([]any)
			if !partsIsArr {
				continue
			}
			for _, partNode := range parts {
				part, isPartObj := partNode.(map[string]any)
				if !isPartObj {
					continue
				}
				partType := str(part["type"])
				if partType == "output_text" || partType == "text" || partType == "refusal" {
					text := ""
					if partType == "refusal" {
						text = orDef(str(part["refusal"]), orDef(str(part["text"]), ""))
					} else {
						text = str(part["text"])
					}
					if text != "" {
						content = append(content, map[string]any{"type": "text", "text": text})
					}
				} else if partType == "reasoning" || partType == "reasoning_summary" {
					summaryText := str(part["text"])
					if strings.TrimSpace(summaryText) != "" {
						content = append(content, map[string]any{"type": "thinking", "thinking": summaryText})
					}
				}
			}
		} else if typ == "reasoning" {
			encoded := str(item["encrypted_content"])
			if redacted, ok := tryDecodeAnthropicRedactedThinking(encoded); ok {
				content = append(content, redacted)
				continue
			}
			if thinkingText, signature, ok := tryDecodeAnthropicThinkingBridge(encoded); ok {
				block := map[string]any{"type": "thinking", "thinking": thinkingText}
				if signature != nil {
					block["signature"] = *signature
				}
				content = append(content, block)
				continue
			}
			// Responses 的 reasoning 输出项 → thinking block（无签名，仅客户端展示；
			// 客户端回传时请求方向按无桥接容器处理直接丢弃，不会构造非法签名块）。
			summaryText := concatSummaryText(item["summary"])
			if strings.TrimSpace(summaryText) == "" {
				summaryText = concatSummaryText(item["content"])
			}
			if strings.TrimSpace(summaryText) != "" {
				content = append(content, map[string]any{"type": "thinking", "thinking": summaryText})
			}
		} else if typ == "function_call" || typ == "custom_tool_call" {
			hasToolUse = true
			var toolInput map[string]any
			if typ == "custom_tool_call" {
				customInput := ""
				if s, isStr := item["input"].(string); isStr {
					customInput = s
				} else if item["input"] != nil {
					b, _ := json.Marshal(item["input"])
					customInput = string(b)
				}
				toolInput = map[string]any{"input": customInput}
			} else {
				arguments := orDef(str(item["arguments"]), "{}")
				if strings.TrimSpace(arguments) == "" {
					arguments = "{}"
				}
				toolInput = map[string]any{}
				if parsed, ok := parseJSONOrEmptyObj(arguments).(map[string]any); ok {
					toolInput = parsed
				}
			}
			rawName := str(item["name"])
			restoredName := rawName
			if mapped, ok := reverseToolNames[rawName]; ok {
				restoredName = mapped
			}
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    sanitizeAnthropicToolUseId(str(item["call_id"])),
				"name":  restoredName,
				"input": toolInput,
			})
		}
	}
	if len(content) == 0 {
		return nil, errConvFailed
	}

	status := orDef(str(root["status"]), "completed")
	stopReason := "end_turn"
	if hasToolUse {
		stopReason = "tool_use"
	} else if strings.EqualFold(incompleteReason, "max_output_tokens") || strings.EqualFold(status, "incomplete") {
		stopReason = "max_tokens"
	}

	usage := mapOf(root["usage"])
	usageInput, hasUsageInput := int64Of(usage["input_tokens"])
	usageOutput, hasUsageOutput := int64Of(usage["output_tokens"])
	details, _ := usage["input_tokens_details"].(map[string]any)
	cacheRead := cached
	if details != nil {
		if v, has := int64Of(details["cached_tokens"]); has {
			cacheRead = v
		}
	}
	cacheWrite := int64(0)
	if details != nil {
		if v, has := int64Of(details["cached_creation_tokens"]); has {
			cacheWrite = v
		} else if v, has := int64Of(details["cache_write_tokens"]); has {
			cacheWrite = v
		}
	}
	// Responses input_tokens 含缓存；Anthropic 出口口径 input_tokens 不含缓存（官方三桶加法）。
	freshInput := in
	if hasUsageInput {
		freshInput = usageInput - cacheRead - cacheWrite
		if freshInput < 0 {
			freshInput = 0
		}
	}
	effectiveOutput := out
	if hasUsageOutput {
		effectiveOutput = usageOutput
	}

	responseID := str(root["id"])
	if strings.TrimSpace(responseID) == "" {
		responseID = "msg_" + randHex(32)
	}
	return json.Marshal(map[string]any{
		"id":            responseID,
		"type":          "message",
		"role":          "assistant",
		"model":         modelOf(root, model),
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":                freshInput,
			"cache_creation_input_tokens": cacheWrite,
			"cache_read_input_tokens":     cacheRead,
			"output_tokens":               effectiveOutput,
		},
	})
}

// isResponsesFailureStatus 对齐 .NET IsResponsesFailureStatus。
func isResponsesFailureStatus(root map[string]any) bool {
	status := str(root["status"])
	if strings.EqualFold(status, "failed") || strings.EqualFold(status, "cancelled") {
		return true
	}
	_, isErrorObj := root["error"].(map[string]any)
	return isErrorObj
}

// concatSummaryText 拼接 summary/content 数组内各对象的 text 字段。
func concatSummaryText(v any) string {
	parts, isArr := v.([]any)
	if !isArr {
		return ""
	}
	var sb strings.Builder
	for _, p := range parts {
		po, isObj := p.(map[string]any)
		if !isObj {
			continue
		}
		if t, isStr := po["text"].(string); isStr {
			sb.WriteString(t)
		}
	}
	return sb.String()
}

// int64Of 数值提取（缺失 → false）。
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

// modelOf .NET `root["model"]?.DeepClone() ?? fallback`：上游 model 原样回显（任意 JSON 值）。
func modelOf(root map[string]any, fallback string) any {
	if mv, has := root["model"]; has && mv != nil {
		return mv
	}
	return fallback
}

func timeNowSec() int64 { return int64(currentUnixSec()) }

// ---- 共享导出（供 responses 桥 Chat→Responses 方向复用）----

// ResponsesToolDef 对齐 .NET ResponsesToolDefinition（导出别名）。
type ResponsesToolDef = responsesToolDef

// ConfigureResponsesToolDefs 对齐 .NET ConfigureResponsesTools：请求体 tools → 定义表。
func ConfigureResponsesToolDefs(requestBody []byte) map[string]ResponsesToolDef {
	return configureResponsesTools(requestBody)
}

// ResponsesCall 对齐 .NET ResponsesCall：tool_use → Responses 顶层工具调用 item。
func ResponsesCall(id, callID, name, arguments string, defs map[string]ResponsesToolDef) map[string]any {
	return responsesCall(id, callID, name, arguments, defs)
}
