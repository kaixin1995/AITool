package codextools

// Codex 输入/请求归一全链（对齐 .NET NormalizeCodexInputAndRequest）：
// 内建工具别名 → schema 清洗 → parallel_tool_calls/service_tier → 加密推理剔除 →
// system→developer → 空参数兜底 → web_search 历史补工具 → 孤儿输出修复 →
// call_id 截断 → item id 规范化。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
)

const codexCallIDLimit = 64

// ShortenCodexCallId 对齐 .NET ShortenCodexCallId：>64 字符确定性 SHA-256 截断，
// 保证 function_call 与 function_call_output 一一配对。
func ShortenCodexCallId(id string) string {
	if len(id) <= codexCallIDLimit {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	suffix := "_" + strings.ToLower(hex.EncodeToString(sum[:8]))
	prefixLen := codexCallIDLimit - len(suffix)
	if prefixLen <= 0 {
		return suffix[len(suffix)-codexCallIDLimit:]
	}
	return id[:prefixLen] + suffix
}

// IsPortableIDChar Anthropic/tool id 可移植字符集 ^[a-zA-Z0-9_-]+$。
func IsPortableIDChar(ch rune) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
		(ch >= '0' && ch <= '9') || ch == '_' || ch == '-'
}

// NormalizeCodexInputAndRequest Codex /responses 请求归一（对齐 .NET 全链，并兼容字符串 input 与 Responses-Lite additional_tools）。
func NormalizeCodexInputAndRequest(root map[string]any) {
	if inputStr, isStr := root["input"].(string); isStr {
		root["input"] = []any{
			map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{
					map[string]any{
						"type": "input_text",
						"text": inputStr,
					},
				},
			},
		}
	}

	NormalizeCodexBuiltinTools(root)
	NormalizeCodexToolsSchemas(root)

	if !hasCodexTools(root) {
		// Responses-Lite 等模式下客户端会显式传 parallel_tool_calls: false，不得删除。
		if ptc, isBool := root["parallel_tool_calls"].(bool); !isBool || ptc {
			delete(root, "parallel_tool_calls")
		}
	}

	if tierNode, has := root["service_tier"]; has {
		rawTier := ""
		if s, isStr := tierNode.(string); isStr {
			rawTier = strings.ToLower(strings.TrimSpace(s))
		}
		switch rawTier {
		case "fast", "priority":
			root["service_tier"] = "priority"
		case "ultrafast":
			root["service_tier"] = "ultrafast"
		default:
			delete(root, "service_tier")
		}
	}

	// Codex 上游（chatgpt.com/backend-api）最高仅接受 reasoning.effort="max"，收到 "ultra" 会直接 400 拒绝。
	if reasoning, ok := root["reasoning"].(map[string]any); ok && reasoning != nil {
		if effort, isStr := reasoning["effort"].(string); isStr && strings.EqualFold(strings.TrimSpace(effort), "ultra") {
			reasoning["effort"] = "max"
		}
	}

	input, isArray := root["input"].([]any)
	if !isArray {
		return
	}

	hasWebSearchHistory := false
	for i := len(input) - 1; i >= 0; i-- {
		item, isObj := input[i].(map[string]any)
		if !isObj {
			continue
		}
		itemType := str(item["type"])
		if shouldDropCodexEncryptedReasoningItem(item, itemType) {
			input = append(input[:i], input[i+1:]...)
			continue
		}
		if itemType == "message" && str(item["role"]) == "system" {
			item["role"] = "developer"
		} else if itemType == "function_call" {
			if argsNode, has := item["arguments"]; !has || argsNode == nil {
				item["arguments"] = "{}"
			} else if s, isStr := argsNode.(string); isStr && strings.TrimSpace(s) == "" {
				item["arguments"] = "{}"
			}
		} else if itemType == "web_search_call" {
			hasWebSearchHistory = true
		}
	}

	if hasWebSearchHistory {
		ensureWebSearchToolForHistory(root)
	}

	SanitizeOrphanResponsesToolOutputs(input)
	shortenCodexInputCallIDs(input)
	SanitizeCodexInputItemIDs(input)
	root["input"] = input
}

// hasCodexTools 判断请求是否携带有效工具定义（含顶层 tools 及 input 内 additional_tools / tool_search_output）。
func hasCodexTools(root map[string]any) bool {
	if tools, isArr := root["tools"].([]any); isArr && len(tools) > 0 {
		return true
	}
	if input, isArr := root["input"].([]any); isArr {
		for _, item := range input {
			itemObj, isObj := item.(map[string]any)
			if !isObj {
				continue
			}
			typ := str(itemObj["type"])
			if typ != "additional_tools" && typ != "tool_search_output" {
				continue
			}
			if nested, ok := itemObj["tools"].([]any); ok && len(nested) > 0 {
				return true
			}
		}
	}
	return false
}

