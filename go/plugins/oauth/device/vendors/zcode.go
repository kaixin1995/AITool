package vendors

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/zhipuquota"
)

const (
	zcodeRoot                = "https://zcode.z.ai"
	zaiAPI                   = "https://api.z.ai"
	zcodeMintedKeyName       = "zcode-api-key"
	zcodeAppVersion          = "3.16.3"
	zcodeUserAgent           = "ZCode/" + zcodeAppVersion
	zcodeIndividualPlanID    = "account:zai-individual-coding-plan"
)

// ZCodeVendor ZCode (智谱 GLM Coding Plan 账号版) 适配器。
type ZCodeVendor struct {
	http *http.Client
	now  func() time.Time
}

func NewZCodeVendor(httpClient *http.Client, now func() time.Time) *ZCodeVendor {
	if now == nil {
		now = time.Now
	}
	return &ZCodeVendor{http: httpClient, now: now}
}

func (v *ZCodeVendor) VendorKey() string               { return "zcode" }
func (v *ZCodeVendor) Label() string                   { return "ZCode（GLM Coding Plan 账号版）" }
func (v *ZCodeVendor) SupportsModelFetch() bool        { return true }
func (v *ZCodeVendor) CatalogScope() ModelCatalogScope { return CatalogAccountScoped }
func (v *ZCodeVendor) RefreshLead() time.Duration      { return 30 * time.Minute }

func (v *ZCodeVendor) DefaultModels() []ModelSpec {
	return []ModelSpec{
		{Slug: "GLM-5.3", DisplayName: "GLM 5.3"},
		{Slug: "GLM-5.3-Flash", DisplayName: "GLM 5.3 Flash"},
		{Slug: "GLM-5.2", DisplayName: "GLM 5.2"},
		{Slug: "GLM-5-Turbo", DisplayName: "GLM 5 Turbo"},
	}
}

func (v *ZCodeVendor) ChatSiteConfig() *ChatSiteConfig {
	return &ChatSiteConfig{
		BaseURL:           zaiAPI + "/api/anthropic",
		ProtocolType:      "Anthropic",
		SupportsAnthropic: true,
		ExtraHeaders: map[string]string{
			// User-Agent 由绑定的 ZCode 请求头模板动态提供，便于随模板升级自动生效。
			"anthropic-version":  "2023-06-01",
			"X-AITool-Auth-Mode": "bearer",
		},
	}
}

type zcodeSession struct {
	FlowID      string    `json:"FlowId"`
	PollBearer  string    `json:"PollBearer"`
	Device      string    `json:"Device"`
	IntervalMs  int       `json:"IntervalMs"`
	DeadlineUTC time.Time `json:"DeadlineUtc"`
}

