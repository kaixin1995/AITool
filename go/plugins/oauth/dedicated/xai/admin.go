package xai

// xAI (Grok) 账号管理 HTTP API（1:1 对照 .NET XaiAccountsApiController）：
// 12 路由：start-device-flow / poll-token / accounts / toggle / update / refresh-token /
// refresh-quota / delete / fetch-models / import-selected-models / batch-apply-models / import-credential。
// 遵循普通 ControllerBase（非 [ApiController]）绑定风格：415 空体、null 模型照常进入动作、裸 {"message":...}。

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	// PluginID xAI 插件 ID。
	PluginID = "aitool.oauth.xai"
	// ServiceName ServiceBus 注册名。
	ServiceName = "aitool.oauth.xai"
	// AdminRoutePrefix 管理端挂载前缀。
	AdminRoutePrefix = "/api/admin/xai-accounts"

	guidRoute = `{id:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[0-9a-fA-F]{32}}`

	maxImportCredentialBytes = 10 * 1024 * 1024
)

// AdminDeps xAI 管理端点依赖。
type AdminDeps struct {
	Writer         *sql.DB
	Reader         *sql.DB
	OAuth          *OAuthClient
	ModelFetcher   *ModelFetcher
	Provisioner    *Provisioner
	Quota          *QuotaService
	Refresher      *CredentialRefresher
	Cache          CacheInvalidator
	Operations     netpolicy.OperationPreparer
	NetworkFactory netpolicy.BoundClientFactory
	// FeatureEnabled OAuth 功能总开关（false → 全部 404）。
	FeatureEnabled func(ctx context.Context) (bool, error)
	Now            func() time.Time
	Logger         *slog.Logger
}

type pendingDeviceLogin struct {
	deviceCode          string
	expiresAt           time.Time
	network             netpolicy.NetworkOperationContext
	updateNetworkPolicy bool
}

// AdminAPI xAI 账号管理端点。
type AdminAPI struct {
	d AdminDeps

	pendingMu     sync.Mutex
	pendingLogins map[string]pendingDeviceLogin
	pollLocks     *oauthcore.KeyedLock
}

// NewAdminAPI 构造管理端点处理器。
func NewAdminAPI(d AdminDeps) *AdminAPI {
	if d.ModelFetcher == nil {
		d.ModelFetcher = &ModelFetcher{HTTP: http.DefaultClient}
	}
	return &AdminAPI{
		d:             d,
		pendingLogins: map[string]pendingDeviceLogin{},
		pollLocks:     &oauthcore.KeyedLock{},
	}
}

// Mount 注册全部 12 条 xAI 管理端点。
func (a *AdminAPI) Mount(r chi.Router) {
	r.Post("/start-device-flow", a.startDeviceFlow)
	r.Post("/poll-token", a.pollToken)
	r.Get("/accounts", a.listAccounts)
	r.Post("/accounts/"+guidRoute+"/toggle", a.toggleAccount)
	r.Put("/accounts/"+guidRoute, a.updateAccount)
	r.Post("/accounts/"+guidRoute+"/refresh-token", a.refreshToken)
	r.Post("/accounts/"+guidRoute+"/refresh-quota", a.refreshQuota)
	r.Delete("/accounts/"+guidRoute, a.deleteAccount)
	r.Get("/accounts/"+guidRoute+"/fetch-models", a.fetchModels)
	r.Post("/accounts/"+guidRoute+"/import-selected-models", a.importSelectedModels)
	r.Post("/accounts/batch-apply-models", a.batchApplyModels)
	r.Post("/import-credential", a.importCredential)
}

func (a *AdminAPI) now() time.Time {
	if a.d.Now != nil {
		return a.d.Now()
	}
	return time.Now()
}

func (a *AdminAPI) warn(msg string, args ...any) {
	if a.d.Logger != nil {
		a.d.Logger.Warn(msg, args...)
	}
}

func (a *AdminAPI) invalidate() {
	if a.d.Cache != nil {
		a.d.Cache.InvalidateRouteTargets()
		a.d.Cache.InvalidateModelMetadata()
	}
}

func (a *AdminAPI) requireFeature(w http.ResponseWriter, r *http.Request) bool {
	if a.d.FeatureEnabled != nil {
		enabled, err := a.d.FeatureEnabled(r.Context())
		if err != nil {
			mvcbind.WriteInternalError(w)
			return false
		}
		if !enabled {
			writeMsg(w, http.StatusNotFound, "OAuth 账号功能未启用")
			return false
		}
		return true
	}
	if a.d.Reader != nil {
		var enabled int
		if err := a.d.Reader.QueryRowContext(r.Context(), `SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1`).Scan(&enabled); err == nil && enabled == 0 {
			writeMsg(w, http.StatusNotFound, "OAuth 账号功能未启用")
			return false
		}
	}
	return true
}

func bindID(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw := chi.URLParam(r, "id")
	id, ok := mvcbind.ParseGuid(raw)
	if !ok {
		http.NotFound(w, r)
		return "", false
	}
	return id, true
}

