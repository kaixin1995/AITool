package openaianthropic

// G4.2 OpenAI ↔ Anthropic 桥接器（对齐 .NET RequestConvert.cs / ResponseConvert.cs）。
// 请求双向 + 非流式响应双向。语义严格以黄金夹具 dotnet-proto-oa.json 为准。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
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

func intVal(v any) (int, bool) {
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

// Registry 返回桥接器注册表（供 PrepareRequestBody Converters 注入）。
func Registry() *core.ConverterRegistry {
	return &core.ConverterRegistry{
		OpenAIToAnthropic: OpenAIToAnthropic,
		AnthropicToOpenAI: AnthropicToOpenAI,
		AdaptResponse:     adaptResponseEntry,
	}
}

// adaptResponseEntry 响应适配。client=客户端协议（输出），upstream=上游协议（输入）。
func adaptResponseEntry(client, upstream string, body []byte, streaming bool, model string,
	in, cached, out int64, originalRequest []byte) ([]byte, error) {
	if strings.EqualFold(client, upstream) {
		return body, nil
	}
	// upstream=OpenAI 体 → client Anthropic 体
	if strings.EqualFold(upstream, "OpenAI") && strings.EqualFold(client, "Anthropic") {
		return BuildAnthropicResponseFromOpenAI(body, model, in, cached, out)
	}
	// upstream=Anthropic 体 → client OpenAI 体
	if strings.EqualFold(upstream, "Anthropic") && strings.EqualFold(client, "OpenAI") {
		return BuildOpenAIResponseFromAnthropic(body, model, in, cached, out)
	}
	return nil, fmt.Errorf("openaianthropic: 不支持的方向")
}

// ---- 工具 ----

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }
func arr(v any) []any          { a, _ := v.([]any); return a }
func str(v any) string         { s, _ := v.(string); return s }
func num(v any) float64 {
	switch t := v.(type) {
	case json.Number:
		f, _ := t.Float64()
		return f
	case float64:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	}
	return 0
}
func boolV(v any) bool { b, _ := v.(bool); return b }

// toJsonNET 对齐 .NET ToJsonString：转义非 ASCII 为 \uXXXX + HTML 字符。
func toJsonNET(root map[string]any, fallback []byte) []byte {
	out, err := json.Marshal(root)
	if err != nil {
		return fallback
	}
	return []byte(escapeNonASCII(string(out)))
}

func escapeNonASCII(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch c {
			case '<':
				sb.WriteString(`\u003c`)
			case '>':
				sb.WriteString(`\u003e`)
			case '&':
				sb.WriteString(`\u0026`)
			default:
				sb.WriteByte(c)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError {
			sb.WriteByte(c)
			i++
			continue
		}
		if r > 0xFFFF {
			r1, r2 := utf16.EncodeRune(r)
			sb.WriteString(fmt.Sprintf(`\u%04x\u%04x`, r1, r2))
		} else {
			sb.WriteString(fmt.Sprintf(`\u%04x`, r))
		}
		i += size
	}
	return sb.String()
}

func copyIfPresent(src, dst map[string]any, key string) {
	if v, ok := src[key]; ok {
		dst[key] = v
	}
}

// addAccumulatorMsg 消息累积收缩（单 text 块 → 纯字符串；同 role 连续合并时原地更新消息 content 切片）。
func addAccumulatorMsg(messages *[]any, role string, blocks []any, lastRole *string, lastBlocks **[]any) {
	if *lastRole == role && *lastBlocks != nil && len(*messages) > 0 {
		merged := append(**lastBlocks, blocks...)
		**lastBlocks = merged
		if prevMsg := obj((*messages)[len(*messages)-1]); prevMsg != nil {
			prevMsg["content"] = merged
		}
		return
	}
	msg := map[string]any{"role": role}
	if len(blocks) == 1 {
		if bi := obj(blocks[0]); bi != nil && bi["type"] == "text" {
			msg["content"] = bi["text"]
			*messages = append(*messages, msg)
			b := append([]any(nil), blocks...)
			*lastRole = role
			*lastBlocks = &b
			return
		}
	}
	b := append([]any(nil), blocks...)
	msg["content"] = b
	*messages = append(*messages, msg)
	*lastRole = role
	*lastBlocks = &b
}

func closeAccumulator(lastRole *string, lastBlocks **[]any) {
	*lastRole = ""
	*lastBlocks = nil
}

