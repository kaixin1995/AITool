package vendors

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	minimaxClientID    = "mcode-public"
	minimaxScope       = "agent.default"
	minimaxAudience    = "agent-backend"
	minimaxDeviceGrant = "urn:ietf:params:oauth:grant-type:device_code"
	minimaxSignSecret  = "I*7Cf%WZ#S&%1RlZJ&C2"
)

type minimaxSite struct {
	key, label, account, llm, agent, platform, lang string
}

var (
	minimaxCN = minimaxSite{
		key: "minimax-cn", label: "MiniMax Code",
		account: "https://account.minimax.cn", llm: "https://agent.minimax.cn",
		agent: "https://agent.minimaxi.com", platform: "https://www.minimaxi.com", lang: "zh",
	}
	minimaxGlobal = minimaxSite{
		key: "minimax-global", label: "MiniMax Code (Global)",
		account: "https://account.minimax.io", llm: "https://agent.minimax.io",
		agent: "https://agent.minimax.io", platform: "https://platform.minimax.io", lang: "en",
	}
)

// MiniMaxVendor MiniMax Code 国内站/国际站适配器。
type MiniMaxVendor struct {
	http *http.Client
	site minimaxSite
	now  func() time.Time
}

func NewMiniMaxVendor(httpClient *http.Client, global bool, now func() time.Time) *MiniMaxVendor {
	if now == nil {
		now = time.Now
	}
	s := minimaxCN
	if global {
		s = minimaxGlobal
	}
	return &MiniMaxVendor{http: httpClient, site: s, now: now}
}

func (v *MiniMaxVendor) VendorKey() string               { return v.site.key }
func (v *MiniMaxVendor) Label() string                   { return v.site.label }
func (v *MiniMaxVendor) SupportsModelFetch() bool        { return true }
func (v *MiniMaxVendor) CatalogScope() ModelCatalogScope { return CatalogAccountScoped }
func (v *MiniMaxVendor) RefreshLead() time.Duration      { return 30 * time.Minute }

func (v *MiniMaxVendor) DefaultModels() []ModelSpec {
	return []ModelSpec{
		{Slug: "MiniMax-M3.1-Flash-Preview", DisplayName: "MiniMax M3.1 Flash Preview"},
		{Slug: "MiniMax-M3", DisplayName: "MiniMax M3"},
		{Slug: "MiniMax-M2.7", DisplayName: "MiniMax M2.7"},
		{Slug: "MiniMax-M2.7-highspeed", DisplayName: "MiniMax M2.7 Highspeed"},
	}
}

func (v *MiniMaxVendor) ChatSiteConfig() *ChatSiteConfig {
	return &ChatSiteConfig{
		BaseURL:           v.site.llm + "/mavis/api/v1/llm/v1",
		ProtocolType:      "Anthropic",
		SupportsAnthropic: true,
		ExtraHeaders: map[string]string{
			"x-api-key":          "sk-xxx",
			"User-Agent":         "MiniMaxAgent",
			"X-Mavis-Agent-Id":   "main",
			"anthropic-version":  "2023-06-01",
			"X-AITool-Auth-Mode": "bearer",
		},
	}
}

type minimaxSession struct {
	Verifier    string    `json:"Verifier"`
	DeviceCode  string    `json:"DeviceCode,omitempty"`
	UserCode    string    `json:"UserCode,omitempty"`
	PollByUser  bool      `json:"PollByUser"`
	IntervalMs  int       `json:"IntervalMs"`
	DeadlineUTC time.Time `json:"DeadlineUtc"`
}

