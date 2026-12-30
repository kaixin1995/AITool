package google

// Google / Antigravity 额度周期历史跟踪（5 小时与周配额窗口）：
// 观察额度窗口 → 开/续/关周期行（GoogleQuotaPeriods），并用 ProxyUsageLogs 精确聚合每个周期的调用次数、Token 与成本。
//
// 边界精确性设计（同时修复空闲倒计时漂移膨胀与空闲→激活首用丢单问题）：
//  1. 空闲（UsedPercent==0）倒计时前移时，同步前移 ResetAt 与 StartAt = reset - duration（受上一已关闭周期 EndAt 下界保护），
//     绝不让 5H 周期拉长成 8h+ 或周周期拉长成 8d+；
//  2. 空闲→首次激活（0% → >0%）且 reset 前移时，原地更新该空闲周期的 StartAt = snapStartWithGrace(reset - duration)
//     与 ResetAt = reset，不把首用期间的日志误吞入已关闭的 0% 空闲行；
//  3. 周期自然到期后新周期开启时，起点始终取 reset - duration（夹紧到 [prevEnd, observedAt]），避免巡检延迟导致
//     窗口起始段调用被漏计；
//  4. 容忍上游 resetTime 与首条触发请求间 ≤30s 时钟/记账偏差（snapStartWithGrace，不越过上一周期 EndAt）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/decimal"
	"github.com/kaixin1995/AITool/go/internal/domain"
)

const (
	periodMaxDurationSeconds = 31536000
	periodToleranceSeconds   = 120
	periodStartGrace         = 30 * time.Second
)

// IsTrackedQuotaWindow 是否为纳入周期历史统计的 Google / Antigravity 配额窗口。
func IsTrackedQuotaWindow(id string) bool {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case GeminiFiveHourBucketId, GeminiWeeklyBucketId:
		return true
	}
	return false
}

// PeriodPricing 周期用量估算成本接口（*pricing.Service 结构化满足）。
type PeriodPricing interface {
	CostUsdOrNull(modelName string, requestedAt time.Time, inputTokens, cachedTokens, outputTokens int64) *decimal.Decimal
}

type periodModelUsage struct {
	Model            string           `json:"model"`
	Requests         int              `json:"requests"`
	TotalTokens      int64            `json:"totalTokens"`
	InputTokens      int64            `json:"inputTokens"`
	CachedTokens     int64            `json:"cachedTokens"`
	OutputTokens     int64            `json:"outputTokens"`
	UnknownCount     int              `json:"unknownCount"`
	UnpricedCount    *int             `json:"unpricedCount"`
	EstimatedCostUsd *decimal.Decimal `json:"estimatedCostUsd"`
}

const googlePeriodColumns = `Id, AccountId, SiteId, WindowId, Label, DurationSeconds, StartAt, ResetAt, EndAt,
	BoundaryUncertain, FirstObservedAt, LastObservedAt, UsedPercent, InputTokens, CachedTokens, OutputTokens, RequestCount,
	SuccessCount, LastUsageAt, UnknownCount, EstimatedCostUsd, UnpricedCount, ModelsJson, AggregatedAt`

// ObserveQuotaPeriods 对每个受跟踪的 Google 额度窗口执行一次周期观测与落盘。
func ObserveQuotaPeriods(ctx context.Context, db *sql.DB, accountID, siteID string, info *QuotaInfo, observedAt time.Time, pricing PeriodPricing) error {
	if db == nil || info == nil || !info.Success || strings.TrimSpace(accountID) == "" || strings.TrimSpace(siteID) == "" {
		return nil
	}
	for _, w := range info.Windows {
		if !IsTrackedQuotaWindow(w.ID) || w.ResetAtUtc == nil || w.LimitWindowSeconds == nil {
			continue
		}
		duration := *w.LimitWindowSeconds
		if duration <= 0 || duration > periodMaxDurationSeconds {
			continue
		}
		reset := *w.ResetAtUtc
		if !reset.After(observedAt) {
			continue
		}
		if reset.Sub(observedAt).Seconds() > duration+periodToleranceSeconds {
			continue
		}
		if err := observeGoogleWindow(ctx, db, accountID, siteID, w, reset, duration, observedAt, pricing); err != nil {
			return err
		}
	}
	return nil
}

