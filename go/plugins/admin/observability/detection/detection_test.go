package detection

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type fakeForwarder struct {
	calls []ProbeRequest
}

func (f *fakeForwarder) ForwardProbe(_ context.Context, req ProbeRequest) ProbeResponse {
	f.calls = append(f.calls, req)
	return ProbeResponse{Success: true, StatusCode: 200, TotalDurationMs: 42, InputTokens: 5, OutputTokens: 3}
}

func TestDetectionMatrixAndDisabledSiteProbe(t *testing.T) {
	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "det.db"), nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}

	now := domain.FormatDbTime(time.Now().UTC())
	// Seed a DISABLED site + enabled model + enabled mapping!
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation)
		 VALUES('11111111-1111-1111-1111-111111111111','Disabled Upstream','https://dis.invalid/v1','standard-root','sk-test','openai',1,0,0,0,?,'default')`,
		now); err != nil {
		t.Fatalf("seed site: %v", err)
	}
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO ModelLibraryItems(Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		 VALUES('22222222-2222-2222-2222-222222222222','test','test','chat','','default',1,?)`,
		now); err != nil {
		t.Fatalf("seed model: %v", err)
	}
	mapID := "33333333-3333-3333-3333-333333333333"
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO SiteModelMappings(Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
		 VALUES(?,?,?,'test','unknown',0,1,'default')`,
		mapID, "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"); err != nil {
		t.Fatalf("seed mapping: %v", err)
	}
	// Seed legacy Cron task to check migration.
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO DetectionTasks(Id, Name, CronExpression, IntervalSeconds, IsEnabled, CreatedAt)
		 VALUES('44444444-4444-4444-4444-444444444444','Legacy Cron','*/5 * * * *',0,1,?)`,
		now); err != nil {
		t.Fatalf("seed legacy task: %v", err)
	}

	fwd := &fakeForwarder{}
	pl := NewPlugin(Deps{Writer: b.Writer(), Reader: b.Reader(), Forwarder: fwd})
	defer pl.Stop(ctx)

	r := chi.NewRouter()
	r.Route(AdminDetectionPrefix, pl.Admin().MountDetection)
	r.Route(AdminDetectionTasksPrefix, pl.Admin().MountTasks)

	// 1. Matrix must include DISABLED site!
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/detection/matrix", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("matrix status=%d body=%s", rec.Code, rec.Body.String())
	}
	var matrix struct {
		ModelGroups []struct {
			Sites []struct {
				MappingID     string `json:"mappingId"`
				SiteIsEnabled bool   `json:"siteIsEnabled"`
			} `json:"sites"`
		} `json:"modelGroups"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &matrix)
	if len(matrix.ModelGroups) != 1 || len(matrix.ModelGroups[0].Sites) != 1 || matrix.ModelGroups[0].Sites[0].SiteIsEnabled {
		t.Fatalf("disabled site must remain visible in detection matrix: %s", rec.Body.String())
	}

	// 2. Single probe works on disabled site and logs with detection-manual.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection/probe/"+mapID, nil))
	if rec.Code != http.StatusOK || len(fwd.calls) != 1 {
		t.Fatalf("probe status=%d calls=%d body=%s", rec.Code, len(fwd.calls), rec.Body.String())
	}

	// 3. List tasks migrates */5 * * * * -> 300s and shows disabled site in availableTargets.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/detection-tasks/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list tasks status=%d body=%s", rec.Code, rec.Body.String())
	}
	var tasksResp struct {
		Data struct {
			Tasks []struct {
				IntervalSeconds int `json:"intervalSeconds"`
			} `json:"tasks"`
			AvailableTargets []struct {
				MappingID     string `json:"mappingId"`
				SiteIsEnabled bool   `json:"siteIsEnabled"`
			} `json:"availableTargets"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tasksResp)
	if len(tasksResp.Data.Tasks) != 1 || tasksResp.Data.Tasks[0].IntervalSeconds != 300 {
		t.Fatalf("legacy cron migration failed: %s", rec.Body.String())
	}
	if len(tasksResp.Data.AvailableTargets) != 1 || tasksResp.Data.AvailableTargets[0].SiteIsEnabled {
		t.Fatalf("expected disabled site in availableTargets: %s", rec.Body.String())
	}

	// 4. Jitter stays within [max(10, base-max(3, 0.2*base)), base+max(3, 0.2*base)].
	for i := 0; i < 20; i++ {
		d := ComputeJitteredDelay(60 * time.Second)
		if d < 48*time.Second || d > 72*time.Second {
			t.Fatalf("jitter out of range: %v", d)
		}
	}
}

