package virtualizer

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/kaixin1995/AITool/go/plugins/protocols/codextools"
)

const (
	maxSchemaDepth        = 48
	maxCondDescRunes      = 360
)

var validSchemaTypes = map[string]bool{
	"string": true, "number": true, "integer": true, "boolean": true,
	"array": true, "object": true, "null": true,
}

var dropSchemaKeywords = map[string]bool{
	"$schema":               true,
	"$id":                   true,
	"$comment":              true,
	"$defs":                 true,
	"definitions":           true,
	"$ref":                  true,
	"ref":                   true,
	"uniqueItems":           true,
	"unevaluatedProperties": true,
	"unevaluatedItems":      true,
	"propertyNames":         true,
	"dependentSchemas":      true,
	"dependencies":          true,
	"if":                    true,
	"then":                  true,
	"else":                  true,
	"additionalItems":       true,
}

var numericBoundKeywords = []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"}

// CompileSafeToolSchema 将任意工具参数 JSON Schema 安全降级编译为所有主流模型（Devin/Claude/OpenAI/Codex/Gemini）
// 100% 兼容的标准扁平 type:"object" 安全子集：
//   - 内联展开本地 $ref/$defs（带环保护）
//   - 剔除 $schema/$id/不兼容正则转义/越界 int64 数值边界等易触发 400 的元字段
//   - 展平顶层与嵌套对象分支的 oneOf/anyOf/allOf，并将分支特有必填约束保真下沉到 description
//   - 折叠标量联合与 T|null，确保根节点强制具备 type:"object" 与 properties:{}
func CompileSafeToolSchema(raw any) map[string]any {
	obj, ok := raw.(map[string]any)
	if !ok || obj == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	cloned := deepCopyAny(obj).(map[string]any)
	compiled := compileSchemaNode(cloned, cloned, map[string]bool{}, 0)
	if compiled == nil {
		compiled = map[string]any{}
	}
	// 工具根节点强制归正为 type:"object" + properties:{}
	compiled["type"] = "object"
	props, ok := compiled["properties"].(map[string]any)
	if !ok || props == nil {
		props = map[string]any{}
		compiled["properties"] = props
	}
	normalizeObjectRequired(compiled, props)
	return compiled
}

func compileSchemaNode(node any, root map[string]any, activeRefs map[string]bool, depth int) map[string]any {
	if depth > maxSchemaDepth {
		return map[string]any{"type": "object"}
	}
	switch v := node.(type) {
	case bool:
		return map[string]any{}
	case map[string]any:
		if v == nil {
			return map[string]any{}
		}
		return compileSchemaMap(v, root, activeRefs, depth)
	default:
		return map[string]any{}
	}
}

