package kimi

// Kimi 账号供给（对齐 .NET KimiAccountProvisioner）：隐藏 Site（SupportsOpenAi=true、ProtocolType=OpenAI、
// ClientEmulation=Kimi、ExtraHeaders 携带每账号设备标识）+ KimiAccount；模型映射存上游规范 ID。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/routegraph"
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// ProviderKey 账号 / 凭据快照 / 策略表里的 provider 键。
const ProviderKey = "kimi"

// emptyGUID Guid.Empty。
const emptyGUID = "00000000-0000-0000-0000-000000000000"

// CacheInvalidator 配置变更后的分域缓存失效。
type CacheInvalidator interface {
	InvalidateRouteTargets()
	InvalidateModelMetadata()
	InvalidateKimiAccounts()
}

// PolicyStore 事务内的账号出口策略持久化（*egress.PolicyStore 结构化满足）。
type PolicyStore interface {
	SetInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, selection netpolicy.AccountNetworkSelection,
		expectedRevision *string, expectedProfileRevision *int64) (netpolicy.AccountNetworkPolicyState, error)
	DeleteInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, expectedRevision *string) error
}

// 错误形态（对齐 .NET）。
var (
	// ErrAccountGone KeyNotFoundException("账号不存在" / "Kimi 账号不存在")。
	ErrAccountGone = errors.New("Kimi 账号不存在")
	// ErrDisplayNameRequired ArgumentException("账号展示名不能为空")。
	ErrDisplayNameRequired = errors.New("账号展示名不能为空")
	// ErrNoRefreshToken InvalidOperationException("Kimi 账号未配置 refresh_token，无法刷新")。
	ErrNoRefreshToken = errors.New("Kimi 账号未配置 refresh_token，无法刷新")
)

// ProvisionInput 账号创建 / 更新输入。
type ProvisionInput struct {
	DisplayName    string
	Email          *string
	UserID         *string
	DeviceID       *string
	AccessToken    string
	RefreshToken   *string
	TokenType      *string
	Scope          *string
	TokenExpiresAt *time.Time
}

// Provisioner Kimi 账号供给。
type Provisioner struct {
	Writer   *sql.DB
	Reader   *sql.DB
	Cache    CacheInvalidator
	Policies PolicyStore
	Logger   *slog.Logger
	Now      func() time.Time
	// HostName / DeviceModel / OsVersion 设备指纹（测试可注入；生产取本机）。
	HostName, DeviceModel, OsVersion string
}

func NewProvisioner(writer, reader *sql.DB, cache CacheInvalidator, policies PolicyStore, logger *slog.Logger) *Provisioner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provisioner{Writer: writer, Reader: reader, Cache: cache, Policies: policies, Logger: logger,
		HostName: hostName(), DeviceModel: provisionerDeviceModel(""), OsVersion: osVersion()}
}

func (p *Provisioner) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Provisioner) invalidate(routeTargets, modelMetadata, kimiAccounts bool) {
	if p.Cache == nil {
		return
	}
	if routeTargets {
		p.Cache.InvalidateRouteTargets()
	}
	if modelMetadata {
		p.Cache.InvalidateModelMetadata()
	}
	if kimiAccounts {
		p.Cache.InvalidateKimiAccounts()
	}
}

// provisionGate 供给全局门（对齐静态 SemaphoreSlim ProvisionGate）。
var provisionGate = make(chan struct{}, 1)