func (v *MiniMaxVendor) StartSignIn(ctx context.Context) (StartResult, error) {
	verifier, challenge := pkcePair(32)
	status, body, _, err := postFormJSON(ctx, v.http, v.site.account+"/oauth2/device/code", url.Values{
		"client_id":             {minimaxClientID},
		"scope":                 {minimaxScope},
		"audience":              {minimaxAudience},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	})
	if err != nil {
		return StartResult{}, err
	}
	if status != http.StatusOK {
		msg := jsonGetString(body, "error")
		if msg == "" {
			msg = jsonGetString(body, "error_description")
		}
		return StartResult{}, fmt.Errorf("MiniMax OAuth HTTP %d: %s", status, msg)
	}
	userCode := jsonGetString(body, "user_code")
	deviceCode := jsonGetString(body, "device_code")
	uri := jsonGetString(body, "verification_uri")
	if uri == "" {
		uri = jsonGetString(body, "verification_url")
	}
	_, hasExpiredIn := jsonGetNumber(body, "expired_in")
	if userCode == "" || uri == "" || (deviceCode == "" && !hasExpiredIn) {
		return StartResult{}, errors.New("MiniMax 设备码响应不完整")
	}
	pollByUser := deviceCode == ""
	intervalMs := 5000
	if pollByUser {
		if n, ok := jsonGetNumber(body, "interval"); ok && n > 0 {
			intervalMs = int(n)
		}
	}
	authURL := jsonGetString(body, "verification_uri_complete")
	if authURL == "" {
		authURL = uri
	}
	sess, _ := json.Marshal(minimaxSession{
		Verifier:    verifier,
		DeviceCode:  deviceCode,
		UserCode:    userCode,
		PollByUser:  pollByUser,
		IntervalMs:  intervalMs,
		DeadlineUTC: v.now().UTC().Add(10 * time.Minute),
	})
	return StartResult{
		AuthorizeURL: authURL,
		UserCode:     &userCode,
		Instructions: fmt.Sprintf("请在浏览器中完成 MiniMax 登录并授权（用户码 %s）", userCode),
		SessionJSON:  string(sess),
	}, nil
}

func (v *MiniMaxVendor) PollSignIn(ctx context.Context, sessionJSON string) (PollResult, error) {
	var sess minimaxSession
	if err := json.Unmarshal([]byte(sessionJSON), &sess); err != nil {
		return PollResult{}, errors.New("登录会话无效，请重新发起")
	}
	if !v.now().UTC().Before(sess.DeadlineUTC) {
		return PollResult{IsExpired: true, Error: strPtr("登录码已过期，请重新发起")}, nil
	}
	form := url.Values{
		"grant_type":    {minimaxDeviceGrant},
		"client_id":     {minimaxClientID},
		"code_verifier": {sess.Verifier},
	}
	if sess.PollByUser {
		form.Set("user_code", sess.UserCode)
	} else {
		form.Set("device_code", sess.DeviceCode)
	}
	status, body, _, err := postFormJSON(ctx, v.http, v.site.account+"/oauth2/token", form)
	if err != nil {
		return PollResult{}, err
	}
	bodyStatus := jsonGetString(body, "status")
	if status == http.StatusOK && (bodyStatus == "pending" || bodyStatus == "slow_down") {
		return PollResult{IsPending: true}, nil
	}
	if status == http.StatusOK && (bodyStatus == "denied" || bodyStatus == "access_denied") {
		return PollResult{IsDenied: true, Error: strPtr("用户拒绝了授权")}, nil
	}
	if status == http.StatusOK && (bodyStatus == "expired" || bodyStatus == "expired_token") {
		return PollResult{IsExpired: true, Error: strPtr("登录码已过期，请重新发起")}, nil
	}
	if status == http.StatusOK {
		access := jsonGetString(body, "access_token")
		if access == "" {
			return PollResult{Error: strPtr("MiniMax 响应缺少 access_token")}, nil
		}
		expSec, _ := jsonGetNumber(body, "expires_in")
		if expSec <= 0 {
			expSec = 2 * 3600
		}
		exp := v.now().UTC().Add(time.Duration(expSec * float64(time.Second)))
		return PollResult{
			Tokens: &TokenSet{
				AccessToken:  access,
				RefreshToken: optStrPtr(jsonGetString(body, "refresh_token")),
				ExpiresAt:    &exp,
			},
		}, nil
	}
	errCode := jsonGetString(body, "error")
	if errCode == "authorization_pending" || errCode == "slow_down" {
		return PollResult{IsPending: true}, nil
	}
	if errCode == "" {
		errCode = strconv.Itoa(status)
	}
	return PollResult{Error: strPtr("MiniMax 登录失败：" + errCode)}, nil
}