func compileSchemaMap(src map[string]any, root map[string]any, activeRefs map[string]bool, depth int) map[string]any {
	// 1. 本地 $ref / ref 展开
	refStr := ""
	if s, ok := src["$ref"].(string); ok && strings.TrimSpace(s) != "" {
		refStr = strings.TrimSpace(s)
	} else if s, ok := src["ref"].(string); ok && strings.TrimSpace(s) != "" {
		refStr = strings.TrimSpace(s)
	}
	if refStr != "" {
		localDesc, _ := src["description"].(string)
		if refStr == "#" || activeRefs[refStr] || !strings.HasPrefix(refStr, "#/") {
			out := map[string]any{"type": "object"}
			if localDesc != "" {
				out["description"] = localDesc
			} else {
				out["description"] = "(recursive object)"
			}
			return out
		}
		target := resolveJSONPointer(root, refStr)
		if target == nil {
			out := map[string]any{"type": "object"}
			if localDesc != "" {
				out["description"] = localDesc
			}
			return out
		}
		activeRefs[refStr] = true
		resolved := compileSchemaNode(deepCopyAny(target), root, activeRefs, depth+1)
		delete(activeRefs, refStr)
		// 保留调用处覆盖的 description 及同级非 $ref 约束
		if localDesc != "" {
			resolved["description"] = localDesc
		}
		return resolved
	}

	// 2. 先拷贝常规字段（跳过不支持元键和联合/子结构键，稍后递归处理）
	out := make(map[string]any, len(src))
	for k, val := range src {
		if dropSchemaKeywords[k] {
			continue
		}
		switch k {
		case "oneOf", "anyOf", "allOf", "properties", "items", "additionalProperties", "patternProperties", "prefixItems", "contains", "not":
			continue
		default:
			out[k] = val
		}
	}

	// 3. 规范 type 字段
	normalizeTypeField(out)

	// 4. 正则与 int64 数值边界净化
	if pat, ok := out["pattern"].(string); ok {
		if codextools.HasUnsupportedRegexEscape(pat) || strings.Contains(pat, "\x00") {
			delete(out, "pattern")
		}
	}
	for _, bk := range numericBoundKeywords {
		if bound, has := out[bk]; has && isNumericOutOfInt64(bound) {
			delete(out, bk)
		}
	}

	// 5. 递归处理 properties
	if rawProps, ok := src["properties"].(map[string]any); ok {
		cleanProps := make(map[string]any, len(rawProps))
		for pk, pv := range rawProps {
			cleanProps[pk] = compileSchemaNode(pv, root, activeRefs, depth+1)
		}
		out["properties"] = cleanProps
	}

	// 6. 处理 items（支持 Tuple 数组 items -> 单一安全 items）
	if rawItems, has := src["items"]; has && rawItems != nil {
		switch it := rawItems.(type) {
		case []any:
			if len(it) == 1 {
				out["items"] = compileSchemaNode(it[0], root, activeRefs, depth+1)
			} else if len(it) > 1 {
				compiledItems := make([]map[string]any, 0, len(it))
				for _, elem := range it {
					compiledItems = append(compiledItems, compileSchemaNode(elem, root, activeRefs, depth+1))
				}
				out["items"] = flattenUnionBranches(compiledItems, false)
			} else {
				out["items"] = map[string]any{"type": "string"}
			}
		case map[string]any:
			out["items"] = compileSchemaNode(it, root, activeRefs, depth+1)
		case bool:
			out["items"] = map[string]any{}
		}
	}

	// 7. 处理 additionalProperties（仅在为 object schema 时递归清洗；bool 原样保留）
	if ap, has := src["additionalProperties"]; has {
		switch apv := ap.(type) {
		case bool:
			out["additionalProperties"] = apv
		case map[string]any:
			out["additionalProperties"] = compileSchemaNode(apv, root, activeRefs, depth+1)
		}
	}

	// 8. 过滤非法 patternProperties 键
	if pp, ok := src["patternProperties"].(map[string]any); ok && len(pp) > 0 {
		cleanPP := make(map[string]any, len(pp))
		for pk, pv := range pp {
			if codextools.HasUnsupportedRegexEscape(pk) || strings.Contains(pk, "\x00") {
				continue
			}
			cleanPP[pk] = compileSchemaNode(pv, root, activeRefs, depth+1)
		}
		if len(cleanPP) > 0 {
			out["patternProperties"] = cleanPP
		}
	}

	// 9. 处理 allOf / oneOf / anyOf 展平
	if rawAllOf, ok := src["allOf"].([]any); ok && len(rawAllOf) > 0 {
		branches := compileBranchSlice(rawAllOf, root, activeRefs, depth+1)
		if len(branches) > 0 {
			merged := flattenUnionBranches(branches, true)
			out = mergeOuterWithFlattened(out, merged, true)
		}
	}
	for _, unionKey := range []string{"oneOf", "anyOf"} {
		if rawUnion, ok := src[unionKey].([]any); ok && len(rawUnion) > 0 {
			branches := compileBranchSlice(rawUnion, root, activeRefs, depth+1)
			if len(branches) > 0 {
				flattened := flattenUnionBranches(branches, false)
				out = mergeOuterWithFlattened(out, flattened, false)
			}
		}
	}

	// 10. 规范 const -> enum 兼容性（若单值 const 无 enum/type，补齐基础 type）
	if cv, hasConst := out["const"]; hasConst {
		if _, hasEnum := out["enum"]; !hasEnum {
			out["enum"] = []any{cv}
		}
		if _, hasType := out["type"]; !hasType {
			out["type"] = inferJSONScalarType(cv)
		}
		delete(out, "const")
	}

	// 11. 规范 enum 与 type 一致性
	normalizeEnumField(out)

	// 12. 规范 object 的 required（过滤非法项、确保均存在于 properties 中）
	if props, ok := out["properties"].(map[string]any); ok {
		if _, hasType := out["type"]; !hasType {
			out["type"] = "object"
		}
		normalizeObjectRequired(out, props)
	} else {
		// 非对象节点不应残留无效 required
		if reqRaw, has := out["required"]; has {
			if _, isArr := reqRaw.([]any); !isArr {
				delete(out, "required")
			}
		}
	}

	return out
}