func (a *AdminAPI) oauthForOperation(op netpolicy.NetworkOperationContext, purpose string) *OAuthClient {
	if a.d.NetworkFactory == nil {
		return a.d.OAuth
	}
	rt := a.d.NetworkFactory.NewOperationRoundTripper(op, purpose)
	return a.cloneOAuth(rt)
}

func (a *AdminAPI) oauthForAccount(acct netpolicy.AccountIdentity, purpose string) *OAuthClient {
	if a.d.NetworkFactory == nil {
		return a.d.OAuth
	}
	rt := a.d.NetworkFactory.NewRoundTripper(acct, purpose)
	return a.cloneOAuth(rt)
}

func (a *AdminAPI) cloneOAuth(rt http.RoundTripper) *OAuthClient {
	timeout := 30 * time.Second
	var logger interface{ Warn(msg string, args ...any) }
	nowFn := a.d.Now
	if a.d.OAuth != nil {
		if a.d.OAuth.HTTP != nil && a.d.OAuth.HTTP.Timeout > 0 {
			timeout = a.d.OAuth.HTTP.Timeout
		}
		logger = a.d.OAuth.Logger
		if a.d.OAuth.Now != nil {
			nowFn = a.d.OAuth.Now
		}
	}
	client := &OAuthClient{
		HTTP:   &http.Client{Transport: rt, Timeout: timeout},
		Logger: logger,
		Now:    nowFn,
	}
	if a.d.OAuth != nil {
		a.d.OAuth.mu.Lock()
		if a.d.OAuth.discovered != nil {
			copied := *a.d.OAuth.discovered
			client.discovered = &copied
		}
		a.d.OAuth.mu.Unlock()
	}
	return client
}

func (a *AdminAPI) fetcherForAccount(acct netpolicy.AccountIdentity, purpose string) *ModelFetcher {
	base := a.d.ModelFetcher
	if base == nil {
		base = &ModelFetcher{HTTP: http.DefaultClient}
	}
	if a.d.NetworkFactory == nil {
		return base
	}
	rt := a.d.NetworkFactory.NewRoundTripper(acct, purpose)
	timeout := base.Timeout
	if timeout == 0 && base.HTTP != nil && base.HTTP.Timeout > 0 {
		timeout = base.HTTP.Timeout
	}
	return &ModelFetcher{
		HTTP:     &http.Client{Transport: rt, Timeout: timeout},
		Logger:   base.Logger,
		Timeout:  base.Timeout,
		Endpoint: base.Endpoint,
	}
}

func (a *AdminAPI) startDeviceFlow(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	var req struct {
		NetworkSelection *netpolicy.AccountNetworkSelection `json:"networkSelection"`
	}
	hasBody := r.ContentLength != 0 || r.Header.Get("Transfer-Encoding") != ""
	var sel *netpolicy.AccountNetworkSelection
	if hasBody {
		res := mvcbind.BindPlain(r, &req)
		if res.UnsupportedMedia {
			mvcbind.WriteUnsupportedMediaTypeEmpty(w)
			return
		}
		if !res.Null {
			sel = req.NetworkSelection
		}
	}
	operation, err := netpolicy.PrepareOperation(r.Context(), a.d.Operations, sel)
	if err != nil {
		writeXaiError(w, "发起 xAI 设备授权失败：", err)
		return
	}
	oauth := a.oauthForOperation(operation, "login-start")
	deviceResp, err := oauth.StartDeviceFlow(r.Context())
	if err != nil {
		a.warn("Failed to start xAI device flow", "error", err)
		writeMsg(w, http.StatusBadRequest, "发起 xAI 设备授权失败："+err.Error())
		return
	}
	now := a.now()
	ttlSeconds := deviceResp.ExpiresIn
	if ttlSeconds < 1 {
		ttlSeconds = 1
	} else if ttlSeconds > 1800 {
		ttlSeconds = 1800
	}
	sessionID := netpolicy.NewGuidN()
	a.pendingMu.Lock()
	for k, p := range a.pendingLogins {
		if !p.expiresAt.After(now) {
			delete(a.pendingLogins, k)
		}
	}
	a.pendingLogins[sessionID] = pendingDeviceLogin{
		deviceCode:          deviceResp.DeviceCode,
		expiresAt:           now.Add(time.Duration(ttlSeconds) * time.Second),
		network:             operation,
		updateNetworkPolicy: sel != nil,
	}
	a.pendingMu.Unlock()

	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{
		"deviceCode":              deviceResp.DeviceCode,
		"userCode":                deviceResp.UserCode,
		"verificationUri":         deviceResp.VerificationURI,
		"verificationUriComplete": deviceResp.VerificationURIComplete,
		"expiresIn":               deviceResp.ExpiresIn,
		"interval":                deviceResp.Interval,
		"serverSessionId":         sessionID,
	})
}

