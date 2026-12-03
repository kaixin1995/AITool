package inspection

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	// LeaseDuration 单个恢复工人持有排程租约的最长时长（10 分钟防崩溃卡死）。
	LeaseDuration = 10 * time.Minute

	ticksPerSecond       int64 = 10_000_000
	unixToGregorianTicks int64 = 62_135_596_800 * ticksPerSecond
)

// IntervalSource 控制复查间隔（默认 40–60 分钟）与追赶错峰（默认 0–60 秒）。
type IntervalSource interface {
	NextInterval() time.Duration
	NextCatchUpDelay() time.Duration
}

// RandomIntervalSource 默认随机间隔生成器。
type RandomIntervalSource struct{}

func (RandomIntervalSource) NextInterval() time.Duration {
	// 40..60 分钟 = 2400..3600 秒
	sec := 2400 + randIntN(1201)
	return time.Duration(sec) * time.Second
}

func (RandomIntervalSource) NextCatchUpDelay() time.Duration {
	sec := randIntN(61)
	return time.Duration(sec) * time.Second
}

func randIntN(n int) int {
	if n <= 1 {
		return 0
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return int(binary.LittleEndian.Uint32(b[:]) % uint32(n))
}

// ScheduleInfo 已落库的复查日程快照。
type ScheduleInfo struct {
	ProviderKey      string
	AccountID        string
	NextCheckAt      time.Time
	Generation       string
	LastResetCheckAt *time.Time
	IsLeased         bool
}

// RecheckLease 工人持有的单次复查排他租约。
type RecheckLease struct {
	ProviderKey string
	AccountID   string
	Token       string
}

// RecheckObservation 在枚举账号之前捕获的排程代际映射（防止并发新建日程被误删）。
type RecheckObservation struct {
	ProviderKey string
	Generations map[string]string
}

// RecheckScheduleStore QuotaRecheckSchedules 持久化队列，同时实现 oauthcore.QuotaRecheckLease。
type RecheckScheduleStore struct {
	Writer    *sql.DB
	Reader    *sql.DB
	Intervals IntervalSource
	Now       func() time.Time
}

// NewRecheckScheduleStore 创建排程存储。
func NewRecheckScheduleStore(writer, reader *sql.DB, intervals IntervalSource) *RecheckScheduleStore {
	if intervals == nil {
		intervals = RandomIntervalSource{}
	}
	return &RecheckScheduleStore{
		Writer:    writer,
		Reader:    reader,
		Intervals: intervals,
		Now:       func() time.Time { return time.Now().UTC() },
	}
}

func (s *RecheckScheduleStore) nowUTC() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *RecheckScheduleStore) ValidateLease(ctx context.Context, providerKey, accountID, leaseToken string) (bool, error) {
	q := s.Reader
	if q == nil {
		q = s.Writer
	}
	return s.ValidateLeaseOn(ctx, q, providerKey, accountID, leaseToken)
}

