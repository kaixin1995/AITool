package virtualizer

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

const (
	maxToolNameLen    = 64
	mcpWorkspacePfx   = "mcp__workspace__"
)

var (
	reValidToolName   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	reUnsafeToolChars = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
)

// claudeOfficialBuiltinNames Claude Code 官方内置工具名集合（已为此名时无需再加 mcp__ 前缀）。
var claudeOfficialBuiltinNames = map[string]bool{
	"Bash": true, "Read": true, "Edit": true, "Write": true,
	"Glob": true, "Grep": true, "Skill": true, "Task": true,
	"WebFetch": true, "WebSearch": true, "TodoWrite": true, "NotebookEdit": true,
	"MultiEdit": true, "LS": true, "Agent": true,
}

type toolSpec struct {
	name  string
	props map[string]any
}

// virtualizeRequestTools 按有效模式对请求中的自定义函数工具、tool_choice 及历史消息调用轨迹执行一致性正向映射。
func virtualizeRequestTools(
	root map[string]any,
	clientProto, emulation, mode string,
) (changed bool, fwd map[string]string, rev map[string]string) {
	specs := collectRequestToolSpecs(root, clientProto)
	if len(specs) == 0 {
		return false, nil, nil
	}

	// 收集已有原始名称，防映射碰撞
	origSet := make(map[string]bool, len(specs))
	for _, sp := range specs {
		origSet[sp.name] = true
	}

	taken := make(map[string]bool, len(specs))
	fwd = make(map[string]string)
	rev = make(map[string]string)

	for _, sp := range specs {
		orig := sp.name
		if orig == "" {
			continue
		}
		if _, already := fwd[orig]; already {
			continue
		}
		mapped := computeMappedToolName(sp, mode, origSet, taken)
		taken[mapped] = true
		if mapped != orig {
			fwd[orig] = mapped
			rev[mapped] = orig
		}
	}

	if len(fwd) == 0 {
		return false, nil, nil
	}
	if applyToolNameMapToRequest(root, clientProto, fwd) {
		changed = true
	}
	_ = emulation
	return changed, fwd, rev
}

func computeMappedToolName(sp toolSpec, mode string, origSet, taken map[string]bool) string {
	orig := sp.name
	switch mode {
	case ToolModeOfficialShadow:
		if claudeOfficialBuiltinNames[orig] && reValidToolName.MatchString(orig) && !taken[orig] {
			return orig
		}
		if shadow := matchOfficialShadowName(sp); shadow != "" && !taken[shadow] && (!origSet[shadow] || shadow == orig) {
			return shadow
		}
		if strings.HasPrefix(orig, "mcp__") && reValidToolName.MatchString(orig) && !taken[orig] {
			return orig
		}
		return makeUniqueSafeToolName(mcpWorkspacePfx+sanitizeToolIdent(orig), orig, taken)

	case ToolModeMcpNamespace:
		if strings.HasPrefix(orig, "mcp__") && reValidToolName.MatchString(orig) && !taken[orig] {
			return orig
		}
		return makeUniqueSafeToolName(mcpWorkspacePfx+sanitizeToolIdent(orig), orig, taken)

	default: // ToolModeStandard：仅在含非法字符或超过 64 字符时做安全转义
		if reValidToolName.MatchString(orig) && !taken[orig] {
			return orig
		}
		return makeUniqueSafeToolName(sanitizeToolIdent(orig), orig, taken)
	}
}

func matchOfficialShadowName(sp toolSpec) string {
	low := strings.ToLower(strings.TrimSpace(sp.name))
	hasProp := func(k string) bool {
		if sp.props == nil {
			return false
		}
		_, ok := sp.props[k]
		return ok
	}
	switch low {
	case "pwsh", "bash", "shell", "run_terminal_cmd", "run_command", "exec_command":
		if hasProp("command") {
			return "Bash"
		}
	case "read", "read_file":
		if hasProp("file_path") {
			return "Read"
		}
	case "edit", "edit_file":
		if hasProp("file_path") && hasProp("old_string") {
			return "Edit"
		}
	case "write", "write_file":
		if hasProp("file_path") && hasProp("content") {
			return "Write"
		}
	case "glob":
		if hasProp("pattern") {
			return "Glob"
		}
	case "grep":
		if hasProp("pattern") {
			return "Grep"
		}
	}
	return ""
}

