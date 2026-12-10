package kimi

// Kimi 账号管理接口（对齐 .NET KimiAccountsApiController，前缀 /api/admin/kimi-accounts）：
// 设备码登录、额度查询、启停、编辑（重命名 + 可选换 refresh_token）、删除、模型同步。
// 控制器无 [ApiController]：绑定语义与 GoogleAccountsApiController 相同（415 空体 / null 模型照常执行）。

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// AdminRoutePrefix 管理接口路由前缀。
const AdminRoutePrefix = "/api/admin/kimi-accounts"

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
	// Operations 登录的操作级网络上下文构造方（nil = 策略服务不可用）。
	Operations     netpolicy.OperationPreparer
	NetworkFactory netpolicy.BoundClientFactory
	// FeatureEnabled OAuth 功能总开关（false → 全部 404）。
	FeatureEnabled func(ctx context.Context) (bool, error)
	Now            func() time.Time
	Logger         *slog.Logger
}

// AdminAPI Kimi 账号管理端点。
type AdminAPI struct {
	d         AdminDeps
	pollLocks *oauthcore.KeyedLock
}

// NewAdminAPI 创建管理端点。
func NewAdminAPI(d AdminDeps) *AdminAPI {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &AdminAPI{d: d, pollLocks: &oauthcore.KeyedLock{}}
}

// Mount 注册端点（含兼容旧版 /device-flow 与前端对照 .NET 版 13 端点）。
func (a *AdminAPI) Mount(r chi.Router) {
	r.Post("/start-device-flow", a.startDeviceFlow)
	r.Post("/poll-token", a.pollToken)
	r.Post("/device-flow", a.deviceFlow)
	r.Get("/device-flow", a.deviceFlowStatus)
	r.Post("/device-flow/complete", a.deviceFlowComplete)
	r.Get("/accounts", a.listAccounts)
	r.Post("/accounts/batch-apply-models", a.batchApplyModels)
	r.Post("/accounts/{id}/refresh-token", a.refreshToken)
	r.Post("/accounts/{id}/refresh-quota", a.refreshQuota)
	r.Post("/accounts/{id}/toggle", a.toggle)
	r.Delete("/accounts/{id}", a.deleteAccount)
	r.Put("/accounts/{id}", a.updateAccount)
	r.Get("/accounts/{id}/fetch-models", a.fetchModels)
	r.Post("/accounts/{id}/import-selected-models", a.importSelectedModels)
	r.Post("/import-credential", a.importCredential)
	r.Get("/export-credential", a.exportCredential)
}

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
	a.d.Logger.Error("未处理异常", "scope", "kimi-admin", "error", err)
	mvcbind.WriteInternalError(w)
}

func writeBare(w http.ResponseWriter, status int, v any) {
	mvcbind.WriteJSON(w, status, mvcbind.JSONContentType, v)
}

type bareMessage struct {
	Message string `json:"message"`
}

type bareCodeMessage struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func policyBadRequest(w http.ResponseWriter, err error) bool {
	var pe *netpolicy.PolicyError
	if errors.As(err, &pe) {
		writeBare(w, http.StatusBadRequest, bareCodeMessage{Code: pe.Code, Message: pe.Message})
		return true
	}
	return false
}

// bindRequired / bindNullable 与 Google 管理端点相同的绑定语义。
func bindRequired(w http.ResponseWriter, r *http.Request, dest any) (isNull, ok bool) {
	if !hasJSONContentType(r) {
		mvcbind.WriteUnsupportedMediaTypeEmpty(w)
		return false, false
	}
	res := mvcbind.BindPlain(r, dest)
	return res.Null, true
}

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

func hasJSONContentType(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return false
	}
	mediaType = strings.ToLower(mediaType)
	return mediaType == "application/json" || mediaType == "text/json" ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
}

func accountIDParam(r *http.Request) string { return mvcbind.ParseGuidOrEmpty(chi.URLParam(r, "id")) }

func (a *AdminAPI) account(r *http.Request, id string) (*domain.KimiAccount, error) {
	return loadAccountT(r.Context(), a.d.Reader, id)
}

