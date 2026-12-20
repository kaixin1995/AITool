package kimi

// 补齐 .NET KimiAccountsApiController 的前端完整端点：
// start-device-flow / poll-token / accounts/{id}/refresh-token / accounts/batch-apply-models /
// import-credential / export-credential（保留原有 /device-flow 测试兼容性）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const (
	kimiEmptyGUID           = "00000000-0000-0000-0000-000000000000"
	maxImportCredentialSize = 10 * 1024 * 1024
)

func (a *AdminAPI) oauthForOperation(op netpolicy.NetworkOperationContext, purpose string) *OAuthClient {
	if a.d.NetworkFactory == nil {
		return a.d.OAuth
	}
	rt := a.d.NetworkFactory.NewOperationRoundTripper(op, purpose)
	return &OAuthClient{
		HTTP:        &http.Client{Transport: rt, Timeout: 30 * time.Second},
		Logger:      a.d.OAuth.Logger,
		Now:         a.d.OAuth.Now,
		HostName:    a.d.OAuth.HostName,
		DeviceModel: a.d.OAuth.DeviceModel,
	}
}

type startDeviceFlowRequest struct {
	DeviceID         *string                            `json:"deviceId"`
	NetworkSelection *netpolicy.AccountNetworkSelection `json:"networkSelection"`
}