func observeGoogleWindow(ctx context.Context, db *sql.DB, accountID, siteID string, w QuotaWindow, reset time.Time, duration float64, observedAt time.Time, pricing PeriodPricing) error {
	current, err := loadOpenGooglePeriod(ctx, db, accountID, w.ID)
	if err != nil {
		return err
	}
	var excludeID string
	if current != nil {
		excludeID = current.Id
	}
	prevClosedEndAt, err := loadPrevClosedGoogleEndAt(ctx, db, accountID, w.ID, excludeID)
	if err != nil {
		return err
	}

	dur := time.Duration(duration * float64(time.Second))
	inferredStart := reset.Add(-dur)
	used := w.UsedPercent

	if current != nil {
		// 纠偏历史可能残留的过宽空闲起点
		normalizeOpenGooglePeriodWindow(ctx, db, current, prevClosedEndAt)
	}

	uncertainStart := false
	// 1. 纯空闲倒计时前移（0% → 0%，reset ≈ observedAt + duration）：同步滑动 StartAt 与 ResetAt，避免窗口超长膨胀。
	if current != nil && current.ResetAt.After(observedAt) &&
		abs64(current.DurationSeconds-duration) <= 1 && current.UsedPercent != nil && *current.UsedPercent == 0 &&
		used == 0 && reset.After(current.ResetAt.Time) &&
		abs64(inferredStart.Sub(observedAt).Seconds()) <= periodToleranceSeconds {
		start := clampPeriodStart(inferredStart, observedAt, prevClosedEndAt)
		current.StartAt = domain.NewDbTime(start)
		current.ResetAt = domain.NewDbTime(reset)
		current.BoundaryUncertain = true
	} else if current != nil && current.ResetAt.After(observedAt) &&
		abs64(current.DurationSeconds-duration) <= 1 && current.UsedPercent != nil && *current.UsedPercent == 0 &&
		used > 0 && reset.After(current.ResetAt.Time) &&
		!inferredStart.After(observedAt.Add(periodToleranceSeconds*time.Second)) &&
		!inferredStart.Before(current.StartAt.Add(-periodToleranceSeconds*time.Second)) {
		// 2. 空闲 → 激活首次使用（0% → >0%）：原地锁正窗口边界为 [reset-dur, reset]，绝不把首用请求误关进旧 0% 行。
		start := clampPeriodStart(inferredStart, observedAt, prevClosedEndAt)
		start = snapGoogleStartWithGrace(ctx, db, siteID, start, prevClosedEndAt)
		current.StartAt = domain.NewDbTime(start)
		current.ResetAt = domain.NewDbTime(reset)
		current.BoundaryUncertain = prevClosedEndAt != nil && inferredStart.Before(*prevClosedEndAt)
	}

	// 3. 周期重置 / 窗口长度变化 / 使用率显著回落（≥5%）→ 关闭旧周期并开启新周期。
	percentReset := current != nil && current.UsedPercent != nil && *current.UsedPercent-used >= 5
	if current != nil && (abs64(current.ResetAt.Sub(reset).Seconds()) > periodToleranceSeconds ||
		abs64(current.DurationSeconds-duration) > 1 || percentReset) {
		var endAt time.Time
		if !current.ResetAt.After(observedAt) {
			endAt = current.ResetAt.Time
		} else {
			endAt = observedAt
		}
		current.EndAt = toDbTimePtr(endAt)
		earlyClose := current.ResetAt.After(observedAt)
		overlapped := inferredStart.Before(endAt.Add(-periodToleranceSeconds * time.Second))
		uncertainStart = earlyClose || overlapped
		current.BoundaryUncertain = current.BoundaryUncertain || earlyClose
		if err := aggregateGooglePeriod(ctx, db, current, observedAt, pricing); err != nil {
			return err
		}
		if err := updateGooglePeriod(ctx, db, current); err != nil {
			return err
		}
		prevClosedEndAt = &endAt
		current = nil
	}

	if current == nil {
		start := clampPeriodStart(inferredStart, observedAt, prevClosedEndAt)
		if !uncertainStart || prevClosedEndAt == nil || !inferredStart.Before(*prevClosedEndAt) {
			start = snapGoogleStartWithGrace(ctx, db, siteID, start, prevClosedEndAt)
		}
		u := used
		current = &domain.GoogleQuotaPeriod{
			Id:                newGUIDD(),
			AccountId:         accountID,
			SiteId:            siteID,
			WindowId:          w.ID,
			Label:             w.Label,
			DurationSeconds:   duration,
			StartAt:           domain.NewDbTime(start),
			ResetAt:           domain.NewDbTime(reset),
			BoundaryUncertain: uncertainStart,
			FirstObservedAt:   domain.NewDbTime(observedAt),
			LastObservedAt:    domain.NewDbTime(observedAt),
			UsedPercent:       &u,
		}
		if err := aggregateGooglePeriod(ctx, db, current, observedAt, pricing); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, `INSERT INTO GoogleQuotaPeriods (`+googlePeriodColumns+`)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			current.Id, current.AccountId, current.SiteId, current.WindowId, current.Label, current.DurationSeconds,
			periodTimeArg(current.StartAt), periodTimeArg(current.ResetAt), periodTimePtrArg(current.EndAt), boolToInt(current.BoundaryUncertain),
			periodTimeArg(current.FirstObservedAt), periodTimeArg(current.LastObservedAt), periodFloatArg(current.UsedPercent),
			current.InputTokens, current.CachedTokens, current.OutputTokens, current.RequestCount,
			current.SuccessCount, periodTimePtrArg(current.LastUsageAt), current.UnknownCount,
			periodDecimalArg(current.EstimatedCostUsd), current.UnpricedCount, current.ModelsJson, periodTimeArg(current.AggregatedAt))
		return err
	}

	u := used
	current.LastObservedAt = domain.NewDbTime(observedAt)
	current.Label = w.Label
	current.UsedPercent = &u
	if err := aggregateGooglePeriod(ctx, db, current, observedAt, pricing); err != nil {
		return err
	}
	return updateGooglePeriod(ctx, db, current)
}

func clampPeriodStart(inferredStart, observedAt time.Time, prevClosedEndAt *time.Time) time.Time {
	start := inferredStart
	if prevClosedEndAt != nil && start.Before(*prevClosedEndAt) {
		start = *prevClosedEndAt
	}
	if start.After(observedAt) {
		start = observedAt
	}
	return start
}

// snapGoogleStartWithGrace 容忍上游 resetTime 与首条触发请求间 ≤30s 时钟偏移，不越过上一已关闭周期 EndAt。
func snapGoogleStartWithGrace(ctx context.Context, db *sql.DB, siteID string, start time.Time, minBound *time.Time) time.Time {
	if db == nil || strings.TrimSpace(siteID) == "" {
		return start
	}
	lo := start.Add(-periodStartGrace)
	if minBound != nil && lo.Before(*minBound) {
		lo = *minBound
	}
	if !lo.Before(start) {
		return start
	}
	var earliest sql.NullString
	err := db.QueryRowContext(ctx,
		`SELECT MIN(RequestedAt) FROM ProxyUsageLogs WHERE TargetSiteId=? COLLATE NOCASE AND RequestedAt>=? AND RequestedAt<?`,
		siteID, domain.FormatDbTime(lo), domain.FormatDbTime(start)).Scan(&earliest)
	if err != nil || !earliest.Valid {
		return start
	}
	if t := parseGooglePeriodTimePtr(earliest); t != nil && !t.Before(lo) && t.Before(start) {
		return *t
	}
	return start
}

// normalizeOpenGooglePeriodWindow 自愈历史或异常漂移导致的过宽未关闭周期（ResetAt - StartAt > duration + 120s）。
func normalizeOpenGooglePeriodWindow(ctx context.Context, db *sql.DB, p *domain.GoogleQuotaPeriod, prevClosedEndAt *time.Time) {
	if p == nil || p.EndAt != nil || p.DurationSeconds <= 0 || p.DurationSeconds > periodMaxDurationSeconds {
		return
	}
	dur := time.Duration(p.DurationSeconds * float64(time.Second))
	if p.ResetAt.Sub(p.StartAt.Time) <= dur+periodToleranceSeconds*time.Second {
		return
	}
	repaired := p.ResetAt.Add(-dur)
	if prevClosedEndAt != nil && repaired.Before(*prevClosedEndAt) {
		repaired = *prevClosedEndAt
	}
	repaired = snapGoogleStartWithGrace(ctx, db, p.SiteId, repaired, prevClosedEndAt)
	p.StartAt = domain.NewDbTime(repaired)
}

func loadOpenGooglePeriod(ctx context.Context, db *sql.DB, accountID, windowID string) (*domain.GoogleQuotaPeriod, error) {
	row := db.QueryRowContext(ctx, `SELECT `+googlePeriodColumns+`
		FROM GoogleQuotaPeriods WHERE AccountId=? COLLATE NOCASE AND WindowId=? AND EndAt IS NULL ORDER BY LastObservedAt DESC LIMIT 1`,
		accountID, windowID)
	p, err := scanGooglePeriod(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

func loadPrevClosedGoogleEndAt(ctx context.Context, db *sql.DB, accountID, windowID, excludeID string) (*time.Time, error) {
	var raw sql.NullString
	var err error
	if excludeID != "" {
		err = db.QueryRowContext(ctx,
			`SELECT MAX(EndAt) FROM GoogleQuotaPeriods WHERE AccountId=? COLLATE NOCASE AND WindowId=? AND EndAt IS NOT NULL AND Id<>? COLLATE NOCASE`,
			accountID, windowID, excludeID).Scan(&raw)
	} else {
		err = db.QueryRowContext(ctx,
			`SELECT MAX(EndAt) FROM GoogleQuotaPeriods WHERE AccountId=? COLLATE NOCASE AND WindowId=? AND EndAt IS NOT NULL`,
			accountID, windowID).Scan(&raw)
	}
	if err != nil {
		return nil, err
	}
	return parseGooglePeriodTimePtr(raw), nil
}

// ListGooglePeriods 列出某 Google 账号全部或单窗口周期（按窗口与起点升序）。
func ListGooglePeriods(ctx context.Context, db *sql.DB, accountID, windowID string) ([]*domain.GoogleQuotaPeriod, error) {
	q := `SELECT ` + googlePeriodColumns + ` FROM GoogleQuotaPeriods WHERE AccountId=? COLLATE NOCASE`
	args := []any{accountID}
	if windowID != "" {
		q += ` AND WindowId=?`
		args = append(args, windowID)
	}
	q += ` ORDER BY WindowId, StartAt, FirstObservedAt`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*domain.GoogleQuotaPeriod
	for rows.Next() {
		p, err := scanGooglePeriod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func listRecentGooglePeriods(ctx context.Context, db *sql.DB, accountID string, limit int) ([]*domain.GoogleQuotaPeriod, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT `+googlePeriodColumns+` FROM GoogleQuotaPeriods WHERE AccountId=? COLLATE NOCASE ORDER BY LastObservedAt DESC LIMIT ?`,
		accountID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*domain.GoogleQuotaPeriod
	for rows.Next() {
		p, err := scanGooglePeriod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// buildSnapshotFallbackPeriods 当库内尚无当前活动窗口的 GoogleQuotaPeriods 行时（例如刚升级或尚未再次触发在线刷新），
// 只读解析 GoogleAccounts.LastQuotaRawJson 构造活动周期并实时聚合 ProxyUsageLogs，不发起任何上游网络请求。
func buildSnapshotFallbackPeriods(ctx context.Context, db *sql.DB, acct *domain.GoogleAccount, existing []*domain.GoogleQuotaPeriod, now time.Time) []*domain.GoogleQuotaPeriod {
	if acct == nil || isEmptyPtr(acct.LastQuotaRawJson) || strings.TrimSpace(acct.LinkedSiteId) == "" {
		return nil
	}
	hasActive := map[string]bool{}
	for _, p := range existing {
		if p.EndAt == nil && p.ResetAt.After(now) {
			hasActive[strings.ToLower(p.WindowId)] = true
		}
	}
	observedAt := now
	if acct.LastQuotaCheckedAt != nil && !acct.LastQuotaCheckedAt.IsZero() {
		observedAt = acct.LastQuotaCheckedAt.Time
	}
	windows := ParseAt(deref(acct.LastQuotaRawJson), now)
	var extra []*domain.GoogleQuotaPeriod
	for _, w := range windows {
		if !IsTrackedQuotaWindow(w.Id) || w.ResetAtUtc == nil || w.LimitWindowSeconds == nil {
			continue
		}
		if hasActive[strings.ToLower(w.Id)] {
			continue
		}
		duration := *w.LimitWindowSeconds
		if duration <= 0 || duration > periodMaxDurationSeconds {
			continue
		}
		reset := *w.ResetAtUtc
		if !reset.After(now) {
			continue
		}
		if reset.Sub(observedAt).Seconds() > duration+periodToleranceSeconds {
			continue
		}
		prevClosedEndAt, _ := loadPrevClosedGoogleEndAt(ctx, db, acct.Id, w.Id, "")
		inferredStart := reset.Add(-time.Duration(duration * float64(time.Second)))
		start := clampPeriodStart(inferredStart, now, prevClosedEndAt)
		start = snapGoogleStartWithGrace(ctx, db, acct.LinkedSiteId, start, prevClosedEndAt)
		used := w.UsedPercent
		extra = append(extra, &domain.GoogleQuotaPeriod{
			Id:                "snapshot-" + strings.ToLower(acct.Id) + "-" + strings.ToLower(w.Id),
			AccountId:         acct.Id,
			SiteId:            acct.LinkedSiteId,
			WindowId:          w.Id,
			Label:             w.Label,
			DurationSeconds:   duration,
			StartAt:           domain.NewDbTime(start),
			ResetAt:           domain.NewDbTime(reset),
			BoundaryUncertain: false,
			FirstObservedAt:   domain.NewDbTime(observedAt),
			LastObservedAt:    domain.NewDbTime(observedAt),
			UsedPercent:       &used,
		})
	}
	return extra
}

type periodRowScanner interface{ Scan(dest ...any) error }

func scanGooglePeriod(rs periodRowScanner) (*domain.GoogleQuotaPeriod, error) {
	p := &domain.GoogleQuotaPeriod{}
	var endAt, lastUsage, models sql.NullString
	var used sql.NullFloat64
	var cost decimal.NullDecimal
	var success, unpriced sql.NullInt64
	if err := rs.Scan(&p.Id, &p.AccountId, &p.SiteId, &p.WindowId, &p.Label, &p.DurationSeconds, &p.StartAt, &p.ResetAt, &endAt,
		&p.BoundaryUncertain, &p.FirstObservedAt, &p.LastObservedAt, &used, &p.InputTokens, &p.CachedTokens, &p.OutputTokens, &p.RequestCount,
		&success, &lastUsage, &p.UnknownCount, &cost, &unpriced, &models, &p.AggregatedAt); err != nil {
		return nil, err
	}
	p.EndAt = parseGoogleDbTimePtr(endAt)
	p.UsedPercent = nullFloatPtr(used)
	p.SuccessCount = nullInt64Ptr(success)
	p.LastUsageAt = parseGoogleDbTimePtr(lastUsage)
	p.EstimatedCostUsd = nullDecimalPtr(cost)
	p.UnpricedCount = nullInt64Ptr(unpriced)
	p.ModelsJson = nullStrPtr(models)
	return p, nil
}

func updateGooglePeriod(ctx context.Context, db *sql.DB, p *domain.GoogleQuotaPeriod) error {
	_, err := db.ExecContext(ctx, `UPDATE GoogleQuotaPeriods SET AccountId=?, SiteId=?, WindowId=?, Label=?, DurationSeconds=?, StartAt=?, ResetAt=?, EndAt=?,
		BoundaryUncertain=?, FirstObservedAt=?, LastObservedAt=?, UsedPercent=?,
		InputTokens=?, CachedTokens=?, OutputTokens=?, RequestCount=?, SuccessCount=?, LastUsageAt=?, UnknownCount=?,
		EstimatedCostUsd=?, UnpricedCount=?, ModelsJson=?, AggregatedAt=? WHERE Id=? COLLATE NOCASE`,
		p.AccountId, p.SiteId, p.WindowId, p.Label, p.DurationSeconds, periodTimeArg(p.StartAt), periodTimeArg(p.ResetAt), periodTimePtrArg(p.EndAt),
		boolToInt(p.BoundaryUncertain), periodTimeArg(p.FirstObservedAt), periodTimeArg(p.LastObservedAt), periodFloatArg(p.UsedPercent),
		p.InputTokens, p.CachedTokens, p.OutputTokens, p.RequestCount, p.SuccessCount, periodTimePtrArg(p.LastUsageAt), p.UnknownCount,
		periodDecimalArg(p.EstimatedCostUsd), p.UnpricedCount, p.ModelsJson, periodTimeArg(p.AggregatedAt), p.Id)
	return err
}

// AggregateGooglePeriodAtObservation 按观测时刻截取本周期日志用于推算参考基准。
func AggregateGooglePeriodAtObservation(ctx context.Context, db *sql.DB, p *domain.GoogleQuotaPeriod, now time.Time, pricing PeriodPricing) (*domain.GoogleQuotaPeriod, error) {
	if p.EndAt != nil || !p.LastObservedAt.After(p.StartAt.Time) ||
		p.LastObservedAt.After(now) || !p.LastObservedAt.Before(p.ResetAt.Time) {
		return nil, nil
	}
	snapshot := &domain.GoogleQuotaPeriod{
		SiteId: p.SiteId, StartAt: p.StartAt, ResetAt: p.ResetAt,
		EndAt: toDbTimePtr(p.LastObservedAt.Time),
	}
	if err := aggregateGooglePeriod(ctx, db, snapshot, now, pricing); err != nil {
		return nil, err
	}
	return snapshot, nil
}

// AggregateGooglePeriod 对已加载周期实时聚合 ProxyUsageLogs。
func AggregateGooglePeriod(ctx context.Context, db *sql.DB, p *domain.GoogleQuotaPeriod, now time.Time, pricing PeriodPricing) error {
	return aggregateGooglePeriod(ctx, db, p, now, pricing)
}

func aggregateGooglePeriod(ctx context.Context, db *sql.DB, p *domain.GoogleQuotaPeriod, now time.Time, pricing PeriodPricing) error {
	end := now
	if p.EndAt != nil {
		end = p.EndAt.Time
	} else if p.ResetAt.Before(now) {
		end = p.ResetAt.Time
	}
	rows, err := db.QueryContext(ctx, `SELECT COALESCE(AttemptedModel, ''), RequestedAt, COALESCE(InputTokens, 0), COALESCE(CachedTokens, 0), COALESCE(OutputTokens, 0), COALESCE(TotalTokens, 0), COALESCE(Status, '')
		FROM ProxyUsageLogs WHERE TargetSiteId=? COLLATE NOCASE AND RequestedAt>=? AND RequestedAt<?`,
		p.SiteId, periodTimeArg(p.StartAt), domain.FormatDbTime(end))
	if err != nil {
		return err
	}
	defer rows.Close()
	type usageRow struct {
		model                  string
		requestedAt            time.Time
		in, cached, out, total int64
		status                 string
	}
	var all []usageRow
	for rows.Next() {
		var r usageRow
		var requestedAt sql.NullString
		if err := rows.Scan(&r.model, &requestedAt, &r.in, &r.cached, &r.out, &r.total, &r.status); err != nil {
			return err
		}
		if t := parseGooglePeriodTimePtr(requestedAt); t != nil {
			r.requestedAt = *t
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	p.InputTokens, p.CachedTokens, p.OutputTokens = 0, 0, 0
	p.RequestCount = len(all)
	success := 0
	p.UnknownCount = 0
	var lastUsage *time.Time
	costs := make([]*decimal.Decimal, len(all))
	for i, r := range all {
		p.InputTokens += r.in
		p.CachedTokens += r.cached
		p.OutputTokens += r.out
		if r.status == "success" {
			success++
		}
		if r.total == 0 {
			p.UnknownCount++
		} else if pricing != nil {
			costs[i] = pricing.CostUsdOrNull(r.model, r.requestedAt, r.in, r.cached, r.out)
		}
		if lastUsage == nil || r.requestedAt.After(*lastUsage) {
			t := r.requestedAt
			lastUsage = &t
		}
	}
	p.SuccessCount = &success
	p.LastUsageAt = nil
	if lastUsage != nil {
		p.LastUsageAt = toDbTimePtr(*lastUsage)
	}
	if pricing != nil {
		known, unpriced := 0, 0
		sum := decimal.Zero
		for i, r := range all {
			if r.total == 0 {
				continue
			}
			known++
			if costs[i] == nil {
				unpriced++
				continue
			}
			if sum, err = decimal.Add(sum, *costs[i]); err != nil {
				return err
			}
		}
		p.UnpricedCount = &unpriced
		p.EstimatedCostUsd = nil
		if !(unpriced > 0 && unpriced == known) {
			p.EstimatedCostUsd = &sum
		}
	}
	type modelAgg struct {
		model                  string
		requests               int
		total, in, cached, out int64
		unknown, unpriced      int
		sum                    decimal.Decimal
		hasPriced              bool
	}
	order := []string{}
	byModel := map[string]*modelAgg{}
	for i, r := range all {
		m, ok := byModel[r.model]
		if !ok {
			m = &modelAgg{model: r.model}
			byModel[r.model] = m
			order = append(order, r.model)
		}
		m.requests++
		m.total += r.total
		m.in += r.in
		m.cached += r.cached
		m.out += r.out
		if r.total == 0 {
			m.unknown++
		} else if pricing != nil {
			if costs[i] == nil {
				m.unpriced++
			} else {
				if m.sum, err = decimal.Add(m.sum, *costs[i]); err != nil {
					return err
				}
				m.hasPriced = true
			}
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return byModel[order[i]].total > byModel[order[j]].total })
	models := make([]periodModelUsage, 0, len(order))
	for _, key := range order {
		m := byModel[key]
		entry := periodModelUsage{
			Model: m.model, Requests: m.requests, TotalTokens: m.total,
			InputTokens: m.in, CachedTokens: m.cached, OutputTokens: m.out,
			UnknownCount: m.unknown,
		}
		if pricing != nil {
			entry.UnpricedCount = &m.unpriced
			if m.hasPriced {
				entry.EstimatedCostUsd = &m.sum
			}
		}
		models = append(models, entry)
	}
	raw, err := json.Marshal(models)
	if err != nil {
		return err
	}
	s := string(raw)
	p.ModelsJson = &s
	p.AggregatedAt = domain.NewDbTime(now)
	return nil
}

// ---- 辅助函数 ----

func abs64(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func toDbTimePtr(t time.Time) *domain.DbTime { d := domain.NewDbTime(t); return &d }

func periodTimeArg(t domain.DbTime) any { return domain.FormatDbTime(t.Time) }

func periodTimePtrArg(t *domain.DbTime) any {
	if t == nil {
		return nil
	}
	return domain.FormatDbTime(t.Time)
}

func periodFloatArg(f *float64) any {
	if f == nil {
		return nil
	}
	return *f
}

func periodDecimalArg(d *decimal.Decimal) any {
	if d == nil {
		return nil
	}
	return *d
}

func nullDecimalPtr(n decimal.NullDecimal) *decimal.Decimal {
	if !n.Valid {
		return nil
	}
	v := n.Decimal
	return &v
}

func nullInt64Ptr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func nullFloatPtr(f sql.NullFloat64) *float64 {
	if !f.Valid {
		return nil
	}
	v := f.Float64
	return &v
}

func parseGooglePeriodTimePtr(v sql.NullString) *time.Time {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	dt, err := domain.ParseDbStoredText(v.String)
	if err != nil {
		return nil
	}
	t := dt.Time
	return &t
}

func parseGoogleDbTimePtr(v sql.NullString) *domain.DbTime {
	t := parseGooglePeriodTimePtr(v)
	if t == nil {
		return nil
	}
	return toDbTimePtr(*t)
}

func totalTokensForPeriod(p *domain.GoogleQuotaPeriod) int64 {
	base := p.InputTokens + p.CachedTokens + p.OutputTokens
	if p.ModelsJson == nil || *p.ModelsJson == "" {
		return base
	}
	var models []periodModelUsage
	if json.Unmarshal([]byte(*p.ModelsJson), &models) != nil {
		return base
	}
	var sum int64
	for _, m := range models {
		sum += m.TotalTokens
	}
	if sum > base {
		return sum
	}
	return base
}
