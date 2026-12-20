package proxycore

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newForwarder() *Forwarder { return NewForwarder() }

func baseReq(tsURL string, mutate func(*ForwardRequest)) *ForwardRequest {
	req := &ForwardRequest{
		TargetBaseURL: tsURL, EndpointPathMode: "standard-root", TargetPath: "chat/completions",
		TargetAPIKey: "sk-test", ProtocolType: "OpenAI", TargetModelName: "test",
		RequestBody:     []byte(`{"model":"test","stream":false,"messages":[]}`),
		EnableStreaming: false, RequestTimeoutSeconds: 10, RetryCount: 0,
		RateLimitRetryCount: 3, ForwardHeaders: http.Header{},
	}
	if mutate != nil {
		mutate(req)
	}
	return req
}

// 非流式 JSON 直通成功 + usage 提取。
func TestForwardNonStreamingSuccess(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("路径异常: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("鉴权头异常: %s", r.Header.Get("Authorization"))
		}
		var body map[string]any
		_ = jsonUnmarshalForTest(r.Body, &body)
		if body["model"] != "gpt-x" {
			t.Errorf("model 未改写: %v", body["model"])
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":120,"prompt_tokens_details":{"cached_tokens":45},"completion_tokens":7}}`)
	}))
	defer ts.Close()
	res := newForwarder().Forward(context.Background(),
		baseReq(ts.URL, func(r *ForwardRequest) {
			r.TargetModelName = "gpt-x"
			r.RequestBody = []byte(`{"model":"old","stream":false,"messages":[]}`)
		}))
	if !res.Success {
		t.Fatalf("应成功: %+v", res)
	}
	if res.StatusCode != 200 || !strings.Contains(string(res.Body), "hello") {
		t.Fatalf("响应异常: %+v", res)
	}
	// 口径：Input 不含缓存（120-45=75）
	if res.InputTokens != 75 || res.CachedTokens != 45 || res.OutputTokens != 7 {
		t.Fatalf("usage 口径异常: %d/%d/%d", res.InputTokens, res.CachedTokens, res.OutputTokens)
	}
	if res.TotalDurationMs <= 0 {
		t.Fatal("耗时应为正")
	}
}

// 429 Retry-After 退避后成功。
func TestForward429RetryThenSuccess(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":1}}`)
	}))
	defer ts.Close()
	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, nil))
	if !res.Success || calls.Load() != 2 {
		t.Fatalf("429 重试应成功: %+v calls=%d", res, calls.Load())
	}
	if res.RateLimitRetryCount != 1 {
		t.Fatalf("重试计数应 1: %d", res.RateLimitRetryCount)
	}
	if res.InputTokens != 10 || res.OutputTokens != 1 {
		t.Fatalf("usage: %d/%d", res.InputTokens, res.OutputTokens)
	}
}

// 401 刷新回调重发（不消耗常规重试预算）。
func TestForward401RefreshCallback(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer sk-stale" && calls.Add(1) <= 1 {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"expired"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"fresh"}}]}`)
	}))
	defer ts.Close()
	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, func(r *ForwardRequest) {
		r.TargetAPIKey = "sk-stale"
		r.RefreshAPIKey = func(old string) (string, error) { return "sk-fresh", nil }
	}))
	if !res.Success || !strings.Contains(string(res.Body), "fresh") {
		t.Fatalf("401 刷新应成功: %+v", res)
	}
}

// 非流式请求上游回 Responses SSE → completed 聚合。
func TestForwardResponsesSSEAggregation(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"你好\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"，世界\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"你好，世界\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":3}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer ts.Close()
	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, func(r *ForwardRequest) {
		r.ProtocolType = "Responses"
	}))
	if !res.Success || !strings.Contains(string(res.Body), "你好，世界") {
		t.Fatalf("Responses SSE 聚合失败: %+v body=%s", res, res.Body)
	}
	if res.InputTokens != 5 || res.OutputTokens != 3 {
		t.Fatalf("聚合 usage: %d/%d", res.InputTokens, res.OutputTokens)
	}
}

