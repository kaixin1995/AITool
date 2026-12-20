package virtualizer

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	textCallOpenTag  = "<aitool_call>"
	textCallCloseTag = "</aitool_call>"
)

// SynthesizedCall 从纯正文工具桥输出中解析出的单条工具调用。
type SynthesizedCall struct {
	ID       string
	Name     string
	ArgsJSON string
	ArgsMap  map[string]any
}

type textBridgeToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

// applyTextBridgeRequest 执行零 tools 字段纯正文工具虚拟化：
// 1. 提取全部自定义工具定义与 tool_choice 语义；
// 2. 彻底剥离请求体中 tools / tool_choice / parallel_tool_calls / functions / function_call；
// 3. 将多轮历史中的 tool_calls / tool_use / function_call 及 tool_result / function_call_output 转为纯文本对话；
// 4. 在系统指令中确定性注入 <aitool_protocol> 调用约定。
func applyTextBridgeRequest(root map[string]any, clientProto string) (changed bool, active bool) {
	defs := extractTextBridgeToolDefs(root, clientProto)
	choiceMode, forcedName := parseToolChoiceConstraint(root, clientProto)

	// 删除所有原生工具相关字段
	removedNative := false
	for _, k := range []string{"tools", "tool_choice", "parallel_tool_calls", "functions", "function_call"} {
		if _, has := root[k]; has {
			delete(root, k)
			removedNative = true
		}
	}

	// 将历史工具调用轨迹转为纯文本（即使本轮未声明工具，避免孤儿 tool 消息触发上游 400）
	histChanged := flattenToolHistoryToText(root, clientProto)
	if removedNative || histChanged {
		changed = true
	}

	if len(defs) == 0 || choiceMode == "none" {
		return changed, false
	}

	protoDoc := buildTextBridgeProtocolPrompt(defs, choiceMode, forcedName)
	injectTextBridgeProtocol(root, clientProto, protoDoc)
	return true, true
}

func extractTextBridgeToolDefs(root map[string]any, clientProto string) []textBridgeToolDef {
	var defs []textBridgeToolDef
	switch clientProto {
	case "Responses":
		if tools, ok := root["tools"].([]any); ok {
			for _, item := range tools {
				tm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				typ := strings.ToLower(strings.TrimSpace(strVal(tm["type"])))
				if typ != "function" && typ != "custom" {
					continue
				}
				name := strings.TrimSpace(strVal(tm["name"]))
				if name == "" {
					continue
				}
				defs = append(defs, textBridgeToolDef{
					Name:        name,
					Description: strings.TrimSpace(strVal(tm["description"])),
					Parameters:  CompileSafeToolSchema(tm["parameters"]),
				})
			}
		}
	case "Anthropic":
		if tools, ok := root["tools"].([]any); ok {
			for _, item := range tools {
				tm, ok := item.(map[string]any)
				if !ok || !isAnthropicCustomTool(tm) {
					continue
				}
				name := strings.TrimSpace(strVal(tm["name"]))
				if name == "" {
					continue
				}
				defs = append(defs, textBridgeToolDef{
					Name:        name,
					Description: strings.TrimSpace(strVal(tm["description"])),
					Parameters:  CompileSafeToolSchema(tm["input_schema"]),
				})
			}
		}
	default: // OpenAI Chat
		if tools, ok := root["tools"].([]any); ok {
			for _, item := range tools {
				tm, ok := item.(map[string]any)
				if !ok || !strings.EqualFold(strings.TrimSpace(strVal(tm["type"])), "function") {
					continue
				}
				fn, ok := tm["function"].(map[string]any)
				if !ok {
					continue
				}
				name := strings.TrimSpace(strVal(fn["name"]))
				if name == "" {
					continue
				}
				defs = append(defs, textBridgeToolDef{
					Name:        name,
					Description: strings.TrimSpace(strVal(fn["description"])),
					Parameters:  CompileSafeToolSchema(fn["parameters"]),
				})
			}
		}
		if funcs, ok := root["functions"].([]any); ok {
			for _, item := range funcs {
				fn, ok := item.(map[string]any)
				if !ok {
					continue
				}
				name := strings.TrimSpace(strVal(fn["name"]))
				if name == "" {
					continue
				}
				defs = append(defs, textBridgeToolDef{
					Name:        name,
					Description: strings.TrimSpace(strVal(fn["description"])),
					Parameters:  CompileSafeToolSchema(fn["parameters"]),
				})
			}
		}
	}
	return defs
}

func parseToolChoiceConstraint(root map[string]any, clientProto string) (mode string, forcedName string) {
	tc, has := root["tool_choice"]
	if !has || tc == nil {
		if fc, ok := root["function_call"].(map[string]any); ok {
			if n := strings.TrimSpace(strVal(fc["name"])); n != "" {
				return "forced", n
			}
		}
		return "auto", ""
	}
	switch v := tc.(type) {
	case string:
		low := strings.ToLower(strings.TrimSpace(v))
		switch low {
		case "none":
			return "none", ""
		case "required", "any":
			return "required", ""
		default:
			return "auto", ""
		}
	case map[string]any:
		typ := strings.ToLower(strings.TrimSpace(strVal(v["type"])))
		switch typ {
		case "none":
			return "none", ""
		case "any", "required":
			return "required", ""
		case "tool":
			return "forced", strings.TrimSpace(strVal(v["name"]))
		case "function", "custom":
			if fn, ok := v["function"].(map[string]any); ok {
				if n := strings.TrimSpace(strVal(fn["name"])); n != "" {
					return "forced", n
				}
			}
			if n := strings.TrimSpace(strVal(v["name"])); n != "" {
				return "forced", n
			}
		}
	}
	_ = clientProto
	return "auto", ""
}

