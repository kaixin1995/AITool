package vendors

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	traeDeviceExchangePath = "/trae/api/v3/oauth/ExchangeToken"
	traeCallbackURL        = "http://127.0.0.1:17895/authorize"
)

type traeSite struct {
	key, label, web, auth, clientID, pluginVersion, ideVersion string
	deviceIDDigits                                             int
	defaultModelHost, appID, clientVersion, clientVersionCode  string
	global                                                     bool
}

var (
	traeCN = traeSite{
		key: "trae-cn", label: "Trae CN", web: "https://www.trae.cn", auth: "https://api.trae.cn",
		clientID: "ono9krqynydwx5", pluginVersion: "2.3.62834", ideVersion: "3.3.99", deviceIDDigits: 16,
		defaultModelHost: "https://trae-api-cn.mchost.guru", appID: "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8",
		clientVersion: "0.1.69", clientVersionCode: "20260917", global: false,
	}
	traeGlobal = traeSite{
		key: "trae-global", label: "Trae Global", web: "https://www.trae.ai", auth: "https://growsg-normal.trae.ai",
		clientID: "ono9krqynydwx5", pluginVersion: "2.3.62834", ideVersion: "3.5.51", deviceIDDigits: 19,
		defaultModelHost: "https://coresg-normal.trae.ai", appID: "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8",
		clientVersion: "0.1.69", clientVersionCode: "20260917", global: true,
	}
	traeModelFunctions    = []string{"chat_v3", "solo_work_lite", "solo_agent", "solo_agent_lite", "solo_coder"}
	traeExchangeIdentities = []struct {
		clientID, platform, version string
	}{
		{"en1oxy7wnw8j9n", "SOLO_PC", "0.1.64"},
		{"ono9krqynydwx5", "IDE_PC", "3.3.99"},
	}
)

// TraeVendor Trae CN / Trae Global 适配器（浏览器授权 + 粘贴回调 + P-256 设备密钥签名续期）。
type TraeVendor struct {
	http *http.Client
	site traeSite
	now  func() time.Time
}

func NewTraeVendor(httpClient *http.Client, global bool, now func() time.Time) *TraeVendor {
	if now == nil {
		now = time.Now
	}
	s := traeCN
	if global {
		s = traeGlobal
	}
	return &TraeVendor{http: httpClient, site: s, now: now}
}

func (v *TraeVendor) VendorKey() string               { return v.site.key }
func (v *TraeVendor) Label() string                   { return v.site.label }
func (v *TraeVendor) SupportsModelFetch() bool        { return true }
func (v *TraeVendor) CatalogScope() ModelCatalogScope { return CatalogAccountScoped }
func (v *TraeVendor) RefreshLead() time.Duration      { return 30 * time.Minute }
func (v *TraeVendor) ChatSiteConfig() *ChatSiteConfig { return nil }

func (v *TraeVendor) DefaultModels() []ModelSpec {
	return []ModelSpec{
		{Slug: "claude-sonnet-4-5", DisplayName: "Claude Sonnet 4.5 (Trae)"},
		{Slug: "doubao-seed-1-6", DisplayName: "Doubao Seed 1.6 (Trae)"},
	}
}

type traeSession struct {
	DeviceID      string    `json:"DeviceId"`
	MachineID     string    `json:"MachineId"`
	PrivateKeyPEM string    `json:"PrivateKeyPem"`
	PublicKeyPEM  string    `json:"PublicKeyPem"`
	DeadlineUTC   time.Time `json:"DeadlineUtc"`
}

