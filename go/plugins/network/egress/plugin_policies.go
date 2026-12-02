package egress

// 账号网络策略管理端点（对齐 .NET AccountNetworkPoliciesApiController.cs）。
// 发现端点不依赖开发者设置页可见性门禁（仅 capabilities 读全局开关）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kaixin1995/AITool/go/internal/domain"
)

func (p *Plugin) mountNetworkPolicies(r chi.Router) {
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !p.oauthFeaturesEnabled(req.Context()) {
				writeJSON(w, http.StatusNotFound, map[string]string{"message": "OAuth 账号功能未启用"})
				return
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Get("/capabilities", p.policyCapabilities)
	r.Get("/proxy-options", p.policyProxyOptions)
	r.Get("/", p.policyList)
	r.Post("/summary", p.policySummary)
	r.Put("/", p.policySet)
	r.Post("/batch", p.policyBatch)
}

func (p *Plugin) policyCapabilities(w http.ResponseWriter, r *http.Request) {
	// 就绪 = 管线常备 true && 代理方案开关开（客户端据此隐藏 UI）。
	okData(w, map[string]any{"ready": p.proxyProfilesEnabled(r.Context())})
}

func (p *Plugin) policyProxyOptions(w http.ResponseWriter, r *http.Request) {
	rows, err := p.store.Reader.QueryContext(r.Context(),
		"SELECT Id, Name, IsEnabled, Revision, ProtectedUsername, ProtectedPassword FROM ProxyProfiles ORDER BY SortOrder, Name")
	if err != nil {
		fail(w, http.StatusInternalServerError, "读取代理方案失败", "storage_error")
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, name string
		var enabled bool
		var revision int64
		var pu, pp sql.NullString
		if err := rows.Scan(&id, &name, &enabled, &revision, &pu, &pp); err != nil {
			fail(w, http.StatusInternalServerError, "读取代理方案失败", "storage_error")
			return
		}
		hasCreds := (pu.Valid && pu.String != "") || (pp.Valid && pp.String != "")
		out = append(out, map[string]any{
			"id": strings.ToLower(id), "name": name, "isEnabled": enabled,
			"revision": revision, "hasCredentials": hasCreds,
		})
	}
	okData(w, out)
}

type identityKey struct {
	provider string
	id       string
}

// listAllAccounts 全量账号身份投影（仅 ID，绝不物化含令牌实体）。
func (p *Plugin) listAllAccounts(ctx context.Context) []AccountIdentity {
	result := []AccountIdentity{}
	providers := []struct {
		table    string
		provider string
		live     string
	}{
		{"CodexAccounts", "codex", "1=1"},
		{"GoogleAccounts", "google", "1=1"},
		{"KimiAccounts", "kimi", "IsDeleted=0"},
		{"XaiAccounts", "xai", "IsDeleted=0"},
		{"DeviceOAuthAccounts", "device-oauth", "IsDeleted=0"},
	}
	for _, src := range providers {
		query := "SELECT Id FROM " + src.table
		if src.live != "1=1" {
			query += " WHERE " + src.live
		}
		rows, err := p.store.Reader.QueryContext(ctx, query)
		if err != nil {
			continue
		}
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				result = append(result, AccountIdentity{ProviderKey: src.provider, AccountID: strings.ToLower(id)})
			}
		}
		rows.Close()
	}
	return result
}

func (p *Plugin) policyList(w http.ResponseWriter, r *http.Request) {
	providerKey := r.URL.Query().Get("providerKey")
	accountID := r.URL.Query().Get("accountId")
	if providerKey != "" && !ValidProvider(providerKey) ||
		accountID == "00000000-0000-0000-0000-000000000000" {
		fail(w, http.StatusBadRequest, "Invalid account identity.", "invalid_account_identity")
		return
	}
	accounts := p.listAllAccounts(r.Context())
	filtered := accounts[:0:0]
	for _, a := range accounts {
		if (providerKey == "" || a.ProviderKey == providerKey) &&
			(accountID == "" || strings.EqualFold(a.AccountID, accountID)) {
			filtered = append(filtered, a)
		}
	}
	p.writeSummaries(w, r, filtered)
}

