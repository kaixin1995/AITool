package responses

// G4.3 Chat <-> Responses 双向请求与 Responses -> Chat 非流式响应桥接（对齐 .NET ProxyProtocolBridge.Responses.cs）。

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kaixin1995/AITool/go/plugins/protocols/a2r"
	"github.com/kaixin1995/AITool/go/plugins/protocols/codextools"
)

type pendingChatCall struct {
	CallID   string
	SourceID string
	IsCustom bool
	Consumed bool
}

// ConvertChatRequestToResponses 将 Chat Completions 请求转换为 Responses API 请求。
func ConvertChatRequestToResponses(body []byte, model string, streaming bool) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return body, nil
	}

	toolNameForwardMap, _ := a2r.BuildResponsesToolNameMaps(extractChatToolNames(root))
	customToolNames := map[string]bool{}
	functionToolNames := map[string]bool{}
	for _, t := range arrOf(root["tools"]) {
		to := mapOf(t)
		if to == nil {
			continue
		}
		typ := str(to["type"])
		if strings.EqualFold(typ, "function") {
			if fn := mapOf(to["function"]); fn != nil && str(fn["name"]) != "" {
				functionToolNames[str(fn["name"])] = true
			}
		} else if strings.EqualFold(typ, "custom") {
			def := mapOf(to["custom"])
			if def == nil {
				def = to
			}
			if n := str(def["name"]); n != "" {
				customToolNames[n] = true
			}
		}
	}
	for n := range functionToolNames {
		delete(customToolNames, n)
	}

	input := []any{}
	var sysParts []string
	var pendingCalls []pendingChatCall

	for msgIdx, sm := range arrOf(root["messages"]) {
		msg := mapOf(sm)
		if msg == nil {
			continue
		}
		role := strings.TrimSpace(str(msg["role"]))
		if role == "" {
			continue
		}

		if strings.EqualFold(role, "system") {
			if t := extractTextContent(msg["content"]); strings.TrimSpace(t) != "" {
				sysParts = append(sysParts, t)
			}
			continue
		}

		if strings.EqualFold(role, "tool") {
			rawToolCallID := str(msg["tool_call_id"])
			matchedIdx := -1
			for p := range pendingCalls {
				if pendingCalls[p].Consumed {
					continue
				}
				if rawToolCallID == "" || pendingCalls[p].SourceID == rawToolCallID || pendingCalls[p].CallID == rawToolCallID {
					matchedIdx = p
					break
				}
			}
			outputContent := convertChatToolContentToResponsesOutput(msg["content"])
			if matchedIdx >= 0 {
				pendingCalls[matchedIdx].Consumed = true
				matched := pendingCalls[matchedIdx]
				outType := "function_call_output"
				if matched.IsCustom {
					outType = "custom_tool_call_output"
				}
				input = append(input, map[string]any{
					"type":    outType,
					"call_id": matched.CallID,
					"output":  outputContent,
				})
			} else if strings.TrimSpace(rawToolCallID) == "" {
				fallbackText := ""
				if s, ok := outputContent.(string); ok {
					fallbackText = s
				} else {
					b, _ := json.Marshal(outputContent)
					fallbackText = string(b)
				}
				if strings.TrimSpace(fallbackText) == "" {
					fallbackText = "(empty)"
				}
				input = append(input, map[string]any{
					"type": "message",
					"role": "user",
					"content": []any{
						map[string]any{"type": "input_text", "text": "Tool output:\n" + fallbackText},
					},
				})
			} else {
				input = append(input, map[string]any{
					"type":    "function_call_output",
					"call_id": codextools.ShortenCodexCallId(rawToolCallID),
					"output":  outputContent,
				})
			}
			continue
		}

		pendingCalls = pendingCalls[:0]
		contentItems, err := convertChatContentToResponses(msg["content"], role)
		if err != nil {
			return nil, err
		}
		isAssistant := strings.EqualFold(role, "assistant")
		if !isAssistant || len(contentItems) > 0 {
			input = append(input, map[string]any{
				"type":    "message",
				"role":    role,
				"content": contentItems,
			})
		}

		if isAssistant {
			for callIdx, tc := range arrOf(msg["tool_calls"]) {
				tcObj := mapOf(tc)
				if tcObj == nil {
					continue
				}
				sourceCallID := str(tcObj["id"])
				respCallID := fmt.Sprintf("call_missing_%d_%d", msgIdx, callIdx)
				if strings.TrimSpace(sourceCallID) != "" {
					respCallID = codextools.ShortenCodexCallId(sourceCallID)
				}
				callType := str(tcObj["type"])
				isCustomCall := strings.EqualFold(callType, "custom")
				var rawToolName string
				if isCustomCall {
					if co := mapOf(tcObj["custom"]); co != nil {
						rawToolName = str(co["name"])
					}
				} else if fn := mapOf(tcObj["function"]); fn != nil {
					rawToolName = str(fn["name"])
				}
				if !isCustomCall && customToolNames[rawToolName] {
					isCustomCall = true
				}
				pendingCalls = append(pendingCalls, pendingChatCall{
					CallID:   respCallID,
					SourceID: sourceCallID,
					IsCustom: isCustomCall,
				})
				shortName := rawToolName
				if shortName != "" {
					shortName = a2r.MapShortToolName(shortName, toolNameForwardMap)
				}
				if isCustomCall {
					var customInputNode any
					if co := mapOf(tcObj["custom"]); co != nil {
						customInputNode = co["input"]
					}
					if customInputNode == nil {
						if fn := mapOf(tcObj["function"]); fn != nil {
							customInputNode = fn["arguments"]
						}
					}
					customInput := ""
					if s, ok := customInputNode.(string); ok {
						customInput = s
					} else if customInputNode != nil {
						b, _ := json.Marshal(customInputNode)
						customInput = string(b)
					}
					input = append(input, map[string]any{
						"type":    "custom_tool_call",
						"id":      "ctc_" + randHex(32),
						"call_id": respCallID,
						"name":    shortName,
						"input":   customInput,
					})
					continue
				}
				argsStr := "{}"
				if fn := mapOf(tcObj["function"]); fn != nil && fn["arguments"] != nil {
					switch av := fn["arguments"].(type) {
					case string:
						if strings.TrimSpace(av) != "" {
							argsStr = av
						}
					default:
						b, _ := json.Marshal(av)
						argsStr = string(b)
					}
				}
				input = append(input, map[string]any{
					"type":      "function_call",
					"id":        "fc_" + randHex(32),
					"call_id":   respCallID,
					"name":      shortName,
					"arguments": argsStr,
				})
			}
		}
	}

	payload := map[string]any{
		"model":  model,
		"stream": streaming,
		"input":  input,
	}
	if len(sysParts) > 0 {
		payload["instructions"] = strings.Join(sysParts, "\n")
	}

	copyIf(root, payload, "temperature")
	copyIf(root, payload, "top_p")
	copyIf(root, payload, "user")
	copyIf(root, payload, "metadata")
	copyIf(root, payload, "store")
	copyIf(root, payload, "service_tier")
	if _, hasStore := payload["store"]; !hasStore || payload["store"] == nil {
		payload["store"] = false
	}

	if v, has := root["max_completion_tokens"]; has && v != nil {
		payload["max_output_tokens"] = v
	} else if v, has := root["max_tokens"]; has && v != nil {
		payload["max_output_tokens"] = v
	}

	reasoningObj := map[string]any{}
	if rm := mapOf(root["reasoning"]); rm != nil {
		if eff := strings.TrimSpace(str(rm["effort"])); eff != "" {
			reasoningObj["effort"] = eff
		}
		if sum := strings.TrimSpace(str(rm["summary"])); sum != "" {
			reasoningObj["summary"] = sum
		}
		if genSum := strings.TrimSpace(str(rm["generate_summary"])); genSum != "" {
			reasoningObj["generate_summary"] = genSum
		}
	}
	if re := strings.TrimSpace(str(root["reasoning_effort"])); re != "" {
		reasoningObj["effort"] = re
	}
	if len(reasoningObj) > 0 {
		payload["reasoning"] = reasoningObj
	}

	if rf := mapOf(root["response_format"]); rf != nil {
		rfType := str(rf["type"])
		var format map[string]any
		switch rfType {
		case "json_schema":
			schema := mapOf(rf["json_schema"])
			if schema == nil || schema["name"] == nil || mapOf(schema["schema"]) == nil {
				return nil, fmt.Errorf("responses: Chat json_schema requires name and schema")
			}
			format = cloneMap(schema)
			format["type"] = "json_schema"
		case "json_object", "text":
			format = cloneMap(rf)
		default:
			return nil, fmt.Errorf("responses: unsupported Chat response_format %q", rfType)
		}
		payload["text"] = map[string]any{"format": format}
	}

	if toolsArr := arrOf(root["tools"]); toolsArr != nil {
		respTools := make([]any, 0, len(toolsArr))
		for _, tn := range toolsArr {
			to := mapOf(tn)
			if to == nil {
				continue
			}
			toolType := orDef(str(to["type"]), "function")
			if strings.EqualFold(toolType, "custom") {
				defObj := mapOf(to["custom"])
				if defObj == nil {
					defObj = to
				}
				customCopy := cloneMap(defObj)
				customCopy["type"] = "custom"
				if cn := str(customCopy["name"]); cn != "" {
					customCopy["name"] = a2r.MapShortToolName(cn, toolNameForwardMap)
				}
				respTools = append(respTools, customCopy)
			} else if strings.EqualFold(toolType, "function") {
				fn := mapOf(to["function"])
				fnName := ""
				var desc, params, strict any
				if fn != nil {
					fnName = str(fn["name"])
					desc = fn["description"]
					params = fn["parameters"]
					strict = fn["strict"]
				}
				shortName := ""
				if fnName != "" {
					shortName = a2r.MapShortToolName(fnName, toolNameForwardMap)
				}
				if strict == nil {
					strict = false
				}
				ct := map[string]any{
					"type":       "function",
					"name":       shortName,
					"parameters": codextools.SanitizeResponsesParametersSchema(params),
					"strict":     strict,
				}
				if desc != nil {
					ct["description"] = desc
				}
				respTools = append(respTools, ct)
			} else {
				respTools = append(respTools, cloneMap(to))
			}
		}
		payload["tools"] = respTools
	}

	if tc, has := root["tool_choice"]; has && tc != nil {
		payload["tool_choice"] = convertChatToolChoiceToResponses(tc, toolNameForwardMap)
	}
	if p, ok := root["parallel_tool_calls"].(bool); ok {
		payload["parallel_tool_calls"] = p
	}

	return marshal(payload, body), nil
}