// ValidateLeaseOn 在调用方提供的连接/事务上校验租约（供 StateWriter 在 BEGIN IMMEDIATE 内复用）。
func (s *RecheckScheduleStore) ValidateLeaseOn(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, providerKey, accountID, leaseToken string) (bool, error) {
	if q == nil || strings.TrimSpace(providerKey) == "" || strings.TrimSpace(leaseToken) == "" {
		return false, nil
	}
	nowTicks := toUtcTicks(s.nowUTC())
	var count int
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM QuotaRecheckSchedules WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE AND LeaseToken=? AND LeaseExpiresAtUtcTicks>?`,
		providerKey, accountID, leaseToken, nowTicks,
	).Scan(&count)
	return count > 0, err
}

func (s *RecheckScheduleStore) EnsureScheduled(ctx context.Context, providerKey, accountID string, lastQuotaSuccess *time.Time) error {
	if strings.TrimSpace(providerKey) == "" {
		return errors.New("providerKey is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.insertMissing(ctx, s.Writer, providerKey, accountID, lastQuotaSuccess, true)
}

func (s *RecheckScheduleStore) BeginReconciliation(ctx context.Context, providerKey string) (RecheckObservation, error) {
	if strings.TrimSpace(providerKey) == "" {
		return RecheckObservation{}, errors.New("providerKey is required")
	}
	rows, err := s.Reader.QueryContext(ctx,
		`SELECT AccountId, Generation FROM QuotaRecheckSchedules WHERE ProviderKey=?`, providerKey)
	if err != nil {
		return RecheckObservation{}, err
	}
	defer rows.Close()
	gens := map[string]string{}
	for rows.Next() {
		var id, gen string
		if err := rows.Scan(&id, &gen); err != nil {
			return RecheckObservation{}, err
		}
		gens[strings.ToLower(id)] = gen
	}
	return RecheckObservation{ProviderKey: providerKey, Generations: gens}, rows.Err()
}

func (s *RecheckScheduleStore) Reconcile(ctx context.Context, providerKey string, eligible []AccountTarget, obs *RecheckObservation) ([]ScheduleInfo, error) {
	if strings.TrimSpace(providerKey) == "" {
		return nil, errors.New("providerKey is required")
	}
	if obs == nil {
		obs = &RecheckObservation{ProviderKey: providerKey, Generations: map[string]string{}}
	} else if obs.ProviderKey != providerKey {
		return nil, errors.New("Observation belongs to a different provider.")
	}

	dedup := make([]AccountTarget, 0, len(eligible))
	idSet := map[string]bool{}
	for _, a := range eligible {
		k := strings.ToLower(a.AccountID)
		if !idSet[k] {
			idSet[k] = true
			dedup = append(dedup, a)
		}
	}

	existing, err := s.listSchedules(ctx, s.Reader, providerKey)
	if err != nil {
		return nil, err
	}
	byID := map[string]ScheduleInfo{}
	for _, row := range existing {
		byID[strings.ToLower(row.AccountID)] = row
	}
	var missing []AccountTarget
	for _, a := range dedup {
		if _, ok := byID[strings.ToLower(a.AccountID)]; !ok {
			missing = append(missing, a)
		}
	}
	snapshotNowTicks := toUtcTicks(s.nowUTC())
	type removalItem struct{ accountID, generation string }
	var removals []removalItem
	for accID, gen := range obs.Generations {
		if !idSet[accID] {
			if row, exists := byID[accID]; exists && row.Generation == gen && !row.IsLeased {
				removals = append(removals, removalItem{accountID: row.AccountID, generation: gen})
			}
		}
	}
	_ = snapshotNowTicks
	if len(missing) == 0 && len(removals) == 0 {
		return existing, nil
	}

	tx, err := s.Writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	for _, rm := range removals {
		nowTicks := toUtcTicks(s.nowUTC())
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM QuotaRecheckSchedules WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE AND Generation=? AND (LeaseToken IS NULL OR LeaseExpiresAtUtcTicks<=?)`,
			providerKey, rm.accountID, rm.generation, nowTicks,
		); err != nil {
			return nil, err
		}
	}
	for _, acc := range missing {
		if err := s.insertMissing(ctx, tx, providerKey, acc.AccountID, acc.LastQuotaCheckedAt, false); err != nil {
			return nil, err
		}
	}
	res, err := s.listSchedules(ctx, tx, providerKey)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return res, nil
}

