package codex

// Codex 账号供给工厂（对齐 .NET CodexAccountProvisioner）：把 OAuth token / 导入凭证转换为
// 「隐藏 Site + CodexAccount」，并支持级联删除、改名与模型映射追加。
//
// 采用「隐藏 Site 复用」方案：每个 Codex 账号自动创建一个 Responses 协议的隐藏 Site
//（ManagedSource="Codex"），Models / Routes / Chat 经 SiteId 自动联动，无需改动这三处业务代码。
//
// 供给全程全局串行化：OAuth 回调双击/并发导入若并发执行 check-then-insert 会落重复账号，
// 两个刷新循环共用同一个会被轮换的 refresh_token 互相踩踏，最终该 workspace 凭证被上游永久作废。
// 供给仅由人工登录/导入触发（频率极低），全局单锁的代价可忽略，且彻底规避按身份键加锁的键漂移
//（同一身份先无 id、后带 id 登录时 email:/acc: 键不互斥）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/routegraph"
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	codexManagedSource = "Codex"
	codexProvisionURL  = "https://chatgpt.com/backend-api/codex"
)

// provisionGate 供给全局串行门（.NET 静态 SemaphoreSlim(1,1)，所有供给器实例共用）。
var provisionGate = make(chan struct{}, 1)

func acquireProvisionGate(ctx context.Context) (func(), error) {
	select {
	case provisionGate <- struct{}{}:
		return func() { <-provisionGate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// LockCredentials 按账号的凭证锁：与实时刷新、后台续期、冷却重置共用同一把锁，
// 凭证锁同时保护账号与站点凭证写入。
func LockCredentials(ctx context.Context, accountID string) (func(), error) {
	return credentialLocks.Acquire(ctx, "codex:"+strings.ToLower(accountID))
}

// PolicyStore 事务内的账号出口策略持久化（*egress.PolicyStore 结构化满足；
// 对齐 AccountNetworkPolicyStore.SetInTransactionAsync / DeleteInTransactionAsync）。
type PolicyStore interface {
	SetInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, selection netpolicy.AccountNetworkSelection,
		expectedRevision *string, expectedProfileRevision *int64) (netpolicy.AccountNetworkPolicyState, error)
	DeleteInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, expectedRevision *string) error
}

// ProvisionInput Codex 账号供给统一入参（OAuth 完成与凭证导入共用同一流程）。
type ProvisionInput struct {
	// DisplayName 用户自定义名；nil/空白表示未自定义，默认名由供给器按「邮箱 (plan)」生成。
	DisplayName  *string
	AccessToken  string
	RefreshToken string
	IdToken      string
	// AccountId chatgpt_account_id（workspace）。
	AccountId *string
	Email     *string
	// PlanType 订阅计划；nil 时模型目录按 default(pro) 处理。
	PlanType *string
	// TokenExpiresAt 访问令牌到期时刻。
	TokenExpiresAt *time.Time
}

// Provisioner Codex 账号供给器。
type Provisioner struct {
	Writer *sql.DB
	Reader dbQuerier
	// Cache 元数据缓存分域失效钩子（可空）。
	Cache oauthcore.CacheInvalidator
	// Policies 账号出口策略存储（nil = 不支持登录时落网络策略）。
	Policies PolicyStore
	Now      func() time.Time
	Logger   *slog.Logger
	// onCandidateResolved 测试钩子：身份解析之后、取凭证锁之前调用（可空；用于确定性复现「等锁期间凭证轮换」）。
	onCandidateResolved func()
}

// NewProvisioner 创建供给器。
func NewProvisioner(writer *sql.DB, reader *sql.DB, cache oauthcore.CacheInvalidator, policies PolicyStore, logger *slog.Logger) *Provisioner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provisioner{Writer: writer, Reader: reader, Cache: cache, Policies: policies, Now: time.Now, Logger: logger}
}

func (p *Provisioner) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Provisioner) invalidate(routeTargets, modelMetadata, codexAccounts bool) {
	if p.Cache == nil {
		return
	}
	if routeTargets {
		p.Cache.InvalidateRouteTargets()
	}
	if modelMetadata {
		p.Cache.InvalidateModelMetadata()
	}
	if codexAccounts {
		p.Cache.InvalidateCodexAccounts()
	}
}

func (p *Provisioner) logInfo(msg string, args ...any) {
	if p.Logger != nil {
		p.Logger.Info(msg, args...)
	}
}