func buildTextBridgeProtocolPrompt(defs []textBridgeToolDef, choiceMode, forcedName string) string {
	defsJSON, _ := marshalNoEscape(defs)
	var sb strings.Builder
	sb.WriteString("\n\n<aitool_protocol>\n")
	sb.WriteString("You have access to the following tools. To invoke a tool, output one or more blocks using the exact XML tag format below:\n")
	sb.WriteString(textCallOpenTag)
	sb.WriteString(`{"name":"<tool_name>","arguments":{...}}`)
	sb.WriteString(textCallCloseTag)
	sb.WriteString("\nRules:\n")
	sb.WriteString("1. The body inside <aitool_call> MUST be valid JSON with string field \"name\" and object field \"arguments\".\n")
	sb.WriteString("2. If you also need to provide a normal text reply to the user in the same turn, write the normal text FIRST, then place the <aitool_call> block(s) at the end.\n")
	sb.WriteString("3. Do not wrap <aitool_call> inside markdown code fences.\n")
	if choiceMode == "required" {
		sb.WriteString("4. You MUST invoke at least one tool in this turn.\n")
	} else if choiceMode == "forced" && forcedName != "" {
		sb.WriteString(fmt.Sprintf("4. You MUST invoke the tool %q in this turn.\n", forcedName))
	}
	sb.WriteString("Available tools (JSON):\n")
	sb.Write(defsJSON)
	sb.WriteString("\n</aitool_protocol>")
	return sb.String()
}

func injectTextBridgeProtocol(root map[string]any, clientProto, protoDoc string) {
	switch clientProto {
	case "Responses":
		if instr, ok := root["instructions"].(string); ok && strings.TrimSpace(instr) != "" {
			root["instructions"] = instr + protoDoc
			return
		}
		if inputs, ok := root["input"].([]any); ok {
			for _, item := range inputs {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				role := strings.ToLower(strings.TrimSpace(strVal(m["role"])))
				if role == "system" || role == "developer" {
					appendTextToMessage(m, protoDoc)
					return
				}
			}
		}
		root["instructions"] = strings.TrimSpace(protoDoc)

	case "Anthropic":
		switch sv := root["system"].(type) {
		case nil:
			root["system"] = strings.TrimSpace(protoDoc)
		case string:
			root["system"] = sv + protoDoc
		case []any:
			root["system"] = append(sv, map[string]any{"type": "text", "text": strings.TrimSpace(protoDoc)})
		}

	default: // OpenAI Chat
		msgs, ok := root["messages"].([]any)
		if !ok {
			return
		}
		for _, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(strVal(m["role"])))
			if role == "system" || role == "developer" {
				appendTextToMessage(m, protoDoc)
				return
			}
		}
		newMsgs := make([]any, 0, len(msgs)+1)
		newMsgs = append(newMsgs, map[string]any{"role": "system", "content": strings.TrimSpace(protoDoc)})
		newMsgs = append(newMsgs, msgs...)
		root["messages"] = newMsgs
	}
}

func appendTextToMessage(msg map[string]any, suffix string) {
	switch c := msg["content"].(type) {
	case string:
		msg["content"] = c + suffix
	case []any:
		msg["content"] = append(c, map[string]any{"type": "text", "text": strings.TrimSpace(suffix)})
	default:
		msg["content"] = strings.TrimSpace(suffix)
	}
}

func formatHistoryCallBlock(name string, argsRaw any) string {
	var argsObj any = map[string]any{}
	switch av := argsRaw.(type) {
	case string:
		var parsed any
		if strings.TrimSpace(av) != "" && unmarshalJSON([]byte(av), &parsed) == nil && parsed != nil {
			argsObj = parsed
		}
	case map[string]any:
		argsObj = av
	default:
		if av != nil {
			argsObj = av
		}
	}
	payload, _ := marshalNoEscape(map[string]any{
		"name":      name,
		"arguments": argsObj,
	})
	return textCallOpenTag + string(payload) + textCallCloseTag
}

func formatHistoryResultBlock(callID, name string, content any) string {
	var body string
	switch cv := content.(type) {
	case string:
		body = cv
	default:
		b, _ := marshalNoEscape(cv)
		body = string(b)
	}
	attr := ""
	if strings.TrimSpace(callID) != "" {
		attr += fmt.Sprintf(` call_id=%q`, callID)
	}
	if strings.TrimSpace(name) != "" {
		attr += fmt.Sprintf(` name=%q`, name)
	}
	return fmt.Sprintf("<aitool_result%s>\n%s\n</aitool_result>", attr, body)
}

