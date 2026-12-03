package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/storage"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/device/vendors"
)

// AdminRoutePrefix Device OAuth 管理端点挂载路径。
const AdminRoutePrefix = "/api/admin/device-oauth"

// AdminDeps 管理端点依赖。
type AdminDeps struct {
	Writer         *sql.DB
	Reader         *sql.DB
	Registry       *vendors.Registry
	Factory        *vendors.BoundVendorFactory
	Provisioner    *Provisioner
	Quota          *QuotaService
	Refresher      *Refresher
	ModelRecovery  *oauthcore.ModelRefetch
	Invalidator    *oauthcore.InvalidationService
	Operations     netpolicy.OperationPreparer
	FeatureEnabled func(ctx context.Context) (bool, error)
	Now            func() time.Time
	Logger         *slog.Logger
}

type pendingSession struct {
	mu                 sync.Mutex
	vendorKey          string
	sessionJSON        string
	deadlineUTC        time.Time
	network            *netpolicy.NetworkOperationContext
	selection          *netpolicy.AccountNetworkSelection
	completedAccountID *string
	successfulPoll     *vendors.PollResult
}

// AdminAPI Device OAuth 管理 API（挂载 /api/admin/device-oauth）。
type AdminAPI struct {
	d        AdminDeps
	mu       sync.Mutex
	sessions map[string]*pendingSession
}

// NewAdminAPI 创建管理端处理器。
func NewAdminAPI(d AdminDeps) *AdminAPI {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	return &AdminAPI{d: d, sessions: map[string]*pendingSession{}}
}

func (a *AdminAPI) now() time.Time { return a.d.Now() }

// Mount 注册全部 11 个管理端点。
func (a *AdminAPI) Mount(r chi.Router) {
	r.Get("/vendors", a.getVendors)
	r.Post("/sign-in/start", a.startSignIn)
	r.Post("/sign-in/poll", a.pollSignIn)
	r.Get("/accounts", a.getAccounts)
	r.Post("/accounts/batch-apply-models", a.batchApplyModels)
	r.Post("/accounts/{id}/toggle", a.toggleAccount)
	r.Put("/accounts/{id}", a.updateAccount)
	r.Post("/accounts/{id}/refresh-quota", a.refreshQuota)
	r.Get("/accounts/{id}/fetch-models", a.fetchModels)
	r.Post("/accounts/{id}/import-models", a.importModels)
	r.Delete("/accounts/{id}", a.deleteAccount)
}

func (a *AdminAPI) featureOn(w http.ResponseWriter, r *http.Request) bool {
	if a.d.FeatureEnabled == nil {
		return true
	}
	on, err := a.d.FeatureEnabled(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return false
	}
	if !on {
		writeAPIError(w, http.StatusNotFound, "OAuth 功能未启用", "oauth_disabled")
		return false
	}
	return true
}

func (a *AdminAPI) getVendors(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	all := a.d.Registry.All()
	type item struct {
		VendorKey          string `json:"vendorKey"`
		Label              string `json:"label"`
		ChatSupported      bool   `json:"chatSupported"`
		ModelFetchSupported bool  `json:"modelFetchSupported"`
		ModelCatalogScope  string `json:"modelCatalogScope"`
	}
	out := make([]item, 0, len(all))
	for _, v := range all {
		scope := "account"
		if v.CatalogScope() == vendors.CatalogPublicCatalog {
			scope = "public"
		}
		out = append(out, item{
			VendorKey:           v.VendorKey(),
			Label:               v.Label(),
			ChatSupported:       v.ChatSiteConfig() != nil,
			ModelFetchSupported: v.SupportsModelFetch(),
			ModelCatalogScope:   scope,
		})
	}
	writeOKData(w, out)
}

type startSignInReq struct {
	Vendor           string                           `json:"vendor"`
	NetworkSelection *netpolicy.AccountNetworkSelection `json:"networkSelection"`
}