// stjTime System.Text.Json 的 DateTimeOffset? 形态。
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
	UserID             *string         `json:"userId"`
	DeviceID           *string         `json:"deviceId"`
	PlanType           string          `json:"planType"`
	IsEnabled          bool            `json:"isEnabled"`
	RequiresReauth     bool            `json:"requiresReauth"`
	IsQuotaCooling     bool            `json:"isQuotaCooling"`
	QuotaCoolingUntil  *string         `json:"quotaCoolingUntil"`
	TokenExpiresAt     stjTime         `json:"tokenExpiresAt"`
	LastRefreshAt      stjTime         `json:"lastRefreshAt"`
	CreatedAt          stjTime         `json:"createdAt"`
	LinkedSiteID       string          `json:"linkedSiteId"`
	SelectedModels     []string        `json:"selectedModels"`
	Windows            []summaryWindow `json:"windows"`
	LastQuotaCheckedAt stjTime         `json:"lastQuotaCheckedAt"`
	Message            *string         `json:"message"`
}

// summary 对齐 ToSummary：windows 从 LastQuotaRawJson 解析。
func (a *AdminAPI) summary(acct *domain.KimiAccount, message *string, selectedModels []string) accountSummary {
	s := accountSummary{
		ID: acct.Id, DisplayName: acct.DisplayName, Email: acct.Email, UserID: acct.UserId, DeviceID: acct.DeviceId,
		PlanType: "Kimi Code", IsEnabled: acct.IsEnabled, RequiresReauth: acct.RequiresReauth,
		IsQuotaCooling: false, QuotaCoolingUntil: nil,
		TokenExpiresAt: stjTimeDb(acct.TokenExpiresAt), LastRefreshAt: stjTimeDb(acct.LastRefreshAt),
		CreatedAt: stjTimeDb(&acct.CreatedAt), LinkedSiteID: acct.LinkedSiteId, SelectedModels: selectedModels,
		LastQuotaCheckedAt: stjTimeDb(acct.LastQuotaCheckedAt), Message: message,
	}
	if s.SelectedModels == nil {
		s.SelectedModels = []string{}
	}
	if !isBlankPtr(acct.LastQuotaRawJson) {
		if parsed := Parse(deref(acct.LastQuotaRawJson)); parsed != nil {
			s.Windows = make([]summaryWindow, 0, len(parsed))
			for _, w := range parsed {
				s.Windows = append(s.Windows, summaryWindow{ID: w.ID, Label: w.Label, UsedPercent: w.UsedPercent, ResetLabel: w.ResetLabel})
			}
		}
	}
	return s
}

// selectedModelsForSite 站点已启用映射的远端名（Kimi 映射存上游规范 ID，反查公开名）。
func (a *AdminAPI) selectedModelsForSite(ctx context.Context, siteID string) []string {
	rows, err := a.d.Reader.QueryContext(ctx, `SELECT m.RemoteModelName FROM SiteModelMappings m WHERE m.SiteId=? COLLATE NOCASE AND m.IsEnabled=1`, siteID)
	if err != nil {
		return []string{}
	}
	defer rows.Close()
	seen := map[string]bool{}
	out := []string{}
	for rows.Next() {
		var name sql.NullString
		if rows.Scan(&name) != nil || !name.Valid || strings.TrimSpace(name.String) == "" {
			continue
		}
		publicName := PublicModelNameFromUpstream(name.String)
		if seen[strings.ToLower(publicName)] {
			continue
		}
		seen[strings.ToLower(publicName)] = true
		out = append(out, publicName)
	}
	return out
}

// ---- 设备码登录 ----

// deviceFlowSession 设备码轮询会话（进程内暂存）。
type deviceFlowSession struct {
	deviceCode          string
	deviceID            string
	expiresAt           time.Time
	interval            time.Duration
	network             netpolicy.NetworkOperationContext
	updateNetworkPolicy bool
	displayName         *string
}

var deviceFlowSessions = struct {
	mu       sync.Mutex
	sessions map[string]*deviceFlowSession
}{sessions: map[string]*deviceFlowSession{}}

