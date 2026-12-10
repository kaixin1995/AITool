package workbuddy

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	reSafeToolName      = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	reUnsafeToolChars   = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
	reSurrogateGuard    = regexp.MustCompile(`^\^\[\^\\u[dD]800-\\u[dD]FFF\]\*\$$`)
	validJSONSchemaType = map[string]bool{
		"string": true, "number": true, "integer": true, "boolean": true,
		"array": true, "object": true, "null": true,
	}
)

// fitToolsOn 对请求体内的 tools / functions / tool_choice / assistant tool_calls 执行 WorkBuddy 工具与 Schema 净化。
// 返回 (是否修改, safeName->origName 逆映射)。
func fitToolsOn(root map[string]any) (bool, map[string]string) {
	changed := false
	taken := map[string]bool{}
	fwd := map[string]string{} // orig -> safe
	rev := map[string]string{} // safe -> orig

	registerName := func(orig string) string {
		if orig == "" {
			return orig
		}
		if s, ok := fwd[orig]; ok {
			return s
		}
		safe := makeSafeToolName(orig, taken)
		taken[safe] = true
		if safe != orig {
			fwd[orig] = safe
			rev[safe] = orig
		}
		return safe
	}

	if tools, ok := root["tools"].([]any); ok {
		for _, item := range tools {
			t, ok := item.(map[string]any)
			if !ok {
				continue
			}
			fn, ok := t["function"].(map[string]any)
			if !ok {
				continue
			}
			if name, ok := fn["name"].(string); ok && name != "" {
				if safe := registerName(name); safe != name {
					fn["name"] = safe
					changed = true
				}
			}
			if params, ok := fn["parameters"].(map[string]any); ok {
				if fitToolParameters(params) {
					changed = true
				}
			}
		}
	}
	if funcs, ok := root["functions"].([]any); ok {
		for _, item := range funcs {
			fn, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if name, ok := fn["name"].(string); ok && name != "" {
				if safe := registerName(name); safe != name {
					fn["name"] = safe
					changed = true
				}
			}
			if params, ok := fn["parameters"].(map[string]any); ok {
				if fitToolParameters(params) {
					changed = true
				}
			}
		}
	}

	// 同步替换历史 assistant tool_calls、tool 名称与 tool_choice 中的被重命名工具名
	if len(fwd) > 0 {
		if msgs, ok := root["messages"].([]any); ok {
			for _, item := range msgs {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if tcs, ok := m["tool_calls"].([]any); ok {
					for _, tcRaw := range tcs {
						tc, ok := tcRaw.(map[string]any)
						if !ok {
							continue
						}
						if fn, ok := tc["function"].(map[string]any); ok {
							if n, ok := fn["name"].(string); ok {
								if safe, mapped := fwd[n]; mapped {
									fn["name"] = safe
									changed = true
								}
							}
						}
					}
				}
				if role, _ := m["role"].(string); role == "tool" {
					if n, ok := m["name"].(string); ok {
						if safe, mapped := fwd[n]; mapped {
							m["name"] = safe
							changed = true
						}
					}
				}
			}
		}
		switch tc := root["tool_choice"].(type) {
		case string:
			if safe, mapped := fwd[tc]; mapped {
				root["tool_choice"] = safe
				changed = true
			}
		case map[string]any:
			if fn, ok := tc["function"].(map[string]any); ok {
				if n, ok := fn["name"].(string); ok {
					if safe, mapped := fwd[n]; mapped {
						fn["name"] = safe
						changed = true
					}
				}
			}
			if n, ok := tc["name"].(string); ok {
				if safe, mapped := fwd[n]; mapped {
					tc["name"] = safe
					changed = true
				}
			}
		}
	}

	return changed, rev
}

func makeSafeToolName(name string, taken map[string]bool) string {
	if reSafeToolName.MatchString(name) && !taken[name] {
		return name
	}
	base := reUnsafeToolChars.ReplaceAllString(name, "_")
	base = strings.Trim(base, "_")
	if base == "" {
		base = "tool"
	}
	if !taken[base] {
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s_%d", base, i)
		if !taken[cand] {
			return cand
		}
	}
}

func fitToolParameters(params map[string]any) bool {
	changed := false
	if fitSchemaNode(params, 0) {
		changed = true
	}
	if fitShapeNode(params, 0) {
		changed = true
	}
	if typeUnionsNode(params, params, 0) {
		changed = true
	}
	if ensureObjectRoot(params) {
		changed = true
	}
	return changed
}