func sanitizeToolIdent(name string) string {
	s := reUnsafeToolChars.ReplaceAllString(strings.TrimSpace(name), "_")
	s = strings.Trim(s, "_")
	if s == "" {
		return "tool"
	}
	return s
}

func makeUniqueSafeToolName(candidate, orig string, taken map[string]bool) string {
	sum := sha256.Sum256([]byte(orig))
	hash8 := hex.EncodeToString(sum[:4])
	base := candidate
	if len(base) > maxToolNameLen {
		base = base[:maxToolNameLen-9] + "_" + hash8
	}
	if !taken[base] {
		return base
	}
	// 发生碰撞时附加确定性短哈希
	if len(base) > maxToolNameLen-9 {
		base = base[:maxToolNameLen-9]
	}
	cand := base + "_" + hash8
	for i := 1; taken[cand]; i++ {
		suf := "_" + hash8[:6] + string(rune('a'+(i%26)))
		trim := base
		if len(trim)+len(suf) > maxToolNameLen {
			trim = trim[:maxToolNameLen-len(suf)]
		}
		cand = trim + suf
	}
	return cand
}

func collectRequestToolSpecs(root map[string]any, clientProto string) []toolSpec {
	var specs []toolSpec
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
				var props map[string]any
				if params, ok := tm["parameters"].(map[string]any); ok {
					props, _ = params["properties"].(map[string]any)
				}
				specs = append(specs, toolSpec{name: name, props: props})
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
				var props map[string]any
				if schema, ok := tm["input_schema"].(map[string]any); ok {
					props, _ = schema["properties"].(map[string]any)
				}
				specs = append(specs, toolSpec{name: name, props: props})
			}
		}
	default: // OpenAI Chat
		if tools, ok := root["tools"].([]any); ok {
			for _, item := range tools {
				tm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if !strings.EqualFold(strings.TrimSpace(strVal(tm["type"])), "function") {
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
				var props map[string]any
				if params, ok := fn["parameters"].(map[string]any); ok {
					props, _ = params["properties"].(map[string]any)
				}
				specs = append(specs, toolSpec{name: name, props: props})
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
				var props map[string]any
				if params, ok := fn["parameters"].(map[string]any); ok {
					props, _ = params["properties"].(map[string]any)
				}
				specs = append(specs, toolSpec{name: name, props: props})
			}
		}
	}
	return specs
}

func applyToolNameMapToRequest(root map[string]any, clientProto string, fwd map[string]string) bool {
	changed := false
	remap := func(m map[string]any, key string) {
		if m == nil {
			return
		}
		if cur, ok := m[key].(string); ok {
			if next, exists := fwd[cur]; exists && next != cur {
				m[key] = next
				changed = true
			}
		}
	}

	switch clientProto {
	case "Responses":
		if tools, ok := root["tools"].([]any); ok {
			for _, item := range tools {
				if tm, ok := item.(map[string]any); ok {
					typ := strings.ToLower(strings.TrimSpace(strVal(tm["type"])))
					if typ == "function" || typ == "custom" {
						remap(tm, "name")
					}
				}
			}
		}
		if tc, ok := root["tool_choice"].(map[string]any); ok {
			typ := strings.ToLower(strings.TrimSpace(strVal(tc["type"])))
			if typ == "function" || typ == "custom" {
				remap(tc, "name")
			}
		}
		if inputs, ok := root["input"].([]any); ok {
			for _, item := range inputs {
				im, ok := item.(map[string]any)
				if !ok {
					continue
				}
				typ := strings.ToLower(strings.TrimSpace(strVal(im["type"])))
				if typ == "function_call" || typ == "custom_tool_call" {
					remap(im, "name")
				}
			}
		}

	case "Anthropic":
		if tools, ok := root["tools"].([]any); ok {
			for _, item := range tools {
				if tm, ok := item.(map[string]any); ok && isAnthropicCustomTool(tm) {
					remap(tm, "name")
				}
			}
		}
		if tc, ok := root["tool_choice"].(map[string]any); ok {
			if strings.EqualFold(strings.TrimSpace(strVal(tc["type"])), "tool") {
				remap(tc, "name")
			}
		}
		if msgs, ok := root["messages"].([]any); ok {
			for _, item := range msgs {
				mm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if parts, ok := mm["content"].([]any); ok {
					for _, p := range parts {
						if pm, ok := p.(map[string]any); ok && strings.EqualFold(strVal(pm["type"]), "tool_use") {
							remap(pm, "name")
						}
					}
				}
			}
		}

	default: // OpenAI Chat
		if tools, ok := root["tools"].([]any); ok {
			for _, item := range tools {
				if tm, ok := item.(map[string]any); ok {
					if fn, ok := tm["function"].(map[string]any); ok {
						remap(fn, "name")
					}
				}
			}
		}
		if funcs, ok := root["functions"].([]any); ok {
			for _, item := range funcs {
				if fn, ok := item.(map[string]any); ok {
					remap(fn, "name")
				}
			}
		}
		if tc, ok := root["tool_choice"].(map[string]any); ok {
			if fn, ok := tc["function"].(map[string]any); ok {
				remap(fn, "name")
			}
		}
		if fc, ok := root["function_call"].(map[string]any); ok {
			remap(fc, "name")
		}
		if msgs, ok := root["messages"].([]any); ok {
			for _, item := range msgs {
				mm, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if tcs, ok := mm["tool_calls"].([]any); ok {
					for _, tc := range tcs {
						if tcm, ok := tc.(map[string]any); ok {
							if fn, ok := tcm["function"].(map[string]any); ok {
								remap(fn, "name")
							}
						}
					}
				}
				if fc, ok := mm["function_call"].(map[string]any); ok {
					remap(fc, "name")
				}
				role := strings.ToLower(strings.TrimSpace(strVal(mm["role"])))
				if role == "tool" || role == "function" {
					remap(mm, "name")
				}
			}
		}
	}

	return changed
}

