// Package host 实现 Device OAuth 12 厂商通用控制面、账号供给、凭证刷新与额度服务（G7.1）。
package host

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/routegraph"
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/device/vendors"
)

const (
	ProviderKey = domain.ProviderDeviceOAuth
	ManagedSource = domain.ManagedSourceDeviceOAuth
	emptyGUID   = "00000000-0000-0000-0000-000000000000"
)

// ErrAccountGone 账号不存在或已软删。
var ErrAccountGone = errors.New("账号不存在")

// CacheInvalidator 宿主元数据缓存分域失效接口。
type CacheInvalidator interface {
	InvalidateRouteTargets()
	InvalidateModelMetadata()
}

// PolicyStore 事务内账号出口策略持久化接口（*egress.PolicyStore 结构化满足）。
type PolicyStore interface {
	SetInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, selection netpolicy.AccountNetworkSelection,
		expectedRevision *string, expectedProfileRevision *int64) (netpolicy.AccountNetworkPolicyState, error)
	DeleteInTx(ctx context.Context, tx *sql.Tx, account netpolicy.AccountIdentity, expectedRevision *string) error
}

// ModelSelection 单条模型导入选择。
type ModelSelection struct {
	Slug        string
	DisplayName string
	Selected    bool
}

// Provisioner Device OAuth 账号供给、变更与模型映射管理。
type Provisioner struct {
	Writer      *sql.DB
	Reader      *sql.DB
	Cache       CacheInvalidator
	Policies    PolicyStore
	VendorLocks *oauthcore.KeyedLock
	Logger      *slog.Logger
	Now         func() time.Time
}

// NewProvisioner 构造供给器。
func NewProvisioner(writer, reader *sql.DB, cache CacheInvalidator, policies PolicyStore, logger *slog.Logger) *Provisioner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provisioner{
		Writer:      writer,
		Reader:      reader,
		Cache:       cache,
		Policies:    policies,
		VendorLocks: &oauthcore.KeyedLock{},
		Logger:      logger,
		Now:         time.Now,
	}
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

type graphCache struct{ p *Provisioner }

func (g graphCache) InvalidateDeletedRouteEntry(string) { g.p.invalidate(true, false) }
func (g graphCache) InvalidateModelMetadata()           { g.p.invalidate(false, true) }
func (g graphCache) InvalidateRouteTargets()            { g.p.invalidate(true, false) }

