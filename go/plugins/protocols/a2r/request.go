package a2r

// G4.4 Anthropic↔Responses 直转桥接器 —— 请求方向。
// 对齐 .NET BuildResponsesRequestFromAnthropic / BuildAnthropicRequestFromResponses。

import (
	"encoding/json"
	"log/slog"
	"strings"
)

// AnthropicToResponses Anthropic 请求 → Responses 请求（对齐 BuildResponsesRequestFromAnthropic）。
func AnthropicToResponses(body []byte, model string, streaming bool) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return body, nil
	}
	toolNameForwardMap, _ := buildResponsesToolNameMaps(extractAnthropicToolNames(root))

	input := []any{}
	var instructions string
	if sys, has := root["system"]; has && sys != nil {
		systemText := extractSystemContent(sys)
		if strings.TrimSpace(systemText) != "" {
			instructions = systemText
		}
	}

	pendingToolUseIds := []string{}
	for _, sm := range arrOf(root["messages"]) {
		msg := mapOf(sm)
		if msg == nil {
			continue
		}
		role := orDef(str(msg["role"]), "user")

		// messages 数组里混入的 system 条目（claude-code 新版常见）合并进 instructions，
		// Responses 的 input 不接受 system 角色的消息项。
		if strings.EqualFold(role, "system") {
			extra := extractOpenAiContentAsString(msg["content"])
			if strings.TrimSpace(extra) != "" {
				if strings.TrimSpace(instructions) == "" {
					instructions = extra
				} else {
					instructions = instructions + "\n\n" + extra
				}
			}
			continue
		}

		rawBlocks, isArr := msg["content"].([]any)
		if !isArr {
			pendingToolUseIds = pendingToolUseIds[:0]
			// 字符串 content：user/assistant 纯文本各生成一个 message 输出项。
			plainText, isStr := msg["content"].(string)
			if !isStr {
				if msg["content"] == nil {
					plainText = ""
				} else {
					b, _ := json.Marshal(msg["content"])
					plainText = string(b)
				}
			}
			if strings.TrimSpace(plainText) != "" {
				textType := "input_text"
				if strings.EqualFold(role, "assistant") {
					textType = "output_text"
				}
				input = append(input, buildResponsesMessageItem(role, []any{
					map[string]any{"type": textType, "text": plainText},
				}))
			}
			continue
		}

		blocks := rawBlocks
		if strings.EqualFold(role, "user") && len(pendingToolUseIds) > 0 {
			blocks = alignAnthropicToolResults(rawBlocks, pendingToolUseIds)
		}
		pendingToolUseIds = pendingToolUseIds[:0]

		// 内容块按到达顺序转换；文本累积成 message 输出项，工具调用紧跟其后作为顶层 item。
		var pendingParts []any
		for _, blk := range blocks {
			blockObj := mapOf(blk)
			if blockObj == nil {
				continue
			}
			typ := str(blockObj["type"])

			if typ == "text" {
				text, _ := blockObj["text"].(string)
				if text == "" {
					continue
				}
				textType := "input_text"
				if strings.EqualFold(role, "assistant") {
					textType = "output_text"
				}
				pendingParts = append(pendingParts, map[string]any{"type": textType, "text": text})
			} else if typ == "thinking" || typ == "redacted_thinking" {
				// Claude 的 thinking 与签名不是 Responses 侧可验证的 provider state：
				// 桥接信封无法重建合法 encrypted_content，历史块按丢弃处理。
				input, pendingParts = flushPendingMessageItem(input, pendingParts, role)
			} else if typ == "image" {
				imgSrc := mapOf(blockObj["source"])
				if imgSrc == nil {
					return nil, convErr("Unsupported Anthropic image source.")
				}
				sourceType := str(imgSrc["type"])
				mediaType := orDef(str(imgSrc["media_type"]), "image/png")
				data := str(imgSrc["data"])
				var url string
				switch {
				case sourceType == "url":
					url = str(imgSrc["url"])
				case sourceType == "base64" && data != "":
					url = "data:" + mediaType + ";base64," + data
				}
				if strings.TrimSpace(url) == "" {
					return nil, convErr("Unsupported Anthropic image source.")
				}
				pendingParts = append(pendingParts, map[string]any{"type": "input_image", "image_url": url})
			} else if typ == "document" {
				docSrc := mapOf(blockObj["source"])
				if docSrc == nil {
					return nil, convErr("Unsupported Anthropic document source.")
				}
				docTitle := str(blockObj["title"])
				newParts, err := convertDocumentBlock(docSrc, docTitle, role, pendingParts)
				if err != nil {
					return nil, err
				}
				pendingParts = newParts
			} else if typ == "compaction" {
				compactText, _ := blockObj["content"].(string)
				if compactText != "" {
					textType := "input_text"
					if strings.EqualFold(role, "assistant") {
						textType = "output_text"
					}
					pendingParts = append(pendingParts, map[string]any{"type": textType, "text": compactText})
				}
			} else if typ == "tool_result" || typ == "mcp_tool_result" {
				// Responses 的 function_call_output.output 同时支持字符串与多模态数组，
				// 保留图片、PDF、tool_reference（ToolSearch）等工具结果，避免工具调用后整条历史崩溃。
				toolOutput := buildResponsesToolResultOutput(blockObj["content"], boolV(blockObj["is_error"]))
				// tool_result 是顶层 function_call_output item，必须先落盘累积的文本。
				input, pendingParts = flushPendingMessageItem(input, pendingParts, role)
				rawToolUseId := str(blockObj["tool_use_id"])
				if strings.TrimSpace(rawToolUseId) == "" {
					fallbackText := ""
					if s, isStr := toolOutput.(string); isStr {
						fallbackText = s
					} else {
						b, _ := json.Marshal(toolOutput)
						fallbackText = string(b)
					}
					if strings.TrimSpace(fallbackText) == "" {
						fallbackText = "(empty)"
					}
					pendingParts = append(pendingParts, map[string]any{
						"type": "input_text", "text": "Tool output:\n" + fallbackText,
					})
				} else {
					input = append(input, map[string]any{
						"type":    "function_call_output",
						"call_id": shortenCodexCallId(rawToolUseId),
						"output":  toolOutput,
					})
				}
			} else if typ == "tool_use" || typ == "mcp_tool_use" {
				// assistant 的 tool_use 是顶层 function_call item；thinking 历史块无对应物丢弃。
				input, pendingParts = flushPendingMessageItem(input, pendingParts, role)
				rawCallId := str(blockObj["id"])
				if strings.TrimSpace(rawCallId) != "" {
					pendingToolUseIds = append(pendingToolUseIds, rawCallId)
				}
				callId := shortenCodexCallId(rawCallId)
				if strings.TrimSpace(rawCallId) == "" {
					callId = "call_" + randHex(32)
				}
				rawToolName := str(blockObj["name"])
				var argumentsJSON string
				switch inputNode := blockObj["input"].(type) {
				case nil:
					argumentsJSON = "{}"
				case string:
					if strings.TrimSpace(inputNode) == "" {
						argumentsJSON = "{}"
					} else {
						argumentsJSON = inputNode
					}
				default:
					b, _ := json.Marshal(inputNode)
					argumentsJSON = string(b)
				}
				if strings.TrimSpace(argumentsJSON) == "" {
					argumentsJSON = "{}"
				}
				name := ""
				if rawToolName != "" {
					name = mapShortToolName(rawToolName, toolNameForwardMap)
				}
				input = append(input, map[string]any{
					"type":      "function_call",
					"id":        "fc_" + randHex(32),
					"call_id":   callId,
					"name":      name,
					"arguments": argumentsJSON,
				})
			}
		}
		input, pendingParts = flushPendingMessageItem(input, pendingParts, role)
	}

	payload := map[string]any{"model": model, "stream": streaming, "input": input, "store": false}
	if strings.TrimSpace(instructions) != "" {
		payload["instructions"] = instructions
	}
	if maxTokens := int64(num(root["max_tokens"])); maxTokens > 0 {
		payload["max_output_tokens"] = maxTokens
	}
	copyIf(root, payload, "temperature")
	copyIf(root, payload, "top_p")

	// speed / service_tier → Responses service_tier。
	if speed, isStr := root["speed"].(string); isStr && strings.EqualFold(strings.TrimSpace(speed), "fast") {
		payload["service_tier"] = "priority"
	} else if tier, isStr := root["service_tier"].(string); isStr && strings.TrimSpace(tier) != "" {
		if strings.EqualFold(strings.TrimSpace(tier), "fast") {
			payload["service_tier"] = "priority"
		} else {
			payload["service_tier"] = strings.TrimSpace(tier)
		}
	}

	if effort := resolveEffortFromAnthropicThinking(root); effort != "" {
		payload["reasoning"] = map[string]any{"effort": effort}
	}

	// output_config.format json_schema → text.format（strict 自动降级）。
	if oc, isObj := root["output_config"].(map[string]any); isObj {
		if outputFormat, isFmt := oc["format"].(map[string]any); isFmt &&
			strings.EqualFold(str(outputFormat["type"]), "json_schema") {
			if schemaObj, isSchema := outputFormat["schema"].(map[string]any); isSchema {
				formatName := str(outputFormat["name"])
				if strings.TrimSpace(formatName) == "" {
					formatName = "cli_proxy_structured_output"
				}
				strict := true
				if sv, isBool := outputFormat["strict"].(bool); isBool && !sv {
					strict = false
				}
				if strict && schemaMissesRequired(schemaObj) {
					strict = false
				}
				payload["text"] = map[string]any{
					"format": map[string]any{
						"type": "json_schema", "name": formatName,
						"strict": strict, "schema": schemaObj,
					},
				}
			}
		}
	}

	toolRes := convertAnthropicToolsToResponses(root, payload, toolNameForwardMap)
	if err := convertAnthropicToolChoiceToResponses(root, payload, toolNameForwardMap, toolRes); err != nil {
		return nil, err
	}
	return marshal(payload, body), nil
}

