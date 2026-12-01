package proxywiring

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/metadata"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/core/inspection"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/codex"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/google"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/kimi"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/xai"
	devicehost "github.com/kaixin1995/AITool/go/plugins/oauth/device/host"
	"github.com/kaixin1995/AITool/go/plugins/oauth/device/vendors"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func openWiringTestDB(t *testing.T) *sqlite.Backend {
	t.Helper()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"), nil)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatalf("init db: %v", err)
	}
	return b
}

func TestBuildQuotaProvidersAndSelectionRules(t *testing.T) {
	ctx := context.Background()
	b := openWiringTestDB(t)
	cache := metadata.NewCache(b.Reader(), nil)
	sched := inspection.NewRecheckScheduleStore(b.Writer(), b.Reader(), nil)
	sw := oauthcore.NewStateWriter(b.Writer(), b.Reader())
	sw.Lease = sched

	now := time.Now().UTC().Format("2006-01-02 15:04:05.0000000")
	seedSite := func(id string) {
		if _, err := b.Writer().ExecContext(ctx,
			`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ManagedSource, ClientEmulation)
			 VALUES(?,?,?,?,?,?,1,0,0,1,?,'test','default')`,
			id, "site-"+id, "https://example.invalid", "auto", "k", "openai", now,
		); err != nil {
			t.Fatalf("insert site %s: %v", id, err)
		}
	}
	seedSite("s-codex")
	seedSite("s-google")
	seedSite("s-kimi")
	seedSite("s-xai")
	seedSite("s-dev")

	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO CodexAccounts(Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, CreatedAt)
		 VALUES('a-codex','Codex 1',0,'s-codex',1,0,0,0,0,?)`, now); err != nil {
		t.Fatalf("seed codex: %v", err)
	}
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO GoogleAccounts(Id, DisplayName, AccountKind, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, DisabledByUpstream, IsQuotaCooling, CreatedAt)
		 VALUES('a-google','Google 1','antigravity','s-google',1,0,0,0,0,0,?)`, now); err != nil {
		t.Fatalf("seed google: %v", err)
	}
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO KimiAccounts(Id, DisplayName, LinkedSiteId, IsEnabled, RequiresReauth, ManuallyDisabled, DisabledByFeatureToggle, IsDeleted, CreatedAt, UpdatedAt)
		 VALUES('a-kimi','Kimi 1','s-kimi',1,0,0,0,0,?,?)`, now, now); err != nil {
		t.Fatalf("seed kimi: %v", err)
	}
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO XaiAccounts(Id, DisplayName, LinkedSiteId, IsEnabled, RequiresReauth, ManuallyDisabled, DisabledByFeatureToggle, IsDeleted, CreatedAt, UpdatedAt)
		 VALUES('a-xai','xAI 1','s-xai',1,0,0,0,0,?,?)`, now, now); err != nil {
		t.Fatalf("seed xai: %v", err)
	}
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO DeviceOAuthAccounts(Id, VendorKey, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, ManuallyDisabled, DisabledByFeatureToggle, RequiresReauth, IsDeleted, CreatedAt, UpdatedAt)
		 VALUES('a-dev','workbuddy','WB 1',0,'s-dev',1,0,0,0,0,?,?)`, now, now); err != nil {
		t.Fatalf("seed dev: %v", err)
	}

	codexQ := codex.NewQuotaService(b.Writer(), b.Reader(), &codex.ClientVersionResolver{}, nil, nil, sw, nil)
	googleQ := google.NewQuotaService(b.Writer(), b.Reader(), nil, nil, sw, nil)
	kimiQ := kimi.NewQuotaService(b.Writer(), b.Reader(), nil, nil, sw, nil)
	xaiQ := xai.NewQuotaService(b.Writer(), b.Reader(), nil)
	reg := vendors.NewRegistry(vendors.Deps{})
	devQ := devicehost.NewQuotaService(b.Writer(), b.Reader(), reg, nil, nil, sw, nil, nil, nil)

	provs := BuildQuotaProviders(b.Reader(), sw, cache, codexQ, googleQ, kimiQ, xaiQ, devQ)
	if len(provs) != 5 {
		t.Fatalf("expected 5 providers, got %d", len(provs))
	}

	byKey := map[string]inspection.QuotaProvider{}
	for _, p := range provs {
		byKey[p.ProviderKey()] = p
		accs, err := p.GetAccounts(ctx)
		if err != nil || len(accs) != 1 {
			t.Fatalf("%s GetAccounts got %+v err=%v", p.ProviderKey(), accs, err)
		}
		found, err := p.GetAccount(ctx, accs[0].AccountID)
		if err != nil || found == nil || found.LinkedSiteID == "" {
			t.Fatalf("%s GetAccount got %+v err=%v", p.ProviderKey(), found, err)
		}
		bySite, err := p.FindByLinkedSiteIds(ctx, []string{found.LinkedSiteID})
		if err != nil || len(bySite) != 1 {
			t.Fatalf("%s FindByLinkedSiteIds got %+v err=%v", p.ProviderKey(), bySite, err)
		}
	}

	// Google SelectDisablePercent excludes non-Gemini buckets (claude/gpt).
	f95, f40 := 95.0, 40.0
	gSnap := inspection.QuotaSnapshot{Windows: []inspection.QuotaWindow{
		{ID: "claude", UsedPercent: &f95},
		{ID: google.GeminiFiveHourBucketId, UsedPercent: &f40},
	}}
	if got := byKey["google"].SelectDisablePercent(gSnap); got == nil || *got != 40 {
		t.Fatalf("google disable percent want 40, got %v", got)
	}

	// Device OAuth SelectDisablePercent excludes WorkBuddy aggregate credit display buckets.
	wbSnap := inspection.QuotaSnapshot{Windows: []inspection.QuotaWindow{
		{ID: "wb_credits", UsedPercent: &f95},
		{ID: "wb_total", UsedPercent: &f95},
		{ID: "wb_weekly", UsedPercent: &f40},
	}}
	if got := byKey["device-oauth"].SelectDisablePercent(wbSnap); got == nil || *got != 40 {
		t.Fatalf("device-oauth disable percent want 40, got %v", got)
	}

	// SetEnabled via quota-threshold updates DB + linked site and persists schedule via Lease.
	codexAcc, _ := byKey["codex"].GetAccount(ctx, "a-codex")
	if err := byKey["codex"].SetEnabled(ctx, *codexAcc, false, "quota-threshold"); err != nil {
		t.Fatalf("codex SetEnabled disable: %v", err)
	}
	var schedCnt int
	if err := b.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM QuotaRecheckSchedules WHERE ProviderKey='codex' AND AccountId='a-codex'`,
	).Scan(&schedCnt); err != nil || schedCnt != 1 {
		t.Fatalf("expected recheck schedule inserted, cnt=%d err=%v", schedCnt, err)
	}

	// Invalid lease token must fail cleanly rather than silent no-op when leaseToken != "".
	codexAcc.QuotaRecheckLeaseToken = "stale-lease-token"
	if err := byKey["codex"].SetEnabled(ctx, *codexAcc, true, "quota-recovered"); err == nil {
		t.Fatalf("expected stale lease token rejection")
	}
}

