package analytics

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
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestAnalyticsPercentilesClassifierAndDashboard(t *testing.T) {
	p := CalculatePercentiles([]float64{-1, 100, 200, 300, 400, 500})
	if p.SampleCount != 5 || p.P50 != 300 || p.P95 != 500 || p.P99 != 500 {
		t.Fatalf("unexpected percentiles: %+v", p)
	}
	c429 := 429
	if got := ClassifyError("fail", &c429, "too many requests", false); got != "rate-limit" {
		t.Fatalf("expected rate-limit, got %q", got)
	}
	if got := ClassifyError("success", nil, "", false); got != "" {
		t.Fatalf("success error category must be empty, got %q", got)
	}

	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "an.db"), nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}

	now := time.Now().UTC()
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation)
		 VALUES('s1','Site One','https://s1.invalid','standard-root','k','openai',1,0,0,1,?,'default'),
		       ('s2','Site Two','https://s2.invalid','standard-root','k','openai',1,0,0,1,?,'default')`,
		domain.FormatDbTime(now), domain.FormatDbTime(now)); err != nil {
		t.Fatalf("seed sites: %v", err)
	}
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO ProxyAccessKeys(Id, KeyName, PlainKey, AccessKeyHash, MaskedValue, IsEnabled, AllowedRouteNames)
		 VALUES('k1','Key One','sk','HASH','sk***',1,'[]')`); err != nil {
		t.Fatalf("seed keys: %v", err)
	}
	c502 := 502
	for _, row := range []domain.ProxyUsageLog{
		{
			Id: "l1", RequestId: "r1", AccessKeyId: "k1", ProtocolType: "OpenAI",
			RequestModel: "gpt-4o", AttemptedModel: "gpt-4o", TargetSiteId: "s1", Status: "fail",
			Source: "proxy", AttemptIndex: 1, IsFinalResult: false, FallbackTriggered: true, HttpStatusCode: &c502,
			TotalDurationMs: 100, FirstTokenLatencyMs: 50, RequestedAt: domain.NewDbTime(now.Add(-5 * time.Minute)),
		},
		{
			Id: "l2", RequestId: "r1", AccessKeyId: "k1", ProtocolType: "OpenAI",
			RequestModel: "gpt-4o", AttemptedModel: "gpt-4o", TargetSiteId: "s2", Status: "success",
			Source: "proxy", RetryCount: 1, AttemptIndex: 2, IsFinalResult: true,
			InputTokens: 200, CachedTokens: 100, OutputTokens: 50, TotalTokens: 350,
			TotalDurationMs: 300, FirstTokenLatencyMs: 80, RequestedAt: domain.NewDbTime(now.Add(-4 * time.Minute)),
		},
	} {
		if _, err := b.Writer().ExecContext(ctx,
			`INSERT INTO ProxyUsageLogs(Id, RequestId, AccessKeyId, ProtocolType, RequestModel, AttemptedModel, TargetSiteId, Status, Source, RetryCount, RateLimitRetries, AttemptIndex, IsFinalResult, FallbackTriggered, ErrorMessage, HttpStatusCode, InputTokens, CachedTokens, OutputTokens, TotalTokens, IsStreaming, IsStreamInterrupted, FirstTokenLatencyMs, StreamDurationMs, TotalDurationMs, ReasoningEffort, RequestedAt)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			row.Id, row.RequestId, row.AccessKeyId, row.ProtocolType, row.RequestModel, row.AttemptedModel, row.TargetSiteId,
			row.Status, row.Source, row.RetryCount, 0, row.AttemptIndex, row.IsFinalResult, row.FallbackTriggered,
			"", row.HttpStatusCode, row.InputTokens, row.CachedTokens, row.OutputTokens, row.TotalTokens, 0, 0, row.FirstTokenLatencyMs, 0, row.TotalDurationMs, "", row.RequestedAt,
		); err != nil {
			t.Fatalf("insert log: %v", err)
		}
	}

	pr := pricing.NewDefault(t.TempDir(), nil)
	pr.SetEmbeddedTemplate(pricing.DefaultTemplate)
	pl := NewPlugin(Deps{Reader: b.Reader(), Pricing: pr, WaitBudget: 5 * time.Second})
	defer pl.Stop(ctx)

	r := chi.NewRouter()
	r.Route(AdminRoutePrefix, pl.Service().Mount)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/analytics/options", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("options status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/analytics/dashboard?rangeType=day", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("dashboard status=%d body=%s", rec.Code, rec.Body.String())
	}
	var dash struct {
		Summary struct {
			TotalRequests        int   `json:"totalRequests"`
			TotalInputTokens     int64 `json:"totalInputTokens"`
			FallbackRequestCount int   `json:"fallbackRequestCount"`
		} `json:"summary"`
		FallbackChainDistribution []map[string]any `json:"fallbackChainDistribution"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dash); err != nil {
		t.Fatalf("decode dashboard: %v", err)
	}
	if dash.Summary.TotalRequests != 1 || dash.Summary.TotalInputTokens != 300 || dash.Summary.FallbackRequestCount != 1 {
		t.Fatalf("unexpected analytics summary: %+v body=%s", dash.Summary, rec.Body.String())
	}
	if len(dash.FallbackChainDistribution) != 1 {
		t.Fatalf("expected 1 fallback chain item, got %+v", dash.FallbackChainDistribution)
	}
}