func (v *TraeVendor) StartSignIn(_ context.Context) (StartResult, error) {
	deviceID := randomDigits(v.site.deviceIDDigits)
	machineID := hex.EncodeToString(randomBytes(16))
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return StartResult{}, err
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return StartResult{}, err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return StartResult{}, err
	}
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))

	trace := newUUIDNoDash()
	q := url.Values{
		"login_version":     {"1"},
		"auth_from":         {"solo"},
		"login_channel":     {"native_ide"},
		"plugin_version":    {v.site.pluginVersion},
		"auth_type":         {"local"},
		"client_id":         {v.site.clientID},
		"redirect":          {"0"},
		"login_trace_id":    {trace},
		"auth_callback_url": {traeCallbackURL},
		"machine_id":        {machineID},
		"device_id":         {deviceID},
		"x_device_id":       {deviceID},
		"x_machine_id":      {machineID},
		"x_device_brand":    {"ASUS TUF Gaming A15 FA507RM_FA507RM"},
		"x_device_type":     {"windows"},
		"x_os_version":      {"Windows 10 Pro"},
		"x_env":             {""},
		"x_app_version":     {v.site.ideVersion},
		"x_app_type":        {"stable"},
		"hide_saas_login":   {"false"},
	}
	authURL := v.site.web + "/authorization?" + q.Encode()
	sess, _ := json.Marshal(traeSession{
		DeviceID:      deviceID,
		MachineID:     machineID,
		PrivateKeyPEM: privPEM,
		PublicKeyPEM:  pubPEM,
		DeadlineUTC:   v.now().UTC().Add(15 * time.Minute),
	})
	return StartResult{
		AuthorizeURL: authURL,
		Instructions: fmt.Sprintf("在浏览器完成 %s 登录并授权，然后把回跳到 127.0.0.1:17895 的完整地址粘贴回来", v.site.label),
		SessionJSON:  string(sess),
	}, nil
}

func (v *TraeVendor) PollSignIn(_ context.Context, _ string) (PollResult, error) {
	return PollResult{IsPending: true, Error: strPtr("请粘贴回调地址完成登录")}, nil
}

func (v *TraeVendor) CompleteWithCallback(_ context.Context, sessionJSON, callbackURL string) (PollResult, error) {
	var sess traeSession
	if err := json.Unmarshal([]byte(sessionJSON), &sess); err != nil {
		return PollResult{}, errors.New("登录会话无效，请重新发起")
	}
	if !v.now().UTC().Before(sess.DeadlineUTC) {
		return PollResult{IsExpired: true, Error: strPtr("登录已超时，请重新发起")}, nil
	}
	u, err := url.Parse(strings.TrimSpace(callbackURL))
	if err != nil || !u.IsAbs() {
		return PollResult{Error: strPtr("回调地址无法解析，请粘贴完整的 127.0.0.1:17895/authorize 回跳地址")}, nil
	}
	q := u.Query()
	if errMsg := strings.TrimSpace(q.Get("error")); errMsg != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		if desc == "" {
			desc = errMsg
		}
		return PollResult{Error: &desc}, nil
	}
	userJwt := strings.TrimSpace(q.Get("userJwt"))
	rt := strings.TrimSpace(q.Get("refreshToken"))
	if userJwt == "" && rt == "" {
		return PollResult{Error: strPtr("回调缺少 userJwt/refreshToken，请重新发起登录")}, nil
	}
	hostRaw := q.Get("host")
	if hostRaw == "" {
		hostRaw = q.Get("api")
	}
	region := q.Get("region")
	if region == "" {
		region = q.Get("aiRegion")
	}
	if region == "" {
		region = q.Get("AIRegion")
	}
	extraMap := map[string]string{
		"deviceId":         sess.DeviceID,
		"machineId":        sess.MachineID,
		"devicePrivateKey": sess.PrivateKeyPEM,
		"devicePublicKey":  sess.PublicKeyPEM,
		"uid":              q.Get("uid"),
	}
	if h := readTraeCallbackHost(hostRaw); h != "" {
		extraMap["modelHost"] = h
	}
	if strings.TrimSpace(region) != "" {
		extraMap["region"] = strings.TrimSpace(region)
	}
	extraBytes, _ := json.Marshal(extraMap)
	extraStr := string(extraBytes)
	return PollResult{
		Tokens: &TokenSet{
			AccessToken:  userJwt,
			RefreshToken: optStrPtr(rt),
			ExpiresAt:    traeJWTExpiry(userJwt),
		},
		ExternalUserID: optStrPtr(q.Get("uid")),
		ExtraJSON:      &extraStr,
	}, nil
}

