// Package gemini G4.5 Gemini / Antigravity 桥接插件（对齐 .NET ProxyProtocolBridge.Gemini.cs）。
// 内层 GenerateContent 构建（Anthropic/OpenAI/Responses 客户端）、gcli2api 同款规范化、
// v1internal 封套（Antigravity CLI 封套键序字节级对齐官方抓包）、schema 递归清洗。
package gemini

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

// SkipThoughtSignatureValidator 官方跳过校验占位符（跨账号/供应商不回放真实签名）。
const SkipThoughtSignatureValidator = "skip_thought_signature_validator"

// AntigravityOfficialSystemInstruction 官方 CLI 身份系统提示词（2026-11-21 官方 CLI 1.5.14 抓包原文）。
const AntigravityOfficialSystemInstruction = "<identity>\nYou are Antigravity, a powerful agentic AI assistant designed by the Google Deepmind team.\n" +
	"You are working with a USER to solve their task.\n" +
	"The USER will send you requests, which you must always prioritize addressing. User requests are enclosed within <USER_REQUEST> tags.\n" +
	"</identity>"

// defaultGeminiStopSequences 内置默认停止序列（对齐 gcli2api build_generation_config）。
var defaultGeminiStopSequences = []string{
	"<|user|>", "<|bot|>", "<|context_request|>", "<|endoftext|>", "<|end_of_turn|>",
}

// geminiProtocolError 对齐 .NET ProtocolConversionException。
type geminiProtocolError struct{ msg string }

func (e *geminiProtocolError) Error() string { return "gemini: " + e.msg }

func gemErr(format string, args ...any) error {
	return &geminiProtocolError{msg: fmt.Sprintf(format, args...)}
}

// BuildGeminiInnerFromAnthropic Anthropic Messages 请求 → Gemini 内层 GenerateContent（含规范化与空轮兜底）。
func BuildGeminiInnerFromAnthropic(body []byte, targetModelName string) ([]byte, error) {
	var anthropic map[string]any
	if unmarshalJSON(body, &anthropic) != nil || anthropic == nil {
		return body, nil
	}
	inner, err := buildGeminiInnerFromAnthropicNode(anthropic)
	if err != nil {
		return nil, err
	}
	if err := NormalizeGeminiInner(inner, targetModelName); err != nil {
		return nil, err
	}
	if contents, isArr := inner["contents"].([]any); !isArr || len(contents) == 0 {
		// 极端输入（全空白消息/全部被 part 清理过滤）兜底默认用户消息，避免上游 400。
		inner["contents"] = []any{map[string]any{
			"role":  "user",
			"parts": []any{map[string]any{"text": "请根据系统指令回答。"}},
		}}
	}
	return marshalOrdered(inner), nil
}

// buildGeminiInnerFromAnthropicNode 内层构建（未规范化）。
func buildGeminiInnerFromAnthropicNode(anthropic map[string]any) (map[string]any, error) {
	contents, err := convertAnthropicMessagesToGeminiContents(arrOf(anthropic["messages"]))
	if err != nil {
		return nil, err
	}
	contents, err = reorganizeGeminiToolMessages(contents)
	if err != nil {
		return nil, err
	}
	inner := map[string]any{
		"contents":         contents,
		"generationConfig": buildGeminiGenerationConfigFromAnthropic(anthropic),
	}
	if systemInstruction := buildGeminiSystemInstructionFromAnthropic(anthropic["system"]); systemInstruction != nil {
		inner["systemInstruction"] = systemInstruction
	}
	tools, err := convertAnthropicToolsToGemini(arrOf(anthropic["tools"]))
	if err != nil {
		return nil, err
	}
	if len(tools) > 0 {
		inner["tools"] = tools
		if toolConfig := convertAnthropicToolChoiceToGemini(anthropic["tool_choice"]); toolConfig != nil {
			inner["toolConfig"] = toolConfig
		}
		slog.Default().Debug("gemini: built tools for inner request",
			"protocol", "gemini",
			"stage", "build_inner",
			"source_protocol", "anthropic",
			"tools_count", len(tools),
			"has_tool_config", inner["toolConfig"] != nil,
		)
	} else if anthropic["tool_choice"] != nil {
		slog.Default().Info("gemini: suppressed toolConfig because tools are empty",
			"protocol", "gemini",
			"stage", "build_inner",
			"source_protocol", "anthropic",
			"reason", "missing_or_empty_tools",
			"tool_choice_kind", describeToolChoiceKind(anthropic["tool_choice"]),
			"tools_count", 0,
		)
	}
	return inner, nil
}

// BuildGeminiInnerFromOpenAI OpenAI Chat 请求 → Gemini 内层（含规范化与空轮校验）。
func BuildGeminiInnerFromOpenAI(body []byte, targetModelName string) ([]byte, error) {
	var openAI map[string]any
	if unmarshalJSON(body, &openAI) != nil || openAI == nil {
		return body, nil
	}
	inner, err := buildGeminiInnerFromOpenAINode(openAI)
	if err != nil {
		return nil, err
	}
	if err := NormalizeGeminiInner(inner, targetModelName); err != nil {
		return nil, err
	}
	if contents, isArr := inner["contents"].([]any); !isArr || len(contents) == 0 {
		inner["contents"] = []any{map[string]any{
			"role":  "user",
			"parts": []any{map[string]any{"text": "请根据系统指令回答。"}},
		}}
	}
	return marshalOrdered(inner), nil
}

