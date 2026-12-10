package inbound

import (
	"net/http"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
)

type stubHeaderProfileSource struct {
	headers map[string]map[string]string
}

func (s *stubHeaderProfileSource) GetActiveHeaders(key string) (map[string]string, bool) {
	if s == nil || s.headers == nil {
		return nil, false
	}
	for k, v := range s.headers {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

func TestResolveCandidateHeadersAnthropicBetaMerge(t *testing.T) {
	cases := []struct {
		name            string
		cand            *metadata.RouteTarget
		actualProtocol  string
		incomingHeaders http.Header
		profiles        HeaderProfileSource
		preparedBody    []byte
		wantErr         bool
		wantBeta        string
		wantVersion     string
		wantHeader      map[string]string
	}{
		{
			name: "claudecodedesktop_preset_merges_incoming_beta",
			cand: &metadata.RouteTarget{
				SiteId:          "s1",
				SiteModelName:   "claude-sonnet-4-5",
				ClientEmulation: domain.EmulationClaudeCodeDesktop,
			},
			actualProtocol: "Anthropic",
			incomingHeaders: http.Header{
				"Anthropic-Beta": {"prompt-caching-2024-07-31"},
			},
			wantBeta:    proxycore.ClaudeDesktopAnthropicBeta + ",prompt-caching-2024-07-31",
			wantVersion: "2023-06-01",
		},
		{
			name: "case_insensitive_dedup_and_blank_tokens_skipped_preserving_first_case",
			cand: &metadata.RouteTarget{
				SiteId:          "s1",
				SiteModelName:   "claude-sonnet-4-5",
				ClientEmulation: domain.EmulationClaudeCodeDesktop,
			},
			actualProtocol: "Anthropic",
			incomingHeaders: http.Header{
				"Anthropic-Beta": {", , Interleaved-Thinking-2025-05-14 , new-beta-1 , NEW-BETA-1"},
			},
			wantBeta: proxycore.ClaudeDesktopAnthropicBeta + ",new-beta-1",
		},
		{
			name: "multi_value_and_non_canonical_lowercase_key_merged",
			cand: &metadata.RouteTarget{
				SiteId:          "s1",
				SiteModelName:   "claude-sonnet-4-5",
				ClientEmulation: domain.EmulationNone,
			},
			actualProtocol: "Anthropic",
			incomingHeaders: http.Header{
				"anthropic-beta": {"beta-a, beta-b", "BETA-B, beta-c"},
			},
			wantBeta: "beta-a,beta-b,beta-c",
		},
		{
			name: "extra_headers_json_anthropic_beta_merges_not_clobbers",
			cand: &metadata.RouteTarget{
				SiteId:           "s1",
				SiteModelName:    "claude-sonnet-4-5",
				ClientEmulation:  domain.EmulationClaudeCodeDesktop,
				ExtraHeadersJson: `{"anthropic-beta":"custom-extra-beta,Effort-2025-11-24","anthropic-version":"2024-01-01"}`,
			},
			actualProtocol: "Anthropic",
			incomingHeaders: http.Header{
				"Anthropic-Beta":    {"client-beta"},
				"anthropic-version": {"2023-01-01"},
			},
			wantBeta:    proxycore.ClaudeDesktopAnthropicBeta + ",client-beta,custom-extra-beta",
			wantVersion: "2024-01-01",
		},
		{
			name: "non_anthropic_protocol_does_not_merge_incoming_beta",
			cand: &metadata.RouteTarget{
				SiteId:          "s1",
				SiteModelName:   "gpt-4o",
				ClientEmulation: domain.EmulationNone,
			},
			actualProtocol: "OpenAI",
			incomingHeaders: http.Header{
				"Anthropic-Beta": {"client-only-beta"},
			},
			wantBeta: "",
		},
		{
			name: "anthropic_version_empty_backfill_only_does_not_override_preset",
			cand: &metadata.RouteTarget{
				SiteId:          "s1",
				SiteModelName:   "claude-sonnet-4-5",
				ClientEmulation: domain.EmulationClaudeCodeDesktop,
			},
			actualProtocol: "Anthropic",
			incomingHeaders: http.Header{
				"anthropic-version": {"2022-01-01"},
			},
			wantBeta:    proxycore.ClaudeDesktopAnthropicBeta,
			wantVersion: "2023-06-01",
		},
		{
			name: "anthropic_version_backfills_when_preset_has_none",
			cand: &metadata.RouteTarget{
				SiteId:          "s1",
				SiteModelName:   "claude-sonnet-4-5",
				ClientEmulation: domain.EmulationNone,
			},
			actualProtocol: "Anthropic",
			incomingHeaders: http.Header{
				"anthropic-version": {"2024-05-01"},
			},
			wantVersion: "2024-05-01",
		},
		{
			name: "incoming_crlf_rejected",
			cand: &metadata.RouteTarget{
				SiteId:          "s1",
				SiteModelName:   "claude-sonnet-4-5",
				ClientEmulation: domain.EmulationNone,
			},
			actualProtocol: "Anthropic",
			incomingHeaders: http.Header{
				"Anthropic-Beta": {"bad\r\nvalue"},
			},
			wantErr: true,
		},
		{
			name: "r6_codex_responses_lite_and_session_id_preserved",
			cand: &metadata.RouteTarget{
				SiteId:          "s-codex",
				SiteModelName:   "gpt-5-codex",
				ManagedSource:   domain.ManagedSourceCodex,
				ClientEmulation: domain.EmulationNone,
			},
			actualProtocol: "Responses",
			incomingHeaders: http.Header{
				"X-Openai-Internal-Codex-Responses-Lite": {"1"},
				"Version":                                {"0.1.0"},
			},
			preparedBody: []byte(`{"prompt_cache_key":"sess-cache-99"}`),
			wantHeader: map[string]string{
				"X-Openai-Internal-Codex-Responses-Lite": "1",
				"Version":                                "0.1.0",
				"Session-Id":                             "sess-cache-99",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hdrs, err := resolveCandidateHeaders(tc.cand, tc.actualProtocol, false, tc.incomingHeaders, tc.profiles, tc.preparedBody)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := hdrs.Get("Anthropic-Beta"); got != tc.wantBeta {
				t.Fatalf("Anthropic-Beta = %q, want %q", got, tc.wantBeta)
			}
			if tc.wantVersion != "" && hdrs.Get("anthropic-version") != tc.wantVersion {
				t.Fatalf("anthropic-version = %q, want %q", hdrs.Get("anthropic-version"), tc.wantVersion)
			}
			for k, v := range tc.wantHeader {
				if hdrs.Get(k) != v {
					t.Fatalf("header %q = %q, want %q", k, hdrs.Get(k), v)
				}
			}
		})
	}
}

func TestResolveCandidateHeadersWorkBuddyFallback(t *testing.T) {
	cases := []struct {
		name            string
		cand            *metadata.RouteTarget
		profiles        HeaderProfileSource
		wantChannel     string
		wantForceStream string
	}{
		{
			name: "missing_rewrite_channel_in_template_falls_back_by_copilot_url",
			cand: &metadata.RouteTarget{
				SiteId:          "wb-1",
				BaseUrl:         "https://copilot.tencent.com/v2",
				ClientEmulation: domain.EmulationNone,
			},
			wantChannel: "workbuddy",
		},
		{
			name: "workbuddy_global_emulation_with_custom_template_missing_rewrite_header",
			cand: &metadata.RouteTarget{
				SiteId:          "wb-2",
				BaseUrl:         "https://custom-proxy.example.com/v2",
				ClientEmulation: domain.EmulationWorkBuddyGlobal,
			},
			profiles: &stubHeaderProfileSource{
				headers: map[string]map[string]string{
					domain.EmulationWorkBuddyGlobal: {
						"User-Agent": "WorkBuddy/custom",
					},
				},
			},
			wantChannel: "workbuddy-ai",
		},
		{
			name: "respects_explicit_false_force_stream_when_injecting_fallback_channel",
			cand: &metadata.RouteTarget{
				SiteId:          "wb-3",
				BaseUrl:         "https://copilot.tencent.com/v2",
				ClientEmulation: domain.EmulationWorkBuddy,
			},
			profiles: &stubHeaderProfileSource{
				headers: map[string]map[string]string{
					domain.EmulationWorkBuddy: {
						"User-Agent":                "WorkBuddy/custom",
						proxycore.ForceStreamHeader: "false",
					},
				},
			},
			wantChannel:     "workbuddy",
			wantForceStream: "false",
		},
		{
			name: "lowercase_workbuddy_emulation_injects_workbuddy_channel",
			cand: &metadata.RouteTarget{
				SiteId:          "wb-4",
				BaseUrl:         "https://custom-proxy.example.com/v2",
				ClientEmulation: "workbuddy",
			},
			profiles: &stubHeaderProfileSource{
				headers: map[string]map[string]string{
					domain.EmulationWorkBuddy: {
						"User-Agent": "WorkBuddy/custom",
					},
				},
			},
			wantChannel: "workbuddy",
		},
		{
			name: "hyphenated_workbuddy_ai_emulation_injects_workbuddy_ai_channel",
			cand: &metadata.RouteTarget{
				SiteId:          "wb-5",
				BaseUrl:         "https://custom-proxy.example.com/v2",
				ClientEmulation: "workbuddy-ai",
			},
			profiles: &stubHeaderProfileSource{
				headers: map[string]map[string]string{
					domain.EmulationWorkBuddyGlobal: {
						"User-Agent": "WorkBuddy/custom-ai",
					},
				},
			},
			wantChannel: "workbuddy-ai",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hdrs, err := resolveCandidateHeaders(tc.cand, "OpenAI", false, nil, tc.profiles, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := hdrs.Get(proxycore.RewriteChannelHeader); got != tc.wantChannel {
				t.Fatalf("%s = %q, want %q", proxycore.RewriteChannelHeader, got, tc.wantChannel)
			}
			if tc.wantForceStream != "" && hdrs.Get(proxycore.ForceStreamHeader) != tc.wantForceStream {
				t.Fatalf("%s = %q, want %q", proxycore.ForceStreamHeader, hdrs.Get(proxycore.ForceStreamHeader), tc.wantForceStream)
			}
		})
	}
}

func TestResolveCandidateHeadersExtraHeadersCaseVariantPrecedence(t *testing.T) {
	siteHdr := `{"x-custom":"site-low","x-site-only":"1"}`
	modelHdr := `{"X-Custom":"model-high"}`
	merged := metadata.MergeExtraHeaders(&siteHdr, &domain.ModelLibraryItem{ExtraHeadersJson: &modelHdr}, domain.SiteModelMapping{})

	hdrs, err := resolveCandidateHeaders(&metadata.RouteTarget{
		SiteId:           "s-merge",
		SiteModelName:    "claude-sonnet-4-5",
		ClientEmulation:  "claudecode",
		ExtraHeadersJson: merged,
	}, "Anthropic", false, nil, nil, nil)
	if err != nil {
		t.Fatalf("resolveCandidateHeaders error: %v", err)
	}
	if got := hdrs.Get("X-Custom"); got != "model-high" {
		t.Fatalf("X-Custom = %q, want %q (merged=%s)", got, "model-high", merged)
	}
	if got := hdrs.Get("X-Site-Only"); got != "1" {
		t.Fatalf("X-Site-Only = %q, want 1", got)
	}
	if got := hdrs.Get("x-app"); got != "cli" {
		t.Fatalf("lowercase claudecode preset x-app = %q, want cli", got)
	}
}

func TestResolveCandidateHeadersDirtyExtraHeadersResilience(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	t.Run("merged_dirty_site_headers_preserve_model_and_mapping_headers", func(t *testing.T) {
		siteHdr := `{"X-Dirty-Num":123,"X-Dirty-Null":null,"X-Site":"s1"}`
		modelHdr := `{"X-Model":"m1"}`
		merged := metadata.MergeExtraHeaders(&siteHdr, &domain.ModelLibraryItem{ExtraHeadersJson: &modelHdr}, domain.SiteModelMapping{
			ExtraHeadersJson: strPtr(`{"X-Map":"p1"}`),
		})

		hdrs, err := resolveCandidateHeaders(&metadata.RouteTarget{
			SiteId:           "s-dirty-merge",
			SiteModelName:    "claude-sonnet-4-5",
			ClientEmulation:  domain.EmulationNone,
			ExtraHeadersJson: merged,
		}, "OpenAI", false, nil, nil, nil)
		if err != nil {
			t.Fatalf("resolveCandidateHeaders error: %v", err)
		}
		for k, want := range map[string]string{
			"X-Site":  "s1",
			"X-Model": "m1",
			"X-Map":   "p1",
		} {
			if got := hdrs.Get(k); got != want {
				t.Fatalf("header %q = %q, want %q (merged=%s)", k, got, want, merged)
			}
		}
		if hdrs.Get("X-Dirty-Num") != "" || hdrs.Get("X-Dirty-Null") != "" {
			t.Fatalf("dirty non-string headers should not be forwarded: %v", hdrs)
		}
	})

	t.Run("direct_parseExtraHeadersJSON_filters_non_strings_keeps_strings", func(t *testing.T) {
		parsed := parseExtraHeadersJSON(`{"X-Dirty":456,"X-Arr":[1],"X-Bool":false,"X-Null":null,"X-Keep":"ok","X-Empty":""}`)
		if len(parsed) != 2 || parsed["X-Keep"] != "ok" || parsed["X-Empty"] != "" {
			t.Fatalf("unexpected parsed map: %#v", parsed)
		}
		if _, exists := parsed["X-Empty"]; !exists {
			t.Fatalf("expected X-Empty string entry preserved in parsed map")
		}

		hdrs, err := resolveCandidateHeaders(&metadata.RouteTarget{
			SiteId:           "s-dirty-direct",
			SiteModelName:    "gpt-4o",
			ClientEmulation:  domain.EmulationNone,
			ExtraHeadersJson: `{"X-Dirty":456,"X-Arr":[1],"X-Bool":false,"X-Null":null,"X-Keep":"ok","X-Empty":""}`,
		}, "OpenAI", false, nil, nil, nil)
		if err != nil {
			t.Fatalf("resolveCandidateHeaders error: %v", err)
		}
		if got := hdrs.Get("X-Keep"); got != "ok" {
			t.Fatalf("X-Keep = %q, want ok", got)
		}
		if hdrs.Get("X-Dirty") != "" || hdrs.Get("X-Empty") != "" {
			t.Fatalf("unexpected dirty/empty headers forwarded: %v", hdrs)
		}
	})

	t.Run("dirty_plus_crlf_string_still_returns_validation_error", func(t *testing.T) {
		_, err := resolveCandidateHeaders(&metadata.RouteTarget{
			SiteId:           "s-dirty-crlf",
			SiteModelName:    "gpt-4o",
			ClientEmulation:  domain.EmulationNone,
			ExtraHeadersJson: `{"X-Dirty":1,"Bad-Header":"evil\r\nX-Injected: yes"}`,
		}, "OpenAI", false, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "Bad-Header") {
			t.Fatalf("expected CRLF validation error for Bad-Header even with non-string dirty entries, got %v", err)
		}
	})
}
