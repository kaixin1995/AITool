package metadata

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

func TestNormalizeEmulationPreservingCustom(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: domain.EmulationNone},
		{name: "whitespace", raw: "   ", want: domain.EmulationNone},
		{name: "separators_only", raw: "---", want: domain.EmulationNone},
		{name: "none_lower", raw: "  none ", want: domain.EmulationNone},
		{name: "none_with_separators", raw: "_none_", want: domain.EmulationNone},
		{name: "default_lower", raw: "default", want: domain.EmulationNone},
		{name: "default_upper_whitespace", raw: "  DEFAULT  ", want: domain.EmulationNone},
		{name: "default_with_separators", raw: "_default-", want: domain.EmulationNone},
		{name: "builtin_claudecode_exact", raw: "ClaudeCode", want: domain.EmulationClaudeCode},
		{name: "builtin_claudecode_snake", raw: "claude_code", want: domain.EmulationClaudeCode},
		{name: "builtin_claudecode_lower", raw: "claudecode", want: domain.EmulationClaudeCode},
		{name: "builtin_claudecode_dash", raw: "claude-code", want: domain.EmulationClaudeCode},
		{name: "builtin_claudecodedesktop_snake", raw: "claude_code_desktop", want: domain.EmulationClaudeCodeDesktop},
		{name: "builtin_with_dash", raw: "Claude-Code-Desktop", want: domain.EmulationClaudeCodeDesktop},
		{name: "builtin_opencode_lower", raw: "opencode", want: domain.EmulationOpenCode},
		{name: "builtin_codex_alias", raw: "codex", want: domain.EmulationCodexCli},
		{name: "builtin_codex_cli_snake", raw: "codex_cli", want: domain.EmulationCodexCli},
		{name: "builtin_codex_cli_dash", raw: "codex-cli", want: domain.EmulationCodexCli},
		{name: "builtin_codex_vscode_snake", raw: "codex_vscode", want: domain.EmulationCodexVsCode},
		{name: "builtin_zcode_lower", raw: "zcode", want: domain.EmulationZCode},
		{name: "builtin_antigravity_lower", raw: "antigravity", want: domain.EmulationAntigravity},
		{name: "builtin_antigravity_desktop_dash", raw: "antigravity-desktop", want: domain.EmulationAntigravityDesktop},
		{name: "builtin_kimi_lower", raw: "kimi", want: domain.EmulationKimi},
		{name: "builtin_workbuddy_lower", raw: "workbuddy", want: domain.EmulationWorkBuddy},
		{name: "builtin_workbuddy_ai", raw: "WorkBuddyAI", want: domain.EmulationWorkBuddyGlobal},
		{name: "builtin_workbuddy_ai_dash", raw: "workbuddy-ai", want: domain.EmulationWorkBuddyGlobal},
		{name: "builtin_custom_lower", raw: "custom", want: domain.EmulationCustom},
		{name: "custom_profile", raw: "MyCustomProfile", want: "MyCustomProfile"},
		{name: "custom_trimmed", raw: "  team-claude-v2  ", want: "team-claude-v2"},
		{name: "custom_contains_default_preserved", raw: "my-default-profile", want: "my-default-profile"},
		{name: "custom_prefix_default_preserved", raw: "default-custom", want: "default-custom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeEmulationPreservingCustom(tc.raw); got != tc.want {
				t.Fatalf("NormalizeEmulationPreservingCustom(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestResolveClientEmulationPreservesCustomKeys(t *testing.T) {
	cases := []struct {
		name    string
		mapping string
		model   string
		site    string
		managed string
		want    string
	}{
		{name: "mapping_custom_wins", mapping: "CustomMap", model: "ClaudeCode", site: "OpenCode", want: "CustomMap"},
		{name: "model_custom_wins_when_mapping_none", mapping: "None", model: "CustomModel", site: "OpenCode", want: "CustomModel"},
		{name: "site_custom_wins_when_upper_empty", mapping: "", model: "  none  ", site: "CustomSite", want: "CustomSite"},
		{name: "google_managed_overrides_custom", mapping: "CustomMap", model: "CustomModel", site: "CustomSite", managed: domain.ManagedSourceGoogle, want: domain.EmulationAntigravity},
		{name: "codex_managed_fallback_when_all_none", mapping: "None", model: "", site: "None", managed: domain.ManagedSourceCodex, want: domain.EmulationCodexCli},
		{name: "codex_managed_respects_custom", mapping: "CustomCodex", model: "", site: "", managed: domain.ManagedSourceCodex, want: "CustomCodex"},
		{name: "all_none", mapping: "", model: "none", site: "", managed: "", want: domain.EmulationNone},
		{name: "detection_cascade_default_mapping_to_codex_cli_model", mapping: "default", model: "codex_cli", site: "default", managed: "", want: domain.EmulationCodexCli},
		{name: "detection_override_claude_code_mapping_over_codex_cli_model", mapping: "claude_code", model: "codex_cli", site: "default", managed: "", want: domain.EmulationClaudeCode},
		{name: "default_sentinel_does_not_block_site_custom", mapping: "default", model: "default", site: "CustomSite", managed: "", want: "CustomSite"},
		{name: "default_sentinel_allows_codex_managed_fallback", mapping: "default", model: "default", site: "default", managed: domain.ManagedSourceCodex, want: domain.EmulationCodexCli},
		{name: "all_default_returns_none", mapping: "default", model: "DEFAULT", site: "default", managed: "", want: domain.EmulationNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveClientEmulation(tc.mapping, tc.model, tc.site, tc.managed); got != tc.want {
				t.Fatalf("ResolveClientEmulation(%q,%q,%q,%q) = %q, want %q", tc.mapping, tc.model, tc.site, tc.managed, got, tc.want)
			}
		})
	}
}

