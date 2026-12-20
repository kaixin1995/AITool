// Package workbuddy 实现 WorkBuddy（腾讯 CodeBuddy CN / WorkBuddy AI 国际版）渠道协议适配器：
// 对齐 magpie-plugins/packages/workbuddy v0.2.50：
//   - 已知被拒提示词等价替换 + 计费头剥离 + DeepSeek Harness 名称安全脱敏
//   - reasoning_content / reasoning_details → reasoning（WorkBuddy 仅读 reasoning）
//   - kimi-k3.1-pro 纯工具调用轮次空 content 补单空格
//   - max_completion_tokens → max_tokens / developer → system / 首条补默认 system
//   - tool_choice 规整为字符串形态 / "none" 移除 tools
//   - fitTools 工具名与 JSON Schema 净化 + 响应侧逆映射
//   - 确定性 X-Conversation-ID / X-Conversation-Request-ID / X-Root-Request-ID / X-Request-ID
//   - WorkBuddy AI（国际版）extra_vars.growthEvent + initiator:"user"
//   - 400 拒绝恢复（11128 逗号停顿 / system 转 user、工具结果后接 user 补空 assistant）
//   - 响应 / SSE 清理（剔除空 delta.tool_calls:[] 与空 finish_reason:""、剥离 content_filter 固定拒绝词）
package workbuddy

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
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

const (
	defaultSystemPrompt = "You are a helpful assistant."
	growthSendEventCode = "chat_request_send"
)

var (
	reBillingHeader = regexp.MustCompile(`(?i)x-anthropic-billing-header:[^\n]*\n?`)
	reClaudeCode    = regexp.MustCompile(`(?i)You are Claude Code, Anthropic['’]s official CLI for Claude`)
	rePRBranch      = regexp.MustCompile(`(?i)Main branch \(you will usually use this for PRs\)`)
	reCodexCli      = regexp.MustCompile(`(?i)Codex CLI is an open source project led by OpenAI\.`)
	reDeepSeek      = regexp.MustCompile(`(?i)You are an AI agent powered by DeepSeek Harness\.?`)
	reWebGUI        = regexp.MustCompile(`(?i)Web GUI whose URL the runtime context names\.\s+When the user refers`)

	// hideDsh（对齐 magpie-plugins HIDE_DSH）
	reDSHLineOpener   = regexp.MustCompile(`You are an AI agent,? powered by DeepSeek Harness\.?`)
	reDSHLineWebGUI   = regexp.MustCompile(`DeepSeek Harness (Web GUI)`)
	reDSHLineCheckout = regexp.MustCompile(`DeepSeek Harness (implementation checkout)`)
	reDSHLineItself   = regexp.MustCompile(`\bDSH itself\b`)

	// OPENERS（对齐 magpie-plugins commaPaused）
	reOpeners = regexp.MustCompile(`(?i)(You are (?:an?|the) [^\n.,;:!?]{1,80}? (?:agent|assistant)) (powered by|running on|running in|built on|based on)\b`)

	// 400 拒绝检测
	reRefusedChannel    = regexp.MustCompile(`(?i)unapproved channel|illegal api invocation|"code"\s*:\s*"?11128(?:\D|$)`)
	reAfterToolsRefused = regexp.MustCompile(`(?i)"code"\s*:\s*"?11153(?:\D|$)|function response turn|tool.*must be followed|expected.*assistant.*after.*tool|invalid.*role.*sequence|user.*after.*tool`)
)

// RequestOptions 控制 WorkBuddy 渠道请求适配行为。
type RequestOptions struct {
	// IsGlobal 为 true 时表示 WorkBuddy AI 国际版（www.workbuddy.ai），注入 extra_vars.growthEvent + initiator。
	IsGlobal bool
	// HideDeepSeekHarness 对 system/tool description 及 dsh 固定行脱敏 DeepSeek Harness 名称（不碰路径与 tool 结果）。
	HideDeepSeekHarness bool
	// Headers 可选：若提供则基于消息锚点与 X-User-Id 派生确定性会话/轮次/消息 ID 头。
	Headers http.Header
}

