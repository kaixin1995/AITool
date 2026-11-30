package a2r

// 共享桥接助手（对齐 .NET ProxyProtocolBridge.BridgeAnthropicResponses.cs +
// CodexTools.cs / Helpers.cs / RequestConvert.cs 中被 A2R 直转引用的辅助逻辑）。

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// 思考块桥接载体前缀（.NET AnthropicThinkingBridgePrefix / RedactedThinkingPrefix）。
const (
	thinkingBridgePrefix   = "aitool-anthropic-thinking-v1:"
	redactedThinkingPrefix = "aitool-anthropic-redacted-v1:"
)

// protocolError 对齐 .NET ProtocolConversionException：转换不安全时抛出，
// 分发层捕获后回退原始 body。
type protocolError struct{ msg string }

func (e *protocolError) Error() string { return "a2r: " + e.msg }

func convErr(format string, args ...any) error {
	return &protocolError{msg: fmt.Sprintf(format, args...)}
}

// ---- 思考块签名桥接载体（往返无损）----

// encodeAnthropicThinkingBridge 对齐 .NET EncodeAnthropicThinkingBridge：
// payload JSON（thinking 在前、signature 在后，.NET JsonObject 插入序）非 ASCII
// 按 \uXXXX 转义后 base64。
func encodeAnthropicThinkingBridge(thinking, signature string) string {
	sigJSON := "null"
	if signature != "" {
		sigJSON = marshalJSONString(signature)
	}
	payload := `{"thinking":` + marshalJSONString(thinking) + `,"signature":` + sigJSON + `}`
	return thinkingBridgePrefix + base64.StdEncoding.EncodeToString([]byte(escapeJSONASCII(payload)))
}

