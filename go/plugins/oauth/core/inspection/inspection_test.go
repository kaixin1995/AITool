package inspection

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type fixedIntervals struct{ interval, catchup time.Duration }

func (f fixedIntervals) NextInterval() time.Duration     { return f.interval }
func (f fixedIntervals) NextCatchUpDelay() time.Duration { return f.catchup }

type memProvider struct {
	mu       sync.Mutex
	key      string
	accounts map[string]*AccountTarget
	queryFn  func(acc AccountTarget) QuotaSnapshot
	calls    []string
}

func (p *memProvider) ProviderKey() string { return p.key }

func (p *memProvider) GetAccounts(context.Context) ([]AccountTarget, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]AccountTarget, 0, len(p.accounts))
	for _, a := range p.accounts {
		out = append(out, *a)
	}
	return out, nil
}

func (p *memProvider) GetAccount(_ context.Context, id string) (*AccountTarget, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.accounts[id]
	if !ok {
		return nil, nil
	}
	cp := *a
	return &cp, nil
}

func (p *memProvider) FindByLinkedSiteIds(context.Context, []string) ([]AccountTarget, error) {
	return nil, nil
}

func (p *memProvider) ParseCachedQuota(rawJSON string, checkedAt *time.Time) *QuotaSnapshot {
	if rawJSON == "pct98" && checkedAt != nil {
		pct := 98.0
		r := checkedAt.Add(2 * time.Hour)
		return &QuotaSnapshot{Success: true, CheckedAt: *checkedAt, Windows: []QuotaWindow{{ID: "five_hour", Label: "5h", UsedPercent: &pct, ResetAtUtc: &r}}}
	}
	return nil
}

func (p *memProvider) Query(_ context.Context, acc AccountTarget, _ bool) (QuotaSnapshot, error) {
	p.mu.Lock()
	p.calls = append(p.calls, acc.AccountID)
	p.mu.Unlock()
	return p.queryFn(acc), nil
}

func (p *memProvider) SelectDisablePercent(s QuotaSnapshot) *float64 {
	var best *float64
	for _, w := range s.Windows {
		if w.UsedPercent != nil && (best == nil || *w.UsedPercent > *best) {
			v := *w.UsedPercent
			best = &v
		}
	}
	return best
}

func (p *memProvider) SetEnabled(_ context.Context, acc AccountTarget, enabled bool, _ string) error {
	p.mu.Lock()
	if cur, ok := p.accounts[acc.AccountID]; ok {
		cur.IsEnabled = enabled
	}
	p.mu.Unlock()
	return nil
}

type fakeRoutePolicy struct {
	mu        sync.Mutex
	recovered int
}

func (f *fakeRoutePolicy) CaptureQuotaRestToken(string) (int64, bool) { return 7, true }
func (f *fakeRoutePolicy) TryRunQuotaRecovery(_ string, _ int64, fn func() error) bool {
	return fn() == nil
}
func (f *fakeRoutePolicy) OnAccountQuotaRecovered(string, int64) {
	f.mu.Lock()
	f.recovered++
	f.mu.Unlock()
}

