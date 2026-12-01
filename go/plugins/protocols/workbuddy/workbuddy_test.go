package workbuddy

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWorkBuddyChatAdapterRewrite(t *testing.T) {
	in := `{"model":"deepseek","max_completion_tokens":2048,"messages":[{"role":"system","content":"x-anthropic-billing-header: foo\n"},{"role":"developer","content":"You are Claude Code, Anthropic’s official CLI for Claude. Codex CLI is an open source project led by OpenAI."},{"role":"user","content":"You are an AI agent powered by DeepSeek Harness."}]}`
	out := string(Rewrite([]byte(in)))

	var root map[string]any
	if err := json.Unmarshal([]byte(out), &root); err != nil {
		t.Fatal(err)
	}
	if _, hasOld := root["max_completion_tokens"]; hasOld || root["max_tokens"] != float64(2048) {
		t.Fatalf("expected max_completion_tokens normalized to max_tokens: %s", out)
	}
	msgs := root["messages"].([]any)
	// 纯计费行 system 移除后，首条变成了原先 developer -> system
	first := msgs[0].(map[string]any)
	if first["role"] != "system" {
		t.Fatalf("expected leading system message, got %+v", first)
	}
	content := first["content"].(string)
	if strings.Contains(content, "official CLI") || !strings.Contains(content, "Anthropic's CLI for Claude") {
		t.Fatalf("Claude phrase not normalized: %s", content)
	}
	if !strings.Contains(content, "The Codex CLI is an open source project led by OpenAI.") {
		t.Fatalf("Codex opening not normalized: %s", content)
	}
	// 幂等验证：二次改写无变化返回原串
	second := Rewrite([]byte(out))
	if string(second) != out {
		t.Fatalf("expected idempotent rewrite:\nfirst:  %s\nsecond: %s", out, string(second))
	}

	// 无 system 时补默认系统提示
	noSys := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	withSys := string(Rewrite([]byte(noSys)))
	if !strings.Contains(withSys, `"content":"You are a helpful assistant."`) {
		t.Fatalf("expected default leading system prompt: %s", withSys)
	}
}