// OpenAIToAnthropic 对齐 .NET BuildAnthropicRequestFromOpenAi。
func OpenAIToAnthropic(body []byte, model string, streaming bool, keepReasoning bool) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil {
		return body, nil
	}
	if rf, ok := root["response_format"].(map[string]any); ok {
		if t, _ := rf["type"].(string); t != "" && !strings.EqualFold(t, "text") {
			return nil, fmt.Errorf("Structured output cannot be safely converted to Anthropic.")
		}
	}
	claudeMessages := []any{}
	systemParts := []string{}
	lastRole := ""
	var lastBlocks *[]any

	for _, sm := range arr(root["messages"]) {
		msg := obj(sm)
		if msg == nil {
			continue
		}
		role := orDefault(str(msg["role"]), "user")
		content := msg["content"]

		if strings.EqualFold(role, "system") || strings.EqualFold(role, "developer") {
			if blocks := arr(content); blocks != nil {
				for _, b := range blocks {
					bi := obj(b)
					if bi == nil || bi["type"] != "text" {
						if len(blocks) > 0 {
							return nil, fmt.Errorf("Non-text Chat instructions cannot be converted to Anthropic safely.")
						}
					}
				}
			}
			sysText := extractOpenAIContentAsString(content)
			if strings.TrimSpace(sysText) != "" {
				systemParts = append(systemParts, sysText)
			}
			closeAccumulator(&lastRole, &lastBlocks)
			continue
		}

		if strings.EqualFold(role, "tool") {
			toolCallID := str(msg["tool_call_id"])
			toolContent := serializeOpenAIToolContent(content)
			block := map[string]any{
				"type": "tool_result", "tool_use_id": toolCallID, "content": toolContent,
			}
			addAccumulatorMsg(&claudeMessages, "user", []any{block}, &lastRole, &lastBlocks)
			continue
		}

		if strings.EqualFold(role, "assistant") {
			var blocks []any
			if keepReasoning {
				if reasoning := extractOpenAIReasoning(msg); reasoning != "" {
					blocks = append(blocks, map[string]any{"type": "thinking", "thinking": reasoning})
				}
			}
			textContent, imageBlocks := parseOpenAIContentToClaudeBlocks(content)
			if textContent != nil && *textContent != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": *textContent})
			}
			for _, img := range imageBlocks {
				blocks = append(blocks, img)
			}
			for _, tc := range arr(msg["tool_calls"]) {
				tcObj := obj(tc)
				if tcObj == nil {
					continue
				}
				tcID := str(tcObj["id"])
				if tcID == "" {
					tcID = "toolu_" + randHex12()
				}
				fn := obj(tcObj["function"])
				argsStr := str(fn["arguments"])
				if strings.TrimSpace(argsStr) == "" {
					argsStr = "{}"
				}
				var tcInput map[string]any
				if unmarshalJSON([]byte(argsStr), &tcInput) != nil || tcInput == nil {
					tcInput = map[string]any{}
				}
				blocks = append(blocks, map[string]any{
					"type": "tool_use", "id": tcID, "name": str(fn["name"]), "input": tcInput,
				})
			}
			if len(blocks) == 0 {
				blocks = append(blocks, map[string]any{"type": "text", "text": "..."})
			}
			addAccumulatorMsg(&claudeMessages, "assistant", blocks, &lastRole, &lastBlocks)
			continue
		}

		var blocks []any
		userText, userImages := parseOpenAIContentToClaudeBlocks(content)
		if userText != nil && *userText != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": *userText})
		}
		for _, img := range userImages {
			blocks = append(blocks, img)
		}
		if len(blocks) == 0 {
			blocks = append(blocks, map[string]any{"type": "text", "text": "..."})
		}
		addAccumulatorMsg(&claudeMessages, "user", blocks, &lastRole, &lastBlocks)
	}
	closeAccumulator(&lastRole, &lastBlocks)

	if len(claudeMessages) > 0 {
		first := obj(claudeMessages[0])
		if first == nil || !strings.EqualFold(str(first["role"]), "user") {
			placeholder := map[string]any{
				"role": "user", "content": []any{map[string]any{"type": "text", "text": "..."}},
			}
			claudeMessages = append([]any{placeholder}, claudeMessages...)
		}
	}

	payload := map[string]any{"model": model, "messages": claudeMessages, "stream": streaming}
	maxCompletion := num(root["max_completion_tokens"])
	maxTokens := num(root["max_tokens"])
	effective := maxCompletion
	if effective <= 0 {
		effective = maxTokens
	}
	if effective > 0 {
		payload["max_tokens"] = effective
	} else {
		payload["max_tokens"] = 8192
	}
	if len(systemParts) == 1 {
		payload["system"] = systemParts[0]
	} else if len(systemParts) > 1 {
		blocks := []any{}
		for _, p := range systemParts {
			blocks = append(blocks, map[string]any{"type": "text", "text": p})
		}
		payload["system"] = blocks
	}
	copyIfPresent(root, payload, "temperature")
	copyIfPresent(root, payload, "top_p")
	copyIfPresent(root, payload, "metadata")
	convertOpenAIToolsToAnthropic(root, payload)
	convertOpenAIWebSearchToAnthropic(root, payload)
	convertOpenAIToolChoiceToAnthropic(root, payload)
	if stop, has := root["stop"]; has {
		switch st := stop.(type) {
		case string:
			payload["stop_sequences"] = []any{st}
		case []any:
			payload["stop_sequences"] = st
		default:
			return nil, fmt.Errorf("Chat stop must be a string or an array.")
		}
	}
	rawEffort := strings.TrimSpace(str(root["reasoning_effort"]))
	if rawEffort == "" {
		if rm := obj(root["reasoning"]); rm != nil {
			rawEffort = strings.TrimSpace(str(rm["effort"]))
		}
	}
	if rawEffort != "" {
		e := strings.ToLower(rawEffort)
		if e != "" && e != "none" && e != "off" && e != "disabled" {
			budget := 4096
			switch e {
			case "minimal", "low":
				budget = 1280
			case "medium":
				budget = 2048
			case "xhigh":
				budget = 8192
			case "max", "ultra":
				budget = 16384
			}
			limit := num(payload["max_tokens"])
			if uint64(limit) <= 1024 {
				return nil, fmt.Errorf("Anthropic thinking requires max_tokens greater than 1024.")
			}
			b := float64(budget)
			if b > limit-1 {
				b = limit - 1
			}
			payload["thinking"] = map[string]any{"type": "enabled", "budget_tokens": b}
			delete(payload, "temperature")
			delete(payload, "top_p")
		}
	}
	return toJsonNET(payload, body), nil
}

