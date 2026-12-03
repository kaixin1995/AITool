package vendors

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

type workBuddySite struct {
	key, label, chatBase, billingBase, origin, lang string
	// appName 为 CLI product.json 的 applicationName（CN: "WorkBuddy"，国际版: "workbuddy-ai"）
	appName string
	// platform 为 /v2/plugin/auth/state?platform=... 参数（CN: "workbuddy"，国际版: "workbuddy-ai"）
	platform string
	// defaultDomain 为未返回 domain 时的 X-Domain 回退值
	defaultDomain string
	// rewriteChannel 为转发器渠道改写标记（CN: "workbuddy"，国际版: "workbuddy-ai"）
	rewriteChannel string
}

var (
	workBuddyCN = workBuddySite{
		key: "workbuddy-cn", label: "WorkBuddy",
		chatBase: "https://copilot.tencent.com", billingBase: "https://www.codebuddy.cn",
		origin: "https://www.codebuddy.cn", lang: "zh-CN",
		appName: "WorkBuddy", platform: "workbuddy",
		defaultDomain: "copilot.tencent.com", rewriteChannel: "workbuddy",
	}
	workBuddyGlobal = workBuddySite{
		key: "workbuddy-global", label: "WorkBuddy AI（国际版）",
		chatBase: "https://www.workbuddy.ai", billingBase: "https://www.workbuddy.ai",
		origin: "https://www.workbuddy.ai", lang: "en-US",
		appName: "workbuddy-ai", platform: "workbuddy-ai",
		defaultDomain: "www.workbuddy.ai", rewriteChannel: "workbuddy-ai",
	}
)

var (
	wbPaidPackageCodes = []string{
		"TCACA_code_002_AkiJS3ZHF5",
		"TCACA_code_005_maRGyrHhw1",
		"TCACA_code_003_FAnt7lcmRT",
		"TCACA_code_023_4xbGhMrE6q",
		"TCACA_code_026_BaESVICNoi",
		"TCACA_code_027_0FCGVA6vSa",
		"TCACA_code_043_6oIkxT7Z0S",
		"TCACA_code_009_0XmEQc2xOf",
		"TCACA_code_038_OhvqZtiPKr",
		"TCACA_code_036_lupO5WgNdG",
	}
	wbFreePackageCodes = []string{
		"TCACA_code_001_PqouKr6QWV",
		"TCACA_code_008_cfWoLwvjU4",
		"TCACA_code_035_ArVxJcGDsm",
		"TCACA_code_006_DbXS0lrypC",
		"TCACA_code_039_KRcQj7wUat",
		"TCACA_code_040_mi9rCYg46x",
		"TCACA_code_007_nzdH5h4Nl0",
		"TCACA_code_028_NtpWi0jzXs",
		"TCACA_code_037_WxOD3MpI2o",
		"TCACA_code_029_6wCGEWquYy",
		"TCACA_code_030_BjSt89qTvr",
	}
	wbPlanPackageCodes = toLowerSet([]string{
		"TCACA_code_002_AkiJS3ZHF5",
		"TCACA_code_005_maRGyrHhw1",
		"TCACA_code_003_FAnt7lcmRT",
		"TCACA_code_023_4xbGhMrE6q",
		"TCACA_code_026_BaESVICNoi",
		"TCACA_code_027_0FCGVA6vSa",
		"TCACA_code_043_6oIkxT7Z0S",
		"TCACA_code_035_ArVxJcGDsm",
		"TCACA_code_039_KRcQj7wUat",
		"TCACA_code_040_mi9rCYg46x",
	})
	wbExtraDetailCodes = toLowerSet([]string{
		"TCACA_code_028_NtpWi0jzXs",
		"TCACA_code_037_WxOD3MpI2o",
		"TCACA_code_009_0XmEQc2xOf",
		"TCACA_code_038_OhvqZtiPKr",
		"TCACA_code_036_lupO5WgNdG",
		"TCACA_code_007_nzdH5h4Nl0",
		"TCACA_code_029_6wCGEWquYy",
		"TCACA_code_030_BjSt89qTvr",
	})
	wbGlobalExtraAddonCodes = toLowerSet([]string{
		"TCACA_code_008_cfWoLwvjU4",
		"TCACA_code_006_DbXS0lrypC",
	})
	wbFreeMonthCode  = "TCACA_code_008_cfWoLwvjU4"
	wbDailySliceCode = "TCACA_code_001_PqouKr6QWV"
)

func toLowerSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		out[strings.ToLower(item)] = true
	}
	return out
}

// WorkBuddyVendor WorkBuddy CN / Global 适配器。
type WorkBuddyVendor struct {
	http *http.Client
	site workBuddySite
	now  func() time.Time
}

func NewWorkBuddyVendor(httpClient *http.Client, global bool, now func() time.Time) *WorkBuddyVendor {
	if now == nil {
		now = time.Now
	}
	s := workBuddyCN
	if global {
		s = workBuddyGlobal
	}
	return &WorkBuddyVendor{http: httpClient, site: s, now: now}
}

func (v *WorkBuddyVendor) VendorKey() string               { return v.site.key }
func (v *WorkBuddyVendor) Label() string                   { return v.site.label }
func (v *WorkBuddyVendor) SupportsModelFetch() bool        { return true }
func (v *WorkBuddyVendor) CatalogScope() ModelCatalogScope { return CatalogAccountScoped }
func (v *WorkBuddyVendor) RefreshLead() time.Duration      { return 30 * time.Minute }

func (v *WorkBuddyVendor) chatUserAgent() string {
	return fmt.Sprintf("WorkBuddy/%s %s/%s CLI/%s", domain.WorkBuddyClientVersion, v.site.appName, domain.WorkBuddyClientVersion, domain.WorkBuddyCliVersion)
}

func (v *WorkBuddyVendor) DefaultModels() []ModelSpec {
	if v.site.key == workBuddyGlobal.key {
		return []ModelSpec{
			{Slug: "deepseek-v4.1-flash", DisplayName: "DeepSeek V4.1 Flash (WorkBuddy AI)"},
			{Slug: "glm-5.3", DisplayName: "GLM-5.3 (WorkBuddy AI)"},
			{Slug: "glm-5.2", DisplayName: "GLM-5.2 (WorkBuddy AI)"},
			{Slug: "kimi-k3", DisplayName: "Kimi K3 (WorkBuddy AI)"},
			{Slug: "minimax-m3", DisplayName: "MiniMax M3 (WorkBuddy AI)"},
			{Slug: "gpt-5.5", DisplayName: "GPT-5.5 (WorkBuddy AI)"},
			{Slug: "gemini-3.5-flash", DisplayName: "Gemini 3.5 Flash (WorkBuddy AI)"},
		}
	}
	return []ModelSpec{
		{Slug: "deepseek-v4.1-flash", DisplayName: "DeepSeek V4.1 Flash (WorkBuddy)"},
		{Slug: "deepseek-v4-pro", DisplayName: "DeepSeek V4 Pro (WorkBuddy)"},
		{Slug: "glm-5.3", DisplayName: "GLM-5.3 (WorkBuddy)"},
		{Slug: "glm-5.3-flash", DisplayName: "GLM-5.3 Flash (WorkBuddy)"},
		{Slug: "kimi-k3-1", DisplayName: "Kimi K3 (WorkBuddy)"},
		{Slug: "minimax-m3", DisplayName: "MiniMax M3 (WorkBuddy)"},
		{Slug: "hy4-preview-f", DisplayName: "Hunyuan HY4 Preview (WorkBuddy)"},
	}
}