// NormalizeCodexBuiltinTools web_search_preview 系列别名归一（tools + namespace + input.additional_tools + tool_choice）。
func NormalizeCodexBuiltinTools(root map[string]any) {
	var normalizeToolArray func(tools any)
	normalizeToolArray = func(tools any) {
		arr, isArr := tools.([]any)
		if !isArr {
			return
		}
		for _, toolNode := range arr {
			tool, isObj := toolNode.(map[string]any)
			if !isObj {
				continue
			}
			toolType := str(tool["type"])
			if toolType == "namespace" {
				normalizeToolArray(tool["tools"])
				continue
			}
			if normalized := normalizeCodexBuiltinWebSearchType(toolType); normalized != "" {
				tool["type"] = normalized
			}
		}
	}
	normalizeToolArray(root["tools"])
	if input, isArr := root["input"].([]any); isArr {
		for _, item := range input {
			itemObj, isObj := item.(map[string]any)
			if !isObj {
				continue
			}
			typ := str(itemObj["type"])
			if typ == "additional_tools" || typ == "tool_search_output" {
				normalizeToolArray(itemObj["tools"])
			}
		}
	}
	if choice, isObj := root["tool_choice"].(map[string]any); isObj {
		if normalized := normalizeCodexBuiltinWebSearchType(str(choice["type"])); normalized != "" {
			choice["type"] = normalized
		}
		normalizeToolArray(choice["tools"])
	}
}

func normalizeCodexBuiltinWebSearchType(typ string) string {
	switch typ {
	case "web_search_preview", "web_search_preview_2025_03_11":
		return "web_search"
	}
	return ""
}

// NormalizeCodexToolsSchemas 工具参数 schema 清洗（namespace 递归 + additional_tools）。
func NormalizeCodexToolsSchemas(root map[string]any) {
	var cleanToolArray func(toolsArray any)
	cleanToolArray = func(toolsArray any) {
		arr, isArr := toolsArray.([]any)
		if !isArr {
			return
		}
		for _, toolNode := range arr {
			tool, isObj := toolNode.(map[string]any)
			if !isObj {
				continue
			}
			toolType := str(tool["type"])
			if toolType == "namespace" {
				cleanToolArray(tool["tools"])
				continue
			}
			if toolType == "function" || toolType == "custom" {
				if _, hasParams := tool["parameters"]; hasParams {
					tool["parameters"] = SanitizeResponsesParametersSchema(tool["parameters"])
				}
			}
		}
	}
	cleanToolArray(root["tools"])
	if input, isArr := root["input"].([]any); isArr {
		for _, item := range input {
			itemObj, isObj := item.(map[string]any)
			if !isObj || str(itemObj["type"]) != "additional_tools" {
				continue
			}
			cleanToolArray(itemObj["tools"])
		}
	}
}

func ensureWebSearchToolForHistory(root map[string]any) {
	if tools, isArr := root["tools"].([]any); isArr {
		for _, t := range tools {
			tool, isObj := t.(map[string]any)
			if !isObj {
				continue
			}
			toolType := strings.TrimSpace(str(tool["type"]))
			if toolType == "web_search" || toolType == "web_search_preview" || toolType == "web_search_preview_2025_03_11" {
				return
			}
		}
		root["tools"] = append(tools, map[string]any{"type": "web_search"})
		return
	}
	root["tools"] = []any{map[string]any{"type": "web_search"}}
}

func shouldDropCodexEncryptedReasoningItem(item map[string]any, itemType string) bool {
	if itemType != "reasoning" {
		return false
	}
	id, isStr := item["id"].(string)
	if !isStr || len(id) <= codexCallIDLimit {
		return false
	}
	enc, isStr2 := item["encrypted_content"].(string)
	return isStr2 && enc != ""
}

// ---- 孤儿工具输出修复 ----