func (p *Plugin) policySummary(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Accounts []AccountIdentity `json:"accounts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Accounts == nil ||
		len(payload.Accounts) > 1000 {
		fail(w, http.StatusBadRequest, "Invalid account identities (maximum 1000).", "invalid_account_identity")
		return
	}
	existing := map[identityKey]bool{}
	for _, a := range p.listAllAccounts(r.Context()) {
		existing[identityKey{a.ProviderKey, strings.ToLower(a.AccountID)}] = true
	}
	seen := map[identityKey]bool{}
	var filtered []AccountIdentity
	for _, a := range payload.Accounts {
		if !ValidProvider(a.ProviderKey) || a.AccountID == "" ||
			a.AccountID == "00000000-0000-0000-0000-000000000000" {
			fail(w, http.StatusBadRequest, "Invalid account identities (maximum 1000).", "invalid_account_identity")
			return
		}
		key := identityKey{a.ProviderKey, strings.ToLower(a.AccountID)}
		if existing[key] && !seen[key] {
			seen[key] = true
			filtered = append(filtered, AccountIdentity{ProviderKey: a.ProviderKey, AccountID: strings.ToLower(a.AccountID)})
		}
	}
	p.writeSummaries(w, r, filtered)
}

func (p *Plugin) policySet(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		ProviderKey      string          `json:"providerKey"`
		AccountID        string          `json:"accountId"`
		NetworkSelection json.RawMessage `json:"networkSelection"`
		ExpectedRevision *string         `json:"expectedRevision"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		fail(w, http.StatusBadRequest, "请求体解析失败", "invalid_input")
		return
	}
	selection, serr := parseSelection(payload.NetworkSelection)
	if !ValidProvider(payload.ProviderKey) || payload.AccountID == "" ||
		payload.AccountID == "00000000-0000-0000-0000-000000000000" || serr != nil {
		fail(w, http.StatusBadRequest, "An explicit network selection and account identity are required.", "invalid_network_selection")
		return
	}
	account := AccountIdentity{ProviderKey: payload.ProviderKey, AccountID: strings.ToLower(payload.AccountID)}
	if _, err := p.store.Set(r.Context(), account, selection, payload.ExpectedRevision); err != nil {
		p.writePolicyError(w, err)
		return
	}
	summaries := p.buildSummaries(r.Context(), []AccountIdentity{account})
	if len(summaries) != 1 {
		fail(w, http.StatusInternalServerError, "策略读取失败", "storage_error")
		return
	}
	okData(w, summaries[0])
}

