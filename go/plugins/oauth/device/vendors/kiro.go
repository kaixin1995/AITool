package vendors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	kiroPortal              = "https://app.kiro.dev"
	kiroAuthService         = "https://prod.us-east-1.auth.desktop.kiro.dev"
	kiroDefaultRegion       = "us-east-1"
	kiroBuilderIDProfileARN = "arn:aws:codewhisperer:us-east-1:638616132270:profile/AAAACCCCXXXX"
	kiroCallbackBase        = "http://127.0.0.1:17893"
	kiroSocialCallback      = kiroCallbackBase + "/oauth/callback"
	kiroAwsCallback         = kiroCallbackBase + "/oauth/callback"
	kiroDesktopUA           = "Kiro-Desktop/0.2.13 (darwin; arm64)"
)

var kiroScopes = []string{
	"codewhisperer:completions",
	"codewhisperer:analysis",
	"codewhisperer:conversations",
	"codewhisperer:transformations",
}

// KiroVendor Kiro (AWS) 厂商适配（支持 Google/GitHub 社交与 AWS Builder ID/IDC 两段回调）。
type KiroVendor struct {
	http *http.Client
	now  func() time.Time
}

func NewKiroVendor(httpClient *http.Client, now func() time.Time) *KiroVendor {
	if now == nil {
		now = time.Now
	}
	return &KiroVendor{http: httpClient, now: now}
}

func (v *KiroVendor) VendorKey() string               { return "kiro" }
func (v *KiroVendor) Label() string                   { return "Kiro（AWS）" }
func (v *KiroVendor) SupportsModelFetch() bool        { return true }
func (v *KiroVendor) CatalogScope() ModelCatalogScope { return CatalogAccountScoped }
func (v *KiroVendor) RefreshLead() time.Duration      { return 30 * time.Minute }
func (v *KiroVendor) ChatSiteConfig() *ChatSiteConfig { return nil }

func (v *KiroVendor) DefaultModels() []ModelSpec {
	return []ModelSpec{{Slug: "claude-sonnet-4-5", DisplayName: "Claude Sonnet 4.5 (Kiro)"}}
}

type kiroSession struct {
	Phase           int       `json:"Phase"` // 0=Portal 1=Aws
	IsBuilderID     bool      `json:"IsBuilderId"`
	Verifier        string    `json:"Verifier"`
	State           string    `json:"State"`
	Region          string    `json:"Region,omitempty"`
	AwsClientID     string    `json:"AwsClientId,omitempty"`
	AwsClientSecret string    `json:"AwsClientSecret,omitempty"`
	AwsVerifier     string    `json:"AwsVerifier,omitempty"`
	AwsState        string    `json:"AwsState,omitempty"`
	DeadlineUTC     time.Time `json:"DeadlineUtc"`
}

func (v *KiroVendor) StartSignIn(_ context.Context) (StartResult, error) {
	verifier, challenge := pkcePair(48)
	state := base64URL(randomBytes(24))
	authURL := fmt.Sprintf("%s/signin?state=%s&code_challenge=%s&code_challenge_method=S256&redirect_uri=%s&redirect_from=KiroIDE",
		kiroPortal,
		url.QueryEscape(state),
		url.QueryEscape(challenge),
		url.QueryEscape(kiroCallbackBase),
	)
	sess, _ := json.Marshal(kiroSession{
		Phase:       0,
		Verifier:    verifier,
		State:       state,
		DeadlineUTC: v.now().UTC().Add(15 * time.Minute),
	})
	return StartResult{
		AuthorizeURL: authURL,
		Instructions: "在浏览器完成 Kiro 登录（Google / GitHub / AWS Builder ID 均可），然后把回跳到 127.0.0.1:17893 的完整地址粘贴回来",
		SessionJSON:  string(sess),
	}, nil
}

func (v *KiroVendor) PollSignIn(_ context.Context, _ string) (PollResult, error) {
	return PollResult{IsPending: true, Error: strPtr("请粘贴回调地址完成登录")}, nil
}