func (a *AdminAPI) pollToken(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	var req struct {
		ServerSessionId  string                             `json:"serverSessionId"`
		NetworkSelection *netpolicy.AccountNetworkSelection `json:"networkSelection"`
		DeviceCode       string                             `json:"deviceCode"`
		DisplayName      string                             `json:"displayName"`
	}
	res := mvcbind.BindPlain(r, &req)
	if res.UnsupportedMedia {
		mvcbind.WriteUnsupportedMediaTypeEmpty(w)
		return
	}
	if res.Null || (strings.TrimSpace(req.ServerSessionId) == "" && strings.TrimSpace(req.DeviceCode) == "") {
		writeMsg(w, http.StatusBadRequest, "DeviceCode 不能为空")
		return
	}
	a.pendingMu.Lock()
	issued, hasIssued := a.pendingLogins[req.ServerSessionId]
	a.pendingMu.Unlock()
	lockCode := req.DeviceCode
	if strings.TrimSpace(req.ServerSessionId) != "" && hasIssued {
		lockCode = issued.deviceCode
	}
	release, err := a.pollLocks.Acquire(r.Context(), lockCode)
	if err != nil {
		writeMsg(w, http.StatusBadRequest, "Token 交换异常："+err.Error())
		return
	}
	defer release()

	now := a.now()
	var pending *pendingDeviceLogin
	a.pendingMu.Lock()
	if strings.TrimSpace(req.ServerSessionId) != "" {
		p, ok := a.pendingLogins[req.ServerSessionId]
		if !ok || !p.expiresAt.After(now) {
			a.pendingMu.Unlock()
			writeMsg(w, http.StatusBadRequest, "登录会话无效或已过期")
			return
		}
		cp := p
		pending = &cp
	} else {
		for _, p := range a.pendingLogins {
			if p.deviceCode == req.DeviceCode && p.expiresAt.After(now) {
				cp := p
				pending = &cp
				break
			}
		}
		if (a.d.NetworkFactory != nil && pending == nil) || req.NetworkSelection != nil || (pending != nil && pending.updateNetworkPolicy) {
			a.pendingMu.Unlock()
			writeMsg(w, http.StatusBadRequest, "显式网络选择需要 serverSessionId")
			return
		}
	}
	a.pendingMu.Unlock()

	var operation netpolicy.NetworkOperationContext
	if pending != nil {
		operation = pending.network
	} else {
		operation, err = netpolicy.PrepareOperation(r.Context(), a.d.Operations, nil)
		if err != nil {
			writeXaiError(w, "Token 交换异常：", err)
			return
		}
	}
	deviceCode := req.DeviceCode
	if pending != nil {
		deviceCode = pending.deviceCode
	}
	exchange, err := a.oauthForOperation(operation, "login-poll").ExchangeDeviceCode(r.Context(), deviceCode)
	if err != nil {
		a.warn("Error while polling xAI token", "error", err)
		writeMsg(w, http.StatusBadRequest, "Token 交换异常："+err.Error())
		return
	}
	if exchange.IsPending {
		mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{
			"status":  "pending",
			"message": "等待用户在浏览器中授权",
		})
		return
	}
	if exchange.IsSlowDown {
		mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{
			"status":  "slow_down",
			"message": "请求过于频繁，请放慢轮询节奏",
		})
		return
	}
	if !exchange.IsSuccess || exchange.TokenSet == nil {
		desc := "授权失败或已过期"
		if exchange.ErrorDescription != nil {
			desc = *exchange.ErrorDescription
		}
		mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{
			"status":           "error",
			"error":            exchange.Error,
			"errorDescription": desc,
		})
		return
	}

	tokens := exchange.TokenSet
	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		if tokens.Email != nil && strings.TrimSpace(*tokens.Email) != "" {
			displayName = *tokens.Email
		} else {
			displayName = "Grok 账号"
		}
	}
	input := ProvisionInput{
		DisplayName:    displayName,
		Email:          tokens.Email,
		ExternalUserID: tokens.ExternalUserID,
		AccessToken:    tokens.AccessToken,
		RefreshToken:   optionalStrPtr(tokens.RefreshToken),
		TokenType:      strPtr(tokens.TokenType),
		Scope:          tokens.Scope,
		TokenExpiresAt: tokens.ExpiresAt,
	}
	account, err := a.d.Provisioner.ProvisionFromTokens(r.Context(), input, &operation, pending != nil && pending.updateNetworkPolicy)
	if err != nil {
		a.warn("Error provisioning xAI account", "error", err)
		writeMsg(w, http.StatusBadRequest, "Token 交换异常："+err.Error())
		return
	}
	a.pendingMu.Lock()
	for k, p := range a.pendingLogins {
		if p.deviceCode == deviceCode {
			delete(a.pendingLogins, k)
		}
	}
	a.pendingMu.Unlock()
	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{
		"status":  "success",
		"account": a.toSummary(account),
	})
}

func (a *AdminAPI) listAccounts(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	rows, err := a.d.Reader.QueryContext(r.Context(), accountColumnsSQL+` WHERE IsDeleted=0 ORDER BY CreatedAt DESC`)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	accounts, err := collectAccounts(rows)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	out := make([]map[string]any, 0, len(accounts))
	for _, acct := range accounts {
		out = append(out, a.toSummary(acct))
	}
	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", out)
}