func convertOpenAIToolsToAnthropic(root, payload map[string]any) {
	tools := arr(root["tools"])
	if tools == nil {
		return
	}
	claudeTools := []any{}
	for _, tool := range tools {
		toolObj := obj(tool)
		if toolObj == nil || toolObj["type"] != "function" {
			continue
		}
		fn := obj(toolObj["function"])
		if fn == nil {
			continue
		}
		name := str(fn["name"])
		if strings.TrimSpace(name) == "" {
			continue
		}
		entry := map[string]any{"name": name}
		if desc, ok := fn["description"]; ok {
			entry["description"] = desc
		}
		if params, ok := fn["parameters"]; ok {
			entry["input_schema"] = params
		} else {
			entry["input_schema"] = map[string]any{"type": "object"}
		}
		claudeTools = append(claudeTools, entry)
	}
	if len(claudeTools) > 0 {
		payload["tools"] = claudeTools
	}
}

// convertOpenAIToolChoiceToAnthropic 对齐 .NET：字符串→{"type":"auto"/"any"/"none"}，
// 对象 function→{"type":"tool","name":...}；并把顶层 parallel_tool_calls 映射为 disable_parallel_tool_use。
func convertOpenAIToolChoiceToAnthropic(root, payload map[string]any) {
	tc, hasTC := root["tool_choice"]
	ptc, hasPTC := root["parallel_tool_calls"].(bool)
	if len(arr(payload["tools"])) == 0 {
		if (hasTC && tc != nil) || hasPTC {
			slog.Default().Debug("openaianthropic suppressed tool_choice without tools",
				"direction", "openai_to_anthropic",
				"had_tool_choice", hasTC && tc != nil,
				"had_parallel_tool_calls", hasPTC,
			)
		}
		return
	}
	if !hasTC || tc == nil {
		if hasPTC && !ptc {
			payload["tool_choice"] = map[string]any{
				"type":                      "auto",
				"disable_parallel_tool_use": true,
			}
		}
		return
	}
	var out map[string]any
	switch v := tc.(type) {
	case string:
		out = map[string]any{"type": choiceO2A(v)}
	case map[string]any:
		t, _ := v["type"].(string)
		if strings.EqualFold(strings.TrimSpace(t), "function") {
			var choiceName string
			if fn := obj(v["function"]); fn != nil {
				choiceName = str(fn["name"])
			}
			if strings.TrimSpace(choiceName) != "" {
				out = map[string]any{"type": "tool", "name": choiceName}
			} else {
				out = map[string]any{"type": "auto"}
				slog.Default().Debug("openaianthropic downgraded tool_choice with empty name",
					"direction", "openai_to_anthropic",
					"fallback_tool_choice", "auto",
				)
			}
		}
		if out == nil {
			out = map[string]any{"type": choiceO2A(t)}
		}
		if dptu, has := v["disable_parallel_tool_use"].(bool); has && out["type"] != "none" {
			out["disable_parallel_tool_use"] = dptu
		}
	}
	if out == nil {
		return
	}
	if hasPTC {
		if out["type"] != "none" {
			out["disable_parallel_tool_use"] = !ptc
		}
	}
	payload["tool_choice"] = out
}

