package proxycore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDetectWorkBuddyFallbackChannel(t *testing.T) {
	cases := []struct {
		name      string
		targetURL string
		headers   http.Header
		want      string
	}{
		{
			name:      "workbuddy_ai_url_nil_headers",
			targetURL: "https://www.workbuddy.ai/v2/chat/completions",
			headers:   nil,
			want:      "workbuddy-ai",
		},
		{
			name:      "copilot_tencent_url_nil_headers",
			targetURL: "https://copilot.tencent.com/v2/chat/completions",
			headers:   nil,
			want:      "workbuddy",
		},
		{
			name:      "codebuddy_cn_url_nil_headers",
			targetURL: "https://billing.codebuddy.cn/v2",
			headers:   nil,
			want:      "workbuddy",
		},
		{
			name:      "custom_domain_with_x_domain_workbuddy_ai",
			targetURL: "https://proxy.example.com/v2",
			headers:   http.Header{"X-Domain": {"www.workbuddy.ai"}},
			want:      "workbuddy-ai",
		},
		{
			name:      "global_ua_precedence_over_workbuddy_prefix",
			targetURL: "https://proxy.example.com/v2",
			headers:   http.Header{"User-Agent": {WorkBuddyGlobalChatUserAgent}},
			want:      "workbuddy-ai",
		},
		{
			name:      "cn_ua_detects_workbuddy",
			targetURL: "https://proxy.example.com/v2",
			headers:   http.Header{"User-Agent": {WorkBuddyChatUserAgent}},
			want:      "workbuddy",
		},
		{
			name:      "x_ide_type_workbuddy",
			targetURL: "https://proxy.example.com/v2",
			headers:   http.Header{"X-IDE-Type": {"WorkBuddy"}},
			want:      "workbuddy",
		},
		{
			name:      "x_codebuddy_request_with_weak_ai_ua",
			targetURL: "https://proxy.example.com/v2",
			headers: http.Header{
				"X-CodeBuddy-Request": {"1"},
				"User-Agent":          {"custom-workbuddy-ai-client"},
			},
			want: "workbuddy-ai",
		},
		{
			name:      "query_spoof_not_matched",
			targetURL: "https://api.openai.com/v1/chat/completions?ref=workbuddy.ai",
			headers:   http.Header{"User-Agent": {"OpenAI/1.0"}},
			want:      "",
		},
		{
			name:      "codebuddy_req_plus_query_spoof_stays_cn",
			targetURL: "https://my-cn-proxy.test/v1?redirect=workbuddy.ai",
			headers:   http.Header{"X-CodeBuddy-Request": {"1"}},
			want:      "workbuddy",
		},
		{
			name:      "codebuddy_req_plus_xdomain_path_spoof_stays_cn",
			targetURL: "https://my-cn-proxy.test/v1",
			headers: http.Header{
				"X-CodeBuddy-Request": {"1"},
				"X-Domain":            {"notworkbuddy.ai/workbuddy.ai"},
			},
			want: "workbuddy",
		},
		{
			name:      "x_ide_type_plus_url_path_spoof_stays_cn",
			targetURL: "https://my-cn-proxy.test/v1/workbuddy.ai",
			headers:   http.Header{"X-IDE-Type": {"WorkBuddy"}},
			want:      "workbuddy",
		},
		{
			name:      "codebuddy_req_plus_legitimate_xdomain_detects_ai",
			targetURL: "https://proxy.example.com/v1",
			headers: http.Header{
				"X-CodeBuddy-Request": {"1"},
				"X-Domain":            {"www.workbuddy.ai"},
			},
			want: "workbuddy-ai",
		},
		{
			name:      "non_workbuddy_returns_empty",
			targetURL: "https://api.anthropic.com/v1/messages",
			headers:   http.Header{"User-Agent": {"claude-cli/2.1.241"}},
			want:      "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectWorkBuddyFallbackChannel(tc.targetURL, tc.headers); got != tc.want {
				t.Fatalf("DetectWorkBuddyFallbackChannel(%q) = %q, want %q", tc.targetURL, got, tc.want)
			}
		})
	}
}

