package google

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/decimal"
	"github.com/kaixin1995/AITool/go/internal/domain"
)

type testGooglePricing struct{}

func (testGooglePricing) CostUsdOrNull(model string, _ time.Time, in, cached, out int64) *decimal.Decimal {
	if model != "gemini-4-neon-high" {
		return nil
	}
	must := func(d decimal.Decimal, err error) decimal.Decimal {
		if err != nil {
			panic(err)
		}
		return d
	}
	a := must(decimal.Mul(decimal.FromInt64(cached), decimal.MustParse("0.1")))
	b := must(decimal.Mul(decimal.FromInt64(out), decimal.MustParse("2")))
	v := must(decimal.Add(must(decimal.Add(decimal.FromInt64(in), a)), b))
	return &v
}

func seedGoogleUsage(t *testing.T, f *gFixture, siteID, model string, at time.Time, in, cached, out, total int64, status string) {
	t.Helper()
	_, err := f.writer.Exec(`INSERT INTO ProxyUsageLogs
		(Id, RequestId, AccessKeyId, ProtocolType, RequestModel, AttemptedModel, TargetSiteId, Status, Source, RetryCount, RateLimitRetries,
		 AttemptIndex, IsFinalResult, FallbackTriggered, ErrorMessage, InputTokens, CachedTokens, OutputTokens, TotalTokens, IsStreaming,
		 IsStreamInterrupted, FirstTokenLatencyMs, StreamDurationMs, TotalDurationMs, ReasoningEffort, RequestedAt)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,1,1,0,'',?,?,?,?,0,0,0,0,0,'',?)`,
		newGUIDD(), newGUIDD(), newGUIDD(), "Gemini", model, model, siteID, status, domain.SourceAntigravity, 0, 0,
		in, cached, out, total, domain.FormatDbTime(at))
	if err != nil {
		t.Fatalf("seed google usage: %v", err)
	}
}

func googleWindowInfo(id, label string, used float64, reset time.Time, duration float64) *QuotaInfo {
	d := duration
	return &QuotaInfo{
		Success: true,
		Windows: []QuotaWindow{{
			ID: id, Label: label, UsedPercent: used, ResetAtUtc: &reset, LimitWindowSeconds: &d,
		}},
	}
}

func TestModelAliasResolver(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{
		AccountKind: KindAntigravity, Email: strp("resolver@example.com"),
		AccessToken: "at", RefreshToken: strp("rt"), TokenExpiresAt: f.clock.Add(time.Hour),
	}, ProvisionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rawQuota := `{
		"models": {
			"gemini-4-neon-high": {"displayName": "Gemini Neon (High)", "model": "MODEL_PLACEHOLDER_M532"},
			"gemini-4-neon-xhigh": {"displayName": "Gemini Neon (XHigh)", "model": "MODEL_PLACEHOLDER_M535"},
			"gemini-4-hydrogen-high": {"displayName": "Gemini Hydrogen (High)", "model": "MODEL_PLACEHOLDER_M401"},
			"gemini-4-hydrogen-tiered-high": {"displayName": "Gemini Hydrogen (High)", "model": "MODEL_PLACEHOLDER_M402"},
			"gemini-3.5-flash-lite": {"displayName": "Gemini 3.5 Flash Lite", "model": "MODEL_PLACEHOLDER_M201"},
			"gemini-2.5-flash": {"displayName": "Gemini 3.5 Flash Lite", "model": "MODEL_PLACEHOLDER_M202"}
		}
	}`
	if _, err := f.writer.Exec(`UPDATE GoogleAccounts SET LastQuotaRawJson=? WHERE Id=?`, rawQuota, acct.Id); err != nil {
		t.Fatal(err)
	}

	resolver, err := BuildModelAliasResolver(ctx, f.reader)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		in   string
		want string
	}{
		{"Gemini Neon (High)", "gemini-4-neon-high"},
		{"gemini neon (xhigh)", "gemini-4-neon-xhigh"},
		{"MODEL_PLACEHOLDER_M532", "gemini-4-neon-high"},
		{"gemini-4-neon-high", "gemini-4-neon-high"},
		{"Gemini Hydrogen (High)", "gemini-4-hydrogen-high"},
		{"Gemini 3.5 Flash Lite", "gemini-3.5-flash-lite"},
	}
	for _, tc := range cases {
		got, ok := resolver.Resolve(acct.Id, acct.LinkedSiteId, tc.in)
		if !ok || got != tc.want {
			t.Errorf("Resolve(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
		}
	}
	// 未知模型原样透传
	if got, ok := resolver.Resolve(acct.Id, acct.LinkedSiteId, "totally-custom-model"); ok || got != "totally-custom-model" {
		t.Fatalf("unknown model: got (%q, %v)", got, ok)
	}
}