// ConvertResponsesRequestToChat 将 Responses API 请求转换为 Chat Completions 请求。
func ConvertResponsesRequestToChat(body []byte, model string, streaming bool, keepReasoning bool) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return body, nil
	}
	var err error
	root, err = a2r.ApplyResponsesAllowedTools(root)
	if err != nil {
		return nil, err
	}

	messages := []any{}
	if sys, ok := root["instructions"].(string); ok && strings.TrimSpace(sys) != "" {
		messages = append(messages, map[string]any{"role": "system", "content": sys})
	}

	switch inp := root["input"].(type) {
	case string:
		messages = append(messages, map[string]any{"role": "user", "content": inp})
	case []any:
		if err := parseResponsesInputToMessages(inp, &messages, keepReasoning); err != nil {
			return nil, err
		}
	}

	payload := map[string]any{
		"model":    model,
		"messages": messages,
		"stream":   streaming,
	}

	copyIf(root, payload, "temperature")
	copyIf(root, payload, "top_p")
	copyIf(root, payload, "user")
	copyIf(root, payload, "metadata")
	copyIf(root, payload, "store")
	if _, hasStore := payload["store"]; !hasStore || payload["store"] == nil {
		payload["store"] = false
	}
	if v, has := root["max_output_tokens"]; has && v != nil {
		payload["max_tokens"] = v
	}

	if rm := mapOf(root["reasoning"]); rm != nil && rm["effort"] != nil {
		payload["reasoning_effort"] = rm["effort"]
	}
	if payload["reasoning_effort"] == nil {
		if oc := mapOf(root["output_config"]); oc != nil && oc["effort"] != nil {
			payload["reasoning_effort"] = oc["effort"]
		}
	}

	responsesTools := a2r.ResponsesToolsIter(root)
	if len(responsesTools) > 0 {
		chatTools := make([]any, 0, len(responsesTools))
		for _, entry := range responsesTools {
			toolObj := entry.Tool
			toolNS := entry.Namespace
			toolType := orDef(str(toolObj["type"]), "function")
			if toolType == "tool_search" && str(toolObj["execution"]) == "server" {
				return nil, fmt.Errorf("responses: server-side tool_search cannot be executed by a Chat upstream")
			}
			if toolType != "function" && toolType != "custom" && toolType != "tool_search" {
				return nil, fmt.Errorf("responses: tool %q cannot be executed by a Chat upstream", toolType)
			}
			fn := map[string]any{}
			if name := str(toolObj["name"]); name != "" {
				fn["name"] = a2r.FlatToolName(toolNS, name)
			}
			if toolType == "tool_search" {
				fn["name"] = "tool_search"
			}
			if desc, has := toolObj["description"]; has && desc != nil {
				fn["description"] = desc
			}
			if params, has := toolObj["parameters"]; has && params != nil {
				fn["parameters"] = params
			}
			if strict, has := toolObj["strict"]; has && strict != nil {
				fn["strict"] = strict
			}
			if toolType == "custom" {
				fn["parameters"] = a2r.CustomToolSchema()
			}
			chatTools = append(chatTools, map[string]any{
				"type":     "function",
				"function": fn,
			})
		}
		payload["tools"] = chatTools
		if tc, has := root["tool_choice"]; has && tc != nil {
			payload["tool_choice"] = convertResponsesToolChoiceToChat(tc, chatTools)
		}
	} else if tc, has := root["tool_choice"]; has && tc != nil {
		payload["tool_choice"] = convertResponsesToolChoiceToChat(tc, nil)
	}

	if streaming {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	copyIf(root, payload, "parallel_tool_calls")
	copyIf(root, payload, "service_tier")

	if textObj := mapOf(root["text"]); textObj != nil {
		if format := mapOf(textObj["format"]); format != nil {
			ft := str(format["type"])
			switch {
			case strings.EqualFold(ft, "json_object"):
				payload["response_format"] = map[string]any{"type": "json_object"}
			case strings.EqualFold(ft, "text"):
				payload["response_format"] = map[string]any{"type": "text"}
			case strings.EqualFold(ft, "json_schema"):
				schema := cloneMap(format)
				if nested := mapOf(format["json_schema"]); nested != nil {
					schema = cloneMap(nested)
				}
				delete(schema, "type")
				if schema["name"] == nil || mapOf(schema["schema"]) == nil {
					return nil, fmt.Errorf("responses: json_schema requires name and schema")
				}
				payload["response_format"] = map[string]any{"type": "json_schema", "json_schema": schema}
			default:
				return nil, fmt.Errorf("responses: unsupported text.format %q", ft)
			}
		}
	}

	return marshal(payload, body), nil
}