func (a *AdminAPI) toggleAccount(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	id, ok := bindID(w, r)
	if !ok {
		return
	}
	var req struct {
		IsEnabled bool `json:"isEnabled"`
	}
	res := mvcbind.BindPlain(r, &req)
	if res.UnsupportedMedia {
		mvcbind.WriteUnsupportedMediaTypeEmpty(w)
		return
	}
	isEnabled := true
	if !res.Null {
		isEnabled = req.IsEnabled
	}
	if err := a.d.Provisioner.Toggle(r.Context(), id, isEnabled); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{"success": true})
}

func (a *AdminAPI) updateAccount(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	id, ok := bindID(w, r)
	if !ok {
		return
	}
	var req struct {
		DisplayName  string  `json:"displayName"`
		RefreshToken *string `json:"refreshToken"`
	}
	res := mvcbind.BindPlain(r, &req)
	if res.UnsupportedMedia {
		mvcbind.WriteUnsupportedMediaTypeEmpty(w)
		return
	}
	if res.Null || strings.TrimSpace(req.DisplayName) == "" {
		writeMsg(w, http.StatusBadRequest, "展示名不能为空")
		return
	}
	acct, err := a.d.Provisioner.Update(r.Context(), id, req.DisplayName, req.RefreshToken)
	if err != nil {
		a.warn("Failed to update xAI account", "id", id, "error", err)
		writeMsg(w, http.StatusBadRequest, "更新失败："+err.Error())
		return
	}
	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", a.toSummary(acct))
}

func (a *AdminAPI) refreshToken(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	id, ok := bindID(w, r)
	if !ok {
		return
	}
	account, err := loadAccountT(r.Context(), a.d.Reader, id)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	if account == nil || account.IsDeleted {
		writeMsg(w, http.StatusNotFound, "账号不存在")
		return
	}
	if isBlankPtr(account.RefreshToken) {
		writeMsg(w, http.StatusBadRequest, "账号没有 refresh_token")
		return
	}
	release, err := LockCredentials(r.Context(), account.Id)
	if err != nil {
		writeMsg(w, http.StatusBadRequest, "刷新 Token 失败："+err.Error())
		return
	}
	defer release()

	if latest, lerr := loadAccountT(r.Context(), a.d.Reader, account.Id); lerr == nil && latest != nil {
		account = latest
	}
	if isBlankPtr(account.RefreshToken) {
		writeMsg(w, http.StatusBadRequest, "账号没有 refresh_token")
		return
	}
	oauth := a.oauthForAccount(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id}, "manual-token-refresh")
	tokens, err := oauth.RefreshToken(r.Context(), *account.RefreshToken)
	if errors.Is(err, XaiRefreshTokenInvalid) {
		now := a.now()
		_, _ = a.d.Writer.ExecContext(r.Context(), `UPDATE XaiAccounts SET RequiresReauth=1, UpdatedAt=? WHERE Id=? COLLATE NOCASE`,
			domain.FormatDbTime(now), account.Id)
		a.invalidate()
		writeMsg(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		a.warn("Failed to manually refresh xAI account", "id", id, "error", err)
		writeMsg(w, http.StatusBadRequest, "刷新 Token 失败："+err.Error())
		return
	}

	now := a.now()
	if strings.TrimSpace(tokens.RefreshToken) != "" {
		account.RefreshToken = strPtr(tokens.RefreshToken)
	}
	if tokens.Scope != nil {
		account.Scope = tokens.Scope
	}
	account.AccessToken = strPtr(tokens.AccessToken)
	if tokens.ExpiresAt != nil {
		exp := domain.NewDbTime(*tokens.ExpiresAt)
		account.TokenExpiresAt = &exp
	} else {
		account.TokenExpiresAt = nil
	}
	lr := domain.NewDbTime(now)
	account.LastRefreshAt = &lr
	account.RequiresReauth = false
	account.UpdatedAt = lr

	if _, err := a.d.Writer.ExecContext(r.Context(), `UPDATE XaiAccounts SET AccessToken=?, RefreshToken=?, Scope=?, TokenExpiresAt=?, LastRefreshAt=?, RequiresReauth=0, UpdatedAt=? WHERE Id=? COLLATE NOCASE`,
		storage.SealArg(textArg(account.AccessToken)), storage.SealArg(textArg(account.RefreshToken)), textArg(account.Scope), timeArg(account.TokenExpiresAt),
		domain.FormatDbTime(now), domain.FormatDbTime(now), account.Id); err != nil {
		writeMsg(w, http.StatusBadRequest, "刷新 Token 失败："+err.Error())
		return
	}
	if account.LinkedSiteId != emptyGUID && strings.TrimSpace(tokens.AccessToken) != "" {
		_, _ = a.d.Writer.ExecContext(r.Context(), `UPDATE Sites SET ApiKey=? WHERE Id=? COLLATE NOCASE`, storage.SealText(tokens.AccessToken), account.LinkedSiteId)
	}
	a.invalidate()
	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", a.toSummary(account))
}