func TestGoogleQuotaPeriodsIdleDriftFirstUseAndGrace(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{
		AccountKind: KindAntigravity, Email: strp("period@example.com"),
		AccessToken: "at", RefreshToken: strp("rt"), TokenExpiresAt: f.clock.Add(time.Hour),
	}, ProvisionOptions{})
	if err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	dur5h := time.Duration(FiveHourWindowSeconds) * time.Second

	// 1. 历史旧请求（11:00）
	seedGoogleUsage(t, f, acct.LinkedSiteId, "gemini-4-neon-high", base.Add(time.Hour), 500, 0, 50, 550, "success")

	// 2. 10:00 与 17:00 空闲 0% 巡检（模拟 7 小时空闲倒计时前移）
	if err := ObserveQuotaPeriods(ctx, f.writer, acct.Id, acct.LinkedSiteId,
		googleWindowInfo(GeminiFiveHourBucketId, "Gemini 5H", 0, base.Add(dur5h), FiveHourWindowSeconds), base, testGooglePricing{}); err != nil {
		t.Fatal(err)
	}
	idleAt := base.Add(4 * time.Hour)
	if err := ObserveQuotaPeriods(ctx, f.writer, acct.Id, acct.LinkedSiteId,
		googleWindowInfo(GeminiFiveHourBucketId, "Gemini 5H", 0, idleAt.Add(dur5h), FiveHourWindowSeconds), idleAt, testGooglePricing{}); err != nil {
		t.Fatal(err)
	}
	ps, err := ListGooglePeriods(ctx, f.reader, acct.Id, GeminiFiveHourBucketId)
	if err != nil || len(ps) != 1 {
		t.Fatalf("空闲前移应维持 1 行: %d %v", len(ps), err)
	}
	if !ps[0].StartAt.Equal(idleAt) || ps[0].RequestCount != 0 {
		t.Fatalf("空闲前移后 StartAt 应同步滑动且不扫入旧请求: start=%v reqs=%d", ps[0].StartAt.Time, ps[0].RequestCount)
	}

	// 3. 18:08:17 触发首条真实请求，上游锁定 resetTime=23:08:21（4 秒偏差）；18:23:00 才巡检发现 used=20%
	firstReqAt := base.Add(8*time.Hour + 8*time.Minute + 17*time.Second)
	secondReqAt := firstReqAt.Add(5 * time.Minute)
	seedGoogleUsage(t, f, acct.LinkedSiteId, "gemini-4-neon-high", firstReqAt, 100, 200, 30, 330, "success")
	seedGoogleUsage(t, f, acct.LinkedSiteId, "gemini-4-neon-high", secondReqAt, 50, 100, 20, 170, "success")
	lockedReset := firstReqAt.Add(4*time.Second + dur5h)
	obsAfterUse := firstReqAt.Add(15 * time.Minute)
	if err := ObserveQuotaPeriods(ctx, f.writer, acct.Id, acct.LinkedSiteId,
		googleWindowInfo(GeminiFiveHourBucketId, "Gemini 5H", 20, lockedReset, FiveHourWindowSeconds), obsAfterUse, testGooglePricing{}); err != nil {
		t.Fatal(err)
	}
	ps, err = ListGooglePeriods(ctx, f.reader, acct.Id, GeminiFiveHourBucketId)
	if err != nil || len(ps) != 1 {
		t.Fatalf("空闲→激活应原地更新不丢首用: len=%d err=%v", len(ps), err)
	}
	if ps[0].RequestCount != 2 || ps[0].InputTokens != 150 || ps[0].CachedTokens != 300 || ps[0].OutputTokens != 50 {
		t.Fatalf("首用两笔请求均应精确统计（含 4s 触发请求宽限）: %+v", ps[0])
	}
	if !ps[0].StartAt.Equal(firstReqAt) {
		t.Fatalf("StartAt 应前贴到首条触发请求 %v，实际 %v", firstReqAt, ps[0].StartAt.Time)
	}
}

