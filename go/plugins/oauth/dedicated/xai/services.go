package xai

// xAI 账号供给 / 凭据刷新 / 额度查询 / 后台续期（对齐 .NET XaiAccountProvisioner / XaiQuotaService /
// XaiTokenRefreshService）。隐藏 Site：EndpointPathMode=versioned-base（api.x.ai/v1 已含版本段）、
// SupportsOpenAi + SupportsResponses 双能力（xAI 原生两一等端点，转发按请求协议直传不转换）。

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/routegraph"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// ProviderKey 账号 / 凭据快照 / 策略表里的 provider 键。
const ProviderKey = "xai"

// emptyGUID Guid.Empty。
const emptyGUID = "00000000-0000-0000-0000-000000000000"

// CacheInvalidator 配置变更后的分域缓存失效。
type CacheInvalidator interface {
	InvalidateRouteTargets()
	InvalidateModelMetadata()
}

// PolicyStore 事务内的账号出口策略持久化。
type PolicyStore interface {
	SetInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, selection netpolicy.AccountNetworkSelection,
		expectedRevision *string, expectedProfileRevision *int64) (netpolicy.AccountNetworkPolicyState, error)
	DeleteInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, expectedRevision *string) error
}

// 错误形态（对齐 .NET）。
var (
	// ErrAccountGone KeyNotFoundException("账号不存在")。
	ErrAccountGone = errors.New("账号不存在")
	// ErrDisplayNameRequired ArgumentException("账号展示名不能为空")。
	ErrDisplayNameRequired = errors.New("账号展示名不能为空")
)

// ProvisionInput 账号创建 / 更新输入。
type ProvisionInput struct {
	DisplayName    string
	Email          *string
	ExternalUserID *string
	AccessToken    string
	RefreshToken   *string
	TokenType      *string
	Scope          *string
	TokenExpiresAt *time.Time
}

// Provisioner xAI 账号供给。
type Provisioner struct {
	Writer   *sql.DB
	Reader   *sql.DB
	Cache    CacheInvalidator
	Policies PolicyStore
	Logger   *slog.Logger
	Now      func() time.Time
}

func NewProvisioner(writer, reader *sql.DB, cache CacheInvalidator, policies PolicyStore, logger *slog.Logger) *Provisioner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provisioner{Writer: writer, Reader: reader, Cache: cache, Policies: policies, Logger: logger, Now: time.Now}
}

func (p *Provisioner) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Provisioner) invalidate(routeTargets, modelMetadata bool) {
	if p.Cache == nil {
		return
	}
	if routeTargets {
		p.Cache.InvalidateRouteTargets()
	}
	if modelMetadata {
		p.Cache.InvalidateModelMetadata()
	}
}

// provisionGate 供给全局门。
var provisionGate = make(chan struct{}, 1)

