package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func setupSiteCatalogTest(t *testing.T) (*sqlite.Backend, *Plugin, *chi.Mux, *metadata.Cache) {
	t.Helper()
	b, err := sqlite.Open(t.TempDir()+"/catalog.db", logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	cache := metadata.NewCache(b.Reader(), logging.Discard())
	p := New(Deps{Reader: b.Reader(), Writer: b.Writer(), Cache: cache})
	r := chi.NewRouter()
	r.Route("/api/admin/site-catalog", p.mountSiteCatalog)
	return b, p, r, cache
}

func TestSiteCatalogFetchModelsAndImportSelected(t *testing.T) {
	b, _, r, _ := setupSiteCatalogTest(t)
	ctx := context.Background()

	var gotPath, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotPath = req.URL.Path
		gotAuth = req.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"},{"id":"claude-sonnet"}]}`))
	}))
	t.Cleanup(upstream.Close)

	siteID := "11111111-1111-1111-1111-111111111111"
	now := domain.FormatDbTime(time.Now().UTC())
	if _, err := b.Writer().ExecContext(ctx, `
		INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled, SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt)
		VALUES (?, 'SiteA', ?, 'standard-root', 'fallback-key', 'OpenAI', 'None', 1, 1, 0, 0, ?)`,
		siteID, upstream.URL, now); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Writer().ExecContext(ctx, `
		INSERT INTO SiteKeys (Id, SiteId, KeyValue, Priority, IsEnabled, CreatedAt)
		VALUES ('22222222-2222-2222-2222-222222222222', ?, 'active-site-key', 0, 1, ?)`,
		siteID, now); err != nil {
		t.Fatal(err)
	}

	// 1. 不存在站点 → 404
	rec404 := httptest.NewRecorder()
	r.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/api/admin/site-catalog/fetch-models/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", nil))
	if rec404.Code != 404 {
		t.Fatalf("missing site expected 404, got %d", rec404.Code)
	}

	// 2. 拉取成功（应优先使用 SiteKeys 中启用的最高优先级密钥）
	recFetch := httptest.NewRecorder()
	r.ServeHTTP(recFetch, httptest.NewRequest(http.MethodGet, "/api/admin/site-catalog/fetch-models/"+siteID, nil))
	if recFetch.Code != 200 || gotPath != "/v1/models" || gotAuth != "Bearer active-site-key" {
		t.Fatalf("fetch-models unexpected: code=%d path=%s auth=%s body=%s", recFetch.Code, gotPath, gotAuth, recFetch.Body.String())
	}

	// 3. 导入并自定义对外模型名
	impReq := httptest.NewRequest(http.MethodPost, "/api/admin/site-catalog/import-selected", strings.NewReader(`{
		"selections":[
			{"siteId":"`+siteID+`","remoteModelName":"gpt-5","displayName":"CustomGPT5","selected":true},
			{"siteId":"`+siteID+`","remoteModelName":"claude-sonnet","displayName":"claude-sonnet","selected":false}
		]
	}`))
	impReq.Header.Set("Content-Type", "application/json")
	recImp := httptest.NewRecorder()
	r.ServeHTTP(recImp, impReq)
	if recImp.Code != 200 || !strings.Contains(recImp.Body.String(), `"importedCount":1`) {
		t.Fatalf("import-selected failed: code=%d body=%s", recImp.Code, recImp.Body.String())
	}

	// 4. 再次拉取应识别 ExistingMappingID + ExistingDisplayName=CustomGPT5
	recFetch2 := httptest.NewRecorder()
	r.ServeHTTP(recFetch2, httptest.NewRequest(http.MethodGet, "/api/admin/site-catalog/fetch-models/"+siteID, nil))
	var items []RemoteModelInfo
	_ = json.Unmarshal(recFetch2.Body.Bytes(), &items)
	if len(items) != 2 || items[0].ExistingMappingID == nil || !items[0].IsEnabled || items[0].ExistingDisplayName == nil || *items[0].ExistingDisplayName != "CustomGPT5" {
		t.Fatalf("expected correlated custom model item, got %+v", items)
	}

	// 5. 全未选中 → 400
	badReq := httptest.NewRequest(http.MethodPost, "/api/admin/site-catalog/import-selected", strings.NewReader(`{"selections":[{"siteId":"`+siteID+`","remoteModelName":"gpt-5","selected":false}]}`))
	badReq.Header.Set("Content-Type", "application/json")
	recBad := httptest.NewRecorder()
	r.ServeHTTP(recBad, badReq)
	if recBad.Code != 400 {
		t.Fatalf("expected 400 when none selected, got %d %s", recBad.Code, recBad.Body.String())
	}
}