func (v *TraeVendor) RefreshToken(ctx context.Context, current TokenSet, extraJSON *string) (TokenSet, error) {
	rt := ""
	if current.RefreshToken != nil {
		rt = strings.TrimSpace(*current.RefreshToken)
	}
	deviceID := tryGetExtraString(extraJSON, "deviceId")
	machineID := tryGetExtraString(extraJSON, "machineId")
	privPEM := tryGetExtraString(extraJSON, "devicePrivateKey")
	pubPEM := tryGetExtraString(extraJSON, "devicePublicKey")
	if deviceID == "" || machineID == "" || privPEM == "" || pubPEM == "" {
		return TokenSet{}, refreshRefusedError("Trae 设备密钥缺失，请重新登录")
	}
	var lastRefused error
	for _, ident := range traeExchangeIdentities {
		res, refused, err := v.boundExchange(ctx, rt, deviceID, machineID, privPEM, pubPEM, ident.clientID, ident.platform, ident.version)
		if err == nil {
			return res, nil
		}
		if refused {
			lastRefused = err
			continue
		}
		return TokenSet{}, err
	}
	if lastRefused != nil {
		return TokenSet{}, refreshRefusedError(lastRefused.Error())
	}
	return TokenSet{}, refreshRefusedError("Trae refresh_token 已失效，请重新登录")
}

func (v *TraeVendor) boundExchange(ctx context.Context, refreshToken, deviceID, machineID, privPEM, pubPEM, clientID, platform, version string) (TokenSet, bool, error) {
	ts := v.now().UTC().Unix()
	nonce := hex.EncodeToString(randomBytes(16))
	sig, err := SignTraeDeviceProof(privPEM, clientID, refreshToken, ts, nonce)
	if err != nil {
		return TokenSet{}, true, fmt.Errorf("Trae 设备密钥无效：%w", err)
	}
	payload := map[string]any{
		"ClientID":     clientID,
		"RefreshToken": refreshToken,
		"ClientSecret": "-",
		"UserID":       "",
		"DeviceInfo": map[string]any{
			"DeviceID":        deviceID,
			"MachineID":       machineID,
			"PlatformCode":    platform,
			"DeviceType":      "PC",
			"DeviceName":      "",
			"DeviceModel":     "",
			"ClientVersion":   version,
			"DevicePublicKey": pubPEM,
			"DeviceBrand":     "ASUS TUF Gaming A15 FA507RM_FA507RM",
			"DeviceCPU":       "AMD",
			"OSInfo":          "Windows",
			"OSVersion":       "10.0.22631",
		},
		"DeviceProof": map[string]any{
			"Signature": sig,
			"Timestamp": ts,
			"Nonce":     nonce,
		},
	}
	bodyBytes, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(v.site.auth, "/")+traeDeviceExchangePath, bytes.NewReader(bodyBytes))
	if err != nil {
		return TokenSet{}, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := v.http.Do(req)
	if err != nil {
		return TokenSet{}, false, err
	}
	defer resp.Body.Close()
	text, _ := readBodyLimited(resp, 2<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 || strings.Contains(text, "10101") {
			return TokenSet{}, true, fmt.Errorf("Trae 续期被拒（HTTP %d）", resp.StatusCode)
		}
		return TokenSet{}, false, fmt.Errorf("Trae 续期 HTTP %d: %s", resp.StatusCode, truncateText(text, 200))
	}
	root := tryParseObject(text)
	if root == nil {
		return TokenSet{}, false, errors.New("Trae 续期响应无法解析")
	}
	result := jsonGetMap(root, "Result")
	if result == nil {
		result = jsonGetMap(root, "result")
	}
	if result == nil {
		result = root
	}
	newToken := jsonGetString(result, "Token")
	if newToken == "" {
		newToken = jsonGetString(result, "token")
	}
	if newToken == "" {
		return TokenSet{}, false, errors.New("Trae 续期响应缺少 Token")
	}
	newRT := jsonGetString(result, "RefreshToken")
	if newRT == "" {
		newRT = jsonGetString(result, "refreshToken")
	}
	if newRT == "" {
		newRT = refreshToken
	}
	exp := traeReadWhen(result, "TokenExpireAt")
	if exp == nil {
		exp = traeReadWhen(result, "tokenExpireAt")
	}
	if exp == nil {
		exp = traeJWTExpiry(newToken)
	}
	return TokenSet{AccessToken: newToken, RefreshToken: &newRT, ExpiresAt: exp}, false, nil
}