func compileBranchSlice(raw []any, root map[string]any, activeRefs map[string]bool, depth int) []map[string]any {
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, compileSchemaNode(m, root, activeRefs, depth))
		}
	}
	return out
}

// flattenUnionBranches 将编译后的分支列表（allOf 或 oneOf/anyOf）展平为单一无联合关键字的安全 Schema。
func flattenUnionBranches(branches []map[string]any, isAllOf bool) map[string]any {
	if len(branches) == 0 {
		return map[string]any{}
	}
	if len(branches) == 1 {
		return deepCopyAny(branches[0]).(map[string]any)
	}

	// 情况 1：T | null 联合（过滤掉纯 null 分支）
	nonNull := make([]map[string]any, 0, len(branches))
	sawNull := false
	for _, b := range branches {
		if isPureNullBranch(b) {
			sawNull = true
			continue
		}
		nonNull = append(nonNull, b)
	}
	if len(nonNull) == 0 {
		return map[string]any{"type": "string"}
	}
	if len(nonNull) == 1 {
		res := deepCopyAny(nonNull[0]).(map[string]any)
		if sawNull {
			appendDescNote(res, "Nullable.")
		}
		return res
	}
	branches = nonNull

	// 情况 2：全部为对象分支（含 properties 或 type=="object"）
	allObj := true
	hasAnyProps := false
	for _, b := range branches {
		if isObjectLikeSchema(b) {
			if props, ok := b["properties"].(map[string]any); ok && len(props) > 0 {
				hasAnyProps = true
			}
			continue
		}
		allObj = false
		break
	}
	if allObj {
		res := mergeObjectBranches(branches, isAllOf, hasAnyProps)
		if sawNull {
			appendDescNote(res, "Nullable.")
		}
		return res
	}

	// 情况 3：纯枚举/常量标量联合或同类型标量联合
	if collapsed, ok := tryCollapseScalarBranches(branches); ok {
		if sawNull {
			appendDescNote(collapsed, "Nullable.")
		}
		return collapsed
	}

	// 情况 4：异构联合（如 string | number | object），降级为通用安全类型并保留允许类型说明
	typeNames := make([]string, 0, len(branches))
	seenTypes := map[string]bool{}
	primaryType := ""
	for _, b := range branches {
		t, _ := b["type"].(string)
		if t == "" {
			if _, hasProps := b["properties"].(map[string]any); hasProps {
				t = "object"
			} else if _, hasItems := b["items"]; hasItems {
				t = "array"
			} else {
				t = "string"
			}
		}
		if primaryType == "" {
			primaryType = t
		}
		if !seenTypes[t] {
			seenTypes[t] = true
			typeNames = append(typeNames, t)
		}
	}
	// string 最具普遍兼容性；若分支含 string 则优先用 string
	if seenTypes["string"] {
		primaryType = "string"
	}
	res := map[string]any{"type": primaryType}
	note := "Accepts types: " + strings.Join(typeNames, " | ") + "."
	if sawNull {
		note += " Nullable."
	}
	appendDescNote(res, note)
	return res
}