func extractExplicitCallID(item map[string]any) string {
	for _, key := range []string{"call_id", "tool_call_id", "callId"} {
		if s, isStr := item[key].(string); isStr && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func extractResponsesPairingCallID(item map[string]any) string {
	if explicit := extractExplicitCallID(item); explicit != "" {
		return explicit
	}
	if idStr, isStr := item["id"].(string); isStr && strings.TrimSpace(idStr) != "" {
		trimmed := strings.TrimSpace(idStr)
		if !strings.HasPrefix(trimmed, "fco_") {
			return trimmed
		}
	}
	return ""
}

func isCodexDelegationToolOutput(item map[string]any) bool {
	if !strings.EqualFold(strings.TrimSpace(str(item["type"])), "function_call_output") {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(str(item["namespace"])), "codex_app") {
		return false
	}
	name := strings.TrimSpace(str(item["name"]))
	return name == "create_thread" || name == "send_message_to_thread"
}

// SanitizeOrphanResponsesToolOutputs 孤儿工具输出修复：
// 先按 call_id 配对（缺 id 的输出按名称/位置补挂），剩余无 id 独立输出转 user 消息。
func SanitizeOrphanResponsesToolOutputs(input []any) {
	if len(input) == 0 {
		return
	}
	explicitOutputCounts := map[string]int{}
	for _, itemNode := range input {
		item, isObj := itemNode.(map[string]any)
		if !isObj {
			continue
		}
		itemType := str(item["type"])
		if itemType == "function_call_output" || itemType == "custom_tool_call_output" {
			if pairingID := extractResponsesPairingCallID(item); pairingID != "" {
				explicitOutputCounts[pairingID]++
			}
		}
	}

	// 第一遍：缺失 call_id 的输出按 preceding 未配对 calls 补挂。
	var pendingCallIDs []string
	pendingCallNames := map[string]string{}
	idx := 0
	for idx < len(input) {
		item, isObj := input[idx].(map[string]any)
		if !isObj {
			idx++
			continue
		}
		itemType := str(item["type"])
		if itemType == "function_call" || itemType == "custom_tool_call" {
			if cid := extractResponsesPairingCallID(item); cid != "" {
				pendingCallIDs = append(pendingCallIDs, cid)
				pendingCallNames[cid] = str(item["name"])
			}
			idx++
		} else if itemType == "function_call_output" || itemType == "custom_tool_call_output" {
			start := idx
			for idx < len(input) {
				next, nextObj := input[idx].(map[string]any)
				if !nextObj {
					break
				}
				nextType := str(next["type"])
				if nextType != "function_call_output" && nextType != "custom_tool_call_output" {
					break
				}
				idx++
			}
			outputCount := idx - start
			if len(pendingCallIDs) > 0 {
				used := make([]bool, outputCount)
				matchedForPending := make([]int, len(pendingCallIDs))
				for p := range matchedForPending {
					matchedForPending[p] = -1
				}

				// 1) 精确 call_id 匹配。
				for p := 0; p < len(pendingCallIDs); p++ {
					pendingID := pendingCallIDs[p]
					for o := 0; o < outputCount; o++ {
						outObj, isObj := input[start+o].(map[string]any)
						if !used[o] && isObj && extractResponsesPairingCallID(outObj) == pendingID {
							used[o] = true
							matchedForPending[p] = o
							if explicitOutputCounts[pendingID] > 0 {
								explicitOutputCounts[pendingID]--
							}
							break
						}
					}
				}

				// 2) 名称精确匹配（输出缺 id 且名称一致）。
				for p := 0; p < len(pendingCallIDs); p++ {
					pendingID := pendingCallIDs[p]
					if matchedForPending[p] >= 0 || explicitOutputCounts[pendingID] > 0 {
						continue
					}
					expectedName := pendingCallNames[pendingID]
					if expectedName == "" {
						continue
					}
					for o := 0; o < outputCount; o++ {
						outObj, isObj := input[start+o].(map[string]any)
						if !used[o] && isObj && extractResponsesPairingCallID(outObj) == "" &&
							!isCodexDelegationToolOutput(outObj) &&
							strings.TrimSpace(str(outObj["name"])) == expectedName {
							used[o] = true
							matchedForPending[p] = o
							break
						}
					}
				}

				// 3) 位置兜底（名称空/一致均可）。
				for p := 0; p < len(pendingCallIDs); p++ {
					pendingID := pendingCallIDs[p]
					if matchedForPending[p] >= 0 || explicitOutputCounts[pendingID] > 0 {
						continue
					}
					expectedName := pendingCallNames[pendingID]
					for o := 0; o < outputCount; o++ {
						outObj, isObj := input[start+o].(map[string]any)
						if !used[o] && isObj && extractResponsesPairingCallID(outObj) == "" &&
							!isCodexDelegationToolOutput(outObj) {
							outName := strings.TrimSpace(str(outObj["name"]))
							if outName == "" || expectedName == "" || outName == expectedName {
								used[o] = true
								matchedForPending[p] = o
								break
							}
						}
					}
				}

				// 回写 call_id + 未配对项留待下轮。
				var remainingPending []string
				for p := 0; p < len(pendingCallIDs); p++ {
					pendingID := pendingCallIDs[p]
					outIdx := matchedForPending[p]
					if outIdx < 0 {
						remainingPending = append(remainingPending, pendingID)
						continue
					}
					if outObj, isObj := input[start+outIdx].(map[string]any); isObj {
						if str(outObj["call_id"]) != pendingID {
							outObj["call_id"] = pendingID
						}
					}
				}
				pendingCallIDs = remainingPending
			}
		} else {
			idx++
		}
	}

	// 第二遍：剩余缺 call_id 的独立输出 → user 消息。
	pendingMissingCallIDOutputType := ""
	for i := 0; i < len(input); i++ {
		item, isObj := input[i].(map[string]any)
		if !isObj {
			pendingMissingCallIDOutputType = ""
			continue
		}
		itemType := strings.TrimSpace(str(item["type"]))
		if itemType == "function_call" || itemType == "custom_tool_call" {
			if extractResponsesPairingCallID(item) == "" {
				pendingMissingCallIDOutputType = itemType + "_output"
			} else {
				pendingMissingCallIDOutputType = ""
			}
			continue
		}
		if itemType != "function_call_output" && itemType != "custom_tool_call_output" {
			pendingMissingCallIDOutputType = ""
			continue
		}
		if isCodexDelegationToolOutput(item) {
			pendingMissingCallIDOutputType = ""
			continue
		}
		if resolved := extractExplicitCallID(item); resolved != "" {
			pendingMissingCallIDOutputType = ""
			if strings.TrimSpace(str(item["call_id"])) != resolved {
				item["call_id"] = resolved
			}
			continue
		}
		if pendingMissingCallIDOutputType == itemType &&
			strings.TrimSpace(str(item["name"])) == "" &&
			strings.TrimSpace(str(item["id"])) == "" {
			pendingMissingCallIDOutputType = ""
			continue
		}
		pendingMissingCallIDOutputType = ""
		input[i] = buildUserMessageFromOrphanToolOutput(item)
	}
}

// buildUserMessageFromOrphanToolOutput 孤儿输出 → user 消息（文本抽取 + 非文本部件保留）。
func buildUserMessageFromOrphanToolOutput(item map[string]any) map[string]any {
	name := strings.TrimSpace(str(item["name"]))
	if name == "" {
		name = "tool"
	}
	var textParts []string
	var extraParts []any
	switch output := item["output"].(type) {
	case string:
		trimmed := strings.TrimSpace(output)
		if trimmed != "" {
			textParts = append(textParts, trimmed)
		}
	case []any:
		for _, part := range output {
			if ps, isStr := part.(string); isStr {
				if strings.TrimSpace(ps) != "" {
					textParts = append(textParts, strings.TrimSpace(ps))
				}
				continue
			}
			partObj, isObj := part.(map[string]any)
			if !isObj {
				continue
			}
			matchedText := false
			for _, key := range []string{"text", "input_text", "output_text"} {
				if ts, isStr := partObj[key].(string); isStr {
					matchedText = true
					if strings.TrimSpace(ts) != "" {
						textParts = append(textParts, strings.TrimSpace(ts))
					}
					break
				}
			}
			if !matchedText {
				extraParts = append(extraParts, deepCopyAny(partObj))
			}
		}
	default:
		if item["output"] != nil {
			raw, _ := json.Marshal(output)
			trimmed := strings.TrimSpace(string(raw))
			if trimmed != "" {
				textParts = append(textParts, trimmed)
			}
		}
	}

	body := "(empty)"
	if len(textParts) > 0 {
		body = strings.Join(textParts, "\n")
	}
	content := []any{map[string]any{
		"type": "input_text", "text": fmtSprintf("Tool output from %s:\n%s", name, body),
	}}
	content = append(content, extraParts...)
	return map[string]any{"type": "message", "role": "user", "content": content}
}

// shortenCodexInputCallIDs 超长 call_id 截断。
func shortenCodexInputCallIDs(input []any) {
	for _, itemNode := range input {
		item, isObj := itemNode.(map[string]any)
		if !isObj {
			continue
		}
		itemType := str(item["type"])
		if itemType == "function_call" || itemType == "custom_tool_call" ||
			itemType == "function_call_output" || itemType == "custom_tool_call_output" {
			if callID, isStr := item["call_id"].(string); isStr && len(callID) > codexCallIDLimit {
				item["call_id"] = ShortenCodexCallId(callID)
			}
		}
	}
}

// ---- item id 规范化 ----

func normalizeItemIDPrefix(itemType, id string) string {
	if id == "" {
		return id
	}
	switch itemType {
	case "message":
		if strings.HasPrefix(id, "msg") {
			return id
		}
		return "msg_" + id
	case "reasoning":
		if strings.HasPrefix(id, "rs") {
			return id
		}
		return "rs_" + id
	case "function_call":
		if strings.HasPrefix(id, "fc") {
			return id
		}
		return "fc_" + id
	case "custom_tool_call":
		if strings.HasPrefix(id, "ctc") || strings.HasPrefix(id, "ct_") {
			return id
		}
		return "ctc_" + id
	case "custom_tool_call_output":
		if strings.HasPrefix(id, "ctco") {
			return id
		}
		return "ctco_" + id
	case "tool_search_call":
		if strings.HasPrefix(id, "ts_") && len(id) > 3 {
			return "tsc_" + id[3:]
		}
		if strings.HasPrefix(id, "tsc") {
			return id
		}
		return "tsc_" + id
	default:
		return id
	}
}

func sanitizeIDChars(id string) string {
	var sb strings.Builder
	changed := false
	for _, ch := range id {
		if IsPortableIDChar(ch) {
			sb.WriteRune(ch)
		} else {
			sb.WriteByte('_')
			changed = true
		}
	}
	if changed {
		return sb.String()
	}
	return id
}

func hashShortenID(id string, attempt int) string {
	hashInput := id
	if attempt > 0 {
		hashInput = id + "\x00" + strconv.Itoa(attempt)
	}
	sum := sha256.Sum256([]byte(hashInput))
	suffix := "_" + strings.ToLower(hex.EncodeToString(sum[:8]))
	prefixLen := len(id)
	if prefixLen > codexCallIDLimit-len(suffix) {
		prefixLen = codexCallIDLimit - len(suffix)
	}
	if prefixLen < 0 {
		prefixLen = 0
	}
	return sanitizeIDChars(id[:prefixLen]) + suffix
}

// SanitizeCodexInputItemIDs item id 规范化：前缀补齐 + 非法字符替换 +
// 冲突/超长确定性哈希截断（同 id 多次出现共享同一映射）。
func SanitizeCodexInputItemIDs(input []any) {
	used := map[string]bool{}
	originalCounts := map[string]int{}
	for _, itemNode := range input {
		item, isObj := itemNode.(map[string]any)
		if !isObj {
			continue
		}
		orig, isStr := item["id"].(string)
		if !isStr || orig == "" {
			continue
		}
		itemType := str(item["type"])
		norm := sanitizeIDChars(normalizeItemIDPrefix(itemType, orig))
		originalCounts[norm]++
		if len(norm) <= codexCallIDLimit && norm == orig {
			used[orig] = true
		}
	}

	collisionMapped := map[string]string{}
	overlongMapped := map[string]string{}
	for _, itemNode := range input {
		item, isObj := itemNode.(map[string]any)
		if !isObj {
			continue
		}
		orig, isStr := item["id"].(string)
		if !isStr || orig == "" {
			continue
		}
		itemType := str(item["type"])
		id := normalizeItemIDPrefix(itemType, orig)
		if len(id) <= codexCallIDLimit {
			id = sanitizeIDChars(id)
		}

		if id != orig && (used[id] || originalCounts[id] > 1) {
			key := id + "\x00" + orig
			if mapped, ok := collisionMapped[key]; ok {
				id = mapped
			} else {
				rawNorm := normalizeItemIDPrefix(itemType, orig)
				var resolved string
				for attempt := 0; ; attempt++ {
					resolved = hashShortenID(rawNorm, attempt)
					if !used[resolved] {
						used[resolved] = true
						break
					}
				}
				collisionMapped[key] = resolved
				id = resolved
			}
		}

		if len(id) > codexCallIDLimit {
			if shortened, ok := overlongMapped[id]; ok {
				id = shortened
			} else {
				for attempt := 0; ; attempt++ {
					shortened = hashShortenID(id, attempt)
					if !used[shortened] {
						used[shortened] = true
						break
					}
				}
				overlongMapped[id] = shortened
				id = shortened
			}
		} else {
			used[id] = true
		}

		if id != orig {
			item["id"] = id
		}
	}
}

func fmtSprintf(format string, args ...any) string {
	return sprintf(format, args...)
}