// SignTraeDeviceProof 生成 Trae P-256 ECDSA-SHA256 RFC3279 DER 签名。
func SignTraeDeviceProof(privateKeyPEM, clientID, refreshToken string, timestamp int64, nonce string) (string, error) {
	block, _ := pem.Decode([]byte(privateKeyPEM))
	if block == nil {
		return "", errors.New("invalid PEM")
	}
	var priv *ecdsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		var ok bool
		priv, ok = k.(*ecdsa.PrivateKey)
		if !ok {
			return "", errors.New("not ECDSA private key")
		}
	} else if k, err2 := x509.ParseECPrivateKey(block.Bytes); err2 == nil {
		priv = k
	} else {
		return "", err
	}
	proofText := fmt.Sprintf("POST\n%s\n%s\n%s\n%d\n%s", traeDeviceExchangePath, clientID, refreshToken, timestamp, nonce)
	digest := sha256.Sum256([]byte(proofText))
	der, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(der), nil
}

func (v *TraeVendor) FetchModels(ctx context.Context, token TokenSet, extraJSON *string) ([]RemoteModel, error) {
	if strings.TrimSpace(token.AccessToken) == "" {
		return nil, errors.New("Trae 模型目录请求缺少 access token（Cloud-IDE-JWT）")
	}
	host := tryGetExtraString(extraJSON, "modelHost")
	if host == "" || !isTraeModelHost(host, v.site.global) {
		host = v.site.defaultModelHost
	}
	headers := v.ideHeaders(strings.TrimSpace(token.AccessToken), extraJSON)
	lists, err := v.fetchBatchLists(ctx, host, headers)
	if err != nil {
		return nil, err
	}
	if len(lists) == 0 {
		lists, err = v.fetchPerFunctionLists(ctx, host, headers)
		if err != nil {
			return nil, err
		}
	}
	var models []RemoteModel
	seen := map[string]bool{}
	for _, entries := range lists {
		for _, entry := range entries {
			if !v.isChatModel(entry) {
				continue
			}
			id := jsonGetString(entry, "config_name")
			if id == "" || seen[strings.ToLower(id)] {
				continue
			}
			seen[strings.ToLower(id)] = true
			name := traeEntryName(entry)
			if name == "" {
				name = id
			}
			models = append(models, RemoteModel{Slug: id, DisplayName: name})
		}
	}
	if len(models) == 0 {
		return nil, errors.New("Trae 模型目录接口未返回任何可用模型")
	}
	return models, nil
}

func (v *TraeVendor) fetchBatchLists(ctx context.Context, host string, headers map[string]string) ([][]map[string]any, error) {
	bodyBytes, _ := json.Marshal(map[string]any{
		"functions": traeModelFunctions,
		"agent_type": "",
		"current_config_info": map[string]any{"config_name": "", "is_custom_model": false},
		"mode_type":                 0,
		"access_type":               0,
		"ab_force_vids":             "",
		"ab_autotest_advanced_mode": 0,
		"show_custom_model":         true,
	})
	text, err := v.sendIDEPost(ctx, host+"/api/ide/v1/batch_get_detail_param", headers, string(bodyBytes))
	if err != nil {
		return nil, err
	}
	root := tryParseObject(text)
	if root == nil {
		return nil, errors.New("Trae batch_get_detail_param 响应无法解析为 JSON")
	}
	var groups []any
	if arr, ok := root["function_configs"].([]any); ok {
		groups = arr
	} else if d := jsonGetMap(root, "data"); d != nil {
		groups, _ = d["function_configs"].([]any)
	}
	if len(groups) == 0 {
		return nil, nil
	}
	var lists [][]map[string]any
	for _, rawG := range groups {
		g, ok := rawG.(map[string]any)
		if !ok {
			continue
		}
		fn := jsonGetString(g, "function")
		allowed := false
		for _, f := range traeModelFunctions {
			if f == fn {
				allowed = true
				break
			}
		}
		if !allowed {
			continue
		}
		var arr []any
		if a, ok := g["config_info_list"].([]any); ok {
			arr = a
		} else if d := jsonGetMap(g, "data"); d != nil {
			arr, _ = d["config_info_list"].([]any)
		}
		var entries []map[string]any
		for _, rawE := range arr {
			if e, ok := rawE.(map[string]any); ok && jsonGetString(e, "config_name") != "" {
				entries = append(entries, e)
			}
		}
		if len(entries) > 0 {
			lists = append(lists, entries)
		}
	}
	if len(lists) == 0 {
		return nil, nil
	}
	return lists, nil
}