func (v *WorkBuddyVendor) ChatSiteConfig() *ChatSiteConfig {
	return &ChatSiteConfig{
		BaseURL:                  v.site.chatBase + "/v2",
		ProtocolType:             "OpenAI",
		SupportsOpenAI:           true,
		DomainIdentityHeaderName: "X-Domain",
		ExtraHeaders: map[string]string{
			"User-Agent":                   v.chatUserAgent(),
			"Accept":                       "application/json",
			"Accept-Language":              v.site.lang,
			"X-Requested-With":             "XMLHttpRequest",
			"X-Agent-Intent":               "craft",
			"X-Agent-Purpose":              "conversation",
			"X-Agent-Runtime":              "local-agent",
			"X-Agent-Type":                 "main",
			"X-CodeBuddy-Request":          "1",
			"X-Conversation-ID":            "${guid}",
			"X-Conversation-Message-ID":    "${guid}",
			"X-Conversation-Request-ID":    "${guid}",
			"X-Root-Request-ID":            "${guid}",
			"acp-connection-id":            "${guid}",
			"X-IDE-Type":                   "WorkBuddy",
			"X-IDE-Name":                   "WorkBuddy",
			"X-IDE-Version":                domain.WorkBuddyClientVersion,
			"X-Product":                    "SaaS",
			"X-Domain":                     v.site.defaultDomain,
			"X-Request-ID":                 "${guid}",
			"x-stainless-arch":             "x64",
			"x-stainless-lang":             "js",
			"x-stainless-os":               "Windows",
			"x-stainless-package-version":  domain.WorkBuddyStainlessPackageVersion,
			"x-stainless-retry-count":      "0",
			"x-stainless-runtime":          "node",
			"x-stainless-runtime-version":  domain.WorkBuddyStainlessRuntimeVersion,
			"X-Stainless-Timeout":          "1200",
			"X-AITool-Force-Stream":        "true",
			"X-AITool-Rewrite-Channel":     v.site.rewriteChannel,
		},
	}
}

type workBuddySession struct {
	State       string    `json:"State"`
	DeadlineUTC time.Time `json:"DeadlineUtc"`
}

func wbRandHex16() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (v *WorkBuddyVendor) StartSignIn(ctx context.Context) (StartResult, error) {
	hdrs := v.pluginHeaders("")
	hdrs["X-No-Authorization"] = "true"
	hdrs["X-No-User-Id"] = "true"
	hdrs["X-No-Enterprise-Id"] = "true"
	hdrs["X-No-Department-Info"] = "true"
	status, text, err := v.call(ctx, http.MethodPost, v.site.chatBase+"/v2/plugin/auth/state?platform="+url.QueryEscape(v.site.platform), hdrs, "{}", false)
	if err != nil {
		return StartResult{}, err
	}
	if status != http.StatusOK {
		return StartResult{}, fmt.Errorf("WorkBuddy 发码失败：HTTP %d", status)
	}
	code, data := wbUnwrapEnvelope(text)
	dataMap, _ := data.(map[string]any)
	state := jsonGetString(dataMap, "state")
	authURL := jsonGetString(dataMap, "authUrl")
	if state == "" || authURL == "" {
		return StartResult{}, fmt.Errorf("WorkBuddy 发码响应不完整（code=%d）", code)
	}
	if u, perr := url.Parse(authURL); perr == nil && strings.EqualFold(u.Scheme, "https") {
		q := u.Query()
		q.Set("version", domain.WorkBuddyClientVersion)
		q.Set("loginSessionId", wbRandHex16())
		u.RawQuery = q.Encode()
		authURL = u.String()
	}
	sess, _ := json.Marshal(workBuddySession{
		State:       state,
		DeadlineUTC: v.now().UTC().Add(15 * time.Minute),
	})
	return StartResult{
		AuthorizeURL: authURL,
		Instructions: "请在打开的页面扫码授权 WorkBuddy 账号",
		SessionJSON:  string(sess),
	}, nil
}

func (v *WorkBuddyVendor) PollSignIn(ctx context.Context, sessionJSON string) (PollResult, error) {
	var sess workBuddySession
	if err := json.Unmarshal([]byte(sessionJSON), &sess); err != nil {
		return PollResult{}, errors.New("登录会话无效，请重新发起")
	}
	if !v.now().UTC().Before(sess.DeadlineUTC) {
		return PollResult{IsExpired: true, Error: strPtr("二维码已过期，请重新发起")}, nil
	}
	status, text, err := v.call(ctx, http.MethodGet, v.site.chatBase+"/v2/plugin/auth/token?state="+url.QueryEscape(sess.State), v.pluginHeaders(""), "", false)
	if err != nil || status != http.StatusOK {
		return PollResult{IsPending: true}, nil
	}
	_, data := wbUnwrapEnvelope(text)
	dataMap, _ := data.(map[string]any)
	accessToken := jsonGetString(dataMap, "accessToken")
	if accessToken == "" {
		return PollResult{IsPending: true}, nil
	}

	dom := jsonGetString(dataMap, "domain")
	effDomain := dom
	if effDomain == "" {
		effDomain = v.site.defaultDomain
	}

	var uid, nickname, enterpriseID string
	acctHdrs := v.pluginHeaders(accessToken)
	acctHdrs["X-Domain"] = effDomain
	acctHdrs["X-No-User-Id"] = "true"
	acctHdrs["X-No-Enterprise-Id"] = "true"
	acctStatus, acctText, acctErr := v.call(ctx, http.MethodGet, v.site.chatBase+"/v2/plugin/login/account?state="+url.QueryEscape(sess.State), acctHdrs, "", false)
	if acctErr == nil && acctStatus == http.StatusOK {
		_, acctData := wbUnwrapEnvelope(acctText)
		if am, ok := acctData.(map[string]any); ok {
			uid = jsonGetString(am, "uid")
			nickname = jsonGetString(am, "nickname")
			enterpriseID = jsonGetString(am, "enterpriseId")
		}
	}
	if uid == "" {
		return PollResult{IsPending: true, Error: strPtr("已授权，正在获取账号信息")}, nil
	}
	chatHeaders := map[string]string{
		"X-Machine-ID": DeriveWorkBuddyFingerprint("machine", uid),
		"X-Session-ID": DeriveWorkBuddyFingerprint("session", uid),
		"X-User-Id":    uid,
		"X-Domain":     effDomain,
	}
	extra := map[string]any{
		"realm":       v.site.key,
		"uid":         uid,
		"chatHeaders": chatHeaders,
	}
	if enterpriseID != "" {
		extra["enterpriseId"] = enterpriseID
		chatHeaders["X-Enterprise-Id"] = enterpriseID
		chatHeaders["X-Tenant-Id"] = enterpriseID
	}
	if dom != "" {
		extra["domain"] = dom
	}
	extraBytes, _ := json.Marshal(extra)
	extraStr := string(extraBytes)
	expSec := 3600.0
	if n, ok := jsonGetNumber(dataMap, "expiresIn"); ok && n > 0 {
		expSec = n
	}
	exp := v.now().UTC().Add(time.Duration(expSec * float64(time.Second)))
	return PollResult{
		Tokens: &TokenSet{
			AccessToken:  accessToken,
			RefreshToken: optStrPtr(jsonGetString(dataMap, "refreshToken")),
			ExpiresAt:    &exp,
		},
		ExternalUserID: &uid,
		DisplayName:    optStrPtr(nickname),
		ExtraJSON:      &extraStr,
	}, nil
}

func (v *WorkBuddyVendor) CompleteWithCallback(_ context.Context, _, _ string) (PollResult, error) {
	return PollResult{}, ErrCallbackUnsupported
}

