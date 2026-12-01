package detection

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
