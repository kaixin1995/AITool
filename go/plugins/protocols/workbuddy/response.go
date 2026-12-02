package workbuddy

import (
	"encoding/json"
	"strings"
)

const workBuddyFilterSays = "Sorry, I can't respond to this question."

// CleanResponseJSON 清理 WorkBuddy 非流式 JSON 响应：
//   - 还原被 fitTools 改名的工具调用名称
//   - 剥离 content_filter 固定拒绝文本
func CleanResponseJSON(body []byte, toolNameMap map[string]string) []byte {
	if len(body) == 0 {
		return body
	}
	var root map[string]any
	if json.Unmarshal(body, &root) != nil || root == nil {
		return body
	}
	if !cleanResponseObject(root, toolNameMap, false) {
		return body
	}
	out, err := marshalNoEscape(root)
	if err != nil {
		return body
	}
	return out
}

// CleanSSEPayload 清理单条 WorkBuddy SSE data JSON 载荷：
//   - 剔除空 delta.tool_calls: []（避免破坏 OpenAI 兼容客户端的 reasoning 连续块）
//   - 规整空字符串 finish_reason: "" 为 null（避免客户端误判流终止）
//   - 还原被 fitTools 改名的工具调用名称
//   - 剥离 content_filter 固定拒绝文本
//
// 返回 (清理后 payload, 是否保留该帧)。
func CleanSSEPayload(payload string, toolNameMap map[string]string) (string, bool) {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" || trimmed == "[DONE]" {
		return payload, true
	}
	// 快速路径：无工具逆映射且不含空 tool_calls / 空 finish_reason / 过滤拒绝词时零解析直通
	if len(toolNameMap) == 0 &&
		!strings.Contains(trimmed, `"tool_calls":[]`) &&
		!strings.Contains(trimmed, `"tool_calls": []`) &&
		!strings.Contains(trimmed, `"finish_reason":""`) &&
		!strings.Contains(trimmed, `"finish_reason": ""`) &&
		!strings.Contains(trimmed, workBuddyFilterSays) {
		return payload, true
	}
	var root map[string]any
	if json.Unmarshal([]byte(trimmed), &root) != nil || root == nil {
		return payload, true
	}
	if !cleanResponseObject(root, toolNameMap, true) {
		return payload, true
	}
	out, err := marshalNoEscape(root)
	if err != nil {
		return payload, true
	}
	return string(out), true
}

func cleanResponseObject(root map[string]any, toolNameMap map[string]string, isStream bool) bool {
	choices, ok := root["choices"].([]any)
	if !ok {
		return false
	}
	changed := false
	for _, item := range choices {
		c, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if fr, isStr := c["finish_reason"].(string); isStr && fr == "" {
			c["finish_reason"] = nil
			changed = true
		}
		fr, _ := c["finish_reason"].(string)

		if delta, ok := c["delta"].(map[string]any); ok {
			if cleanMessageOrDelta(delta, toolNameMap, fr, isStream) {
				changed = true
			}
		}
		if msg, ok := c["message"].(map[string]any); ok {
			if cleanMessageOrDelta(msg, toolNameMap, fr, false) {
				changed = true
			}
		}
	}
	return changed
}

func cleanMessageOrDelta(obj map[string]any, toolNameMap map[string]string, finishReason string, isDelta bool) bool {
	changed := false
	if tcRaw, has := obj["tool_calls"]; has {
		if arr, ok := tcRaw.([]any); ok {
			if len(arr) == 0 {
				if isDelta {
					delete(obj, "tool_calls")
					changed = true
				}
			} else if len(toolNameMap) > 0 {
				for _, t := range arr {
					tm, ok := t.(map[string]any)
					if !ok {
						continue
					}
					if fn, ok := tm["function"].(map[string]any); ok {
						if name, ok := fn["name"].(string); ok {
							if orig, exists := toolNameMap[name]; exists {
								fn["name"] = orig
								changed = true
							}
						}
					}
				}
			}
		}
	}
	if finishReason == "content_filter" {
		if content, ok := obj["content"].(string); ok && strings.TrimSpace(content) == workBuddyFilterSays {
			obj["content"] = ""
			changed = true
		}
	}
	return changed
}
