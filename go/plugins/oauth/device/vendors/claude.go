package vendors

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/headerprofile"
)

const claudeDesktopDefaultUA = "claude-cli/2.1.326 (external, local-agent, agent-sdk/0.3.326)"

const (
	claudeClientID     = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	claudeAuthorizeURL = "https://claude.ai/oauth/authorize"
	claudeTokenURL     = "https://console.anthropic.com/v1/oauth/token"
	claudeRedirectURI  = "http://localhost:54545/callback"
	claudeScopes       = "oauth:openid profile offline_access"
	// ClaudePassivePlanLabel Claude 被动额度占位文案。
	ClaudePassivePlanLabel = "Claude 订阅（额度随响应被动采集）"
)

// ClaudeVendor Claude Code 订阅（VendorKey=claude，PKCE + 粘贴回调）。
type ClaudeVendor struct {
	http     *http.Client
	profiles HeaderProfileLookup
	now      func() time.Time
}

func NewClaudeVendor(httpClient *http.Client, profiles HeaderProfileLookup, now func() time.Time) *ClaudeVendor {
	if now == nil {
		now = time.Now
	}
	return &ClaudeVendor{http: httpClient, profiles: profiles, now: now}
}

func (v *ClaudeVendor) VendorKey() string               { return "claude" }
func (v *ClaudeVendor) Label() string                   { return "Claude Code 订阅" }
func (v *ClaudeVendor) SupportsModelFetch() bool        { return true }
func (v *ClaudeVendor) CatalogScope() ModelCatalogScope { return CatalogPublicCatalog }
func (v *ClaudeVendor) RefreshLead() time.Duration      { return 30 * time.Minute }

func (v *ClaudeVendor) DefaultModels() []ModelSpec {
	return []ModelSpec{
		{Slug: "claude-sonnet-4-5", DisplayName: "Claude Sonnet 4.5"},
		{Slug: "claude-opus-4-5", DisplayName: "Claude Opus 4.5"},
		{Slug: "claude-haiku-4-5", DisplayName: "Claude Haiku 4.5"},
	}
}

func (v *ClaudeVendor) ChatSiteConfig() *ChatSiteConfig {
	return &ChatSiteConfig{
		BaseURL:           "https://api.anthropic.com",
		ProtocolType:      "Anthropic",
		SupportsAnthropic: true,
		ExtraHeaders: map[string]string{
			"anthropic-version":    "2023-06-01",
			"X-AITool-Auth-Mode":   "bearer",
			"X-AITool-Claude-OAuth": "true",
			"x-app":                "cli",
		},
	}
}

type claudeSession struct {
	Verifier    string    `json:"Verifier"`
	State       string    `json:"State"`
	DeadlineUTC time.Time `json:"DeadlineUtc"`
}

func (v *ClaudeVendor) StartSignIn(_ context.Context) (StartResult, error) {
	verifier, challenge := pkcePair(32)
	state := base64URL(randomBytes(16))
	authURL := fmt.Sprintf("%s?client_id=%s&response_type=code&redirect_uri=%s&scope=%s&code_challenge=%s&code_challenge_method=S256&state=%s",
		claudeAuthorizeURL,
		claudeClientID,
		url.QueryEscape(claudeRedirectURI),
		url.QueryEscape(claudeScopes),
		challenge,
		state,
	)
	sess, _ := json.Marshal(claudeSession{
		Verifier:    verifier,
		State:       state,
		DeadlineUTC: v.now().UTC().Add(15 * time.Minute),
	})
	return StartResult{
		AuthorizeURL: authURL,
		Instructions: "在浏览器完成 Claude 登录授权后，把回跳（localhost:54545/callback?code=…）的完整地址粘贴回来",
		SessionJSON:  string(sess),
	}, nil
}

func (v *ClaudeVendor) PollSignIn(_ context.Context, _ string) (PollResult, error) {
	return PollResult{IsPending: true, Error: strPtr("请粘贴回调地址完成登录")}, nil
}

func (v *ClaudeVendor) CompleteWithCallback(ctx context.Context, sessionJSON, callbackURL string) (PollResult, error) {
	var sess claudeSession
	if err := json.Unmarshal([]byte(sessionJSON), &sess); err != nil {
		return PollResult{}, errors.New("登录会话无效，请重新发起")
	}
	if !v.now().UTC().Before(sess.DeadlineUTC) {
		return PollResult{IsExpired: true, Error: strPtr("登录已超时，请重新发起")}, nil
	}
	u, err := url.Parse(strings.TrimSpace(callbackURL))
	if err != nil || !u.IsAbs() {
		return PollResult{Error: strPtr("回调地址无法解析，请粘贴完整的 localhost:54545/callback?code=… 地址")}, nil
	}
	q := u.Query()
	code := strings.TrimSpace(q.Get("code"))
	state := strings.TrimSpace(q.Get("state"))
	if code == "" {
		return PollResult{Error: strPtr("回调地址缺少 code 参数")}, nil
	}
	if state != sess.State {
		return PollResult{Error: strPtr("回调 state 不匹配，请重新发起登录")}, nil
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {claudeRedirectURI},
		"client_id":     {claudeClientID},
		"code_verifier": {sess.Verifier},
	}
	tokens, email, err := v.exchange(ctx, form)
	if err != nil {
		return PollResult{}, err
	}
	if tokens == nil {
		return PollResult{Error: strPtr("Claude 授权码交换失败，请重试登录")}, nil
	}
	return PollResult{Tokens: tokens, Email: email}, nil
}