func TestSiteCatalogFetchAllModelsAndProgress(t *testing.T) {
	b, _, r, _ := setupSiteCatalogTest(t)
	ctx := context.Background()

	var okHits atomic.Int32
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		okHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"model-a"}]}`))
	}))
	t.Cleanup(goodSrv.Close)

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(failSrv.Close)

	now := domain.FormatDbTime(time.Now().UTC())
	// 1) 无站点时返回空 taskId
	recEmpty := httptest.NewRecorder()
	r.ServeHTTP(recEmpty, httptest.NewRequest(http.MethodPost, "/api/admin/site-catalog/fetch-all-models", nil))
	if recEmpty.Code != 200 || !strings.Contains(recEmpty.Body.String(), `"taskId":""`) {
		t.Fatalf("empty sites expected empty taskId, got %d %s", recEmpty.Code, recEmpty.Body.String())
	}

	// 插入 2 个自建站点（versioned-base 成功 + standard-root 502 失败）+ 1 个托管站点（应被跳过）
	for _, row := range []struct {
		id, name, url, mode string
		managed             any
	}{
		{"11111111-1111-1111-1111-111111111111", "S1", goodSrv.URL, "versioned-base", nil},
		{"22222222-2222-2222-2222-222222222222", "S2", failSrv.URL, "standard-root", nil},
		{"33333333-3333-3333-3333-333333333333", "S3-Managed", goodSrv.URL, "standard-root", "codex_oauth"},
	} {
		if _, err := b.Writer().ExecContext(ctx, `
			INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled, SupportsOpenAi, SupportsAnthropic, SupportsResponses, ManagedSource, CreatedAt)
			VALUES (?, ?, ?, ?, 'k', 'OpenAI', 'None', 1, 1, 0, 0, ?, ?)`,
			row.id, row.name, row.url, row.mode, row.managed, now); err != nil {
			t.Fatal(err)
		}
	}

	recStart := httptest.NewRecorder()
	r.ServeHTTP(recStart, httptest.NewRequest(http.MethodPost, "/api/admin/site-catalog/fetch-all-models", nil))
	if recStart.Code != 200 {
		t.Fatalf("fetch-all start failed: %d %s", recStart.Code, recStart.Body.String())
	}
	var startBody struct {
		TaskID string `json:"taskId"`
	}
	_ = json.Unmarshal(recStart.Body.Bytes(), &startBody)
	if len(startBody.TaskID) != 8 {
		t.Fatalf("expected 8-char taskId, got %q", startBody.TaskID)
	}

	var prog FetchAllProgress
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		recProg := httptest.NewRecorder()
		r.ServeHTTP(recProg, httptest.NewRequest(http.MethodGet, "/api/admin/site-catalog/fetch-all-progress/"+startBody.TaskID, nil))
		if recProg.Code != 200 {
			t.Fatalf("progress failed: %d %s", recProg.Code, recProg.Body.String())
		}
		_ = json.Unmarshal(recProg.Body.Bytes(), &prog)
		if prog.IsCompleted {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !prog.IsCompleted || prog.TotalSites != 2 || prog.CompletedSites != 2 || okHits.Load() != 1 {
		t.Fatalf("unexpected progress: %+v okHits=%d", prog, okHits.Load())
	}
	if prog.Sites[0].Status != "success" || prog.Sites[1].Status != "fail" {
		t.Fatalf("unexpected per-site statuses: %+v", prog.Sites)
	}
}
