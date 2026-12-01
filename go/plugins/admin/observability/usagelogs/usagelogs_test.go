package usagelogs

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

func TestUsageLogsFallbackAndRetention(t *testing.T) {
	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "ul.db"), nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}

	pr := pricing.NewDefault(t.TempDir(), nil)
	pr.SetEmbeddedTemplate(pricing.DefaultTemplate)

	now := time.Now().UTC()
	oldTime := now.AddDate(0, 0, -20)

	// Seed sites, key, route rule, and usage logs.
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation)
		 VALUES('11111111-1111-1111-1111-111111111111','Primary Site','https://p.invalid','standard-root','k','openai',1,0,0,1,?,'default'),
		       ('22222222-2222-2222-2222-222222222222','Backup Site','https://b.invalid','standard-root','k','openai',1,0,0,1,?,'default')`,
		domain.FormatDbTime(now), domain.FormatDbTime(now)); err != nil {
		t.Fatalf("seed sites: %v", err)
	}
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO ProxyAccessKeys(Id, KeyName, PlainKey, AccessKeyHash, MaskedValue, IsEnabled, AllowedRouteNames)
		 VALUES('33333333-3333-3333-3333-333333333333','Dev Key','sk','HASH','sk***',1,'[]')`); err != nil {
		t.Fatalf("seed keys: %v", err)
	}

	reqID := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	oldReqID := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	for _, row := range []domain.ProxyUsageLog{
		{
			Id: "00000001-0000-0000-0000-000000000001", RequestId: reqID, AccessKeyId: "33333333-3333-3333-3333-333333333333",
			ProtocolType: "OpenAI", RequestModel: "gpt-4o", AttemptedModel: "gpt-4o", TargetSiteId: "11111111-1111-1111-1111-111111111111",
			Status: "fail", Source: "proxy", AttemptIndex: 1, IsFinalResult: false, FallbackTriggered: true, ErrorMessage: "upstream 502",
			TotalDurationMs: 120, RequestedAt: domain.NewDbTime(now.Add(-2 * time.Minute)),
		},
		{
			Id: "00000001-0000-0000-0000-000000000002", RequestId: reqID, AccessKeyId: "33333333-3333-3333-3333-333333333333",
			ProtocolType: "OpenAI", RequestModel: "gpt-4o", AttemptedModel: "gpt-4o", TargetSiteId: "22222222-2222-2222-2222-222222222222",
			Status: "success", Source: "proxy", RetryCount: 1, AttemptIndex: 2, IsFinalResult: true, FallbackTriggered: false,
			InputTokens: 1000, CachedTokens: 0, OutputTokens: 500, TotalTokens: 1500, TotalDurationMs: 340,
			RequestedAt: domain.NewDbTime(now.Add(-1 * time.Minute)),
		},
		{
			Id: "00000001-0000-0000-0000-000000000003", RequestId: oldReqID, AccessKeyId: "33333333-3333-3333-3333-333333333333",
			ProtocolType: "OpenAI", RequestModel: "gpt-4o", AttemptedModel: "gpt-4o", TargetSiteId: "11111111-1111-1111-1111-111111111111",
			Status: "success", Source: "proxy", AttemptIndex: 1, IsFinalResult: true, TotalTokens: 100, TotalDurationMs: 50,
			RequestedAt: domain.NewDbTime(oldTime),
		},
	} {
		if _, err := b.Writer().ExecContext(ctx,
			`INSERT INTO ProxyUsageLogs(Id, RequestId, AccessKeyId, ProtocolType, RequestModel, AttemptedModel, TargetSiteId, Status, Source, RetryCount, RateLimitRetries, AttemptIndex, IsFinalResult, FallbackTriggered, ErrorMessage, InputTokens, CachedTokens, OutputTokens, TotalTokens, IsStreaming, IsStreamInterrupted, FirstTokenLatencyMs, StreamDurationMs, TotalDurationMs, ReasoningEffort, RequestedAt)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			row.Id, row.RequestId, row.AccessKeyId, row.ProtocolType, row.RequestModel, row.AttemptedModel, row.TargetSiteId,
			row.Status, row.Source, row.RetryCount, row.RateLimitRetries, row.AttemptIndex, row.IsFinalResult, row.FallbackTriggered,
			row.ErrorMessage, row.InputTokens, row.CachedTokens, row.OutputTokens, row.TotalTokens, 0, 0, 0, 0, row.TotalDurationMs, "", row.RequestedAt,
		); err != nil {
			t.Fatalf("insert log: %v", err)
		}
	}

	pl := NewPlugin(Deps{Writer: b.Writer(), Reader: b.Reader(), Pricing: pr})
	r := chi.NewRouter()
	r.Route(AdminUsageLogsPrefix, pl.UsageLogs().Mount)
	r.Route(AdminRouteFallbackPrefix, pl.RouteFallback().Mount)

	// 1. Filters + List + Summary + Request Detail.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/usage-logs/list?rangeType=day", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("usage list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		TotalCount int           `json:"totalCount"`
		Items      []ListItemDTO `json:"items"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if listResp.TotalCount != 2 || len(listResp.Items) != 2 {
		t.Fatalf("expected 2 today items, got %+v", listResp)
	}

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/usage-logs/summary?rangeType=day", nil))
	var sumResp SummaryDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &sumResp)
	if sumResp.TotalRequests != 2 || sumResp.FailedRequests != 1 || sumResp.SuccessRate != 50 {
		t.Fatalf("unexpected summary: %+v", sumResp)
	}

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/usage-logs/request-detail/"+reqID, nil))
	var detailResp RequestDetailDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &detailResp)
	if rec.Code != http.StatusOK || len(detailResp.Attempts) != 2 || detailResp.Attempts[1].SiteName != "Backup Site" {
		t.Fatalf("unexpected request detail (%d): %+v", rec.Code, detailResp)
	}

	// 2. Fallback monitor list & summary.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/route-fallback/list", nil))
	var fbResp struct {
		TotalCount int                     `json:"totalCount"`
		Items      []RouteFallbackEventDTO `json:"items"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &fbResp)
	if fbResp.TotalCount != 1 || fbResp.Items[0].FromSiteName != "Primary Site" || fbResp.Items[0].ToSiteName != "Backup Site" {
		t.Fatalf("unexpected fallback list: %+v", fbResp)
	}

	// 3. Retention ShouldPrune + Prune deletes expired 20d row.
	if ShouldPrune(time.Date(2026, 5, 1, 2, 59, 0, 0, time.Local), "", 3) {
		t.Fatalf("ShouldPrune must be false before 03:00")
	}
	if !ShouldPrune(time.Date(2026, 5, 1, 3, 0, 0, 0, time.Local), "2026-04-30", 3) {
		t.Fatalf("ShouldPrune must be true at 03:00")
	}
	if ShouldPrune(time.Date(2026, 5, 1, 10, 0, 0, 0, time.Local), "2026-05-01", 3) {
		t.Fatalf("ShouldPrune must skip duplicate run on same local date")
	}
	if _, err := b.Writer().ExecContext(ctx, `UPDATE SystemRuntimeSettings SET UsageLogAutoCleanupEnabled=1, UsageLogRetentionDays=7 WHERE Id=1`); err != nil {
		t.Fatalf("enable retention: %v", err)
	}
	pruned, err := pl.Retention().Prune(ctx)
	if err != nil || pruned.UsageLogPrunedCount != 1 {
		t.Fatalf("expected 1 old log pruned, got %+v err=%v", pruned, err)
	}
}