func (v *ZCodeVendor) StartSignIn(ctx context.Context) (StartResult, error) {
	buf := make([]byte, 32)
	_, _ = rand.Read(buf)
	pollBearer := hex.EncodeToString(buf)
	device := newUUID()

	reqBody, _ := json.Marshal(map[string]string{"provider": "zai"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, zcodeRoot+"/api/v1/oauth/cli/init", bytes.NewReader(reqBody))
	if err != nil {
		return StartResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+pollBearer)
	req.Header.Set("X-Device-Mid", device)
	resp, err := v.http.Do(req)
	if err != nil {
		return StartResult{}, err
	}
	defer resp.Body.Close()
	text, _ := readBodyLimited(resp, 2<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return StartResult{}, fmt.Errorf("ZCode 登录初始化失败：HTTP %d", resp.StatusCode)
	}
	body := tryParseObject(text)
	flowID := jsonGetString(body, "flow_id")
	authURL := jsonGetString(body, "authorize_url")
	if flowID == "" || authURL == "" {
		return StartResult{}, errors.New("ZCode 登录响应缺少 flow_id/authorize_url")
	}
	intervalSec := 2
	if n, ok := jsonGetNumber(body, "poll_interval_sec"); ok && n >= 1 {
		intervalSec = int(n)
	}
	deadline := v.now().UTC().Add(5 * time.Minute)
	if exp, ok := jsonGetNumber(body, "expires_at"); ok && exp > 0 {
		deadline = time.Unix(int64(exp), 0).UTC()
	}
	sess, _ := json.Marshal(zcodeSession{
		FlowID:      flowID,
		PollBearer:  pollBearer,
		Device:      device,
		IntervalMs:  intervalSec * 1000,
		DeadlineUTC: deadline,
	})
	back := fmt.Sprintf("%s/app/oauth/login?redirect=%s&app_version=%s", zcodeRoot, url.QueryEscape("zcode://oauth/callback"), zcodeAppVersion)
	sep := "?"
	if strings.Contains(authURL, "?") {
		sep = "&"
	}
	fullURL := authURL + sep + "redirect_uri=" + url.QueryEscape(back)
	return StartResult{
		AuthorizeURL: fullURL,
		Instructions: "请在浏览器中完成 Z.ai 登录并授权 ZCode",
		SessionJSON:  string(sess),
	}, nil
}

func (v *ZCodeVendor) PollSignIn(ctx context.Context, sessionJSON string) (PollResult, error) {
	var sess zcodeSession
	if err := json.Unmarshal([]byte(sessionJSON), &sess); err != nil {
		return PollResult{}, errors.New("登录会话无效，请重新发起")
	}
	if !v.now().UTC().Before(sess.DeadlineUTC) {
		return PollResult{IsExpired: true, Error: strPtr("登录已超时，请重新发起")}, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/oauth/cli/poll/%s", zcodeRoot, url.PathEscape(sess.FlowID)), nil)
	if err != nil {
		return PollResult{IsPending: true}, nil
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+sess.PollBearer)
	req.Header.Set("X-Device-Mid", sess.Device)
	resp, err := v.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return PollResult{}, ctx.Err()
		}
		return PollResult{IsPending: true}, nil
	}
	text, _ := readBodyLimited(resp, 2<<20)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 408 && resp.StatusCode != 429 {
			return PollResult{Error: strPtr(fmt.Sprintf("ZCode 登录失败：HTTP %d", resp.StatusCode))}, nil
		}
		return PollResult{IsPending: true}, nil
	}
	body := tryParseObject(text)
	status := jsonGetString(body, "status")
	switch status {
	case "", "pending":
		return PollResult{IsPending: true}, nil
	case "failed":
		return PollResult{IsDenied: true, Error: strPtr("授权在网页端被拒绝")}, nil
	case "ready":
	default:
		return PollResult{Error: strPtr("ZCode 登录异常状态 " + status)}, nil
	}
	var zaiTok string
	if zai := jsonGetMap(body, "zai"); zai != nil {
		zaiTok = jsonGetString(zai, "access_token")
		if zaiTok == "" {
			zaiTok = jsonGetString(zai, "accessToken")
		}
	}
	if zaiTok == "" {
		return PollResult{Error: strPtr("ZCode 响应缺少 access_token")}, nil
	}
	mintedKey, org, project, err := v.mintKey(ctx, zaiTok)
	if err != nil {
		if isRefreshRefusedErr(err) {
			return PollResult{Error: strPtr(err.Error())}, nil
		}
		if ctx.Err() != nil {
			return PollResult{}, ctx.Err()
		}
		return PollResult{Error: strPtr("铸造 GLM API key 失败：" + err.Error())}, nil
	}
	var userID, dispName string
	if user := jsonGetMap(body, "user"); user != nil {
		userID = jsonGetString(user, "id")
		if userID == "" {
			userID = jsonGetString(user, "user_id")
		}
		dispName = jsonGetString(user, "name")
		if dispName == "" {
			dispName = jsonGetString(user, "email")
		}
	}
	extraBytes, _ := json.Marshal(map[string]string{"zaiToken": zaiTok, "org": org, "project": project})
	extraStr := string(extraBytes)
	return PollResult{
		Tokens:         &TokenSet{AccessToken: mintedKey, RefreshToken: &zaiTok},
		ExternalUserID: optStrPtr(userID),
		DisplayName:    optStrPtr(dispName),
		ExtraJSON:      &extraStr,
	}, nil
}

