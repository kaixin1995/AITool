package health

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

func TestModelHealthDashboardAndMonitorLifecycle(t *testing.T) {
	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "mh.db"), nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}

	now := time.Now().UTC()
	nowStr := domain.FormatDbTime(now)
	siteID := "11111111-1111-1111-1111-111111111111"
	modelID := "22222222-2222-2222-2222-222222222222"
	_, _ = b.Writer().ExecContext(ctx,
		`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation)
		 VALUES(?,'Site A','https://a.invalid','standard-root','k','openai',1,0,0,1,?,'default')`, siteID, nowStr)
	_, _ = b.Writer().ExecContext(ctx,
		`INSERT INTO ModelLibraryItems(Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		 VALUES(?,'test','test','chat','','default',1,?)`, modelID, nowStr)
	_, _ = b.Writer().ExecContext(ctx,
		`INSERT INTO SiteModelMappings(Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
		 VALUES('33333333-3333-3333-3333-333333333333',?,?,'remote-test','success',0,1,'default')`, siteID, modelID)
	_, _ = b.Writer().ExecContext(ctx,
		`INSERT INTO ProxyUsageLogs(Id, RequestId, AccessKeyId, ProtocolType, RequestModel, AttemptedModel, TargetSiteId, Status, Source, RetryCount, RateLimitRetries, AttemptIndex, IsFinalResult, FallbackTriggered, ErrorMessage, InputTokens, CachedTokens, OutputTokens, TotalTokens, IsStreaming, IsStreamInterrupted, FirstTokenLatencyMs, StreamDurationMs, TotalDurationMs, ReasoningEffort, RequestedAt)
		 VALUES('l1','r1','k','OpenAI','test','remote-test',?,'success','proxy',0,0,1,1,0,'',10,0,5,15,0,0,12,0,30,'',?)`,
		siteID, nowStr)

	pl := NewPlugin(Deps{Writer: b.Writer(), Reader: b.Reader()})
	r := chi.NewRouter()
	r.Route(AdminRoutePrefix, pl.Service().Mount)

	// Add monitor.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/model-health/"+modelID+"/monitor", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("add monitor failed: %d %s", rec.Code, rec.Body.String())
	}

	// Get dashboard.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/model-health/?range=7d", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("get dashboard failed: %d %s", rec.Code, rec.Body.String())
	}
	var dash struct {
		Success bool `json:"success"`
		Data    struct {
			MonitoredModels []struct {
				DisplayName       string `json:"displayName"`
				HealthySiteCount  int    `json:"healthySiteCount"`
				TotalRequestCount int    `json:"totalRequestCount"`
			} `json:"monitoredModels"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &dash)
	if !dash.Success || len(dash.Data.MonitoredModels) != 1 || dash.Data.MonitoredModels[0].TotalRequestCount != 1 {
		t.Fatalf("unexpected health dashboard: %s", rec.Body.String())
	}

	// Remove monitor.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/admin/model-health/"+modelID+"/monitor", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("remove monitor failed: %d %s", rec.Code, rec.Body.String())
	}
}