// convertDocumentBlock Anthropic document 块 → Responses input_file / 文本（对齐 .NET document 分支）。
func convertDocumentBlock(docSrc map[string]any, docTitle, role string, pendingParts []any) ([]any, error) {
	docSourceType := str(docSrc["type"])
	textType := "input_text"
	if strings.EqualFold(role, "assistant") {
		textType = "output_text"
	}
	switch {
	case strings.EqualFold(docSourceType, "base64"):
		// Responses 的 input_file 承载 Anthropic document 的 base64 内容。
		mediaType := orDef(str(docSrc["media_type"]), "application/pdf")
		data := str(docSrc["data"])
		fileItem := map[string]any{"type": "input_file", "file_data": "data:" + mediaType + ";base64," + data}
		if strings.TrimSpace(docTitle) != "" {
			fileItem["filename"] = docTitle
		}
		return append(pendingParts, fileItem), nil
	case strings.EqualFold(docSourceType, "url") && str(docSrc["url"]) != "":
		fileItem := map[string]any{"type": "input_file", "file_url": str(docSrc["url"])}
		if strings.TrimSpace(docTitle) != "" {
			fileItem["filename"] = docTitle
		}
		return append(pendingParts, fileItem), nil
	case strings.EqualFold(docSourceType, "text"):
		// Claude Code 内联纯文本文档：保留文本正文而非抛 400 中断会话。
		docText := orDef(str(docSrc["data"]), str(docSrc["text"]))
		formatted := docText
		if strings.TrimSpace(docTitle) != "" {
			formatted = "[document: " + docTitle + "]\n" + docText
		}
		if formatted != "" {
			pendingParts = append(pendingParts, map[string]any{"type": textType, "text": formatted})
		}
		return pendingParts, nil
	case strings.EqualFold(docSourceType, "content"):
		switch contentNode := docSrc["content"].(type) {
		case string:
			if contentNode != "" {
				pendingParts = append(pendingParts, map[string]any{"type": textType, "text": contentNode})
			}
		case []any:
			for _, subBlock := range contentNode {
				sub := mapOf(subBlock)
				if sub == nil {
					continue
				}
				subType := str(sub["type"])
				if subType == "text" {
					if subText, isStr := sub["text"].(string); isStr && subText != "" {
						pendingParts = append(pendingParts, map[string]any{"type": textType, "text": subText})
					}
				} else if subType == "image" {
					if subImgSrc := mapOf(sub["source"]); subImgSrc != nil {
						subImgType := str(subImgSrc["type"])
						subImgMedia := orDef(str(subImgSrc["media_type"]), "image/png")
						subImgData := str(subImgSrc["data"])
						var subURL string
						if subImgType == "url" {
							subURL = str(subImgSrc["url"])
						} else if subImgType == "base64" && subImgData != "" {
							subURL = "data:" + subImgMedia + ";base64," + subImgData
						}
						if strings.TrimSpace(subURL) != "" {
							pendingParts = append(pendingParts, map[string]any{"type": "input_image", "image_url": subURL})
						}
					}
				}
			}
		}
		return pendingParts, nil
	default:
		return nil, convErr("Unsupported Anthropic document source.")
	}
}