func flattenToolHistoryToText(root map[string]any, clientProto string) bool {
	changed := false
	switch clientProto {
	case "Responses":
		inputs, ok := root["input"].([]any)
		if !ok {
			return false
		}
		out := make([]any, 0, len(inputs))
		for _, item := range inputs {
			m, ok := item.(map[string]any)
			if !ok {
				out = append(out, item)
				continue
			}
			typ := strings.ToLower(strings.TrimSpace(strVal(m["type"])))
			switch typ {
			case "function_call", "custom_tool_call":
				args := m["arguments"]
				if typ == "custom_tool_call" && args == nil {
					args = m["input"]
				}
				txt := formatHistoryCallBlock(strVal(m["name"]), args)
				out = append(out, map[string]any{"role": "assistant", "content": txt})
				changed = true
			case "function_call_output", "custom_tool_call_output":
				txt := formatHistoryResultBlock(strVal(m["call_id"]), "", m["output"])
				out = append(out, map[string]any{"role": "user", "content": txt})
				changed = true
			default:
				out = append(out, item)
			}
		}
		if changed {
			root["input"] = out
		}

	case "Anthropic":
		msgs, ok := root["messages"].([]any)
		if !ok {
			return false
		}
		for _, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			parts, ok := m["content"].([]any)
			if !ok {
				continue
			}
			newParts := make([]any, 0, len(parts))
			msgChanged := false
			for _, p := range parts {
				pm, ok := p.(map[string]any)
				if !ok {
					newParts = append(newParts, p)
					continue
				}
				pt := strings.ToLower(strings.TrimSpace(strVal(pm["type"])))
				switch pt {
				case "tool_use":
					txt := formatHistoryCallBlock(strVal(pm["name"]), pm["input"])
					newParts = append(newParts, map[string]any{"type": "text", "text": txt})
					msgChanged = true
				case "tool_result":
					txt := formatHistoryResultBlock(strVal(pm["tool_use_id"]), "", pm["content"])
					newParts = append(newParts, map[string]any{"type": "text", "text": txt})
					msgChanged = true
				default:
					newParts = append(newParts, p)
				}
			}
			if msgChanged {
				m["content"] = newParts
				changed = true
			}
		}

	default: // OpenAI Chat
		msgs, ok := root["messages"].([]any)
		if !ok {
			return false
		}
		out := make([]any, 0, len(msgs))
		for _, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				out = append(out, item)
				continue
			}
			role := strings.ToLower(strings.TrimSpace(strVal(m["role"])))
			if role == "assistant" {
				tcs, hasTC := m["tool_calls"].([]any)
				fc, hasFC := m["function_call"].(map[string]any)
				if (hasTC && len(tcs) > 0) || hasFC {
					var blocks []string
					if cur, ok := m["content"].(string); ok && strings.TrimSpace(cur) != "" {
						blocks = append(blocks, cur)
					}
					for _, tc := range tcs {
						if tcm, ok := tc.(map[string]any); ok {
							if fn, ok := tcm["function"].(map[string]any); ok {
								blocks = append(blocks, formatHistoryCallBlock(strVal(fn["name"]), fn["arguments"]))
							}
						}
					}
					if hasFC {
						blocks = append(blocks, formatHistoryCallBlock(strVal(fc["name"]), fc["arguments"]))
					}
					delete(m, "tool_calls")
					delete(m, "function_call")
					m["content"] = strings.Join(blocks, "\n")
					changed = true
				}
				out = append(out, m)
				continue
			}
			if role == "tool" || role == "function" {
				txt := formatHistoryResultBlock(strVal(m["tool_call_id"]), strVal(m["name"]), m["content"])
				// 合并到前一条 user 字符串消息以保持角色合法交替
				if len(out) > 0 {
					if prev, ok := out[len(out)-1].(map[string]any); ok && strings.EqualFold(strVal(prev["role"]), "user") {
						if prevStr, isStr := prev["content"].(string); isStr {
							prev["content"] = prevStr + "\n" + txt
							changed = true
							continue
						}
					}
				}
				out = append(out, map[string]any{"role": "user", "content": txt})
				changed = true
				continue
			}
			out = append(out, m)
		}
		if changed {
			root["messages"] = out
		}
	}
	return changed
}

// ExtractTextToolCalls 从文本中提取全部 <aitool_call>...</aitool_call> 块，并保留块外普通文本。
func ExtractTextToolCalls(text string) (cleanText string, calls []SynthesizedCall) {
	if !strings.Contains(text, textCallOpenTag) {
		return text, nil
	}
	var clean strings.Builder
	pos := 0
	for pos < len(text) {
		start := strings.Index(text[pos:], textCallOpenTag)
		if start < 0 {
			clean.WriteString(text[pos:])
			break
		}
		absStart := pos + start
		clean.WriteString(text[pos:absStart])
		bodyStart := absStart + len(textCallOpenTag)
		end := strings.Index(text[bodyStart:], textCallCloseTag)
		if end < 0 {
			// 未闭合标签原样保留为普通文本
			clean.WriteString(text[absStart:])
			break
		}
		absEnd := bodyStart + end
		rawBlock := text[bodyStart:absEnd]
		if call, ok := parseTextCallBlock(rawBlock); ok {
			calls = append(calls, call)
		} else {
			// 无法解析的块按原文本保留，不丢数据
			clean.WriteString(text[absStart : absEnd+len(textCallCloseTag)])
		}
		pos = absEnd + len(textCallCloseTag)
	}
	if len(calls) == 0 {
		return text, nil
	}
	return strings.TrimRight(clean.String(), " \t\r\n"), calls
}