func (s *RecheckScheduleStore) ScheduleReset(ctx context.Context, providerKey, accountID string, resetAt time.Time, observedGeneration string) (bool, error) {
	if strings.TrimSpace(providerKey) == "" || observedGeneration == "" {
		return false, nil
	}
	nowTicks := toUtcTicks(s.nowUTC())
	boundary := toUtcTicks(resetAt.UTC())
	due := boundary
	if nowTicks > due {
		due = nowTicks
	}
	newGen := newScheduleGUID()
	res, err := s.Writer.ExecContext(ctx,
		`UPDATE QuotaRecheckSchedules
		 SET NextCheckAtUtcTicks=?, LastResetCheckAtUtcTicks=?, Generation=?, UpdatedAtUtcTicks=?
		 WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE AND Generation=?
		   AND (LeaseToken IS NULL OR LeaseExpiresAtUtcTicks<=?)
		   AND NextCheckAtUtcTicks>?
		   AND (LastResetCheckAtUtcTicks IS NULL OR LastResetCheckAtUtcTicks<?)`,
		due, boundary, newGen, nowTicks,
		providerKey, accountID, observedGeneration, nowTicks, due, boundary,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *RecheckScheduleStore) TryAcquire(ctx context.Context, providerKey, accountID string, force bool) (*RecheckLease, error) {
	if strings.TrimSpace(providerKey) == "" {
		return nil, errors.New("providerKey is required")
	}
	nowTicks := toUtcTicks(s.nowUTC())
	deadline := nowTicks + int64(LeaseDuration.Nanoseconds()/100)
	token := newScheduleGUID()

	forceFlag := 0
	if force {
		forceFlag = 1
	}
	res, err := s.Writer.ExecContext(ctx,
		`UPDATE QuotaRecheckSchedules
		 SET Generation=?, LeaseToken=?, LeaseExpiresAtUtcTicks=?, NextCheckAtUtcTicks=?, UpdatedAtUtcTicks=?
		 WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE
		   AND (?=1 OR NextCheckAtUtcTicks<=?)
		   AND (LeaseToken IS NULL OR LeaseExpiresAtUtcTicks<=?)`,
		token, token, deadline, deadline, nowTicks,
		providerKey, accountID, forceFlag, nowTicks, nowTicks,
	)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return nil, nil
	}
	return &RecheckLease{ProviderKey: providerKey, AccountID: accountID, Token: token}, nil
}

func (s *RecheckScheduleStore) Complete(ctx context.Context, lease *RecheckLease, keepScheduled bool) error {
	if lease == nil {
		return nil
	}
	nowTicks := toUtcTicks(s.nowUTC())
	gen := newScheduleGUID()
	next := nowTicks + int64(s.Intervals.NextInterval().Nanoseconds()/100)

	var lastReset sql.NullInt64
	_ = s.Reader.QueryRowContext(ctx,
		`SELECT LastResetCheckAtUtcTicks FROM QuotaRecheckSchedules WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE AND LeaseToken=?`,
		lease.ProviderKey, lease.AccountID, lease.Token,
	).Scan(&lastReset)
	if lastReset.Valid && lastReset.Int64 > nowTicks && lastReset.Int64 < next {
		next = lastReset.Int64
	}

	if !keepScheduled {
		if _, err := s.Writer.ExecContext(ctx,
			`DELETE FROM QuotaRecheckSchedules WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE AND LeaseToken=? AND LeaseExpiresAtUtcTicks>? AND Generation=?`,
			lease.ProviderKey, lease.AccountID, lease.Token, nowTicks, lease.Token,
		); err != nil {
			return err
		}
		_, err := s.Writer.ExecContext(ctx,
			`UPDATE QuotaRecheckSchedules SET Generation=?, NextCheckAtUtcTicks=?, UpdatedAtUtcTicks=?, LeaseToken=NULL, LeaseExpiresAtUtcTicks=NULL
			 WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE AND LeaseToken=? AND LeaseExpiresAtUtcTicks>? AND Generation<>?`,
			gen, next, nowTicks, lease.ProviderKey, lease.AccountID, lease.Token, nowTicks, lease.Token,
		)
		return err
	}

	_, err := s.Writer.ExecContext(ctx,
		`UPDATE QuotaRecheckSchedules SET Generation=?, NextCheckAtUtcTicks=?, UpdatedAtUtcTicks=?, LeaseToken=NULL, LeaseExpiresAtUtcTicks=NULL
		 WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE AND LeaseToken=? AND LeaseExpiresAtUtcTicks>?`,
		gen, next, nowTicks, lease.ProviderKey, lease.AccountID, lease.Token, nowTicks,
	)
	return err
}