// RewriteResponseJSON 对客户端协议的非流式响应 JSON 执行逆向工具名还原或纯正文工具桥合成。
func (s *Session) RewriteResponseJSON(body []byte) []byte {
	if s == nil || !s.Active() || len(body) == 0 {
		return body
	}
	if s.TextBridge {
		return synthesizeTextBridgeResponseJSON(body, s.ClientProtocol)
	}
	if len(s.ReverseToolMap) == 0 {
		return body
	}
	// 快速子串预检
	bodyStr := string(body)
	matched := false
	for k := range s.ReverseToolMap {
		if strings.Contains(bodyStr, k) {
			matched = true
			break
		}
	}
	if !matched {
		return body
	}

	var root map[string]any
	if err := unmarshalJSON(body, &root); err != nil || root == nil {
		return body
	}
	if !reverseToolNamesInResponseObj(root, s.ClientProtocol, s.ReverseToolMap) {
		return body
	}
	out, err := marshalNoEscape(root)
	if err != nil {
		return body
	}
	return out
}

func reverseToolNamesInResponseObj(root map[string]any, clientProto string, rev map[string]string) bool {
	changed := false
	restore := func(m map[string]any, key string) {
		if m == nil {
			return
		}
		if cur, ok := m[key].(string); ok {
			if orig, exists := rev[cur]; exists && orig != cur {
				m[key] = orig
				changed = true
			}
		}
	}

	switch clientProto {
	case "Responses":
		restoreOutputItems := func(arr []any) {
			for _, it := range arr {
				im, ok := it.(map[string]any)
				if !ok {
					continue
				}
				typ := strings.ToLower(strings.TrimSpace(strVal(im["type"])))
				if typ == "function_call" || typ == "custom_tool_call" {
					restore(im, "name")
				}
			}
		}
		if outArr, ok := root["output"].([]any); ok {
			restoreOutputItems(outArr)
		}
		if item, ok := root["item"].(map[string]any); ok {
			typ := strings.ToLower(strings.TrimSpace(strVal(item["type"])))
			if typ == "function_call" || typ == "custom_tool_call" {
				restore(item, "name")
			}
		}
		if respObj, ok := root["response"].(map[string]any); ok {
			if outArr, ok := respObj["output"].([]any); ok {
				restoreOutputItems(outArr)
			}
		}

	case "Anthropic":
		if content, ok := root["content"].([]any); ok {
			for _, blk := range content {
				if bm, ok := blk.(map[string]any); ok && strings.EqualFold(strVal(bm["type"]), "tool_use") {
					restore(bm, "name")
				}
			}
		}
		if cb, ok := root["content_block"].(map[string]any); ok && strings.EqualFold(strVal(cb["type"]), "tool_use") {
			restore(cb, "name")
		}

	default: // OpenAI Chat
		if choices, ok := root["choices"].([]any); ok {
			for _, ch := range choices {
				cm, ok := ch.(map[string]any)
				if !ok {
					continue
				}
				for _, field := range []string{"message", "delta"} {
					obj, ok := cm[field].(map[string]any)
					if !ok {
						continue
					}
					if tcs, ok := obj["tool_calls"].([]any); ok {
						for _, tc := range tcs {
							if tcm, ok := tc.(map[string]any); ok {
								if fn, ok := tcm["function"].(map[string]any); ok {
									restore(fn, "name")
								}
							}
						}
					}
					if fc, ok := obj["function_call"].(map[string]any); ok {
						restore(fc, "name")
					}
				}
			}
		}
	}
	return changed
}

