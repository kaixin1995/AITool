package core

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type presetBusSpy struct {
	topics []string
}

func (b *presetBusSpy) Publish(topic string, payload any) {
	b.topics = append(b.topics, topic)
}

func setupPresetTestRouter(t *testing.T) (*chi.Mux, *Plugin, *sqlite.Backend, *metadata.Cache, *presetBusSpy, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	b, err := sqlite.Open(filepath.Join(dir, "preset.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cache := metadata.NewCache(b.Reader(), logger)
	bus := &presetBusSpy{}

	p := New(Deps{
		Reader:        b.Reader(),
		Writer:        b.Writer(),
		Cache:         cache,
		Bus:           bus,
		Pricing:       pricing.NewDefault(dir, logger),
		VendorCatalog: vendorcatalog.NewDefault(dir),
		Logger:        logger,
	})
	r := chi.NewRouter()
	r.Route("/api/admin/models", p.mountModels)
	r.Route("/api/admin/sites", p.mountSites)
	return r, p, b, cache, bus, &logBuf
}

func TestModelsCustomClientEmulationPreserved(t *testing.T) {
	r, _, b, _, _, _ := setupPresetTestRouter(t)
	ctx := context.Background()

	// 1. Site creation via normalizeSitePayload preserves custom key and normalizes "none"
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/sites",
		strings.NewReader(`{"name":"S1","baseUrl":"https://s1.test","apiKey":"k","clientEmulation":"  SiteCustomKey  "}`)))
	if rec.Code != 200 {
		t.Fatalf("createSite status=%d body=%s", rec.Code, rec.Body.String())
	}
	var siteResp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &siteResp)
	var siteRow domain.Site
	if found, _ := storage.QueryFirst(ctx, b.Reader(), &siteRow, `Id = ?`, siteResp.Data.ID); !found || siteRow.ClientEmulation != "SiteCustomKey" {
		t.Fatalf("site ClientEmulation = %q, want SiteCustomKey", siteRow.ClientEmulation)
	}

	// 2. createModel preserves custom key
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/models",
		strings.NewReader(`{"modelName":"claude-custom","clientEmulation":"  MyCustomProfile  "}`)))
	if rec.Code != 200 {
		t.Fatalf("createModel status=%d body=%s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &createResp)

	var modelRow domain.ModelLibraryItem
	if found, _ := storage.QueryFirst(ctx, b.Reader(), &modelRow, `Id = ?`, createResp.Data.ID); !found || modelRow.ClientEmulation != "MyCustomProfile" {
		t.Fatalf("createModel ClientEmulation = %q, want MyCustomProfile", modelRow.ClientEmulation)
	}

	// 3. updateModel preserves updated custom key
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/admin/models/"+createResp.Data.ID,
		strings.NewReader(`{"modelName":"claude-custom","clientEmulation":"TeamProfileV2"}`)))
	if rec.Code != 200 {
		t.Fatalf("updateModel status=%d body=%s", rec.Code, rec.Body.String())
	}
	if found, _ := storage.QueryFirst(ctx, b.Reader(), &modelRow, `Id = ?`, createResp.Data.ID); !found || modelRow.ClientEmulation != "TeamProfileV2" {
		t.Fatalf("updateModel ClientEmulation = %q, want TeamProfileV2", modelRow.ClientEmulation)
	}

	// 4. addModelMapping preserves custom key
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/models/"+createResp.Data.ID+"/mappings",
		strings.NewReader(`{"siteId":"`+siteResp.Data.ID+`","remoteModelName":"remote-1","clientEmulation":"MapCustom1"}`)))
	if rec.Code != 200 {
		t.Fatalf("addModelMapping status=%d body=%s", rec.Code, rec.Body.String())
	}
	var mapResp struct {
		Data struct {
			MappingID string `json:"mappingId"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &mapResp)
	var mapRow domain.SiteModelMapping
	if found, _ := storage.QueryFirst(ctx, b.Reader(), &mapRow, `Id = ?`, mapResp.Data.MappingID); !found || mapRow.ClientEmulation != "MapCustom1" {
		t.Fatalf("addModelMapping ClientEmulation = %q, want MapCustom1", mapRow.ClientEmulation)
	}

	// 5. updateModelMapping preserves custom key
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/admin/models/mappings/"+mapResp.Data.MappingID,
		strings.NewReader(`{"clientEmulation":"MapCustom2"}`)))
	if rec.Code != 200 {
		t.Fatalf("updateModelMapping status=%d body=%s", rec.Code, rec.Body.String())
	}
	if found, _ := storage.QueryFirst(ctx, b.Reader(), &mapRow, `Id = ?`, mapResp.Data.MappingID); !found || mapRow.ClientEmulation != "MapCustom2" {
		t.Fatalf("updateModelMapping ClientEmulation = %q, want MapCustom2", mapRow.ClientEmulation)
	}
}

func TestApplyModelHeaderPreset(t *testing.T) {
	ctx := context.Background()

	seedModels := func(t *testing.T, b *sqlite.Backend) (string, string, string) {
		t.Helper()
		id1 := "10000000-0000-0000-0000-000000000101"
		id2 := "10000000-0000-0000-0000-000000000102"
		siteID := "20000000-0000-0000-0000-000000000201"
		h1 := `{"X-Keep":"keep1","anthropic-beta":"old-beta"}`
		h2 := `{"X-Keep":"keep2"}`

		for _, item := range []domain.ModelLibraryItem{
			{Id: id1, ModelName: "claude-sonnet-4-5", DisplayName: "Claude Sonnet 4.5", ModelType: "chat", ClientEmulation: "OpenCode", ExtraHeadersJson: &h1, IsEnabled: true, CreatedAt: domain.NowDbTime()},
			{Id: id2, ModelName: "gpt-5", DisplayName: "GPT-5", ModelType: "chat", ClientEmulation: "CodexCli", ExtraHeadersJson: &h2, IsEnabled: true, CreatedAt: domain.NowDbTime()},
		} {
			if err := storage.Insert(ctx, b.Writer(), &item); err != nil {
				t.Fatal(err)
			}
		}
		if err := storage.Insert(ctx, b.Writer(), &domain.Site{
			Id: siteID, Name: "S1", BaseUrl: "https://s1.test", EndpointPathMode: "standard-root",
			ApiKey: "sk-up", ProtocolType: "Anthropic", SupportsAnthropic: true, IsEnabled: true,
			CreatedAt: domain.NowDbTime(), ClientEmulation: domain.EmulationNone,
		}); err != nil {
			t.Fatal(err)
		}
		if err := storage.Insert(ctx, b.Writer(), &domain.SiteModelMapping{
			Id: "30000000-0000-0000-0000-000000000301", SiteId: siteID, ModelLibraryItemId: id1,
			RemoteModelName: "claude-sonnet-4-5", LastStatus: "manual", IsEnabled: true, ClientEmulation: domain.EmulationNone,
		}); err != nil {
			t.Fatal(err)
		}
		if err := storage.Insert(ctx, b.Writer(), &domain.ProxyRouteRule{
			Id: "40000000-0000-0000-0000-000000000401", ExternalModelName: "claude-sonnet-4-5", UpstreamModelName: "claude-sonnet-4-5",
			TargetKind: "Site", SiteId: siteID, SiteModelName: "claude-sonnet-4-5",
			Priority: 0, ModelPriority: 0, InstancePriority: 0, IsEnabled: true, AvailabilityMode: "AllDay",
		}); err != nil {
			t.Fatal(err)
		}
		return id1, id2, siteID
	}

	cases := []struct {
		name           string
		body           func(id1, id2 string) string
		wantStatus     int
		wantEmulation1 string
		wantHeaders1   map[string]string
		wantNilHdrs1   bool
		wantCount      int
	}{
		{
			name: "default_mode_replace_emulation_merge_headers",
			body: func(id1, id2 string) string {
				return `{"modelIds":["` + id1 + `","` + id2 + `"],"clientEmulation":"ClaudeCodeDesktop","extraHeadersJson":"{\"Anthropic-Beta\":\"new-beta\",\"X-Added\":\"secret-val-should-not-log\"}"}`
			},
			wantStatus:     http.StatusOK,
			wantEmulation1: domain.EmulationClaudeCodeDesktop,
			wantHeaders1:   map[string]string{"X-Keep": "keep1", "Anthropic-Beta": "new-beta", "X-Added": "secret-val-should-not-log"},
			wantCount:      2,
		},
		{
			name: "merge_headers_rejects_empty_extra_headers",
			body: func(id1, _ string) string {
				return `{"modelIds":["` + id1 + `"],"applyMode":"merge_headers","extraHeadersJson":""}`
			},
			wantStatus:     http.StatusBadRequest,
			wantEmulation1: domain.EmulationOpenCode,
		},
		{
			name: "merge_headers_keeps_existing_emulation_and_merges_headers",
			body: func(id1, _ string) string {
				return `{"modelIds":["` + id1 + `"],"applyMode":"merge_headers","extraHeadersJson":"{\"X-Merged\":\"ok\"}"}`
			},
			wantStatus:     http.StatusOK,
			wantEmulation1: domain.EmulationOpenCode,
			wantHeaders1:   map[string]string{"X-Keep": "keep1", "anthropic-beta": "old-beta", "X-Merged": "ok"},
			wantCount:      1,
		},
		{
			name: "replace_mode_overwrites_emulation_and_clears_headers_when_empty",
			body: func(id1, _ string) string {
				return `{"modelIds":["` + id1 + `"],"clientEmulation":"CustomTeamPreset","applyMode":"replace","extraHeadersJson":""}`
			},
			wantStatus:     http.StatusOK,
			wantEmulation1: "CustomTeamPreset",
			wantNilHdrs1:   true,
			wantCount:      1,
		},
		{
			name: "validation_error_empty_model_ids",
			body: func(_, _ string) string {
				return `{"modelIds":[],"clientEmulation":"ClaudeCode"}`
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "validation_error_invalid_apply_mode",
			body: func(id1, _ string) string {
				return `{"modelIds":["` + id1 + `"],"clientEmulation":"ClaudeCode","applyMode":"bad_mode"}`
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "validation_error_missing_emulation_on_replace",
			body: func(id1, _ string) string {
				return `{"modelIds":["` + id1 + `"],"applyMode":"replace"}`
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "validation_error_crlf_in_extra_headers_json",
			body: func(id1, _ string) string {
				return `{"modelIds":["` + id1 + `"],"clientEmulation":"ClaudeCode","extraHeadersJson":"{\"X-Evil\":\"bad\\r\\n\"}"}`
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "validation_error_null_body",
			body: func(_, _ string) string {
				return `null`
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "not_found_rolls_back_all_updates",
			body: func(id1, _ string) string {
				return `{"modelIds":["` + id1 + `","99999999-9999-9999-9999-999999999999"],"clientEmulation":"ClaudeCode","applyMode":"replace"}`
			},
			wantStatus:     http.StatusNotFound,
			wantEmulation1: domain.EmulationOpenCode,
			wantHeaders1:   map[string]string{"X-Keep": "keep1", "anthropic-beta": "old-beta"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _, b, cache, bus, logBuf := setupPresetTestRouter(t)
			id1, id2, _ := seedModels(t, b)

			// 预热缓存以验证变更后缓存确实被失效
			beforeTargets, err := cache.GetRouteTargets(ctx, "claude-sonnet-4-5")
			if err != nil || len(beforeTargets) != 1 || beforeTargets[0].ClientEmulation != domain.EmulationOpenCode {
				t.Fatalf("warmup cache mismatch: err=%v targets=%+v", err, beforeTargets)
			}

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/models/apply-header-preset", strings.NewReader(tc.body(id1, id2))))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}

			if tc.wantStatus != http.StatusOK {
				// 校验回滚/未修改及未发布变更事件
				if tc.wantEmulation1 != "" {
					var m1 domain.ModelLibraryItem
					_, _ = storage.QueryFirst(ctx, b.Reader(), &m1, `Id = ?`, id1)
					if m1.ClientEmulation != tc.wantEmulation1 {
						t.Fatalf("expected rollback emulation %q, got %q", tc.wantEmulation1, m1.ClientEmulation)
					}
				}
				if len(bus.topics) != 0 {
					t.Fatalf("expected no metadata.changed published on failure, got %v", bus.topics)
				}
				return
			}

			var resp struct {
				Success bool `json:"success"`
				Data    struct {
					UpdatedCount int                          `json:"updatedCount"`
					Items        []applyModelHeaderPresetItem `json:"items"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Success || resp.Data.UpdatedCount != tc.wantCount {
				t.Fatalf("unexpected response: err=%v body=%s", err, rec.Body.String())
			}

			var m1 domain.ModelLibraryItem
			if found, _ := storage.QueryFirst(ctx, b.Reader(), &m1, `Id = ?`, id1); !found {
				t.Fatal("model1 missing")
			}
			if m1.ClientEmulation != tc.wantEmulation1 {
				t.Fatalf("DB ClientEmulation = %q, want %q", m1.ClientEmulation, tc.wantEmulation1)
			}
			if tc.wantNilHdrs1 {
				if m1.ExtraHeadersJson != nil {
					t.Fatalf("expected nil ExtraHeadersJson, got %q", *m1.ExtraHeadersJson)
				}
			} else if len(tc.wantHeaders1) > 0 {
				var gotMap map[string]string
				if m1.ExtraHeadersJson == nil || json.Unmarshal([]byte(*m1.ExtraHeadersJson), &gotMap) != nil {
					t.Fatalf("invalid ExtraHeadersJson: %v", m1.ExtraHeadersJson)
				}
				if len(gotMap) != len(tc.wantHeaders1) {
					t.Fatalf("ExtraHeadersJson map = %v, want %v", gotMap, tc.wantHeaders1)
				}
				for k, v := range tc.wantHeaders1 {
					if gotMap[k] != v {
						t.Fatalf("header %q = %q, want %q (full=%v)", k, gotMap[k], v, gotMap)
					}
				}
			}

			// 验证 Bus 收到 metadata.changed，且 Cache 失效后反映新值
			if len(bus.topics) != 1 || bus.topics[0] != "metadata.changed" {
				t.Fatalf("expected [metadata.changed], got %v", bus.topics)
			}
			afterTargets, err := cache.GetRouteTargets(ctx, "claude-sonnet-4-5")
			if err != nil || len(afterTargets) != 1 || afterTargets[0].ClientEmulation != tc.wantEmulation1 {
				t.Fatalf("expected cache invalidated to %q, got err=%v targets=%+v", tc.wantEmulation1, err, afterTargets)
			}

			// 验证脱敏结构化日志输出，绝不泄露头值
			logStr := logBuf.String()
			if !strings.Contains(logStr, "admin.models: 应用请求头预设") {
				t.Fatalf("expected preset log event, got: %s", logStr)
			}
			if strings.Contains(logStr, "secret-val-should-not-log") {
				t.Fatalf("log output leaked header value: %s", logStr)
			}
		})
	}
}

