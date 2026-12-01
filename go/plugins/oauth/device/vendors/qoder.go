package vendors

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	qoderModelsPath  = "/algo/api/v2/model/list?Encode=1"
	qoderCosyVersion = "1.1.69"
	qoderRSAPubPEM   = `-----BEGIN PUBLIC KEY-----
MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDA8iMH5c02LilrsERw9t6Pv5Nc
4k6Pz1EaDicBMpdpxKduSZu5OANqUq8er4GM95omAGIOPOh+Nx0spthYA2BqGz+l
6HRkPJ7S236FZz73In/KVuLnwI8JJ2CbuJap8kvheCCZpmAWpb/cPx/3Vr/J6I17
XcW+ML9FoCI6AOvOzwIDAQAB
-----END PUBLIC KEY-----`
)

type qoderSite struct {
	key, label, clientID, web, openAPI, api string
	deviceChat                              bool
}

var (
	qoderIntl = qoderSite{
		key: "qoder", label: "Qoder", clientID: "732aef47-9cf2-46a2-95fe-4cebb5d0d1fa",
		web: "https://qoder.com", openAPI: "https://openapi.qoder.sh", api: "https://api3.qoder.sh", deviceChat: false,
	}
	qoderCN = qoderSite{
		key: "qoder-cn", label: "Qoder CN", clientID: "e883ade2-e6e3-4d6d-adf7-f92ceff5fdcb",
		web: "https://qoder.cn", openAPI: "https://openapi.qoder.com.cn", api: "https://gateway.qoder.com.cn", deviceChat: true,
	}
)

// QoderVendor Qoder 国际站/国内站适配器（仅额度托管，聊天需 COSY 动态签名）。
type QoderVendor struct {
	http *http.Client
	site qoderSite
	now  func() time.Time
}

func NewQoderVendor(httpClient *http.Client, china bool, now func() time.Time) *QoderVendor {
	if now == nil {
		now = time.Now
	}
	s := qoderIntl
	if china {
		s = qoderCN
	}
	return &QoderVendor{http: httpClient, site: s, now: now}
}

func (v *QoderVendor) VendorKey() string               { return v.site.key }
func (v *QoderVendor) Label() string                   { return v.site.label }
func (v *QoderVendor) SupportsModelFetch() bool        { return true }
func (v *QoderVendor) CatalogScope() ModelCatalogScope { return CatalogAccountScoped }
func (v *QoderVendor) RefreshLead() time.Duration      { return 30 * time.Minute }
func (v *QoderVendor) ChatSiteConfig() *ChatSiteConfig { return nil }

func (v *QoderVendor) DefaultModels() []ModelSpec {
	return []ModelSpec{
		{Slug: "ultimate", DisplayName: "Qoder Ultimate"},
		{Slug: "fast", DisplayName: "Qoder Fast"},
		{Slug: "performance", DisplayName: "Qoder Performance"},
		{Slug: "efficient", DisplayName: "Qoder Efficient"},
	}
}

type qoderSession struct {
	Nonce       string    `json:"Nonce"`
	Verifier    string    `json:"Verifier"`
	MachineID   string    `json:"MachineId"`
	DeadlineUTC time.Time `json:"DeadlineUtc"`
}

func (v *QoderVendor) StartSignIn(_ context.Context) (StartResult, error) {
	verifier, challenge := pkcePair(64)
	nonce := newUUID()
	machineID := newUUID()
	q := url.Values{
		"challenge":        {challenge},
		"challenge_method": {"S256"},
		"nonce":            {nonce},
		"machine_id":       {machineID},
		"client_id":        {v.site.clientID},
	}
	authURL := v.site.web + "/device/selectAccounts?" + q.Encode()
	sess, _ := json.Marshal(qoderSession{
		Nonce:       nonce,
		Verifier:    verifier,
		MachineID:   machineID,
		DeadlineUTC: v.now().UTC().Add(15 * time.Minute),
	})
	return StartResult{
		AuthorizeURL: authURL,
		Instructions: fmt.Sprintf("请在浏览器中完成 %s 登录并授权本设备", v.site.label),
		SessionJSON:  string(sess),
	}, nil
}