// PreparedRequest 渠道请求适配结果。
type PreparedRequest struct {
	Body          []byte
	ToolNameMap   map[string]string // safeName -> originalName
	IsChatRequest bool
}

// IsWorkBuddyChannel 判断渠道名是否属于 WorkBuddy（CN 或 国际版）。
func IsWorkBuddyChannel(channel string) bool {
	c := strings.ToLower(strings.TrimSpace(channel))
	return c == "workbuddy" || c == "workbuddy-ai" || c == "workbuddy-global" || c == "workbuddy-cn"
}

// IsWorkBuddyGlobalChannel 判断渠道名是否属于 WorkBuddy AI 国际版。
func IsWorkBuddyGlobalChannel(channel string) bool {
	c := strings.ToLower(strings.TrimSpace(channel))
	return c == "workbuddy-ai" || c == "workbuddy-global"
}

// Rewrite 对 OpenAI Chat Completions 请求体执行 WorkBuddy 内容适配（兼容旧签名）。
func Rewrite(requestBody []byte) []byte {
	return PrepareRequest(requestBody, RequestOptions{}).Body
}

// PrepareRequest 执行完整的 WorkBuddy 请求体与请求头适配。
func PrepareRequest(requestBody []byte, opts RequestOptions) PreparedRequest {
	if len(bytes.TrimSpace(requestBody)) == 0 {
		return PreparedRequest{Body: requestBody}
	}
	var root map[string]any
	if unmarshalJSON(requestBody, &root) != nil || root == nil {
		return PreparedRequest{Body: requestBody}
	}
	messages, ok := root["messages"].([]any)
	if !ok || len(messages) == 0 {
		return PreparedRequest{Body: requestBody}
	}

	changed := false

	// 1. 先执行 developer -> system，确保原 developer 角色消息也能经过后续被拒提示词替换。
	for _, item := range messages {
		msg, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if role, ok := msg["role"].(string); ok && role == "developer" {
			msg["role"] = "system"
			changed = true
		}
	}

	// 2. 已知被拒提示词替换
	messages, msgChanged := unflagMessages(messages)
	changed = changed || msgChanged

	// 3. 助手历史消息 reasoning_content / reasoning_details -> reasoning
	if asReasoning(messages) {
		changed = true
	}

	// 4. max_completion_tokens -> max_tokens
	if maxComp, hasComp := root["max_completion_tokens"]; hasComp {
		if _, hasMax := root["max_tokens"]; !hasMax {
			root["max_tokens"] = maxComp
		}
		delete(root, "max_completion_tokens")
		changed = true
	}

	// 4.5. 嵌套 reasoning.effort -> reasoning_effort（WorkBuddy /chat/completions 仅认顶层 reasoning_effort）
	if rm, isObj := root["reasoning"].(map[string]any); isObj {
		if eff, isStr := rm["effort"].(string); isStr && strings.TrimSpace(eff) != "" {
			if existing, hasEff := root["reasoning_effort"].(string); !hasEff || strings.TrimSpace(existing) == "" {
				root["reasoning_effort"] = strings.TrimSpace(eff)
			}
		}
		delete(root, "reasoning")
		changed = true
	}

	// 5. 首消息缺失 system 时补默认值
	if len(messages) == 0 || !isSystemMessage(messages[0]) {
		lead := map[string]any{
			"role":    "system",
			"content": defaultSystemPrompt,
		}
		messages = append([]any{lead}, messages...)
		changed = true
	}
	root["messages"] = messages

	// 6. kimi-k3.1-pro 纯工具调用轮次空 content 补单空格
	if callTextOn(root) {
		changed = true
	}

	// 7. 工具名与 JSON Schema 净化（fitTools）
	toolChanged, toolNameMap := fitToolsOn(root)
	if toolChanged {
		changed = true
	}
	if toolChanged || len(toolNameMap) > 0 {
		slog.Default().Debug("workbuddy: sanitized tools",
			"protocol", "workbuddy",
			"stage", "fit_tools",
			"renamed_count", len(toolNameMap),
			"changed", toolChanged,
		)
	}

	// 8. tool_choice 规整
	if normalizeToolChoiceOn(root) {
		changed = true
	}

	// 9. DeepSeek Harness 名称脱敏（对齐 magpie-plugins HIDE_DSH）
	if opts.HideDeepSeekHarness && hideDshOn(root) {
		changed = true
	}

	// 10. 派生确定性会话/轮次/消息 ID 头
	convID := ""
	if opts.Headers != nil {
		convID = attendChatHeaders(opts.Headers, root)
	}

	// 11. WorkBuddy AI（国际版）注入 extra_vars.growthEvent + initiator:"user"
	if opts.IsGlobal && convID != "" {
		if withGrowthOn(root, convID) {
			changed = true
		}
	}

	if !changed {
		return PreparedRequest{
			Body:          requestBody,
			ToolNameMap:   toolNameMap,
			IsChatRequest: true,
		}
	}
	out, err := marshalNoEscape(root)
	if err != nil {
		return PreparedRequest{
			Body:          requestBody,
			ToolNameMap:   toolNameMap,
			IsChatRequest: true,
		}
	}
	return PreparedRequest{
		Body:          out,
		ToolNameMap:   toolNameMap,
		IsChatRequest: true,
	}
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func unflagMessages(messages []any) ([]any, bool) {
	changed := false
	out := make([]any, 0, len(messages))
	for _, item := range messages {
		msg, ok := item.(map[string]any)
		if !ok {
			out = append(out, item)
			continue
		}
		switch content := msg["content"].(type) {
		case string:
			rewritten, hit := unflagText(content)
			if hit {
				changed = true
				if strings.TrimSpace(rewritten) == "" && isSystemMessage(msg) {
					continue
				}
				msg["content"] = rewritten
			}
			out = append(out, msg)
		case []any:
			kept := make([]any, 0, len(content))
			partChanged := false
			for _, p := range content {
				part, ok := p.(map[string]any)
				if !ok {
					kept = append(kept, p)
					continue
				}
				text, isStr := part["text"].(string)
				if !isStr {
					kept = append(kept, part)
					continue
				}
				rewritten, hit := unflagText(text)
				if !hit {
					kept = append(kept, part)
					continue
				}
				partChanged = true
				if strings.TrimSpace(rewritten) != "" {
					clone := make(map[string]any, len(part))
					for k, v := range part {
						clone[k] = v
					}
					clone["text"] = rewritten
					kept = append(kept, clone)
				}
			}
			if partChanged {
				changed = true
				if len(kept) == 0 && isSystemMessage(msg) {
					continue
				}
				msg["content"] = kept
			}
			out = append(out, msg)
		default:
			out = append(out, msg)
		}
	}
	return out, changed
}

func isSystemMessage(v any) bool {
	msg, ok := v.(map[string]any)
	if !ok {
		return false
	}
	role, _ := msg["role"].(string)
	return role == "system"
}

func unflagText(text string) (string, bool) {
	orig := text
	text = reBillingHeader.ReplaceAllString(text, "")
	text = reClaudeCode.ReplaceAllString(text, "You are Claude Code, Anthropic's CLI for Claude")
	text = rePRBranch.ReplaceAllString(text, "Main branch (usually the base for PRs)")
	text = replaceCodexCliOpening(text)
	text = reDeepSeek.ReplaceAllString(text, "You are an AI agent, powered by DeepSeek Harness.")
	text = reWebGUI.ReplaceAllString(text, "Web GUI whose URL the runtime context names. The interface, when the user refers")
	return text, text != orig
}

func replaceCodexCliOpening(text string) string {
	locs := reCodexCli.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return text
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		if start >= 4 && strings.EqualFold(text[start-4:start], "the ") {
			continue
		}
		b.WriteString(text[last:start])
		b.WriteString("The Codex CLI is an open source project led by OpenAI.")
		last = end
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

// asReasoning 将 assistant 历史消息中的 reasoning_content / reasoning_details 规整为 reasoning。
// WorkBuddy 服务端忽略 reasoning_content，仅读取 reasoning。
func asReasoning(messages []any) bool {
	changed := false
	for _, item := range messages {
		msg, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); role != "assistant" {
			continue
		}
		existing, hasReasoning := msg["reasoning"].(string)
		hasExisting := hasReasoning && existing != ""

		extracted := ""
		hadAlt := false
		if rc, ok := msg["reasoning_content"]; ok {
			hadAlt = true
			if s, isStr := rc.(string); isStr && s != "" {
				extracted = s
			}
		}
		if rd, ok := msg["reasoning_details"]; ok {
			hadAlt = true
			if extracted == "" {
				extracted = extractReasoningDetails(rd)
			}
		}
		if !hadAlt {
			continue
		}
		if !hasExisting && extracted != "" {
			msg["reasoning"] = extracted
		}
		delete(msg, "reasoning_content")
		delete(msg, "reasoning_details")
		changed = true
	}
	return changed
}

func extractReasoningDetails(v any) string {
	arr, ok := v.([]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if s, ok := m["text"].(string); ok && s != "" {
			parts = append(parts, s)
		} else if s, ok := m["summary"].(string); ok && s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

// callTextOn 修复 kimi-k3.1-pro（含 -highspeed）在 assistant 纯工具调用轮次 content 为空时返回 400 的问题。
func callTextOn(root map[string]any) bool {
	model, _ := root["model"].(string)
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "kimi-k3.1-pro") {
		return false
	}
	msgs, ok := root["messages"].([]any)
	if !ok {
		return false
	}
	changed := false
	for _, item := range msgs {
		msg, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); role != "assistant" {
			continue
		}
		tcs, ok := msg["tool_calls"].([]any)
		if !ok || len(tcs) == 0 {
			continue
		}
		if isEmptyContent(msg["content"]) {
			msg["content"] = " "
			changed = true
		}
	}
	return changed
}

func isEmptyContent(c any) bool {
	if c == nil {
		return true
	}
	switch v := c.(type) {
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	}
	return false
}

func hasNonEmptySliceField(root map[string]any, key string) bool {
	arr, ok := root[key].([]any)
	return ok && len(arr) > 0
}

func deleteRootFields(root map[string]any, keys ...string) []string {
	var removed []string
	for _, k := range keys {
		if _, exists := root[k]; exists {
			delete(root, k)
			removed = append(removed, k)
		}
	}
	return removed
}

// normalizeToolChoiceOn 将 OpenAI 对象型 tool_choice 规整为 WorkBuddy 期望的字符串形态，
// 并在 tool_choice="none" 或无有效 tools/functions 时清理孤儿 parallel_tool_calls 与工具控制字段。
func normalizeToolChoiceOn(root map[string]any) bool {
	changed := false
	model := strings.TrimSpace(strVal(root["model"]))

	if tc, has := root["tool_choice"]; has && tc != nil {
		switch v := tc.(type) {
		case string:
			low := strings.ToLower(strings.TrimSpace(v))
			if low == "none" {
				removed := deleteRootFields(root, "tool_choice", "tools", "functions", "parallel_tool_calls")
				if len(removed) > 0 {
					changed = true
					slog.Default().Info("workbuddy: cleared tools and parallel_tool_calls for tool_choice=none",
						"protocol", "workbuddy",
						"stage", "normalize_tool_choice",
						"model", model,
						"tool_choice_kind", "none",
						"removed_fields", removed,
					)
				}
				return changed
			}
		case map[string]any:
			t := strings.ToLower(strings.TrimSpace(strVal(v["type"])))
			switch t {
			case "none":
				removed := deleteRootFields(root, "tool_choice", "tools", "functions", "parallel_tool_calls")
				if len(removed) > 0 {
					changed = true
					slog.Default().Info("workbuddy: cleared tools and parallel_tool_calls for tool_choice=none",
						"protocol", "workbuddy",
						"stage", "normalize_tool_choice",
						"model", model,
						"tool_choice_kind", "object:none",
						"removed_fields", removed,
					)
				}
				return changed
			case "auto":
				root["tool_choice"] = "auto"
				changed = true
				slog.Default().Debug("workbuddy: normalized tool_choice",
					"protocol", "workbuddy",
					"stage", "normalize_tool_choice",
					"model", model,
					"tool_choice_kind", "object:auto",
					"normalized_to", "auto",
				)
			case "required", "any":
				root["tool_choice"] = "required"
				changed = true
				slog.Default().Debug("workbuddy: normalized tool_choice",
					"protocol", "workbuddy",
					"stage", "normalize_tool_choice",
					"model", model,
					"tool_choice_kind", "object:"+t,
					"normalized_to", "required",
				)
			case "function", "tool":
				name := ""
				if fn, ok := v["function"].(map[string]any); ok {
					name = strings.TrimSpace(strVal(fn["name"]))
				}
				if name == "" {
					name = strings.TrimSpace(strVal(v["name"]))
				}
				if name != "" {
					root["tool_choice"] = name
					changed = true
					slog.Default().Debug("workbuddy: normalized tool_choice",
						"protocol", "workbuddy",
						"stage", "normalize_tool_choice",
						"model", model,
						"tool_choice_kind", "object:"+t,
					)
				}
			}
		}
	}

	if !hasNonEmptySliceField(root, "tools") && !hasNonEmptySliceField(root, "functions") {
		removed := deleteRootFields(root, "parallel_tool_calls", "tool_choice", "tools", "functions")
		if len(removed) > 0 {
			changed = true
			slog.Default().Info("workbuddy: stripped orphan tool controls without tools",
				"protocol", "workbuddy",
				"stage", "normalize_tool_choice",
				"model", model,
				"reason", "missing_or_empty_tools",
				"removed_fields", removed,
			)
		}
	}
	return changed
}

// hideDshOn 对 DeepSeek Harness 名称做安全脱敏（对齐 magpie-plugins hideDsh）：
// - system/developer 与 tools[].description 中替掉行文里的 DeepSeek Harness / DSH（保留路径如 /root/DSH/ 与标识符 DSH_HOME）
// - user/assistant 中仅替换 DSH 固定模板行
// - role=tool / tool_result 原样保留
func hideDshOn(root map[string]any) bool {
	changed := false
	rewriteContent := func(content any, said bool) any {
		switch c := content.(type) {
		case string:
			t := dshHiddenText(c, said)
			if t != c {
				changed = true
				return t
			}
			return c
		case []any:
			var out []any
			for i, item := range c {
				part, ok := item.(map[string]any)
				if !ok {
					if out != nil {
						out = append(out, item)
					}
					continue
				}
				pt, _ := part["type"].(string)
				text, isStr := part["text"].(string)
				if !isStr || (pt != "" && pt != "text") {
					if out != nil {
						out = append(out, item)
					}
					continue
				}
				t := dshHiddenText(text, said)
				if t != text {
					if out == nil {
						out = make([]any, 0, len(c))
						out = append(out, c[:i]...)
					}
					clone := make(map[string]any, len(part))
					for k, v := range part {
						clone[k] = v
					}
					clone["text"] = t
					out = append(out, clone)
					changed = true
				} else if out != nil {
					out = append(out, item)
				}
			}
			if out != nil {
				return out
			}
			return c
		default:
			return content
		}
	}
	if msgs, ok := root["messages"].([]any); ok {
		for _, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			if role == "tool" {
				continue
			}
			said := role != "system" && role != "developer"
			m["content"] = rewriteContent(m["content"], said)
		}
	}
	if tools, ok := root["tools"].([]any); ok {
		var walkDesc func(v any)
		walkDesc = func(v any) {
			switch x := v.(type) {
			case []any:
				for _, e := range x {
					walkDesc(e)
				}
			case map[string]any:
				for k, val := range x {
					if k == "description" {
						if s, isStr := val.(string); isStr {
							t := dshHiddenText(s, false)
							if t != s {
								x[k] = t
								changed = true
							}
						}
					} else {
						walkDesc(val)
					}
				}
			}
		}
		walkDesc(tools)
	}
	return changed
}