func acquireProvisionGate(ctx context.Context) (func(), error) {
	select {
	case provisionGate <- struct{}{}:
		return func() { <-provisionGate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// LockCredentials xAI 账号的凭证锁。
func LockCredentials(ctx context.Context, accountID string) (func(), error) {
	return oauthcore.LockCredentials(ctx, ProviderKey, accountID)
}

// ProvisionFromTokens 创建或更新 xAI 账号（含隐藏 Site）。
func (p *Provisioner) ProvisionFromTokens(ctx context.Context, input ProvisionInput, operation *netpolicy.NetworkOperationContext,
	updateNetworkPolicy bool) (*domain.XaiAccount, error) {
	release, err := acquireProvisionGate(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return p.provisionCore(ctx, input, operation, updateNetworkPolicy)
}

func (p *Provisioner) provisionCore(ctx context.Context, input ProvisionInput, operation *netpolicy.NetworkOperationContext,
	updateNetworkPolicy bool) (*domain.XaiAccount, error) {
	tx, err := p.Writer.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `UPDATE XaiAccounts SET UpdatedAt=UpdatedAt WHERE 1=0`); err != nil {
		return nil, err
	}
	knownID := ""
	if operation != nil && operation.Account != nil && operation.Account.ProviderKey == ProviderKey {
		knownID = operation.Account.AccountID
	}
	var existing *domain.XaiAccount
	if knownID != "" {
		if existing, err = loadAccountT(ctx, tx, knownID); err != nil {
			return nil, err
		}
		if existing == nil {
			return nil, ErrAccountGone
		}
	} else if existing, err = p.findExistingT(ctx, tx, input.Email, input.ExternalUserID); err != nil {
		return nil, err
	}
	now := p.now()
	var account *domain.XaiAccount
	var site *siteRow
	if existing != nil {
		account = existing
		if site, err = loadSiteT(ctx, tx, account.LinkedSiteId); err != nil {
			return nil, err
		}
		if site == nil {
			return nil, fmt.Errorf("Linked site %s not found for xAI account %s", account.LinkedSiteId, account.Id)
		}
		account.AccessToken = strPtr(input.AccessToken)
		if !isBlankPtr(input.RefreshToken) {
			account.RefreshToken = input.RefreshToken
		}
		account.Scope = input.Scope
		account.TokenExpiresAt = dbTimePtrOrNil(input.TokenExpiresAt)
		account.LastRefreshAt = dbTimePtrOrNil(&now)
		if account.RequiresReauth {
			account.RequiresReauth = false
			var enabled int
			if err := tx.QueryRowContext(ctx, `SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1`).Scan(&enabled); err == nil && enabled == 0 {
				account.DisabledByFeatureToggle = true
			}
			account.IsEnabled = !account.ManuallyDisabled && !account.DisabledByFeatureToggle && !account.IsDeleted
		}
		if !isEmptyPtr(input.Email) {
			account.Email = input.Email
		}
		if !isEmptyPtr(input.ExternalUserID) {
			account.ExternalUserId = input.ExternalUserID
		}
		if !isBlankStr(input.DisplayName) {
			account.DisplayName = input.DisplayName
		}
		account.UpdatedAt = domain.NewDbTime(now)
		site.ApiKey = input.AccessToken
		if !isBlankStr(input.DisplayName) {
			site.Name = input.DisplayName
		}
		site.IsEnabled = account.IsEnabled
		if _, err := tx.ExecContext(ctx, `UPDATE XaiAccounts SET AccessToken=?, RefreshToken=?, Scope=?, TokenExpiresAt=?, LastRefreshAt=?,
			RequiresReauth=?, DisabledByFeatureToggle=?, Email=?, ExternalUserId=?, DisplayName=?, IsEnabled=?, ManuallyDisabled=?, IsDeleted=?, UpdatedAt=? WHERE Id=?`,
			textArg(account.AccessToken), textArg(account.RefreshToken), textArg(account.Scope), timeArg(account.TokenExpiresAt),
			timeArg(account.LastRefreshAt), boolToInt(account.RequiresReauth), boolToInt(account.DisabledByFeatureToggle),
			textArg(account.Email), textArg(account.ExternalUserId), account.DisplayName, boolToInt(account.IsEnabled),
			boolToInt(account.ManuallyDisabled), boolToInt(account.IsDeleted), domain.FormatDbTime(now), account.Id); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET ApiKey=?, Name=?, IsEnabled=? WHERE Id=?`,
			site.ApiKey, site.Name, boolToInt(site.IsEnabled), site.Id); err != nil {
			return nil, err
		}
	} else {
		site = &siteRow{Id: newGUIDD()}
		switch {
		case !isBlankStr(input.DisplayName):
			site.Name = input.DisplayName
		case input.Email != nil:
			site.Name = *input.Email
		default:
			site.Name = "Grok 账号"
		}
		site.BaseUrl = ApiBaseURL
		site.ApiKey = input.AccessToken
		site.IsEnabled = true
		// api.x.ai/v1 已含版本段：转发直接追加 /chat/completions 或 /responses；
		// xAI 原生提供 OpenAI Chat 与 Responses 两个一等端点，双能力声明，转发按请求协议直传不转换。
		if _, err := tx.ExecContext(ctx, `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi,
			SupportsAnthropic, SupportsResponses, IsEnabled, ClientEmulation, CreatedAt, ManagedSource)
			VALUES (?, ?, ?, 'versioned-base', ?, 'OpenAI', 1, 0, 1, 1, 'None', ?, ?)`,
			site.Id, site.Name, site.BaseUrl, site.ApiKey, domain.FormatDbTime(now), ManagedSource); err != nil {
			return nil, err
		}
		account = &domain.XaiAccount{
			Id: newGUIDD(), DisplayName: site.Name, Email: input.Email, ExternalUserId: input.ExternalUserID,
			AccessToken: strPtr(input.AccessToken), RefreshToken: input.RefreshToken, Scope: input.Scope,
			TokenExpiresAt: dbTimePtrOrNil(input.TokenExpiresAt), LastRefreshAt: dbTimePtrOrNil(&now),
			LinkedSiteId: site.Id, IsEnabled: true,
		}
		account.CreatedAt = domain.NewDbTime(now)
		account.UpdatedAt = domain.NewDbTime(now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO XaiAccounts (Id, DisplayName, Email, ExternalUserId, AccessToken, RefreshToken, Scope,
			TokenExpiresAt, LastRefreshAt, RequiresReauth, LinkedSiteId, IsEnabled, ManuallyDisabled, DisabledByFeatureToggle, IsDeleted, CreatedAt, UpdatedAt)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 1, 0, 0, 0, ?, ?)`,
			account.Id, account.DisplayName, textArg(account.Email), textArg(account.ExternalUserId), account.AccessToken,
			textArg(account.RefreshToken), textArg(account.Scope), timeArg(account.TokenExpiresAt), timeArg(account.LastRefreshAt),
			site.Id, domain.FormatDbTime(now), domain.FormatDbTime(now)); err != nil {
			return nil, err
		}
	}
	if updateNetworkPolicy {
		if p.Policies == nil || operation == nil {
			return nil, policyError("network_policy_unavailable", "Network policy persistence is unavailable.")
		}
		if _, err := p.Policies.SetInTx(ctx, tx, netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id},
			operation.Selection, nil, operation.ExpectedProfileRevision); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	// 模型由用户手动选择导入；供给和重新登录不请求目录或修改映射。
	p.invalidate(true, true)
	return account, nil
}

// graphCache 把图变更的缓存失效映射到分域钩子。
type graphCache struct{ p *Provisioner }

func (g graphCache) InvalidateDeletedRouteEntry(string) { g.p.invalidate(true, false) }
func (g graphCache) InvalidateModelMetadata()           { g.p.invalidate(false, true) }
func (g graphCache) InvalidateRouteTargets()            { g.p.invalidate(true, false) }

// Toggle 启停账号；账号不存在静默返回。
func (p *Provisioner) Toggle(ctx context.Context, accountID string, enabled bool) error {
	tx, err := p.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `UPDATE XaiAccounts SET UpdatedAt=UpdatedAt WHERE 1=0`); err != nil {
		return err
	}
	account, err := loadAccountT(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if account == nil {
		_ = tx.Commit()
		committed = true
		return nil
	}
	now := p.now()
	account.ManuallyDisabled = !enabled
	account.IsEnabled = enabled && !account.RequiresReauth && !account.DisabledByFeatureToggle && !account.IsDeleted
	account.UpdatedAt = domain.NewDbTime(now)
	if _, err := tx.ExecContext(ctx, `UPDATE XaiAccounts SET IsEnabled=?, ManuallyDisabled=?, UpdatedAt=? WHERE Id=?`,
		boolToInt(account.IsEnabled), boolToInt(account.ManuallyDisabled), domain.FormatDbTime(now), account.Id); err != nil {
		return err
	}
	if site, err := loadSiteT(ctx, tx, account.LinkedSiteId); err != nil {
		return err
	} else if site != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET IsEnabled=? WHERE Id=?`, boolToInt(account.IsEnabled), site.Id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	p.invalidate(true, false)
	return nil
}

// Update 编辑账号（展示名必填；可选换 refresh_token：仅清刷新拒绝标记，不清转发 401 禁用）。
func (p *Provisioner) Update(ctx context.Context, accountID, displayName string, refreshToken *string) (*domain.XaiAccount, error) {
	account, err := loadAccountT(ctx, p.Writer, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, ErrAccountGone
	}
	if isBlankStr(displayName) {
		return nil, ErrDisplayNameRequired
	}
	now := p.now()
	account.DisplayName = strings.TrimSpace(displayName)
	account.UpdatedAt = domain.NewDbTime(now)
	if site, err := loadSiteT(ctx, p.Writer, account.LinkedSiteId); err != nil {
		return nil, err
	} else if site != nil {
		if _, err := p.Writer.ExecContext(ctx, `UPDATE Sites SET Name=? WHERE Id=?`, account.DisplayName, site.Id); err != nil {
			return nil, err
		}
	}
	if !isBlankPtr(refreshToken) {
		account.RefreshToken = strPtr(strings.TrimSpace(*refreshToken))
		if _, err := p.Writer.ExecContext(ctx, `UPDATE XaiAccounts SET DisplayName=?, RefreshToken=?, UpdatedAt=? WHERE Id=?`,
			account.DisplayName, account.RefreshToken, domain.FormatDbTime(now), account.Id); err != nil {
			return nil, err
		}
		// Only clear a refresh-refusal marker, not a forwarding 401 that disabled the account.
		if _, err := p.Writer.ExecContext(ctx, `UPDATE XaiAccounts SET RequiresReauth=0
			WHERE Id=? AND IsEnabled=1 AND RefreshToken=?`, account.Id, account.RefreshToken); err != nil {
			return nil, err
		}
	} else {
		if _, err := p.Writer.ExecContext(ctx, `UPDATE XaiAccounts SET DisplayName=?, UpdatedAt=? WHERE Id=?`,
			account.DisplayName, domain.FormatDbTime(now), account.Id); err != nil {
			return nil, err
		}
	}
	p.invalidate(true, false)
	return account, nil
}

// Delete 级联删除 xAI 账号（图变更门内）。
func (p *Provisioner) Delete(ctx context.Context, accountID string) (bool, error) {
	deleted, err := routegraph.ExecuteGraphMutation(ctx, routegraph.NewDeleter(p.Writer, graphCache{p}), func(tx *sql.Tx) (bool, error) {
		account, err := loadAccountT(ctx, tx, accountID)
		if err != nil {
			return false, err
		}
		if account == nil {
			return false, nil
		}
		if p.Policies != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE AccountNetworkPolicies SET Revision=Revision WHERE 1=0`); err != nil {
				return false, err
			}
			if err := p.Policies.DeleteInTx(ctx, tx, netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id}, nil); err != nil {
				return false, err
			}
		}
		if account.LinkedSiteId != emptyGUID {
			if _, err := routegraph.RemoveSitesInTx(ctx, tx, []string{account.LinkedSiteId}); err != nil {
				return false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM XaiAccounts WHERE Id=? COLLATE NOCASE`, account.Id); err != nil {
			return false, err
		}
		return true, nil
	})
	if err != nil {
		return false, err
	}
	p.invalidate(true, false)
	return deleted, nil
}

// ModelSelection 同步模型选择（slug 即上游名）。
type ModelSelection struct {
	Slug        string
	DisplayName string
	Selected    bool
}

// SyncRemoteModels 按完整清单同步映射（映射存 slug 原名）。
func (p *Provisioner) SyncRemoteModels(ctx context.Context, linkedSiteID string, models []ModelSelection) error {
	if len(models) == 0 {
		return nil
	}
	tx, err := p.Writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	upstreamNames := map[string]bool{}
	for _, m := range models {
		if n := strings.TrimSpace(m.Slug); n != "" {
			upstreamNames[strings.ToLower(n)] = true
		}
	}
	mappings, err := queryMappingsT(ctx, tx, linkedSiteID)
	if err != nil {
		return err
	}
	existingByUpstream := map[string]*siteMapping{}
	for _, m := range mappings {
		if upstreamNames[strings.ToLower(m.remoteName)] {
			if _, dup := existingByUpstream[strings.ToLower(m.remoteName)]; !dup {
				existingByUpstream[strings.ToLower(m.remoteName)] = m
			}
		}
	}
	seenUpstreams := map[string]bool{}
	for _, m := range models {
		if isBlankStr(m.Slug) {
			continue
		}
		upstream := strings.TrimSpace(m.Slug)
		if seenUpstreams[strings.ToLower(upstream)] {
			continue
		}
		seenUpstreams[strings.ToLower(upstream)] = true
		mapping, ok := existingByUpstream[strings.ToLower(upstream)]
		if ok {
			if mapping.isEnabled != m.Selected {
				mapping.isEnabled = m.Selected
				if _, err := tx.ExecContext(ctx, `UPDATE SiteModelMappings SET IsEnabled=? WHERE Id=?`, boolToInt(mapping.isEnabled), mapping.id); err != nil {
					return err
				}
			}
			continue
		}
		if !m.Selected {
			continue
		}
		item, err := resolveModelItem(ctx, tx, upstream, m.DisplayName, p.now())
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus,
			MaxConcurrency, IsEnabled, ClientEmulation) VALUES (?, ?, ?, ?, 'imported', 0, 1, 'None')`,
			newGUIDD(), linkedSiteID, item.id, upstream); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	p.invalidate(true, true)
	return nil
}