func (v *QoderVendor) PollSignIn(ctx context.Context, sessionJSON string) (PollResult, error) {
	var sess qoderSession
	if err := json.Unmarshal([]byte(sessionJSON), &sess); err != nil {
		return PollResult{}, errors.New("登录会话无效，请重新发起")
	}
	if !v.now().UTC().Before(sess.DeadlineUTC) {
		return PollResult{IsExpired: true, Error: strPtr("登录已超时，请重新发起")}, nil
	}
	pollURL := fmt.Sprintf("%s/api/v1/deviceToken/poll?nonce=%s&verifier=%s&challenge_method=S256",
		v.site.openAPI, url.QueryEscape(sess.Nonce), url.QueryEscape(sess.Verifier))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
	if err != nil {
		return PollResult{IsPending: true}, nil
	}
	req.Header.Set("Accept", "application/json")
	resp, err := v.http.Do(req)
	if err != nil {
		return PollResult{IsPending: true}, nil
	}
	text, _ := readBodyLimited(resp, 2<<20)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return PollResult{IsPending: true}, nil
	}
	device := tryParseObject(text)
	deviceToken := jsonGetString(device, "token")
	if deviceToken == "" {
		return PollResult{IsPending: true}, nil
	}

	chatToken := ""
	chatRefresh := optStrPtr(jsonGetString(device, "refresh_token"))
	exp1, _ := jsonGetNumber(device, "expired_at")
	exp2, _ := jsonGetNumber(device, "expires_at")
	expires := qoderParseExpiry(v.now().UTC(), exp1, exp2)

	jobBody, _ := json.Marshal(map[string]string{"clientId": v.site.clientID})
	jobReq, err := http.NewRequestWithContext(ctx, http.MethodPost, v.site.openAPI+"/api/v1/me/jobToken", bytes.NewReader(jobBody))
	if err != nil {
		return PollResult{Error: strPtr("jobToken 请求失败：" + err.Error())}, nil
	}
	jobReq.Header.Set("Content-Type", "application/json")
	jobReq.Header.Set("Accept", "application/json")
	jobReq.Header.Set("Authorization", "Bearer "+deviceToken)
	jobResp, err := v.http.Do(jobReq)
	if err != nil {
		return PollResult{Error: strPtr("jobToken 请求失败：" + err.Error())}, nil
	}
	jobText, _ := readBodyLimited(jobResp, 2<<20)
	jobResp.Body.Close()
	if jobResp.StatusCode >= 200 && jobResp.StatusCode < 300 {
		job := tryParseObject(jobText)
		jt := jsonGetString(job, "token")
		if jt == "" {
			return PollResult{Error: strPtr("jobToken 响应缺少 token")}, nil
		}
		chatToken = jt
		if rt := jsonGetString(job, "refresh_token"); rt != "" {
			chatRefresh = &rt
		}
		jexp1, _ := jsonGetNumber(job, "expired_at")
		jexp2, _ := jsonGetNumber(job, "expires_at")
		expires = qoderParseExpiry(v.now().UTC(), jexp1, jexp2)
	} else if v.site.deviceChat && jobResp.StatusCode >= 400 && jobResp.StatusCode < 500 {
		chatToken = deviceToken
	} else {
		return PollResult{Error: strPtr(fmt.Sprintf("jobToken HTTP %d", jobResp.StatusCode))}, nil
	}

	var email, name, userID string
	userID = jsonGetString(device, "user_id")
	userReq, err := http.NewRequestWithContext(ctx, http.MethodGet, v.site.openAPI+"/api/v1/userinfo", nil)
	if err == nil {
		userReq.Header.Set("Accept", "application/json")
		userReq.Header.Set("Authorization", "Bearer "+deviceToken)
		if userResp, uerr := v.http.Do(userReq); uerr == nil {
			userText, _ := readBodyLimited(userResp, 1<<20)
			userResp.Body.Close()
			if userResp.StatusCode >= 200 && userResp.StatusCode < 300 {
				user := tryParseObject(userText)
				email = jsonGetString(user, "email")
				name = jsonGetString(user, "name")
				if id := jsonGetString(user, "id"); id != "" {
					userID = id
				} else if id := jsonGetString(user, "user_id"); id != "" {
					userID = id
				} else if id := jsonGetString(user, "uid"); id != "" {
					userID = id
				}
			}
		}
	}

	tokenSource := "job"
	if chatToken == deviceToken {
		tokenSource = "device"
	}
	extraBytes, _ := json.Marshal(map[string]string{
		"deviceToken": deviceToken,
		"machineId":   sess.MachineID,
		"tokenSource": tokenSource,
		"uid":         userID,
		"name":        name,
		"email":       email,
	})
	extraStr := string(extraBytes)
	return PollResult{
		Tokens:         &TokenSet{AccessToken: chatToken, RefreshToken: chatRefresh, ExpiresAt: &expires},
		Email:          optStrPtr(email),
		ExternalUserID: optStrPtr(userID),
		DisplayName:    optStrPtr(name),
		ExtraJSON:      &extraStr,
	}, nil
}