// buildGeminiInnerFromOpenAINode 内层构建（未规范化）。
func buildGeminiInnerFromOpenAINode(openAI map[string]any) (map[string]any, error) {
	contents, err := convertOpenAIMessagesToGeminiContents(arrOf(openAI["messages"]))
	if err != nil {
		return nil, err
	}
	generationConfig, err := buildGeminiGenerationConfigFromOpenAI(openAI)
	if err != nil {
		return nil, err
	}
	// response_format → responseMimeType / responseSchema。
	if responseFormat, isObj := openAI["response_format"].(map[string]any); isObj {
		formatType := str(responseFormat["type"])
		switch {
		case strings.EqualFold(formatType, "json_schema"):
			js, hasSchema := responseFormat["json_schema"].(map[string]any)
			var schemaNode map[string]any
			var schemaOK bool
			if hasSchema {
				schemaNode, schemaOK = js["schema"].(map[string]any)
			}
			if !hasSchema || !schemaOK {
				return nil, gemErr("Unsupported or invalid Chat response_format for Gemini.")
			}
			if strict, isBool := js["strict"].(bool); isBool && strict {
				return nil, gemErr("Strict JSON Schema cannot be guaranteed by the Gemini bridge.")
			}
			schemaOut, schemaErr := prepareGeminiOutputSchema(schemaNode)
			if schemaErr != nil {
				return nil, schemaErr
			}
			generationConfig["responseSchema"] = schemaOut
			generationConfig["responseMimeType"] = "application/json"
		case strings.EqualFold(formatType, "json_object"):
			generationConfig["responseMimeType"] = "application/json"
		case strings.EqualFold(formatType, "text"):
			generationConfig["responseMimeType"] = "text/plain"
		default:
			return nil, gemErr("Unsupported or invalid Chat response_format for Gemini.")
		}
	}
	if len(contents) == 0 {
		// 官方客户端从不合成用户轮次（指纹+语义）：空 contents 属客户端错误。
		return nil, gemErr("Gemini upstream requires at least one message; refusing to synthesize a placeholder turn.")
	}
	inner := map[string]any{"contents": contents, "generationConfig": generationConfig}
	systemInstruction, err := buildGeminiSystemInstructionFromOpenAI(arrOf(openAI["messages"]))
	if err != nil {
		return nil, err
	}
	if systemInstruction != nil {
		inner["systemInstruction"] = systemInstruction
	}
	tools, err := convertOpenAIToolsToGemini(arrOf(openAI["tools"]))
	if err != nil {
		return nil, err
	}
	if len(tools) > 0 {
		inner["tools"] = tools
		if toolConfig := convertOpenAIToolChoiceToGemini(openAI["tool_choice"]); toolConfig != nil {
			inner["toolConfig"] = toolConfig
		}
		slog.Default().Debug("gemini: built tools for inner request",
			"protocol", "gemini",
			"stage", "build_inner",
			"source_protocol", "openai",
			"tools_count", len(tools),
			"has_tool_config", inner["toolConfig"] != nil,
		)
	} else if openAI["tool_choice"] != nil {
		slog.Default().Info("gemini: suppressed toolConfig because tools are empty",
			"protocol", "gemini",
			"stage", "build_inner",
			"source_protocol", "openai",
			"reason", "missing_or_empty_tools",
			"tool_choice_kind", describeToolChoiceKind(openAI["tool_choice"]),
			"tools_count", 0,
		)
	}
	return inner, nil
}

// prepareGeminiOutputSchema 输出 schema 不允许静默丢约束：可表示性校验后原样克隆。
func prepareGeminiOutputSchema(schema any) (map[string]any, error) {
	if err := ensureGeminiOutputSchemaIsRepresentable(schema, 0); err != nil {
		return nil, err
	}
	return deepCopyAny(schema).(map[string]any), nil
}