// resolveModelItem 模型库条目解析：按名查找 → 新建。
func resolveModelItem(ctx context.Context, tx *sql.Tx, modelName, displayName string, now time.Time) (*libraryItem, error) {
	rows, err := tx.QueryContext(ctx, `SELECT Id, ModelName, DisplayName FROM ModelLibraryItems WHERE ModelName=? LIMIT 1`, modelName)
	if err != nil {
		return nil, err
	}
	item, err := scanOneLibraryItem(rows)
	if err != nil {
		return nil, err
	}
	if item != nil {
		return item, nil
	}
	display := modelName
	if !isBlankStr(displayName) {
		display = displayName
	}
	id := newGUIDD()
	if _, err := tx.ExecContext(ctx, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort,
		ClientEmulation, IsEnabled, CreatedAt) VALUES (?, ?, ?, 'chat', '', 'None', 1, ?)`,
		id, modelName, display, domain.FormatDbTime(now)); err != nil {
		return nil, err
	}
	return &libraryItem{id: id, modelName: modelName, displayName: display}, nil
}

// ---- 行读取 ----

const accountColumns = `Id, DisplayName, Email, ExternalUserId, AccessToken, RefreshToken, Scope, TokenExpiresAt, LastRefreshAt,
	RequiresReauth, LinkedSiteId, IsEnabled, ManuallyDisabled, DisabledByFeatureToggle, LastQuotaRawJson, LastQuotaCheckedAt,
	IsDeleted, CreatedAt, UpdatedAt`

const accountColumnsSQL = `SELECT ` + accountColumns + ` FROM XaiAccounts`

type rowScanner interface{ Scan(dest ...any) error }

func scanAccount(rs rowScanner) (*domain.XaiAccount, error) {
	var a domain.XaiAccount
	var email, externalUserID, access, refresh, scope, expires, last, reauth, linked, enabled, manual, feature, raw,
		checked, deleted, created, updated sql.NullString
	if err := rs.Scan(&a.Id, &a.DisplayName, &email, &externalUserID, &access, &refresh, &scope, &expires, &last, &reauth,
		&linked, &enabled, &manual, &feature, &raw, &checked, &deleted, &created, &updated); err != nil {
		return nil, err
	}
	a.Email, a.ExternalUserId = nullStrPtr(email), nullStrPtr(externalUserID)
	a.AccessToken, a.RefreshToken, a.Scope = nullStrPtr(access), nullStrPtr(refresh), nullStrPtr(scope)
	a.RequiresReauth = reauth.String == "1"
	a.LinkedSiteId = linked.String
	a.IsEnabled = enabled.String == "1"
	a.ManuallyDisabled = manual.String == "1"
	a.DisabledByFeatureToggle = feature.String == "1"
	a.LastQuotaRawJson = nullStrPtr(raw)
	a.IsDeleted = deleted.String == "1"
	for _, pair := range []struct {
		name string
		src  sql.NullString
		dst  **domain.DbTime
	}{
		{"TokenExpiresAt", expires, &a.TokenExpiresAt}, {"LastRefreshAt", last, &a.LastRefreshAt},
		{"LastQuotaCheckedAt", checked, &a.LastQuotaCheckedAt},
	} {
		var src any
		if pair.src.Valid {
			src = pair.src.String
		}
		if err := domain.ScanNullableDbTime(pair.dst, src); err != nil {
			return nil, fmt.Errorf("%s绑定到XaiAccount失败: %w", pair.name, err)
		}
	}
	createdDb, err := domain.ParseDbStoredText(created.String)
	if err != nil {
		return nil, fmt.Errorf("CreatedAt绑定到XaiAccount失败: %w", err)
	}
	a.CreatedAt = createdDb
	updatedDb, err := domain.ParseDbStoredText(updated.String)
	if err != nil {
		return nil, fmt.Errorf("UpdatedAt绑定到XaiAccount失败: %w", err)
	}
	a.UpdatedAt = updatedDb
	return &a, nil
}

type dbQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func loadAccountT(ctx context.Context, q dbQuerier, id string) (*domain.XaiAccount, error) {
	account, err := scanAccount(q.QueryRowContext(ctx, accountColumnsSQL+` WHERE Id=? COLLATE NOCASE`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return account, err
}

func (p *Provisioner) findExistingT(ctx context.Context, q dbQuerier, email, externalUserID *string) (*domain.XaiAccount, error) {
	for _, probe := range []struct {
		field string
		value *string
	}{{"Email", email}, {"ExternalUserId", externalUserID}} {
		if isEmptyPtr(probe.value) {
			continue
		}
		rows, err := q.QueryContext(ctx, accountColumnsSQL+` WHERE IsDeleted=0 AND `+probe.field+`=? LIMIT 1`, *probe.value)
		if err != nil {
			return nil, err
		}
		account, err := scanOneAccount(rows)
		if err != nil {
			return nil, err
		}
		if account != nil {
			return account, nil
		}
	}
	return nil, nil
}

func scanOneAccount(rows *sql.Rows) (*domain.XaiAccount, error) {
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	return scanAccount(rows)
}

func scanOneLibraryItem(rows *sql.Rows) (*libraryItem, error) {
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var item libraryItem
	if err := rows.Scan(&item.id, &item.modelName, &item.displayName); err != nil {
		return nil, err
	}
	return &item, nil
}

type siteRow struct {
	Id        string
	Name      string
	BaseUrl   string
	ApiKey    string
	IsEnabled bool
}

func loadSiteT(ctx context.Context, q dbQuerier, id string) (*siteRow, error) {
	var s siteRow
	var enabled int
	err := q.QueryRowContext(ctx, `SELECT Id, Name, BaseUrl, ApiKey, IsEnabled FROM Sites WHERE Id=? COLLATE NOCASE`, id).
		Scan(&s.Id, &s.Name, &s.BaseUrl, &s.ApiKey, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.IsEnabled = enabled == 1
	return &s, nil
}

type siteMapping struct {
	id, remoteName, modelLibraryItemID, lastStatus string
	isEnabled                                      bool
}

func queryMappingsT(ctx context.Context, q dbQuerier, siteID string) ([]*siteMapping, error) {
	rows, err := q.QueryContext(ctx, `SELECT Id, RemoteModelName, ModelLibraryItemId, LastStatus, IsEnabled FROM SiteModelMappings WHERE SiteId=? COLLATE NOCASE`, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*siteMapping
	for rows.Next() {
		var m siteMapping
		var enabled int
		if err := rows.Scan(&m.id, &m.remoteName, &m.modelLibraryItemID, &m.lastStatus, &enabled); err != nil {
			return nil, err
		}
		m.isEnabled = enabled == 1
		out = append(out, &m)
	}
	return out, rows.Err()
}

// ---- 凭据刷新 ----

// CredentialRefresher 账号级凭据刷新。
type CredentialRefresher struct {
	Writer         *sql.DB
	Reader         dbQuerier
	OAuth          *OAuthClient
	NetworkFactory netpolicy.BoundClientFactory
	Cache          CacheInvalidator
	Logger         *slog.Logger
	Now            func() time.Time
}

func (r *CredentialRefresher) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// ProviderKey 实现 oauthcore.RefreshProvider。
func (r *CredentialRefresher) ProviderKey() string { return ProviderKey }

func (r *CredentialRefresher) invalidate() {
	if r.Cache != nil {
		r.Cache.InvalidateRouteTargets()
		r.Cache.InvalidateModelMetadata()
	}
}

// RefreshForAccount 在账号凭证锁内刷新（无 refresh_token / 已删除 → ""；令牌已被其他请求刷新 → 直接复用）。
func (r *CredentialRefresher) RefreshForAccount(ctx context.Context, accountID, staleAccessToken string) (string, error) {
	release, err := LockCredentials(ctx, accountID)
	if err != nil {
		return "", err
	}
	defer release()
	account, err := loadAccountT(ctx, r.Reader, accountID)
	if err != nil {
		return "", err
	}
	if account == nil || account.IsDeleted || isBlankPtr(account.RefreshToken) {
		return "", nil
	}
	if deref(account.AccessToken) != staleAccessToken {
		return deref(account.AccessToken), nil
	}
	oauth := r.OAuth
	if r.NetworkFactory != nil && strings.TrimSpace(account.Id) != "" {
		rt := r.NetworkFactory.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id}, "token-refresh")
		oauth = oauth.WithTransport(rt)
	}
	tokens, err := oauth.RefreshToken(ctx, deref(account.RefreshToken))
	if err != nil {
		if errors.Is(err, XaiRefreshTokenInvalid) {
			return "", &oauthcore.RefreshRefusedError{Reason: err.Error(), StatusCode: http.StatusBadRequest, Cause: err}
		}
		return "", err
	}
	now := r.now()
	access, refresh := tokens.AccessToken, tokens.RefreshToken
	if access == "" {
		access = deref(account.AccessToken)
	}
	if refresh == "" {
		refresh = deref(account.RefreshToken)
	}
	if _, err := r.Writer.ExecContext(ctx, `UPDATE XaiAccounts SET AccessToken=?, RefreshToken=?, Scope=?, TokenExpiresAt=?, LastRefreshAt=?, UpdatedAt=? WHERE Id=?`,
		access, refresh, textArg(tokens.Scope), timeArg(dbTimePtrOrNil(tokens.ExpiresAt)),
		domain.FormatDbTime(now), domain.FormatDbTime(now), account.Id); err != nil {
		return "", err
	}
	if site, err := loadSiteT(ctx, r.Reader, account.LinkedSiteId); err == nil && site != nil && tokens.AccessToken != "" {
		if _, err := r.Writer.ExecContext(ctx, `UPDATE Sites SET ApiKey=? WHERE Id=?`, tokens.AccessToken, site.Id); err != nil {
			return "", err
		}
	}
	r.invalidate()
	return tokens.AccessToken, nil
}

// ---- 额度服务 ----

// QuotaWindow 额度窗口（内部口径）。
type QuotaWindow struct {
	ID          string
	Label       string
	UsedPercent float64
	ResetLabel  string
	ResetAtUtc  *time.Time
}

// QuotaInfo 额度查询结果（内部口径）。
type QuotaInfo struct {
	Success              bool
	Error                *string
	UpstreamUnauthorized bool
	// CredentialInvalid 已确定性标记需重新登录（不打上游）。
	CredentialInvalid bool
	PlanType          *string
	RawJson           string
	CheckedAt         time.Time
	Windows           []QuotaWindow
}

// QuotaResultCacheTtl 结果缓存时长（防抖：非强制刷新走缓存）。
const QuotaResultCacheTtl = 30 * time.Second

// QuotaService xAI 额度查询服务（30s 缓存 + single-flight；RequiresReauth 时直接确定性报错不打上游）。
type QuotaService struct {
	Writer         *sql.DB
	Reader         dbQuerier
	HTTP           *http.Client
	NetworkFactory netpolicy.BoundClientFactory
	Logger         *slog.Logger
	Now            func() time.Time
	// stateWriter 状态写入器（nil = 按库构造）。
	stateWriter *oauthcore.StateWriter
	// Endpoint 账单端点（空 = GrokBillingEndpoint；测试可替换）。
	Endpoint string
	// Timeout 单请求预算（0 = 30s）。
	Timeout time.Duration
	// Invalidate 结果持久化 / 启停变更后的缓存失效钩子（可空）。
	Invalidate func()
	// AutoDisableDisabled 关闭自动禁用。
	AutoDisableDisabled bool

	mu    sync.Mutex
	cache map[string]quotaCacheEntry
	locks *oauthcore.KeyedLock
}

type quotaCacheEntry struct {
	info    *QuotaInfo
	expires time.Time
}

func NewQuotaService(writer *sql.DB, reader dbQuerier, logger *slog.Logger) *QuotaService {
	return &QuotaService{Writer: writer, Reader: reader, HTTP: http.DefaultClient, Logger: logger,
		cache: map[string]quotaCacheEntry{}, locks: &oauthcore.KeyedLock{}, Timeout: 30 * time.Second}
}

func (s *QuotaService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *QuotaService) invalidate() {
	if s.Invalidate != nil {
		s.Invalidate()
	}
}

func (s *QuotaService) warn(msg string, args ...any) {
	if s.Logger != nil {
		s.Logger.Warn(msg, args...)
	}
}

// ParseCachedQuota 解析 base64 缓存快照；无法定位 → nil。
func ParseCachedQuota(rawBase64 string) *QuotaInfo {
	snapshot, ok := tryParseCached(rawBase64)
	if !ok {
		return nil
	}
	w := windowOf(snapshot, time.Now())
	return &QuotaInfo{Success: true, RawJson: rawBase64, PlanType: strPtr("Grok Credits"), CheckedAt: time.Now(), Windows: []QuotaWindow{w}}
}

// tryParseCached base64 → BillingSnapshot。
func tryParseCached(rawBase64 string) (BillingSnapshot, bool) {
	raw, err := base64.StdEncoding.DecodeString(rawBase64)
	if err != nil {
		return BillingSnapshot{}, false
	}
	snapshot, err := Parse(raw, time.Now().Unix())
	if err != nil {
		return BillingSnapshot{}, false
	}
	return snapshot, true
}

func windowOf(snapshot BillingSnapshot, now time.Time) QuotaWindow {
	label := DescribeWindow(snapshot.ResetsAtSeconds, now.Unix())
	var resetAt *time.Time
	var resetLabel = "N/A"
	if snapshot.ResetsAtSeconds != nil {
		at := time.Unix(*snapshot.ResetsAtSeconds, 0)
		resetAt = &at
		resetLabel = at.Local().Format("01-02 15:04")
	}
	return QuotaWindow{ID: "grok_credits", Label: label, UsedPercent: snapshot.UsedPercent, ResetLabel: resetLabel, ResetAtUtc: resetAt}
}

// Query 查询额度（非强制刷新先走 30s 缓存；凭据失效 / 上游未授权不写缓存）。
func (s *QuotaService) Query(ctx context.Context, account *domain.XaiAccount, forceRefresh bool) (*QuotaInfo, error) {
	key := strings.ToLower(strings.ReplaceAll(account.Id, "-", ""))
	cacheKey := "xai-quota-" + key
	if !forceRefresh {
		if cached := s.cached(cacheKey); cached != nil {
			return cached, nil
		}
	}
	release, err := s.locks.Acquire(ctx, key)
	if err != nil {
		return nil, err
	}
	defer release()
	if !forceRefresh {
		if cached := s.cached(cacheKey); cached != nil {
			return cached, nil
		}
	}
	info := s.queryUpstream(ctx, account)
	if info.Success {
		s.persist(ctx, account, info)
	}
	s.mu.Lock()
	if !info.CredentialInvalid && !info.UpstreamUnauthorized {
		s.cache[cacheKey] = quotaCacheEntry{info: info, expires: s.now().Add(QuotaResultCacheTtl)}
	} else {
		delete(s.cache, cacheKey)
	}
	s.mu.Unlock()
	return info, nil
}

func (s *QuotaService) cached(key string) *QuotaInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.cache[key]
	if !ok || s.now().After(entry.expires) {
		return nil
	}
	return entry.info
}

func (s *QuotaService) persist(ctx context.Context, account *domain.XaiAccount, info *QuotaInfo) {
	defer func() {
		if r := recover(); r != nil {
			s.warn("Persist xai quota result failed", "accountId", account.Id, "panic", r)
		}
	}()
	checked := domain.FormatDbTime(s.now())
	if _, err := s.Writer.ExecContext(ctx, `UPDATE XaiAccounts SET LastQuotaRawJson=?, LastQuotaCheckedAt=? WHERE Id=? COLLATE NOCASE`,
		info.RawJson, checked, account.Id); err != nil {
		s.warn("Persist xai quota result failed", "accountId", account.Id, "error", err)
		return
	}
	s.invalidate()
	if s.AutoDisableDisabled || !account.IsEnabled {
		return
	}
	var threshold int
	if err := s.Reader.QueryRowContext(ctx, `SELECT CodexAutoDisableThresholdPercent FROM SystemRuntimeSettings WHERE Id=1`).Scan(&threshold); err != nil {
		s.warn("Read auto-disable threshold failed", "error", err)
		return
	}
	if len(info.Windows) == 0 {
		return
	}
	max := info.Windows[0].UsedPercent
	for _, w := range info.Windows[1:] {
		if w.UsedPercent > max {
			max = w.UsedPercent
		}
	}
	if max >= float64(threshold) {
		s.SetEnabled(ctx, account, false, "quota-threshold")
		s.warn("xAI account auto-disabled", "accountId", account.Id,
			"reason", fmt.Sprintf("额度使用 %.1f%% 达到全局阈值 %d", max, threshold))
	}
}

// SetEnabled 启停账号（reason 分支对齐 SetEnabledAsync）。
func (s *QuotaService) SetEnabled(ctx context.Context, account *domain.XaiAccount, enabled bool, reason string) {
	lower := strings.ToLower(reason)
	switch {
	case enabled && lower == "quota-recovered", !enabled && lower == "quota-threshold":
		if _, err := s.StateChange(ctx, account.Id, enabled); err != nil {
			s.warn("Quota state change failed", "accountId", account.Id, "error", err)
			return
		}
		s.invalidate()
		return
	case enabled:
		if _, err := s.StateEnable(ctx, account.Id, lower == "feature-toggle-on"); err != nil {
			s.warn("Enable failed", "accountId", account.Id, "error", err)
			return
		}
		s.invalidate()
		return
	}
	var disabledByFeature int
	if lower == "feature-toggle-off" && account.IsEnabled {
		disabledByFeature = 1
	}
	if _, err := s.Writer.ExecContext(ctx, `UPDATE XaiAccounts SET IsEnabled=?, DisabledByFeatureToggle=? WHERE Id=? COLLATE NOCASE`,
		boolToInt(enabled), disabledByFeature, account.Id); err != nil {
		s.warn("SetEnabled failed", "accountId", account.Id, "error", err)
		return
	}
	s.setLinkedSiteEnabled(ctx, account.LinkedSiteId, enabled)
	s.invalidate()
}

// StateChange / StateEnable 走 oauthcore.StateWriter（由宿主装配注入；测试可桩）。
func (s *QuotaService) StateChange(ctx context.Context, accountID string, enabled bool) (bool, error) {
	return s.state().Change(ctx, ProviderKey, accountID, enabled, "")
}

func (s *QuotaService) StateEnable(ctx context.Context, accountID string, featureToggle bool) (bool, error) {
	return s.state().Enable(ctx, ProviderKey, accountID, featureToggle, false)
}

func (s *QuotaService) state() *oauthcore.StateWriter {
	if s.stateWriter != nil {
		return s.stateWriter
	}
	reader, _ := s.Reader.(*sql.DB)
	if reader == nil {
		return oauthcore.NewStateWriter(s.Writer, nil)
	}
	return oauthcore.NewStateWriter(s.Writer, reader)
}

func (s *QuotaService) setLinkedSiteEnabled(ctx context.Context, linkedSiteID string, enabled bool) {
	if linkedSiteID == "" {
		return
	}
	if _, err := s.Writer.ExecContext(ctx, `UPDATE Sites SET IsEnabled=? WHERE Id=? COLLATE NOCASE AND IsEnabled<>?`, boolToInt(enabled), linkedSiteID, boolToInt(enabled)); err != nil {
		s.warn("Set linked site enabled failed", "siteId", linkedSiteID, "error", err)
	}
}

// ApplyFeatureToggle OAuth 总开关切换（仅非删除账号）。
func (s *QuotaService) ApplyFeatureToggle(ctx context.Context, enabled bool) error {
	rows, err := s.Reader.QueryContext(ctx, accountColumnsSQL+` WHERE IsDeleted=0`)
	if err != nil {
		return err
	}
	accounts, err := collectAccounts(rows)
	if err != nil {
		return err
	}
	for _, account := range accounts {
		if enabled {
			if _, err := s.StateEnable(ctx, account.Id, true); err != nil {
				s.warn("Feature restore failed", "accountId", account.Id, "error", err)
			}
			if _, err := s.Writer.ExecContext(ctx, `UPDATE XaiAccounts SET DisabledByFeatureToggle=0
				WHERE Id=? COLLATE NOCASE AND RequiresReauth=1 AND DisabledByFeatureToggle=1
				  AND (SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1)=1`, account.Id); err != nil {
				s.warn("Feature restore failed", "accountId", account.Id, "error", err)
			}
			continue
		}
		if _, err := s.Writer.ExecContext(ctx, `UPDATE XaiAccounts SET IsEnabled=0, DisabledByFeatureToggle=CASE WHEN IsEnabled=1 OR DisabledByFeatureToggle=1 THEN 1 ELSE 0 END WHERE Id=? COLLATE NOCASE`, account.Id); err != nil {
			s.warn("Feature disable failed", "accountId", account.Id, "error", err)
			continue
		}
		s.setLinkedSiteEnabled(ctx, account.LinkedSiteId, false)
	}
	s.invalidate()
	return nil
}

func collectAccounts(rows *sql.Rows) ([]*domain.XaiAccount, error) {
	defer rows.Close()
	var out []*domain.XaiAccount
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// queryUpstream gRPC-web 账单查询（RequiresReauth 直接确定性报错不打上游）。
func (s *QuotaService) queryUpstream(ctx context.Context, account *domain.XaiAccount) *QuotaInfo {
	if account.RequiresReauth {
		// refresh_token 已被上游拒绝：不打上游（旧 access_token 必然 401），
		// 直接确定性报错引导重新登录，巡检不消耗上游配额。
		return &QuotaInfo{Success: false, CredentialInvalid: true, Error: strPtr("登录已失效，请重新登录"), Windows: []QuotaWindow{}}
	}
	if isBlankPtr(account.AccessToken) {
		return &QuotaInfo{Error: strPtr("账号无 access_token"), Windows: []QuotaWindow{}}
	}
	result, err := s.doUpstream(ctx, account)
	if err != nil {
		return &QuotaInfo{Error: strPtr(err.Error()), Windows: []QuotaWindow{}}
	}
	return result
}

func (s *QuotaService) endpoint() string {
	if s.Endpoint != "" {
		return s.Endpoint
	}
	return GrokBillingEndpoint
}

func (s *QuotaService) timeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return 30 * time.Second
}

// doUpstream 空 gRPC-web 帧 POST + 启发式解析；401 条件失效写；gRPC 13/14 按瞬时失败上抛。
func (s *QuotaService) doUpstream(ctx context.Context, account *domain.XaiAccount) (*QuotaInfo, error) {
	budget, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()
	// 空 gRPC-web 帧：1 字节 flags + 4 字节大端长度 0。
	request, err := http.NewRequestWithContext(budget, http.MethodPost, s.endpoint(), strings.NewReader("\x00\x00\x00\x00\x00"))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(deref(account.AccessToken)))
	request.Header.Set("Origin", "https://grok.com")
	request.Header.Set("Referer", "https://grok.com/?_s=usage")
	request.Header.Set("Accept", "*/*")
	request.Header.Set("Content-Type", "application/grpc-web+proto")
	request.Header.Set("x-grpc-web", "1")
	request.Header.Set("x-user-agent", "connect-es/2.1.1")
	request.Header.Set("User-Agent", "AITool")
	client := s.HTTP
	if s.NetworkFactory != nil && strings.TrimSpace(account.Id) != "" {
		client = &http.Client{
			Transport: s.NetworkFactory.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id}, "quota"),
			Timeout:   s.timeout(),
		}
	}
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(response.Body)
	if readErr != nil && response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil, readErr
	}
	status := response.StatusCode
	if status == http.StatusUnauthorized {
		invalidated := s.invalidateCredential(ctx, account)
		message := "上游 HTTP 401，账号凭证已更新，请重试"
		credentialInvalid := false
		if invalidated {
			message = "登录已失效（上游 HTTP 401），请重新登录"
			credentialInvalid = true
		}
		return &QuotaInfo{Success: false, UpstreamUnauthorized: true, CredentialInvalid: credentialInvalid,
			Error: strPtr(message), Windows: []QuotaWindow{}}, nil
	}
	if status == http.StatusForbidden {
		return &QuotaInfo{Success: false, Error: strPtr("上游拒绝访问（HTTP 403）"), Windows: []QuotaWindow{}}, nil
	}
	// HTTP 408 与 grpc-status 4 同为服务端超时，按瞬时失败传播（上层重试并保留上次成功值）。
	if status == http.StatusRequestTimeout {
		return nil, fmt.Errorf("Transient HTTP failure (HTTP %d)", status)
	}
	// gRPC 错误可能在 HTTP 头里携带（trailers-only 响应），先于响应体检查。
	if headerStatus, headerMessage, has := grpcStatusFromHeaders(response.Header); has && headerStatus != 0 {
		return grpcStatusFailure(headerStatus, headerMessage)
	}
	if status < 200 || status >= 300 {
		text := string(body)
		if len(text) > 500 {
			text = text[:500]
		}
		return &QuotaInfo{Success: false, Error: strPtr(fmt.Sprintf("API 错误 (HTTP %d)：%s", status, text)), Windows: []QuotaWindow{}}, nil
	}
	// 帧内 trailer 携带 grpc-status 时优先判定。
	trailers := ParseGrpcWebTrailers(body)
	if trailerStatus, ok := longOf(trailers["grpc-status"]); ok && trailerStatus != 0 {
		return grpcStatusFailure(trailerStatus, trailers["grpc-message"])
	}
	snapshot, err := Parse(body, s.now().Unix())
	if err != nil {
		return nil, err
	}
	encoded := base64.StdEncoding.EncodeToString(body)
	return &QuotaInfo{Success: true, RawJson: encoded, CheckedAt: s.now(),
		Windows: []QuotaWindow{windowOf(snapshot, s.now())}}, nil
}

func grpcStatusFailure(code int64, message string) (*QuotaInfo, error) {
	if code == 13 || code == 14 {
		return nil, fmt.Errorf("gRPC 瞬时错误 %d: %s", code, message)
	}
	return &QuotaInfo{Success: false, Error: strPtr(fmt.Sprintf("gRPC 错误 %d: %s", code, message)), Windows: []QuotaWindow{}}, nil
}

func grpcStatusFromHeaders(header http.Header) (int64, string, bool) {
	statusValues := header.Values("grpc-status")
	if len(statusValues) == 0 {
		return 0, "", false
	}
	code, ok := longOf(statusValues[0])
	message := PercentDecode(header.Get("grpc-message"))
	return code, message, ok
}

func longOf(text string) (int64, bool) {
	text = strings.TrimSpace(text)
	neg := false
	if strings.HasPrefix(text, "-") {
		neg, text = true, text[1:]
	}
	if text == "" {
		return 0, false
	}
	var value int64
	for _, c := range text {
		if c < '0' || c > '9' {
			return 0, false
		}
		value = value*10 + int64(c-'0')
	}
	if neg {
		value = -value
	}
	return value, true
}

// invalidateCredential 401 条件失效写（只否定实际发送的那份凭据）。
func (s *QuotaService) invalidateCredential(ctx context.Context, account *domain.XaiAccount) bool {
	tx, err := s.Writer.BeginTx(ctx, nil)
	if err != nil {
		s.warn("Invalidate xai credential failed", "error", err)
		return false
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	res, err := tx.ExecContext(ctx, `UPDATE XaiAccounts SET RequiresReauth=1, IsEnabled=0
		WHERE Id=? COLLATE NOCASE AND IsDeleted=0 AND AccessToken IS ? AND RefreshToken IS ? AND LastRefreshAt IS ?`,
		account.Id, textArg(account.AccessToken), textArg(account.RefreshToken), timeArg(account.LastRefreshAt))
	if err != nil {
		s.warn("Invalidate xai credential failed", "error", err)
		return false
	}
	changed, _ := res.RowsAffected()
	if changed == 0 {
		_ = tx.Commit()
		committed = true
		return false
	}
	current, err := loadAccountT(ctx, tx, account.Id)
	if err != nil || current == nil {
		s.warn("Invalidate xai credential failed", "error", err)
		return false
	}
	if current.LinkedSiteId != emptyGUID {
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET IsEnabled=0 WHERE Id=? COLLATE NOCASE`, current.LinkedSiteId); err != nil {
			s.warn("Invalidate xai credential failed", "error", err)
			return false
		}
	}
	if err := tx.Commit(); err != nil {
		s.warn("Invalidate xai credential failed", "error", err)
		return false
	}
	committed = true
	s.invalidate()
	return true
}