func mergeObjectBranches(branches []map[string]any, isAllOf, hasAnyProps bool) map[string]any {
	mergedProps := map[string]any{}
	reqSets := make([]map[string]bool, 0, len(branches))
	var descs []string
	seenDesc := map[string]bool{}

	for _, b := range branches {
		if d, ok := b["description"].(string); ok && strings.TrimSpace(d) != "" {
			td := strings.TrimSpace(d)
			if !seenDesc[td] {
				seenDesc[td] = true
				descs = append(descs, td)
			}
		}
		if props, ok := b["properties"].(map[string]any); ok {
			keys := sortedAnyMapKeys(props)
			for _, pk := range keys {
				pv := deepCopyAny(props[pk])
				if existing, exists := mergedProps[pk]; exists {
					mergedProps[pk] = mergePropertySchema(existing, pv)
				} else {
					mergedProps[pk] = pv
				}
			}
		}
		rset := map[string]bool{}
		for _, rk := range extractStringSlice(b["required"]) {
			rset[rk] = true
		}
		reqSets = append(reqSets, rset)
	}

	// 计算公共 required（allOf 取并集；oneOf/anyOf 取交集）
	commonReq := map[string]bool{}
	if isAllOf {
		for _, rs := range reqSets {
			for k := range rs {
				commonReq[k] = true
			}
		}
	} else if len(reqSets) > 0 {
		for k := range reqSets[0] {
			inAll := true
			for _, rs := range reqSets[1:] {
				if !rs[k] {
					inAll = false
					break
				}
			}
			if inAll {
				commonReq[k] = true
			}
		}
	}

	out := map[string]any{
		"type":       "object",
		"properties": mergedProps,
	}
	if len(commonReq) > 0 {
		reqList := make([]string, 0, len(commonReq))
		for k := range commonReq {
			if _, exists := mergedProps[k]; exists || !hasAnyProps {
				reqList = append(reqList, k)
			}
		}
		sort.Strings(reqList)
		if len(reqList) > 0 {
			anyList := make([]any, len(reqList))
			for i, k := range reqList {
				anyList[i] = k
			}
			out["required"] = anyList
		}
	}

	// 若存在分支专属必填字段（未进入公共交集），尝试通过判别键（如 kind）把条件必填说明下沉到 description
	if !isAllOf {
		if condNote := buildConditionalRequiredNote(branches, commonReq); condNote != "" {
			appendDescNote(out, condNote)
		}
	}
	if len(descs) > 0 {
		joined := strings.Join(descs, " / ")
		if existing, _ := out["description"].(string); existing != "" {
			out["description"] = joined + " " + existing
		} else {
			out["description"] = joined
		}
	}
	return out
}

// buildConditionalRequiredNote 识别判别字段（如 kind）并生成紧凑的分支条件必填提示。
func buildConditionalRequiredNote(branches []map[string]any, commonReq map[string]bool) string {
	discKey := detectDiscriminatorKey(branches)
	var clauses []string
	for idx, b := range branches {
		var extraReq []string
		for _, rk := range extractStringSlice(b["required"]) {
			if !commonReq[rk] {
				extraReq = append(extraReq, rk)
			}
		}
		if len(extraReq) == 0 {
			continue
		}
		sort.Strings(extraReq)
		label := fmt.Sprintf("variant#%d", idx+1)
		if discKey != "" {
			if val, ok := extractSingleEnumValue(b, discKey); ok {
				label = fmt.Sprintf("%s=%s", discKey, val)
			}
		}
		clauses = append(clauses, fmt.Sprintf("when %s -> required: [%s]", label, strings.Join(extraReq, ", ")))
	}
	if len(clauses) == 0 {
		return ""
	}
	note := "[Conditional required: " + strings.Join(clauses, "; ") + "]"
	return truncateRunesSafe(note, maxCondDescRunes)
}

func detectDiscriminatorKey(branches []map[string]any) string {
	if len(branches) < 2 {
		return ""
	}
	props0, ok := branches[0]["properties"].(map[string]any)
	if !ok {
		return ""
	}
	candidates := sortedAnyMapKeys(props0)
	// 优先检查常见判别字段名
	preferred := []string{"kind", "type", "action", "mode", "op"}
	ordered := make([]string, 0, len(candidates))
	seen := map[string]bool{}
	for _, p := range preferred {
		if _, has := props0[p]; has {
			ordered = append(ordered, p)
			seen[p] = true
		}
	}
	for _, c := range candidates {
		if !seen[c] {
			ordered = append(ordered, c)
		}
	}

	for _, key := range ordered {
		vals := map[string]bool{}
		allSingle := true
		for _, b := range branches {
			v, ok := extractSingleEnumValue(b, key)
			if !ok {
				allSingle = false
				break
			}
			vals[v] = true
		}
		if allSingle && len(vals) == len(branches) {
			return key
		}
	}
	return ""
}