func (v *WorkBuddyVendor) RefreshToken(ctx context.Context, current TokenSet, extraJSON *string) (TokenSet, error) {
	rt := ""
	if current.RefreshToken != nil {
		rt = strings.TrimSpace(*current.RefreshToken)
	}
	if rt == "" {
		return TokenSet{}, refreshRefusedError("该账号没有 refreshToken（只能重新扫码登录）")
	}
	effBase := wbResolveAccountEndpoint(v.site.chatBase, extraJSON)
	headers := v.accountAPIHeaders(strings.TrimSpace(current.AccessToken), extraJSON)
	headers["X-Refresh-Token"] = rt
	headers["X-Auth-Refresh-Source"] = "plugin"
	status, text, err := v.call(ctx, http.MethodPost, effBase+"/v2/plugin/auth/token/refresh", headers, "{}", false)
	if err != nil {
		return TokenSet{}, err
	}
	if status != http.StatusOK {
		if status >= 400 && status < 500 {
			return TokenSet{}, refreshRefusedError("WorkBuddy 登录态已失效，请重新扫码登录")
		}
		return TokenSet{}, fmt.Errorf("WorkBuddy 刷新暂时失败：HTTP %d", status)
	}
	code, data := wbUnwrapEnvelope(text)
	dataMap, _ := data.(map[string]any)
	if dataMap == nil {
		dataMap = tryParseObject(text)
	}
	newAccess := jsonGetString(dataMap, "accessToken")
	if newAccess == "" {
		if code == 12153 {
			return TokenSet{}, refreshRefusedError("WorkBuddy 登录态已失效（code 12153），请重新扫码登录")
		}
		return TokenSet{}, errors.New("WorkBuddy 刷新响应缺少 accessToken")
	}
	newRT := jsonGetString(dataMap, "refreshToken")
	if newRT == "" {
		newRT = rt
	}
	exp := current.ExpiresAt
	if n, ok := jsonGetNumber(dataMap, "expiresIn"); ok && n > 0 && n < 315_360_000 {
		t := v.now().UTC().Add(time.Duration(n * float64(time.Second)))
		exp = &t
	}
	return TokenSet{AccessToken: newAccess, RefreshToken: &newRT, ExpiresAt: exp}, nil
}

func (v *WorkBuddyVendor) FetchModels(ctx context.Context, token TokenSet, extraJSON *string) ([]RemoteModel, error) {
	if strings.TrimSpace(token.AccessToken) == "" {
		return nil, errors.New("WorkBuddy 模型目录请求缺少 access token")
	}
	effBase := wbResolveAccountEndpoint(v.site.chatBase, extraJSON)
	headers := v.accountAPIHeaders(strings.TrimSpace(token.AccessToken), extraJSON)
	isCN := v.site.key == workBuddyCN.key

	// 优先调用 /v3/config（对齐 magpie-plugins liveModels）：
	// 仅取 agents[name==="cli"].models + 企业 custom: 模型，避免把控制台停用/非 CLI 旧模型（如 deepseek-v4.1）混入。
	v3Data, v3Err := v.probeModelEndpoint(ctx, effBase, []string{"/v3/config"}, headers)
	if errors.Is(v3Err, ErrModelUnauthorized) {
		return nil, ErrModelUnauthorized
	}
	if v3Data != nil {
		if models := wbParseModelPayload(v3Data, true, isCN); len(models) > 0 {
			return wbDisambiguateDisplayNames(models), nil
		}
	}

	// /v3/config 不可用或未返回模型时，回退至企业个人目录接口。
	entPaths := []string{"/console/enterprises/personal/models"}
	if v.site.key == workBuddyGlobal.key {
		entPaths = []string{"/v2/enterprises/personal/models", "/console/enterprises/personal/models"}
	}
	entData, entErr := v.probeModelEndpoint(ctx, effBase, entPaths, headers)
	if errors.Is(entErr, ErrModelUnauthorized) {
		return nil, ErrModelUnauthorized
	}
	if entData == nil && v3Data == nil {
		ee, ve := "未知错误", "未知错误"
		if entErr != nil {
			ee = entErr.Error()
		}
		if v3Err != nil {
			ve = v3Err.Error()
		}
		return nil, fmt.Errorf("模型接口全部失败：/v3/config %s；企业目录 %s", ve, ee)
	}
	if entData != nil {
		if models := wbParseModelPayload(entData, true, isCN); len(models) > 0 {
			return wbDisambiguateDisplayNames(models), nil
		}
	}
	return nil, errors.New("模型接口未返回任何可用模型")
}

func (v *WorkBuddyVendor) probeModelEndpoint(ctx context.Context, baseURL string, paths []string, headers map[string]string) (any, error) {
	if baseURL == "" {
		baseURL = v.site.chatBase
	}
	lastErr := "未知错误"
	for _, p := range paths {
		status, text, err := v.call(ctx, http.MethodGet, baseURL+p, headers, "", true)
		if err != nil {
			if errors.Is(err, ErrModelUnauthorized) || ctx.Err() != nil {
				return nil, err
			}
			lastErr = err.Error()
			continue
		}
		if status == http.StatusUnauthorized && headers["Authorization"] != "" {
			return nil, ErrModelUnauthorized
		}
		if status != http.StatusOK {
			lastErr = fmt.Sprintf("HTTP %d", status)
			continue
		}
		code, data := wbUnwrapEnvelope(text)
		if code != 0 {
			lastErr = fmt.Sprintf("code=%d", code)
			continue
		}
		switch data.(type) {
		case map[string]any, []any:
			return data, nil
		default:
			lastErr = "响应 data 不是模型目录对象或数组"
		}
	}
	return nil, errors.New(lastErr)
}

func wbHasNonChatPrefix(id string) bool {
	low := strings.ToLower(id)
	return strings.HasPrefix(low, "nes-") || strings.HasPrefix(low, "completion-") || strings.HasPrefix(low, "codewise-")
}