// Provision 登录完成后落库（按 externalUserId / email 去重；保留 IsDisplayNameCustom 语义）。
func (p *Provisioner) Provision(
	ctx context.Context,
	vendor vendors.Vendor,
	displayName *string,
	email *string,
	externalUserID *string,
	tokens vendors.TokenSet,
	extraJSON *string,
	isUserSuppliedName bool,
	networkSelection *netpolicy.AccountNetworkSelection,
	expectedProfileRevision *int64,
) (*domain.DeviceOAuthAccount, error) {
	if networkSelection != nil && p.Policies == nil {
		return nil, netpolicy.Err("network_policy_unavailable", "Transactional account network policy storage is unavailable.")
	}
	releaseVendor, err := p.VendorLocks.Acquire(ctx, strings.ToLower(vendor.VendorKey()))
	if err != nil {
		return nil, err
	}
	defer releaseVendor()

	probe, err := findExistingAccount(ctx, p.Reader, vendor.VendorKey(), email, externalUserID)
	if err != nil {
		return nil, err
	}
	if probe != nil {
		releaseCred, cerr := oauthcore.LockCredentials(ctx, ProviderKey, probe.Id)
		if cerr != nil {
			return nil, cerr
		}
		defer releaseCred()
	}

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

	if _, err := tx.ExecContext(ctx, `UPDATE DeviceOAuthAccounts SET UpdatedAt=UpdatedAt WHERE 1=0`); err != nil {
		return nil, err
	}
	existing, err := findExistingAccount(ctx, tx, vendor.VendorKey(), email, externalUserID)
	if err != nil {
		return nil, err
	}
	if (existing == nil && probe != nil) || (existing != nil && probe == nil) || (existing != nil && probe != nil && !strings.EqualFold(existing.Id, probe.Id)) {
		return nil, errors.New("Device OAuth account changed during provisioning; retry login.")
	}

	rawDN := ""
	if displayName != nil {
		rawDN = strings.TrimSpace(*displayName)
	}
	label := rawDN
	if label == "" {
		if email != nil && strings.TrimSpace(*email) != "" {
			label = strings.TrimSpace(*email)
		} else {
			label = vendor.Label() + " 账号"
		}
	}

	var renameOnProvision bool
	if existing == nil {
		renameOnProvision = true
	} else if isUserSuppliedName {
		renameOnProvision = existing.DisplayName != label || !existing.IsDisplayNameCustom
	} else {
		renameOnProvision = !existing.IsDisplayNameCustom && rawDN != "" && existing.DisplayName != label
	}

	now := p.now().UTC()
	nowDB := domain.NewDbTime(now)
	var expDB *domain.DbTime
	if tokens.ExpiresAt != nil {
		t := domain.NewDbTime(tokens.ExpiresAt.UTC())
		expDB = &t
	}
	lastRefreshDB := domain.NewDbTime(now)

	var account domain.DeviceOAuthAccount
	var site *domain.Site

	if existing != nil {
		account = *existing
		if account.LinkedSiteId != "" && account.LinkedSiteId != emptyGUID {
			site, err = loadSite(ctx, tx, account.LinkedSiteId)
			if err != nil {
				return nil, err
			}
		}
		at := tokens.AccessToken
		account.AccessToken = &at
		if tokens.RefreshToken != nil && strings.TrimSpace(*tokens.RefreshToken) != "" {
			rt := strings.TrimSpace(*tokens.RefreshToken)
			account.RefreshToken = &rt
		}
		account.TokenExpiresAt = expDB
		account.LastRefreshAt = &lastRefreshDB
		if account.RequiresReauth {
			account.RequiresReauth = false
			var feats int
			if qerr := tx.QueryRowContext(ctx, `SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1`).Scan(&feats); qerr == nil && feats == 0 {
				account.DisabledByFeatureToggle = true
			}
			account.IsEnabled = !account.ManuallyDisabled && !account.DisabledByFeatureToggle && !account.IsDeleted
		}
		if email != nil && strings.TrimSpace(*email) != "" {
			e := strings.TrimSpace(*email)
			account.Email = &e
		}
		if externalUserID != nil && strings.TrimSpace(*externalUserID) != "" {
			u := strings.TrimSpace(*externalUserID)
			account.ExternalUserId = &u
		}
		if extraJSON != nil && strings.TrimSpace(*extraJSON) != "" {
			ex := *extraJSON
			account.ExtraJson = &ex
		}
		if renameOnProvision {
			account.DisplayName = label
			account.IsDisplayNameCustom = isUserSuppliedName
		}
		account.UpdatedAt = nowDB
	} else {
		at := tokens.AccessToken
		var rtPtr *string
		if tokens.RefreshToken != nil && strings.TrimSpace(*tokens.RefreshToken) != "" {
			rt := strings.TrimSpace(*tokens.RefreshToken)
			rtPtr = &rt
		}
		var emailPtr, uidPtr, extraPtr *string
		if email != nil && strings.TrimSpace(*email) != "" {
			e := strings.TrimSpace(*email)
			emailPtr = &e
		}
		if externalUserID != nil && strings.TrimSpace(*externalUserID) != "" {
			u := strings.TrimSpace(*externalUserID)
			uidPtr = &u
		}
		if extraJSON != nil && strings.TrimSpace(*extraJSON) != "" {
			ex := *extraJSON
			extraPtr = &ex
		}
	account = domain.DeviceOAuthAccount{
			Id:                  newGUID(),
			VendorKey:           vendor.VendorKey(),
			DisplayName:         label,
			IsDisplayNameCustom: isUserSuppliedName,
			Email:               emailPtr,
			ExternalUserId:      uidPtr,
			AccessToken:         &at,
			RefreshToken:        rtPtr,
			TokenExpiresAt:      expDB,
			LastRefreshAt:       &lastRefreshDB,
			ExtraJson:           extraPtr,
			LinkedSiteId:        emptyGUID,
			IsEnabled:           true,
			CreatedAt:           nowDB,
			UpdatedAt:           nowDB,
		}
	}

	if chat := vendor.ChatSiteConfig(); chat != nil {
		var effExtra *string
		if account.ExtraJson != nil {
			effExtra = account.ExtraJson
		} else {
			effExtra = extraJSON
		}
		baseURL := tryGetExtraString(effExtra, "chatBaseUrl")
		if baseURL == "" {
			baseURL = chat.BaseURL
		}
		mergedHeaders := ComputeChatHeadersJSON(chat, effExtra)
		defaultEmu := DefaultClientEmulationForVendor(vendor.VendorKey())
		if site == nil {
			ms := ManagedSource
			s := domain.Site{
				Id:                newGUID(),
				Name:              label,
				BaseUrl:           baseURL,
				EndpointPathMode:  "versioned-base",
				ApiKey:            tokens.AccessToken,
				SupportsOpenAi:    chat.SupportsOpenAI,
				SupportsAnthropic: chat.SupportsAnthropic,
				SupportsResponses: chat.SupportsResponses,
				ProtocolType:      chat.ProtocolType,
				ManagedSource:     &ms,
				ClientEmulation:   defaultEmu,
				ExtraHeadersJson:  &mergedHeaders,
				IsEnabled:         account.IsEnabled,
				CreatedAt:         nowDB,
			}
			if err := storage.Insert(ctx, tx, &s); err != nil {
				return nil, err
			}
			account.LinkedSiteId = s.Id
		} else {
			isClaude := strings.EqualFold(vendor.VendorKey(), "claude")
			existingHeaders := ""
			if site.ExtraHeadersJson != nil {
				existingHeaders = *site.ExtraHeadersJson
			}
			upgradeClaude := isClaude && NeedsClaudeHeaderMigration(existingHeaders)
			if upgradeClaude {
				if _, err := MigrateClaudeMappingsTx(ctx, tx, site.Id); err != nil {
					return nil, err
				}
			}
			site.ApiKey = tokens.AccessToken
			if renameOnProvision {
				site.Name = label
			}
			site.BaseUrl = baseURL
			finalHeaders := mergedHeaders
			if isClaude {
				finalHeaders = MergeClaudeSiteHeaders(existingHeaders, mergedHeaders, upgradeClaude)
			}
			site.ExtraHeadersJson = &finalHeaders
			if defaultEmu != domain.EmulationNone && (strings.TrimSpace(site.ClientEmulation) == "" || strings.EqualFold(site.ClientEmulation, domain.EmulationNone)) {
				site.ClientEmulation = defaultEmu
			}
			site.IsEnabled = account.IsEnabled
			if _, err := tx.ExecContext(ctx,
				`UPDATE Sites SET Name=?, BaseUrl=?, ApiKey=?, ClientEmulation=?, ExtraHeadersJson=?, IsEnabled=? WHERE Id=?`,
				site.Name, site.BaseUrl, storage.SealText(site.ApiKey), site.ClientEmulation, storage.SealArg(site.ExtraHeadersJson), boolToInt(site.IsEnabled), site.Id,
			); err != nil {
				return nil, err
			}
		}
	}

	if existing == nil {
		if err := storage.Insert(ctx, tx, &account); err != nil {
			return nil, err
		}
	} else {
		if err := storage.Update(ctx, tx, &account, `Id = ?`, account.Id); err != nil {
			return nil, err
		}
	}

	if networkSelection != nil {
		if _, err := p.Policies.SetInTx(ctx, tx, netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id},
			*networkSelection, nil, expectedProfileRevision); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	p.invalidate(true, true)
	return &account, nil
}

