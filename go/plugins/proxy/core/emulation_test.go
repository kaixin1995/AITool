package proxycore

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// G3.1 验收：预设完整性（逐字对齐 .NET 版本串）/占位符求值/覆盖链/控制字符拦截。
func TestEmulationPresetsVerbatim(t *testing.T) {
	h := PresetHeaderTemplates("ClaudeCode", "", "", false)
	if h["User-Agent"] != "claude-cli/2.1.241 (external, claude-vscode, agent-sdk/0.3.241)" {
		t.Fatalf("ClaudeCode UA 异常: %s", h["User-Agent"])
	}
	if !strings.HasPrefix(h["anthropic-beta"], "claude-code-20250219,context-1m-2025-08-07") || h["anthropic-version"] != "2023-06-01" {
		t.Fatal("ClaudeCode anthropic 头异常")
	}
	codex := PresetHeaderTemplates("CodexCli", "", "", false)
	if !strings.Contains(codex["User-Agent"], "Codex Desktop/0.153.3") || codex["Originator"] != "Codex Desktop" {
		t.Fatal("CodexCli 预设异常")
	}
	if !strings.Contains(codex["X-Codex-Turn-Metadata"], "turn_started_at_unix_ms") {
		t.Fatal("CodexTurnMetadata 模板异常")
	}
	zc := PresetHeaderTemplates("ZCode", "", "", false)
	if zc["x-zcode-app-version"] != "3.9.1" || zc["x-zcode-agent"] != "glm" {
		t.Fatal("ZCode 预设异常")
	}
	wb := PresetHeaderTemplates("WorkBuddy", "", "", false)
	if !strings.HasPrefix(wb["User-Agent"], "WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0") {
		t.Fatalf("WorkBuddy UA 异常: %s", wb["User-Agent"])
	}
	// 内部标记：频道改写 + 强制流式
	if wb[RewriteChannelHeader] != "workbuddy" || wb[ForceStreamHeader] != "true" {
		t.Fatal("WorkBuddy 内部标记缺失")
	}
	ag := PresetHeaderTemplates("Antigravity", "", "", false)
	if ag["User-Agent"] != AntigravityCliUA || ag["Accept-Encoding"] != "gzip" {
		t.Fatal("Antigravity 预设异常")
	}
	agd := PresetHeaderTemplates("AntigravityDesktop", "", "", false)
	if agd["User-Agent"] != AntigravityDesktopUA {
		t.Fatal("AntigravityDesktop UA 异常")
	}
	// None/Custom/未知 → 空
	if len(PresetHeaderTemplates("None", "", "", false)) != 0 ||
		len(PresetHeaderTemplates("Custom", "", "", false)) != 0 ||
		len(PresetHeaderTemplates("Ghost", "", "", false)) != 0 {
		t.Fatal("None/Custom/未知应空模板")
	}
}

func TestEmulationResolveAndOverride(t *testing.T) {
	h, err := ResolveHeaders("OpenCode", map[string]string{"User-Agent": "custom-ua"}, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if h.Get("User-Agent") != "custom-ua" {
		t.Fatalf("显式覆盖未生效: %s", h.Get("User-Agent"))
	}
	if !strings.HasPrefix(h.Get("x-session-id"), "ses_") || len(h.Get("x-session-id")) != len("ses_")+20 {
		t.Fatalf("nanoid:20 求值异常: %s", h.Get("x-session-id"))
	}
	// 两次求值产生不同值（动态）
	h2, _ := ResolveHeaders("OpenCode", nil, "", "", false)
	if h2.Get("x-session-id") == h.Get("x-session-id") {
		t.Fatal("nanoid 应逐次随机")
	}
}

func TestEmulationPlaceholders(t *testing.T) {
	g := EvaluatePlaceholders("${guid}", "", "")
	if len(g) != 36 || strings.Count(g, "-") != 4 {
		t.Fatalf("guid 形态异常: %s", g)
	}
	if n := EvaluatePlaceholders("${guid:N}", "", ""); len(n) != 32 || strings.Contains(n, "-") {
		t.Fatalf("guid:N 形态异常: %s", n)
	}
	if ts := EvaluatePlaceholders("${timestamp}", "", ""); len(ts) < 10 {
		t.Fatalf("timestamp: %s", ts)
	}
	if ms := EvaluatePlaceholders("${timestamp_ms}", "", ""); len(ms) < 13 {
		t.Fatalf("timestamp_ms: %s", ms)
	}
	if m := EvaluatePlaceholders("${model}", "gpt-x", ""); m != "gpt-x" {
		t.Fatalf("model 直传: %s", m)
	}
	if m2 := EvaluatePlaceholders("${model}", "", ""); !strings.HasPrefix(m2, "model-") {
		t.Fatalf("model 回退: %s", m2)
	}
	if p := EvaluatePlaceholders("${project_id}", "", "proj-9"); p != "proj-9" {
		t.Fatalf("project_id: %s", p)
	}
	if na := EvaluatePlaceholders("${nanoid:7}", "", ""); len(na) != 7 {
		t.Fatalf("nanoid:7 长度: %s", na)
	}
	if hx := EvaluatePlaceholders("${hex:24}", "", ""); len(hx) != 24 {
		t.Fatalf("hex:24 长度: %s", hx)
	}
	// 未知键启发式：含 id → Guid D；含 time → 毫秒；其他 → nanoid16
	if v := EvaluatePlaceholders("${anything_id}", "", ""); len(v) == 36 {
		_ = v
	} else {
		t.Fatalf("未知 id 键启发式: %s", v)
	}
	// 无占位符原样返回
	if v := EvaluatePlaceholders("plain-value", "", ""); v != "plain-value" {
		t.Fatal("无占位符应原样")
	}
}

// 控制字符拦截。
func TestEmulationControlCharRejected(t *testing.T) {
	if _, err := ResolveHeaders("OpenCode", map[string]string{"X-Evil": "bad\nvalue"}, "", "", false); err == nil {
		t.Fatal("控制字符头应被拒绝")
	}
	// 组合进伪装链：入口→引擎→上游头
	rec := httptest.NewRecorder()
	_ = rec
}

// ResolveEffectivePreset 托管回退链。
func TestResolveEffectivePreset(t *testing.T) {
	if v := ResolveEffectivePreset("None", "OpenAI", "Google"); v != "Antigravity" {
		t.Fatalf("Google 强制: %s", v)
	}
	if v := ResolveEffectivePreset("None", "OpenAI", "Codex"); v != "CodexCli" {
		t.Fatalf("Codex 回退: %s", v)
	}
	if v := ResolveEffectivePreset("None", "Gemini", ""); v != "Antigravity" {
		t.Fatalf("Gemini 回退: %s", v)
	}
	if v := ResolveEffectivePreset("ZCode", "OpenAI", "Codex"); v != "ZCode" {
		t.Fatalf("显式预设优先: %s", v)
	}
	if v := ResolveEffectivePreset("None", "OpenAI", ""); v != "None" {
		t.Fatalf("默认: %s", v)
	}
}
