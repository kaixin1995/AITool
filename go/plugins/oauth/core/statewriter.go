package oauthcore

// 配额账号状态写入 + 凭据恢复重试（对齐 .NET QuotaAccountStateWriter.cs /
// ModelCredentialRecovery.cs）。
// 配额转换只改启用态，绝不碰凭据或其他禁用原因；启用不施加配额/手动/全局限制
//（特性恢复保留各 provider 既有资格规则）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

// QuotaRecheckLease 到期即查排程租约校验接口（宿主注入协调器；可空=跳过租约校验）。
type QuotaRecheckLease interface {
	// ValidateLease 校验租约仍有效（同 provider+account 且未过期）。租约 token 由协调器生成。
	ValidateLease(ctx context.Context, providerKey, accountID, leaseToken string) (bool, error)
	// EnsureScheduled 禁用提交后排程配额恢复（协调器对账兜底失败重试）。
	EnsureScheduled(ctx context.Context, providerKey, accountID string, lastQuotaSuccess *time.Time) error
}

// providerConfig 五账号表的配额资格条件（对齐 .NET 各 provider 谓词）。
type providerConfig struct {
	table        string
	softDelete   bool
	linkedColumn string
	// eligibility 资格条件（不含 Id=；追加 WHERE）。
	eligibility string
	// enableEligibility 显式启用资格条件（不含 Id=）。
	enableEligibility string
	// featureEnableEligibility 特性恢复资格条件。
	featureEnableEligibility string
	// hasDisabledByUpstream 是否有 DisabledByUpstream 列。
	hasDisabledByUpstream bool
}

var providerConfigs = map[string]providerConfig{
	"codex": {
		table: "CodexAccounts", softDelete: false, linkedColumn: "LinkedSiteId",
		eligibility:              "Id=? COLLATE NOCASE AND ManuallyDisabled=0 AND DisabledByFeatureToggle=0 AND RequiresReauth=0 AND IsQuotaCooling=0",
		enableEligibility:        "Id=? COLLATE NOCASE AND RequiresReauth=0",
		featureEnableEligibility: "Id=? COLLATE NOCASE AND RequiresReauth=0 AND DisabledByFeatureToggle=1",
		hasDisabledByUpstream:    true,
	},
	"google": {
		table: "GoogleAccounts", softDelete: false, linkedColumn: "LinkedSiteId",
		eligibility:              "Id=? COLLATE NOCASE AND ManuallyDisabled=0 AND DisabledByFeatureToggle=0 AND DisabledByUpstream=0 AND RequiresReauth=0 AND IsQuotaCooling=0",
		enableEligibility:        "Id=? COLLATE NOCASE AND RequiresReauth=0",
		featureEnableEligibility: "Id=? COLLATE NOCASE AND RequiresReauth=0 AND DisabledByFeatureToggle=1 AND DisabledByUpstream=0",
		hasDisabledByUpstream:    true,
	},
	"kimi": {
		table: "KimiAccounts", softDelete: true, linkedColumn: "LinkedSiteId",
		eligibility:              "Id=? COLLATE NOCASE AND ManuallyDisabled=0 AND DisabledByFeatureToggle=0 AND IsDeleted=0 AND RequiresReauth=0",
		enableEligibility:        "Id=? COLLATE NOCASE AND IsDeleted=0 AND RequiresReauth=0",
		featureEnableEligibility: "Id=? COLLATE NOCASE AND IsDeleted=0 AND RequiresReauth=0 AND DisabledByFeatureToggle=1 AND ManuallyDisabled=0",
	},
	"xai": {
		table: "XaiAccounts", softDelete: true, linkedColumn: "LinkedSiteId",
		eligibility:              "Id=? COLLATE NOCASE AND ManuallyDisabled=0 AND DisabledByFeatureToggle=0 AND IsDeleted=0 AND RequiresReauth=0",
		enableEligibility:        "Id=? COLLATE NOCASE AND IsDeleted=0 AND RequiresReauth=0",
		featureEnableEligibility: "Id=? COLLATE NOCASE AND IsDeleted=0 AND RequiresReauth=0 AND DisabledByFeatureToggle=1 AND ManuallyDisabled=0",
	},
	"device-oauth": {
		table: "DeviceOAuthAccounts", softDelete: true, linkedColumn: "LinkedSiteId",
		eligibility:              "Id=? COLLATE NOCASE AND ManuallyDisabled=0 AND DisabledByFeatureToggle=0 AND IsDeleted=0 AND RequiresReauth=0",
		enableEligibility:        "Id=? COLLATE NOCASE AND IsDeleted=0 AND RequiresReauth=0",
		featureEnableEligibility: "Id=? COLLATE NOCASE AND IsDeleted=0 AND RequiresReauth=0 AND DisabledByFeatureToggle=1 AND ManuallyDisabled=0",
	},
}