func (v *KiroVendor) CompleteWithCallback(ctx context.Context, sessionJSON, callbackURL string) (PollResult, error) {
	var sess kiroSession
	if err := json.Unmarshal([]byte(sessionJSON), &sess); err != nil {
		return PollResult{}, errors.New("登录会话无效，请重新发起")
	}
	if !v.now().UTC().Before(sess.DeadlineUTC) {
		return PollResult{IsExpired: true, Error: strPtr("登录已超时，请重新发起")}, nil
	}
	u, err := url.Parse(strings.TrimSpace(callbackURL))
	if err != nil || !u.IsAbs() {
		return PollResult{Error: strPtr("回调地址无法解析，请粘贴完整的 127.0.0.1:17893 回跳地址")}, nil
	}
	q := u.Query()
	if errMsg := strings.TrimSpace(q.Get("error")); errMsg != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		if desc == "" {
			desc = errMsg
		}
		return PollResult{Error: &desc}, nil
	}
	loginOption := strings.TrimSpace(q.Get("login_option"))
	state := q.Get("state")

	if sess.Phase == 1 && state == sess.AwsState {
		code := strings.TrimSpace(q.Get("code"))
		if code == "" {
			return PollResult{Error: strPtr("AWS 回调缺少 code 参数")}, nil
		}
		if err := validateKiroRegion(sess.Region); err != nil {
			return PollResult{Error: strPtr(err.Error())}, nil
		}
		tokenResp, err := v.postJSON(ctx, fmt.Sprintf("https://oidc.%s.amazonaws.com/token", sess.Region), map[string]any{
			"clientId":     sess.AwsClientID,
			"clientSecret": sess.AwsClientSecret,
			"grantType":    "authorization_code",
			"redirectUri":  kiroAwsCallback,
			"code":         code,
			"codeVerifier": sess.AwsVerifier,
		})
		if err != nil {
			return PollResult{}, err
		}
		access := jsonGetString(tokenResp, "accessToken")
		if access == "" {
			return PollResult{Error: strPtr("AWS 返回的响应缺少 accessToken")}, nil
		}
		expSec, _ := jsonGetNumber(tokenResp, "expiresIn")
		return v.kiroSuccess(access, jsonGetString(tokenResp, "refreshToken"), expSec,
			"idc", sess.Region, jsonGetString(tokenResp, "profileArn"), sess.AwsClientID, sess.AwsClientSecret), nil
	}

	if state != sess.State {
		return PollResult{Error: strPtr("回调 state 不匹配，请重新发起登录")}, nil
	}
	portalCode := strings.TrimSpace(q.Get("code"))
	if portalCode == "" {
		return PollResult{Error: strPtr("回调缺少 code 参数")}, nil
	}
	if loginOption == "google" || loginOption == "github" {
		redirectURI := kiroSocialCallback + "?login_option=" + loginOption
		_, formBody, _, err := v.postFormWithRefusal(ctx, kiroAuthService+"/oauth/token", url.Values{
			"code":          {portalCode},
			"code_verifier": {sess.Verifier},
			"redirect_uri":  {redirectURI},
		})
		if err != nil {
			return PollResult{}, err
		}
		access := jsonGetString(formBody, "accessToken")
		if access == "" {
			access = jsonGetString(formBody, "access_token")
		}
		if access == "" {
			return PollResult{Error: strPtr("Kiro 返回的响应缺少 accessToken")}, nil
		}
		rt := jsonGetString(formBody, "refreshToken")
		if rt == "" {
			rt = jsonGetString(formBody, "refresh_token")
		}
		expSec, ok := jsonGetNumber(formBody, "expiresIn")
		if !ok {
			expSec, _ = jsonGetNumber(formBody, "expires_in")
		}
		profileArn := jsonGetString(formBody, "profileArn")
		if profileArn == "" {
			profileArn = jsonGetString(formBody, "profile_arn")
		}
		return v.kiroSuccess(access, rt, expSec, "social", kiroDefaultRegion, profileArn, "", ""), nil
	}

	if loginOption == "builderid" || loginOption == "awsidc" || loginOption == "internal" {
		issuer := strings.TrimSpace(q.Get("issuer_url"))
		region := strings.TrimSpace(q.Get("idc_region"))
		if issuer == "" || region == "" {
			return PollResult{Error: strPtr("Kiro 页面未告知 AWS 登录位置（issuer_url/idc_region 缺失）")}, nil
		}
		if err := validateKiroRegion(region); err != nil {
			return PollResult{Error: strPtr(err.Error())}, nil
		}
		regResp, err := v.postJSON(ctx, fmt.Sprintf("https://oidc.%s.amazonaws.com/client/register", region), map[string]any{
			"clientName":   "Kiro IDE",
			"clientType":   "public",
			"scopes":       kiroScopes,
			"grantTypes":   []string{"authorization_code", "refresh_token"},
			"redirectUris": []string{kiroAwsCallback},
			"issuerUrl":    issuer,
		})
		if err != nil {
			return PollResult{}, err
		}
		clientID := jsonGetString(regResp, "clientId")
		clientSecret := jsonGetString(regResp, "clientSecret")
		if clientID == "" || clientSecret == "" {
			return PollResult{Error: strPtr("AWS 客户端注册响应缺少 clientId/clientSecret")}, nil
		}
		awsVerifier, awsChallenge := pkcePair(48)
		awsState := base64URL(randomBytes(24))
		authURL := fmt.Sprintf("https://oidc.%s.amazonaws.com/authorize?response_type=code&client_id=%s&redirect_uri=%s&scopes=%s&state=%s&code_challenge=%s&code_challenge_method=S256",
			region,
			url.QueryEscape(clientID),
			url.QueryEscape(kiroAwsCallback),
			url.QueryEscape(strings.Join(kiroScopes, ",")),
			url.QueryEscape(awsState),
			url.QueryEscape(awsChallenge),
		)
		sess.Phase = 1
		sess.IsBuilderID = loginOption == "builderid"
		sess.Region = region
		sess.AwsClientID = clientID
		sess.AwsClientSecret = clientSecret
		sess.AwsVerifier = awsVerifier
		sess.AwsState = awsState
		updatedBytes, _ := json.Marshal(sess)
		updated := string(updatedBytes)
		return PollResult{
			IsPending:          true,
			NextAuthorizeURL:   &authURL,
			UpdatedSessionJSON: &updated,
			Error:              strPtr("请在打开的 AWS 页面完成 Builder ID / IAM Identity Center 登录，再粘贴新的回跳地址"),
		}, nil
	}

	return PollResult{Error: strPtr(fmt.Sprintf("Kiro 页面返回了暂不支持的登录方式（%s）", loginOption))}, nil
}