func wbParseModelPayload(data any, applyCliFilter, applyNonChatFilter bool) []RemoteModel {
	if arr, ok := data.([]any); ok {
		var out []RemoteModel
		seen := map[string]bool{}
		for _, item := range arr {
			s, ok := item.(string)
			if !ok {
				continue
			}
			s = strings.TrimSpace(s)
			if s != "" && (!applyNonChatFilter || !wbHasNonChatPrefix(s)) && !seen[strings.ToLower(s)] {
				seen[strings.ToLower(s)] = true
				out = append(out, RemoteModel{Slug: s, DisplayName: s})
			}
		}
		return out
	}
	dm, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	// 兼容企业目录的 config_info_list 响应格式（仅取 usage == "chat_completion"）。
	if cfgList, hasCfg := dm["config_info_list"].([]any); hasCfg {
		var out []RemoteModel
		seen := map[string]bool{}
		for _, raw := range cfgList {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			usage := jsonGetString(item, "usage")
			if usage != "" && !strings.EqualFold(usage, "chat_completion") {
				continue
			}
			mid := jsonGetString(item, "config_name")
			if mid == "" {
				mid = jsonGetString(item, "id")
			}
			if mid == "" || (applyNonChatFilter && wbHasNonChatPrefix(mid)) {
				continue
			}
			k := strings.ToLower(mid)
			if seen[k] {
				continue
			}
			seen[k] = true
			name := ""
			if disp := jsonGetMap(item, "display_config"); disp != nil {
				name = jsonGetString(disp, "display_name")
			}
			if name == "" {
				name = jsonGetString(item, "name")
			}
			if name == "" {
				name = mid
			}
			out = append(out, RemoteModel{Slug: mid, DisplayName: name})
		}
		if len(out) > 0 {
			return out
		}
	}
	modelsArr, _ := dm["models"].([]any)
	var cliIDs []string
	hasCliAgent := false
	if applyCliFilter {
		if agents, ok := dm["agents"].([]any); ok {
			for _, raw := range agents {
				a, ok := raw.(map[string]any)
				if ok && strings.EqualFold(jsonGetString(a, "name"), "cli") {
					hasCliAgent = true
					if ids, ok := a["models"].([]any); ok {
						for _, idRaw := range ids {
							if s, ok := idRaw.(string); ok && strings.TrimSpace(s) != "" {
								cliIDs = append(cliIDs, strings.TrimSpace(s))
							}
						}
					}
					break
				}
			}
		}
	}
	if len(modelsArr) == 0 && len(cliIDs) == 0 {
		return nil
	}
	type infoEntry struct {
		name      string
		disabled  bool
		maxOutput float64
		tags      []string
	}
	info := map[string]infoEntry{}
	var order []string
	for _, raw := range modelsArr {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		mid := jsonGetString(m, "id")
		if mid == "" {
			continue
		}
		k := strings.ToLower(mid)
		if _, exists := info[k]; !exists {
			order = append(order, mid)
		}
		maxOut, _ := jsonGetNumber(m, "maxOutputTokens")
		dis, _ := jsonGetBool(m, "disabled")
		var tags []string
		if tArr, ok := m["tags"].([]any); ok {
			for _, tRaw := range tArr {
				if ts, ok := tRaw.(string); ok {
					tags = append(tags, ts)
				}
			}
		}
		name := jsonGetString(m, "name")
		if name == "" {
			name = mid
		}
		info[k] = infoEntry{name: name, disabled: dis, maxOutput: maxOut, tags: tags}
	}
	idsToEmit := order
	if hasCliAgent {
		// 对齐 magpie-plugins liveModels (plugins#1015)：以 agents[name="cli"].models 为主，并追加企业 custom: 模型。
		idsToEmit = make([]string, 0, len(cliIDs)+4)
		idsToEmit = append(idsToEmit, cliIDs...)
		for _, mid := range order {
			if strings.HasPrefix(mid, "custom:") {
				idsToEmit = append(idsToEmit, mid)
			}
		}
	}
	var out []RemoteModel
	emitted := map[string]bool{}
	for _, id := range idsToEmit {
		k := strings.ToLower(id)
		if emitted[k] {
			continue
		}
		entry, ok := info[k]
		if ok && entry.disabled {
			continue
		}
		if !ok && !hasCliAgent {
			continue
		}
		if applyNonChatFilter {
			isImg := false
			if ok {
				for _, tag := range entry.tags {
					if strings.EqualFold(tag, "text-to-image") {
						isImg = true
						break
					}
				}
			}
			if wbHasNonChatPrefix(id) || (ok && entry.maxOutput > 0 && entry.maxOutput <= 256) || isImg {
				continue
			}
		}
		name := id
		if ok && entry.name != "" {
			name = entry.name
		}
		emitted[k] = true
		out = append(out, RemoteModel{Slug: id, DisplayName: name})
	}
	return out
}

// wbDisambiguateDisplayNames 对齐 magpie-plugins#1881：
// 同名模型（如 deepseek-v4.1-flash 与 deepseek-v4.1-flash-sg 均为 Deepseek-V4.1-Flash）中，
// 其余所有 ID 均以 base.Slug + "-" 开头的基准模型保留裸名，变体附加 " (SUFFIX)"；
// 若无基准前缀，首位保留裸名，其余附加 " (slug)"。
func wbDisambiguateDisplayNames(models []RemoteModel) []RemoteModel {
	groups := map[string][]int{}
	for i, m := range models {
		groups[m.DisplayName] = append(groups[m.DisplayName], i)
	}
	for name, idxs := range groups {
		if len(idxs) < 2 {
			continue
		}
		baseIdx := idxs[0]
		for _, cand := range idxs {
			prefix := models[cand].Slug + "-"
			allMatch := true
			for _, other := range idxs {
				if other == cand {
					continue
				}
				if !strings.HasPrefix(models[other].Slug, prefix) {
					allMatch = false
					break
				}
			}
			if allMatch {
				baseIdx = cand
				break
			}
		}
		basePrefix := models[baseIdx].Slug + "-"
		for _, idx := range idxs {
			if idx == baseIdx {
				continue
			}
			if strings.HasPrefix(models[idx].Slug, basePrefix) {
				rest := models[idx].Slug[len(basePrefix):]
				if rest != "" {
					models[idx].DisplayName = fmt.Sprintf("%s (%s)", name, strings.ToUpper(rest))
					continue
				}
			}
			models[idx].DisplayName = fmt.Sprintf("%s (%s)", name, models[idx].Slug)
		}
	}
	return models
}

func (v *WorkBuddyVendor) QueryQuota(ctx context.Context, token TokenSet, extraJSON *string) (QuotaResult, error) {
	eid := tryGetExtraString(extraJSON, "enterpriseId")
	effBase := wbResolveAccountEndpoint(v.site.chatBase, extraJSON)
	headers := v.billingHeaders(strings.TrimSpace(token.AccessToken), extraJSON)
	if eid != "" {
		return v.queryEnterpriseQuota(ctx, headers, effBase), nil
	}
	summaryCandidates := wbEndpointCandidates(effBase, v.site.billingBase, "/billing/meter/get-user-resource-summary", "/v2/billing/meter/get-user-resource-summary")
	all404 := true
	for _, ep := range summaryCandidates {
		status, respBody, err := v.call(ctx, http.MethodPost, ep, headers, "{}", true)
		if err != nil {
			return QuotaResult{Success: false, Error: strPtr("额度查询失败：" + err.Error())}, nil
		}
		if status == http.StatusNotFound {
			continue
		}
		all404 = false
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return QuotaResult{
				Success:                 false,
				Error:                   strPtr("登录态已失效，请重新扫码"),
				CredentialInvalid:       true,
				UpstreamUnauthorized:    status == http.StatusUnauthorized,
				AccessTokenUnauthorized: status == http.StatusUnauthorized,
			}, nil
		}
		if status != http.StatusOK {
			return QuotaResult{Success: false, Error: strPtr(fmt.Sprintf("额度查询 HTTP %d", status))}, nil
		}
		if sumData, ok := TryExtractWorkBuddySummaryRoot(respBody); ok {
			details := v.fetchDetailPackagesBestEffort(ctx, headers, effBase)
			if parsed := ParseWorkBuddySummary(sumData, details, v.site.key == workBuddyGlobal.key, v.now().UTC()); parsed != nil {
				parsed.RawJSON = SerializeWorkBuddySnapshot(v.site.key, parsed.PlanType, parsed.Windows)
				return *parsed, nil
			}
		}
		if inline := ParseWorkBuddyPersonal(respBody); inline != nil {
			inline.RawJSON = SerializeWorkBuddySnapshot(v.site.key, inline.PlanType, inline.Windows)
			return *inline, nil
		}
		break
	}
	if !all404 {
		return QuotaResult{Success: false, Error: strPtr("额度响应无法解析")}, nil
	}

	locNow := v.now().In(time.Local)
	reqBody, _ := json.Marshal(map[string]any{
		"PageNumber":               1,
		"PageSize":                 100,
		"ProductCode":              "p_tcaca",
		"Status":                   []int{0, 3},
		"PackageEndTimeRangeBegin": locNow.Format("2006-01-02 15:04:05"),
		"PackageEndTimeRangeEnd":   locNow.AddDate(101, 0, 0).Format("2006-01-02 15:04:05"),
	})
	paths := []string{"/v2/billing/meter/get-user-resource"}
	if v.site.key == workBuddyGlobal.key {
		paths = []string{"/billing/meter/get-user-resource", "/v2/billing/meter/get-user-resource"}
	}
	for i, p := range paths {
		status, respBody, err := v.call(ctx, http.MethodPost, v.site.billingBase+p, headers, string(reqBody), true)
		if err != nil {
			return QuotaResult{Success: false, Error: strPtr("额度查询失败：" + err.Error())}, nil
		}
		if status == http.StatusNotFound && i < len(paths)-1 {
			continue
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return QuotaResult{
				Success:                 false,
				Error:                   strPtr("登录态已失效，请重新扫码"),
				CredentialInvalid:       true,
				UpstreamUnauthorized:    status == http.StatusUnauthorized,
				AccessTokenUnauthorized: status == http.StatusUnauthorized,
			}, nil
		}
		if status != http.StatusOK {
			return QuotaResult{Success: false, Error: strPtr(fmt.Sprintf("额度查询 HTTP %d", status))}, nil
		}
		parsed := ParseWorkBuddyPersonal(respBody)
		if parsed == nil {
			return QuotaResult{Success: false, Error: strPtr("额度响应无法解析")}, nil
		}
		parsed.RawJSON = SerializeWorkBuddySnapshot(v.site.key, parsed.PlanType, parsed.Windows)
		return *parsed, nil
	}
	return QuotaResult{Success: false, Error: strPtr("额度端点不可达")}, nil
}