// ProvisionFromTokens 用 token 创建或更新 Codex 账号（含隐藏 Site）。仅身份明确匹配时原位更新。
//
// operation 为登录过程中冻结的网络操作上下文（nil = 非登录路径）；updateNetworkPolicy=true 时
// 在供给事务内落账号出口策略。带 Codex 账号身份的 operation 直接按账号 Id 定位
// （已确认账号的无邮箱旧行取得新邮箱时的安全原位更新入口）。
func (p *Provisioner) ProvisionFromTokens(ctx context.Context, input ProvisionInput, operation *netpolicy.NetworkOperationContext,
	updateNetworkPolicy bool,
) (*domain.CodexAccount, error) {
	release, err := acquireProvisionGate(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	// 先解析身份再取凭证锁；等锁期间绝不持有数据库事务。
	lookup := p.Reader
	var candidate *domain.CodexAccount
	if known := knownCodex(operation); known != nil {
		candidate, err = loadAccountById(ctx, lookup, known.AccountID)
	} else {
		candidate, err = findExistingAccount(ctx, lookup, input.AccountId, input.Email, &input.IdToken, input.RefreshToken)
	}
	if err != nil {
		return nil, err
	}
	if p.onCandidateResolved != nil {
		p.onCandidateResolved()
	}
	var current *domain.CodexAccount
	if candidate != nil {
		releaseCred, err := LockCredentials(ctx, candidate.Id)
		if err != nil {
			return nil, err
		}
		defer releaseCred()
		if current, err = loadAccountById(ctx, lookup, candidate.Id); err != nil {
			return nil, err
		}
	}
	// 携带旧 refresh token 的导入不得撤销等锁期间已完成的轮换；独立登录得到的凭证仍是权威。
	preserveCredentials := candidate != nil && current != nil &&
		csStringEquals(&input.RefreshToken, candidate.RefreshToken) &&
		(!csStringEquals(candidate.RefreshToken, current.RefreshToken) || !csStringEquals(candidate.AccessToken, current.AccessToken))
	if candidate != nil && current == nil {
		return nil, errors.New("Codex account no longer exists.")
	}
	var candidateID *string
	if candidate != nil {
		id := candidate.Id
		candidateID = &id
	}
	return p.provisionCore(ctx, input, operation, updateNetworkPolicy, preserveCredentials, candidateID)
}

// Reauthorize 仅当新的 workspace 与成员身份匹配时，对指定账号重新授权。
// input.DisplayName 会被置空（显式重新授权不改显示名）。
func (p *Provisioner) Reauthorize(ctx context.Context, accountID string, input *ProvisionInput) (*domain.CodexAccount, error) {
	if accountID == "" || accountID == emptyGUID || strings.TrimSpace(input.AccessToken) == "" || strings.TrimSpace(input.RefreshToken) == "" {
		return nil, rejectedError{"授权凭证不完整，请重新登录。"}
	}
	input.DisplayName = nil
	release, err := acquireProvisionGate(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	releaseCred, err := LockCredentials(ctx, accountID)
	if err != nil {
		return nil, err
	}
	defer releaseCred()
	current, err := loadAccountById(ctx, p.Reader, accountID)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, rejectedError{"原账号已不存在，请刷新列表。"}
	}
	if !reauthorizationIdentityMatches(current, input) {
		return nil, rejectedError{"登录的账号或工作空间与原账号不一致，或缺少可验证的身份信息；请使用原账号及原工作空间重新授权。"}
	}
	operation := &netpolicy.NetworkOperationContext{
		Account:      &netpolicy.AccountIdentity{ProviderKey: "codex", AccountID: accountID},
		IsolationKey: newGUIDN(),
		Selection:    netpolicy.AccountNetworkSelection{Mode: netpolicy.ModeLegacy},
	}
	return p.provisionCore(ctx, *input, operation, false, false, &accountID)
}

// reauthorizationIdentityMatches 对齐 ReauthorizationIdentityMatches。
func reauthorizationIdentityMatches(account *domain.CodexAccount, input *ProvisionInput) bool {
	oldWorkspace := normalizeKey(account.AccountId)
	newWorkspace := normalizeKey(input.AccountId)
	if oldWorkspace == nil || newWorkspace == nil || *oldWorkspace != *newWorkspace {
		return false
	}
	oldUser := normalizeKey(idTokenUserId(account.IdToken))
	newUser := normalizeKey(idTokenUserId(&input.IdToken))
	if oldUser != nil && newUser != nil && *oldUser != *newUser {
		return false
	}
	oldEmail := normalizeEmail(account.Email)
	newEmail := normalizeEmail(input.Email)
	// workspace 由成员共享：双方成员标识都已知且冲突时，仅邮箱相同不接受；缺失证据无法识别成员。
	if oldEmail != nil && newEmail != nil {
		return *oldEmail == *newEmail
	}
	return oldUser != nil && newUser != nil && *oldUser == *newUser
}

// idTokenUserId id_token 中的用户 ID（无法解析 / 无声明 → nil）。
func idTokenUserId(idToken *string) *string {
	if idToken == nil {
		return nil
	}
	claims := ParseJWT(*idToken)
	if claims == nil {
		return nil
	}
	return claims.UserID
}

func knownCodex(operation *netpolicy.NetworkOperationContext) *netpolicy.AccountIdentity {
	if operation != nil && operation.Account != nil && operation.Account.ProviderKey == "codex" {
		return operation.Account
	}
	return nil
}

// provisionCore 对齐 ProvisionFromTokensCoreAsync：独立事务内完成身份解析、令牌/显示名更新、策略落库。
func (p *Provisioner) provisionCore(ctx context.Context, input ProvisionInput, operation *netpolicy.NetworkOperationContext,
	updateNetworkPolicy, preserveCredentials bool, candidateID *string,
) (*domain.CodexAccount, error) {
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
	// 先于身份解析锁定发布：策略与凭证同时对外可见。
	if _, err := tx.ExecContext(ctx, `UPDATE CodexAccounts SET IsEnabled=IsEnabled WHERE 1=0`); err != nil {
		return nil, err
	}

	// —— 去重：按 AccountId（兜底 Email）查现有账号 ——
	var existing *domain.CodexAccount
	if known := knownCodex(operation); known != nil {
		existing, err = loadAccountById(ctx, tx, known.AccountID)
	} else {
		existing, err = findExistingAccount(ctx, tx, input.AccountId, input.Email, &input.IdToken, input.RefreshToken)
	}
	if err != nil {
		return nil, err
	}
	if !csEqualsIgnoreCase(accountIdOf(existing), candidateID) {
		return nil, errors.New("Codex account identity changed while provisioning; retry.")
	}

	var account *domain.CodexAccount
	var site *domain.Site
	now := p.now()
	if existing != nil {
		// 更新 token
		account = existing
		if site, err = loadSiteById(ctx, tx, account.LinkedSiteId); err != nil {
			return nil, err
		}
		if site == nil {
			return nil, fmt.Errorf("Linked site %s not found for Codex account %s", account.LinkedSiteId, account.Id)
		}
		if !preserveCredentials {
			account.AccessToken = strPtr(input.AccessToken)
			account.RefreshToken = strPtr(input.RefreshToken)
			account.IdToken = strPtr(input.IdToken)
			account.TokenExpiresAt = dbTimePtrOrNil(input.TokenExpiresAt)
			account.LastRefreshAt = dbTimePtr(now)
		}
		if account.RequiresReauth {
			account.RequiresReauth = false
			// 无设置行视为总开关关闭（对齐 settings is { OAuthFeaturesEnabled: false }）。
			if !p.featureToggleEnabled(ctx, tx) {
				account.DisabledByFeatureToggle = true
			}
			account.IsEnabled = !account.ManuallyDisabled && !account.DisabledByFeatureToggle && !account.IsQuotaCooling
			site.IsEnabled = account.IsEnabled
		}
		if !isEmptyPtr(input.AccountId) {
			account.AccountId = input.AccountId
		}
		previousEmail := account.Email
		previousPlanType := account.PlanType
		if !isEmptyPtr(input.Email) {
			account.Email = input.Email
		}
		if !isEmptyPtr(input.PlanType) {
			account.PlanType = input.PlanType
		}

		site.ApiKey = textOrEmpty(account.AccessToken)
		if !isBlank(input.DisplayName) {
			// 用户自定义名：站点名与账号显示名同步更新，避免账号列表与调度/熔断面板名称脱节。
			site.Name = *input.DisplayName
			account.DisplayName = *input.DisplayName
			account.IsDisplayNameCustom = true
		} else if isLegacyDefaultDisplayName(site.Name, previousEmail, previousPlanType) {
			if account.IsDisplayNameCustom {
				p.logInfo("Codex account 的历史自定义名保守保留；如需刷新默认名请在账号编辑中手动改名", "accountId", account.Id)
			} else {
				// 使用旧身份识别默认名，以新邮箱和套餐生成升级后的名称。
				upgraded := buildDefaultDisplayName(nil, account.Email, account.PlanType)
				if upgraded != site.Name {
					site.Name = upgraded
					account.DisplayName = upgraded
					account.IsDisplayNameCustom = false
				}
			}
		}
		updateSiteExtraHeaders(site, coalescePtr(account.AccountId, input.AccountId))
		if strings.TrimSpace(site.ClientEmulation) == "" || strings.EqualFold(site.ClientEmulation, domain.EmulationNone) {
			site.ClientEmulation = domain.EmulationCodexCli
		}

		// 只更新供给负责的列；凭证锁同时保护账号与站点凭证写入。
		if _, err := tx.ExecContext(ctx, `UPDATE CodexAccounts SET AccessToken=?, RefreshToken=?, IdToken=?, TokenExpiresAt=?, LastRefreshAt=?,
			RequiresReauth=?, IsEnabled=?, DisabledByFeatureToggle=?, AccountId=?, Email=?, PlanType=?, DisplayName=?, IsDisplayNameCustom=?
			WHERE Id=? COLLATE NOCASE`,
			storage.SealArg(strArg(account.AccessToken)), storage.SealArg(strArg(account.RefreshToken)), storage.SealArg(strArg(account.IdToken)), timeArgPtrDb(account.TokenExpiresAt), timeArgPtrDb(account.LastRefreshAt),
			boolToInt(account.RequiresReauth), boolToInt(account.IsEnabled), boolToInt(account.DisabledByFeatureToggle),
			strArg(account.AccountId), strArg(account.Email), strArg(account.PlanType), account.DisplayName,
			boolToInt(account.IsDisplayNameCustom), account.Id); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET ApiKey=?, Name=?, ExtraHeadersJson=?, ClientEmulation=?, IsEnabled=? WHERE Id=? COLLATE NOCASE`,
			storage.SealText(site.ApiKey), site.Name, storage.SealArg(strArg(site.ExtraHeadersJson)), site.ClientEmulation, boolToInt(site.IsEnabled), site.Id); err != nil {
			return nil, err
		}
	} else {
		// 新建隐藏 Site + CodexAccount
		site = &domain.Site{
			Id: newGUIDD(),
			// 同一邮箱可属于多个 workspace（plus + team），默认名带 plan 后缀区分（对齐 CPA 凭证文件名含 plan）。
			Name:      buildDefaultDisplayName(input.DisplayName, input.Email, input.PlanType),
			BaseUrl:   codexProvisionURL,
			ApiKey:    input.AccessToken,
			IsEnabled: true,
			CreatedAt: domain.NewDbTime(now),
			// Codex 上游使用 Responses 原生接口，显式声明以避免依赖旧配置兼容分支。
			EndpointPathMode:  "versioned-base",
			ProtocolType:      "OpenAI",
			SupportsResponses: true,
			ManagedSource:     strPtr(codexManagedSource),
			ClientEmulation:   domain.EmulationCodexCli,
		}
		updateSiteExtraHeaders(site, input.AccountId)
		if _, err := tx.ExecContext(ctx, `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi,
			SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ManagedSource, ExtraHeadersJson, ClientEmulation)
			VALUES (?,?,?,?,?,?,0,0,1,1,?,?,?,?)`,
			site.Id, site.Name, site.BaseUrl, site.EndpointPathMode, storage.SealText(site.ApiKey), site.ProtocolType,
			timeArgDb(site.CreatedAt), strArg(site.ManagedSource), storage.SealArg(strArg(site.ExtraHeadersJson)), site.ClientEmulation); err != nil {
			return nil, err
		}
		account = &domain.CodexAccount{
			Id:                  newGUIDD(),
			DisplayName:         site.Name,
			IsDisplayNameCustom: !isBlank(input.DisplayName),
			Email:               cloneStringPtr(input.Email),
			AccountId:           cloneStringPtr(input.AccountId),
			PlanType:            cloneStringPtr(input.PlanType),
			AccessToken:         strPtr(input.AccessToken),
			RefreshToken:        strPtr(input.RefreshToken),
			IdToken:             strPtr(input.IdToken),
			TokenExpiresAt:      dbTimePtrOrNil(input.TokenExpiresAt),
			LastRefreshAt:       dbTimePtr(now),
			LinkedSiteId:        site.Id,
			IsEnabled:           true,
			CreatedAt:           domain.NewDbTime(now),
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO CodexAccounts (Id, DisplayName, IsDisplayNameCustom, Email, AccountId, PlanType,
			AccessToken, RefreshToken, IdToken, TokenExpiresAt, LastRefreshAt, LinkedSiteId, IsEnabled, RequiresReauth,
			DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, CreatedAt)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,1,0,0,0,0,?)`,
			account.Id, account.DisplayName, boolToInt(account.IsDisplayNameCustom), strArg(account.Email), strArg(account.AccountId),
			strArg(account.PlanType), storage.SealText(*account.AccessToken), storage.SealText(*account.RefreshToken), storage.SealText(*account.IdToken), timeArgPtrDb(account.TokenExpiresAt),
			timeArgPtrDb(account.LastRefreshAt), account.LinkedSiteId, timeArgDb(account.CreatedAt)); err != nil {
			return nil, err
		}
	}

	if updateNetworkPolicy {
		if p.Policies == nil || operation == nil {
			return nil, netpolicy.Err("network_policy_unavailable", "Network policy persistence is unavailable.")
		}
		if _, err := p.Policies.SetInTx(ctx, tx, netpolicy.AccountIdentity{ProviderKey: "codex", AccountID: account.Id},
			operation.Selection, nil, operation.ExpectedProfileRevision); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true

	// 模型由用户手动选择导入；重新登录也不修改既有映射。

	// —— 失效缓存 ——
	p.invalidate(true, true, true)
	p.logInfo("Codex account provisioned", "accountId", account.Id, "siteId", site.Id)
	return account, nil
}

