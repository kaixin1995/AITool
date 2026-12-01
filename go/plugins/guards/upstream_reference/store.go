package upstream_reference

// 引用归属存储（对齐 .NET UpstreamReferenceOwnerStore.cs）。
// 独立连接 + SQLite 写者优先事务跨实例仲裁。固定 TTL 自首次提交（默认 24h）：
// 读/同 owner 提交不续期；冲突粘滞至原始到期。写路径做有界过期清理；读恒强制到期。

import (
	stdctx "context"
	"database/sql"
	"strings"
	"sync/atomic"
	"time"
)

// OwnerStore 归属存储。
type OwnerStore struct {
	Writer *sql.DB
	Reader *sql.DB
	TTL    time.Duration
	// Now 时钟注入（测试）。
	Now func() time.Time
	// GenerationReader 密钥代际读取（OwnerKeyGeneration 校验用；可空）。
	GenerationReader GenerationReader
	nextCleanupAt    atomic.Int64
}

// GenerationReader 密钥代际读取抽象（session_isolation keystore 适配）。
type GenerationReader interface {
	TryReadCurrentGeneration(ctx stdctx.Context) (string, error)
}

// NewOwnerStore 创建（TTL 缺省 24h；上限 30 天）。
func NewOwnerStore(writer, reader *sql.DB, ttl *time.Duration, gen GenerationReader) (*OwnerStore, error) {
	effective := 24 * time.Hour
	if ttl != nil {
		effective = *ttl
	}
	if effective <= 0 || effective > 30*24*time.Hour {
		return nil, refErr("invalid_reference_context", "TTL 超出范围")
	}
	return &OwnerStore{
		Writer: writer, Reader: reader, TTL: effective,
		Now:              time.Now,
		GenerationReader: gen,
	}, nil
}

type ownerRow struct {
	ClientScope       string
	Kind              int
	LookupDigest      string
	OwnerProviderKey  string
	OwnerAccountID    string
	UpstreamNamespace string
	IsNative          bool
	ExposureStatus    int
	CreatedAtUtcTicks int64
	ExpiresAtUtcTicks int64
	IsConflict        bool
}

func utcTicksOf(t time.Time) int64 {
	const ticksPerSecond = 10_000_000
	const unixToGregorianTicks = 62_135_596_800 * ticksPerSecond
	return t.Unix()*ticksPerSecond + int64(t.Nanosecond())/100 + unixToGregorianTicks
}