func extractSingleEnumValue(branch map[string]any, propKey string) (string, bool) {
	props, ok := branch["properties"].(map[string]any)
	if !ok {
		return "", false
	}
	pm, ok := props[propKey].(map[string]any)
	if !ok {
		return "", false
	}
	if cv, has := pm["const"]; has {
		b, _ := json.Marshal(cv)
		return string(b), true
	}
	if ev, ok := pm["enum"].([]any); ok && len(ev) == 1 {
		b, _ := json.Marshal(ev[0])
		return string(b), true
	}
	return "", false
}

func mergePropertySchema(existingAny, incomingAny any) any {
	em, ok1 := existingAny.(map[string]any)
	im, ok2 := incomingAny.(map[string]any)
	if !ok1 || !ok2 {
		return existingAny
	}
	res := deepCopyAny(em).(map[string]any)
	et, _ := res["type"].(string)
	it, _ := im["type"].(string)

	// 合并同类型枚举值（例如各分支的 kind: enum:["chat"] 与 enum:["route"] -> ["chat", "route"]）
	eEnum, hasEEnum := res["enum"].([]any)
	iEnum, hasIEnum := im["enum"].([]any)
	if hasEEnum && hasIEnum {
		res["enum"] = mergeEnumValues(eEnum, iEnum)
	} else if hasEEnum && !hasIEnum {
		// 一侧有限定 enum，另一侧是开放值，保留无 enum 的宽泛表达避免阻断合法值
		delete(res, "enum")
	}

	// 同为 object 时递归合并 properties
	if et == "object" && it == "object" {
		ep, _ := res["properties"].(map[string]any)
		ip, _ := im["properties"].(map[string]any)
		if ep != nil || ip != nil {
			if ep == nil {
				ep = map[string]any{}
			}
			for _, pk := range sortedAnyMapKeys(ip) {
				if prev, exists := ep[pk]; exists {
					ep[pk] = mergePropertySchema(prev, deepCopyAny(ip[pk]))
				} else {
					ep[pk] = deepCopyAny(ip[pk])
				}
			}
			res["properties"] = ep
		}
	} else if et != "" && it != "" && et != it {
		// 类型冲突时采用宽容降级
		res["type"] = "string"
		delete(res, "enum")
		appendDescNote(res, fmt.Sprintf("Accepts %s or %s.", et, it))
	} else if et == "" && it != "" {
		res["type"] = it
	}

	// 合并 description（避免重复）
	if idesc, ok := im["description"].(string); ok && strings.TrimSpace(idesc) != "" {
		edesc, _ := res["description"].(string)
		if strings.TrimSpace(edesc) == "" {
			res["description"] = idesc
		} else if !strings.Contains(edesc, idesc) {
			appendDescNote(res, idesc)
		}
	}
	return res
}

func mergeOuterWithFlattened(outer, flat map[string]any, isAllOf bool) map[string]any {
	res := deepCopyAny(flat).(map[string]any)
	for k, v := range outer {
		switch k {
		case "properties":
			outerProps, _ := v.(map[string]any)
			resProps, _ := res["properties"].(map[string]any)
			if resProps == nil {
				resProps = map[string]any{}
			}
			for _, pk := range sortedAnyMapKeys(outerProps) {
				if prev, exists := resProps[pk]; exists {
					resProps[pk] = mergePropertySchema(deepCopyAny(outerProps[pk]), prev)
				} else {
					resProps[pk] = deepCopyAny(outerProps[pk])
				}
			}
			res["properties"] = resProps
		case "required":
			outerReq := extractStringSlice(v)
			resReq := extractStringSlice(res["required"])
			set := map[string]bool{}
			for _, r := range outerReq {
				set[r] = true
			}
			for _, r := range resReq {
				set[r] = true
			}
			merged := make([]string, 0, len(set))
			for r := range set {
				merged = append(merged, r)
			}
			sort.Strings(merged)
			anyList := make([]any, len(merged))
			for i, r := range merged {
				anyList[i] = r
			}
			res["required"] = anyList
		case "description":
			if od, ok := v.(string); ok && strings.TrimSpace(od) != "" {
				if fd, _ := res["description"].(string); strings.TrimSpace(fd) != "" && !strings.Contains(fd, od) {
					res["description"] = strings.TrimSpace(od) + " " + strings.TrimSpace(fd)
				} else {
					res["description"] = od
				}
			}
		default:
			if _, exists := res[k]; !exists || isAllOf {
				res[k] = deepCopyAny(v)
			}
		}
	}
	return res
}