func (a *AdminAPI) refreshQuota(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	id, ok := bindID(w, r)
	if !ok {
		return
	}
	account, err := loadAccountT(r.Context(), a.d.Reader, id)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	if account == nil || account.IsDeleted {
		writeMsg(w, http.StatusBadRequest, "账号不存在")
		return
	}
	snapshot, err := a.d.Quota.Query(r.Context(), account, true)
	if err != nil {
		writeMsg(w, http.StatusBadRequest, err.Error())
		return
	}
	if !snapshot.Success {
		msg := "额度查询失败"
		if snapshot.Error != nil && strings.TrimSpace(*snapshot.Error) != "" {
			msg = *snapshot.Error
		}
		writeMsg(w, http.StatusBadRequest, msg)
		return
	}
	windows := make([]map[string]any, 0, len(snapshot.Windows))
	for _, win := range snapshot.Windows {
		windows = append(windows, map[string]any{
			"id":          win.ID,
			"label":       win.Label,
			"usedPercent": win.UsedPercent,
			"resetLabel":  win.ResetLabel,
		})
	}
	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{
		"checkedAt": snapshot.CheckedAt.UTC().Format(time.RFC3339Nano),
		"planType":  snapshot.PlanType,
		"windows":   windows,
	})
}

func (a *AdminAPI) deleteAccount(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	id, ok := bindID(w, r)
	if !ok {
		return
	}
	if _, err := a.d.Provisioner.Delete(r.Context(), id); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{"success": true})
}

func (a *AdminAPI) fetchModels(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	id, ok := bindID(w, r)
	if !ok {
		return
	}
	account, err := loadAccountT(r.Context(), a.d.Reader, id)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	if account == nil || account.IsDeleted {
		writeMsg(w, http.StatusNotFound, "账号不存在")
		return
	}
	var lastRefresh *time.Time
	var lastRefreshKey *string
	if account.LastRefreshAt != nil {
		t := account.LastRefreshAt.Time
		k := domain.FormatDbTime(t)
		lastRefresh = &t
		lastRefreshKey = &k
	}
	snapshot := oauthcore.NewCredentialSnapshot(
		ProviderKey, account.Id, account.LinkedSiteId, deref(account.AccessToken),
		account.RefreshToken, lastRefresh, lastRefreshKey,
	)
	fetcher := a.fetcherForAccount(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: account.Id}, "models")
	recovery := &oauthcore.ModelRefetch{
		Writer:      a.d.Writer,
		Reader:      a.d.Reader,
		Invalidator: &oauthcore.InvalidationService{Writer: a.d.Writer, InvalidateCache: a.invalidate},
		Providers:   map[string]oauthcore.RefreshProvider{ProviderKey: a.d.Refresher},
	}
	raw, err := recovery.FetchWithRecovery(r.Context(), snapshot, func(ctx context.Context, token string) (any, error) {
		return fetcher.Fetch(ctx, token)
	}, false)
	if err != nil {
		var unauth oauthcore.ModelAccessTokenUnauthorized
		if errors.As(err, &unauth) || errors.Is(err, oauthcore.ModelAccessTokenUnauthorized{}) {
			writeMsg(w, http.StatusUnauthorized, err.Error())
			return
		}
		writeMsg(w, http.StatusBadRequest, err.Error())
		return
	}
	models, _ := raw.([]RemoteModel)
	type mappingInfo struct {
		id      string
		enabled bool
	}
	existingDict := map[string]mappingInfo{}
	rows, err := a.d.Reader.QueryContext(r.Context(), `SELECT Id, RemoteModelName, IsEnabled FROM SiteModelMappings WHERE SiteId=? COLLATE NOCASE`, account.LinkedSiteId)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var mid, name string
			var enabled int
			if rows.Scan(&mid, &name, &enabled) == nil {
				existingDict[strings.ToLower(name)] = mappingInfo{id: mid, enabled: enabled == 1}
			}
		}
	}
	items := make([]map[string]any, 0, len(models))
	for _, m := range models {
		var existingID any
		isEnabled := true
		if ex, ok := existingDict[strings.ToLower(m.Slug)]; ok {
			existingID = ex.id
			isEnabled = ex.enabled
		}
		items = append(items, map[string]any{
			"remoteModelName":     m.Slug,
			"displayName":         m.DisplayName,
			"existingMappingId":   existingID,
			"isEnabled":           isEnabled,
			"existingDisplayName": nil,
		})
	}
	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", items)
}

type xaiModelSelectionDTO struct {
	RemoteModelName *string `json:"remoteModelName"`
	DisplayName     *string `json:"displayName"`
	Selected        *bool   `json:"selected"`
}

