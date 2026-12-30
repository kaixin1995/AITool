package codex

// G6.2 额度周期观察测试：自有用例 + 1:1 搬运 .NET CodexQuotaPeriodTests 行为矩阵（测试锁定）。

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/decimal"
	"github.com/kaixin1995/AITool/go/internal/domain"
)

const (
	weeklySeconds = 604800.0
	otherSiteID   = "dddddddd-dddd-dddd-dddd-dddddddddddd"
)

// periodStart .NET 测试里固定的起始时刻。
var periodStart = time.Date(2026, 11, 13, 9, 44, 0, 0, time.UTC)

func windowInfo(id string, used float64, reset time.Time, duration float64) *QuotaInfo {
	u := used
	d := duration
	return &QuotaInfo{Success: true, Windows: []QuotaWindow{{
		ID: id, Label: id, UsedPercent: &u, ResetAtUTC: &reset, LimitWindowSeconds: &d,
	}}}
}

// testPricing 对齐 .NET 测试 TestPricing：terra 有价、其余无价；TotalTokens==0 的行由聚合层排除。
// 公式逐算子同 .NET：inputTokens + cachedTokens * 0.1m + outputTokens * 2m（decimal，保留标度）。
type testPricing struct{}

func (testPricing) CostUsdOrNull(model string, at time.Time, in, cached, out int64) *decimal.Decimal {
	if model != "terra" {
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

func observe(t *testing.T, f *credFixture, info *QuotaInfo, at time.Time, pricing PeriodPricing) {
	t.Helper()
	if err := ObserveQuotaPeriods(context.Background(), f.writer, credAccID, credSiteID, info, at, pricing); err != nil {
		t.Fatalf("ObserveQuotaPeriods: %v", err)
	}
}

func mustPeriods(t *testing.T, f *credFixture, windowID string) []*domain.CodexQuotaPeriod {
	t.Helper()
	ps, err := ListPeriods(context.Background(), f.reader, credAccID, windowID)
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

func assertTime(t *testing.T, name string, got time.Time, want time.Time) {
	t.Helper()
	if !got.Equal(want) {
		t.Fatalf("%s: got %v want %v", name, got, want)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
func ptrF(f float64) *float64        { return &f }

// seedUsage 按遥测批写（telemetry.go）同款列集合插入用量日志。
func seedUsage(t *testing.T, f *credFixture, siteID, model string, at time.Time, in, cached, out, total int64, status string) {
	t.Helper()
	_, err := f.writer.Exec(`INSERT INTO ProxyUsageLogs
	 (Id, RequestId, AccessKeyId, ProtocolType, RequestModel, AttemptedModel, TargetSiteId, Status, Source, RetryCount, RateLimitRetries,
	  AttemptIndex, IsFinalResult, FallbackTriggered, ErrorMessage, InputTokens, CachedTokens, OutputTokens, TotalTokens, IsStreaming,
	  IsStreamInterrupted, FirstTokenLatencyMs, StreamDurationMs, TotalDurationMs, ReasoningEffort, RequestedAt)
	 VALUES (?,?,?,?,?,?,?,?,?,?,?,1,1,0,'',?,?,?,?,0,0,0,0,0,'',?)`,
		newGUIDD(), newGUIDD(), newGUIDD(), "openai", model, model, siteID, status, "test", 0, 0,
		in, cached, out, total, domain.FormatDbTime(at))
	if err != nil {
		t.Fatalf("seed usage: %v", err)
	}
}

// insertPeriod 直接落一条周期行（模拟历史数据）。
func insertPeriod(t *testing.T, f *credFixture, p *domain.CodexQuotaPeriod) {
	t.Helper()
	_, err := f.writer.Exec(`INSERT INTO CodexQuotaPeriods (`+periodColumns+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.Id, p.AccountId, p.SiteId, p.WindowId, p.Label, p.DurationSeconds,
		timeArgDb(p.StartAt), timeArgDb(p.ResetAt), timeArgPtrDb(p.EndAt), boolToInt(p.BoundaryUncertain),
		timeArgDb(p.FirstObservedAt), timeArgDb(p.LastObservedAt), floatArg(p.UsedPercent),
		p.InputTokens, p.CachedTokens, p.OutputTokens, p.RequestCount,
		p.SuccessCount, timeArgPtrDb(p.LastUsageAt), p.UnknownCount,
		decimalArg(p.EstimatedCostUsd), p.UnpricedCount, p.ModelsJson, timeArgDb(p.AggregatedAt))
	if err != nil {
		t.Fatalf("insert period: %v", err)
	}
}

func dt(t time.Time) domain.DbTime   { return domain.NewDbTime(t) }
func dtp(t time.Time) *domain.DbTime { d := domain.NewDbTime(t); return &d }

// ---- 自有用例：基础观察 ----

func TestObserveQuotaPeriods(t *testing.T) {
	t.Run("首次观察开新周期：起点=reset-duration", func(t *testing.T) {
		f := newCredFixture(t)
		observed := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		reset := observed.Add(2 * time.Hour)
		observe(t, f, windowInfo("five-hour", 10, reset, fiveHourSeconds), observed, nil)
		ps := mustPeriods(t, f, "five-hour")
		if len(ps) != 1 {
			t.Fatalf("应开 1 个周期: %d", len(ps))
		}
		assertTime(t, "起点", ps[0].StartAt.Time, reset.Add(-time.Duration(fiveHourSeconds)*time.Second))
		assertTime(t, "重置", ps[0].ResetAt.Time, reset)
		assertTime(t, "首次/末次观测", ps[0].FirstObservedAt.Time, observed)
		assertTime(t, "末次观测", ps[0].LastObservedAt.Time, observed)
		if ps[0].BoundaryUncertain || ps[0].EndAt != nil || ps[0].UsedPercent == nil || *ps[0].UsedPercent != 10 {
			t.Fatalf("周期字段错误: %+v", ps[0])
		}
		if ps[0].RequestCount != 0 || ps[0].SuccessCount == nil || *ps[0].SuccessCount != 0 || ps[0].LastUsageAt != nil {
			t.Fatalf("无用量时聚合应为空: %+v", ps[0])
		}
	})
	t.Run("同一周期再次观察续写不新增", func(t *testing.T) {
		f := newCredFixture(t)
		observed := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		reset := observed.Add(2 * time.Hour)
		observe(t, f, windowInfo("five-hour", 10, reset, fiveHourSeconds), observed, nil)
		later := observed.Add(30 * time.Minute)
		// 抖动 ±60s 属同一周期。
		observe(t, f, windowInfo("five-hour", 20, reset.Add(-60*time.Second), fiveHourSeconds), later, nil)
		ps := mustPeriods(t, f, "five-hour")
		if len(ps) != 1 || ps[0].UsedPercent == nil || *ps[0].UsedPercent != 20 {
			t.Fatalf("应续写同一周期: %+v", ps)
		}
		assertTime(t, "末次观测", ps[0].LastObservedAt.Time, later)
		assertTime(t, "首次观测不变", ps[0].FirstObservedAt.Time, observed)
	})
	t.Run("空闲漂移：0% 且 reset 前移→标记不确定边界不关周期", func(t *testing.T) {
		f := newCredFixture(t)
		observed := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		reset := observed.Add(time.Hour)
		observe(t, f, windowInfo("five-hour", 0, reset, fiveHourSeconds), observed, nil)
		// 空闲窗口：reset 始终 = 观测时刻 + 完整窗口（前移）。
		later := observed.Add(30 * time.Minute)
		observe(t, f, windowInfo("five-hour", 0, later.Add(time.Duration(fiveHourSeconds)*time.Second), fiveHourSeconds), later, nil)
		ps := mustPeriods(t, f, "five-hour")
		if len(ps) != 1 {
			t.Fatalf("空闲漂移不应关周期: %d", len(ps))
		}
		if !ps[0].BoundaryUncertain || ps[0].EndAt != nil {
			t.Fatalf("应标记不确定边界且未结束: %+v", ps[0])
		}
	})
	t.Run("提前重置（reset 相差>120s 且非空闲）→ 关旧开新", func(t *testing.T) {
		f := newCredFixture(t)
		observed := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		reset := observed.Add(2 * time.Hour)
		observe(t, f, windowInfo("five-hour", 10, reset, fiveHourSeconds), observed, nil)
		later := observed.Add(10 * time.Minute)
		observe(t, f, windowInfo("five-hour", 5, reset.Add(-10*time.Minute), fiveHourSeconds), later, nil)
		ps := mustPeriods(t, f, "five-hour")
		if len(ps) != 2 {
			t.Fatalf("应关旧开新: %d", len(ps))
		}
		if ps[0].EndAt == nil || !ps[0].BoundaryUncertain {
			t.Fatalf("旧周期应结束且不确定: %+v", ps[0])
		}
		assertTime(t, "旧周期结束时间（reset 尚未到达→观测时刻）", ps[0].EndAt.Time, later)
	})
	t.Run("百分比回退≥5 → 关旧开新", func(t *testing.T) {
		f := newCredFixture(t)
		observed := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		reset := observed.Add(2 * time.Hour)
		observe(t, f, windowInfo("five-hour", 30, reset, fiveHourSeconds), observed, nil)
		later := observed.Add(10 * time.Minute)
		observe(t, f, windowInfo("five-hour", 10, reset.Add(-30*time.Second), fiveHourSeconds), later, nil)
		ps := mustPeriods(t, f, "five-hour")
		if len(ps) != 2 {
			t.Fatalf("百分比回退应开新周期: %d", len(ps))
		}
	})
	t.Run("非通用窗口与超长倒计时不跟踪", func(t *testing.T) {
		f := newCredFixture(t)
		observed := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		info := &QuotaInfo{Success: true, Windows: []QuotaWindow{
			{ID: "code-review-five-hour", ResetAtUTC: ptrTime(observed.Add(time.Hour)), LimitWindowSeconds: ptrF(fiveHourSeconds), UsedPercent: ptrF(1)},
			{ID: "five-hour", ResetAtUTC: ptrTime(observed.Add(time.Duration(fiveHourSeconds)*time.Second + 2*time.Hour)), LimitWindowSeconds: ptrF(fiveHourSeconds), UsedPercent: ptrF(1)},
			{ID: "monthly", ResetAtUTC: ptrTime(observed.Add(-time.Minute)), LimitWindowSeconds: ptrF(fiveHourSeconds), UsedPercent: ptrF(1)},
			{ID: "window-1", ResetAtUTC: ptrTime(observed.Add(time.Hour)), LimitWindowSeconds: ptrF(float64(periodMaxDurationSeconds + 1)), UsedPercent: ptrF(1)},
		}}
		if err := ObserveQuotaPeriods(context.Background(), f.writer, credAccID, credSiteID, info, observed, nil); err != nil {
			t.Fatal(err)
		}
		if ps := mustPeriods(t, f, ""); len(ps) != 0 {
			t.Fatalf("超长倒计时/非通用窗口/已过期/超长窗口都不跟踪: %d", len(ps))
		}
	})
	t.Run("用量日志聚合到周期", func(t *testing.T) {
		f := newCredFixture(t)
		observed := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		reset := observed.Add(2 * time.Hour)
		// 插入周期内 / 周期外各一条用量。
		inPeriod := observed.Add(-time.Hour)
		seedUsage(t, f, credSiteID, "m-a", inPeriod, 100, 20, 50, 170, "success")
		seedUsage(t, f, credSiteID, "m-a", inPeriod.Add(time.Minute), 0, 0, 0, 0, "fail")   // unknown
		seedUsage(t, f, credSiteID, "m-b", reset.Add(time.Hour), 999, 0, 0, 999, "success") // 周期外
		seedUsage(t, f, otherSiteID, "m-a", inPeriod, 999, 0, 0, 999, "success")            // 其它站点
		observe(t, f, windowInfo("five-hour", 10, reset, fiveHourSeconds), observed, nil)
		ps := mustPeriods(t, f, "five-hour")
		if len(ps) != 1 {
			t.Fatalf("应 1 个周期: %d", len(ps))
		}
		p := ps[0]
		if p.InputTokens != 100 || p.CachedTokens != 20 || p.OutputTokens != 50 || p.RequestCount != 2 || p.UnknownCount != 1 ||
			p.SuccessCount == nil || *p.SuccessCount != 1 {
			t.Fatalf("聚合错误: %+v", p)
		}
		assertTime(t, "LastUsageAt", p.LastUsageAt.Time, inPeriod.Add(time.Minute))
		if p.ModelsJson == nil || *p.ModelsJson == "[]" {
			t.Fatalf("应输出按模型汇总: %+v", p.ModelsJson)
		}
		if p.EstimatedCostUsd != nil || p.UnpricedCount != nil {
			t.Fatalf("无定价时成本列应 NULL: %+v", p)
		}
	})
}

// ---- .NET CodexQuotaPeriodTests 搬运 ----

// Observations_aggregate_actual_site_and_keep_closed_periods
func TestPeriodObservationsAggregateSiteAndKeepClosed(t *testing.T) {
	f := newCredFixture(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	seedUsage(t, f, credSiteID, "terra", now.Add(-time.Hour), 10, 20, 3, 33, "success")
	seedUsage(t, f, credSiteID, "", now.Add(-time.Minute), 0, 0, 0, 0, "canceled")
	seedUsage(t, f, credSiteID, "unpriced", now.Add(-time.Minute), 5, 0, 0, 5, "success")
	seedUsage(t, f, otherSiteID, "", now.Add(-time.Minute), 0, 0, 0, 900, "")
	snapshot := func(reset time.Time) *QuotaInfo { return windowInfo("weekly", 30, reset, weeklySeconds) }
	reset := now.Add(24 * time.Hour)
	pricing := testPricing{}
	observe(t, f, snapshot(reset), now, pricing)
	observe(t, f, snapshot(reset.Add(30*time.Second)), now.Add(time.Minute), pricing)
	ps := mustPeriods(t, f, "weekly")
	if len(ps) != 1 {
		t.Fatalf("抖动 30s 应同周期: %d", len(ps))
	}
	first := ps[0]
	if first.InputTokens != 15 || first.CachedTokens != 20 || first.OutputTokens != 3 || first.RequestCount != 3 ||
		first.SuccessCount == nil || *first.SuccessCount != 2 || first.UnknownCount != 1 {
		t.Fatalf("聚合错误: %+v", first)
	}
	assertTime(t, "LastUsageAt", first.LastUsageAt.Time, now.Add(-time.Minute))
	if first.EstimatedCostUsd == nil || !first.EstimatedCostUsd.EqualTo(decimal.MustParse("18")) || first.UnpricedCount == nil || *first.UnpricedCount != 1 {
		t.Fatalf("成本: %v 未计价: %v", first.EstimatedCostUsd, first.UnpricedCount)
	}
	// 字段名与序对齐 .NET 匿名对象序列化（按 totalTokens 降序；无模型名的取消行单独成组）。
	const wantModels = `[{"model":"terra","requests":1,"totalTokens":33,"inputTokens":10,"cachedTokens":20,"outputTokens":3,` +
		`"unknownCount":0,"unpricedCount":0,"estimatedCostUsd":18.0},` +
		`{"model":"unpriced","requests":1,"totalTokens":5,"inputTokens":5,"cachedTokens":0,"outputTokens":0,` +
		`"unknownCount":0,"unpricedCount":1,"estimatedCostUsd":null},` +
		`{"model":"","requests":1,"totalTokens":0,"inputTokens":0,"cachedTokens":0,"outputTokens":0,` +
		`"unknownCount":1,"unpricedCount":0,"estimatedCostUsd":null}]`
	if first.ModelsJson == nil || *first.ModelsJson != wantModels {
		t.Fatalf("ModelsJson:\n got %s\nwant %s", strOr(first.ModelsJson), wantModels)
	}
	// 截止时间整体后移 → 关旧开新（旧周期保留聚合与成本，边界不确定）。
	observe(t, f, snapshot(now.Add(7*24*time.Hour)), now.Add(2*time.Minute), pricing)
	ps = mustPeriods(t, f, "weekly")
	if len(ps) != 2 {
		t.Fatalf("应保留已关周期并开新周期: %d", len(ps))
	}
	if ps[0].EndAt == nil || !ps[0].BoundaryUncertain || ps[0].InputTokens != 15 ||
		ps[0].EstimatedCostUsd == nil || !ps[0].EstimatedCostUsd.EqualTo(decimal.MustParse("18")) || ps[0].UnpricedCount == nil || *ps[0].UnpricedCount != 1 {
		t.Fatalf("旧周期: %+v", ps[0])
	}
	if !ps[1].BoundaryUncertain {
		t.Fatalf("新周期边界应不确定: %+v", ps[1])
	}
	assertTime(t, "新周期起点", ps[1].StartAt.Time, now.Add(2*time.Minute))
	assertTime(t, "旧周期结束", ps[0].EndAt.Time, now.Add(2*time.Minute))
}

func strOr(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// 空闲倒计时漂移同步滑动起点 + 空闲→激活首用精准捕获（weekly / five-hour）
func TestPeriodIdleDriftAndFirstUse(t *testing.T) {
	for _, c := range []struct {
		window   string
		duration float64
	}{{"weekly", weeklySeconds}, {"five-hour", fiveHourSeconds}} {
		t.Run(c.window, func(t *testing.T) {
			f := newCredFixture(t)
			start := periodStart
			dur := time.Duration(c.duration * float64(time.Second))
			// 1. 0% 空闲观测 + 1 小时后继续 0% 空闲前移：StartAt 同步滑动，防止窗口拉长扫入旧请求。
			observe(t, f, windowInfo(c.window, 0, start.Add(dur), c.duration), start, nil)
			first := mustPeriods(t, f, c.window)
			if len(first) != 1 {
				t.Fatalf("应 1 个周期: %d", len(first))
			}
			// 旧请求发生在空闲前移之前，不应被算入之后才真正开始的窗口
			seedUsage(t, f, credSiteID, "", start.Add(30*time.Minute), 99, 0, 1, 100, "success")
			idleLater := start.Add(time.Hour)
			observe(t, f, windowInfo(c.window, 0, idleLater.Add(dur), c.duration), idleLater, nil)
			ps := mustPeriods(t, f, c.window)
			if len(ps) != 1 || !ps[0].StartAt.Equal(idleLater) || ps[0].RequestCount != 0 {
				t.Fatalf("空闲前移应同步推进 StartAt 且不扫入旧请求: %+v", ps)
			}

			// 2. 空闲→激活：2h 时刻发出首笔请求，上游锁定 reset = 2h + 4s + dur，2h15m 才巡检发现 used=11%
			firstUseAt := start.Add(2 * time.Hour)
			seedUsage(t, f, credSiteID, "", firstUseAt, 21, 0, 9, 30, "success")
			lockedReset := firstUseAt.Add(4*time.Second + dur)
			observe(t, f, windowInfo(c.window, 11, lockedReset, c.duration), firstUseAt.Add(15*time.Minute), nil)
			ps = mustPeriods(t, f, c.window)
			if len(ps) != 1 {
				t.Fatalf("空闲漂移+首次使用不应切分: %d", len(ps))
			}
			cur := ps[0]
			if cur.Id != first[0].Id {
				t.Fatal("周期 Id 应不变")
			}
			assertTime(t, "起点对齐到首条触发请求", cur.StartAt.Time, firstUseAt)
			assertTime(t, "重置随首次使用固定", cur.ResetAt.Time, lockedReset)
			if cur.RequestCount != 1 || cur.InputTokens != 21 || cur.OutputTokens != 9 ||
				cur.UsedPercent == nil || *cur.UsedPercent != 11 {
				t.Fatalf("周期错误: %+v", cur)
			}
			// 使用后截止时间固定，后续正常观测也不切分。
			observe(t, f, windowInfo(c.window, 20, lockedReset, c.duration), firstUseAt.Add(time.Hour), nil)
			if ps = mustPeriods(t, f, c.window); len(ps) != 1 {
				t.Fatalf("使用后不应切分: %d", len(ps))
			}
		})
	}
}

func TestPeriodDriftedOpenRowSelfHeals(t *testing.T) {
	f := newCredFixture(t)
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	dur5h := time.Duration(fiveHourSeconds) * time.Second
	reset := now.Add(2 * time.Hour) // 真实 5H 起点 = now - 3h (17:00)
	// 模拟历史残留的过宽 5H 行（StartAt 被冻结在 8h 前，跨度 10h）
	insertPeriod(t, f, &domain.CodexQuotaPeriod{
		Id: newGUIDD(), AccountId: credAccID, SiteId: credSiteID, WindowId: "five-hour", Label: "5 小时限额",
		DurationSeconds: fiveHourSeconds, StartAt: dt(now.Add(-8 * time.Hour)), ResetAt: dt(reset),
		FirstObservedAt: dt(now.Add(-8 * time.Hour)), LastObservedAt: dt(now.Add(-time.Hour)),
		UsedPercent: ptrF(25), BoundaryUncertain: true, AggregatedAt: dt(now.Add(-time.Hour)),
	})
	// 6 小时前的旧请求（不应计入本 5H 周期）+ 1 小时前的当前请求（应计入）
	seedUsage(t, f, credSiteID, "gpt-x", now.Add(-6*time.Hour), 900, 0, 100, 1000, "success")
	seedUsage(t, f, credSiteID, "gpt-x", now.Add(-time.Hour), 200, 50, 30, 280, "success")

	observe(t, f, windowInfo("five-hour", 30, reset, fiveHourSeconds), now, nil)
	ps := mustPeriods(t, f, "five-hour")
	if len(ps) != 1 {
		t.Fatalf("应保持 1 条: %d", len(ps))
	}
	assertTime(t, "自愈后的 5H 起点", ps[0].StartAt.Time, reset.Add(-dur5h))
	if ps[0].RequestCount != 1 || ps[0].InputTokens != 200 || ps[0].CachedTokens != 50 || ps[0].OutputTokens != 30 {
		t.Fatalf("自愈后应仅统计真实 5H 窗口内请求: %+v", ps[0])
	}
}

// True_expiry_and_early_percentage_reset_still_close_the_previous_period
func TestPeriodTrueExpiryAndEarlyPercentReset(t *testing.T) {
	for _, c := range []struct {
		used  float64
		early bool
	}{{0, false}, {40, false}, {40, true}} {
		t.Run(fmt.Sprintf("used=%v early=%v", c.used, c.early), func(t *testing.T) {
			f := newCredFixture(t)
			start := periodStart
			seedUsage(t, f, credSiteID, "", start.Add(time.Hour), 100, 0, 0, 100, "success")
			snapshot := func(reset time.Time, percent float64) *QuotaInfo {
				return windowInfo("weekly", percent, reset, weeklySeconds)
			}
			observe(t, f, snapshot(start.Add(7*24*time.Hour), c.used), start, nil)
			observed := start.Add(7 * 24 * time.Hour)
			if c.early {
				observed = start.Add(24 * time.Hour)
			}
			observe(t, f, snapshot(observed.Add(7*24*time.Hour), 0), observed, nil)
			ps := mustPeriods(t, f, "weekly")
			if len(ps) != 2 {
				t.Fatalf("应 2 个周期: %d", len(ps))
			}
			if ps[0].EndAt == nil {
				t.Fatal("旧周期应结束")
			}
			assertTime(t, "旧周期结束", ps[0].EndAt.Time, observed)
			if ps[0].RequestCount != 1 || ps[0].InputTokens != 100 || ps[0].BoundaryUncertain != c.early {
				t.Fatalf("旧周期: %+v", ps[0])
			}
			assertTime(t, "新周期起点", ps[1].StartAt.Time, observed)
			if ps[1].RequestCount != 0 || ps[1].BoundaryUncertain != c.early {
				t.Fatalf("新周期: %+v", ps[1])
			}
		})
	}
}

// Resets_that_do_not_match_idle_drift_keep_separate_periods
func TestPeriodResetsNotMatchingIdleDrift(t *testing.T) {
	cases := []struct {
		name                       string
		prev, next                 float64
		resetSeconds, durationSecs float64
	}{
		{"同一截止时间下百分比显著回落", 40, 0, 604800, 604800},
		{"空闲但窗口长度改变", 0, 0, 604800, 1209600},
		{"空闲但新截止时间不是完整窗口倒计时", 0, 0, 608400, 604800},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newCredFixture(t)
			start := periodStart
			observe(t, f, windowInfo("weekly", c.prev, start.Add(7*24*time.Hour), weeklySeconds), start, nil)
			observe(t, f, windowInfo("weekly", c.next, start.Add(time.Duration(c.resetSeconds*float64(time.Second))), c.durationSecs),
				start.Add(2*time.Hour), nil)
			ps := mustPeriods(t, f, "weekly")
			if len(ps) != 2 {
				t.Fatalf("应 2 个周期: %d", len(ps))
			}
			if ps[0].EndAt == nil {
				t.Fatal("旧周期应结束")
			}
			assertTime(t, "旧周期结束", ps[0].EndAt.Time, start.Add(2*time.Hour))
			if !ps[0].BoundaryUncertain || !ps[1].BoundaryUncertain {
				t.Fatalf("两周期边界均应不确定: %+v %+v", ps[0], ps[1])
			}
		})
	}
}

// Closing_a_period_preserves_an_uncertain_start_even_when_the_end_is_known
func TestPeriodClosingPreservesUncertainStart(t *testing.T) {
	f := newCredFixture(t)
	start := periodStart
	insertPeriod(t, f, &domain.CodexQuotaPeriod{
		Id: newGUIDD(), AccountId: credAccID, SiteId: credSiteID, WindowId: "weekly", DurationSeconds: weeklySeconds,
		StartAt: dt(start), ResetAt: dt(start.Add(7 * 24 * time.Hour)), FirstObservedAt: dt(start), LastObservedAt: dt(start),
		UsedPercent: ptrF(40), BoundaryUncertain: true, AggregatedAt: dt(start),
	})
	observed := start.Add(7 * 24 * time.Hour)
	observe(t, f, windowInfo("weekly", 0, observed.Add(7*24*time.Hour), weeklySeconds), observed, nil)
	ps := mustPeriods(t, f, "weekly")
	if len(ps) != 2 {
		t.Fatalf("应 2 个周期: %d", len(ps))
	}
	if !ps[0].BoundaryUncertain {
		t.Fatalf("已结束周期应保留不确定起点: %+v", ps[0])
	}
	assertTime(t, "旧周期结束=重置时刻", ps[0].EndAt.Time, observed)
	if ps[1].BoundaryUncertain {
		t.Fatalf("新周期边界确定: %+v", ps[1])
	}
	assertTime(t, "新周期起点", ps[1].StartAt.Time, observed)
}

// Projection_basis_uses_only_current_site_calls_recorded_before_the_quota_observation
func TestAggregateAtObservation(t *testing.T) {
	ctx := context.Background()
	f := newCredFixture(t)
	observed := time.Date(2026, 11, 14, 6, 0, 0, 0, time.UTC)
	seedUsage(t, f, credSiteID, "", observed.Add(-10*time.Minute), 100, 0, 0, 100, "success")
	seedUsage(t, f, credSiteID, "", observed.Add(-10*time.Second), 200, 0, 0, 200, "success")
	seedUsage(t, f, credSiteID, "", observed.Add(time.Second), 300, 0, 0, 300, "success")
	seedUsage(t, f, otherSiteID, "", observed.Add(-time.Minute), 400, 0, 0, 400, "success")
	period := &domain.CodexQuotaPeriod{
		SiteId: credSiteID, StartAt: dt(observed.Add(-time.Hour)), ResetAt: dt(observed.Add(6 * 24 * time.Hour)),
		LastObservedAt: dt(observed),
	}
	if err := AggregatePeriod(ctx, f.writer, period, observed.Add(time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	if period.RequestCount != 3 {
		t.Fatalf("到当前时刻的汇总应 3 条: %d", period.RequestCount)
	}
	basis, err := AggregateAtObservation(ctx, f.writer, period, observed.Add(time.Minute), nil)
	if err != nil || basis == nil {
		t.Fatalf("应返回投影基准: %v %v", basis, err)
	}
	if basis.RequestCount != 2 || basis.InputTokens != 300 {
		t.Fatalf("投影基准只含观测前的调用: %+v", basis)
	}
	if period.RequestCount != 3 {
		t.Fatal("投影不得改变在用周期汇总")
	}
	if again, _ := AggregateAtObservation(ctx, f.writer, period, observed.Add(-time.Second), nil); again != nil {
		t.Fatalf("now 早于末次观测应 nil: %+v", again)
	}
	// 已结束 / 末次观测≤起点 / 末次观测≥重置：均不适用。
	ended := *period
	ended.EndAt = dtp(observed)
	if r, _ := AggregateAtObservation(ctx, f.writer, &ended, observed.Add(time.Minute), nil); r != nil {
		t.Fatal("已结束周期应 nil")
	}
	fresh := *period
	fresh.LastObservedAt = dt(observed.Add(-time.Hour))
	if r, _ := AggregateAtObservation(ctx, f.writer, &fresh, observed.Add(time.Minute), nil); r != nil {
		t.Fatal("末次观测≤起点应 nil")
	}
	late := *period
	late.LastObservedAt = dt(observed.Add(6 * 24 * time.Hour))
	if r, _ := AggregateAtObservation(ctx, f.writer, &late, observed.Add(7*24*time.Hour), nil); r != nil {
		t.Fatal("末次观测≥重置应 nil")
	}
}

// 额度查询持久化后自动观察周期（接线），成本经定价服务估算。
func TestQuotaPersistObservesPeriods(t *testing.T) {
	ctx := context.Background()
	// newQuota 的时钟固定在 2026-11-30 12:00Z；倒计时 1h 属当前 5h 周期。
	body := fmt.Sprintf(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":42.5,"limit_window_seconds":18000,"reset_at":%d}}}`,
		time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC).Add(time.Hour).Unix())
	f, svc, _, clock := newQuota(t, http.StatusOK, body)
	f.seedSite(t, credSiteID, "a", true)
	f.seedAccount(t, credAccID, "a", "r", nil, nil)
	seedUsage(t, f, credSiteID, "terra", clock.Add(-time.Hour), 10, 0, 0, 10, "success")
	svc.Pricing = testPricing{}
	if _, err := svc.Query(ctx, credAccID, true); err != nil {
		t.Fatal(err)
	}
	ps := mustPeriods(t, f, "five-hour")
	if len(ps) != 1 {
		t.Fatalf("额度查询后应开 1 个周期: %d", len(ps))
	}
	if ps[0].InputTokens != 10 || ps[0].EstimatedCostUsd == nil || !ps[0].EstimatedCostUsd.EqualTo(decimal.MustParse("10")) || ps[0].UnpricedCount == nil || *ps[0].UnpricedCount != 0 {
		t.Fatalf("周期聚合/成本错误: %+v", ps[0])
	}
	assertTime(t, "观测时刻=持久化时刻", ps[0].LastObservedAt.Time, *clock)
	assertTime(t, "重置", ps[0].ResetAt.Time, clock.Add(time.Hour))
}