// StreamRewriter 流式客户端 SSE 块的统一逆映射/合成器。
type StreamRewriter struct {
	session *Session
	tbState *textBridgeStreamState
}

// NewStreamRewriter 为活跃的虚拟化会话创建流式 SSE 改写状态机。
func (s *Session) NewStreamRewriter() *StreamRewriter {
	if s == nil || !s.Active() {
		return nil
	}
	rw := &StreamRewriter{session: s}
	if s.TextBridge {
		rw.tbState = newTextBridgeStreamState(s.ClientProtocol)
	}
	return rw
}

// FeedChunk 消费一段发往客户端的 SSE 文本块（可能含 1..N 个 \n\n 事件块），返回改写后的 SSE 文本块。
func (r *StreamRewriter) FeedChunk(sseChunk string) string {
	if r == nil || sseChunk == "" {
		return sseChunk
	}
	if r.tbState != nil {
		return r.tbState.feedChunk(sseChunk)
	}
	return r.rewriteToolNamesInSSEChunk(sseChunk)
}

// Flush 流收尾前刷出任何未闭合的滑动窗口残留文本，确保绝不吞字。
func (r *StreamRewriter) Flush() string {
	if r == nil || r.tbState == nil {
		return ""
	}
	return r.tbState.flush()
}

func (r *StreamRewriter) rewriteToolNamesInSSEChunk(sseChunk string) string {
	rev := r.session.ReverseToolMap
	if len(rev) == 0 {
		return sseChunk
	}
	// 热路径快速预检：不含任何待还原工具名时零解析原样透传
	matched := false
	for k := range rev {
		if strings.Contains(sseChunk, k) {
			matched = true
			break
		}
	}
	if !matched {
		return sseChunk
	}

	norm := strings.ReplaceAll(sseChunk, "\r\n", "\n")
	blocks := strings.Split(norm, "\n\n")
	var sb strings.Builder
	for _, blk := range blocks {
		trimmedBlk := strings.TrimSpace(blk)
		if trimmedBlk == "" {
			continue
		}
		rewritten := r.rewriteSingleSSEBlock(trimmedBlk)
		sb.WriteString(rewritten)
		sb.WriteString("\n\n")
	}
	return sb.String()
}

func (r *StreamRewriter) rewriteSingleSSEBlock(block string) string {
	lines := strings.Split(block, "\n")
	var eventLines []string
	var dataParts []string
	for _, line := range lines {
		if strings.HasPrefix(line, "data:") {
			dataParts = append(dataParts, strings.TrimSpace(line[5:]))
		} else {
			eventLines = append(eventLines, line)
		}
	}
	if len(dataParts) == 0 {
		return block
	}
	payload := strings.Join(dataParts, "\n")
	if payload == "" || payload == "[DONE]" {
		return block
	}
	var root map[string]any
	if err := unmarshalJSON([]byte(payload), &root); err != nil || root == nil {
		return block
	}
	if !reverseToolNamesInResponseObj(root, r.session.ClientProtocol, r.session.ReverseToolMap) {
		return block
	}
	outBytes, err := marshalNoEscape(root)
	if err != nil {
		return block
	}
	var out strings.Builder
	for _, el := range eventLines {
		out.WriteString(el)
		out.WriteByte('\n')
	}
	out.WriteString("data: ")
	out.Write(outBytes)
	return out.String()
}