func parseTextCallBlock(raw string) (SynthesizedCall, bool) {
	s := strings.TrimSpace(raw)
	// 容忍模型在 XML 标签内意外包裹 ```json ... ``` 围栏
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "```"))
	}
	var obj map[string]any
	if err := unmarshalJSON([]byte(s), &obj); err != nil || obj == nil {
		return SynthesizedCall{}, false
	}
	name := strings.TrimSpace(strVal(obj["name"]))
	if name == "" {
		return SynthesizedCall{}, false
	}

	argsMap := map[string]any{}
	argsJSON := "{}"
	if rawArgs, has := obj["arguments"]; has && rawArgs != nil {
		switch av := rawArgs.(type) {
		case map[string]any:
			argsMap = av
			if b, err := marshalNoEscape(av); err == nil {
				argsJSON = string(b)
			}
		case string:
			trimmed := strings.TrimSpace(av)
			if trimmed != "" {
				var parsed map[string]any
				if err := unmarshalJSON([]byte(trimmed), &parsed); err == nil && parsed != nil {
					argsMap = parsed
					if b, err := marshalNoEscape(parsed); err == nil {
						argsJSON = string(b)
					}
				} else {
					argsJSON = trimmed
				}
			}
		default:
			if b, err := marshalNoEscape(av); err == nil {
				argsJSON = string(b)
			}
		}
	}
	return SynthesizedCall{
		ID:       "call_" + randHex(12),
		Name:     name,
		ArgsJSON: argsJSON,
		ArgsMap:  argsMap,
	}, true
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// synthesizeTextBridgeResponseJSON 将纯正文响应 JSON 中的 <aitool_call> 合成为对应客户端协议原生工具调用结构。
func synthesizeTextBridgeResponseJSON(body []byte, clientProto string) []byte {
	if !strings.Contains(string(body), textCallOpenTag) {
		return body
	}
	var root map[string]any
	if err := unmarshalJSON(body, &root); err != nil || root == nil {
		return body
	}
	changed := false

	switch clientProto {
	case "Responses":
		changed = synthesizeResponsesOutputObj(root)
		if respObj, ok := root["response"].(map[string]any); ok {
			if synthesizeResponsesOutputObj(respObj) {
				changed = true
			}
		}

	case "Anthropic":
		if content, ok := root["content"].([]any); ok {
			newContent := make([]any, 0, len(content)+2)
			var allCalls []SynthesizedCall
			for _, blk := range content {
				bm, ok := blk.(map[string]any)
				if !ok || !strings.EqualFold(strVal(bm["type"]), "text") {
					newContent = append(newContent, blk)
					continue
				}
				txt, _ := bm["text"].(string)
				clean, calls := ExtractTextToolCalls(txt)
				if len(calls) == 0 {
					newContent = append(newContent, blk)
					continue
				}
				changed = true
				if clean != "" {
					bm["text"] = clean
					newContent = append(newContent, bm)
				}
				allCalls = append(allCalls, calls...)
			}
			for _, c := range allCalls {
				newContent = append(newContent, map[string]any{
					"type":  "tool_use",
					"id":    "toolu_" + randHex(12),
					"name":  c.Name,
					"input": c.ArgsMap,
				})
			}
			if changed {
				root["content"] = newContent
				root["stop_reason"] = "tool_use"
			}
		}

	default: // OpenAI Chat
		if choices, ok := root["choices"].([]any); ok {
			for _, ch := range choices {
				cm, ok := ch.(map[string]any)
				if !ok {
					continue
				}
				msg, ok := cm["message"].(map[string]any)
				if !ok {
					continue
				}
				txt, ok := msg["content"].(string)
				if !ok || !strings.Contains(txt, textCallOpenTag) {
					continue
				}
				clean, calls := ExtractTextToolCalls(txt)
				if len(calls) == 0 {
					continue
				}
				if clean == "" {
					msg["content"] = nil
				} else {
					msg["content"] = clean
				}
				tcArr := make([]any, 0, len(calls))
				for _, c := range calls {
					tcArr = append(tcArr, map[string]any{
						"id":   c.ID,
						"type": "function",
						"function": map[string]any{
							"name":      c.Name,
							"arguments": c.ArgsJSON,
						},
					})
				}
				msg["tool_calls"] = tcArr
				cm["finish_reason"] = "tool_calls"
				changed = true
			}
		}
	}

	if !changed {
		return body
	}
	out, err := marshalNoEscape(root)
	if err != nil {
		return body
	}
	return out
}

func synthesizeResponsesOutputObj(obj map[string]any) bool {
	outputs, ok := obj["output"].([]any)
	if !ok {
		return false
	}
	newOut := make([]any, 0, len(outputs)+2)
	changed := false
	for _, item := range outputs {
		im, ok := item.(map[string]any)
		if !ok || !strings.EqualFold(strVal(im["type"]), "message") {
			newOut = append(newOut, item)
			continue
		}
		parts, ok := im["content"].([]any)
		if !ok {
			newOut = append(newOut, item)
			continue
		}
		var newParts []any
		var calls []SynthesizedCall
		msgChanged := false
		for _, p := range parts {
			pm, ok := p.(map[string]any)
			if !ok {
				newParts = append(newParts, p)
				continue
			}
			pt := strings.ToLower(strings.TrimSpace(strVal(pm["type"])))
			if pt != "output_text" && pt != "text" {
				newParts = append(newParts, p)
				continue
			}
			txt, _ := pm["text"].(string)
			clean, found := ExtractTextToolCalls(txt)
			if len(found) == 0 {
				newParts = append(newParts, p)
				continue
			}
			msgChanged = true
			if clean != "" {
				pm["text"] = clean
				newParts = append(newParts, pm)
			}
			calls = append(calls, found...)
		}
		if !msgChanged {
			newOut = append(newOut, item)
			continue
		}
		changed = true
		if len(newParts) > 0 {
			im["content"] = newParts
			newOut = append(newOut, im)
		}
		for _, c := range calls {
			newOut = append(newOut, map[string]any{
				"type":      "function_call",
				"id":        "fc_" + randHex(16),
				"call_id":   c.ID,
				"status":    "completed",
				"name":      c.Name,
				"arguments": c.ArgsJSON,
			})
		}
	}
	if changed {
		obj["output"] = newOut
	}
	return changed
}