// ResponsesToAnthropic Responses 请求 → Anthropic 请求（对齐 BuildAnthropicRequestFromResponses）。
func ResponsesToAnthropic(body []byte, model string, streaming bool) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return body, nil
	}
	root, err := applyResponsesAllowedTools(root)
	if err != nil {
		return nil, err
	}
	if textNode, isObj := root["text"].(map[string]any); isObj {
		if format, isFmt := textNode["format"].(map[string]any); isFmt {
			ft := str(format["type"])
			if ft != "" && ft != "text" {
				return nil, convErr("Structured output cannot be safely converted to Anthropic.")
			}
		}
	}

	var claudeMessages []any
	var systemParts []string

	if ins, isStr := root["instructions"].(string); isStr && strings.TrimSpace(ins) != "" {
		systemParts = append(systemParts, ins)
	}
	if inputNode, has := root["input"]; has && inputNode != nil {
		var perr error
		claudeMessages, systemParts, perr = parseResponsesInputToAnthropicMessages(inputNode, claudeMessages, systemParts)
		if perr != nil {
			return nil, perr
		}
	}

	// Anthropic 要求第一条消息是 user 角色；缺失时补占位。
	if len(claudeMessages) == 0 {
		claudeMessages = append(claudeMessages, map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "text", "text": "..."}},
		})
	} else {
		first := mapOf(claudeMessages[0])
		firstRole := ""
		if first != nil {
			firstRole = str(first["role"])
		}
		if !strings.EqualFold(firstRole, "user") {
			newMessages := []any{map[string]any{
				"role":    "user",
				"content": []any{map[string]any{"type": "text", "text": "..."}},
			}}
			newMessages = append(newMessages, claudeMessages...)
			claudeMessages = newMessages
		}
	}

	payload := map[string]any{"model": model, "messages": claudeMessages, "stream": streaming}
	if maxOutputTokens := int64(num(root["max_output_tokens"])); maxOutputTokens > 0 {
		payload["max_tokens"] = maxOutputTokens
	} else {
		payload["max_tokens"] = 8192
	}
	if len(systemParts) > 0 {
		if len(systemParts) == 1 {
			payload["system"] = systemParts[0]
		} else {
			blocks := make([]any, len(systemParts))
			for i, p := range systemParts {
				blocks[i] = map[string]any{"type": "text", "text": p}
			}
			payload["system"] = blocks
		}
	}
	copyIf(root, payload, "temperature")
	copyIf(root, payload, "top_p")
	// metadata 与旧路径（经 Chat 中转）保持一致：原样透传。
	copyIf(root, payload, "metadata")

	if terr := convertResponsesToolsToAnthropic(root, payload); terr != nil {
		return nil, terr
	}
	convertResponsesToolChoiceToAnthropic(root, payload)

	// reasoning.effort / output_config.effort → thinking + output_config（口径与 ApplyReasoningEffort 一致）。
	if effort := extractEffortFromResponsesRequest(root); effort != "" &&
		effort != "none" && effort != "off" && effort != "disabled" {
		anthEffort := effort
		budget := 4096
		switch effort {
		case "minimal":
			anthEffort = "low"
			budget = 1280
		case "low":
			budget = 1280
		case "medium":
			budget = 2048
		case "high":
			budget = 4096
		case "xhigh":
			anthEffort = "max"
			budget = 8192
		case "max", "ultra":
			anthEffort = "max"
			budget = 16384
		default:
			anthEffort = "high"
		}
		payload["output_config"] = map[string]any{"effort": anthEffort}
		thinking := map[string]any{"type": "enabled", "budget_tokens": budget}
		payload["thinking"] = thinking
		limit, _ := int64Of(payload["max_tokens"])
		if limit <= 1024 {
			delete(payload, "thinking")
		} else {
			if int64(budget) >= limit {
				thinking["budget_tokens"] = limit - 1
			}
			delete(payload, "temperature")
			delete(payload, "top_p")
		}
	}
	return marshal(payload, body), nil
}