func ensureGeminiOutputSchemaIsRepresentable(node any, depth int) error {
	if depth > 64 {
		return gemErr("Gemini output schema exceeds safe depth.")
	}
	arr, isArr := node.([]any)
	if isArr {
		for _, item := range arr {
			if err := ensureGeminiOutputSchemaIsRepresentable(item, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	obj, isObj := node.(map[string]any)
	if !isObj {
		return nil
	}
	representable := map[string]bool{
		"type": true, "description": true, "title": true, "properties": true,
		"required": true, "items": true, "enum": true, "format": true,
	}
	for key, value := range obj {
		if !representable[key] || (key == "type" && isArrOfStr(value)) {
			return gemErr("Gemini output schema constraint '%s' cannot be safely converted.", key)
		}
		// Property names and enum values are data, not schema keywords.
		if key == "properties" {
			if properties, isPropObj := value.(map[string]any); isPropObj {
				for _, pv := range properties {
					if err := ensureGeminiOutputSchemaIsRepresentable(pv, depth+1); err != nil {
						return err
					}
				}
			}
		} else if key == "items" {
			if err := ensureGeminiOutputSchemaIsRepresentable(value, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func isArrOfStr(v any) bool {
	_, isArr := v.([]any)
	return isArr
}

// applyResponsesFormatToGemini Responses text.format → generationConfig（结构化输出保留子集）。
func applyResponsesFormatToGemini(config map[string]any, format map[string]any) error {
	typ := str(format["type"])
	switch typ {
	case "text":
		config["responseMimeType"] = "text/plain"
		return nil
	case "json_object":
		config["responseMimeType"] = "application/json"
		return nil
	case "json_schema":
		schemaFormat, isObj := format["json_schema"].(map[string]any)
		if !isObj {
			schemaFormat = format
		}
		if strict, isBool := schemaFormat["strict"].(bool); isBool && strict {
			return gemErr("Strict JSON Schema cannot be guaranteed by the Gemini bridge.")
		}
		schema, hasSchema := schemaFormat["schema"].(map[string]any)
		if !hasSchema {
			return gemErr("Responses json_schema requires a schema.")
		}
		schemaOut, schemaErr := prepareGeminiOutputSchema(schema)
		if schemaErr != nil {
			return schemaErr
		}
		config["responseSchema"] = schemaOut
		config["responseMimeType"] = "application/json"
		return nil
	default:
		return gemErr("Unsupported Responses text format for Gemini.")
	}
}

// ---- Anthropic messages → contents ----

func convertAnthropicMessagesToGeminiContents(messages []any) ([]any, error) {
	contents := []any{}
	// 第一遍：tool_use_id → 工具名映射（tool_result 可能不带 name）。
	toolNamesByID := map[string]string{}
	for _, messageNode := range messages {
		message := mapOf(messageNode)
		if message == nil {
			continue
		}
		blocks, isArr := message["content"].([]any)
		if !isArr {
			continue
		}
		for _, blockNode := range blocks {
			block := mapOf(blockNode)
			if block == nil || !strings.EqualFold(str(block["type"]), "tool_use") {
				continue
			}
			id, idOK := block["id"].(string)
			name, nameOK := block["name"].(string)
			if idOK && len(id) > 0 && nameOK && len(name) > 0 {
				toolNamesByID[id] = name
			}
		}
	}

	for _, messageNode := range messages {
		message := mapOf(messageNode)
		if message == nil {
			continue
		}
		role := str(message["role"])
		if strings.EqualFold(role, "system") {
			continue
		}
		geminiRole := "user"
		if strings.EqualFold(role, "assistant") || strings.EqualFold(role, "model") {
			geminiRole = "model"
		}

		parts := []any{}
		switch content := message["content"].(type) {
		case []any:
			for _, blockNode := range content {
				block, isObj := blockNode.(map[string]any)
				if !isObj {
					if s, isStr := blockNode.(string); isStr && strings.TrimSpace(s) != "" {
						parts = append(parts, map[string]any{"text": s})
					}
					continue
				}
				blockType := str(block["type"])
				if strings.EqualFold(blockType, "thinking") || strings.EqualFold(blockType, "redacted_thinking") {
					// 客户端回传的 thinking 块不送回 Google（换号后极易 Corrupted thought signature）。
					continue
				}
				if strings.EqualFold(blockType, "text") {
					if text, isStr := block["text"].(string); isStr && strings.TrimSpace(text) != "" {
						parts = append(parts, map[string]any{"text": text})
					}
				} else if strings.EqualFold(blockType, "image") {
					source, srcObj := block["source"].(map[string]any)
					if srcObj && strings.EqualFold(str(source["type"]), "base64") && str(source["data"]) != "" {
						parts = append(parts, map[string]any{
							"inlineData": map[string]any{
								"mimeType": orDef(str(source["media_type"]), "image/png"),
								"data":     orDef(str(source["data"]), ""),
							},
						})
					} else {
						return nil, gemErr("Gemini requires inline image data for this bridge.")
					}
				} else if strings.EqualFold(blockType, "document") {
					return nil, gemErr("Anthropic document cannot be converted to Gemini safely.")
				} else if strings.EqualFold(blockType, "tool_use") {
					functionCall := map[string]any{
						"name": str(block["name"]),
						"args": withDefaultObj(block["input"]),
					}
					if id := str(block["id"]); id != "" {
						functionCall["id"] = id
					}
					parts = append(parts, map[string]any{
						"functionCall":     functionCall,
						"thoughtSignature": SkipThoughtSignatureValidator,
					})
				} else if strings.EqualFold(blockType, "tool_result") {
					output, err := extractAnthropicToolResultOutput(block["content"])
					if err != nil {
						return nil, err
					}
					if boolV(block["is_error"]) {
						output = "[Tool execution error]\n" + output
					}
					toolUseID := orDef(str(block["tool_use_id"]), "")
					functionName := "unknown_function"
					if resolved, ok := toolNamesByID[toolUseID]; ok {
						functionName = resolved
					}
					functionResponse := map[string]any{
						"name":     functionName,
						"response": map[string]any{"output": output},
					}
					if toolUseID != "" {
						functionResponse["id"] = toolUseID
					}
					parts = append(parts, map[string]any{"functionResponse": functionResponse})
				}
			}
		case string:
			if strings.TrimSpace(content) != "" {
				parts = append(parts, map[string]any{"text": content})
			}
		}

		if len(parts) == 0 {
			continue
		}
		contents = append(contents, map[string]any{"role": geminiRole, "parts": parts})
	}
	return contents, nil
}

// reorganizeGeminiToolMessages 重排 tool 消息：每个 functionCall 独立 model 轮 + 紧随的 functionResponse user 轮。
func reorganizeGeminiToolMessages(contents []any) ([]any, error) {
	responsesByID := map[string]map[string]any{}
	for _, contentNode := range contents {
		content := mapOf(contentNode)
		if content == nil {
			continue
		}
		parts, isArr := content["parts"].([]any)
		if !isArr {
			continue
		}
		for _, partNode := range parts {
			part := mapOf(partNode)
			if part == nil {
				continue
			}
			if response, isFR := part["functionResponse"].(map[string]any); isFR {
				if id := str(response["id"]); id != "" {
					if _, dup := responsesByID[id]; dup {
						return nil, gemErr("Gemini bridge received duplicate tool results.")
					}
					responsesByID[id] = part
				}
			}
		}
	}

	type flatPart struct {
		role string
		part map[string]any
	}
	var flattened []flatPart
	for _, contentNode := range contents {
		content := mapOf(contentNode)
		if content == nil {
			continue
		}
		parts, isArr := content["parts"].([]any)
		if !isArr {
			continue
		}
		role := orDef(str(content["role"]), "user")
		for _, partNode := range parts {
			if part := mapOf(partNode); part != nil {
				flattened = append(flattened, flatPart{role: role, part: part})
			}
		}
	}

	result := []any{}
	matchedResponses := map[string]bool{}
	for _, fp := range flattened {
		if _, hasFR := fp.part["functionResponse"]; hasFR {
			continue
		}
		if _, hasFC := fp.part["functionCall"]; hasFC {
			result = append(result, map[string]any{"role": "model", "parts": []any{deepCopyAny(fp.part)}})
			if fc, isFC := fp.part["functionCall"].(map[string]any); isFC {
				if id := str(fc["id"]); id != "" {
					if response, ok := responsesByID[id]; ok {
						if matchedResponses[id] {
							return nil, gemErr("Gemini bridge received duplicate tool calls.")
						}
						matchedResponses[id] = true
						result = append(result, map[string]any{"role": "user", "parts": []any{deepCopyAny(response)}})
					}
				}
			}
			continue
		}
		result = append(result, map[string]any{"role": fp.role, "parts": []any{deepCopyAny(fp.part)}})
	}

	responseCount := 0
	for _, fp := range flattened {
		if _, hasFR := fp.part["functionResponse"]; hasFR {
			responseCount++
		}
	}
	if responseCount != len(matchedResponses) {
		return nil, gemErr("Gemini bridge cannot safely pair all tool results.")
	}
	return result, nil
}

func buildGeminiSystemInstructionFromAnthropic(system any) map[string]any {
	parts := []any{}
	if blocks, isArr := system.([]any); isArr {
		for _, blockNode := range blocks {
			block := mapOf(blockNode)
			if block == nil || !strings.EqualFold(str(block["type"]), "text") {
				continue
			}
			if text, isStr := block["text"].(string); isStr && len(text) > 0 {
				parts = append(parts, map[string]any{"text": text})
			}
		}
	} else if text, isStr := system.(string); isStr && len(text) > 0 {
		parts = append(parts, map[string]any{"text": text})
	}
	if len(parts) == 0 {
		return nil
	}
	return map[string]any{"parts": parts}
}

func buildGeminiGenerationConfigFromAnthropic(anthropic map[string]any) map[string]any {
	// 与 gcli2api build_generation_config 一致：默认温度 0.4、candidateCount 1、内置默认停止序列。
	config := map[string]any{
		"topP":           1,
		"candidateCount": 1,
		"temperature":    0.4,
	}
	if temperature, has := anthropic["temperature"]; has && temperature != nil {
		config["temperature"] = temperature
	}
	if topP, has := anthropic["top_p"]; has && topP != nil {
		config["topP"] = topP
	}
	if topK, has := anthropic["top_k"]; has && topK != nil {
		config["topK"] = topK
	}
	if maxTokens, has := anthropic["max_tokens"]; has && maxTokens != nil {
		config["maxOutputTokens"] = maxTokens
	}
	if thinking, isObj := anthropic["thinking"].(map[string]any); isObj {
		thinkingType := str(thinking["type"])
		if strings.EqualFold(thinkingType, "enabled") || strings.EqualFold(thinkingType, "adaptive") {
			budget := any(48000)
			if b, has := thinking["budget_tokens"]; has && b != nil {
				budget = b
			}
			config["thinkingConfig"] = map[string]any{
				"thinkingBudget": budget, "includeThoughts": true,
			}
		} else if strings.EqualFold(thinkingType, "disabled") {
			config["thinkingConfig"] = map[string]any{"includeThoughts": false}
		}
	}

	hasThinking := false
	if t, isObj := anthropic["thinking"].(map[string]any); isObj &&
		(strings.EqualFold(str(t["type"]), "enabled") || strings.EqualFold(str(t["type"]), "adaptive")) {
		hasThinking = true
	}
	if stopSequences, isArr := anthropic["stop_sequences"].([]any); isArr && len(stopSequences) > 0 {
		merged := []any{}
		for _, legacy := range defaultGeminiStopSequences {
			merged = append(merged, legacy)
		}
		for _, stop := range stopSequences {
			if s, isStr := stop.(string); isStr {
				merged = append(merged, s)
			}
		}
		config["stopSequences"] = merged
	} else if hasThinking {
		config["stopSequences"] = []any{}
	} else {
		defaults := []any{}
		for _, legacy := range defaultGeminiStopSequences {
			defaults = append(defaults, legacy)
		}
		config["stopSequences"] = defaults
	}

	// claude-code 新版思考强度字段：output_config.effort → thinkingConfig 预算（未显式 thinking 时兜底）。
	if _, hasThinkingConfig := config["thinkingConfig"]; !hasThinkingConfig {
		if outputConfig, isObj := anthropic["output_config"].(map[string]any); isObj {
			if effort, isStr := outputConfig["effort"].(string); isStr && len(effort) > 0 {
				var budget int
				switch strings.ToLower(strings.TrimSpace(effort)) {
				case "low":
					budget = 1024
				case "medium":
					budget = 8192
				case "high":
					budget = 16000
				default:
					budget = 32768
				}
				config["thinkingConfig"] = map[string]any{
					"thinkingBudget": budget, "includeThoughts": true,
				}
			}
		}
	}
	return config
}

func convertAnthropicToolsToGemini(tools []any) ([]any, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	declarations := []any{}
	for _, toolNode := range tools {
		tool := mapOf(toolNode)
		if tool == nil {
			continue
		}
		if toolType := str(tool["type"]); toolType != "" && toolType != "custom" {
			return nil, gemErr("Anthropic built-in tool '%s' cannot be executed by the Gemini bridge.", toolType)
		}
		name := orDef(str(tool["name"]), "nameless_function")
		declaration := map[string]any{
			"name":        name,
			"description": orDef(str(tool["description"]), ""),
		}
		if schema, isObj := tool["input_schema"].(map[string]any); isObj {
			cleanedSchema, cleanErr := cleanJSONSchemaForGemini(schema)
			if cleanErr != nil {
				return nil, cleanErr
			}
			declaration["parameters"] = cleanedSchema
		}
		declarations = append(declarations, declaration)
	}
	if len(declarations) == 0 {
		return nil, nil
	}
	return []any{map[string]any{"functionDeclarations": declarations}}, nil
}

func convertAnthropicToolChoiceToGemini(toolChoice any) map[string]any {
	choice, isObj := toolChoice.(map[string]any)
	if !isObj {
		return nil
	}
	choiceType := str(choice["type"])
	if strings.EqualFold(choiceType, "auto") {
		return map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}}
	}
	if strings.EqualFold(choiceType, "none") {
		return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}
	}
	if strings.EqualFold(choiceType, "any") {
		return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}
	}
	if strings.EqualFold(choiceType, "tool") {
		if name, isStr := choice["name"].(string); isStr && len(name) > 0 {
			return map[string]any{"functionCallingConfig": map[string]any{
				"mode": "ANY", "allowedFunctionNames": []any{name},
			}}
		}
	}
	return nil
}

func extractAnthropicToolResultOutput(content any) (string, error) {
	if blocks, isArr := content.([]any); isArr {
		if len(blocks) == 0 {
			return "", nil
		}
		var texts []string
		for _, node := range blocks {
			item, isObj := node.(map[string]any)
			if !isObj || str(item["type"]) != "text" {
				return "", gemErr("Non-text tool result cannot be converted to Gemini safely.")
			}
			texts = append(texts, orDef(str(item["text"]), ""))
		}
		return strings.Join(texts, "\n"), nil
	}
	if content == nil {
		return "", nil
	}
	if s, isStr := content.(string); isStr {
		return s, nil
	}
	b, _ := json.Marshal(content)
	return string(b), nil
}

// ---- OpenAI messages → contents ----

func convertOpenAIMessagesToGeminiContents(messages []any) ([]any, error) {
	contents := []any{}
	// tool_call_id → (name, id) 映射（tool 消息可能不带 name）。
	toolCallsByID := map[string]string{}
	for _, messageNode := range messages {
		message := mapOf(messageNode)
		if message == nil {
			continue
		}
		toolCalls, isArr := message["tool_calls"].([]any)
		if !isArr {
			continue
		}
		for _, callNode := range toolCalls {
			call := mapOf(callNode)
			if call == nil {
				continue
			}
			if id := str(call["id"]); id != "" {
				if function := mapOf(call["function"]); function != nil {
					if name := str(function["name"]); name != "" {
						toolCallsByID[id] = name
					}
				}
			}
		}
	}

	var pendingToolParts []any
	flushPending := func() {
		if len(pendingToolParts) > 0 {
			contents = append(contents, map[string]any{"role": "user", "parts": pendingToolParts})
			pendingToolParts = nil
		}
	}

	for _, messageNode := range messages {
		message := mapOf(messageNode)
		if message == nil {
			continue
		}
		role := orDef(str(message["role"]), "user")
		// system 与 developer 都是系统级指令，统一进 systemInstruction。
		if strings.EqualFold(role, "system") || strings.EqualFold(role, "developer") {
			continue
		}

		if strings.EqualFold(role, "tool") {
			toolCallID := orDef(str(message["tool_call_id"]), "")
			functionName := "unknown_function"
			if mapped, ok := toolCallsByID[toolCallID]; ok {
				functionName = mapped
			} else if name, isStr := message["name"].(string); isStr && name != "" {
				functionName = name
			}

			var responseData map[string]any
			switch content := message["content"].(type) {
			case string:
				var parsed map[string]any
				if unmarshalJSON([]byte(content), &parsed) == nil && parsed != nil {
					responseData = parsed
				} else {
					responseData = map[string]any{"result": content}
				}
			case map[string]any:
				responseData = content
			default:
				if content == nil {
					responseData = map[string]any{"result": ""}
				} else {
					b, _ := json.Marshal(content)
					responseData = map[string]any{"result": string(b)}
				}
			}

			functionResponse := map[string]any{
				"name":     functionName,
				"response": deepCopyAny(responseData),
			}
			if toolCallID != "" {
				functionResponse["id"] = toolCallID
			}
			pendingToolParts = append(pendingToolParts, map[string]any{"functionResponse": functionResponse})
			continue
		}

		// 非工具消息前先 flush 累积的 functionResponse parts（Gemini 要求连续 user 轮聚合）。
		flushPending()

		geminiRole := "user"
		if strings.EqualFold(role, "assistant") {
			geminiRole = "model"
		}
		parts := []any{}

		if calls, isArr := message["tool_calls"].([]any); isArr {
			if err := appendOpenAiTextParts(&parts, message["content"]); err != nil {
				return nil, err
			}
			for _, callNode := range calls {
				call := mapOf(callNode)
				if call == nil {
					continue
				}
				function, fnObj := call["function"].(map[string]any)
				if !fnObj {
					continue
				}
				functionName := str(function["name"])
				if functionName == "" {
					continue
				}
				var args map[string]any
				switch argumentsNode := function["arguments"].(type) {
				case string:
					if strings.TrimSpace(argumentsNode) == "" {
						args = map[string]any{}
					} else {
						var parsed map[string]any
						if unmarshalJSON([]byte(argumentsNode), &parsed) != nil || parsed == nil {
							return nil, gemErr("Chat tool arguments contain invalid JSON and cannot be converted to Gemini.")
						}
						args = parsed
					}
				case map[string]any:
					args = deepCopyAny(argumentsNode).(map[string]any)
				default:
					if argumentsNode != nil {
						return nil, gemErr("Chat tool arguments must be a JSON object for Gemini.")
					}
				}
				if args == nil {
					args = map[string]any{}
				}
				functionCall := map[string]any{"name": functionName, "args": args}
				if id := str(call["id"]); id != "" {
					functionCall["id"] = id
				}
				parts = append(parts, map[string]any{
					"functionCall":     functionCall,
					"thoughtSignature": SkipThoughtSignatureValidator,
				})
			}
		} else if message["content"] != nil {
			if err := appendOpenAiTextParts(&parts, message["content"]); err != nil {
				return nil, err
			}
		}

		if len(parts) > 0 {
			contents = append(contents, map[string]any{"role": geminiRole, "parts": parts})
		}
	}

	flushPending()
	return contents, nil
}

func appendOpenAiTextParts(parts *[]any, content any) error {
	if content == nil {
		return nil
	}
	switch t := content.(type) {
	case string:
		if t != "" {
			*parts = append(*parts, map[string]any{"text": t})
		}
		return nil
	case []any:
		for _, blockNode := range t {
			block, isObj := blockNode.(map[string]any)
			if !isObj {
				return gemErr("Chat content block cannot be converted to Gemini safely.")
			}
			blockType := str(block["type"])
			if strings.EqualFold(blockType, "text") {
				if text, isStr := block["text"].(string); isStr && len(text) > 0 {
					*parts = append(*parts, map[string]any{"text": text})
				}
			} else if strings.EqualFold(blockType, "image_url") {
				// data:image/png;base64,xxx → inlineData。
				url := ""
				if iu, isObj := block["image_url"].(map[string]any); isObj {
					url = str(iu["url"])
				}
				if strings.HasPrefix(strings.ToLower(url), "data:") {
					metaSeparator := strings.Index(url, ",")
					if metaSeparator <= 5 || metaSeparator == len(url)-1 || !strings.HasSuffix(strings.ToLower(url[:metaSeparator]), ";base64") {
						return gemErr("Chat image data URL must contain base64 data.")
					}
					meta := url[5:metaSeparator]
					mime := meta
					if idx := strings.Index(meta, ";"); idx >= 0 {
						mime = meta[:idx]
					}
					*parts = append(*parts, map[string]any{
						"inlineData": map[string]any{
							"mimeType": mime,
							"data":     url[metaSeparator+1:],
						},
					})
				} else {
					return gemErr("Gemini requires inline image data for this bridge.")
				}
			} else if !strings.EqualFold(blockType, "text") {
				return gemErr("Chat content block cannot be converted to Gemini safely.")
			}
		}
		return nil
	case map[string]any:
		if text, isStr := t["text"].(string); isStr && len(text) > 0 {
			*parts = append(*parts, map[string]any{"text": text})
		}
		return nil
	}
	return nil
}

func buildGeminiSystemInstructionFromOpenAI(messages []any) (map[string]any, error) {
	parts := []any{}
	for _, messageNode := range messages {
		message := mapOf(messageNode)
		if message == nil {
			continue
		}
		role := str(message["role"])
		if strings.EqualFold(role, "system") || strings.EqualFold(role, "developer") {
			if err := appendOpenAiTextParts(&parts, message["content"]); err != nil {
				return nil, err
			}
		}
	}
	if len(parts) == 0 {
		return nil, nil
	}
	return map[string]any{"parts": parts}, nil
}

func buildGeminiGenerationConfigFromOpenAI(openAI map[string]any) (map[string]any, error) {
	config := map[string]any{}
	if v, has := openAI["temperature"]; has && v != nil {
		config["temperature"] = v
	}
	if v, has := openAI["top_p"]; has && v != nil {
		config["topP"] = v
	}
	if v, has := openAI["top_k"]; has && v != nil {
		config["topK"] = v
	}
	if maxOutputTokens, has := openAI["max_completion_tokens"]; has && maxOutputTokens != nil {
		config["maxOutputTokens"] = maxOutputTokens
	} else if maxOutputTokens, has := openAI["max_tokens"]; has && maxOutputTokens != nil {
		config["maxOutputTokens"] = maxOutputTokens
	}
	if stop, has := openAI["stop"]; has && stop != nil {
		if s, isStr := stop.(string); isStr {
			config["stopSequences"] = []any{s}
		} else if stopArray, isArr := stop.([]any); isArr {
			config["stopSequences"] = deepCopyAny(stopArray)
		}
	}
	if v, has := openAI["frequency_penalty"]; has && v != nil {
		config["frequencyPenalty"] = v
	}
	if v, has := openAI["presence_penalty"]; has && v != nil {
		config["presencePenalty"] = v
	}
	if v, has := openAI["seed"]; has && v != nil {
		config["seed"] = v
	}
	// OpenAI reasoning_effort / reasoning.effort → thinkingConfig。
	rawEffort := strings.TrimSpace(str(openAI["reasoning_effort"]))
	if rawEffort == "" {
		if rm := mapOf(openAI["reasoning"]); rm != nil {
			rawEffort = strings.TrimSpace(str(rm["effort"]))
		}
	}
	if rawEffort != "" {
		normalized := strings.ToLower(rawEffort)
		if normalized == "none" || normalized == "off" || normalized == "disabled" {
			config["thinkingConfig"] = map[string]any{
				"thinkingBudget": 0, "includeThoughts": false,
			}
		} else {
			var budget int
			switch normalized {
			case "low", "minimal":
				budget = 1024
			case "medium":
				budget = 8192
			case "high":
				budget = 16000
			default:
				budget = 32768
			}
			config["thinkingConfig"] = map[string]any{
				"thinkingBudget": budget, "includeThoughts": true,
			}
		}
	}
	return config, nil
}

func convertOpenAIToolsToGemini(tools []any) ([]any, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	declarations := []any{}
	for _, toolNode := range tools {
		tool := mapOf(toolNode)
		if tool == nil || !strings.EqualFold(str(tool["type"]), "function") {
			return nil, gemErr("Only valid function tools can be converted to Gemini.")
		}
		function, isFn := tool["function"].(map[string]any)
		if !isFn || str(function["name"]) == "" {
			return nil, gemErr("Only valid function tools can be converted to Gemini.")
		}
		name := str(function["name"])
		description := ""
		if d, isStr := function["description"].(string); isStr {
			description = d
		}
		declaration := map[string]any{"name": name, "description": description}
		if strict, isBool := function["strict"].(bool); isBool && strict {
			return nil, gemErr("Strict function tools cannot be guaranteed by the Gemini bridge.")
		}
		if schema, isObj := function["parameters"].(map[string]any); isObj {
			cleanedSchema, cleanErr := cleanJSONSchemaForGemini(schema)
			if cleanErr != nil {
				return nil, cleanErr
			}
			declaration["parameters"] = cleanedSchema
		}
		declarations = append(declarations, declaration)
	}
	if len(declarations) == 0 {
		return nil, nil
	}
	return []any{map[string]any{"functionDeclarations": declarations}}, nil
}

func convertOpenAIToolChoiceToGemini(toolChoice any) map[string]any {
	if s, isStr := toolChoice.(string); isStr {
		switch s {
		case "auto":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}}
		case "required":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}
		case "none":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}
		}
		return nil
	}
	choice, isObj := toolChoice.(map[string]any)
	if !isObj {
		return nil
	}
	if function, fnObj := choice["function"].(map[string]any); fnObj {
		if name, isStr := function["name"].(string); isStr && len(name) > 0 {
			return map[string]any{"functionCallingConfig": map[string]any{
				"mode": "ANY", "allowedFunctionNames": []any{name},
			}}
		}
	}
	return nil
}