func (v *ClaudeVendor) RefreshToken(ctx context.Context, current TokenSet, _ *string) (TokenSet, error) {
	rt := ""
	if current.RefreshToken != nil {
		rt = strings.TrimSpace(*current.RefreshToken)
	}
	if rt == "" {
		return TokenSet{}, refreshRefusedError("Claude refresh_token 已失效，请重新登录")
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt},
		"client_id":     {claudeClientID},
	}
	tokens, _, err := v.exchange(ctx, form)
	if err != nil {
		return TokenSet{}, err
	}
	if tokens == nil {
		return TokenSet{}, refreshRefusedError("Claude refresh_token 已失效，请重新登录")
	}
	return *tokens, nil
}

func (v *ClaudeVendor) exchange(ctx context.Context, form url.Values) (*TokenSet, *string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, claudeTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "claude-cli/2.0.14 (external, cli)")
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("Claude OAuth 请求失败：%w", err)
	}
	defer resp.Body.Close()
	text, err := readBodyLimited(resp, 2<<20)
	if err != nil {
		return nil, nil, fmt.Errorf("Claude OAuth 请求失败：%w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("Claude OAuth HTTP %d", resp.StatusCode)
	}
	body := tryParseObject(text)
	access := jsonGetString(body, "access_token")
	refresh := jsonGetString(body, "refresh_token")
	if access == "" || refresh == "" {
		return nil, nil, nil
	}
	var emailPtr *string
	if idTok := jsonGetString(body, "id_token"); idTok != "" {
		emailPtr = extractEmailFromJWT(idTok)
	}
	expSec, ok := jsonGetNumber(body, "expires_in")
	if !ok || expSec <= 0 {
		expSec = 3600
	}
	expAt := v.now().UTC().Add(time.Duration(expSec * float64(time.Second)))
	return &TokenSet{
		AccessToken:  access,
		RefreshToken: &refresh,
		ExpiresAt:    &expAt,
	}, emailPtr, nil
}

func (v *ClaudeVendor) FetchModels(ctx context.Context, _ TokenSet, _ *string) ([]RemoteModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://models.dev/api.json", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	ua := claudeDesktopDefaultUA
	if v.profiles != nil {
		if prof, ok := v.profiles.GetByKey(headerprofile.KeyClaudeCodeDesktop); ok {
			ua = "AITool"
			if prof.IsEnabled && prof.HeadersJson != nil {
				if hm, err := prof.HeaderMap(); err == nil {
					for k, val := range hm {
						if strings.EqualFold(k, "User-Agent") && strings.TrimSpace(val) != "" && !strings.ContainsAny(val, "\r\n") {
							ua = val
							break
						}
					}
				}
			}
		}
	}
	req.Header.Set("User-Agent", ua)
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	text, err := readBodyLimited(resp, 8<<20)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Claude 公共模型目录 HTTP %d", resp.StatusCode)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &root); err != nil {
		return nil, fmt.Errorf("Claude 公共模型目录 JSON 无法解析：%w", err)
	}
	var anthropic map[string]json.RawMessage
	if err := json.Unmarshal(root["anthropic"], &anthropic); err != nil || anthropic == nil {
		return nil, errors.New("Claude 公共模型目录缺少 anthropic.models 对象")
	}
	var modelsMap map[string]map[string]any
	if err := json.Unmarshal(anthropic["models"], &modelsMap); err != nil || modelsMap == nil {
		return nil, errors.New("Claude 公共模型目录缺少 anthropic.models 对象")
	}

	excludedTokens := []string{"embed", "-tts", "image", "audio", "-live", "robotics", "computer-use", "deep-research", "transcribe", "realtime", "moderation", "whisper", "dall-e", "sora"}
	result := make([]RemoteModel, 0, len(modelsMap))
	seen := map[string]bool{}
	for propName, model := range modelsMap {
		if model == nil {
			continue
		}
		id := jsonGetString(model, "id")
		if id == "" {
			id = strings.TrimSpace(propName)
		}
		if id == "" || seen[id] {
			continue
		}
		if mod := jsonGetMap(model, "modalities"); mod != nil {
			if outArr, ok := mod["output"].([]any); ok {
				hasText := false
				for _, item := range outArr {
					if s, ok := item.(string); ok && s == "text" {
						hasText = true
						break
					}
				}
				if !hasText {
					continue
				}
			}
		}
		low := strings.ToLower(id)
		skip := false
		for _, tok := range excludedTokens {
			if strings.Contains(low, tok) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		seen[id] = true
		disp := jsonGetString(model, "name")
		if disp == "" {
			disp = id
		}
		result = append(result, RemoteModel{Slug: id, DisplayName: disp})
	}
	if len(result) == 0 {
		return nil, errors.New("Claude 公共模型目录没有可用文本模型")
	}
	return result, nil
}

func (v *ClaudeVendor) QueryQuota(_ context.Context, _ TokenSet, _ *string) (QuotaResult, error) {
	return QuotaResult{Success: true, PlanType: strPtr(ClaudePassivePlanLabel)}, nil
}

func (v *ClaudeVendor) ParseCachedQuota(rawJSON string) *QuotaResult {
	root := tryParseObject(rawJSON)
	if root != nil && jsonGetString(root, "planType") == ClaudePassivePlanLabel {
		return &QuotaResult{Success: true, PlanType: strPtr(ClaudePassivePlanLabel)}
	}
	return nil
}

func extractEmailFromJWT(jwt string) *string {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	m := tryParseObject(string(raw))
	if email := jsonGetString(m, "email"); email != "" {
		return &email
	}
	return nil
}