// 流式透传：首块时间/取消语义。
func TestForwardStreaming(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
		f.Flush()
		time.Sleep(30 * time.Millisecond)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		f.Flush()
	}))
	defer ts.Close()
	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, func(r *ForwardRequest) {
		r.EnableStreaming = true
	}))
	if !res.Success || res.IsStreamInterrupted {
		t.Fatalf("流式应成功: %+v", res)
	}
	if !res.HasStartedStreaming || res.FirstTokenMs < 0 {
		t.Fatalf("首块时间异常: %+v", res)
	}
	if res.InputTokens != 3 || res.OutputTokens != 2 {
		t.Fatalf("流式 usage: %d/%d", res.InputTokens, res.OutputTokens)
	}
}

// 客户端取消：IsCanceled 不重试。
func TestForwardClientCancel(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, `{"choices":[{"message":{"content":"late"}}]}`)
	}))
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	res := newForwarder().Forward(ctx, baseReq(ts.URL, nil))
	if !res.IsCanceled || res.Success {
		t.Fatalf("应取消: %+v", res)
	}
}

// 端点路径解析（standard-root/versioned-base）。
func TestEndpointPathResolution(t *testing.T) {
	if got := BuildUpstreamURL("https://a.example.com/", "standard-root", "chat/completions"); got != "https://a.example.com/v1/chat/completions" {
		t.Fatalf("standard-root: %s", got)
	}
	if got := BuildUpstreamURL("https://a.example.com", "versioned-base", "v1/messages"); got != "https://a.example.com/v1/messages" {
		t.Fatalf("versioned-base: %s", got)
	}
}

func jsonUnmarshalForTest(r io.Reader, dest any) error {
	return json.NewDecoder(r).Decode(dest)
}

func TestForwardHeaderInjectionRejected(t *testing.T) {
	called := atomic.Bool{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
		w.WriteHeader(200)
	}))
	defer ts.Close()
	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, func(r *ForwardRequest) {
		r.ForwardHeaders = http.Header{"X-Test": []string{"ok\r\nX-Injected: bad"}}
	}))
	if res.Success || called.Load() {
		t.Fatalf("expected CR/LF header injection rejected before upstream dial, got %+v called=%v", res, called.Load())
	}
}

func TestForwardErrorBodyCapped8KB(t *testing.T) {
	bigErr := strings.Repeat("E", 32*1024)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, bigErr)
	}))
	defer ts.Close()
	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, nil))
	if res.Success || res.StatusCode != 502 {
		t.Fatalf("expected 502 failure, got %+v", res)
	}
	if len(res.Body) > maxErrorResponseBody {
		t.Fatalf("expected error body capped to <=%d bytes, got %d", maxErrorResponseBody, len(res.Body))
	}
}