func dshHiddenText(text string, said bool) string {
	text = reDSHLineOpener.ReplaceAllString(text, "You are an AI agent.")
	text = reDSHLineWebGUI.ReplaceAllString(text, "$1")
	text = reDSHLineCheckout.ReplaceAllString(text, "agent $1")
	text = reDSHLineItself.ReplaceAllString(text, "the agent itself")
	if said {
		return text
	}
	text = replaceOutsidePath(text, "DeepSeek Harness", true)
	text = replaceOutsidePath(text, "DSH", false)
	return text
}

func isPathBeforeByte(b byte) bool {
	return isWordByte(b) || b == '/' || b == '\\' || b == '.' || b == '~' || b == ':' || b == '@' || b == '-'
}

func isPathAfterAt(s string, pos int) bool {
	if pos >= len(s) {
		return false
	}
	b := s[pos]
	if isWordByte(b) || b == '/' || b == '\\' || b == '@' || b == '-' {
		return true
	}
	if b == '.' && pos+1 < len(s) && isWordByte(s[pos+1]) {
		return true
	}
	return false
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func replaceOutsidePath(s, token string, allowLeadingThe bool) string {
	if !strings.Contains(s, token) {
		return s
	}
	var sb strings.Builder
	i := 0
	for i < len(s) {
		idx := strings.Index(s[i:], token)
		if idx < 0 {
			sb.WriteString(s[i:])
			break
		}
		abs := i + idx
		end := abs + len(token)

		// 检查可选 "The " / "the " 前缀
		start := abs
		prefix := "the "
		if allowLeadingThe && abs >= 4 {
			prev4 := s[abs-4 : abs]
			if prev4 == "The " || prev4 == "the " {
				start = abs - 4
				prefix = prev4
			}
		}

		beforeBlocked := start > 0 && isPathBeforeByte(s[start-1])
		afterBlocked := isPathAfterAt(s, end)
		if beforeBlocked || afterBlocked {
			sb.WriteString(s[i:end])
			i = end
			continue
		}
		sb.WriteString(s[i:start])
		sb.WriteString(prefix)
		sb.WriteString("agent harness")
		i = end
	}
	return sb.String()
}

// ---- 确定性会话 / 轮次 / 消息 ID 派生（对齐 magpie-plugins attendChat） ----

func attendChatHeaders(headers http.Header, root map[string]any) string {
	who := strings.TrimSpace(headers.Get("X-User-Id"))
	msgs, _ := root["messages"].([]any)
	convKey := deriveConversationKey(msgs)
	turnKey := deriveTurnKey(msgs)
	convID := deterministicID("conversation", who+"|"+convKey)
	turnID := deterministicID("turn", who+"|"+convKey+"|"+turnKey)
	msgID := randomHex16()

	headers.Set("X-Conversation-ID", convID)
	headers.Set("X-Conversation-Request-ID", turnID)
	headers.Set("X-Root-Request-ID", turnID)
	headers.Set("X-Conversation-Message-ID", msgID)
	headers.Set("X-Request-ID", msgID)
	return convID
}

func deterministicID(kind, key string) string {
	sum := sha256.Sum256([]byte("workbuddy:" + kind + ":" + key))
	return hex.EncodeToString(sum[:16])
}

func randomHex16() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func deriveConversationKey(msgs []any) string {
	for i, item := range msgs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role == "user" {
			return fmt.Sprintf("u%d:%s", i, contentAnchor(m["content"]))
		}
	}
	if len(msgs) > 0 {
		if m, ok := msgs[0].(map[string]any); ok {
			return fmt.Sprintf("m0:%s", contentAnchor(m["content"]))
		}
	}
	return "empty"
}

