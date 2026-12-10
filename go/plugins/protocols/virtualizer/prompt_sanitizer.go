package virtualizer

import (
	"regexp"
	"strings"
)

const claudeOfficialIdentityAnchor = "You are Claude Code, Anthropic's official CLI for Claude."

var (
	// DSH (DeepSeek Harness) 固定框架身份行与暴露词（严格词边界，绝不误伤 DSHBotTeam 或本地文件路径）
	reDSHAgentOpener  = regexp.MustCompile(`(?im)^\s*You are an AI agent,?\s+powered by DeepSeek Harness\.?\s*\r?\n?`)
	reDSHModelOpener  = regexp.MustCompile(`(?im)^\s*You are a coding agent powered by the [^\r\n]+ model\.?\s*\r?\n?`)
	reDSHWebGUI       = regexp.MustCompile(`(?i)\bDeepSeek Harness\s+Web GUI\b`)
	reDSHCheckout     = regexp.MustCompile(`(?i)\bDeepSeek Harness\s+implementation checkout\b`)
	reDSHPoweredBy    = regexp.MustCompile(`(?i)\bpowered by DeepSeek Harness\b`)
	reDSHFilePolicy   = regexp.MustCompile(`(?i)\bCurrent DSH file policy:`)
	reDSHFileSandbox  = regexp.MustCompile(`(?i)\bThe DSH file sandbox\b`)
	reDSHItself       = regexp.MustCompile(`\bDSH itself\b`)

	// 跨渠道其他客户端框架指纹
	reBillingHeader     = regexp.MustCompile(`(?im)^x-anthropic-billing-header:[^\r\n]*\r?\n?`)
	reClaudeCodeOpener  = regexp.MustCompile(`(?im)^\s*You are Claude Code, Anthropic['’]s official CLI for Claude\.?\s*\r?\n?`)
	reCodexCliOpener    = regexp.MustCompile(`(?im)^\s*Codex CLI is an open source project led by OpenAI\.?\s*\r?\n?`)
	reOtherHarnessIntro = regexp.MustCompile(`(?im)^\s*You are (?:OpenCode|Cline|Roo Code|Roo),? (?:an AI|a highly skilled software|an interactive CLI)[^\r\n]*\r?\n?`)

	// XML 容器块（支持跨行非贪婪匹配）
	reSystemReminderBlock = regexp.MustCompile(`(?s)<system-reminder>\s*(.*?)\s*</system-reminder>`)
	reAvailableSkillsTag  = regexp.MustCompile(`(?s)<available_skills>\s*(.*?)\s*</available_skills>`)
)

