package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/decimal"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func setupModelsPricingTestRouter(t *testing.T, priceSrc *pricing.SourceService, aiFn func(context.Context, string) (string, error)) (*chi.Mux, *sqlite.Backend, *pricing.Service) {
	t.Helper()
	dir := t.TempDir()
	b, err := sqlite.Open(filepath.Join(dir, "test.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}

	pSvc := pricing.New(filepath.Join(dir, "pricing.json"), filepath.Join(dir, "pricing.json"), nil)
	_, err = pSvc.SaveCatalog(context.Background(), pricing.Catalog{
		UsdToCny: decimal.MustParse("7.00"),
		Models: []pricing.PriceEntry{
			{Id: "gpt-4o", DisplayName: "GPT-4o", Input: decimal.MustParse("2.5"), Output: decimal.MustParse("10"), PeakTimeZoneOffsetMinutes: 480},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	p := New(Deps{
		Reader:      b.Reader(),
		Writer:      b.Writer(),
		Cache:       metadata.NewCache(b.Reader(), nil),
		Pricing:     pSvc,
		PriceSource: priceSrc,
		AiComplete:  aiFn,
	})
	r := chi.NewRouter()
	r.Route("/api/admin/models", p.mountModels)
	return r, b, pSvc
}

func TestPricingSourceFetchEndpoint(t *testing.T) {
	modelsDev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"anthropic": {
				"models": {
					"claude-sonnet-4-6": {"cost": {"input": 3, "output": 15, "cache_read": 0.3, "cache_write": 3.75}}
				}
			}
		}`))
	}))
	defer modelsDev.Close()
	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"gpt-4o": {"litellm_provider": "openai", "input_cost_per_token": 0.0000025, "output_cost_per_token": 0.00001}}`))
	}))
	defer litellm.Close()

	src := pricing.NewSourceServiceWithURLs(modelsDev.Client(), modelsDev.URL, litellm.URL)
	r, _, _ := setupModelsPricingTestRouter(t, src, nil)

	// Empty ids -> ApiResponse.Ok({success:false})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/admin/models/pricing/source-fetch", strings.NewReader(`{}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatalf("expected success=false for empty ids: %d %s", w.Code, w.Body.String())
	}

	// Query matched + unmatched
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/admin/models/pricing/source-fetch", strings.NewReader(`{"ids":["Claude-Sonnet-4-6-thinking","gpt-4o","no-such-model"]}`)))
	if w.Code != 200 {
		t.Fatalf("source-fetch failed: %d %s", w.Code, w.Body.String())
	}
	var env struct {
		Success bool `json:"success"`
		Data    struct {
			Success   bool              `json:"success"`
			Entries   []aiPriceEntryDTO `json:"entries"`
			Unmatched []string          `json:"unmatched"`
			Sources   []string          `json:"sources"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || !env.Success || !env.Data.Success {
		t.Fatalf("unexpected source-fetch envelope: err=%v body=%s", err, w.Body.String())
	}
	if len(env.Data.Entries) != 2 || len(env.Data.Unmatched) != 1 || env.Data.Unmatched[0] != "no-such-model" || len(env.Data.Sources) != 2 {
		t.Fatalf("unexpected source-fetch data: %+v", env.Data)
	}
}

func TestPricingAiPlanAndQueryEndpoints(t *testing.T) {
	var capturedPrompt string
	r, b, _ := setupModelsPricingTestRouter(t, nil, func(_ context.Context, prompt string) (string, error) {
		capturedPrompt = prompt
		return "```json\n[{\"id\":\"deepseek-r1\",\"displayName\":\"DeepSeek R1\",\"input\":\"0.55\",\"output\":2.19,\"cacheRead\":-1},{\"id\":\"hallucinated-model\",\"input\":9,\"output\":9}]\n```", nil
	})

	// Seed 2 enabled + 1 disabled model in ModelLibraryItems
	ctx := context.Background()
	for i, item := range []domain.ModelLibraryItem{
		{Id: "m1", ModelName: "gpt-4o", DisplayName: "GPT-4o", ModelType: "chat", IsEnabled: true, CreatedAt: domain.NowDbTime()},
		{Id: "m2", ModelName: "deepseek-r1", DisplayName: "DeepSeek R1", ModelType: "chat", IsEnabled: true, CreatedAt: domain.NowDbTime()},
		{Id: "m3", ModelName: "disabled-m", DisplayName: "Disabled", ModelType: "chat", IsEnabled: false, CreatedAt: domain.NowDbTime()},
	} {
		_ = i
		if err := storage.Insert(ctx, b.Writer(), &item); err != nil {
			t.Fatal(err)
		}
	}

	// ai-plan includeExisting=false -> only deepseek-r1
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/admin/models/pricing/ai-plan", strings.NewReader(`{"includeExisting":false}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"deepseek-r1"`) || strings.Contains(w.Body.String(), `"gpt-4o"`) {
		t.Fatalf("ai-plan missing-only mismatch: %d %s", w.Code, w.Body.String())
	}

	// ai-plan includeExisting=true -> deepseek-r1 + gpt-4o (with current snapshot)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/admin/models/pricing/ai-plan", strings.NewReader(`{"includeExisting":true}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"isExisting":true`) || !strings.Contains(w.Body.String(), `"deepseek-r1"`) {
		t.Fatalf("ai-plan includeExisting mismatch: %d %s", w.Code, w.Body.String())
	}

	// ai-query filters hallucinated ID, accepts string decimal, clamps negative to 0
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/admin/models/pricing/ai-query", strings.NewReader(`{"queries":[{"id":"deepseek-r1"}]}`)))
	if w.Code != 200 {
		t.Fatalf("ai-query status: %d %s", w.Code, w.Body.String())
	}
	var qEnv struct {
		Data struct {
			Success bool              `json:"success"`
			Entries []aiPriceEntryDTO `json:"entries"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &qEnv); err != nil || !qEnv.Data.Success || len(qEnv.Data.Entries) != 1 {
		t.Fatalf("ai-query data mismatch: err=%v body=%s", err, w.Body.String())
	}
	if qEnv.Data.Entries[0].Id != "deepseek-r1" || !qEnv.Data.Entries[0].Input.EqualTo(decimal.MustParse("0.55")) || !qEnv.Data.Entries[0].CacheRead.IsZero() {
		t.Fatalf("ai-query entry values mismatch: %+v", qEnv.Data.Entries[0])
	}
	if !strings.Contains(capturedPrompt, fmt.Sprintf("- %s（价格表缺失，新条目）", "deepseek-r1")) {
		t.Fatalf("unexpected AI pricing prompt: %s", capturedPrompt)
	}
}

func TestUpdateModelClearsExtraHeadersAndValidatesJSON(t *testing.T) {
	r, b, _ := setupModelsPricingTestRouter(t, nil, nil)
	ctx := context.Background()

	// Create model with ExtraHeadersJson
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/models", strings.NewReader(`{"modelName":"m-hdr","extraHeadersJson":"{\"X-Init\":\"1\"}"}`)))
	if rec.Code != 200 {
		t.Fatalf("createModel status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// Invalid JSON extraHeadersJson rejected with 400
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/admin/models/"+created.Data.ID, strings.NewReader(`{"modelName":"m-hdr","extraHeadersJson":"not-json"}`)))
	if rec.Code != 400 {
		t.Fatalf("expected 400 on invalid extraHeadersJson, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Clearing extraHeadersJson via "" resets DB column to NULL
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/admin/models/"+created.Data.ID, strings.NewReader(`{"modelName":"m-hdr","extraHeadersJson":""}`)))
	if rec.Code != 200 {
		t.Fatalf("clear extraHeadersJson failed: %d %s", rec.Code, rec.Body.String())
	}
	var item domain.ModelLibraryItem
	found, _ := storage.QueryFirst(ctx, b.Reader(), &item, "Id = ?", created.Data.ID)
	if !found || item.ExtraHeadersJson != nil {
		t.Fatalf("expected ExtraHeadersJson cleared to nil, got %+v", item.ExtraHeadersJson)
	}
}