func (v *QoderVendor) CompleteWithCallback(_ context.Context, _, _ string) (PollResult, error) {
	return PollResult{}, ErrCallbackUnsupported
}

func (v *QoderVendor) RefreshToken(ctx context.Context, current TokenSet, extraJSON *string) (TokenSet, error) {
	rt := ""
	if current.RefreshToken != nil {
		rt = strings.TrimSpace(*current.RefreshToken)
	}
	if rt == "" {
		return TokenSet{}, refreshRefusedError("Qoder refresh_token 已失效，请重新登录")
	}
	endpoint := v.site.openAPI + "/api/v1/deviceToken/refresh"
	if strings.EqualFold(tryGetExtraString(extraJSON, "tokenSource"), "job") {
		endpoint = v.site.openAPI + "/api/v1/jobToken/refresh"
	}
	bodyBytes, _ := json.Marshal(map[string]string{"refresh_token": rt})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return TokenSet{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := v.http.Do(req)
	if err != nil {
		return TokenSet{}, err
	}
	defer resp.Body.Close()
	text, _ := readBodyLimited(resp, 2<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == 400 || resp.StatusCode == 401 {
			return TokenSet{}, refreshRefusedError("Qoder refresh_token 已失效，请重新登录")
		}
		return TokenSet{}, fmt.Errorf("Qoder 刷新失败：HTTP %d", resp.StatusCode)
	}
	body := tryParseObject(text)
	access := jsonGetString(body, "token")
	if access == "" {
		access = jsonGetString(body, "access_token")
	}
	if access == "" {
		return TokenSet{}, errors.New("Qoder 刷新响应缺少 token")
	}
	newRT := jsonGetString(body, "refresh_token")
	if newRT == "" {
		newRT = rt
	}
	exp1, _ := jsonGetNumber(body, "expired_at")
	exp2, _ := jsonGetNumber(body, "expires_at")
	exp := qoderParseExpiry(v.now().UTC(), exp1, exp2)
	return TokenSet{AccessToken: access, RefreshToken: &newRT, ExpiresAt: &exp}, nil
}

func (v *QoderVendor) FetchModels(ctx context.Context, token TokenSet, extraJSON *string) ([]RemoteModel, error) {
	uid := tryGetExtraString(extraJSON, "uid")
	if uid == "" {
		return nil, errors.New("Qoder 账号缺少 uid（旧登录未记录，请重新登录）")
	}
	machineID := tryGetExtraString(extraJSON, "machineId")
	if machineID == "" {
		return nil, errors.New("Qoder 账号缺少 machineId（请重新登录）")
	}
	name := tryGetExtraString(extraJSON, "name")
	email := tryGetExtraString(extraJSON, "email")
	targetURL := v.site.api + qoderModelsPath
	headers, err := BuildQoderCosyHeaders(targetURL, uid, name, email, strings.TrimSpace(token.AccessToken), machineID, v.now().UTC().Unix())
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	for k, val := range headers {
		req.Header.Set(k, val)
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	text, _ := readBodyLimited(resp, 4<<20)
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrModelUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Qoder 模型目录请求失败：HTTP %d: %s", resp.StatusCode, truncateText(text, 200))
	}
	root := tryParseObject(text)
	if root == nil {
		return nil, errors.New("Qoder 模型目录响应无法解析为 JSON")
	}
	var merged []map[string]any
	if appArr, ok := root["app"].([]any); ok {
		for _, raw := range appArr {
			if m, ok := raw.(map[string]any); ok {
				merged = append(merged, m)
			}
		}
	}
	insertedAfter := -1
	if chatArr, ok := root["chat"].([]any); ok {
		for _, raw := range chatArr {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			k := jsonGetString(m, "key")
			foundIdx := -1
			for idx, ex := range merged {
				if jsonGetString(ex, "key") == k {
					foundIdx = idx
					break
				}
			}
			if foundIdx >= 0 {
				insertedAfter = foundIdx
				continue
			}
			insertedAfter++
			merged = append(merged, nil)
			copy(merged[insertedAfter+1:], merged[insertedAfter:])
			merged[insertedAfter] = m
		}
	}
	models := make([]RemoteModel, 0, len(merged))
	seen := map[string]bool{}
	for _, m := range merged {
		if m == nil {
			continue
		}
		if en, has := jsonGetBool(m, "enable"); has && !en {
			continue
		}
		k := jsonGetString(m, "key")
		if k == "" || k == "auto" || k == "default" || seen[strings.ToLower(k)] {
			continue
		}
		seen[strings.ToLower(k)] = true
		disp := jsonGetString(m, "display_name")
		if disp == "" {
			disp = k
		}
		models = append(models, RemoteModel{Slug: k, DisplayName: disp})
	}
	if len(models) == 0 {
		return nil, errors.New("Qoder 模型目录未返回任何可用模型")
	}
	return models, nil
}

// BuildQoderCosyHeaders 生成 Qoder COSY RSA+AES-128-CBC+MD5 请求头。
func BuildQoderCosyHeaders(targetURL, uid, name, email, accessToken, machineID string, ts int64) (map[string]string, error) {
	rawInfoBytes, _ := json.Marshal(map[string]string{
		"uid":                  uid,
		"aid":                  "",
		"name":                 name,
		"email":                email,
		"security_oauth_token": accessToken,
	})
	aesKey := []byte(newUUIDNoDash()[:16])
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	padded := pkcs7Pad(rawInfoBytes, aes.BlockSize)
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, aesKey).CryptBlocks(encrypted, padded)
	infoB64 := base64.StdEncoding.EncodeToString(encrypted)

	pemBlock, _ := pem.Decode([]byte(qoderRSAPubPEM))
	if pemBlock == nil {
		return nil, errors.New("Qoder RSA 公钥解析失败")
	}
	pubAny, err := x509.ParsePKIXPublicKey(pemBlock.Bytes)
	if err != nil {
		return nil, err
	}
	pubRSA, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("Qoder RSA 公钥类型无效")
	}
	wrappedBytes, err := rsa.EncryptPKCS1v15(rand.Reader, pubRSA, aesKey)
	if err != nil {
		return nil, err
	}
	wrappedKey := base64.StdEncoding.EncodeToString(wrappedBytes)

	payloadBytes, _ := json.Marshal(map[string]string{
		"version":     "v1",
		"requestId":   newUUIDNoDash(),
		"info":        infoB64,
		"cosyVersion": qoderCosyVersion,
		"ideVersion":  "",
	})
	payloadB64 := base64.StdEncoding.EncodeToString(payloadBytes)
	u, _ := url.Parse(targetURL)
	path := ""
	if u != nil {
		path = u.Path
	}
	if strings.HasPrefix(path, "/algo") {
		path = path[5:]
	}
	tsStr := strconv.FormatInt(ts, 10)
	sigInput := fmt.Sprintf("%s\n%s\n%s\n%s\n%s", payloadB64, wrappedKey, tsStr, "", path)
	sigSum := md5.Sum([]byte(sigInput))
	signature := hex.EncodeToString(sigSum[:])

	return map[string]string{
		"Accept":                "application/json",
		"Accept-Encoding":       "identity",
		"Content-Type":          "application/json",
		"Authorization":         fmt.Sprintf("Bearer COSY.%s.%s", payloadB64, signature),
		"Cosy-Business-Product": "app",
		"Cosy-Business-Type":    "agent",
		"Cosy-ClientIp":         machineID,
		"Cosy-ClientType":       "10",
		"Cosy-Data-Policy":      "disagree",
		"Cosy-Date":             tsStr,
		"Cosy-Key":              wrappedKey,
		"Cosy-MachineId":        machineID,
		"Cosy-MachineToken":     machineID,
		"Cosy-MachineType":      "5",
		"Cosy-MachineOS":        qoderMachineOS(),
		"Cosy-Scene":            "app",
		"Cosy-User":             uid,
		"Cosy-Version":          qoderCosyVersion,
		"Login-Version":         "v2",
	}, nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

