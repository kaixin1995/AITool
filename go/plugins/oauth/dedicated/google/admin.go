package google

// Google 账号（Antigravity）管理接口（对齐 .NET GoogleAccountsApiController，前缀 /api/admin/google-accounts）：
// OAuth 登录（粘贴回调 URL）、凭证导入、额度查询、启停、编辑、删除与模型拉取。
//
// 该控制器**没有** [ApiController]：模型绑定失败不自动 400——
//   - 非空 [FromBody] 参数：Content-Type 非 JSON（含缺失）→ 415 空体；空体 / 畸形 JSON → 模型为 null，动作照常执行；
//   - 可空 [FromBody] 参数：空体 → null；带体但非 JSON → 415 空体；
//   - Guid 路由参数解析失败 → Guid.Empty（动作内按「账号不存在」处理）。
// 功能总开关（ServiceFilter）关闭时 404 {"message":"OAuth 账号功能未启用"}；未处理异常 500 {"message":"服务器内部异常"}。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/decimal"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// AdminRoutePrefix 管理接口路由前缀。
const AdminRoutePrefix = "/api/admin/google-accounts"

const (
	sessionTTL          = 10 * time.Minute
	persistTimeout      = 30 * time.Second
	fetchModelsLead     = 2 * time.Minute
	importRequestLimit  = 10 * 1024 * 1024
	quotaUsageMaxSpread = 366 * 24 * time.Hour
)

// AdminDeps 管理端点依赖。
type AdminDeps struct {
	Writer *sql.DB
	Reader *sql.DB
	OAuth  *OAuthClient
	// ModelFetcher 共享模型拉取器（nil = 按默认构造）。
	ModelFetcher *ModelFetcher
	Provisioner  *Provisioner
	Quota        *QuotaService
	Refresher    *CredentialRefresher
	// ModelRecovery 模型拉取的 401 恢复链（对齐 ModelCredentialRecovery.FetchAsync）。
	ModelRecovery *oauthcore.ModelRefetch
	// Invalidator 凭据失效服务。
	Invalidator *oauthcore.InvalidationService
	// Pricing 额度周期成本估算（可空）。
	Pricing *pricing.Service
	// Network 账号 / 操作级出口网络绑定（可空 = 不绑定）。
	Network netpolicy.BoundClientFactory
	// Operations 登录 / 导入的操作级网络上下文构造方（nil = 策略服务不可用）。
	Operations netpolicy.OperationPreparer
	// FeatureEnabled OAuth 功能总开关（false → 全部 404）。
	FeatureEnabled func(ctx context.Context) (bool, error)
	Now            func() time.Time
	Logger         interface {
		Error(msg string, args ...any)
		Warn(msg string, args ...any)
	}
}

// AdminAPI Google 账号管理端点。
type AdminAPI struct {
	d        AdminDeps
	mu       sync.Mutex
	sessions map[string]oauthSession
}

// oauthSession 登录会话（state → 会话，TTL 10min）。
type oauthSession struct {
	state               string
	accountKind         string
	expiresAt           time.Time
	network             netpolicy.NetworkOperationContext
	updateNetworkPolicy bool
	credentialsAtStart  map[string]CredentialVersion
}

// NewAdminAPI 创建管理端点。
func NewAdminAPI(d AdminDeps) *AdminAPI {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &AdminAPI{d: d, sessions: map[string]oauthSession{}}
}

// Mount 注册端点。
func (a *AdminAPI) Mount(r chi.Router) {
	r.Post("/start-oauth", a.startOAuth)
	r.Post("/complete-oauth", a.completeOAuth)
	r.Post("/import-credential", a.importCredential)
	r.Get("/accounts", a.listAccounts)
	r.Post("/accounts/{id}/refresh-quota", a.refreshQuota)
	r.Post("/accounts/{id}/toggle", a.toggle)
	r.Delete("/accounts/{id}", a.deleteAccount)
	r.Put("/accounts/{id}", a.updateAccount)
	r.Get("/accounts/{id}/fetch-models", a.fetchModels)
	r.Post("/accounts/{id}/import-selected-models", a.importSelectedModels)
	r.Post("/accounts/batch-apply-models", a.batchApplyModels)
	r.Get("/accounts/{id}/quota-periods", a.quotaPeriods)
	r.Get("/accounts/{id}/quota-usage", a.quotaUsage)
}

// ---- 守卫与绑定 ----

func (a *AdminAPI) featureOn(w http.ResponseWriter, r *http.Request) bool {
	if a.d.FeatureEnabled == nil {
		return true
	}
	enabled, err := a.d.FeatureEnabled(r.Context())
	if err != nil {
		a.internalError(w, err)
		return false
	}
	if !enabled {
		writeBare(w, http.StatusNotFound, bareMessage{"OAuth 账号功能未启用"})
		return false
	}
	return true
}

func (a *AdminAPI) internalError(w http.ResponseWriter, err error) {
	a.d.Logger.Error("未处理异常", "scope", "google-admin", "error", err)
	mvcbind.WriteInternalError(w)
}

func (a *AdminAPI) now() time.Time { return a.d.Now() }

func hasJSONContentType(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return false
	}
	mediaType = strings.ToLower(mediaType)
	return mediaType == "application/json" || mediaType == "text/json" ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
}

// bindRequired 非空 [FromBody] 参数：Content-Type 非 JSON（含缺失）→ 415 空体（已写出响应，返回 false）；
// 否则读取请求体，空体 / 畸形 JSON → 模型为 null（返回 isNull=true）。
func bindRequired(w http.ResponseWriter, r *http.Request, dest any) (isNull, ok bool) {
	if !hasJSONContentType(r) {
		mvcbind.WriteUnsupportedMediaTypeEmpty(w)
		return false, false
	}
	res := mvcbind.BindPlain(r, dest)
	return res.Null, true
}

// bindNullable 可空 [FromBody] 参数：空体 → null；带体但 Content-Type 非 JSON → 415 空体。
func bindNullable(w http.ResponseWriter, r *http.Request, dest any) (isNull, ok bool) {
	hasBody := r.ContentLength != 0 || r.Header.Get("Transfer-Encoding") != ""
	if !hasBody {
		return true, true
	}
	if !hasJSONContentType(r) {
		mvcbind.WriteUnsupportedMediaTypeEmpty(w)
		return false, false
	}
	res := mvcbind.BindPlain(r, dest)
	return res.Null, true
}

// queryValue 查询参数（键忽略大小写）。
func queryValue(r *http.Request, name string) (string, bool) {
	for key, values := range r.URL.Query() {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0], true
		}
	}
	return "", false
}

// ---- 响应辅助 ----

type bareMessage struct {
	Message string `json:"message"`
}

type bareCodeMessage struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeBare(w http.ResponseWriter, status int, v any) {
	mvcbind.WriteJSON(w, status, mvcbind.JSONContentType, v)
}

func policyBadRequest(w http.ResponseWriter, err error) bool {
	var pe *netpolicy.PolicyError
	if errors.As(err, &pe) {
		writeBare(w, http.StatusBadRequest, bareCodeMessage{Code: pe.Code, Message: pe.Message})
		return true
	}
	return false
}

func policyCode(err error) *string {
	var pe *netpolicy.PolicyError
	if errors.As(err, &pe) {
		return strPtr(pe.Code)
	}
	return nil
}

func accountIDParam(r *http.Request) string { return mvcbind.ParseGuidOrEmpty(chi.URLParam(r, "id")) }

// stjTime System.Text.Json 的 DateTimeOffset? 形态（nil → null）。
type stjTime struct{ t *time.Time }

func stjTimeDb(t *domain.DbTime) stjTime {
	if t == nil {
		return stjTime{}
	}
	v := t.Time
	return stjTime{&v}
}

func stjTimePtr(t *time.Time) stjTime { return stjTime{t} }

func (t stjTime) MarshalJSON() ([]byte, error) {
	if t.t == nil {
		return []byte("null"), nil
	}
	return []byte(strconv.Quote(domain.FormatDbTimeJSON(*t.t))), nil
}