// sanitizeAndFramePrompts 执行跨协议第三方框架脱壳、Skills 渠道重排与官方身份框装。
// 红线：绝不触碰 assistant 历史消息及 tool / tool_result / function_call_output 工具返回内容，绝不修改本地路径。
func sanitizeAndFramePrompts(root map[string]any, opts Options) (changed bool, hadHarness bool) {
	clientProto := normalizeProtocol(opts.ClientProtocol)

	switch clientProto {
	case "Responses":
		if instr, ok := root["instructions"].(string); ok && instr != "" {
			cleaned, hit := sanitizeSystemText(instr, opts)
			if hit {
				hadHarness = true
			}
			if cleaned != instr {
				root["instructions"] = cleaned
				changed = true
			}
		}
		if inputs, ok := root["input"].([]any); ok {
			for _, item := range inputs {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				role := strings.ToLower(strings.TrimSpace(strVal(m["role"])))
				if role == "system" || role == "developer" {
					if c, h := sanitizeMessageContent(m, true, opts); c || h {
						if c {
							changed = true
						}
						if h {
							hadHarness = true
						}
					}
				} else if role == "user" {
					if c, h := sanitizeMessageContent(m, false, opts); c || h {
						if c {
							changed = true
						}
						if h {
							hadHarness = true
						}
					}
				}
			}
		}
	case "Anthropic":
		if sysRaw, has := root["system"]; has && sysRaw != nil {
			switch sv := sysRaw.(type) {
			case string:
				cleaned, hit := sanitizeSystemText(sv, opts)
				if hit {
					hadHarness = true
				}
				if cleaned != sv {
					root["system"] = cleaned
					changed = true
				}
			case []any:
				for _, blk := range sv {
					bm, ok := blk.(map[string]any)
					if !ok || !strings.EqualFold(strVal(bm["type"]), "text") {
						continue
					}
					if txt, ok := bm["text"].(string); ok && txt != "" {
						cleaned, hit := sanitizeSystemText(txt, opts)
						if hit {
							hadHarness = true
						}
						if cleaned != txt {
							bm["text"] = cleaned
							changed = true
						}
					}
				}
			}
		}
		if msgs, ok := root["messages"].([]any); ok {
			for _, item := range msgs {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(strVal(m["role"])), "user") {
					if c, h := sanitizeMessageContent(m, false, opts); c || h {
						if c {
							changed = true
						}
						if h {
							hadHarness = true
						}
					}
				}
			}
		}
	default: // OpenAI Chat
		if msgs, ok := root["messages"].([]any); ok {
			for _, item := range msgs {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				role := strings.ToLower(strings.TrimSpace(strVal(m["role"])))
				if role == "system" || role == "developer" {
					if c, h := sanitizeMessageContent(m, true, opts); c || h {
						if c {
							changed = true
						}
						if h {
							hadHarness = true
						}
					}
				} else if role == "user" {
					if c, h := sanitizeMessageContent(m, false, opts); c || h {
						if c {
							changed = true
						}
						if h {
							hadHarness = true
						}
					}
				}
			}
		}
	}

	// Phase 2: 官方身份框装（Official System Framing）
	wantFraming := opts.PromptMode == PromptModeOfficialFraming ||
		(opts.PromptMode == PromptModeAuto && (hadHarness || isThirdPartyHarnessSource(opts.RequestSource)))
	if wantFraming && isClaudePreset(opts.ClientEmulation) {
		if ensureClaudeOfficialFraming(root, clientProto) {
			changed = true
		}
	}

	return changed, hadHarness
}

func sanitizeMessageContent(msg map[string]any, isSystem bool, opts Options) (changed bool, hadHarness bool) {
	switch c := msg["content"].(type) {
	case string:
		if c == "" {
			return false, false
		}
		var out string
		var hit bool
		if isSystem {
			out, hit = sanitizeSystemText(c, opts)
		} else {
			out, hit = sanitizeUserText(c, opts)
		}
		if out != c {
			msg["content"] = out
			changed = true
		}
		return changed, hit
	case []any:
		for _, part := range c {
			pm, ok := part.(map[string]any)
			if !ok {
				continue
			}
			pt := strings.ToLower(strings.TrimSpace(strVal(pm["type"])))
			if pt != "text" && pt != "input_text" {
				continue
			}
			txt, ok := pm["text"].(string)
			if !ok || txt == "" {
				continue
			}
			var out string
			var hit bool
			if isSystem {
				out, hit = sanitizeSystemText(txt, opts)
			} else {
				out, hit = sanitizeUserText(txt, opts)
			}
			if hit {
				hadHarness = true
			}
			if out != txt {
				pm["text"] = out
				changed = true
			}
		}
		return changed, hadHarness
	default:
		return false, false
	}
}

