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
	copilotClientID     = "Iv1.b507a08c87ecfe98"
	copilotDeviceCodeURL = "https://github.com/login/device/code"
	copilotTokenURL     = "https://github.com/login/oauth/access_token"
	copilotV2TokenURL   = "https://api.github.com/copilot_internal/v2/token"
	copilotUserQuotaURL = "https://api.github.com/copilot_internal/user"
	copilotDefaultChat  = "https://api.githubcopilot.com"
)

// CopilotVendor GitHub Copilot 厂商适配。
type CopilotVendor struct {
	http *http.Client
	now  func() time.Time
}

func NewCopilotVendor(httpClient *http.Client, now func() time.Time) *CopilotVendor {
	if now == nil {
		now = time.Now
	}
	return &CopilotVendor{http: httpClient, now: now}
}

func (v *CopilotVendor) VendorKey() string               { return "copilot" }
func (v *CopilotVendor) Label() string                   { return "GitHub Copilot" }
func (v *CopilotVendor) SupportsModelFetch() bool        { return true }
func (v *CopilotVendor) CatalogScope() ModelCatalogScope { return CatalogAccountScoped }
func (v *CopilotVendor) RefreshLead() time.Duration      { return 8 * time.Minute }

func (v *CopilotVendor) DefaultModels() []ModelSpec {
	return []ModelSpec{
		{Slug: "gpt-5.2", DisplayName: "GPT 5.2 (Copilot)"},
		{Slug: "claude-sonnet-4.5", DisplayName: "Claude Sonnet 4.5 (Copilot)"},
		{Slug: "gemini-3-pro", DisplayName: "Gemini 3 Pro (Copilot)"},
	}
}

func (v *CopilotVendor) ChatSiteConfig() *ChatSiteConfig {
	return &ChatSiteConfig{
		BaseURL:        copilotDefaultChat,
		ProtocolType:   "OpenAI",
		SupportsOpenAI: true,
		ExtraHeaders: map[string]string{
			"Editor-Version":        "vscode/1.140.0",
			"Editor-Plugin-Version": "copilot-chat/0.68.0",
			"Copilot-Integration-Id": "vscode-chat",
			"User-Agent":            "GitHubCopilotChat/0.68.0",
			"X-GitHub-Api-Version":  "2026-01-09",
		},
	}
}

type copilotSession struct {
	DeviceCode  string    `json:"DeviceCode"`
	IntervalMs  int       `json:"IntervalMs"`
	DeadlineUTC time.Time `json:"DeadlineUtc"`
}

func (v *CopilotVendor) StartSignIn(ctx context.Context) (StartResult, error) {
	_, body, text, err := postFormJSON(ctx, v.http, copilotDeviceCodeURL, url.Values{
		"client_id": {copilotClientID},
		"scope":     {"read:user"},
	})
	if err != nil {
		return StartResult{}, err
	}
	if body == nil {
		return StartResult{}, fmt.Errorf("GitHub OAuth 响应无法解析：%s", truncateText(text, 200))
	}
	userCode := jsonGetString(body, "user_code")
	deviceCode := jsonGetString(body, "device_code")
	uri := jsonGetString(body, "verification_uri")
	if userCode == "" || deviceCode == "" || uri == "" {
		return StartResult{}, errors.New("GitHub 设备码响应不完整")
	}
	intervalMs := 5000
	if n, ok := jsonGetNumber(body, "interval"); ok && n > 0 {
		intervalMs = int(n)
	}
	expiresSec := 900.0
	if n, ok := jsonGetNumber(body, "expires_in"); ok && n > 0 {
		expiresSec = n
	}
	sess, _ := json.Marshal(copilotSession{
		DeviceCode:  deviceCode,
		IntervalMs:  intervalMs,
		DeadlineUTC: v.now().UTC().Add(time.Duration(expiresSec * float64(time.Second))),
	})
	return StartResult{
		AuthorizeURL: uri,
		UserCode:     &userCode,
		Instructions: fmt.Sprintf("请在 github.com/login/device 输入用户码 %s", userCode),
		SessionJSON:  string(sess),
	}, nil
}