func TestForwarderApplyChannelPrepareWorkBuddyFallback(t *testing.T) {
	t.Run("nil_headers_with_copilot_url_triggers_fallback_with_non_nil_headers", func(t *testing.T) {
		fwd := NewForwarder()
		var gotChannel string
		var gotHeadersNonNil bool
		var gotRewriteHeader string
		fwd.ChannelPrepare = func(channel, targetPath string, headers http.Header, body []byte) ChannelPrepared {
			gotChannel = channel
			gotHeadersNonNil = headers != nil
			if headers != nil {
				gotRewriteHeader = headers.Get(RewriteChannelHeader)
			}
			return ChannelPrepared{Body: body, Headers: headers}
		}

		prep := fwd.applyChannelPrepare(&ForwardRequest{
			TargetBaseURL: "https://copilot.tencent.com/v2",
			TargetPath:    "chat/completions",
		}, []byte(`{"model":"m"}`))

		if gotChannel != "workbuddy" {
			t.Fatalf("channel = %q, want workbuddy", gotChannel)
		}
		if !gotHeadersNonNil || prep.Headers == nil {
			t.Fatal("expected non-nil headers passed to and returned from ChannelPrepare")
		}
		if gotRewriteHeader != "workbuddy" {
			t.Fatalf("expected cloned header %s=workbuddy, got %q", RewriteChannelHeader, gotRewriteHeader)
		}
	})

	t.Run("explicit_channel_header_takes_precedence_over_url", func(t *testing.T) {
		fwd := NewForwarder()
		var gotChannel string
		fwd.ChannelPrepare = func(channel, targetPath string, headers http.Header, body []byte) ChannelPrepared {
			gotChannel = channel
			return ChannelPrepared{Body: body, Headers: headers}
		}

		_ = fwd.applyChannelPrepare(&ForwardRequest{
			TargetBaseURL:  "https://copilot.tencent.com/v2",
			TargetPath:     "chat/completions",
			ForwardHeaders: http.Header{RewriteChannelHeader: {"workbuddy-ai"}},
		}, []byte(`{}`))

		if gotChannel != "workbuddy-ai" {
			t.Fatalf("explicit channel overridden: got %q, want workbuddy-ai", gotChannel)
		}
	})

	t.Run("non_workbuddy_does_not_trigger_channel_prepare", func(t *testing.T) {
		fwd := NewForwarder()
		called := false
		fwd.ChannelPrepare = func(channel, targetPath string, headers http.Header, body []byte) ChannelPrepared {
			called = true
			return ChannelPrepared{Body: body, Headers: headers}
		}

		_ = fwd.applyChannelPrepare(&ForwardRequest{
			TargetBaseURL:  "https://api.openai.com/v1",
			TargetPath:     "chat/completions",
			ForwardHeaders: http.Header{"User-Agent": {"OpenAI/1.0"}},
		}, []byte(`{}`))

		if called {
			t.Fatal("ChannelPrepare should not be called for non-WorkBuddy requests")
		}
	})
}

func TestForwarderOAuthAnthropicBetaMerge(t *testing.T) {
	cases := []struct {
		name     string
		headers  http.Header
		wantBeta string
	}{
		{
			name:     "no_existing_beta",
			headers:  http.Header{AuthModeHeader: {"bearer"}},
			wantBeta: "oauth-2025-04-20",
		},
		{
			name: "multi_value_headers_merged_token_level",
			headers: http.Header{
				AuthModeHeader:   {"bearer"},
				"Anthropic-Beta": {"claude-code-20250219", "context-1m-2025-08-07"},
			},
			wantBeta: "claude-code-20250219,context-1m-2025-08-07,oauth-2025-04-20",
		},
		{
			name: "prefix_similar_token_does_not_suppress_oauth_beta",
			headers: http.Header{
				AuthModeHeader:   {"bearer"},
				"anthropic-beta": {"oauth-2025-04-20-experimental"},
			},
			wantBeta: "oauth-2025-04-20-experimental,oauth-2025-04-20",
		},
		{
			name: "case_insensitive_existing_oauth_beta_deduped",
			headers: http.Header{
				AuthModeHeader:   {"bearer"},
				"Anthropic-Beta": {"claude-code-20250219, OAuth-2025-04-20"},
			},
			wantBeta: "claude-code-20250219,OAuth-2025-04-20",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBeta string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotBeta = r.Header.Get("anthropic-beta")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
			}))
			defer srv.Close()

			fwd := NewForwarder()
			res := fwd.Forward(context.Background(), &ForwardRequest{
				TargetBaseURL:         srv.URL,
				EndpointPathMode:      "standard-root",
				TargetPath:            "messages",
				TargetAPIKey:          "tok-secret",
				ProtocolType:          "Anthropic",
				TargetModelName:       "claude-sonnet-4-5",
				PreparedRequestBody:   []byte(`{"model":"claude-sonnet-4-5","messages":[]}`),
				RequestTimeoutSeconds: 5,
				ForwardHeaders:        tc.headers,
			})
			if !res.Success {
				t.Fatalf("forward failed: %+v", res)
			}
			if gotBeta != tc.wantBeta {
				t.Fatalf("anthropic-beta = %q, want %q", gotBeta, tc.wantBeta)
			}
		})
	}
}