// ---- 后台续期 ----

const (
	// RenewalScanInterval 扫描周期。
	RenewalScanInterval = 5 * time.Minute
	renewalRefreshLead  = 30 * time.Minute
	// renewalMinRefreshInterval 最近刷新过的账号跳过。
	renewalMinRefreshInterval = 5 * time.Minute
	renewalInterAccountDelay  = 500 * time.Millisecond
	renewalFailureBackoff     = 30 * time.Minute
)

// RenewalOutcome 单轮结果。
type RenewalOutcome struct {
	Considered int
	Refreshed  int
}

// TokenRefresher 周期扫描临期的 xAI 账号。
type TokenRefresher struct {
	Writer         *sql.DB
	Reader         dbQuerier
	OAuth          *OAuthClient
	NetworkFactory netpolicy.BoundClientFactory
	Cache          CacheInvalidator
	Logger         *slog.Logger
	Now            func() time.Time
	// Delay 错峰（测试可置空）。
	Delay func(d time.Duration)

	mu      sync.Mutex
	retryAt map[string]time.Time
}

func NewTokenRefresher(writer *sql.DB, reader dbQuerier, oauth *OAuthClient, cache CacheInvalidator, logger *slog.Logger) *TokenRefresher {
	return &TokenRefresher{Writer: writer, Reader: reader, OAuth: oauth, Cache: cache, Logger: logger, retryAt: map[string]time.Time{}}
}

