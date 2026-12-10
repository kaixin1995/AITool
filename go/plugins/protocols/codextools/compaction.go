package codextools

// 本地压缩套件（对齐 .NET ExpandLocalCompactions / PrepareCompactSummaryRequest /
// BuildLocalCompactResponse / CompactResponseAsSse / BuildCompactResponse）。
// aitool-compact-v1: 与 magpie1: 前缀的 base64 摘要容器。

import (
	crand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// CompactPrefix 本地压缩容器前缀。
const CompactPrefix = "aitool-compact-v1:"

// CompactTranscriptMaximum / CompactTranscriptPerItem 转录上限与逐项截断长度。
const (
	CompactTranscriptMaximum = 120000
	CompactTranscriptPerItem = 12000
	LocalCompactMaximum      = 80000
	LocalCompactPerItem      = 8000
)

// ExpandLocalCompactions 展开本地压缩项为可继续任务的上下文文本
// （aitool-compact-v1: 与 magpie1: 双前缀；其他前缀不动）。
func ExpandLocalCompactions(requestBody []byte) []byte {
	var root map[string]any
	if unmarshalJSON(requestBody, &root) != nil {
		return requestBody
	}
	input, isArr := root["input"].([]any)
	if !isArr {
		return requestBody
	}
	changed := false
	for i, itemNode := range input {
		item, isObj := itemNode.(map[string]any)
		if !isObj {
			continue
		}
		itemType := str(item["type"])
		if itemType != "compaction" && itemType != "compaction_summary" {
			continue
		}
		encrypted := str(item["encrypted_content"])
		prefix := ""
		if strings.HasPrefix(encrypted, CompactPrefix) {
			prefix = CompactPrefix
		} else if strings.HasPrefix(encrypted, "magpie1:") {
			prefix = "magpie1:"
		} else {
			continue
		}
		summary, err := base64.StdEncoding.DecodeString(encrypted[len(prefix):])
		if err != nil {
			continue
		}
		input[i] = map[string]any{
			"type": "message", "role": "user",
			"content": "Earlier conversation summary. Continue the task using this context:\n" + string(summary),
		}
		changed = true
	}
	if !changed {
		return requestBody
	}
	out, err := json.Marshal(root)
	if err != nil {
		return requestBody
	}
	return out
}

// ContainsOpaqueCompaction 请求是否携带未展开的不透明压缩项（重试不可复用）。
// 本地可展开容器（aitool-compact-v1: / magpie1:）不属于不透明压缩项，豁免判定。
func ContainsOpaqueCompaction(requestBody []byte) bool {
	var root map[string]any
	if unmarshalJSON(requestBody, &root) != nil {
		return false
	}
	input, isArr := root["input"].([]any)
	if !isArr {
		return false
	}
	for _, itemNode := range input {
		item, isObj := itemNode.(map[string]any)
		if !isObj {
			continue
		}
		itemType := str(item["type"])
		if itemType == "compaction" || itemType == "compaction_summary" {
			encrypted := str(item["encrypted_content"])
			if strings.HasPrefix(encrypted, CompactPrefix) || strings.HasPrefix(encrypted, "magpie1:") {
				continue
			}
			return true
		}
	}
	return false
}

// HasCompactionTrigger 请求是否携带 compaction_trigger 触发项。
func HasCompactionTrigger(requestBody []byte) bool {
	var root map[string]any
	if unmarshalJSON(requestBody, &root) != nil {
		return false
	}
	input, isArr := root["input"].([]any)
	if !isArr {
		return false
	}
	for _, itemNode := range input {
		item, isObj := itemNode.(map[string]any)
		if isObj && str(item["type"]) == "compaction_trigger" {
			return true
		}
	}
	return false
}

// PrepareCompactSummaryRequest 摘要请求准备：剥 tools/tool_choice、stream=false、
// 剔 compaction_trigger/additional_tools 项、追加摘要指令。
func PrepareCompactSummaryRequest(requestBody []byte) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(requestBody, &root) != nil || root == nil {
		return nil, fmt.Errorf("codextools: 摘要请求解析失败")
	}
	delete(root, "tools")
	delete(root, "tool_choice")
	root["stream"] = false
	if input, isArr := root["input"].([]any); isArr {
		filtered := make([]any, 0, len(input))
		for _, itemNode := range input {
			item, isObj := itemNode.(map[string]any)
			if isObj {
				itemType := str(item["type"])
				if itemType == "compaction_trigger" || itemType == "additional_tools" {
					continue
				}
			}
			filtered = append(filtered, itemNode)
		}
		root["input"] = filtered
	}
	const prompt = "Summarize the conversation for continuation. Preserve the user's goals, decisions, relevant files, changes, errors and remaining work. Do not call tools."
	instructions := ""
	if s, isStr := root["instructions"].(string); isStr {
		instructions = s
	}
	root["instructions"] = instructions + "\n" + prompt
	return json.Marshal(root)
}