func (v *ZCodeVendor) CompleteWithCallback(_ context.Context, _, _ string) (PollResult, error) {
	return PollResult{Error: strPtr("ZCode 使用轮询登录，无需粘贴回调")}, nil
}

func (v *ZCodeVendor) RefreshToken(ctx context.Context, current TokenSet, extraJSON *string) (TokenSet, error) {
	zaiToken := tryGetExtraString(extraJSON, "zaiToken")
	if zaiToken == "" && current.RefreshToken != nil {
		zaiToken = strings.TrimSpace(*current.RefreshToken)
	}
	key, _, _, err := v.mintKey(ctx, zaiToken)
	if err != nil {
		return TokenSet{}, err
	}
	exp := v.now().UTC().AddDate(1, 0, 0)
	return TokenSet{AccessToken: key, RefreshToken: &zaiToken, ExpiresAt: &exp}, nil
}

func (v *ZCodeVendor) mintKey(ctx context.Context, zaiToken string) (string, string, string, error) {
	loginBody, _ := json.Marshal(map[string]string{"token": zaiToken})
	bizAny, err := v.callEnvelope(ctx, http.MethodPost, zaiAPI+"/api/auth/z/login", "Bearer "+zaiToken, "", string(loginBody), false)
	if err != nil {
		return "", "", "", err
	}
	bizMap, _ := bizAny.(map[string]any)
	bizToken := jsonGetString(bizMap, "access_token")
	if bizToken == "" {
		return "", "", "", refreshRefusedError("Z.ai 业务登录失败（zai token 已失效，请重新登录）")
	}
	bizAuth := "Bearer " + bizToken

	infoAny, err := v.callEnvelope(ctx, http.MethodGet, zaiAPI+"/api/biz/customer/getCustomerInfo", bizAuth, "", "", false)
	if err != nil {
		return "", "", "", err
	}
	infoMap, _ := infoAny.(map[string]any)
	var org, project string
	namedOrg := false
	if orgs, ok := infoMap["organizations"].([]any); ok {
		for _, rawO := range orgs {
			o, ok := rawO.(map[string]any)
			if !ok {
				continue
			}
			orgID := jsonGetString(o, "organizationId")
			if orgID == "" {
				continue
			}
			var firstProj, defaultProj string
			if projs, ok := o["projects"].([]any); ok {
				for _, rawP := range projs {
					p, ok := rawP.(map[string]any)
					if !ok {
						continue
					}
					pid := jsonGetString(p, "projectId")
					if pid == "" {
						continue
					}
					if pt, ok := jsonGetNumber(p, "projectType"); ok && pt == 2 {
						continue
					}
					if firstProj == "" {
						firstProj = pid
					}
					if strings.Contains(jsonGetString(p, "projectName"), "默认项目") {
						defaultProj = pid
					}
				}
				if defaultProj == "" {
					defaultProj = firstProj
				}
			}
			if defaultProj == "" {
				continue
			}
			isNamed := strings.Contains(jsonGetString(o, "organizationName"), "默认机构")
			if org == "" || (isNamed && !namedOrg) {
				org = orgID
				project = defaultProj
				namedOrg = isNamed
				if isNamed {
					break
				}
			}
		}
	}
	if org == "" || project == "" {
		return "", "", "", refreshRefusedError("该 Z.ai 账号没有可用于铸造 API key 的项目（无 GLM Coding Plan？）")
	}

	keysURL := fmt.Sprintf("%s/api/biz/v1/organization/%s/projects/%s/api_keys", zaiAPI, url.PathEscape(org), url.PathEscape(project))
	listAny, err := v.callEnvelope(ctx, http.MethodGet, keysURL, bizAuth, "", "", false)
	if err != nil {
		return "", "", "", err
	}
	keyID := ""
	if listArr, ok := listAny.([]any); ok {
		for _, rawK := range listArr {
			if k, ok := rawK.(map[string]any); ok {
				if jsonGetString(k, "name") == zcodeMintedKeyName {
					if apiKey := jsonGetString(k, "apiKey"); apiKey != "" {
						keyID = apiKey
						break
					}
				}
			}
		}
	}
	if keyID == "" {
		cBody, _ := json.Marshal(map[string]string{"name": zcodeMintedKeyName})
		createdAny, err := v.callEnvelope(ctx, http.MethodPost, keysURL, bizAuth, "", string(cBody), false)
		if err != nil {
			return "", "", "", err
		}
		createdMap, _ := createdAny.(map[string]any)
		keyID = jsonGetString(createdMap, "apiKey")
		if keyID == "" {
			return "", "", "", refreshRefusedError("Z.ai 拒绝创建 zcode-api-key（账号可能没有 Coding Plan）")
		}
	}
	copiedAny, err := v.callEnvelope(ctx, http.MethodGet, keysURL+"/copy/"+url.PathEscape(keyID), bizAuth, "", "", false)
	if err != nil {
		return "", "", "", err
	}
	copiedMap, _ := copiedAny.(map[string]any)
	secret := jsonGetString(copiedMap, "secretKey")
	if secret == "" {
		return "", "", "", refreshRefusedError("Z.ai 未返回 API key 的 secret，请重试登录")
	}
	return keyID + "." + secret, org, project, nil
}