// ---- gcli2api normalize_gemini_request 同款规范化 ----

// hasGeminiTools 判断 Gemini 内层请求中的 tools 是否包含至少一个有效工具声明或内置工具。
func hasGeminiTools(v any) bool {
	switch arr := v.(type) {
	case []any:
		for _, item := range arr {
			m, ok := item.(map[string]any)
			if !ok || len(m) == 0 {
				continue
			}
			if fdRaw, hasFD := m["functionDeclarations"]; hasFD && len(m) == 1 {
				if fd, ok := fdRaw.([]any); ok && len(fd) > 0 {
					return true
				}
				if fd, ok := fdRaw.([]map[string]any); ok && len(fd) > 0 {
					return true
				}
				continue
			}
			return true
		}
		return false
	case []map[string]any:
		for _, m := range arr {
			if len(m) == 0 {
				continue
			}
			if fdRaw, hasFD := m["functionDeclarations"]; hasFD && len(m) == 1 {
				if fd, ok := fdRaw.([]any); ok && len(fd) > 0 {
					return true
				}
				if fd, ok := fdRaw.([]map[string]any); ok && len(fd) > 0 {
					return true
				}
				continue
			}
			return true
		}
		return false
	default:
		return false
	}
}

// stripOrphanGeminiToolConfig 当内层请求无有效 tools 时移除空的 tools 与孤儿 toolConfig。
func stripOrphanGeminiToolConfig(inner map[string]any, stage, model string) bool {
	if inner == nil || hasGeminiTools(inner["tools"]) {
		return false
	}
	var removed []string
	if _, hasTools := inner["tools"]; hasTools {
		delete(inner, "tools")
		removed = append(removed, "tools")
	}
	if _, hasTC := inner["toolConfig"]; hasTC {
		delete(inner, "toolConfig")
		removed = append(removed, "toolConfig")
	}
	if len(removed) > 0 {
		slog.Default().Info("gemini: removed orphan toolConfig without tools",
			"protocol", "gemini",
			"stage", stage,
			"model", model,
			"reason", "missing_or_empty_tools",
			"removed_fields", removed,
		)
		return true
	}
	return false
}

