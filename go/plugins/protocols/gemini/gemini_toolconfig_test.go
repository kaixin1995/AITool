package gemini

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureDefaultSlog(t *testing.T) *syncLogBuffer {
	t.Helper()
	prev := slog.Default()
	buf := &syncLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	slog.SetDefault(logger)
	t.Cleanup(func() {
		slog.SetDefault(prev)
	})
	return buf
}

func parseJSONLogLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func hasLogMsg(records []map[string]any, msg string) bool {
	for _, r := range records {
		if str(r["msg"]) == msg {
			return true
		}
	}
	return false
}

func TestGeminiBuildInner_NoToolConfigWithoutTools(t *testing.T) {
	tests := []struct {
		name           string
		client         string
		body           string
		wantTools      bool
		wantToolConfig bool
		wantLogMsg     string
	}{
		{
			name:           "anthropic_no_tools_with_tool_choice_auto",
			client:         "Anthropic",
			body:           `{"model":"claude","max_tokens":100,"messages":[{"role":"user","content":"SECRET_USER_PROMPT_DO_NOT_LOG"}],"tool_choice":{"type":"auto"}}`,
			wantTools:      false,
			wantToolConfig: false,
			wantLogMsg:     "gemini: suppressed toolConfig because tools are empty",
		},
		{
			name:           "anthropic_empty_tools_with_tool_choice_any",
			client:         "Anthropic",
			body:           `{"model":"claude","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"tools":[],"tool_choice":{"type":"any"}}`,
			wantTools:      false,
			wantToolConfig: false,
			wantLogMsg:     "gemini: suppressed toolConfig because tools are empty",
		},
		{
			name:           "anthropic_null_tools_with_tool_choice_tool",
			client:         "Anthropic",
			body:           `{"model":"claude","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"tools":null,"tool_choice":{"type":"tool","name":"lookup"}}`,
			wantTools:      false,
			wantToolConfig: false,
			wantLogMsg:     "gemini: suppressed toolConfig because tools are empty",
		},
		{
			name:           "anthropic_valid_tools_with_tool_choice_preserves_both",
			client:         "Anthropic",
			body:           `{"model":"claude","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}],"tool_choice":{"type":"tool","name":"lookup"}}`,
			wantTools:      true,
			wantToolConfig: true,
			wantLogMsg:     "gemini: built tools for inner request",
		},
		{
			name:           "openai_no_tools_with_tool_choice_required",
			client:         "OpenAI",
			body:           `{"model":"gpt-4o","messages":[{"role":"user","content":"sk-secret-key"}],"tool_choice":"required"}`,
			wantTools:      false,
			wantToolConfig: false,
			wantLogMsg:     "gemini: suppressed toolConfig because tools are empty",
		},
		{
			name:           "openai_empty_tools_with_tool_choice_function",
			client:         "OpenAI",
			body:           `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"tools":[],"tool_choice":{"type":"function","function":{"name":"lookup"}}}`,
			wantTools:      false,
			wantToolConfig: false,
			wantLogMsg:     "gemini: suppressed toolConfig because tools are empty",
		},
		{
			name:           "openai_valid_tools_with_tool_choice_preserves_both",
			client:         "OpenAI",
			body:           `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"tool_choice":"auto"}`,
			wantTools:      true,
			wantToolConfig: true,
			wantLogMsg:     "gemini: built tools for inner request",
		},
		{
			name:           "responses_no_tools_with_tool_choice_and_parallel",
			client:         "Responses",
			body:           `{"model":"gpt-5","input":"hi","tool_choice":"required","parallel_tool_calls":false}`,
			wantTools:      false,
			wantToolConfig: false,
		},
		{
			name:           "responses_valid_tools_with_tool_choice_preserves_both",
			client:         "Responses",
			body:           `{"model":"gpt-5","input":"hi","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"tool_choice":"required"}`,
			wantTools:      true,
			wantToolConfig: true,
			wantLogMsg:     "gemini: built tools for inner request",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureDefaultSlog(t)
			var (
				out []byte
				err error
			)
			switch tc.client {
			case "Anthropic":
				out, err = BuildGeminiInnerFromAnthropic([]byte(tc.body), "gemini-2.5-flash")
			case "OpenAI":
				out, err = BuildGeminiInnerFromOpenAI([]byte(tc.body), "gemini-2.5-flash")
			case "Responses":
				out, err = GeminiInnerFromResponses([]byte(tc.body), "gemini-2.5-flash")
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("invalid JSON output: %v (%s)", err, string(out))
			}

			if tc.wantTools {
				if !hasGeminiTools(got["tools"]) {
					t.Fatalf("expected valid tools, got: %s", string(out))
				}
			} else if _, exists := got["tools"]; exists {
				t.Fatalf("expected no tools, got: %s", string(out))
			}

			if tc.wantToolConfig {
				if _, exists := got["toolConfig"]; !exists {
					t.Fatalf("expected toolConfig, got: %s", string(out))
				}
			} else if _, exists := got["toolConfig"]; exists {
				t.Fatalf("expected no toolConfig without tools, got: %s", string(out))
			}

			logRaw := logBuf.String()
			if strings.Contains(logRaw, "SECRET_USER_PROMPT_DO_NOT_LOG") || strings.Contains(logRaw, "sk-secret-key") {
				t.Fatalf("sensitive prompt/secret leaked into logs: %s", logRaw)
			}
			if tc.wantLogMsg != "" {
				recs := parseJSONLogLines(t, logRaw)
				if !hasLogMsg(recs, tc.wantLogMsg) {
					t.Fatalf("expected log message %q in %s", tc.wantLogMsg, logRaw)
				}
			}
		})
	}
}