func (t *TokenRefresher) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// RefreshDueAccounts 刷新一轮到期账号。尊重 OAuth 总开关。
func (t *TokenRefresher) RefreshDueAccounts(ctx context.Context) (RenewalOutcome, error) {
	var outcome RenewalOutcome
	var featuresEnabled int
	if err := t.Reader.QueryRowContext(ctx, "SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&featuresEnabled); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return outcome, err
	}
	if featuresEnabled != 1 {
		return outcome, nil
	}
	now := t.now()
	rows, err := t.Reader.QueryContext(ctx, `SELECT `+accountColumns+` FROM XaiAccounts
		WHERE IsDeleted=0 AND RequiresReauth=0 AND RefreshToken IS NOT NULL AND RefreshToken<>''
		  AND (TokenExpiresAt IS NULL OR TokenExpiresAt<=?)
		ORDER BY TokenExpiresAt`, domain.FormatDbTime(now.Add(renewalRefreshLead)))
	if err != nil {
		return outcome, err
	}
	due, err := collectAccounts(rows)
	if err != nil {
		return outcome, err
	}
	recentFloor := now.Add(-renewalMinRefreshInterval)
	var selected []*domain.XaiAccount
	for _, account := range due {
		if t.shouldBackoff(strings.ToLower(account.Id), now) {
			continue
		}
		expired := account.TokenExpiresAt == nil || !account.TokenExpiresAt.Time.After(now)
		if !expired && account.LastRefreshAt != nil && account.LastRefreshAt.Time.After(recentFloor) {
			continue
		}
		selected = append(selected, account)
	}
	outcome.Considered = len(selected)
	anyUpdated := false
	for i, account := range selected {
		if ctx.Err() != nil {
			break
		}
		if t.refreshOne(ctx, account) {
			anyUpdated = true
			outcome.Refreshed++
		}
		if i < len(selected)-1 && t.Delay != nil {
			t.Delay(renewalInterAccountDelay)
		}
	}
	if anyUpdated && t.Cache != nil {
		t.Cache.InvalidateRouteTargets()
		t.Cache.InvalidateModelMetadata()
	}
	return outcome, nil
}