func choiceO2A(s string) string {
	switch s {
	case "auto":
		return "auto"
	case "required":
		return "any"
	case "none":
		return "none"
	default:
		return "auto"
	}
}

func convertOpenAIWebSearchToAnthropic(root, payload map[string]any) {
	wsRaw, has := root["web_search_options"]
	if !has || wsRaw == nil {
		return
	}
	tool := map[string]any{
		"type": "web_search_20250305",
		"name": "web_search",
	}
	if ws := obj(wsRaw); ws != nil {
		switch strings.ToLower(strings.TrimSpace(str(ws["search_context_size"]))) {
		case "low":
			tool["max_uses"] = 3
		case "medium":
			tool["max_uses"] = 5
		case "high":
			tool["max_uses"] = 10
		}
		if ul := obj(ws["user_location"]); ul != nil {
			loc := ul
			if approx := obj(ul["approximate"]); approx != nil {
				loc = approx
			}
			mapped := map[string]any{"type": "approximate"}
			hasLoc := false
			for _, k := range []string{"city", "region", "country", "timezone"} {
				if v := strings.TrimSpace(str(loc[k])); v != "" {
					mapped[k] = v
					hasLoc = true
				}
			}
			if hasLoc {
				tool["user_location"] = mapped
			}
		}
	}
	payload["tools"] = append(arr(payload["tools"]), tool)
	slog.Default().Debug("openaianthropic mapped web_search_options to anthropic tool",
		"direction", "openai_to_anthropic",
		"target_type", "web_search_20250305",
	)
}