// ---- DTO ----

type summaryWindow struct {
	ID          string  `json:"id"`
	Label       string  `json:"label"`
	UsedPercent float64 `json:"usedPercent"`
	ResetLabel  string  `json:"resetLabel"`
}

type accountSummary struct {
	ID                 string          `json:"id"`
	DisplayName        string          `json:"displayName"`
	Email              *string         `json:"email"`
	AccountKind        string          `json:"accountKind"`
	ProjectID          *string         `json:"projectId"`
	SubscriptionTier   *string         `json:"subscriptionTier"`
	CreditAmount       *int            `json:"creditAmount"`
	LinkedSiteID       string          `json:"linkedSiteId"`
	IsEnabled          bool            `json:"isEnabled"`
	DisabledByUpstream bool            `json:"disabledByUpstream"`
	RequiresReauth     bool            `json:"requiresReauth"`
	IsQuotaCooling     bool            `json:"isQuotaCooling"`
	QuotaCoolingUntil  stjTime         `json:"quotaCoolingUntil"`
	SelectedModels     []string        `json:"selectedModels"`
	Windows            []summaryWindow `json:"windows"`
	LastQuotaCheckedAt stjTime         `json:"lastQuotaCheckedAt"`
	TokenExpiresAt     stjTime         `json:"tokenExpiresAt"`
	CreatedAt          stjTime         `json:"createdAt"`
	Message            *string         `json:"message"`
}

// summary 对齐 ToSummary：selectedModels 去空白 / 去重（忽略大小写）/ 排序；windows 直接透出解析层两桶。
func (a *AdminAPI) summary(acct *domain.GoogleAccount, message *string, selectedModels []string) accountSummary {
	names := make([]string, 0, len(selectedModels))
	seen := map[string]bool{}
	for _, n := range selectedModels {
		if strings.TrimSpace(n) == "" || seen[strings.ToLower(n)] {
			continue
		}
		seen[strings.ToLower(n)] = true
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool { return strings.ToLower(names[i]) < strings.ToLower(names[j]) })
	s := accountSummary{
		ID: acct.Id, DisplayName: acct.DisplayName, Email: acct.Email, AccountKind: acct.AccountKind, ProjectID: acct.ProjectId,
		SubscriptionTier: acct.SubscriptionTier, CreditAmount: acct.CreditAmount, LinkedSiteID: acct.LinkedSiteId, IsEnabled: acct.IsEnabled,
		DisabledByUpstream: acct.DisabledByUpstream, RequiresReauth: acct.RequiresReauth, IsQuotaCooling: acct.IsQuotaCooling,
		QuotaCoolingUntil: stjTimeDb(acct.QuotaCoolingUntil), SelectedModels: names,
		LastQuotaCheckedAt: stjTimeDb(acct.LastQuotaCheckedAt), TokenExpiresAt: stjTimeDb(acct.TokenExpiresAt),
		CreatedAt: stjTimeDb(&acct.CreatedAt), Message: message,
	}
	if !isEmptyPtr(acct.LastQuotaRawJson) {
		if parsed := Parse(deref(acct.LastQuotaRawJson)); parsed != nil {
			s.Windows = make([]summaryWindow, 0, len(parsed))
			for _, w := range parsed {
				s.Windows = append(s.Windows, summaryWindow{ID: w.Id, Label: w.Label, UsedPercent: w.UsedPercent, ResetLabel: w.ResetLabel})
			}
		}
	}
	return s
}

// AccountQuotaSnapshot 的 JSON 形态。
type quotaSnapshotDTO struct {
	Success              bool             `json:"success"`
	Error                *string          `json:"error"`
	UpstreamUnauthorized bool             `json:"upstreamUnauthorized"`
	PlanType             *string          `json:"planType"`
	RawJson              *string          `json:"rawJson"`
	CheckedAt            stjTime          `json:"checkedAt"`
	Windows              []quotaWindowDTO `json:"windows"`
}

type quotaWindowDTO struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	UsedPercent        *float64 `json:"usedPercent"`
	ResetLabel         string   `json:"resetLabel"`
	ResetAtUtc         stjTime  `json:"resetAtUtc"`
	LimitWindowSeconds *float64 `json:"limitWindowSeconds"`
}

func quotaSnapshotOf(info *QuotaInfo) quotaSnapshotDTO {
	dto := quotaSnapshotDTO{Success: info.Success, UpstreamUnauthorized: info.UpstreamUnauthorized, PlanType: info.PlanType,
		Error: info.Error, CheckedAt: stjTimePtr(&info.CheckedAt), Windows: []quotaWindowDTO{}}
	if info.RawJson != "" {
		dto.RawJson = strPtr(info.RawJson)
	}
	for _, w := range info.Windows {
		used := w.UsedPercent
		dto.Windows = append(dto.Windows, quotaWindowDTO{ID: w.ID, Label: w.Label, UsedPercent: &used, ResetLabel: w.ResetLabel,
			ResetAtUtc: stjTimePtr(w.ResetAtUtc), LimitWindowSeconds: w.LimitWindowSeconds})
	}
	return dto
}

// ---- 账号加载 ----

func (a *AdminAPI) account(r *http.Request, id string) (*domain.GoogleAccount, error) {
	return loadAccount(r.Context(), a.d.Reader, id)
}

// selectedModelsForSite 站点已启用映射的远端模型名（去空白、去重，忽略大小写；保留库内顺序）。
func (a *AdminAPI) selectedModelsForSite(ctx context.Context, siteID string) []string {
	rows, err := a.d.Reader.QueryContext(ctx, `SELECT RemoteModelName FROM SiteModelMappings WHERE SiteId=? COLLATE NOCASE AND IsEnabled=1`, siteID)
	if err != nil {
		return []string{}
	}
	defer rows.Close()
	return distinctRemoteNames(rows, false)
}

func distinctRemoteNames(rows *sql.Rows, sorted bool) []string {
	seen := map[string]bool{}
	out := []string{}
	for rows.Next() {
		var name sql.NullString
		if rows.Scan(&name) != nil || !name.Valid || strings.TrimSpace(name.String) == "" {
			continue
		}
		if seen[strings.ToLower(name.String)] {
			continue
		}
		seen[strings.ToLower(name.String)] = true
		out = append(out, name.String)
	}
	if sorted {
		sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
	}
	return out
}

// ---- start-oauth ----

type startOAuthRequest struct {
	NetworkSelection *netpolicy.AccountNetworkSelection `json:"networkSelection"`
	Kind             *string                            `json:"kind"`
}

func (a *AdminAPI) startOAuth(w http.ResponseWriter, r *http.Request) {
	// EmptyBodyBehavior.Allow：空体 / 畸形 JSON → null。
	var req *startOAuthRequest
	isNull, ok := bindNullable(w, r, &req)
	if !ok {
		return
	}
	if isNull || req == nil {
		req = nil
	}
	if !a.featureOn(w, r) {
		return
	}
	a.cleanupExpiredSessions()
	var selection *netpolicy.AccountNetworkSelection
	kind := ""
	if req != nil {
		selection = req.NetworkSelection
		if req.Kind != nil {
			kind = *req.Kind
		}
	}
	operation, err := netpolicy.PrepareOperation(r.Context(), a.d.Operations, selection)
	if err != nil {
		if !policyBadRequest(w, err) {
			a.internalError(w, err)
		}
		return
	}
	kind = NormalizeKind(kind)
	oauth := a.oauthFor(operation, "login-start")
	session := oauth.CreateSession()
	authorizeURL := oauth.BuildAuthorizeURL(kind, session)
	credentialsAtStart := map[string]CredentialVersion{}
	accounts, err := (&Provisioner{Reader: a.d.Reader}).listAccounts(r.Context(), a.d.Reader)
	if err != nil {
		a.internalError(w, err)
		return
	}
	for _, acct := range accounts {
		credentialsAtStart[strings.ToLower(acct.Id)] = CredentialVersion{AccessToken: acct.AccessToken, RefreshToken: acct.RefreshToken,
			LastRefreshAt: dbTimePtr(acct.LastRefreshAt)}
	}
	a.mu.Lock()
	a.sessions[session.State] = oauthSession{state: session.State, accountKind: kind, expiresAt: a.now().Add(sessionTTL),
		network: operation, updateNetworkPolicy: selection != nil, credentialsAtStart: credentialsAtStart}
	a.mu.Unlock()
	writeBare(w, http.StatusOK, struct {
		URL   string `json:"url"`
		State string `json:"state"`
		Kind  string `json:"kind"`
	}{authorizeURL, session.State, kind})
}