func (v *WorkBuddyVendor) queryEnterpriseQuota(ctx context.Context, headers map[string]string, effBase string) QuotaResult {
	status, body, err := v.call(ctx, http.MethodPost, v.site.billingBase+"/v2/billing/meter/get-enterprise-user-usage", headers, "{}", true)
	if err == nil && status == http.StatusNotFound {
		status, body, err = v.call(ctx, http.MethodPost, strings.TrimRight(effBase, "/")+"/billing/meter/get-enterprise-user-usage", headers, "{}", true)
	}
	if err != nil {
		return QuotaResult{Success: false, Error: strPtr("额度查询失败：" + err.Error())}
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return QuotaResult{
			Success:                 false,
			Error:                   strPtr("登录态已失效，请重新扫码"),
			CredentialInvalid:       true,
			UpstreamUnauthorized:    status == http.StatusUnauthorized,
			AccessTokenUnauthorized: status == http.StatusUnauthorized,
		}
	}
	if status != http.StatusOK {
		return QuotaResult{Success: false, Error: strPtr(fmt.Sprintf("企业额度查询 HTTP %d", status))}
	}
	parsed := ParseWorkBuddyEnterprise(body)
	if parsed == nil {
		return QuotaResult{Success: false, Error: strPtr("企业额度响应无法解析")}
	}
	parsed.RawJSON = SerializeWorkBuddySnapshot(v.site.key, parsed.PlanType, parsed.Windows)
	return *parsed
}

func (v *WorkBuddyVendor) fetchDetailPackagesBestEffort(ctx context.Context, headers map[string]string, effBase string) []map[string]any {
	bjNow := v.now().UTC().Add(8 * time.Hour)
	day := bjNow.Format("2006-01-02")
	paidBody, _ := json.Marshal(map[string]any{
		"PageNumber": 1, "PageSize": 200, "Status": []int{0, 3},
		"PackageCodes": wbPaidPackageCodes, "NeedRenewInfo": true,
	})
	freeBody, _ := json.Marshal(map[string]any{
		"PageNumber": 1, "PageSize": 200, "Status": []int{0, 3},
		"PackageCodes": wbFreePackageCodes, "SlicePeriodStartTime": day + " 00:00:00", "SlicePeriodEndTime": day + " 23:59:59",
	})
	var paid, free []map[string]any
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		paid = v.fetchPkgList(ctx, headers, wbEndpointCandidates(effBase, v.site.billingBase, "/billing/meter/get-user-resource-paid-packages", "/v2/billing/meter/get-user-resource-paid-packages"), string(paidBody))
	}()
	go func() {
		defer wg.Done()
		free = v.fetchPkgList(ctx, headers, wbEndpointCandidates(effBase, v.site.billingBase, "/billing/meter/get-user-resource-free-packages", "/v2/billing/meter/get-user-resource-free-packages"), string(freeBody))
	}()
	wg.Wait()
	return append(paid, free...)
}

func (v *WorkBuddyVendor) fetchPkgList(ctx context.Context, headers map[string]string, eps []string, body string) []map[string]any {
	for _, ep := range eps {
		status, text, err := v.call(ctx, http.MethodPost, ep, headers, body, true)
		if err != nil {
			return nil
		}
		if status == http.StatusNotFound {
			continue
		}
		if status != http.StatusOK {
			return nil
		}
		code, data := wbUnwrapEnvelope(text)
		dm, ok := data.(map[string]any)
		if code != 0 || !ok {
			return nil
		}
		if accs, ok := dm["Accounts"].([]any); ok {
			var out []map[string]any
			for _, raw := range accs {
				if m, ok := raw.(map[string]any); ok {
					out = append(out, m)
				}
			}
			return out
		}
		return nil
	}
	return nil
}

func (v *WorkBuddyVendor) ParseCachedQuota(rawJSON string) *QuotaResult {
	return ParseWorkBuddySnapshot(rawJSON, v.site.key)
}

func (v *WorkBuddyVendor) pluginHeaders(accessToken string) map[string]string {
	h := map[string]string{
		"Content-Type":    "application/json",
		"Accept":          "application/json",
		"Accept-Language": v.site.lang,
		"User-Agent":      "WorkBuddy/" + domain.WorkBuddyClientVersion,
	}
	if accessToken != "" {
		h["Authorization"] = "Bearer " + accessToken
	}
	return h
}

func (v *WorkBuddyVendor) accountAPIHeaders(accessToken string, extraJSON *string) map[string]string {
	h := v.chatHeaders(accessToken)
	h["X-Product"] = "SaaS"
	h["X-IDE-Type"] = "WorkBuddy"
	h["X-IDE-Name"] = "WorkBuddy"
	h["X-IDE-Version"] = domain.WorkBuddyClientVersion
	h["X-Agent-Intent"] = "craft"
	h["X-Agent-Purpose"] = "conversation"
	if uid := tryGetExtraString(extraJSON, "uid"); uid != "" {
		h["X-Machine-ID"] = DeriveWorkBuddyFingerprint("machine", uid)
		h["X-Session-ID"] = DeriveWorkBuddyFingerprint("session", uid)
		h["X-User-Id"] = uid
	}
	dom := tryGetExtraString(extraJSON, "domain")
	if dom == "" {
		dom = v.site.defaultDomain
	}
	h["X-Domain"] = dom
	if eid := tryGetExtraString(extraJSON, "enterpriseId"); eid != "" {
		h["X-Enterprise-Id"] = eid
		h["X-Tenant-Id"] = eid
	}
	return h
}

func (v *WorkBuddyVendor) chatHeaders(accessToken string) map[string]string {
	h := map[string]string{
		"Content-Type":        "application/json",
		"Accept":              "application/json",
		"Accept-Language":     v.site.lang,
		"X-Requested-With":    "XMLHttpRequest",
		"X-CodeBuddy-Request": "1",
		"User-Agent":          v.chatUserAgent(),
	}
	if accessToken != "" {
		h["Authorization"] = "Bearer " + accessToken
	}
	return h
}

func (v *WorkBuddyVendor) billingHeaders(accessToken string, extraJSON *string) map[string]string {
	h := v.chatHeaders(accessToken)
	h["User-Agent"] = "WorkBuddy/" + domain.WorkBuddyClientVersion
	h["X-Product"] = "SaaS"
	h["X-IDE-Type"] = "WorkBuddy"
	if uid := tryGetExtraString(extraJSON, "uid"); uid != "" {
		h["X-Machine-ID"] = DeriveWorkBuddyFingerprint("machine", uid)
		h["X-Session-ID"] = DeriveWorkBuddyFingerprint("session", uid)
		h["X-User-Id"] = uid
	}
	dom := tryGetExtraString(extraJSON, "domain")
	if dom == "" {
		if u, err := url.Parse(v.site.chatBase); err == nil {
			dom = u.Host
		}
	}
	h["X-Domain"] = dom
	if eid := tryGetExtraString(extraJSON, "enterpriseId"); eid != "" {
		h["X-Enterprise-Id"] = eid
		h["X-Tenant-Id"] = eid
	}
	return h
}

