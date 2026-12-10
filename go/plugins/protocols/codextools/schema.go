// Package codextools G4.6 Codex 工具规范化与本地压缩插件
// （对齐 .NET ProxyProtocolBridge.CodexTools.cs：additional_tools / 命名空间 /
// custom_tool_call / tool_search / Schema 清洗 / call_id·item_id 规范化 /
// 孤儿工具输出修复 / aitool-compact-v1:·magpie1: 本地压缩）。
package codextools

// Schema 清洗家族（自 a2r 迁入共享：CodexTools 归一与 A2R 桥接共用同一实现）。

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
)

func unmarshalJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON token")
		}
		return err
	}
	return nil
}

var (
	codexSchemaMapKeywords     = []string{"properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies"}
	codexSchemaValueKeywords   = []string{"items", "prefixItems", "contains", "additionalProperties", "propertyNames", "unevaluatedProperties", "unevaluatedItems", "additionalItems", "contentSchema", "anyOf", "oneOf", "allOf", "not", "if", "then", "else"}
	codexNumericBoundKeywords  = []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"}
	codexComplexUnionThreshold = 8
)

// SanitizeResponsesParametersSchema 对齐 .NET SanitizeResponsesParametersSchema。
func SanitizeResponsesParametersSchema(node any) map[string]any {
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

		if p, isStr := schema["pattern"].(string); isStr && HasUnsupportedRegexEscape(p) {
			delete(schema, "pattern")
		}

		for _, boundKey := range codexNumericBoundKeywords {
			if bound, has := schema[boundKey]; has && isNumericBoundOutOfInt64(bound) {
				delete(schema, boundKey)
			}
		}

		if patternProps, isObj := schema["patternProperties"].(map[string]any); isObj {
			for patternKey, sub := range patternProps {
				if HasUnsupportedRegexEscape(patternKey) {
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

// HasUnsupportedRegexEscape 对齐 .NET HasUnsupportedRegexEscape：
// \p{...} Unicode 属性类与 \0 八进制引用非 Go/JS 引擎通用，剔除。
func HasUnsupportedRegexEscape(pattern string) bool {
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

// isNumericBoundOutOfInt64 非字符串数值超出 int64 范围时剔除（Codex 上游拒绝越界边界）。
// 优先精确处理 json.Number，保留合法边界 9223372036854775807 不被 float64 舍入误删。
func isNumericBoundOutOfInt64(node any) bool {
	switch t := node.(type) {
	case string, nil:
		return false
	case int, int64:
		return false
	case json.Number:
		s := strings.TrimSpace(t.String())
		if s == "" {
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

// simplifyPureConstUnion ≥8 分支的纯 const 联合折叠为 enum（token 压缩）。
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
			allMatch := true
			for k := range existingSet {
				if !seen[k] {
					allMatch = false
					break
				}
			}
			if allMatch {
				delete(schema, unionName)
			}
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
	case float64, int, int64, json.Number:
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

// SchemaMissesRequired 有 properties 而 required 缺失或不覆盖 → strict 模式不安全。
func SchemaMissesRequired(node any) bool {
	switch t := node.(type) {
	case []any:
		for _, item := range t {
			if SchemaMissesRequired(item) {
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
					if SchemaMissesRequired(v) {
						return true
					}
				}
			}
		}
		for _, keyword := range codexSchemaValueKeywords {
			if child, has := schema[keyword]; has && child != nil {
				if SchemaMissesRequired(child) {
					return true
				}
			}
		}
	}
	return false
}

// ---- 共享小工具 ----

func str(v any) string { s, _ := v.(string); return s }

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