func (t *TokenRefresher) shouldBackoff(id string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	retryAt, ok := t.retryAt[id]
	if !ok {
		return false
	}
	if retryAt.After(now) {
		return true
	}
	delete(t.retryAt, id)
	return false
}

func (t *TokenRefresher) warn(msg string, args ...any) {
	if t.Logger != nil {
		t.Logger.Warn(msg, args...)
	}
}

func (t *TokenRefresher) refreshOne(ctx context.Context, account *domain.XaiAccount) bool {
	updated, err := func() (bool, error) {
		release, err := LockCredentials(ctx, account.Id)
		if err != nil {
			return false, err
		}
		defer release()
		current, err := loadAccountT(ctx, t.Reader, account.Id)
		if err != nil {
			return false, err
		}
		if current == nil || current.IsDeleted || current.RequiresReauth || isBlankPtr(current.RefreshToken) ||
			deref(current.AccessToken) != deref(account.AccessToken) {
			return false, nil
		}
		oauth := t.OAuth
		if t.NetworkFactory != nil && strings.TrimSpace(current.Id) != "" {
			rt := t.NetworkFactory.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: current.Id}, "token-refresh")
			oauth = oauth.WithTransport(rt)
		}
		tokens, err := oauth.RefreshToken(ctx, deref(current.RefreshToken))
		if err != nil {
			return false, err
		}
		now := t.now()
		access := tokens.AccessToken
		if access == "" {
			access = deref(current.AccessToken)
		}
		refresh := tokens.RefreshToken
		if refresh == "" {
			refresh = deref(current.RefreshToken)
		}
		if _, err := t.Writer.ExecContext(ctx, `UPDATE XaiAccounts SET AccessToken=?, RefreshToken=?, Scope=?, TokenExpiresAt=?, LastRefreshAt=?, UpdatedAt=? WHERE Id=? COLLATE NOCASE`,
			access, refresh, textArg(tokens.Scope), timeArg(dbTimePtrOrNil(tokens.ExpiresAt)),
			domain.FormatDbTime(now), domain.FormatDbTime(now), current.Id); err != nil {
			return false, err
		}
		if current.LinkedSiteId != "" && access != "" {
			if _, serr := t.Writer.ExecContext(ctx, `UPDATE Sites SET ApiKey=? WHERE Id=? COLLATE NOCASE`, access, current.LinkedSiteId); serr != nil {
				return false, serr
			}
		}
		t.mu.Lock()
		delete(t.retryAt, strings.ToLower(current.Id))
		t.mu.Unlock()
		if t.Logger != nil {
			t.Logger.Info("xAI account token refreshed", "accountId", current.Id)
		}
		return true, nil
	}()
	if err == nil {
		return updated
	}
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return false
	}
	backoff := renewalFailureBackoff
	if errors.Is(err, XaiRefreshTokenInvalid) {
		backoff = 12 * time.Hour
		nowStr := domain.FormatDbTime(t.now())
		_, _ = t.Writer.ExecContext(context.WithoutCancel(ctx),
			`UPDATE XaiAccounts SET RequiresReauth=1, IsEnabled=0, UpdatedAt=? WHERE Id=? COLLATE NOCASE`, nowStr, account.Id)
		if account.LinkedSiteId != "" {
			_, _ = t.Writer.ExecContext(context.WithoutCancel(ctx),
				`UPDATE Sites SET IsEnabled=0 WHERE Id=? COLLATE NOCASE`, account.LinkedSiteId)
		}
		if t.Cache != nil {
			t.Cache.InvalidateRouteTargets()
			t.Cache.InvalidateModelMetadata()
		}
	}
	retryAt := t.now().Add(backoff)
	t.setBackoff(strings.ToLower(account.Id), retryAt)
	t.warn("xAI 账号 Token 刷新失败，已暂停重试至退避时刻", "accountId", account.Id, "error", err, "retryAt", retryAt)
	return false
}

func (t *TokenRefresher) setBackoff(id string, until time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.retryAt[id] = until
}

// ---- 小工具 ----

type libraryItem struct{ id, modelName, displayName string }

func policyError(code, msg string) error { return netpolicy.Err(code, "%s", msg) }

func nullStrPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func textArg(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func timeArg(t *domain.DbTime) any {
	if t == nil {
		return nil
	}
	return domain.FormatDbTime(t.Time)
}

func dbTimePtrOrNil(t *time.Time) *domain.DbTime {
	if t == nil {
		return nil
	}
	d := domain.NewDbTime(*t)
	return &d
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isBlankPtr(p *string) bool { return p == nil || strings.TrimSpace(*p) == "" }
func isBlankStr(s string) bool  { return strings.TrimSpace(s) == "" }
func isEmptyPtr(p *string) bool { return p == nil || *p == "" }
func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
func newGUIDD() string { return clientemulation.NewGuidD() }