func (v *WorkBuddyVendor) call(ctx context.Context, method, targetURL string, headers map[string]string, body string, preserveUnauthorized bool) (int, string, error) {
	var req *http.Request
	var err error
	if body != "" {
		req, err = http.NewRequestWithContext(ctx, method, targetURL, strings.NewReader(body))
	} else {
		req, err = http.NewRequestWithContext(ctx, method, targetURL, nil)
	}
	if err != nil {
		return 0, "", err
	}
	for k, val := range headers {
		req.Header.Set(k, val)
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if preserveUnauthorized && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		return resp.StatusCode, "", nil
	}
	text, err := readBodyLimited(resp, 4<<20)
	return resp.StatusCode, text, err
}

func wbUnwrapEnvelope(text string) (int, any) {
	m := tryParseObject(text)
	if m == nil {
		return -1, nil
	}
	if codeVal, ok := jsonGetNumber(m, "code"); ok {
		return int(codeVal), m["data"]
	}
	return -1, nil
}

func wbEndpointCandidates(chatOrEnt, legacyBilling, primaryPath, v2Path string) []string {
	first := strings.TrimRight(chatOrEnt, "/") + primaryPath
	fallback := strings.TrimRight(legacyBilling, "/") + v2Path
	if strings.EqualFold(first, fallback) {
		return []string{first}
	}
	return []string{first, fallback}
}

func wbResolveAccountEndpoint(defaultBase string, extraJSON *string) string {
	dom := strings.ToLower(strings.TrimSpace(tryGetExtraString(extraJSON, "domain")))
	if dom == "" || dom == "tencent.sso.copilot.tencent.com" || dom == "tencent.sso.codebuddy.cn" {
		return defaultBase
	}
	if strings.HasSuffix(dom, ".sso.copilot.tencent.com") || strings.HasSuffix(dom, ".copilot.qq.com") || strings.HasSuffix(dom, ".sso.codebuddy.cn") {
		return "https://" + dom
	}
	return defaultBase
}

// DeriveWorkBuddyFingerprint sha256("wb2a:{purpose}:{uid}")[:36] 稳定指纹。
func DeriveWorkBuddyFingerprint(purpose, uid string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("wb2a:%s:%s", purpose, uid)))
	return hex.EncodeToString(sum[:])[:36]
}

// ---- WorkBuddy 额度解析（摘要 / 个人 / 企业 / 快照） ----

// TryExtractWorkBuddySummaryRoot 识别 get-user-resource-summary 响应结构。
func TryExtractWorkBuddySummaryRoot(rawJSON string) (map[string]any, bool) {
	root := tryParseObject(rawJSON)
	if root == nil {
		return nil, false
	}
	cand := root
	if d := jsonGetMap(root, "data"); d != nil {
		cand = d
	} else if d := jsonGetMap(root, "Data"); d != nil {
		cand = d
	}
	if cand == nil {
		return nil, false
	}
	for _, k := range []string{"Packages", "CreditGroups", "IsPaidUser", "SubscriptionPackageCode"} {
		if _, ok := cand[k]; ok {
			return cand, true
		}
	}
	return nil, false
}

// ParseWorkBuddySummary 解析三段积分（wb_credits / wb_extra / wb_total）。
func ParseWorkBuddySummary(summaryData map[string]any, detailPackages []map[string]any, isGlobal bool, nowUTC time.Time) *QuotaResult {
	if summaryData == nil {
		return nil
	}
	subCode := jsonGetString(summaryData, "SubscriptionPackageCode")
	subName := jsonGetString(summaryData, "SubscriptionPackageName")
	isPaidUser, _ := jsonGetBool(summaryData, "IsPaidUser")
	planTitle := subName
	if planTitle == "" {
		if isPaidUser {
			planTitle = "Pro"
		} else {
			planTitle = "Free Plan"
		}
	}
	var planTotal, planUsed, extraTotal, extraUsed float64
	summaryCodes := map[string]bool{}
	if arr, ok := summaryData["Packages"].([]any); ok {
		for _, raw := range arr {
			if p, ok := raw.(map[string]any); ok {
				if c := jsonGetString(p, "PackageCode"); c != "" {
					summaryCodes[strings.ToLower(c)] = true
				}
			}
		}
	}
	usedCreditGroups := false
	if groups, ok := summaryData["CreditGroups"].([]any); ok {
		for _, raw := range groups {
			g, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			tot, ok := jsonGetNumber(g, "CycleTotalCapacity")
			if !ok {
				continue
			}
			usedCreditGroups = true
			u, _ := jsonGetNumber(g, "CycleUsedCapacity")
			if u < 0 {
				u = 0
			}
			if strings.EqualFold(jsonGetString(g, "Kind"), "plan_base") {
				planTotal += math.Max(0, tot)
				planUsed += u
			} else {
				extraTotal += math.Max(0, tot)
				extraUsed += u
			}
		}
	}
	if !usedCreditGroups {
		if arr, ok := summaryData["Packages"].([]any); ok {
			for _, raw := range arr {
				p, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				tot, ok := jsonGetNumber(p, "CycleTotalCapacity")
				if !ok {
					continue
				}
				u, _ := jsonGetNumber(p, "CycleUsedCapacity")
				if u < 0 {
					u = 0
				}
				if wbIsPlanCode(jsonGetString(p, "PackageCode"), subCode, isGlobal) {
					planTotal += math.Max(0, tot)
					planUsed += u
				} else {
					extraTotal += math.Max(0, tot)
					extraUsed += u
				}
			}
		}
	}

	var unlistedExp *time.Time
	var unlistedAmt float64
	if planTotal > 0 && extraTotal <= 0 && len(detailPackages) > 0 {
		et, eu, expAt, expAmt := wbExtractUnlistedExtra(detailPackages, summaryCodes, isGlobal, nowUTC)
		if et > 0 {
			extraTotal = et
			extraUsed = eu
			unlistedExp = expAt
			unlistedAmt = expAmt
		}
	}
	totalLimit := planTotal + extraTotal
	totalUsed := planUsed + extraUsed
	if totalLimit <= 0 && len(summaryCodes) == 0 && !isPaidUser {
		return nil
	}
	planCycleEnd, planCycleSpan := wbExtractPlanCycle(detailPackages, subCode, nowUTC)
	planRunsAt, planRunsAmt := wbExtractSoonestExpiry(detailPackages, func(code string) bool {
		return summaryCodes[strings.ToLower(code)] && wbIsPlanCode(code, subCode, isGlobal)
	}, nowUTC)
	var extraRunsAt *time.Time
	var extraRunsAmt float64
	if unlistedExp != nil {
		extraRunsAt, extraRunsAmt = unlistedExp, unlistedAmt
	} else {
		extraRunsAt, extraRunsAmt = wbExtractSoonestExpiry(detailPackages, func(code string) bool {
			return (summaryCodes[strings.ToLower(code)] || wbIsExtraDetailCode(code, isGlobal)) && !wbIsPlanCode(code, subCode, isGlobal)
		}, nowUTC)
	}
	var totalRunsAt *time.Time
	var totalRunsAmt float64
	if planRunsAt != nil && extraRunsAt != nil {
		if planRunsAt.Equal(*extraRunsAt) {
			totalRunsAt = planRunsAt
			totalRunsAmt = planRunsAmt + extraRunsAmt
		} else if planRunsAt.Before(*extraRunsAt) {
			totalRunsAt, totalRunsAmt = planRunsAt, planRunsAmt
		} else {
			totalRunsAt, totalRunsAmt = extraRunsAt, extraRunsAmt
		}
	} else if planRunsAt != nil {
		totalRunsAt, totalRunsAmt = planRunsAt, planRunsAmt
	} else {
		totalRunsAt, totalRunsAmt = extraRunsAt, extraRunsAmt
	}

	planRemain := math.Max(0, planTotal-planUsed)
	extraRemain := math.Max(0, extraTotal-extraUsed)
	sumRemain := math.Max(0, totalLimit-totalUsed)
	pct := func(used, tot float64) *float64 {
		v := 0.0
		if tot > 0 {
			v = math.Max(0, math.Min(100, 100*used/tot))
		}
		return &v
	}
	totReset := planCycleEnd
	if totReset == nil {
		totReset = totalRunsAt
	}
	windows := []Window{
		Window{
			ID:                 "wb_credits",
			Label:              fmt.Sprintf("积分 · %s / %s", formatCreditFloat(planRemain), formatCreditFloat(planTotal)),
			UsedPercent:        pct(planUsed, planTotal),
			ResetLabel:         wbFormatResetOrExpiryLabel(planCycleEnd, planRunsAt, planRunsAmt),
			LimitWindowSeconds: planCycleSpan,
		}.WithResetAt(planCycleEnd),
		Window{
			ID:          "wb_extra",
			Label:       fmt.Sprintf("额外积分 · %s / %s", formatCreditFloat(extraRemain), formatCreditFloat(extraTotal)),
			UsedPercent: pct(extraUsed, extraTotal),
			ResetLabel:  wbFormatExpiryOnlyLabel(extraRunsAt, extraRunsAmt),
		}.WithResetAt(extraRunsAt),
		Window{
			ID:                 "wb_total",
			Label:              fmt.Sprintf("积分合计 · %s / %s", formatCreditFloat(sumRemain), formatCreditFloat(totalLimit)),
			UsedPercent:        pct(totalUsed, totalLimit),
			ResetLabel:         wbFormatCombinedResetLabel(planCycleEnd, totalRunsAt, totalRunsAmt),
			LimitWindowSeconds: planCycleSpan,
		}.WithResetAt(totReset),
	}
	return &QuotaResult{Success: true, PlanType: &planTitle, Windows: windows}
}

