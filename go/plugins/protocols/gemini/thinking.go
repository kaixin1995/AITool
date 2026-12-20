package gemini

// Gemini thinkingConfig 归一与思考等级覆盖（对齐 .NET NormalizeGeminiThinking /
// ApplyGeminiThinkingEffort / GeminiUsesThinkingLevel）。

import (
	"encoding/json"
	"strings"
)

// geminiUsesThinkingLevel gemini-3/4 系列用 thinkingLevel 表达（2.5 用 thinkingBudget）。
func geminiUsesThinkingLevel(model string) bool {
	base := GetGeminiBaseModelName(model)
	return strings.HasPrefix(strings.ToLower(base), "gemini-3") ||
		strings.HasPrefix(strings.ToLower(base), "gemini-4")
}

// ApplyGeminiThinkingEffort 在内层请求上覆盖思考等级（用户受保护功能：强覆盖）。
func ApplyGeminiThinkingEffort(body []byte, effort, model string) ([]byte, error) {
	var inner map[string]any
	if jsonUnmarshalInto(body, &inner) != nil || inner == nil {
		return body, nil
	}
	normalized := strings.ToLower(strings.TrimSpace(effort))
	config, isObj := inner["generationConfig"].(map[string]any)
	if !isObj || config == nil {
		config = map[string]any{}
		inner["generationConfig"] = config
	}
	if err := applyGeminiThinkingEffortNode(inner, normalized, model); err != nil {
		return nil, err
	}
	return marshalOrdered(inner), nil
}

func applyGeminiThinkingEffortNode(inner map[string]any, normalized, model string) error {
	config := inner["generationConfig"].(map[string]any)
	if normalized == "" || normalized == "none" || normalized == "off" || normalized == "disabled" {
		config["thinkingConfig"] = map[string]any{
			"thinkingBudget":  0,
			"includeThoughts": false,
		}
		return nil
	}
	baseModel := GetGeminiBaseModelName(model)
	if geminiUsesThinkingLevel(baseModel) {
		var level any // nil = 不指定等级（pro 不支持 medium）
		switch normalized {
		case "low", "minimal":
			level = "low"
		case "medium":
			if strings.Contains(strings.ToLower(baseModel), "flash") {
				level = "medium"
			}
		default:
			level = "high"
		}
		thinking := map[string]any{"includeThoughts": level != nil}
		if level != nil {
			thinking["thinkingLevel"] = level
		}
		config["thinkingConfig"] = thinking
		return nil
	}
	var budget int
	switch normalized {
	case "minimal":
		if strings.Contains(strings.ToLower(baseModel), "flash") {
			budget = 0
		} else {
			budget = 128
		}
	case "low":
		budget = 1024
	case "medium":
		budget = 8192
	case "high":
		budget = 16000
	case "xhigh", "max", "ultra":
		if strings.Contains(strings.ToLower(baseModel), "flash") {
			budget = 24576
		} else {
			budget = 32768
		}
	default:
		budget = 16000
	}
	config["thinkingConfig"] = map[string]any{
		"thinkingBudget":  budget,
		"includeThoughts": budget > 0,
	}
	return nil
}

// normalizeGeminiThinking 思考配置归一：gemini-3 系列预算转等级；
// 思考模型确保 thinkingConfig 存在且 includeThoughts 有值（默认 true）。
func normalizeGeminiThinking(inner map[string]any, model string) {
	baseModel := GetGeminiBaseModelName(model)
	config, _ := inner["generationConfig"].(map[string]any)
	thinking, _ := config["thinkingConfig"].(map[string]any)

	if thinking != nil {
		if budgetNode, has := thinking["thinkingBudget"]; has {
			budget, isNum := toInt(budgetNode)
			if isNum {
				if geminiUsesThinkingLevel(baseModel) {
					// gemini-3：预算转等级（pro 不支持 medium，回落默认）。
					var level any
					switch {
					case budget <= 0:
						level = nil
					case budget < 8192:
						level = "low"
					case budget < 16000:
						if strings.Contains(strings.ToLower(baseModel), "flash") {
							level = "medium"
						} else {
							level = nil
						}
					default:
						level = "high"
					}
					delete(thinking, "thinkingBudget")
					if level != nil {
						thinking["thinkingLevel"] = level
					}
					thinking["includeThoughts"] = level != nil
				} else if _, has := thinking["includeThoughts"]; !has {
					thinking["includeThoughts"] = budget > 0
				}
				return
			}
		}
	}

	lower := strings.ToLower(baseModel)
	isThinkingModel := strings.Contains(lower, "think") || strings.Contains(lower, "pro")
	if !isThinkingModel {
		return
	}
	if config == nil {
		config = map[string]any{}
		inner["generationConfig"] = config
	}
	if thinking == nil {
		thinking = map[string]any{}
		config["thinkingConfig"] = thinking
	}
	if _, has := thinking["includeThoughts"]; !has {
		thinking["includeThoughts"] = true
	}
}

// toInt 数值提取（json.Number/int/float64/int64）。
func toInt(v any) (int, bool) {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return int(i), true
		}
		if f, err := t.Float64(); err == nil {
			return int(f), true
		}
	case float64:
		return int(t), true
	case int:
		return t, true
	case int64:
		return int(t), true
	}
	return 0, false
}