// parseResponsesInputToAnthropicMessages 对齐 .NET ParseResponsesInputToAnthropicMessages：
// 字符串 input → 单条 user；数组 input 按 function_call / function_call_output /
// reasoning / message item 分类，相邻同类消息累积合并。
func parseResponsesInputToAnthropicMessages(inputNode any, messages []any, systemParts []string) ([]any, []string, error) {
	if strVal, isStr := inputNode.(string); isStr {
		messages = append(messages, map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "text", "text": strVal}},
		})
		return messages, systemParts, nil
	}
	inputArray, isArr := inputNode.([]any)
	if !isArr {
		return messages, systemParts, nil
	}

	var currentAssistant map[string]any
	var currentUser map[string]any
	flushAccumulators := func() {
		currentAssistant = nil
		currentUser = nil
	}
	ensureAssistant := func() map[string]any {
		if currentAssistant == nil {
			currentAssistant = map[string]any{"role": "assistant", "content": []any{}}
			messages = append(messages, currentAssistant)
		}
		return currentAssistant
	}
	ensureUser := func() map[string]any {
		if currentUser == nil {
			currentUser = map[string]any{"role": "user", "content": []any{}}
			messages = append(messages, currentUser)
		}
		return currentUser
	}

	for _, item := range inputArray {
		itemObj := mapOf(item)
		if itemObj == nil {
			continue
		}
		typ := str(itemObj["type"])
		if typ == "additional_tools" {
			continue
		}

		if typ == "function_call" || typ == "custom_tool_call" || typ == "tool_search_call" {
			ca := ensureAssistant()
			var arguments string
			if typ == "custom_tool_call" {
				inputRaw := ""
				if s, isStr := itemObj["input"].(string); isStr {
					inputRaw = s
				} else if itemObj["input"] != nil {
					b, _ := json.Marshal(itemObj["input"])
					inputRaw = string(b)
				}
				// .NET 语义：{"input": <raw-string>} 单键 JSON 字符串。
				wrapped, _ := json.Marshal(map[string]any{"input": inputRaw})
				arguments = string(wrapped)
			} else if argStr, isStr := itemObj["arguments"].(string); isStr {
				arguments = argStr
			} else if itemObj["arguments"] != nil {
				b, _ := json.Marshal(itemObj["arguments"])
				arguments = string(b)
			} else {
				arguments = "{}"
			}
			var toolInput map[string]any
			if strings.TrimSpace(arguments) != "" {
				var parsed map[string]any
				if unmarshalJSON([]byte(arguments), &parsed) == nil && parsed != nil {
					toolInput = parsed
				}
			}
			if toolInput == nil {
				toolInput = map[string]any{}
			}
			name := ""
			if typ == "tool_search_call" {
				name = "tool_search"
			} else {
				name = flatToolName(str(itemObj["namespace"]), str(itemObj["name"]))
			}
			id := ""
			if v, has := itemObj["call_id"]; has && v != nil {
				id = str(v)
			} else if v, has := itemObj["id"]; has && v != nil {
				id = str(v)
			}
			id = sanitizeAnthropicToolUseId(id)
			contentArr := ca["content"].([]any)
			ca["content"] = append(contentArr, map[string]any{
				"type": "tool_use", "id": id, "name": name, "input": toolInput,
			})
			currentUser = nil
			continue
		}

		if typ == "function_call_output" || typ == "custom_tool_call_output" || typ == "tool_search_output" {
			cu := ensureUser()
			toolUseID := ""
			if v, has := itemObj["call_id"]; has && v != nil {
				toolUseID = str(v)
			}
			if strings.TrimSpace(toolUseID) != "" {
				toolUseID = sanitizeAnthropicToolUseId(toolUseID)
			}
			var resultText string
			if outStr, isStr := itemObj["output"].(string); isStr {
				resultText = outStr
			} else if itemObj["output"] != nil {
				b, _ := json.Marshal(itemObj["output"])
				resultText = string(b)
			} else if itemObj["tools"] != nil {
				b, _ := json.Marshal(itemObj["tools"])
				resultText = string(b)
			}
			contentArr := cu["content"].([]any)
			cu["content"] = append(contentArr, map[string]any{
				"type": "tool_result", "tool_use_id": toolUseID, "content": resultText,
			})
			currentAssistant = nil
			continue
		}

		if typ == "reasoning" {
			// 仅还原本桥接层生成的签名载体；上游原生 reasoning 无法构造合法签名，丢弃。
			encrypted := str(itemObj["encrypted_content"])
			if redacted, ok := tryDecodeAnthropicRedactedThinking(encrypted); ok {
				ca := ensureAssistant()
				insertAssistantThinkingBlock(ca, redacted)
				currentUser = nil
				continue
			}
			if thinkingText, signature, ok := tryDecodeAnthropicThinkingBridge(encrypted); ok {
				ca := ensureAssistant()
				sig := ""
				if signature != nil {
					sig = *signature
				}
				block := map[string]any{"type": "thinking", "thinking": thinkingText, "signature": sig}
				insertAssistantThinkingBlock(ca, block)
				currentUser = nil
			}
			continue
		}

		role := str(itemObj["role"])
		if role == "" {
			continue
		}
		if strings.EqualFold(role, "system") || strings.EqualFold(role, "developer") {
			systemText, err := extractResponsesContentText(itemObj["content"])
			if err != nil {
				return nil, systemParts, err
			}
			if strings.TrimSpace(systemText) != "" {
				systemParts = append(systemParts, systemText)
			}
			flushAccumulators()
			continue
		}
		if strings.EqualFold(role, "assistant") {
			ca := ensureAssistant()
			if err := appendResponsesContentToAnthropicBlocks(itemObj["content"], ca); err != nil {
				return nil, systemParts, err
			}
			currentUser = nil
			continue
		}
		// user 消息：与相邻的 user 内容合并（function_call_output 已在 currentUser 上累积）。
		cu := ensureUser()
		if err := appendResponsesContentToAnthropicBlocks(itemObj["content"], cu); err != nil {
			return nil, systemParts, err
		}
		currentAssistant = nil
	}
	return messages, systemParts, nil
}