func TestGetRouteTargetsPreservesCustomClientEmulation(t *testing.T) {
	c, b := newCacheDB(t)
	insert(t, b, &domain.Site{
		Id: siteA, Name: "SiteA", BaseUrl: "https://a.example.com", EndpointPathMode: "standard-root",
		ApiKey: "sk-a", ProtocolType: "Anthropic", SupportsAnthropic: true, IsEnabled: true,
		CreatedAt: domain.NowDbTime(), ClientEmulation: "SiteCustom",
	})
	insert(t, b, &domain.ModelLibraryItem{
		Id: "model-1", ModelName: "claude-custom", DisplayName: "Claude Custom", ModelType: "chat",
		ClientEmulation: "ModelCustomProfile", IsEnabled: true, CreatedAt: domain.NowDbTime(),
	})
	insert(t, b, &domain.SiteModelMapping{
		Id: "map-1", SiteId: siteA, ModelLibraryItemId: "model-1", RemoteModelName: "claude-custom",
		LastStatus: "manual", IsEnabled: true, ClientEmulation: "None",
	})
	insert(t, b, &domain.ProxyRouteRule{
		Id: "rule-1", ExternalModelName: "claude-custom", UpstreamModelName: "claude-custom",
		TargetKind: "Site", SiteId: siteA, SiteModelName: "claude-custom",
		Priority: 0, ModelPriority: 0, InstancePriority: 0, IsEnabled: true, AvailabilityMode: "AllDay",
	})

	targets, err := c.GetRouteTargets(context.Background(), "claude-custom")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 {
		t.Fatalf("expected 1 target, got %d", len(targets))
	}
	if targets[0].ClientEmulation != "ModelCustomProfile" {
		t.Fatalf("expected ModelCustomProfile preserved in RouteTarget, got %q", targets[0].ClientEmulation)
	}
}