// ---- 流式 SSE 滑动窗口拦截与原生工具调用合成状态机 ----

type textBridgeStreamState struct {
	clientProto string

	// 滑动窗口文本拦截状态
	inTag  bool
	buf    strings.Builder // 等待匹配开标签前缀或正在累积标签内正文
	tagBuf strings.Builder // 已进入 <aitool_call> 后的累积缓冲区

	// 协议级元数据与计数
	lastChunkID    string
	lastModel      string
	lastCreated    any
	emittedCalls   []SynthesizedCall
	pendingCalls   []SynthesizedCall // Responses/Anthropic 在闭合当前文本块后发射
	nextToolIdx    int
	nextOutputIdx  int // Responses output_index
	maxBlockIndex  int // Anthropic content_block index
	openTextBlkIdx int // Anthropic 当前打开的文本 block index（-1 表示无）
	emittedAnyCall bool
}

func newTextBridgeStreamState(clientProto string) *textBridgeStreamState {
	return &textBridgeStreamState{
		clientProto:    clientProto,
		openTextBlkIdx: -1,
		maxBlockIndex:  -1,
	}
}

// pushText 将增量文本片段送入滑动窗口，返回：(可立刻流式透出的纯文本, 本次闭合解析出的新工具调用列表)。
func (st *textBridgeStreamState) pushText(delta string) (emitText string, newCalls []SynthesizedCall) {
	if delta == "" {
		return "", nil
	}
	var out strings.Builder
	s := delta

	for len(s) > 0 {
		if st.inTag {
			st.tagBuf.WriteString(s)
			cur := st.tagBuf.String()
			closeIdx := strings.Index(cur, textCallCloseTag)
			if closeIdx < 0 {
				// 仍在标签内等待闭合
				return out.String(), newCalls
			}
			rawInner := cur[:closeIdx]
			rest := cur[closeIdx+len(textCallCloseTag):]
			st.tagBuf.Reset()
			st.inTag = false

			if call, ok := parseTextCallBlock(rawInner); ok {
				newCalls = append(newCalls, call)
			} else {
				// 非法 JSON 块按普通文本放行，不吞字
				out.WriteString(textCallOpenTag)
				out.WriteString(rawInner)
				out.WriteString(textCallCloseTag)
			}
			s = rest
			continue
		}

		// 非标签态：先拼接之前可能残留的 "<..." 前缀缓冲
		combined := st.buf.String() + s
		st.buf.Reset()
		s = ""

		for len(combined) > 0 {
			ltIdx := strings.IndexByte(combined, '<')
			if ltIdx < 0 {
				out.WriteString(combined)
				break
			}
			if ltIdx > 0 {
				out.WriteString(combined[:ltIdx])
				combined = combined[ltIdx:]
			}
			// combined 以 '<' 开头
			if strings.HasPrefix(combined, textCallOpenTag) {
				st.inTag = true
				s = combined[len(textCallOpenTag):]
				combined = ""
				break
			}
			if len(combined) < len(textCallOpenTag) && strings.HasPrefix(textCallOpenTag, combined) {
				// 仍可能是 <aitool_call> 的截断前缀，暂存等待下一片（最多 12 字节）
				st.buf.WriteString(combined)
				combined = ""
				break
			}
			// 明确不是 <aitool_call>，吐出 '<' 继续扫描剩余部分
			out.WriteByte('<')
			combined = combined[1:]
		}
	}
	return out.String(), newCalls
}

// drainUnclosed 结束流时刷出任何未闭合的前瞻缓冲文本，绝不丢字。
func (st *textBridgeStreamState) drainUnclosed() string {
	var out strings.Builder
	if st.buf.Len() > 0 {
		out.WriteString(st.buf.String())
		st.buf.Reset()
	}
	if st.inTag {
		out.WriteString(textCallOpenTag)
		out.WriteString(st.tagBuf.String())
		st.tagBuf.Reset()
		st.inTag = false
	}
	return out.String()
}

func (st *textBridgeStreamState) feedChunk(sseChunk string) string {
	norm := strings.ReplaceAll(sseChunk, "\r\n", "\n")
	blocks := strings.Split(norm, "\n\n")
	var out strings.Builder
	for _, blk := range blocks {
		trimmed := strings.TrimSpace(blk)
		if trimmed == "" {
			continue
		}
		switch st.clientProto {
		case "Responses":
			out.WriteString(st.processResponsesBlock(trimmed))
		case "Anthropic":
			out.WriteString(st.processAnthropicBlock(trimmed))
		default:
			out.WriteString(st.processOpenAIBlock(trimmed))
		}
	}
	return out.String()
}

func (st *textBridgeStreamState) flush() string {
	var out strings.Builder
	leftover := st.drainUnclosed()
	switch st.clientProto {
	case "Responses":
		if leftover != "" {
			out.WriteString(st.buildResponsesTextDelta(leftover))
		}
		if len(st.pendingCalls) > 0 {
			out.WriteString(st.emitPendingResponsesCalls())
		}
	case "Anthropic":
		if leftover != "" {
			out.WriteString(st.buildAnthropicTextDelta(leftover))
		}
		if len(st.pendingCalls) > 0 {
			out.WriteString(st.emitPendingAnthropicCalls())
		}
	default:
		if leftover != "" {
			out.WriteString(st.buildOpenAITextDelta(leftover))
		}
	}
	return out.String()
}