func (v *MiniMaxVendor) CompleteWithCallback(_ context.Context, _, _ string) (PollResult, error) {
	return PollResult{}, ErrCallbackUnsupported
}

func (v *MiniMaxVendor) RefreshToken(ctx context.Context, current TokenSet, _ *string) (TokenSet, error) {
	rt := ""
	if current.RefreshToken != nil {
		rt = strings.TrimSpace(*current.RefreshToken)
	}
	if rt == "" {
		return TokenSet{}, refreshRefusedError("refresh_token 已失效，请重新登录")
	}
	status, body, _, err := postFormJSON(ctx, v.http, v.site.account+"/oauth2/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt},
		"client_id":     {minimaxClientID},
		"scope":         {minimaxScope},
		"audience":      {minimaxAudience},
	})
	if err != nil {
		return TokenSet{}, err
	}
	if status != http.StatusOK {
		errCode := jsonGetString(body, "error")
		if (status == 400 || status == 401) && errCode == "invalid_grant" {
			return TokenSet{}, refreshRefusedError("refresh_token 已失效，请重新登录")
		}
		return TokenSet{}, fmt.Errorf("MiniMax 刷新失败：HTTP %d %s", status, errCode)
	}
	access := jsonGetString(body, "access_token")
	if access == "" {
		return TokenSet{}, errors.New("MiniMax 刷新响应缺少 access_token")
	}
	newRT := jsonGetString(body, "refresh_token")
	if newRT == "" {
		newRT = rt
	}
	expSec, _ := jsonGetNumber(body, "expires_in")
	if expSec <= 0 {
		expSec = 3600
	}
	exp := v.now().UTC().Add(time.Duration(expSec * float64(time.Second)))
	return TokenSet{AccessToken: access, RefreshToken: &newRT, ExpiresAt: &exp}, nil
}

func (v *MiniMaxVendor) FetchModels(ctx context.Context, token TokenSet, _ *string) ([]RemoteModel, error) {
	region := "cn"
	if v.site.key == minimaxGlobal.key {
		region = "en"
	}
	u := v.site.llm + "/mavis/api/v1/models?region=" + region + "&buildEnv=prod"
	doReq := func(bearer string) (int, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Accept", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := v.http.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		text, err := readBodyLimited(resp, 4<<20)
		return resp.StatusCode, text, err
	}
	tok := strings.TrimSpace(token.AccessToken)
	status, text, err := doReq(tok)
	if err != nil {
		return nil, err
	}
	if (status == http.StatusUnauthorized || status == http.StatusForbidden) && tok != "" {
		status, text, err = doReq("")
		if err != nil {
			return nil, err
		}
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("MiniMax 模型列表 HTTP %d", status)
	}
	root := tryParseObject(text)
	if root == nil {
		return nil, errors.New("MiniMax 模型列表 JSON 无法解析")
	}
	if hasUnfetchedPage(root) {
		return nil, errors.New("MiniMax 模型接口返回分页标记，拒绝导入不完整目录")
	}
	var list []any
	if arr, ok := root["models"].([]any); ok {
		list = arr
	} else if arr, ok := root["data"].([]any); ok {
		list = arr
	} else {
		return nil, errors.New("MiniMax 模型列表缺少 models/data 数组")
	}
	models := make([]RemoteModel, 0, len(list))
	seen := map[string]bool{}
	for _, raw := range list {
		m, ok := raw.(map[string]any)
		if !ok || m == nil {
			continue
		}
		if en, has := jsonGetBool(m, "enabled"); has && !en {
			continue
		}
		if dis, has := jsonGetBool(m, "disabled"); has && dis {
			continue
		}
		id := jsonGetString(m, "id")
		if id == "" {
			id = jsonGetString(m, "model_id")
		}
		if id == "" || seen[strings.ToLower(id)] {
			continue
		}
		seen[strings.ToLower(id)] = true
		disp := jsonGetString(m, "display_name")
		if disp == "" {
			disp = jsonGetString(m, "name")
		}
		if disp == "" {
			disp = id
		}
		models = append(models, RemoteModel{Slug: id, DisplayName: disp})
	}
	if len(models) == 0 {
		return nil, errors.New("MiniMax 模型接口未返回可用模型")
	}
	return models, nil
}