// PreparePlainCompactSummaryRequest 纯文本转录摘要请求：input 折叠为单条 user 消息。
func PreparePlainCompactSummaryRequest(requestBody []byte) ([]byte, error) {
	prepared, err := PrepareCompactSummaryRequest(requestBody)
	if err != nil {
		return nil, err
	}
	var root map[string]any
	if unmarshalJSON(prepared, &root) != nil {
		return nil, fmt.Errorf("codextools: 摘要请求二次解析失败")
	}
	transcript := compactTranscript(root, CompactTranscriptMaximum, CompactTranscriptPerItem)
	delete(root, "previous_response_id")
	delete(root, "conversation")
	root["input"] = []any{map[string]any{
		"type": "message", "role": "user",
		"content": "Conversation to summarize:\n" + transcript,
	}}
	return json.Marshal(root)
}

// compactTranscript 转录抽取：剔除推理/压缩/附加工具项，逐类抽取文本并截断。
func compactTranscript(root map[string]any, maximum, perItem int) string {
	var parts []string
	switch input := root["input"].(type) {
	case string:
		parts = append(parts, input)
	case []any:
		for _, itemNode := range input {
			item, isObj := itemNode.(map[string]any)
			if !isObj {
				continue
			}
			itemType := orDefaultStr(str(item["type"]), "message")
			if itemType == "compaction_trigger" || itemType == "additional_tools" ||
				itemType == "reasoning" || itemType == "compaction" || itemType == "compaction_summary" {
				continue
			}
			var text string
			switch itemType {
			case "message":
				if content, isArr := item["content"].([]any); isArr {
					var lines []string
					for _, p := range content {
						po, isPartObj := p.(map[string]any)
						if !isPartObj {
							continue
						}
						pt := str(po["type"])
						if pt == "input_text" || pt == "output_text" || pt == "text" {
							lines = append(lines, str(po["text"]))
						}
					}
					text = strings.Join(lines, "\n")
				} else if content, has := item["content"]; has && content != nil {
					if s, isStr := content.(string); isStr {
						text = s
					} else {
						b, _ := json.Marshal(content)
						text = string(b)
					}
				}
			case "function_call", "custom_tool_call":
				arguments := ""
				if v, has := item["arguments"]; has && v != nil {
					if s, isStr := v.(string); isStr {
						arguments = s
					} else {
						b, _ := json.Marshal(v)
						arguments = string(b)
					}
				} else if v, has := item["input"]; has && v != nil {
					if s, isStr := v.(string); isStr {
						arguments = s
					} else {
						b, _ := json.Marshal(v)
						arguments = string(b)
					}
				}
				text = fmt.Sprintf("%s: %s", str(item["name"]), arguments)
			case "function_call_output", "custom_tool_call_output":
				if v, has := item["output"]; has && v != nil {
					if s, isStr := v.(string); isStr {
						text = s
					} else {
						b, _ := json.Marshal(v)
						text = string(b)
					}
				}
			case "tool_search_output":
				if v, has := item["tools"]; has && v != nil {
					b, _ := json.Marshal(v)
					text = string(b)
				}
			case "web_search_call":
				if v, has := item["action"]; has && v != nil {
					b, _ := json.Marshal(v)
					text = string(b)
				}
			}
			if strings.TrimSpace(text) != "" {
				role := orDefaultStr(str(item["role"]), itemType)
				parts = append(parts, fmt.Sprintf("[%s] %s", role, truncateText(text, perItem)))
			}
		}
	}
	result := strings.Join(parts, "\n")
	runes := []rune(result)
	if len(runes) <= maximum {
		return result
	}
	return "[Earlier conversation omitted]\n" + string(runes[len(runes)-maximum:])
}