func describeToolChoiceKind(tc any) string {
	switch v := tc.(type) {
	case string:
		low := strings.ToLower(strings.TrimSpace(v))
		if low != "" {
			return low
		}
	case map[string]any:
		if t := strings.ToLower(strings.TrimSpace(str(v["type"]))); t != "" {
			return "object:" + t
		}
		if _, hasFn := v["function"]; hasFn {
			return "object:function"
		}
	}
	return "present"
}

// NormalizeGeminiInner 规范化：safetySettings BLOCK_NONE、thinkingConfig 归一、
// 默认输出上限 64000、part 清理、轮次合并严格交替、孤儿 functionResponse 修复。
func NormalizeGeminiInner(inner map[string]any, model string) error {
	normalizeGeminiThinking(inner, model)
	stripOrphanGeminiToolConfig(inner, "normalize_inner", model)

	// safetySettings：全部 BLOCK_NONE，避免 Claude Code 场景被安全策略拦截。
	liteModel := strings.Contains(strings.ToLower(model), "gemini-2.5-flash-lite")
	liteCategories := []string{
		"HARM_CATEGORY_HATE_SPEECH", "HARM_CATEGORY_SEXUALLY_EXPLICIT",
		"HARM_CATEGORY_HARASSMENT", "HARM_CATEGORY_DANGEROUS_CONTENT",
	}
	defaultCategories := []string{
		"HARM_CATEGORY_HARASSMENT", "HARM_CATEGORY_HATE_SPEECH",
		"HARM_CATEGORY_SEXUALLY_EXPLICIT", "HARM_CATEGORY_DANGEROUS_CONTENT",
		"HARM_CATEGORY_CIVIC_INTEGRITY", "HARM_CATEGORY_IMAGE_HATE",
		"HARM_CATEGORY_IMAGE_DANGEROUS_CONTENT", "HARM_CATEGORY_IMAGE_HARASSMENT",
		"HARM_CATEGORY_IMAGE_SEXUALLY_EXPLICIT", "HARM_CATEGORY_JAILBREAK",
	}
	categories := defaultCategories
	if liteModel {
		categories = liteCategories
	}
	safety := make([]any, 0, len(categories))
	for _, category := range categories {
		safety = append(safety, map[string]any{"category": category, "threshold": "BLOCK_NONE"})
	}
	inner["safetySettings"] = safety

	// 保留客户端的输出预算及采样参数，仅补默认输出上限。
	if config, isObj := inner["generationConfig"].(map[string]any); isObj {
		if _, has := config["maxOutputTokens"]; !has {
			config["maxOutputTokens"] = 64000
		}
	}

	// part 清理 + 轮次归一 + 孤儿修复。
	if contents, isArr := inner["contents"].([]any); isArr {
		for i := len(contents) - 1; i >= 0; i-- {
			content, isObj := contents[i].(map[string]any)
			if !isObj {
				continue
			}
			parts, partsArr := content["parts"].([]any)
			if !partsArr {
				continue
			}
			for p := len(parts) - 1; p >= 0; p-- {
				part, isPartObj := parts[p].(map[string]any)
				if !isPartObj || !hasGeminiPartValue(part) {
					parts = append(parts[:p], parts[p+1:]...)
				} else if textNode, has := part["text"]; has {
					if _, isStr := textNode.(string); !isStr && textNode != nil {
						b, _ := json.Marshal(textNode)
						part["text"] = string(b)
					}
				}
			}
			if len(parts) == 0 {
				contents = append(contents[:i], contents[i+1:]...)
			} else {
				content["parts"] = parts
			}
		}

		// 轮次归一：合并连续相同 role，保证严格交替（user → model → user ...）。
		mergedContents := []any{}
		for _, contentNode := range contents {
			content, isObj := contentNode.(map[string]any)
			if !isObj {
				continue
			}
			parts, partsArr := content["parts"].([]any)
			if !partsArr || len(parts) == 0 {
				continue
			}
			role := "user"
			if strings.EqualFold(str(content["role"]), "model") {
				role = "model"
			}
			merged := false
			if len(mergedContents) > 0 {
				if prev := mapOf(mergedContents[len(mergedContents)-1]); prev != nil &&
					strings.EqualFold(str(prev["role"]), role) {
					if prevParts, ok := prev["parts"].([]any); ok {
						for _, part := range parts {
							prevParts = append(prevParts, deepCopyAny(part))
						}
						prev["parts"] = prevParts
						merged = true
					}
				}
			}
			if !merged {
				mergedContents = append(mergedContents, map[string]any{
					"role":  role,
					"parts": deepCopyAny(parts),
				})
			}
		}

		// 首轮必须为 user 角色：不支持以 model 轮开头的预填充，显式拒绝。
		if len(mergedContents) > 0 {
			if first := mapOf(mergedContents[0]); first != nil && strings.EqualFold(str(first["role"]), "model") {
				return gemErr("Gemini upstream does not support assistant-first (prefill) conversations.")
			}
		}

		repairOrphanFunctionResponses(mergedContents)
		inner["contents"] = mergedContents
	}
	return nil
}