func (v *MiniMaxVendor) QueryQuota(ctx context.Context, token TokenSet, extraJSON *string) (QuotaResult, error) {
	var windows []Window
	var planErr string

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.site.platform+"/v1/api/openplatform/coding_plan/remains", nil)
	if err == nil {
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token.AccessToken))
		if resp, rerr := v.http.Do(req); rerr == nil {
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
			body, _ := readBodyLimited(resp, 2<<20)
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				windows = ParseMiniMaxPlanWindows(body)
			} else {
				planErr = fmt.Sprintf("M Plan 查询 HTTP %d", resp.StatusCode)
			}
		} else {
			planErr = "M Plan 查询失败：" + rerr.Error()
		}
	} else {
		planErr = "M Plan 查询失败：" + err.Error()
	}

	var planType, balance string
	userID := tryGetExtraString(extraJSON, "realUserId")
	if status, body, serr := v.SignedAccountCall(ctx, "/matrix/api/v1/commerce/get_membership_info", token.AccessToken, userID, "{}"); serr == nil && status == 200 {
		planType, balance = ParseMiniMaxMembership(body)
	}

	if len(windows) == 0 && planType == "" && balance == "" {
		if planErr == "" {
			planErr = "未获取到任何额度数据"
		}
		return QuotaResult{Success: false, Error: &planErr}, nil
	}
	label := buildMiniMaxPlanLabel(planType, balance)
	return QuotaResult{
		Success:  true,
		PlanType: optStrPtr(label),
		RawJSON:  SerializeMiniMaxSnapshot(optStrPtr(label), windows),
		Windows:  windows,
	}, nil
}

func (v *MiniMaxVendor) ParseCachedQuota(rawJSON string) *QuotaResult {
	return ParseMiniMaxCached(rawJSON)
}