func deriveTurnKey(msgs []any) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m, ok := msgs[i].(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role == "user" {
			return fmt.Sprintf("u%d:%s", i, contentAnchor(m["content"]))
		}
	}
	return "t0"
}

func contentAnchor(c any) string {
	var text string
	switch v := c.(type) {
	case string:
		text = v
	case []any:
		var sb strings.Builder
		for _, item := range v {
			p, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := p["text"].(string); ok {
				sb.WriteString(t)
			} else if pt, ok := p["type"].(string); ok {
				sb.WriteString("[")
				sb.WriteString(pt)
				sb.WriteString("]")
			}
			if sb.Len() > 256 {
				break
			}
		}
		text = sb.String()
	}
	if len(text) > 256 {
		text = text[:256]
	}
	return text
}

// ---- WorkBuddy AI 国际版 growthEvent（对齐 magpie-plugins withGrowth） ----

func withGrowthOn(root map[string]any, convID string) bool {
	msgs, ok := root["messages"].([]any)
	if !ok || convID == "" {
		return false
	}
	vars, ok := root["extra_vars"].(map[string]any)
	if !ok || vars == nil {
		vars = map[string]any{}
	}
	var events []map[string]any
	if raw, ok := vars["growthEvent"].(string); ok && strings.TrimSpace(raw) != "" {
		var arr []map[string]any
		if unmarshalJSON([]byte(raw), &arr) == nil {
			events = arr
		} else {
			var one map[string]any
			if unmarshalJSON([]byte(raw), &one) == nil && one != nil {
				events = []map[string]any{one}
			}
		}
	}
	for _, ev := range events {
		if strVal(ev["eventCode"]) == growthSendEventCode && strVal(ev["id"]) == convID {
			if _, hasInit := vars["initiator"]; !hasInit {
				vars["initiator"] = "user"
				root["extra_vars"] = vars
				return true
			}
			return false
		}
	}
	model := strings.TrimSpace(strVal(root["model"]))
	ev := map[string]any{
		"eventCode": growthSendEventCode,
		"id":        convID,
		"extra": map[string]any{
			"inputLength":      lastUserInputLength(msgs),
			"requestModelId":   model,
			"requestModelName": model,
			"mode":             "craft",
			"command":          "",
		},
	}
	events = append(events, ev)
	evJSON, err := json.Marshal(events)
	if err != nil {
		return false
	}
	vars["growthEvent"] = string(evJSON)
	if _, hasInit := vars["initiator"]; !hasInit {
		vars["initiator"] = "user"
	}
	root["extra_vars"] = vars
	return true
}