// StateWriter 配额账号状态写入。
type StateWriter struct {
	Writer *sql.DB
	Reader *sql.DB
	Lease  QuotaRecheckLease
	// Now 排程时钟（.NET scheduleStore.UtcNow 语义）。
	Now func() time.Time
	// EnsureScheduledTimeout 排程写入独立等待上限（5s 对齐）。
	EnsureScheduledTimeout time.Duration
}

// NewStateWriter 创建配额状态写入器（排程钩子可后置赋值）。
func NewStateWriter(writer, reader *sql.DB) *StateWriter {
	return &StateWriter{Writer: writer, Reader: reader, Now: time.Now}
}

// txLeaseValidator 可选扩展：复用 StateWriter 已持有的单写连接完成租约校验，避免 MaxOpenConns(1) 池自死锁。
type txLeaseValidator interface {
	ValidateLeaseOn(ctx context.Context, q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}, providerKey, accountID, leaseToken string) (bool, error)
}

// Change 配额启用/禁用（租约校验 + 资格条件写 + 关联站点同步 + 禁用后排程）。
func (w *StateWriter) Change(ctx context.Context, providerKey, accountID string, enabled bool, leaseToken string) (bool, error) {
	cfg, ok := providerConfigs[providerKey]
	if !ok {
		return false, fmt.Errorf("未知 provider %s", providerKey)
	}
	conn, err := w.Writer.Conn(ctx)
	if err != nil {
		return false, err
	}
	committed := false
	closed := false
	closeConn := func() {
		if !closed {
			closed = true
			_ = conn.Close()
		}
	}
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
		closeConn()
	}()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return false, err
	}

	// 首语句条件写（租约校验在写锁内完成，避免等待致截止期过期）。
	if leaseToken != "" {
		if w.Lease == nil {
			return false, errors.New("租约校验器未装配")
		}
		var (
			valid bool
			verr  error
		)
		if tv, ok := w.Lease.(txLeaseValidator); ok {
			valid, verr = tv.ValidateLeaseOn(ctx, conn, providerKey, accountID, leaseToken)
		} else {
			valid, verr = w.Lease.ValidateLease(ctx, providerKey, accountID, leaseToken)
		}
		if verr != nil {
			return false, verr
		}
		if !valid {
			if _, cerr := conn.ExecContext(ctx, "COMMIT"); cerr != nil {
				return false, cerr
			}
			committed = true
			return false, nil
		}
	}

	// 资格条件写（启用时同语句评估全局特性开关）。
	query := fmt.Sprintf("UPDATE %s SET IsEnabled=? WHERE %s", cfg.table, cfg.eligibility)
	args := []any{boolToInt(enabled), accountID}
	if enabled {
		query += " AND (SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1)=1"
	}
	res, uerr := conn.ExecContext(ctx, query, args...)
	if uerr != nil {
		return false, uerr
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		if _, cerr := conn.ExecContext(ctx, "COMMIT"); cerr != nil {
			return false, cerr
		}
		committed = true
		return false, nil
	}

	// 事务内读关联站点（账号级上次检查时间留作排程依据：禁用写入后仍为旧值）。
	var linkedSiteID string
	if err := conn.QueryRowContext(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE Id=? COLLATE NOCASE", cfg.linkedColumn, cfg.table), accountID).Scan(&linkedSiteID); err != nil {
		return false, err
	}
	if linkedSiteID != "" && linkedSiteID != "00000000-0000-0000-0000-000000000000" {
		if _, serr := conn.ExecContext(ctx, "UPDATE Sites SET IsEnabled=? WHERE Id=? COLLATE NOCASE", boolToInt(enabled), linkedSiteID); serr != nil {
			return false, serr
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return false, err
	}
	committed = true
	// 归还单写连接后再回调外部租约排程，避免单连接池（SetMaxOpenConns(1)）自死锁。
	closeConn()

	// 禁用已提交：调用方取消不得丢弃排程事件；排程写失败由协调器对账修复。
	if !enabled && w.Lease != nil {
		timeout := w.EnsureScheduledTimeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		var lastSuccess *time.Time
		var lastStr sql.NullString
		if lerr := w.Reader.QueryRowContext(sctx, fmt.Sprintf("SELECT LastQuotaCheckedAt FROM %s WHERE Id=? COLLATE NOCASE", cfg.table), accountID).Scan(&lastStr); lerr == nil && lastStr.Valid {
			if dt, perr := domain.ParseDbStoredText(lastStr.String); perr == nil && !dt.Time.IsZero() {
				t := dt.Time
				lastSuccess = &t
			}
		}
		if serr := w.Lease.EnsureScheduled(sctx, providerKey, accountID, lastSuccess); serr != nil {
			// 不作为配额结果失败：对账会重试。
			_ = serr
		}
	}
	return true, nil
}