func (v *TraeVendor) fetchPerFunctionLists(ctx context.Context, host string, headers map[string]string) ([][]map[string]any, error) {
	var lists [][]map[string]any
	lastErr := "无任何 function 返回列表"
	for _, fn := range traeModelFunctions {
		bodyBytes, _ := json.Marshal(map[string]any{
			"function":            fn,
			"config_names":        nil,
			"need_prompt":         false,
			"current_config_info": nil,
			"poly_prompt":         true,
			"mode_type":           nil,
			"agent_type":          nil,
		})
		text, err := v.sendIDEPost(ctx, host+"/api/ide/v1/get_detail_param", headers, string(bodyBytes))
		if err != nil {
			if errors.Is(err, ErrModelUnauthorized) || ctx.Err() != nil || isRefreshRefusedErr(err) {
				return nil, err
			}
			lastErr = err.Error()
			continue
		}
		root := tryParseObject(text)
		var arr []any
		if a, ok := root["config_info_list"].([]any); ok {
			arr = a
		} else if d := jsonGetMap(root, "data"); d != nil {
			arr, _ = d["config_info_list"].([]any)
		}
		var entries []map[string]any
		for _, rawE := range arr {
			if e, ok := rawE.(map[string]any); ok && jsonGetString(e, "config_name") != "" {
				entries = append(entries, e)
			}
		}
		if len(entries) > 0 {
			lists = append(lists, entries)
		}
	}
	if len(lists) == 0 {
		return nil, errors.New("Trae get_detail_param 兜底失败：" + lastErr)
	}
	return lists, nil
}

func (v *TraeVendor) sendIDEPost(ctx context.Context, targetURL string, headers map[string]string, body string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, val := range headers {
		req.Header.Set(k, val)
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", ErrModelUnauthorized
	}
	text, _ := readBodyLimited(resp, 4<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 401 || resp.StatusCode == 403 || strings.Contains(text, `"code":1001`) || strings.Contains(text, `"code":"1001"`) {
			return "", refreshRefusedError(fmt.Sprintf("Trae 登录已失效，请重新登录（HTTP %d）", resp.StatusCode))
		}
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncateText(text, 200))
	}
	return text, nil
}

func (v *TraeVendor) ideHeaders(token string, extraJSON *string) map[string]string {
	return map[string]string{
		"Authorization":      "Cloud-IDE-JWT " + token,
		"X-Cloudide-Token":   token,
		"x-ide-token":        token,
		"x-uid":              tryGetExtraString(extraJSON, "uid"),
		"x-app-id":           v.site.appID,
		"x-device-id":        tryGetExtraString(extraJSON, "deviceId"),
		"x-machine-id":       tryGetExtraString(extraJSON, "machineId"),
		"x-app-version":      v.site.clientVersion,
		"x-app-version-code": v.site.clientVersionCode,
		"x-ide-version":      v.site.clientVersion,
		"x-ide-version-code": v.site.clientVersionCode,
		"x-ide-version-type": "stable",
		"x-device-cpu":       "AMD",
		"x-device-brand":     "ASUS TUF Gaming A15 FA507RM_FA507RM",
		"x-device-type":      "windows",
		"x-os-version":       "Windows 10",
		"x-system-type":      "Windows",
	}
}