// SignedAccountCall MiniMax 签名调用（测试可直接验证 x-timestamp/x-signature/yy）。
func (v *MiniMaxVendor) SignedAccountCall(ctx context.Context, path, accessToken, userID, body string) (int, string, error) {
	nowMs := v.now().UTC().UnixMilli()
	ts := nowMs / 1000
	_, offsetSec := v.now().Zone()
	tzOffset := -(offsetSec / 60)
	uid := strings.TrimSpace(userID)
	if uid == "" {
		uid = "0"
	}
	params := map[string]string{
		"device_platform": "mcode",
		"biz_id":          "3",
		"app_id":          "3001",
		"version_code":    "22201",
		"unix":            strconv.FormatInt(nowMs, 10),
		"timezone_offset": strconv.Itoa(tzOffset),
		"sys_language":    v.site.lang,
		"lang":            v.site.lang,
		"device_id":       "0",
		"os_name":         "win32",
		"browser_name":    "mcode",
		"user_id":         uid,
		"client":          "mcode",
	}
	qs, sig, yy := MiniMaxSignHeaders(path, params, body, ts, nowMs)
	targetURL := v.site.agent + path + "?" + qs
	method := http.MethodPost
	var bodyReader *strings.Reader
	if body == "" {
		method = http.MethodGet
		bodyReader = strings.NewReader("")
	} else {
		bodyReader = strings.NewReader(body)
	}
	var req *http.Request
	var err error
	if body == "" {
		req, err = http.NewRequestWithContext(ctx, method, targetURL, nil)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "MiniMaxCode")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	req.Header.Set("x-timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("x-signature", sig)
	req.Header.Set("yy", yy)
	resp, err := v.http.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	text, err := readBodyLimited(resp, 2<<20)
	return resp.StatusCode, text, err
}

// MiniMaxSignHeaders 计算 queryString + x-signature + yy 签名（与 .NET Uri.EscapeDataString 与 md5 链一致）。
func MiniMaxSignHeaders(path string, params map[string]string, body string, ts, unixMs int64) (queryString, signature, yy string) {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+url.PathEscape(params[k]))
	}
	queryString = strings.Join(parts, "&")
	at := escapeDataString(path + "?" + queryString)
	if body == "" {
		signature = md5Hex(fmt.Sprintf("%d%s", ts, minimaxSignSecret))
		yy = md5Hex(fmt.Sprintf("%s_{%s}ooui", at, md5Hex(strconv.FormatInt(unixMs, 10))))
	} else {
		signature = md5Hex(fmt.Sprintf("%d%s%s", ts, minimaxSignSecret, body))
		yy = md5Hex(fmt.Sprintf("%s_%s%sooui", at, body, md5Hex(strconv.FormatInt(unixMs, 10))))
	}
	return queryString, signature, yy
}

