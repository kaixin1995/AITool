package inbound

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
)

func TestInboundHeaderMergeAndPresetLogging(t *testing.T) {
	var buf bytes.Buffer
	bufLogger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// 验证 Deps.Logger 注入与 logOrDefault 回退
	p := New(Deps{Logger: bufLogger})
	if logOrDefault(p.d.Logger) != bufLogger {
		t.Fatal("expected injected logger returned by logOrDefault")
	}

	profiles := &stubHeaderProfileSource{
		headers: map[string]map[string]string{
			"MyCustomPreset": {
				"User-Agent":     "custom-agent/1.0",
				"Anthropic-Beta": "preset-beta-1",
			},
		},
	}

	cand := &metadata.RouteTarget{
		SiteId:           "site-log-1",
		SiteModelName:    "claude-sonnet-4-5",
		BaseUrl:          "https://copilot.tencent.com/v2?secret=qs-secret",
		ClientEmulation:  "MyCustomPreset",
		ExtraHeadersJson: `{"X-Extra":"val","Authorization":"Bearer extra-secret"}`,
	}
	incoming := http.Header{
		"Anthropic-Beta": {"client-beta-2"},
		"Authorization":  {"Bearer incoming-secret"},
		"x-api-key":      {"sk-incoming-secret"},
		"x-goog-api-key": {"AIza-incoming-secret"},
	}

	hdrs, err := resolveCandidateHeadersWithLogger(cand, "Anthropic", false, incoming, profiles, nil, bufLogger)
	if err != nil {
		t.Fatalf("resolveCandidateHeadersWithLogger error: %v", err)
	}
	if hdrs.Get("Anthropic-Beta") != "preset-beta-1,client-beta-2" {
		t.Fatalf("merged beta = %q", hdrs.Get("Anthropic-Beta"))
	}

	out := buf.String()
	for _, secret := range []string{"extra-secret", "incoming-secret", "sk-incoming-secret", "AIza-incoming-secret", "qs-secret"} {
		if strings.Contains(out, secret) {
			t.Fatalf("log output leaked secret %q: %s", secret, out)
		}
	}

	var sawPreset, sawBetaMerge, sawWBFallback bool
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSON log %q: %v", line, err)
		}
		switch rec["msg"] {
		case "proxy.headers: 预设与模板解析":
			if rec["effectivePreset"] == "MyCustomPreset" && rec["templateSource"] == "profile_catalog" {
				sawPreset = true
			}
		case "proxy.headers: 合并入站 anthropic-beta":
			if rec["mergedBeta"] == "preset-beta-1,client-beta-2" {
				sawBetaMerge = true
			}
		case "proxy.headers: WorkBuddy 渠道标记缺失，启用特征兜底":
			if rec["detectedChannel"] == "workbuddy" && rec["level"] == "INFO" {
				sawWBFallback = true
			}
		}
	}
	if !sawPreset || !sawBetaMerge || !sawWBFallback {
		t.Fatalf("missing log events: preset=%v beta=%v wb=%v out=%s", sawPreset, sawBetaMerge, sawWBFallback, out)
	}

	// 验证 nil logger 时 resolveCandidateHeaders 回退到 slog.Default() 并落盘 aitool.log
	t.Run("default_logger_persists_to_aitool_log", func(t *testing.T) {
		prev := slog.Default()
		logDir := t.TempDir()
		logger, closeLog := logging.NewWithCloser(logDir, "debug")
		t.Cleanup(func() {
			slog.SetDefault(prev)
			_ = closeLog()
		})
		slog.SetDefault(logger)

		_, err := resolveCandidateHeaders(&metadata.RouteTarget{
			SiteId:          "site-default-log",
			SiteModelName:   "claude-sonnet-4-5",
			BaseUrl:         "https://www.workbuddy.ai/v2",
			ClientEmulation: domain.EmulationNone,
		}, "Anthropic", false, http.Header{"Anthropic-Beta": {"b-default"}}, nil, nil)
		if err != nil {
			t.Fatalf("resolveCandidateHeaders error: %v", err)
		}

		raw, rerr := os.ReadFile(filepath.Join(logDir, "aitool.log"))
		if rerr != nil {
			t.Fatalf("read aitool.log: %v", rerr)
		}
		if !strings.Contains(string(raw), "proxy.headers: 预设与模板解析") ||
			!strings.Contains(string(raw), "proxy.headers: WorkBuddy 渠道标记缺失，启用特征兜底") {
			t.Fatalf("expected header logs persisted in aitool.log, got: %s", string(raw))
		}
	})
}
