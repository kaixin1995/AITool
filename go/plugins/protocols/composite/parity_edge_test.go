package composite

import (
	"strings"
	"testing"
)

func TestOpenAIToResponsesSessionUsageAndRandomID(t *testing.T) {
	if randomID() == "bridge" || len(randomID()) < 8 {
		t.Fatalf("randomID must not be static stub, got %q", randomID())
	}
	sess := newStreamSession("Responses", "OpenAI", "gpt-5", nil)
	if sess == nil {
		t.Fatal("expected stream session")
	}
	_ = sess.Start("gpt-5")
	_ = sess.Feed("", `{"choices":[{"delta":{"role":"assistant","content":"hi"}}]}`)
	_ = sess.Feed("", `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
	_ = sess.Feed("", `{"choices":[],"usage":{"prompt_tokens":44,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens":12}}`)
	tail := sess.Complete()
	_ = tail
	in, cached, out := sess.Usage()
	if in != 40 || cached != 4 || out != 12 {
		t.Fatalf("expected normalized net Usage() propagated from session, got %d/%d/%d", in, cached, out)
	}
	bad := sess.Feed("", `{invalid-json`)
	if bad != "" || !sess.ConversionFailed() {
		t.Fatalf("expected ConversionFailed on corrupt JSON")
	}
	if strings.Contains(randomID(), "bridge000") {
		t.Fatalf("unexpected fallback id")
	}
}