func (s *RecheckScheduleStore) insertMissing(ctx context.Context, execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, providerKey, accountID string, lastCheckedAt *time.Time, isNewDisable bool) error {
	now := s.nowUTC()
	nextTime := now.Add(s.Intervals.NextCatchUpDelay())
	if lastCheckedAt != nil {
		due := lastCheckedAt.UTC().Add(s.Intervals.NextInterval())
		if due.After(now) {
			nextTime = due
		}
	}
	gen := newScheduleGUID()
	nowTicks := toUtcTicks(now)
	nextTicks := toUtcTicks(nextTime)
	if isNewDisable {
		res, err := execer.ExecContext(ctx,
			`UPDATE QuotaRecheckSchedules SET Generation=? WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE`,
			gen, providerKey, accountID,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
	}
	conflictClause := "DO NOTHING"
	if isNewDisable {
		conflictClause = "DO UPDATE SET Generation = excluded.Generation"
	}
	query := fmt.Sprintf(`INSERT INTO QuotaRecheckSchedules
		(ProviderKey, AccountId, Generation, NextCheckAtUtcTicks, CreatedAtUtcTicks, UpdatedAtUtcTicks)
		SELECT ?, ?, ?, ?, ?, ?
		WHERE NOT EXISTS (
			SELECT 1 FROM QuotaRecheckSchedules WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE
		)
		ON CONFLICT (ProviderKey, AccountId) %s`, conflictClause)
	res, err := execer.ExecContext(ctx, query, providerKey, accountID, gen, nextTicks, nowTicks, nowTicks, providerKey, accountID)
	if err != nil {
		return err
	}
	if isNewDisable {
		if n, _ := res.RowsAffected(); n == 0 {
			_, err = execer.ExecContext(ctx,
				`UPDATE QuotaRecheckSchedules SET Generation=? WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE`,
				gen, providerKey, accountID,
			)
			return err
		}
	}
	return nil
}

func (s *RecheckScheduleStore) listSchedules(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, providerKey string) ([]ScheduleInfo, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT ProviderKey, AccountId, Generation, NextCheckAtUtcTicks, LastResetCheckAtUtcTicks, LeaseToken, LeaseExpiresAtUtcTicks
		 FROM QuotaRecheckSchedules WHERE ProviderKey=?`, providerKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	nowTicks := toUtcTicks(s.nowUTC())
	var out []ScheduleInfo
	for rows.Next() {
		var pk, id, gen string
		var nextTicks int64
		var resetTicks, leaseExp sql.NullInt64
		var leaseTok sql.NullString
		if err := rows.Scan(&pk, &id, &gen, &nextTicks, &resetTicks, &leaseTok, &leaseExp); err != nil {
			return nil, err
		}
		var resetAt *time.Time
		if resetTicks.Valid {
			t := fromUtcTicks(resetTicks.Int64)
			resetAt = &t
		}
		leased := leaseTok.Valid && leaseExp.Valid && leaseExp.Int64 > nowTicks
		out = append(out, ScheduleInfo{
			ProviderKey:      pk,
			AccountID:        id,
			NextCheckAt:      fromUtcTicks(nextTicks),
			Generation:       gen,
			LastResetCheckAt: resetAt,
			IsLeased:         leased,
		})
	}
	return out, rows.Err()
}

func toUtcTicks(t time.Time) int64 {
	u := t.UTC()
	return u.Unix()*ticksPerSecond + int64(u.Nanosecond())/100 + unixToGregorianTicks
}

func fromUtcTicks(ticks int64) time.Time {
	rel := ticks - unixToGregorianTicks
	sec := rel / ticksPerSecond
	rem := rel % ticksPerSecond
	if rem < 0 {
		sec--
		rem += ticksPerSecond
	}
	return time.Unix(sec, rem*100).UTC()
}

func newScheduleGUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

var _ oauthcore.QuotaRecheckLease = (*RecheckScheduleStore)(nil)