func TestCachePolicyAndScheduleStoreLeaseAndHysteresis(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	pct := 50.0
	future := now.Add(3 * time.Hour)
	snap := &QuotaSnapshot{
		Success: true,
		Windows: []QuotaWindow{{ID: "w1", Label: "W1", UsedPercent: &pct, ResetAtUtc: &future}},
	}
	lastRef := now.Add(-1 * time.Hour)
	ok, _ := TryReuseQuota(snap, &lastRef, false, 6, now)
	if !ok {
		t.Fatal("expected cache hit when idle and fresh")
	}
	if okRecent, _ := TryReuseQuota(snap, &lastRef, true, 6, now); okRecent {
		t.Fatal("expected cache miss when recent usage recorded")
	}

	b, err := sqlite.Open(filepath.Join(t.TempDir(), "insp.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}

	clk := now
	store := NewRecheckScheduleStore(b.Writer(), b.Reader(), fixedIntervals{interval: 50 * time.Minute, catchup: 10 * time.Second})
	store.Now = func() time.Time { return clk }

	ctx := context.Background()
	accID := "11111111-1111-4111-8111-111111111111"
	if err := store.EnsureScheduled(ctx, "codex", accID, &now); err != nil {
		t.Fatal(err)
	}
	lease, err := store.TryAcquire(ctx, "codex", accID, true)
	if err != nil || lease == nil {
		t.Fatalf("expected lease, got %v err=%v", lease, err)
	}
	if valid, _ := store.ValidateLease(ctx, "codex", accID, lease.Token); !valid {
		t.Fatal("expected valid lease")
	}
	if err := store.Complete(ctx, lease, false); err != nil {
		t.Fatal(err)
	}

	// Test InspectionService: cached high usage forces fresh re-read -> disables at 96% -> does not recover at 90% (8% hysteresis requires <87) -> recovers at 80% + releases route rest!
	checked := clk.Add(-10 * time.Minute)
	prov := &memProvider{
		key: "codex",
		accounts: map[string]*AccountTarget{
			accID: {
				ProviderKey:        "codex",
				AccountID:          accID,
				DisplayName:        "Codex-1",
				LinkedSiteID:       "22222222-2222-4222-8222-222222222222",
				IsEnabled:          true,
				LastQuotaRawJson:   "pct98",
				LastQuotaCheckedAt: &checked,
			},
		},
	}
	currentPct := 96.0
	prov.queryFn = func(AccountTarget) QuotaSnapshot {
		r := clk.Add(time.Hour)
		p := currentPct
		return QuotaSnapshot{Success: true, CheckedAt: clk, Windows: []QuotaWindow{{ID: "five_hour", Label: "5h", UsedPercent: &p, ResetAtUtc: &r}}}
	}
	rp := &fakeRoutePolicy{}
	svc := NewService([]QuotaProvider{prov}, store, NewSiteUsageTracker(), rp, func(context.Context) (InspectionSettings, error) {
		return InspectionSettings{
			OAuthFeaturesEnabled: true, OAuthInspectionEnabled: true,
			OAuthInspectionIntervalSeconds: 60, OAuthQuotaMaxCacheHours: 6,
			OAuthAutoDisableThresholdPercent: 95, OAuthInspectionCacheEnabled: true,
		}, nil
	}, nil)
	svc.Now = func() time.Time { return clk }

	// Step 1: Cached hit at 98 >= 95 triggers fresh verify -> 96 >= 95 disables!
	res1, err := svc.RunManual(ctx, false)
	if err != nil || res1.DisableCount != 1 {
		t.Fatalf("expected 1 disable on fresh verify, got %+v err=%v", res1, err)
	}
	// Advance past catchup (10s)
	clk = clk.Add(15 * time.Second)
	// Step 2: 90% is below 95% disable threshold, but NOT below 95-8=87% hysteresis -> keep disabled!
	currentPct = 90.0
	if err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if a, _ := prov.GetAccount(ctx, accID); a.IsEnabled {
		t.Fatal("hysteresis must keep account disabled at 90% (threshold=95, reenable<87)")
	}
	// Advance past interval + catchup and drop to 80% -> recovers & releases route rest!
	clk = clk.Add(55 * time.Minute)
	currentPct = 80.0
	if err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if a, _ := prov.GetAccount(ctx, accID); !a.IsEnabled {
		t.Fatal("expected account re-enabled at 80%")
	}
	if rp.recovered == 0 {
		t.Fatal("expected RoutePolicy OnAccountQuotaRecovered called")
	}
}

func TestGoogleManuallyDisabledDesktopAccountRefreshesOnUsageAndStaysDisabled(t *testing.T) {
	ctx := context.Background()
	clk := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	expired := clk.Add(-10 * time.Minute)
	lastChecked := clk.Add(-20 * time.Minute)
	reset := clk.Add(4 * time.Hour)
	accID := "google-desktop-1"
	siteID := "site-google-desktop-1"

	queryCount := 0
	pct25 := 25.0
	prov := &memProvider{
		key: "google",
		accounts: map[string]*AccountTarget{
			accID: {
				ProviderKey:        "google",
				AccountID:          accID,
				DisplayName:        "GeminiPro3",
				LinkedSiteID:       siteID,
				IsEnabled:          false,
				ManuallyDisabled:   true,
				TokenExpiresAt:     &expired,
				LastQuotaCheckedAt: &lastChecked,
				LastQuotaRawJson:   `pct98`,
			},
		},
		queryFn: func(AccountTarget) QuotaSnapshot {
			queryCount++
			return QuotaSnapshot{
				Success: true, CheckedAt: clk,
				Windows: []QuotaWindow{{ID: "gemini-5h", Label: "Gemini 5H", UsedPercent: &pct25, ResetAtUtc: &reset}},
			}
		},
	}

	tracker := NewSiteUsageTracker()
	svc := NewService([]QuotaProvider{prov}, nil, tracker, nil, func(context.Context) (InspectionSettings, error) {
		return InspectionSettings{
			OAuthFeaturesEnabled: true, OAuthInspectionEnabled: true,
			OAuthInspectionIntervalSeconds: 60, OAuthQuotaMaxCacheHours: 1,
			OAuthAutoDisableThresholdPercent: 99, OAuthInspectionCacheEnabled: true,
		}, nil
	}, nil)
	svc.Now = func() time.Time { return clk }

	// 1. 闲置且 token 已过期：无新调用时跳过，不额外唤醒上游查询
	resIdle, err := svc.RunManual(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if queryCount != 0 || len(resIdle.Accounts) != 1 || !strings.Contains(resIdle.Accounts[0].Reason, "access_token 已过期") {
		t.Fatalf("idle expired desktop Google account should be skipped, got queryCount=%d res=%+v", queryCount, resIdle)
	}

	// 2. 收到桌面端用量上报触发 SiteUsageHook：即使 token 已过期也放行给 Query 按需刷新，且绝不重新启用账号
	tracker.Record(siteID, clk.Add(-1*time.Minute))
	resActive, err := svc.RunManual(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if queryCount != 1 || resActive.RealRefreshCount != 1 || resActive.EnableCount != 0 {
		t.Fatalf("active desktop Google account should refresh on usage and stay disabled: queryCount=%d res=%+v", queryCount, resActive)
	}
	if a, _ := prov.GetAccount(ctx, accID); a.IsEnabled || !a.ManuallyDisabled {
		t.Fatalf("ManuallyDisabled desktop Google account must remain disabled: %+v", a)
	}
}