func (v *KiroVendor) kiroSuccess(access, refresh string, expiresIn float64, method, region, profileArn, clientID, clientSecret string) PollResult {
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	extra := map[string]string{"method": method, "region": region}
	if strings.TrimSpace(profileArn) != "" {
		extra["profileArn"] = strings.TrimSpace(profileArn)
	}
	if strings.TrimSpace(clientID) != "" {
		extra["clientId"] = strings.TrimSpace(clientID)
	}
	if method == "idc" && strings.TrimSpace(clientSecret) != "" {
		extra["clientSecret"] = strings.TrimSpace(clientSecret)
	}
	extraBytes, _ := json.Marshal(extra)
	extraStr := string(extraBytes)
	exp := v.now().UTC().Add(time.Duration(expiresIn * float64(time.Second)))
	return PollResult{
		Tokens: &TokenSet{
			AccessToken:  access,
			RefreshToken: optStrPtr(refresh),
			ExpiresAt:    &exp,
		},
		ExtraJSON: &extraStr,
	}
}

func (v *KiroVendor) RefreshToken(ctx context.Context, current TokenSet, extraJSON *string) (TokenSet, error) {
	rt := ""
	if current.RefreshToken != nil {
		rt = strings.TrimSpace(*current.RefreshToken)
	}
	if rt == "" {
		return TokenSet{}, refreshRefusedError("Kiro refresh_token 已失效，请重新登录")
	}
	method := tryGetExtraString(extraJSON, "method")
	if method == "" {
		method = "social"
	}
	region := tryGetExtraString(extraJSON, "region")
	if region == "" {
		region = kiroDefaultRegion
	}
	if err := validateKiroRegion(region); err != nil {
		return TokenSet{}, err
	}
	clientID := tryGetExtraString(extraJSON, "clientId")
	if method == "idc" && clientID != "" {
		_, formBody, _, err := v.postFormWithRefusal(ctx, fmt.Sprintf("https://oidc.%s.amazonaws.com/token", region), url.Values{
			"grant_type":    {"refresh_token"},
			"client_id":     {clientID},
			"client_secret": {tryGetExtraString(extraJSON, "clientSecret")},
			"refresh_token": {rt},
		})
		if err != nil {
			return TokenSet{}, err
		}
		access := jsonGetString(formBody, "accessToken")
		if access == "" {
			access = jsonGetString(formBody, "access_token")
		}
		if access == "" {
			return TokenSet{}, refreshRefusedError("Kiro refresh_token 已失效，请重新登录")
		}
		newRT := jsonGetString(formBody, "refreshToken")
		if newRT == "" {
			newRT = jsonGetString(formBody, "refresh_token")
		}
		if newRT == "" {
			newRT = rt
		}
		expSec, ok := jsonGetNumber(formBody, "expiresIn")
		if !ok {
			expSec, _ = jsonGetNumber(formBody, "expires_in")
		}
		if expSec <= 0 {
			expSec = 3600
		}
		exp := v.now().UTC().Add(time.Duration(expSec * float64(time.Second)))
		return TokenSet{AccessToken: access, RefreshToken: &newRT, ExpiresAt: &exp}, nil
	}

	payloadBytes, _ := json.Marshal(map[string]string{"refreshToken": rt})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("https://prod.%s.auth.desktop.kiro.dev/refreshToken", kiroDefaultRegion), strings.NewReader(string(payloadBytes)))
	if err != nil {
		return TokenSet{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", kiroDesktopUA)
	resp, err := v.http.Do(req)
	if err != nil {
		return TokenSet{}, fmt.Errorf("Kiro 刷新请求失败：%w", err)
	}
	defer resp.Body.Close()
	text, _ := readBodyLimited(resp, 2<<20)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		body := tryParseObject(text)
		access := jsonGetString(body, "accessToken")
		if access == "" {
			access = jsonGetString(body, "access_token")
		}
		if access == "" {
			return TokenSet{}, errors.New("Kiro 刷新响应缺少 accessToken")
		}
		newRT := jsonGetString(body, "refreshToken")
		if newRT == "" {
			newRT = jsonGetString(body, "refresh_token")
		}
		if newRT == "" {
			newRT = rt
		}
		expSec, ok := jsonGetNumber(body, "expiresIn")
		if !ok {
			expSec, _ = jsonGetNumber(body, "expires_in")
		}
		if expSec <= 0 {
			expSec = 3600
		}
		exp := v.now().UTC().Add(time.Duration(expSec * float64(time.Second)))
		return TokenSet{AccessToken: access, RefreshToken: &newRT, ExpiresAt: &exp}, nil
	}
	if resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 {
		return TokenSet{}, refreshRefusedError("Kiro refresh_token 已失效，请重新登录")
	}
	return TokenSet{}, fmt.Errorf("Kiro 刷新暂时失败：HTTP %d", resp.StatusCode)
}