// insertAssistantThinkingBlock 将 thinking / redacted_thinking 块插入到已有连续前缀 thinking 块之后，
// 既满足 Anthropic 要求 thinking 位于 assistant 内容块最前，又保持多段 thinking 的原始顺序。
func insertAssistantThinkingBlock(ca map[string]any, block map[string]any) {
	contentArr, _ := ca["content"].([]any)
	insertAt := 0
	for insertAt < len(contentArr) {
		existing := mapOf(contentArr[insertAt])
		if existing == nil {
			break
		}
		t := str(existing["type"])
		if t != "thinking" && t != "redacted_thinking" {
			break
		}
		insertAt++
	}
	next := make([]any, 0, len(contentArr)+1)
	next = append(next, contentArr[:insertAt]...)
	next = append(next, block)
	next = append(next, contentArr[insertAt:]...)
	ca["content"] = next
}

// extractResponsesContentText 对齐 .NET ExtractResponsesContentText：
// message item content 提取纯文本（system/developer 角色）；非文本部件视为不安全。
func extractResponsesContentText(content any) (string, error) {
	if text, isStr := content.(string); isStr {
		return text, nil
	}
	parts, isArr := content.([]any)
	if !isArr {
		if content == nil {
			return "", nil
		}
		b, _ := json.Marshal(content)
		return string(b), nil
	}
	var textParts []string
	for _, p := range parts {
		po := mapOf(p)
		if po == nil {
			return "", convErr("Non-text Responses system content cannot be converted safely.")
		}
		pt := str(po["type"])
		if pt == "input_text" || pt == "output_text" || pt == "text" {
			if t, isStr := po["text"].(string); isStr && t != "" {
				textParts = append(textParts, t)
			}
		} else {
			return "", convErr("Non-text Responses system content cannot be converted safely.")
		}
	}
	return strings.Join(textParts, "\n"), nil
}