// ParseWorkBuddyPersonal 个人资源包旧版解析。
func ParseWorkBuddyPersonal(rawJSON string) *QuotaResult {
	var parsed any
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return nil
	}
	accounts := wbFindAccounts(parsed)
	if accounts == nil {
		return nil
	}
	total := 0.0
	var windows []Window
	idx := 0
	for _, raw := range accounts {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		rem := wbPackageRemain(m)
		if rem <= 0 {
			continue
		}
		total += rem
		exp := wbParseUTC8(m, "CycleEndTime")
		if exp == nil {
			exp = wbParseUTC8(m, "EndTime")
		}
		if exp == nil {
			exp = wbParseUTC8(m, "PackageEndTime")
		}
		lbl := ""
		if exp != nil {
			lbl = exp.In(time.Local).Format("2006-01-02 15:04")
		}
		windows = append(windows, Window{
			ID:         fmt.Sprintf("wb_pkg_%d", idx),
			Label:      fmt.Sprintf("资源包（剩余 %s 积分）", formatCreditFloat(rem)),
			ResetLabel: lbl,
		}.WithResetAt(exp))
		idx++
	}
	pt := "无剩余积分"
	if total > 0 {
		pt = fmt.Sprintf("余额 %s 积分", formatCreditFloat(total))
	}
	return &QuotaResult{Success: true, PlanType: &pt, Windows: windows}
}

// ParseWorkBuddyEnterprise 企业周期解析（credit/limitNum）。
func ParseWorkBuddyEnterprise(rawJSON string) *QuotaResult {
	root := tryParseObject(rawJSON)
	if root == nil {
		return nil
	}
	data := jsonGetMap(root, "data")
	if data == nil {
		data = root
	}
	used, okU := jsonGetNumber(data, "credit")
	if !okU {
		used, okU = jsonGetNumber(data, "Credit")
	}
	limit, okL := jsonGetNumber(data, "limitNum")
	if !okL {
		limit, okL = jsonGetNumber(data, "LimitNum")
	}
	if !okU || !okL {
		return nil
	}
	if limit < 0 {
		return &QuotaResult{Success: true, PlanType: strPtr("企业版（不限量）")}
	}
	remain := math.Max(0, limit-used)
	var pct *float64
	if limit > 0 {
		v := math.Max(0, math.Min(100, 100*used/limit))
		pct = &v
	}
	return &QuotaResult{
		Success:  true,
		PlanType: strPtr(fmt.Sprintf("企业版（剩余 %s 积分）", formatCreditFloat(remain))),
		Windows: []Window{
			{
				ID:          "wb_enterprise",
				Label:       fmt.Sprintf("企业周期（已用 %s/%s）", formatCreditFloat(used), formatCreditFloat(limit)),
				UsedPercent: pct,
			},
		},
	}
}

// SerializeWorkBuddySnapshot 序列化带 vendor 标记的 WorkBuddy 快照。
func SerializeWorkBuddySnapshot(vendorKey string, planType *string, windows []Window) string {
	type snapWin struct {
		ID                 string   `json:"id"`
		Label              string   `json:"label"`
		UsedPercent        *float64 `json:"usedPercent"`
		ResetAtUtc         *int64   `json:"resetAtUtc"`
		LimitWindowSeconds *int64   `json:"limitWindowSeconds"`
		ResetLabel         string   `json:"resetLabel"`
	}
	out := make([]snapWin, 0, len(windows))
	for _, w := range windows {
		var ts *int64
		if w.resetAtTime != nil {
			s := w.resetAtTime.Unix()
			ts = &s
		}
		out = append(out, snapWin{
			ID: w.ID, Label: w.Label, UsedPercent: w.UsedPercent, ResetAtUtc: ts, LimitWindowSeconds: w.LimitWindowSeconds, ResetLabel: w.ResetLabel,
		})
	}
	b, _ := json.Marshal(struct {
		Vendor   string    `json:"vendor"`
		PlanType *string   `json:"planType"`
		Windows  []snapWin `json:"windows"`
	}{Vendor: vendorKey, PlanType: planType, Windows: out})
	return string(b)
}

// ParseWorkBuddySnapshot 按 vendorKey 严格反序列化落库快照。
func ParseWorkBuddySnapshot(rawJSON, vendorKey string) *QuotaResult {
	root := tryParseObject(rawJSON)
	if root == nil || jsonGetString(root, "vendor") != vendorKey {
		return nil
	}
	arr, ok := root["windows"].([]any)
	if !ok {
		return nil
	}
	windows := make([]Window, 0, len(arr))
	for _, raw := range arr {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		var pct *float64
		if v, ok := jsonGetNumber(m, "usedPercent"); ok {
			cp := v
			pct = &cp
		}
		var span *int64
		if s, ok := jsonGetNumber(m, "limitWindowSeconds"); ok {
			sv := int64(s)
			span = &sv
		}
		var resetAt *time.Time
		if sec, ok := jsonGetNumber(m, "resetAtUtc"); ok {
			t := time.Unix(int64(sec), 0).UTC()
			resetAt = &t
		}
		windows = append(windows, Window{
			ID:                 jsonGetString(m, "id"),
			Label:              jsonGetString(m, "label"),
			UsedPercent:        pct,
			ResetLabel:         jsonGetString(m, "resetLabel"),
			LimitWindowSeconds: span,
		}.WithResetAt(resetAt))
	}
	return &QuotaResult{
		Success:  true,
		PlanType: optStrPtr(jsonGetString(root, "planType")),
		RawJSON:  rawJSON,
		Windows:  windows,
	}
}

func wbFindAccounts(root any) []any {
	if arr, ok := root.([]any); ok {
		return arr
	}
	cur, ok := root.(map[string]any)
	if !ok {
		return nil
	}
	for depth := 0; depth < 4; depth++ {
		for _, k := range []string{"Accounts", "ResourceAccounts", "AccountsList", "List"} {
			if arr, ok := cur[k].([]any); ok {
				return arr
			}
		}
		var next map[string]any
		for _, k := range []string{"Response", "Data", "data", "response"} {
			if sub := jsonGetMap(cur, k); sub != nil {
				next = sub
				break
			}
		}
		if next == nil {
			return nil
		}
		cur = next
	}
	return nil
}

