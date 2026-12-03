package inbound_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// TestChatToResponsesStablePromptCacheKeyAcrossTurns verifies that multi-turn
// /v1/chat/completions requests without explicit Session-Id headers still derive
// a stable Session-Id and prompt_cache_key across turns (matching .NET).
func TestChatToResponsesStablePromptCacheKeyAcrossTurns(t *testing.T) {
	h := newHarness(t)

	var mu sync.Mutex
	var sessionIDs []string
	var cacheKeys []string

	respUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := mustRead(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		sessionIDs = append(sessionIDs, r.Header.Get("Session-Id"))
		if k, ok := body["prompt_cache_key"].(string); ok {
			cacheKeys = append(cacheKeys, k)
		} else {
			cacheKeys = append(cacheKeys, "")
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","model":"gpt-6.2-sol","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	defer respUp.Close()

	// Link site to a CodexAccount so AccountIdentity is populated (triggering session_isolation).
	h.addSiteAndRoute(t, "site-codex-sess", respUp.URL, "Responses", "gpt-6.2-sol", "gpt-6.2-sol", 1)
	if _, err := h.backend.Writer().Exec(`UPDATE Sites SET ManagedSource='Codex' WHERE Id='site-codex-sess'`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.backend.Writer().Exec(`INSERT INTO CodexAccounts (Id, DisplayName, IsDisplayNameCustom, Email, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, CreatedAt) VALUES ('codex-acct-1', 'codex', 0, 'a@b.c', 'site-codex-sess', 1, 0, 0, 0, 0, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	// Disable SessionAffinityEnabled to verify fallbackSeed works independently of affinity toggle.
	if _, err := h.backend.Writer().Exec(`UPDATE SystemRuntimeSettings SET SessionAffinityEnabled=0 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	h.cache.Invalidate()

	turn1 := `{"model":"gpt-6.2-sol","stream":false,"messages":[{"role":"system","content":"sys"},{"role":"user","content":"solve this long agent task"}]}`
	turn2 := `{"model":"gpt-6.2-sol","stream":false,"messages":[{"role":"system","content":"sys"},{"role":"user","content":"solve this long agent task"},{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"result"}]}`

	for i, body := range []string{turn1, turn2} {
		resp := postJSON(t, h.server.URL+"/v1/chat/completions", "Bearer sk-client-test", "", body)
		respBody := string(mustRead(resp.Body))
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("turn %d failed: status=%d body=%s", i+1, resp.StatusCode, respBody)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sessionIDs) != 2 || len(cacheKeys) != 2 {
		t.Fatalf("expected 2 upstream requests, got sessions=%v keys=%v", sessionIDs, cacheKeys)
	}
	if sessionIDs[0] == "" || sessionIDs[0] != sessionIDs[1] {
		t.Fatalf("expected stable Session-Id across turns, got %v", sessionIDs)
	}
	if cacheKeys[0] == "" || cacheKeys[0] != cacheKeys[1] {
		t.Fatalf("expected stable prompt_cache_key across turns, got %v", cacheKeys)
	}
}