// appendResponsesContentToAnthropicBlocks 对齐 .NET AppendResponsesContentToAnthropicBlocks：
// message content 部件 → Anthropic 内容块；未知部件类型视为不安全转换。
func appendResponsesContentToAnthropicBlocks(content any, targetMessage map[string]any) error {
	if text, isStr := content.(string); isStr {
		if text != "" {
			tc := targetMessage["content"].([]any)
			targetMessage["content"] = append(tc, map[string]any{"type": "text", "text": text})
		}
		return nil
	}
	parts, isArr := content.([]any)
	if !isArr {
		return nil
	}
	for _, partNode := range parts {
		part := mapOf(partNode)
		if part == nil {
			return convErr("Responses content block cannot be converted to Anthropic safely.")
		}
		partType := str(part["type"])
		if partType == "input_text" || partType == "output_text" || partType == "text" {
			partText, _ := part["text"].(string)
			if partText != "" {
				tc := targetMessage["content"].([]any)
				targetMessage["content"] = append(tc, map[string]any{"type": "text", "text": partText})
			}
		} else if partType == "input_image" {
			url, _ := part["image_url"].(string)
			if strings.TrimSpace(url) == "" {
				return convErr("Responses image requires image_url for this upstream.")
			}
			if strings.HasPrefix(strings.ToLower(url), "data:") {
				commaIdx := strings.Index(url, ",")
				if commaIdx <= 0 || !strings.HasSuffix(strings.ToLower(url[:commaIdx]), ";base64") || commaIdx == len(url)-1 {
					return convErr("Responses image data URL must contain base64 data.")
				}
				meta := url[:commaIdx]
				data := url[commaIdx+1:]
				mediaType := strings.ReplaceAll(strings.ReplaceAll(meta, "data:", ""), ";base64", "")
				tc := targetMessage["content"].([]any)
				targetMessage["content"] = append(tc, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type": "base64", "media_type": mediaType, "data": data,
					},
				})
			} else {
				// 远程图片 URL 直接交给 Anthropic 的 url source。
				tc := targetMessage["content"].([]any)
				targetMessage["content"] = append(tc, map[string]any{
					"type":   "image",
					"source": map[string]any{"type": "url", "url": url},
				})
			}
		} else if partType == "input_file" {
			fileData, _ := part["file_data"].(string)
			if !strings.HasPrefix(strings.ToLower(fileData), "data:") {
				return convErr("Responses file requires inline data for this upstream.")
			}
			commaIdx := strings.Index(fileData, ",")
			if commaIdx <= 0 || !strings.HasSuffix(strings.ToLower(fileData[:commaIdx]), ";base64") || commaIdx == len(fileData)-1 {
				return convErr("Responses file data URL must contain base64 data.")
			}
			meta := fileData[:commaIdx]
			data := fileData[commaIdx+1:]
			mediaType := strings.ReplaceAll(strings.ReplaceAll(meta, "data:", ""), ";base64", "")
			documentBlock := map[string]any{
				"type": "document",
				"source": map[string]any{
					"type": "base64", "media_type": mediaType, "data": data,
				},
			}
			if filename := str(part["filename"]); strings.TrimSpace(filename) != "" {
				documentBlock["title"] = filename
			}
			tc := targetMessage["content"].([]any)
			targetMessage["content"] = append(tc, documentBlock)
		} else {
			return convErr("Responses content block cannot be converted to Anthropic safely.")
		}
	}
	return nil
}

// ---- A2R 方向辅助 ----

// flushPendingMessageItem 累积文本部件落盘为 message 输出项。
func flushPendingMessageItem(input []any, pendingParts []any, role string) ([]any, []any) {
	if len(pendingParts) == 0 {
		return input, pendingParts
	}
	input = append(input, buildResponsesMessageItem(role, pendingParts))
	return input, nil
}

// buildResponsesMessageItem 构造 Responses 的 message 输出项（role 归一 user/assistant）。
func buildResponsesMessageItem(role string, parts []any) map[string]any {
	r := "user"
	if strings.EqualFold(role, "assistant") {
		r = "assistant"
	}
	return map[string]any{"type": "message", "id": "msg_" + randHex(32), "role": r, "content": parts}
}

// alignAnthropicToolResults 对齐 .NET AlignAnthropicToolResults：
// 按 preceding assistant tool_use 顺序对齐 user 中的 tool_result 块，
// 保留非 tool_result 块的原有位置；无法完全匹配时返回原数组。
func alignAnthropicToolResults(blocks []any, pendingToolUseIDs []string) []any {
	var toolResults []map[string]any
	var resultSlots []int
	for i, blk := range blocks {
		if bo := mapOf(blk); bo != nil {
			bt := str(bo["type"])
			if bt == "tool_result" || bt == "mcp_tool_result" {
				toolResults = append(toolResults, bo)
				resultSlots = append(resultSlots, i)
			}
		}
	}
	if len(toolResults) != len(pendingToolUseIDs) {
		return blocks
	}
	reordered := make([]map[string]any, 0, len(pendingToolUseIDs))
	used := make([]bool, len(toolResults))
	for _, useID := range pendingToolUseIDs {
		matched := -1
		for r := range toolResults {
			if !used[r] && str(toolResults[r]["tool_use_id"]) == useID {
				matched = r
				break
			}
		}
		if matched < 0 {
			return blocks
		}
		used[matched] = true
		reordered = append(reordered, toolResults[matched])
	}
	aligned := make([]any, len(blocks))
	for i, blk := range blocks {
		aligned[i] = deepCopyAny(blk)
	}
	for i, slot := range resultSlots {
		aligned[slot] = deepCopyAny(reordered[i])
	}
	return aligned
}

type anthropicToResponsesToolResult struct {
	hasSourceTools bool
	webSearchNames map[string]bool
	keptNames      map[string]bool
	filteredNames  map[string]bool
}

func isAnthropicCustomFunctionToolType(typ string) bool {
	lt := strings.ToLower(strings.TrimSpace(typ))
	return lt == "" || lt == "custom" || lt == "function"
}

func isAnthropicWebSearchToolType(typ string) bool {
	lt := strings.ToLower(strings.TrimSpace(typ))
	return lt == "web_search" || strings.HasPrefix(lt, "web_search_")
}

