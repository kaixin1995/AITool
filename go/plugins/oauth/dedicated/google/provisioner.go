package google

// Google 账号供给（对齐 .NET GoogleAccountProvisioner）：把 OAuth token / 导入凭证转换为
// 「隐藏 Site + GoogleAccount + 模型映射」，支持级联删除与编辑。
// 隐藏 Site 以 ProtocolType=Gemini 接入转发链路（Supports* 全 false）；模型目录由用户手动选择导入。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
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
const ProviderKey = "google"

// emptyGUID Guid.Empty。
const emptyGUID = "00000000-0000-0000-0000-000000000000"

// mappingEmulation Google / Antigravity 映射默认客户端仿真预设（Google Antigravity CLI）。
const mappingEmulation = domain.EmulationAntigravity

// ProvisionInput 账号供给输入：OAuth 交换或凭证导入得到的一次账号快照。
type ProvisionInput struct {
	AccountKind      string
	DisplayName      *string
	Email            *string
	ProjectID        *string
	SubscriptionTier *string
	CreditAmount     *int
	AccessToken      string
	RefreshToken     *string
	TokenExpiresAt   time.Time
}

// CredentialVersion 供给开始时的账号凭证快照（用于判定导入期间凭证是否被改动）。
type CredentialVersion struct {
	AccessToken   *string
	RefreshToken  *string
	LastRefreshAt *time.Time
}

// ProvisionOptions ProvisionFromTokensAsync 的命名可选参数。
type ProvisionOptions struct {
	// Operation 登录 / 导入的操作级网络上下文（Account 非空即按该账号原地更新）。
	Operation *netpolicy.NetworkOperationContext
	// UpdateNetworkPolicy 是否把 Operation.Selection 落为账号网络策略。
	UpdateNetworkPolicy bool
	// CredentialsLocked 调用方已持有该账号凭证锁时为 true（不再重复加锁）。
	CredentialsLocked bool
	// CredentialsBeforeExchange 登录开始时的全量凭证快照（账号 Id → 凭证）；导入期间凭证被改动则保留库内凭证。
	CredentialsBeforeExchange map[string]CredentialVersion
	// UpdateDisplayName 是否用入参覆盖账号展示名（仅编辑 refresh_token 路径）。
	UpdateDisplayName bool
	// PersistUnknownRotation 导入未知凭证时，先把刷新结果单独落盘（不可逆的轮换先提交）。
	PersistUnknownRotation bool
	// RotationPersisted 轮换落盘后的回调（可多次调用，对齐 .NET）。
	RotationPersisted func()
	// UnknownImportRefreshToken 非空表示导入的是未知凭证（文件身份不可信，必须自证身份）。
	UnknownImportRefreshToken *string
}

// CacheInvalidator 配置变更后的分域缓存失效。
type CacheInvalidator interface {
	InvalidateRouteTargets()
	InvalidateModelMetadata()
	InvalidateGoogleAccounts()
}

// PolicyStore 事务内的账号出口策略持久化（*egress.PolicyStore 结构化满足）。
type PolicyStore interface {
	SetInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, selection netpolicy.AccountNetworkSelection,
		expectedRevision *string, expectedProfileRevision *int64) (netpolicy.AccountNetworkPolicyState, error)
	DeleteInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, expectedRevision *string) error
}

// 错误形态（对齐 .NET）。
var (
	// ErrAccountGone KeyNotFoundException("Google account no longer exists.")。
	ErrAccountGone = errors.New("Google account no longer exists.")
	// ErrAccountNotFound InvalidOperationException("Google account {id} not found")。
	ErrAccountNotFound = errors.New("Google account not found")
)

type accountNotFoundError struct{ id string }

func (e accountNotFoundError) Error() string      { return "Google account " + e.id + " not found" }
func (accountNotFoundError) Is(target error) bool { return target == ErrAccountNotFound }