func TestForwardStreamingEstablishVsIdleTimeout(t *testing.T) {
	// 1. Slow header > 1s RequestTimeoutSeconds => 504 on both Forward and SendWithRetry.
	slowHeaderSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1200 * time.Millisecond)
		w.WriteHeader(200)
	}))
	defer slowHeaderSrv.Close()

	res := newForwarder().Forward(context.Background(), baseReq(slowHeaderSrv.URL, func(r *ForwardRequest) {
		r.EnableStreaming = true
		r.RequestTimeoutSeconds = 1
		r.StreamIdleTimeoutSeconds = 2
	}))
	if res.Success || res.StatusCode != 504 {
		t.Fatalf("expected 504 on slow establish header in Forward, got %+v", res)
	}

	resp, failRes, _ := newForwarder().SendWithRetry(context.Background(), baseReq(slowHeaderSrv.URL, func(r *ForwardRequest) {
		r.EnableStreaming = true
		r.RequestTimeoutSeconds = 1
		r.StreamIdleTimeoutSeconds = 2
	}))
	if resp != nil || failRes == nil || failRes.StatusCode != 504 {
		t.Fatalf("expected 504 on slow establish header in SendWithRetry, got resp=%v fail=%+v", resp, failRes)
	}

	// 2. Fast header + 1.4s total stream duration (>1s establish timeout, <2s idle timeout) succeeds!
	longStreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for i := 0; i < 4; i++ {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"%d\"}}]}\n\n", i)
			f.Flush()
			time.Sleep(350 * time.Millisecond)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		f.Flush()
	}))
	defer longStreamSrv.Close()

	res2 := newForwarder().Forward(context.Background(), baseReq(longStreamSrv.URL, func(r *ForwardRequest) {
		r.EnableStreaming = true
		r.RequestTimeoutSeconds = 1
		r.StreamIdleTimeoutSeconds = 2
	}))
	if !res2.Success || res2.IsStreamInterrupted {
		t.Fatalf("stream exceeding establish timeout but active within idle timeout should succeed: %+v", res2)
	}

	resp2, failRes2, _ := newForwarder().SendWithRetry(context.Background(), baseReq(longStreamSrv.URL, func(r *ForwardRequest) {
		r.EnableStreaming = true
		r.RequestTimeoutSeconds = 1
		r.StreamIdleTimeoutSeconds = 2
	}))
	if resp2 == nil || failRes2 != nil {
		t.Fatalf("SendWithRetry stream connect should succeed: resp=%v fail=%+v", resp2, failRes2)
	}
	bodyBytes, err := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if err != nil || !strings.Contains(string(bodyBytes), "[DONE]") {
		t.Fatalf("SendWithRetry stream body interrupted prematurely: err=%v body=%s", err, string(bodyBytes))
	}
}

func TestExtractUsageFromChunkProtocols(t *testing.T) {
	cases := []struct {
		name            string
		proto           string
		chunk           string
		in, cached, out int64
	}{
		{
			name:   "responses_raw_json",
			proto:  "Responses",
			chunk:  `{"type":"response.completed","response":{"id":"r1","status":"completed","usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":30},"output_tokens":15}}}`,
			in:     90,
			cached: 30,
			out:    15,
		},
		{
			name:   "responses_sse_framed",
			proto:  "Responses",
			chunk:  "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"usage\":{\"input_tokens\":80,\"input_tokens_details\":{\"cached_tokens\":20},\"output_tokens\":10}}}\n\n",
			in:     60,
			cached: 20,
			out:    10,
		},
		{
			name:   "anthropic_message_start_raw_json",
			proto:  "Anthropic",
			chunk:  `{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":50,"cache_read_input_tokens":12,"output_tokens":3}}}`,
			in:     50,
			cached: 12,
			out:    3,
		},
		{
			name:   "openai_raw_json",
			proto:  "OpenAI",
			chunk:  `{"id":"c1","choices":[],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":40},"completion_tokens":25}}`,
			in:     60,
			cached: 40,
			out:    25,
		},
		{
			name:   "gemini_wrapped_raw_json",
			proto:  "Gemini",
			chunk:  `{"response":{"usageMetadata":{"promptTokenCount":70,"cachedContentTokenCount":10,"candidatesTokenCount":9,"thoughtsTokenCount":3}}}`,
			in:     60,
			cached: 10,
			out:    12,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, cached, out, ok := ExtractUsageFromChunk([]byte(tc.chunk), tc.proto)
			if !ok || in != tc.in || cached != tc.cached || out != tc.out {
				t.Fatalf("got %d/%d/%d ok=%v, want %d/%d/%d ok=true", in, cached, out, ok, tc.in, tc.cached, tc.out)
			}
		})
	}
}