// convertAnthropicToolsToResponses 对齐 .NET ConvertAnthropicToolsToResponses：
// function 直转（schema 清洗），web_search 服务端工具做类型级映射，其余 Anthropic 内置服务端工具安全过滤。
func convertAnthropicToolsToResponses(root, payload map[string]any, toolNameForwardMap map[string]string) anthropicToResponsesToolResult {
	_, hasSourceTools := root["tools"]
	res := anthropicToResponsesToolResult{
		hasSourceTools: hasSourceTools,
		webSearchNames: map[string]bool{},
		keptNames:      map[string]bool{},
		filteredNames:  map[string]bool{},
	}
	tools, isArr := root["tools"].([]any)
	if !isArr {
		return res
	}
	responsesTools := []any{}
	for _, tool := range tools {
		toolObj := mapOf(tool)
		if toolObj == nil {
			continue
		}
		typ := str(toolObj["type"])
		name := str(toolObj["name"])

		if isAnthropicWebSearchToolType(typ) {
			webSearch := map[string]any{"type": "web_search"}
			if allowedDomains, isArr := toolObj["allowed_domains"].([]any); isArr {
				webSearch["filters"] = map[string]any{"allowed_domains": allowedDomains}
			}
			if userLocation, isObj := toolObj["user_location"].(map[string]any); isObj {
				webSearch["user_location"] = userLocation
			}
			wsKey := name
			if strings.TrimSpace(wsKey) == "" {
				wsKey = "web_search"
			}
			res.webSearchNames[wsKey] = true
			slog.Default().Debug("a2r mapped anthropic builtin tool",
				"direction", "anthropic_to_responses",
				"source_type", typ,
				"target_type", "web_search",
				"tool_name", name,
			)
			responsesTools = append(responsesTools, webSearch)
			continue
		}
		if !isAnthropicCustomFunctionToolType(typ) {
			if strings.TrimSpace(name) != "" {
				res.filteredNames[name] = true
			}
			slog.Default().Debug("a2r filtered unsupported anthropic builtin tool",
				"direction", "anthropic_to_responses",
				"tool_type", typ,
				"tool_name", name,
				"reason", "unsupported_server_tool",
			)
			continue
		}
		if strings.TrimSpace(name) == "" {
			continue
		}
		strict := false
		if sv, isBool := toolObj["strict"].(bool); isBool {
			strict = sv
		}
		res.keptNames[name] = true
		responsesTools = append(responsesTools, map[string]any{
			"type":        "function",
			"name":        mapShortToolName(name, toolNameForwardMap),
			"description": toolObj["description"],
			"parameters":  sanitizeResponsesParametersSchema(toolObj["input_schema"]),
			"strict":      strict,
		})
	}
	if len(responsesTools) > 0 {
		payload["tools"] = responsesTools
	}
	return res
}

// convertAnthropicToolChoiceToResponses 对齐 .NET ConvertAnthropicToolChoiceToResponses。
// 当客户端显式 tool_choice 强制指定被过滤的不支持内置工具时返回转换错误，以触发多候选路由回退。
func convertAnthropicToolChoiceToResponses(root, payload map[string]any, toolNameForwardMap map[string]string, toolRes anthropicToResponsesToolResult) error {
	tc, has := root["tool_choice"]
	if !has || tc == nil {
		return nil
	}
	if tcObj, isObj := tc.(map[string]any); isObj {
		typ := str(tcObj["type"])
		if strings.EqualFold(typ, "tool") {
			rawChoiceName := str(tcObj["name"])
			choiceName := strings.TrimSpace(rawChoiceName)
			if choiceName != "" &&
				!toolRes.webSearchNames[rawChoiceName] && !toolRes.webSearchNames[choiceName] &&
				(toolRes.filteredNames[rawChoiceName] || toolRes.filteredNames[choiceName]) &&
				!toolRes.keptNames[rawChoiceName] && !toolRes.keptNames[choiceName] {
				slog.Default().Debug("a2r rejected tool_choice forcing filtered builtin tool",
					"direction", "anthropic_to_responses",
					"tool_name", rawChoiceName,
				)
				return convErr("tool_choice forces unsupported Anthropic builtin tool %s", rawChoiceName)
			}
		}
	}
	if toolRes.hasSourceTools && len(arrOf(payload["tools"])) == 0 {
		slog.Default().Debug("a2r omitted tool_choice after tool filtering",
			"direction", "anthropic_to_responses",
			"reason", "no_remaining_tools",
			"filtered_count", len(toolRes.filteredNames),
		)
		return nil
	}
	if tcStr, isStr := tc.(string); isStr {
		switch tcStr {
		case "auto":
			payload["tool_choice"] = "auto"
		case "any":
			payload["tool_choice"] = "required"
		case "none":
			payload["tool_choice"] = "none"
		default:
			payload["tool_choice"] = "auto"
		}
		return nil
	}
	tcObj, isObj := tc.(map[string]any)
	if !isObj {
		return nil
	}
	typ := str(tcObj["type"])
	if strings.EqualFold(typ, "tool") {
		rawChoiceName := str(tcObj["name"])
		choiceName := strings.TrimSpace(rawChoiceName)
		if choiceName == "" {
			if len(arrOf(payload["tools"])) > 0 {
				payload["tool_choice"] = "auto"
				slog.Default().Debug("a2r downgraded tool_choice with empty name",
					"direction", "anthropic_to_responses",
					"fallback_tool_choice", "auto",
				)
			} else {
				slog.Default().Debug("a2r omitted tool_choice with empty name",
					"direction", "anthropic_to_responses",
					"reason", "empty_tool_name_without_tools",
				)
				return nil
			}
		} else if toolRes.webSearchNames[rawChoiceName] || toolRes.webSearchNames[choiceName] {
			payload["tool_choice"] = map[string]any{"type": "web_search"}
		} else {
			nameVal := mapShortToolName(rawChoiceName, toolNameForwardMap)
			payload["tool_choice"] = map[string]any{"type": "function", "name": nameVal}
		}
	} else {
		switch strings.ToLower(strings.TrimSpace(typ)) {
		case "auto":
			payload["tool_choice"] = "auto"
		case "any":
			payload["tool_choice"] = "required"
		case "none":
			payload["tool_choice"] = "none"
		default:
			payload["tool_choice"] = "auto"
		}
	}
	if dptu, isBool := tcObj["disable_parallel_tool_use"].(bool); isBool && payload["tool_choice"] != "none" {
		payload["parallel_tool_calls"] = !dptu
	}
	return nil
}