func acquireProvisionGate(ctx context.Context) (func(), error) {
	select {
	case provisionGate <- struct{}{}:
		return func() { <-provisionGate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// LockCredentials Kimi 账号的凭证锁（与实时刷新、后台续期共用）。
func LockCredentials(ctx context.Context, accountID string) (func(), error) {
	return oauthcore.LockCredentials(ctx, ProviderKey, accountID)
}

// ProvisionFromTokens 创建或更新 Kimi 账号（含隐藏 Site）。
func (p *Provisioner) ProvisionFromTokens(ctx context.Context, input ProvisionInput, operation *netpolicy.NetworkOperationContext,
	updateNetworkPolicy bool) (*domain.KimiAccount, error) {
	release, err := acquireProvisionGate(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return p.provisionCore(ctx, input, operation, updateNetworkPolicy)
}

func (p *Provisioner) provisionCore(ctx context.Context, input ProvisionInput, operation *netpolicy.NetworkOperationContext,
	updateNetworkPolicy bool) (*domain.KimiAccount, error) {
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
	// Lock publication before identity resolution; policy and credentials become visible together.
	if _, err := tx.ExecContext(ctx, `UPDATE KimiAccounts SET UpdatedAt=UpdatedAt WHERE 1=0`); err != nil {
		return nil, err
	}
	knownID := ""
	if operation != nil && operation.Account != nil && operation.Account.ProviderKey == ProviderKey {
		knownID = operation.Account.AccountID
	}
	var existing *domain.KimiAccount
	if knownID != "" {
		if existing, err = loadAccountT(ctx, tx, knownID); err != nil {
			return nil, err
		}
		if existing == nil {
			return nil, ErrAccountGone
		}
	} else if existing, err = p.findExistingT(ctx, tx, input.Email, input.UserID, input.DeviceID); err != nil {
		return nil, err
	}
	now := p.now()
	deviceID := normalizeDeviceID(input.DeviceID)
	if deviceID == nil {
		deviceID = strPtr(strings.ReplaceAll(clientemulation.NewGuidD(), "-", ""))
	}
	// 静态指纹（KimiCLI UA + x-msh-platform/version + x-stainless-*）由内置客户端仿真预设 Kimi 提供，
	// 这里只写每账号稳定的设备标识与部署机信息（自定义头优先级高于预设）。
	extraHeaders, err := deviceHeadersJSON(deviceID, p.HostName, p.DeviceModel, p.OsVersion)
	if err != nil {
		return nil, err
	}
	var account *domain.KimiAccount
	var site *siteRow
	if existing != nil {
		account = existing
		if site, err = loadSiteT(ctx, tx, account.LinkedSiteId); err != nil {
			return nil, err
		}
		if site == nil {
			return nil, fmt.Errorf("Linked site %s not found for Kimi account %s", account.LinkedSiteId, account.Id)
		}
		account.AccessToken = strPtr(input.AccessToken)
		if !isBlankPtr(input.RefreshToken) {
			account.RefreshToken = input.RefreshToken
		}
		if input.TokenType != nil {
			account.TokenType = input.TokenType
		} else {
			account.TokenType = strPtr("bearer")
		}
		account.Scope = input.Scope
		account.TokenExpiresAt = dbTimePtrOrNil(input.TokenExpiresAt)
		account.LastRefreshAt = dbTimePtrOrNil(&now)
		if !isEmptyPtr(input.Email) {
			account.Email = input.Email
		}
		if !isEmptyPtr(input.UserID) {
			account.UserId = input.UserID
		}
		if !isEmptyPtr(input.DeviceID) {
			account.DeviceId = input.DeviceID
		}
		if !isBlankStr(input.DisplayName) {
			account.DisplayName = input.DisplayName
		}
		if account.RequiresReauth {
			account.RequiresReauth = false
			// 无设置行视为总开关未关闭（对齐 settings is { OAuthFeaturesEnabled: false }）。
			var enabled int
			if err := tx.QueryRowContext(ctx, `SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1`).Scan(&enabled); err == nil && enabled == 0 {
				account.DisabledByFeatureToggle = true
			}
			account.IsEnabled = !account.ManuallyDisabled && !account.DisabledByFeatureToggle && !account.IsDeleted
		}
		account.UpdatedAt = domain.NewDbTime(now)
		site.ApiKey = input.AccessToken
		if !isBlankStr(input.DisplayName) {
			site.Name = input.DisplayName
		}
		site.ExtraHeaders = extraHeaders
		site.ClientEmulation = "Kimi"
		site.IsEnabled = account.IsEnabled
		if _, err := tx.ExecContext(ctx, `UPDATE KimiAccounts SET AccessToken=?, RefreshToken=?, TokenType=?, Scope=?, TokenExpiresAt=?, LastRefreshAt=?,
			Email=?, UserId=?, DeviceId=?, DisplayName=?, IsEnabled=?, RequiresReauth=?, DisabledByFeatureToggle=?, ManuallyDisabled=?, IsDeleted=?, UpdatedAt=? WHERE Id=? COLLATE NOCASE`,
			storage.SealArg(textArg(account.AccessToken)), storage.SealArg(textArg(account.RefreshToken)), textArg(account.TokenType), textArg(account.Scope),
			timeArg(account.TokenExpiresAt), timeArg(account.LastRefreshAt), textArg(account.Email), textArg(account.UserId),
			textArg(account.DeviceId), account.DisplayName, boolToInt(account.IsEnabled), boolToInt(account.RequiresReauth),
			boolToInt(account.DisabledByFeatureToggle), boolToInt(account.ManuallyDisabled), boolToInt(account.IsDeleted),
			domain.FormatDbTime(account.UpdatedAt.Time), account.Id); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET ApiKey=?, Name=?, ExtraHeadersJson=?, ClientEmulation=?, IsEnabled=? WHERE Id=? COLLATE NOCASE`,
			storage.SealText(site.ApiKey), site.Name, storage.SealArg(site.ExtraHeaders), site.ClientEmulation, boolToInt(site.IsEnabled), site.Id); err != nil {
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
			site.Name = "Kimi 账号"
		}
		site.BaseUrl = ApiBaseURL
		site.ApiKey = input.AccessToken
		site.IsEnabled = true
		// Kimi 上游仅提供 OpenAI 兼容的 /v1/chat/completions：必须声明 SupportsOpenAi=true，
		// 否则 ProxyProtocolResolver 会推导为 Responses 并请求上游不存在的 /v1/responses。
		if _, err := tx.ExecContext(ctx, `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi,
			SupportsAnthropic, SupportsResponses, IsEnabled, ClientEmulation, ExtraHeadersJson, CreatedAt, ManagedSource)
			VALUES (?, ?, ?, 'standard-root', ?, 'OpenAI', 1, 0, 0, 1, 'Kimi', ?, ?, ?)`,
			site.Id, site.Name, site.BaseUrl, storage.SealText(site.ApiKey), storage.SealArg(extraHeaders), domain.FormatDbTime(now), ManagedSource); err != nil {
			return nil, err
		}
		tokenType := input.TokenType
		if tokenType == nil {
			tokenType = strPtr("bearer")
		}
		account = &domain.KimiAccount{
			Id: newGUIDD(), DisplayName: site.Name, Email: input.Email, UserId: input.UserID, DeviceId: deviceID,
			AccessToken: strPtr(input.AccessToken), RefreshToken: input.RefreshToken, TokenType: tokenType, Scope: input.Scope,
			TokenExpiresAt: dbTimePtrOrNil(input.TokenExpiresAt), LastRefreshAt: dbTimePtrOrNil(&now),
			LinkedSiteId: site.Id, IsEnabled: true,
		}
		account.CreatedAt = domain.NewDbTime(now)
		account.UpdatedAt = domain.NewDbTime(now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO KimiAccounts (Id, DisplayName, Email, UserId, DeviceId, AccessToken, RefreshToken, TokenType, Scope,
			TokenExpiresAt, LastRefreshAt, LinkedSiteId, IsEnabled, RequiresReauth, ManuallyDisabled, DisabledByFeatureToggle, IsDeleted, CreatedAt, UpdatedAt)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 0, 0, 0, 0, ?, ?)`,
			account.Id, account.DisplayName, textArg(account.Email), textArg(account.UserId), textArg(account.DeviceId),
			storage.SealArg(account.AccessToken), storage.SealArg(textArg(account.RefreshToken)), textArg(account.TokenType), textArg(account.Scope),
			timeArg(account.TokenExpiresAt), timeArg(account.LastRefreshAt), site.Id,
			domain.FormatDbTime(now), domain.FormatDbTime(now)); err != nil {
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
	p.invalidate(true, true, true)
	return account, nil
}

// graphCache 把图变更的缓存失效映射到分域钩子。
type graphCache struct{ p *Provisioner }

func (g graphCache) InvalidateDeletedRouteEntry(string) { g.p.invalidate(true, false, false) }
func (g graphCache) InvalidateModelMetadata()           { g.p.invalidate(false, true, false) }
func (g graphCache) InvalidateRouteTargets()            { g.p.invalidate(true, false, false) }

// Toggle 启停账号（同步隐藏 Site 并失效缓存）；账号不存在静默返回（对齐 .NET）。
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
	if _, err := tx.ExecContext(ctx, `UPDATE KimiAccounts SET UpdatedAt=UpdatedAt WHERE 1=0`); err != nil {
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
	if _, err := tx.ExecContext(ctx, `UPDATE KimiAccounts SET IsEnabled=?, ManuallyDisabled=?, UpdatedAt=? WHERE Id=? COLLATE NOCASE`,
		boolToInt(account.IsEnabled), boolToInt(account.ManuallyDisabled), domain.FormatDbTime(now), account.Id); err != nil {
		return err
	}
	if site, err := loadSiteT(ctx, tx, account.LinkedSiteId); err != nil {
		return err
	} else if site != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET IsEnabled=? WHERE Id=? COLLATE NOCASE`, boolToInt(account.IsEnabled), site.Id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	p.invalidate(true, false, true)
	return nil
}

// Update 编辑账号（展示名必填；可选替换 refresh_token 并先经刷新校验）。
func (p *Provisioner) Update(ctx context.Context, accountID, displayName string, refreshToken *string,
	refreshCredential func(ctx context.Context, accountID string, replacement *string) error) (*domain.KimiAccount, error) {
	if isBlankStr(displayName) {
		return nil, ErrDisplayNameRequired
	}
	// Validate/refresh a candidate credential before changing any persisted account or site fields.
	if !isBlankPtr(refreshToken) && refreshCredential != nil {
		if err := refreshCredential(ctx, accountID, refreshToken); err != nil {
			return nil, err
		}
	}
	account, err := loadAccountT(ctx, p.Writer, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, ErrAccountGone
	}
	now := p.now()
	account.DisplayName = strings.TrimSpace(displayName)
	account.UpdatedAt = domain.NewDbTime(now)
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
	if _, err := tx.ExecContext(ctx, `UPDATE KimiAccounts SET DisplayName=?, UpdatedAt=? WHERE Id=? COLLATE NOCASE`,
		account.DisplayName, domain.FormatDbTime(now), account.Id); err != nil {
		return nil, err
	}
	if site, err := loadSiteT(ctx, tx, account.LinkedSiteId); err != nil {
		return nil, err
	} else if site != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET Name=? WHERE Id=? COLLATE NOCASE`, account.DisplayName, site.Id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	p.invalidate(true, false, true)
	return account, nil
}

// Delete 级联删除 Kimi 账号（图变更门内：删账号 + 隐藏 Site）。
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
		if _, err := tx.ExecContext(ctx, `DELETE FROM KimiAccounts WHERE Id=? COLLATE NOCASE`, accountID); err != nil {
			return false, err
		}
		return true, nil
	})
	if err != nil {
		return false, err
	}
	p.invalidate(false, false, true)
	return deleted, nil
}

// ModelSelection 同步模型选择（slug 为对外公开名；映射存上游规范 ID）。
type ModelSelection struct {
	Slug        string
	DisplayName string
	Selected    bool
}

// SyncRemoteModels 按本次上游完整清单同步映射（映射挂公开名条目；旧规范 ID 条目迁移；未选中禁用语义经 Selected）。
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
	// 上游名集合（忽略大小写去重）。
	upstreamNames := map[string]bool{}
	for _, m := range models {
		if n := NormalizeUpstreamModel(m.Slug); !isBlankStr(n) {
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
	var orphanItemIDs []string
	seenUpstreams := map[string]bool{}
	for _, m := range models {
		if isBlankStr(m.Slug) {
			continue
		}
		upstream := NormalizeUpstreamModel(m.Slug)
		if isBlankStr(upstream) || seenUpstreams[strings.ToLower(upstream)] {
			continue
		}
		seenUpstreams[strings.ToLower(upstream)] = true
		publicName := PublicModelNameFromUpstream(upstream)
		item, err := resolvePublicModelItem(ctx, tx, publicName, upstream, m.DisplayName, p.now())
		if err != nil {
			return err
		}
		if mapping, ok := existingByUpstream[strings.ToLower(upstream)]; ok {
			// 旧版本曾把上游规范 ID 直接当模型库名，这里把映射改挂到公开名条目上。
			if !strings.EqualFold(mapping.modelLibraryItemID, item.id) {
				orphanItemIDs = append(orphanItemIDs, mapping.modelLibraryItemID)
				mapping.modelLibraryItemID = item.id
			}
			if mapping.isEnabled != m.Selected {
				mapping.isEnabled = m.Selected
			}
			if _, err := tx.ExecContext(ctx, `UPDATE SiteModelMappings SET ModelLibraryItemId=?, IsEnabled=?, ClientEmulation=CASE WHEN trim(COALESCE(ClientEmulation,''))='' OR LOWER(ClientEmulation)='none' THEN ? ELSE ClientEmulation END WHERE Id=? COLLATE NOCASE`,
				mapping.modelLibraryItemID, boolToInt(mapping.isEnabled), domain.EmulationKimi, mapping.id); err != nil {
				return err
			}
		} else if m.Selected {
			if _, err := tx.ExecContext(ctx, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus,
				MaxConcurrency, IsEnabled, ClientEmulation) VALUES (?, ?, ?, ?, 'imported', 0, 1, ?)`,
				newGUIDD(), linkedSiteID, item.id, upstream, domain.EmulationKimi); err != nil {
				return err
			}
		}
	}
	if err := cleanupOrphanModelItems(ctx, tx, orphanItemIDs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	p.invalidate(true, true, true)
	return nil
}

// resolvePublicModelItem 模型库条目解析：按公开名 → 旧规范 ID 条目改名 → 新建。
func resolvePublicModelItem(ctx context.Context, tx *sql.Tx, publicName, upstreamName, displayName string, now time.Time) (*libraryItem, error) {
	rows, err := tx.QueryContext(ctx, `SELECT Id, ModelName, DisplayName FROM ModelLibraryItems WHERE ModelName=? LIMIT 1`, publicName)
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
	if !strings.EqualFold(upstreamName, publicName) {
		rows, err := tx.QueryContext(ctx, `SELECT Id, ModelName, DisplayName FROM ModelLibraryItems WHERE ModelName=? LIMIT 1`, upstreamName)
		if err != nil {
			return nil, err
		}
		legacy, err := scanOneLibraryItem(rows)
		if err != nil {
			return nil, err
		}
		if legacy != nil {
			legacy.modelName = publicName
			if isBlankStr(legacy.displayName) || strings.EqualFold(legacy.displayName, upstreamName) {
				if isBlankStr(displayName) {
					legacy.displayName = publicName
				} else {
					legacy.displayName = displayName
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ModelLibraryItems SET ModelName=?, DisplayName=? WHERE Id=? COLLATE NOCASE`,
				legacy.modelName, legacy.displayName, legacy.id); err != nil {
				return nil, err
			}
			return legacy, nil
		}
	}
	id := newGUIDD()
	display := displayName
	if isBlankStr(display) {
		display = publicName
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort,
		ClientEmulation, IsEnabled, CreatedAt) VALUES (?, ?, ?, 'chat', '', 'None', 1, ?)`,
		id, publicName, display, domain.FormatDbTime(now)); err != nil {
		return nil, err
	}
	return &libraryItem{id: id, modelName: publicName, displayName: display}, nil
}

// cleanupOrphanModelItems 迁移后不再被任何映射引用的旧条目删除。
func cleanupOrphanModelItems(ctx context.Context, tx *sql.Tx, itemIDs []string) error {
	for _, id := range itemIDs {
		var refs int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM SiteModelMappings WHERE ModelLibraryItemId=? COLLATE NOCASE`, id).Scan(&refs); err != nil {
			return err
		}
		if refs == 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM ModelLibraryItems WHERE Id=? COLLATE NOCASE`, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- 行读取 ----

const accountColumns = `Id, DisplayName, Email, UserId, DeviceId, AccessToken, RefreshToken, TokenType, Scope, TokenExpiresAt,
	LastRefreshAt, LinkedSiteId, IsEnabled, RequiresReauth, ManuallyDisabled, DisabledByFeatureToggle, LastQuotaRawJson,
	LastQuotaCheckedAt, IsDeleted, CreatedAt, UpdatedAt`

const accountColumnsSQL = `SELECT ` + accountColumns + ` FROM KimiAccounts`

type rowScanner interface{ Scan(dest ...any) error }

func scanAccount(rs rowScanner) (*domain.KimiAccount, error) {
	var a domain.KimiAccount
	var email, userID, deviceID, access, refresh, tokenType, scope, expires, last, linked, enabled, reauth, manual, feature,
		raw, checked, deleted, created, updated sql.NullString
	if err := rs.Scan(&a.Id, &a.DisplayName, &email, &userID, &deviceID, &access, &refresh, &tokenType, &scope, &expires, &last,
		&linked, &enabled, &reauth, &manual, &feature, &raw, &checked, &deleted, &created, &updated); err != nil {
		return nil, err
	}
	a.Email, a.UserId, a.DeviceId = nullStrPtr(email), nullStrPtr(userID), nullStrPtr(deviceID)
	a.AccessToken, a.RefreshToken, a.TokenType, a.Scope = nullStrPtr(access), nullStrPtr(refresh), nullStrPtr(tokenType), nullStrPtr(scope)
	a.LinkedSiteId = linked.String
	a.IsEnabled = enabled.String == "1"
	a.RequiresReauth = reauth.String == "1"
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
			return nil, fmt.Errorf("%s绑定到KimiAccount失败: %w", pair.name, err)
		}
	}
	createdDb, err := domain.ParseDbStoredText(created.String)
	if err != nil {
		return nil, fmt.Errorf("CreatedAt绑定到KimiAccount失败: %w", err)
	}
	a.CreatedAt = createdDb
	updatedDb, err := domain.ParseDbStoredText(updated.String)
	if err != nil {
		return nil, fmt.Errorf("UpdatedAt绑定到KimiAccount失败: %w", err)
	}
	a.UpdatedAt = updatedDb
	return &a, nil
}

type dbQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func loadAccountT(ctx context.Context, q dbQuerier, id string) (*domain.KimiAccount, error) {
	account, err := scanAccount(q.QueryRowContext(ctx, accountColumnsSQL+` WHERE Id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return account, err
}