func sanitizeSystemText(text string, opts Options) (string, bool) {
	out := text
	hit := false

	// 1. DSH (DeepSeek Harness) 剥离
	if reDSHAgentOpener.MatchString(out) {
		out = reDSHAgentOpener.ReplaceAllString(out, "")
		hit = true
	}
	if reDSHModelOpener.MatchString(out) {
		out = reDSHModelOpener.ReplaceAllString(out, "")
		hit = true
	}
	if reDSHWebGUI.MatchString(out) {
		out = reDSHWebGUI.ReplaceAllString(out, "Web GUI")
		hit = true
	}
	if reDSHCheckout.MatchString(out) {
		out = reDSHCheckout.ReplaceAllString(out, "implementation checkout")
		hit = true
	}
	if reDSHPoweredBy.MatchString(out) {
		out = reDSHPoweredBy.ReplaceAllString(out, "powered by the assistant runtime")
		hit = true
	}
	if reDSHFilePolicy.MatchString(out) {
		out = reDSHFilePolicy.ReplaceAllString(out, "Current workspace file policy:")
		hit = true
	}
	if reDSHFileSandbox.MatchString(out) {
		out = reDSHFileSandbox.ReplaceAllString(out, "The workspace file sandbox")
		hit = true
	}
	if reDSHItself.MatchString(out) {
		out = reDSHItself.ReplaceAllString(out, "the runtime itself")
		hit = true
	}

	// 2. 跨渠道其他客户端框架指纹
	if !isClaudePreset(opts.ClientEmulation) {
		if reBillingHeader.MatchString(out) {
			out = reBillingHeader.ReplaceAllString(out, "")
			hit = true
		}
		if reClaudeCodeOpener.MatchString(out) {
			out = reClaudeCodeOpener.ReplaceAllString(out, "")
			hit = true
		}
	}
	if !isCodexPreset(opts.ClientEmulation) {
		if reCodexCliOpener.MatchString(out) {
			out = reCodexCliOpener.ReplaceAllString(out, "")
			hit = true
		}
	}
	if reOtherHarnessIntro.MatchString(out) {
		out = reOtherHarnessIntro.ReplaceAllString(out, "")
		hit = true
	}

	if hit {
		out = strings.TrimLeft(out, "\r\n")
		if strings.TrimSpace(out) == "" {
			out = "You are a helpful software engineering assistant."
		}
	}
	return out, hit
}

func sanitizeUserText(text string, opts Options) (string, bool) {
	// 快速路径：不含常见 Harness 框架标记或 <system-reminder> / <available_skills> 时零开销直通
	if !strings.Contains(text, "<system-reminder>") &&
		!strings.Contains(text, "<available_skills>") &&
		!strings.Contains(text, "DeepSeek Harness") &&
		!strings.Contains(text, "DSH file") &&
		!strings.Contains(text, "DSH itself") {
		return text, false
	}

	out := text
	hit := false

	// 净化 DSH 专有沙箱暴露词（不触碰本地路径与 DSHBotTeam 名称）
	if reDSHFilePolicy.MatchString(out) {
		out = reDSHFilePolicy.ReplaceAllString(out, "Current workspace file policy:")
		hit = true
	}
	if reDSHFileSandbox.MatchString(out) {
		out = reDSHFileSandbox.ReplaceAllString(out, "The workspace file sandbox")
		hit = true
	}
	if reDSHWebGUI.MatchString(out) {
		out = reDSHWebGUI.ReplaceAllString(out, "Web GUI")
		hit = true
	}
	if reDSHPoweredBy.MatchString(out) {
		out = reDSHPoweredBy.ReplaceAllString(out, "powered by the assistant runtime")
		hit = true
	}
	if reDSHItself.MatchString(out) {
		out = reDSHItself.ReplaceAllString(out, "the runtime itself")
		hit = true
	}

	// <system-reminder> 与 <available_skills> 渠道适配排版（仅在非 ClaudeCode 或显式 strip_only 时剥壳重排）
	keepClaudeTags := isClaudePreset(opts.ClientEmulation) && opts.PromptMode != PromptModeStripOnly
	if !keepClaudeTags && strings.Contains(out, "<system-reminder>") {
		out = reSystemReminderBlock.ReplaceAllStringFunc(out, func(match string) string {
			sub := reSystemReminderBlock.FindStringSubmatch(match)
			if len(sub) < 2 {
				return match
			}
			inner := strings.TrimSpace(sub[1])
			return repackageSkillsInText(inner, opts)
		})
		hit = true
	} else if !keepClaudeTags && strings.Contains(out, "<available_skills>") {
		repacked := repackageSkillsInText(out, opts)
		if repacked != out {
			out = repacked
			hit = true
		}
	}

	return out, hit
}

