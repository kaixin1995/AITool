package proxycore

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSseHeadBufferDoesNotFalsePositiveOnWorkBuddyEmptyFields(t *testing.T) {
	buf := NewSseHeadBuffer(false)
	emptyToolCalls := `data: {"id":"1","choices":[{"index":0,"delta":{"role":"assistant","content":"","tool_calls":[]},"finish_reason":""}]}` + "\n\n"
	if !buf.TryHold(emptyToolCalls) {
		t.Fatalf("SseHeadBuffer must hold chunk with empty tool_calls:[] and finish_reason:\"\"")
	}
	realReasoning := `data: {"id":"2","choices":[{"index":0,"delta":{"reasoning":"thinking...","tool_calls":[]},"finish_reason":""}]}` + "\n\n"
	if buf.TryHold(realReasoning) {
		t.Fatalf("SseHeadBuffer must release on non-empty reasoning field")
	}
}

func TestForwarderChannelPrepareGzipRetryAndSSEClean(t *testing.T) {
	var calls atomic.Int32
	var sawGzip atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var bodyBytes []byte
		if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
			sawGzip.Store(true)
			gr, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("invalid gzip body: %v", err)
				w.WriteHeader(400)
				return
			}
			bodyBytes, _ = io.ReadAll(gr)
			_ = gr.Close()
		} else {
			bodyBytes, _ = io.ReadAll(r.Body)
		}
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":11128,"msg":"unapproved channel"}`))
			return
		}
		if !strings.Contains(string(bodyBytes), `"retried":true`) {
			t.Errorf("expected retried body on attempt 2, got %s", string(bodyBytes))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"ok\",\"tool_calls\":[]},\"finish_reason\":\"\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	fwd := NewForwarder()
	fwd.ChannelPrepare = func(channel, targetPath string, headers http.Header, body []byte) ChannelPrepared {
		return ChannelPrepared{
			Body:     body,
			Headers:  headers,
			GzipBody: true,
			CleanSSEPayload: func(payload string) (string, bool) {
				return strings.ReplaceAll(payload, `,"tool_calls":[]`, ""), true
			},
			RetryOn400: func(b, errBody []byte, step int) ([]byte, bool) {
				if step == 0 && strings.Contains(string(errBody), "11128") {
					return []byte(`{"retried":true}`), true
				}
				return nil, false
			},
		}
	}

	h := http.Header{}
	h.Set(RewriteChannelHeader, "workbuddy-ai")
	resp, fail, _ := fwd.SendWithRetry(context.Background(), &ForwardRequest{
		TargetBaseURL:    srv.URL,
		EndpointPathMode: "versioned-base",
		TargetPath:       "chat/completions",
		TargetAPIKey:     "tok",
		ProtocolType:     "OpenAI",
		RequestBody:      []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
		EnableStreaming:  true,
		ForwardHeaders:   h,
	})
	if fail != nil || resp == nil {
		t.Fatalf("expected streaming success after 400 recovery, got fail=%+v", fail)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if !sawGzip.Load() {
		t.Fatal("expected gzip-compressed request body")
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls (initial 400 + recovery retry), got %d", calls.Load())
	}
	if strings.Contains(string(raw), `"tool_calls":[]`) {
		t.Fatalf("expected CleanSSEPayload to strip empty tool_calls:[], got: %s", string(raw))
	}
}