func tryCollapseScalarBranches(branches []map[string]any) (map[string]any, bool) {
	commonType := ""
	var enumVals []any
	allHaveEnum := true
	for _, b := range branches {
		t, _ := b["type"].(string)
		if t == "object" || t == "array" || t == "" {
			if _, hasProps := b["properties"]; hasProps {
				return nil, false
			}
		}
		ev, hasEv := b["enum"].([]any)
		if !hasEv {
			allHaveEnum = false
		} else {
			enumVals = mergeEnumValues(enumVals, ev)
			if t == "" && len(ev) > 0 {
				t = inferJSONScalarType(ev[0])
			}
		}
		if t == "" {
			return nil, false
		}
		if commonType == "" {
			commonType = t
		} else if commonType != t {
			return nil, false
		}
	}
	out := map[string]any{"type": commonType}
	if allHaveEnum && len(enumVals) > 0 {
		out["enum"] = enumVals
	}
	return out, true
}

func mergeEnumValues(a, b []any) []any {
	out := make([]any, 0, len(a)+len(b))
	seen := map[string]bool{}
	add := func(list []any) {
		for _, item := range list {
			keyBytes, err := json.Marshal(item)
			if err != nil {
				continue
			}
			k := string(keyBytes)
			if !seen[k] {
				seen[k] = true
				out = append(out, item)
			}
		}
	}
	add(a)
	add(b)
	return out
}

func isPureNullBranch(b map[string]any) bool {
	if b == nil {
		return false
	}
	t, _ := b["type"].(string)
	return strings.EqualFold(t, "null")
}

func isObjectLikeSchema(b map[string]any) bool {
	if b == nil {
		return false
	}
	if t, ok := b["type"].(string); ok {
		return strings.EqualFold(t, "object")
	}
	if _, ok := b["properties"].(map[string]any); ok {
		return true
	}
	return false
}

func normalizeTypeField(s map[string]any) {
	tv, has := s["type"]
	if !has {
		return
	}
	switch t := tv.(type) {
	case string:
		low := strings.ToLower(strings.TrimSpace(t))
		if validSchemaTypes[low] {
			s["type"] = low
		} else {
			s["type"] = "string"
		}
	case []any:
		nonNull := ""
		sawNull := false
		for _, item := range t {
			if str, ok := item.(string); ok {
				low := strings.ToLower(strings.TrimSpace(str))
				if low == "null" {
					sawNull = true
					continue
				}
				if nonNull == "" && validSchemaTypes[low] {
					nonNull = low
				}
			}
		}
		if nonNull == "" {
			nonNull = "string"
		}
		s["type"] = nonNull
		if sawNull {
			appendDescNote(s, "Nullable.")
		}
	default:
		delete(s, "type")
	}
}

func normalizeEnumField(s map[string]any) {
	raw, has := s["enum"]
	if !has {
		return
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		delete(s, "enum")
		return
	}
	if _, hasType := s["type"]; !hasType {
		s["type"] = inferJSONScalarType(arr[0])
	}
}

func normalizeObjectRequired(obj map[string]any, props map[string]any) {
	raw, has := obj["required"]
	if !has {
		return
	}
	names := extractStringSlice(raw)
	if len(names) == 0 {
		delete(obj, "required")
		return
	}
	seen := map[string]bool{}
	valid := make([]string, 0, len(names))
	for _, n := range names {
		if n == "" || seen[n] {
			continue
		}
		if _, exists := props[n]; !exists {
			continue
		}
		seen[n] = true
		valid = append(valid, n)
	}
	if len(valid) == 0 {
		delete(obj, "required")
		return
	}
	out := make([]any, len(valid))
	for i, n := range valid {
		out[i] = n
	}
	obj["required"] = out
}