func (a *AdminAPI) startSignIn(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	var req startSignInReq
	if !readJSONBody(w, r, &req) {
		return
	}
	v := a.d.Registry.Find(req.Vendor)
	if v == nil {
		writeAPIError(w, http.StatusBadRequest, "未知厂商 "+req.Vendor, "unknown_vendor")
		return
	}

	sessionID := netpolicy.NewGuidN()
	var netOp *netpolicy.NetworkOperationContext
	remoteVendor := v
	if a.d.Factory == nil || a.d.Factory.Operations == nil {
		if req.NetworkSelection != nil {
			writeAPIError(w, http.StatusBadRequest, "Account network binding is unavailable.", "network_policy_unavailable")
			return
		}
	} else {
		op, err := a.d.Factory.Operations.BeginOperation(r.Context(), req.NetworkSelection)
		if err != nil {
			var pe *netpolicy.PolicyError
			if errors.As(err, &pe) {
				writeAPIError(w, http.StatusBadRequest, pe.Message, pe.Code)
				return
			}
			writeAPIError(w, http.StatusBadRequest, err.Error(), "network_policy_error")
			return
		}
		netOp = &op
		bound, err := a.d.Factory.ForOperation(v.VendorKey(), op, "device-oauth-login")
		if err != nil {
			var pe *netpolicy.PolicyError
			if errors.As(err, &pe) {
				writeAPIError(w, http.StatusBadRequest, pe.Message, pe.Code)
				return
			}
			writeAPIError(w, http.StatusBadRequest, err.Error(), "network_policy_error")
			return
		}
		remoteVendor = bound
	}

	start, err := remoteVendor.StartSignIn(r.Context())
	if err != nil {
		var pe *netpolicy.PolicyError
		if errors.As(err, &pe) {
			writeAPIError(w, http.StatusBadRequest, pe.Message, pe.Code)
			return
		}
		writeJSON(w, http.StatusOK, domain.Failure("发起登录失败："+err.Error(), "sign_in_start_failed"))
		return
	}

	a.mu.Lock()
	a.sessions[sessionID] = &pendingSession{
		vendorKey:   v.VendorKey(),
		sessionJSON: start.SessionJSON,
		deadlineUTC: a.now().UTC().Add(15 * time.Minute),
		network:     netOp,
		selection:   req.NetworkSelection,
	}
	a.pruneExpiredLocked()
	a.mu.Unlock()

	writeOKData(w, map[string]any{
		"sessionId":    sessionID,
		"authorizeUrl": start.AuthorizeURL,
		"userCode":     start.UserCode,
		"instructions": start.Instructions,
	})
}

type pollSignInReq struct {
	SessionID   string  `json:"sessionId"`
	DisplayName *string `json:"displayName"`
	CallbackURL *string `json:"callbackUrl"`
}