func (p *Plugin) policyBatch(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Accounts         []AccountIdentity `json:"accounts"`
		NetworkSelection json.RawMessage   `json:"networkSelection"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Accounts == nil ||
		len(payload.Accounts) < 1 || len(payload.Accounts) > 1000 {
		fail(w, http.StatusBadRequest, "Accounts and an explicit network selection are required (maximum 1000).", "invalid_network_selection")
		return
	}
	selection, serr := parseSelection(payload.NetworkSelection)
	if serr != nil {
		fail(w, http.StatusBadRequest, "Accounts and an explicit network selection are required (maximum 1000).", "invalid_network_selection")
		return
	}
	for _, a := range payload.Accounts {
		if !ValidProvider(a.ProviderKey) || a.AccountID == "" ||
			a.AccountID == "00000000-0000-0000-0000-000000000000" {
			fail(w, http.StatusBadRequest, "Accounts and an explicit network selection are required (maximum 1000).", "invalid_network_selection")
			return
		}
	}
	results := []map[string]any{}
	succeeded := 0
	seen := map[identityKey]bool{}
	for _, account := range payload.Accounts {
		account.AccountID = strings.ToLower(account.AccountID)
		key := identityKey{account.ProviderKey, account.AccountID}
		if seen[key] {
			continue
		}
		seen[key] = true
		entry := map[string]any{
			"providerKey": account.ProviderKey, "accountId": account.AccountID,
			"success": true, "errorCode": nil, "error": nil,
		}
		if _, err := p.store.Set(r.Context(), account, selection, nil); err != nil {
			code, msg := "storage_error", err.Error()
			if pe, isPE := err.(*PolicyError); isPE {
				code, msg = pe.Code, pe.Message
			}
			entry["success"] = false
			entry["errorCode"] = code
			entry["error"] = msg
		} else {
			succeeded++
		}
		results = append(results, entry)
	}
	okData(w, map[string]any{"results": results, "succeeded": succeeded, "failed": len(results) - succeeded})
}

// writeSummaries 汇总写回（每方案只解析一次；失败保持 fail-closed）。
func (p *Plugin) writeSummaries(w http.ResponseWriter, r *http.Request, accounts []AccountIdentity) {
	okData(w, p.buildSummaries(r.Context(), accounts))
}

func (p *Plugin) buildSummaries(ctx context.Context, accounts []AccountIdentity) []map[string]any {
	// 策略行 → 键映射。
	policies := map[identityKey]policyRow{}
	rows, err := p.store.Reader.QueryContext(ctx, "SELECT ProviderKey, AccountId, Mode, ProxyProfileId, Revision FROM AccountNetworkPolicies")
	if err == nil {
		for rows.Next() {
			var pk, aid string
			var mode int
			var profileID, revision sql.NullString
			if rows.Scan(&pk, &aid, &mode, &profileID, &revision) == nil {
				row := policyRow{Mode: mode}
				if profileID.Valid {
					v := profileID.String
					row.ProxyProfileID = &v
				}
				if revision.Valid {
					v := revision.String
					row.Revision = &v
				}
				policies[identityKey{pk, strings.ToLower(aid)}] = row
			}
		}
		rows.Close()
	}
	// 方案名映射。
	names := map[string]string{}
	profileRows, err := p.store.Reader.QueryContext(ctx, "SELECT Id, Name FROM ProxyProfiles")
	if err == nil {
		for profileRows.Next() {
			var id, name string
			if profileRows.Scan(&id, &name) == nil {
				names[strings.ToLower(id)] = name
			}
		}
		profileRows.Close()
	}
	// 引用方案逐个解析错误码（每 Id 一次；失败 fail-closed 记码）。
	resolveErrors := map[string]string{}
	{
		seen := map[string]bool{}
		for _, a := range accounts {
			policy, ok := policies[identityKey{a.ProviderKey, strings.ToLower(a.AccountID)}]
			if !ok || policy.Mode != ModeProxyProfile || policy.ProxyProfileID == nil {
				continue
			}
			id := strings.ToLower(*policy.ProxyProfileID)
			if seen[id] {
				continue
			}
			seen[id] = true
			if _, err := p.store.Resolve(ctx, NetworkOperationContext{
				IsolationKey: "admin-network-summary",
				Selection:    AccountNetworkSelection{Mode: ModeProxyProfile, ProxyProfileID: &id},
			}); err != nil {
				if pe, isPE := err.(*PolicyError); isPE {
					resolveErrors[id] = pe.Code
				} else {
					resolveErrors[id] = "storage_error"
				}
			} else {
				resolveErrors[id] = ""
			}
		}
	}
	out := []map[string]any{}
	for _, account := range accounts {
		policy, ok := policies[identityKey{account.ProviderKey, strings.ToLower(account.AccountID)}]
		selection := AccountNetworkSelection{Mode: ModeLegacy}
		var revision *string
		if ok {
			selection = selectionOf(&policy)
			revision = policy.Revision
		}
		var profileID *string
		var proxyName *string
		var blockReason *string
		invalid := selection.Mode != ModeLegacy && selection.Mode != ModeDirect && selection.Mode != ModeProxyProfile
		if selection.Mode == ModeProxyProfile && selection.ProxyProfileID != nil {
			profileID = selection.ProxyProfileID
		}
		if selection.Mode == ModeProxyProfile && (selection.ProxyProfileID == nil ||
			*selection.ProxyProfileID == "" || *selection.ProxyProfileID == "00000000-0000-0000-0000-000000000000") {
			invalid = true
		} else if selection.Mode != ModeProxyProfile && selection.ProxyProfileID != nil {
			invalid = true
		}
		if invalid {
			blockReason = strPtr("invalid_network_selection")
		} else if profileID != nil {
			if name, has := names[*profileID]; has {
				proxyName = strPtr(name)
			}
			if code, has := resolveErrors[*profileID]; has && code != "" {
				blockReason = strPtr(code)
			} else if has && code == "" {
				blockReason = nil
			}
		}
		profileIDLower := (*string)(nil)
		if profileID != nil {
			profileIDLower = strPtr(strings.ToLower(*profileID))
		}
		out = append(out, map[string]any{
			"providerKey":      account.ProviderKey,
			"accountId":        strings.ToLower(account.AccountID),
			"networkSelection": selectionJSON(selection),
			"revision":         revision,
			"proxyProfileName": proxyName,
			"blockReason":      blockReason,
			"_profileId":       profileIDLower,
		})
	}
	return out
}

// writePolicyError 对齐 .NET PolicyError 状态码映射。
func (p *Plugin) writePolicyError(w http.ResponseWriter, err error) {
	pe, isPE := err.(*PolicyError)
	if !isPE {
		fail(w, http.StatusInternalServerError, err.Error(), "storage_error")
		return
	}
	switch pe.Code {
	case "account_network_revision_conflict":
		fail(w, http.StatusConflict, pe.Message, pe.Code)
	case "account_not_found":
		fail(w, http.StatusNotFound, pe.Message, pe.Code)
	default:
		fail(w, http.StatusBadRequest, pe.Message, pe.Code)
	}
}

var _ = domain.APIResponse[any]{}