func qoderMachineOS() string {
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x86_64"
	case "386":
		arch = "x86"
	case "arm64":
		arch = "aarch64"
	}
	plat := runtime.GOOS
	if plat != "windows" && plat != "darwin" && plat != "linux" {
		plat = "unknown"
	}
	return arch + "_" + plat
}

func (v *QoderVendor) QueryQuota(ctx context.Context, token TokenSet, extraJSON *string) (QuotaResult, error) {
	deviceToken := tryGetExtraString(extraJSON, "deviceToken")
	if deviceToken == "" {
		deviceToken = strings.TrimSpace(token.AccessToken)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.site.openAPI+"/sash/api/v2/me/usage", nil)
	if err != nil {
		return QuotaResult{Success: false, Error: strPtr("额度查询失败：" + err.Error())}, nil
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(deviceToken))
	req.Header.Set("Cosy-ClientType", "10")
	req.Header.Set("User-Agent", "Qoder")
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
			AccessTokenUnauthorized: resp.StatusCode == http.StatusUnauthorized && deviceToken == strings.TrimSpace(token.AccessToken),
		}, nil
	}
	text, _ := readBodyLimited(resp, 2<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return QuotaResult{Success: false, Error: strPtr(fmt.Sprintf("额度查询 HTTP %d", resp.StatusCode))}, nil
	}
	parsed := ParseQoderUsage(text)
	if parsed == nil {
		return QuotaResult{Success: false, Error: strPtr("额度响应无法解析")}, nil
	}
	parsed.RawJSON = text
	return *parsed, nil
}

