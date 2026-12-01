// Package workbuddy 实现 WorkBuddy（腾讯 CodeBuddy）渠道校验内容适配器（G4.1）：
// 1:1 对照 .NET WorkBuddyChatAdapter.cs（已知被拒提示词等价替换 + 计费头剥离 +
// max_completion_tokens→max_tokens + developer→system + 首消息缺失 system 时补默认值）。
package workbuddy

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

const defaultSystemPrompt = "You are a helpful assistant."

type flaggedRule struct {
	pattern     *regexp.Regexp
	replacement string
	checkThe    bool
}

var (
	reBillingHeader = regexp.MustCompile(`(?i)x-anthropic-billing-header:[^\n]*\n?`)
	reClaudeCode    = regexp.MustCompile(`(?i)You are Claude Code, Anthropic['’]s official CLI for Claude`)
	rePRBranch      = regexp.MustCompile(`(?i)Main branch \(you will usually use this for PRs\)`)
	reCodexCli      = regexp.MustCompile(`(?i)Codex CLI is an open source project led by OpenAI\.`)
	reDeepSeek      = regexp.MustCompile(`(?i)You are an AI agent powered by DeepSeek Harness\.?`)
	reWebGUI        = regexp.MustCompile(`(?i)Web GUI whose URL the runtime context names\.\s+When the user refers`)
)

// Rewrite 对 OpenAI Chat Completions 请求体执行 WorkBuddy 内容适配。
// 解析失败、无 messages 或无需改动时原样返回原切片（不破坏调用方字节/避免无谓重序列化）。
func Rewrite(requestBody []byte) []byte {
	if len(bytes.TrimSpace(requestBody)) == 0 {
		return requestBody
	}
	var root map[string]any
	if json.Unmarshal(requestBody, &root) != nil {
		return requestBody
	}
	messages, ok := root["messages"].([]any)
	if !ok || len(messages) == 0 {
		return requestBody
	}

	changed := false
	messages, msgChanged := unflagMessages(messages)
	changed = changed || msgChanged

	if maxComp, hasComp := root["max_completion_tokens"]; hasComp {
		if _, hasMax := root["max_tokens"]; !hasMax {
			root["max_tokens"] = maxComp
		}
		delete(root, "max_completion_tokens")
		changed = true
	}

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

	if len(messages) == 0 || !isSystemMessage(messages[0]) {
		lead := map[string]any{
			"role":    "system",
			"content": defaultSystemPrompt,
		}
		messages = append([]any{lead}, messages...)
		changed = true
	}

	if !changed {
		return requestBody
	}
	root["messages"] = messages
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(root) != nil {
		return requestBody
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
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
	text = reDeepSeek.ReplaceAllString(text, "You are an AI agent that helps the user with programming tasks.")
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
		// (?<!the ) 等价检查，保持对 "The Codex CLI is..." 幂等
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