// ---- R2A 方向辅助 ----

// convertResponsesToolsToAnthropic 对齐 .NET ConvertResponsesToolsToAnthropic：
// function 直转，web_search 映射为服务端工具，tool_search server 端执行不可达 → 抛错回退。
func convertResponsesToolsToAnthropic(root, payload map[string]any) error {
	claudeTools := []any{}
	for _, entry := range responsesToolsIter(root) {
		toolObj, toolNamespace := entry.tool, entry.ns
		typ := orDef(str(toolObj["type"]), "function")
		if typ == "tool_search" && str(toolObj["execution"]) == "server" {
			return convErr("Server-side tool_search cannot be executed by an Anthropic upstream.")
		}
		if strings.EqualFold(typ, "web_search") {
			claudeTools = append(claudeTools, map[string]any{
				"type": "web_search_20250305", "name": "web_search",
			})
			continue
		}
		if typ != "function" && typ != "custom" && typ != "tool_search" {
			return convErr("Responses tool '%s' cannot be executed by an Anthropic upstream.", typ)
		}
		if strict, isBool := toolObj["strict"].(bool); isBool && strict {
			return convErr("Strict Responses function tools cannot be guaranteed by the Anthropic bridge.")
		}
		name := str(toolObj["name"])
		if typ == "tool_search" {
			name = "tool_search"
		}
		if strings.TrimSpace(name) == "" {
			continue
		}
		inputSchema := toolObj["parameters"]
		if typ == "custom" {
			inputSchema = customToolSchema()
		} else if inputSchema == nil {
			inputSchema = map[string]any{"type": "object"}
		}
		claudeTools = append(claudeTools, map[string]any{
			"name":         flatToolName(toolNamespace, name),
			"description":  toolObj["description"],
			"input_schema": inputSchema,
		})
	}
	if len(claudeTools) > 0 {
		payload["tools"] = claudeTools
	}
	return nil
}

// convertResponsesToolChoiceToAnthropic 对齐 .NET ConvertResponsesToolChoiceToAnthropic：
// tool_choice / parallel_tool_calls → Anthropic tool_choice + disable_parallel_tool_use。
func convertResponsesToolChoiceToAnthropic(root, payload map[string]any) {
	tools, _ := payload["tools"].([]any)
	tc, hasTC := root["tool_choice"]
	parallel, hasParallel := root["parallel_tool_calls"]
	_, hasParallelBool := parallel.(bool)
	if len(tools) == 0 {
		if (hasTC && tc != nil) || hasParallelBool {
			slog.Default().Debug("a2r suppressed tool_choice without tools",
				"direction", "responses_to_anthropic",
				"had_tool_choice", hasTC && tc != nil,
				"had_parallel_tool_calls", hasParallelBool,
			)
		}
		return
	}
	if !hasTC && (!hasParallel || parallel == nil) {
		return
	}
	var claudeTC map[string]any
	hasParallelConstraint := false
	parallelValue := true
	if p, isBool := parallel.(bool); isBool {
		hasParallelConstraint = true
		parallelValue = p
	}
	if tcStr, isStr := tc.(string); isStr {
		switch tcStr {
		case "auto":
			claudeTC = map[string]any{"type": "auto"}
		case "required":
			claudeTC = map[string]any{"type": "any"}
		case "none":
			claudeTC = map[string]any{"type": "none"}
		}
	} else if tcObj, isObj := tc.(map[string]any); isObj {
		typ := str(tcObj["type"])
		if typ == "function" || typ == "custom" {
			choiceName := strings.TrimSpace(str(tcObj["name"]))
			if choiceName == "" {
				claudeTC = map[string]any{"type": "auto"}
				slog.Default().Debug("a2r downgraded tool_choice with empty name",
					"direction", "responses_to_anthropic",
					"tool_type", typ,
					"fallback_tool_choice", "auto",
				)
			} else {
				claudeTC = map[string]any{
					"type": "tool",
					"name": flatToolName(str(tcObj["namespace"]), str(tcObj["name"])),
				}
			}
		}
	}
	if claudeTC == nil && hasParallelConstraint {
		claudeTC = map[string]any{"type": "auto"}
	}
	if hasParallelConstraint && claudeTC != nil {
		if !strings.EqualFold(str(claudeTC["type"]), "none") {
			claudeTC["disable_parallel_tool_use"] = !parallelValue
		}
	}
	if claudeTC != nil {
		payload["tool_choice"] = claudeTC
	}
}