// ConvertResponsesResponseToChat Responses 非流式响应 -> Chat 格式（无工具名逆向表）。
func ConvertResponsesResponseToChat(body []byte, model string, in, cached, out int64) ([]byte, error) {
	return ConvertResponsesResponseToChatWithTools(body, model, in, cached, out, nil)
}

// ConvertResponsesResponseToChatWithTools Responses 非流式响应 -> Chat 格式（支持工具名逆向恢复）。
func ConvertResponsesResponseToChatWithTools(body []byte, model string, in, cached, out int64, reverseToolNames map[string]string) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return nil, nil
	}
	output, isArr := root["output"].([]any)
	if !isArr {
		return nil, nil
	}

	isIncompleteLength := false
	if status := str(root["status"]); status != "" {
		if strings.EqualFold(status, "failed") || strings.EqualFold(status, "cancelled") {
			return nil, nil
		}
		if strings.EqualFold(status, "incomplete") {
			inc := mapOf(root["incomplete_details"])
			reason := ""
			if inc != nil {
				reason = str(inc["reason"])
			}
			if strings.EqualFold(reason, "max_output_tokens") || strings.EqualFold(reason, "max_tokens") {
				isIncompleteLength = true
			} else {
				return nil, nil
			}
		}
	}
	if mapOf(root["error"]) != nil {
		return nil, nil
	}

	respID := orDef(str(root["id"]), "chatcmpl-"+randHex(32))
	respModel := orDef(str(root["model"]), model)
	createdAt := int64(num(root["created_at"]))
	if createdAt == 0 {
		createdAt = timeNowSec()
	}

	var contentText, reasoningText string
	var hasContent bool
	toolCalls := []any{}
	finish := "stop"

	for _, rawItem := range output {
		item := mapOf(rawItem)
		if item == nil {
			continue
		}
		itemType := str(item["type"])
		switch {
		case strings.EqualFold(itemType, "message"):
			var textParts []string
			for _, p := range arrOf(item["content"]) {
				po := mapOf(p)
				if po == nil {
					continue
				}
				pt := str(po["type"])
				switch {
				case strings.EqualFold(pt, "output_text") || strings.EqualFold(pt, "text"):
					if t, ok := po["text"].(string); ok {
						textParts = append(textParts, t)
					}
				case strings.EqualFold(pt, "refusal"):
					ref := orDef(str(po["refusal"]), str(po["text"]))
					if ref != "" {
						textParts = append(textParts, ref)
					}
				case strings.EqualFold(pt, "reasoning") || strings.EqualFold(pt, "reasoning_summary"):
					if t, ok := po["text"].(string); ok {
						reasoningText += t
					}
				}
			}
			if len(textParts) > 0 {
				contentText += strings.Join(textParts, "")
				hasContent = true
			}
		case strings.EqualFold(itemType, "reasoning"):
			for _, sp := range arrOf(item["summary"]) {
				if sm := mapOf(sp); sm != nil {
					if t, ok := sm["text"].(string); ok {
						reasoningText += t
					}
				}
			}
			for _, cp := range arrOf(item["content"]) {
				if cm := mapOf(cp); cm != nil {
					if t, ok := cm["text"].(string); ok {
						reasoningText += t
					}
				}
			}
		case strings.EqualFold(itemType, "function_call") || strings.EqualFold(itemType, "custom_tool_call"):
			isCustom := strings.EqualFold(itemType, "custom_tool_call")
			callID := orDef(str(item["call_id"]), "call_"+randHex(32))
			rawToolName := str(item["name"])
			toolName := restoreToolName(rawToolName, reverseToolNames)
			var arguments string
			if isCustom {
				ci := ""
				if s, ok := item["input"].(string); ok {
					ci = s
				} else if item["input"] != nil {
					b, _ := json.Marshal(item["input"])
					ci = string(b)
				}
				b, _ := json.Marshal(map[string]any{"input": ci})
				arguments = string(b)
			} else {
				if s, ok := item["arguments"].(string); ok && strings.TrimSpace(s) != "" {
					arguments = s
				} else if item["arguments"] != nil {
					if _, isStr := item["arguments"].(string); !isStr {
						b, _ := json.Marshal(item["arguments"])
						arguments = string(b)
					}
				}
				if strings.TrimSpace(arguments) == "" {
					arguments = "{}"
				}
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      toolName,
					"arguments": arguments,
				},
			})
			if !isIncompleteLength {
				finish = "tool_calls"
			}
		}
	}
	if isIncompleteLength {
		finish = "length"
	}
	if len(toolCalls) == 0 && strings.TrimSpace(contentText) == "" && strings.TrimSpace(reasoningText) == "" {
		return nil, nil
	}

	usage := mapOf(root["usage"])
	promptTokens := in
	completionTokens := out
	cachedT := cached
	inputFromUsage := false
	if usage != nil {
		if v, ok := int64Of(usage["input_tokens"]); ok {
			promptTokens = v
			inputFromUsage = true
		}
		if v, ok := int64Of(usage["output_tokens"]); ok {
			completionTokens = v
		}
		if d := mapOf(usage["input_tokens_details"]); d != nil {
			if v, ok := int64Of(d["cached_tokens"]); ok {
				cachedT = v
			}
		}
	}
	if !inputFromUsage {
		promptTokens += cachedT
	}

	msg := map[string]any{
		"role":    "assistant",
		"content": "",
	}
	if hasContent {
		msg["content"] = contentText
	}
	if strings.TrimSpace(reasoningText) != "" {
		msg["reasoning_content"] = reasoningText
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}

	outObj := map[string]any{
		"id":      respID,
		"object":  "chat.completion",
		"created": createdAt,
		"model":   respModel,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
		"usage": map[string]any{
			"prompt_tokens": promptTokens,
			"prompt_tokens_details": map[string]any{
				"cached_tokens":          cachedT,
				"cached_creation_tokens": int64(0),
			},
			"completion_tokens": completionTokens,
			"total_tokens":      promptTokens + completionTokens,
		},
	}
	return json.Marshal(outObj)
}