// fitSchemaNode 修复正则 \0 / 代理项校验模式 / 元组型 items:[...]（对齐 magpie-plugins fitSchema）。
func fitSchemaNode(s map[string]any, depth int) bool {
	if s == nil || depth > 32 {
		return false
	}
	changed := false
	if pat, ok := s["pattern"].(string); ok {
		if reSurrogateGuard.MatchString(pat) {
			delete(s, "pattern")
			changed = true
		} else if strings.Contains(pat, "\x00") || strings.Contains(pat, `\0`) {
			rep := strings.ReplaceAll(pat, "\x00", `\u0000`)
			rep = strings.ReplaceAll(rep, `\0`, `\u0000`)
			if rep != pat {
				s["pattern"] = rep
				changed = true
			}
		}
	}
	if items, ok := s["items"].([]any); ok {
		if len(items) == 1 {
			s["items"] = items[0]
		} else if len(items) > 1 {
			s["items"] = map[string]any{"anyOf": items}
		} else {
			s["items"] = map[string]any{}
		}
		delete(s, "additionalItems")
		changed = true
	}
	for _, k := range []string{"items", "additionalProperties", "not", "contains"} {
		if child, ok := s[k].(map[string]any); ok {
			if fitSchemaNode(child, depth+1) {
				changed = true
			}
		}
	}
	for _, k := range []string{"properties", "patternProperties", "$defs", "definitions"} {
		if m, ok := s[k].(map[string]any); ok {
			for _, v := range m {
				if child, ok := v.(map[string]any); ok {
					if fitSchemaNode(child, depth+1) {
						changed = true
					}
				}
			}
		}
	}
	for _, k := range []string{"anyOf", "oneOf", "allOf"} {
		if arr, ok := s[k].([]any); ok {
			for _, v := range arr {
				if child, ok := v.(map[string]any); ok {
					if fitSchemaNode(child, depth+1) {
						changed = true
					}
				}
			}
		}
	}
	return changed
}

// fitShapeNode 修复布尔子 schema、无效 type、非数组 required、无类型/空/多类型 enum（对齐 magpie-plugins fitShape）。
func fitShapeNode(s map[string]any, depth int) bool {
	if s == nil || depth > 32 {
		return false
	}
	changed := false

	// 规范 type 字段
	if tv, has := s["type"]; has {
		switch t := tv.(type) {
		case string:
			low := strings.ToLower(strings.TrimSpace(t))
			if validJSONSchemaType[low] {
				if low != t {
					s["type"] = low
					changed = true
				}
			} else {
				delete(s, "type")
				changed = true
			}
		case []any:
			var valid []string
			for _, elem := range t {
				if es, ok := elem.(string); ok {
					low := strings.ToLower(strings.TrimSpace(es))
					if validJSONSchemaType[low] {
						valid = append(valid, low)
					}
				}
			}
			if len(valid) == 0 {
				delete(s, "type")
				changed = true
			} else if len(valid) == 1 {
				s["type"] = valid[0]
				changed = true
			} else if len(valid) != len(t) {
				out := make([]any, len(valid))
				for i, v := range valid {
					out[i] = v
				}
				s["type"] = out
				changed = true
			}
		default:
			delete(s, "type")
			changed = true
		}
	}

	// 规范 required 字段
	if rv, has := s["required"]; has {
		switch r := rv.(type) {
		case []any:
			cleaned := make([]any, 0, len(r))
			dirty := false
			for _, elem := range r {
				if es, ok := elem.(string); ok && es != "" {
					cleaned = append(cleaned, es)
				} else {
					dirty = true
				}
			}
			if dirty {
				if len(cleaned) == 0 {
					delete(s, "required")
				} else {
					s["required"] = cleaned
				}
				changed = true
			}
		case string:
			if strings.TrimSpace(r) != "" {
				s["required"] = []any{r}
			} else {
				delete(s, "required")
			}
			changed = true
		default:
			delete(s, "required")
			changed = true
		}
	}

	// 规范 enum 字段（空 enum 删除，无 type 自动推断，混合类型拆 anyOf）
	if ev, has := s["enum"]; has {
		if fitEnumNode(s, ev) {
			changed = true
		}
	}

	// 布尔子 schema（additionalProperties 除外）转换为 {} / {"not":{}}
	for _, k := range []string{"items", "not", "contains"} {
		if b, isBool := s[k].(bool); isBool {
			if b {
				s[k] = map[string]any{}
			} else {
				s[k] = map[string]any{"not": map[string]any{}}
			}
			changed = true
		} else if child, ok := s[k].(map[string]any); ok {
			if fitShapeNode(child, depth+1) {
				changed = true
			}
		}
	}
	if child, ok := s["additionalProperties"].(map[string]any); ok {
		if fitShapeNode(child, depth+1) {
			changed = true
		}
	}
	for _, k := range []string{"properties", "patternProperties", "$defs", "definitions"} {
		if m, ok := s[k].(map[string]any); ok {
			for pk, pv := range m {
				if b, isBool := pv.(bool); isBool {
					if b {
						m[pk] = map[string]any{}
					} else {
						m[pk] = map[string]any{"not": map[string]any{}}
					}
					changed = true
				} else if child, ok := pv.(map[string]any); ok {
					if fitShapeNode(child, depth+1) {
						changed = true
					}
				}
			}
		}
	}
	for _, k := range []string{"anyOf", "oneOf", "allOf"} {
		if arr, ok := s[k].([]any); ok {
			for i, elem := range arr {
				if b, isBool := elem.(bool); isBool {
					if b {
						arr[i] = map[string]any{}
					} else {
						arr[i] = map[string]any{"not": map[string]any{}}
					}
					changed = true
				} else if child, ok := elem.(map[string]any); ok {
					if fitShapeNode(child, depth+1) {
						changed = true
					}
				}
			}
		}
	}

	return changed
}