func splitSSEBlockLines(block string) (evName string, payload string, hasData bool) {
	var dataParts []string
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(line, "event:") {
			evName = strings.TrimSpace(line[6:])
		} else if strings.HasPrefix(line, "data:") {
			hasData = true
			dataParts = append(dataParts, strings.TrimSpace(line[5:]))
		}
	}
	return evName, strings.Join(dataParts, "\n"), hasData
}

// ---- OpenAI Chat SSE 合成 ----

func (st *textBridgeStreamState) processOpenAIBlock(block string) string {
	_, payload, hasData := splitSSEBlockLines(block)
	if !hasData || payload == "" {
		return block + "\n\n"
	}
	if payload == "[DONE]" {
		var sb strings.Builder
		if leftover := st.drainUnclosed(); leftover != "" {
			sb.WriteString(st.buildOpenAITextDelta(leftover))
		}
		sb.WriteString("data: [DONE]\n\n")
		return sb.String()
	}

	var root map[string]any
	if err := unmarshalJSON([]byte(payload), &root); err != nil || root == nil {
		return block + "\n\n"
	}
	if id := strVal(root["id"]); id != "" {
		st.lastChunkID = id
	}
	if m := strVal(root["model"]); m != "" {
		st.lastModel = m
	}
	if c, has := root["created"]; has {
		st.lastCreated = c
	}

	choices, ok := root["choices"].([]any)
	if !ok || len(choices) == 0 {
		return block + "\n\n"
	}
	ch0, ok := choices[0].(map[string]any)
	if !ok {
		return block + "\n\n"
	}
	delta, _ := ch0["delta"].(map[string]any)
	fr, _ := ch0["finish_reason"].(string)

	var sb strings.Builder
	contentStr, hasContent := "", false
	if delta != nil {
		if c, ok := delta["content"].(string); ok {
			contentStr = c
			hasContent = true
		}
	}

	if hasContent && contentStr != "" {
		emitText, newCalls := st.pushText(contentStr)
		// 如果本帧既携带 content 又带 finish_reason，需要把缓冲刷干净
		if fr != "" {
			emitText += st.drainUnclosed()
		}
		if emitText != "" {
			delta["content"] = emitText
			// 若后面紧跟工具调用，则本帧暂不带 finish_reason
			if len(newCalls) > 0 && fr != "" {
				ch0["finish_reason"] = nil
			}
			if b, err := marshalNoEscape(root); err == nil {
				sb.WriteString("data: ")
				sb.Write(b)
				sb.WriteString("\n\n")
			}
		} else if len(delta) > 1 || (fr != "" && len(newCalls) == 0) {
			delete(delta, "content")
			if st.emittedAnyCall && fr == "stop" {
				ch0["finish_reason"] = "tool_calls"
			}
			if len(delta) > 0 || ch0["finish_reason"] != nil {
				if b, err := marshalNoEscape(root); err == nil {
					sb.WriteString("data: ")
					sb.Write(b)
					sb.WriteString("\n\n")
				}
			}
		}
		for _, c := range newCalls {
			st.emittedAnyCall = true
			st.emittedCalls = append(st.emittedCalls, c)
			sb.WriteString(st.buildOpenAIToolCallChunk(c))
		}
		if len(newCalls) > 0 && fr != "" {
			sb.WriteString(st.buildOpenAIFinishChunk("tool_calls"))
		}
		return sb.String()
	}

	// 无文本内容但收到 finish_reason
	if fr != "" {
		if leftover := st.drainUnclosed(); leftover != "" {
			sb.WriteString(st.buildOpenAITextDelta(leftover))
		}
		if st.emittedAnyCall && fr == "stop" {
			ch0["finish_reason"] = "tool_calls"
			if b, err := marshalNoEscape(root); err == nil {
				sb.WriteString("data: ")
				sb.Write(b)
				sb.WriteString("\n\n")
				return sb.String()
			}
		}
	}
	sb.WriteString(block)
	sb.WriteString("\n\n")
	return sb.String()
}

func (st *textBridgeStreamState) buildOpenAITextDelta(text string) string {
	chunk := map[string]any{
		"id":      orNonEmpty(st.lastChunkID, "chatcmpl-"+randHex(8)),
		"object":  "chat.completion.chunk",
		"created": st.lastCreated,
		"model":   st.lastModel,
		"choices": []any{
			map[string]any{
				"index":         0,
				"delta":         map[string]any{"content": text},
				"finish_reason": nil,
			},
		},
	}
	b, _ := marshalNoEscape(chunk)
	return "data: " + string(b) + "\n\n"
}

func (st *textBridgeStreamState) buildOpenAIToolCallChunk(call SynthesizedCall) string {
	idx := st.nextToolIdx
	st.nextToolIdx++
	chunk := map[string]any{
		"id":      orNonEmpty(st.lastChunkID, "chatcmpl-"+randHex(8)),
		"object":  "chat.completion.chunk",
		"created": st.lastCreated,
		"model":   st.lastModel,
		"choices": []any{
			map[string]any{
				"index": 0,
				"delta": map[string]any{
					"tool_calls": []any{
						map[string]any{
							"index": idx,
							"id":    call.ID,
							"type":  "function",
							"function": map[string]any{
								"name":      call.Name,
								"arguments": call.ArgsJSON,
							},
						},
					},
				},
				"finish_reason": nil,
			},
		},
	}
	b, _ := marshalNoEscape(chunk)
	return "data: " + string(b) + "\n\n"
}

