package openaianthropic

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

func TestOpenAIToAnthropic_NoToolChoiceWithoutTools(t *testing.T) {
	tests := []struct {
		name              string
		body              string
		wantTools         bool
		wantToolChoice    bool
		wantChoiceType    string
		wantDisablePar    *bool
		wantWebSearchTool bool
		wantLogMsg        string
	}{
		{
			name:           "no_tools_tool_choice_auto",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"SECRET_USER_PROMPT_DO_NOT_LOG"}],"tool_choice":"auto"}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "openaianthropic suppressed tool_choice without tools",
		},
		{
			name:           "no_tools_tool_choice_required",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tool_choice":"required"}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "openaianthropic suppressed tool_choice without tools",
		},
		{
			name:           "no_tools_tool_choice_none",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tool_choice":"none"}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "openaianthropic suppressed tool_choice without tools",
		},
		{
			name:           "no_tools_tool_choice_object_function",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tool_choice":{"type":"function","function":{"name":"foo"}}}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "openaianthropic suppressed tool_choice without tools",
		},
		{
			name:           "empty_tools_and_parallel_tool_calls_false",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tools":[],"parallel_tool_calls":false}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "openaianthropic suppressed tool_choice without tools",
		},
		{
			name:           "non_function_tools_only_with_tool_choice_required",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"custom","name":"x"}],"tool_choice":"required"}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "openaianthropic suppressed tool_choice without tools",
		},
		{
			name:           "web_search_options_null_with_parallel_tool_calls_false",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"web_search_options":null,"parallel_tool_calls":false}`,
			wantTools:      false,
			wantToolChoice: false,
			wantLogMsg:     "openaianthropic suppressed tool_choice without tools",
		},
		{
			name:              "web_search_options_only_with_parallel_tool_calls_false",
			body:              `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"search news"}],"web_search_options":{"search_context_size":"medium"},"parallel_tool_calls":false,"tool_choice":"auto"}`,
			wantTools:         true,
			wantToolChoice:    true,
			wantChoiceType:    "auto",
			wantDisablePar:    boolPtr(true),
			wantWebSearchTool: true,
			wantLogMsg:        "openaianthropic mapped web_search_options to anthropic tool",
		},
		{
			name:           "valid_tools_with_null_tool_choice_and_parallel_false",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"tool_choice":null,"parallel_tool_calls":false}`,
			wantTools:      true,
			wantToolChoice: true,
			wantChoiceType: "auto",
			wantDisablePar: boolPtr(true),
		},
		{
			name:           "valid_tools_with_tool_choice_none_and_parallel_false",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"tool_choice":"none","parallel_tool_calls":false}`,
			wantTools:      true,
			wantToolChoice: true,
			wantChoiceType: "none",
		},
		{
			name:           "empty_function_tool_choice_name_downgrades_to_auto",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"tool_choice":{"type":"function","function":{"name":""}}}`,
			wantTools:      true,
			wantToolChoice: true,
			wantChoiceType: "auto",
			wantLogMsg:     "openaianthropic downgraded tool_choice with empty name",
		},
		{
			name:           "whitespace_function_tool_choice_name_with_parallel_false_downgrades_to_auto",
			body:           `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"tool_choice":{"type":"function","function":{"name":"  "}},"parallel_tool_calls":false}`,
			wantTools:      true,
			wantToolChoice: true,
			wantChoiceType: "auto",
			wantDisablePar: boolPtr(true),
			wantLogMsg:     "openaianthropic downgraded tool_choice with empty name",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureProtocolLogs(t)
			out, err := OpenAIToAnthropic([]byte(tc.body), "claude-sonnet-4-5", false, false)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("invalid JSON output: %v (%s)", err, string(out))
			}

			toolsArr := arr(got["tools"])
			if tc.wantTools && len(toolsArr) == 0 {
				t.Fatalf("expected non-empty tools, got: %s", string(out))
			}
			if !tc.wantTools {
				if _, exists := got["tools"]; exists {
					t.Fatalf("expected no tools field, got: %s", string(out))
				}
			}
			if tc.wantWebSearchTool {
				foundWS := false
				for _, item := range toolsArr {
					if m := obj(item); m != nil && str(m["type"]) == "web_search_20250305" {
						foundWS = true
					}
				}
				if !foundWS {
					t.Fatalf("expected web_search_20250305 tool, got: %s", string(out))
				}
			}

			tcObj := obj(got["tool_choice"])
			if tc.wantToolChoice {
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

func TestAnthropicToOpenAI_BuiltinServerToolsAndToolChoice(t *testing.T) {
	tests := []struct {
		name              string
		body              string
		wantErr           bool
		wantToolNames     []string
		wantNoTools       bool
		wantToolChoice    any
		wantHasToolChoice bool
		wantParallelBool  *bool
		wantLogMsg        string
		wantFilteredCount int
	}{
		{
			name: "mixed_builtin_and_custom_tools_filter",
			body: `{
				"model":"gpt-4o",
				"system":"SECRET_SYSTEM_sk-test-secret-12345",
				"messages":[{"role":"user","content":"SECRET_USER_PROMPT_DO_NOT_LOG"}],
				"tools":[
					{"type":"web_search_20250305","name":"web_search"},
					{"type":"web_search_20260209","name":"web_search_v2"},
					{"type":"web_fetch_20250910","name":"web_fetch"},
					{"type":"code_execution_20250825","name":"code_execution"},
					{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"},
					{"type":"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"},
					{"type":"bash_20250124","name":"bash"},
					{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"},
					{"type":"computer_20250124","name":"computer"},
					{"type":"memory_20250818","name":"memory"},
					{"type":"advisor_20260301","name":"advisor"},
					{"name":"plain_tool","input_schema":{"type":"object"}},
					{"type":"custom","name":"custom_tool","input_schema":{"type":"object"}},
					{"type":"FUNCTION","name":"upper_fn_tool","input_schema":{"type":"object"}}
				]
			}`,
			wantToolNames:     []string{"plain_tool", "custom_tool", "upper_fn_tool"},
			wantHasToolChoice: false,
			wantLogMsg:        "openaianthropic filtered unsupported anthropic builtin tool",
			wantFilteredCount: 11,
		},
		{
			name: "all_builtin_tools_filtered_with_auto_omits_tool_choice_and_parallel",
			body: `{
				"model":"gpt-4o",
				"messages":[{"role":"user","content":"search"}],
				"tools":[
					{"type":"web_search_20250305","name":"web_search"},
					{"type":"bash_20250124","name":"bash"}
				],
				"tool_choice":{"type":"auto","disable_parallel_tool_use":true}
			}`,
			wantNoTools:       true,
			wantHasToolChoice: false,
			wantLogMsg:        "openaianthropic omitted tool_choice after tool filtering",
		},
		{
			name: "all_builtin_tools_filtered_forced_tool_choice_returns_error",
			body: `{
				"model":"gpt-4o",
				"messages":[{"role":"user","content":"search"}],
				"tools":[
					{"type":"web_search_20250305","name":"web_search"},
					{"type":"bash_20250124","name":"bash"}
				],
				"tool_choice":{"type":"tool","name":"web_search","disable_parallel_tool_use":true}
			}`,
			wantErr:    true,
			wantLogMsg: "openaianthropic rejected tool_choice forcing filtered builtin tool",
		},
		{
			name: "mixed_tools_forced_tool_choice_targeting_filtered_tool_returns_error",
			body: `{
				"model":"gpt-4o",
				"messages":[{"role":"user","content":"run"}],
				"tools":[
					{"type":"bash_20250124","name":"bash"},
					{"name":"read_file","input_schema":{"type":"object"}}
				],
				"tool_choice":{"type":"tool","name":"bash","disable_parallel_tool_use":true}
			}`,
			wantErr:    true,
			wantLogMsg: "openaianthropic rejected tool_choice forcing filtered builtin tool",
		},
		{
			name: "custom_tool_named_web_search_is_preserved",
			body: `{
				"model":"gpt-4o",
				"messages":[{"role":"user","content":"search"}],
				"tools":[{"name":"web_search","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}],
				"tool_choice":{"type":"tool","name":"web_search"}
			}`,
			wantToolNames:     []string{"web_search"},
			wantHasToolChoice: true,
			wantToolChoice:    map[string]any{"type": "function", "function": map[string]any{"name": "web_search"}},
		},
		{
			name: "regression_absent_tools_key_preserves_tool_choice_and_parallel",
			body: `{
				"model":"gpt-4o",
				"messages":[{"role":"user","content":"hi"}],
				"tool_choice":{"type":"tool","name":"lookup","disable_parallel_tool_use":true}
			}`,
			wantNoTools:       true,
			wantHasToolChoice: true,
			wantToolChoice:    map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}},
			wantParallelBool:  boolPtr(false),
		},
		{
			name: "nameless_web_search_mixed_with_custom_tool_forced_returns_error",
			body: `{
				"model":"gpt-4o",
				"messages":[{"role":"user","content":"search"}],
				"tools":[
					{"type":"web_search_20250305"},
					{"name":"read_file","input_schema":{"type":"object"}}
				],
				"tool_choice":{"type":"tool","name":"web_search"}
			}`,
			wantErr:    true,
			wantLogMsg: "openaianthropic rejected tool_choice forcing filtered builtin tool",
		},
		{
			name: "nameless_web_search_only_forced_returns_error",
			body: `{
				"model":"gpt-4o",
				"messages":[{"role":"user","content":"search"}],
				"tools":[{"type":"web_search_20250305"}],
				"tool_choice":{"type":"tool","name":"web_search","disable_parallel_tool_use":true}
			}`,
			wantErr:    true,
			wantLogMsg: "openaianthropic rejected tool_choice forcing filtered builtin tool",
		},
		{
			name: "empty_tool_choice_name_with_tools_downgrades_to_auto",
			body: `{
				"model":"gpt-4o",
				"messages":[{"role":"user","content":"run"}],
				"tools":[{"name":"read_file","input_schema":{"type":"object"}}],
				"tool_choice":{"type":"tool","name":""}
			}`,
			wantToolNames:     []string{"read_file"},
			wantHasToolChoice: true,
			wantToolChoice:    "auto",
			wantLogMsg:        "openaianthropic downgraded tool_choice with empty name",
		},
		{
			name: "empty_tool_choice_name_without_tools_omits_tool_choice_and_parallel",
			body: `{
				"model":"gpt-4o",
				"messages":[{"role":"user","content":"run"}],
				"tool_choice":{"type":"tool","name":"   ","disable_parallel_tool_use":true}
			}`,
			wantNoTools:       true,
			wantHasToolChoice: false,
			wantLogMsg:        "openaianthropic omitted tool_choice with empty name",
		},
		{
			name: "tool_choice_none_suppresses_parallel_tool_calls",
			body: `{
				"model":"gpt-4o",
				"messages":[{"role":"user","content":"run"}],
				"tools":[{"name":"read_file","input_schema":{"type":"object"}}],
				"tool_choice":{"type":"none","disable_parallel_tool_use":true}
			}`,
			wantToolNames:     []string{"read_file"},
			wantHasToolChoice: true,
			wantToolChoice:    "none",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logBuf := captureProtocolLogs(t)
			out, err := AnthropicToOpenAI([]byte(tc.body), "gpt-4o", false, false)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for forced unsupported builtin tool, got output: %s", string(out))
				}
				if tc.wantLogMsg != "" {
					recs := parseJSONLogRecords(t, logBuf.String())
					if !hasLogMessage(recs, tc.wantLogMsg) {
						t.Fatalf("expected log message %q in %s", tc.wantLogMsg, logBuf.String())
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
				toolsArr := arr(got["tools"])
				if len(toolsArr) != len(tc.wantToolNames) {
					t.Fatalf("expected %d tools (%v), got %d: %s", len(tc.wantToolNames), tc.wantToolNames, len(toolsArr), string(out))
				}
				for i, wantName := range tc.wantToolNames {
					toolObj := obj(toolsArr[i])
					fn := obj(toolObj["function"])
					if str(toolObj["type"]) != "function" || str(fn["name"]) != wantName {
						t.Fatalf("tool[%d] mismatch: got %+v, want name %q", i, toolObj, wantName)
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
			if tc.wantLogMsg != "" {
				recs := parseJSONLogRecords(t, logRaw)
				if !hasLogMessage(recs, tc.wantLogMsg) {
					t.Fatalf("expected log message %q in %s", tc.wantLogMsg, logRaw)
				}
				if tc.wantFilteredCount > 0 {
					count := 0
					for _, rec := range recs {
						if str(rec["msg"]) == tc.wantLogMsg {
							count++
						}
					}
					if count != tc.wantFilteredCount {
						t.Fatalf("expected %d filter log records, got %d", tc.wantFilteredCount, count)
					}
				}
			}
		})
	}
}

func boolPtr(v bool) *bool { return &v }