func (p *Provisioner) findExistingT(ctx context.Context, q dbQuerier, email, userID, deviceID *string) (*domain.KimiAccount, error) {
	for _, probe := range []struct {
		field string
		value *string
	}{{"Email", email}, {"UserId", userID}, {"DeviceId", deviceID}} {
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

func scanOneAccount(rows *sql.Rows) (*domain.KimiAccount, error) {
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
	Id              string
	Name            string
	BaseUrl         string
	ApiKey          string
	IsEnabled       bool
	ExtraHeaders    *string
	ClientEmulation string
}

func loadSiteT(ctx context.Context, q dbQuerier, id string) (*siteRow, error) {
	var s siteRow
	var enabled int
	var extra, emulation sql.NullString
	err := q.QueryRowContext(ctx, `SELECT Id, Name, BaseUrl, ApiKey, IsEnabled, ExtraHeadersJson, ClientEmulation FROM Sites WHERE Id=?`, id).
		Scan(&s.Id, &s.Name, &s.BaseUrl, &s.ApiKey, &enabled, &extra, &emulation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.IsEnabled = enabled == 1
	s.ExtraHeaders = nullStrPtr(extra)
	s.ClientEmulation = emulation.String
	return &s, nil
}

type siteMapping struct {
	id, remoteName, modelLibraryItemID, lastStatus string
	isEnabled                                      bool
}

func queryMappingsT(ctx context.Context, q dbQuerier, siteID string) ([]*siteMapping, error) {
	rows, err := q.QueryContext(ctx, `SELECT Id, RemoteModelName, ModelLibraryItemId, LastStatus, IsEnabled FROM SiteModelMappings WHERE SiteId=?`, siteID)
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

func newGUIDD() string { return clientemulation.NewGuidD() }

// normalizeDeviceId 去连字符 + 小写（对齐 NormalizeDeviceId）；空白 → nil。
func normalizeDeviceID(deviceID *string) *string {
	if deviceID == nil {
		return nil
	}
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(*deviceID)), "-", "")
	if normalized == "" {
		return nil
	}
	return &normalized
}

func osVersion() string { return fmt.Sprintf("%d.%d.%d", 10, 0, 0) }

// provisionerDeviceModel 对齐 GetDeviceModel（Build>=22000 → Windows 11）。
func provisionerDeviceModel(_ string) string {
	arch := map[string]string{"amd64": "AMD64", "arm64": "ARM64", "386": "x86"}[runtime.GOARCH]
	if arch == "" {
		arch = strings.ToUpper(runtime.GOARCH[:1]) + runtime.GOARCH[1:]
	}
	switch runtime.GOOS {
	case "windows":
		return "Windows " + arch
	case "darwin":
		return "macOS " + arch
	case "linux":
		return "Linux " + arch
	}
	return runtime.GOOS + " " + arch
}

// deviceHeadersJSON 每账号稳定设备标识（ExtraHeadersJson；占位符不加——设备头为静态值）。
func deviceHeadersJSON(deviceID *string, hostName, deviceModel, osVersion string) (*string, error) {
	payload, err := json.Marshal(map[string]string{
		"X-Msh-Device-Id":    deref(deviceID),
		"X-Msh-Device-Name":  hostName,
		"X-Msh-Device-Model": deviceModel,
		"X-Msh-Os-Version":   osVersion,
	})
	if err != nil {
		return nil, err
	}
	text := string(payload)
	return &text, nil
}