func (a *AdminAPI) cleanupExpiredSessions() {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, v := range a.sessions {
		if v.expiresAt.Before(now) {
			delete(a.sessions, k)
		}
	}
}

// ---- complete-oauth ----

type completeOAuthRequest struct {
	CallbackURL *string `json:"callbackUrl"`
	DisplayName *string `json:"displayName"`
}

func (a *AdminAPI) completeOAuth(w http.ResponseWriter, r *http.Request) {
	var req *completeOAuthRequest
	isNull, ok := bindRequired(w, r, &req)
	if !ok {
		return
	}
	if isNull {
		req = nil
	}
	if !a.featureOn(w, r) {
		return
	}
	if req == nil || isBlankPtr(req.CallbackURL) {
		writeBare(w, http.StatusBadRequest, bareMessage{"回调 URL 不能为空"})
		return
	}
	u, err := url.Parse(*req.CallbackURL)
	if err != nil {
		writeBare(w, http.StatusBadRequest, bareMessage{"回调 URL 格式无法解析"})
		return
	}
	query, _ := url.ParseQuery(u.RawQuery)
	code, state := query.Get("code"), query.Get("state")
	if code == "" || state == "" {
		writeBare(w, http.StatusBadRequest, bareMessage{"回调 URL 缺少 code 或 state"})
		return
	}
	a.mu.Lock()
	session, found := a.sessions[state]
	delete(a.sessions, state)
	a.mu.Unlock()
	if !found {
		writeBare(w, http.StatusBadRequest, bareMessage{"state 无效或已过期（10 分钟），请重新开始登录"})
		return
	}
	if session.expiresAt.Before(a.now()) {
		writeBare(w, http.StatusBadRequest, bareMessage{"state 已过期，请重新开始登录"})
		return
	}
	tokens, err := a.oauthFor(session.network, "login-exchange").ExchangeCode(r.Context(), session.accountKind, code)
	if err != nil {
		a.d.Logger.Warn("Google OAuth code exchange failed", "error", err)
		writeBare(w, http.StatusBadRequest, bareMessage{"授权码交换失败：" + err.Error()})
		return
	}
	var displayName *string
	if req != nil {
		displayName = req.DisplayName
	}
	input, err := a.buildProvisionInput(r.Context(), session.accountKind, tokens, displayName, nil, &session.network)
	if err != nil {
		if policyBadRequest(w, err) {
			return
		}
		a.internalError(w, err)
		return
	}
	account, err := a.d.Provisioner.ProvisionFromTokens(r.Context(), input, ProvisionOptions{Operation: &session.network,
		UpdateNetworkPolicy: session.updateNetworkPolicy, CredentialsBeforeExchange: session.credentialsAtStart})
	if err != nil {
		if policyBadRequest(w, err) {
			return
		}
		a.internalError(w, err)
		return
	}
	writeBare(w, http.StatusOK, a.summary(account, nil, nil))
}

// oauthFor 操作级绑定的 OAuth 客户端（未配置网络绑定时走共享客户端）。
func (a *AdminAPI) oauthFor(op netpolicy.NetworkOperationContext, purpose string) *OAuthClient {
	if a.d.Network != nil {
		return a.d.OAuth.WithTransport(a.d.Network.NewOperationRoundTripper(op, purpose), persistTimeout)
	}
	return a.d.OAuth
}

func (a *AdminAPI) modelFetcherForAccount(accountID, purpose string) *ModelFetcher {
	base := a.d.ModelFetcher
	if base == nil {
		base = &ModelFetcher{}
	}
	if a.d.Network == nil {
		return base
	}
	timeout := persistTimeout
	if base.Timeout > 0 {
		timeout = base.Timeout
	} else if base.HTTP != nil && base.HTTP.Timeout > 0 {
		timeout = base.HTTP.Timeout
	}
	rt := a.d.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: accountID}, purpose)
	return &ModelFetcher{
		HTTP:     &http.Client{Transport: rt, Timeout: timeout},
		Profiles: base.Profiles,
		Endpoint: base.Endpoint,
		Timeout:  base.Timeout,
	}
}

// buildProvisionInput 对齐 BuildProvisionInputAsync：经 loadCodeAssist 探测项目 / tier / 积分，经 userinfo 取邮箱。
func (a *AdminAPI) buildProvisionInput(ctx context.Context, accountKind string, tokens *TokenSet, displayName, projectId *string,
	operation *netpolicy.NetworkOperationContext) (ProvisionInput, error) {
	kind := NormalizeKind(accountKind)
	var op netpolicy.NetworkOperationContext
	if operation != nil {
		op = *operation
	}
	oauth := a.oauthFor(op, "account-metadata")
	profile := oauth.LoadCodeAssistProfile(ctx, kind, tokens.AccessToken)
	if isEmptyPtr(projectId) {
		projectId = profile.ProjectID
	}
	email := oauth.GetUserEmail(ctx, tokens.AccessToken)
	name := displayName
	if isBlankPtr(name) {
		if email != nil {
			name = email
		} else {
			name = strPtr(kind + " 账号")
		}
	}
	return ProvisionInput{
		AccountKind: kind, DisplayName: name, Email: email, ProjectID: projectId, SubscriptionTier: profile.Tier,
		CreditAmount: profile.CreditAmount, AccessToken: tokens.AccessToken, RefreshToken: tokens.RefreshToken,
		TokenExpiresAt: tokens.ExpiresAt(a.now()),
	}, nil
}

// ---- import-credential ----

type importFailure struct {
	FileName             string  `json:"fileName"`
	Error                string  `json:"error"`
	Code                 *string `json:"code"`
	CredentialsUpdated   bool    `json:"credentialsUpdated"`
	NetworkPolicyUpdated bool    `json:"networkPolicyUpdated"`
}