// repairOrphanFunctionResponses 孤儿 functionResponse 修复：
// 按 id 匹配前一轮 functionCall 修正名称；按名称匹配；都不中降级为 text part。
func repairOrphanFunctionResponses(contents []any) {
	for i, contentNode := range contents {
		current, isObj := contentNode.(map[string]any)
		if !isObj || !strings.EqualFold(str(current["role"]), "user") {
			continue
		}
		currentParts, partsArr := current["parts"].([]any)
		if !partsArr {
			continue
		}

		precedingCallsByID := map[string]string{}
		precedingCallNames := map[string]bool{}
		if i > 0 {
			if preceding, prevObj := contents[i-1].(map[string]any); prevObj && strings.EqualFold(str(preceding["role"]), "model") {
				if precedingParts, ok := preceding["parts"].([]any); ok {
					for _, pNode := range precedingParts {
						p := mapOf(pNode)
						if p == nil {
							continue
						}
						if fc, isFC := p["functionCall"].(map[string]any); isFC {
							name := str(fc["name"])
							if name != "" {
								precedingCallNames[name] = true
								if id := str(fc["id"]); id != "" {
									precedingCallsByID[id] = name
								}
							}
						}
					}
				}
			}
		}

		for p, partNode := range currentParts {
			part, isPartObj := partNode.(map[string]any)
			if !isPartObj {
				continue
			}
			fr, isFR := part["functionResponse"].(map[string]any)
			if !isFR {
				continue
			}
			respID := str(fr["id"])
			respName := orDef(str(fr["name"]), "tool")

			isMatched := false
			if actualName, ok := precedingCallsByID[respID]; ok && respID != "" {
				// 修正名称与前一轮 functionCall 完全一致，避免上游 400（name mismatch）。
				fr["name"] = actualName
				isMatched = true
			} else {
				isMatched = precedingCallNames[respName]
			}
			if !isMatched {
				// 孤儿 functionResponse 降级为普通 text part，保留上下文内容同时避免 400。
				respContent := ""
				if response, respObj := fr["response"].(map[string]any); respObj {
					if result, isStr := response["result"].(string); isStr {
						respContent = result
					} else if output, isStr := response["output"].(string); isStr {
						respContent = output
					} else {
						b, _ := json.Marshal(response)
						respContent = string(b)
					}
				}
				currentParts[p] = map[string]any{"text": fmt.Sprintf("[工具结果: %s]\n%s", respName, respContent)}
			}
		}
	}
}