// tryDecodeAnthropicThinkingBridge 对齐 .NET TryDecodeAnthropicThinkingBridge。
func tryDecodeAnthropicThinkingBridge(value string) (thinking string, signature *string, ok bool) {
	if strings.TrimSpace(value) == "" || !strings.HasPrefix(value, thinkingBridgePrefix) {
		return "", nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(value[len(thinkingBridgePrefix):])
	if err != nil {
		return "", nil, false
	}
	var node map[string]any
	if json.Unmarshal(raw, &node) != nil {
		return "", nil, false
	}
	t, isStr := node["thinking"].(string)
	if !isStr || strings.TrimSpace(t) == "" {
		return "", nil, false
	}
	if sig, isStr := node["signature"].(string); isStr {
		return t, &sig, true
	}
	return t, nil, true
}

// encodeAnthropicRedactedThinking 对齐 .NET EncodeAnthropicRedactedThinking。
func encodeAnthropicRedactedThinking(block map[string]any) string {
	raw, err := json.Marshal(block)
	if err != nil {
		return redactedThinkingPrefix
	}
	return redactedThinkingPrefix + base64.StdEncoding.EncodeToString([]byte(escapeJSONASCII(string(raw))))
}

// tryDecodeAnthropicRedactedThinking 对齐 .NET TryDecodeAnthropicRedactedThinking：
// 解码成功且 type=redacted_thinking、data 非空才有效。
func tryDecodeAnthropicRedactedThinking(value string) (map[string]any, bool) {
	if !strings.HasPrefix(value, redactedThinkingPrefix) {
		return nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(value[len(redactedThinkingPrefix):])
	if err != nil {
		return nil, false
	}
	var block map[string]any
	if json.Unmarshal(raw, &block) != nil {
		return nil, false
	}
	if str(block["type"]) != "redacted_thinking" {
		return nil, false
	}
	if _, has := block["data"]; !has {
		return nil, false
	}
	return block, true
}

// marshalJSONString 产出带引号的 JSON 字符串字面量（含 \uXXXX 转义）。
func marshalJSONString(s string) string {
	b, _ := json.Marshal(s)
	return escapeJSONASCII(string(b))
}

// escapeJSONASCII 对齐 .NET JavaScriptEncoder.Default：非 ASCII → \uXXXX（大写十六进制），
// HTML 敏感字符 < > & 也转义；引号/反斜杠/控制字符由上游 json.Marshal 完成合法转义，原样保留。
func escapeJSONASCII(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if r > 0x7e || r == '<' || r == '>' || r == '&' {
			if r > 0xffff {
				// UTF-16 代理对
				r1, r2 := utf16Pair(r)
				sb.WriteString(fmt.Sprintf(`\u%04X\u%04X`, r1, r2))
			} else {
				sb.WriteString(fmt.Sprintf(`\u%04X`, r))
			}
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

func utf16Pair(r rune) (uint16, uint16) {
	v := r - 0x10000
	return uint16(0xd800 + (v >> 10)), uint16(0xdc00 + (v & 0x3ff))
}

// ---- 工具名映射 / call_id 处理（.NET CodexTools.cs）----

// flatToolName 对齐 .NET FlatToolName：namespace 展平为 ns__name（functions 例外）。
func flatToolName(ns, name string) string {
	if ns == "" || ns == "functions" {
		return name
	}
	return ns + "__" + name
}

// shortenCodexCallId 对齐 .NET ShortenCodexCallId：>64 字符时 SHA-256 截断，
// 保证 function_call 与 function_call_output 配对一致。
func shortenCodexCallId(id string) string {
	const limit = 64
	if len(id) <= limit {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	suffix := "_" + strings.ToLower(hex.EncodeToString(sum[:4]))
	prefixLen := limit - len(suffix)
	if prefixLen <= 0 {
		return suffix[len(suffix)-limit:]
	}
	return id[:prefixLen] + suffix
}

// sanitizeAnthropicToolUseId 对齐 .NET SanitizeAnthropicToolUseId：空 → toolu_<guid>，
// 非 [A-Za-z0-9_-] 字符替换为 '_'。
func sanitizeAnthropicToolUseId(id string) string {
	if strings.TrimSpace(id) == "" {
		return "toolu_" + randHex(32)
	}
	trimmed := id
	valid := true
	for _, ch := range trimmed {
		if !isPortableIDChar(ch) {
			valid = false
			break
		}
	}
	if valid {
		return trimmed
	}
	var sb strings.Builder
	for _, ch := range trimmed {
		if isPortableIDChar(ch) {
			sb.WriteRune(ch)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}

func isPortableIDChar(ch rune) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
		(ch >= '0' && ch <= '9') || ch == '_' || ch == '-'
}

// buildResponsesToolNameMaps 对齐 .NET BuildResponsesToolNameMaps：
// mcp__server__tool 末段优先的确定性缩短 + 去重，产出正/反向映射。
func buildResponsesToolNameMaps(names []string) (forward, reverse map[string]string) {
	const maxLen = 64
	forward = map[string]string{}
	reverse = map[string]string{}
	used := map[string]bool{}

	baseShortName := func(name string) string {
		if len(name) <= maxLen {
			return name
		}
		if strings.HasPrefix(name, "mcp__") {
			if idx := strings.LastIndex(name, "__"); idx > 0 {
				cand := "mcp__" + name[idx+2:]
				if len(cand) > maxLen {
					return cand[:maxLen]
				}
				return cand
			}
		}
		return name[:maxLen]
	}

	for _, raw := range names {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if _, dup := forward[raw]; dup {
			continue
		}
		cand := baseShortName(raw)
		if used[cand] {
			for i := 1; ; i++ {
				suffix := "_" + strconv.Itoa(i)
				prefixLen := maxLen - len(suffix)
				if prefixLen < 0 {
					prefixLen = 0
				}
				base := cand
				if len(base) > prefixLen {
					base = base[:prefixLen]
				}
				numbered := base + suffix
				if !used[numbered] {
					used[numbered] = true
					cand = numbered
					break
				}
			}
		} else {
			used[cand] = true
		}
		forward[raw] = cand
		if cand != raw {
			reverse[cand] = raw
		}
	}
	return forward, reverse
}

// extractAnthropicToolNames 对齐 .NET ExtractAnthropicToolNames：仅顶层 tools。
func extractAnthropicToolNames(root map[string]any) []string {
	var names []string
	for _, t := range arrOf(root["tools"]) {
		tool := mapOf(t)
		if tool == nil {
			continue
		}
		if n := str(tool["name"]); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// mapShortToolName 对齐 .NET MapShortToolName。
func mapShortToolName(name string, forward map[string]string) string {
	if mapped, ok := forward[name]; ok {
		return mapped
	}
	if len(name) <= 64 {
		return name
	}
	if strings.HasPrefix(name, "mcp__") {
		if idx := strings.LastIndex(name, "__"); idx > 0 {
			cand := "mcp__" + name[idx+2:]
			if len(cand) > 64 {
				return cand[:64]
			}
			return cand
		}
	}
	return name[:64]
}

// customToolSchema 对齐 .NET CustomToolSchema。
func customToolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"input": map[string]any{"type": "string"},
		},
		"required": []any{"input"},
	}
}

// responsesToolsIter 对齐 .NET ResponsesTools：顶层 tools + input 内
// additional_tools / tool_search_output 携带的 tools，namespace 展平。
func responsesToolsIter(root map[string]any) []toolEntry {
	var arrays [][]any
	if top := arrOf(root["tools"]); top != nil {
		arrays = append(arrays, top)
	}
	for _, item := range arrOf(root["input"]) {
		iv := mapOf(item)
		if iv == nil {
			continue
		}
		typ := str(iv["type"])
		if typ == "additional_tools" || typ == "tool_search_output" {
			if extra := arrOf(iv["tools"]); extra != nil {
				arrays = append(arrays, extra)
			}
		}
	}
	var out []toolEntry
	for _, a := range arrays {
		flattenResponsesTools(a, "", &out)
	}
	return out
}

type toolEntry struct {
	tool map[string]any
	ns   string
}

func flattenResponsesTools(tools []any, ns string, out *[]toolEntry) {
	for _, t := range tools {
		tool := mapOf(t)
		if tool == nil {
			continue
		}
		if str(tool["type"]) == "namespace" {
			if children := arrOf(tool["tools"]); children != nil {
				flattenResponsesTools(children, str(tool["name"]), out)
			}
			continue
		}
		*out = append(*out, toolEntry{tool: tool, ns: ns})
	}
}

// applyResponsesAllowedTools 对齐 .NET ApplyResponsesAllowedTools：
// tool_choice=allowed_tools 时过滤 tools 并回写 tool_choice。
func applyResponsesAllowedTools(root map[string]any) (map[string]any, error) {
	choice, isObj := root["tool_choice"].(map[string]any)
	if !isObj || str(choice["type"]) != "allowed_tools" {
		return root, nil
	}
	mode := str(choice["mode"])
	if mode != "auto" && mode != "required" {
		return nil, convErr("Invalid allowed_tools selection.")
	}
	allowed := arrOf(choice["tools"])
	if allowed == nil {
		return nil, convErr("Invalid allowed_tools selection.")
	}
	type ident struct{ ns, name, typ string }
	names := map[ident]bool{}
	for _, node := range allowed {
		item := mapOf(node)
		if item == nil {
			return nil, convErr("Unsupported allowed_tools selection.")
		}
		typ := str(item["type"])
		name := str(item["name"])
		if (typ != "function" && typ != "custom") || strings.TrimSpace(name) == "" {
			return nil, convErr("Unsupported allowed_tools selection.")
		}
		names[ident{str(item["namespace"]), name, typ}] = true
	}
	filtered := []any{}
	matched := map[ident]bool{}
	flattened := map[string]bool{}
	for _, entry := range responsesToolsIter(root) {
		tool, ns := entry.tool, entry.ns
		typ := str(tool["type"])
		if typ != "function" && typ != "custom" {
			continue
		}
		name := str(tool["name"])
		if strings.TrimSpace(name) == "" {
			continue
		}
		flat := flatToolName(ns, name)
		if flattened[flat] {
			return nil, convErr("Tool names collide after conversion.")
		}
		flattened[flat] = true
		id := ident{ns, name, typ}
		if !names[id] {
			continue
		}
		matched[id] = true
		copyT := map[string]any{}
		for k, v := range tool {
			copyT[k] = v
		}
		copyT["name"] = flat
		filtered = append(filtered, copyT)
	}
	if len(matched) != len(names) {
		return nil, convErr("Allowed tool definitions are missing or unsupported.")
	}
	if mode == "required" && len(filtered) == 0 {
		return nil, convErr("Required allowed_tools has no supported matching tool.")
	}
	clone := map[string]any{}
	for k, v := range root {
		clone[k] = v
	}
	clone["tools"] = filtered
	if len(filtered) == 0 {
		clone["tool_choice"] = "none"
	} else {
		clone["tool_choice"] = mode
	}
	if input := arrOf(clone["input"]); input != nil {
		for _, item := range input {
			iv := mapOf(item)
			if iv == nil {
				continue
			}
			typ := str(iv["type"])
			if typ == "additional_tools" || typ == "tool_search_output" {
				delete(iv, "tools")
			}
		}
	}
	return clone, nil
}

// ---- schema 清洗（.NET CodexTools.cs SanitizeResponsesParametersSchema 家族）----

var (
	codexSchemaMapKeywords     = []string{"properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies"}
	codexSchemaValueKeywords   = []string{"items", "prefixItems", "contains", "additionalProperties", "propertyNames", "unevaluatedProperties", "unevaluatedItems", "additionalItems", "contentSchema", "anyOf", "oneOf", "allOf", "not", "if", "then", "else"}
	codexNumericBoundKeywords  = []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"}
	codexComplexUnionThreshold = 8
)

// sanitizeResponsesParametersSchema 对齐 .NET SanitizeResponsesParametersSchema。
func sanitizeResponsesParametersSchema(node any) map[string]any {
	obj, ok := node.(map[string]any)
	if !ok {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	copy := deepCopyAny(obj).(map[string]any)
	cleanSchemaRecursive(copy)
	if strings.EqualFold(str(copy["type"]), "object") {
		if _, has := copy["properties"]; !has {
			copy["properties"] = map[string]any{}
		}
	}
	return copy
}

func cleanSchemaRecursive(node any) {
	switch t := node.(type) {
	case []any:
		for _, item := range t {
			cleanSchemaRecursive(item)
		}
		return
	case map[string]any:
		schema := t
		delete(schema, "$schema")
		delete(schema, "$id")
		delete(schema, "uniqueItems")

		if p, isStr := schema["pattern"].(string); isStr && hasUnsupportedRegexEscape(p) {
			delete(schema, "pattern")
		}

		for _, boundKey := range codexNumericBoundKeywords {
			if bound, has := schema[boundKey]; has && isNumericBoundOutOfInt64(bound) {
				delete(schema, boundKey)
			}
		}

		if patternProps, isObj := schema["patternProperties"].(map[string]any); isObj {
			for patternKey, sub := range patternProps {
				if hasUnsupportedRegexEscape(patternKey) {
					delete(patternProps, patternKey)
				} else {
					cleanSchemaRecursive(sub)
				}
			}
		}

		for _, mapKey := range codexSchemaMapKeywords {
			if mapKey == "patternProperties" {
				continue
			}
			if subMap, isObj := schema[mapKey].(map[string]any); isObj {
				for _, v := range subMap {
					cleanSchemaRecursive(v)
				}
			}
		}

		for _, valKey := range codexSchemaValueKeywords {
			if child, has := schema[valKey]; has && child != nil {
				cleanSchemaRecursive(child)
			}
		}

		if properties, isObj := schema["properties"].(map[string]any); isObj {
			for _, v := range properties {
				if propObj, isObj := v.(map[string]any); isObj {
					simplifyPureConstUnion(propObj)
				}
			}
		}
	}
}

// hasUnsupportedRegexEscape 对齐 .NET HasUnsupportedRegexEscape：
// \p{...} Unicode 属性类与 \0 八进制引用非 Go/JS 引擎通用，剔除。
func hasUnsupportedRegexEscape(pattern string) bool {
	for i := 0; i < len(pattern); i++ {
		if pattern[i] != '\\' {
			continue
		}
		if i+1 >= len(pattern) {
			break
		}
		next := pattern[i+1]
		if (next == 'p' || next == 'P') && i+2 < len(pattern) && pattern[i+2] == '{' {
			return true
		}
		if next == '0' {
			return true
		}
		i++
	}
	return false
}

// isNumericBoundOutOfInt64 对齐 .NET IsNumericBoundOutOfInt64：
// 非字符串数值超出 int64 范围时剔除（Codex 上游会拒绝越界边界）。
func isNumericBoundOutOfInt64(node any) bool {
	raw, err := json.Marshal(node)
	if err != nil {
		return false
	}
	s := strings.Trim(string(raw), "\"")
	if s == "" || strings.HasPrefix(string(raw), "\"") {
		return false
	}
	if !strings.ContainsAny(s, ".eE") {
		_, err := strconv.ParseInt(s, 10, 64)
		return err != nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return true
	}
	return math.IsInf(f, 0) || f < math.MinInt64 || f > math.MaxInt64
}

// simplifyPureConstUnion 对齐 .NET SimplifyPureConstUnion：
// ≥8 分支的纯 const 联合折叠为 enum（token 压缩）。
func simplifyPureConstUnion(schema map[string]any) {
	hasOneOf := schema["oneOf"] != nil
	_, hasAnyOfKey := schema["anyOf"]
	hasAnyOf := hasAnyOfKey && schema["anyOf"] != nil
	if hasOneOf == hasAnyOf {
		return
	}
	unionName := "oneOf"
	if hasAnyOf {
		unionName = "anyOf"
	}
	union, isArr := schema[unionName].([]any)
	if !isArr || len(union) < codexComplexUnionThreshold {
		return
	}
	var constValues []any
	var constKeys []string
	seen := map[string]bool{}
	for _, branchNode := range union {
		branch, isObj := branchNode.(map[string]any)
		if !isObj {
			return
		}
		if _, hasConst := branch["const"]; !hasConst {
			return
		}
		for k := range branch {
			if k != "const" && k != "description" && k != "title" {
				return
			}
		}
		key, ok := tryCanonicalSchemaConstKey(branch["const"])
		if !ok || seen[key] {
			return
		}
		seen[key] = true
		constKeys = append(constKeys, key)
		constValues = append(constValues, branch["const"])
	}
	if existingEnum, isArr := schema["enum"].([]any); isArr {
		if len(existingEnum) != len(constKeys) {
			return
		}
		existingSet := map[string]bool{}
		for _, item := range existingEnum {
			key, ok := tryCanonicalSchemaConstKey(item)
			if !ok || existingSet[key] {
				return
			}
			existingSet[key] = true
		}
		if len(existingSet) == len(seen) {
			delete(schema, unionName)
		}
		return
	}
	schema["enum"] = constValues
	delete(schema, unionName)
}

func tryCanonicalSchemaConstKey(val any) (string, bool) {
	if val == nil {
		return "null", true
	}
	switch t := val.(type) {
	case string:
		return "s:" + t, true
	case bool:
		if t {
			return "b:true", true
		}
		return "b:false", true
	case float64, int, int64:
		b, _ := json.Marshal(t)
		return "n:" + string(b), true
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return "", false
		}
		return "r:" + string(b), true
	}
}

// schemaMissesRequired 对齐 .NET SchemaMissesRequired：
// 有 properties 而 required 缺失或不全覆盖 → 上游 strict 模式不安全。
func schemaMissesRequired(node any) bool {
	switch t := node.(type) {
	case []any:
		for _, item := range t {
			if schemaMissesRequired(item) {
				return true
			}
		}
		return false
	case map[string]any:
		schema := t
		if properties, isObj := schema["properties"].(map[string]any); isObj && len(properties) > 0 {
			required, isArr := schema["required"].([]any)
			if !isArr {
				return true
			}
			requiredNames := map[string]bool{}
			for _, item := range required {
				if s, isStr := item.(string); isStr {
					requiredNames[s] = true
				}
			}
			for k := range properties {
				if !requiredNames[k] {
					return true
				}
			}
		}
		for _, keyword := range codexSchemaMapKeywords {
			if subMap, isObj := schema[keyword].(map[string]any); isObj {
				for _, v := range subMap {
					if schemaMissesRequired(v) {
						return true
					}
				}
			}
		}
		for _, keyword := range codexSchemaValueKeywords {
			if child, has := schema[keyword]; has && child != nil {
				if schemaMissesRequired(child) {
					return true
				}
			}
		}
	}
	return false
}

// ---- 文本提取（.NET Helpers.cs）----

// stripLeadingAnthropicBillingHeader 对齐 .NET StripLeadingAnthropicBillingHeader：
// Claude Code 动态插入的 billing header 首行会破坏上游 prompt cache 前缀复用。
func stripLeadingAnthropicBillingHeader(text string) string {
	const prefix = "x-anthropic-billing-header:"
	if text == "" || !strings.HasPrefix(text, prefix) {
		return text
	}
	lineEnd := strings.Index(text, "\n")
	if lineEnd < 0 && !strings.Contains(text, "\r") {
		return ""
	}
	restStart := 0
	if lineEnd >= 0 {
		restStart = lineEnd + 1
	} else {
		restStart = strings.Index(text, "\r") + 1
	}
	for restStart < len(text) && (text[restStart] == '\n' || text[restStart] == '\r') {
		restStart++
	}
	return text[restStart:]
}

// extractTextFromNode 对齐 .NET ExtractTextFromNode。
func extractTextFromNode(node any) string {
	if node == nil {
		return ""
	}
	switch t := node.(type) {
	case string:
		return t
	case map[string]any:
		for _, key := range []string{"text", "content", "thinking"} {
			if child, has := t[key]; has {
				text := extractTextFromNode(child)
				if strings.TrimSpace(text) != "" {
					return text
				}
			}
		}
		return ""
	default:
		b, err := json.Marshal(node)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

// extractSystemContent 对齐 .NET ExtractSystemContent：system 字段（字符串/块数组/对象）。
func extractSystemContent(systemNode any) string {
	switch t := systemNode.(type) {
	case string:
		return stripLeadingAnthropicBillingHeader(t)
	case []any:
		var parts []string
		for _, item := range t {
			text := extractTextFromNode(item)
			if strings.TrimSpace(text) == "" {
				continue
			}
			text = stripLeadingAnthropicBillingHeader(text)
			if strings.TrimSpace(text) == "" {
				continue
			}
			parts = append(parts, text)
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		return extractTextFromNode(t)
	default:
		b, err := json.Marshal(systemNode)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

// extractOpenAiContentAsString 对齐 .NET ExtractOpenAiContentAsString。
func extractOpenAiContentAsString(content any) string {
	if content == nil {
		return ""
	}
	switch t := content.(type) {
	case string:
		return t
	case []any:
		var parts []string
		for _, p := range t {
			po := mapOf(p)
			if po == nil {
				continue
			}
			if str(po["type"]) == "text" {
				if text, isStr := po["text"].(string); isStr {
					parts = append(parts, text)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		b, err := json.Marshal(content)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

// serializeAnthropicToolResultContent 对齐 .NET SerializeAnthropicToolResultContent。
func serializeAnthropicToolResultContent(content any) string {
	if content == nil {
		return ""
	}
	switch t := content.(type) {
	case string:
		return t
	case []any:
		var parts []string
		for _, block := range t {
			bo := mapOf(block)
			if bo == nil {
				b, _ := json.Marshal(block)
				parts = append(parts, string(b))
				continue
			}
			blockType := str(bo["type"])
			if strings.EqualFold(blockType, "text") {
				if text, isStr := bo["text"].(string); isStr {
					parts = append(parts, text)
				}
			} else if strings.EqualFold(blockType, "tool_reference") {
				toolName := orDef(str(bo["tool_name"]), str(bo["name"]))
				if strings.TrimSpace(toolName) == "" {
					b, _ := json.Marshal(bo)
					parts = append(parts, string(b))
				} else {
					parts = append(parts, "[tool_reference: "+toolName+"]")
				}
			} else {
				b, _ := json.Marshal(bo)
				parts = append(parts, string(b))
			}
		}
		return strings.Join(parts, "\n")
	default:
		b, err := json.Marshal(content)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

// buildResponsesToolResultOutput 对齐 .NET BuildResponsesToolResultOutput：
// 多模态结果保留 input_image/input_file 等部件，否则序列化为纯文本。
func buildResponsesToolResultOutput(content any, isError bool) any {
	if blocks, isArr := content.([]any); isArr {
		hasMultimodal := false
		for _, b := range blocks {
			bo := mapOf(b)
			if bo == nil {
				continue
			}
			bt := str(bo["type"])
			if strings.EqualFold(bt, "image") || strings.EqualFold(bt, "document") {
				hasMultimodal = true
				break
			}
		}
		if hasMultimodal {
			items := []any{}
			if isError {
				items = append(items, map[string]any{"type": "input_text", "text": "[Tool execution error]"})
			}
			for _, block := range blocks {
				bo := mapOf(block)
				if bo == nil {
					b, _ := json.Marshal(block)
					items = append(items, map[string]any{"type": "input_text", "text": string(b)})
					continue
				}
				blockType := str(bo["type"])
				if strings.EqualFold(blockType, "text") {
					if text, isStr := bo["text"].(string); isStr && text != "" {
						items = append(items, map[string]any{"type": "input_text", "text": text})
					}
				} else if strings.EqualFold(blockType, "tool_reference") {
					toolName := orDef(str(bo["tool_name"]), str(bo["name"]))
					if strings.TrimSpace(toolName) == "" {
						b, _ := json.Marshal(bo)
						items = append(items, map[string]any{"type": "input_text", "text": string(b)})
					} else {
						items = append(items, map[string]any{"type": "input_text", "text": "[tool_reference: " + toolName + "]"})
					}
				} else if strings.EqualFold(blockType, "image") {
					if src := mapOf(bo["source"]); src != nil {
						sourceType := str(src["type"])
						mediaType := orDef(str(src["media_type"]), "image/png")
						data := orDef(str(src["data"]), str(src["base64"]))
						var url string
						if strings.EqualFold(sourceType, "url") {
							url = str(src["url"])
						} else if strings.EqualFold(sourceType, "base64") && data != "" {
							url = "data:" + mediaType + ";base64," + data
						}
						if strings.TrimSpace(url) != "" {
							items = append(items, map[string]any{"type": "input_image", "image_url": url})
						} else {
							b, _ := json.Marshal(bo)
							items = append(items, map[string]any{"type": "input_text", "text": string(b)})
						}
					}
				} else if strings.EqualFold(blockType, "document") {
					if src := mapOf(bo["source"]); src != nil {
						docType := str(src["type"])
						docData := orDef(str(src["data"]), str(src["base64"]))
						if strings.EqualFold(docType, "base64") && docData != "" {
							mediaType := orDef(str(src["media_type"]), "application/pdf")
							items = append(items, map[string]any{"type": "input_file", "file_data": "data:" + mediaType + ";base64," + docData})
						} else if strings.EqualFold(docType, "url") && str(src["url"]) != "" {
							items = append(items, map[string]any{"type": "input_file", "file_url": str(src["url"])})
						} else {
							b, _ := json.Marshal(bo)
							items = append(items, map[string]any{"type": "input_text", "text": string(b)})
						}
					}
				} else {
					b, _ := json.Marshal(bo)
					items = append(items, map[string]any{"type": "input_text", "text": string(b)})
				}
			}
			if len(items) > 0 {
				return items
			}
		}
	}
	toolOutput := serializeAnthropicToolResultContent(content)
	if isError {
		toolOutput = "[Tool execution error]\n" + toolOutput
	}
	return toolOutput
}

// ---- effort 解析 ----

// resolveEffortFromAnthropicThinking 对齐 .NET ResolveEffortFromAnthropicThinking：
// output_config.effort 优先，thinking 对象兜底（budget 分档 + disabled/adaptive 特例）。
func resolveEffortFromAnthropicThinking(root map[string]any) string {
	if oc, isObj := root["output_config"].(map[string]any); isObj {
		if raw, isStr := oc["effort"].(string); isStr {
			normalized := strings.ToLower(strings.TrimSpace(raw))
			switch normalized {
			case "low", "medium", "high":
				return normalized
			case "max":
				return "xhigh" // OpenAI xhigh = 最大推理档
			}
			return ""
		}
	}
	thinking, isObj := root["thinking"].(map[string]any)
	if !isObj {
		return ""
	}
	typ := strings.ToLower(strings.TrimSpace(str(thinking["type"])))
	if typ == "disabled" {
		return ""
	}
	if typ == "adaptive" {
		return "xhigh"
	}
	budget := int64(num(thinking["budget_tokens"]))
	if budget > 0 {
		switch {
		case budget < 4000:
			return "low"
		case budget < 16000:
			return "medium"
		default:
			return "high"
		}
	}
	if typ == "enabled" {
		return "high" // enabled 但无 budget——保守取强推理
	}
	return ""
}

// extractEffortFromResponsesRequest 对齐 .NET ExtractEffortFromResponsesRequest：
// reasoning.effort 优先，output_config.effort 兜底。
func extractEffortFromResponsesRequest(root map[string]any) string {
	if reasoning, isObj := root["reasoning"].(map[string]any); isObj {
		if raw, isStr := reasoning["effort"].(string); isStr && strings.TrimSpace(raw) != "" {
			return strings.ToLower(strings.TrimSpace(raw))
		}
	}
	if oc, isObj := root["output_config"].(map[string]any); isObj {
		if raw, isStr := oc["effort"].(string); isStr && strings.TrimSpace(raw) != "" {
			return strings.ToLower(strings.TrimSpace(raw))
		}
	}
	return ""
}

// ---- 通用 ----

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

// numOr 对齐 .NET GetValue<int>() ?? fallback 语义（缺失取 fallback，存在但非数值取 0）。
func numOr(v any, fallback float64) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case nil:
		return fallback
	default:
		return 0
	}
}