func normalizeSelections(raw []xaiModelSelectionDTO) []ModelSelection {
	order := []string{}
	byLower := map[string]ModelSelection{}
	for _, item := range raw {
		if item.RemoteModelName == nil || strings.TrimSpace(*item.RemoteModelName) == "" {
			continue
		}
		slug := strings.TrimSpace(*item.RemoteModelName)
		disp := slug
		if item.DisplayName != nil && strings.TrimSpace(*item.DisplayName) != "" {
			disp = strings.TrimSpace(*item.DisplayName)
		}
		sel := true
		if item.Selected != nil {
			sel = *item.Selected
		}
		key := strings.ToLower(slug)
		if _, exists := byLower[key]; !exists {
			order = append(order, key)
		}
		byLower[key] = ModelSelection{Slug: slug, DisplayName: disp, Selected: sel}
	}
	out := make([]ModelSelection, 0, len(order))
	for _, k := range order {
		out = append(out, byLower[k])
	}
	return out
}

func (a *AdminAPI) importSelectedModels(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	id, ok := bindID(w, r)
	if !ok {
		return
	}
	account, err := loadAccountT(r.Context(), a.d.Reader, id)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	if account == nil || account.IsDeleted {
		writeMsg(w, http.StatusNotFound, "账号不存在")
		return
	}
	var req struct {
		Models     []xaiModelSelectionDTO `json:"models"`
		Selections []xaiModelSelectionDTO `json:"selections"`
	}
	res := mvcbind.BindPlain(r, &req)
	if res.UnsupportedMedia {
		mvcbind.WriteUnsupportedMediaTypeEmpty(w)
		return
	}
	raw := req.Models
	if len(raw) == 0 {
		raw = req.Selections
	}
	var selections []ModelSelection
	if !res.Null {
		selections = normalizeSelections(raw)
	}
	if len(selections) == 0 {
		writeMsg(w, http.StatusBadRequest, "未收到模型清单")
		return
	}
	if err := a.d.Provisioner.SyncRemoteModels(r.Context(), account.LinkedSiteId, selections); err != nil {
		writeMsg(w, http.StatusBadRequest, err.Error())
		return
	}
	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{"success": true})
}

func (a *AdminAPI) batchApplyModels(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	var req struct {
		SourceAccountId string                 `json:"sourceAccountId"`
		Models          []xaiModelSelectionDTO `json:"models"`
		Selections      []xaiModelSelectionDTO `json:"selections"`
	}
	res := mvcbind.BindPlain(r, &req)
	if res.UnsupportedMedia {
		mvcbind.WriteUnsupportedMediaTypeEmpty(w)
		return
	}
	sourceID, validSource := mvcbind.ParseGuid(req.SourceAccountId)
	if res.Null || !validSource || sourceID == emptyGUID {
		writeMsg(w, http.StatusBadRequest, "缺少源账号")
		return
	}
	source, err := loadAccountT(r.Context(), a.d.Reader, sourceID)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	if source == nil || source.IsDeleted {
		writeMsg(w, http.StatusNotFound, "源账号不存在")
		return
	}
	raw := req.Models
	if len(raw) == 0 {
		raw = req.Selections
	}
	selections := normalizeSelections(raw)
	if len(selections) == 0 {
		writeMsg(w, http.StatusBadRequest, "未收到模型清单")
		return
	}
	rows, err := a.d.Reader.QueryContext(r.Context(), accountColumnsSQL+` WHERE IsDeleted=0`)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	members, err := collectAccounts(rows)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	type batchResult struct {
		AccountId   string  `json:"accountId"`
		DisplayName string  `json:"displayName"`
		Ok          bool    `json:"ok"`
		Error       *string `json:"error"`
	}
	results := make([]batchResult, 0, len(members))
	succeeded, failed := 0, 0
	for _, member := range members {
		if !strings.EqualFold(member.Id, source.Id) {
			failed++
			msg := "无法验证该账号的模型权限，已跳过；请逐账号拉取并同步模型"
			results = append(results, batchResult{AccountId: member.Id, DisplayName: member.DisplayName, Ok: false, Error: &msg})
			continue
		}
		if err := a.d.Provisioner.SyncRemoteModels(r.Context(), member.LinkedSiteId, selections); err != nil {
			if r.Context().Err() != nil {
				mvcbind.WriteInternalError(w)
				return
			}
			failed++
			msg := err.Error()
			results = append(results, batchResult{AccountId: member.Id, DisplayName: member.DisplayName, Ok: false, Error: &msg})
			continue
		}
		succeeded++
		results = append(results, batchResult{AccountId: member.Id, DisplayName: member.DisplayName, Ok: true, Error: nil})
	}
	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{
		"results":   results,
		"succeeded": succeeded,
		"failed":    failed,
	})
}