func (v *ZCodeVendor) FetchModels(ctx context.Context, token TokenSet, _ *string) ([]RemoteModel, error) {
	if strings.TrimSpace(token.AccessToken) == "" {
		return nil, errors.New("ZCode 模型目录请求缺少 access token")
	}
	config, err := v.fetchProviderConfig(ctx)
	if err != nil {
		return nil, err
	}
	hasPlan, err := v.hasOwnCodingPlan(ctx, token)
	if err != nil {
		return nil, err
	}
	if !hasPlan {
		return nil, errors.New("ZCode 铸造的 API key 没有有效的 GLM Coding Plan 订阅；Start Plan/体验余额不能用于此 API key 聊天路径")
	}
	ids := zcodePlanModelIDs(config, zcodeIndividualPlanID)
	out := make([]RemoteModel, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if id != "" && !seen[strings.ToLower(id)] {
			seen[strings.ToLower(id)] = true
			out = append(out, RemoteModel{Slug: id, DisplayName: id})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("ZCode 远端配置中没有套餐 %s 的可用模型，拒绝回退到静态清单", zcodeIndividualPlanID)
	}
	return out, nil
}

func (v *ZCodeVendor) fetchProviderConfig(ctx context.Context) (map[string]any, error) {
	plat := zcodePlatformID()
	dataAny, err := v.callEnvelope(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/client/configs?app_version=%s&platform=%s", zcodeRoot, zcodeAppVersion, plat), "", newUUID(), "", false)
	if err != nil {
		if isRefreshRefusedErr(err) {
			return nil, fmt.Errorf("ZCode 配置端点拒绝了请求，无法拉取动态模型目录：%w", err)
		}
		return nil, err
	}
	dataMap, _ := dataAny.(map[string]any)
	cfgs := jsonGetMap(dataMap, "configs")
	rawURL := jsonGetString(cfgs, "builtin_provider_config_json")
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "cdn.z.ai") || u.Port() != "" || u.User != nil {
		return nil, errors.New("ZCode configs 未返回可信的 provider 配置 URL（builtin_provider_config_json），无法拉取动态模型目录")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", zcodeUserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ZCode provider 配置下载失败：HTTP %d", resp.StatusCode)
	}
	text, err := readBodyLimited(resp, 8<<20)
	if err != nil {
		return nil, err
	}
	cfg := tryParseObject(text)
	if cfg == nil {
		return nil, errors.New("ZCode provider 配置不是有效 JSON")
	}
	return cfg, nil
}