// Deprovision 级联删除 Codex 账号：删 CodexAccount + 隐藏 Site（含映射/路由/空壳入口）。
// 复用供给全局锁：防供给持读快照期间删除完成、为已删 Site 追加孤儿映射。
func (p *Provisioner) Deprovision(ctx context.Context, accountID string) error {
	release, err := acquireProvisionGate(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = routegraph.ExecuteGraphMutation(ctx, routegraph.NewDeleter(p.Writer, graphCache{p}), func(tx *sql.Tx) (bool, error) {
		account, err := loadAccountById(ctx, tx, accountID)
		if err != nil {
			return false, err
		}
		if account == nil {
			return false, ErrAccountNotFound
		}
		if p.Policies != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE AccountNetworkPolicies SET Revision=Revision WHERE 1=0`); err != nil {
				return false, err
			}
			if err := p.Policies.DeleteInTx(ctx, tx, netpolicy.AccountIdentity{ProviderKey: "codex", AccountID: account.Id}, nil); err != nil {
				return false, err
			}
		}
		if account.LinkedSiteId != emptyGUID {
			if _, err := routegraph.RemoveSitesInTx(ctx, tx, []string{account.LinkedSiteId}); err != nil {
				return false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM CodexQuotaPeriods WHERE AccountId=? COLLATE NOCASE`, account.Id); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM CodexAccounts WHERE Id=? COLLATE NOCASE`, account.Id); err != nil {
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

// graphCache 把图变更的缓存失效映射到分域钩子（入口删除 → 路由目标失效）。
type graphCache struct{ p *Provisioner }

func (g graphCache) InvalidateDeletedRouteEntry(string) { g.p.invalidate(true, false, false) }
func (g graphCache) InvalidateModelMetadata()           { g.p.invalidate(false, true, false) }
func (g graphCache) InvalidateRouteTargets()            { g.p.invalidate(true, false, false) }

// Update 编辑 Codex 账号（当前仅支持 DisplayName），同步隐藏 Site 名称。
// 复用供给全局锁：防用户改名被供给的旧实体快照整行覆盖（丢更新）。
func (p *Provisioner) Update(ctx context.Context, accountID string, displayName *string) error {
	release, err := acquireProvisionGate(ctx)
	if err != nil {
		return err
	}
	defer release()
	account, err := loadAccountById(ctx, p.Writer, accountID)
	if err != nil {
		return err
	}
	if account == nil {
		return accountNotFoundError{accountID}
	}
	if !isBlank(displayName) {
		account.DisplayName = *displayName
		// 用户改名即视为自定义名：此后供给的默认名升级逻辑不再触碰该名。
		account.IsDisplayNameCustom = true
		site, err := loadSiteById(ctx, p.Writer, account.LinkedSiteId)
		if err != nil {
			return err
		}
		if site != nil {
			site.Name = *displayName
			// 列限定写回（同供给）：防把后台刷新刚写入的 token 整行回滚。
			if _, err := p.Writer.ExecContext(ctx, `UPDATE Sites SET Name=? WHERE Id=? COLLATE NOCASE`, site.Name, site.Id); err != nil {
				return err
			}
		}
		if _, err := p.Writer.ExecContext(ctx, `UPDATE CodexAccounts SET DisplayName=?, IsDisplayNameCustom=1 WHERE Id=? COLLATE NOCASE`,
			account.DisplayName, account.Id); err != nil {
			return err
		}
	}
	p.invalidate(true, false, true)
	return nil
}

// UpsertRemoteModels 为指定隐藏 Site 追加模型映射。已存在的 RemoteModelName 跳过。
// 复用供给全局锁：与供给的同 Site 写入互斥。
func (p *Provisioner) UpsertRemoteModels(ctx context.Context, linkedSiteID string, models []RemoteModel) error {
	release, err := acquireProvisionGate(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := p.upsertModelMappings(ctx, linkedSiteID, models); err != nil {
		return err
	}
	p.invalidate(true, true, true)
	return nil
}

// BatchApplyResult 批量应用模型选择的逐账号结果（同套餐组）。
type BatchApplyResult struct {
	AccountID     string  `json:"accountId"`
	DisplayName   string  `json:"displayName"`
	Ok            bool    `json:"ok"`
	Error         *string `json:"error"`
	ImportedCount *int    `json:"importedCount"`
}

// BatchUpsertRemoteModels 仅对源账号应用选择；同套餐的其他账号权限无法推断，跳过并报告风险。
func (p *Provisioner) BatchUpsertRemoteModels(ctx context.Context, sourceAccountID string, models []RemoteModel) ([]BatchApplyResult, error) {
	allAccounts, err := listProvisionAccounts(ctx, p.Reader)
	if err != nil {
		return nil, err
	}
	var source *domain.CodexAccount
	for _, a := range allAccounts {
		if strings.EqualFold(a.Id, sourceAccountID) {
			source = a
			break
		}
	}
	if source == nil {
		return nil, accountNotFoundError{sourceAccountID}
	}
	// 保留原有分组以逐项报告跳过的账号；套餐不能证明模型权限一致。
	var groupMembers []*domain.CodexAccount
	for _, a := range allAccounts {
		if csEqualsIgnoreCase(a.PlanType, source.PlanType) {
			groupMembers = append(groupMembers, a)
		}
	}
	results := make([]BatchApplyResult, 0, len(groupMembers))
	for _, member := range groupMembers {
		if !strings.EqualFold(member.Id, source.Id) {
			results = append(results, BatchApplyResult{AccountID: member.Id, DisplayName: member.DisplayName,
				Error: strPtr("无法验证该账号的模型权限，已跳过；请逐账号拉取并同步模型")})
			continue
		}
		result, err := p.batchApplyMember(ctx, member, models)
		if err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, nil
}

func (p *Provisioner) batchApplyMember(ctx context.Context, member *domain.CodexAccount, models []RemoteModel) (BatchApplyResult, error) {
	fail := func(err error) BatchApplyResult {
		return BatchApplyResult{AccountID: member.Id, DisplayName: member.DisplayName, Error: strPtr(err.Error())}
	}
	site, err := loadSiteById(ctx, p.Writer, member.LinkedSiteId)
	if err != nil {
		if ctx.Err() != nil {
			return BatchApplyResult{}, ctx.Err()
		}
		return fail(err), nil
	}
	if site == nil {
		return BatchApplyResult{AccountID: member.Id, DisplayName: member.DisplayName, Error: strPtr("关联站点缺失")}, nil
	}
	if err := p.UpsertRemoteModels(ctx, member.LinkedSiteId, models); err != nil {
		if ctx.Err() != nil {
			return BatchApplyResult{}, ctx.Err()
		}
		return fail(err), nil
	}
	count := len(models)
	return BatchApplyResult{AccountID: member.Id, DisplayName: member.DisplayName, Ok: true, ImportedCount: &count}, nil
}

// upsertModelMappings 批量 upsert 模型库 + 映射（先 upsert ModelLibraryItem，再建指向它的 SiteModelMapping）。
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
	remoteNames := make([]string, 0, len(models))
	for _, m := range models {
		if !containsString(remoteNames, m.Slug) {
			remoteNames = append(remoteNames, m.Slug)
		}
	}
	// 载入内存求差集。
	libIDs, err := queryModelLibraryIDs(ctx, tx, remoteNames)
	if err != nil {
		return err
	}
	mappingNames, err := queryMappingNames(ctx, tx, siteID, remoteNames)
	if err != nil {
		return err
	}
	// 1) 先建缺失的 ModelLibraryItem（拿到稳定 Id）；跨多个新模型去重。
	for _, m := range models {
		if _, ok := libIDs[m.Slug]; ok {
			continue
		}
		display := m.Slug
		if strings.TrimSpace(m.DisplayName) != "" {
			display = m.DisplayName
		}
		id := newGUIDD()
		if _, err := tx.ExecContext(ctx, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort,
			ClientEmulation, IsEnabled, CreatedAt) VALUES (?, ?, ?, 'chat', '', 'None', 1, ?)`,
			id, m.Slug, display, timeArgDb(domain.NewDbTime(p.now()))); err != nil {
			return err
		}
		libIDs[m.Slug] = id
	}
	// 2) 再建缺失的 SiteModelMapping
	for _, m := range models {
		if mappingNames[m.Slug] {
			continue
		}
		libID, ok := libIDs[m.Slug]
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus,
			MaxConcurrency, IsEnabled, ClientEmulation) VALUES (?, ?, ?, ?, 'imported', 0, 1, ?)`,
			newGUIDD(), siteID, libID, m.Slug, domain.EmulationCodexCli); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// ---- 去重匹配 ----

// ErrAccountNotFound 「不存在 / 被拒绝」哨兵：管理端点映射为 404（对齐 .NET InvalidOperationException）。
var ErrAccountNotFound = errors.New("Codex account not found")

// accountNotFoundError 带 Id 的「不存在」错误（消息对齐 .NET InvalidOperationException 文案）。
type accountNotFoundError struct{ id string }

func (e accountNotFoundError) Error() string      { return "Codex account " + e.id + " not found" }
func (accountNotFoundError) Is(target error) bool { return target == ErrAccountNotFound }

// rejectedError 流程中的其它 InvalidOperationException（消息原样透出），同样映射为 404。
type rejectedError struct{ msg string }

func (e rejectedError) Error() string      { return e.msg }
func (rejectedError) Is(target error) bool { return target == ErrAccountNotFound }

// WorkspaceRequiredError 同邮箱已有 workspace 时，缺少 workspace ID 的凭证不能安全地供给。
type WorkspaceRequiredError struct {
	// AmbiguousLegacy 同邮箱存在无法确认 workspace 归属的旧 Codex 账号（已保留旧记录并停止供给）。
	AmbiguousLegacy bool
}

func (e *WorkspaceRequiredError) Error() string {
	if e.AmbiguousLegacy {
		return "同邮箱存在无法确认 workspace 归属的旧 Codex 账号，已保留旧记录并停止供给；请人工核实并处理旧账号后重试。"
	}
	return "该邮箱已有 Codex workspace，凭证缺少 workspace ID；请使用包含 workspace ID 的凭证重新登录或导入。"
}

// listProvisionAccounts 全部账号（按 CreatedAt 升序）。
func listProvisionAccounts(ctx context.Context, q dbQuerier) ([]*domain.CodexAccount, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+provisionAccountColumns+` FROM CodexAccounts ORDER BY CreatedAt`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []*domain.CodexAccount
	for rows.Next() {
		a, err := scanProvisionAccount(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, a)
	}
	return all, rows.Err()
}

// findExistingAccount 去重匹配（对齐 CLIProxyAPI 的凭证注册键 hash8(account_id)+email）：身份键是
// (chatgpt_account_id, email) 复合——chatgpt_account_id 标识 workspace 而非用户，
// 同一邮箱可属于多个 workspace（各自 account_id 不同），同一 team workspace 的多个成员
// （不同邮箱）又共享同一个 account_id。任一维度单键折叠都会互相覆盖：
// 按邮箱折叠吞掉多 workspace，按 account_id 折叠吞掉同 workspace 的其它成员。
//
// 旧行缺少 workspace ID 时，只能凭相同的非空刷新凭证唯一确认归属；
// 无法确认时保留旧行并提示人工处理，避免覆盖其他 workspace 或产生重复刷新循环。
func findExistingAccount(ctx context.Context, q dbQuerier, accountID, email, idToken *string, refreshToken string) (*domain.CodexAccount, error) {
	acc := normalizeKey(accountID)
	mail := normalizeEmail(email)
	// Email 列在 SQLite 中按 BINARY 比较；内存归一才能匹配保留原始大小写的存量行。
	all, err := listProvisionAccounts(ctx, q)
	if err != nil {
		return nil, err
	}

	if acc != nil {
		// 同一 workspace 内仍须按成员身份区分凭证。
		// 无邮箱时改用 id_token 中的用户 ID；无法唯一确定身份时不合并。
		var sameAccount []*domain.CodexAccount
		for _, a := range all {
			if csStringEquals(normalizeKey(a.AccountId), acc) {
				sameAccount = append(sameAccount, a)
			}
		}
		if mail == nil {
			// workspace ID 不能标识成员；旧凭证也必须有相同的稳定用户 ID 才能安全更新。
			userId := normalizeKey(idTokenUserId(idToken))
			if userId == nil {
				return nil, nil
			}
			var matches []*domain.CodexAccount
			for _, a := range sameAccount {
				if csStringEquals(normalizeKey(idTokenUserId(a.IdToken)), userId) {
					matches = append(matches, a)
				}
			}
			if len(matches) == 1 {
				return matches[0], nil
			}
			return nil, nil
		}
		// sameAccount 已按 CreatedAt 升序：取最早的同邮箱行。
		for _, a := range sameAccount {
			if csStringEquals(normalizeEmail(a.Email), mail) {
				return a, nil
			}
		}
		var legacy []*domain.CodexAccount
		for _, a := range all {
			if normalizeKey(a.AccountId) == nil && csStringEquals(normalizeEmail(a.Email), mail) {
				legacy = append(legacy, a)
			}
		}
		if len(legacy) > 0 {
			// 相同刷新凭证可证明是同一授权；邮箱或用户 ID 不能证明 workspace。
			var matches []*domain.CodexAccount
			for _, a := range legacy {
				if !isBlank(&refreshToken) && csStringEquals(&refreshToken, a.RefreshToken) {
					matches = append(matches, a)
				}
			}
			if len(matches) == 1 {
				return matches[0], nil
			}
			return nil, &WorkspaceRequiredError{AmbiguousLegacy: true}
		}
		return nil, nil
	}
	if mail != nil {
		// 已存在带 workspace ID 的账号时，无法确定无 ID 凭证属于哪个 workspace；
		// 即使还有旧的无 ID 行也不能更新，否则可能让同一凭证进入多个刷新循环。
		var sameEmail []*domain.CodexAccount
		for _, a := range all {
			if csStringEquals(normalizeEmail(a.Email), mail) {
				sameEmail = append(sameEmail, a)
			}
		}
		for _, a := range sameEmail {
			if normalizeKey(a.AccountId) != nil {
				return nil, &WorkspaceRequiredError{}
			}
		}
		for _, a := range sameEmail {
			if normalizeKey(a.AccountId) == nil {
				return a, nil
			}
		}
	}
	return nil, nil
}

// normalizeKey 身份键归一：空白视为无值，其余去首尾空白（对齐 CPA 文件名的 TrimSpace）。
func normalizeKey(v *string) *string {
	if isBlank(v) {
		return nil
	}
	s := strings.TrimSpace(*v)
	return &s
}

// normalizeEmail 邮箱身份键归一：空白视为无值；去首尾空白并整串按不变文化小写。
// 仅用于比较，落库保留 IdP 原始大小写（展示/对齐 CPA 凭证名）。
func normalizeEmail(v *string) *string {
	n := normalizeKey(v)
	if n == nil {
		return nil
	}
	s := strings.ToLower(*n)
	return &s
}

// ---- 默认显示名 ----

// buildDefaultDisplayName 默认显示名：优先自定义名；无自定义名时取邮箱（无邮箱则"Codex 账号"），
// 且 plan 非空时追加后缀——同邮箱多 workspace 的两条账号在列表里一眼可分。
func buildDefaultDisplayName(displayName, email, planType *string) string {
	if !isBlank(displayName) {
		return *displayName
	}
	baseName := "Codex 账号"
	if !isBlank(email) {
		baseName = *email
	}
	if isBlank(planType) {
		return baseName
	}
	return baseName + " (" + strings.TrimSpace(*planType) + ")"
}

// isLegacyDefaultDisplayName 仅匹配历史默认名白名单：旧邮箱或兜底名，可带与旧套餐一致的后缀。
// 任意其他后缀均保留；即使命中白名单，自定义标记仍可阻止重命名。
func isLegacyDefaultDisplayName(siteName string, email, planType *string) bool {
	if strings.TrimSpace(siteName) == "" {
		return false
	}
	if equalsIgnoreCase(siteName, buildDefaultDisplayName(nil, email, planType)) ||
		equalsIgnoreCase(siteName, buildDefaultDisplayName(nil, email, nil)) ||
		equalsIgnoreCase(siteName, "Codex 账号") ||
		equalsIgnoreCase(siteName, "OAuth 账号") {
		return true
	}
	if isBlank(planType) {
		return false
	}
	plan := strings.TrimSpace(*planType)
	return equalsIgnoreCase(siteName, "Codex 账号 ("+plan+")") || equalsIgnoreCase(siteName, "OAuth 账号 ("+plan+")")
}

// updateSiteExtraHeaders 隐藏 Site 的自定义请求头：Chatgpt-Account-Id（额度/请求按 workspace 隔离的前提）。
func updateSiteExtraHeaders(site *domain.Site, accountID *string) {
	if isBlank(accountID) {
		site.ExtraHeadersJson = nil
		return
	}
	// 对齐 .NET JsonSerializer.Serialize(dictionary, Compact)：默认编码器转义 HTML 敏感字符与非 ASCII。
	site.ExtraHeadersJson = strPtr(`{"Chatgpt-Account-Id":` + stjQuote(strings.TrimSpace(*accountID)) + `}`)
}

// stjQuote System.Text.Json 默认编码器的字符串字面量。
func stjQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '<', '>', '&', '\'', '+':
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			if r < 0x20 || r >= 0x80 {
				// 非 BMP 字符输出 UTF-16 代理对。
				for _, u := range utf16.Encode([]rune{r}) {
					fmt.Fprintf(&b, `\u%04X`, u)
				}
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// ---- 小工具 ----

func isBlank(v *string) bool { return v == nil || strings.TrimSpace(*v) == "" }

// csStringEquals C# string.Equals(a, b, Ordinal)：null 与 "" 不等。
func csStringEquals(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// csEqualsIgnoreCase 对齐 string.Equals(a, b, StringComparison.OrdinalIgnoreCase)：双方皆 null 相等，null 与 "" 不等。
func csEqualsIgnoreCase(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return equalsIgnoreCase(*a, *b)
}

// equalsIgnoreCase 对齐 StringComparison.OrdinalIgnoreCase：逐码点比较大写形式。
func equalsIgnoreCase(a, b string) bool {
	if a == b {
		return true
	}
	for len(a) > 0 && len(b) > 0 {
		ra, wa := utf8.DecodeRuneInString(a)
		rb, wb := utf8.DecodeRuneInString(b)
		if unicode.ToUpper(ra) != unicode.ToUpper(rb) {
			return false
		}
		a, b = a[wa:], b[wb:]
	}
	return len(a) == 0 && len(b) == 0
}

func accountIdOf(a *domain.CodexAccount) *string {
	if a == nil {
		return nil
	}
	return &a.Id
}

// coalesce 对齐 C# 的 a ?? b：仅 null 回退（"" 不回退）。
func coalescePtr(a, b *string) *string {
	if a != nil {
		return a
	}
	return b
}

// isEmptyPtr 对齐 string.IsNullOrEmpty：仅 nil / "" 为空（纯空白不算）。
func isEmptyPtr(v *string) bool { return v == nil || *v == "" }

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	s := *p
	return &s
}

func dbTimePtrOrNil(t *time.Time) *domain.DbTime {
	if t == nil {
		return nil
	}
	return dbTimePtr(*t)
}

func textOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// featureToggleEnabled 系统设置里的 OAuth 总开关（DB 列名 CodexFeaturesEnabled）；无设置行视为关闭。
func (p *Provisioner) featureToggleEnabled(ctx context.Context, q dbQuerier) bool {
	var enabled int
	if err := q.QueryRowContext(ctx, `SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1`).Scan(&enabled); err != nil {
		return false
	}
	return enabled != 0
}