// BuildChatReverseToolNames 构建 Responses->Chat 响应Tool名还原表。
func BuildChatReverseToolNames(originalChatRequest []byte) map[string]string {
	if len(originalChatRequest) == 0 {
		return nil
	}
	var root map[string]any
	if unmarshalJSON(originalChatRequest, &root) != nil || root == nil {
		return nil
	}
	_, reverse := a2r.BuildResponsesToolNameMaps(extractChatToolNames(root))
	if len(reverse) == 0 {
		return nil
	}
	return reverse
}

func extractChatToolNames(root map[string]any) []string {
	var names []string
	for _, t := range arrOf(root["tools"]) {
		to := mapOf(t)
		if to == nil {
			continue
		}
		if strings.EqualFold(orDef(str(to["type"]), "function"), "function") {
			if fn := mapOf(to["function"]); fn != nil {
				if n := str(fn["name"]); n != "" {
					names = append(names, n)
				}
			}
		}
	}
	return names
}

func convertChatContentToResponses(content any, role string) ([]any, error) {
	if content == nil {
		return []any{}, nil
	}
	isAssistant := strings.EqualFold(role, "assistant")
	textType := "input_text"
	if isAssistant {
		textType = "output_text"
	}
	if s, ok := content.(string); ok {
		if isAssistant && s == "" {
			return []any{}, nil
		}
		return []any{map[string]any{"type": textType, "text": s}}, nil
	}
	parts := arrOf(content)
	if parts == nil {
		return []any{}, nil
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		if rs, ok := p.(string); ok {
			if isAssistant && rs == "" {
				continue
			}
			out = append(out, map[string]any{"type": textType, "text": rs})
			continue
		}
		po := mapOf(p)
		if po == nil {
			continue
		}
		pt := str(po["type"])
		switch {
		case strings.EqualFold(pt, "text") || strings.EqualFold(pt, "input_text") || strings.EqualFold(pt, "output_text"):
			txt := ""
			if s, ok := po["text"].(string); ok {
				txt = s
			}
			if isAssistant && txt == "" {
				continue
			}
			out = append(out, map[string]any{"type": textType, "text": txt})
		case strings.EqualFold(pt, "refusal"):
			rt := orDef(str(po["refusal"]), str(po["text"]))
			if rt != "" {
				if strings.EqualFold(role, "assistant") {
					out = append(out, map[string]any{"type": "refusal", "refusal": rt})
				} else {
					out = append(out, map[string]any{"type": "input_text", "text": rt})
				}
			}
		case strings.EqualFold(pt, "image_url"):
			iu := mapOf(po["image_url"])
			u := ""
			if iu != nil {
				u = str(iu["url"])
			}
			if strings.TrimSpace(u) == "" {
				return nil, fmt.Errorf("responses: Chat image requires a URL")
			}
			out = append(out, map[string]any{"type": "input_image", "image_url": u})
		case strings.EqualFold(pt, "input_image"):
			if u := str(po["image_url"]); strings.TrimSpace(u) != "" {
				out = append(out, map[string]any{"type": "input_image", "image_url": u})
			}
		case strings.EqualFold(pt, "file"):
			if fo := mapOf(po["file"]); fo != nil {
				item := map[string]any{"type": "input_file"}
				for _, fk := range []string{"file_data", "file_url", "file_id", "filename"} {
					if fv := str(fo[fk]); fv != "" {
						item[fk] = fv
					}
				}
				if len(item) > 1 {
					out = append(out, item)
				}
			}
		case strings.EqualFold(pt, "input_file"):
			out = append(out, cloneMap(po))
		}
	}
	return out, nil
}