func (st *textBridgeStreamState) buildOpenAIFinishChunk(reason string) string {
	chunk := map[string]any{
		"id":      orNonEmpty(st.lastChunkID, "chatcmpl-"+randHex(8)),
		"object":  "chat.completion.chunk",
		"created": st.lastCreated,
		"model":   st.lastModel,
		"choices": []any{
			map[string]any{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": reason,
			},
		},
	}
	b, _ := marshalNoEscape(chunk)
	return "data: " + string(b) + "\n\n"
}

// ---- Responses SSE 合成 ----

func (st *textBridgeStreamState) processResponsesBlock(block string) string {
	evName, payload, hasData := splitSSEBlockLines(block)
	if !hasData || payload == "" || payload == "[DONE]" {
		return block + "\n\n"
	}
	var root map[string]any
	if err := unmarshalJSON([]byte(payload), &root); err != nil || root == nil {
		return block + "\n\n"
	}
	evType := strings.TrimSpace(strVal(root["type"]))
	if evType == "" {
		evType = evName
	}

	if oi, ok := toIntVal(root["output_index"]); ok && oi+1 > st.nextOutputIdx {
		st.nextOutputIdx = oi + 1
	}

	switch evType {
	case "response.output_text.delta":
		deltaStr, _ := root["delta"].(string)
		emitText, newCalls := st.pushText(deltaStr)
		if len(newCalls) > 0 {
			st.emittedAnyCall = true
			st.emittedCalls = append(st.emittedCalls, newCalls...)
			st.pendingCalls = append(st.pendingCalls, newCalls...)
		}
		if emitText == "" {
			return ""
		}
		root["delta"] = emitText
		return formatSSEBlock(evName, root)

	case "response.output_text.done":
		var sb strings.Builder
		if leftover := st.drainUnclosed(); leftover != "" {
			sb.WriteString(st.buildResponsesTextDelta(leftover))
		}
		if txt, ok := root["text"].(string); ok && strings.Contains(txt, textCallOpenTag) {
			clean, calls := ExtractTextToolCalls(txt)
			if len(calls) > 0 && len(st.emittedCalls) == 0 {
				st.emittedAnyCall = true
				st.emittedCalls = append(st.emittedCalls, calls...)
				st.pendingCalls = append(st.pendingCalls, calls...)
			}
			root["text"] = clean
		}
		sb.WriteString(formatSSEBlock(evName, root))
		return sb.String()

	case "response.content_part.done":
		if part, ok := root["part"].(map[string]any); ok {
			if txt, ok := part["text"].(string); ok && strings.Contains(txt, textCallOpenTag) {
				clean, _ := ExtractTextToolCalls(txt)
				part["text"] = clean
			}
		}
		return formatSSEBlock(evName, root)

	case "response.output_item.done":
		var sb strings.Builder
		if item, ok := root["item"].(map[string]any); ok && strings.EqualFold(strVal(item["type"]), "message") {
			if parts, ok := item["content"].([]any); ok {
				for _, p := range parts {
					if pm, ok := p.(map[string]any); ok {
						if txt, ok := pm["text"].(string); ok && strings.Contains(txt, textCallOpenTag) {
							clean, _ := ExtractTextToolCalls(txt)
							pm["text"] = clean
						}
					}
				}
			}
		}
		sb.WriteString(formatSSEBlock(evName, root))
		if len(st.pendingCalls) > 0 {
			sb.WriteString(st.emitPendingResponsesCalls())
		}
		return sb.String()

	case "response.completed", "response.incomplete":
		var sb strings.Builder
		if leftover := st.drainUnclosed(); leftover != "" {
			sb.WriteString(st.buildResponsesTextDelta(leftover))
		}
		if len(st.pendingCalls) > 0 {
			sb.WriteString(st.emitPendingResponsesCalls())
		}
		if respObj, ok := root["response"].(map[string]any); ok {
			if !synthesizeResponsesOutputObj(respObj) && len(st.emittedCalls) > 0 {
				// 若上游未在 completed.output 中包含原始文本，确保补齐合成的 function_call 条目
				outputs, _ := respObj["output"].([]any)
				for _, c := range st.emittedCalls {
					outputs = append(outputs, map[string]any{
						"type":      "function_call",
						"id":        "fc_" + randHex(16),
						"call_id":   c.ID,
						"status":    "completed",
						"name":      c.Name,
						"arguments": c.ArgsJSON,
					})
				}
				respObj["output"] = outputs
			}
		}
		sb.WriteString(formatSSEBlock(evName, root))
		return sb.String()
	}

	return block + "\n\n"
}

func (st *textBridgeStreamState) buildResponsesTextDelta(text string) string {
	return formatSSEBlock("response.output_text.delta", map[string]any{
		"type":  "response.output_text.delta",
		"delta": text,
	})
}