func (a *AdminAPI) startDeviceFlow(w http.ResponseWriter, r *http.Request) {
	var req *startDeviceFlowRequest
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
	var sel *netpolicy.AccountNetworkSelection
	var deviceID string
	if req != nil {
		sel = req.NetworkSelection
		if req.DeviceID != nil {
			deviceID = *req.DeviceID
		}
	}
	operation, err := netpolicy.PrepareOperation(r.Context(), a.d.Operations, sel)
	if err != nil {
		if !policyBadRequest(w, err) {
			a.internalError(w, err)
		}
		return
	}
	resp, err := a.oauthForOperation(operation, "login-start").StartDeviceFlow(r.Context(), deviceID)
	if err != nil {
		a.d.Logger.Warn("Failed to start Kimi device flow", "error", err)
		writeBare(w, http.StatusBadRequest, bareMessage{"发起 Kimi 设备授权失败：" + err.Error()})
		return
	}
	now := a.d.Now()
	ttlSeconds := resp.ExpiresIn
	if ttlSeconds < 1 {
		ttlSeconds = 1
	} else if ttlSeconds > 1800 {
		ttlSeconds = 1800
	}
	serverSessionID := netpolicy.NewGuidN()
	deviceFlowSessions.mu.Lock()
	for k, existing := range deviceFlowSessions.sessions {
		if !existing.expiresAt.After(now) {
			delete(deviceFlowSessions.sessions, k)
		}
	}
	interval := time.Duration(resp.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deviceFlowSessions.sessions[serverSessionID] = &deviceFlowSession{
		deviceCode:          resp.DeviceCode,
		deviceID:            resp.DeviceID,
		expiresAt:           now.Add(time.Duration(ttlSeconds) * time.Second),
		interval:            interval,
		network:             operation,
		updateNetworkPolicy: sel != nil,
	}
	deviceFlowSessions.mu.Unlock()

	writeBare(w, http.StatusOK, map[string]any{
		"deviceCode":              resp.DeviceCode,
		"userCode":                resp.UserCode,
		"verificationUri":         resp.VerificationURI,
		"verificationUriComplete": resp.VerificationURIComplete,
		"expiresIn":               resp.ExpiresIn,
		"interval":                resp.Interval,
		"deviceId":                resp.DeviceID,
		"serverSessionId":         serverSessionID,
	})
}

type pollTokenRequest struct {
	ServerSessionId  string                             `json:"serverSessionId"`
	NetworkSelection *netpolicy.AccountNetworkSelection `json:"networkSelection"`
	DeviceCode       string                             `json:"deviceCode"`
	DeviceId         *string                            `json:"deviceId"`
	DisplayName      *string                            `json:"displayName"`
}

func (a *AdminAPI) pollToken(w http.ResponseWriter, r *http.Request) {
	var req *pollTokenRequest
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
	if req == nil || (strings.TrimSpace(req.ServerSessionId) == "" && strings.TrimSpace(req.DeviceCode) == "") {
		writeBare(w, http.StatusBadRequest, bareMessage{"DeviceCode 不能为空"})
		return
	}

	deviceFlowSessions.mu.Lock()
	issued := deviceFlowSessions.sessions[req.ServerSessionId]
	deviceFlowSessions.mu.Unlock()
	lockCode := req.DeviceCode
	if strings.TrimSpace(req.ServerSessionId) != "" && issued != nil {
		lockCode = issued.deviceCode
	}
	release, err := a.pollLocks.Acquire(r.Context(), lockCode)
	if err != nil {
		writeBare(w, http.StatusBadRequest, bareMessage{"Token 交换异常：" + err.Error()})
		return
	}
	defer release()

	now := a.d.Now()
	var pending *deviceFlowSession
	deviceFlowSessions.mu.Lock()
	if strings.TrimSpace(req.ServerSessionId) != "" {
		s, ok := deviceFlowSessions.sessions[req.ServerSessionId]
		if !ok || !s.expiresAt.After(now) {
			deviceFlowSessions.mu.Unlock()
			writeBare(w, http.StatusBadRequest, bareMessage{"登录会话无效或已过期"})
			return
		}
		cp := *s
		pending = &cp
	} else {
		for _, s := range deviceFlowSessions.sessions {
			if s.deviceCode == req.DeviceCode && s.expiresAt.After(now) {
				cp := *s
				pending = &cp
				break
			}
		}
		if (a.d.NetworkFactory != nil && pending == nil) || req.NetworkSelection != nil || (pending != nil && pending.updateNetworkPolicy) {
			deviceFlowSessions.mu.Unlock()
			writeBare(w, http.StatusBadRequest, bareMessage{"显式网络选择需要 serverSessionId"})
			return
		}
	}
	deviceFlowSessions.mu.Unlock()

	var operation netpolicy.NetworkOperationContext
	if pending != nil {
		operation = pending.network
	} else {
		operation, err = netpolicy.PrepareOperation(r.Context(), a.d.Operations, nil)
		if err != nil {
			if !policyBadRequest(w, err) {
				writeBare(w, http.StatusBadRequest, bareMessage{"Token 交换异常：" + err.Error()})
			}
			return
		}
	}
	deviceCode := req.DeviceCode
	deviceID := ""
	if req.DeviceId != nil {
		deviceID = *req.DeviceId
	}
	if pending != nil {
		deviceCode = pending.deviceCode
		if pending.deviceID != "" {
			deviceID = pending.deviceID
		}
	}

	exchange, err := a.oauthForOperation(operation, "login-poll").ExchangeDeviceCode(r.Context(), deviceCode, deviceID)
	if err != nil {
		a.d.Logger.Warn("Error while polling Kimi token", "error", err)
		writeBare(w, http.StatusBadRequest, bareMessage{"Token 交换异常：" + err.Error()})
		return
	}
	if exchange.IsPending {
		writeBare(w, http.StatusOK, map[string]any{
			"status":  "pending",
			"message": "等待用户在浏览器中授权",
		})
		return
	}
	if exchange.IsSlowDown {
		writeBare(w, http.StatusOK, map[string]any{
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
		writeBare(w, http.StatusOK, map[string]any{
			"status":           "error",
			"error":            exchange.Error,
			"errorDescription": desc,
		})
		return
	}

	displayName := "Kimi 账号"
	if req.DisplayName != nil && strings.TrimSpace(*req.DisplayName) != "" {
		displayName = *req.DisplayName
	}
	var devIDPtr *string
	if strings.TrimSpace(deviceID) != "" {
		devIDPtr = &deviceID
	}
	var rtPtr *string
	if strings.TrimSpace(exchange.TokenSet.RefreshToken) != "" {
		rt := exchange.TokenSet.RefreshToken
		rtPtr = &rt
	}
	account, err := a.d.Provisioner.ProvisionFromTokens(r.Context(), ProvisionInput{
		DisplayName:    displayName,
		DeviceID:       devIDPtr,
		AccessToken:    exchange.TokenSet.AccessToken,
		RefreshToken:   rtPtr,
		TokenType:      strPtr(exchange.TokenSet.TokenType),
		Scope:          exchange.TokenSet.Scope,
		TokenExpiresAt: exchange.TokenSet.ExpiresAt,
	}, &operation, pending != nil && pending.updateNetworkPolicy)
	if err != nil {
		a.d.Logger.Warn("Error provisioning Kimi account", "error", err)
		writeBare(w, http.StatusBadRequest, bareMessage{"Token 交换异常：" + err.Error()})
		return
	}
	deviceFlowSessions.mu.Lock()
	for k, s := range deviceFlowSessions.sessions {
		if s.deviceCode == deviceCode {
			delete(deviceFlowSessions.sessions, k)
		}
	}
	deviceFlowSessions.mu.Unlock()

	summary := a.summary(account, nil, a.selectedModelsForSite(r.Context(), account.LinkedSiteId))
	writeBare(w, http.StatusOK, map[string]any{
		"status":  "success",
		"account": summary,
	})
}

func (a *AdminAPI) refreshToken(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	id := accountIDParam(r)
	account, err := a.d.Refresher.RefreshCredential(r.Context(), id, nil)
	if err != nil {
		a.d.Logger.Warn("Failed to manually refresh Kimi account", "id", id, "error", err)
		writeBare(w, http.StatusBadRequest, bareMessage{"刷新 Token 失败：" + err.Error()})
		return
	}
	writeBare(w, http.StatusOK, a.summary(account, nil, a.selectedModelsForSite(r.Context(), account.LinkedSiteId)))
}

type batchApplyModelsRequest struct {
	SourceAccountId string            `json:"sourceAccountId"`
	Models          []importModelItem `json:"models"`
	Selections      []importModelItem `json:"selections"`
}

func (a *AdminAPI) batchApplyModels(w http.ResponseWriter, r *http.Request) {
	var req *batchApplyModelsRequest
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
	var sourceID string
	if req != nil {
		sourceID, _ = mvcbind.ParseGuid(req.SourceAccountId)
	}
	if req == nil || sourceID == "" || sourceID == kimiEmptyGUID {
		writeBare(w, http.StatusBadRequest, bareMessage{"缺少源账号"})
		return
	}
	source, err := a.account(r, sourceID)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if source == nil || source.IsDeleted {
		writeBare(w, http.StatusNotFound, bareMessage{"源账号不存在"})
		return
	}
	raw := req.Models
	if len(raw) == 0 {
		raw = req.Selections
	}
	selections := normalizeItems(raw)
	if len(selections) == 0 {
		writeBare(w, http.StatusBadRequest, bareMessage{"未收到模型清单"})
		return
	}
	rows, err := a.d.Reader.QueryContext(r.Context(), accountColumnsSQL+` WHERE IsDeleted=0`)
	if err != nil {
		a.internalError(w, err)
		return
	}
	members, err := collectAccounts(rows)
	if err != nil {
		a.internalError(w, err)
		return
	}
	type batchApplyResult struct {
		AccountId   string  `json:"accountId"`
		DisplayName string  `json:"displayName"`
		Ok          bool    `json:"ok"`
		Error       *string `json:"error"`
	}
	results := make([]batchApplyResult, 0, len(members))
	succeeded, failed := 0, 0
	for _, member := range members {
		if !strings.EqualFold(member.Id, source.Id) {
			failed++
			msg := "无法验证该账号的模型权限，已跳过；请逐账号拉取并同步模型"
			results = append(results, batchApplyResult{AccountId: member.Id, DisplayName: member.DisplayName, Ok: false, Error: &msg})
			continue
		}
		if err := a.d.Provisioner.SyncRemoteModels(r.Context(), member.LinkedSiteId, selections); err != nil {
			if r.Context().Err() != nil {
				a.internalError(w, err)
				return
			}
			failed++
			msg := err.Error()
			results = append(results, batchApplyResult{AccountId: member.Id, DisplayName: member.DisplayName, Ok: false, Error: &msg})
			continue
		}
		succeeded++
		results = append(results, batchApplyResult{AccountId: member.Id, DisplayName: member.DisplayName, Ok: true, Error: nil})
	}
	writeBare(w, http.StatusOK, map[string]any{
		"results":   results,
		"succeeded": succeeded,
		"failed":    failed,
	})
}

func (a *AdminAPI) importCredential(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImportCredentialSize)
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
		if !policyBadRequest(w, err) {
			writeBare(w, http.StatusBadRequest, bareMessage{err.Error()})
		}
		return
	}
	importOp, err := netpolicy.PrepareOperation(r.Context(), a.d.Operations, selection)
	if err != nil {
		if !policyBadRequest(w, err) {
			writeBare(w, http.StatusBadRequest, bareMessage{err.Error()})
		}
		return
	}

	type rawItem struct {
		fileName string
		payload  string
	}
	var parseResults []rawItem
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(maxImportCredentialSize); err == nil && r.MultipartForm != nil {
			for _, fhs := range r.MultipartForm.File {
				for _, fh := range fhs {
					f, err := fh.Open()
					if err != nil {
						continue
					}
					b, _ := io.ReadAll(f)
					_ = f.Close()
					parseResults = append(parseResults, rawItem{fileName: fh.Filename, payload: string(b)})
				}
			}
		}
	}
	if len(parseResults) == 0 {
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			writeBare(w, http.StatusBadRequest, bareMessage{err.Error()})
			return
		}
		fn := name
		if fn == "" {
			fn = "kimi_credential.json"
		}
		parseResults = append(parseResults, rawItem{fileName: fn, payload: string(bodyBytes)})
	}

	successes := make([]accountSummary, 0)
	failures := make([]map[string]any, 0)
	for _, item := range parseResults {
		var root map[string]json.RawMessage
		if err := json.Unmarshal([]byte(item.payload), &root); err != nil {
			failures = append(failures, map[string]any{"fileName": item.fileName, "error": err.Error()})
			continue
		}
		at := kimiJSONStr(root, "access_token")
		rt := kimiJSONStr(root, "refresh_token")
		devID := kimiJSONStr(root, "device_id")
		email := kimiJSONStr(root, "email")
		disp := kimiJSONStr(root, "display_name")

		if rawStorage, ok := root["storage"]; ok {
			var storage map[string]json.RawMessage
			if json.Unmarshal(rawStorage, &storage) == nil && storage != nil {
				if strings.TrimSpace(at) == "" {
					at = kimiJSONStr(storage, "access_token")
				}
				if strings.TrimSpace(rt) == "" {
					rt = kimiJSONStr(storage, "refresh_token")
				}
				if strings.TrimSpace(devID) == "" {
					devID = kimiJSONStr(storage, "device_id")
				}
			}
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
			DisplayName:  resolvedName,
			Email:        optStrPtr(email),
			DeviceID:     optStrPtr(devID),
			AccessToken:  at,
			RefreshToken: optStrPtr(rt),
			TokenType:    strPtr("bearer"),
		}
		existing := a.findMatchingKimiAccount(r.Context(), input.RefreshToken, input.Email, input.DeviceID, input.AccessToken)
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
			tokens, err := a.oauthForOperation(op, "credential-import").RefreshToken(r.Context(), *input.RefreshToken, deref(input.DeviceID))
			if err != nil {
				failures = append(failures, map[string]any{"fileName": item.fileName, "error": err.Error()})
				continue
			}
			input.AccessToken = tokens.AccessToken
			if strings.TrimSpace(tokens.RefreshToken) != "" {
				input.RefreshToken = strPtr(tokens.RefreshToken)
			}
			input.TokenExpiresAt = tokens.ExpiresAt
		}
		acct, err := a.d.Provisioner.ProvisionFromTokens(r.Context(), input, &op, selection != nil)
		if err != nil {
			failures = append(failures, map[string]any{"fileName": item.fileName, "error": err.Error()})
			continue
		}
		successes = append(successes, a.summary(acct, nil, a.selectedModelsForSite(r.Context(), acct.LinkedSiteId)))
	}

	writeBare(w, http.StatusOK, map[string]any{
		"successes": successes,
		"failures":  failures,
	})
}

