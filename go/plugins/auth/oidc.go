package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

const (
	oidcStateCookieName = "aitool_oidc_state"
	oidcStateTTL        = 10 * time.Minute
	oidcExchangeTTL     = 60 * time.Second
)

type oidcPendingState struct {
	Nonce        string
	CodeVerifier string
	RedirectURI  string
	ReturnURL    string
	ExpiresAt    time.Time
}

type oidcPendingExchange struct {
	Subject   string
	ReturnURL string
	ExpiresAt time.Time
}

func randomBase64URL(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func sanitizeReturnURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") {
		return "/"
	}
	return s
}

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (p *Plugin) pruneOIDCLocked(now time.Time) {
	for k, v := range p.oidcStates {
		if now.After(v.ExpiresAt) {
			delete(p.oidcStates, k)
		}
	}
	for k, v := range p.oidcExchange {
		if now.After(v.ExpiresAt) {
			delete(p.oidcExchange, k)
		}
	}
	if len(p.oidcStates) > 256 {
		for k := range p.oidcStates {
			delete(p.oidcStates, k)
			if len(p.oidcStates) <= 128 {
				break
			}
		}
	}
	if len(p.oidcExchange) > 256 {
		for k := range p.oidcExchange {
			delete(p.oidcExchange, k)
			if len(p.oidcExchange) <= 128 {
				break
			}
		}
	}
}

func redirectLoginError(w http.ResponseWriter, r *http.Request, returnURL, msg string) {
	q := url.Values{}
	q.Set("oidcError", msg)
	if ru := sanitizeReturnURL(returnURL); ru != "/" {
		q.Set("returnUrl", ru)
	}
	http.Redirect(w, r, "/login?"+q.Encode(), http.StatusFound)
}

func clearOIDCStateCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookieName,
		Value:    "",
		Path:     "/api/auth/oidc",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

// handleOIDCLogin 发起 ZeroGate OIDC 1.0 Authorization Code + PKCE S256 登录跳转。
func (p *Plugin) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	returnURL := sanitizeReturnURL(r.URL.Query().Get("returnUrl"))
	if p.ZeroGate == nil || !p.ZeroGate.IsOIDCActive() {
		redirectLoginError(w, r, returnURL, "ZeroGate OIDC 单点登录尚未启用")
		return
	}
	state, err := randomBase64URL(24)
	if err != nil {
		redirectLoginError(w, r, returnURL, "生成 OIDC state 失败")
		return
	}
	nonce, err := randomBase64URL(24)
	if err != nil {
		redirectLoginError(w, r, returnURL, "生成 OIDC nonce 失败")
		return
	}
	verifier, err := randomBase64URL(48)
	if err != nil {
		redirectLoginError(w, r, returnURL, "生成 PKCE 密钥失败")
		return
	}

	redirectURI := p.ZeroGate.ResolveRedirectURI(r)
	if redirectURI == "" {
		redirectLoginError(w, r, returnURL, "无法推导当前回调地址，请在系统设置中手动填写 Redirect URI")
		return
	}
	authURL, err := p.ZeroGate.BuildAuthorizeURL(redirectURI, state, nonce, pkceS256(verifier))
	if err != nil {
		redirectLoginError(w, r, returnURL, err.Error())
		return
	}

	p.oidcMu.Lock()
	if p.oidcStates == nil {
		p.oidcStates = make(map[string]oidcPendingState)
	}
	p.pruneOIDCLocked(time.Now())
	p.oidcStates[state] = oidcPendingState{
		Nonce:        nonce,
		CodeVerifier: verifier,
		RedirectURI:  redirectURI,
		ReturnURL:    returnURL,
		ExpiresAt:    time.Now().Add(oidcStateTTL),
	}
	p.oidcMu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookieName,
		Value:    state,
		Path:     "/api/auth/oidc",
		MaxAge:   int(oidcStateTTL.Seconds()),
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, authURL, http.StatusFound)
}