func (st *textBridgeStreamState) emitPendingResponsesCalls() string {
	calls := st.pendingCalls
	st.pendingCalls = nil
	var sb strings.Builder
	for _, c := range calls {
		outIdx := st.nextOutputIdx
		st.nextOutputIdx++
		itemID := "fc_" + randHex(16)
		addedItem := map[string]any{
			"type":      "function_call",
			"id":        itemID,
			"call_id":   c.ID,
			"status":    "in_progress",
			"name":      c.Name,
			"arguments": "",
		}
		sb.WriteString(formatSSEBlock("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": outIdx,
			"item":         addedItem,
		}))
		sb.WriteString(formatSSEBlock("response.function_call_arguments.delta", map[string]any{
			"type":         "response.function_call_arguments.delta",
			"item_id":      itemID,
			"output_index": outIdx,
			"delta":        c.ArgsJSON,
		}))
		sb.WriteString(formatSSEBlock("response.function_call_arguments.done", map[string]any{
			"type":         "response.function_call_arguments.done",
			"item_id":      itemID,
			"output_index": outIdx,
			"name":         c.Name,
			"arguments":    c.ArgsJSON,
		}))
		doneItem := map[string]any{
			"type":      "function_call",
			"id":        itemID,
			"call_id":   c.ID,
			"status":    "completed",
			"name":      c.Name,
			"arguments": c.ArgsJSON,
		}
		sb.WriteString(formatSSEBlock("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": outIdx,
			"item":         doneItem,
		}))
	}
	return sb.String()
}

// ---- Anthropic Messages SSE 合成 ----

func (st *textBridgeStreamState) processAnthropicBlock(block string) string {
	evName, payload, hasData := splitSSEBlockLines(block)
	if !hasData || payload == "" {
		return block + "\n\n"
	}
	var root map[string]any
	if err := unmarshalJSON([]byte(payload), &root); err != nil || root == nil {
		return block + "\n\n"
	}
	evType := strings.TrimSpace(strVal(root["type"]))
	if evType == "" {
		evType = evName
	}

	switch evType {
	case "content_block_start":
		if idx, ok := toIntVal(root["index"]); ok {
			if idx > st.maxBlockIndex {
				st.maxBlockIndex = idx
			}
			if cb, ok := root["content_block"].(map[string]any); ok && strings.EqualFold(strVal(cb["type"]), "text") {
				st.openTextBlkIdx = idx
			}
		}
		return block + "\n\n"

	case "content_block_delta":
		delta, ok := root["delta"].(map[string]any)
		if !ok || !strings.EqualFold(strVal(delta["type"]), "text_delta") {
			return block + "\n\n"
		}
		txt, _ := delta["text"].(string)
		emitText, newCalls := st.pushText(txt)
		if len(newCalls) > 0 {
			st.emittedAnyCall = true
			st.emittedCalls = append(st.emittedCalls, newCalls...)
			st.pendingCalls = append(st.pendingCalls, newCalls...)
		}
		if emitText == "" {
			return ""
		}
		delta["text"] = emitText
		return formatSSEBlock(evName, root)

	case "content_block_stop":
		var sb strings.Builder
		idx, _ := toIntVal(root["index"])
		if idx == st.openTextBlkIdx {
			if leftover := st.drainUnclosed(); leftover != "" {
				sb.WriteString(st.buildAnthropicTextDelta(leftover))
			}
			st.openTextBlkIdx = -1
		}
		sb.WriteString(block)
		sb.WriteString("\n\n")
		if len(st.pendingCalls) > 0 {
			sb.WriteString(st.emitPendingAnthropicCalls())
		}
		return sb.String()

	case "message_delta":
		var sb strings.Builder
		if leftover := st.drainUnclosed(); leftover != "" {
			sb.WriteString(st.buildAnthropicTextDelta(leftover))
		}
		if len(st.pendingCalls) > 0 {
			if st.openTextBlkIdx >= 0 {
				sb.WriteString(formatSSEBlock("content_block_stop", map[string]any{
					"type":  "content_block_stop",
					"index": st.openTextBlkIdx,
				}))
				st.openTextBlkIdx = -1
			}
			sb.WriteString(st.emitPendingAnthropicCalls())
		}
		if st.emittedAnyCall {
			if delta, ok := root["delta"].(map[string]any); ok {
				if sr := strVal(delta["stop_reason"]); sr == "" || sr == "end_turn" {
					delta["stop_reason"] = "tool_use"
				}
			}
		}
		sb.WriteString(formatSSEBlock(evName, root))
		return sb.String()
	}

	return block + "\n\n"
}

func (st *textBridgeStreamState) buildAnthropicTextDelta(text string) string {
	idx := st.openTextBlkIdx
	if idx < 0 {
		idx = 0
	}
	return formatSSEBlock("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": idx,
		"delta": map[string]any{"type": "text_delta", "text": text},
	})
}

func (st *textBridgeStreamState) emitPendingAnthropicCalls() string {
	calls := st.pendingCalls
	st.pendingCalls = nil
	var sb strings.Builder
	for _, c := range calls {
		st.maxBlockIndex++
		idx := st.maxBlockIndex
		toolID := "toolu_" + randHex(12)
		sb.WriteString(formatSSEBlock("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": idx,
			"content_block": map[string]any{
				"type":  "tool_use",
				"id":    toolID,
				"name":  c.Name,
				"input": map[string]any{},
			},
		}))
		sb.WriteString(formatSSEBlock("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": idx,
			"delta": map[string]any{
				"type":         "input_json_delta",
				"partial_json": c.ArgsJSON,
			},
		}))
		sb.WriteString(formatSSEBlock("content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": idx,
		}))
	}
	return sb.String()
}

func formatSSEBlock(evName string, obj map[string]any) string {
	b, _ := marshalNoEscape(obj)
	if strings.TrimSpace(evName) != "" {
		return "event: " + evName + "\ndata: " + string(b) + "\n\n"
	}
	return "data: " + string(b) + "\n\n"
}

func toIntVal(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		return int(t), true
	case json.Number:
		i, err := t.Int64()
		return int(i), err == nil
	default:
		return 0, false
	}
}

func orNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