func TestRoutePolicyAdapterAndSettingsHelpers(t *testing.T) {
	ctx := context.Background()
	b := openWiringTestDB(t)

	if _, err := b.Writer().ExecContext(ctx,
		`UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1, CodexInspectionEnabled=1, CodexInspectionIntervalSeconds=300, CodexQuotaMaxCacheHours=6, CodexAutoDisableThresholdPercent=95, CodexInspectionCacheEnabled=1 WHERE Id=1`); err != nil {
		t.Fatalf("update settings: %v", err)
	}
	on, err := LoadOAuthFeaturesEnabled(ctx, b.Reader())
	if err != nil || !on {
		t.Fatalf("LoadOAuthFeaturesEnabled got (%v, %v)", on, err)
	}
	cfg, err := LoadInspectionSettings(ctx, b.Reader())
	if err != nil || !cfg.OAuthFeaturesEnabled || !cfg.OAuthInspectionEnabled || cfg.OAuthAutoDisableThresholdPercent != 95 {
		t.Fatalf("LoadInspectionSettings got %+v err=%v", cfg, err)
	}

	circuits := coreproxy.NewCircuitStore(time.Minute, 5)
	policy := coreproxy.NewCandidatePolicy(b.Reader(), circuits, coreproxy.NewSessionAffinity())
	adapt := &RoutePolicyAdapter{Policy: policy}

	var k [16]byte
	k[0] = 7
	circuits.Rest(k, time.Now().Add(10*time.Minute), "exhausted", nil, coreproxy.RestQuota, "site-9")
	ver, ok := adapt.CaptureQuotaRestToken("site-9")
	if !ok {
		t.Fatalf("CaptureQuotaRestToken returned ok=false")
	}
	if !adapt.TryRunQuotaRecovery("site-9", ver, func() error { return nil }) {
		t.Fatalf("TryRunQuotaRecovery should run cleanly")
	}
	adapt.OnAccountQuotaRecovered("site-9", ver)
	if circuits.IsBlocked(k) {
		t.Fatalf("expected OnAccountQuotaRecovered to release site-9 quota rest")
	}

	devPlugin := devicehost.NewPlugin(devicehost.PluginDeps{
		Writer: b.Writer(),
		Reader: b.Reader(),
	})
	vList := DeviceVendorsForPools(devPlugin)()
	if len(vList) != 12 {
		t.Fatalf("expected 12 device vendors for pools, got %d", len(vList))
	}
}
