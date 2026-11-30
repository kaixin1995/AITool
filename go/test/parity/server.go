// Package parity 双轨验证脚手架：临时内核 + 临时 wwwroot + httptest 服务 + Mock 上游。
package parity

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/web"
)

// TestHarness Phase 0 起的全链路测试宿主。
type TestHarness struct {
	Kernel  *kernel.Kernel
	Server  *httptest.Server
	WWWRoot string
}

// NewHarness 启动内核 + web 处理器（httptest 随机端口）；测试结束自动清理。
func NewHarness(t *testing.T) *TestHarness {
	t.Helper()
	k := kernel.New(kernel.Options{Logger: logging.Discard()})
	www := t.TempDir()
	writeFile(t, filepath.Join(www, "index.html"), "<!doctype html><html><body>spa-index</body></html>")
	writeFile(t, filepath.Join(www, "assets", "app.js"), "console.log(1)")
	srv := &web.Server{Kernel: k, WWWRoot: www}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		k.Shutdown(nil2ctx())
	})
	return &TestHarness{Kernel: k, Server: ts, WWWRoot: www}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// UpstreamMock 上游 HTTP/SSE 假服务器：Phase 3 转发与 Phase 4 协议黄金回归共用。
type UpstreamMock struct {
	Server *httptest.Server
	URL    string
}

// NewUpstream 以自定义处理器启动假上游。
func NewUpstream(t *testing.T, handler http.HandlerFunc) *UpstreamMock {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return &UpstreamMock{Server: ts, URL: ts.URL}
}

// SseUpstream 常用形态：按序回放 SSE 事件（每个元素为一个完整 data: 行）。
func SseUpstream(t *testing.T, events []string, contentType string) *UpstreamMock {
	if contentType == "" {
		contentType = "text/event-stream"
	}
	return NewUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		flusher, _ := w.(http.Flusher)
		for _, e := range events {
			_, _ = w.Write([]byte(e + "\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
}
