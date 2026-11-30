package proxycore

// G3.1 客户端特征伪装引擎（对齐 .NET ClientEmulationEngine）：
// 11 预设头模板（逐字对齐 .NET 版本号/UA/beta 列表）+ 动态占位符求值
//（guid/uuid[:N]/timestamp[_ms]/model/project_id/nanoid:N/random_hex[:N]/hex[:N]
// + 未知键启发式回退）+ 控制字符拦截 + 显式头覆盖。

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

// 频道/强制流式内部标记头（WorkBuddy 预设注入；桥接层消费）。
const (
	RewriteChannelHeader = "X-AITool-Rewrite-Channel"
	// ForceStreamHeader 已在 forward.go 定义。

	// WorkBuddy 客户端常量（对齐 .NET WorkBuddyClientConstants）。
	WorkBuddyChatUserAgent = "WorkBuddy/" + domain.WorkBuddyClientVersion + " WorkBuddy/" +
		domain.WorkBuddyClientVersion + " CLI/" + domain.WorkBuddyCliVersion
)

// Antigravity UA（对齐 .NET GoogleAccountKinds）。
const (
	AntigravityCliUA     = "antigravity/cli/1.5.14 (aidev_client; os_type=windows; arch=amd64; cl=1026970498; auth_method=consumer)"
	AntigravityDesktopUA = "antigravity/hub/2.34.0 (aidev_client; os_type=windows; arch=amd64; cl=1026637980)"
)