// Resolve 解析引用约束：未知/过期→unknown_reference；冲突/未提交→reference_conflict；
// 合成引用→reference_replay_required；多引用不一致→reference_owner_mismatch。
func (s *OwnerStore) Resolve(ctx stdctx.Context, clientScope string, references []Lookup) (*Restriction, error) {
	if err := validateScope(clientScope); err != nil {
		return nil, err
	}
	if err := validateLookups(references); err != nil {
		return nil, err
	}
	if len(references) == 0 {
		return nil, nil
	}
	conn, err := s.Reader.Conn(ctx)
	if err != nil {
		return nil, unavailableErr()
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return nil, unavailableErr()
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(stdctx.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	now := utcTicksOf(s.Now())
	var result *Restriction
	seen := map[Lookup]bool{}
	for _, reference := range references {
		if seen[reference] {
			continue
		}
		seen[reference] = true
		row, err := findOwner(ctx, conn, clientScope, reference)
		if err != nil {
			return nil, unavailableErr()
		}
		if row == nil || row.ExpiresAtUtcTicks <= now {
			return nil, refErr("unknown_reference", "The upstream reference is unknown or expired.")
		}
		if row.IsConflict || row.ExposureStatus != ExposureCommittedForExposure {
			return nil, refErr("reference_conflict", "The upstream reference has conflicting ownership.")
		}
		if !row.IsNative {
			return nil, refErr("reference_replay_required", "This synthetic reference requires transcript replay, which is unavailable.")
		}
		current := &Restriction{
			OwnerProviderKey:  row.OwnerProviderKey,
			OwnerAccountID:    strings.ToLower(row.OwnerAccountID),
			UpstreamNamespace: row.UpstreamNamespace,
		}
		ctxCheck := Context{ClientScope: clientScope, Owner: OwnerIdentity{current.OwnerProviderKey, current.OwnerAccountID}, UpstreamNamespace: current.UpstreamNamespace}
		if err := validateContext(ctxCheck); err != nil {
			return nil, err
		}
		if result != nil && (*result != *current) {
			return nil, refErr("reference_owner_mismatch", "The request references different upstream owners or namespaces.")
		}
		result = current
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, unavailableErr()
	}
	committed = true
	return result, nil
}

// ProbeOwnership 非抛式跨 scope 单 id 归属探针（用于 PolicyWarn 未知家族宽容准入）。
// 故意跨 clientScope 查询：识别 id 是否已被其他访问密钥占用（走私信号）；存储异常退化为 Unknown（可用性优先）。
func (s *OwnerStore) ProbeOwnership(ctx stdctx.Context, clientScope string, reference Lookup) (IDOwnership, error) {
	if err := ctx.Err(); err != nil {
		return IDOwnershipUnknown, err
	}
	if err := validateScope(clientScope); err != nil {
		return IDOwnershipUnknown, err
	}
	if err := validateLookups([]Lookup{reference}); err != nil {
		return IDOwnershipUnknown, err
	}
	var rowScope string
	var isNative bool
	var exposureStatus int
	var expiresAt int64
	var isConflict bool
	err := s.Reader.QueryRowContext(ctx,
		`SELECT ClientScope, IsNative, ExposureStatus, ExpiresAtUtcTicks, IsConflict
		 FROM UpstreamReferenceOwners WHERE Kind=? AND LookupDigest=? LIMIT 1`,
		reference.Kind, reference.Digest).Scan(&rowScope, &isNative, &exposureStatus, &expiresAt, &isConflict)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return IDOwnershipUnknown, ctxErr
		}
		return IDOwnershipUnknown, nil
	}
	now := utcTicksOf(s.Now())
	if expiresAt <= now || !isNative || exposureStatus != ExposureCommittedForExposure {
		return IDOwnershipUnknown, nil
	}
	// 粘滞冲突对所有 scope 污染：硬拒绝。
	if isConflict {
		return IDOwnershipOwnedByOther, nil
	}
	if rowScope == clientScope {
		return IDOwnershipOwnedByScope, nil
	}
	return IDOwnershipOwnedByOther, nil
}

