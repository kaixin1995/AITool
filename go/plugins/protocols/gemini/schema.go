package gemini

// Gemini 工具参数 schema 清洗（对齐 .NET CleanJsonSchemaForGemini + ResolveSchemaRef）。
// 解析 $ref（递归，含 ~0/~1 转义）、拍平 allOf 可表示交集、移除不支持字段、
// type 数组取首个非 null、校验信息并入 description（对齐 gcli2api clean_json_schema）。

import (
	"encoding/json"
	"strings"
)

// geminiUnsupportedSchemaKeys Gemini 不支持的 JSON Schema 关键字。
var geminiUnsupportedSchemaKeys = []string{
	"$schema", "$id", "$ref", "ref", "$defs", "definitions", "title",
	"example", "examples", "readOnly", "writeOnly", "default",
	"exclusiveMaximum", "exclusiveMinimum", "oneOf", "anyOf",
	"const", "additionalItems", "contains", "patternProperties",
	"dependencies", "propertyNames", "if", "then", "else",
	"contentEncoding", "contentMediaType", "nullable", "additionalProperties",
}

// geminiValidationFields 并入 description 的校验字段。
var geminiValidationFields = []string{"minLength", "maxLength", "minimum", "maximum", "minItems", "maxItems"}

// schemaRefAnnotationKeys $ref 同级仅注解键安全（校验关键词必须拒绝）。
var schemaRefAnnotationKeys = []string{
	"$ref", "ref", "title", "description", "$comment", "default", "examples", "example", "$defs", "definitions",
}

func cleanJSONSchemaForGemini(node any) (map[string]any, error) {
	return cleanSchema(node, node, map[string]bool{}, 0)
}