// Enable 显式启用（特性恢复保留资格规则；联动站点启用）。
func (w *StateWriter) Enable(ctx context.Context, providerKey, accountID string, featureToggle, restoringFeature bool) (bool, error) {
	cfg, ok := providerConfigs[providerKey]
	if !ok {
		return false, fmt.Errorf("未知 provider %s", providerKey)
	}
	conn, err := w.Writer.Conn(ctx)
	if err != nil {
		return false, err
	}
	committed := false
	closed := false
	closeConn := func() {
		if !closed {
			closed = true
			_ = conn.Close()
		}
	}
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
		closeConn()
	}()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return false, err
	}

	eligibility := cfg.enableEligibility
	setClause := "IsEnabled=1"
	if featureToggle {
		eligibility = cfg.featureEnableEligibility
		setClause = "IsEnabled=1, DisabledByFeatureToggle=0"
	}
	query := fmt.Sprintf("UPDATE %s SET %s WHERE %s AND (SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1)=1",
		cfg.table, setClause, eligibility)
	res, uerr := conn.ExecContext(ctx, query, accountID)
	if uerr != nil {
		return false, uerr
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		if _, cerr := conn.ExecContext(ctx, "COMMIT"); cerr != nil {
			return false, cerr
		}
		committed = true
		return false, nil
	}
	var linkedSiteID string
	if err := conn.QueryRowContext(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE Id=? COLLATE NOCASE", cfg.linkedColumn, cfg.table), accountID).Scan(&linkedSiteID); err != nil {
		return false, err
	}
	if linkedSiteID != "" && linkedSiteID != "00000000-0000-0000-0000-000000000000" {
		if _, serr := conn.ExecContext(ctx, "UPDATE Sites SET IsEnabled=1 WHERE Id=? COLLATE NOCASE", linkedSiteID); serr != nil {
			return false, serr
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return false, err
	}
	committed = true
	return true, nil
}

// ModelRefetch 模型目录拉取的凭据恢复重试（对齐 ModelCredentialRecovery.FetchAsync）：
// 401 → 失效或按 provider 刷新一次 → 重拉；再 401 → 失效并拒绝。
type ModelRefetch struct {
	Writer      *sql.DB
	Reader      *sql.DB
	Invalidator *InvalidationService
	// Providers provider 刷新实现集（key → provider）。
	Providers map[string]RefreshProvider
}