func convertChatToolContentToResponsesOutput(content any) any {
	if content == nil {
		return ""
	}
	if s, ok := content.(string); ok {
		return s
	}
	parts := arrOf(content)
	if parts == nil {
		b, _ := json.Marshal(content)
		return string(b)
	}
	hasMultimodal := false
	for _, p := range parts {
		if po := mapOf(p); po != nil {
			switch str(po["type"]) {
			case "image_url", "input_image", "file", "input_file":
				hasMultimodal = true
			}
		}
	}
	if !hasMultimodal {
		texts := make([]string, 0, len(parts))
		for _, p := range parts {
			po := mapOf(p)
			if po != nil && (str(po["type"]) == "text" || str(po["type"]) == "input_text") {
				if t, ok := po["text"].(string); ok {
					texts = append(texts, t)
					continue
				}
			}
			b, _ := json.Marshal(p)
			texts = append(texts, string(b))
		}
		return strings.Join(texts, "\n")
	}
	converted, err := convertChatContentToResponses(parts, "user")
	if err != nil {
		b, _ := json.Marshal(content)
		return string(b)
	}
	return converted
}

func convertChatToolChoiceToResponses(tc any, forward map[string]string) any {
	if s, ok := tc.(string); ok {
		return s
	}
	obj := mapOf(tc)
	if obj != nil && strings.EqualFold(str(obj["type"]), "function") {
		if fn := mapOf(obj["function"]); fn != nil {
			if n := str(fn["name"]); strings.TrimSpace(n) != "" {
				return map[string]any{
					"type": "function",
					"name": a2r.MapShortToolName(n, forward),
				}
			}
		}
	}
	return tc
}

