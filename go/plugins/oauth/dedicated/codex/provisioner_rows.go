package codex

// 供给器的行读写：CodexAccount / Site 的全列扫描与按 Id 加载、IN 查询辅助。

import (
	"context"
	"database/sql"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

// provisionAccountColumns 供给与管理端点用到的 CodexAccounts 列。
const provisionAccountColumns = `Id, DisplayName, IsDisplayNameCustom, Email, AccountId, PlanType, AccessToken, RefreshToken, IdToken,
	TokenExpiresAt, LastRefreshAt, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, AutoDisableThreshold,
	IsQuotaCooling, QuotaCoolingUntil, LastQuotaRawJson, LastQuotaCheckedAt, CreatedAt, WeeklyAnchorMode, AnchoredWeeklyResetAt, LastWeeklyAnchorAt, LastWeeklyAnchorError`

// provisionSiteColumns 供给流程用到的 Sites 列。
const provisionSiteColumns = `Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses,
	IsEnabled, CreatedAt, ManagedSource, ExtraHeadersJson, ClientEmulation, EgressProxyUrl`

// loadAccountById 按 Id 加载账号（.NET Guid 主键等值不区分文本大小写）；不存在返回 nil。
func loadAccountById(ctx context.Context, q dbQuerier, id string) (*domain.CodexAccount, error) {
	row := q.QueryRowContext(ctx, `SELECT `+provisionAccountColumns+` FROM CodexAccounts WHERE Id = ? COLLATE NOCASE`, id)
	a, err := scanProvisionAccount(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return a, err
}

// loadSiteById 按 Id 加载站点；不存在返回 nil。
func loadSiteById(ctx context.Context, q dbQuerier, id string) (*domain.Site, error) {
	row := q.QueryRowContext(ctx, `SELECT `+provisionSiteColumns+` FROM Sites WHERE Id = ? COLLATE NOCASE`, id)
	s, err := scanProvisionSite(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return s, err
}

func scanProvisionAccount(rs rowScanner) (*domain.CodexAccount, error) {
	a := &domain.CodexAccount{}
	var email, accountID, plan, access, refresh, idToken, quotaRaw, anchorErr sql.NullString
	var expiresAt, lastRefresh, coolingUntil, quotaChecked, anchoredReset, lastAnchorAt sql.NullString
	var threshold sql.NullFloat64
	if err := rs.Scan(&a.Id, &a.DisplayName, &a.IsDisplayNameCustom, &email, &accountID, &plan, &access, &refresh, &idToken,
		&expiresAt, &lastRefresh, &a.LinkedSiteId, &a.IsEnabled, &a.RequiresReauth, &a.DisabledByFeatureToggle,
		&a.ManuallyDisabled, &threshold, &a.IsQuotaCooling, &coolingUntil, &quotaRaw, &quotaChecked, &a.CreatedAt,
		&a.WeeklyAnchorMode, &anchoredReset, &lastAnchorAt, &anchorErr); err != nil {
		return nil, err
	}
	a.Email = nullStrPtr(email)
	a.AccountId = nullStrPtr(accountID)
	a.PlanType = nullStrPtr(plan)
	a.AccessToken = nullStrPtr(access)
	a.RefreshToken = nullStrPtr(refresh)
	a.IdToken = nullStrPtr(idToken)
	a.TokenExpiresAt = parseDbTimePtr(expiresAt)
	a.LastRefreshAt = parseDbTimePtr(lastRefresh)
	if threshold.Valid {
		v := threshold.Float64
		a.AutoDisableThreshold = &v
	}
	a.QuotaCoolingUntil = parseDbTimePtr(coolingUntil)
	a.LastQuotaRawJson = nullStrPtr(quotaRaw)
	a.LastQuotaCheckedAt = parseDbTimePtr(quotaChecked)
	a.AnchoredWeeklyResetAt = parseDbTimePtr(anchoredReset)
	a.LastWeeklyAnchorAt = parseDbTimePtr(lastAnchorAt)
	a.LastWeeklyAnchorError = nullStrPtr(anchorErr)
	return a, nil
}

func scanProvisionSite(rs rowScanner) (*domain.Site, error) {
	s := &domain.Site{}
	var managed, extraHeaders, egressProxy sql.NullString
	if err := rs.Scan(&s.Id, &s.Name, &s.BaseUrl, &s.EndpointPathMode, &s.ApiKey, &s.ProtocolType, &s.SupportsOpenAi,
		&s.SupportsAnthropic, &s.SupportsResponses, &s.IsEnabled, &s.CreatedAt, &managed, &extraHeaders, &s.ClientEmulation, &egressProxy); err != nil {
		return nil, err
	}
	s.ManagedSource = nullStrPtr(managed)
	s.ExtraHeadersJson = nullStrPtr(extraHeaders)
	s.EgressProxyUrl = nullStrPtr(egressProxy)
	return s, nil
}

// strArg 可空文本的 SQL 参数（nil → NULL）。
func strArg(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// ---- IN 查询辅助（分块）----

const inChunkSize = 400

func inPlaceholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func inChunks(values []string) [][]string {
	var out [][]string
	for start := 0; start < len(values); start += inChunkSize {
		end := start + inChunkSize
		if end > len(values) {
			end = len(values)
		}
		out = append(out, values[start:end])
	}
	return out
}

// queryModelLibraryIDs ModelName → Id（精确匹配，SQLite BINARY）。
func queryModelLibraryIDs(ctx context.Context, tx *sql.Tx, names []string) (map[string]string, error) {
	out := map[string]string{}
	for _, chunk := range inChunks(names) {
		args := make([]any, len(chunk))
		for i, v := range chunk {
			args[i] = v
		}
		rows, err := tx.QueryContext(ctx, `SELECT ModelName, Id FROM ModelLibraryItems WHERE ModelName IN (`+inPlaceholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name, id string
			if err := rows.Scan(&name, &id); err != nil {
				rows.Close()
				return nil, err
			}
			out[name] = id
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// queryMappingNames 指定站点下已存在的 RemoteModelName 集合。
func queryMappingNames(ctx context.Context, tx *sql.Tx, siteID string, names []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, chunk := range inChunks(names) {
		args := make([]any, 0, len(chunk)+1)
		args = append(args, siteID)
		for _, v := range chunk {
			args = append(args, v)
		}
		rows, err := tx.QueryContext(ctx, `SELECT RemoteModelName FROM SiteModelMappings WHERE SiteId=? COLLATE NOCASE AND RemoteModelName IN (`+
			inPlaceholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return nil, err
			}
			out[name] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
