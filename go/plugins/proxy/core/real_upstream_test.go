package proxycore

// 真实上游冒烟（默认跳过；设置 AI_TOOL_REAL_UPSTREAM=1 后运行）：
//   AI_TOOL_REAL_UPSTREAM=1 AI_TOOL_REAL_BASE=http://192.168.3.8:5029 \
//   AI_TOOL_REAL_KEY=sk-xxx AI_TOOL_REAL_MODEL=test go test -race -run TestReal ./plugins/proxy/core/
// 纪律：只做只读转发冒烟，不触碰管理面；失败不视为代码回归（上游/网络原因单独归因）。

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func realEnv() (base, key, model string, ok bool) {
	if os.Getenv("AI_TOOL_REAL_UPSTREAM") != "1" {
		return "", "", "", false
	}
	base = os.Getenv("AI_TOOL_REAL_BASE")
	key = os.Getenv("AI_TOOL_REAL_KEY")
	model = os.Getenv("AI_TOOL_REAL_MODEL")
	if base == "" || key == "" || model == "" {
		return "", "", "", false
	}
	return base, key, model, true
}

func TestRealUpstreamNonStreaming(t *testing.T) {
	base, key, model, ok := realEnv()
	if !ok {
		t.Skip("未设置 AI_TOOL_REAL_UPSTREAM")
	}
	f := NewForwarder()
	res := f.Forward(context.Background(), &ForwardRequest{
		TargetBaseURL: base, EndpointPathMode: "standard-root", TargetPath: "chat/completions",
		TargetAPIKey: key, ProtocolType: "OpenAI", TargetModelName: model,
		RequestBody:     []byte(`{"messages":[{"role":"user","content":"回复两个字：好的"}]}`),
		EnableStreaming: false, RequestTimeoutSeconds: 60, RetryCount: 0,
		RateLimitRetryCount: 0, ForwardHeaders: headerOf(),
	})
	if !res.Success {
		t.Fatalf("真实非流式失败: %+v body=%s", res, res.Body)
	}
	t.Logf("非流式 OK: status=%d input=%d cached=%d output=%d body=%s",
		res.StatusCode, res.InputTokens, res.CachedTokens, res.OutputTokens, truncated(string(res.Body), 200))
}

func TestRealUpstreamStreaming(t *testing.T) {
	base, key, model, ok := realEnv()
	if !ok {
		t.Skip("未设置 AI_TOOL_REAL_UPSTREAM")
	}
	f := NewForwarder()
	res := f.Forward(context.Background(), &ForwardRequest{
		TargetBaseURL: base, EndpointPathMode: "standard-root", TargetPath: "chat/completions",
		TargetAPIKey: key, ProtocolType: "OpenAI", TargetModelName: model,
		RequestBody:     []byte(`{"stream":true,"messages":[{"role":"user","content":"从1数到5"}]}`),
		EnableStreaming: true, RequestTimeoutSeconds: 90, RetryCount: 0,
		RateLimitRetryCount: 0, ForwardHeaders: headerOf(),
	})
	if !res.Success || res.IsStreamInterrupted {
		t.Fatalf("真实流式失败: %+v", res)
	}
	if !res.HasStartedStreaming || res.FirstTokenMs < 0 {
		t.Fatalf("首块异常: %+v", res)
	}
	t.Logf("流式 OK: firstTokenMs=%d streamMs=%d input=%d cached=%d output=%d",
		res.FirstTokenMs, res.StreamDurationMs, res.InputTokens, res.CachedTokens, res.OutputTokens)
}

func headerOf() http.Header {
	h := make(http.Header)
	h.Set("X-AITool-Source", "proxy")
	return h
}

func truncated(s string, n int) string {
	if len(s) > n {
		return strings.TrimSpace(s[:n]) + "…"
	}
	return s
}

// 避免未使用导入告警的小引用。
var _ = time.Now