func (v *TraeVendor) isChatModel(entry map[string]any) bool {
	id := jsonGetString(entry, "config_name")
	if id == "" || strings.HasPrefix(strings.ToLower(id), "custom_model") {
		return false
	}
	if u := jsonGetString(entry, "usage"); u != "" && !strings.EqualFold(u, "chat_completion") {
		return false
	}
	if sw, has := jsonGetBool(entry, "config_switch"); has && !sw {
		return false
	}
	if cm, has := jsonGetBool(entry, "is_custom_model"); has && cm {
		return false
	}
	dc := jsonGetMap(entry, "display_config")
	if cm, has := jsonGetBool(dc, "is_custom_model"); has && cm {
		return false
	}
	if inv, has := jsonGetBool(entry, "is_invisible_to_user"); has && inv {
		return !v.site.global
	}
	if inv, has := jsonGetBool(dc, "is_invisible_to_user"); has && inv {
		return !v.site.global
	}
	return true
}

func traeEntryName(entry map[string]any) string {
	if dc := jsonGetMap(entry, "display_config"); dc != nil {
		if n := jsonGetString(dc, "display_name"); n != "" {
			return n
		}
	}
	if n := jsonGetString(entry, "display_name"); n != "" {
		return n
	}
	return jsonGetString(entry, "display_model_name")
}

func (v *TraeVendor) QueryQuota(_ context.Context, _ TokenSet, _ *string) (QuotaResult, error) {
	return QuotaResult{Success: true, PlanType: strPtr(v.site.label + "（已登录）")}, nil
}

func (v *TraeVendor) ParseCachedQuota(rawJSON string) *QuotaResult {
	root := tryParseObject(rawJSON)
	label := v.site.label + "（已登录）"
	if root != nil && jsonGetString(root, "planType") == label {
		return &QuotaResult{Success: true, PlanType: &label}
	}
	return nil
}

func readTraeCallbackHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return ""
	}
	h := strings.ToLower(u.Hostname())
	if h == "trae.cn" || strings.HasSuffix(h, ".trae.cn") ||
		h == "trae.ai" || strings.HasSuffix(h, ".trae.ai") ||
		h == "mchost.guru" || strings.HasSuffix(h, ".mchost.guru") {
		return u.Scheme + "://" + u.Host
	}
	return ""
}

func isTraeModelHost(raw string, global bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if global {
		return h == "trae.ai" || strings.HasSuffix(h, ".trae.ai")
	}
	if h == "mchost.guru" || strings.HasSuffix(h, ".mchost.guru") || strings.HasPrefix(h, "trae-api-") {
		return true
	}
	if h == "trae.cn" || strings.HasSuffix(h, ".trae.cn") {
		return !strings.HasPrefix(h, "www.") && !strings.HasPrefix(h, "api.") && !strings.HasPrefix(h, "grow")
	}
	return false
}

func traeReadWhen(m map[string]any, key string) *time.Time {
	if s := jsonGetString(m, key); s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			u := t.UTC()
			return &u
		}
	}
	if n, ok := jsonGetNumber(m, key); ok && n > 0 {
		ms := int64(n)
		if n < 1e11 {
			ms = int64(n * 1000)
		}
		t := time.UnixMilli(ms).UTC()
		return &t
	}
	return nil
}

func traeJWTExpiry(jwt string) *time.Time {
	parts := strings.Split(strings.TrimSpace(jwt), ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	if exp, ok := jsonGetNumber(tryParseObject(string(raw)), "exp"); ok && exp > 0 {
		t := time.Unix(int64(exp), 0).UTC()
		return &t
	}
	return nil
}

func randomDigits(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		num, _ := rand.Int(rand.Reader, big.NewInt(10))
		b.WriteString(strconv.FormatInt(num.Int64(), 10))
	}
	return b.String()
}