// Toggle 启停账号及其关联站点。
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
	if _, err := tx.ExecContext(ctx, `UPDATE DeviceOAuthAccounts SET UpdatedAt=UpdatedAt WHERE 1=0`); err != nil {
		return err
	}
	acc, err := loadAccount(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if acc == nil {
		_ = tx.Commit()
		committed = true
		return nil
	}
	now := p.now().UTC()
	acc.ManuallyDisabled = !enabled
	acc.IsEnabled = enabled && !acc.RequiresReauth && !acc.DisabledByFeatureToggle && !acc.IsDeleted
	acc.UpdatedAt = domain.NewDbTime(now)
	if _, err := tx.ExecContext(ctx,
		`UPDATE DeviceOAuthAccounts SET IsEnabled=?, ManuallyDisabled=?, UpdatedAt=? WHERE Id=?`,
		boolToInt(acc.IsEnabled), boolToInt(acc.ManuallyDisabled), domain.FormatDbTime(now), acc.Id,
	); err != nil {
		return err
	}
	if acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID {
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET IsEnabled=? WHERE Id=?`, boolToInt(acc.IsEnabled), acc.LinkedSiteId); err != nil {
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

// Update 更新展示名（置 IsDisplayNameCustom=1）和/或 refresh_token。
func (p *Provisioner) Update(ctx context.Context, accountID string, displayName, refreshToken *string) error {
	release, err := oauthcore.LockCredentials(ctx, ProviderKey, accountID)
	if err != nil {
		return err
	}
	defer release()

	acc, err := loadAccount(ctx, p.Writer, accountID)
	if err != nil {
		return err
	}
	if acc == nil {
		return ErrAccountGone
	}
	reqName := ""
	if displayName != nil {
		reqName = strings.TrimSpace(*displayName)
	}
	isRename := reqName != "" && reqName != acc.DisplayName
	reqRT := ""
	if refreshToken != nil {
		reqRT = strings.TrimSpace(*refreshToken)
	}
	hasRT := reqRT != ""
	if !isRename && !hasRT {
		return nil
	}
	nowStr := domain.FormatDbTime(p.now().UTC())
	if isRename && hasRT {
		if _, err := p.Writer.ExecContext(ctx,
			`UPDATE DeviceOAuthAccounts SET DisplayName=?, IsDisplayNameCustom=1, RefreshToken=?, UpdatedAt=? WHERE Id=?`,
			reqName, storage.SealText(reqRT), nowStr, accountID,
		); err != nil {
			return err
		}
	} else if isRename {
		if _, err := p.Writer.ExecContext(ctx,
			`UPDATE DeviceOAuthAccounts SET DisplayName=?, IsDisplayNameCustom=1, UpdatedAt=? WHERE Id=?`,
			reqName, nowStr, accountID,
		); err != nil {
			return err
		}
	} else {
		if _, err := p.Writer.ExecContext(ctx,
			`UPDATE DeviceOAuthAccounts SET RefreshToken=?, UpdatedAt=? WHERE Id=?`,
			storage.SealText(reqRT), nowStr, accountID,
		); err != nil {
			return err
		}
	}
	if hasRT {
		if _, err := p.Writer.ExecContext(ctx,
			`UPDATE DeviceOAuthAccounts SET RequiresReauth=0 WHERE Id=? AND IsEnabled=1 AND RefreshToken=?`,
			accountID, storage.SealText(reqRT),
		); err != nil {
			return err
		}
	}
	if isRename && acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID {
		if _, err := p.Writer.ExecContext(ctx, `UPDATE Sites SET Name=? WHERE Id=?`, reqName, acc.LinkedSiteId); err != nil {
			return err
		}
	}
	p.invalidate(true, false)
	return nil
}

// Delete 级联删除账号、关联隐藏站点及其路由网和出口策略。
func (p *Provisioner) Delete(ctx context.Context, accountID string) (bool, error) {
	release, err := oauthcore.LockCredentials(ctx, ProviderKey, accountID)
	if err != nil {
		return false, err
	}
	defer release()

	deleted, err := routegraph.ExecuteGraphMutation(ctx, routegraph.NewDeleter(p.Writer, graphCache{p}), func(tx *sql.Tx) (bool, error) {
		acc, err := loadAccount(ctx, tx, accountID)
		if err != nil {
			return false, err
		}
		if acc == nil {
			return false, nil
		}
		if p.Policies != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE AccountNetworkPolicies SET Revision=Revision WHERE 1=0`); err != nil {
				return false, err
			}
			if err := p.Policies.DeleteInTx(ctx, tx, netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: acc.Id}, nil); err != nil {
				return false, err
			}
		}
		if acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID {
			if _, err := routegraph.RemoveSitesInTx(ctx, tx, []string{acc.LinkedSiteId}); err != nil {
				return false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM DeviceOAuthAccounts WHERE Id=? COLLATE NOCASE`, acc.Id); err != nil {
			return false, err
		}
		return true, nil
	})
	if err != nil {
		return false, err
	}
	if deleted {
		p.invalidate(true, true)
	}
	return deleted, nil
}

// SyncSelectedModels 按勾选同步关联站点模型映射。
func (p *Provisioner) SyncSelectedModels(ctx context.Context, accountID string, selections []ModelSelection) (int, error) {
	deduped := make([]ModelSelection, 0, len(selections))
	idxBySlug := map[string]int{}
	for _, s := range selections {
		slug := strings.TrimSpace(s.Slug)
		if slug == "" {
			continue
		}
		pub := strings.TrimSpace(s.DisplayName)
		if pub == "" {
			pub = slug
		}
		k := strings.ToLower(slug)
		if prevIdx, exists := idxBySlug[k]; exists {
			deduped[prevIdx].DisplayName = pub
			deduped[prevIdx].Selected = s.Selected
		} else {
			idxBySlug[k] = len(deduped)
			deduped = append(deduped, ModelSelection{Slug: slug, DisplayName: pub, Selected: s.Selected})
		}
	}
	if len(deduped) == 0 {
		return 0, errors.New("未收到模型清单")
	}

	tx, err := p.Writer.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	acc, err := loadAccount(ctx, tx, accountID)
	if err != nil {
		return 0, err
	}
	if acc == nil || acc.IsDeleted {
		return 0, ErrAccountGone
	}
	if acc.LinkedSiteId == "" || acc.LinkedSiteId == emptyGUID {
		return 0, errors.New("该账号无关联聊天站点，模型目录仅供查看")
	}
	site, err := loadSite(ctx, tx, acc.LinkedSiteId)
	if err != nil {
		return 0, err
	}
	if site == nil {
		return 0, errors.New("该账号无关联聊天站点，模型目录仅供查看")
	}

	var existingMappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, tx, &existingMappings, `SiteId = ?`, acc.LinkedSiteId); err != nil {
		return 0, err
	}
	mappingsByRemote := map[string][]*domain.SiteModelMapping{}
	for i := range existingMappings {
		k := strings.ToLower(existingMappings[i].RemoteModelName)
		mappingsByRemote[k] = append(mappingsByRemote[k], &existingMappings[i])
	}

	var libItems []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, tx, &libItems, `1=1`); err != nil {
		return 0, err
	}
	itemsByName := map[string]*domain.ModelLibraryItem{}
	for i := range libItems {
		itemsByName[libItems[i].ModelName] = &libItems[i]
	}

	changed := 0
	emu := DefaultClientEmulationForVendor(acc.VendorKey)
	now := domain.NewDbTime(p.now().UTC())

	for _, sel := range deduped {
		mappings := mappingsByRemote[strings.ToLower(sel.Slug)]
		var item *domain.ModelLibraryItem
		if sel.Selected {
			item = itemsByName[sel.DisplayName]
			if item == nil {
				created := domain.ModelLibraryItem{
					Id:              newGUID(),
					ModelName:       sel.DisplayName,
					DisplayName:     sel.DisplayName,
					IsEnabled:       true,
					CreatedAt:       now,
					ClientEmulation: domain.EmulationNone,
				}
				if err := storage.Insert(ctx, tx, &created); err != nil {
					return 0, err
				}
				itemsByName[sel.DisplayName] = &created
				item = &created
			} else if !item.IsEnabled {
				if _, err := tx.ExecContext(ctx, `UPDATE ModelLibraryItems SET IsEnabled=1 WHERE Id=?`, item.Id); err != nil {
					return 0, err
				}
				item.IsEnabled = true
				changed++
			}
		}

		if sel.Selected && len(mappings) == 0 {
			m := domain.SiteModelMapping{
				Id:                 newGUID(),
				SiteId:             acc.LinkedSiteId,
				ModelLibraryItemId: item.Id,
				RemoteModelName:    sel.Slug,
				IsEnabled:          true,
				ClientEmulation:    emu,
			}
			if err := storage.Insert(ctx, tx, &m); err != nil {
				return 0, err
			}
			changed++
		}
		for _, m := range mappings {
			targetItemID := m.ModelLibraryItemId
			if sel.Selected {
				targetItemID = item.Id
			}
			targetEmu := m.ClientEmulation
			if sel.Selected && emu != domain.EmulationNone && (strings.TrimSpace(targetEmu) == "" || strings.EqualFold(targetEmu, domain.EmulationNone)) {
				targetEmu = emu
			}
			if m.IsEnabled == sel.Selected && (!sel.Selected || m.ModelLibraryItemId == targetItemID) && m.ClientEmulation == targetEmu {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE SiteModelMappings SET IsEnabled=?, ModelLibraryItemId=?, ClientEmulation=? WHERE Id=?`,
				boolToInt(sel.Selected), targetItemID, targetEmu, m.Id,
			); err != nil {
				return 0, err
			}
			changed++
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	if changed > 0 {
		p.invalidate(true, true)
	}
	return changed, nil
}