func (v *ZCodeVendor) hasOwnCodingPlan(ctx context.Context, token TokenSet) (bool, error) {
	dataAny, err := v.callEnvelope(ctx, http.MethodGet, zaiAPI+"/api/biz/subscription/list", strings.TrimSpace(token.AccessToken), "", "", true)
	if err != nil {
		return false, err
	}
	arr, ok := dataAny.([]any)
	if !ok {
		return false, errors.New("ZCode 订阅响应格式异常：data 必须是订阅数组，无法判定套餐")
	}
	hasValid := false
	for _, raw := range arr {
		sub, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		status := jsonGetString(sub, "status")
		if status == "" {
			return false, errors.New("ZCode 订阅响应格式异常：订阅缺少有效的 status，无法判定套餐")
		}
		if strings.EqualFold(status, "VALID") {
			hasValid = true
		}
	}
	return hasValid, nil
}

func zcodePlanModelIDs(config map[string]any, planID string) []string {
	root := jsonGetMap(config, "config")
	if root == nil {
		return nil
	}
	var ids []string
	on := map[string]bool{}
	add := func(id string) {
		if id != "" && !on[strings.ToLower(id)] {
			on[strings.ToLower(id)] = true
			ids = append(ids, id)
		}
	}
	if pcr := jsonGetMap(root, "providerConfigRules"); pcr != nil {
		if rules, ok := pcr["providerRules"].([]any); ok {
			for _, raw := range rules {
				r, ok := raw.(map[string]any)
				if !ok || jsonGetString(r, "providerId") != planID {
					continue
				}
				if builtins, ok := r["builtinModelIds"].([]any); ok {
					for _, rawID := range builtins {
						if s, ok := rawID.(string); ok {
							add(s)
						}
					}
				}
			}
		}
	}
	off := map[string]bool{}
	if mcr := jsonGetMap(root, "modelConfigRules"); mcr != nil {
		if rules, ok := mcr["builtinProviderModelRules"].([]any); ok {
			for _, raw := range rules {
				r, ok := raw.(map[string]any)
				if !ok || jsonGetString(r, "providerId") != planID {
					continue
				}
				mid := jsonGetString(r, "modelId")
				if mid == "" {
					continue
				}
				rc := jsonGetMap(r, "config")
				if en, has := jsonGetBool(rc, "enabled"); has && !en {
					off[strings.ToLower(mid)] = true
				} else {
					add(mid)
				}
			}
		}
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !off[strings.ToLower(id)] {
			out = append(out, id)
		}
	}
	return out
}

func zcodePlatformID() string {
	osName := "linux"
	if runtime.GOOS == "windows" {
		osName = "win32"
	} else if runtime.GOOS == "darwin" {
		osName = "darwin"
	}
	arch := "x64"
	if runtime.GOARCH == "arm64" {
		arch = "arm64"
	}
	return osName + "-" + arch
}

func (v *ZCodeVendor) callEnvelope(ctx context.Context, method, targetURL, auth, device, body string, modelAccessToken bool) (any, error) {
	var bodyReader *bytes.Reader
	if body != "" {
		bodyReader = bytes.NewReader([]byte(body))
	}
	var req *http.Request
	var err error
	if bodyReader != nil {
		req, err = http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
		if err == nil {
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
		}
	} else {
		req, err = http.NewRequestWithContext(ctx, method, targetURL, nil)
	}
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", zcodeUserAgent)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if strings.HasPrefix(strings.ToLower(targetURL), zcodeRoot+"/") {
		if device == "" {
			device = newUUID()
		}
		req.Header.Set("X-Device-Mid", device)
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if modelAccessToken && resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrModelUnauthorized
	}
	text, _ := readBodyLimited(resp, 4<<20)
	env := tryParseObject(text)
	if env == nil {
		return nil, fmt.Errorf("Z.ai 响应不是 JSON：HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return nil, refreshRefusedError(fmt.Sprintf("Z.ai 拒绝了请求（HTTP %d，请重新登录）", resp.StatusCode))
		}
		return nil, fmt.Errorf("Z.ai HTTP %d: %s", resp.StatusCode, jsonGetString(env, "msg"))
	}
	if codeVal, ok := jsonGetNumber(env, "code"); ok && codeVal != 0 && codeVal != 200 {
		return nil, fmt.Errorf("Z.ai 业务错误 code %d：%s", int(codeVal), jsonGetString(env, "msg"))
	}
	return env["data"], nil
}

