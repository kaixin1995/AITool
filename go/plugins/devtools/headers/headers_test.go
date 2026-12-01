package headers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/headerprofile"
)

func TestHeaderProfilesCRUDPreviewAndAiLatestVersion(t *testing.T) {
	dir := t.TempDir()
	cat := headerprofile.NewCatalog(filepath.Join(dir, "profiles.json"), "")

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":"2.5.0"}`))
	}))
	defer feedSrv.Close()

	p := NewPlugin(Deps{
		Catalog:     cat,
		ReleaseFeed: NewReleaseFeedService(feedSrv.Client()),
		AiComplete: func(_ context.Context, _ string) (string, error) {
			return `{"version":"2.5.0","known":true,"note":"发现新版"}`, nil
		},
	})
	r := chi.NewRouter()
	r.Route(AdminPrefix, p.Admin().Mount)

	// 1. List defaults (bare array)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminPrefix+"/", nil))
	if w.Code != 200 || !strings.HasPrefix(strings.TrimSpace(w.Body.String()), "[") {
		t.Fatalf("expected bare JSON array list, got %d %s", w.Code, w.Body.String())
	}

	// 2. Create custom profile (reject CR/LF header injection first)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/", strings.NewReader(`{"key":"Bad","name":"Bad","headersJson":"{\"X-Test\":\"ok\\r\\nX-Injected: 1\"}"}`)))
	if w.Code != 400 {
		t.Fatalf("expected CR/LF header injection rejected with 400, got %d %s", w.Code, w.Body.String())
	}

	// 2b. Create custom profile
	createBody := `{"key":"MyCustom","name":"Custom Client","headersJson":"{\"User-Agent\":\"MyClient/1.0.0\"}","isEnabled":true,"sortOrder":99}`
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/", strings.NewReader(createBody)))
	if w.Code != 200 {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var createResp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &createResp)
	customID := createResp.Data.ID

	// 3. Get, Update, AiLatestVersion, Preview, ResetBuiltIns, Delete
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminPrefix+"/"+customID, nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "MyCustom") {
		t.Fatalf("get failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/"+customID+"/ai-latest-version", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"latestVersion":"2.5.0"`) || !strings.Contains(w.Body.String(), `MyClient/2.5.0`) {
		t.Fatalf("ai-latest-version failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/preview", strings.NewReader(`{"emulationPreset":"MyCustom","modelName":"claude-sonnet"}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"MyClient/1.0.0"`) {
		t.Fatalf("preview failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, AdminPrefix+"/"+customID, strings.NewReader(`{"key":"MyCustom","name":"Custom Updated","headersJson":"{\"User-Agent\":\"MyClient/2.5.0\"}","isEnabled":true,"sortOrder":5}`)))
	if w.Code != 200 {
		t.Fatalf("update failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, AdminPrefix+"/"+customID, nil))
	if w.Code != 200 {
		t.Fatalf("delete custom failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/reset-builtins", nil))
	if w.Code != 200 {
		t.Fatalf("reset-builtins failed: %d %s", w.Code, w.Body.String())
	}
}

func TestAntigravityReleaseFeedDigest(t *testing.T) {
	html := `<html><head><script>var v="9.9.9"</script></head><body><article id="rel-hub-1.19.6"><time>2026-11-28</time></article><article id="rel-cli-1.4.2"><time>2026-11-25</time></article></body></html>`
	appLines := parseFeedLines("antigravity-app", html)
	if len(appLines) != 1 || !strings.Contains(appLines[0], "1.19.6") || strings.Contains(appLines[0], "9.9.9") {
		t.Fatalf("antigravity-app digest mismatch: %+v", appLines)
	}
	cliLines := parseFeedLines("antigravity-cli", html)
	if len(cliLines) != 1 || !strings.Contains(cliLines[0], "1.4.2") {
		t.Fatalf("antigravity-cli digest mismatch: %+v", cliLines)
	}
}
