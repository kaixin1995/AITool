package codex

// Codex 额度周期历史（对齐 .NET CodexQuotaPeriodService / CodexQuotaPeriodHistory）。
// 观察额度窗口 → 开/续/关周期行（CodexQuotaPeriods），并用用量日志聚合每周期消耗。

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

// 周期窗口上限：只跟踪 ≤1 年的窗口；相对倒计时抖动容差；空闲漂移判定用到的常量。
const (
	periodMaxDurationSeconds = 31536000
	periodToleranceSeconds   = 120
	periodStartGrace         = 30 * time.Second
	// periodMaxObservationGap 关联修复时允许的最大观测间隔。
	periodMaxObservationGap = 2 * time.Hour
)

// IsGeneralWindow 是否为通用额度窗口（进入周期历史跟踪；代码审查/附加速率限制不跟踪）。
func IsGeneralWindow(id string) bool {
	switch id {
	case "five-hour", "weekly", "monthly", "window-1", "window-2":
		return true
	}
	return false
}

// PreviousPeriodLinks 对齐 .NET CodexQuotaPeriodHistory.PreviousPeriodLinks：
// 当前滑动窗口与「空闲碎片」序列之前的那个周期关联（修复空闲倒计时导致的周期断裂）。
// 单个碎片或缺失历史段不足以作为修复关联的证据。
func PreviousPeriodLinks(periods []domain.CodexQuotaPeriod) map[string]string {
	links := map[string]string{}
	type groupKey struct {
		account, site, window string
		duration              float64
	}
	groups := map[groupKey][]domain.CodexQuotaPeriod{}
	for _, p := range periods {
		k := groupKey{strings.ToLower(p.AccountId), strings.ToLower(p.SiteId), p.WindowId, p.DurationSeconds}
		groups[k] = append(groups[k], p)
	}
	for _, group := range groups {
		ordered := append([]domain.CodexQuotaPeriod(nil), group...)
		sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].StartAt.Before(ordered[j].StartAt.Time) })
		for index, current := range ordered {
			if current.EndAt != nil || !hasSlidingCurrent(current) {
				continue
			}
			first := current
			fragments := 0
			previousIndex := index - 1
			for previousIndex >= 0 {
				candidate := ordered[previousIndex]
				if !isIdleFragment(candidate) || !periodClose(candidate.EndAt.Time, first.StartAt.Time) {
					break
				}
				fragments++
				first = candidate
				previousIndex--
			}
			if fragments == 1 || previousIndex < 0 {
				continue
			}
			previous := ordered[previousIndex]
			if previous.EndAt == nil || !periodClose(previous.EndAt.Time, previous.ResetAt.Time) ||
				!previous.StartAt.Before(previous.EndAt.Time) {
				continue
			}
			end := previous.EndAt.Time
			gap := first.StartAt.Sub(end)
			span := current.FirstObservedAt.Sub(end)
			if gap < 0 || gap > periodMaxObservationGap || span <= 0 || span.Seconds() >= current.DurationSeconds {
				continue
			}
			links[strings.ToLower(current.Id)] = strings.ToLower(previous.Id)
		}
	}
	return links
}

func isIdleFragment(p domain.CodexQuotaPeriod) bool {
	if p.UsedPercent == nil || *p.UsedPercent != 0 || p.EndAt == nil {
		return false
	}
	end := p.EndAt.Time
	return hasSlidingStart(p) && p.StartAt.Before(end) && end.Before(p.ResetAt.Time) &&
		end.Sub(p.StartAt.Time) <= periodMaxObservationGap &&
		!p.FirstObservedAt.After(p.LastObservedAt.Time) && p.LastObservedAt.Before(end)
}

func hasSlidingStart(p domain.CodexQuotaPeriod) bool {
	if !p.BoundaryUncertain || p.DurationSeconds <= 0 || p.DurationSeconds > periodMaxDurationSeconds {
		return false
	}
	first := p.FirstObservedAt.Time
	return periodClose(p.StartAt.Time, first) &&
		periodClose(p.ResetAt.Add(-time.Duration(p.DurationSeconds*float64(time.Second))), first)
}

