package domain

import "testing"

func TestNormalizeEmulation(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: EmulationNone},
		{name: "whitespace_only", raw: "   \t  ", want: EmulationNone},
		{name: "separators_only", raw: "-_-_", want: EmulationNone},
		{name: "none_exact", raw: "None", want: EmulationNone},
		{name: "none_lower", raw: "none", want: EmulationNone},
		{name: "none_with_separators", raw: " _none- ", want: EmulationNone},
		{name: "default_lower", raw: "default", want: EmulationNone},
		{name: "default_upper", raw: "DEFAULT", want: EmulationNone},
		{name: "default_with_separators", raw: " -default_ ", want: EmulationNone},
		{name: "opencode_exact", raw: "OpenCode", want: EmulationOpenCode},
		{name: "opencode_lower_dash", raw: "open-code", want: EmulationOpenCode},
		{name: "claudecode_exact", raw: "ClaudeCode", want: EmulationClaudeCode},
		{name: "claudecode_snake", raw: "claude_code", want: EmulationClaudeCode},
		{name: "claudecodedesktop_exact", raw: "ClaudeCodeDesktop", want: EmulationClaudeCodeDesktop},
		{name: "claudecodedesktop_mixed_dash", raw: "  Claude-Code_Desktop ", want: EmulationClaudeCodeDesktop},
		{name: "codexcli_exact", raw: "CodexCli", want: EmulationCodexCli},
		{name: "codexcli_snake", raw: "codex_cli", want: EmulationCodexCli},
		{name: "codex_alias", raw: "codex", want: EmulationCodexCli},
		{name: "codex_alias_upper", raw: "  CODEX ", want: EmulationCodexCli},
		{name: "codexvscode_exact", raw: "CodexVsCode", want: EmulationCodexVsCode},
		{name: "codexvscode_snake", raw: "codex_vs_code", want: EmulationCodexVsCode},
		{name: "zcode_exact", raw: "ZCode", want: EmulationZCode},
		{name: "zcode_lower_dash", raw: "z-code", want: EmulationZCode},
		{name: "antigravity_exact", raw: "Antigravity", want: EmulationAntigravity},
		{name: "antigravity_lower", raw: "antigravity", want: EmulationAntigravity},
		{name: "antigravitydesktop_exact", raw: "AntigravityDesktop", want: EmulationAntigravityDesktop},
		{name: "antigravitydesktop_snake", raw: "antigravity_desktop", want: EmulationAntigravityDesktop},
		{name: "kimi_exact", raw: "Kimi", want: EmulationKimi},
		{name: "kimi_lower", raw: "kimi", want: EmulationKimi},
		{name: "workbuddy_exact", raw: "WorkBuddy", want: EmulationWorkBuddy},
		{name: "workbuddy_lower", raw: "workbuddy", want: EmulationWorkBuddy},
		{name: "workbuddyglobal_exact", raw: "WorkBuddyGlobal", want: EmulationWorkBuddyGlobal},
		{name: "workbuddyglobal_snake", raw: "workbuddy_global", want: EmulationWorkBuddyGlobal},
		{name: "workbuddyai_dash", raw: "workbuddy-ai", want: EmulationWorkBuddyGlobal},
		{name: "workbuddyai_pascal", raw: "WorkBuddyAI", want: EmulationWorkBuddyGlobal},
		{name: "custom_exact", raw: "Custom", want: EmulationCustom},
		{name: "custom_lower", raw: "custom", want: EmulationCustom},
		{name: "unknown_custom_profile_falls_back_none", raw: "MyCustomProfile", want: EmulationNone},
		{name: "unknown_default_like_falls_back_none", raw: "my-default-profile", want: EmulationNone},
		{name: "unknown_ghost_falls_back_none", raw: "Ghost", want: EmulationNone},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeEmulation(tc.raw); got != tc.want {
				t.Fatalf("NormalizeEmulation(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