// AnthropicToOpenAI 对齐 .NET BuildOpenAiRequestFromAnthropic。
func AnthropicToOpenAI(body []byte, model string, streaming bool, keepReasoning bool) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil {
		return body, nil
	}
	messages := []any{}
	var systemMessage map[string]any
	if systemNode, has := root["system"]; has {
		sysText := extractSystemContent(systemNode)
		if strings.TrimSpace(sysText) != "" {
			systemMessage = map[string]any{"role": "system", "content": sysText}
			messages = append(messages, systemMessage)
		}
	}
	for _, sm := range arr(root["messages"]) {
		msg := obj(sm)
		if msg == nil {
			continue
		}
		role := orDefault(str(msg["role"]), "user")
		content := msg["content"]

		if strings.EqualFold(role, "assistant") {
			out := map[string]any{"role": "assistant"}
			textContent, toolUses, images, reasoning := parseAnthropicContentBlocks(content)
			if keepReasoning && reasoning != nil && strings.TrimSpace(*reasoning) != "" {
				out["reasoning_content"] = *reasoning
			}
			if textContent != nil {
				out["content"] = *textContent
			}
			if len(images) > 0 {
				media := []any{}
				if textContent != nil {
					media = append(media, map[string]any{"type": "text", "text": *textContent})
				}
				media = append(media, images...)
				out["content"] = media
			}
			if len(toolUses) > 0 {
				calls := []any{}
				calls = append(calls, toolUses...)
				out["tool_calls"] = calls
				if _, has := out["content"]; !has {
					out["content"] = nil
				}
			}
			messages = append(messages, out)
			continue
		}
		if strings.EqualFold(role, "user") {
			userText, _, toolResults, userImages := parseAnthropicUserContent(content)
			for _, tr := range toolResults {
				messages = append(messages, tr)
			}
			if userText != nil || len(userImages) > 0 {
				userMsg := map[string]any{"role": "user"}
				if len(userImages) > 0 {
					parts := []any{}
					if userText != nil {
						parts = append(parts, map[string]any{"type": "text", "text": *userText})
					}
					parts = append(parts, userImages...)
					userMsg["content"] = parts
				} else {
					t := "..."
					if userText != nil {
						t = *userText
					}
					userMsg["content"] = t
				}
				messages = append(messages, userMsg)
			}
			continue
		}
		if strings.EqualFold(role, "system") {
			extra := extractOpenAIContentAsString(content)
			if strings.TrimSpace(extra) != "" {
				if systemMessage == nil {
					systemMessage = map[string]any{"role": "system", "content": extra}
					messages = append([]any{systemMessage}, messages...)
				} else {
					existing := str(systemMessage["content"])
					systemMessage["content"] = existing + "\n\n" + extra
				}
			}
			continue
		}
		copyMsg := map[string]any{"role": role}
		if content != nil {
			copyMsg["content"] = content
		}
		messages = append(messages, copyMsg)
	}

	payload := map[string]any{"model": model, "messages": messages, "stream": streaming}
	if streaming {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	maxTokens := num(root["max_tokens"])
	if maxTokens > 0 {
		payload["max_tokens"] = maxTokens
	}
	copyIfPresent(root, payload, "temperature")
	copyIfPresent(root, payload, "top_p")
	toolRes := convertAnthropicToolsToOpenAI(root, payload)
	if err := convertAnthropicToolChoiceToOpenAI(root, payload, toolRes); err != nil {
		return nil, err
	}
	if ss, has := root["stop_sequences"]; has {
		payload["stop"] = ss
	}
	if effort := resolveEffortFromAnthropicThinking(root); effort != "" {
		payload["reasoning_effort"] = effort
	}
	return toJsonNET(payload, body), nil
}

type anthropicToOpenAIToolResult struct {
	hasSourceTools bool
	keptNames      map[string]bool
	filteredNames  map[string]bool
}

func isAnthropicCustomFunctionToolType(typ string) bool {
	lt := strings.ToLower(strings.TrimSpace(typ))
	return lt == "" || lt == "custom" || lt == "function"
}

func convertAnthropicToolsToOpenAI(root, payload map[string]any) anthropicToOpenAIToolResult {
	_, hasSourceTools := root["tools"]
	res := anthropicToOpenAIToolResult{
		hasSourceTools: hasSourceTools,
		keptNames:      map[string]bool{},
		filteredNames:  map[string]bool{},
	}
	tools := arr(root["tools"])
	if tools == nil {
		return res
	}
	openAITools := []any{}
	for _, tool := range tools {
		toolObj := obj(tool)
		if toolObj == nil {
			continue
		}
		typ := str(toolObj["type"])
		name := str(toolObj["name"])
		if !isAnthropicCustomFunctionToolType(typ) {
			if strings.TrimSpace(name) != "" {
				res.filteredNames[name] = true
			} else {
				lt := strings.ToLower(strings.TrimSpace(typ))
				if lt == "web_search" || strings.HasPrefix(lt, "web_search") {
					res.filteredNames["web_search"] = true
				}
			}
			slog.Default().Debug("openaianthropic filtered unsupported anthropic builtin tool",
				"direction", "anthropic_to_openai",
				"tool_type", typ,
				"tool_name", name,
				"reason", "unsupported_server_tool",
			)
			continue
		}
		if strings.TrimSpace(name) == "" {
			continue
		}
		fn := map[string]any{"name": name}
		if desc, ok := toolObj["description"]; ok {
			fn["description"] = desc
		}
		if schema, ok := toolObj["input_schema"]; ok {
			fn["parameters"] = schema
		} else {
			fn["parameters"] = map[string]any{"type": "object"}
		}
		res.keptNames[name] = true
		openAITools = append(openAITools, map[string]any{"type": "function", "function": fn})
	}
	if len(openAITools) > 0 {
		payload["tools"] = openAITools
	}
	return res
}