// importCredential 导入 gcli2api 凭证 JSON（multipart 多文件 或 raw body 单文件；kind 指定接入方式）。
func (a *AdminAPI) importCredential(w http.ResponseWriter, r *http.Request) {
	networkMode, modeOK := queryInt(r, "networkMode")
	proxyProfileID, profileOK := queryGuidPtr(r, "proxyProfileId")
	if !modeOK || !profileOK {
		// 无 [ApiController]：查询参数绑定失败取 null，不报错。
		networkMode, proxyProfileID = nil, nil
	}
	if !a.featureOn(w, r) {
		return
	}
	selection, err := netpolicy.ImportSelection(networkMode, proxyProfileID)
	if err != nil {
		policyBadRequest(w, err)
		return
	}
	importOperation, err := netpolicy.PrepareOperation(r.Context(), a.d.Operations, selection)
	if err != nil {
		if !policyBadRequest(w, err) {
			a.internalError(w, err)
		}
		return
	}
	kind := NormalizeKind("")
	if k, ok := queryValue(r, "kind"); ok {
		kind = NormalizeKind(k)
	}
	name, _ := queryValue(r, "name")
	files := a.readImportFiles(w, r, name)
	if files == nil {
		return
	}
	summaries := []accountSummary{}
	failures := []importFailure{}
	for _, file := range files {
		credentialsUpdated, unknownRefreshCompleted := false, false
		err := func() error {
			refreshToken := extractCredentialField(file.content, "refresh_token")
			if isBlankPtr(refreshToken) {
				return &importMessage{"凭证缺少 refresh_token 字段"}
			}
			// File-provided identity is untrusted. An unknown token can only be sent
			// through the explicitly selected, frozen operation and must prove its identity.
			matches, err := accountsByRefreshToken(r.Context(), a.d.Reader, *refreshToken)
			if err != nil {
				return err
			}
			if len(matches) > 1 {
				return policyError("account_identity_required", "Google account identity is ambiguous.")
			}
			if len(matches) == 0 {
				if selection == nil {
					return policyError("network_selection_required", "An explicit network selection is required for an unknown credential.")
				}
				unknownTokens, err := a.refreshWithSafety(r.Context(), kind, *refreshToken, importOperation, "credential-import")
				if err != nil {
					return err
				}
				unknownRefreshCompleted = true
				unknownTokens = withRefreshFallback(unknownTokens, *refreshToken)
				if isBlank(unknownTokens.AccessToken) {
					return policyError("account_identity_required", "Unable to verify Google account identity.")
				}
				if err := a.d.Provisioner.ValidateImportOperation(r.Context(), &importOperation); err != nil {
					return err
				}
				unknownInput, err := a.buildProvisionInput(r.Context(), kind, unknownTokens, strPtr(name), extractCredentialField(file.content, "project_id"), &importOperation)
				if err != nil {
					return err
				}
				if isBlankPtr(unknownInput.Email) {
					return policyError("account_identity_required", "Unable to verify Google account identity.")
				}
				imported, err := a.d.Provisioner.ProvisionFromTokens(r.Context(), unknownInput, ProvisionOptions{Operation: &importOperation,
					UpdateNetworkPolicy: true, UnknownImportRefreshToken: refreshToken})
				if err != nil {
					return err
				}
				summaries = append(summaries, a.summary(imported, nil, nil))
				return nil
			}
			existing := matches[0]
			importedRefreshToken := *refreshToken
			operation := importOperation
			if selection == nil {
				operation.Account = &netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: existing.Id}
			}
			release, err := LockCredentials(r.Context(), existing.Id)
			if err != nil {
				return err
			}
			defer release()
			current, err := loadAccount(r.Context(), a.d.Reader, existing.Id)
			if err != nil {
				return err
			}
			if current == nil {
				return ErrAccountGone
			}
			// Recheck identity under the canonical lock: a waiting import of the stored token must use the replacement
			// if a concurrent refresh already rotated it.
			if isBlankPtr(current.RefreshToken) {
				return errPlain("Google account has no refresh_token.")
			}
			refreshToken = current.RefreshToken
			conflicts, err := refreshTokenConflicts(r.Context(), a.d.Reader, existing.Id, *refreshToken, importedRefreshToken)
			if err != nil {
				return err
			}
			if conflicts {
				return policyError("account_identity_required", "Google account identity is ambiguous.")
			}
			refreshKind := current.AccountKind
			tokens, err := a.refreshWithSafety(r.Context(), refreshKind, *refreshToken, operation, "credential-import")
			if err != nil {
				return err
			}
			tokens = withRefreshFallback(tokens, *refreshToken)
			if _, err := a.d.Provisioner.PersistImportedRotation(r.Context(), existing.Id, tokens); err != nil {
				return err
			}
			credentialsUpdated = true
			// A policy failure cannot roll back the consumed token's replacement.
			if err := a.d.Provisioner.ValidateImportOperation(r.Context(), &operation); err != nil {
				return err
			}
			projectId := extractCredentialField(file.content, "project_id")
			input, err := a.buildProvisionInput(r.Context(), refreshKind, tokens, strPtr(name), projectId, &operation)
			if err != nil {
				return err
			}
			publication := operation
			publication.Account = &netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: existing.Id}
			account, err := a.d.Provisioner.ProvisionFromTokens(r.Context(), input, ProvisionOptions{Operation: &publication,
				UpdateNetworkPolicy: selection != nil, CredentialsLocked: true})
			if err != nil {
				return err
			}
			summaries = append(summaries, a.summary(account, nil, nil))
			return nil
		}()
		if err != nil {
			message := "Google 凭证导入失败，请检查凭证、账号身份和网络设置。"
			var direct *importMessage
			if errors.As(err, &direct) {
				message = direct.message
			} else if code := policyCode(err); code != nil && *code == "network_selection_required" {
				message = "An explicit network selection is required for an unknown credential."
			} else if unknownRefreshCompleted {
				message = "Google 凭证导入失败；刷新令牌可能已轮换，如凭证失效请重新授权。"
			}
			failures = append(failures, importFailure{FileName: file.name, Error: message, Code: policyCode(err), CredentialsUpdated: credentialsUpdated})
		}
	}
	if len(failures) > 0 {
		writeBare(w, http.StatusMultiStatus, struct {
			Successes []accountSummary `json:"successes"`
			Failures  []importFailure  `json:"failures"`
		}{summaries, failures})
		return
	}
	writeBare(w, http.StatusOK, struct {
		Successes []accountSummary `json:"successes"`
	}{summaries})
}

// errPlain 普通业务失败（消息对齐 InvalidOperationException 文案，进入通用导入失败提示）。
type errPlain string

func (e errPlain) Error() string { return string(e) }

// importMessage 直接写入失败列表的文案（不经通用提示包装）。
type importMessage struct{ message string }

func (e *importMessage) Error() string { return e.message }

// refreshWithSafety 刷新令牌：刷新一旦开始，取消不得丢弃已成功轮换的凭证（独立 30s 超时）。
func (a *AdminAPI) refreshWithSafety(ctx context.Context, kind, refreshToken string, op netpolicy.NetworkOperationContext, purpose string) (*TokenSet, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	safety, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	return a.oauthFor(op, purpose).RefreshToken(safety, kind, refreshToken)
}

func withRefreshFallback(tokens *TokenSet, fallback string) *TokenSet {
	if tokens == nil || !isBlankPtr(tokens.RefreshToken) {
		return tokens
	}
	if isBlankPtr(tokens.RefreshToken) {
		tokens.RefreshToken = strPtr(fallback)
	}
	return tokens
}

func refreshTokenConflicts(ctx context.Context, q dbQuerier, excludeID, refreshToken, importedRefreshToken string) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT 1 FROM GoogleAccounts WHERE Id<>? COLLATE NOCASE AND (RefreshToken=? OR RefreshToken=?) LIMIT 1`,
		excludeID, storage.SealText(refreshToken), storage.SealText(importedRefreshToken))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}

func extractCredentialField(body, field string) *string {
	var root map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &root) != nil || root == nil {
		return nil
	}
	raw, ok := root[field]
	if !ok || !strings.HasPrefix(strings.TrimSpace(string(raw)), `"`) {
		return nil
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return strPtr(value)
}

type importFile struct {
	name    string
	content string
}

// readImportFiles multipart 多文件 或 raw body 单文件（文件名 name ?? "credential.json"）；nil = 已写出错误响应。
func (a *AdminAPI) readImportFiles(w http.ResponseWriter, r *http.Request, name string) []importFile {
	r.Body = http.MaxBytesReader(w, r.Body, importRequestLimit)
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err == nil && strings.HasPrefix(mediaType, "multipart/") {
		reader, err := r.MultipartReader()
		if err != nil {
			a.internalError(w, err)
			return nil
		}
		var files []importFile
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				a.internalError(w, err)
				return nil
			}
			if part.FileName() == "" {
				_ = part.Close()
				continue
			}
			content, err := io.ReadAll(io.LimitReader(part, importRequestLimit+1))
			_ = part.Close()
			if err != nil || len(content) > importRequestLimit {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return nil
			}
			files = append(files, importFile{name: part.FileName(), content: trimBOM(content)})
		}
		if len(files) > 0 {
			return files
		}
		return []importFile{{name: nameOrDefault(name), content: ""}}
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return nil
		}
		a.internalError(w, err)
		return nil
	}
	return []importFile{{name: nameOrDefault(name), content: trimBOM(body)}}
}