func TestProbeResponsesAnthropicAndCascadeHeaders(t *testing.T) {
	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "det_proto.db"), nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}
	now := domain.FormatDbTime(time.Now().UTC())
	// Seed CompatibilityProfile + Model (with ExtraHeadersJson + ClientEmulation) + Responses site + Anthropic site.
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO CompatibilityProfiles(Id, Name, Description, RulesJson, IsEnabled, CreatedAt, UpdatedAt)
		 VALUES('cccccccc-1111-1111-1111-111111111111','strip-x','desc','[{"op":"strip","target":"x_drop","scope":"all"}]',1,?,?)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO ModelLibraryItems(Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, CompatibilityProfileId, ClientEmulation, ExtraHeadersJson, IsEnabled, CreatedAt)
		 VALUES('mmmmmmmm-1111-1111-1111-111111111111','gpt-6.1-terra','gpt-6.1-terra','chat','medium','cccccccc-1111-1111-1111-111111111111','codex_cli','{"X-From-Model":"m1","X-Shared":"model"}',1,?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation, ExtraHeadersJson)
		 VALUES('ssssssss-1111-1111-1111-111111111111','RespSite','https://resp.invalid/v1','standard-root','sk-r','responses',0,0,1,1,?,'default','{"X-From-Site":"s1","X-Shared":"site"}'),
		       ('ssssssss-2222-2222-2222-222222222222','AnthSite','https://anth.invalid/v1','standard-root','sk-a','anthropic',0,1,0,1,?,'default',NULL)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	respMapID := "12345678-1111-1111-1111-111111111111"
	anthMapID := "12345678-2222-2222-2222-222222222222"
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO SiteModelMappings(Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation, ExtraHeadersJson)
		 VALUES(?, 'ssssssss-1111-1111-1111-111111111111', 'mmmmmmmm-1111-1111-1111-111111111111', 'gpt-6.1-terra', 'unknown', 0, 1, 'default', '{"X-Shared":"mapping"}'),
		       (?, 'ssssssss-2222-2222-2222-222222222222', 'mmmmmmmm-1111-1111-1111-111111111111', 'claude-sonnet', 'unknown', 0, 1, 'claude_code', NULL)`,
		respMapID, anthMapID)
	if err != nil {
		t.Fatal(err)
	}

	fwd := &fakeForwarder{}
	pl := NewPlugin(Deps{Writer: b.Writer(), Reader: b.Reader(), Forwarder: fwd})
	defer pl.Stop(ctx)

	resResp := pl.Probe().ProbeMapping(ctx, respMapID, "detection-manual")
	if resResp.Status != "success" || len(fwd.calls) != 1 {
		t.Fatalf("responses probe failed: %+v", resResp)
	}
	c0 := fwd.calls[0]
	if c0.ClientProtocol != "Responses" || c0.ActualProtocol != "Responses" {
		t.Fatalf("responses probe must use ClientProtocol=Responses, got client=%q actual=%q", c0.ClientProtocol, c0.ActualProtocol)
	}
	bodyStr := string(c0.RawBody)
	if !strings.Contains(bodyStr, `"input_text"`) || !strings.Contains(bodyStr, `"store":false`) {
		t.Fatalf("responses probe body missing input_text/store:false: %s", bodyStr)
	}
	if c0.Target.ClientEmulation != domain.NormalizeEmulation("codex_cli") {
		t.Fatalf("expected model ClientEmulation cascade codex_cli, got %q", c0.Target.ClientEmulation)
	}
	if !strings.Contains(c0.Target.ExtraHeadersJson, `"X-From-Site":"s1"`) ||
		!strings.Contains(c0.Target.ExtraHeadersJson, `"X-From-Model":"m1"`) ||
		!strings.Contains(c0.Target.ExtraHeadersJson, `"X-Shared":"mapping"`) {
		t.Fatalf("expected merged Site->Model->Mapping headers, got %s", c0.Target.ExtraHeadersJson)
	}
	if !strings.Contains(c0.Target.CompatibilityRulesJson, "strip-x") && !strings.Contains(c0.Target.CompatibilityRulesJson, "x_drop") {
		t.Fatalf("expected compatibility profile loaded onto probe target, got %q", c0.Target.CompatibilityRulesJson)
	}

	resAnth := pl.Probe().ProbeMapping(ctx, anthMapID, "detection-manual")
	if resAnth.Status != "success" || len(fwd.calls) != 2 {
		t.Fatalf("anthropic probe failed: %+v", resAnth)
	}
	c1 := fwd.calls[1]
	if c1.ClientProtocol != "Anthropic" || c1.ActualProtocol != "Anthropic" {
		t.Fatalf("anthropic probe must use ClientProtocol=Anthropic, got client=%q actual=%q", c1.ClientProtocol, c1.ActualProtocol)
	}
	if c1.Target.ClientEmulation != domain.NormalizeEmulation("claude_code") {
		t.Fatalf("expected mapping emulation override claude_code, got %q", c1.Target.ClientEmulation)
	}
}

func TestDetectionOrderPrefsPersistenceAcrossRestartAndModelRecreate(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "order_prefs.db")
	b, err := sqlite.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}

	now := domain.FormatDbTime(time.Now().UTC())
	siteID := "11111111-aaaa-1111-1111-111111111111"
	mAlpha := "aaaaaaaa-1111-1111-1111-111111111111"
	mBeta := "bbbbbbbb-2222-2222-2222-222222222222"
	mLuna := "cccccccc-3333-3333-3333-333333333333"
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation)
		 VALUES(?,'S1','https://s1.invalid/v1','standard-root','sk-1','openai',1,0,0,1,?,'default')`, siteID, now); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ id, name string }{
		{mAlpha, "alpha-model"},
		{mBeta, "beta-model"},
		{mLuna, "demo-model-z"},
	} {
		if _, err := b.Writer().ExecContext(ctx,
			`INSERT INTO ModelLibraryItems(Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
			 VALUES(?,?,?,'chat','','default',1,?)`, m.id, m.name, m.name, now); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Writer().ExecContext(ctx,
			`INSERT INTO SiteModelMappings(Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
			 VALUES(?,?,?,?,'unknown',0,1,'default')`, "map-"+m.id[:8], siteID, m.id, m.name); err != nil {
			t.Fatal(err)
		}
	}

	pl := NewPlugin(Deps{Writer: b.Writer(), Reader: b.Reader(), Forwarder: &fakeForwarder{}})
	r := chi.NewRouter()
	r.Route(AdminDetectionPrefix, pl.Admin().MountDetection)

	// 1. PUT 置顶 demo-model-z（传入大写 GUID 校验大小写归一化与去重）
	putBody := `{"pinnedIds":["` + strings.ToUpper(mLuna) + `","` + mLuna + `"],"orderIds":["` + mBeta + `","` + mLuna + `","` + mAlpha + `"]}`
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/admin/detection/order-prefs", strings.NewReader(putBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("put order-prefs status=%d body=%s", rec.Code, rec.Body.String())
	}
	var saved ModelOrderPrefs
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.PinnedIDs) != 1 || saved.PinnedIDs[0] != mLuna {
		t.Fatalf("expected canonical pinned=[%s], got %+v", mLuna, saved.PinnedIDs)
	}
	if len(saved.OrderIDs) != 2 || saved.OrderIDs[0] != mBeta || saved.OrderIDs[1] != mAlpha {
		t.Fatalf("expected order=[beta, alpha], got %+v", saved.OrderIDs)
	}

	// 2. 模拟服务重启：关闭数据库与插件并重新打开
	_ = pl.Stop(ctx)
	_ = b.Close()

	b2, err := sqlite.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer b2.Close()
	if err := b2.InitializeDatabase(ctx); err != nil {
		t.Fatalf("re-init db: %v", err)
	}
	pl2 := NewPlugin(Deps{Writer: b2.Writer(), Reader: b2.Reader(), Forwarder: &fakeForwarder{}})
	defer pl2.Stop(ctx)
	r2 := chi.NewRouter()
	r2.Route(AdminDetectionPrefix, pl2.Admin().MountDetection)

	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/detection/matrix", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("matrix after restart status=%d body=%s", rec.Code, rec.Body.String())
	}
	var matrix struct {
		ModelGroups []struct {
			ModelLibraryItemID string `json:"modelLibraryItemId"`
			ModelName          string `json:"modelName"`
		} `json:"modelGroups"`
		OrderPrefs ModelOrderPrefs `json:"orderPrefs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &matrix); err != nil {
		t.Fatal(err)
	}
	if len(matrix.ModelGroups) != 3 ||
		matrix.ModelGroups[0].ModelName != "demo-model-z" ||
		matrix.ModelGroups[1].ModelName != "beta-model" ||
		matrix.ModelGroups[2].ModelName != "alpha-model" {
		t.Fatalf("matrix order lost after restart: %+v", matrix.ModelGroups)
	}
	if len(matrix.OrderPrefs.PinnedIDs) != 1 || matrix.OrderPrefs.PinnedIDs[0] != mLuna {
		t.Fatalf("orderPrefs lost after restart: %+v", matrix.OrderPrefs)
	}

	// 3. 模拟模型被重建（新 GUID，同名 demo-model-z），置顶应按 ModelName 自动衔接
	mLunaNew := "dddddddd-4444-4444-4444-444444444444"
	if _, err := b2.Writer().ExecContext(ctx, `UPDATE ModelLibraryItems SET Id=? WHERE Id=?`, mLunaNew, mLuna); err != nil {
		t.Fatal(err)
	}
	if _, err := b2.Writer().ExecContext(ctx, `UPDATE SiteModelMappings SET ModelLibraryItemId=? WHERE ModelLibraryItemId=?`, mLunaNew, mLuna); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/detection/matrix", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("matrix after model recreate status=%d", rec.Code)
	}
	matrix.ModelGroups = nil
	matrix.OrderPrefs = ModelOrderPrefs{}
	_ = json.Unmarshal(rec.Body.Bytes(), &matrix)
	if len(matrix.ModelGroups) != 3 || matrix.ModelGroups[0].ModelLibraryItemID != mLunaNew {
		t.Fatalf("expected recreated demo-model-z to stay pinned first, got %+v", matrix.ModelGroups)
	}
	if len(matrix.OrderPrefs.PinnedIDs) != 1 || matrix.OrderPrefs.PinnedIDs[0] != mLunaNew {
		t.Fatalf("expected pinnedIds remapped to %s, got %+v", mLunaNew, matrix.OrderPrefs)
	}

	// 4. 恢复默认排序后，数据库置空且矩阵回到字母顺序
	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/admin/detection/order-prefs", strings.NewReader(`{"pinnedIds":[],"orderIds":[]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/detection/matrix", nil))
	matrix.ModelGroups = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &matrix)
	if len(matrix.ModelGroups) != 3 ||
		matrix.ModelGroups[0].ModelName != "alpha-model" ||
		matrix.ModelGroups[1].ModelName != "beta-model" ||
		matrix.ModelGroups[2].ModelName != "demo-model-z" {
		t.Fatalf("expected default alphabetical order after reset, got %+v", matrix.ModelGroups)
	}
}