func escapeDataString(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func buildMiniMaxPlanLabel(planType, balance string) string {
	label := strings.TrimSpace(planType)
	if strings.TrimSpace(balance) != "" {
		if label == "" {
			label = "余额 " + balance
		} else {
			label = label + " · 余额 " + balance
		}
	}
	return label
}

// ParseMiniMaxPlanWindows 解析 M Plan model_remains[] 为窗口列表。
func ParseMiniMaxPlanWindows(rawJSON string) []Window {
	root := tryParseObject(rawJSON)
	if root == nil {
		return nil
	}
	remains, ok := root["model_remains"].([]any)
	if !ok {
		return nil
	}
	var blocking, aside []Window
	specs := []struct {
		prefix, suffix string
		weekly         bool
	}{
		{"interval", "区间", false},
		{"weekly", "周", true},
	}
	for _, raw := range remains {
		grp, ok := raw.(map[string]any)
		if !ok || grp == nil {
			continue
		}
		name := jsonGetString(grp, "model_name")
		if name == "" {
			continue
		}
		isGeneral := strings.EqualFold(name, "general")
		for _, sp := range specs {
			left, hasLeft := jsonGetNumber(grp, "current_"+sp.prefix+"_remaining_percent")
			status, hasStatus := jsonGetNumber(grp, "current_"+sp.prefix+"_status")
			if !hasStatus {
				status = 0
			}
			if status == 3 || (!hasLeft && status != 2) {
				continue
			}
			endKey := "end_time"
			if sp.weekly {
				endKey = "weekly_end_time"
			}
			endVal, _ := jsonGetNumber(grp, endKey)
			used := 100 - left
			if status == 2 {
				used = 100
			}
			if used < 0 {
				used = 0
			} else if used > 100 {
				used = 100
			}
			var resetAt *time.Time
			var resetLabel string
			if endVal > 0 {
				resetAt = minimaxUnixToUTC(endVal)
				if resetAt != nil {
					resetLabel = resetAt.In(time.Local).Format("01-02 15:04")
				}
			}
			id := fmt.Sprintf("minimax_%s_%s", sanitizeLettersDigits(name), sp.prefix)
			label := fmt.Sprintf("%s · %s窗口", capitalizeFirst(name), sp.suffix)
			if isGeneral {
				id = "minimax_" + sp.prefix
				label = fmt.Sprintf("套餐 %s窗口", sp.suffix)
			}
			w := Window{
				ID:          id,
				Label:       label,
				UsedPercent: &used,
				ResetLabel:  resetLabel,
			}.WithResetAt(resetAt)
			if isGeneral {
				blocking = append(blocking, w)
			} else {
				aside = append(aside, w)
			}
		}
	}
	return append(blocking, aside...)
}

// ParseMiniMaxMembership 解析会员信息与积分余额。
func ParseMiniMaxMembership(rawJSON string) (planType, balanceText string) {
	root := tryParseObject(rawJSON)
	if root == nil {
		return "", ""
	}
	hasPlan, hasKey := jsonGetBool(root, "has_token_plan")
	if !hasKey {
		hasPlan, hasKey = jsonGetBool(root, "hasTokenPlan")
	}
	tier := jsonGetString(root, "tier")
	if hasKey && hasPlan {
		if tier == "" {
			planType = "M Plan"
		} else {
			planType = "M Plan " + tier
		}
	} else if hasKey && !hasPlan {
		planType = "Free"
	} else {
		planType = tier
	}
	if bal, ok := jsonGetNumber(root, "balance"); ok {
		balanceText = formatCreditFloat(bal) + " 积分"
	}
	return planType, balanceText
}

// SerializeMiniMaxSnapshot 序列化快照 JSON。
func SerializeMiniMaxSnapshot(planType *string, windows []Window) string {
	type snapWin struct {
		ID          string   `json:"id"`
		Label       string   `json:"label"`
		UsedPercent *float64 `json:"usedPercent"`
		ResetAtUtc  *float64 `json:"resetAtUtc"`
		ResetLabel  string   `json:"resetLabel"`
	}
	out := make([]snapWin, 0, len(windows))
	for _, w := range windows {
		var ts *float64
		if w.resetAtTime != nil {
			v := float64(w.resetAtTime.UnixMilli()) / 1000.0
			ts = &v
		}
		out = append(out, snapWin{
			ID: w.ID, Label: w.Label, UsedPercent: w.UsedPercent, ResetAtUtc: ts, ResetLabel: w.ResetLabel,
		})
	}
	b, _ := json.Marshal(struct {
		PlanType *string   `json:"planType"`
		Windows  []snapWin `json:"windows"`
	}{PlanType: planType, Windows: out})
	return string(b)
}

// ParseMiniMaxCached 解析缓存快照。
func ParseMiniMaxCached(rawJSON string) *QuotaResult {
	root := tryParseObject(rawJSON)
	if root == nil {
		return nil
	}
	var windows []Window
	if arr, ok := root["windows"].([]any); ok {
		for _, raw := range arr {
			m, ok := raw.(map[string]any)
			if !ok || m == nil {
				continue
			}
			var pct *float64
			if v, ok := jsonGetNumber(m, "usedPercent"); ok {
				cp := v
				pct = &cp
			}
			var resetAt *time.Time
			if sec, ok := jsonGetNumber(m, "resetAtUtc"); ok {
				t := time.UnixMilli(int64(sec * 1000)).UTC()
				resetAt = &t
			}
			windows = append(windows, Window{
				ID:          jsonGetString(m, "id"),
				Label:       jsonGetString(m, "label"),
				UsedPercent: pct,
				ResetLabel:  jsonGetString(m, "resetLabel"),
			}.WithResetAt(resetAt))
		}
	}
	pt := optStrPtr(jsonGetString(root, "planType"))
	if len(windows) == 0 && pt == nil {
		return nil
	}
	return &QuotaResult{Success: true, PlanType: pt, RawJSON: rawJSON, Windows: windows}
}

func minimaxUnixToUTC(val float64) *time.Time {
	ms := val
	if ms < 1e12 {
		ms = val * 1000
	}
	if ms <= 0 {
		return nil
	}
	t := time.UnixMilli(int64(ms)).UTC()
	return &t
}

func capitalizeFirst(s string) string {
	if s == "" {
		return ""
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

func sanitizeLettersDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