func (a *AdminAPI) importCredential(w http.ResponseWriter, r *http.Request) {
	if !a.requireFeature(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImportCredentialBytes)
	q := r.URL.Query()
	name := strings.TrimSpace(q.Get("name"))
	var networkMode *int
	if raw := strings.TrimSpace(q.Get("networkMode")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			networkMode = &v
		}
	}
	var proxyProfileID *string
	if raw := strings.TrimSpace(q.Get("proxyProfileId")); raw != "" {
		proxyProfileID = &raw
	}
	selection, err := netpolicy.ImportSelection(networkMode, proxyProfileID)
	if err != nil {
		writeXaiError(w, "", err)
		return
	}
	importOp, err := netpolicy.PrepareOperation(r.Context(), a.d.Operations, selection)
	if err != nil {
		writeXaiError(w, "", err)
		return
	}
	type credentialInputFile struct {
		fileName string
		payload  string
	}
	var parseResults []credentialInputFile
	ct := r.Header.Get("Content-Type")
	if strings.Contains(strings.ToLower(ct), "multipart/form-data") {
		if err := r.ParseMultipartForm(maxImportCredentialBytes); err == nil && r.MultipartForm != nil {
			for _, fhs := range r.MultipartForm.File {
				for _, fh := range fhs {
					f, err := fh.Open()
					if err != nil {
						continue
					}
					b, _ := io.ReadAll(f)
					_ = f.Close()
					parseResults = append(parseResults, credentialInputFile{fileName: fh.Filename, payload: string(b)})
				}
			}
		}
	}
	if len(parseResults) == 0 {
		rawBytes, err := io.ReadAll(r.Body)
		if err != nil {
			writeMsg(w, http.StatusBadRequest, "读取请求体失败："+err.Error())
			return
		}
		fn := name
		if fn == "" {
			fn = "grok_credential.json"
		}
		parseResults = append(parseResults, credentialInputFile{fileName: fn, payload: string(rawBytes)})
	}

	successes := make([]map[string]any, 0)
	failures := make([]map[string]any, 0)
	for _, item := range parseResults {
		at, rt, exp, email, disp, err := parseCredentialJSON(item.payload)
		if err != nil {
			failures = append(failures, map[string]any{"fileName": item.fileName, "error": err.Error()})
			continue
		}
		if strings.TrimSpace(at) == "" && strings.TrimSpace(rt) == "" {
			failures = append(failures, map[string]any{"fileName": item.fileName, "error": "凭证 JSON 缺少 access_token 或 refresh_token"})
			continue
		}
		resolvedName := strings.TrimSpace(disp)
		if resolvedName == "" {
			base := filepath.Base(item.fileName)
			resolvedName = strings.TrimSuffix(base, filepath.Ext(base))
		}
		input := ProvisionInput{
			DisplayName:    resolvedName,
			Email:          optionalStrPtr(email),
			AccessToken:    at,
			RefreshToken:   optionalStrPtr(rt),
			TokenType:      strPtr("bearer"),
			TokenExpiresAt: exp,
		}
		existing := a.findMatchingAccount(r.Context(), input.RefreshToken, input.Email, input.AccessToken)
		op := importOp
		if selection == nil && existing != nil {
			idCopy := netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: existing.Id}
			op.Account = &idCopy
		}
		if a.d.NetworkFactory != nil && selection == nil && existing == nil && strings.TrimSpace(input.AccessToken) == "" {
			failures = append(failures, map[string]any{
				"fileName": item.fileName,
				"error":    "An explicit network selection is required for credentials whose account cannot be identified before refresh.",
			})
			continue
		}
		if strings.TrimSpace(input.AccessToken) == "" && !isBlankPtr(input.RefreshToken) {
			tokens, err := a.oauthForOperation(op, "credential-import").RefreshToken(r.Context(), *input.RefreshToken)
			if err != nil {
				failures = append(failures, map[string]any{"fileName": item.fileName, "error": err.Error()})
				continue
			}
			input.AccessToken = tokens.AccessToken
			if strings.TrimSpace(tokens.RefreshToken) != "" {
				input.RefreshToken = strPtr(tokens.RefreshToken)
			}
			input.TokenExpiresAt = tokens.ExpiresAt
			input.ExternalUserID = tokens.ExternalUserID
			if tokens.Email != nil && strings.TrimSpace(*tokens.Email) != "" {
				input.Email = tokens.Email
			}
		}
		acct, err := a.d.Provisioner.ProvisionFromTokens(r.Context(), input, &op, selection != nil)
		if err != nil {
			failures = append(failures, map[string]any{"fileName": item.fileName, "error": err.Error()})
			continue
		}
		successes = append(successes, a.toSummary(acct))
	}

	mvcbind.WriteJSON(w, http.StatusOK, "application/json; charset=utf-8", map[string]any{
		"successes": successes,
		"failures":  failures,
	})
}

func (a *AdminAPI) findMatchingAccount(ctx context.Context, rt, email *string, at string) *domain.XaiAccount {
	rows, err := a.d.Reader.QueryContext(ctx, accountColumnsSQL+` WHERE IsDeleted=0 AND ((?<>'' AND RefreshToken=?) OR (?<>'' AND Email=?) OR (?<>'' AND AccessToken=?)) LIMIT 1`,
		deref(rt), storage.SealText(deref(rt)), deref(email), deref(email), at, storage.SealText(at))
	if err != nil {
		return nil
	}
	accounts, err := collectAccounts(rows)
	if err != nil || len(accounts) == 0 {
		return nil
	}
	return accounts[0]
}

