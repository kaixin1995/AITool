package egress

// 账号出口策略存储与解析（对齐 .NET AccountNetworkPolicyStore.cs）。
// 每次调用短连接语义（Go: 传入 *sql.DB 由调用方选择读/写端）；
// 写路径先抢 SQLite 写锁（BEGIN IMMEDIATE）再校验引用，杜绝 assign-vs-delete TOCTOU。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// accountLiveFilter 账号存活过滤（对齐 .NET 表/活性行映射）。
type accountTable struct {
	table string
	live  string
}

var accountTables = map[string]accountTable{
	"codex":        {table: "CodexAccounts", live: "1=1"},
	"google":       {table: "GoogleAccounts", live: "1=1"},
	"kimi":         {table: "KimiAccounts", live: "a.IsDeleted=0"},
	"xai":          {table: "XaiAccounts", live: "a.IsDeleted=0"},
	"device-oauth": {table: "DeviceOAuthAccounts", live: "a.IsDeleted=0"},
}

// linkedSiteIDColumn 各账号表的关联站点列。
var linkedSiteColumns = map[string]string{
	"codex": "LinkedSiteId", "google": "LinkedSiteId", "kimi": "LinkedSiteId",
	"xai": "LinkedSiteId", "device-oauth": "LinkedSiteId",
}

// PolicyStore 策略存取 + 解析（实现 resolver 双方法）。
type PolicyStore struct {
	Writer  *sql.DB
	Reader  *sql.DB
	Secrets *SecretService
	Now     func() time.Time
}

func newGUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

func (s *PolicyStore) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func utcTicks(t time.Time) int64 {
	// .NET DateTimeOffset.UtcTicks（100ns units since 0001-01-01）。
	const ticksPerSecond = 10_000_000
	const unixToGregorianTicks = 62_135_596_800 * ticksPerSecond
	return t.Unix()*ticksPerSecond + int64(t.Nanosecond())/100 + unixToGregorianTicks
}

// GetState 读账号策略状态（无策略行=Legacy）。
func (s *PolicyStore) GetState(ctx context.Context, account AccountIdentity) (AccountNetworkPolicyState, error) {
	if err := validateAccount(account); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	row, err := s.readAccountPolicy(ctx, s.Reader, account)
	if err != nil {
		return AccountNetworkPolicyState{}, err
	}
	return stateOf(account, row), nil
}