func convertAnthropicToolChoiceToOpenAI(root, payload map[string]any, toolRes anthropicToOpenAIToolResult) error {
	tc, ok := root["tool_choice"]
	if !ok || tc == nil {
		return nil
	}
	if tcObj, isObj := tc.(map[string]any); isObj {
		t, _ := tcObj["type"].(string)
		if strings.EqualFold(strings.TrimSpace(t), "tool") {
			nameStr := str(tcObj["name"])
			trimmedName := strings.TrimSpace(nameStr)
			if trimmedName != "" && (toolRes.filteredNames[nameStr] || toolRes.filteredNames[trimmedName]) && !toolRes.keptNames[nameStr] && !toolRes.keptNames[trimmedName] {
				slog.Default().Debug("openaianthropic rejected tool_choice forcing filtered builtin tool",
					"direction", "anthropic_to_openai",
					"tool_name", nameStr,
				)
				return fmt.Errorf("tool_choice forces unsupported Anthropic builtin tool %q", nameStr)
			}
		}
	}
	if toolRes.hasSourceTools && len(arr(payload["tools"])) == 0 {
		slog.Default().Debug("openaianthropic omitted tool_choice after tool filtering",
			"direction", "anthropic_to_openai",
			"reason", "no_remaining_tools",
			"filtered_count", len(toolRes.filteredNames),
		)
		return nil
	}
	if s, isStr := tc.(string); isStr {
		payload["tool_choice"] = choiceA2O(s)
		return nil
	}
	if tcObj, isObj := tc.(map[string]any); isObj {
		t, _ := tcObj["type"].(string)
		if strings.EqualFold(strings.TrimSpace(t), "tool") {
			nameStr := str(tcObj["name"])
			trimmedName := strings.TrimSpace(nameStr)
			if trimmedName == "" {
				if len(arr(payload["tools"])) > 0 {
					payload["tool_choice"] = "auto"
					slog.Default().Debug("openaianthropic downgraded tool_choice with empty name",
						"direction", "anthropic_to_openai",
						"fallback_tool_choice", "auto",
					)
				} else {
					slog.Default().Debug("openaianthropic omitted tool_choice with empty name",
						"direction", "anthropic_to_openai",
						"reason", "empty_tool_name_without_tools",
					)
					return nil
				}
			} else {
				payload["tool_choice"] = map[string]any{
					"type": "function", "function": map[string]any{"name": nameStr},
				}
			}
		} else {
			payload["tool_choice"] = choiceA2O(t)
		}
		if dptu, has := tcObj["disable_parallel_tool_use"].(bool); has && payload["tool_choice"] != "none" {
			payload["parallel_tool_calls"] = !dptu
		}
	}
	return nil
}

func choiceA2O(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "auto":
		return "auto"
	case "any":
		return "required"
	case "none":
		return "none"
	default:
		return "auto"
	}
}

func resolveEffortFromAnthropicThinking(root map[string]any) string {
	if oc, ok := root["output_config"].(map[string]any); ok {
		if raw, isStr := oc["effort"].(string); isStr {
			switch strings.ToLower(strings.TrimSpace(raw)) {
			case "low", "medium", "high":
				return strings.ToLower(strings.TrimSpace(raw))
			case "max":
				return "xhigh"
			}
			return ""
		}
	}
	thinking, ok := root["thinking"].(map[string]any)
	if !ok {
		return ""
	}
	typ := strings.ToLower(strings.TrimSpace(str(thinking["type"])))
	if typ == "disabled" {
		return ""
	}
	if typ == "adaptive" {
		return "xhigh"
	}
	if budget := num(thinking["budget_tokens"]); budget > 0 {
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
		return "high"
	}
	return ""
}

// ---- 内容块解析 ----

func parseAnthropicContentBlocks(content any) (*string, []any, []any, *string) {
	var textContent *string
	toolUses := []any{}
	images := []any{}
	var reasoning *string
	if content == nil {
		return nil, toolUses, images, nil
	}
	if s, isStr := content.(string); isStr {
		return &s, toolUses, images, nil
	}
	blocks := arr(content)
	if blocks == nil {
		s := jsonOf(content)
		return &s, toolUses, images, nil
	}
	textParts := []string{}
	reasoningParts := []string{}
	for _, b := range blocks {
		bi := obj(b)
		if bi == nil {
			continue
		}
		typ := str(bi["type"])
		switch typ {
		case "text":
			if t, ok := bi["text"].(string); ok {
				textParts = append(textParts, t)
			}
		case "thinking":
			for _, f := range []string{"thinking", "text", "content"} {
				if v, ok := bi[f].(string); ok && strings.TrimSpace(v) != "" {
					reasoningParts = append(reasoningParts, v)
					break
				}
			}
		case "tool_use":
			toolUses = append(toolUses, map[string]any{
				"id":   bi["id"],
				"type": "function",
				"function": map[string]any{
					"name":      bi["name"],
					"arguments": jsonOf(bi["input"]),
				},
			})
		case "image":
			src := obj(bi["source"])
			if src == nil {
				continue
			}
			sourceType := orDefault(str(src["type"]), "base64")
			if strings.EqualFold(sourceType, "url") {
				if u := str(src["url"]); u != "" {
					images = append(images, map[string]any{
						"type": "image_url", "image_url": map[string]any{"url": u},
					})
				}
			} else {
				mediaType := orDefault(str(src["media_type"]), "image/png")
				data := str(src["data"])
				images = append(images, map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": "data:" + mediaType + ";base64," + data},
				})
			}
		}
	}
	if len(textParts) > 0 {
		joined := strings.Join(textParts, "\n")
		textContent = &joined
	}
	if len(reasoningParts) > 0 {
		joined := strings.Join(reasoningParts, "")
		reasoning = &joined
	}
	return textContent, toolUses, images, reasoning
}