func nameOrDefault(name string) string {
	if name == "" {
		return "credential.json"
	}
	return name
}

// trimBOM StreamReader 默认按 BOM 探测编码（UTF-8 BOM 被吃掉）。
func trimBOM(b []byte) string { return strings.TrimPrefix(string(b), "\xEF\xBB\xBF") }

func queryInt(r *http.Request, name string) (*int, bool) {
	raw, ok := queryValue(r, name)
	if !ok {
		return nil, true
	}
	if strings.TrimSpace(raw) == "" {
		return nil, true
	}
	n, valid := mvcbind.ParseInt32(raw)
	if !valid {
		// 无 [ApiController]：绑定失败取 null。
		return nil, true
	}
	return &n, true
}

func queryGuidPtr(r *http.Request, name string) (*string, bool) {
	raw, ok := queryValue(r, name)
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, true
	}
	id, valid := mvcbind.ParseGuid(raw)
	if !valid {
		return nil, true
	}
	return &id, true
}

// ---- accounts ----

// listAccounts 列出全部 Google 账号（含状态 / 额度缓存字段与已选模型）。
func (a *AdminAPI) listAccounts(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	rows, err := a.d.Reader.QueryContext(r.Context(), accountColumnsSQL+` ORDER BY CreatedAt DESC`)
	if err != nil {
		a.internalError(w, err)
		return
	}
	accounts, err := collectAccounts(rows)
	if err != nil {
		a.internalError(w, err)
		return
	}
	selected := map[string][]string{}
	siteIDs := map[string]bool{}
	for _, acct := range accounts {
		siteIDs[strings.ToLower(acct.LinkedSiteId)] = true
	}
	if len(siteIDs) > 0 {
		args := make([]any, 0, len(siteIDs))
		query := `SELECT SiteId, RemoteModelName FROM SiteModelMappings WHERE IsEnabled=1 AND (1=0`
		for id := range siteIDs {
			query += ` OR SiteId=? COLLATE NOCASE`
			args = append(args, id)
		}
		query += `)`
		mappingRows, err := a.d.Reader.QueryContext(r.Context(), query, args...)
		if err != nil {
			a.internalError(w, err)
			return
		}
		for mappingRows.Next() {
			var siteID string
			var remote sql.NullString
			if err := mappingRows.Scan(&siteID, &remote); err != nil {
				mappingRows.Close()
				a.internalError(w, err)
				return
			}
			if !remote.Valid || strings.TrimSpace(remote.String) == "" {
				continue
			}
			siteKey := strings.ToLower(siteID)
			selected[siteKey] = append(selected[siteKey], remote.String)
		}
		mappingRows.Close()
	}
	out := make([]accountSummary, 0, len(accounts))
	for _, acct := range accounts {
		names := selected[strings.ToLower(acct.LinkedSiteId)]
		seen := map[string]bool{}
		uniq := []string{}
		for _, n := range names {
			if seen[strings.ToLower(n)] {
				continue
			}
			seen[strings.ToLower(n)] = true
			uniq = append(uniq, n)
		}
		sort.Slice(uniq, func(i, j int) bool { return strings.ToLower(uniq[i]) < strings.ToLower(uniq[j]) })
		out = append(out, a.summary(acct, nil, uniq))
	}
	writeBare(w, http.StatusOK, out)
}

// refreshQuota 查询指定账号额度（forceRefresh 穿透 30s 缓存）。
func (a *AdminAPI) refreshQuota(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	account, err := a.account(r, accountIDParam(r))
	if err != nil {
		a.internalError(w, err)
		return
	}
	if account == nil {
		writeBare(w, http.StatusNotFound, bareMessage{"账号不存在"})
		return
	}
	info, err := a.d.Quota.Query(r.Context(), account, true)
	if err != nil {
		a.internalError(w, err)
		return
	}
	writeBare(w, http.StatusOK, quotaSnapshotOf(info))
}