func lastUserInputLength(msgs []any) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		m, ok := msgs[i].(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role != "user" {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			return len([]rune(c))
		case []any:
			n := 0
			for _, item := range c {
				if p, ok := item.(map[string]any); ok {
					pt, _ := p["type"].(string)
					if pt == "" || pt == "text" {
						if t, ok := p["text"].(string); ok {
							n += len([]rune(t))
						}
					}
				}
			}
			return n
		}
		return 0
	}
	return 0
}

// ---- 400 拒绝恢复策略（对齐 magpie-plugins commaPaused / systemAsUser / replyAfterTools） ----

// RetryOn400 根据 WorkBuddy 返回的 400 错误体决定是否可做结构改写并重发。
// step 从 0 开始递增：step=0 优先尝试 commaPaused 或 replyAfterTools；step=1 对 11128 尝试 systemAsUser。
func RetryOn400(body, errBody []byte, step int) ([]byte, bool) {
	if len(body) == 0 || len(errBody) == 0 {
		return nil, false
	}
	errText := string(errBody)
	if reRefusedChannel.MatchString(errText) {
		if step == 0 {
			if out, ok := CommaPause(body); ok {
				return out, true
			}
			return SystemAsUser(body)
		}
		if step == 1 {
			return SystemAsUser(body)
		}
		return nil, false
	}
	if reAfterToolsRefused.MatchString(errText) && step == 0 {
		return ReplyAfterTools(body)
	}
	return nil, false
}