func (a *AdminAPI) pollSignIn(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	var req pollSignInReq
	if !readJSONBody(w, r, &req) {
		return
	}
	a.mu.Lock()
	sess, ok := a.sessions[req.SessionID]
	nowUTC := a.now().UTC()
	if !ok || !nowUTC.Before(sess.deadlineUTC) {
		delete(a.sessions, req.SessionID)
		a.mu.Unlock()
		writeAPIError(w, http.StatusBadRequest, "登录会话已过期，请重新发起", "session_expired")
		return
	}
	a.mu.Unlock()

	sess.mu.Lock()
	defer sess.mu.Unlock()

	a.mu.Lock()
	active, still := a.sessions[req.SessionID]
	nowUTC = a.now().UTC()
	a.mu.Unlock()
	if !still || active != sess || !nowUTC.Before(sess.deadlineUTC) {
		writeAPIError(w, http.StatusBadRequest, "登录会话已过期，请重新发起", "session_expired")
		return
	}
	if sess.completedAccountID != nil {
		writeOKData(w, map[string]any{"status": "success", "accountId": *sess.completedAccountID})
		return
	}

	v := a.d.Registry.Find(sess.vendorKey)
	if v == nil {
		writeAPIError(w, http.StatusBadRequest, "厂商未注册", "unknown_vendor")
		return
	}

	var poll vendors.PollResult
	if sess.successfulPoll != nil {
		poll = *sess.successfulPoll
	} else {
		remoteVendor := v
		if sess.network != nil {
			if a.d.Factory == nil {
				writeAPIError(w, http.StatusBadRequest, "Account network binding is unavailable.", "network_policy_unavailable")
				return
			}
			bound, err := a.d.Factory.ForOperation(sess.vendorKey, *sess.network, "device-oauth-login")
			if err != nil {
				var pe *netpolicy.PolicyError
				if errors.As(err, &pe) {
					writeAPIError(w, http.StatusBadRequest, pe.Message, pe.Code)
					return
				}
				writeAPIError(w, http.StatusBadRequest, err.Error(), "network_policy_error")
				return
			}
			remoteVendor = bound
		}

		var perr error
		if req.CallbackURL != nil && strings.TrimSpace(*req.CallbackURL) != "" {
			poll, perr = remoteVendor.CompleteWithCallback(r.Context(), sess.sessionJSON, *req.CallbackURL)
		} else {
			poll, perr = remoteVendor.PollSignIn(r.Context(), sess.sessionJSON)
		}
		if perr != nil {
			var pe *netpolicy.PolicyError
			if errors.As(perr, &pe) {
				writeAPIError(w, http.StatusBadRequest, pe.Message, pe.Code)
				return
			}
			if errors.Is(perr, vendors.ErrCallbackUnsupported) {
				writeAPIError(w, http.StatusBadRequest, perr.Error(), "callback_not_supported")
				return
			}
			var rerr *oauthcore.RefreshRefusedError
			if errors.As(perr, &rerr) {
				a.mu.Lock()
				delete(a.sessions, req.SessionID)
				a.mu.Unlock()
				writeOKData(w, map[string]any{"status": "failed", "error": perr.Error()})
				return
			}
			if strings.Contains(perr.Error(), "会话无效") {
				a.mu.Lock()
				delete(a.sessions, req.SessionID)
				a.mu.Unlock()
				writeOKData(w, map[string]any{"status": "failed", "error": perr.Error()})
				return
			}
			writeOKData(w, map[string]any{"status": "pending", "message": "暂时出错，可重试：" + perr.Error()})
			return
		}
	}

	if poll.IsPending {
		if poll.UpdatedSessionJSON != nil && strings.TrimSpace(*poll.UpdatedSessionJSON) != "" {
			sess.sessionJSON = *poll.UpdatedSessionJSON
		}
		writeOKData(w, map[string]any{
			"status":  "pending",
			"nextUrl": poll.NextAuthorizeURL,
			"message": poll.Error,
		})
		return
	}
	if poll.Tokens == nil || poll.IsDenied || poll.IsExpired || (poll.Error != nil && *poll.Error != "") {
		a.mu.Lock()
		delete(a.sessions, req.SessionID)
		a.mu.Unlock()
		errText := "登录失败"
		if poll.Error != nil && *poll.Error != "" {
			errText = *poll.Error
		} else if poll.IsDenied {
			errText = "用户拒绝了授权"
		} else if poll.IsExpired {
			errText = "登录码已过期"
		}
		writeOKData(w, map[string]any{"status": "failed", "error": errText})
		return
	}

	pollCopy := poll
	sess.successfulPoll = &pollCopy
	userSupplied := req.DisplayName != nil && strings.TrimSpace(*req.DisplayName) != ""
	var dn *string
	if userSupplied {
		trimmed := strings.TrimSpace(*req.DisplayName)
		dn = &trimmed
	} else if poll.DisplayName != nil && strings.TrimSpace(*poll.DisplayName) != "" {
		dn = poll.DisplayName
	} else {
		dn = poll.Email
	}
	var expectedRev *int64
	if sess.network != nil {
		expectedRev = sess.network.ExpectedProfileRevision
	}
	acc, err := a.d.Provisioner.Provision(r.Context(), v, dn, poll.Email, poll.ExternalUserID, *poll.Tokens, poll.ExtraJSON, userSupplied, sess.selection, expectedRev)
	if err != nil {
		var pe *netpolicy.PolicyError
		if errors.As(err, &pe) {
			writeAPIError(w, http.StatusBadRequest, pe.Message, pe.Code)
			return
		}
		writeAPIError(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	accID := acc.Id
	sess.completedAccountID = &accID
	writeOKData(w, map[string]any{"status": "success", "accountId": accID})
}

func (a *AdminAPI) getAccounts(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	var accounts []domain.DeviceOAuthAccount
	if err := storage.QueryAll(r.Context(), a.d.Reader, &accounts, `IsDeleted = 0 ORDER BY VendorKey ASC, CreatedAt ASC`); err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	existingSites := map[string]bool{}
	var siteIDs []string
	seenSites := map[string]bool{}
	for _, acc := range accounts {
		if acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID && !seenSites[acc.LinkedSiteId] {
			seenSites[acc.LinkedSiteId] = true
			siteIDs = append(siteIDs, acc.LinkedSiteId)
		}
	}
	if len(siteIDs) > 0 {
		var sites []domain.Site
		if err := storage.QueryAll(r.Context(), a.d.Reader, &sites, `1=1`); err == nil {
			for _, s := range sites {
				existingSites[strings.ToLower(s.Id)] = true
			}
		}
	}

	type summary struct {
		ID                      string           `json:"id"`
		VendorKey               string           `json:"vendorKey"`
		VendorLabel             string           `json:"vendorLabel"`
		DisplayName             string           `json:"displayName"`
		Email                   *string          `json:"email"`
		IsEnabled               bool             `json:"isEnabled"`
		ManuallyDisabled        bool             `json:"manuallyDisabled"`
		DisabledByFeatureToggle bool             `json:"disabledByFeatureToggle"`
		RequiresReauth          bool             `json:"requiresReauth"`
		TokenExpiresAt          *string          `json:"tokenExpiresAt"`
		LinkedSiteID            string           `json:"linkedSiteId"`
		ModelImportSupported    bool             `json:"modelImportSupported"`
		CreatedAt               string           `json:"createdAt"`
		LastQuotaCheckedAt      *string          `json:"lastQuotaCheckedAt"`
		PlanType                *string          `json:"planType"`
		Windows                 []vendors.Window `json:"windows"`
	}
	out := make([]summary, 0, len(accounts))
	for _, acc := range accounts {
		v := a.d.Registry.Find(acc.VendorKey)
		vLabel := acc.VendorKey
		var cached *vendors.QuotaResult
		importSupported := false
		if v != nil {
			vLabel = v.Label()
			if acc.LastQuotaRawJson != nil {
				cached = v.ParseCachedQuota(*acc.LastQuotaRawJson)
			}
			importSupported = v.SupportsModelFetch() && v.ChatSiteConfig() != nil && existingSites[strings.ToLower(acc.LinkedSiteId)]
		}
		var expStr, checkedStr *string
		if acc.TokenExpiresAt != nil {
			s := acc.TokenExpiresAt.Time.UTC().Format(time.RFC3339Nano)
			expStr = &s
		}
		if acc.LastQuotaCheckedAt != nil {
			s := acc.LastQuotaCheckedAt.Time.UTC().Format(time.RFC3339Nano)
			checkedStr = &s
		}
		var planType *string
		windows := []vendors.Window{}
		if cached != nil {
			planType = cached.PlanType
			if cached.Windows != nil {
				windows = cached.Windows
			}
		}
		out = append(out, summary{
			ID:                      acc.Id,
			VendorKey:               acc.VendorKey,
			VendorLabel:             vLabel,
			DisplayName:             acc.DisplayName,
			Email:                   acc.Email,
			IsEnabled:               acc.IsEnabled,
			ManuallyDisabled:        acc.ManuallyDisabled,
			DisabledByFeatureToggle: acc.DisabledByFeatureToggle,
			RequiresReauth:          acc.RequiresReauth,
			TokenExpiresAt:          expStr,
			LinkedSiteID:            acc.LinkedSiteId,
			ModelImportSupported:    importSupported,
			CreatedAt:               acc.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
			LastQuotaCheckedAt:      checkedStr,
			PlanType:                planType,
			Windows:                 windows,
		})
	}
	writeOKData(w, out)
}

func (a *AdminAPI) toggleAccount(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	_ = decodeOptionalJSONBody(r, &body)
	if err := a.d.Provisioner.Toggle(r.Context(), id, body.Enabled); err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	writeJSON(w, http.StatusOK, domain.Status("已更新"))
}

func (a *AdminAPI) updateAccount(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}
	var req struct {
		DisplayName  *string `json:"displayName"`
		RefreshToken *string `json:"refreshToken"`
	}
	if !readJSONBody(w, r, &req) {
		return
	}
	if err := a.d.Provisioner.Update(r.Context(), id, req.DisplayName, req.RefreshToken); err != nil {
		if errors.Is(err, ErrAccountGone) {
			writeAPIError(w, http.StatusNotFound, "账号不存在", "account_not_found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	writeJSON(w, http.StatusOK, domain.Status("已更新"))
}

func (a *AdminAPI) refreshQuota(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}
	snap := a.d.Quota.ForceRefresh(r.Context(), id)
	writeOKData(w, snap)
}

func (a *AdminAPI) fetchModels(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}
	acc, err := loadAccount(r.Context(), a.d.Reader, id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	if acc == nil || acc.IsDeleted {
		writeAPIError(w, http.StatusNotFound, "账号不存在", "account_not_found")
		return
	}
	v := a.d.Registry.Find(acc.VendorKey)
	if v == nil || !v.SupportsModelFetch() {
		writeAPIError(w, http.StatusBadRequest, "该厂商不支持拉取模型", "not_supported")
		return
	}

	token, err := a.d.Refresher.EnsureFresh(r.Context(), id, false)
	if err != nil {
		var rerr *oauthcore.RefreshRefusedError
		if errors.As(err, &rerr) {
			if a.d.Invalidator != nil {
				at := ""
				if acc.AccessToken != nil {
					at = *acc.AccessToken
				}
				var lr *time.Time
				var lrKey *string
				if acc.LastRefreshAt != nil {
					t := acc.LastRefreshAt.Time
					lr = &t
					k := domain.FormatDbTime(t)
					lrKey = &k
				}
				_ = a.d.Invalidator.Invalidate(r.Context(), at, oauthcore.NewCredentialSnapshot(ProviderKey, acc.Id, acc.LinkedSiteId, at, acc.RefreshToken, lr, lrKey))
			}
			writeAPIError(w, http.StatusConflict, "账号需要重新授权", "oauth_reauthorization_required")
			return
		}
		if errors.Is(err, ErrAccountGone) {
			writeAPIError(w, http.StatusNotFound, "账号不存在", "account_not_found")
			return
		}
		var pe *netpolicy.PolicyError
		if errors.As(err, &pe) {
			writeAPIError(w, http.StatusBadRequest, pe.Message, pe.Code)
			return
		}
		writeAPIError(w, http.StatusServiceUnavailable, "账号令牌刷新暂时失败，请稍后重试", "oauth_refresh_unavailable")
		return
	}

	reloaded, err := loadAccount(r.Context(), a.d.Reader, id)
	if err != nil || reloaded == nil || reloaded.IsDeleted {
		writeAPIError(w, http.StatusNotFound, "账号不存在", "account_not_found")
		return
	}
	curAT := ""
	if reloaded.AccessToken != nil {
		curAT = *reloaded.AccessToken
	}
	if reloaded.LinkedSiteId != acc.LinkedSiteId || curAT != token.AccessToken || !strPtrEqual(reloaded.RefreshToken, token.RefreshToken) {
		writeAPIError(w, http.StatusServiceUnavailable, "账号凭据已变更，请重试", "oauth_refresh_unavailable")
		return
	}
	acc = reloaded

	remoteVendor := v
	if a.d.Factory != nil {
		bound, ferr := a.d.Factory.ForAccount(acc.VendorKey, acc.Id, acc.IsDeleted, "device-oauth-models")
		if ferr != nil {
			var pe *netpolicy.PolicyError
			if errors.As(ferr, &pe) {
				writeAPIError(w, http.StatusBadRequest, pe.Message, pe.Code)
				return
			}
			writeAPIError(w, http.StatusInternalServerError, ferr.Error(), domain.ErrInternal)
			return
		}
		remoteVendor = bound
	}

	var lr *time.Time
	var lrKey *string
	if acc.LastRefreshAt != nil {
		t := acc.LastRefreshAt.Time
		lr = &t
		k := domain.FormatDbTime(t)
		lrKey = &k
	}
	snap := oauthcore.NewCredentialSnapshot(ProviderKey, acc.Id, acc.LinkedSiteId, token.AccessToken, acc.RefreshToken, lr, lrKey)

	fetchFn := func(ctx context.Context, accessToken string) (any, error) {
		cur, _ := loadAccount(ctx, a.d.Reader, acc.Id)
		creds := token
		creds.AccessToken = accessToken
		extra := acc.ExtraJson
		if accessToken != token.AccessToken && cur != nil && cur.AccessToken != nil && *cur.AccessToken == accessToken {
			creds.RefreshToken = cur.RefreshToken
			if cur.TokenExpiresAt != nil {
				t := cur.TokenExpiresAt.Time
				creds.ExpiresAt = &t
			}
			extra = cur.ExtraJson
		}
		return remoteVendor.FetchModels(ctx, creds, extra)
	}

	var rawModels any
	if a.d.ModelRecovery != nil {
		rawModels, err = a.d.ModelRecovery.FetchWithRecovery(r.Context(), snap, fetchFn, false)
	} else {
		rawModels, err = fetchFn(r.Context(), token.AccessToken)
	}
	if err != nil {
		var unauth oauthcore.ModelAccessTokenUnauthorized
		if errors.As(err, &unauth) || errors.Is(err, vendors.ErrModelUnauthorized) {
			writeAPIError(w, http.StatusConflict, "账号凭据被上游拒绝，请重新授权", "oauth_reauthorization_required")
			return
		}
		var pe *netpolicy.PolicyError
		if errors.As(err, &pe) {
			writeAPIError(w, http.StatusBadRequest, pe.Message, pe.Code)
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error(), "fetch_models_failed")
		return
	}
	models, _ := rawModels.([]vendors.RemoteModel)

	hasSite := v.ChatSiteConfig() != nil && acc.LinkedSiteId != "" && acc.LinkedSiteId != emptyGUID
	if hasSite {
		s, _ := loadSite(r.Context(), a.d.Reader, acc.LinkedSiteId)
		hasSite = s != nil
	}
	mappingsByName := map[string]domain.SiteModelMapping{}
	itemsByID := map[string]domain.ModelLibraryItem{}
	if hasSite {
		var mappings []domain.SiteModelMapping
		_ = storage.QueryAll(r.Context(), a.d.Reader, &mappings, `LOWER(SiteId) = LOWER(?)`, acc.LinkedSiteId)
		for _, m := range mappings {
			k := strings.ToLower(m.RemoteModelName)
			if _, exists := mappingsByName[k]; !exists {
				mappingsByName[k] = m
			}
		}
		var items []domain.ModelLibraryItem
		_ = storage.QueryAll(r.Context(), a.d.Reader, &items, `1=1`)
		for _, it := range items {
			itemsByID[strings.ToLower(it.Id)] = it
		}
	}

	type remoteModelItem struct {
		RemoteModelName     string  `json:"remoteModelName"`
		DisplayName         string  `json:"displayName"`
		ExistingMappingID   *string `json:"existingMappingId"`
		IsEnabled           bool    `json:"isEnabled"`
		ExistingDisplayName *string `json:"existingDisplayName"`
	}
	out := make([]remoteModelItem, 0, len(models))
	seen := map[string]bool{}
	for _, m := range models {
		slug := strings.TrimSpace(m.Slug)
		if slug == "" || seen[strings.ToLower(slug)] {
			continue
		}
		seen[strings.ToLower(slug)] = true
		item := remoteModelItem{
			RemoteModelName: slug,
			DisplayName:     m.DisplayName,
		}
		if mp, ok := mappingsByName[strings.ToLower(slug)]; ok {
			mpID := mp.Id
			item.ExistingMappingID = &mpID
			item.IsEnabled = mp.IsEnabled
			if libItem, ok2 := itemsByID[strings.ToLower(mp.ModelLibraryItemId)]; ok2 {
				mn := libItem.ModelName
				item.ExistingDisplayName = &mn
			}
		}
		out = append(out, item)
	}
	writeOKData(w, out)
}

type modelSelectionReqItem struct {
	RemoteModelName string `json:"remoteModelName"`
	DisplayName     string `json:"displayName"`
	Selected        bool   `json:"selected"`
}

func (a *AdminAPI) importModels(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}
	acc, err := loadAccount(r.Context(), a.d.Reader, id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	if acc == nil || acc.IsDeleted {
		writeAPIError(w, http.StatusNotFound, "账号不存在", "account_not_found")
		return
	}
	v := a.d.Registry.Find(acc.VendorKey)
	if v == nil || !v.SupportsModelFetch() {
		writeAPIError(w, http.StatusBadRequest, "该厂商不支持拉取模型", "not_supported")
		return
	}
	if v.ChatSiteConfig() == nil || acc.LinkedSiteId == "" || acc.LinkedSiteId == emptyGUID {
		writeAPIError(w, http.StatusBadRequest, "该账号无关联聊天站点，模型目录仅供查看", "model_import_not_supported")
		return
	}
	if site, _ := loadSite(r.Context(), a.d.Reader, acc.LinkedSiteId); site == nil {
		writeAPIError(w, http.StatusBadRequest, "该账号无关联聊天站点，模型目录仅供查看", "model_import_not_supported")
		return
	}
	var body struct {
		Models []modelSelectionReqItem `json:"models"`
	}
	if !readJSONBody(w, r, &body) {
		return
	}
	sels := toModelSelections(body.Models)
	if len(sels) == 0 {
		writeAPIError(w, http.StatusBadRequest, "未收到模型清单", "empty_models")
		return
	}
	changed, err := a.d.Provisioner.SyncSelectedModels(r.Context(), id, sels)
	if err != nil {
		if errors.Is(err, ErrAccountGone) {
			writeAPIError(w, http.StatusNotFound, "账号不存在", "account_not_found")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error(), "model_import_not_supported")
		return
	}
	writeOKData(w, map[string]any{"changed": changed})
}

func (a *AdminAPI) batchApplyModels(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	var body struct {
		SourceAccountID string                  `json:"sourceAccountId"`
		Models          []modelSelectionReqItem `json:"models"`
	}
	if !readJSONBody(w, r, &body) {
		return
	}
	srcID, ok := mvcbind.ParseGuid(body.SourceAccountID)
	if !ok || srcID == emptyGUID {
		writeAPIError(w, http.StatusBadRequest, "缺少源账号", "missing_source")
		return
	}
	source, err := loadAccount(r.Context(), a.d.Reader, srcID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	if source == nil || source.IsDeleted {
		writeAPIError(w, http.StatusNotFound, "源账号不存在", "account_not_found")
		return
	}
	sels := toModelSelections(body.Models)
	if len(sels) == 0 {
		writeAPIError(w, http.StatusBadRequest, "未收到模型清单", "empty_models")
		return
	}

	var members []domain.DeviceOAuthAccount
	if err := storage.QueryAll(r.Context(), a.d.Reader, &members, `IsDeleted = 0 AND VendorKey = ?`, source.VendorKey); err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	type batchItem struct {
		AccountID   string  `json:"accountId"`
		DisplayName string  `json:"displayName"`
		Ok          bool    `json:"ok"`
		Changed     int     `json:"changed"`
		Error       *string `json:"error"`
	}
	results := make([]batchItem, 0, len(members))
	succeeded, failed := 0, 0
	for _, m := range members {
		if !strings.EqualFold(m.Id, source.Id) {
			msg := "无法验证该账号的模型权限，已跳过；请逐账号拉取并同步模型"
			results = append(results, batchItem{AccountID: m.Id, DisplayName: m.DisplayName, Ok: false, Changed: 0, Error: &msg})
			failed++
			continue
		}
		changed, syncErr := a.d.Provisioner.SyncSelectedModels(r.Context(), m.Id, sels)
		if syncErr != nil {
			if r.Context().Err() != nil {
				return
			}
			msg := syncErr.Error()
			results = append(results, batchItem{AccountID: m.Id, DisplayName: m.DisplayName, Ok: false, Changed: 0, Error: &msg})
			failed++
		} else {
			results = append(results, batchItem{AccountID: m.Id, DisplayName: m.DisplayName, Ok: true, Changed: changed, Error: nil})
			succeeded++
		}
	}
	writeOKData(w, map[string]any{
		"results":   results,
		"succeeded": succeeded,
		"failed":    failed,
	})
}

func (a *AdminAPI) deleteAccount(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id, ok := parseIDParam(w, r)
	if !ok {
		return
	}
	deleted, err := a.d.Provisioner.Delete(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	if !deleted {
		writeAPIError(w, http.StatusNotFound, "账号不存在", "account_not_found")
		return
	}
	writeJSON(w, http.StatusOK, domain.Status("已删除"))
}

func (a *AdminAPI) pruneExpiredLocked() {
	nowUTC := a.now().UTC()
	for k, v := range a.sessions {
		if !nowUTC.Before(v.deadlineUTC) {
			delete(a.sessions, k)
		}
	}
}

func parseIDParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw := chi.URLParam(r, "id")
	id, ok := mvcbind.ParseGuid(raw)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "无效的账号 Id", domain.ErrValidation)
		return "", false
	}
	return id, true
}

func readJSONBody(w http.ResponseWriter, r *http.Request, dest any) bool {
	defer func() { _ = r.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil || json.Unmarshal(data, dest) != nil {
		writeAPIError(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return false
	}
	return true
}

func decodeOptionalJSONBody(r *http.Request, dest any) error {
	defer func() { _ = r.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(data) == 0 {
		return err
	}
	return json.Unmarshal(data, dest)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeOKData(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, domain.OK[any](data))
}

func writeAPIError(w http.ResponseWriter, status int, message, code string) {
	writeJSON(w, status, domain.Failure(message, code))
}

func toModelSelections(items []modelSelectionReqItem) []ModelSelection {
	out := make([]ModelSelection, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.RemoteModelName) == "" {
			continue
		}
		out = append(out, ModelSelection{
			Slug:        strings.TrimSpace(it.RemoteModelName),
			DisplayName: strings.TrimSpace(it.DisplayName),
			Selected:    it.Selected,
		})
	}
	return out
}