// Commit 提交归属：首语句必为写；代际校验（轮换即冲突）；
// 每 1 分钟一次有界过期清扫；同 owner 不续期；冲突粘墓碑后事务外抛出。
func (s *OwnerStore) Commit(ctx stdctx.Context, ownerCtx Context, references []Lookup, native bool) error {
	if err := validateContext(ownerCtx); err != nil {
		return err
	}
	if err := validateLookups(references); err != nil {
		return err
	}
	// 无标识的 SSE 事件也是暴露边界，但无需写锁。
	if len(references) == 0 {
		return s.checkAvailable(ctx)
	}
	conflict := false
	conn, err := s.Writer.Conn(ctx)
	if err != nil {
		return unavailableErr()
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return unavailableErr()
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(stdctx.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	// 首语句必为写（先于任何归属检查拿写锁）。
	if _, err := conn.ExecContext(ctx, "UPDATE UpstreamReferenceOwners SET IsConflict=IsConflict WHERE 1=0"); err != nil {
		return unavailableErr()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ownerCtx.OwnerKeyGeneration != nil {
		if s.GenerationReader == nil {
			return unavailableErr()
		}
		currentGen, gerr := s.GenerationReader.TryReadCurrentGeneration(ctx)
		if gerr != nil {
			return unavailableErr()
		}
		if currentGen == "" || currentGen != *ownerCtx.OwnerKeyGeneration {
			return refErr("reference_conflict", "The upstream reference has conflicting ownership.")
		}
	}

	now := utcTicksOf(s.Now())
	if s.claimCleanup(now) {
		// 每 store 每分钟至多一次有界清扫，仅标识提交时。
		if _, err := conn.ExecContext(ctx, `DELETE FROM UpstreamReferenceOwners WHERE rowid IN
			(SELECT rowid FROM UpstreamReferenceOwners WHERE ExpiresAtUtcTicks <= ? LIMIT 128)`, now); err != nil {
			return unavailableErr()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	seen := map[Lookup]bool{}
	for _, reference := range references {
		if seen[reference] {
			continue
		}
		seen[reference] = true
		row, ferr := findOwner(ctx, conn, ownerCtx.ClientScope, reference)
		if ferr != nil {
			return unavailableErr()
		}
		if row != nil && row.ExpiresAtUtcTicks <= now {
			if _, derr := conn.ExecContext(ctx,
				"DELETE FROM UpstreamReferenceOwners WHERE ClientScope=? AND Kind=? AND LookupDigest=?",
				ownerCtx.ClientScope, reference.Kind, reference.Digest); derr != nil {
				return unavailableErr()
			}
			row = nil
		}
		if row == nil {
			if _, ierr := conn.ExecContext(ctx, `INSERT INTO UpstreamReferenceOwners
				(ClientScope, Kind, LookupDigest, OwnerProviderKey, OwnerAccountId, UpstreamNamespace, IsNative, ExposureStatus, CreatedAtUtcTicks, ExpiresAtUtcTicks, IsConflict)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
				ownerCtx.ClientScope, reference.Kind, reference.Digest,
				ownerCtx.Owner.ProviderKey, ownerCtx.Owner.AccountID, ownerCtx.UpstreamNamespace,
				native, ExposureCommittedForExposure, now, now+ttlTicks(s.TTL)); ierr != nil {
				return unavailableErr()
			}
		} else if row.IsConflict ||
			row.OwnerProviderKey != ownerCtx.Owner.ProviderKey ||
			!strings.EqualFold(row.OwnerAccountID, ownerCtx.Owner.AccountID) ||
			row.UpstreamNamespace != ownerCtx.UpstreamNamespace ||
			row.IsNative != native ||
			row.ExposureStatus != ExposureCommittedForExposure {
			// 持久化墓碑，然后在事务提交后抛出（无 last-writer-wins）。
			if _, uerr := conn.ExecContext(ctx,
				"UPDATE UpstreamReferenceOwners SET IsConflict=1 WHERE ClientScope=? AND Kind=? AND LookupDigest=?",
				ownerCtx.ClientScope, reference.Kind, reference.Digest); uerr != nil {
				return unavailableErr()
			}
			conflict = true
		}
		// 同 owner/native/namespace：刻意不续期、不清冲突。
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return unavailableErr()
	}
	committed = true
	if conflict {
		return refErr("reference_conflict", "The upstream reference has conflicting ownership.")
	}
	return nil
}

// checkAvailable 无引用提交的可用性验证（SELECT 全映射列验证表/模式存在，含空表；
// 不写/不事务/不清理：流式增量不序列化写者）。
func (s *OwnerStore) checkAvailable(ctx stdctx.Context) error {
	rows, err := s.Reader.QueryContext(ctx, "SELECT ClientScope, Kind, LookupDigest, OwnerProviderKey, OwnerAccountId, UpstreamNamespace, IsNative, ExposureStatus, CreatedAtUtcTicks, ExpiresAtUtcTicks, IsConflict FROM UpstreamReferenceOwners LIMIT 1")
	if err != nil {
		return unavailableErr()
	}
	rows.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// claimCleanup 每分钟至多一次清扫（CAS 防并发重复）。
func (s *OwnerStore) claimCleanup(now int64) bool {
	for {
		next := s.nextCleanupAt.Load()
		if now < next {
			return false
		}
		if s.nextCleanupAt.CompareAndSwap(next, now+ttlTicks(time.Minute)) {
			return true
		}
	}
}

func findOwner(ctx stdctx.Context, conn *sql.Conn, scope string, reference Lookup) (*ownerRow, error) {
	var row ownerRow
	var accountID string
	err := conn.QueryRowContext(ctx, `SELECT ClientScope, Kind, LookupDigest, OwnerProviderKey, OwnerAccountId,
		UpstreamNamespace, IsNative, ExposureStatus, CreatedAtUtcTicks, ExpiresAtUtcTicks, IsConflict
		FROM UpstreamReferenceOwners WHERE ClientScope=? AND Kind=? AND LookupDigest=?`,
		scope, reference.Kind, reference.Digest).Scan(
		&row.ClientScope, &row.Kind, &row.LookupDigest, &row.OwnerProviderKey, &accountID,
		&row.UpstreamNamespace, &row.IsNative, &row.ExposureStatus, &row.CreatedAtUtcTicks,
		&row.ExpiresAtUtcTicks, &row.IsConflict)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	row.OwnerAccountID = accountID
	return &row, nil
}

// ttlTicks 时长 → .NET TimeSpan ticks（100ns 单位）。
func ttlTicks(d time.Duration) int64 {
	return int64(d) / 100
}