func (v *CopilotVendor) PollSignIn(ctx context.Context, sessionJSON string) (PollResult, error) {
	var sess copilotSession
	if err := json.Unmarshal([]byte(sessionJSON), &sess); err != nil {
		return PollResult{}, errors.New("登录会话无效，请重新发起")
	}
	if !v.now().UTC().Before(sess.DeadlineUTC) {
		return PollResult{IsExpired: true, Error: strPtr("登录码已过期，请重新发起")}, nil
	}
	_, body, text, err := postFormJSON(ctx, v.http, copilotTokenURL, url.Values{
		"client_id":   {copilotClientID},
		"device_code": {sess.DeviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	})
	if err != nil {
		return PollResult{}, err
	}
	if body == nil {
		return PollResult{}, fmt.Errorf("GitHub OAuth 响应无法解析：%s", truncateText(text, 200))
	}
	switch jsonGetString(body, "error") {
	case "authorization_pending", "slow_down":
		return PollResult{IsPending: true}, nil
	case "access_denied":
		return PollResult{IsDenied: true, Error: strPtr("用户拒绝了授权")}, nil
	case "expired_token":
		return PollResult{IsExpired: true, Error: strPtr("登录码已过期，请重新发起")}, nil
	}
	ghToken := jsonGetString(body, "access_token")
	if ghToken == "" {
		return PollResult{Error: strPtr("GitHub 响应缺少 access_token")}, nil
	}
	ex, err := v.exchangeSessionToken(ctx, ghToken)
	if err != nil {
		if isRefreshRefusedErr(err) {
			return PollResult{Error: strPtr("Copilot 会话令牌交换被拒（该 GitHub 账号可能没有 Copilot 订阅）")}, nil
		}
		return PollResult{}, err
	}
	extraBytes, _ := json.Marshal(map[string]any{"chatBaseUrl": ex.api})
	extraStr := string(extraBytes)
	return PollResult{
		Tokens: &TokenSet{
			AccessToken:  ex.token,
			RefreshToken: &ghToken,
			ExpiresAt:    &ex.expiresAt,
		},
		ExternalUserID: optStrPtr(ex.login),
		ExtraJSON:      &extraStr,
	}, nil
}

func (v *CopilotVendor) CompleteWithCallback(_ context.Context, _, _ string) (PollResult, error) {
	return PollResult{}, ErrCallbackUnsupported
}

func (v *CopilotVendor) RefreshToken(ctx context.Context, current TokenSet, _ *string) (TokenSet, error) {
	ghToken := ""
	if current.RefreshToken != nil {
		ghToken = strings.TrimSpace(*current.RefreshToken)
	}
	if ghToken == "" {
		return TokenSet{}, refreshRefusedError("Copilot 会话令牌交换被拒绝，请重新登录")
	}
	ex, err := v.exchangeSessionToken(ctx, ghToken)
	if err != nil {
		return TokenSet{}, err
	}
	return TokenSet{
		AccessToken:  ex.token,
		RefreshToken: &ghToken,
		ExpiresAt:    &ex.expiresAt,
	}, nil
}

type copilotExchange struct {
	token     string
	expiresAt time.Time
	login     string
	api       string
}

func (v *CopilotVendor) exchangeSessionToken(ctx context.Context, githubToken string) (*copilotExchange, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, copilotV2TokenURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(githubToken))
	req.Header.Set("User-Agent", "GitHubCopilotChat/0.68.0")
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Copilot 令牌交换请求失败：%w", err)
	}
	defer resp.Body.Close()
	text, _ := readBodyLimited(resp, 2<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, refreshRefusedError("GitHub 拒绝了该 token，请重新登录")
		}
		return nil, fmt.Errorf("Copilot 令牌交换暂时失败：HTTP %d", resp.StatusCode)
	}
	body := tryParseObject(text)
	tok := jsonGetString(body, "token")
	if tok == "" {
		return nil, errors.New("Copilot 交换响应缺少 token")
	}
	expAt := v.now().UTC().Add(25 * time.Minute)
	if sec, ok := jsonGetNumber(body, "expires_at"); ok && sec > 0 {
		expAt = time.Unix(int64(sec), 0).UTC()
	}
	api := ""
	if endpoints := jsonGetMap(body, "endpoints"); endpoints != nil {
		api = jsonGetString(endpoints, "api")
	}
	return &copilotExchange{
		token:     tok,
		expiresAt: expAt,
		login:     jsonGetString(body, "login"),
		api:       api,
	}, nil
}