// Claude Desktop / Kimi 等预设的常量（与 .NET 逐字一致）。
const (
	ClaudeDesktopUA = "claude-cli/2.1.326 (external, local-agent, agent-sdk/0.3.326)"
	KimiUA          = "kimi-cli/1.5.3 (external, cli, agent-sdk/0.3.53)"
	nanoIDAlphabet  = "_-0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

var placeholderRe = regexp.MustCompile(`\$\{([a-zA-Z0-9_\-:]+)\}`)

// ResolveHeaders 预设求值 + 显式覆盖（extraHeaders 后到先得）。
func ResolveHeaders(preset string, extraHeaders map[string]string, modelName, projectID string, isAntigravity bool) (http.Header, error) {
	result := PresetHeaderTemplates(preset, modelName, projectID, isAntigravity)
	for k, v := range extraHeaders {
		if strings.TrimSpace(k) != "" {
			result[k] = v
		}
	}
	out := http.Header{}
	for k, v := range result {
		value := EvaluatePlaceholders(v, modelName, projectID)
		if hasControlRune(k) || strings.ContainsAny(value, "\r\n\x00") {
			return nil, fmt.Errorf("emulation: 配置头含禁用控制字符: %s", k)
		}
		out.Set(k, value)
	}
	return out, nil
}

func hasControlRune(s string) bool {
	for _, c := range s {
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

// PresetHeaderTemplates 预设模板（未求值形态；控制面/调试展示用）。
func PresetHeaderTemplates(preset, modelName, projectID string, isAntigravity bool) map[string]string {
	h := map[string]string{}
	normalized := domain.NormalizeEmulation(preset)
	switch normalized {
	case domain.EmulationOpenCode:
		h["User-Agent"] = "opencode/1.18.18 ai-sdk/provider-utils/4.0.23 runtime/node.js/24"
		h["x-session-affinity"] = "ses_${nanoid:20}"
		h["x-session-id"] = "ses_${nanoid:20}"
		h["x-opencode-client"] = "cli"
		h["x-opencode-project"] = "global"
		h["x-opencode-request"] = "msg_${nanoid:12}"
	case domain.EmulationClaudeCode:
		h["User-Agent"] = "claude-cli/2.1.241 (external, claude-vscode, agent-sdk/0.3.241)"
		h["X-Claude-Code-Session-Id"] = "${guid}"
		h["X-Stainless-Arch"] = "x64"
		h["X-Stainless-Lang"] = "js"
		h["X-Stainless-OS"] = "Windows"
		h["X-Stainless-Package-Version"] = "0.112.1"
		h["X-Stainless-Retry-Count"] = "0"
		h["X-Stainless-Runtime"] = "node"
		h["X-Stainless-Runtime-Version"] = "v26.3.0"
		h["X-Stainless-Timeout"] = "600"
		h["anthropic-beta"] = "claude-code-20250219,context-1m-2025-08-07,interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,mid-conversation-system-2026-04-07,advanced-tool-use-2025-11-20,effort-2025-11-24"
		h["anthropic-dangerous-direct-browser-access"] = "true"
		h["anthropic-version"] = "2023-06-01"
		h["x-app"] = "cli"
	case domain.EmulationClaudeCodeDesktop:
		for k, v := range ClaudeDesktopHeaderTemplates() {
			h[k] = v
		}
	case domain.EmulationCodexCli:
		h["User-Agent"] = "Codex Desktop/0.153.3 (Windows 10.0.19045; x86_64) unknown (Codex Desktop; 26.818.61809)"
		h["Originator"] = "Codex Desktop"
		h["Session-Id"] = "${guid}"
		h["Thread-Id"] = "${guid}"
		h["X-Client-Request-Id"] = "${guid}"
		h["X-Codex-Beta-Features"] = "remote_compaction_v2"
		h["X-Codex-Turn-Metadata"] = "{\"installation_id\":\"${guid}\",\"session_id\":\"${guid}\",\"thread_id\":\"${guid}\",\"agent_name\":\"/root\",\"turn_id\":\"${guid}\",\"window_id\":\"${guid}:0\",\"request_kind\":\"turn\",\"root_turn_id\":\"${guid}\",\"thread_source\":\"user\",\"sandbox\":\"none\",\"sandbox_mode\":\"danger-full-access\",\"auto_review_enabled\":false,\"node_repl_auto_review_required\":false,\"node_repl_disabled\":false,\"turn_started_at_unix_ms\":${timestamp_ms},\"workspace_kind\":\"project\"}"
		h["X-Codex-Window-Id"] = "${guid}:0"
		h["X-Oai-Attestation"] = "{\"v\":1,\"s\":0,\"t\":\"v1.o2plcnJvcl9jb2RlAWlidW5kbGVfaWRwY29tLm9wZW5haS5jb2RleGFmWE6nAAEBgWV6aC1DTgJlemgtQ04DbUFzaWEvU2hhbmdoYWkEGQu4BQEGeCRmYTYxN2M0Yi0wMzhiLTQwYmMtOTk0OC0xNTE5ZWY2ODQ0NmE\"}"
	case domain.EmulationCodexVsCode:
		h["User-Agent"] = "codex_vscode/0.149.0-alpha.4.1 (Windows 10.0.19045; x86_64) unknown (VS Code; 26.818.41705)"
		h["Originator"] = "codex_vscode"
		h["Session-Id"] = "${guid}"
		h["Thread-Id"] = "${guid}"
		h["X-Client-Request-Id"] = "${guid}"
		h["X-Codex-Beta-Features"] = "remote_compaction_v2"
		h["X-Codex-Turn-Metadata"] = "{\"installation_id\":\"${guid}\",\"session_id\":\"${guid}\",\"thread_id\":\"${guid}\",\"agent_name\":\"/root\",\"turn_id\":\"${guid}\",\"window_id\":\"${guid}:0\",\"request_kind\":\"turn\",\"thread_source\":\"system\",\"sandbox\":\"windows_elevated\",\"sandbox_mode\":\"read-only\",\"auto_review_enabled\":false,\"node_repl_auto_review_required\":false,\"node_repl_disabled\":false,\"turn_started_at_unix_ms\":${timestamp_ms}}"
		h["X-Codex-Window-Id"] = "${guid}:0"
	case domain.EmulationZCode:
		h["User-Agent"] = "ZCode/3.9.1 ai-sdk/provider-utils/4.0.27 runtime/node.js/24"
		h["http-referer"] = "https://zcode.z.ai"
		h["x-client-language"] = "zh-CN"
		h["x-client-timezone"] = "Asia/Shanghai"
		h["x-os-category"] = "windows"
		h["x-os-version"] = "10.0.17763"
		h["x-platform"] = "win32-x64"
		h["x-query-id"] = "${guid}"
		h["x-release-channel"] = "production"
		h["x-request-id"] = "${guid}"
		h["x-session-id"] = "${guid}"
		h["x-title"] = "Z Code@electron"
		h["x-zcode-agent"] = "glm"
		h["x-zcode-app-version"] = "3.9.1"
		h["x-zcode-session-type"] = "main"
		h["x-zcode-trace-id"] = "${guid}"
	case domain.EmulationAntigravity, domain.EmulationAntigravityDesktop:
		if normalized == domain.EmulationAntigravity || isAntigravity {
			h["User-Agent"] = AntigravityCliUA
		} else {
			h["User-Agent"] = AntigravityDesktopUA
		}
		h["Content-Type"] = "application/json"
		h["Accept-Encoding"] = "gzip"
	case domain.EmulationKimi:
		h["User-Agent"] = KimiUA
	case domain.EmulationWorkBuddy:
		h["User-Agent"] = WorkBuddyChatUserAgent
		h["Accept-Language"] = "zh-CN"
		h["X-Requested-With"] = "XMLHttpRequest"
		h["X-Agent-Intent"] = "craft"
		h["X-Agent-Purpose"] = "conversation"
		h["X-Agent-Runtime"] = "local-agent"
		h["X-Agent-Type"] = "main"
		h["X-CodeBuddy-Request"] = "1"
		h["X-Conversation-ID"] = "${guid}"
		h["X-Conversation-Message-ID"] = "${guid}"
		h["X-Conversation-Request-ID"] = "${guid}"
		h["X-Root-Request-ID"] = "${guid}"
		h["acp-connection-id"] = "${guid}"
		h["X-IDE-Type"] = "WorkBuddy"
		h["X-IDE-Name"] = "WorkBuddy"
		h["X-IDE-Version"] = domain.WorkBuddyClientVersion
		h["X-Product"] = "SaaS"
		h["X-Request-ID"] = "${guid}"
		h["x-stainless-arch"] = "x64"
		h["x-stainless-lang"] = "js"
		h["x-stainless-os"] = "Windows"
		h["x-stainless-package-version"] = domain.WorkBuddyStainlessPackageVersion
		h["x-stainless-retry-count"] = "0"
		h["x-stainless-runtime"] = "node"
		h["x-stainless-runtime-version"] = domain.WorkBuddyStainlessRuntimeVersion
		h[RewriteChannelHeader] = "workbuddy"
		h[ForceStreamHeader] = "true"
	}
	_ = modelName
	_ = projectID
	return h
}

// ClaudeDesktopHeaderTemplates Claude Desktop 预设（对齐 .NET ClaudeDesktopHeaders）。
func ClaudeDesktopHeaderTemplates() map[string]string {
	return map[string]string{
		"User-Agent":                                ClaudeDesktopUA,
		"Anthropic-Client-Platform":                 "desktop_app",
		"Anthropic-Client-Version":                  "6.6395.0",
		"Anthropic-Beta":                            "claude-code-20250219,interleaved-thinking-2025-05-14,tool-search-tool-2025-10-19,effort-2025-11-24",
		"Anthropic-Dangerous-Direct-Browser-Access": "true",
		"Anthropic-Version":                         "2023-06-01",
		"X-App":                                     "cli",
		"X-Claude-Code-Session-Id":                  "${guid}",
		"X-Stainless-Arch":                          "x64",
		"X-Stainless-Lang":                          "js",
		"X-Stainless-Os":                            "Windows",
		"X-Stainless-Package-Version":               "0.128.0",
		"X-Stainless-Retry-Count":                   "0",
		"X-Stainless-Runtime":                       "node",
		"X-Stainless-Runtime-Version":               "v26.12.1",
		"X-Stainless-Timeout":                       "900",
	}
}

// ResolveEffectivePreset 有效预设（Google 托管强制 Antigravity/Codex 托管回退 CodexCli）。
func ResolveEffectivePreset(emulation, protocolType, managedSource string) string {
	if strings.EqualFold(managedSource, domain.ManagedSourceGoogle) {
		return domain.EmulationAntigravity
	}
	normalized := domain.NormalizeEmulation(emulation)
	if normalized != domain.EmulationNone {
		return normalized
	}
	if strings.EqualFold(managedSource, domain.ManagedSourceCodex) {
		return domain.EmulationCodexCli
	}
	if strings.EqualFold(protocolType, "Gemini") {
		return domain.EmulationAntigravity
	}
	return domain.EmulationNone
}

// EvaluatePlaceholders 动态占位符求值（对齐 .NET EvaluatePlaceholders 全键族+启发式回退）。
func EvaluatePlaceholders(template, modelName, projectID string) string {
	if template == "" || !strings.Contains(template, "${") {
		return template
	}
	return placeholderRe.ReplaceAllStringFunc(template, func(m string) string {
		key := strings.TrimSpace(placeholderRe.FindStringSubmatch(m)[1])
		lower := strings.ToLower(key)
		switch {
		case lower == "guid" || lower == "uuid":
			return newGUIDD()
		case lower == "guid:n" || lower == "uuid:n":
			return newGuidN()
		case lower == "timestamp":
			return fmt.Sprint(time.Now().Unix())
		case lower == "timestamp_ms":
			return fmt.Sprint(time.Now().UnixMilli())
		case lower == "model":
			if strings.TrimSpace(modelName) != "" {
				return modelName
			}
			return "model-" + generateNanoID(8)
		case lower == "project_id" || lower == "projectid":
			if strings.TrimSpace(projectID) != "" {
				return projectID
			}
			return "proj-" + generateNanoID(10)
		case strings.HasPrefix(lower, "nanoid"):
			length := 12
			if parts := strings.Split(key, ":"); len(parts) > 1 {
				if n := atoiClamp(parts[1], 1, 64); n > 0 {
					length = n
				}
			}
			return generateNanoID(length)
		case strings.HasPrefix(lower, "random_hex") || strings.HasPrefix(lower, "hex"):
			length := 16
			if parts := strings.Split(key, ":"); len(parts) > 1 {
				if n := atoiClamp(parts[1], 1, 128); n > 0 {
					length = n
				}
			}
			return generateRandomHex(length)
		}
		// 启发式回退（对齐 .NET 未知键策略）
		switch {
		case strings.Contains(lower, "guid:n") || strings.Contains(lower, "uuid:n"):
			return newGuidN()
		case strings.Contains(lower, "guid") || strings.Contains(lower, "uuid") || strings.HasSuffix(lower, "id"):
			return newGUIDD()
		case strings.Contains(lower, "time") || strings.Contains(lower, "date"):
			return fmt.Sprint(time.Now().UnixMilli())
		case strings.Contains(lower, "hex"):
			return generateRandomHex(16)
		}
		return generateNanoID(16)
	})
}

// newGUIDD .NET Guid.ToString("D") 小写连字符形态（v4 随机）。
func newGUIDD() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	const hexd = "0123456789abcdef"
	out := make([]byte, 0, 36)
	seg := func(bs ...byte) {
		for _, x := range bs {
			out = append(out, hexd[x>>4], hexd[x&0x0f])
		}
	}
	seg(b[3], b[2], b[1], b[0])
	out = append(out, '-')
	seg(b[5], b[4])
	out = append(out, '-')
	seg(b[7], b[6])
	out = append(out, '-')
	seg(b[8], b[9])
	out = append(out, '-')
	seg(b[10], b[11], b[12], b[13], b[14], b[15])
	return string(out)
}

func generateNanoID(n int) string {
	out := make([]byte, n)
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	for i := range out {
		out[i] = nanoIDAlphabet[int(buf[i])%len(nanoIDAlphabet)]
	}
	return string(out)
}

func generateRandomHex(n int) string {
	buf := make([]byte, (n+1)/2)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)[:n]
}

func atoiClamp(s string, lo, hi int) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return -1
		}
		n = n*10 + int(c-'0')
		if n > hi*10 {
			return -1
		}
	}
	if n < lo || n > hi {
		return -1
	}
	return n
}

// newGuidN N 格式 Guid（jti 用；对齐 .NET Guid.ToString("N")）。
func newGuidN() string {
	return strings.ReplaceAll(newGUIDD(), "-", "")
}