func parseResponsesInputToMessages(inputArray []any, messages *[]any, keepReasoning bool) error {
	var lastAssistant map[string]any
	var pendingReasoning strings.Builder
	for _, item := range inputArray {
		itemObj := mapOf(item)
		if itemObj == nil {
			continue
		}
		typ := str(itemObj["type"])
		if typ == "additional_tools" {
			continue
		}
		if typ == "reasoning" {
			if keepReasoning {
				for _, sp := range arrOf(itemObj["summary"]) {
					if sm := mapOf(sp); sm != nil {
						pendingReasoning.WriteString(str(sm["text"]))
					}
				}
			}
			continue
		}
		if typ == "function_call_output" || typ == "custom_tool_call_output" || typ == "tool_search_output" {
			outVal := itemObj["output"]
			if outVal == nil && itemObj["tools"] != nil {
				b, _ := json.Marshal(itemObj["tools"])
				outVal = string(b)
			}
			if outVal == nil {
				outVal = ""
			} else if _, isArr := outVal.([]any); isArr {
				if converted, cerr := convertResponsesContentToChat(outVal); cerr == nil {
					outVal = converted
				} else {
					b, _ := json.Marshal(outVal)
					outVal = string(b)
				}
			}
			*messages = append(*messages, map[string]any{
				"role":         "tool",
				"tool_call_id": orDef(str(itemObj["call_id"]), ""),
				"content":      outVal,
			})
			lastAssistant = nil
			continue
		}
		if typ == "function_call" || typ == "custom_tool_call" || typ == "tool_search_call" {
			if lastAssistant == nil {
				lastAssistant = map[string]any{"role": "assistant", "content": ""}
				if pendingReasoning.Len() > 0 {
					lastAssistant["reasoning_content"] = pendingReasoning.String()
					pendingReasoning.Reset()
				}
				*messages = append(*messages, lastAssistant)
			}
			tcs, _ := lastAssistant["tool_calls"].([]any)
			name := a2r.FlatToolName(str(itemObj["namespace"]), str(itemObj["name"]))
			if typ == "tool_search_call" {
				name = "tool_search"
			}
			var args string
			if typ == "custom_tool_call" {
				b, _ := json.Marshal(map[string]any{"input": str(itemObj["input"])})
				args = string(b)
			} else if s, ok := itemObj["arguments"].(string); ok {
				args = s
			} else if itemObj["arguments"] != nil {
				b, _ := json.Marshal(itemObj["arguments"])
				args = string(b)
			}
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			callID := str(itemObj["call_id"])
			if callID == "" {
				callID = str(itemObj["id"])
			}
			tcs = append(tcs, map[string]any{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": args,
				},
			})
			lastAssistant["tool_calls"] = tcs
			continue
		}
		if role := str(itemObj["role"]); role != "" {
			content, err := convertResponsesContentToChat(itemObj["content"])
			if err != nil {
				return err
			}
			msg := map[string]any{"role": role, "content": content}
			if role == "assistant" && pendingReasoning.Len() > 0 {
				msg["reasoning_content"] = pendingReasoning.String()
				pendingReasoning.Reset()
			} else if role != "assistant" {
				pendingReasoning.Reset()
			}
			*messages = append(*messages, msg)
			if role == "assistant" {
				lastAssistant = msg
			} else {
				lastAssistant = nil
			}
		}
	}
	return nil
}