func truncateText(text string, maxLen int) string {
	runes := []rune(text)
	if len(runes) <= maxLen {
		return text
	}
	return string(runes[:maxLen]) + "\n[truncated]"
}

// BuildLocalCompactResponse 本地兜底压缩响应：转录节选直接作为摘要（无模型参与）。
func BuildLocalCompactResponse(requestBody []byte) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(requestBody, &root) != nil || root == nil {
		return nil, fmt.Errorf("codextools: 本地压缩解析失败")
	}
	transcript := compactTranscript(root, LocalCompactMaximum, LocalCompactPerItem)
	if strings.TrimSpace(transcript) == "" {
		return nil, nil // .NET null 约定：无转录不产出
	}
	summary := "No model-generated summary was available. The following is an excerpt of the original conversation; earlier or long content may have been omitted.\n" + transcript
	response := map[string]any{
		"id": "resp_" + newRandHex(32), "object": "response", "status": "completed",
		"output": []any{map[string]any{
			"type": "message", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": summary}},
		}},
	}
	responseBody, _ := json.Marshal(response)
	return BuildCompactResponse(responseBody)
}

// CompactResponseAsSse 压缩响应包装为 SSE 事件序列（created/added/done/completed）。
func CompactResponseAsSse(responseBody []byte) ([]byte, error) {
	var response map[string]any
	if unmarshalJSON(responseBody, &response) != nil || response == nil {
		return nil, fmt.Errorf("codextools: SSE 包装解析失败")
	}
	output, _ := response["output"].([]any)
	var item any
	if len(output) > 0 {
		item = deepCopyAny(output[0])
	}
	created := map[string]any{
		"id": response["id"], "object": "response",
		"status": "in_progress", "output": []any{},
	}
	events := []map[string]any{
		{"type": "response.created", "response": created},
		{"type": "response.output_item.added", "output_index": 0, "item": deepCopyAny(item)},
		{"type": "response.output_item.done", "output_index": 0, "item": item},
		{"type": "response.completed", "response": response},
	}
	var sb strings.Builder
	for _, e := range events {
		eventType := str(e["type"])
		sb.WriteString("event: " + eventType + "\ndata: " + string(mustJSON(e)) + "\n\n")
	}
	return []byte(sb.String()), nil
}

// BuildCompactResponse 模型响应 → 压缩容器响应（output 折叠为 compaction 项）。
func BuildCompactResponse(responseBody []byte) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(responseBody, &root) != nil || root == nil {
		return nil, nil // .NET null 约定
	}
	if str(root["status"]) != "completed" {
		return nil, nil
	}
	output, isArr := root["output"].([]any)
	if !isArr {
		return nil, nil
	}
	var textParts []string
	for _, itemNode := range output {
		item, isObj := itemNode.(map[string]any)
		if !isObj || str(item["type"]) != "message" {
			continue
		}
		content, _ := item["content"].([]any)
		for _, partNode := range content {
			part, isPartObj := partNode.(map[string]any)
			if !isPartObj || str(part["type"]) != "output_text" {
				continue
			}
			if t := str(part["text"]); strings.TrimSpace(t) != "" {
				textParts = append(textParts, t)
			}
		}
	}
	text := strings.Join(textParts, "\n")
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	root["output"] = []any{map[string]any{
		"type": "compaction", "id": "cmp_" + newRandHex(32),
		"encrypted_content": CompactPrefix + base64.StdEncoding.EncodeToString([]byte(text)),
	}}
	return json.Marshal(root)
}

// ---- 小工具 ----

func orDefaultStr(v, d string) string {
	if strings.TrimSpace(v) == "" {
		return d
	}
	return v
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return b
}

func sprintf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

func newRandHex(n int) string {
	const hexd = "0123456789abcdef"
	b := make([]byte, (n+1)/2)
	_, _ = crand.Read(b)
	out := make([]byte, 0, n)
	for _, x := range b {
		out = append(out, hexd[x>>4], hexd[x&0x0f])
	}
	return string(out)[:n]
}