func (v *QoderVendor) ParseCachedQuota(rawJSON string) *QuotaResult {
	return ParseQoderUsage(rawJSON)
}

// ParseQoderUsage 解析 Qoder displayMode + qoderUsage 报文。
func ParseQoderUsage(rawJSON string) *QuotaResult {
	root := tryParseObject(rawJSON)
	if root == nil {
		return nil
	}
	mode := jsonGetString(root, "displayMode")
	if strings.EqualFold(mode, "enterprise") {
		return &QuotaResult{Success: true, PlanType: strPtr("Enterprise"), RawJSON: rawJSON}
	}
	usage := jsonGetMap(root, "qoderUsage")
	if !strings.EqualFold(mode, "qoder") || usage == nil {
		return nil
	}
	plan := jsonGetString(usage, "userType")
	if plan == "" {
		plan = jsonGetString(usage, "user_type")
	}
	var windows []Window
	addBucket := func(m map[string]any, fallback string) {
		if m == nil {
			return
		}
		total, ok := jsonGetNumber(m, "total")
		if !ok {
			total, ok = jsonGetNumber(m, "cap")
		}
		if !ok || total <= 0 {
			return
		}
		used, hasUsed := jsonGetNumber(m, "used")
		if !hasUsed {
			if rem, ok := jsonGetNumber(m, "remaining"); ok {
				used = total - rem
				hasUsed = true
			}
		}
		if !hasUsed || used < 0 {
			return
		}
		name := jsonGetString(m, "name")
		if name == "" {
			name = fallback
		}
		unit := jsonGetString(m, "unit")
		if unit == "" {
			unit = "credits"
		}
		pct := 100 * used / total
		if pct > 100 {
			pct = 100
		}
		windows = append(windows, Window{
			ID:          "qoder_" + strings.ToLower(sanitizeLettersDigits(name)),
			Label:       fmt.Sprintf("%s（%s/%s %s）", name, formatCreditFloat(used), formatCreditFloat(total), unit),
			UsedPercent: &pct,
		})
	}
	getField := func(a, b string) map[string]any {
		if m := jsonGetMap(usage, a); m != nil {
			return m
		}
		return jsonGetMap(usage, b)
	}
	addBucket(getField("userQuota", "user_quota"), "Credits")
	addBucket(getField("addOnQuota", "add_on_quota"), "Add-on credits")
	addBucket(getField("orgResourcePackage", "org_resource_package"), "Shared credits")
	dedRaw, exists := usage["dedicatedResourcePackages"]
	if !exists {
		dedRaw = usage["dedicated_resource_packages"]
	}
	if arr, ok := dedRaw.([]any); ok {
		for _, item := range arr {
			if m, ok := item.(map[string]any); ok {
				addBucket(m, "Dedicated credits")
			}
		}
	}
	return &QuotaResult{Success: true, PlanType: optStrPtr(plan), RawJSON: rawJSON, Windows: windows}
}

func qoderParseExpiry(nowUTC time.Time, values ...float64) time.Time {
	nowMs := nowUTC.UnixMilli()
	for _, v := range values {
		if v > 0 {
			ms := v
			if v < 1e12 {
				ms = v * 1000
			}
			if int64(ms) > nowMs {
				return time.UnixMilli(int64(ms)).UTC()
			}
		}
	}
	return nowUTC.Add(2 * time.Hour)
}