// Set 写策略（乐观 revision；写锁内校验账号/引用/方案状态）。
func (s *PolicyStore) Set(ctx context.Context, account AccountIdentity, selection AccountNetworkSelection, expectedRevision *string) (AccountNetworkPolicyState, error) {
	if err := validateAccount(account); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	if err := validateSelection(selection); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	conn, err := s.Writer.Conn(ctx)
	if err != nil {
		return AccountNetworkPolicyState{}, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	state, err := s.setInTx(ctx, conn, account, selection, expectedRevision, nil)
	if err != nil {
		return AccountNetworkPolicyState{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	committed = true
	return state, nil
}

// Delete 删策略（乐观 revision）。
func (s *PolicyStore) Delete(ctx context.Context, account AccountIdentity, expectedRevision *string) error {
	if err := validateAccount(account); err != nil {
		return err
	}
	conn, err := s.Writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	if err := s.deleteInTx(ctx, conn, account, expectedRevision); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// sqlExecer 事务内执行面：*sql.Conn（自有 BEGIN IMMEDIATE 事务）与 *sql.Tx（调用方的事务）均满足。
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// SetInTx 对齐 SetInTransactionAsync：在调用方已持有写锁的事务内写入策略，不管理事务生命周期。
// 仅对显式给出的选择调用；expectedRevision 为 nil 表示无条件，否则必须与现存行匹配。
func (s *PolicyStore) SetInTx(ctx context.Context, tx *sql.Tx, account AccountIdentity, selection AccountNetworkSelection,
	expectedRevision *string, expectedProfileRevision *int64,
) (AccountNetworkPolicyState, error) {
	if err := validateAccount(account); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	if err := validateSelection(selection); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	if err := ctx.Err(); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	state, err := s.setInTx(ctx, tx, account, selection, expectedRevision, expectedProfileRevision)
	if err != nil {
		return state, err
	}
	return state, ctx.Err()
}

// DeleteInTx 对齐 DeleteInTransactionAsync：在调用方的写锁事务内删除策略，不开启/提交/回滚事务。
// 必须先于删除（或软删除）账号本身执行。
func (s *PolicyStore) DeleteInTx(ctx context.Context, tx *sql.Tx, account AccountIdentity, expectedRevision *string) error {
	if err := validateAccount(account); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.deleteInTx(ctx, tx, account, expectedRevision); err != nil {
		return err
	}
	return ctx.Err()
}

// setInTx 写事务体（调用方持锁）。
func (s *PolicyStore) setInTx(ctx context.Context, conn sqlExecer, account AccountIdentity,
	selection AccountNetworkSelection, expectedRevision *string, expectedProfileRevision *int64,
) (AccountNetworkPolicyState, error) {
	if err := requireAccount(ctx, conn, account); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	previous, err := findPolicy(ctx, conn, account)
	if err != nil {
		return AccountNetworkPolicyState{}, err
	}
	if err := requireRevision(previous, expectedRevision); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	if _, err := s.resolveSelection(ctx, conn, selection, expectedProfileRevision); err != nil {
		return AccountNetworkPolicyState{}, err
	}
	now := utcTicks(s.now())
	revision := newGUID()
	createdAt := now
	if previous != nil {
		createdAt = previous.CreatedAtUtcTicks
	}
	if previous == nil {
		if _, err := conn.ExecContext(ctx, "INSERT INTO AccountNetworkPolicies (ProviderKey, AccountId, Mode, ProxyProfileId, Revision, CreatedAtUtcTicks, UpdatedAtUtcTicks) VALUES (?, ?, ?, ?, ?, ?, ?)",
			account.ProviderKey, account.AccountID, selection.Mode, selection.ProxyProfileID, revision, createdAt, now); err != nil {
			return AccountNetworkPolicyState{}, err
		}
	} else {
		if _, err := conn.ExecContext(ctx, "UPDATE AccountNetworkPolicies SET Mode=?, ProxyProfileId=?, Revision=?, CreatedAtUtcTicks=?, UpdatedAtUtcTicks=? WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE",
			selection.Mode, selection.ProxyProfileID, revision, createdAt, now, account.ProviderKey, account.AccountID); err != nil {
			return AccountNetworkPolicyState{}, err
		}
	}
	revCopy := revision
	return AccountNetworkPolicyState{
		Account:           account,
		Selection:         selection,
		Revision:          &revCopy,
		UpdatedAtUtcTicks: &now,
	}, nil
}

func (s *PolicyStore) deleteInTx(ctx context.Context, conn sqlExecer, account AccountIdentity, expectedRevision *string) error {
	if err := requireAccount(ctx, conn, account); err != nil {
		return err
	}
	previous, err := findPolicy(ctx, conn, account)
	if err != nil {
		return err
	}
	if err := requireRevision(previous, expectedRevision); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "DELETE FROM AccountNetworkPolicies WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE", account.ProviderKey, account.AccountID)
	return err
}

// ResolveForAccount 读策略快照并解析为传输配置。
func (s *PolicyStore) ResolveForAccount(ctx context.Context, account AccountIdentity) (ResolvedConfiguration, error) {
	if err := validateAccount(account); err != nil {
		return ResolvedConfiguration{}, err
	}
	row, err := s.readAccountPolicy(ctx, s.Reader, account)
	if err != nil {
		return ResolvedConfiguration{}, err
	}
	selection := selectionOf(row)
	conn, err := s.Reader.Conn(ctx)
	if err != nil {
		return ResolvedConfiguration{}, err
	}
	defer conn.Close()
	return s.resolveSelection(ctx, conn, selection, nil)
}

// Resolve 操作级冻结选择解析（账号存在性 + 方案状态/凭据全链校验）。
func (s *PolicyStore) Resolve(ctx context.Context, operation NetworkOperationContext) (ResolvedConfiguration, error) {
	if strings.TrimSpace(operation.IsolationKey) == "" {
		return ResolvedConfiguration{}, policyErr("invalid_isolation_key", "A network isolation key is required.")
	}
	if err := validateSelection(operation.Selection); err != nil {
		return ResolvedConfiguration{}, err
	}
	if operation.Account != nil {
		if err := validateAccount(*operation.Account); err != nil {
			return ResolvedConfiguration{}, err
		}
	}
	conn, err := s.Reader.Conn(ctx)
	if err != nil {
		return ResolvedConfiguration{}, err
	}
	defer conn.Close()
	if operation.Account != nil {
		if err := requireAccount(ctx, conn, *operation.Account); err != nil {
			return ResolvedConfiguration{}, err
		}
	}
	return s.resolveSelection(ctx, conn, operation.Selection, operation.ExpectedProfileRevision)
}

// resolveSelection 三态解析（对齐 .NET ResolveSelectionAsync）。
func (s *PolicyStore) resolveSelection(ctx context.Context, conn sqlExecer, selection AccountNetworkSelection, expectedProfileRevision *int64) (ResolvedConfiguration, error) {
	if err := validateSelection(selection); err != nil {
		return ResolvedConfiguration{}, err
	}
	if selection.Mode != ModeProxyProfile {
		if expectedProfileRevision != nil {
			return ResolvedConfiguration{}, policyErr("invalid_profile_revision", "A profile revision requires a proxy profile selection.")
		}
		if selection.Mode == ModeDirect {
			return DirectConfig(), nil
		}
		return LegacyConfig(), nil
	}
	var enabled int
	if err := conn.QueryRowContext(ctx, "SELECT DeveloperProxyProfilesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&enabled); err != nil {
		if err == sql.ErrNoRows {
			return ResolvedConfiguration{}, policyErr("proxy_profiles_disabled", "Proxy profiles are disabled.")
		}
		return ResolvedConfiguration{}, err
	}
	if enabled == 0 {
		return ResolvedConfiguration{}, policyErr("proxy_profiles_disabled", "Proxy profiles are disabled.")
	}
	var row ProxyProfileRow
	err := conn.QueryRowContext(ctx,
		"SELECT Id, [Key], Name, ProxyUrl, Revision, ProtectedUsername, ProtectedPassword, ConfigurationError, ProtectedLegacyConfiguration, Description, IsEnabled, SortOrder, CreatedAt, UpdatedAt FROM ProxyProfiles WHERE Id=? COLLATE NOCASE",
		derefStr(selection.ProxyProfileID)).Scan(
		&row.ID, &row.Key, &row.Name, &row.ProxyURL, &row.Revision,
		&row.ProtectedUsername, &row.ProtectedPassword, &row.ConfigurationError,
		&row.ProtectedLegacyConfiguration, &row.Description, &row.IsEnabled, &row.SortOrder,
		&row.CreatedAt, &row.UpdatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return ResolvedConfiguration{}, policyErr("proxy_profile_not_found", "The selected proxy profile does not exist.")
		}
		return ResolvedConfiguration{}, err
	}
	if !row.IsEnabled {
		return ResolvedConfiguration{}, policyErr("proxy_profile_disabled", "The selected proxy profile is disabled.")
	}
	if row.Revision < 1 {
		return ResolvedConfiguration{}, policyErr("invalid_proxy_profile", "The selected proxy profile is invalid.")
	}
	if expectedProfileRevision != nil && *expectedProfileRevision != row.Revision {
		return ResolvedConfiguration{}, policyErr("proxy_profile_revision_conflict", "The selected proxy profile has changed.")
	}
	sanitized, embedded, normErr := TryNormalizeProxyURL(row.ProxyURL)
	if normErr != "" || embedded != nil {
		return ResolvedConfiguration{}, policyErr("invalid_proxy_profile", "The selected proxy profile endpoint is invalid.")
	}
	endpoint, perr := urlParseAbsolute(sanitized)
	if perr != nil {
		return ResolvedConfiguration{}, policyErr("invalid_proxy_profile", "The selected proxy profile endpoint is invalid.")
	}
	credentials, cerr := s.Secrets.readCredentials(ctx, row)
	if cerr != nil {
		// 不保留内层异常：保护提供方可能携带敏感输入。
		return ResolvedConfiguration{}, policyErr("proxy_credentials_unavailable", "The selected proxy credentials could not be read.")
	}
	return ResolvedConfiguration{
		Mode:            ModeProxyProfile,
		ProxyProfileID:  normalizeGUIDLower(row.ID),
		ProfileRevision: row.Revision,
		ProxyEndpoint:   endpoint,
		Credentials:     credentials,
	}, nil
}

// readAccountPolicy 单语句左连接快照（区分无策略行 vs 账号缺失）。
func (s *PolicyStore) readAccountPolicy(ctx context.Context, db *sql.DB, account AccountIdentity) (*policyRow, error) {
	at, ok := accountTables[account.ProviderKey]
	if !ok {
		return nil, policyErr("invalid_account_identity", "The account identity is invalid.")
	}
	query := fmt.Sprintf(`
		SELECT COALESCE(p.Mode, 0) AS Mode, p.ProxyProfileId, p.Revision,
		       COALESCE(p.CreatedAtUtcTicks, 0) AS CreatedAtUtcTicks,
		       COALESCE(p.UpdatedAtUtcTicks, 0) AS UpdatedAtUtcTicks
		FROM %s a
		LEFT JOIN AccountNetworkPolicies p ON p.AccountId=a.Id COLLATE NOCASE AND p.ProviderKey=?
		WHERE a.Id=? COLLATE NOCASE AND %s`, at.table, at.live)
	rows, err := db.QueryContext(ctx, query, account.ProviderKey, account.AccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sawRow := false
	var found *policyRow
	for rows.Next() {
		sawRow = true
		var r policyRow
		var proxyProfileID sql.NullString
		var revision sql.NullString
		if err := rows.Scan(&r.Mode, &proxyProfileID, &revision, &r.CreatedAtUtcTicks, &r.UpdatedAtUtcTicks); err != nil {
			return nil, err
		}
		if proxyProfileID.Valid {
			v := proxyProfileID.String
			r.ProxyProfileID = &v
		}
		if revision.Valid {
			v := revision.String
			r.Revision = &v
			found = &r
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !sawRow {
		// LEFT JOIN 无行 = 账号缺失。
		return nil, policyErr("account_not_found", "The account does not exist.")
	}
	return found, nil // found=nil = 存活账号无策略行（Legacy 默认）
}

// rowsClosedEmpty 占位（LEFT JOIN 无行即账号缺失，见上）。
func rowsClosedEmpty() bool { return false }

type policyRow struct {
	Mode              int
	ProxyProfileID    *string
	Revision          *string
	CreatedAtUtcTicks int64
	UpdatedAtUtcTicks int64
}

// GetLinkedSiteOwners 仅投影 ID；多活 owner 视为错误（绝不先到先得）。
func (s *PolicyStore) GetLinkedSiteOwners(ctx context.Context, linkedSiteIDs []string) (map[string]AccountIdentity, error) {
	owners := map[string]AccountIdentity{}
	if len(linkedSiteIDs) == 0 {
		return owners, nil
	}
	seen := map[string]bool{}
	var ids []string
	for _, id := range linkedSiteIDs {
		norm := strings.ToLower(strings.TrimSpace(id))
		if norm == "" || norm == "00000000-0000-0000-0000-000000000000" || seen[norm] {
			continue
		}
		seen[norm] = true
		ids = append(ids, norm)
	}
	if len(ids) == 0 {
		return owners, nil
	}
	providerOrder := []string{"codex", "google", "kimi", "xai", "device-oauth"}
	for _, provider := range providerOrder {
		at := accountTables[provider]
		col := linkedSiteColumns[provider]
		for start := 0; start < len(ids); start += 400 {
			end := start + 400
			if end > len(ids) {
				end = len(ids)
			}
			chunk := ids[start:end]
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = strings.ToLower(id)
			}
			query := fmt.Sprintf("SELECT a.Id, a.%s FROM %s a WHERE LOWER(a.%s) IN (%s)", col, at.table, col, placeholders)
			if at.live != "1=1" {
				query = fmt.Sprintf("SELECT a.Id, a.%s FROM %s a WHERE %s AND LOWER(a.%s) IN (%s)", col, at.table, at.live, col, placeholders)
			}
			rows, err := s.Reader.QueryContext(ctx, query, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var accountID, siteID string
				if err := rows.Scan(&accountID, &siteID); err != nil {
					rows.Close()
					return nil, err
				}
				siteKey := strings.ToLower(siteID)
				if _, dup := owners[siteKey]; dup {
					rows.Close()
					return nil, policyErr("ambiguous_account_owner", "A linked site has more than one account owner.")
				}
				owners[siteKey] = AccountIdentity{ProviderKey: provider, AccountID: accountID}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()
		}
	}
	return owners, nil
}

// ---- 私有帮手 ----

func selectionOf(row *policyRow) AccountNetworkSelection {
	if row == nil || row.Revision == nil {
		return AccountNetworkSelection{Mode: ModeLegacy}
	}
	return AccountNetworkSelection{Mode: row.Mode, ProxyProfileID: row.ProxyProfileID}
}

func stateOf(account AccountIdentity, row *policyRow) AccountNetworkPolicyState {
	state := AccountNetworkPolicyState{
		Account:   account,
		Selection: selectionOf(row),
	}
	if row != nil {
		state.Revision = row.Revision
		ticks := row.UpdatedAtUtcTicks
		state.UpdatedAtUtcTicks = &ticks
	}
	if err := validateSelection(state.Selection); err != nil {
		// 读路径损坏行按显式错误上抛（对齐 .NET State() 内校验）。
		return state
	}
	return state
}

func findPolicy(ctx context.Context, conn sqlExecer, account AccountIdentity) (*policyRow, error) {
	var mode int
	var proxyProfileID, revision sql.NullString
	var ticks int64
	err := conn.QueryRowContext(ctx,
		"SELECT Mode, ProxyProfileId, Revision, UpdatedAtUtcTicks FROM AccountNetworkPolicies WHERE ProviderKey=? AND AccountId=? COLLATE NOCASE",
		account.ProviderKey, account.AccountID).Scan(&mode, &proxyProfileID, &revision, &ticks)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	row := &policyRow{Mode: mode, UpdatedAtUtcTicks: ticks}
	if proxyProfileID.Valid {
		v := proxyProfileID.String
		row.ProxyProfileID = &v
	}
	if revision.Valid {
		v := revision.String
		row.Revision = &v
	}
	return row, nil
}

func requireAccount(ctx context.Context, conn sqlExecer, account AccountIdentity) error {
	at, ok := accountTables[account.ProviderKey]
	if !ok {
		return policyErr("account_not_found", "The account does not exist.")
	}
	query := fmt.Sprintf("SELECT 1 FROM %s a WHERE a.Id=? COLLATE NOCASE AND %s LIMIT 1", at.table, at.live)
	var one int
	err := conn.QueryRowContext(ctx, query, account.AccountID).Scan(&one)
	if err != nil {
		if err == sql.ErrNoRows {
			return policyErr("account_not_found", "The account does not exist.")
		}
		return err
	}
	return nil
}

func requireRevision(row *policyRow, expectedRevision *string) error {
	if expectedRevision == nil {
		return nil
	}
	if row == nil || row.Revision == nil || *row.Revision != *expectedRevision {
		return policyErr("account_network_revision_conflict", "The account network policy has changed.")
	}
	return nil
}

// urlParseAbsolute 绝对 URL 解析（已过 TryNormalizeProxyURL 校验）。
func urlParseAbsolute(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() {
		return nil, fmt.Errorf("egress: 端点解析失败")
	}
	return u, nil
}