func TestForwardResponsesNonStreamingWithNullErrorSucceeds(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Real Responses API responses always include "error": null.
		fmt.Fprint(w, `{"id":"resp_1","object":"response","status":"completed","error":null,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello responses"}]}],"usage":{"input_tokens":20,"input_tokens_details":{"cached_tokens":5},"output_tokens":4}}`)
	}))
	defer ts.Close()

	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, func(r *ForwardRequest) {
		r.ProtocolType = "Responses"
		r.TargetPath = "responses"
		r.RequestBody = []byte(`{"model":"gpt-6.1-sol","input":"hi","stream":false}`)
	}))
	if !res.Success || res.StatusCode != 200 || !strings.Contains(string(res.Body), "hello responses") {
		t.Fatalf("responses JSON with error:null should succeed, got: %+v", res)
	}
	if res.InputTokens != 15 || res.CachedTokens != 5 || res.OutputTokens != 4 {
		t.Fatalf("unexpected usage: %d/%d/%d", res.InputTokens, res.CachedTokens, res.OutputTokens)
	}

	// Non-null error object must still be rejected as unusable.
	if hasUsableResponse([]byte(`{"id":"resp_err","error":{"message":"boom"},"output":[{"type":"message"}]}`), "Responses") {
		t.Fatalf("non-null error field must be rejected")
	}
}

func TestForwardForceStreamChatToolCallsAndIncludeUsage(t *testing.T) {
	var seenBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf [4096]byte
		n, _ := r.Body.Read(buf[:])
		seenBody = string(buf[:n])
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"lead \",\"tool_calls\":[{\"index\":2,\"id\":\"call_2\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"k\\\":\\\"v\\\"}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":30,\"prompt_tokens_details\":{\"cached_tokens\":10},\"completion_tokens\":8}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer ts.Close()

	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, func(r *ForwardRequest) {
		r.EnableStreaming = false
		r.ForwardHeaders = http.Header{ForceStreamHeader: []string{"true"}}
	}))
	if !res.Success || !strings.Contains(seenBody, `"include_usage":true`) {
		t.Fatalf("force-stream should inject include_usage and succeed: %+v seen=%s", res, seenBody)
	}
	bodyStr := string(res.Body)
	if !strings.Contains(bodyStr, `"call_2"`) || !strings.Contains(bodyStr, `"lead "`) {
		t.Fatalf("expected sparse tool_calls and leading text preserved: %s", bodyStr)
	}
	if res.InputTokens != 20 || res.CachedTokens != 10 || res.OutputTokens != 8 {
		t.Fatalf("unexpected usage: %d/%d/%d", res.InputTokens, res.CachedTokens, res.OutputTokens)
	}
}

func TestForwardNonStreamingCodexResponsesStreamAggregation(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"fc_1\",\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\\\"SH\\\"}\"}}\n\n")
		fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_codex\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":50,\"input_tokens_details\":{\"cached_tokens\":15},\"output_tokens\":9}}}\n\n")
	}))
	defer ts.Close()

	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, func(r *ForwardRequest) {
		r.ProtocolType = "Responses"
		r.TargetPath = "responses"
		r.EnableStreaming = false
		r.PreparedRequestBody = []byte(`{"model":"gpt-5","input":"hi","stream":true}`)
	}))
	if !res.Success || !strings.Contains(string(res.Body), `"get_weather"`) {
		t.Fatalf("non-streaming Codex Responses should aggregate SSE output_item.done: %+v body=%s", res, string(res.Body))
	}
	if res.InputTokens != 35 || res.CachedTokens != 15 || res.OutputTokens != 9 {
		t.Fatalf("unexpected usage: %d/%d/%d", res.InputTokens, res.CachedTokens, res.OutputTokens)
	}
}