// ModelAccessTokenUnauthorized 模型目录令牌未授权。
type ModelAccessTokenUnauthorized struct{}

func (ModelAccessTokenUnauthorized) Error() string {
	return "上游模型目录返回 HTTP 401，账号凭证被拒绝"
}

// FetchWithRecovery 拉取一次；401 → 刷新/失效链。
func (m *ModelRefetch) FetchWithRecovery(ctx context.Context, snapshot *CredentialSnapshot, fetch func(ctx context.Context, token string) (any, error), alreadyRefreshed bool) (any, error) {
	result, err := fetch(ctx, snapshot.AccessToken)
	if err == nil {
		return result, nil
	}
	if !isUnauthorized(err) {
		return nil, err
	}
	if alreadyRefreshed || snapshot.RefreshToken == nil || strings.TrimSpace(*snapshot.RefreshToken) == "" {
		_ = m.Invalidator.Invalidate(ctx, snapshot.AccessToken, snapshot)
		return nil, ModelAccessTokenUnauthorized{}
	}
	provider := m.Providers[snapshot.Provider]
	if provider == nil {
		return nil, err
	}
	token, rerr := provider.RefreshForAccount(ctx, snapshot.AccountID, snapshot.AccessToken)
	var refused *RefreshRefusedError
	if rerr != nil && errors.As(rerr, &refused) {
		_ = m.Invalidator.Invalidate(ctx, snapshot.AccessToken, snapshot)
		return nil, ModelAccessTokenUnauthorized{}
	}
	if rerr != nil {
		return nil, rerr
	}
	if strings.TrimSpace(token) == "" {
		// 缺结果/瞬时刷新失败不是凭据失效的证据。
		return nil, err
	}
	refreshed := m.readSnapshot(ctx, snapshot, token)
	result, err = fetch(ctx, token)
	if err != nil && isUnauthorized(err) {
		if refreshed != nil {
			_ = m.Invalidator.Invalidate(ctx, token, refreshed)
		}
		return nil, ModelAccessTokenUnauthorized{}
	}
	return result, err
}

// readSnapshot 刷新后重读快照（站点一致且令牌一致才算有效新快照）。
// 与 Resolver 同口径：Nullable 列保留 NULL/空串区别，LastRefreshAt 保留库内原始文本。
func (m *ModelRefetch) readSnapshot(ctx context.Context, old *CredentialSnapshot, token string) *CredentialSnapshot {
	table, softDelete := providerTable(old.Provider)
	if table == "" {
		return nil
	}
	var accessToken, refreshToken, lastRefreshText sql.NullString
	var id, siteID string
	live := ""
	if softDelete {
		live = " AND IsDeleted=0"
	}
	err := m.Reader.QueryRowContext(ctx, fmt.Sprintf(
		"SELECT Id, LinkedSiteId, AccessToken, RefreshToken, LastRefreshAt FROM %s WHERE Id=? COLLATE NOCASE%s", table, live),
		old.AccountID).Scan(&id, &siteID, &accessToken, &refreshToken, &lastRefreshText)
	if err != nil || !strings.EqualFold(siteID, old.SiteID) || accessToken.String != token {
		return nil
	}
	current := &CredentialSnapshot{
		Provider: old.Provider, AccountID: strings.ToLower(id), SiteID: strings.ToLower(siteID),
		AccessToken:     accessToken.String,
		RefreshToken:    nullStrPtr(refreshToken),
		accessTokenNull: !accessToken.Valid,
	}
	if dbt, perr := domain.ParseDbStoredText(lastRefreshText.String); lastRefreshText.Valid && perr == nil {
		t := dbt.Time
		current.LastRefreshAt = &t
		current.LastRefreshAtKey = strPtr(domain.FormatDbTime(t))
	}
	return current
}

func isUnauthorized(err error) bool {
	var target ModelAccessTokenUnauthorized
	if errors.As(err, &target) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "unauthorized") ||
		strings.Contains(err.Error(), "401")
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