func TestMergeExtraHeadersCaseInsensitiveOverride(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	cases := []struct {
		name        string
		site        *string
		model       *domain.ModelLibraryItem
		mapping     domain.SiteModelMapping
		wantEmpty   bool
		wantPresent map[string]string
		wantAbsent  []string
	}{
		{
			name:        "model_overrides_site_case_insensitively",
			site:        strPtr(`{"x-custom":"site-low","X-Site-Only":"site-val"}`),
			model:       &domain.ModelLibraryItem{ExtraHeadersJson: strPtr(`{"X-Custom":"model-high"}`)},
			mapping:     domain.SiteModelMapping{},
			wantPresent: map[string]string{"X-Custom": "model-high", "X-Site-Only": "site-val"},
			wantAbsent:  []string{"x-custom"},
		},
		{
			name:        "mapping_overrides_model_and_site_case_insensitively",
			site:        strPtr(`{"x-custom":"site-low"}`),
			model:       &domain.ModelLibraryItem{ExtraHeadersJson: strPtr(`{"X-Custom":"model-high","x-model":"m1"}`)},
			mapping:     domain.SiteModelMapping{ExtraHeadersJson: strPtr(`{"x-CUSTOM":"mapping-top"}`)},
			wantPresent: map[string]string{"x-CUSTOM": "mapping-top", "x-model": "m1"},
			wantAbsent:  []string{"x-custom", "X-Custom"},
		},
		{
			name:        "invalid_json_layer_skipped",
			site:        strPtr(`{bad-json`),
			model:       &domain.ModelLibraryItem{ExtraHeadersJson: strPtr(`{"X-Valid":"ok"}`)},
			mapping:     domain.SiteModelMapping{},
			wantPresent: map[string]string{"X-Valid": "ok"},
		},
		{
			name:      "all_empty_returns_empty",
			site:      nil,
			model:     nil,
			mapping:   domain.SiteModelMapping{},
			wantEmpty: true,
		},
		{
			name:        "site_non_string_dirty_values_filtered_without_dropping_other_layers",
			site:        strPtr(`{"X-Num":123,"X-Null":null,"X-Bool":true,"X-Obj":{"a":1},"X-Arr":[1,2],"X-Site":"ok"}`),
			model:       &domain.ModelLibraryItem{ExtraHeadersJson: strPtr(`{"X-Model":"m1"}`)},
			mapping:     domain.SiteModelMapping{ExtraHeadersJson: strPtr(`{"X-Map":"p1"}`)},
			wantPresent: map[string]string{"X-Site": "ok", "X-Model": "m1", "X-Map": "p1"},
			wantAbsent:  []string{"X-Num", "X-Null", "X-Bool", "X-Obj", "X-Arr"},
		},
		{
			name:        "higher_layer_non_string_does_not_clobber_lower_string",
			site:        strPtr(`{"X-Keep":"from-site"}`),
			model:       &domain.ModelLibraryItem{ExtraHeadersJson: strPtr(`{"x-keep":123,"X-Other":"m"}`)},
			mapping:     domain.SiteModelMapping{},
			wantPresent: map[string]string{"X-Keep": "from-site", "X-Other": "m"},
			wantAbsent:  []string{"x-keep"},
		},
		{
			name:        "higher_layer_empty_string_still_overrides_lower_layer",
			site:        strPtr(`{"x-custom":"low"}`),
			model:       nil,
			mapping:     domain.SiteModelMapping{ExtraHeadersJson: strPtr(`{"X-Custom":""}`)},
			wantPresent: map[string]string{"X-Custom": ""},
			wantAbsent:  []string{"x-custom"},
		},
		{
			name:      "all_dirty_non_string_and_blank_keys_returns_empty",
			site:      strPtr(`{"X-Dirty":42,"   ":"blank-key","X-Null":null}`),
			model:     nil,
			mapping:   domain.SiteModelMapping{},
			wantEmpty: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MergeExtraHeaders(tc.site, tc.model, tc.mapping)
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("MergeExtraHeaders() = %q, want empty", got)
				}
				return
			}
			var parsed map[string]string
			if err := json.Unmarshal([]byte(got), &parsed); err != nil {
				t.Fatalf("MergeExtraHeaders() produced invalid JSON %q: %v", got, err)
			}
			for k, wantVal := range tc.wantPresent {
				if parsed[k] != wantVal {
					t.Fatalf("key %q = %q, want %q (json=%s)", k, parsed[k], wantVal, got)
				}
			}
			for _, k := range tc.wantAbsent {
				if _, exists := parsed[k]; exists {
					t.Fatalf("stale case-variant key %q still present in %s", k, got)
				}
			}
		})
	}
}
