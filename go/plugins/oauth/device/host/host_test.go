package host

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/device/vendors"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type spyCache struct {
	routeTargets, modelMeta int
}

func (c *spyCache) InvalidateRouteTargets()  { c.routeTargets++ }
func (c *spyCache) InvalidateModelMetadata() { c.modelMeta++ }

func setupHostTestDB(t *testing.T) (*sqlite.Backend, *spyCache, *Plugin) {
	t.Helper()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "host.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, _ = b.Writer().Exec(`INSERT OR IGNORE INTO SystemRuntimeSettings(
		Id, ProxyRequestTimeoutSeconds, ProxyStreamIdleTimeoutSeconds, ProxyRetryCount, RateLimitRetryCount,
		DetectionRequestTimeoutSeconds, DetectionRetryCount, DetectionConcurrency,
		CircuitBreakerFailureThreshold, CircuitBreakerRecoveryMinutes,
		UsageLogRetentionDays, UsageLogAutoCleanupEnabled,
		DeveloperFeaturesEnabled, DeveloperTraceEnabled, DeveloperFailureDumpEnabled, DeveloperSimulatorEnabled,
		DeveloperProtocolDiagnosticsEnabled, DeveloperSqlMigrationsEnabled, DeveloperProxyProfilesEnabled,
		ConcurrencyMode, ConcurrencyQueueTimeoutSeconds, RouteQuotaOrderingEnabled, SessionAffinityEnabled,
		TieredRouteCooldownEnabled, StrictClientErrorFallbackEnabled, StreamHeadBufferEnabled,
		LastUsageLogPrunedCount, CodexFeaturesEnabled, CodexInspectionEnabled, CodexInspectionIntervalSeconds,
		CodexQuotaMaxCacheHours, CodexAutoDisableThresholdPercent, CodexInspectionCacheEnabled
	) VALUES (1, 120, 60, 2, 1, 30, 1, 5, 5, 2, 30, 0, 1, 0, 0, 0, 0, 0, 0, 0, 30, 0, 1, 1, 1, 1, 0, 1, 1, 60, 12, 95, 1)`)
	_, _ = b.Writer().Exec(`UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1`)

	cache := &spyCache{}
	sw := oauthcore.NewStateWriter(b.Writer(), b.Reader())
	inv := &oauthcore.InvalidationService{Writer: b.Writer(), InvalidateCache: cache.InvalidateRouteTargets}
	p := NewPlugin(PluginDeps{
		Writer:      b.Writer(),
		Reader:      b.Reader(),
		StateWriter: sw,
		Invalidator: inv,
		Cache:       cache,
	})
	return b, cache, p
}

func TestProvisionDeduplicationAndDisplayNameRules(t *testing.T) {
	b, cache, p := setupHostTestDB(t)
	ctx := context.Background()
	v := p.Registry().Find("minimax-cn")
	if v == nil {
		t.Fatal("missing minimax-cn vendor")
	}

	exp := time.Now().UTC().Add(2 * time.Hour)
	email := "user@minimax.cn"
	uid := "uid-1"
	rt1 := "rt-1"
	extra1 := `{"realUserId":"uid-1"}`
	acc1, err := p.Provisioner().Provision(ctx, v, strPtrLocal("Initial"), &email, &uid,
		vendors.TokenSet{AccessToken: "at-1", RefreshToken: &rt1, ExpiresAt: &exp}, &extra1, false, nil, nil)
	if err != nil {
		t.Fatalf("provision 1: %v", err)
	}
	if acc1.LinkedSiteId == "" || acc1.LinkedSiteId == emptyGUID {
		t.Fatalf("expected hidden site, got %s", acc1.LinkedSiteId)
	}

	// 非自定义名在重登时跟随上游昵称刷新
	rt2 := "rt-2"
	acc2, err := p.Provisioner().Provision(ctx, v, strPtrLocal("UpstreamNew"), &email, &uid,
		vendors.TokenSet{AccessToken: "at-2", RefreshToken: &rt2, ExpiresAt: &exp}, &extra1, false, nil, nil)
	if err != nil {
		t.Fatalf("provision 2: %v", err)
	}
	if acc2.Id != acc1.Id || acc2.DisplayName != "UpstreamNew" {
		t.Fatalf("expected updated deduped account, got id=%s name=%s", acc2.Id, acc2.DisplayName)
	}

	// 用户改名为自定义后，再次非用户命名重登不覆盖展示名
	if err := p.Provisioner().Update(ctx, acc1.Id, strPtrLocal("MyCustom"), nil); err != nil {
		t.Fatal(err)
	}
	acc3, err := p.Provisioner().Provision(ctx, v, strPtrLocal("UpstreamOverride"), &email, &uid,
		vendors.TokenSet{AccessToken: "at-3", RefreshToken: nil, ExpiresAt: &exp}, nil, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if acc3.DisplayName != "MyCustom" || !acc3.IsDisplayNameCustom {
		t.Fatalf("custom name must stay protected: %s custom=%v", acc3.DisplayName, acc3.IsDisplayNameCustom)
	}
	var siteKey string
	if err := b.Reader().QueryRow(`SELECT ApiKey FROM Sites WHERE Id=?`, acc1.LinkedSiteId).Scan(&siteKey); err != nil || siteKey != "at-3" {
		t.Fatalf("expected linked site apiKey=at-3, got %q err=%v", siteKey, err)
	}
	if cache.routeTargets == 0 {
		t.Fatal("expected routeTargets invalidations")
	}

	// Toggle & Delete cascade
	if err := p.Provisioner().Toggle(ctx, acc1.Id, false); err != nil {
		t.Fatal(err)
	}
	var siteEn int
	_ = b.Reader().QueryRow(`SELECT IsEnabled FROM Sites WHERE Id=?`, acc1.LinkedSiteId).Scan(&siteEn)
	if siteEn != 0 {
		t.Fatalf("expected site disabled on account toggle off, got %d", siteEn)
	}
	del, err := p.Provisioner().Delete(ctx, acc1.Id)
	if err != nil || !del {
		t.Fatalf("delete failed: del=%v err=%v", del, err)
	}
	var cnt int
	_ = b.Reader().QueryRow(`SELECT COUNT(*) FROM Sites WHERE Id=?`, acc1.LinkedSiteId).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("expected linked site cascade deleted, count=%d", cnt)
	}
}

func TestSyncModelsAndBatchApplyAndFeatureToggle(t *testing.T) {
	b, _, p := setupHostTestDB(t)
	ctx := context.Background()
	v := p.Registry().Find("claude")
	exp := time.Now().UTC().Add(2 * time.Hour)
	acc1, err := p.Provisioner().Provision(ctx, v, strPtrLocal("Claude-1"), strPtrLocal("c1@a.com"), strPtrLocal("u1"),
		vendors.TokenSet{AccessToken: "at-c1", RefreshToken: strPtrLocal("rt-c1"), ExpiresAt: &exp}, nil, true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	acc2, err := p.Provisioner().Provision(ctx, v, strPtrLocal("Claude-2"), strPtrLocal("c2@a.com"), strPtrLocal("u2"),
		vendors.TokenSet{AccessToken: "at-c2", RefreshToken: strPtrLocal("rt-c2"), ExpiresAt: &exp}, nil, true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	router.Route(AdminRoutePrefix, p.Admin().Mount)

	// Batch apply: applies only to acc1, skips acc2 with explicit reason
	reqBody, _ := json.Marshal(map[string]any{
		"sourceAccountId": acc1.Id,
		"models": []map[string]any{
			{"remoteModelName": "claude-sonnet-4-5", "displayName": "claude-sonnet-4-5", "selected": true},
		},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, AdminRoutePrefix+"/accounts/batch-apply-models", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"succeeded":1`) || !strings.Contains(rec.Body.String(), `"failed":1`) {
		t.Fatalf("unexpected batch apply response (%d): %s", rec.Code, rec.Body.String())
	}

	// Verify Claude mapping sets ClientEmulation = ClaudeCodeDesktop
	var emu string
	if err := b.Reader().QueryRow(`SELECT ClientEmulation FROM SiteModelMappings WHERE SiteId=? AND RemoteModelName='claude-sonnet-4-5'`, acc1.LinkedSiteId).Scan(&emu); err != nil || emu != domain.EmulationClaudeCodeDesktop {
		t.Fatalf("expected ClaudeCodeDesktop emulation, got %q err=%v", emu, err)
	}

	// Feature toggle off -> disables all + sets DisabledByFeatureToggle=1; on -> restores both
	if err := p.ApplyFeatureToggle(ctx, false); err != nil {
		t.Fatal(err)
	}
	var en1, en2 int
	_ = b.Reader().QueryRow(`SELECT IsEnabled FROM DeviceOAuthAccounts WHERE Id=?`, acc1.Id).Scan(&en1)
	_ = b.Reader().QueryRow(`SELECT IsEnabled FROM DeviceOAuthAccounts WHERE Id=?`, acc2.Id).Scan(&en2)
	if en1 != 0 || en2 != 0 {
		t.Fatalf("expected accounts disabled by toggle: %d, %d", en1, en2)
	}
	if err := p.ApplyFeatureToggle(ctx, true); err != nil {
		t.Fatal(err)
	}
	_ = b.Reader().QueryRow(`SELECT IsEnabled FROM DeviceOAuthAccounts WHERE Id=?`, acc1.Id).Scan(&en1)
	_ = b.Reader().QueryRow(`SELECT IsEnabled FROM DeviceOAuthAccounts WHERE Id=?`, acc2.Id).Scan(&en2)
	if en1 != 1 || en2 != 1 {
		t.Fatalf("expected accounts restored by toggle: %d, %d", en1, en2)
	}

	// Check vendors endpoint & SelectDisablePercent WorkBuddy rule
	recV := httptest.NewRecorder()
	router.ServeHTTP(recV, httptest.NewRequest(http.MethodGet, AdminRoutePrefix+"/vendors", nil))
	if recV.Code != 200 || !strings.Contains(recV.Body.String(), `"vendorKey":"workbuddy-cn"`) {
		t.Fatalf("unexpected vendors response (%d): %s", recV.Code, recV.Body.String())
	}
	pct50 := 50.0
	pct99 := 99.0
	disablePct := p.Quota().SelectDisablePercent(QuotaSnapshot{
		Windows: []vendors.Window{
			{ID: "wb_credits", UsedPercent: &pct99},
			{ID: "wb_extra", UsedPercent: &pct99},
			{ID: "wb_total", UsedPercent: &pct99},
			{ID: "other_limit", UsedPercent: &pct50},
		},
	})
	if disablePct == nil || *disablePct != 50.0 {
		t.Fatalf("expected wb_* excluded leaving 50, got %v", disablePct)
	}
}

func strPtrLocal(s string) *string { return &s }

var _ = sql.ErrNoRows