// CommaPause 对 system/assistant 中的代理开场白（OPENERS）插入逗号，规避 11128 渠道关键词拦截。
func CommaPause(body []byte) ([]byte, bool) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return nil, false
	}
	msgs, ok := root["messages"].([]any)
	if !ok {
		return nil, false
	}
	changed := false
	for _, item := range msgs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if role != "system" && role != "assistant" {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			rep := reOpeners.ReplaceAllString(c, "$1, $2")
			if rep != c {
				m["content"] = rep
				changed = true
			}
		case []any:
			for _, p := range c {
				pm, ok := p.(map[string]any)
				if !ok {
					continue
				}
				if t, ok := pm["text"].(string); ok {
					rep := reOpeners.ReplaceAllString(t, "$1, $2")
					if rep != t {
						pm["text"] = rep
						changed = true
					}
				}
			}
		}
	}
	if !changed {
		return nil, false
	}
	out, err := marshalNoEscape(root)
	if err != nil {
		return nil, false
	}
	return out, true
}

// SystemAsUser 将被 11128 拒绝的 system prompt 移至首条 user 消息前缀，保留默认 system prompt。
func SystemAsUser(body []byte) ([]byte, bool) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return nil, false
	}
	msgs, ok := root["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return nil, false
	}
	var sysTexts []string
	var rest []any
	for _, item := range msgs {
		m, ok := item.(map[string]any)
		if !ok {
			rest = append(rest, item)
			continue
		}
		role, _ := m["role"].(string)
		if role == "system" || role == "developer" {
			t := extractMsgText(m["content"])
			if strings.TrimSpace(t) != "" && strings.TrimSpace(t) != defaultSystemPrompt {
				sysTexts = append(sysTexts, t)
			}
			continue
		}
		rest = append(rest, item)
	}
	if len(sysTexts) == 0 {
		return nil, false
	}
	mergedSys := strings.Join(sysTexts, "\n\n")
	lead := map[string]any{"role": "system", "content": defaultSystemPrompt}
	injected := false
	for _, item := range rest {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role == "user" {
			switch c := m["content"].(type) {
			case string:
				m["content"] = mergedSys + "\n\n" + c
			case []any:
				m["content"] = append([]any{map[string]any{"type": "text", "text": mergedSys}}, c...)
			default:
				m["content"] = mergedSys
			}
			injected = true
			break
		}
	}
	if !injected {
		rest = append([]any{map[string]any{"role": "user", "content": mergedSys}}, rest...)
	}
	root["messages"] = append([]any{lead}, rest...)
	out, err := marshalNoEscape(root)
	if err != nil {
		return nil, false
	}
	return out, true
}

// ReplyAfterTools 在末尾 tool -> user 之间插入空 assistant 消息，兼容拒绝 tool 后直接跟 user 的模型。
func ReplyAfterTools(body []byte) ([]byte, bool) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return nil, false
	}
	msgs, ok := root["messages"].([]any)
	if !ok || len(msgs) < 2 {
		return nil, false
	}
	i := len(msgs) - 1
	for i >= 0 {
		m, ok := msgs[i].(map[string]any)
		if !ok || strVal(m["role"]) != "user" {
			break
		}
		i--
	}
	if i == len(msgs)-1 || i < 0 {
		return nil, false
	}
	m, ok := msgs[i].(map[string]any)
	if !ok || strVal(m["role"]) != "tool" {
		return nil, false
	}
	insert := map[string]any{"role": "assistant", "content": ""}
	next := make([]any, 0, len(msgs)+1)
	next = append(next, msgs[:i+1]...)
	next = append(next, insert)
	next = append(next, msgs[i+1:]...)
	root["messages"] = next
	out, err := marshalNoEscape(root)
	if err != nil {
		return nil, false
	}
	return out, true
}

func extractMsgText(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if p, ok := item.(map[string]any); ok {
				if t, ok := p["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}