func cleanSchema(node, root any, activeRefs map[string]bool, depth int) (map[string]any, error) {
	// .NET 深度 64 + 访问计数 10000 双守卫；Go 以深度 + 活跃引用集等价覆盖。
	if depth > 64 || len(activeRefs) > 64 {
		return nil, gemErr("Gemini schema exceeds safe expansion limits.")
	}
	result := map[string]any{}
	schema, isObj := node.(map[string]any)
	if !isObj {
		return result, nil
	}

	// $ref 解析：取被引用对象，保留本地 description/default 覆盖。
	effective := schema
	refName := ""
	if v, isStr := schema["$ref"].(string); isStr {
		refName = v
	} else if v, isStr := schema["ref"].(string); isStr {
		refName = v
	}
	if refName == "#" {
		return nil, gemErr("Gemini schema contains a recursive reference.")
	}
	if refName != "" && !strings.HasPrefix(refName, "#/") {
		return nil, gemErr("Gemini schema contains an unsupported reference.")
	}
	if strings.HasPrefix(refName, "#/") {
		// JSON Schema 允许 $ref 同级携带校验关键词；静默丢弃会放宽入参约束，仅注解可安全忽略。
		for key := range schema {
			allowed := false
			for _, a := range schemaRefAnnotationKeys {
				if key == a {
					allowed = true
					break
				}
			}
			if !allowed {
				return nil, gemErr("Gemini schema reference has additional constraints that cannot be converted safely.")
			}
		}
		if activeRefs[refName] {
			return nil, gemErr("Gemini schema contains a recursive reference.")
		}
		activeRefs[refName] = true
		resolved := resolveSchemaRef(root, refName)
		if resolved == nil {
			return nil, gemErr("Gemini schema contains an unresolved reference.")
		}
		// 引用链需在祖先仍活跃时继续遍历，否则互引用循环塌缩为空 schema。
		_, hasRef := resolved["$ref"]
		_, hasRef2 := resolved["ref"]
		if hasRef || hasRef2 {
			chained, err := cleanSchema(resolved, root, activeRefs, depth+1)
			delete(activeRefs, refName)
			return chained, err
		}
		effective = resolved
	}

	// allOf 仅拍平可表示的对象交集；任意合并会静默丢约束。
	if allOf, isArr := effective["allOf"].([]any); isArr {
		merged := map[string]any{}
		properties := map[string]any{}
		required := map[string]bool{}
		mergeObject := func(item map[string]any, outer bool) error {
			for key, value := range item {
				if key == "allOf" && outer {
					continue
				}
				if (key == "$defs" || key == "definitions") && outer {
					merged[key] = deepCopyAny(value)
					continue
				}
				if key == "type" && str(value) == "object" {
					merged["type"] = "object"
					continue
				}
				if key == "properties" {
					if props, propsObj := value.(map[string]any); propsObj {
						for name, schemaValue := range props {
							if _, dup := properties[name]; dup {
								return gemErr("Gemini allOf has overlapping properties.")
							}
							properties[name] = deepCopyAny(schemaValue)
						}
						continue
					}
				}
				if key == "required" {
					if req, reqArr := value.([]any); reqArr {
						for _, entry := range req {
							name, isStr := entry.(string)
							if !isStr || name == "" {
								return gemErr("Gemini allOf has an invalid required property.")
							}
							required[name] = true
						}
						continue
					}
				}
				if key == "description" || key == "title" || key == "$schema" || key == "$id" {
					if _, has := merged[key]; !has {
						merged[key] = deepCopyAny(value)
					}
					continue
				}
				return gemErr("Gemini allOf cannot be converted safely.")
			}
			return nil
		}
		for _, itemNode := range allOf {
			item, isBranch := itemNode.(map[string]any)
			if !isBranch {
				return nil, gemErr("Gemini allOf has an invalid branch.")
			}
			if err := mergeObject(item, false); err != nil {
				return nil, err
			}
		}
		if err := mergeObject(effective, true); err != nil {
			return nil, err
		}
		if len(properties) > 0 {
			merged["properties"] = properties
		}
		if len(required) > 0 {
			names := make([]any, 0, len(required))
			for name := range required {
				names = append(names, name)
			}
			merged["required"] = names
		}
		effective = merged
	}

	// 候选分支不能静默移除：会改变工具入参约束。
	if _, has := effective["oneOf"]; has {
		return nil, gemErr("Gemini schema alternatives cannot be converted safely.")
	}
	if _, has := effective["anyOf"]; has {
		return nil, gemErr("Gemini schema alternatives cannot be converted safely.")
	}

	// 校验字段收集，之后并入 description。
	validations := []string{}
	validationSet := map[string]bool{}
	for _, field := range geminiValidationFields {
		validationSet[field] = true
		if value, has := effective[field]; has && value != nil {
			b, _ := json.Marshal(value)
			validations = append(validations, field+": "+string(b))
		}
	}
	unsupportedSet := map[string]bool{}
	for _, k := range geminiUnsupportedSchemaKeys {
		unsupportedSet[k] = true
	}

	for key, value := range effective {
		if unsupportedSet[key] || validationSet[key] {
			continue
		}
		if key == "type" {
			if typeArray, isArr := value.([]any); isArr {
				nonNull := "string"
				for _, t := range typeArray {
					if s, isStr := t.(string); isStr && !strings.EqualFold(s, "null") {
						nonNull = s
						break
					}
				}
				result[key] = nonNull
				continue
			}
		}
		if key == "description" && len(validations) > 0 {
			// 防御：description 可能非字符串，守卫后回空串。
			description := ""
			if s, isStr := value.(string); isStr {
				description = s
			} else if value != nil {
				b, _ := json.Marshal(value)
				description = string(b)
			}
			result[key] = description + " (" + strings.Join(validations, ", ") + ")"
			continue
		}
		if childObject, isObj := value.(map[string]any); isObj {
			cleaned, err := cleanSchema(childObject, root, activeRefs, depth+1)
			if err != nil {
				return nil, err
			}
			result[key] = cleaned
		} else if childArray, isArr := value.([]any); isArr {
			cleaned := []any{}
			for _, itemNode := range childArray {
				if itemObject, isItemObj := itemNode.(map[string]any); isItemObj {
					c, err := cleanSchema(itemObject, root, activeRefs, depth+1)
					if err != nil {
						return nil, err
					}
					cleaned = append(cleaned, c)
				} else {
					cleaned = append(cleaned, deepCopyAny(itemNode))
				}
			}
			result[key] = cleaned
		} else {
			result[key] = deepCopyAny(value)
		}
	}

	if len(validations) > 0 {
		if _, has := result["description"]; !has {
			result["description"] = "Validation: " + strings.Join(validations, ", ")
		}
	}

	// 有 properties 但没有显式 type 时补 object。
	if _, hasProps := result["properties"]; hasProps {
		if _, hasType := result["type"]; !hasType {
			result["type"] = "object"
		}
	}

	// Gemini 无法表达 properties 之外的 required：拒绝而非静默弱化。
	if reqArr, isArr := result["required"].([]any); isArr {
		propObj, _ := result["properties"].(map[string]any)
		for i := len(reqArr) - 1; i >= 0; i-- {
			reqPropName := ""
			if s, isStr := reqArr[i].(string); isStr {
				reqPropName = s
			}
			if reqPropName == "" || propObj == nil {
				return nil, gemErr("Gemini schema requires an unspecified property.")
			}
			if _, has := propObj[reqPropName]; !has {
				return nil, gemErr("Gemini schema requires an unspecified property.")
			}
		}
		if len(reqArr) == 0 {
			delete(result, "required")
		}
	}

	if strings.HasPrefix(refName, "#/") {
		delete(activeRefs, refName)
	}
	return result, nil
}

// resolveSchemaRef 按 JSON Pointer（#/definitions/Foo）从根 schema 解析引用节点。
func resolveSchemaRef(root any, reference string) map[string]any {
	if len(reference) < 3 || reference[:2] != "#/" {
		return nil
	}
	var node any = root
	for _, raw := range strings.Split(reference[2:], "/") {
		segment := strings.ReplaceAll(raw, "~1", "/")
		segment = strings.ReplaceAll(segment, "~0", "~")
		current, isObj := node.(map[string]any)
		if !isObj {
			return nil
		}
		child, has := current[segment]
		if !has {
			return nil
		}
		node = child
	}
	result, isObj := node.(map[string]any)
	if !isObj {
		return nil
	}
	return result
}