func hasSlidingCurrent(p domain.CodexQuotaPeriod) bool {
	if !p.BoundaryUncertain || p.DurationSeconds <= 0 || p.DurationSeconds > periodMaxDurationSeconds ||
		!periodClose(p.StartAt.Time, p.FirstObservedAt.Time) || p.LastObservedAt.Before(p.FirstObservedAt.Time) {
		return false
	}
	// 修复后的观察者保留首次观测时刻，而空闲重置持续前移。
	inferredStart := p.ResetAt.Add(-time.Duration(p.DurationSeconds * float64(time.Second)))
	tol := periodToleranceSeconds * time.Second
	return !inferredStart.Before(p.FirstObservedAt.Add(-tol)) && !inferredStart.After(p.LastObservedAt.Add(tol))
}

func periodClose(a, b time.Time) bool {
	d := a.Sub(b)
	if d < 0 {
		d = -d
	}
	return d <= periodToleranceSeconds*time.Second
}

// PeriodPricing 对齐 .NET IModelPricingService 中周期聚合用到的子集
// （*pricing.Service 的 CostUsdOrNull 结构化满足，无需相互导入）：
// 返回 nil 表示该模型在该时刻无价格（计入未计价）。
type PeriodPricing interface {
	CostUsdOrNull(modelName string, requestedAt time.Time, inputTokens, cachedTokens, outputTokens int64) *decimal.Decimal
}

// periodModelUsage ModelsJson 数组元素（字段名与序对齐 .NET 匿名对象）。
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

// ObserveQuotaPeriods 对齐 .NET ObserveAsync：对每个通用窗口做一次周期观察。
// observedAt 为本次额度查询时刻。pricing 为 nil 时不估算成本（成本相关列保持原值/NULL）。
func ObserveQuotaPeriods(ctx context.Context, db *sql.DB, accountID, siteID string, info *QuotaInfo, observedAt time.Time, pricing PeriodPricing) error {
	for _, w := range info.Windows {
		if !IsGeneralWindow(w.ID) || w.ResetAtUTC == nil || w.LimitWindowSeconds == nil {
			continue
		}
		duration := *w.LimitWindowSeconds
		if duration <= 0 || duration > periodMaxDurationSeconds {
			continue
		}
		reset := *w.ResetAtUTC
		if !reset.After(observedAt) {
			continue
		}
		// 未开始消耗的窗口可能返回「查询时间 + 完整窗口」；过长的不属于当前周期。
		if reset.Sub(observedAt).Seconds() > duration+periodToleranceSeconds {
			continue
		}
		if err := observeWindow(ctx, db, accountID, siteID, w, reset, duration, observedAt, pricing); err != nil {
			return err
		}
	}
	return nil
}

