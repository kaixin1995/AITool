package workbuddy

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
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
		if strVal(r["msg"]) == msg {
			return true
		}
	}
	return false
}

func TestWorkBuddyToolChoiceNoneAndOrphanParallelToolCalls(t *testing.T) {
	tests := []struct {
		name               string
		body               string
		wantTools          bool
		wantFunctions      bool
		wantToolChoice     any
		wantHasToolChoice  bool
		wantParallel       *bool
		wantHistToolCalls  bool
		wantLogMsg         string
	}{
		{
			name:              "string_none_clears_tools_and_parallel_tool_calls",
			body:              `{"model":"deepseek-chat","messages":[{"role":"system","content":"sys"},{"role":"user","content":"SECRET_USER_PROMPT_DO_NOT_LOG"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],"tool_choice":"none","parallel_tool_calls":true}`,
			wantTools:         false,
			wantFunctions:     false,
			wantHasToolChoice: false,
			wantLogMsg:        "workbuddy: cleared tools and parallel_tool_calls for tool_choice=none",
		},
		{
			name:              "string_NONE_case_insensitive_with_spaces_clears_functions_and_parallel_false",
			body:              `{"model":"deepseek-chat","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}],"functions":[{"name":"fn1","parameters":{"type":"object"}}],"tool_choice":" NONE ","parallel_tool_calls":false}`,
			wantTools:         false,
			wantFunctions:     false,
			wantHasToolChoice: false,
			wantLogMsg:        "workbuddy: cleared tools and parallel_tool_calls for tool_choice=none",
		},
		{
			name:              "object_type_none_clears_tools_functions_and_parallel_tool_calls",
			body:              `{"model":"deepseek-chat","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],"functions":[{"name":"legacy_fn","parameters":{"type":"object"}}],"tool_choice":{"type":"NONE"},"parallel_tool_calls":true}`,
			wantTools:         false,
			wantFunctions:     false,
			wantHasToolChoice: false,
			wantLogMsg:        "workbuddy: cleared tools and parallel_tool_calls for tool_choice=none",
		},
		{
			name:              "missing_tool_choice_and_no_tools_strips_orphan_parallel_tool_calls",
			body:              `{"model":"deepseek-chat","messages":[{"role":"system","content":"sys"},{"role":"user","content":"sk-secret-key"}],"parallel_tool_calls":false}`,
			wantTools:         false,
			wantFunctions:     false,
			wantHasToolChoice: false,
			wantLogMsg:        "workbuddy: stripped orphan tool controls without tools",
		},
		{
			name:              "null_tool_choice_and_empty_tools_strips_empty_tools_and_parallel",
			body:              `{"model":"deepseek-chat","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}],"tools":[],"functions":[],"tool_choice":null,"parallel_tool_calls":true}`,
			wantTools:         false,
			wantFunctions:     false,
			wantHasToolChoice: false,
			wantLogMsg:        "workbuddy: stripped orphan tool controls without tools",
		},
		{
			name:              "empty_tools_with_orphan_tool_choice_auto_and_parallel_strips_all",
			body:              `{"model":"deepseek-chat","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}],"tools":[],"tool_choice":{"type":"function","function":{"name":"f"}},"parallel_tool_calls":true}`,
			wantTools:         false,
			wantFunctions:     false,
			wantHasToolChoice: false,
			wantLogMsg:        "workbuddy: stripped orphan tool controls without tools",
		},
		{
			name:              "valid_tools_with_object_auto_and_parallel_preserves_tools_and_parallel",
			body:              `{"model":"deepseek-chat","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object","properties":{}}}}],"tool_choice":{"type":"auto"},"parallel_tool_calls":true}`,
			wantTools:         true,
			wantHasToolChoice: true,
			wantToolChoice:    "auto",
			wantParallel:      boolPtr(true),
			wantLogMsg:        "workbuddy: normalized tool_choice",
		},
		{
			name:              "tool_choice_none_preserves_historical_assistant_tool_calls",
			body:              `{"model":"deepseek-chat","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"},{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"ok"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],"tool_choice":"none","parallel_tool_calls":false}`,
			wantTools:         false,
			wantHasToolChoice: false,
			wantHistToolCalls: true,
			wantLogMsg:        "workbuddy: cleared tools and parallel_tool_calls for tool_choice=none",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureDefaultSlog(t)
			prep := PrepareRequest([]byte(tc.body), RequestOptions{})

			var got map[string]any
			if err := json.Unmarshal(prep.Body, &got); err != nil {
				t.Fatalf("invalid JSON output: %v (%s)", err, string(prep.Body))
			}

			if tc.wantTools {
				if tools, ok := got["tools"].([]any); !ok || len(tools) == 0 {
					t.Fatalf("expected non-empty tools, got: %s", string(prep.Body))
				}
			} else if _, exists := got["tools"]; exists {
				t.Fatalf("expected tools deleted, got: %s", string(prep.Body))
			}

			if tc.wantFunctions {
				if fns, ok := got["functions"].([]any); !ok || len(fns) == 0 {
					t.Fatalf("expected non-empty functions, got: %s", string(prep.Body))
				}
			} else if _, exists := got["functions"]; exists {
				t.Fatalf("expected functions deleted, got: %s", string(prep.Body))
			}

			if tc.wantHasToolChoice {
				if got["tool_choice"] != tc.wantToolChoice {
					t.Fatalf("expected tool_choice=%v, got %v", tc.wantToolChoice, got["tool_choice"])
				}
			} else if _, exists := got["tool_choice"]; exists {
				t.Fatalf("expected tool_choice deleted, got: %s", string(prep.Body))
			}

			if tc.wantParallel != nil {
				p, ok := got["parallel_tool_calls"].(bool)
				if !ok || p != *tc.wantParallel {
					t.Fatalf("expected parallel_tool_calls=%v, got %v", *tc.wantParallel, got["parallel_tool_calls"])
				}
			} else if _, exists := got["parallel_tool_calls"]; exists {
				t.Fatalf("expected parallel_tool_calls deleted, got: %s", string(prep.Body))
			}

			if tc.wantHistToolCalls {
				msgs, _ := got["messages"].([]any)
				found := false
				for _, item := range msgs {
					if m, ok := item.(map[string]any); ok && strVal(m["role"]) == "assistant" {
						if tcs, ok := m["tool_calls"].([]any); ok && len(tcs) == 1 {
							found = true
						}
					}
				}
				if !found {
					t.Fatalf("historical assistant messages[].tool_calls must be preserved: %s", string(prep.Body))
				}
			}

			// Idempotency check
			prep2 := PrepareRequest(prep.Body, RequestOptions{})
			if string(prep2.Body) != string(prep.Body) {
				t.Fatalf("expected idempotent PrepareRequest:\nfirst:  %s\nsecond: %s", string(prep.Body), string(prep2.Body))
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

func boolPtr(v bool) *bool { return &v }