func TestForwardAnthropicDefaultVersionAndCumulativeSSEUsage(t *testing.T) {
	var gotVersion, gotBeta, gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotVersion = r.Header.Get("anthropic-version")
		gotBeta = r.Header.Get("anthropic-beta")
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":40,\"cache_read_input_tokens\":12,\"output_tokens\":1}}}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":18}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer ts.Close()

	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, func(r *ForwardRequest) {
		r.ProtocolType = "Anthropic"
		r.TargetPath = "messages"
		r.EnableStreaming = true
		r.ForwardHeaders = http.Header{AuthModeHeader: []string{"bearer"}}
	}))
	if !res.Success {
		t.Fatalf("anthropic stream should succeed: %+v", res)
	}
	if gotVersion != "2023-06-01" || !strings.Contains(gotBeta, "oauth-2025-04-20") || gotAuth != "Bearer sk-test" {
		t.Fatalf("unexpected anthropic headers: ver=%q beta=%q auth=%q", gotVersion, gotBeta, gotAuth)
	}
	if res.InputTokens != 40 || res.CachedTokens != 12 || res.OutputTokens != 18 {
		t.Fatalf("message_delta must not zero message_start input/cached: %d/%d/%d", res.InputTokens, res.CachedTokens, res.OutputTokens)
	}
}

func TestExtractUsageGeminiSSEWithThoughts(t *testing.T) {
	sse := "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}],\"usageMetadata\":{\"promptTokenCount\":100,\"cachedContentTokenCount\":30,\"candidatesTokenCount\":10,\"thoughtsTokenCount\":7}}}\n\n" +
		"data: {\"response\":{\"candidates\":[{\"finishReason\":\"STOP\"}]}}\n\n"
	if !geminiSSEHasFinishReason(sse) {
		t.Fatal("expected finishReason detected")
	}
	if geminiSSEHasFinishReason("data: {\"response\":{\"candidates\":[{\"finishReason\":null}]}}\n\n") {
		t.Fatal("null finishReason must not count as complete")
	}
	in, cached, out := ExtractUsage([]byte(sse), "Gemini")
	if in != 70 || cached != 30 || out != 17 {
		t.Fatalf("gemini SSE usage mismatch: %d/%d/%d", in, cached, out)
	}
}

func TestForwardForceStreamSSEOverloadReturns503AndRetryAfter(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_ov\"}}\n\n")
		fmt.Fprint(w, "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_ov\"}}\n\n")
		fmt.Fprint(w, "event: response.metadata\ndata: {\"type\":\"response.metadata\",\"openai_chatgpt_moderation_metadata\":{\"flagged\":false}}\n\n")
		fmt.Fprint(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"service_unavailable_error\",\"code\":\"server_is_overloaded\",\"message\":\"The server is currently overloaded.\",\"headers\":{\"retry-after\":\"343\",\"retry-after-ms\":\"343000\"}}}\n\n")
	}))
	defer ts.Close()

	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, func(r *ForwardRequest) {
		r.ProtocolType = "Responses"
		r.TargetPath = "responses"
		r.EnableStreaming = false
		r.PreparedRequestBody = []byte(`{"model":"gpt-5.4","input":"hi","stream":true}`)
	}))
	if res.Success {
		t.Fatalf("expected failure on SSE server_is_overloaded, got %+v", res)
	}
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected StatusCode=503 (never 200), got %d (%+v)", res.StatusCode, res)
	}
	if res.RetryAfterSeconds != 343 {
		t.Fatalf("expected RetryAfterSeconds=343, got %d", res.RetryAfterSeconds)
	}
	if !strings.Contains(res.ErrorMessage, "server_is_overloaded") {
		t.Fatalf("expected ErrorMessage to retain server_is_overloaded, got %q", res.ErrorMessage)
	}
}

func TestForwardForceStreamTruncatedSSEReturns502Not200(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_cut\"}}\n\n")
	}))
	defer ts.Close()

	res := newForwarder().Forward(context.Background(), baseReq(ts.URL, func(r *ForwardRequest) {
		r.ProtocolType = "Responses"
		r.TargetPath = "responses"
		r.EnableStreaming = false
		r.PreparedRequestBody = []byte(`{"model":"gpt-5.4","input":"hi","stream":true}`)
	}))
	if res.Success {
		t.Fatalf("expected failure on truncated SSE, got %+v", res)
	}
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected StatusCode=502 (never 200), got %d (%+v)", res.StatusCode, res)
	}
}
