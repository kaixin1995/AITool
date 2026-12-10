package a2r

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

func captureProtocolLogs(t *testing.T) *syncLogBuffer {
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

func parseJSONLogRecords(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("failed to parse JSON log line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func hasLogMessage(records []map[string]any, msg string) bool {
	for _, rec := range records {
		if str(rec["msg"]) == msg {
			return true
		}
	}
	return false
}

func TestResponsesToAnthropic_NoToolChoiceWithoutTools(t *testing.T) {
	tests := []struct {
		name           string
		body           string
		wantTools      bool
		wantToolChoice bool
		wantChoiceType string
		wantDisablePar *bool
		wantLogMsg     string
	}{
		{
			name:           "no_tools_with_parallel_tool_calls_false",
			body:           `{"model":"claude-sonnet-4-5","input":"SECRET_USER_PROMPT_DO_NOT_LOG","parallel_tool_calls":false}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "a2r suppressed tool_choice without tools",
		},
		{
			name:           "no_tools_with_parallel_tool_calls_true",
			body:           `{"model":"claude-sonnet-4-5","input":"hi","parallel_tool_calls":true}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "a2r suppressed tool_choice without tools",
		},
		{
			name:           "no_tools_with_tool_choice_auto",
			body:           `{"model":"claude-sonnet-4-5","input":"hi","tool_choice":"auto"}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "a2r suppressed tool_choice without tools",
		},
		{
			name:           "no_tools_with_tool_choice_required",
			body:           `{"model":"claude-sonnet-4-5","input":"hi","tool_choice":"required"}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "a2r suppressed tool_choice without tools",
		},
		{
			name:           "no_tools_with_tool_choice_none",
			body:           `{"model":"claude-sonnet-4-5","input":"hi","tool_choice":"none"}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "a2r suppressed tool_choice without tools",
		},
		{
			name:           "no_tools_with_tool_choice_object",
			body:           `{"model":"claude-sonnet-4-5","input":"hi","tool_choice":{"type":"function","name":"foo"}}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "a2r suppressed tool_choice without tools",
		},
		{
			name:           "empty_tools_array_with_parallel_false",
			body:           `{"model":"claude-sonnet-4-5","input":"hi","tools":[],"parallel_tool_calls":false}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "a2r suppressed tool_choice without tools",
		},
		{
			name:           "allowed_tools_auto_resulting_in_empty_tools",
			body:           `{"model":"claude-sonnet-4-5","input":"hi","tools":[{"type":"function","name":"a","parameters":{"type":"object"}}],"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[]}}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "a2r suppressed tool_choice without tools",
		},
		{
			name:           "valid_tools_with_parallel_false_synthesizes_auto",
			body:           `{"model":"claude-sonnet-4-5","input":"hi","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"parallel_tool_calls":false}`,
			wantTools:      true,
			wantToolChoice: true,
			wantChoiceType: "auto",
			wantDisablePar: boolPtr(true),
		},
		{
			name:           "empty_function_tool_choice_name_downgrades_to_auto",
			body:           `{"model":"claude-sonnet-4-5","input":"hi","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"tool_choice":{"type":"function","name":""}}`,
			wantTools:      true,
			wantToolChoice: true,
			wantChoiceType: "auto",
			wantLogMsg:     "a2r downgraded tool_choice with empty name",
		},
		{
			name:           "whitespace_custom_tool_choice_name_with_parallel_false_downgrades_to_auto",
			body:           `{"model":"claude-sonnet-4-5","input":"hi","tools":[{"type":"custom","name":"lookup"}],"tool_choice":{"type":"custom","name":"   "},"parallel_tool_calls":false}`,
			wantTools:      true,
			wantToolChoice: true,
			wantChoiceType: "auto",
			wantDisablePar: boolPtr(true),
			wantLogMsg:     "a2r downgraded tool_choice with empty name",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureProtocolLogs(t)
			out, err := ResponsesToAnthropic([]byte(tc.body), "claude-sonnet-4-5", false)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("invalid JSON output: %v (%s)", err, string(out))
			}

			if tc.wantTools {
				if len(arrOf(got["tools"])) == 0 {
					t.Fatalf("expected tools, got: %s", string(out))
				}
			} else if _, exists := got["tools"]; exists {
				t.Fatalf("expected no tools field, got: %s", string(out))
			}

			if tc.wantToolChoice {
				tcObj := mapOf(got["tool_choice"])
				if tcObj == nil {
					t.Fatalf("expected tool_choice, got: %s", string(out))
				}
				if tc.wantChoiceType != "" && str(tcObj["type"]) != tc.wantChoiceType {
					t.Fatalf("expected tool_choice.type=%q, got %v", tc.wantChoiceType, tcObj["type"])
				}
				if tc.wantDisablePar != nil {
					dp, ok := tcObj["disable_parallel_tool_use"].(bool)
					if !ok || dp != *tc.wantDisablePar {
						t.Fatalf("expected disable_parallel_tool_use=%v, got %v", *tc.wantDisablePar, tcObj["disable_parallel_tool_use"])
					}
				}
			} else if _, exists := got["tool_choice"]; exists {
				t.Fatalf("expected tool_choice omitted, got: %s", string(out))
			}

			logRaw := logBuf.String()
			if strings.Contains(logRaw, "SECRET_USER_PROMPT_DO_NOT_LOG") {
				t.Fatalf("sensitive prompt leaked into logs: %s", logRaw)
			}
			if tc.wantLogMsg != "" {
				recs := parseJSONLogRecords(t, logRaw)
				if !hasLogMessage(recs, tc.wantLogMsg) {
					t.Fatalf("expected log message %q in %s", tc.wantLogMsg, logRaw)
				}
			}
		})
	}
}

func TestAnthropicToResponses_BuiltinServerToolsAndToolChoice(t *testing.T) {
	longMCPName := "mcp__very_long_server_namespace_prefix_for_testing__execute_specialized_operation_v2"

	tests := []struct {
		name              string
		body              string
		wantErr           bool
		wantToolTypes     []string
		wantFunctionNames []string
		wantNoTools       bool
		wantToolChoice    any
		wantHasToolChoice bool
		wantParallelBool  *bool
		wantLogMsgs       []string
	}{
		{
			name: "web_search_versions_mapped_with_filters_and_location",
			body: `{
				"model":"gpt-5",
				"system":"SECRET_SYSTEM_sk-test-secret-12345",
				"messages":[{"role":"user","content":"SECRET_USER_PROMPT_DO_NOT_LOG"}],
				"tools":[
					{"type":"web_search_20250305","name":"web_search","allowed_domains":["example.com"]},
					{"type":"web_search_20260209","name":"web_search_v2","user_location":{"type":"approximate","country":"US"}}
				],
				"tool_choice":{"type":"tool","name":"web_search_v2"}
			}`,
			wantToolTypes:     []string{"web_search", "web_search"},
			wantHasToolChoice: true,
			wantToolChoice:    map[string]any{"type": "web_search"},
			wantLogMsgs:       []string{"a2r mapped anthropic builtin tool"},
		},
		{
			name: "custom_untyped_tool_named_web_search_stays_function",
			body: `{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"search"}],
				"tools":[{"name":"web_search","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}],
				"tool_choice":{"type":"tool","name":"web_search"}
			}`,
			wantToolTypes:     []string{"function"},
			wantFunctionNames: []string{"web_search"},
			wantHasToolChoice: true,
			wantToolChoice:    map[string]any{"type": "function", "name": "web_search"},
		},
		{
			name: "unsupported_server_tools_filtered_and_long_mcp_name_shortened",
			body: `{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"run"}],
				"tools":[
					{"type":"web_fetch_20250910","name":"web_fetch"},
					{"type":"code_execution_20250825","name":"code_execution"},
					{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"},
					{"type":"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"},
					{"type":"bash_20250124","name":"bash"},
					{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"},
					{"type":"computer_20251124","name":"computer"},
					{"type":"memory_20250818","name":"memory"},
					{"type":"advisor_20260301","name":"advisor"},
					{"type":"custom","name":"` + longMCPName + `","input_schema":{"type":"object"}},
					{"type":"FUNCTION","name":"local_fn","input_schema":{"type":"object"}}
				]
			}`,
			wantToolTypes:     []string{"function", "function"},
			wantFunctionNames: []string{"mcp__execute_specialized_operation_v2", "local_fn"},
			wantHasToolChoice: false,
			wantLogMsgs:       []string{"a2r filtered unsupported anthropic builtin tool"},
		},
		{
			name: "only_unsupported_builtin_tools_with_auto_omits_tool_choice_and_parallel",
			body: `{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"run"}],
				"tools":[
					{"type":"code_execution_20260120","name":"code_execution"},
					{"type":"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"}
				],
				"tool_choice":{"type":"auto","disable_parallel_tool_use":true}
			}`,
			wantNoTools:       true,
			wantHasToolChoice: false,
			wantLogMsgs: []string{
				"a2r filtered unsupported anthropic builtin tool",
				"a2r omitted tool_choice after tool filtering",
			},
		},
		{
			name: "only_unsupported_builtin_tools_forced_tool_choice_returns_error",
			body: `{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"run"}],
				"tools":[
					{"type":"code_execution_20260120","name":"code_execution"},
					{"type":"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"}
				],
				"tool_choice":{"type":"tool","name":"code_execution","disable_parallel_tool_use":true}
			}`,
			wantErr: true,
			wantLogMsgs: []string{
				"a2r filtered unsupported anthropic builtin tool",
				"a2r rejected tool_choice forcing filtered builtin tool",
			},
		},
		{
			name: "mixed_tools_forced_tool_choice_targeting_filtered_tool_returns_error",
			body: `{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"run"}],
				"tools":[
					{"type":"code_execution_20250522","name":"code_execution"},
					{"name":"read_file","input_schema":{"type":"object"}}
				],
				"tool_choice":{"type":"tool","name":"code_execution","disable_parallel_tool_use":true}
			}`,
			wantErr: true,
			wantLogMsgs: []string{
				"a2r filtered unsupported anthropic builtin tool",
				"a2r rejected tool_choice forcing filtered builtin tool",
			},
		},
		{
			name: "nameless_web_search_tool_maps_tool_choice_to_web_search",
			body: `{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"search"}],
				"tools":[{"type":"web_search_20250305"}],
				"tool_choice":{"type":"tool","name":"web_search"}
			}`,
			wantToolTypes:     []string{"web_search"},
			wantHasToolChoice: true,
			wantToolChoice:    map[string]any{"type": "web_search"},
			wantLogMsgs:       []string{"a2r mapped anthropic builtin tool"},
		},
		{
			name: "empty_tool_choice_name_with_tools_downgrades_to_auto",
			body: `{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"run"}],
				"tools":[{"name":"read_file","input_schema":{"type":"object"}}],
				"tool_choice":{"type":"tool","name":"   "}
			}`,
			wantToolTypes:     []string{"function"},
			wantFunctionNames: []string{"read_file"},
			wantHasToolChoice: true,
			wantToolChoice:    "auto",
			wantLogMsgs:       []string{"a2r downgraded tool_choice with empty name"},
		},
		{
			name: "empty_tool_choice_name_without_tools_omits_tool_choice_and_parallel",
			body: `{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"run"}],
				"tool_choice":{"type":"tool","name":"","disable_parallel_tool_use":true}
			}`,
			wantNoTools:       true,
			wantHasToolChoice: false,
			wantLogMsgs:       []string{"a2r omitted tool_choice with empty name"},
		},
		{
			name: "tool_choice_none_suppresses_parallel_tool_calls",
			body: `{
				"model":"gpt-5",
				"messages":[{"role":"user","content":"run"}],
				"tools":[{"name":"read_file","input_schema":{"type":"object"}}],
				"tool_choice":{"type":"none","disable_parallel_tool_use":true}
			}`,
			wantToolTypes:     []string{"function"},
			wantFunctionNames: []string{"read_file"},
			wantHasToolChoice: true,
			wantToolChoice:    "none",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureProtocolLogs(t)
			out, err := AnthropicToResponses([]byte(tc.body), "gpt-5", false)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for forced unsupported builtin tool, got output: %s", string(out))
				}
				if len(tc.wantLogMsgs) > 0 {
					recs := parseJSONLogRecords(t, logBuf.String())
					for _, wantMsg := range tc.wantLogMsgs {
						if !hasLogMessage(recs, wantMsg) {
							t.Fatalf("expected log message %q in %s", wantMsg, logBuf.String())
						}
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("invalid JSON output: %v (%s)", err, string(out))
			}

			if tc.wantNoTools {
				if _, exists := got["tools"]; exists {
					t.Fatalf("expected no tools in output, got: %s", string(out))
				}
			} else {
				toolsArr := arrOf(got["tools"])
				if len(toolsArr) != len(tc.wantToolTypes) {
					t.Fatalf("expected %d tools, got %d: %s", len(tc.wantToolTypes), len(toolsArr), string(out))
				}
				fnIdx := 0
				for i, wantType := range tc.wantToolTypes {
					toolObj := mapOf(toolsArr[i])
					if str(toolObj["type"]) != wantType {
						t.Fatalf("tool[%d].type mismatch: got %q, want %q", i, str(toolObj["type"]), wantType)
					}
					if wantType == "function" && fnIdx < len(tc.wantFunctionNames) {
						if str(toolObj["name"]) != tc.wantFunctionNames[fnIdx] {
							t.Fatalf("function tool name mismatch: got %q, want %q", str(toolObj["name"]), tc.wantFunctionNames[fnIdx])
						}
						fnIdx++
					}
				}
			}

			if tc.wantHasToolChoice {
				gotTC, exists := got["tool_choice"]
				if !exists {
					t.Fatalf("expected tool_choice in output, got: %s", string(out))
				}
				wb, _ := json.Marshal(tc.wantToolChoice)
				gb, _ := json.Marshal(gotTC)
				if string(wb) != string(gb) {
					t.Fatalf("tool_choice mismatch: want %s, got %s", wb, gb)
				}
			} else {
				if _, exists := got["tool_choice"]; exists {
					t.Fatalf("expected tool_choice omitted, got: %s", string(out))
				}
				if _, exists := got["parallel_tool_calls"]; exists {
					t.Fatalf("expected parallel_tool_calls omitted, got: %s", string(out))
				}
			}

			if tc.wantParallelBool != nil {
				p, ok := got["parallel_tool_calls"].(bool)
				if !ok || p != *tc.wantParallelBool {
					t.Fatalf("expected parallel_tool_calls=%v, got %v", *tc.wantParallelBool, got["parallel_tool_calls"])
				}
			}

			logRaw := logBuf.String()
			if strings.Contains(logRaw, "SECRET_USER_PROMPT_DO_NOT_LOG") || strings.Contains(logRaw, "sk-test-secret-12345") {
				t.Fatalf("sensitive prompt/secret leaked into logs: %s", logRaw)
			}
			if len(tc.wantLogMsgs) > 0 {
				recs := parseJSONLogRecords(t, logRaw)
				for _, wantMsg := range tc.wantLogMsgs {
					if !hasLogMessage(recs, wantMsg) {
						t.Fatalf("expected log message %q in %s", wantMsg, logRaw)
					}
				}
			}
		})
	}
}

func boolPtr(v bool) *bool { return &v }