func parseAnthropicUserContent(content any) (*string, []any, []any, []any) {
	var textContent *string
	imageBlocks := []any{}
	toolResults := []any{}
	userImageBlocks := []any{}
	if content == nil {
		return nil, imageBlocks, toolResults, userImageBlocks
	}
	if s, isStr := content.(string); isStr {
		return &s, imageBlocks, toolResults, userImageBlocks
	}
	blocks := arr(content)
	if blocks == nil {
		s := jsonOf(content)
		return &s, imageBlocks, toolResults, userImageBlocks
	}
	textParts := []string{}
	for _, b := range blocks {
		bi := obj(b)
		if bi == nil {
			continue
		}
		typ := str(bi["type"])
		switch typ {
		case "text":
			if t, ok := bi["text"].(string); ok {
				textParts = append(textParts, t)
			}
		case "tool_result":
			trContent := serializeAnthropicToolResultContent(bi["content"])
			if boolV(bi["is_error"]) {
				trContent = "[Tool execution error]\n" + trContent
			}
			toolResults = append(toolResults, map[string]any{
				"role":         "tool",
				"tool_call_id": bi["tool_use_id"],
				"content":      trContent,
			})
		case "image":
			src := obj(bi["source"])
			if src == nil {
				return nil, imageBlocks, toolResults, userImageBlocks
			}
			sourceType := orDefault(str(src["type"]), "base64")
			mediaType := orDefault(str(src["media_type"]), "image/png")
			data := str(src["data"])
			var url string
			if sourceType == "url" {
				url = str(src["url"])
			} else if sourceType == "base64" && len(data) > 0 {
				url = "data:" + mediaType + ";base64," + data
			}
			if strings.TrimSpace(url) == "" {
				return nil, imageBlocks, toolResults, userImageBlocks
			}
			userImageBlocks = append(userImageBlocks, map[string]any{
				"type": "image_url", "image_url": map[string]any{"url": url},
			})
		default:
			continue
		}
	}
	if len(textParts) > 0 {
		joined := strings.Join(textParts, "\n")
		textContent = &joined
	}
	return textContent, imageBlocks, toolResults, userImageBlocks
}

func parseOpenAIContentToClaudeBlocks(content any) (*string, []any) {
	var textContent *string
	imageBlocks := []any{}
	if content == nil {
		return nil, imageBlocks
	}
	if s, isStr := content.(string); isStr {
		return &s, imageBlocks
	}
	parts := arr(content)
	if parts == nil {
		s := jsonOf(content)
		return &s, imageBlocks
	}
	textParts := []string{}
	for _, p := range parts {
		pi := obj(p)
		if pi == nil {
			continue
		}
		typ := str(pi["type"])
		if typ == "text" {
			if t, ok := pi["text"].(string); ok {
				textParts = append(textParts, t)
			}
			continue
		}
		if typ == "image_url" {
			iu := obj(pi["image_url"])
			url := ""
			if iu != nil {
				url = str(iu["url"])
			}
			if strings.TrimSpace(url) == "" {
				return nil, imageBlocks
			}
			if strings.HasPrefix(strings.ToLower(url), "data:") {
				comma := strings.Index(url, ",")
				if comma <= 0 || comma == len(url)-1 || !strings.HasSuffix(strings.ToLower(url[:comma]), ";base64") {
					return nil, imageBlocks
				}
				meta := url[:comma]
				data := url[comma+1:]
				mediaType := strings.ReplaceAll(strings.ReplaceAll(meta, "data:", ""), ";base64", "")
				blockType := "image"
				if strings.HasPrefix(strings.ToLower(mediaType), "application/pdf") {
					blockType = "document"
				}
				imageBlocks = append(imageBlocks, map[string]any{
					"type": blockType,
					"source": map[string]any{
						"type": "base64", "media_type": mediaType, "data": data,
					},
				})
			} else {
				imageBlocks = append(imageBlocks, map[string]any{
					"type":   "image",
					"source": map[string]any{"type": "url", "url": url},
				})
			}
			continue
		}
		continue
	}
	if len(textParts) > 0 {
		joined := strings.Join(textParts, "\n")
		textContent = &joined
	}
	return textContent, imageBlocks
}

