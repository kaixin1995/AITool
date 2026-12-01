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