func (v *KiroVendor) postJSON(ctx context.Context, targetURL string, payload map[string]any) (map[string]any, error) {
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(string(b)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	text, _ := readBodyLimited(resp, 2<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 {
			return nil, refreshRefusedError(fmt.Sprintf("Kiro/AWS 拒绝了请求（HTTP %d）", resp.StatusCode))
		}
		return nil, fmt.Errorf("Kiro/AWS HTTP %d: %s", resp.StatusCode, truncateText(text, 200))
	}
	return tryParseObject(text), nil
}

func (v *KiroVendor) postFormWithRefusal(ctx context.Context, targetURL string, form url.Values) (int, map[string]any, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := v.http.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	text, _ := readBodyLimited(resp, 2<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 {
			return resp.StatusCode, nil, text, refreshRefusedError(fmt.Sprintf("Kiro 拒绝了该授权码/token（HTTP %d）", resp.StatusCode))
		}
		return resp.StatusCode, nil, text, fmt.Errorf("Kiro HTTP %d: %s", resp.StatusCode, truncateText(text, 200))
	}
	return resp.StatusCode, tryParseObject(text), text, nil
}

func (v *KiroVendor) FetchModels(ctx context.Context, token TokenSet, extraJSON *string) ([]RemoteModel, error) {
	region := tryGetExtraString(extraJSON, "region")
	profileARN := tryGetExtraString(extraJSON, "profileArn")
	if profileARN == kiroBuilderIDProfileARN {
		profileARN = ""
	}
	if region == "" && profileARN != "" {
		parts := strings.Split(profileARN, ":")
		if len(parts) > 3 {
			region = parts[3]
		}
	}
	if region == "" {
		region = kiroDefaultRegion
	}
	if strings.TrimSpace(token.AccessToken) == "" {
		return nil, errors.New("Kiro 模型目录请求缺少 access token")
	}
	if profileARN == "" {
		profResp, err := v.sendManagementGet(ctx, region, "List-Available-Profiles", "", token.AccessToken)
		if err != nil {
			return nil, err
		}
		if profs, ok := profResp["profiles"].([]any); ok {
			for _, raw := range profs {
				if m, ok := raw.(map[string]any); ok {
					if arn := jsonGetString(m, "arn"); arn != "" {
						profileARN = arn
						break
					}
				}
			}
		}
		if profileARN == "" {
			return nil, errors.New("Kiro List-Available-Profiles 未返回可用 profile ARN")
		}
	}
	q := "origin=KIRO_CLI&profileArn=" + url.QueryEscape(profileARN)
	resp, err := v.sendManagementGet(ctx, region, "List-Available-Models", q, token.AccessToken)
	if err != nil {
		return nil, err
	}
	modelsArr, ok := resp["models"].([]any)
	if !ok {
		return nil, errors.New("Kiro List-Available-Models 响应缺少 models 数组")
	}
	defaultID := ""
	if dm := jsonGetMap(resp, "defaultModel"); dm != nil {
		defaultID = jsonGetString(dm, "modelId")
	}
	models := make([]RemoteModel, 0, len(modelsArr))
	seen := map[string]bool{}
	for _, raw := range modelsArr {
		m, ok := raw.(map[string]any)
		if !ok || m == nil {
			continue
		}
		id := jsonGetString(m, "modelId")
		if id == "" || seen[strings.ToLower(id)] {
			continue
		}
		seen[strings.ToLower(id)] = true
		name := jsonGetString(m, "modelName")
		if name == "" {
			name = id
		}
		models = append(models, RemoteModel{Slug: id, DisplayName: name})
	}
	if len(models) == 0 {
		return nil, errors.New("Kiro List-Available-Models 未返回任何可用模型")
	}
	if defaultID != "" {
		for idx, m := range models {
			if strings.EqualFold(m.Slug, defaultID) && idx > 0 {
				copy(models[1:idx+1], models[0:idx])
				models[0] = m
				break
			}
		}
	}
	return models, nil
}

func (v *KiroVendor) sendManagementGet(ctx context.Context, region, op, query, accessToken string) (map[string]any, error) {
	if err := validateKiroRegion(region); err != nil {
		return nil, err
	}
	u := fmt.Sprintf("https://management.%s.kiro.dev/%s", region, op)
	if query != "" {
		u += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrModelUnauthorized
	}
	text, _ := readBodyLimited(resp, 4<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Kiro %s 模型目录请求失败：HTTP %d: %s", op, resp.StatusCode, truncateText(text, 200))
	}
	obj := tryParseObject(text)
	if obj == nil {
		return nil, fmt.Errorf("Kiro %s 响应无法解析为 JSON", op)
	}
	return obj, nil
}

func (v *KiroVendor) QueryQuota(ctx context.Context, token TokenSet, extraJSON *string) (QuotaResult, error) {
	region := tryGetExtraString(extraJSON, "region")
	if region == "" {
		region = kiroDefaultRegion
	}
	if err := validateKiroRegion(region); err != nil {
		return QuotaResult{Success: false, Error: strPtr(err.Error())}, nil
	}
	profileARN := tryGetExtraString(extraJSON, "profileArn")
	if profileARN == kiroBuilderIDProfileARN {
		profileARN = ""
	}
	q := url.Values{
		"origin":          {"KIRO_CLI"},
		"resourceType":    {"CREDIT"},
		"isEmailRequired": {"true"},
	}
	if profileARN != "" {
		q.Set("profileArn", profileARN)
	}
	u := fmt.Sprintf("https://management.%s.kiro.dev/Get-Usage-Limits?%s", region, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return QuotaResult{Success: false, Error: strPtr("额度查询失败：" + err.Error())}, nil
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token.AccessToken))
	resp, err := v.http.Do(req)
	if err != nil {
		return QuotaResult{Success: false, Error: strPtr("额度查询失败：" + err.Error())}, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return QuotaResult{
			Success:                 false,
			Error:                   strPtr("凭证失效，请重新登录"),
			CredentialInvalid:       true,
			UpstreamUnauthorized:    resp.StatusCode == http.StatusUnauthorized,
			AccessTokenUnauthorized: resp.StatusCode == http.StatusUnauthorized,
		}, nil
	}
	text, _ := readBodyLimited(resp, 2<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return QuotaResult{Success: false, Error: strPtr(fmt.Sprintf("额度查询 HTTP %d", resp.StatusCode))}, nil
	}
	parsed := ParseKiroUsage(text)
	if parsed == nil {
		return QuotaResult{Success: false, Error: strPtr("额度响应无法解析")}, nil
	}
	return *parsed, nil
}

