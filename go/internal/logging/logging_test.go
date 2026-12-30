package logging

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewRespectsConfiguredLevelForFileJSON(t *testing.T) {
	// level="info" 时文件日志也应过滤 DEBUG，仅写入 INFO 及以上记录。
	t.Run("info_filters_debug", func(t *testing.T) {
		dir := t.TempDir()
		logger, closeLog := NewWithCloser(dir, "info")
		t.Cleanup(func() { _ = closeLog() })

		logger.Debug("debug-event", "key", "debug-val")
		logger.Info("info-event", "key", "info-val")

		logPath := filepath.Join(dir, "aitool.log")
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read aitool.log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) != 1 {
			t.Fatalf("expected 1 JSON log line at info level in %s, got %d: %q", logPath, len(lines), string(raw))
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
			t.Fatalf("invalid JSON line %q: %v", lines[0], err)
		}
		if rec["msg"] != "info-event" || rec["level"] != "INFO" || rec["key"] != "info-val" {
			t.Fatalf("unexpected info record: %+v", rec)
		}
	})

	// level="debug" 时文件日志持久化 DEBUG 与 INFO 记录。
	t.Run("debug_persists_debug_and_info", func(t *testing.T) {
		dir := t.TempDir()
		logger, closeLog := NewWithCloser(dir, "debug")
		t.Cleanup(func() { _ = closeLog() })

		logger.Debug("debug-event", "key", "debug-val")
		logger.Info("info-event", "key", "info-val")

		logPath := filepath.Join(dir, "aitool.log")
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read aitool.log: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if len(lines) < 2 {
			t.Fatalf("expected at least 2 JSON log lines in %s, got %d: %q", logPath, len(lines), string(raw))
		}

		var sawDebug, sawInfo bool
		for _, line := range lines {
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("invalid JSON line %q: %v", line, err)
			}
			if rec["msg"] == "debug-event" && rec["level"] == "DEBUG" && rec["key"] == "debug-val" {
				sawDebug = true
			}
			if rec["msg"] == "info-event" && rec["level"] == "INFO" && rec["key"] == "info-val" {
				sawInfo = true
			}
		}
		if !sawDebug || !sawInfo {
			t.Fatalf("expected both debug and info records persisted, got sawDebug=%v sawInfo=%v raw=%s", sawDebug, sawInfo, string(raw))
		}
	})
}

func TestNewWithCloserFallbackWhenDirUncreatable(t *testing.T) {
	dir := t.TempDir()
	blockingFile := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("write blocking file: %v", err)
	}
	logger, closeLog := NewWithCloser(blockingFile, "warn")
	if logger == nil {
		t.Fatal("expected non-nil fallback logger")
	}
	if err := closeLog(); err != nil {
		t.Fatalf("expected no-op closer returning nil, got %v", err)
	}
}

func TestRedactHeaderValueAndHelpers(t *testing.T) {
	cases := []struct {
		name      string
		hdrName   string
		hdrVal    string
		wantSens  bool
		wantValue string
	}{
		{name: "authorization", hdrName: "Authorization", hdrVal: "Bearer secret-jwt", wantSens: true, wantValue: "[REDACTED]"},
		{name: "proxy-auth", hdrName: "Proxy-Authorization", hdrVal: "Basic abc", wantSens: true, wantValue: "[REDACTED]"},
		{name: "x-api-key", hdrName: "X-API-Key", hdrVal: "sk-ant-123", wantSens: true, wantValue: "[REDACTED]"},
		{name: "x-goog-api-key", hdrName: "x-goog-api-key", hdrVal: "AIzaSy123", wantSens: true, wantValue: "[REDACTED]"},
		{name: "api-key", hdrName: "api-key", hdrVal: "secret", wantSens: true, wantValue: "[REDACTED]"},
		{name: "x-auth-token", hdrName: "X-Auth-Token", hdrVal: "tok", wantSens: true, wantValue: "[REDACTED]"},
		{name: "cookie", hdrName: "Cookie", hdrVal: "sid=1", wantSens: true, wantValue: "[REDACTED]"},
		{name: "set-cookie", hdrName: "Set-Cookie", hdrVal: "sid=2", wantSens: true, wantValue: "[REDACTED]"},
		{name: "x-aitool-api-key", hdrName: "x-aitool-api-key", hdrVal: "ak", wantSens: true, wantValue: "[REDACTED]"},
		{name: "bearer-prefix-non-sensitive-name", hdrName: "X-Custom", hdrVal: "bearer tok-xyz", wantSens: false, wantValue: "[REDACTED]"},
		{name: "sk-prefix-non-sensitive-name", hdrName: "X-Custom", hdrVal: "sk-123456", wantSens: false, wantValue: "[REDACTED]"},
		{name: "aiza-prefix-non-sensitive-name", hdrName: "X-Custom", hdrVal: "AIzaSyAbc", wantSens: false, wantValue: "[REDACTED]"},
		{name: "safe-header", hdrName: "Anthropic-Beta", hdrVal: "effort-2025-11-24", wantSens: false, wantValue: "effort-2025-11-24"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsSensitiveHeader(tc.hdrName); got != tc.wantSens {
				t.Fatalf("IsSensitiveHeader(%q) = %v, want %v", tc.hdrName, got, tc.wantSens)
			}
			if got := RedactHeaderValue(tc.hdrName, tc.hdrVal); got != tc.wantValue {
				t.Fatalf("RedactHeaderValue(%q, %q) = %q, want %q", tc.hdrName, tc.hdrVal, got, tc.wantValue)
			}
		})
	}

	h := http.Header{
		"Authorization": {"Bearer secret"},
		"X-Beta":        {"b1"},
		"Accept":        {"application/json"},
	}
	names := HeaderNames(h)
	if strings.Join(names, ",") != "Accept,Authorization,X-Beta" {
		t.Fatalf("HeaderNames = %v", names)
	}

	hostCases := []struct {
		raw  string
		want string
	}{
		{"https://user:pass@copilot.tencent.com:8443/v2/chat?token=secret", "copilot.tencent.com:8443"},
		{"https://www.workbuddy.ai/v1/messages?key=sk-123", "www.workbuddy.ai"},
		{"", ""},
		{"://bad-url", ""},
	}
	for _, hc := range hostCases {
		if got := SafeHost(hc.raw); got != hc.want {
			t.Fatalf("SafeHost(%q) = %q, want %q", hc.raw, got, hc.want)
		}
	}
}