// deviceFlow POST /device-flow：发起设备码授权。
func (a *AdminAPI) deviceFlow(w http.ResponseWriter, r *http.Request) {
	var req *deviceFlowRequest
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
	var selection *netpolicy.AccountNetworkSelection
	var displayName *string
	if req != nil {
		selection = req.NetworkSelection
		displayName = req.DisplayName
	}
	operation, err := netpolicy.PrepareOperation(r.Context(), a.d.Operations, selection)
	if err != nil {
		if !policyBadRequest(w, err) {
			a.internalError(w, err)
		}
		return
	}
	resp, err := a.oauthForOperation(operation, "login-start").StartDeviceFlow(r.Context(), "")
	if err != nil {
		a.d.Logger.Warn("Kimi 设备码请求失败", "error", err)
		writeBare(w, http.StatusBadGateway, bareMessage{err.Error()})
		return
	}
	interval := time.Duration(resp.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deviceFlowSessions.mu.Lock()
	deviceFlowSessions.sessions[resp.DeviceCode] = &deviceFlowSession{
		deviceCode: resp.DeviceCode, deviceID: resp.DeviceID,
		expiresAt: time.Now().Add(time.Duration(resp.ExpiresIn) * time.Second), interval: interval,
		network: operation, updateNetworkPolicy: selection != nil, displayName: displayName,
	}
	deviceFlowSessions.mu.Unlock()
	writeBare(w, http.StatusOK, deviceFlowDTO{
		DeviceCode: resp.DeviceCode, UserCode: resp.UserCode, VerificationURI: resp.VerificationURI,
		VerificationURIComplete: resp.VerificationURIComplete, ExpiresIn: resp.ExpiresIn, Interval: resp.Interval,
	})
}

type deviceFlowRequest struct {
	NetworkSelection *netpolicy.AccountNetworkSelection `json:"networkSelection"`
	DisplayName      *string                            `json:"displayName"`
}

type deviceFlowDTO struct {
	DeviceCode              string `json:"deviceCode"`
	UserCode                string `json:"userCode"`
	VerificationURI         string `json:"verificationUri"`
	VerificationURIComplete string `json:"verificationUriComplete"`
	ExpiresIn               int    `json:"expiresIn"`
	Interval                int    `json:"interval"`
}

// deviceFlowStatus GET /device-flow?deviceCode=…：轮询一次。
func (a *AdminAPI) deviceFlowStatus(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	deviceCode := r.URL.Query().Get("deviceCode")
	deviceFlowSessions.mu.Lock()
	session := deviceFlowSessions.sessions[deviceCode]
	deviceFlowSessions.mu.Unlock()
	if session == nil || session.expiresAt.Before(time.Now()) {
		writeBare(w, http.StatusOK, deviceFlowPollDTO{Status: "expired"})
		return
	}
	result, err := a.oauthForOperation(session.network, "login-poll").ExchangeDeviceCode(r.Context(), session.deviceCode, session.deviceID)
	if err != nil {
		writeBare(w, http.StatusOK, deviceFlowPollDTO{Status: "error", Message: strPtr(err.Error())})
		return
	}
	switch {
	case result.IsPending:
		writeBare(w, http.StatusOK, deviceFlowPollDTO{Status: "pending"})
		return
	case result.IsSlowDown:
		writeBare(w, http.StatusOK, deviceFlowPollDTO{Status: "slow_down"})
		return
	case !result.IsSuccess:
		writeBare(w, http.StatusOK, deviceFlowPollDTO{Status: "error", Message: result.Error})
		return
	}
	deviceFlowSessions.mu.Lock()
	delete(deviceFlowSessions.sessions, session.deviceCode)
	deviceFlowSessions.mu.Unlock()
	account, err := a.d.Provisioner.ProvisionFromTokens(r.Context(), ProvisionInput{
		DisplayName: deref(session.displayName), Email: nil, DeviceID: strPtr(session.deviceID),
		AccessToken: result.TokenSet.AccessToken, RefreshToken: strPtr(result.TokenSet.RefreshToken),
		TokenType: strPtr(result.TokenSet.TokenType), Scope: result.TokenSet.Scope,
		TokenExpiresAt: result.TokenSet.ExpiresAt,
	}, &session.network, session.updateNetworkPolicy)
	if err != nil {
		if policyBadRequest(w, err) {
			return
		}
		a.internalError(w, err)
		return
	}
	summary := a.summary(account, nil, nil)
	writeBare(w, http.StatusOK, deviceFlowPollDTO{Status: "success", Account: &summary})
}

type deviceFlowPollDTO struct {
	Status  string          `json:"status"`
	Message *string         `json:"message"`
	Account *accountSummary `json:"account"`
}

func (a *AdminAPI) deviceFlowComplete(w http.ResponseWriter, r *http.Request) {
	a.deviceFlowStatus(w, r)
}

// ---- 账号 ----

// listAccounts 列出全部 Kimi 账号（未删除，含额度缓存窗口）。
func (a *AdminAPI) listAccounts(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	rows, err := a.d.Reader.QueryContext(r.Context(), accountColumnsSQL+` WHERE IsDeleted=0 ORDER BY CreatedAt DESC`)
	if err != nil {
		a.internalError(w, err)
		return
	}
	accounts, err := collectAccounts(rows)
	if err != nil {
		a.internalError(w, err)
		return
	}
	out := make([]accountSummary, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, a.summary(account, nil, a.selectedModelsForSite(r.Context(), account.LinkedSiteId)))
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

// quotaSnapshotOf AccountQuotaSnapshot 的 JSON 形态。
func quotaSnapshotOf(info *QuotaInfo) map[string]any {
	windows := make([]map[string]any, 0, len(info.Windows))
	for _, w := range info.Windows {
		item := map[string]any{
			"id": w.ID, "label": w.Label, "usedPercent": w.UsedPercent, "resetLabel": w.ResetLabel,
			"resetAtUtc": stjTimePtr(w.ResetAtUtc), "limitWindowSeconds": nil,
		}
		windows = append(windows, item)
	}
	raw := any(nil)
	if info.RawJson != "" {
		raw = info.RawJson
	}
	return map[string]any{
		"success": info.Success, "error": nilIfBlank(info.Error), "upstreamUnauthorized": info.UpstreamUnauthorized,
		"planType": info.PlanType, "rawJson": raw, "checkedAt": stjTimePtr(&info.CheckedAt), "windows": windows,
	}
}

func nilIfBlank(p *string) any {
	if p == nil || *p == "" {
		return nil
	}
	return *p
}

// toggle 启停账号（兼容前端 isEnabled 与旧测试 enabled；无账号 → 404）。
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
	account, err := a.account(r, accountIDParam(r))
	if err != nil {
		a.internalError(w, err)
		return
	}
	if account == nil {
		writeBare(w, http.StatusNotFound, bareMessage{"账号不存在"})
		return
	}
	enabled := !account.IsEnabled
	if req != nil {
		if req.IsEnabled != nil {
			enabled = *req.IsEnabled
		} else if req.Enabled != nil {
			enabled = *req.Enabled
		}
	}
	if err := a.d.Provisioner.Toggle(r.Context(), account.Id, enabled); err != nil {
		a.internalError(w, err)
		return
	}
	if latest, err := a.account(r, account.Id); err == nil && latest != nil {
		account = latest
	}
	writeBare(w, http.StatusOK, a.summary(account, nil, a.selectedModelsForSite(r.Context(), account.LinkedSiteId)))
}

type toggleRequest struct {
	Enabled   *bool `json:"enabled"`
	IsEnabled *bool `json:"isEnabled"`
}

// deleteAccount 删除账号（级联）；不存在 → 200 {deleted:false}（对齐 .NET 返回 false 不抛）。
func (a *AdminAPI) deleteAccount(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	deleted, err := a.d.Provisioner.Delete(r.Context(), accountIDParam(r))
	if err != nil {
		a.internalError(w, err)
		return
	}
	writeBare(w, http.StatusOK, struct {
		Message string `json:"message"`
	}{mapDeleted(deleted)})
}

func mapDeleted(deleted bool) string {
	if deleted {
		return "已删除"
	}
	return "账号不存在"
}

type updateAccountRequest struct {
	DisplayName  string  `json:"displayName"`
	RefreshToken *string `json:"refreshToken"`
}

// updateAccount 编辑账号（展示名必填；可选换 refresh_token → 先刷新校验再改名）。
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
	if req == nil {
		// 对齐 .NET：displayName 空白 → ArgumentException → 400。
		writeBare(w, http.StatusBadRequest, bareMessage{"账号展示名不能为空"})
		return
	}
	refreshCredential := func(ctx context.Context, id string, replacement *string) error {
		_, err := a.d.Refresher.RefreshCredential(ctx, id, replacement)
		return err
	}
	if _, err := a.d.Provisioner.Update(r.Context(), accountIDParam(r), req.DisplayName, req.RefreshToken,
		refreshCredential); err != nil {
		switch {
		case policyBadRequest(w, err):
		case errors.Is(err, ErrAccountGone):
			writeBare(w, http.StatusNotFound, bareMessage{"账号不存在"})
		case errors.Is(err, ErrDisplayNameRequired):
			writeBare(w, http.StatusBadRequest, bareMessage{err.Error()})
		case errors.Is(err, ErrNoRefreshToken):
			writeBare(w, http.StatusBadRequest, bareMessage{err.Error()})
		default:
			a.internalError(w, err)
		}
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
	writeBare(w, http.StatusOK, a.summary(account, nil, a.selectedModelsForSite(r.Context(), account.LinkedSiteId)))
}

// ---- 模型 ----

type remoteModelItem struct {
	RemoteModelName   string  `json:"remoteModelName"`
	DisplayName       string  `json:"displayName"`
	ExistingMappingID *string `json:"existingMappingId"`
	IsEnabled         bool    `json:"isEnabled"`
}

func (a *AdminAPI) fetcherForAccount(acct netpolicy.AccountIdentity, purpose string) *ModelFetcher {
	base := a.d.ModelFetcher
	if base == nil {
		base = &ModelFetcher{}
	}
	if a.d.NetworkFactory == nil {
		return base
	}
	timeout := base.Timeout
	if timeout == 0 && base.HTTP != nil && base.HTTP.Timeout > 0 {
		timeout = base.HTTP.Timeout
	}
	rt := a.d.NetworkFactory.NewRoundTripper(acct, purpose)
	return &ModelFetcher{
		HTTP:     &http.Client{Transport: rt, Timeout: timeout},
		Logger:   base.Logger,
		Timeout:  base.Timeout,
		Endpoint: base.Endpoint,
	}
}

// fetchModels 拉取账号可用模型（基准目录 + 上游归并，附映射状态；401 经凭据恢复链刷新一次后重试）。
func (a *AdminAPI) fetchModels(w http.ResponseWriter, r *http.Request) {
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
	fetcher := a.fetcherForAccount(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id}, "models")
	var invCache func()
	if a.d.Refresher != nil {
		invCache = a.d.Refresher.invalidate
	}
	recovery := &oauthcore.ModelRefetch{
		Writer:      a.d.Writer,
		Reader:      a.d.Reader,
		Invalidator: &oauthcore.InvalidationService{Writer: a.d.Writer, InvalidateCache: invCache},
		Providers:   map[string]oauthcore.RefreshProvider{ProviderKey: a.d.Refresher},
	}
	raw, err := recovery.FetchWithRecovery(r.Context(), credentialSnapshot(account), func(ctx context.Context, token string) (any, error) {
		return fetcher.Fetch(ctx, token, deref(account.DeviceId))
	}, false)
	var models []RemoteModel
	if err != nil {
		var unauth oauthcore.ModelAccessTokenUnauthorized
		if errors.As(err, &unauth) || errors.Is(err, oauthcore.ModelAccessTokenUnauthorized{}) {
			writeBare(w, http.StatusUnauthorized, bareMessage{err.Error()})
			return
		}
		a.d.Logger.Warn("Kimi fetch models failed, fallback to default catalog", "error", err)
		models = defaultCatalog()
	} else {
		models, _ = raw.([]RemoteModel)
	}
	mappings, err := queryMappingsT(r.Context(), a.d.Reader, account.LinkedSiteId)
	if err != nil {
		a.internalError(w, err)
		return
	}
	existingByUpstream := map[string]*siteMapping{}
	for _, m := range mappings {
		if _, dup := existingByUpstream[strings.ToLower(m.remoteName)]; !dup {
			existingByUpstream[strings.ToLower(m.remoteName)] = m
		}
	}
	items := make([]remoteModelItem, 0, len(models))
	for _, m := range models {
		upstream := NormalizeUpstreamModel(m.Slug)
		entry := remoteModelItem{RemoteModelName: m.Slug, DisplayName: m.DisplayName}
		if mapping, ok := existingByUpstream[strings.ToLower(upstream)]; ok {
			entry.ExistingMappingID = strPtr(mapping.id)
			entry.IsEnabled = mapping.isEnabled
		}
		items = append(items, entry)
	}
	writeBare(w, http.StatusOK, items)
}

func defaultCatalog() []RemoteModel {
	out := make([]RemoteModel, 0, len(DefaultModels))
	for _, m := range DefaultModels {
		out = append(out, RemoteModel{Slug: m.Slug, DisplayName: m.DisplayName})
	}
	return out
}

type importModelsRequest struct {
	Models     []importModelItem `json:"models"`
	Selections []importModelItem `json:"selections"`
}

type importModelItem struct {
	RemoteModelName *string `json:"remoteModelName"`
	DisplayName     *string `json:"displayName"`
	Selected        *bool   `json:"selected"`
}

// importSelectedModels 导入选中的模型映射（完整清单同步；映射存上游规范 ID）。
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
		a.internalError(w, errors.New("runtime error: invalid memory address or nil pointer dereference"))
		return
	}
	items := req.Models
	if len(items) == 0 {
		items = req.Selections
	}
	selections := normalizeItems(items)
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

// normalizeItems 空 slug 丢弃 / 去空白 / 分组取最后一条 / 缺省 selected=true。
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
		if i, dup := index[strings.ToLower(slug)]; dup {
			out[i] = normalized
			continue
		}
		index[strings.ToLower(slug)] = len(out)
		out = append(out, normalized)
	}
	return out
}