func observeWindow(ctx context.Context, db *sql.DB, accountID, siteID string, w QuotaWindow, reset time.Time, duration float64, observedAt time.Time, pricing PeriodPricing) error {
	current, err := loadOpenPeriod(ctx, db, accountID, w.ID)
	if err != nil {
		return err
	}
	var excludeID string
	if current != nil {
		excludeID = current.Id
	}
	prevClosedEndAt, err := loadPrevClosedEndAt(ctx, db, accountID, w.ID, excludeID)
	if err != nil {
		return err
	}

	dur := time.Duration(duration * float64(time.Second))
	inferredStart := reset.Add(-dur)
	if current != nil {
		// 自愈历史漂移导致的过宽未关闭周期（如 5H 被拉成 8h20m、周被拉成 8d21h）。
		normalizeOpenPeriodWindow(ctx, db, current, prevClosedEndAt)
	}

	uncertainStart := false
	// 1. 纯空闲倒计时前移（0% → 0%，reset ≈ observedAt + duration）：同步前移 StartAt 与 ResetAt，避免窗口超长膨胀扫入旧周期日志。
	if current != nil && current.ResetAt.After(observedAt) &&
		abs64(current.DurationSeconds-duration) <= 1 && current.UsedPercent != nil && *current.UsedPercent == 0 &&
		w.UsedPercent != nil && *w.UsedPercent == 0 && reset.After(current.ResetAt.Time) &&
		abs64(inferredStart.Sub(observedAt).Seconds()) <= periodToleranceSeconds {
		start := clampPeriodStart(inferredStart, observedAt, prevClosedEndAt)
		current.StartAt = domain.NewDbTime(start)
		current.ResetAt = domain.NewDbTime(reset)
		current.BoundaryUncertain = true
	} else if current != nil && current.ResetAt.After(observedAt) &&
		abs64(current.DurationSeconds-duration) <= 1 && current.UsedPercent != nil && *current.UsedPercent == 0 &&
		w.UsedPercent != nil && *w.UsedPercent > 0 && reset.After(current.ResetAt.Time) &&
		!inferredStart.After(observedAt.Add(periodToleranceSeconds*time.Second)) &&
		!inferredStart.Before(current.StartAt.Add(-periodToleranceSeconds*time.Second)) {
		// 2. 空闲 → 激活首次使用（0% → >0%）：原地将窗口对齐至上游锁定的 [reset-duration, reset]，
		// 避免把首用至本次巡检期间的调用误关进旧 0% 空闲周期导致本周期少计。
		start := clampPeriodStart(inferredStart, observedAt, prevClosedEndAt)
		start = snapStartWithGrace(ctx, db, siteID, start, prevClosedEndAt)
		current.StartAt = domain.NewDbTime(start)
		current.ResetAt = domain.NewDbTime(reset)
		current.BoundaryUncertain = prevClosedEndAt != nil && inferredStart.Before(*prevClosedEndAt)
	}
	// 3. 相对倒计时可能有数秒抖动；真正重置、提前重置或周期长度变化时关旧开新。
	percentReset := current != nil && current.UsedPercent != nil && w.UsedPercent != nil && *current.UsedPercent-*w.UsedPercent >= 5
	if current != nil && (abs64(current.ResetAt.Sub(reset).Seconds()) > periodToleranceSeconds ||
		abs64(current.DurationSeconds-duration) > 1 || percentReset) {
		var endAt time.Time
		if !current.ResetAt.After(observedAt) {
			endAt = current.ResetAt.Time
		} else {
			endAt = observedAt
		}
		current.EndAt = dbTimePtr(endAt)
		earlyClose := current.ResetAt.After(observedAt)
		overlapped := inferredStart.Before(endAt.Add(-periodToleranceSeconds * time.Second))
		uncertainStart = earlyClose || overlapped
		current.BoundaryUncertain = current.BoundaryUncertain || earlyClose
		if err := aggregatePeriod(ctx, db, current, observedAt, pricing); err != nil {
			return err
		}
		if err := updatePeriod(ctx, db, current); err != nil {
			return err
		}
		prevClosedEndAt = &endAt
		current = nil
	}
	if current == nil {
		start := clampPeriodStart(inferredStart, observedAt, prevClosedEndAt)
		if !uncertainStart || prevClosedEndAt == nil || !inferredStart.Before(*prevClosedEndAt) {
			start = snapStartWithGrace(ctx, db, siteID, start, prevClosedEndAt)
		}
		current = &domain.CodexQuotaPeriod{
			Id: newGUIDD(), AccountId: accountID, SiteId: siteID, WindowId: w.ID,
			DurationSeconds: duration, StartAt: domain.NewDbTime(start), ResetAt: domain.NewDbTime(reset),
			FirstObservedAt: domain.NewDbTime(observedAt), LastObservedAt: domain.NewDbTime(observedAt),
			BoundaryUncertain: uncertainStart, Label: w.Label, UsedPercent: w.UsedPercent,
		}
		if err := aggregatePeriod(ctx, db, current, observedAt, pricing); err != nil {
			return err
		}
		// 24 列全部按聚合结果写入（对齐 .NET Insertable(current)）。
		_, err := db.ExecContext(ctx, `INSERT INTO CodexQuotaPeriods (`+periodColumns+`)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			current.Id, current.AccountId, current.SiteId, current.WindowId, current.Label, current.DurationSeconds,
			timeArgDb(current.StartAt), timeArgDb(current.ResetAt), timeArgPtrDb(current.EndAt), boolToInt(current.BoundaryUncertain),
			timeArgDb(current.FirstObservedAt), timeArgDb(current.LastObservedAt), floatArg(current.UsedPercent),
			current.InputTokens, current.CachedTokens, current.OutputTokens, current.RequestCount,
			current.SuccessCount, timeArgPtrDb(current.LastUsageAt), current.UnknownCount,
			decimalArg(current.EstimatedCostUsd), current.UnpricedCount, current.ModelsJson, timeArgDb(current.AggregatedAt))
		return err
	}
	current.LastObservedAt = domain.NewDbTime(observedAt)
	current.Label = w.Label
	current.UsedPercent = w.UsedPercent
	if err := aggregatePeriod(ctx, db, current, observedAt, pricing); err != nil {
		return err
	}
	return updatePeriod(ctx, db, current)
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

// snapStartWithGrace 容忍上游 reset_at 与首条触发请求间 ≤30s 时钟/记账偏移；绝不越过上一已关闭周期 EndAt。
func snapStartWithGrace(ctx context.Context, db *sql.DB, siteID string, start time.Time, minBound *time.Time) time.Time {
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
	if t := parseTimePtr(earliest); t != nil && !t.Before(lo) && t.Before(start) {
		return *t
	}
	return start
}

// normalizeOpenPeriodWindow 自愈历史漂移导致的过宽未关闭周期（ResetAt - StartAt > duration + 120s）。
func normalizeOpenPeriodWindow(ctx context.Context, db *sql.DB, p *domain.CodexQuotaPeriod, prevClosedEndAt *time.Time) {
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
	repaired = snapStartWithGrace(ctx, db, p.SiteId, repaired, prevClosedEndAt)
	p.StartAt = domain.NewDbTime(repaired)
}

func loadPrevClosedEndAt(ctx context.Context, db *sql.DB, accountID, windowID, excludeID string) (*time.Time, error) {
	var raw sql.NullString
	var err error
	if excludeID != "" {
		err = db.QueryRowContext(ctx,
			`SELECT MAX(EndAt) FROM CodexQuotaPeriods WHERE AccountId=? COLLATE NOCASE AND WindowId=? AND EndAt IS NOT NULL AND Id<>? COLLATE NOCASE`,
			accountID, windowID, excludeID).Scan(&raw)
	} else {
		err = db.QueryRowContext(ctx,
			`SELECT MAX(EndAt) FROM CodexQuotaPeriods WHERE AccountId=? COLLATE NOCASE AND WindowId=? AND EndAt IS NOT NULL`,
			accountID, windowID).Scan(&raw)
	}
	if err != nil {
		return nil, err
	}
	return parseTimePtr(raw), nil
}

// buildCodexSnapshotFallbackPeriods 当库内缺失当前活动窗口的 CodexQuotaPeriods 行时，
// 只读解析 LastQuotaRawJson 构造活动周期以便即时展示，不发起上游网络请求。
func buildCodexSnapshotFallbackPeriods(ctx context.Context, db *sql.DB, acct *domain.CodexAccount, existing []*domain.CodexQuotaPeriod, now time.Time) []*domain.CodexQuotaPeriod {
	if acct == nil || isBlank(acct.LastQuotaRawJson) || strings.TrimSpace(acct.LinkedSiteId) == "" {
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
	info := ParseCachedQuota(*acct.LastQuotaRawJson, &observedAt)
	if info == nil {
		return nil
	}
	var extra []*domain.CodexQuotaPeriod
	for _, w := range info.Windows {
		if !IsGeneralWindow(w.ID) || w.ResetAtUTC == nil || w.LimitWindowSeconds == nil {
			continue
		}
		if hasActive[strings.ToLower(w.ID)] {
			continue
		}
		duration := *w.LimitWindowSeconds
		if duration <= 0 || duration > periodMaxDurationSeconds {
			continue
		}
		reset := *w.ResetAtUTC
		if !reset.After(now) {
			continue
		}
		if reset.Sub(observedAt).Seconds() > duration+periodToleranceSeconds {
			continue
		}
		prevClosedEndAt, _ := loadPrevClosedEndAt(ctx, db, acct.Id, w.ID, "")
		inferredStart := reset.Add(-time.Duration(duration * float64(time.Second)))
		start := clampPeriodStart(inferredStart, now, prevClosedEndAt)
		start = snapStartWithGrace(ctx, db, acct.LinkedSiteId, start, prevClosedEndAt)
		extra = append(extra, &domain.CodexQuotaPeriod{
			Id:                "snapshot-" + strings.ToLower(acct.Id) + "-" + strings.ToLower(w.ID),
			AccountId:         acct.Id,
			SiteId:            acct.LinkedSiteId,
			WindowId:          w.ID,
			Label:             w.Label,
			DurationSeconds:   duration,
			StartAt:           domain.NewDbTime(start),
			ResetAt:           domain.NewDbTime(reset),
			BoundaryUncertain: false,
			FirstObservedAt:   domain.NewDbTime(observedAt),
			LastObservedAt:    domain.NewDbTime(observedAt),
			UsedPercent:       w.UsedPercent,
		})
	}
	return extra
}

func totalTokensForPeriod(p *domain.CodexQuotaPeriod) int64 {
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

const periodColumns = `Id, AccountId, SiteId, WindowId, Label, DurationSeconds, StartAt, ResetAt, EndAt,
	BoundaryUncertain, FirstObservedAt, LastObservedAt, UsedPercent, InputTokens, CachedTokens, OutputTokens, RequestCount,
	SuccessCount, LastUsageAt, UnknownCount, EstimatedCostUsd, UnpricedCount, ModelsJson, AggregatedAt`

// loadOpenPeriod 该账号+窗口最新一条未结束的周期（对齐 .NET Where EndAt==null OrderBy LastObservedAt desc First）。
func loadOpenPeriod(ctx context.Context, db *sql.DB, accountID, windowID string) (*domain.CodexQuotaPeriod, error) {
	row := db.QueryRowContext(ctx, `SELECT `+periodColumns+`
		FROM CodexQuotaPeriods WHERE AccountId=? COLLATE NOCASE AND WindowId=? AND EndAt IS NULL ORDER BY LastObservedAt DESC LIMIT 1`,
		accountID, windowID)
	p, err := scanPeriod(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// ListPeriods 某账号全部周期（按窗口、起始时间升序；windowID 为空 = 全部窗口）。
func ListPeriods(ctx context.Context, db *sql.DB, accountID, windowID string) ([]*domain.CodexQuotaPeriod, error) {
	q := `SELECT ` + periodColumns + ` FROM CodexQuotaPeriods WHERE AccountId=? COLLATE NOCASE`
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
	var out []*domain.CodexQuotaPeriod
	for rows.Next() {
		p, err := scanPeriod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// listRecentPeriods 最近观测的周期（管理端点：按 LastObservedAt 降序取前 limit 条）。
func listRecentPeriods(ctx context.Context, db *sql.DB, accountID string, limit int) ([]*domain.CodexQuotaPeriod, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+periodColumns+` FROM CodexQuotaPeriods WHERE AccountId=? COLLATE NOCASE ORDER BY LastObservedAt DESC LIMIT ?`,
		accountID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*domain.CodexQuotaPeriod
	for rows.Next() {
		p, err := scanPeriod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

type rowScanner interface{ Scan(dest ...any) error }

func scanPeriod(rs rowScanner) (*domain.CodexQuotaPeriod, error) {
	p := &domain.CodexQuotaPeriod{}
	var endAt, lastUsage, models sql.NullString
	var used sql.NullFloat64
	var cost decimal.NullDecimal
	var success, unpriced sql.NullInt64
	if err := rs.Scan(&p.Id, &p.AccountId, &p.SiteId, &p.WindowId, &p.Label, &p.DurationSeconds, &p.StartAt, &p.ResetAt, &endAt,
		&p.BoundaryUncertain, &p.FirstObservedAt, &p.LastObservedAt, &used, &p.InputTokens, &p.CachedTokens, &p.OutputTokens, &p.RequestCount,
		&success, &lastUsage, &p.UnknownCount, &cost, &unpriced, &models, &p.AggregatedAt); err != nil {
		return nil, err
	}
	p.EndAt = parseDbTimePtr(endAt)
	p.UsedPercent = floatPtr(used)
	p.SuccessCount = intPtr(success)
	p.LastUsageAt = parseDbTimePtr(lastUsage)
	p.EstimatedCostUsd = decimalPtr(cost)
	p.UnpricedCount = intPtr(unpriced)
	p.ModelsJson = nullStrPtr(models)
	return p, nil
}

// updatePeriod 整行回写（对齐 .NET Updateable(current) 全列更新；主键除外）。
func updatePeriod(ctx context.Context, db *sql.DB, p *domain.CodexQuotaPeriod) error {
	_, err := db.ExecContext(ctx, `UPDATE CodexQuotaPeriods SET AccountId=?, SiteId=?, WindowId=?, Label=?, DurationSeconds=?, StartAt=?, ResetAt=?, EndAt=?,
		BoundaryUncertain=?, FirstObservedAt=?, LastObservedAt=?, UsedPercent=?,
		InputTokens=?, CachedTokens=?, OutputTokens=?, RequestCount=?, SuccessCount=?, LastUsageAt=?, UnknownCount=?,
		EstimatedCostUsd=?, UnpricedCount=?, ModelsJson=?, AggregatedAt=? WHERE Id=? COLLATE NOCASE`,
		p.AccountId, p.SiteId, p.WindowId, p.Label, p.DurationSeconds, timeArgDb(p.StartAt), timeArgDb(p.ResetAt), timeArgPtrDb(p.EndAt),
		boolToInt(p.BoundaryUncertain), timeArgDb(p.FirstObservedAt), timeArgDb(p.LastObservedAt), floatArg(p.UsedPercent),
		p.InputTokens, p.CachedTokens, p.OutputTokens, p.RequestCount, p.SuccessCount, timeArgPtrDb(p.LastUsageAt), p.UnknownCount,
		decimalArg(p.EstimatedCostUsd), p.UnpricedCount, p.ModelsJson, timeArgDb(p.AggregatedAt), p.Id)
	return err
}

// AggregateAtObservation 对齐 .NET AggregateAtObservationAsync：按额度观测时刻截取同一周期的调用日志，
// 供比例估算使用，不改变保存的周期快照。返回 nil 表示不适用。
func AggregateAtObservation(ctx context.Context, db *sql.DB, p *domain.CodexQuotaPeriod, now time.Time, pricing PeriodPricing) (*domain.CodexQuotaPeriod, error) {
	if p.EndAt != nil || !p.LastObservedAt.After(p.StartAt.Time) ||
		p.LastObservedAt.After(now) || !p.LastObservedAt.Before(p.ResetAt.Time) {
		return nil, nil
	}
	snapshot := &domain.CodexQuotaPeriod{
		SiteId: p.SiteId, StartAt: p.StartAt, ResetAt: p.ResetAt,
		EndAt: dbTimePtr(p.LastObservedAt.Time),
	}
	if err := aggregatePeriod(ctx, db, snapshot, now, pricing); err != nil {
		return nil, err
	}
	return snapshot, nil
}

// AggregatePeriod 对已加载的周期重新聚合用量日志（调用方负责后续落盘）。
func AggregatePeriod(ctx context.Context, db *sql.DB, p *domain.CodexQuotaPeriod, now time.Time, pricing PeriodPricing) error {
	return aggregatePeriod(ctx, db, p, now, pricing)
}

// aggregatePeriod 对齐 .NET AggregateAsync：用周期区间内的用量日志汇总消耗与按模型分布。
// end = EndAt ?? (ResetAt < now ? ResetAt : now)。
// pricing 为 nil 时不动成本列（对齐 .NET pricing 缺省时保留已加载值/新建为 NULL）。
func aggregatePeriod(ctx context.Context, db *sql.DB, p *domain.CodexQuotaPeriod, now time.Time, pricing PeriodPricing) error {
	end := now
	if p.EndAt != nil {
		end = p.EndAt.Time
	} else if p.ResetAt.Before(now) {
		end = p.ResetAt.Time
	}
	rows, err := db.QueryContext(ctx, `SELECT COALESCE(AttemptedModel, ''), RequestedAt, COALESCE(InputTokens, 0), COALESCE(CachedTokens, 0), COALESCE(OutputTokens, 0), COALESCE(TotalTokens, 0), COALESCE(Status, '')
		FROM ProxyUsageLogs WHERE TargetSiteId=? COLLATE NOCASE AND RequestedAt>=? AND RequestedAt<?`, p.SiteId, timeArgDb(p.StartAt), domain.FormatDbTime(end))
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
		if t := parseTimePtr(requestedAt); t != nil {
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
	// 对齐 .NET pricedRows：TotalTokens==0 的行恒不计价。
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
		p.LastUsageAt = dbTimePtr(*lastUsage)
	}
	if pricing != nil {
		// 有用量的行里：全部无价 → 总成本 NULL；否则按有价行求和（无价行按 0）。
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
	// 按模型汇总（字段序对齐 .NET 匿名对象序列化）。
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

// ---- 小工具 ----

func abs64(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func dbTimePtr(t time.Time) *domain.DbTime { d := domain.NewDbTime(t); return &d }

func timeArgDb(t domain.DbTime) any { return domain.FormatDbTime(t.Time) }
func timeArgPtrDb(t *domain.DbTime) any {
	if t == nil {
		return nil
	}
	return domain.FormatDbTime(t.Time)
}
func floatArg(f *float64) any {
	if f == nil {
		return nil
	}
	return *f
}

// decimalArg 可空金额的 SQL 参数（nil → NULL；否则按文本绑定，对齐 .NET 的 decimal 绑定）。
func decimalArg(d *decimal.Decimal) any {
	if d == nil {
		return nil
	}
	return *d
}

func decimalPtr(n decimal.NullDecimal) *decimal.Decimal {
	if !n.Valid {
		return nil
	}
	v := n.Decimal
	return &v
}
func intPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func floatPtr(f sql.NullFloat64) *float64 {
	if !f.Valid {
		return nil
	}
	v := f.Float64
	return &v
}
