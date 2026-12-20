package proxycore

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/metadata"
)

func TestParseSSEErrorPayloadVariants(t *testing.T) {
	t.Run("codex_server_is_overloaded_with_retry_after_headers", func(t *testing.T) {
		payload := `{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"The server is currently overloaded. Please try again later.","headers":{"retry-after":"343","retry-after-ms":"343000"}}}`
		info, ok := ParseSSEErrorPayload(payload)
		if !ok || info == nil {
			t.Fatalf("expected SSE error parsed, got ok=%v info=%+v", ok, info)
		}
		if info.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("StatusCode = %d, want 503", info.StatusCode)
		}
		if info.RetryAfterSeconds != 343 {
			t.Fatalf("RetryAfterSeconds = %d, want 343", info.RetryAfterSeconds)
		}
		if !strings.Contains(info.FormattedMessage(), "server_is_overloaded") {
			t.Fatalf("FormattedMessage missing code: %q", info.FormattedMessage())
		}
	})

	t.Run("retry_after_ms_fallback_ceils_to_seconds", func(t *testing.T) {
		payload := `{"type":"error","error":{"code":"server_is_overloaded","message":"overloaded","headers":{"retry-after-ms":"15500"}}}`
		info, ok := ParseSSEErrorPayload(payload)
		if !ok || info == nil {
			t.Fatalf("expected SSE error parsed")
		}
		if info.RetryAfterSeconds != 16 {
			t.Fatalf("RetryAfterSeconds = %d, want 16", info.RetryAfterSeconds)
		}
	})

	t.Run("responses_failed_usage_limit_maps_to_429", func(t *testing.T) {
		payload := `{"type":"response.failed","response":{"status":"failed","error":{"code":"usage_limit_reached","message":"You have reached your usage limit."}}}`
		info, ok := ParseSSEErrorPayload(payload)
		if !ok || info == nil {
			t.Fatalf("expected response.failed parsed")
		}
		if info.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("StatusCode = %d, want 429", info.StatusCode)
		}
		if !strings.Contains(info.FormattedMessage(), "usage_limit_reached") {
			t.Fatalf("unexpected formatted message: %q", info.FormattedMessage())
		}
	})

	t.Run("anthropic_overloaded_error_maps_to_503", func(t *testing.T) {
		payload := `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
		info, ok := ParseSSEErrorPayload(payload)
		if !ok || info == nil {
			t.Fatalf("expected anthropic error parsed")
		}
		if info.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("StatusCode = %d, want 503", info.StatusCode)
		}
	})

	t.Run("normal_events_not_treated_as_error", func(t *testing.T) {
		for _, p := range []string{
			`{"type":"response.completed","response":{"id":"r1","status":"completed","error":null}}`,
			`{"id":"c1","choices":[{"index":0,"delta":{"content":"ok"}}]}`,
			`{"type":"response.metadata","metadata":{"openai_chatgpt_moderation_metadata":{"content":"ok"}}}`,
		} {
			if info, ok := ParseSSEErrorPayload(p); ok {
				t.Fatalf("normal payload misclassified as SSE error: %s -> %+v", p, info)
			}
		}
	})
}

func TestHeadBufferExtendedHoldsCodexMetadataEvenWithNestedContent(t *testing.T) {
	b := NewSseHeadBuffer(true)
	warmups := []string{
		"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n",
		"event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\"}}\n\n",
		": keep-alive\n\n",
		"event: response.metadata\ndata: {\"type\":\"response.metadata\",\"openai_chatgpt_moderation_metadata\":{\"content\":\"nested-meta\"}}\n\n",
		"event: codex.response.metadata\ndata: {\"type\":\"codex.response.metadata\",\"content\":\"meta-only\"}\n\n",
	}
	for i, chunk := range warmups {
		if !b.TryHold(chunk) {
			t.Fatalf("warmup chunk #%d should be held, got released prematurely: %s", i+1, chunk)
		}
	}
	if b.Released() {
		t.Fatal("buffer must remain unreleased after metadata warmup chunks")
	}

	// 遇到流内错误事件立即释放，便于调用方识别并在首字节写出前触发回退。
	errChunk := "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"server_is_overloaded\",\"type\":\"service_unavailable_error\"}}\n\n"
	if b.TryHold(errChunk) {
		t.Fatal("error chunk must release head buffer")
	}
	if !b.Released() {
		t.Fatal("buffer should be marked released on error chunk")
	}
	if drained := b.Drain(); len(drained) != len(warmups) {
		t.Fatalf("expected %d buffered warmup chunks, got %d", len(warmups), len(drained))
	}

	// 正常正文输出 delta 立即释放。
	b2 := NewSseHeadBuffer(true)
	if !b2.TryHold(warmups[3]) {
		t.Fatal("response.metadata should be held")
	}
	if b2.TryHold("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n") {
		t.Fatal("output_text.delta must release head buffer")
	}
}

func TestTieredCooldownServerOverloadedCappedPerModel(t *testing.T) {
	clk := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	circuits := NewCircuitStore(2*time.Minute, 5)
	circuits.Now = func() time.Time { return clk }
	policy := NewCandidatePolicy(nil, circuits, nil)
	policy.Now = func() time.Time { return clk }
	ctx := context.Background()

	modelA := &metadata.RouteTarget{CircuitKey: metadata.CircuitKey{1}, SiteId: "site-codex-1", SiteName: "team1", SiteModelName: "gpt-5.4", UpstreamModelName: "gpt-5.4"}
	modelB := &metadata.RouteTarget{CircuitKey: metadata.CircuitKey{2}, SiteId: "site-codex-1", SiteName: "team1", SiteModelName: "gpt-5.4-mini", UpstreamModelName: "gpt-5.4-mini"}

	// 1. 503 server_is_overloaded + retry-after=343s -> 封顶 30s 短休息，且仅隔离当前模型 CircuitKey。
	policy.RecordFailure(ctx, modelA, http.StatusServiceUnavailable, "server_is_overloaded: currently overloaded", 343, true)
	if !circuits.IsBlocked(modelA.CircuitKey) {
		t.Fatal("modelA should enter short rest on 503 server_is_overloaded")
	}
	if circuits.IsBlocked(modelB.CircuitKey) {
		t.Fatal("other model on same site must not be blocked by model-scoped overload rest")
	}
	clk = clk.Add(29 * time.Second)
	if !circuits.IsBlocked(modelA.CircuitKey) {
		t.Fatal("modelA should still be resting at 29s")
	}
	clk = clk.Add(2 * time.Second) // 31s
	if circuits.IsBlocked(modelA.CircuitKey) {
		t.Fatal("modelA overload rest must be capped at 30s, not 343s")
	}

	// 2. 529 overloaded_error 无 retry-after -> 默认 15s 短休息。
	modelC := &metadata.RouteTarget{CircuitKey: metadata.CircuitKey{3}, SiteId: "site-anth-1", SiteName: "anth1", SiteModelName: "claude", UpstreamModelName: "claude"}
	policy.RecordFailure(ctx, modelC, 529, `{"type":"error","error":{"type":"overloaded_error"}}`, 0, true)
	if !circuits.IsBlocked(modelC.CircuitKey) {
		t.Fatal("modelC should enter default 15s rest on 529 overloaded_error")
	}
	clk = clk.Add(14 * time.Second)
	if !circuits.IsBlocked(modelC.CircuitKey) {
		t.Fatal("modelC should still be resting at 14s")
	}
	clk = clk.Add(2 * time.Second)
	if circuits.IsBlocked(modelC.CircuitKey) {
		t.Fatal("modelC should recover after 15s default overload rest")
	}

	// 3. retry-after 小于上限（8s）时尊重上游建议时长。
	modelD := &metadata.RouteTarget{CircuitKey: metadata.CircuitKey{4}, SiteId: "site-codex-2", SiteName: "team2", SiteModelName: "gpt-5.4", UpstreamModelName: "gpt-5.4"}
	policy.RecordFailure(ctx, modelD, http.StatusServiceUnavailable, "server_is_overloaded", 8, true)
	clk = clk.Add(7 * time.Second)
	if !circuits.IsBlocked(modelD.CircuitKey) {
		t.Fatal("modelD should still be resting at 7s")
	}
	clk = clk.Add(2 * time.Second)
	if circuits.IsBlocked(modelD.CircuitKey) {
		t.Fatal("modelD should recover after 8s")
	}

	// 4. 非过载 503 仍走常规失败计数（阈值 5 次才熔断，单次不直接进入休息）。
	modelE := &metadata.RouteTarget{CircuitKey: metadata.CircuitKey{5}, SiteId: "site-other", SiteName: "other", SiteModelName: "m", UpstreamModelName: "m"}
	policy.RecordFailure(ctx, modelE, http.StatusServiceUnavailable, "upstream maintenance error", 30, true)
	if circuits.IsBlocked(modelE.CircuitKey) {
		t.Fatal("non-overload 503 should follow regular circuit threshold instead of immediate rest")
	}
}

func TestQuotaExhaustionPhrasesAndNoRetryOnQuota429(t *testing.T) {
	for _, sample := range []string{
		`{"error":{"code":"insufficient_balance","message":"Insufficient balance"}}`,
		`{"error":{"message":"You have insufficient credits to continue"}}`,
		`{"error":{"code":"token_quota_exceeded","message":"Token quota exceeded"}}`,
		`{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`,
		`余额已用尽，请充值`,
		`积分不足`,
	} {
		if !LooksLikeQuotaExhaustion(sample) {
			t.Fatalf("expected LooksLikeQuotaExhaustion=true for %q", sample)
		}
		info, ok := ParseSSEErrorPayload(`{"type":"error","error":{"code":"insufficient_balance","message":"` + strings.ReplaceAll(sample, `"`, `'`) + `"}}`)
		if !ok || info.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("expected SSE quota error mapped to 429, got ok=%v info=%+v", ok, info)
		}
		body := info.ErrorPayloadJSON(false)
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("invalid ErrorPayloadJSON: %v (%s)", err, body)
		}
		errObj, _ := doc["error"].(map[string]any)
		if errObj["code"] != "insufficient_balance" || errObj["type"] != "rate_limit_error" {
			t.Fatalf("unexpected ErrorPayloadJSON: %s", body)
		}
	}

	// 上游 HTTP 429 返回配额耗尽（insufficient_balance）时，即使配置了 RateLimitRetryCount=3，
	// 也不得在同账号上无意义退避重发，必须单次立即失败交由上层切换候选。
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"insufficient_quota","code":"insufficient_balance","message":"Insufficient balance"}}`))
	}))
	defer srv.Close()

	fwd := NewForwarder()
	resp, failRes, _ := fwd.SendWithRetry(context.Background(), &ForwardRequest{
		TargetBaseURL:         srv.URL,
		TargetPath:            "responses",
		TargetAPIKey:          "sk-test",
		ProtocolType:          "Responses",
		TargetModelName:       "claude-opus-5-5",
		PreparedRequestBody:   []byte(`{"model":"claude-opus-5-5","input":"hi","stream":true}`),
		EnableStreaming:       true,
		RequestTimeoutSeconds: 5,
		RetryCount:            0,
		RateLimitRetryCount:   3,
	})
	if resp != nil || failRes == nil || failRes.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 failure, got resp=%v failRes=%+v", resp, failRes)
	}
	if hits.Load() != 1 {
		t.Fatalf("quota 429 must fail fast without local retries, got %d upstream hits", hits.Load())
	}
}