func TestGeminiNormalizeAndWrap_StripsOrphanToolConfig(t *testing.T) {
	t.Run("normalize_strips_orphan_toolConfig_for_missing_or_empty_tools", func(t *testing.T) {
		cases := []struct {
			name       string
			inner      map[string]any
			wantTools  bool
			wantConfig bool
		}{
			{
				name: "missing_tools",
				inner: map[string]any{
					"contents":   []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}}},
					"toolConfig": map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}},
				},
			},
			{
				name: "empty_tools_slice",
				inner: map[string]any{
					"contents":   []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}}},
					"tools":      []any{},
					"toolConfig": map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}},
				},
			},
			{
				name: "empty_functionDeclarations",
				inner: map[string]any{
					"contents":   []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}}},
					"tools":      []any{map[string]any{"functionDeclarations": []any{}}},
					"toolConfig": map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}},
				},
			},
			{
				name: "google_search_builtin_tool_preserves_toolConfig",
				inner: map[string]any{
					"contents":   []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}}},
					"tools":      []any{map[string]any{"googleSearch": map[string]any{}}},
					"toolConfig": map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}},
				},
				wantTools:  true,
				wantConfig: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				logBuf := captureDefaultSlog(t)
				if err := NormalizeGeminiInner(tc.inner, "gemini-2.5-flash"); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if _, has := tc.inner["tools"]; has != tc.wantTools {
					t.Fatalf("tools presence mismatch: got %v, want %v", has, tc.wantTools)
				}
				if _, has := tc.inner["toolConfig"]; has != tc.wantConfig {
					t.Fatalf("toolConfig presence mismatch: got %v, want %v", has, tc.wantConfig)
				}
				if !tc.wantConfig {
					recs := parseJSONLogLines(t, logBuf.String())
					if !hasLogMsg(recs, "gemini: removed orphan toolConfig without tools") {
						t.Fatalf("expected removal log, got: %s", logBuf.String())
					}
				}
			})
		}
	})

	t.Run("wrap_antigravity_and_plain_never_emit_toolConfig_without_tools", func(t *testing.T) {
		cases := []struct {
			name          string
			isAntigravity bool
			input         string
			wantTools     bool
			wantConfig    bool
			wantMode      string
		}{
			{
				name:          "antigravity_no_tools_with_empty_functionCallingConfig_stripped_and_no_validated",
				isAntigravity: true,
				input:         `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"functionCallingConfig":{}}}`,
				wantTools:     false,
				wantConfig:    false,
			},
			{
				name:          "plain_empty_tools_with_toolConfig_stripped",
				isAntigravity: false,
				input:         `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[],"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}`,
				wantTools:     false,
				wantConfig:    false,
			},
			{
				name:          "antigravity_valid_tools_without_mode_injects_VALIDATED",
				isAntigravity: true,
				input:         `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"lookup"}]}],"toolConfig":{"functionCallingConfig":{}}}`,
				wantTools:     true,
				wantConfig:    true,
				wantMode:      "VALIDATED",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				logBuf := captureDefaultSlog(t)
				wrapped, err := WrapGeminiUpstreamBody([]byte(tc.input), "gemini-3.7-flash", "proj-1", tc.isAntigravity)
				if err != nil {
					t.Fatalf("WrapGeminiUpstreamBody failed: %v", err)
				}
				var env map[string]any
				if err := json.Unmarshal(wrapped, &env); err != nil {
					t.Fatalf("invalid JSON envelope: %v", err)
				}
				reqNode := mapOf(env["request"])
				if reqNode == nil {
					t.Fatalf("missing request envelope: %s", string(wrapped))
				}
				if _, has := reqNode["tools"]; has != tc.wantTools {
					t.Fatalf("request.tools mismatch: got %v, want %v (%s)", has, tc.wantTools, string(wrapped))
				}
				if _, has := reqNode["toolConfig"]; has != tc.wantConfig {
					t.Fatalf("request.toolConfig mismatch: got %v, want %v (%s)", has, tc.wantConfig, string(wrapped))
				}
				if tc.wantMode != "" {
					fc := mapOf(mapOf(reqNode["toolConfig"])["functionCallingConfig"])
					if str(fc["mode"]) != tc.wantMode {
						t.Fatalf("expected mode=%q, got %v", tc.wantMode, fc["mode"])
					}
				}
				if !tc.wantConfig {
					recs := parseJSONLogLines(t, logBuf.String())
					if !hasLogMsg(recs, "gemini: removed orphan toolConfig without tools") {
						t.Fatalf("expected removal log, got: %s", logBuf.String())
					}
				}
			})
		}
	})

	t.Run("core_prepare_request_body_e2e_plain_and_antigravity", func(t *testing.T) {
		reg := Registry()
		for _, baseURL := range []string{
			"https://generativelanguage.googleapis.com/v1beta",
			"https://daily-cloudcode-pa.sandbox.googleapis.com/v1internal",
		} {
			got := core.PrepareRequestBody(&core.TransformRequestInput{
				ClientProtocol:  "OpenAI",
				TargetProtocol:  "Gemini",
				RequestBody:     []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"tool_choice":"auto"}`),
				TargetModelName: "gemini-2.5-flash",
				TargetBaseURL:   baseURL,
				Converters:      reg,
			})
			var env map[string]any
			if err := json.Unmarshal(got, &env); err != nil {
				t.Fatalf("invalid output JSON: %v (%s)", err, string(got))
			}
			reqNode := mapOf(env["request"])
			if reqNode == nil {
				t.Fatalf("missing request envelope for %s: %s", baseURL, string(got))
			}
			if _, hasTC := reqNode["toolConfig"]; hasTC {
				t.Fatalf("expected no toolConfig for %s without tools: %s", baseURL, string(got))
			}
		}
	})
}
