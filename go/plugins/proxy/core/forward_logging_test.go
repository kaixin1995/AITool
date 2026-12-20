package proxycore

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestForwarderChannelFallbackAndRedactionLogs(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":11128,"msg":"retry"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	testLogger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	fwd := NewForwarder()
	fwd.Logger = testLogger
	fwd.ChannelPrepare = func(channel, targetPath string, headers http.Header, body []byte) ChannelPrepared {
		return ChannelPrepared{
			Body:    body,
			Headers: headers,
			RetryOn400: func(b, errBody []byte, step int) ([]byte, bool) {
				if step == 0 {
					return []byte(`{"model":"m","retried":true}`), true
				}
				return nil, false
			},
		}
	}

	// 1. 触发 WorkBuddy URL 特征兜底（含 URL query 敏感参数验证 SafeHost 剥离）+ 400 恢复重试日志
	res := fwd.Forward(context.Background(), &ForwardRequest{
		TargetBaseURL:         srv.URL + "?token=url-secret-xyz",
		EndpointPathMode:      "standard-root",
		TargetPath:            "chat/completions",
		TargetAPIKey:          "sk-secret-api-key",
		ProtocolType:          "OpenAI",
		TargetModelName:       "m",
		PreparedRequestBody:   []byte(`{"model":"m"}`),
		RequestTimeoutSeconds: 5,
		ForwardHeaders: http.Header{
			"X-Domain":      {"copilot.tencent.com"},
			"Authorization": {"Bearer tok-xyz"},
			"x-api-key":     {"secret-key-val"},
		},
	})
	if !res.Success {
		t.Fatalf("expected forward success after 400 retry, got %+v", res)
	}

	// 2. 触发显式渠道标记 Debug 日志
	_ = fwd.applyChannelPrepare(&ForwardRequest{
		TargetBaseURL:  srv.URL,
		TargetPath:     "chat/completions",
		ForwardHeaders: http.Header{RewriteChannelHeader: {"workbuddy-ai"}},
	}, []byte(`{}`))

	output := logBuf.String()
	for _, forbidden := range []string{"sk-secret-api-key", "tok-xyz", "secret-key-val", "url-secret-xyz"} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("log output leaked secret %q: %s", forbidden, output)
		}
	}

	lines := strings.Split(strings.TrimSpace(output), "\n")
	var sawFallback, sawRetry400, sawExplicit bool
	for _, line := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid log JSON line %q: %v", line, err)
		}
		switch rec["msg"] {
		case "proxy.forward: 触发 WorkBuddy 渠道特征兜底":
			if rec["level"] == "INFO" && rec["detectedChannel"] == "workbuddy" {
				sawFallback = true
			}
		case "proxy.forward: 渠道 400 恢复重试":
			if rec["level"] == "INFO" {
				sawRetry400 = true
			}
		case "proxy.forward: 应用渠道适配器":
			if rec["level"] == "DEBUG" && rec["channel"] == "workbuddy-ai" {
				sawExplicit = true
			}
		}
	}
	if !sawFallback || !sawRetry400 || !sawExplicit {
		t.Fatalf("missing expected log events: sawFallback=%v sawRetry400=%v sawExplicit=%v output=%s",
			sawFallback, sawRetry400, sawExplicit, output)
	}
}