func TestMultiTargetDetectionTaskKeepaliveLifecycle(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "multi_tasks.db")
	b, err := sqlite.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}

	baseNow := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	curNow := baseNow
	nowFn := func() time.Time { return curNow }
	nowStr := domain.FormatDbTime(baseNow)

	// 准备 3 个站点（2 个 Codex 托管站点 + 1 个普通站点）和 1 个模型，产生 3 个映射
	sites := []struct {
		id, name string
		managed  any
	}{
		{"11111111-1111-1111-1111-111111111101", "Codex-A", "codex"},
		{"11111111-1111-1111-1111-111111111102", "Codex-B", "codex"},
		{"11111111-1111-1111-1111-111111111103", "Other-C", nil},
	}
	for _, s := range sites {
		if _, err := b.Writer().ExecContext(ctx,
			`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation, ManagedSource)
			 VALUES(?, ?, 'https://up.invalid/v1', 'standard-root', 'sk-x', 'openai', 1, 0, 0, 1, ?, 'default', ?)`,
			s.id, s.name, nowStr, s.managed); err != nil {
			t.Fatalf("seed site %s: %v", s.name, err)
		}
		if s.managed == "codex" {
			if _, err := b.Writer().ExecContext(ctx,
				`INSERT INTO CodexAccounts(Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, CreatedAt)
				 VALUES(?, ?, 0, ?, 1, 0, 0, 0, 0, ?)`,
				"aaaaaaaa-aaaa-aaaa-aaaa-"+s.id[len(s.id)-12:], s.name, s.id, nowStr); err != nil {
				t.Fatalf("seed codex account %s: %v", s.name, err)
			}
		}
	}
	modID := "22222222-2222-2222-2222-222222222201"
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO ModelLibraryItems(Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		 VALUES(?, 'gpt-5.3-codex', 'gpt-5.3-codex', 'chat', '', 'default', 1, ?)`, modID, nowStr); err != nil {
		t.Fatal(err)
	}
	mapA := "33333333-3333-3333-3333-333333333301"
	mapB := "33333333-3333-3333-3333-333333333302"
	mapC := "33333333-3333-3333-3333-333333333303"
	for _, m := range []struct{ id, siteID, remote string }{
		{mapA, sites[0].id, "gpt-5.3-codex"},
		{mapB, sites[1].id, "gpt-5.3-codex"},
		{mapC, sites[2].id, "gpt-5.3-codex"},
	} {
		if _, err := b.Writer().ExecContext(ctx,
			`INSERT INTO SiteModelMappings(Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
			 VALUES(?, ?, ?, ?, 'unknown', 0, 1, 'default')`, m.id, m.siteID, modID, m.remote); err != nil {
			t.Fatal(err)
		}
	}

	fwd := &fakeForwarder{}
	pl := NewPlugin(Deps{Writer: b.Writer(), Reader: b.Reader(), Forwarder: fwd, Now: nowFn})
	defer pl.Stop(ctx)
	r := chi.NewRouter()
	r.Route(AdminDetectionTasksPrefix, pl.Admin().MountTasks)

	// 1. targetMode="mappings" 但未选择任何映射 -> 400
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/",
		strings.NewReader(`{"name":"空选择","intervalSeconds":17100,"targetMode":"mappings","siteModelMappingIds":[]}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty mappings, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. 创建多选任务（仅选 Codex-A 与 Codex-B，4h45m = 17100s）
	createBody := `{"name":"Codex 4h45m 额度刷新保活","intervalSeconds":17100,"targetMode":"mappings","siteModelMappingIds":["` + strings.ToUpper(mapA) + `","` + mapB + `","` + mapA + `"]}`
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/", strings.NewReader(createBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("create multi-target task failed: %d %s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil || createResp.Data.ID == "" {
		t.Fatalf("unexpected create resp: %s", rec.Body.String())
	}
	taskID := createResp.Data.ID

	// 3. 立即执行：仅探测选中的 2 个 Codex 站点，不得探测未选中的 Other-C
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/"+taskID+"/execute", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("execute failed: %d %s", rec.Code, rec.Body.String())
	}
	if len(fwd.calls) != 2 {
		t.Fatalf("expected exactly 2 probed targets (Codex-A & Codex-B), got %d", len(fwd.calls))
	}
	probedSites := map[string]bool{}
	for _, c := range fwd.calls {
		probedSites[c.Target.SiteName] = true
	}
	if !probedSites["Codex-A"] || !probedSites["Codex-B"] || probedSites["Other-C"] {
		t.Fatalf("wrong targets probed: %+v", probedSites)
	}

	// 4. 校验 4h45m 抖动上限不超过 ±5 分钟（16800s ~ 17400s，绝不超过 5 小时 18000s）
	for i := 0; i < 30; i++ {
		d := ComputeJitteredDelay(17100 * time.Second)
		if d < 16800*time.Second || d > 17400*time.Second {
			t.Fatalf("4h45m jitter exceeded ±5m cap: %v", d)
		}
	}

	// 5. 模拟重启后新建调度器：NextRunAt 应从上次执行时间延续约 4h45m（±5m），而非随机提前
	curNow = baseNow.Add(10 * time.Minute)
	plRestart := NewPlugin(Deps{Writer: b.Writer(), Reader: b.Reader(), Forwarder: fwd, Now: nowFn})
	defer plRestart.Stop(ctx)
	r2 := chi.NewRouter()
	r2.Route(AdminDetectionTasksPrefix, plRestart.Admin().MountTasks)

	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/detection-tasks/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list after restart failed: %d %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Data struct {
			Tasks []struct {
				ID                  string   `json:"id"`
				TargetMode          string   `json:"targetMode"`
				IntervalSeconds     int      `json:"intervalSeconds"`
				JitterSeconds       int      `json:"jitterSeconds"`
				SiteModelMappingIDs []string `json:"siteModelMappingIds"`
				MissingTargetCount  int      `json:"missingTargetCount"`
				NextRunAt           string   `json:"nextRunAt"`
				Targets             []struct {
					MappingID     string `json:"mappingId"`
					SiteName      string `json:"siteName"`
					ManagedSource string `json:"managedSource"`
				} `json:"targets"`
			} `json:"tasks"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Data.Tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(listResp.Data.Tasks))
	}
	tk := listResp.Data.Tasks[0]
	if tk.TargetMode != TargetModeMappings || len(tk.SiteModelMappingIDs) != 2 || tk.JitterSeconds != 300 || tk.MissingTargetCount != 0 {
		t.Fatalf("unexpected task DTO after restart: %+v", tk)
	}
	nextRun, err := domain.ParseDbTime(tk.NextRunAt)
	if err != nil {
		t.Fatalf("parse nextRunAt %q: %v", tk.NextRunAt, err)
	}
	delta := nextRun.Time.Sub(baseNow)
	if delta < 16800*time.Second || delta > 17400*time.Second {
		t.Fatalf("nextRunAt after restart should continue ~4h45m from last execution, got delta=%v", delta)
	}

	// 6. 删除其中一个映射 mapB：列表应报告 missingTargetCount=1 且仍只探测剩余的 mapA（绝不回退全量探测）
	if _, err := b.Writer().ExecContext(ctx, `DELETE FROM SiteModelMappings WHERE Id=?`, mapB); err != nil {
		t.Fatal(err)
	}
	fwd.calls = nil
	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/"+taskID+"/execute", nil))
	if rec.Code != http.StatusOK || len(fwd.calls) != 1 || fwd.calls[0].Target.SiteName != "Codex-A" {
		t.Fatalf("expected only remaining Codex-A probed after deleting mapB, calls=%d", len(fwd.calls))
	}

	// 7. 编辑任务（PUT）改为选中 mapA + mapC 并更新间隔为 7200s
	editBody := `{"name":"Codex+Other 2h 保活","intervalSeconds":7200,"targetMode":"mappings","siteModelMappingIds":["` + mapA + `","` + mapC + `"]}`
	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/admin/detection-tasks/"+taskID, strings.NewReader(editBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("update task failed: %d %s", rec.Code, rec.Body.String())
	}
	fwd.calls = nil
	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/"+taskID+"/execute", nil))
	if rec.Code != http.StatusOK || len(fwd.calls) != 2 {
		t.Fatalf("expected 2 targets after PUT update, got code=%d calls=%d", rec.Code, len(fwd.calls))
	}

	// 8. 禁用任务后点击“立即执行”仍可手动测试；同时验证残留 running 记录在启动恢复时收敛为 failed
	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/"+taskID+"/toggle", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle disable failed: %d", rec.Code)
	}
	fwd.calls = nil
	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/"+taskID+"/execute", nil))
	if rec.Code != http.StatusOK || len(fwd.calls) != 2 {
		t.Fatalf("manual execute on disabled task should still run selected targets: code=%d calls=%d", rec.Code, len(fwd.calls))
	}

	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO DetectionTaskExecutions(Id, DetectionTaskId, Status, Summary, StartedAt) VALUES('99999999-9999-9999-9999-999999999999', ?, 'running', '', ?)`,
		taskID, nowStr); err != nil {
		t.Fatal(err)
	}
	if err := plRestart.Scheduler().RecoverInterruptedExecutions(ctx); err != nil {
		t.Fatalf("recover interrupted executions: %v", err)
	}
	var st string
	if err := b.Reader().QueryRowContext(ctx, `SELECT Status FROM DetectionTaskExecutions WHERE Id='99999999-9999-9999-9999-999999999999'`).Scan(&st); err != nil || st != "failed" {
		t.Fatalf("expected lingering running row recovered to failed, got status=%q err=%v", st, err)
	}

	// 9. 若所有绑定映射均被删除，执行必须探测 0 个映射而绝不回退全量探测
	if _, err := b.Writer().ExecContext(ctx, `DELETE FROM SiteModelMappings WHERE Id IN (?, ?)`, mapA, mapC); err != nil {
		t.Fatal(err)
	}
	// 插入一个无关映射，验证绝不会被误探测
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO SiteModelMappings(Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
		 VALUES('33333333-3333-3333-3333-333333333399', ?, ?, 'gpt-5.3-codex', 'unknown', 0, 1, 'default')`,
		sites[2].id, modID); err != nil {
		t.Fatal(err)
	}
	fwd.calls = nil
	rec = httptest.NewRecorder()
	r2.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/"+taskID+"/execute", nil))
	if rec.Code != http.StatusOK || len(fwd.calls) != 0 {
		t.Fatalf("expected 0 calls when all explicit mappings are deleted (must NOT fall back to all), code=%d calls=%d", rec.Code, len(fwd.calls))
	}
}

func TestFlexibleScheduleModesPreviewAndExecutionOptions(t *testing.T) {
	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "flex_tasks.db"), nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}

	baseNow := time.Date(2027, 1, 2, 6, 0, 0, 0, time.Local)
	nowStr := domain.FormatDbTime(baseNow)

	// 1 个启用站点（Responses）+ 1 个已禁用站点（OpenAI）
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation)
		 VALUES('11111111-2222-3333-4444-555555555501','DemoSite-Enabled','https://s1.invalid/v1','standard-root','sk-1','responses',0,0,1,1,?,'default'),
		       ('11111111-2222-3333-4444-555555555502','DemoSite-Disabled','https://s2.invalid/v1','standard-root','sk-2','openai',1,0,0,0,?,'default')`,
		nowStr, nowStr)
	if err != nil {
		t.Fatal(err)
	}
	modID := "22222222-2222-3333-4444-555555555501"
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO ModelLibraryItems(Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		 VALUES(?, 'demo-model', 'demo-model', 'chat', '', 'default', 1, ?)`, modID, nowStr)
	if err != nil {
		t.Fatal(err)
	}
	mapEnabled := "33333333-2222-3333-4444-555555555501"
	mapDisabled := "33333333-2222-3333-4444-555555555502"
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO SiteModelMappings(Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
		 VALUES(?, '11111111-2222-3333-4444-555555555501', ?, 'demo-model', 'unknown', 0, 1, 'default'),
		       (?, '11111111-2222-3333-4444-555555555502', ?, 'demo-model', 'unknown', 0, 1, 'default')`,
		mapEnabled, modID, mapDisabled, modID)
	if err != nil {
		t.Fatal(err)
	}

	fwd := &fakeForwarder{}
	pl := NewPlugin(Deps{Writer: b.Writer(), Reader: b.Reader(), Forwarder: fwd, Now: func() time.Time { return baseNow.UTC() }})
	defer pl.Stop(ctx)
	r := chi.NewRouter()
	r.Route(AdminDetectionTasksPrefix, pl.Admin().MountTasks)

	// 1. 预览每日定点模式
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/preview-schedule",
		strings.NewReader(`{"intervalSeconds":3600,"count":3,"scheduleConfig":{"scheduleMode":"daily","dailyTimes":["07:30","12:15","17:00"],"jitterMode":"off"}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("preview daily failed: %d %s", rec.Code, rec.Body.String())
	}
	var prevResp struct {
		Data struct {
			NextRuns      []string `json:"nextRuns"`
			JitterSeconds int      `json:"jitterSeconds"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &prevResp)
	if len(prevResp.Data.NextRuns) != 3 || prevResp.Data.JitterSeconds != 0 {
		t.Fatalf("unexpected daily preview: %+v", prevResp.Data)
	}

	// 2. 非法 Cron 必须被拒绝
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/preview-schedule",
		strings.NewReader(`{"intervalSeconds":3600,"scheduleConfig":{"scheduleMode":"cron","cronExpr":"bad cron"}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid cron, got %d", rec.Code)
	}

	// 3. 创建带 Cron + 自定义提示词 + maxOutputTokens=8（Responses 自动保底 16）的任务；
	// 规则：不看额度，只要未禁用就执行，已禁用则跳过。
	body := `{
		"name": "Cron 保活自定义策略",
		"intervalSeconds": 3600,
		"targetMode": "mappings",
		"siteModelMappingIds": ["` + mapEnabled + `","` + mapDisabled + `"],
		"scheduleConfig": {
			"scheduleMode": "cron",
			"cronExpr": "5 */5 * * *",
			"jitterMode": "custom",
			"jitterSeconds": 90,
			"activeWindowStart": "07:00",
			"activeWindowEnd": "23:30",
			"concurrency": 1,
			"customPrompt": "ping",
			"maxOutputTokens": 8
		}
	}`
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("create cron task failed: %d %s", rec.Code, rec.Body.String())
	}
	var createOut struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &createOut)

	// 4. 立即执行：已禁用站点必须被跳过，未禁用站点正常执行并收到自定义提示词 "ping" 与 Responses 保底 max_output_tokens=16
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/"+createOut.Data.ID+"/execute", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("execute cron task failed: %d %s", rec.Code, rec.Body.String())
	}
	if len(fwd.calls) != 1 || fwd.calls[0].Target.SiteName != "DemoSite-Enabled" {
		t.Fatalf("expected disabled site skipped and only DemoSite-Enabled executed, got %d calls", len(fwd.calls))
	}
	rawBody := string(fwd.calls[0].RawBody)
	if !strings.Contains(rawBody, `"text":"ping"`) || !strings.Contains(rawBody, `"max_output_tokens":16`) {
		t.Fatalf("expected customPrompt=ping and responses floor max_output_tokens=16, got %s", rawBody)
	}
}

func TestDetectionTaskSimpleDisabledSkipRule(t *testing.T) {
	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "disabled_skip.db"), nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}

	now := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	nowStr := domain.FormatDbTime(now)

	// 4 个场景：
	// 1) 全启用（哪怕 Codex 账号表里有 IsQuotaCooling=1，不查额度，未禁用就照常执行！）
	// 2) 站点被禁用 -> 跳过
	// 3) 映射被禁用 -> 跳过
	// 4) 模型被禁用 -> 跳过
	modEnabled := "22222222-bbbb-1111-1111-111111111101"
	modDisabled := "22222222-bbbb-1111-1111-111111111102"
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO ModelLibraryItems(Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		 VALUES(?,'demo-model-on','demo-model-on','chat','','default',1,?),
		       (?,'demo-model-off','demo-model-off','chat','','default',0,?)`,
		modEnabled, nowStr, modDisabled, nowStr)
	if err != nil {
		t.Fatal(err)
	}

	siteEnabled := "11111111-bbbb-1111-1111-111111111101"
	siteDisabled := "11111111-bbbb-1111-1111-111111111102"
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation, ManagedSource)
		 VALUES(?,'Demo-Site-On','https://s1.invalid/v1','standard-root','tok-1','openai',1,0,0,1,?,'default','codex'),
		       (?,'Demo-Site-Off','https://s2.invalid/v1','standard-root','tok-2','openai',1,0,0,0,?,'default','codex')`,
		siteEnabled, nowStr, siteDisabled, nowStr)
	if err != nil {
		t.Fatal(err)
	}
	// 即使站点 1 的 CodexAccounts 带有 IsQuotaCooling=1，只要站点/模型/映射均未禁用也必须执行（不看额度）
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO CodexAccounts(Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, QuotaCoolingUntil, CreatedAt)
		 VALUES('aaaaaaaa-bbbb-1111-1111-111111111101','Demo-Site-On',0,?,1,0,0,0,1,?,?),
		       ('aaaaaaaa-bbbb-1111-1111-111111111102','Demo-Site-Off',0,?,0,0,0,1,0,NULL,?)`,
		siteEnabled, domain.FormatDbTime(now.Add(2*time.Hour)), nowStr,
		siteDisabled, nowStr)
	if err != nil {
		t.Fatal(err)
	}

	mapAllOn := "33333333-bbbb-1111-1111-111111111101"
	mapSiteOff := "33333333-bbbb-1111-1111-111111111102"
	mapMappingOff := "33333333-bbbb-1111-1111-111111111103"
	mapModelOff := "33333333-bbbb-1111-1111-111111111104"
	_, err = b.Writer().ExecContext(ctx,
		`INSERT INTO SiteModelMappings(Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
		 VALUES(?, ?, ?, 'demo-model-on', 'unknown', 0, 1, 'default'),
		       (?, ?, ?, 'demo-model-on', 'unknown', 0, 1, 'default'),
		       (?, ?, ?, 'demo-model-on-dis', 'unknown', 0, 0, 'default'),
		       (?, ?, ?, 'demo-model-off', 'unknown', 0, 1, 'default')`,
		mapAllOn, siteEnabled, modEnabled,
		mapSiteOff, siteDisabled, modEnabled,
		mapMappingOff, siteEnabled, modEnabled,
		mapModelOff, siteEnabled, modDisabled)
	if err != nil {
		t.Fatal(err)
	}

	fwd := &fakeForwarder{}
	pl := NewPlugin(Deps{Writer: b.Writer(), Reader: b.Reader(), Forwarder: fwd, Now: func() time.Time { return now }})
	defer pl.Stop(ctx)
	r := chi.NewRouter()
	r.Route(AdminDetectionTasksPrefix, pl.Admin().MountTasks)

	createBody := `{"name":"仅按启停判定","intervalSeconds":17100,"targetMode":"mappings","siteModelMappingIds":["` +
		strings.Join([]string{mapAllOn, mapSiteOff, mapMappingOff, mapModelOff}, `","`) + `"]}`
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/", strings.NewReader(createBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("create task failed: %d %s", rec.Code, rec.Body.String())
	}
	var createOut struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &createOut)

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/"+createOut.Data.ID+"/execute", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("execute failed: %d %s", rec.Code, rec.Body.String())
	}
	if len(fwd.calls) != 1 || fwd.calls[0].Target.SiteName != "Demo-Site-On" || fwd.calls[0].Target.SiteModelName != "demo-model-on" {
		t.Fatalf("expected only fully enabled mapping executed (ignoring quota cooling), got %d calls", len(fwd.calls))
	}

	var summary string
	if err := b.Reader().QueryRowContext(ctx, `SELECT Summary FROM DetectionTaskExecutions WHERE DetectionTaskId=? ORDER BY StartedAt DESC LIMIT 1`, createOut.Data.ID).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "成功 1") || !strings.Contains(summary, "跳过 3（已禁用") {
		t.Fatalf("unexpected execution summary: %q", summary)
	}

	// 将 Demo-Site-Off 恢复启用后，再次执行应当自动执行 mapSiteOff（共 2 个执行，2 个跳过）
	if _, err := b.Writer().ExecContext(ctx, `UPDATE Sites SET IsEnabled=1 WHERE Id=?`, siteDisabled); err != nil {
		t.Fatal(err)
	}
	fwd.calls = nil
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/detection-tasks/"+createOut.Data.ID+"/execute", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("re-execute after re-enable failed: %d %s", rec.Code, rec.Body.String())
	}
	if len(fwd.calls) != 2 {
		t.Fatalf("expected 2 executed targets after re-enabling site, got %d", len(fwd.calls))
	}
}
