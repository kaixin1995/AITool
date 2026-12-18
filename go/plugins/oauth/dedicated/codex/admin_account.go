package codex

// Codex OAuth 账号管理 API（二）：启用切换 / 删除 / 编辑 / 手动刷新令牌 / 模型拉取与导入 / 额度周期。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/decimal"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// ---- toggle / delete ----

// toggle 切换启用/禁用。写优先事务：先写账号取得写锁，再同步站点；列限定写回防回滚 token/名称。
func (a *AdminAPI) toggle(w http.ResponseWriter, r *http.Request) {
	id, ok := a.idParam(w, r)
	if !ok {
		return
	}
	tx, err := a.d.Writer.BeginTx(r.Context(), nil)
	if err != nil {
		a.internalError(w, err)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(r.Context(), `UPDATE CodexAccounts SET IsEnabled=IsEnabled WHERE 1=0`); err != nil {
		a.internalError(w, err)
		return
	}
	acct, err := loadAccountById(r.Context(), tx, id)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if acct == nil {
		_ = tx.Commit()
		committed = true
		notFoundMessage(w, "账号不存在")
		return
	}
	requestedEnabled := !acct.IsEnabled
	acct.ManuallyDisabled = !requestedEnabled
	acct.IsEnabled = requestedEnabled && !acct.RequiresReauth && !acct.DisabledByFeatureToggle && !acct.IsQuotaCooling
	if _, err := tx.ExecContext(r.Context(), `UPDATE CodexAccounts SET IsEnabled=?, ManuallyDisabled=? WHERE Id=? COLLATE NOCASE`,
		boolToInt(acct.IsEnabled), boolToInt(acct.ManuallyDisabled), id); err != nil {
		a.internalError(w, err)
		return
	}
	site, err := loadSiteById(r.Context(), tx, acct.LinkedSiteId)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if site != nil {
		if _, err := tx.ExecContext(r.Context(), `UPDATE Sites SET IsEnabled=? WHERE Id=? COLLATE NOCASE`, boolToInt(acct.IsEnabled), site.Id); err != nil {
			a.internalError(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		a.internalError(w, err)
		return
	}
	committed = true
	a.invalidate(true, true)
	writeBare(w, http.StatusOK, a.summary(acct, nil))
}

// deleteAccount 删除账号（级联删隐藏 Site + 映射 + 路由规则）。
func (a *AdminAPI) deleteAccount(w http.ResponseWriter, r *http.Request) {
	id, ok := a.idParam(w, r)
	if !ok {
		return
	}
	if err := a.d.Provisioner.Deprovision(r.Context(), id); err != nil {
		switch {
		case policyBadRequest(w, err):
		case errors.Is(err, ErrAccountNotFound):
			notFoundMessage(w, "账号不存在")
		default:
			a.internalError(w, err)
		}
		return
	}
	writeBare(w, http.StatusOK, bareMessage{"已删除"})
}

// ---- update / refresh token ----

type updateAccountRequest struct {
	DisplayName *string `json:"displayName"`
	// RefreshToken 新的 refresh_token，非空时更新凭证并自动刷新 access_token。
	RefreshToken *string `json:"refreshToken"`
	// WeeklyAnchorMode 单账号周刷新时间自动固定模式（nil=不修改；0=跟随全局，1=单独开启，2=单独关闭）。
	WeeklyAnchorMode *int `json:"weeklyAnchorMode"`
}

var updateAccountSpec = mvcbind.BodySpec{
	Param: "req",
	Type:  "AITool.Web.Controllers.Admin.UpdateAccountRequest",
}

// updateAccount 编辑账号（当前仅支持修改名称）；可附带新 refresh_token（更新凭证并立即刷新）。
// 本端点的刷新失败一律 200 + 附带提示（凭证已更新，让用户知道可能无效）。
func (a *AdminAPI) updateAccount(w http.ResponseWriter, r *http.Request) {
	var req updateAccountRequest
	e := mvcbind.NewErrors()
	res := mvcbind.BindBody(r, &req, updateAccountSpec)
	id := bindID(e, r)
	if a.bindResult(w, res, e) || !a.featureOn(w, r) {
		return
	}
	if req.WeeklyAnchorMode != nil {
		m := *req.WeeklyAnchorMode
		if m != domain.WeeklyAnchorModeInherit && m != domain.WeeklyAnchorModeEnabled && m != domain.WeeklyAnchorModeDisabled {
			badRequestMessage(w, "无效的周额度固定模式")
			return
		}
	}
	if err := a.d.Provisioner.Update(r.Context(), id, req.DisplayName); err != nil {
		switch {
		case policyBadRequest(w, err):
		case errors.Is(err, ErrAccountNotFound):
			notFoundMessage(w, "账号不存在")
		default:
			a.internalError(w, err)
		}
		return
	}
	if req.WeeklyAnchorMode != nil {
		if _, err := a.d.Writer.ExecContext(r.Context(),
			`UPDATE CodexAccounts SET WeeklyAnchorMode=? WHERE Id=? COLLATE NOCASE`,
			*req.WeeklyAnchorMode, id); err != nil {
			a.internalError(w, err)
			return
		}
		a.invalidate(false, true)
		if a.d.WeeklyAnchor != nil && *req.WeeklyAnchorMode != domain.WeeklyAnchorModeDisabled {
			a.d.WeeklyAnchor.TriggerCheckAsync(id)
		}
	}
	if req.RefreshToken == nil || strings.TrimSpace(*req.RefreshToken) == "" {
		acct, err := a.account(r, id)
		if err != nil {
			a.internalError(w, err)
			return
		}
		if acct == nil {
			notFoundMessage(w, "账号不存在")
			return
		}
		writeBare(w, http.StatusOK, a.summary(acct, nil))
		return
	}
	outcome, err := a.manualRefresh(r.Context(), id, req.RefreshToken)
	if err != nil {
		switch {
		case policyBadRequest(w, err):
		case errors.Is(err, ErrAccountNotFound):
			notFoundMessage(w, "账号不存在")
		default:
			a.internalError(w, err)
		}
		return
	}
	switch {
	case outcome.precondition != nil:
		badRequestMessage(w, *outcome.precondition)
	case outcome.timedOut:
		writeBare(w, http.StatusOK, a.summary(outcome.account, strPtr("凭证已更新，但刷新结果落盘超时——请稍后手动刷新一次确认 token 状态")))
	case outcome.err != nil:
		writeBare(w, http.StatusOK, a.summary(outcome.account, strPtr("凭证已更新，但立即刷新失败："+outcome.err.Error())))
	case !outcome.hasNewAccessToken:
		writeBare(w, http.StatusOK, a.summary(outcome.latestOr(), strPtr("上游未返回有效 access_token，登录状态尚未恢复")))
	case !outcome.synchronized:
		writeBare(w, http.StatusOK, a.summary(outcome.latestOr(), strPtr("凭证已保存，但账号状态或站点同步未完成，请重试刷新")))
	default:
		writeBare(w, http.StatusOK, a.summary(outcome.latestOr(), nil))
	}
}

// anchorWeekly 手动立即执行一次简短会话以固定 Codex 账号的周额度刷新时间。
func (a *AdminAPI) anchorWeekly(w http.ResponseWriter, r *http.Request) {
	id, ok := a.idParam(w, r)
	if !ok {
		return
	}
	if a.d.WeeklyAnchor == nil {
		badRequestMessage(w, "周额度固定服务未启用")
		return
	}
	acct, err := a.d.WeeklyAnchor.AnchorManual(r.Context(), id)
	if err != nil {
		switch {
		case policyBadRequest(w, err):
		case errors.Is(err, ErrAccountNotFound):
			notFoundMessage(w, "账号不存在")
		default:
			badRequestMessage(w, err.Error())
		}
		return
	}
	writeBare(w, http.StatusOK, a.summary(acct, strPtr("已通过简短会话固定本周刷新时间")))
}

// refreshToken 手动刷新 token。
func (a *AdminAPI) refreshToken(w http.ResponseWriter, r *http.Request) {
	id, ok := a.idParam(w, r)
	if !ok {
		return
	}
	acct, err := a.account(r, id)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if acct == nil {
		notFoundMessage(w, "账号不存在")
		return
	}
	if acct.RefreshToken == nil || *acct.RefreshToken == "" {
		badRequestMessage(w, "账号无 refresh_token")
		return
	}
	// .NET 本端点没有 NetworkPolicyException 分支：锁、刷新、落盘的任何异常都是「刷新失败：{message}」。
	outcome, err := a.manualRefresh(r.Context(), id, nil)
	if err != nil {
		if policyBadRequest(w, err) {
			return
		}
		badRequestMessage(w, "刷新失败："+err.Error())
		return
	}
	switch {
	case outcome.precondition != nil:
		badRequestMessage(w, *outcome.precondition)
	case outcome.timedOut:
		badRequestMessage(w, "刷新已发出，但结果落盘超时——请稍后重试并确认 token 状态")
	case outcome.err != nil:
		badRequestMessage(w, "刷新失败："+outcome.err.Error())
	case !outcome.hasNewAccessToken:
		badRequestMessage(w, "上游未返回有效 access_token，登录状态尚未恢复")
	case !outcome.synchronized:
		badRequestMessage(w, "凭证已保存，但账号状态或站点同步未完成，请重试刷新")
	default:
		writeBare(w, http.StatusOK, a.summary(outcome.latestOr(), nil))
	}
}

// manualRefreshOutcome 手动刷新的结果分类。
type manualRefreshOutcome struct {
	account *domain.CodexAccount
	latest  *domain.CodexAccount
	// hasNewAccessToken 上游是否返回了非空 access_token（登录状态是否可恢复）。
	hasNewAccessToken bool
	// synchronized 账号状态与站点同步是否完成（false = 站点 ApiKey 同步失败，可自愈）。
	synchronized bool
	timedOut     bool
	// precondition 前置拒绝（账号没有 refresh_token）。
	precondition *string
	// err 刷新或落盘失败。
	err error
}

func (o manualRefreshOutcome) latestOr() *domain.CodexAccount {
	if o.latest != nil {
		return o.latest
	}
	return o.account
}

// manualRefresh 在账号凭证锁内用（可选新写入的）refresh_token 立即刷新 access_token 并落盘。
// 落盘用独立 30s 超时令牌：刷新已发出即轮换旧 token，管理员中途关页不得丢新凭证。
// 返回的 err 仅表示取锁 / 写入 refresh_token / 重读账号失败；刷新与落盘失败分类进 outcome。
func (a *AdminAPI) manualRefresh(ctx context.Context, accountID string, newRefreshToken *string) (manualRefreshOutcome, error) {
	release, err := LockCredentials(ctx, accountID)
	if err != nil {
		return manualRefreshOutcome{}, err
	}
	defer release()
	acct, err := loadAccountById(ctx, a.d.Reader, accountID)
	if err != nil {
		return manualRefreshOutcome{}, err
	}
	if acct == nil {
		return manualRefreshOutcome{}, accountNotFoundError{accountID}
	}
	if newRefreshToken != nil {
		acct.RefreshToken = strPtr(*newRefreshToken)
		if _, err := a.d.Writer.ExecContext(ctx, `UPDATE CodexAccounts SET RefreshToken=? WHERE Id=? COLLATE NOCASE`, *newRefreshToken, accountID); err != nil {
			return manualRefreshOutcome{}, err
		}
	}
	outcome := manualRefreshOutcome{account: acct}
	// 立即用新 refresh_token 刷新 access_token（重新读取库内账号）。
	if current, err := loadAccountById(ctx, a.d.Reader, accountID); err == nil && current != nil {
		acct = current
		outcome.account = current
	}
	if isBlank(acct.RefreshToken) {
		outcome.precondition = strPtr("账号没有 refresh_token")
		return outcome, nil
	}
	tokens, terr := a.oauthForAccount(accountID, "manual-token-refresh").RefreshToken(ctx, *acct.RefreshToken)
	if terr != nil {
		outcome.err = terr
		return outcome, nil
	}
	hasNewAccessToken := strings.TrimSpace(tokens.AccessToken) != ""
	// 仅在上游返回了非空值时才覆盖，避免空响应清空有效 token。
	if strings.TrimSpace(tokens.AccessToken) != "" {
		acct.AccessToken = strPtr(tokens.AccessToken)
	}
	if strings.TrimSpace(tokens.RefreshToken) != "" {
		acct.RefreshToken = strPtr(tokens.RefreshToken)
	}
	if strings.TrimSpace(tokens.IDToken) != "" {
		acct.IdToken = strPtr(tokens.IDToken)
	}
	now := a.now()
	expiresAt := domain.NewDbTime(now.Add(time.Duration(tokenLifetime(tokens.ExpiresIn)) * time.Second))
	acct.TokenExpiresAt = &expiresAt
	acct.LastRefreshAt = dbTimePtr(now)
	// 列限定写回（token 五列）：整行写会把供给刚升级的名称/邮箱/plan 回滚成读取时的旧快照。
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	synchronized, perr := SaveCredentials(persistCtx, a.d.Writer, accountID, acct, hasNewAccessToken, a.d.Logger)
	a.invalidate(true, true)
	outcome.hasNewAccessToken = hasNewAccessToken
	if perr != nil {
		if persistCtx.Err() != nil {
			// 仅落盘超时进入此分支（HTTP 阶段的取消/超时走 err）。
			outcome.timedOut = true
		} else {
			outcome.err = perr
		}
		return outcome, nil
	}
	outcome.synchronized = synchronized
	if latest, lerr := loadAccountById(ctx, a.d.Reader, accountID); lerr == nil && latest != nil {
		outcome.latest = latest
	}
	return outcome, nil
}

// ---- 模型 ----

type codexModelSelection struct {
	RemoteModelName *string `json:"remoteModelName"`
	DisplayName     *string `json:"displayName"`
	Selected        bool    `json:"selected"`
}

type remoteModelItem struct {
	RemoteModelName     string  `json:"remoteModelName"`
	DisplayName         string  `json:"displayName"`
	ExistingMappingID   *string `json:"existingMappingId"`
	IsEnabled           bool    `json:"isEnabled"`
	ExistingDisplayName *string `json:"existingDisplayName"`
}

type fetchModelsResult struct {
	CatalogRefreshed bool              `json:"catalogRefreshed"`
	CatalogChanged   bool              `json:"catalogChanged"`
	CatalogNote      string            `json:"catalogNote"`
	Models           []remoteModelItem `json:"models"`
}

// fetchModels 拉取该账号的上游模型列表（预览，不立即导入）；全局公共目录仅使用已有缓存。
func (a *AdminAPI) fetchModels(w http.ResponseWriter, r *http.Request) {
	id, ok := a.idParam(w, r)
	if !ok {
		return
	}
	acct, err := a.account(r, id)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if acct == nil {
		notFoundMessage(w, "账号不存在")
		return
	}
	if acct.AccessToken == nil || *acct.AccessToken == "" {
		badRequestMessage(w, "账号无 access_token")
		return
	}
	// 拉取与随后的映射查询都在同一个 try 里：任何异常都是 200 + success=false。
	failure := func(err error) {
		a.logError("Fetch OAuth account models failed for account", "accountId", id, "error", err)
		writeBare(w, http.StatusOK, struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
		}{false, err.Error()})
	}
	// 全局目录刷新独立进行，不得绕过本账号的网络策略；但可按需保鲜本地 CodexCli 请求头版本，
	// 避免 client_version 落后于上游新模型的 minimal_client_version 导致漏模型。
	if a.d.EnsureClientFresh != nil {
		a.d.EnsureClientFresh(r.Context())
	}
	var lastRefreshAt *time.Time
	var lastRefreshKey *string
	if acct.LastRefreshAt != nil {
		lastRefreshAt = &acct.LastRefreshAt.Time
		lastRefreshKey = strPtr(domain.FormatDbTime(acct.LastRefreshAt.Time))
	}
	snapshot := oauthcore.NewCredentialSnapshot("codex", acct.Id, acct.LinkedSiteId, *acct.AccessToken, acct.RefreshToken, lastRefreshAt, lastRefreshKey)
	accountID := ""
	if acct.AccountId != nil {
		accountID = *acct.AccountId
	}
	fetcher := a.modelFetcherForAccount(id, "models")
	result, err := a.modelRecovery().FetchWithRecovery(r.Context(), snapshot, func(ctx context.Context, token string) (any, error) {
		return fetcher.Fetch(ctx, token, accountID)
	}, false)
	if err != nil {
		failure(err)
		return
	}
	remoteModels, _ := result.([]RemoteModel)
	mappings, err := a.siteMappings(r, acct.LinkedSiteId)
	if err != nil {
		failure(err)
		return
	}
	modelItems, err := a.modelItems(r, remoteModels, mappings)
	if err != nil {
		failure(err)
		return
	}
	byID := map[string]domain.ModelLibraryItem{}
	byName := map[string]domain.ModelLibraryItem{}
	for _, item := range modelItems {
		byID[strings.ToLower(item.Id)] = item
		if _, dup := byName[item.ModelName]; !dup {
			byName[item.ModelName] = item
		}
	}
	// existingMappings.ToDictionary(m => m.RemoteModelName)：同名重复映射直接抛异常。
	seen := map[string]bool{}
	mappingByName := map[string]siteMapping{}
	for _, m := range mappings {
		if seen[m.remoteName] {
			failure(errors.New("An item with the same key has already been added. Key: " + m.remoteName))
			return
		}
		seen[m.remoteName] = true
		mappingByName[m.remoteName] = m
	}
	models := make([]remoteModelItem, 0, len(remoteModels))
	for _, remote := range remoteModels {
		mapping, hasMapping := mappingByName[remote.Slug]
		// 模型库的 ModelName 可能是用户自定义的对外名（不等于远端 slug），
		// 需同时通过映射引用的 ModelLibraryItemId 加载，避免已导入的模型查不到。
		var item *domain.ModelLibraryItem
		if hasMapping {
			if mi, ok := byID[strings.ToLower(mapping.modelLibraryItemID)]; ok {
				item = &mi
			}
		}
		if item == nil {
			if mi, ok := byName[remote.Slug]; ok {
				item = &mi
			}
		}
		hasValidImport := hasMapping && item != nil && strings.EqualFold(mapping.modelLibraryItemID, item.Id)
		entry := remoteModelItem{RemoteModelName: remote.Slug, DisplayName: remote.Slug}
		if hasValidImport {
			entry.ExistingMappingID = &mapping.id
			entry.IsEnabled = mapping.isEnabled
		}
		if item != nil && item.ModelName != remote.Slug {
			entry.ExistingDisplayName = &item.ModelName
		}
		models = append(models, entry)
	}
	writeBare(w, http.StatusOK, fetchModelsResult{
		CatalogNote: "公共模型目录使用缓存；本次仅拉取账号模型",
		Models:      models,
	})
}

// modelRecovery 模型拉取的 401 恢复链；宿主未注入时用额度服务的组件拼装。
func (a *AdminAPI) modelRecovery() *oauthcore.ModelRefetch {
	if a.d.ModelRecovery != nil {
		return a.d.ModelRecovery
	}
	recovery := &oauthcore.ModelRefetch{Writer: a.d.Writer, Reader: a.d.Reader}
	if a.d.Quota != nil {
		recovery.Invalidator = a.d.Quota.Invalidator
		if a.d.Quota.Refresher != nil {
			recovery.Providers = map[string]oauthcore.RefreshProvider{"codex": a.d.Quota.Refresher}
		}
	}
	return recovery
}

type siteMapping struct {
	id, remoteName, modelLibraryItemID string
	isEnabled                          bool
}

func (a *AdminAPI) siteMappings(r *http.Request, siteID string) ([]siteMapping, error) {
	rows, err := a.d.Reader.QueryContext(r.Context(), `SELECT Id, RemoteModelName, ModelLibraryItemId, IsEnabled
		FROM SiteModelMappings WHERE SiteId=? COLLATE NOCASE`, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []siteMapping
	for rows.Next() {
		var m siteMapping
		var enabled int
		if err := rows.Scan(&m.id, &m.remoteName, &m.modelLibraryItemID, &enabled); err != nil {
			return nil, err
		}
		m.isEnabled = enabled != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

// modelItems ModelName 命中远端名、或被现有映射按 Id 引用的模型库条目。
func (a *AdminAPI) modelItems(r *http.Request, remoteModels []RemoteModel, mappings []siteMapping) ([]domain.ModelLibraryItem, error) {
	ids := map[string]bool{}
	for _, m := range mappings {
		if m.modelLibraryItemID != "" && m.modelLibraryItemID != emptyGUID {
			ids[strings.ToLower(m.modelLibraryItemID)] = true
		}
	}
	var args []any
	query := `SELECT Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, CompatibilityProfileId, ClientEmulation,
		ExtraHeadersJson, IsEnabled, CreatedAt FROM ModelLibraryItems WHERE 1=0`
	for _, m := range remoteModels {
		query += ` OR ModelName=?`
		args = append(args, m.Slug)
	}
	for id := range ids {
		query += ` OR Id=? COLLATE NOCASE`
		args = append(args, id)
	}
	rows, err := a.d.Reader.QueryContext(r.Context(), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ModelLibraryItem
	for rows.Next() {
		var item domain.ModelLibraryItem
		var compatibility, extraHeaders sql.NullString
		if err := rows.Scan(&item.Id, &item.ModelName, &item.DisplayName, &item.ModelType, &item.OverrideReasoningEffort,
			&compatibility, &item.ClientEmulation, &extraHeaders, &item.IsEnabled, &item.CreatedAt); err != nil {
			return nil, err
		}
		item.CompatibilityProfileId = nullStrPtr(compatibility)
		item.ExtraHeadersJson = nullStrPtr(extraHeaders)
		out = append(out, item)
	}
	return out, rows.Err()
}

// ---- import / batch apply ----

type importCodexModelsRequest struct {
	Selections []*codexModelSelection `json:"selections"`
}

var importCodexModelsSpec = mvcbind.BodySpec{
	Param:         "request",
	Type:          "AITool.Web.Controllers.Admin.ImportCodexModelsRequest",
	RequiredProps: []mvcbind.PropRef{{Key: "selections", ClrName: "Selections"}},
}

// importSelectedModels 导入选中的账号模型（用户已在前端选择）。
func (a *AdminAPI) importSelectedModels(w http.ResponseWriter, r *http.Request) {
	var req importCodexModelsRequest
	e := mvcbind.NewErrors()
	res := mvcbind.BindBody(r, &req, importCodexModelsSpec)
	id := bindID(e, r)
	if a.bindResult(w, res, e) || !a.featureOn(w, r) {
		return
	}
	acct, err := a.account(r, id)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if acct == nil {
		notFoundMessage(w, "账号不存在")
		return
	}
	// request.Selections.Where(s => s.Selected)：元素为 null 时 NullReferenceException → 500。
	if hasNullSelection(req.Selections) {
		a.internalError(w, errors.New("selections 含 null 元素"))
		return
	}
	models := selectedModels(req.Selections, false)
	if len(models) == 0 {
		badRequestMessage(w, "请至少选择一个模型")
		return
	}
	if err := a.d.Provisioner.UpsertRemoteModels(r.Context(), acct.LinkedSiteId, models); err != nil {
		a.internalError(w, err)
		return
	}
	writeBare(w, http.StatusOK, struct {
		ImportedCount int `json:"importedCount"`
	}{len(models)})
}

type batchApplyModelsRequest struct {
	SourceAccountId string                 `json:"sourceAccountId"`
	Selections      []*codexModelSelection `json:"selections"`
}

var batchApplyModelsSpec = mvcbind.BodySpec{
	Param:         "request",
	Type:          "AITool.Web.Controllers.Admin.BatchApplyCodexModelsRequest",
	RequiredProps: []mvcbind.PropRef{{Key: "selections", ClrName: "Selections"}},
	GuidPaths:     []mvcbind.GuidPath{{Path: "$.sourceAccountId", ClrType: clrGuid}},
}

// batchApplyModels 仅对源账号应用选择；其他账号权限无法从套餐推断，跳过并报告风险。
func (a *AdminAPI) batchApplyModels(w http.ResponseWriter, r *http.Request) {
	var req batchApplyModelsRequest
	if !mvcbind.ReadBody(w, r, &req, batchApplyModelsSpec) {
		return
	}
	if !a.featureOn(w, r) {
		return
	}
	models := selectedModels(req.Selections, true)
	if len(models) == 0 {
		badRequestMessage(w, "请至少选择一个模型")
		return
	}
	// SourceAccountId 缺失即 Guid.Empty（交给供给器判定「源账号不存在」）。
	source, _ := mvcbind.ParseGuid(req.SourceAccountId)
	results, err := a.d.Provisioner.BatchUpsertRemoteModels(r.Context(), source, models)
	if err != nil {
		switch {
		case policyBadRequest(w, err):
		case errors.Is(err, ErrAccountNotFound):
			notFoundMessage(w, "源账号不存在")
		default:
			a.internalError(w, err)
		}
		return
	}
	succeeded, failed := 0, 0
	for _, res := range results {
		if res.Ok {
			succeeded++
		} else {
			failed++
		}
	}
	writeBare(w, http.StatusOK, struct {
		Results   []BatchApplyResult `json:"results"`
		Succeeded int                `json:"succeeded"`
		Failed    int                `json:"failed"`
	}{results, succeeded, failed})
}

func hasNullSelection(selections []*codexModelSelection) bool {
	for _, s := range selections {
		if s == nil {
			return true
		}
	}
	return false
}

// selectedModels 勾选项 → 待导入模型；trim=true 对齐批量端点（名称去空白、远端名不得为空）。
func selectedModels(selections []*codexModelSelection, trim bool) []RemoteModel {
	var out []RemoteModel
	for _, s := range selections {
		if s == nil || !s.Selected {
			continue
		}
		name := derefOr(s.RemoteModelName, "")
		display := derefOr(s.DisplayName, "")
		if trim {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if strings.TrimSpace(display) == "" {
				display = name
			} else {
				display = strings.TrimSpace(display)
			}
		} else if strings.TrimSpace(display) == "" {
			display = name
		}
		out = append(out, RemoteModel{Slug: name, DisplayName: display})
	}
	return out
}

// ---- 额度周期 ----

// decimalValue decimal 的 JSON 字面量（nil → null）。
type decimalValue struct{ text *string }

func decimalValueOf(d *decimal.Decimal) decimalValue {
	if d == nil {
		return decimalValue{}
	}
	return decimalValue{text: strPtr(d.String())}
}
func (d decimalValue) MarshalJSON() ([]byte, error) {
	if d.text == nil {
		return []byte("null"), nil
	}
	return []byte(*d.text), nil
}

type projectionBasisDTO struct {
	ObservedAt       dtoTime      `json:"observedAt"`
	RequestCount     int          `json:"requestCount"`
	TotalTokens      int64        `json:"totalTokens"`
	UnknownCount     int          `json:"unknownCount"`
	EstimatedCostUsd decimalValue `json:"estimatedCostUsd"`
	UnpricedCount    *int         `json:"unpricedCount"`
}

type quotaPeriodDTO struct {
	Id                string              `json:"id"`
	WindowId          string              `json:"windowId"`
	Label             string              `json:"label"`
	StartAt           dtoTime             `json:"startAt"`
	ResetAt           dtoTime             `json:"resetAt"`
	EndAt             dtoTime             `json:"endAt"`
	FirstObservedAt   dtoTime             `json:"firstObservedAt"`
	LastObservedAt    dtoTime             `json:"lastObservedAt"`
	UsedPercent       *float64            `json:"usedPercent"`
	BoundaryUncertain bool                `json:"boundaryUncertain"`
	AggregatedAt      dtoTime             `json:"aggregatedAt"`
	InputTokens       int64               `json:"inputTokens"`
	CachedTokens      int64               `json:"cachedTokens"`
	OutputTokens      int64               `json:"outputTokens"`
	TotalTokens       int64               `json:"totalTokens"`
	RequestCount      int                 `json:"requestCount"`
	SuccessCount      *int                `json:"successCount"`
	LastUsageAt       dtoTime             `json:"lastUsageAt"`
	UnknownCount      int                 `json:"unknownCount"`
	EstimatedCostUsd  decimalValue        `json:"estimatedCostUsd"`
	UnpricedCount     *int                `json:"unpricedCount"`
	ProjectionBasis   *projectionBasisDTO `json:"projectionBasis"`
	HistoryNormalized bool                `json:"historyNormalized"`
	PreviousPeriodId  *string             `json:"previousPeriodId"`
	Models            json.RawMessage     `json:"models"`
	IsCurrent         bool                `json:"isCurrent"`
}

// quotaPeriods 额度观测周期；历史为保存的最后一次汇总，当前周期实时读取调用日志。
func (a *AdminAPI) quotaPeriods(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, _ := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	acct, err := a.account(r, id)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if acct == nil {
		mvcbind.WriteNotFound(w)
		return
	}
	periods, err := listRecentPeriods(r.Context(), a.d.Writer, id, 100)
	if err != nil {
		a.internalError(w, err)
		return
	}
	now := a.now()
	pricer := a.periodPricing(r)
	bases := map[string]*domain.CodexQuotaPeriod{}
	for _, p := range periods {
		if p.EndAt != nil || !p.ResetAt.After(now) {
			continue
		}
		if err := AggregatePeriod(r.Context(), a.d.Writer, p, now, pricer); err != nil {
			a.internalError(w, err)
			return
		}
		snapshot, err := AggregateAtObservation(r.Context(), a.d.Writer, p, now, pricer)
		if err != nil {
			a.internalError(w, err)
			return
		}
		if snapshot != nil {
			bases[p.Id] = snapshot
		}
	}
	values := make([]domain.CodexQuotaPeriod, 0, len(periods))
	for _, p := range periods {
		values = append(values, *p)
	}
	links := PreviousPeriodLinks(values)
	out := make([]quotaPeriodDTO, 0, len(periods))
	for _, p := range periods {
		out = append(out, periodDTOOf(p, bases[p.Id], links, now))
	}
	writeBare(w, http.StatusOK, out)
}

// periodPricing 定价服务（先确保目录已加载，对齐 pricing.GetCatalogAsync）；nil = 不估算成本。
func (a *AdminAPI) periodPricing(r *http.Request) PeriodPricing {
	if a.d.Pricing == nil {
		return nil
	}
	_ = a.d.Pricing.Catalog(r.Context())
	return a.d.Pricing
}

func periodDTOOf(p *domain.CodexQuotaPeriod, basis *domain.CodexQuotaPeriod, links map[string]string, now time.Time) quotaPeriodDTO {
	dto := quotaPeriodDTO{
		Id: p.Id, WindowId: p.WindowId, Label: p.Label,
		StartAt: dtoTimeDb(p.StartAt), ResetAt: dtoTimeDb(p.ResetAt), EndAt: dtoTimePtrDb(p.EndAt),
		FirstObservedAt: dtoTimeDb(p.FirstObservedAt), LastObservedAt: dtoTimeDb(p.LastObservedAt),
		UsedPercent: p.UsedPercent, BoundaryUncertain: p.BoundaryUncertain, AggregatedAt: dtoTimeDb(p.AggregatedAt),
		InputTokens: p.InputTokens, CachedTokens: p.CachedTokens, OutputTokens: p.OutputTokens,
		TotalTokens:  p.InputTokens + p.CachedTokens + p.OutputTokens,
		RequestCount: p.RequestCount, SuccessCount: p.SuccessCount, LastUsageAt: dtoTimePtrDb(p.LastUsageAt),
		UnknownCount: p.UnknownCount, EstimatedCostUsd: decimalValueOf(p.EstimatedCostUsd), UnpricedCount: p.UnpricedCount,
		Models:    modelsJSON(p.ModelsJson),
		IsCurrent: p.EndAt == nil && p.ResetAt.After(now),
	}
	if previous, ok := links[strings.ToLower(p.Id)]; ok {
		dto.HistoryNormalized = true
		dto.PreviousPeriodId = &previous
	}
	if basis != nil {
		dto.ProjectionBasis = &projectionBasisDTO{
			ObservedAt: dtoTimeDb(p.LastObservedAt), RequestCount: basis.RequestCount,
			TotalTokens: basis.InputTokens + basis.CachedTokens + basis.OutputTokens, UnknownCount: basis.UnknownCount,
			EstimatedCostUsd: decimalValueOf(basis.EstimatedCostUsd), UnpricedCount: basis.UnpricedCount,
		}
	}
	return dto
}

// modelsJSON ModelsJson 原样透出；空 → []。
func modelsJSON(raw *string) json.RawMessage {
	if raw == nil || *raw == "" || !json.Valid([]byte(*raw)) {
		return json.RawMessage("[]")
	}
	return json.RawMessage(*raw)
}

type quotaUsageDTO struct {
	InputTokens      int64           `json:"inputTokens"`
	CachedTokens     int64           `json:"cachedTokens"`
	OutputTokens     int64           `json:"outputTokens"`
	TotalTokens      int64           `json:"totalTokens"`
	RequestCount     int             `json:"requestCount"`
	SuccessCount     *int            `json:"successCount"`
	UnknownCount     int             `json:"unknownCount"`
	EstimatedCostUsd decimalValue    `json:"estimatedCostUsd"`
	UnpricedCount    *int            `json:"unpricedCount"`
	Models           json.RawMessage `json:"models"`
}

// quotaUsage 按任意时间范围回查尚保留的调用日志，不推断历史额度边界。
func (a *AdminAPI) quotaUsage(w http.ResponseWriter, r *http.Request) {
	e := mvcbind.NewErrors()
	end := bindTimeQuery(e, r, "end")
	start := bindTimeQuery(e, r, "start")
	if e.Invalid() {
		mvcbind.WriteValidation(w, e)
		return
	}
	if !a.featureOn(w, r) {
		return
	}
	// 缺省值（未绑定到）或非法范围一律 400。
	if start.IsZero() || !end.After(start) || end.Sub(start) > quotaUsageMaxSpread {
		badRequestMessage(w, "请选择不超过 366 天的有效时间范围")
		return
	}
	id, _ := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	acct, err := a.account(r, id)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if acct == nil {
		mvcbind.WriteNotFound(w)
		return
	}
	now := a.now()
	if !start.Before(now) {
		badRequestMessage(w, "开始时间须早于当前时间")
		return
	}
	period := &domain.CodexQuotaPeriod{SiteId: acct.LinkedSiteId, StartAt: domain.NewDbTime(start), ResetAt: domain.NewDbTime(end)}
	if end.Before(now) {
		period.EndAt = dbTimePtr(end)
	} else {
		period.EndAt = dbTimePtr(now)
	}
	if err := AggregatePeriod(r.Context(), a.d.Writer, period, now, a.periodPricing(r)); err != nil {
		a.internalError(w, err)
		return
	}
	writeBare(w, http.StatusOK, quotaUsageDTO{
		InputTokens: period.InputTokens, CachedTokens: period.CachedTokens, OutputTokens: period.OutputTokens,
		TotalTokens:  period.InputTokens + period.CachedTokens + period.OutputTokens,
		RequestCount: period.RequestCount, SuccessCount: period.SuccessCount, UnknownCount: period.UnknownCount,
		EstimatedCostUsd: decimalValueOf(period.EstimatedCostUsd), UnpricedCount: period.UnpricedCount,
		Models: modelsJSON(period.ModelsJson),
	})
}