// DefaultClientEmulationForVendor 返回各 Device OAuth 厂商默认绑定的客户端请求头预设 Key。
func DefaultClientEmulationForVendor(vendorKey string) string {
	switch strings.ToLower(strings.TrimSpace(vendorKey)) {
	case "claude":
		return domain.EmulationClaudeCodeDesktop
	case "workbuddy-cn":
		return domain.EmulationWorkBuddy
	case "workbuddy-global":
		return domain.EmulationWorkBuddyGlobal
	case "zcode":
		return domain.EmulationZCode
	default:
		return domain.EmulationNone
	}
}

// ComputeChatHeadersJSON 合并厂商 ChatSiteConfig.ExtraHeaders + ExtraJson.chatHeaders + DomainIdentityHeaderName。
func ComputeChatHeadersJSON(chat *vendors.ChatSiteConfig, extraJSON *string) string {
	eff := make(map[string]string, len(chat.ExtraHeaders))
	keyMap := make(map[string]string, len(chat.ExtraHeaders))
	for k, v := range chat.ExtraHeaders {
		lk := strings.ToLower(k)
		if oldK, exists := keyMap[lk]; exists && oldK != k {
			delete(eff, oldK)
		}
		keyMap[lk] = k
		eff[k] = v
	}
	chatHdrKeys := make(map[string]bool)
	if obj := tryGetExtraObject(extraJSON, "chatHeaders"); obj != nil {
		for k, rawVal := range obj {
			if strings.TrimSpace(k) == "" {
				continue
			}
			if s, ok := rawVal.(string); ok {
				lk := strings.ToLower(k)
				if oldK, exists := keyMap[lk]; exists && oldK != k {
					delete(eff, oldK)
				}
				keyMap[lk] = k
				chatHdrKeys[lk] = true
				eff[k] = s
			}
		}
	}
	if strings.TrimSpace(chat.DomainIdentityHeaderName) != "" {
		lk := strings.ToLower(chat.DomainIdentityHeaderName)
		if !chatHdrKeys[lk] {
			if dom := tryGetExtraString(extraJSON, "domain"); dom != "" {
				if oldK, exists := keyMap[lk]; exists && oldK != chat.DomainIdentityHeaderName {
					delete(eff, oldK)
				}
				keyMap[lk] = chat.DomainIdentityHeaderName
				eff[chat.DomainIdentityHeaderName] = dom
			}
		}
		// WorkBuddy 企业账号回填 X-Enterprise-Id / X-Tenant-Id（与 magpie-plugins enterpriseHeaders 对齐）。
		if strings.EqualFold(chat.DomainIdentityHeaderName, "X-Domain") {
			if eid := tryGetExtraString(extraJSON, "enterpriseId"); eid != "" {
				for _, hk := range []string{"X-Enterprise-Id", "X-Tenant-Id"} {
					hlk := strings.ToLower(hk)
					if !chatHdrKeys[hlk] {
						if oldK, exists := keyMap[hlk]; exists && oldK != hk {
							delete(eff, oldK)
						}
						keyMap[hlk] = hk
						eff[hk] = eid
					}
				}
			}
		}
	}
	b, _ := json.Marshal(eff)
	return string(b)
}