func convertResponsesContentToChat(content any) (any, error) {
	if content == nil {
		return "", nil
	}
	if s, ok := content.(string); ok {
		return s, nil
	}
	items := arrOf(content)
	if items == nil {
		return content, nil
	}
	result := make([]any, 0, len(items))
	for _, it := range items {
		io := mapOf(it)
		if io == nil {
			continue
		}
		switch str(io["type"]) {
		case "input_text", "output_text", "text":
			result = append(result, map[string]any{"type": "text", "text": str(io["text"])})
		case "refusal":
			rf := orDef(str(io["refusal"]), str(io["text"]))
			result = append(result, map[string]any{"type": "text", "text": rf})
		case "input_image":
			u := str(io["image_url"])
			if strings.TrimSpace(u) == "" {
				return nil, fmt.Errorf("responses: image requires image_url for Chat upstream")
			}
			result = append(result, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
		case "input_file":
			return nil, fmt.Errorf("responses: file input cannot be converted to Chat safely")
		default:
			return nil, fmt.Errorf("responses: content block %q cannot be converted to Chat safely", str(io["type"]))
		}
	}
	if len(result) == 1 {
		if first := mapOf(result[0]); first != nil && str(first["type"]) == "text" {
			return first["text"], nil
		}
	}
	return result, nil
}

func convertResponsesToolChoiceToChat(tc any, availableTools []any) any {
	if s, ok := tc.(string); ok {
		if strings.EqualFold(s, "required") && availableTools != nil && len(availableTools) == 0 {
			return "none"
		}
		return s
	}
	obj := mapOf(tc)
	if obj != nil {
		typ := str(obj["type"])
		if (typ == "function" || typ == "custom") && obj["name"] != nil {
			fnName := a2r.FlatToolName(str(obj["namespace"]), str(obj["name"]))
			exists := availableTools == nil
			if !exists {
				for _, t := range availableTools {
					if to := mapOf(t); to != nil && strings.EqualFold(str(to["type"]), "function") {
						if fn := mapOf(to["function"]); fn != nil && str(fn["name"]) == fnName {
							exists = true
							break
						}
					}
				}
			}
			if exists {
				return map[string]any{
					"type":     "function",
					"function": map[string]any{"name": fnName},
				}
			}
			return "none"
		}
		return "none"
	}
	return tc
}

func extractTextContent(content any) string {
	if content == nil {
		return ""
	}
	if s, ok := content.(string); ok {
		return s
	}
	var textParts []string
	for _, p := range arrOf(content) {
		if pi := mapOf(p); pi != nil && pi["type"] == "text" {
			if t, ok := pi["text"].(string); ok {
				textParts = append(textParts, t)
			}
		}
	}
	return strings.Join(textParts, "\n")
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}