func (v *ZCodeVendor) QueryQuota(ctx context.Context, token TokenSet, extraJSON *string) (QuotaResult, error) {
	key := strings.TrimSpace(token.AccessToken)
	personal := v.queryMonitor(ctx, zaiAPI, key, false, "", "")
	if personal != nil && personal.Success && len(personal.Windows) > 0 {
		return *personal, nil
	}
	if personal != nil && personal.Success && len(personal.Windows) == 0 {
		team := v.queryMonitor(ctx, zaiAPI, key, true, tryGetExtraString(extraJSON, "org"), tryGetExtraString(extraJSON, "project"))
		if team != nil && team.Success && len(team.Windows) > 0 {
			return *team, nil
		}
	}
	if personal != nil {
		return *personal, nil
	}
	return QuotaResult{Success: false, Error: strPtr("额度查询失败")}, nil
}

func (v *ZCodeVendor) queryMonitor(ctx context.Context, root, key string, team bool, org, project string) *QuotaResult {
	u := root + zhipuquota.QuotaPath
	if team {
		u += "?type=2"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return &QuotaResult{Success: false, Error: strPtr("额度查询失败：" + err.Error())}
	}
	req.Header.Set("Authorization", key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "en-US,en")
	if team && strings.TrimSpace(org) != "" && strings.TrimSpace(project) != "" {
		req.Header.Set("Bigmodel-Organization", strings.TrimSpace(org))
		req.Header.Set("Bigmodel-Project", strings.TrimSpace(project))
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return &QuotaResult{Success: false, Error: strPtr("额度查询失败：" + err.Error())}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &QuotaResult{
			Success:              false,
			Error:                strPtr("铸造的 API key 被拒绝，请重新登录"),
			CredentialInvalid:    true,
			UpstreamUnauthorized: resp.StatusCode == http.StatusUnauthorized,
		}
	}
	text, _ := readBodyLimited(resp, 2<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &QuotaResult{Success: false, Error: strPtr(fmt.Sprintf("额度查询 HTTP %d", resp.StatusCode))}
	}
	return v.ParseCachedQuota(text)
}

func (v *ZCodeVendor) ParseCachedQuota(rawJSON string) *QuotaResult {
	parsed := zhipuquota.Parse(rawJSON)
	if parsed == nil {
		return nil
	}
	if parsed.Error != nil {
		errMsg := *parsed.Error
		if parsed.IsKeyRefusal() {
			errMsg = "铸造的 API key 被拒绝，请重新登录"
		}
		return &QuotaResult{
			Success:           false,
			Error:             &errMsg,
			CredentialInvalid: parsed.IsKeyRefusal(),
		}
	}
	windows := make([]Window, 0, len(parsed.Windows))
	for _, zw := range parsed.Windows {
		pct := zw.UsedPercent
		lbl := ""
		if zw.ResetLabel != nil {
			lbl = *zw.ResetLabel
		}
		windows = append(windows, Window{
			ID:          zw.ID,
			Label:       zw.Label,
			UsedPercent: &pct,
			ResetLabel:  lbl,
		}.WithResetAt(zw.ResetAt))
	}
	return &QuotaResult{
		Success:  true,
		PlanType: parsed.Level,
		RawJSON:  rawJSON,
		Windows:  windows,
	}
}
