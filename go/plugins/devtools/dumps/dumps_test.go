package dumps

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestDumpsRecordListReadPruneAndSampling(t *testing.T) {
	logsDir := filepath.Join(t.TempDir(), "logs")
	p := NewPlugin(Deps{LogsDir: logsDir})
	r := chi.NewRouter()
	r.Route(AdminPrefix, p.Admin().Mount)

	// 1. Config update clamps bounds
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/diagnostic-config", strings.NewReader(`{"maxBodyLengthMb":999,"maxRoundResponseMb":1,"retentionDays":2,"maxFailuresPerDay":5}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"maxBodyLengthMb":50`) || !strings.Contains(w.Body.String(), `"maxFailuresPerDay":10`) {
		t.Fatalf("config clamp mismatch: %d %s", w.Code, w.Body.String())
	}

	// 2. Enable sampling (max 10 min clamp)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/diagnostic-sampling/enable?durationMinutes=30", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":true`) {
		t.Fatalf("enable sampling mismatch: %d %s", w.Code, w.Body.String())
	}

	// 3. Record 1 failure + 1 sampled success
	p.Service().Record(DiagnosticRecordInput{
		RequestID:      "fail-1111",
		RouteName:      "test",
		SiteName:       "Alpha",
		RequestModel:   "test",
		AttemptedModel: "test",
		ClientProtocol: "OpenAI",
		StatusCode:     502,
		Success:        false,
		ErrorMessage:   "upstream down",
		ClientHeaders:  map[string]string{"Authorization": "Bearer sk-secret", "User-Agent": "ua"},
	})
	p.Service().Record(DiagnosticRecordInput{
		RequestID:      "ok-2222",
		RouteName:      "test",
		SiteName:       "Alpha",
		RequestModel:   "test",
		AttemptedModel: "test",
		ClientProtocol: "OpenAI",
		StatusCode:     200,
		Success:        true,
	})

	// 4. List + read dump + reject path traversal
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminPrefix+"/diagnostic-dumps?limit=10", nil))
	var listEnv struct {
		Data []DiagnosticDumpItem `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listEnv); err != nil || len(listEnv.Data) != 2 {
		t.Fatalf("expected 2 dumps, got %s err=%v", w.Body.String(), err)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminPrefix+"/diagnostic-dumps/"+listEnv.Data[0].FileName, nil))
	if w.Code != 200 {
		t.Fatalf("read dump failed: %d", w.Code)
	}
	if _, ok := p.Service().ReadDumpContent("..\\..\\etc\\passwd"); ok {
		t.Fatalf("path traversal must be rejected")
	}

	// 5. Disable sampling & clear dumps
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/diagnostic-sampling/disable", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"enabled":false`) {
		t.Fatalf("disable sampling mismatch: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, AdminPrefix+"/diagnostic-dumps", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"deletedCount":2`) {
		t.Fatalf("clear dumps mismatch: %d %s", w.Code, w.Body.String())
	}
	if entries, _ := os.ReadDir(logsDir); len(entries) != 0 {
		t.Fatalf("expected logsDir cleaned, got %d entries", len(entries))
	}
}