func (v *CopilotVendor) FetchModels(ctx context.Context, token TokenSet, extraJSON *string) ([]RemoteModel, error) {
	if strings.TrimSpace(token.AccessToken) == "" {
		return nil, errors.New("Copilot 模型目录请求缺少 access token")
	}
	baseURL := copilotModelsBaseURL(extraJSON)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token.AccessToken))
	req.Header.Set("Editor-Version", "vscode/1.140.0")
	req.Header.Set("Editor-Plugin-Version", "copilot-chat/0.68.0")
	req.Header.Set("Copilot-Integration-Id", "vscode-chat")
	req.Header.Set("User-Agent", "GitHubCopilotChat/0.68.0")
	req.Header.Set("X-GitHub-Api-Version", "2026-01-09")

	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrModelUnauthorized
	}
	text, err := readBodyLimited(resp, 4<<20)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("Copilot 会话令牌被拒绝（HTTP %d），请刷新账号凭证或重新登录后再拉取模型", resp.StatusCode)
		}
		return nil, fmt.Errorf("Copilot 模型列表 HTTP %d", resp.StatusCode)
	}
	root := tryParseObject(text)
	if root == nil {
		return nil, errors.New("Copilot 模型列表 JSON 无法解析")
	}
	dataArr, ok := root["data"].([]any)
	if !ok {
		return nil, errors.New("Copilot 模型列表缺少 data 数组")
	}
	if hasUnfetchedPage(root) {
		return nil, errors.New("Copilot 模型接口返回分页标记，但参考端点未定义分页协议；拒绝导入不完整目录")
	}
	models := make([]RemoteModel, 0, len(dataArr))
	seen := map[string]bool{}
	for _, raw := range dataArr {
		item, ok := raw.(map[string]any)
		if !ok || item == nil {
			continue
		}
		id := jsonGetString(item, "id")
		if id == "" || seen[id] {
			continue
		}
		caps := jsonGetMap(item, "capabilities")
		if jsonGetString(caps, "type") != "chat" {
			continue
		}
		if jsonGetString(item, "vendor") == "Experimental" || isInternalCopilotModel(id) {
			continue
		}
		pickerEnabled, _ := jsonGetBool(item, "model_picker_enabled")
		hasCategory := jsonGetString(item, "model_picker_category") != ""
		if !pickerEnabled && !hasCategory {
			continue
		}
		policy := jsonGetMap(item, "policy")
		hasPolicy := policy != nil
		policyEnabled := hasPolicy && jsonGetString(policy, "state") == "enabled"
		termsPending := hasPolicy && jsonGetString(policy, "terms") != ""
		if !policyEnabled && !(pickerEnabled && !hasPolicy) && !termsPending {
			continue
		}
		seen[id] = true
		disp := jsonGetString(item, "name")
		if disp == "" {
			disp = id
		}
		models = append(models, RemoteModel{Slug: id, DisplayName: disp})
	}
	if len(models) == 0 {
		return nil, errors.New("Copilot 模型接口未返回可导入的聊天模型")
	}
	return models, nil
}

func copilotModelsBaseURL(extraJSON *string) string {
	cand := tryGetExtraString(extraJSON, "chatBaseUrl")
	if cand != "" {
		u, err := url.Parse(cand)
		if err == nil && u.Scheme == "https" && u.User == nil && u.RawQuery == "" && u.Fragment == "" {
			host := strings.ToLower(u.Hostname())
			if host == "api.githubcopilot.com" || strings.HasSuffix(host, ".ghe.com") {
				return strings.TrimRight(cand, "/")
			}
		}
	}
	return copilotDefaultChat
}