// NeedsClaudeHeaderMigration 检查旧 Claude 托管站点是否尚未迁入 X-AITool-Claude-OAuth 标记。
func NeedsClaudeHeaderMigration(headersJSON string) bool {
	if strings.TrimSpace(headersJSON) == "" {
		return true
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(headersJSON), &m); err != nil || m == nil {
		return false
	}
	for k := range m {
		if strings.EqualFold(k, "X-AITool-Claude-OAuth") {
			return false
		}
	}
	return true
}

// MergeClaudeSiteHeaders 合并旧自定义头与最新 Claude 托管头（迁移期剔除已知旧 UA/beta 默认值）。
func MergeClaudeSiteHeaders(existingJSON, managedJSON string, upgrade bool) string {
	headers := map[string]any{}
	keyCase := map[string]string{}
	if strings.TrimSpace(existingJSON) != "" {
		var ex map[string]any
		if err := json.Unmarshal([]byte(existingJSON), &ex); err != nil || ex == nil {
			return existingJSON
		}
		for k, v := range ex {
			headers[k] = v
			keyCase[strings.ToLower(k)] = k
		}
	}
	if upgrade {
		olds := []struct{ name, val string }{
			{"User-Agent", "claude-cli/2.0.14 (external, cli)"},
			{"anthropic-beta", "oauth-2025-04-20"},
		}
		for _, o := range olds {
			if actualK, ok := keyCase[strings.ToLower(o.name)]; ok {
				if s, isStr := headers[actualK].(string); isStr && s == o.val {
					delete(headers, actualK)
					delete(keyCase, strings.ToLower(o.name))
				}
			}
		}
	}
	var mg map[string]any
	if err := json.Unmarshal([]byte(managedJSON), &mg); err == nil {
		for k, v := range mg {
			lk := strings.ToLower(k)
			if actualK, ok := keyCase[lk]; ok && actualK != k {
				delete(headers, actualK)
			}
			keyCase[lk] = k
			headers[k] = v
		}
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	ordered := make(map[string]any, len(keys))
	for _, k := range keys {
		ordered[k] = headers[k]
	}
	b, _ := json.Marshal(ordered)
	return string(b)
}

// MigrateClaudeMappingsTx 迁移未设模拟presets 的 Claude 映射至 ClaudeCodeDesktop。
func MigrateClaudeMappingsTx(ctx context.Context, q storage.DBTX, siteID string) (int, error) {
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, q, &mappings, `SiteId = ?`, siteID); err != nil {
		return 0, err
	}
	changed := 0
	for _, m := range mappings {
		if strings.TrimSpace(m.ClientEmulation) == "" || strings.EqualFold(m.ClientEmulation, domain.EmulationNone) {
			res, err := q.ExecContext(ctx,
				`UPDATE SiteModelMappings SET ClientEmulation=? WHERE Id=? AND ClientEmulation=?`,
				domain.EmulationClaudeCodeDesktop, m.Id, m.ClientEmulation,
			)
			if err != nil {
				return changed, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				changed += int(n)
			}
		}
	}
	return changed, nil
}

