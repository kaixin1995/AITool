package composite

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRegistryStreamAndCompactMatrix(t *testing.T) {
	reg := Registry()
	if reg == nil || reg.NewStreamSession == nil || reg.Compact == nil {
		t.Fatal("Registry missing stream or compact hooks")
	}

	// Same-protocol returns nil (passthrough)
	if s := reg.NewStreamSession("OpenAI", "OpenAI", "gpt-4o", nil); s != nil {
		t.Fatalf("expected nil for same-protocol passthrough, got %T", s)
	}

	cases := []struct {
		name      string
		client    string
		upstream  string
		event     string
		payload   string
		wantSub   string
		wantIn    int64
		wantOut   int64
	}{
		{
			name:     "OpenAI<-Anthropic",
			client:   "OpenAI",
			upstream: "Anthropic",
			event:    "message_start",
			payload:  `{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":5,"output_tokens":0}}}`,
			wantSub:  `"role":"assistant"`,
			wantIn:   5,
		},
		{
			name:     "OpenAI<-Responses",
			client:   "OpenAI",
			upstream: "Responses",
			event:    "response.output_text.delta",
			payload:  `{"type":"response.output_text.delta","delta":"hi"}`,
			wantSub:  `"content":"hi"`,
		},
		{
			name:     "OpenAI<-Gemini",
			client:   "OpenAI",
			upstream: "Gemini",
			payload:  `{"candidates":[{"content":{"parts":[{"text":"hey"}]}}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`,
			wantSub:  `"content":"hey"`,
			wantIn:   3,
			wantOut:  2,
		},
		{
			name:     "Anthropic<-OpenAI",
			client:   "Anthropic",
			upstream: "OpenAI",
			payload:  `{"id":"chatcmpl-1","choices":[{"delta":{"content":"yo"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1}}`,
			wantSub:  `content_block_delta`,
			wantIn:   4,
			wantOut:  1,
		},
		{
			name:     "Anthropic<-Responses",
			client:   "Anthropic",
			upstream: "Responses",
			event:    "response.output_text.delta",
			payload:  `{"type":"response.output_text.delta","delta":"ok"}`,
			wantSub:  `"text":"ok"`,
		},
		{
			name:     "Anthropic<-Gemini",
			client:   "Anthropic",
			upstream: "Gemini",
			payload:  `{"candidates":[{"content":{"parts":[{"text":"gem"}]}}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":2}}`,
			wantSub:  `"text":"gem"`,
			wantIn:   7,
			wantOut:  2,
		},
		{
			name:     "Responses<-OpenAI",
			client:   "Responses",
			upstream: "OpenAI",
			payload:  `{"choices":[{"delta":{"role":"assistant","content":"resp"}}]}`,
			wantSub:  `response.output_text.delta`,
		},
		{
			name:     "Responses<-Anthropic",
			client:   "Responses",
			upstream: "Anthropic",
			event:    "content_block_delta",
			payload:  `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ra"}}`,
			wantSub:  `response.output_text.delta`,
		},
		{
			name:     "Responses<-Gemini",
			client:   "Responses",
			upstream: "Gemini",
			payload:  `{"candidates":[{"content":{"parts":[{"text":"rg"}]}}]}`,
			wantSub:  `response.output_text.delta`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := reg.NewStreamSession(tc.client, tc.upstream, "test-model", []byte(`{"model":"test-model"}`))
			if sess == nil {
				t.Fatalf("NewStreamSession(%s<-%s) returned nil", tc.client, tc.upstream)
			}
			got := sess.Start("test-model") + sess.Feed(tc.event, tc.payload) + sess.Complete()
			if !strings.Contains(got, tc.wantSub) {
				t.Fatalf("output missing %q:\n%s", tc.wantSub, got)
			}
			if sess.ConversionFailed() {
				t.Fatalf("unexpected ConversionFailed=true")
			}
			in, _, out := sess.Usage()
			if tc.wantIn > 0 && in != tc.wantIn {
				t.Fatalf("inTokens=%d want %d", in, tc.wantIn)
			}
			if tc.wantOut > 0 && out != tc.wantOut {
				t.Fatalf("outTokens=%d want %d", out, tc.wantOut)
			}
		})
	}

	// Verify ChatResponseToComp
	comp := reg.ChatResponseToComp([]byte(`{"id":"c1","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`))
	var parsed map[string]any
	if err := json.Unmarshal(comp, &parsed); err != nil || parsed["object"] != "text_completion" {
		t.Fatalf("unexpected legacy completion response: %s (%v)", string(comp), err)
	}
}