// toggle 启停账号（同步隐藏 Site 并失效缓存）。
func (a *AdminAPI) toggle(w http.ResponseWriter, r *http.Request) {
	var req *toggleRequest
	isNull, ok := bindNullable(w, r, &req)
	if !ok {
		return
	}
	if isNull {
		req = nil
	}
	if !a.featureOn(w, r) {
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
	if _, err := tx.ExecContext(r.Context(), `UPDATE GoogleAccounts SET IsEnabled=IsEnabled WHERE 1=0`); err != nil {
		a.internalError(w, err)
		return
	}
	account, err := loadAccount(r.Context(), tx, accountIDParam(r))
	if err != nil {
		a.internalError(w, err)
		return
	}
	if account == nil {
		_ = tx.Commit()
		committed = true
		writeBare(w, http.StatusNotFound, bareMessage{"账号不存在"})
		return
	}
	enabled := !account.IsEnabled
	if req != nil && req.Enabled != nil {
		enabled = *req.Enabled
	}
	account.ManuallyDisabled = !enabled
	account.IsEnabled = enabled && !account.RequiresReauth && !account.DisabledByFeatureToggle && !account.IsQuotaCooling
	if enabled && !account.RequiresReauth {
		account.DisabledByUpstream = false
	}
	if _, err := tx.ExecContext(r.Context(), `UPDATE GoogleAccounts SET IsEnabled=?, ManuallyDisabled=?, DisabledByUpstream=? WHERE Id=? COLLATE NOCASE`,
		boolToInt(account.IsEnabled), boolToInt(account.ManuallyDisabled), boolToInt(account.DisabledByUpstream), account.Id); err != nil {
		a.internalError(w, err)
		return
	}
	if site, err := loadSite(r.Context(), tx, account.LinkedSiteId); err != nil {
		a.internalError(w, err)
		return
	} else if site != nil && site.IsEnabled != account.IsEnabled {
		if _, err := tx.ExecContext(r.Context(), `UPDATE Sites SET IsEnabled=? WHERE Id=? COLLATE NOCASE`, boolToInt(account.IsEnabled), site.Id); err != nil {
			a.internalError(w, err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		a.internalError(w, err)
		return
	}
	committed = true
	if cache := a.d.Provisioner.Cache; cache != nil {
		cache.InvalidateRouteTargets()
		cache.InvalidateGoogleAccounts()
	}
	writeBare(w, http.StatusOK, a.summary(account, nil, a.selectedModelsForSite(r.Context(), account.LinkedSiteId)))
}

type toggleRequest struct {
	Enabled *bool `json:"enabled"`
}

// deleteAccount 删除账号（级联删除隐藏 Site 与模型映射）。不存在 → 未处理异常 500（对齐 .NET 无 try/catch）。
func (a *AdminAPI) deleteAccount(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	if err := a.d.Provisioner.Deprovision(r.Context(), accountIDParam(r)); err != nil {
		a.internalError(w, err)
		return
	}
	writeBare(w, http.StatusOK, bareMessage{"已删除"})
}

type updateAccountRequest struct {
	DisplayName  *string `json:"displayName"`
	RefreshToken *string `json:"refreshToken"`
}

// updateAccount 编辑账号（重命名 + 可选替换 refresh_token 并立即刷新）。
func (a *AdminAPI) updateAccount(w http.ResponseWriter, r *http.Request) {
	var req *updateAccountRequest
	isNull, ok := bindRequired(w, r, &req)
	if !ok {
		return
	}
	if isNull {
		req = nil
	}
	if !a.featureOn(w, r) {
		return
	}
	account, err := a.account(r, accountIDParam(r))
	if err != nil {
		a.internalError(w, err)
		return
	}
	if account == nil {
		writeBare(w, http.StatusNotFound, bareMessage{"账号不存在"})
		return
	}
	if req == nil {
		// 对齐 .NET：非空模型在空体时为 null，req.RefreshToken 触发 NullReferenceException → 500。
		a.internalError(w, errors.New("runtime error: invalid memory address or nil pointer dereference"))
		return
	}
	if !isBlankPtr(req.RefreshToken) {
		release, err := LockCredentials(r.Context(), account.Id)
		if err != nil {
			a.internalError(w, err)
			return
		}
		defer release()
		account, err = loadAccount(r.Context(), a.d.Reader, account.Id)
		if err != nil {
			a.internalError(w, err)
			return
		}
		if account == nil {
			writeBare(w, http.StatusNotFound, bareMessage{"账号不存在"})
			return
		}
		legacy := netpolicy.NetworkOperationContext{
			Account:      &netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id},
			IsolationKey: strings.ToLower(strings.ReplaceAll(account.Id, "-", "")),
			Selection:    netpolicy.AccountNetworkSelection{Mode: netpolicy.ModeLegacy},
		}
		tokens, err := a.refreshWithSafety(r.Context(), account.AccountKind, *req.RefreshToken, legacy, "token-refresh")
		if err != nil {
			a.internalError(w, err)
			return
		}
		tokens = withRefreshFallback(tokens, *req.RefreshToken)
		if _, err := a.d.Provisioner.PersistImportedRotation(r.Context(), account.Id, tokens); err != nil {
			a.internalError(w, err)
			return
		}
		input, err := a.buildProvisionInput(r.Context(), account.AccountKind, tokens, req.DisplayName, account.ProjectId, &legacy)
		if err != nil {
			a.internalError(w, err)
			return
		}
		account, err = a.d.Provisioner.ProvisionFromTokens(r.Context(), input, ProvisionOptions{Operation: &legacy, CredentialsLocked: true,
			UpdateDisplayName: !isBlankPtr(req.DisplayName)})
		if err != nil {
			a.internalError(w, err)
			return
		}
		writeBare(w, http.StatusOK, a.summary(account, strPtr("凭证已更新"), a.selectedModelsForSite(r.Context(), account.LinkedSiteId)))
		return
	}
	if err := a.d.Provisioner.Update(r.Context(), accountIDParam(r), req.DisplayName); err != nil {
		a.internalError(w, err)
		return
	}
	if latest, err := a.account(r, accountIDParam(r)); err == nil && latest != nil {
		account = latest
	}
	writeBare(w, http.StatusOK, a.summary(account, nil, a.selectedModelsForSite(r.Context(), account.LinkedSiteId)))
}

// ---- models ----

type remoteModelItem struct {
	RemoteModelName     string  `json:"remoteModelName"`
	DisplayName         string  `json:"displayName"`
	ExistingMappingID   *string `json:"existingMappingId"`
	ExistingDisplayName *string `json:"existingDisplayName"`
	IsEnabled           bool    `json:"isEnabled"`
}

// fetchModels 拉取账号可用模型（Antigravity 动态清单，附现有映射状态）。
func (a *AdminAPI) fetchModels(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	ctx := r.Context()
	account, err := a.account(r, accountIDParam(r))
	if err != nil {
		a.internalError(w, err)
		return
	}
	if account == nil {
		writeBare(w, http.StatusNotFound, bareMessage{"账号不存在"})
		return
	}
	accessToken := deref(account.AccessToken)
	credentialAccount := account
	if account.TokenExpiresAt == nil || !account.TokenExpiresAt.Time.After(a.now().Add(fetchModelsLead)) {
		refreshed, err := a.d.Refresher.RefreshAccountSnapshot(ctx, account.Id, accessToken)
		var refused *oauthcore.RefreshRefusedError
		if errors.As(err, &refused) {
			_ = a.d.Invalidator.Invalidate(ctx, accessToken, credentialSnapshot(account))
			writeBare(w, http.StatusUnauthorized, bareMessage{err.Error()})
			return
		}
		if err != nil {
			a.internalError(w, err)
			return
		}
		if refreshed != nil {
			credentialAccount = refreshed
			accessToken = deref(refreshed.AccessToken)
		}
	}
	snapshot := credentialSnapshot(credentialAccount)
	fetcher := a.modelFetcherForAccount(account.Id, "models")
	alreadyRefreshed := credentialAccount != account
	result, err := a.modelRecovery().FetchWithRecovery(ctx, snapshot, func(ctx context.Context, token string) (any, error) {
		return fetcher.Fetch(ctx, account.AccountKind, token)
	}, alreadyRefreshed)
	if err != nil {
		if _, unauthorized := err.(oauthcore.ModelAccessTokenUnauthorized); unauthorized {
			writeBare(w, http.StatusUnauthorized, bareMessage{err.Error()})
			return
		}
		if isModelForbidden(err) {
			disabled := a.disableForModelForbidden(w, ctx, accessToken, snapshot)
			message := "Google 上游返回 403，账号凭证已变更或账号不存在，未禁用当前账号"
			if disabled {
				message = "Google 上游返回 403，已自动禁用该账号，请完成验证或确认账号权限后再手动启用"
			}
			writeBare(w, http.StatusForbidden, bareMessage{message})
			return
		}
		a.internalError(w, err)
		return
	}
	models, _ := result.([]RemoteModel)
	items, err := a.modelItems(ctx, account.LinkedSiteId, models)
	if err != nil {
		a.internalError(w, err)
		return
	}
	writeBare(w, http.StatusOK, items)
}

// isModelForbidden 403 判定：结构化状态码，或兼容旧 GoogleModelFetcher 的错误格式。
func isModelForbidden(err error) bool {
	var status *HTTPStatusError
	if errors.As(err, &status) && status.StatusCode == http.StatusForbidden {
		return true
	}
	return strings.HasPrefix(err.Error(), "fetchAvailableModels returned 403:")
}

// disableForModelForbidden 上游 403 只对发送出去的完整凭证版本生效：账号与站点原子更新。
func (a *AdminAPI) disableForModelForbidden(w http.ResponseWriter, ctx context.Context, sentToken string, snapshot *oauthcore.CredentialSnapshot) bool {
	if sentToken != snapshot.AccessToken {
		return false
	}
	tx, err := a.d.Writer.BeginTx(ctx, nil)
	if err != nil {
		a.internalError(w, err)
		return false
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	res, err := tx.ExecContext(ctx, `UPDATE GoogleAccounts SET IsEnabled=0, DisabledByUpstream=1
		WHERE Id=? COLLATE NOCASE AND LinkedSiteId=? COLLATE NOCASE AND AccessToken=? AND RefreshToken IS ? AND LastRefreshAt IS ?`,
		snapshot.AccountID, snapshot.SiteID, storage.SealText(snapshot.AccessToken), storage.SealArg(textArg(snapshot.RefreshToken)),
		refreshText(snapshot.LastRefreshAt))
	if err != nil {
		a.internalError(w, err)
		return false
	}
	changed, _ := res.RowsAffected()
	if changed != 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE Sites SET IsEnabled=0 WHERE Id=? COLLATE NOCASE`, snapshot.SiteID); err != nil {
			a.internalError(w, err)
			return false
		}
	}
	if err := tx.Commit(); err != nil {
		a.internalError(w, err)
		return false
	}
	committed = true
	if changed != 0 {
		if cache := a.d.Provisioner.Cache; cache != nil {
			cache.InvalidateRouteTargets()
			cache.InvalidateGoogleAccounts()
		}
	}
	return changed != 0
}

func refreshText(t *time.Time) any {
	if t == nil {
		return nil
	}
	return domain.FormatDbTime(*t)
}

// modelItems 附带现有映射（前端区分「已导入 / 未导入」）。
func (a *AdminAPI) modelItems(ctx context.Context, linkedSiteID string, models []RemoteModel) ([]remoteModelItem, error) {
	mappings, err := queryMappings(ctx, a.d.Reader, linkedSiteID)
	if err != nil {
		return nil, err
	}
	mappingIDs := map[string]bool{}
	existingByRemote := map[string]*siteMapping{}
	for _, m := range mappings {
		if m.modelLibraryItemID != emptyGUID {
			mappingIDs[strings.ToLower(m.modelLibraryItemID)] = true
		}
		if _, dup := existingByRemote[strings.ToLower(m.remoteName)]; !dup {
			existingByRemote[strings.ToLower(m.remoteName)] = m
		}
	}
	byID, err := libraryItemsByIDs(ctx, a.d.Reader, mappingIDs)
	if err != nil {
		return nil, err
	}
	out := make([]remoteModelItem, 0, len(models))
	for _, m := range models {
		entry := remoteModelItem{RemoteModelName: m.Slug, DisplayName: m.Slug}
		mapping := existingByRemote[strings.ToLower(m.Slug)]
		if mapping != nil {
			entry.ExistingMappingID = strPtr(mapping.id)
			entry.IsEnabled = mapping.isEnabled
			if item := byID[strings.ToLower(mapping.modelLibraryItemID)]; item != nil && !strings.EqualFold(item.modelName, m.Slug) {
				entry.ExistingDisplayName = strPtr(item.modelName)
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

func libraryItemsByIDs(ctx context.Context, q dbQuerier, ids map[string]bool) (map[string]*libraryItem, error) {
	out := map[string]*libraryItem{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(ids))
	query := `SELECT Id, ModelName, DisplayName FROM ModelLibraryItems WHERE 1=0`
	for id := range ids {
		query += ` OR Id=? COLLATE NOCASE`
		args = append(args, id)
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
		out[strings.ToLower(item.id)] = &item
	}
	return out, rows.Err()
}

// modelRecovery 模型拉取的 401 恢复链；宿主未注入时按现有组件拼装。
func (a *AdminAPI) modelRecovery() *oauthcore.ModelRefetch {
	if a.d.ModelRecovery != nil {
		return a.d.ModelRecovery
	}
	recovery := &oauthcore.ModelRefetch{Writer: a.d.Writer, Reader: a.d.Reader, Invalidator: a.d.Invalidator}
	if a.d.Refresher != nil {
		recovery.Providers = map[string]oauthcore.RefreshProvider{ProviderKey: a.d.Refresher}
	}
	return recovery
}

// ---- import / batch apply ----

type importModelItem struct {
	RemoteModelName *string `json:"remoteModelName"`
	DisplayName     *string `json:"displayName"`
	// Selected 是否启用该模型映射；旧客户端省略时按 true 兼容。
	Selected *bool `json:"selected"`
}

type importModelsRequest struct {
	Models []importModelItem `json:"models"`
}

type batchApplyModelsRequest struct {
	SourceAccountId string            `json:"sourceAccountId"`
	Models          []importModelItem `json:"models"`
}

type batchApplyResult struct {
	AccountID   string  `json:"accountId"`
	DisplayName *string `json:"displayName"`
	Ok          bool    `json:"ok"`
	Error       *string `json:"error"`
}

// normalizeSelections 对齐 NormalizeSelections：空 slug 丢弃、去空白、按 slug 忽略大小写分组取最后一条、缺省 selected=true。
func normalizeItems(list []importModelItem) []ModelSelection {
	var out []ModelSelection
	index := map[string]int{}
	for _, item := range list {
		if isBlankPtr(item.RemoteModelName) {
			continue
		}
		slug := strings.TrimSpace(*item.RemoteModelName)
		display := slug
		if !isBlankPtr(item.DisplayName) {
			display = strings.TrimSpace(*item.DisplayName)
		}
		selected := true
		if item.Selected != nil {
			selected = *item.Selected
		}
		normalized := ModelSelection{Slug: slug, DisplayName: display, Selected: selected}
		if i, ok := index[strings.ToLower(slug)]; ok {
			out[i] = normalized
			continue
		}
		index[strings.ToLower(slug)] = len(out)
		out = append(out, normalized)
	}
	return out
}

// importSelectedModels 导入选中的模型映射（按完整清单同步）。
func (a *AdminAPI) importSelectedModels(w http.ResponseWriter, r *http.Request) {
	var req *importModelsRequest
	isNull, ok := bindRequired(w, r, &req)
	if !ok {
		return
	}
	if isNull {
		req = nil
	}
	if !a.featureOn(w, r) {
		return
	}
	account, err := a.account(r, accountIDParam(r))
	if err != nil {
		a.internalError(w, err)
		return
	}
	if account == nil {
		writeBare(w, http.StatusNotFound, bareMessage{"账号不存在"})
		return
	}
	if req == nil {
		// 对齐 .NET：req.Models 触发 NullReferenceException → 500。
		a.internalError(w, errors.New("runtime error: invalid memory address or nil pointer dereference"))
		return
	}
	selections := normalizeItems(req.Models)
	if len(selections) == 0 {
		writeBare(w, http.StatusBadRequest, bareMessage{"未收到模型清单"})
		return
	}
	if err := a.d.Provisioner.SyncRemoteModels(r.Context(), account.LinkedSiteId, selections); err != nil {
		a.internalError(w, err)
		return
	}
	imported, disabled := 0, 0
	for _, s := range selections {
		if s.Selected {
			imported++
		} else {
			disabled++
		}
	}
	writeBare(w, http.StatusOK, struct {
		Imported int `json:"imported"`
		Disabled int `json:"disabled"`
	}{imported, disabled})
}

// batchApplyModels 将所选模型同步应用到同类型、同套餐分组内的全部 Google / Antigravity 账号。
func (a *AdminAPI) batchApplyModels(w http.ResponseWriter, r *http.Request) {
	var req *batchApplyModelsRequest
	isNull, ok := bindNullable(w, r, &req)
	if !ok {
		return
	}
	if isNull {
		req = nil
	}
	if !a.featureOn(w, r) {
		return
	}
	if req == nil || req.SourceAccountId == emptyGUID || mvcbind.ParseGuidOrEmpty(req.SourceAccountId) == emptyGUID {
		writeBare(w, http.StatusBadRequest, bareMessage{"缺少源账号"})
		return
	}
	source, err := a.account(r, mvcbind.ParseGuidOrEmpty(req.SourceAccountId))
	if err != nil {
		a.internalError(w, err)
		return
	}
	if source == nil {
		writeBare(w, http.StatusNotFound, bareMessage{"源账号不存在"})
		return
	}
	selections := normalizeItems(req.Models)
	if len(selections) == 0 {
		writeBare(w, http.StatusBadRequest, bareMessage{"未收到模型清单"})
		return
	}
	allAccounts, err := (&Provisioner{Reader: a.d.Reader}).listAccounts(r.Context(), a.d.Reader)
	if err != nil {
		a.internalError(w, err)
		return
	}
	var members []*domain.GoogleAccount
	for _, acct := range allAccounts {
		if sameGooglePlanGroup(acct, source) {
			members = append(members, acct)
		}
	}
	results := make([]batchApplyResult, 0, len(members))
	for _, member := range members {
		if strings.TrimSpace(member.LinkedSiteId) == "" || member.LinkedSiteId == emptyGUID {
			results = append(results, batchApplyResult{AccountID: member.Id, DisplayName: strPtr(member.DisplayName), Error: strPtr("关联站点缺失")})
			continue
		}
		if err := a.d.Provisioner.SyncRemoteModels(r.Context(), member.LinkedSiteId, selections); err != nil {
			if r.Context().Err() != nil {
				a.internalError(w, err)
				return
			}
			results = append(results, batchApplyResult{AccountID: member.Id, DisplayName: strPtr(member.DisplayName), Error: strPtr(err.Error())})
			continue
		}
		results = append(results, batchApplyResult{AccountID: member.Id, DisplayName: strPtr(member.DisplayName), Ok: true})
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
		Results   []batchApplyResult `json:"results"`
		Succeeded int                `json:"succeeded"`
		Failed    int                `json:"failed"`
	}{results, succeeded, failed})
}

func sameGooglePlanGroup(a, b *domain.GoogleAccount) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(NormalizeKind(a.AccountKind), NormalizeKind(b.AccountKind)) {
		return false
	}
	tierA := strings.ToLower(strings.TrimSpace(deref(a.SubscriptionTier)))
	tierB := strings.ToLower(strings.TrimSpace(deref(b.SubscriptionTier)))
	return tierA == tierB
}

// ---- 额度周期（5H / 周配额） ----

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
	ObservedAt       stjTime      `json:"observedAt"`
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
	StartAt           stjTime             `json:"startAt"`
	ResetAt           stjTime             `json:"resetAt"`
	EndAt             stjTime             `json:"endAt"`
	FirstObservedAt   stjTime             `json:"firstObservedAt"`
	LastObservedAt    stjTime             `json:"lastObservedAt"`
	UsedPercent       *float64            `json:"usedPercent"`
	BoundaryUncertain bool                `json:"boundaryUncertain"`
	AggregatedAt      stjTime             `json:"aggregatedAt"`
	InputTokens       int64               `json:"inputTokens"`
	CachedTokens      int64               `json:"cachedTokens"`
	OutputTokens      int64               `json:"outputTokens"`
	TotalTokens       int64               `json:"totalTokens"`
	RequestCount      int                 `json:"requestCount"`
	SuccessCount      *int                `json:"successCount"`
	LastUsageAt       stjTime             `json:"lastUsageAt"`
	UnknownCount      int                 `json:"unknownCount"`
	EstimatedCostUsd  decimalValue        `json:"estimatedCostUsd"`
	UnpricedCount     *int                `json:"unpricedCount"`
	ProjectionBasis   *projectionBasisDTO `json:"projectionBasis"`
	HistoryNormalized bool                `json:"historyNormalized"`
	PreviousPeriodId  *string             `json:"previousPeriodId"`
	Models            json.RawMessage     `json:"models"`
	IsCurrent         bool                `json:"isCurrent"`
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

func (a *AdminAPI) periodPricing(r *http.Request) PeriodPricing {
	if a.d.Pricing == nil {
		return nil
	}
	_ = a.d.Pricing.Catalog(r.Context())
	return a.d.Pricing
}

func googleModelsJSON(raw *string) json.RawMessage {
	if raw == nil || *raw == "" || !json.Valid([]byte(*raw)) {
		return json.RawMessage("[]")
	}
	return json.RawMessage(*raw)
}

// quotaPeriods 返回 Google / Antigravity 账号的 5H / 周配额周期消耗（当前周期实时聚合 ProxyUsageLogs）。
func (a *AdminAPI) quotaPeriods(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	acct, err := a.account(r, accountIDParam(r))
	if err != nil {
		a.internalError(w, err)
		return
	}
	if acct == nil {
		mvcbind.WriteNotFound(w)
		return
	}
	periods, err := listRecentGooglePeriods(r.Context(), a.d.Reader, acct.Id, 100)
	if err != nil {
		a.internalError(w, err)
		return
	}
	now := a.now()
	if extra := buildSnapshotFallbackPeriods(r.Context(), a.d.Reader, acct, periods, now); len(extra) > 0 {
		periods = append(extra, periods...)
	}
	pricer := a.periodPricing(r)
	bases := map[string]*domain.GoogleQuotaPeriod{}
	for _, p := range periods {
		if p.EndAt != nil || !p.ResetAt.After(now) {
			continue
		}
		prevClosedEndAt, _ := loadPrevClosedGoogleEndAt(r.Context(), a.d.Reader, acct.Id, p.WindowId, p.Id)
		normalizeOpenGooglePeriodWindow(r.Context(), a.d.Reader, p, prevClosedEndAt)
		if err := AggregateGooglePeriod(r.Context(), a.d.Reader, p, now, pricer); err != nil {
			a.internalError(w, err)
			return
		}
		snapshot, err := AggregateGooglePeriodAtObservation(r.Context(), a.d.Reader, p, now, pricer)
		if err != nil {
			a.internalError(w, err)
			return
		}
		if snapshot != nil {
			bases[p.Id] = snapshot
		}
	}
	out := make([]quotaPeriodDTO, 0, len(periods))
	for _, p := range periods {
		dto := quotaPeriodDTO{
			Id: p.Id, WindowId: p.WindowId, Label: p.Label,
			StartAt: stjTimeDb(&p.StartAt), ResetAt: stjTimeDb(&p.ResetAt), EndAt: stjTimeDb(p.EndAt),
			FirstObservedAt: stjTimeDb(&p.FirstObservedAt), LastObservedAt: stjTimeDb(&p.LastObservedAt),
			UsedPercent: p.UsedPercent, BoundaryUncertain: p.BoundaryUncertain, AggregatedAt: stjTimeDb(&p.AggregatedAt),
			InputTokens: p.InputTokens, CachedTokens: p.CachedTokens, OutputTokens: p.OutputTokens,
			TotalTokens:  totalTokensForPeriod(p),
			RequestCount: p.RequestCount, SuccessCount: p.SuccessCount, LastUsageAt: stjTimeDb(p.LastUsageAt),
			UnknownCount: p.UnknownCount, EstimatedCostUsd: decimalValueOf(p.EstimatedCostUsd), UnpricedCount: p.UnpricedCount,
			Models:    googleModelsJSON(p.ModelsJson),
			IsCurrent: p.EndAt == nil && p.ResetAt.After(now),
		}
		if basis := bases[p.Id]; basis != nil {
			dto.ProjectionBasis = &projectionBasisDTO{
				ObservedAt:       stjTimeDb(&p.LastObservedAt),
				RequestCount:     basis.RequestCount,
				TotalTokens:      totalTokensForPeriod(basis),
				UnknownCount:     basis.UnknownCount,
				EstimatedCostUsd: decimalValueOf(basis.EstimatedCostUsd),
				UnpricedCount:    basis.UnpricedCount,
			}
		}
		out = append(out, dto)
	}
	writeBare(w, http.StatusOK, out)
}

// quotaUsage 按自定义时间范围查询该 Google 账号对应站点的用量汇总。
func (a *AdminAPI) quotaUsage(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	rawStart, hasStart := queryValue(r, "start")
	rawEnd, hasEnd := queryValue(r, "end")
	if !hasStart || !hasEnd {
		writeBare(w, http.StatusBadRequest, bareMessage{"请选择不超过 366 天的有效时间范围"})
		return
	}
	start, err1 := mvcbind.ParseDateTimeOffset(rawStart)
	end, err2 := mvcbind.ParseDateTimeOffset(rawEnd)
	if err1 != nil || err2 != nil || start.IsZero() || !end.After(start) || end.Sub(start) > quotaUsageMaxSpread {
		writeBare(w, http.StatusBadRequest, bareMessage{"请选择不超过 366 天的有效时间范围"})
		return
	}
	acct, err := a.account(r, accountIDParam(r))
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
		writeBare(w, http.StatusBadRequest, bareMessage{"开始时间须早于当前时间"})
		return
	}
	period := &domain.GoogleQuotaPeriod{
		SiteId:  acct.LinkedSiteId,
		StartAt: domain.NewDbTime(start),
		ResetAt: domain.NewDbTime(end),
	}
	if end.Before(now) {
		period.EndAt = toDbTimePtr(end)
	} else {
		period.EndAt = toDbTimePtr(now)
	}
	if err := AggregateGooglePeriod(r.Context(), a.d.Reader, period, now, a.periodPricing(r)); err != nil {
		a.internalError(w, err)
		return
	}
	writeBare(w, http.StatusOK, quotaUsageDTO{
		InputTokens: period.InputTokens, CachedTokens: period.CachedTokens, OutputTokens: period.OutputTokens,
		TotalTokens:  totalTokensForPeriod(period),
		RequestCount: period.RequestCount, SuccessCount: period.SuccessCount, UnknownCount: period.UnknownCount,
		EstimatedCostUsd: decimalValueOf(period.EstimatedCostUsd), UnpricedCount: period.UnpricedCount,
		Models: googleModelsJSON(period.ModelsJson),
	})
}