func wbPackageRemain(item map[string]any) float64 {
	size, _ := jsonGetNumber(item, "CycleCapacitySize")
	if size > 0 {
		rawRem, _ := jsonGetNumber(item, "CycleCapacityRemain")
		remain := math.Max(0, math.Min(size, rawRem))
		usedFromRemain := size - remain
		cycleUsed, _ := jsonGetNumber(item, "CycleCapacityUsed")
		if cycleUsed > usedFromRemain && size >= cycleUsed {
			remain = size - cycleUsed
		}
		return remain
	}
	capRem, _ := jsonGetNumber(item, "CapacityRemain")
	return math.Max(0, capRem)
}

func wbParseUTC8(item map[string]any, key string) *time.Time {
	raw := jsonGetString(item, key)
	if raw == "" {
		return nil
	}
	tz8 := time.FixedZone("UTC+8", 8*3600)
	t, err := time.ParseInLocation("2006-01-02 15:04:05", raw, tz8)
	if err != nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func wbExtractPlanCycle(pkgs []map[string]any, subCode string, nowUTC time.Time) (*time.Time, *int64) {
	readCycle := func(p map[string]any) (*time.Time, *int64) {
		end := wbParseUTC8(p, "CycleEndTime")
		if end == nil || !end.After(nowUTC) {
			return nil, nil
		}
		var span *int64
		if start := wbParseUTC8(p, "CycleStartTime"); start != nil && start.Before(*end) {
			s := int64(math.Round(end.Sub(*start).Seconds()))
			span = &s
		}
		return end, span
	}
	if subCode != "" {
		for _, p := range pkgs {
			if strings.EqualFold(jsonGetString(p, "PackageCode"), subCode) {
				return readCycle(p)
			}
		}
		return nil, nil
	}
	for _, p := range pkgs {
		if wbGetCapacityType(p) == "4" {
			if end, span := readCycle(p); end != nil {
				return end, span
			}
		}
	}
	return nil, nil
}

func wbExtractSoonestExpiry(pkgs []map[string]any, include func(string) bool, nowUTC time.Time) (*time.Time, float64) {
	var soonest *time.Time
	amt := 0.0
	for _, p := range pkgs {
		code := jsonGetString(p, "PackageCode")
		if !include(code) || strings.EqualFold(code, wbDailySliceCode) || wbGetCapacityType(p) == "4" {
			continue
		}
		remain, ok := jsonGetNumber(p, "CycleCapacityRemainPrecise")
		if !ok {
			remain, _ = jsonGetNumber(p, "CycleCapacityRemain")
		}
		if remain <= 0 {
			continue
		}
		end := wbExtractPackageEndUTC(p)
		if end == nil || !end.After(nowUTC) {
			continue
		}
		if soonest == nil || end.Before(*soonest) {
			soonest = end
			amt = remain
		} else if end.Equal(*soonest) {
			amt += remain
		}
	}
	return soonest, amt
}

func wbExtractUnlistedExtra(pkgs []map[string]any, summaryCodes map[string]bool, isGlobal bool, nowUTC time.Time) (extraTotal, extraUsed float64, soonest *time.Time, lapsing float64) {
	left := 0.0
	for _, p := range pkgs {
		code := jsonGetString(p, "PackageCode")
		if code == "" || summaryCodes[strings.ToLower(code)] || !wbIsExtraDetailCode(code, isGlobal) {
			continue
		}
		if end := wbExtractPackageEndUTC(p); end != nil && !end.After(nowUTC) {
			continue
		}
		isSlice := wbGetCapacityType(p) == "4"
		var pkgTotal, pkgRemain float64
		if isSlice {
			if slices, ok := p["SlicePeriodUsageDetails"].([]any); ok {
				for _, rawS := range slices {
					if sm, ok := rawS.(map[string]any); ok {
						pkgTotal, _ = jsonGetNumber(sm, "SlicePeriodCapacitySizePrecise")
						r, _ := jsonGetNumber(sm, "SlicePeriodCapacityRemainPrecise")
						pkgRemain = math.Min(pkgTotal, r)
						break
					}
				}
			}
		} else {
			var ok bool
			pkgTotal, ok = jsonGetNumber(p, "CycleCapacitySizePrecise")
			if !ok {
				pkgTotal, _ = jsonGetNumber(p, "CycleCapacitySize")
			}
			r, okR := jsonGetNumber(p, "CycleCapacityRemainPrecise")
			if !okR {
				r, _ = jsonGetNumber(p, "CycleCapacityRemain")
			}
			pkgRemain = math.Min(pkgTotal, r)
		}
		if pkgTotal <= 0 {
			continue
		}
		extraTotal += pkgTotal
		left += math.Max(0, pkgRemain)
		if pkgRemain > 0 && !isSlice {
			if end := wbExtractPackageEndUTC(p); end != nil {
				if soonest == nil || end.Before(*soonest) {
					soonest = end
					lapsing = pkgRemain
				} else if end.Equal(*soonest) {
					lapsing += pkgRemain
				}
			}
		}
	}
	if extraTotal <= 0 {
		return 0, 0, nil, 0
	}
	return extraTotal, math.Max(0, extraTotal-left), soonest, lapsing
}

func wbExtractPackageEndUTC(p map[string]any) *time.Time {
	if ms, ok := jsonGetNumber(p, "DeductionEndTime"); ok && ms > 0 {
		t := time.UnixMilli(int64(ms)).UTC()
		return &t
	}
	if t := wbParseUTC8(p, "ExpiredTime"); t != nil {
		return t
	}
	return wbParseUTC8(p, "CycleEndTime")
}

func wbGetCapacityType(p map[string]any) string {
	v, ok := p["CapacityType"]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		return strconv.FormatInt(int64(t), 10)
	case int:
		return strconv.Itoa(t)
	}
	return ""
}

func wbIsPlanCode(code, subCode string, isGlobal bool) bool {
	if strings.TrimSpace(code) == "" {
		return false
	}
	if subCode != "" && strings.EqualFold(code, subCode) {
		return true
	}
	if wbPlanPackageCodes[strings.ToLower(code)] {
		return true
	}
	return !isGlobal && strings.EqualFold(code, wbFreeMonthCode)
}

func wbIsExtraDetailCode(code string, isGlobal bool) bool {
	if strings.TrimSpace(code) == "" {
		return false
	}
	k := strings.ToLower(code)
	return wbExtraDetailCodes[k] || (isGlobal && wbGlobalExtraAddonCodes[k])
}

func wbFormatResetOrExpiryLabel(resetsAt, runsOutAt *time.Time, runsOutAmt float64) string {
	if resetsAt != nil {
		return "重置于 " + resetsAt.UTC().Add(8*time.Hour).Format("2006-01-02 15:04")
	}
	return wbFormatExpiryOnlyLabel(runsOutAt, runsOutAmt)
}

func wbFormatExpiryOnlyLabel(runsOutAt *time.Time, amt float64) string {
	if runsOutAt == nil || amt <= 0 {
		return ""
	}
	return fmt.Sprintf("%s 积分将于 %s 过期", formatCreditFloat(amt), runsOutAt.UTC().Add(8*time.Hour).Format("2006-01-02 15:04"))
}

func wbFormatCombinedResetLabel(resetsAt, runsOutAt *time.Time, amt float64) string {
	resetText := ""
	if resetsAt != nil {
		resetText = "重置于 " + resetsAt.UTC().Add(8*time.Hour).Format("2006-01-02 15:04")
	}
	expText := wbFormatExpiryOnlyLabel(runsOutAt, amt)
	if resetText != "" && expText != "" {
		return resetText + " · " + expText
	}
	if resetText != "" {
		return resetText
	}
	return expText
}