func (v *KiroVendor) ParseCachedQuota(rawJSON string) *QuotaResult {
	return ParseKiroUsage(rawJSON)
}

// ParseKiroUsage 解析 Kiro Get-Usage-Limits 报文。
func ParseKiroUsage(rawJSON string) *QuotaResult {
	root := tryParseObject(rawJSON)
	if root == nil {
		return nil
	}
	var windows []Window
	if list, ok := root["usageBreakdownList"].([]any); ok {
		for idx, raw := range list {
			item, ok := raw.(map[string]any)
			if !ok || item == nil {
				continue
			}
			used, _ := jsonGetNumber(item, "currentUsageWithPrecision")
			limit, _ := jsonGetNumber(item, "usageLimitWithPrecision")
			if limit > 0 {
				pct := 100 * used / limit
				if pct < 0 {
					pct = 0
				} else if pct > 100 {
					pct = 100
				}
				windows = append(windows, Window{
					ID:          fmt.Sprintf("kiro_usage_%d", idx),
					Label:       fmt.Sprintf("积分（%s/%s）", formatCreditFloat(used), formatCreditFloat(limit)),
					UsedPercent: &pct,
				})
			}
			if trial := jsonGetMap(item, "freeTrialInfo"); trial != nil {
				tLimit, _ := jsonGetNumber(trial, "usageLimitWithPrecision")
				tUsed, _ := jsonGetNumber(trial, "currentUsageWithPrecision")
				if tLimit > 0 && strings.EqualFold(jsonGetString(trial, "freeTrialStatus"), "ACTIVE") {
					pct := 100 * tUsed / tLimit
					if pct < 0 {
						pct = 0
					} else if pct > 100 {
						pct = 100
					}
					w := Window{
						ID:          fmt.Sprintf("kiro_trial_%d", idx),
						Label:       fmt.Sprintf("免费试用（%s/%s）", formatCreditFloat(tUsed), formatCreditFloat(tLimit)),
						UsedPercent: &pct,
					}
					if exp, ok := jsonGetNumber(trial, "freeTrialExpiry"); ok && exp > 0 {
						ms := int64(exp)
						if exp < 1e12 {
							ms = int64(exp * 1000)
						}
						t := time.UnixMilli(ms).UTC()
						w = w.WithResetAt(&t)
					}
					windows = append(windows, w)
				}
			}
		}
	}
	_, hasBreakdown := root["usageBreakdownList"]
	_, hasSub := root["subscriptionInfo"]
	if len(windows) == 0 && !hasBreakdown && !hasSub {
		return nil
	}
	return &QuotaResult{
		Success:  true,
		PlanType: strPtr("Kiro"),
		RawJSON:  rawJSON,
		Windows:  windows,
	}
}

func formatCreditFloat(v float64) string {
	s := fmt.Sprintf("%.2f", v)
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}

// validateKiroRegion 严格校验 AWS/Kiro region（仅允许小写字母、数字和连字符，长度 2~32，首尾为字母数字），
// 防止通过回调参数或 ExtraJson 注入域名/路径字符造成 SSRF 与凭据外泄。
func validateKiroRegion(region string) error {
	r := strings.TrimSpace(region)
	if len(r) < 2 || len(r) > 32 {
		return errors.New("Kiro region 参数非法")
	}
	for i := 0; i < len(r); i++ {
		c := r[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		isDash := c == '-'
		if !isLower && !isDigit && !isDash {
			return errors.New("Kiro region 包含非法字符")
		}
		if (i == 0 || i == len(r)-1) && isDash {
			return errors.New("Kiro region 格式非法")
		}
	}
	return nil
}