// handleOIDCCallback 接收 ZeroGate 回调，校验 state + Cookie，后端换取并验签 ID Token，
// 再通过 60 秒一次性交换码跳转回前端登录页（URL 中绝不暴露 JWT）。
func (p *Plugin) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	clearOIDCStateCookie(w, r)

	q := r.URL.Query()
	state := strings.TrimSpace(q.Get("state"))
	if errCode := strings.TrimSpace(q.Get("error")); errCode != "" {
		desc := strings.TrimSpace(q.Get("error_description"))
		msg := "ZeroGate 授权未通过"
		if desc != "" {
			msg = msg + "：" + desc
		} else {
			msg = msg + "（" + errCode + "）"
		}
		redirectLoginError(w, r, "/", msg)
		return
	}
	code := strings.TrimSpace(q.Get("code"))
	if state == "" || code == "" {
		redirectLoginError(w, r, "/", "ZeroGate 回调参数缺失，请重新发起登录")
		return
	}
	if p.ZeroGate == nil || !p.ZeroGate.IsOIDCActive() {
		redirectLoginError(w, r, "/", "ZeroGate OIDC 单点登录未启用")
		return
	}

	cookie, cerr := r.Cookie(oidcStateCookieName)
	if cerr != nil || len(cookie.Value) != len(state) || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(state)) != 1 {
		redirectLoginError(w, r, "/", "登录状态校验失败（Cookie 不匹配），请重新点击 ZeroGate 登录")
		return
	}

	p.oidcMu.Lock()
	p.pruneOIDCLocked(time.Now())
	pending, ok := p.oidcStates[state]
	delete(p.oidcStates, state)
	p.oidcMu.Unlock()
	if !ok || time.Now().After(pending.ExpiresAt) {
		redirectLoginError(w, r, "/", "登录会话已过期或已使用，请重新登录")
		return
	}

	claims, err := p.ZeroGate.ExchangeCodeAndVerify(r.Context(), code, pending.RedirectURI, pending.CodeVerifier, pending.Nonce)
	if err != nil {
		redirectLoginError(w, r, pending.ReturnURL, err.Error())
		return
	}

	exchangeCode, err := randomBase64URL(32)
	if err != nil {
		redirectLoginError(w, r, pending.ReturnURL, "生成登录交换码失败")
		return
	}
	p.oidcMu.Lock()
	if p.oidcExchange == nil {
		p.oidcExchange = make(map[string]oidcPendingExchange)
	}
	p.pruneOIDCLocked(time.Now())
	p.oidcExchange[exchangeCode] = oidcPendingExchange{
		Subject:   claims.DisplayIdentity(),
		ReturnURL: pending.ReturnURL,
		ExpiresAt: time.Now().Add(oidcExchangeTTL),
	}
	p.oidcMu.Unlock()

	outQ := url.Values{}
	outQ.Set("oidcCode", exchangeCode)
	if ru := sanitizeReturnURL(pending.ReturnURL); ru != "/" {
		outQ.Set("returnUrl", ru)
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/login?"+outQ.Encode(), http.StatusFound)
}

// handleOIDCExchange 一次性消费回调交换码，签发 AI-Tool 自身的 Access/Refresh JWT。
func (p *Plugin) handleOIDCExchange(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if !readBody(w, r, &in) {
		return
	}
	code := strings.TrimSpace(in.Code)
	if code == "" {
		writeFail(w, http.StatusBadRequest, "缺少 OIDC 交换码", "oidc_code_required")
		return
	}

	p.oidcMu.Lock()
	p.pruneOIDCLocked(time.Now())
	entry, ok := p.oidcExchange[code]
	delete(p.oidcExchange, code)
	p.oidcMu.Unlock()
	if !ok || time.Now().After(entry.ExpiresAt) {
		writeFail(w, http.StatusUnauthorized, "OIDC 登录凭证已过期或已使用，请重新登录", "oidc_code_invalid")
		return
	}

	subject := strings.TrimSpace(entry.Subject)
	if subject == "" {
		subject = "admin"
	}
	tokens, err := p.JWT.IssueTokens(r.Context(), subject)
	if err != nil {
		writeFail(w, http.StatusInternalServerError, "签发令牌失败", domain.ErrInternal)
		return
	}
	writeOK(w, toPayload(tokens), "ZeroGate 登录成功")
}
