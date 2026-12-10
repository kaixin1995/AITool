package inbound

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestInboundBodyLimitDefaultIs100MB(t *testing.T) {
	const want int64 = 100 * 1024 * 1024
	if maxInboundBodyBytes != want {
		t.Fatalf("maxInboundBodyBytes = %d, want %d (100MiB)", maxInboundBodyBytes, want)
	}
}

func TestReadLimitedBodyMaxBytesErrorMapsToTooLarge(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(strings.Repeat("a", 64)))
	req.Body = http.MaxBytesReader(rec, req.Body, 16)
	_, err := readLimitedBody(req)
	if err != errInboundBodyTooLarge {
		t.Fatalf("expected errInboundBodyTooLarge for MaxBytesReader overflow, got %v", err)
	}
}

func TestInboundBodyLimitReturns413AcrossAllProtocols(t *testing.T) {
	origLimit := maxInboundBodyBytes
	maxInboundBodyBytes = 128
	t.Cleanup(func() { maxInboundBodyBytes = origLimit })

	dbPath := filepath.Join(t.TempDir(), "body-limit.db")
	backend, err := sqlite.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatalf("InitializeDatabase: %v", err)
	}
	keyHash := metadata.AccessKeyHash("sk-limit-test")
	if _, err := backend.Writer().Exec(`
		INSERT INTO ProxyAccessKeys (Id, KeyName, PlainKey, AccessKeyHash, MaskedValue, IsEnabled, AllowedRouteNames)
		VALUES ('ak-limit', 'limit', '', ?, 'sk-***est', 1, '')
	`, keyHash); err != nil {
		t.Fatalf("insert access key: %v", err)
	}

	deps := Deps{
		Cache:  metadata.NewCache(backend.Reader(), nil),
		Reader: backend.Reader(),
	}
	r := chi.NewRouter()
	r.Route("/v1", func(sub chi.Router) {
		New(deps).mountRoutes(sub)
		NewResponses(deps).mountRoutes(sub)
		NewAnthropic(deps).mountRoutes(sub)
	})

	oversized := `{"model":"gpt-4o","messages":[{"role":"user","content":"` + strings.Repeat("x", 200) + `"}]}`
	cases := []struct {
		name     string
		path     string
		authHdr  string
		authVal  string
		wantText string
	}{
		{
			name:     "openai_chat_completions",
			path:     "/v1/chat/completions",
			authHdr:  "Authorization",
			authVal:  "Bearer sk-limit-test",
			wantText: "100MB",
		},
		{
			name:     "responses",
			path:     "/v1/responses",
			authHdr:  "Authorization",
			authVal:  "Bearer sk-limit-test",
			wantText: "100MB",
		},
		{
			name:     "anthropic_messages",
			path:     "/v1/messages",
			authHdr:  "x-api-key",
			authVal:  "sk-limit-test",
			wantText: "request_too_large",
		},
		{
			name:     "anthropic_count_tokens",
			path:     "/v1/messages/count_tokens",
			authHdr:  "x-api-key",
			authVal:  "sk-limit-test",
			wantText: "request_too_large",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewBufferString(oversized))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(tc.authHdr, tc.authVal)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("%s status = %d, want 413; body=%s", tc.path, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantText) {
				t.Fatalf("%s body = %s, want containing %q", tc.path, rec.Body.String(), tc.wantText)
			}
		})
	}

	// 确认在限制内的请求不会误报 413（此处缺少 model 应走到业务 400 校验）。
	withinLimit := `{"messages":[]}`
	reqOK := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(withinLimit))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.Header.Set("Authorization", "Bearer sk-limit-test")
	recOK := httptest.NewRecorder()
	r.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusBadRequest {
		t.Fatalf("within-limit request without model should reach 400 validation, got %d body=%s", recOK.Code, recOK.Body.String())
	}
}

func TestHasCodexResponsesLiteHeaderCaseInsensitive(t *testing.T) {
	if !hasCodexResponsesLiteHeader(http.Header{"x-openai-internal-codex-responses-lite": {"1"}}) {
		t.Fatal("expected non-canonical lowercase Codex-Responses-Lite header to be detected")
	}
	if !hasCodexResponsesLiteHeader(http.Header{"X-OpenAI-Internal-Codex-Responses-Lite": {"true"}}) {
		t.Fatal("expected mixed-case Codex-Responses-Lite header to be detected")
	}
	if hasCodexResponsesLiteHeader(http.Header{"x-openai-internal-codex-responses-lite": {"   "}}) {
		t.Fatal("blank Codex-Responses-Lite header value must not match")
	}
	if hasCodexResponsesLiteHeader(nil) {
		t.Fatal("nil headers must not match")
	}
}