func TestMergeExtraHeadersJSON_DirtyAndCorruptExisting(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name     string
		existing *string
		incoming map[string]string
		want     map[string]string
	}{
		{
			name:     "null_value_never_coerced_to_empty_string_and_preserves_siblings",
			existing: strPtr(`{"X-Keep":"v1","X-OldNull":null}`),
			incoming: map[string]string{"X-Added": "new"},
			want:     map[string]string{"X-Keep": "v1", "X-Added": "new"},
		},
		{
			name:     "number_bool_array_object_dropped_while_keeping_valid_siblings",
			existing: strPtr(`{"X-Keep":"v1","X-Num":123,"X-Bool":true,"X-Arr":["a"],"X-Obj":{"nested":1}}`),
			incoming: map[string]string{"X-Added": "new"},
			want:     map[string]string{"X-Keep": "v1", "X-Added": "new"},
		},
		{
			name:     "blank_key_dropped_and_case_insensitive_override",
			existing: strPtr(`{"   ":"bad","x-override":"old","X-Keep":"v1"}`),
			incoming: map[string]string{"X-Override": "fresh"},
			want:     map[string]string{"X-Keep": "v1", "X-Override": "fresh"},
		},
		{
			name:     "corrupt_json_gracefully_ignored",
			existing: strPtr(`{"X-Keep":"v1"`),
			incoming: map[string]string{"X-Added": "new"},
			want:     map[string]string{"X-Added": "new"},
		},
		{
			name:     "non_object_json_array_gracefully_ignored",
			existing: strPtr(`["not","an","object"]`),
			incoming: map[string]string{"X-Added": "new"},
			want:     map[string]string{"X-Added": "new"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPtr := mergeExtraHeadersJSON(tc.existing, tc.incoming)
			if gotPtr == nil {
				t.Fatalf("expected non-nil merged JSON")
			}
			var got map[string]string
			if err := json.Unmarshal([]byte(*gotPtr), &got); err != nil {
				t.Fatalf("failed to parse merged JSON %q: %v", *gotPtr, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("merged map mismatch: got=%v want=%v (raw=%s)", got, tc.want, *gotPtr)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("header %q = %q, want %q (full=%v)", k, got[k], v, got)
				}
			}
		})
	}

	t.Run("end_to_end_apply_header_preset_strips_dirty_existing_values_in_db", func(t *testing.T) {
		r, _, b, _, _, _ := setupPresetTestRouter(t)
		modelID := "10000000-0000-0000-0000-000000000199"
		dirty := `{"X-Keep":"v1","X-OldNull":null,"X-OldNum":123,"X-OldBool":false,"X-OldArr":["x"]}`
		if err := storage.Insert(ctx, b.Writer(), &domain.ModelLibraryItem{
			Id: modelID, ModelName: "claude-dirty-headers", DisplayName: "Dirty", ModelType: "chat",
			ClientEmulation: "None", ExtraHeadersJson: &dirty, IsEnabled: true, CreatedAt: domain.NowDbTime(),
		}); err != nil {
			t.Fatal(err)
		}

		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/models/apply-header-preset",
			strings.NewReader(`{"modelIds":["`+modelID+`"],"clientEmulation":"ClaudeCode","applyMode":"replace_emulation_merge_headers","extraHeadersJson":"{\"X-Added\":\"ok\"}"}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}

		var updated domain.ModelLibraryItem
		if found, _ := storage.QueryFirst(ctx, b.Reader(), &updated, `Id = ?`, modelID); !found || updated.ExtraHeadersJson == nil {
			t.Fatalf("expected updated model with ExtraHeadersJson")
		}
		var gotMap map[string]any
		if err := json.Unmarshal([]byte(*updated.ExtraHeadersJson), &gotMap); err != nil {
			t.Fatalf("invalid ExtraHeadersJson: %v", err)
		}
		if len(gotMap) != 2 || gotMap["X-Keep"] != "v1" || gotMap["X-Added"] != "ok" {
			t.Fatalf("expected only X-Keep and X-Added retained, got %v", gotMap)
		}
	})
}

func TestGetModelDetail_NormalizesDefaultSentinelAndPreservesCustom(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name               string
		modelEmulation     string
		mappingEmulation   string
		wantModelEmulation string
		wantMapEmulation   string
	}{
		{
			name:               "legacy_default_sentinel_normalizes_to_None",
			modelEmulation:     "default",
			mappingEmulation:   "DEFAULT",
			wantModelEmulation: domain.EmulationNone,
			wantMapEmulation:   domain.EmulationNone,
		},
		{
			name:               "empty_and_none_variants_normalize_to_None",
			modelEmulation:     "   ",
			mappingEmulation:   "none",
			wantModelEmulation: domain.EmulationNone,
			wantMapEmulation:   domain.EmulationNone,
		},
		{
			name:               "builtin_alias_normalizes_and_custom_key_preserved",
			modelEmulation:     "claude_code",
			mappingEmulation:   "  MyCustomProfileKey  ",
			wantModelEmulation: domain.EmulationClaudeCode,
			wantMapEmulation:   "MyCustomProfileKey",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _, b, _, _, _ := setupPresetTestRouter(t)
			modelID := "10000000-0000-0000-0000-000000000299"
			siteID := "20000000-0000-0000-0000-000000000299"
			mappingID := "30000000-0000-0000-0000-000000000299"

			if err := storage.Insert(ctx, b.Writer(), &domain.Site{
				Id: siteID, Name: "DetailSite", BaseUrl: "https://detail.test", EndpointPathMode: "standard-root",
				ApiKey: "sk-detail", ProtocolType: "Anthropic", SupportsAnthropic: true, IsEnabled: true,
				CreatedAt: domain.NowDbTime(), ClientEmulation: domain.EmulationNone,
			}); err != nil {
				t.Fatal(err)
			}
			if err := storage.Insert(ctx, b.Writer(), &domain.ModelLibraryItem{
				Id: modelID, ModelName: "claude-detail-norm", DisplayName: "Detail Norm", ModelType: "chat",
				ClientEmulation: tc.modelEmulation, IsEnabled: true, CreatedAt: domain.NowDbTime(),
			}); err != nil {
				t.Fatal(err)
			}
			if err := storage.Insert(ctx, b.Writer(), &domain.SiteModelMapping{
				Id: mappingID, SiteId: siteID, ModelLibraryItemId: modelID,
				RemoteModelName: "claude-detail-norm", LastStatus: "manual", IsEnabled: true,
				ClientEmulation: tc.mappingEmulation,
			}); err != nil {
				t.Fatal(err)
			}

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/models/"+modelID, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("getModelDetail status=%d body=%s", rec.Code, rec.Body.String())
			}

			var resp struct {
				Success bool `json:"success"`
				Data    struct {
					ClientEmulation string `json:"clientEmulation"`
					SiteMappings    []struct {
						MappingID       string `json:"mappingId"`
						ClientEmulation string `json:"clientEmulation"`
					} `json:"siteMappings"`
				} `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Success {
				t.Fatalf("invalid detail response: err=%v body=%s", err, rec.Body.String())
			}
			if resp.Data.ClientEmulation != tc.wantModelEmulation {
				t.Fatalf("model clientEmulation = %q, want %q", resp.Data.ClientEmulation, tc.wantModelEmulation)
			}
			if len(resp.Data.SiteMappings) != 1 || resp.Data.SiteMappings[0].ClientEmulation != tc.wantMapEmulation {
				t.Fatalf("mapping clientEmulation = %+v, want %q", resp.Data.SiteMappings, tc.wantMapEmulation)
			}
		})
	}
}

func strPtr(s string) *string { return &s }