func hasGeminiPartValue(part map[string]any) bool {
	for key, value := range part {
		if key == "thought" {
			continue
		}
		if value == nil {
			continue
		}
		if s, isStr := value.(string); isStr {
			if s != "" {
				return true
			}
			continue
		}
		return true
	}
	return false
}

// GetGeminiBaseModelName 剥离思考/搜索后缀（对齐 gcli2api get_base_model_name）。
func GetGeminiBaseModelName(modelName string) string {
	suffixes := []string{"-maxthinking", "-nothinking", "-minimal", "-medium", "-search", "-think", "-high", "-max", "-low"}
	result := modelName
	changed := true
	for changed {
		changed = false
		for _, suffix := range suffixes {
			if len(result) >= len(suffix) && strings.EqualFold(result[len(result)-len(suffix):], suffix) {
				result = result[:len(result)-len(suffix)]
				changed = true
			}
		}
	}
	return result
}

// ---- 小工具 ----

func mapOf(v any) map[string]any { m, _ := v.(map[string]any); return m }
func arrOf(v any) []any          { a, _ := v.([]any); return a }
func str(v any) string           { s, _ := v.(string); return s }
func boolV(v any) bool           { b, _ := v.(bool); return b }
func orDef(v, d string) string {
	if strings.TrimSpace(v) == "" {
		return d
	}
	return v
}
func withDefaultObj(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}
func marshalOrdered(root map[string]any) []byte {
	b, err := json.Marshal(root)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// sha256SessionID 首条用户文本哈希 → int64 sessionId（对齐 gcli2api big-endian 前 8 字节）。
func sha256SessionID(firstUserText string) string {
	digest := sha256.Sum256([]byte(firstUserText))
	value := binary.BigEndian.Uint64(digest[:8])
	return fmt.Sprintf("%d", value)
}

// deepCopyAny 深拷贝 JSON 值（对齐 .NET DeepClone）。
func deepCopyAny(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = deepCopyAny(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = deepCopyAny(val)
		}
		return out
	default:
		return v
	}
}