// ---- DB helpers ----

func findExistingAccount(ctx context.Context, q storage.DBTX, vendorKey string, email, externalUserID *string) (*domain.DeviceOAuthAccount, error) {
	if externalUserID != nil && strings.TrimSpace(*externalUserID) != "" {
		var acc domain.DeviceOAuthAccount
		found, err := storage.QueryFirst(ctx, q, &acc, `IsDeleted = 0 AND VendorKey = ? AND ExternalUserId = ?`, vendorKey, strings.TrimSpace(*externalUserID))
		if err != nil || found {
			return ptrOrNil(&acc, found), err
		}
	}
	if email != nil && strings.TrimSpace(*email) != "" {
		var acc domain.DeviceOAuthAccount
		found, err := storage.QueryFirst(ctx, q, &acc, `IsDeleted = 0 AND VendorKey = ? AND Email = ?`, vendorKey, strings.TrimSpace(*email))
		if err != nil || found {
			return ptrOrNil(&acc, found), err
		}
	}
	return nil, nil
}

func ptrOrNil[T any](v *T, ok bool) *T {
	if ok {
		return v
	}
	return nil
}

func loadAccount(ctx context.Context, q storage.DBTX, id string) (*domain.DeviceOAuthAccount, error) {
	var acc domain.DeviceOAuthAccount
	found, err := storage.QueryFirst(ctx, q, &acc, `LOWER(Id) = LOWER(?)`, id)
	return ptrOrNil(&acc, found), err
}

func loadSite(ctx context.Context, q storage.DBTX, id string) (*domain.Site, error) {
	var s domain.Site
	found, err := storage.QueryFirst(ctx, q, &s, `LOWER(Id) = LOWER(?)`, id)
	return ptrOrNil(&s, found), err
}

func newGUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func tryGetExtraObject(extraJSON *string, key string) map[string]any {
	if extraJSON == nil || strings.TrimSpace(*extraJSON) == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(*extraJSON), &m); err != nil || m == nil {
		return nil
	}
	sub, _ := m[key].(map[string]any)
	return sub
}

func tryGetExtraString(extraJSON *string, key string) string {
	if extraJSON == nil || strings.TrimSpace(*extraJSON) == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(*extraJSON), &m); err != nil || m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