func extractOpenAIContentAsString(content any) string {
	if content == nil {
		return ""
	}
	if s, isStr := content.(string); isStr {
		return s
	}
	parts := arr(content)
	if parts == nil {
		return jsonOf(content)
	}
	textParts := []string{}
	for _, p := range parts {
		pi := obj(p)
		if pi == nil {
			continue
		}
		if pi["type"] == nil || pi["type"] == "text" {
			if t, ok := pi["text"].(string); ok {
				textParts = append(textParts, t)
			}
		}
	}
	return strings.Join(textParts, "\n")
}

func stripBillingHeaderLines(s string) string {
	if !strings.Contains(strings.ToLower(s), "x-anthropic-billing-header:") {
		return s
	}
	lines := strings.Split(s, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "x-anthropic-billing-header:") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func extractSystemContent(systemNode any) string {
	if systemNode == nil {
		return ""
	}
	if s, isStr := systemNode.(string); isStr {
		return stripBillingHeaderLines(s)
	}
	blocks := arr(systemNode)
	if blocks == nil {
		return jsonOf(systemNode)
	}
	textParts := []string{}
	for _, b := range blocks {
		bi := obj(b)
		if bi == nil {
			continue
		}
		if str(bi["type"]) == "text" {
			if t, ok := bi["text"].(string); ok {
				cleaned := stripBillingHeaderLines(t)
				if cleaned != "" {
					textParts = append(textParts, cleaned)
				}
			}
		}
	}
	return strings.Join(textParts, "\n")
}

func serializeOpenAIToolContent(content any) string {
	if content == nil {
		return ""
	}
	if s, isStr := content.(string); isStr {
		return s
	}
	parts := arr(content)
	if parts == nil {
		return jsonOf(content)
	}
	textParts := []string{}
	for _, p := range parts {
		if s, isStr := p.(string); isStr {
			if s != "" {
				textParts = append(textParts, s)
			}
			continue
		}
		pi := obj(p)
		if pi == nil {
			continue
		}
		if str(pi["type"]) == "text" {
			if t, ok := pi["text"].(string); ok {
				textParts = append(textParts, t)
			}
			continue
		}
		textParts = append(textParts, jsonOf(pi))
	}
	return strings.Join(textParts, "\n")
}

func serializeAnthropicToolResultContent(content any) string {
	if content == nil {
		return ""
	}
	if s, isStr := content.(string); isStr {
		return s
	}
	blocks := arr(content)
	if blocks == nil {
		return jsonOf(content)
	}
	textParts := []string{}
	for _, b := range blocks {
		if s, isStr := b.(string); isStr {
			if s != "" {
				textParts = append(textParts, s)
			}
			continue
		}
		bi := obj(b)
		if bi == nil {
			continue
		}
		switch str(bi["type"]) {
		case "text":
			if t, ok := bi["text"].(string); ok {
				textParts = append(textParts, t)
			}
		case "tool_reference":
			if tn := strings.TrimSpace(str(bi["tool_name"])); tn != "" {
				textParts = append(textParts, tn)
			} else {
				textParts = append(textParts, jsonOf(bi))
			}
		default:
			textParts = append(textParts, jsonOf(bi))
		}
	}
	return strings.Join(textParts, "\n")
}

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func jsonOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func randHex12() string {
	const hexd = "0123456789abcdef"
	var b [6]byte
	_, _ = crandRead(b[:])
	out := make([]byte, 12)
	for i, x := range b {
		out[i*2] = hexd[x>>4]
		out[i*2+1] = hexd[x&0x0f]
	}
	return string(out)
}