func resolveJSONPointer(root map[string]any, ref string) map[string]any {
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

func inferJSONScalarType(v any) string {
	switch t := v.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case int, int64:
		return "integer"
	case float64:
		if math.Trunc(t) == t {
			return "integer"
		}
		return "number"
	case json.Number:
		s := strings.TrimSpace(t.String())
		if !strings.ContainsAny(s, ".eE") {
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

func isNumericOutOfInt64(node any) bool {
	switch t := node.(type) {
	case string, nil:
		return false
	case int, int64:
		return false
	case float64:
		return math.IsInf(t, 0) || math.IsNaN(t) || t < float64(math.MinInt64) || t > float64(math.MaxInt64)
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
		return math.IsInf(f, 0) || math.IsNaN(f) || f < float64(math.MinInt64) || f > float64(math.MaxInt64)
	default:
		return false
	}
}

func extractStringSlice(raw any) []string {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func sortedAnyMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func appendDescNote(s map[string]any, note string) {
	note = strings.TrimSpace(note)
	if note == "" {
		return
	}
	if cur, ok := s["description"].(string); ok && strings.TrimSpace(cur) != "" {
		if strings.Contains(cur, note) {
			return
		}
		s["description"] = strings.TrimSpace(cur) + " " + note
		return
	}
	s["description"] = note
}

func truncateRunesSafe(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes-3]) + "..."
}

// isAnthropicCustomTool 判断 Anthropic tools[] 条目是否为自定义函数工具（严禁误改 Anthropic 服务端内置工具）。
func isAnthropicCustomTool(t map[string]any) bool {
	if t == nil {
		return false
	}
	if _, hasSchema := t["input_schema"]; hasSchema {
		return true
	}
	typ, _ := t["type"].(string)
	typ = strings.ToLower(strings.TrimSpace(typ))
	return typ == "" || typ == "custom"
}

// compileRequestToolSchemas 对三大入站协议请求体中的所有自定义函数工具参数执行安全展平编译。
func compileRequestToolSchemas(root map[string]any, clientProto string) bool {
	changed := false
	switch clientProto {
	case "Responses":
		if tools, ok := root["tools"].([]any); ok {
			for _, item := range tools {
				tm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				typ, _ := tm["type"].(string)
				if !strings.EqualFold(strings.TrimSpace(typ), "function") {
					continue
				}
				if rawParams, has := tm["parameters"]; has && rawParams != nil {
					before, _ := marshalNoEscape(rawParams)
					compiled := CompileSafeToolSchema(rawParams)
					after, _ := marshalNoEscape(compiled)
					if string(before) != string(after) {
						tm["parameters"] = compiled
						if strict, ok := tm["strict"].(bool); ok && strict {
							delete(tm, "strict")
						}
						changed = true
					}
				}
			}
		}
	case "Anthropic":
		if tools, ok := root["tools"].([]any); ok {
			for _, item := range tools {
				tm, ok := item.(map[string]any)
				if !ok || !isAnthropicCustomTool(tm) {
					continue
				}
				if rawSchema, has := tm["input_schema"]; has && rawSchema != nil {
					before, _ := marshalNoEscape(rawSchema)
					compiled := CompileSafeToolSchema(rawSchema)
					after, _ := marshalNoEscape(compiled)
					if string(before) != string(after) {
						tm["input_schema"] = compiled
						changed = true
					}
				}
			}
		}
	default: // OpenAI Chat
		if tools, ok := root["tools"].([]any); ok {
			for _, item := range tools {
				tm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				typ, _ := tm["type"].(string)
				if !strings.EqualFold(strings.TrimSpace(typ), "function") {
					continue
				}
				fn, ok := tm["function"].(map[string]any)
				if !ok {
					continue
				}
				if rawParams, has := fn["parameters"]; has && rawParams != nil {
					before, _ := marshalNoEscape(rawParams)
					compiled := CompileSafeToolSchema(rawParams)
					after, _ := marshalNoEscape(compiled)
					if string(before) != string(after) {
						fn["parameters"] = compiled
						if strict, ok := fn["strict"].(bool); ok && strict {
							delete(fn, "strict")
						}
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
				if rawParams, has := fn["parameters"]; has && rawParams != nil {
					before, _ := marshalNoEscape(rawParams)
					compiled := CompileSafeToolSchema(rawParams)
					after, _ := marshalNoEscape(compiled)
					if string(before) != string(after) {
						fn["parameters"] = compiled
						if strict, ok := fn["strict"].(bool); ok && strict {
							delete(fn, "strict")
						}
						changed = true
					}
				}
			}
		}
	}
	return changed
}