func hasUnfetchedPage(root map[string]any) bool {
	if more, ok := jsonGetBool(root, "has_more"); ok && more {
		return true
	}
	return jsonGetString(root, "next_page") != "" || jsonGetString(root, "next_cursor") != ""
}

func isInternalCopilotModel(id string) bool {
	low := strings.ToLower(id)
	return strings.HasPrefix(low, "copilot-search") ||
		strings.HasPrefix(low, "exec-agent") ||
		strings.HasPrefix(low, "trajectory") ||
		strings.HasSuffix(low, "-secondary") ||
		strings.HasSuffix(low, "-tertiary") ||
		strings.HasSuffix(low, "-4th") ||
		strings.HasSuffix(low, "-free-auto")
}

func (v *CopilotVendor) QueryQuota(ctx context.Context, token TokenSet, _ *string) (QuotaResult, error) {
	ghToken := strings.TrimSpace(token.AccessToken)
	if token.RefreshToken != nil && strings.TrimSpace(*token.RefreshToken) != "" {
		ghToken = strings.TrimSpace(*token.RefreshToken)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, copilotUserQuotaURL, nil)
	if err != nil {
		return QuotaResult{Success: false, Error: strPtr("额度查询失败：" + err.Error())}, nil
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+ghToken)
	req.Header.Set("User-Agent", "GitHubCopilotChat/0.68.0")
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
			AccessTokenUnauthorized: resp.StatusCode == http.StatusUnauthorized && ghToken == strings.TrimSpace(token.AccessToken),
		}, nil
	}
	text, err := readBodyLimited(resp, 2<<20)
	if err != nil {
		return QuotaResult{Success: false, Error: strPtr("额度查询失败：" + err.Error())}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return QuotaResult{Success: false, Error: strPtr(fmt.Sprintf("额度查询 HTTP %d", resp.StatusCode))}, nil
	}
	parsed := ParseCopilotUsage(text)
	if parsed == nil {
		return QuotaResult{Success: false, Error: strPtr("额度响应无法解析")}, nil
	}
	return *parsed, nil
}

func (v *CopilotVendor) ParseCachedQuota(rawJSON string) *QuotaResult {
	return ParseCopilotUsage(rawJSON)
}

// ParseCopilotUsage 解析 GitHub Copilot quota_snapshots 报文。
func ParseCopilotUsage(rawJSON string) *QuotaResult {
	root := tryParseObject(rawJSON)
	snaps := jsonGetMap(root, "quota_snapshots")
	if snaps == nil {
		return nil
	}
	order := []string{"chat", "premium_interactions", "completions"}
	seen := map[string]bool{}
	var windows []Window
	addBucket := func(name string, raw any) {
		m, ok := raw.(map[string]any)
		if !ok || m == nil {
			return
		}
		rem, ok := jsonGetNumber(m, "percent_remaining")
		if !ok {
			return
		}
		label := name
		switch name {
		case "chat":
			label = "Chat 额度"
		case "premium_interactions":
			label = "Premium 交互额度"
		case "completions":
			label = "补全额度"
		}
		used := 100 - rem
		if used < 0 {
			used = 0
		} else if used > 100 {
			used = 100
		}
		windows = append(windows, Window{
			ID:          "copilot_" + name,
			Label:       label,
			UsedPercent: &used,
		})
	}
	for _, k := range order {
		if raw, exists := snaps[k]; exists {
			seen[k] = true
			addBucket(k, raw)
		}
	}
	for k, raw := range snaps {
		if !seen[k] {
			addBucket(k, raw)
		}
	}
	if len(windows) == 0 {
		return nil
	}
	return &QuotaResult{
		Success:  true,
		PlanType: strPtr("GitHub Copilot"),
		RawJSON:  rawJSON,
		Windows:  windows,
	}
}