// Provisioner Google 账号供给工厂。
type Provisioner struct {
	Writer   *sql.DB
	Reader   *sql.DB
	Cache    CacheInvalidator
	Policies PolicyStore
	Logger   *slog.Logger
	Now      func() time.Time
	// ValidateOperation 导入操作的出口策略校验（可空；对齐 _networkPolicies.ResolveAsync）。
	ValidateOperation OperationValidator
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

func (p *Provisioner) invalidate(routeTargets, modelMetadata, googleAccounts bool) {
	if p.Cache == nil {
		return
	}
	if routeTargets {
		p.Cache.InvalidateRouteTargets()
	}
	if modelMetadata {
		p.Cache.InvalidateModelMetadata()
	}
	if googleAccounts {
		p.Cache.InvalidateGoogleAccounts()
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

// LockCredentials Google 账号的凭证锁（与实时刷新、后台续期、导入共用）。
func LockCredentials(ctx context.Context, accountID string) (func(), error) {
	return oauthcore.LockCredentials(ctx, ProviderKey, accountID)
}

func knownGoogle(operation *netpolicy.NetworkOperationContext) string {
	if operation != nil && operation.Account != nil && operation.Account.ProviderKey == ProviderKey {
		return strings.ToLower(operation.Account.AccountID)
	}
	return ""
}

// ProvisionFromTokens 用 token 创建或更新 Google 账号（含隐藏 Site + 模型映射）。
// 同 (AccountKind, Email) 二次供给视为更新。
func (p *Provisioner) ProvisionFromTokens(ctx context.Context, input ProvisionInput, opts ProvisionOptions) (*domain.GoogleAccount, error) {
	// Always acquire the account lock before the provisioning gate or a database transaction.
	// The identity can become known only after remote metadata has been retrieved.
	for {
		knownID := knownGoogle(opts.Operation)
		candidate, err := p.lookup(ctx, knownID, input.AccountKind, input.Email, opts.UnknownImportRefreshToken != nil)
		if err != nil {
			return nil, err
		}
		if knownID != "" && candidate == nil {
			return nil, ErrAccountGone
		}
		var release func()
		if candidate != nil && !opts.CredentialsLocked {
			release, err = LockCredentials(ctx, candidate.Id)
			if err != nil {
				return nil, err
			}
		}
		result, retry, err := p.provisionLocked(ctx, input, opts, knownID, candidate)
		if release != nil {
			release()
		}
		if retry {
			continue
		}
		return result, err
	}
}

func (p *Provisioner) provisionLocked(ctx context.Context, input ProvisionInput, opts ProvisionOptions, knownID string, candidate *domain.GoogleAccount) (*domain.GoogleAccount, bool, error) {
	release, err := acquireProvisionGate(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()

	current, err := p.lookup(ctx, knownID, input.AccountKind, input.Email, opts.UnknownImportRefreshToken != nil)
	if err != nil {
		return nil, false, err
	}
	if knownID != "" && current == nil {
		return nil, false, ErrAccountGone
	}
	candidateID, currentID := "", ""
	if candidate != nil {
		candidateID = strings.ToLower(candidate.Id)
	}
	if current != nil {
		currentID = strings.ToLower(current.Id)
	}
	if candidateID != currentID {
		return nil, true, nil
	}

	if opts.UnknownImportRefreshToken != nil {
		// A verified email is not sufficient authority to replace another credential.
		// Also reject tokens claimed by an account while the refresh was in flight.
		accounts, err := p.listAccounts(ctx, p.Reader)
		if err != nil {
			return nil, false, err
		}
		conflict := current != nil
		for _, a := range accounts {
			if csEquals(a.RefreshToken, opts.UnknownImportRefreshToken) ||
				(!isBlankPtr(input.RefreshToken) && csEquals(a.RefreshToken, input.RefreshToken)) {
				conflict = true
			}
		}
		if conflict {
			return nil, false, policyError("account_identity_required", "Google account identity or credential conflicts with an existing account.")
		}
	}

	preserveCredentials := false
	if current != nil && opts.CredentialsBeforeExchange != nil {
		before, ok := opts.CredentialsBeforeExchange[strings.ToLower(current.Id)]
		if !ok || !csEquals(before.AccessToken, current.AccessToken) || !csEquals(before.RefreshToken, current.RefreshToken) ||
			!sameInstant(before.LastRefreshAt, dbTimePtr(current.LastRefreshAt)) {
			preserveCredentials = true
		}
	}
	if opts.PersistUnknownRotation && current != nil {
		if preserveCredentials {
			return nil, false, policyError("credential_version_conflict", "账号凭证在导入期间已更改，不能覆盖。")
		}
		if _, err := p.persistRotationValues(ctx, current.Id, input.AccessToken, input.RefreshToken, input.TokenExpiresAt); err != nil {
			return nil, false, err
		}
		if opts.RotationPersisted != nil {
			opts.RotationPersisted()
		}
	}
	var existingID string
	if current != nil {
		existingID = current.Id
	}
	result, err := p.provisionCore(ctx, input, opts.Operation, opts.UpdateNetworkPolicy, existingID, preserveCredentials, opts.UpdateDisplayName)
	if err != nil {
		return nil, false, err
	}
	if opts.PersistUnknownRotation && opts.RotationPersisted != nil {
		opts.RotationPersisted()
	}
	return result, false, nil
}

// lookup 供给对象查找：已知账号 Id 直接取；否则按 (AccountKind, Email) 匹配。
func (p *Provisioner) lookup(ctx context.Context, knownID, accountKind string, email *string, strictIdentity bool) (*domain.GoogleAccount, error) {
	if knownID != "" {
		return loadAccount(ctx, p.Reader, knownID)
	}
	return p.findExisting(ctx, accountKind, email, strictIdentity)
}

// findExisting 同 (AccountKind, Email) 的既有账号；strictIdentity 时全表扫描并对歧义报错。
func (p *Provisioner) findExisting(ctx context.Context, accountKind string, email *string, strictIdentity bool) (*domain.GoogleAccount, error) {
	normalizedKind := NormalizeKind(accountKind)
	if !isEmptyPtr(email) {
		if strictIdentity {
			accounts, err := p.listAccounts(ctx, p.Reader)
			if err != nil {
				return nil, err
			}
			var matches []*domain.GoogleAccount
			for _, a := range accounts {
				if a.Email != nil && strings.EqualFold(strings.TrimSpace(*a.Email), strings.TrimSpace(*email)) &&
					strings.EqualFold(a.AccountKind, normalizedKind) {
					matches = append(matches, a)
				}
			}
			if len(matches) > 1 {
				return nil, policyError("account_identity_required", "Google account identity is ambiguous.")
			}
			if len(matches) == 1 {
				return matches[0], nil
			}
			return nil, nil
		}
		rows, err := p.Reader.QueryContext(ctx, accountColumnsSQL+` WHERE Email=? AND AccountKind=? LIMIT 1`, *email, normalizedKind)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		if !rows.Next() {
			return nil, rows.Err()
		}
		return scanAccount(rows)
	}
	return nil, nil
}

// PersistImportedRotation 导入路径：刷新成功可能消耗旧 refresh_token，先把不可逆结果单独落盘。
// 调用方须持有该账号的凭证锁。
func (p *Provisioner) PersistImportedRotation(ctx context.Context, accountID string, tokens *TokenSet) (*domain.GoogleAccount, error) {
	return p.persistRotationValues(ctx, accountID, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt(p.now()))
}

// PersistRotation 刷新后的凭证落盘（调用方须持有凭证锁）。
func PersistRotation(ctx context.Context, writer *sql.DB, cache CacheInvalidator, accountID string, tokens *TokenSet, now time.Time) (*domain.GoogleAccount, error) {
	p := &Provisioner{Writer: writer, Cache: cache, Now: func() time.Time { return now }}
	return p.persistRotationValues(ctx, accountID, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt(now))
}

// persistRotationValues 账号凭证四列先行提交；站点同步失败不得回滚。
func (p *Provisioner) persistRotationValues(ctx context.Context, accountID string, accessToken string, refreshToken *string, expiresAt time.Time) (*domain.GoogleAccount, error) {
	// 独立 30s 超时：刷新已发出即轮换旧 token，调用方取消不得丢新凭证。
	safety, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	account, err := loadAccount(ctx, p.Writer, accountID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, ErrAccountGone
	}
	if isBlank(accessToken) {
		return nil, errors.New("Google refresh response is missing access_token.")
	}
	account.AccessToken = strPtr(accessToken)
	if !isBlankPtr(refreshToken) {
		account.RefreshToken = refreshToken
	}
	expires := domain.NewDbTime(expiresAt)
	account.TokenExpiresAt = &expires
	last := domain.NewDbTime(p.now())
	account.LastRefreshAt = &last
	// The irreversible rotated credential commits first. Site failure must never roll it back.
	if _, err := p.Writer.ExecContext(safety, `UPDATE GoogleAccounts SET AccessToken=?, RefreshToken=?, TokenExpiresAt=?, LastRefreshAt=? WHERE Id=? COLLATE NOCASE`,
		storage.SealText(accessToken), storage.SealArg(textArg(account.RefreshToken)), domain.FormatDbTime(expiresAt), domain.FormatDbTime(last.Time), accountID); err != nil {
		return nil, err
	}
	p.invalidate(true, false, true)
	site, err := loadSite(ctx, p.Writer, account.LinkedSiteId)
	if err != nil {
		p.invalidate(true, false, false)
		return nil, err
	}
	if site != nil {
		if _, err := p.Writer.ExecContext(safety, `UPDATE Sites SET ApiKey=? WHERE Id=? COLLATE NOCASE`, storage.SealText(accessToken), site.Id); err != nil {
			p.invalidate(true, false, false)
			return nil, err
		}
	}
	p.invalidate(true, false, false)
	return account, nil
}

// ValidateImportOperation 校验导入操作的出口策略（策略服务可用时）。
func (p *Provisioner) ValidateImportOperation(ctx context.Context, operation *netpolicy.NetworkOperationContext) error {
	if p.ValidateOperation != nil && operation != nil {
		return p.ValidateOperation(ctx, *operation)
	}
	return nil
}

// OperationValidator 操作级策略解析（对齐 AccountNetworkPolicyStore.ResolveAsync；宿主用 egress.PolicyStore.Resolve 注入）。
type OperationValidator func(ctx context.Context, operation netpolicy.NetworkOperationContext) error

func (p *Provisioner) provisionCore(ctx context.Context, input ProvisionInput, operation *netpolicy.NetworkOperationContext,
	updateNetworkPolicy bool, existingID string, preserveCredentials, updateDisplayName bool) (*domain.GoogleAccount, error) {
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
	if _, err := tx.ExecContext(ctx, `UPDATE GoogleAccounts SET IsEnabled=IsEnabled WHERE 1=0`); err != nil {
		return nil, err
	}
	now := p.now()
	var account *domain.GoogleAccount
	var site *siteRow
	if existingID != "" {
		existing, err := loadAccount(ctx, tx, existingID)
		if err != nil {
			return nil, err
		}
		if existing == nil {
			return nil, ErrAccountGone
		}
		account = existing
		site, err = loadSite(ctx, tx, account.LinkedSiteId)
		if err != nil {
			return nil, err
		}
		if site == nil {
			return nil, accountNotFoundError{"linked site " + account.LinkedSiteId + " for Google account " + account.Id}
		}
		if !preserveCredentials {
			account.AccessToken = strPtr(input.AccessToken)
			if !isBlankPtr(input.RefreshToken) {
				account.RefreshToken = input.RefreshToken
			}
			expires := domain.NewDbTime(input.TokenExpiresAt)
			account.TokenExpiresAt = &expires
			last := domain.NewDbTime(now)
			account.LastRefreshAt = &last
			if account.RequiresReauth {
				account.RequiresReauth = false
				// 无设置行视为总开关未关闭（对齐 settings is { OAuthFeaturesEnabled: false }）。
				var enabled int
				if err := tx.QueryRowContext(ctx, `SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1`).Scan(&enabled); err == nil && enabled == 0 {
					account.DisabledByFeatureToggle = true
				}
				account.IsEnabled = !account.ManuallyDisabled && !account.DisabledByFeatureToggle && !account.IsQuotaCooling && !account.DisabledByUpstream
				site.IsEnabled = account.IsEnabled
			}
		}
		if !isEmptyPtr(input.Email) {
			account.Email = input.Email
		}
		if !isEmptyPtr(input.ProjectID) {
			account.ProjectId = input.ProjectID
		}
		if !isEmptyPtr(input.SubscriptionTier) {
			account.SubscriptionTier = input.SubscriptionTier
		}
		if input.CreditAmount != nil {
			account.CreditAmount = input.CreditAmount
		}
		if !preserveCredentials {
			site.ApiKey = input.AccessToken
		}
		if !isBlankPtr(input.DisplayName) {
			site.Name = *input.DisplayName
		}
		if updateDisplayName && !isBlankPtr(input.DisplayName) {
			account.DisplayName = *input.DisplayName
		}
		if _, err := tx.ExecContext(ctx, `UPDATE GoogleAccounts SET AccessToken=?, RefreshToken=?, TokenExpiresAt=?, LastRefreshAt=?, Email=?, ProjectId=?,
			SubscriptionTier=?, CreditAmount=?, DisplayName=?, RequiresReauth=?, IsEnabled=?, DisabledByFeatureToggle=? WHERE Id=? COLLATE NOCASE`,
			storage.SealArg(textArg(account.AccessToken)), storage.SealArg(textArg(account.RefreshToken)), timeArg(account.TokenExpiresAt), timeArg(account.LastRefreshAt), textArg(account.Email),
			textArg(account.ProjectId), textArg(account.SubscriptionTier), intArg(account.CreditAmount), account.DisplayName,
			boolToInt(account.RequiresReauth), boolToInt(account.IsEnabled), boolToInt(account.DisabledByFeatureToggle), account.Id); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET ApiKey=?, Name=?, IsEnabled=? WHERE Id=? COLLATE NOCASE`,
			storage.SealText(site.ApiKey), site.Name, boolToInt(site.IsEnabled), site.Id); err != nil {
			return nil, err
		}
	} else {
		site = &siteRow{Id: newGUIDD()}
		switch {
		case !isBlankPtr(input.DisplayName):
			site.Name = *input.DisplayName
		case input.Email != nil:
			site.Name = *input.Email
		default:
			site.Name = NormalizeKind(input.AccountKind) + " 账号"
		}
		site.BaseUrl = BaseURL()
		site.ApiKey = input.AccessToken
		site.IsEnabled = true
		// Gemini 原生上游：协议由 ProtocolType=Gemini 标识（三个 Supports* 全 false），默认绑定 Antigravity CLI 仿真预设。
		if _, err := tx.ExecContext(ctx, `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi,
			SupportsAnthropic, SupportsResponses, IsEnabled, ClientEmulation, CreatedAt, ManagedSource)
			VALUES (?, ?, ?, 'standard-root', ?, 'Gemini', 0, 0, 0, 1, ?, ?, ?)`,
			site.Id, site.Name, site.BaseUrl, storage.SealText(site.ApiKey), mappingEmulation, domain.FormatDbTime(now), ManagedSource); err != nil {
			return nil, err
		}
		dpJSON, _ := MarshalDeviceProfileJSON(GenerateDeviceProfile())
		account = &domain.GoogleAccount{
			Id: newGUIDD(), DisplayName: site.Name, Email: input.Email, AccountKind: NormalizeKind(input.AccountKind),
			ProjectId: input.ProjectID, SubscriptionTier: input.SubscriptionTier, CreditAmount: input.CreditAmount,
			AccessToken: strPtr(input.AccessToken), RefreshToken: input.RefreshToken, LinkedSiteId: site.Id, IsEnabled: true,
			DeviceProfileJson: strPtr(dpJSON),
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO GoogleAccounts (Id, DisplayName, Email, AccountKind, ProjectId, SubscriptionTier, CreditAmount,
			AccessToken, RefreshToken, TokenExpiresAt, LastRefreshAt, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle,
			ManuallyDisabled, DisabledByUpstream, IsQuotaCooling, DeviceProfileJson, CreatedAt)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 0, 0, 0, 0, 0, ?, ?)`,
			account.Id, account.DisplayName, textArg(account.Email), account.AccountKind, textArg(account.ProjectId), textArg(account.SubscriptionTier),
			intArg(account.CreditAmount), storage.SealArg(account.AccessToken), storage.SealArg(textArg(account.RefreshToken)), domain.FormatDbTime(input.TokenExpiresAt),
			domain.FormatDbTime(now), site.Id, dpJSON, domain.FormatDbTime(now)); err != nil {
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
	p.Logger.Info("Google account provisioned", "accountId", account.Id, "kind", account.AccountKind, "siteId", site.Id)
	return account, nil
}

// graphCache 把图变更的缓存失效映射到分域钩子。
type graphCache struct{ p *Provisioner }

func (g graphCache) InvalidateDeletedRouteEntry(string) { g.p.invalidate(true, false, false) }
func (g graphCache) InvalidateModelMetadata()           { g.p.invalidate(false, true, false) }
func (g graphCache) InvalidateRouteTargets()            { g.p.invalidate(true, false, false) }

// Deprovision 级联删除 Google 账号：删 GoogleAccount + 隐藏 Site（含映射/路由/空壳入口）。
func (p *Provisioner) Deprovision(ctx context.Context, accountID string) error {
	releaseLock, err := LockCredentials(ctx, accountID)
	if err != nil {
		return err
	}
	defer releaseLock()
	_, err = routegraph.ExecuteGraphMutation(ctx, routegraph.NewDeleter(p.Writer, graphCache{p}), func(tx *sql.Tx) (bool, error) {
		account, err := loadAccount(ctx, tx, accountID)
		if err != nil {
			return false, err
		}
		if account == nil {
			return false, errors.New("Google account not found")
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
		if _, err := tx.ExecContext(ctx, `DELETE FROM GoogleQuotaPeriods WHERE AccountId=? COLLATE NOCASE`, accountID); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM GoogleAccounts WHERE Id=? COLLATE NOCASE`, accountID); err != nil {
			return false, err
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	p.invalidate(false, false, true)
	return nil
}

// Update 编辑 Google 账号（当前仅支持 DisplayName），同步隐藏 Site 名称。
func (p *Provisioner) Update(ctx context.Context, accountID string, displayName *string) error {
	account, err := loadAccount(ctx, p.Writer, accountID)
	if err != nil {
		return err
	}
	if account == nil {
		return accountNotFoundError{accountID}
	}
	if !isBlankPtr(displayName) {
		account.DisplayName = *displayName
		site, err := loadSite(ctx, p.Writer, account.LinkedSiteId)
		if err != nil {
			return err
		}
		if site != nil {
			if _, err := p.Writer.ExecContext(ctx, `UPDATE Sites SET Name=? WHERE Id=? COLLATE NOCASE`, *displayName, site.Id); err != nil {
				return err
			}
		}
	}
	if _, err := p.Writer.ExecContext(ctx, `UPDATE GoogleAccounts SET DisplayName=? WHERE Id=? COLLATE NOCASE`, account.DisplayName, account.Id); err != nil {
		return err
	}
	p.invalidate(true, false, true)
	return nil
}

// ModelSelection 同步模型选择（Slug / 展示名 / 是否启用）。
type ModelSelection struct {
	Slug        string
	DisplayName string
	Selected    bool
}

// UpsertRemoteModels 为指定隐藏 Site 追加模型映射（动态拉取结果复用）。已存在的 RemoteModelName 跳过。
func (p *Provisioner) UpsertRemoteModels(ctx context.Context, linkedSiteID string, models []RemoteModel) error {
	if err := p.upsertModelMappings(ctx, linkedSiteID, models); err != nil {
		return err
	}
	p.invalidate(true, true, true)
	return nil
}

// SyncRemoteModels 按本次上游完整模型清单同步账号映射：未选中的既有映射禁用，未选中的新模型不建映射。
func (p *Provisioner) SyncRemoteModels(ctx context.Context, linkedSiteID string, models []ModelSelection) error {
	if err := p.syncModelMappings(ctx, linkedSiteID, models); err != nil {
		return err
	}
	p.invalidate(true, true, true)
	return nil
}

// upsertModelMappings 批量 upsert 模型库 + 映射（与 CodexAccountProvisioner 相同的两步策略）。
func (p *Provisioner) upsertModelMappings(ctx context.Context, siteID string, models []RemoteModel) error {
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
	remoteNames := distinctNames(models)
	items, err := queryLibraryItems(ctx, tx, remoteNames, false)
	if err != nil {
		return err
	}
	mappingNames, err := queryMappingNames(ctx, tx, siteID, remoteNames)
	if err != nil {
		return err
	}
	created := map[string]bool{}
	for _, m := range models {
		if item, ok := items[m.Slug]; ok {
			// 已有条目：展示名为空或等于 slug（忽略大小写）且与新展示名不同 → 更新展示名。
			if !isBlank(m.DisplayName) && (isBlank(item.displayName) || strings.EqualFold(item.displayName, m.Slug)) && item.displayName != m.DisplayName {
				if _, err := tx.ExecContext(ctx, `UPDATE ModelLibraryItems SET DisplayName=? WHERE Id=? COLLATE NOCASE`, m.DisplayName, item.id); err != nil {
					return err
				}
				item.displayName = m.DisplayName
			}
			continue
		}
		if created[m.Slug] {
			continue
		}
		display := m.Slug
		if !isBlank(m.DisplayName) {
			display = m.DisplayName
		}
		id := newGUIDD()
		if _, err := tx.ExecContext(ctx, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort,
			ClientEmulation, IsEnabled, CreatedAt) VALUES (?, ?, ?, 'chat', '', 'None', 1, ?)`,
			id, m.Slug, display, domain.FormatDbTime(p.now())); err != nil {
			return err
		}
		created[m.Slug] = true
		items[m.Slug] = &libraryItem{id: id, modelName: m.Slug, displayName: display}
	}
	for _, m := range models {
		if mappingNames[m.Slug] {
			continue
		}
		item, ok := items[m.Slug]
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus,
			MaxConcurrency, IsEnabled, ClientEmulation) VALUES (?, ?, ?, ?, 'imported', 0, 1, ?)`,
			newGUIDD(), siteID, item.id, m.Slug, mappingEmulation); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// syncModelMappings 按完整清单同步：既有映射按选择启停，选中的新模型建映射。
func (p *Provisioner) syncModelMappings(ctx context.Context, siteID string, models []ModelSelection) error {
	models = normalizeSelections(models)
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
	remoteNames := make([]string, 0, len(models))
	selectionByRemote := map[string]ModelSelection{}
	for _, m := range models {
		remoteNames = append(remoteNames, m.Slug)
		selectionByRemote[strings.ToLower(m.Slug)] = m
	}
	items, err := queryLibraryItems(ctx, tx, remoteNames, true)
	if err != nil {
		return err
	}
	mappings, err := queryMappings(ctx, tx, siteID)
	if err != nil {
		return err
	}
	existingByRemote := map[string]*siteMapping{}
	for _, mapping := range mappings {
		existingByRemote[strings.ToLower(mapping.remoteName)] = mapping
	}
	for _, mapping := range mappings {
		if selection, ok := selectionByRemote[strings.ToLower(mapping.remoteName)]; ok {
			mapping.isEnabled = selection.Selected
			mapping.lastStatus = ternary(selection.Selected, "imported", "disabled")
		} else {
			mapping.isEnabled = false
			mapping.lastStatus = "disabled"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE SiteModelMappings SET IsEnabled=?, LastStatus=? WHERE Id=? COLLATE NOCASE`,
			boolToInt(mapping.isEnabled), mapping.lastStatus, mapping.id); err != nil {
			return err
		}
	}
	for _, m := range models {
		if !m.Selected {
			continue
		}
		if item, ok := items[strings.ToLower(m.Slug)]; ok && !isBlank(m.DisplayName) &&
			(isBlank(item.displayName) || strings.EqualFold(item.displayName, m.Slug)) && item.displayName != m.DisplayName {
			if _, err := tx.ExecContext(ctx, `UPDATE ModelLibraryItems SET DisplayName=? WHERE Id=? COLLATE NOCASE`, m.DisplayName, item.id); err != nil {
				return err
			}
			item.displayName = m.DisplayName
		}
		if _, exists := existingByRemote[strings.ToLower(m.Slug)]; exists {
			continue
		}
		item, ok := items[strings.ToLower(m.Slug)]
		if !ok {
			display := m.Slug
			if !isBlank(m.DisplayName) {
				display = m.DisplayName
			}
			item = &libraryItem{id: newGUIDD(), modelName: m.Slug, displayName: display}
			if _, err := tx.ExecContext(ctx, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort,
				ClientEmulation, IsEnabled, CreatedAt) VALUES (?, ?, ?, 'chat', '', 'None', 1, ?)`,
				item.id, m.Slug, display, domain.FormatDbTime(p.now())); err != nil {
				return err
			}
			items[strings.ToLower(m.Slug)] = item
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus,
			MaxConcurrency, IsEnabled, ClientEmulation) VALUES (?, ?, ?, ?, 'imported', 0, 1, ?)`,
			newGUIDD(), siteID, item.id, m.Slug, mappingEmulation); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// normalizeSelections 对齐 NormalizeSelections + SyncModelMappingsCoreAsync 的归并：
// 空 slug 丢弃、去空白、按 slug 忽略大小写分组取最后一条。
func normalizeSelections(models []ModelSelection) []ModelSelection {
	var out []ModelSelection
	index := map[string]int{}
	for _, m := range models {
		if strings.TrimSpace(m.Slug) == "" {
			continue
		}
		slug := strings.TrimSpace(m.Slug)
		display := strings.TrimSpace(m.DisplayName)
		if display == "" {
			display = slug
		}
		normalized := ModelSelection{Slug: slug, DisplayName: display, Selected: m.Selected}
		if i, ok := index[strings.ToLower(slug)]; ok {
			out[i] = normalized
			continue
		}
		index[strings.ToLower(slug)] = len(out)
		out = append(out, normalized)
	}
	return out
}

func distinctNames(models []RemoteModel) []string {
	var names []string
	seen := map[string]bool{}
	for _, m := range models {
		if !seen[m.Slug] {
			seen[m.Slug] = true
			names = append(names, m.Slug)
		}
	}
	return names
}

func ternary(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// ---- 行读取 ----

const accountColumns = `Id, DisplayName, Email, AccountKind, ProjectId, SubscriptionTier, CreditAmount, AccessToken, RefreshToken,
	TokenExpiresAt, LastRefreshAt, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, DisabledByUpstream,
	IsQuotaCooling, QuotaCoolingUntil, LastQuotaRawJson, LastQuotaCheckedAt, DeviceProfileJson, CreatedAt`

const accountColumnsSQL = `SELECT ` + accountColumns + ` FROM GoogleAccounts`

type rowScanner interface{ Scan(dest ...any) error }

func scanAccount(rs rowScanner) (*domain.GoogleAccount, error) {
	var a domain.GoogleAccount
	var email, kind, project, tier, credit, access, refresh, expires, last, linked, enabled, reauth, feature, manual, upstream,
		cooling, coolingUntil, raw, checked, deviceProfile, created sql.NullString
	dest := []any{&a.Id, &a.DisplayName, &email, &kind, &project, &tier, &credit, &access, &refresh, &expires, &last, &linked, &enabled, &reauth,
		&feature, &manual, &upstream, &cooling, &coolingUntil, &raw, &checked, &deviceProfile, &created}
	if err := rs.Scan(dest...); err != nil {
		return nil, err
	}
	a.Email = nullStrPtr(email)
	a.AccountKind = kind.String
	a.ProjectId = nullStrPtr(project)
	a.SubscriptionTier = nullStrPtr(tier)
	a.CreditAmount = nullIntPtr(credit)
	a.AccessToken = nullStrPtr(access)
	a.RefreshToken = nullStrPtr(refresh)
	a.LinkedSiteId = linked.String
	a.IsEnabled = enabled.String == "1"
	a.RequiresReauth = reauth.String == "1"
	a.DisabledByFeatureToggle = feature.String == "1"
	a.ManuallyDisabled = manual.String == "1"
	a.DisabledByUpstream = upstream.String == "1"
	a.IsQuotaCooling = cooling.String == "1"
	a.LastQuotaRawJson = nullStrPtr(raw)
	a.DeviceProfileJson = nullStrPtr(deviceProfile)
	// 可空时间列：脏值（历史数据 / 手工编辑）按列名报绑定错误（对齐 .NET「XX绑定到GoogleAccount失败」）。
	for _, pair := range []struct {
		name string
		src  sql.NullString
		dst  **domain.DbTime
	}{
		{"TokenExpiresAt", expires, &a.TokenExpiresAt}, {"LastRefreshAt", last, &a.LastRefreshAt},
		{"QuotaCoolingUntil", coolingUntil, &a.QuotaCoolingUntil}, {"LastQuotaCheckedAt", checked, &a.LastQuotaCheckedAt},
	} {
		var src any
		if pair.src.Valid {
			src = pair.src.String
		}
		if err := domain.ScanNullableDbTime(pair.dst, src); err != nil {
			return nil, fmt.Errorf("%s绑定到GoogleAccount失败: %w", pair.name, err)
		}
	}
	createdDb, err := domain.ParseDbStoredText(created.String)
	if err != nil {
		return nil, fmt.Errorf("CreatedAt绑定到GoogleAccount失败: %w", err)
	}
	a.CreatedAt = createdDb
	return &a, nil
}

func loadAccount(ctx context.Context, q dbQuerier, id string) (*domain.GoogleAccount, error) {
	row := q.QueryRowContext(ctx, accountColumnsSQL+` WHERE Id=?`, id)
	account, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return account, err
}

func (p *Provisioner) listAccounts(ctx context.Context, q dbQuerier) ([]*domain.GoogleAccount, error) {
	rows, err := q.QueryContext(ctx, accountColumnsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*domain.GoogleAccount
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// accountsByLinkedSite 按 LinkedSiteId 查账号。
func accountsByLinkedSite(ctx context.Context, q dbQuerier, linkedSiteID string) ([]*domain.GoogleAccount, error) {
	rows, err := q.QueryContext(ctx, accountColumnsSQL+` WHERE LinkedSiteId=?`, linkedSiteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*domain.GoogleAccount
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// accountsByRefreshToken RefreshToken 精确匹配（SQL 等值，区分大小写）。
func accountsByRefreshToken(ctx context.Context, q dbQuerier, refreshToken string) ([]*domain.GoogleAccount, error) {
	rows, err := q.QueryContext(ctx, accountColumnsSQL+` WHERE RefreshToken=?`, storage.SealText(refreshToken))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*domain.GoogleAccount
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const siteColumns = `Id, Name, BaseUrl, ApiKey, IsEnabled`

type siteRow struct {
	Id        string
	Name      string
	BaseUrl   string
	ApiKey    string
	IsEnabled bool
}

func loadSite(ctx context.Context, q dbQuerier, id string) (*siteRow, error) {
	var s siteRow
	var enabled int
	err := q.QueryRowContext(ctx, `SELECT `+siteColumns+` FROM Sites WHERE Id=?`, id).Scan(&s.Id, &s.Name, &s.BaseUrl, &s.ApiKey, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.IsEnabled = enabled == 1
	return &s, nil
}

type dbQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type libraryItem struct {
	id, modelName, displayName string
}

// queryLibraryItems 按 ModelName 精确（或忽略大小写）加载模型库条目。
func queryLibraryItems(ctx context.Context, q dbQuerier, names []string, fold bool) (map[string]*libraryItem, error) {
	out := map[string]*libraryItem{}
	if len(names) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(names))
	query := `SELECT Id, ModelName, DisplayName FROM ModelLibraryItems WHERE 1=0`
	for _, n := range names {
		if fold {
			query += ` OR ModelName=? COLLATE NOCASE`
		} else {
			query += ` OR ModelName=?`
		}
		args = append(args, n)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item libraryItem
		if err := rows.Scan(&item.id, &item.modelName, &item.displayName); err != nil {
			return nil, err
		}
		key := item.modelName
		if fold {
			key = strings.ToLower(item.modelName)
		}
		if _, dup := out[key]; !dup {
			out[key] = &item
		}
	}
	return out, rows.Err()
}

type siteMapping struct {
	id, remoteName, modelLibraryItemID, lastStatus string
	isEnabled                                      bool
}

func queryMappingNames(ctx context.Context, q dbQuerier, siteID string, names []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(names) == 0 {
		return out, nil
	}
	args := []any{siteID}
	query := `SELECT RemoteModelName FROM SiteModelMappings WHERE SiteId=? AND (1=0`
	for _, n := range names {
		query += ` OR RemoteModelName=?`
		args = append(args, n)
	}
	query += `)`
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

func queryMappings(ctx context.Context, q dbQuerier, siteID string) ([]*siteMapping, error) {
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

func policyError(code, msg string) error { return netpolicy.Err(code, "%s", msg) }

func nullStrPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func nullIntPtr(v sql.NullString) *int {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v.String))
	if err != nil {
		return nil
	}
	return &n
}

func textArg(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func intArg(p *int) any {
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

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// csEquals 对齐 string.Equals(a, b, Ordinal)：null 与 "" 不同。
func csEquals(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func isEmptyPtr(v *string) bool { return v == nil || *v == "" }

// sameInstant 可空时刻相等（库内文本比较）。
func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return domain.FormatDbTime(*a) == domain.FormatDbTime(*b)
}

// newGUIDD 小写 D 格式 Guid v4。
func newGUIDD() string { return clientemulation.NewGuidD() }

// isBlankPtr 对齐 string.IsNullOrWhiteSpace(string?)。
func isBlankPtr(p *string) bool { return p == nil || strings.TrimSpace(*p) == "" }

// dbTimePtr 可空 DbTime → *time.Time。
func dbTimePtr(t *domain.DbTime) *time.Time {
	if t == nil {
		return nil
	}
	v := t.Time
	return &v
}