func (a *AdminAPI) findMatchingKimiAccount(ctx context.Context, rt, email, deviceID *string, at string) *domain.KimiAccount {
	rows, err := a.d.Reader.QueryContext(ctx, accountColumnsSQL+` WHERE IsDeleted=0 AND ((?<>'' AND RefreshToken=?) OR (?<>'' AND Email=?) OR (?<>'' AND DeviceId=?) OR (?<>'' AND AccessToken=?)) LIMIT 1`,
		deref(rt), storage.SealText(deref(rt)), deref(email), deref(email), deref(deviceID), deref(deviceID), at, storage.SealText(at))
	if err != nil {
		return nil
	}
	accounts, err := collectAccounts(rows)
	if err != nil || len(accounts) == 0 {
		return nil
	}
	return accounts[0]
}

func (a *AdminAPI) exportCredential(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	rawIDs := r.URL.Query().Get("ids")
	var idList []string
	for _, part := range strings.Split(rawIDs, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if g, ok := mvcbind.ParseGuid(part); ok && g != kimiEmptyGUID {
			idList = append(idList, g)
		}
	}
	var rows *sql.Rows
	var err error
	if len(idList) > 0 {
		placeholders := strings.Repeat("?,", len(idList))
		placeholders = strings.TrimSuffix(placeholders, ",")
		args := make([]any, 0, len(idList))
		for _, id := range idList {
			args = append(args, strings.ToLower(id))
		}
		rows, err = a.d.Reader.QueryContext(r.Context(), accountColumnsSQL+` WHERE IsDeleted=0 AND LOWER(Id) IN (`+placeholders+`)`, args...)
	} else {
		rows, err = a.d.Reader.QueryContext(r.Context(), accountColumnsSQL+` WHERE IsDeleted=0`)
	}
	if err != nil {
		a.internalError(w, err)
		return
	}
	accounts, err := collectAccounts(rows)
	if err != nil {
		a.internalError(w, err)
		return
	}
	credentials := make([]map[string]any, 0, len(accounts))
	for _, acct := range accounts {
		credentials = append(credentials, map[string]any{
			"type":             "kimi",
			"display_name":     acct.DisplayName,
			"email":            acct.Email,
			"device_id":        acct.DeviceId,
			"access_token":     acct.AccessToken,
			"refresh_token":    acct.RefreshToken,
			"token_type":       acct.TokenType,
			"scope":            acct.Scope,
			"token_expires_at": formatDbTimeISO(acct.TokenExpiresAt),
			"created_at":       acct.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
		})
	}
	writeBare(w, http.StatusOK, map[string]any{
		"credentials": credentials,
	})
}

func kimiJSONStr(m map[string]json.RawMessage, field string) string {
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

func optStrPtr(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	v := s
	return &v
}

func formatDbTimeISO(t *domain.DbTime) *string {
	if t == nil {
		return nil
	}
	s := t.Time.UTC().Format(time.RFC3339Nano)
	return &s
}