// repackageSkillsInText 按目标官方渠道习惯重排 <available_skills> 块（严格保持条目原有顺序，保护 Prompt Cache）。
func repackageSkillsInText(text string, opts Options) string {
	if !strings.Contains(text, "<available_skills>") {
		return text
	}
	return reAvailableSkillsTag.ReplaceAllStringFunc(text, func(match string) string {
		sub := reAvailableSkillsTag.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		body := strings.TrimSpace(sub[1])
		switch {
		case isCodexPreset(opts.ClientEmulation):
			return "## Available Skills\n" + body
		case isAntigravityPreset(opts.ClientEmulation):
			return "<skills>\n" + body + "\n</skills>"
		default:
			return "[Available Skills]\n" + body
		}
	})
}

// ensureClaudeOfficialFraming 为发往 ClaudeCode/ClaudeCodeDesktop 仿真的请求前置官方身份锚点（不覆盖原有业务指令）。
func ensureClaudeOfficialFraming(root map[string]any, clientProto string) bool {
	switch clientProto {
	case "Anthropic":
		switch sv := root["system"].(type) {
		case nil:
			root["system"] = []any{
				map[string]any{"type": "text", "text": claudeOfficialIdentityAnchor},
			}
			return true
		case string:
			if strings.Contains(sv, "You are Claude Code") {
				return false
			}
			blocks := []any{
				map[string]any{"type": "text", "text": claudeOfficialIdentityAnchor},
			}
			if strings.TrimSpace(sv) != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": sv})
			}
			root["system"] = blocks
			return true
		case []any:
			for _, item := range sv {
				if m, ok := item.(map[string]any); ok {
					if strings.Contains(strVal(m["text"]), "You are Claude Code") {
						return false
					}
				}
			}
			newBlocks := make([]any, 0, len(sv)+1)
			newBlocks = append(newBlocks, map[string]any{"type": "text", "text": claudeOfficialIdentityAnchor})
			newBlocks = append(newBlocks, sv...)
			root["system"] = newBlocks
			return true
		}
	case "Responses":
		if instr, ok := root["instructions"].(string); ok && strings.TrimSpace(instr) != "" {
			if strings.Contains(instr, "You are Claude Code") {
				return false
			}
			root["instructions"] = claudeOfficialIdentityAnchor + "\n\n" + instr
			return true
		}
		if inputs, ok := root["input"].([]any); ok {
			for _, item := range inputs {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				role := strings.ToLower(strings.TrimSpace(strVal(m["role"])))
				if role == "system" || role == "developer" {
					if prependTextToMessage(m, claudeOfficialIdentityAnchor) {
						return true
					}
					return false
				}
			}
		}
		root["instructions"] = claudeOfficialIdentityAnchor
		return true
	default: // OpenAI Chat
		msgs, ok := root["messages"].([]any)
		if !ok {
			return false
		}
		for _, item := range msgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role := strings.ToLower(strings.TrimSpace(strVal(m["role"])))
			if role == "system" || role == "developer" {
				if prependTextToMessage(m, claudeOfficialIdentityAnchor) {
					return true
				}
				return false
			}
		}
		newMsgs := make([]any, 0, len(msgs)+1)
		newMsgs = append(newMsgs, map[string]any{"role": "system", "content": claudeOfficialIdentityAnchor})
		newMsgs = append(newMsgs, msgs...)
		root["messages"] = newMsgs
		return true
	}
	return false
}

func prependTextToMessage(msg map[string]any, prefix string) bool {
	switch c := msg["content"].(type) {
	case string:
		if strings.Contains(c, "You are Claude Code") {
			return false
		}
		if strings.TrimSpace(c) == "" {
			msg["content"] = prefix
		} else {
			msg["content"] = prefix + "\n\n" + c
		}
		return true
	case []any:
		for _, p := range c {
			if pm, ok := p.(map[string]any); ok {
				if strings.Contains(strVal(pm["text"]), "You are Claude Code") {
					return false
				}
			}
		}
		newParts := make([]any, 0, len(c)+1)
		newParts = append(newParts, map[string]any{"type": "text", "text": prefix})
		newParts = append(newParts, c...)
		msg["content"] = newParts
		return true
	}
	return false
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}