// parseCredentialJSON 解析 Grok CLI auth.json（OIDC 前缀优先于 /sign-in）或平铺 JSON。
func parseCredentialJSON(rawJSON string) (accessToken, refreshToken string, expiresAt *time.Time, email, displayName string, err error) {
	dec := json.NewDecoder(strings.NewReader(rawJSON))
	var root map[string]json.RawMessage
	if err := dec.Decode(&root); err != nil {
		var anyVal any
		if uerr := json.Unmarshal([]byte(rawJSON), &anyVal); uerr != nil {
			return "", "", nil, "", "", uerr
		}
		return "", "", nil, "", "", nil
	}
	for k, v := range root {
		var entry map[string]json.RawMessage
		if json.Unmarshal(v, &entry) != nil || entry == nil {
			continue
		}
		key := jsonString(entry, "key")
		if strings.TrimSpace(key) == "" {
			continue
		}
		isOIDC := strings.HasPrefix(strings.ToLower(k), "https://auth.x.ai::")
		isLegacy := strings.Contains(strings.ToLower(k), "/sign-in")
		if !isOIDC && !isLegacy {
			continue
		}
		// OIDC 条目优先级高于 /sign-in legacy（Go map 遍历无序，遇到 OIDC 直接覆盖）。
		if isOIDC || strings.TrimSpace(accessToken) == "" {
			accessToken = key
		}
		if rt := jsonString(entry, "refresh_token"); strings.TrimSpace(rt) != "" && (isOIDC || strings.TrimSpace(refreshToken) == "") {
			refreshToken = rt
		}
		if exp := jsonString(entry, "expires_at"); strings.TrimSpace(exp) != "" {
			if parsed, perr := mvcbind.ParseDateTimeOffset(exp); perr == nil && (isOIDC || expiresAt == nil) {
				expiresAt = &parsed
			}
		}
		if isOIDC {
			break
		}
	}
	email = jsonString(root, "email")
	displayName = jsonString(root, "display_name")
	if strings.TrimSpace(accessToken) == "" {
		accessToken = jsonString(root, "access_token")
	}
	if strings.TrimSpace(refreshToken) == "" {
		refreshToken = jsonString(root, "refresh_token")
	}
	return accessToken, refreshToken, expiresAt, email, displayName, nil
}

func jsonString(m map[string]json.RawMessage, field string) string {
	raw, ok := m[field]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func (a *AdminAPI) toSummary(acct *domain.XaiAccount) map[string]any {
	return map[string]any{
		"id":                 acct.Id,
		"displayName":        acct.DisplayName,
		"email":              acct.Email,
		"userId":             acct.ExternalUserId,
		"planType":           "SuperGrok",
		"isEnabled":          acct.IsEnabled,
		"requiresReauth":     acct.RequiresReauth,
		"isQuotaCooling":     false,
		"quotaCoolingUntil":  nil,
		"lastQuotaCheckedAt": formatDbTimeISO(acct.LastQuotaCheckedAt),
		"windows":            a.restoreWindows(acct.LastQuotaRawJson),
		"tokenExpiresAt":     formatDbTimeISO(acct.TokenExpiresAt),
		"createdAt":          acct.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
		"linkedSiteId":       acct.LinkedSiteId,
	}
}

func (a *AdminAPI) restoreWindows(lastQuotaRaw *string) []map[string]any {
	if isBlankPtr(lastQuotaRaw) {
		return []map[string]any{}
	}
	raw, err := base64.StdEncoding.DecodeString(*lastQuotaRaw)
	if err != nil {
		return []map[string]any{}
	}
	now := a.now()
	snapshot, err := Parse(raw, now.Unix())
	if err != nil {
		return []map[string]any{}
	}
	resetLabel := "N/A"
	if snapshot.ResetsAtSeconds != nil {
		resetLabel = time.Unix(*snapshot.ResetsAtSeconds, 0).Local().Format("01-02 15:04")
	}
	return []map[string]any{
		{
			"id":          "grok_credits",
			"label":       DescribeWindow(snapshot.ResetsAtSeconds, now.Unix()),
			"usedPercent": snapshot.UsedPercent,
			"resetLabel":  resetLabel,
		},
	}
}

func formatDbTimeISO(t *domain.DbTime) *string {
	if t == nil {
		return nil
	}
	s := t.Time.UTC().Format(time.RFC3339Nano)
	return &s
}

func optionalStrPtr(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	v := s
	return &v
}

func writeMsg(w http.ResponseWriter, status int, msg string) {
	mvcbind.WriteJSON(w, status, "application/json; charset=utf-8", map[string]any{"message": msg})
}

func writeXaiError(w http.ResponseWriter, prefix string, err error) {
	var pe *netpolicy.PolicyError
	if errors.As(err, &pe) {
		mvcbind.WriteJSON(w, http.StatusBadRequest, "application/json; charset=utf-8", map[string]any{
			"code":    pe.Code,
			"message": pe.Message,
		})
		return
	}
	writeMsg(w, http.StatusBadRequest, prefix+err.Error())
}