func fitEnumNode(s map[string]any, ev any) bool {
	arr, ok := ev.([]any)
	if !ok || len(arr) == 0 {
		delete(s, "enum")
		return true
	}
	types := map[string][]any{}
	var order []string
	for _, v := range arr {
		t := jsonValueType(v)
		if _, exists := types[t]; !exists {
			order = append(order, t)
		}
		types[t] = append(types[t], v)
	}
	if len(order) == 1 {
		if _, hasType := s["type"]; !hasType {
			s["type"] = order[0]
			return true
		}
		return false
	}
	// 多类型 enum -> anyOf
	branches := make([]any, 0, len(order))
	for _, t := range order {
		if t == "null" {
			branches = append(branches, map[string]any{"type": "null"})
		} else {
			branches = append(branches, map[string]any{"type": t, "enum": types[t]})
		}
	}
	delete(s, "enum")
	delete(s, "type")
	s["anyOf"] = branches
	return true
}

func jsonValueType(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number:
		s := strings.TrimSpace(x.String())
		if !strings.ContainsAny(s, ".eE") {
			if _, err := strconv.ParseInt(s, 10, 64); err == nil {
				return "integer"
			}
		}
		return "number"
	case float64:
		if x == float64(int64(x)) {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return "string"
	}
}

// typeUnionsNode 对未声明 type 且全部为对象分支的 oneOf 补齐 "type":"object"。
func typeUnionsNode(s, root map[string]any, depth int) bool {
	if s == nil || depth > 32 {
		return false
	}
	changed := false
	if _, hasType := s["type"]; !hasType {
		if branches, ok := s["oneOf"].([]any); ok && len(branches) > 0 {
			allObj := true
			for _, b := range branches {
				bm, ok := b.(map[string]any)
				if !ok || !isObjectBranch(bm, root) {
					allObj = false
					break
				}
			}
			if allObj {
				s["type"] = "object"
				changed = true
			}
		}
	}
	for _, k := range []string{"items", "additionalProperties", "not", "contains"} {
		if child, ok := s[k].(map[string]any); ok {
			if typeUnionsNode(child, root, depth+1) {
				changed = true
			}
		}
	}
	for _, k := range []string{"properties", "patternProperties", "$defs", "definitions"} {
		if m, ok := s[k].(map[string]any); ok {
			for _, v := range m {
				if child, ok := v.(map[string]any); ok {
					if typeUnionsNode(child, root, depth+1) {
						changed = true
					}
				}
			}
		}
	}
	for _, k := range []string{"anyOf", "oneOf", "allOf"} {
		if arr, ok := s[k].([]any); ok {
			for _, v := range arr {
				if child, ok := v.(map[string]any); ok {
					if typeUnionsNode(child, root, depth+1) {
						changed = true
					}
				}
			}
		}
	}
	return changed
}

func isObjectBranch(b, root map[string]any) bool {
	if t, ok := b["type"].(string); ok {
		return t == "object"
	}
	if _, ok := b["properties"].(map[string]any); ok {
		return true
	}
	if ref, ok := b["$ref"].(string); ok && strings.HasPrefix(ref, "#/") {
		if target := resolveLocalRef(root, ref); target != nil {
			if t, ok := target["type"].(string); ok {
				return t == "object"
			}
			_, hasProps := target["properties"].(map[string]any)
			return hasProps
		}
	}
	return false
}

func resolveLocalRef(root map[string]any, ref string) map[string]any {
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	var cur any = root
	for _, part := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		cur = m[part]
	}
	m, _ := cur.(map[string]any)
	return m
}

// ensureObjectRoot 确保工具根 parameters 声明 type:"object"（缺失 properties 时补空 map）。
func ensureObjectRoot(params map[string]any) bool {
	changed := false
	if t, _ := params["type"].(string); t != "object" {
		params["type"] = "object"
		changed = true
	}
	if _, hasProps := params["properties"]; !hasProps {
		params["properties"] = map[string]any{}
		changed = true
	}
	return changed
}