func TestAdminGoogleQuotaPeriodsSnapshotFallbackAndUsage(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{
		AccountKind: KindAntigravity, Email: strp("snap@example.com"),
		SubscriptionTier: strp("pro"), AccessToken: "at", RefreshToken: strp("rt"), TokenExpiresAt: f.clock.Add(time.Hour),
	}, ProvisionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reset5h := f.clock.Add(3 * time.Hour)
	resetWk := f.clock.Add(5 * 24 * time.Hour)
	rawQuota := fmt.Sprintf(`{"models":{},"quotaSummary":{"groups":[{"displayName":"Gemini","buckets":[`+
		`{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.8,"resetTime":"%s"},`+
		`{"bucketId":"gemini-weekly","window":"7d","remainingFraction":0.6,"resetTime":"%s"}]}]}}`,
		reset5h.UTC().Format(time.RFC3339), resetWk.UTC().Format(time.RFC3339))
	if _, err := f.writer.Exec(`UPDATE GoogleAccounts SET LastQuotaRawJson=?, LastQuotaCheckedAt=? WHERE Id=?`,
		rawQuota, domain.FormatDbTime(f.clock), acct.Id); err != nil {
		t.Fatal(err)
	}

	// 写入 5H 周期内 1 笔 + 周周期内（但在 5H 之前）1 笔
	seedGoogleUsage(t, f, acct.LinkedSiteId, "gemini-4-neon-high", f.clock.Add(-30*time.Minute), 1000, 2000, 300, 3300, "success")
	seedGoogleUsage(t, f, acct.LinkedSiteId, "gemini-4-neon-high", f.clock.Add(-24*time.Hour), 4000, 1000, 500, 5500, "success")

	// 即使 GoogleQuotaPeriods 尚无持久化行，GET quota-periods 也应自动从 LastQuotaRawJson 回退聚合 5H 与周周期
	status, body := f.call("GET", "/api/admin/google-accounts/accounts/"+acct.Id+"/quota-periods", "", "")
	if status != 200 {
		t.Fatalf("quota-periods status=%d body=%s", status, body)
	}
	var periods []map[string]any
	if err := json.Unmarshal([]byte(body), &periods); err != nil || len(periods) != 2 {
		t.Fatalf("应返回 5H 与周 2 个活动周期: %v %s", err, body)
	}
	byWin := map[string]map[string]any{}
	for _, p := range periods {
		byWin[p["windowId"].(string)] = p
	}
	if byWin[GeminiFiveHourBucketId]["requestCount"].(float64) != 1 || byWin[GeminiFiveHourBucketId]["totalTokens"].(float64) != 3300 {
		t.Fatalf("5H 周期统计错误: %+v", byWin[GeminiFiveHourBucketId])
	}
	if byWin[GeminiWeeklyBucketId]["requestCount"].(float64) != 2 || byWin[GeminiWeeklyBucketId]["totalTokens"].(float64) != 8800 {
		t.Fatalf("周周期统计错误: %+v", byWin[GeminiWeeklyBucketId])
	}

	// GET quota-usage 自定义区间
	startParam := f.clock.Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	endParam := f.clock.UTC().Format(time.RFC3339)
	status, body = f.call("GET", "/api/admin/google-accounts/accounts/"+acct.Id+"/quota-usage?start="+startParam+"&end="+endParam, "", "")
	if status != 200 {
		t.Fatalf("quota-usage status=%d body=%s", status, body)
	}
	usage := decode(t, body)
	if usage["requestCount"].(float64) != 1 || usage["totalTokens"].(float64) != 3300 {
		t.Fatalf("quota-usage 统计错误: %+v", usage)
	}

	// GET /accounts 应携带 linkedSiteId
	status, body = f.call("GET", "/api/admin/google-accounts/accounts", "", "")
	if status != 200 {
		t.Fatalf("list accounts: %d %s", status, body)
	}
	var accts []map[string]any
	if err := json.Unmarshal([]byte(body), &accts); err != nil || len(accts) != 1 || accts[0]["linkedSiteId"] != acct.LinkedSiteId {
		t.Fatalf("list accounts linkedSiteId: %v %s", err, body)
	}
}
