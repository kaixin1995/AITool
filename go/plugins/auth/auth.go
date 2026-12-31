// Package auth 认证管理插件（G1.5）：
// GET /api/auth/status + POST setup/login/refresh/logout（对齐 .NET AuthApiController 五端点），
// /api JWT 守卫（Bearer HS256，白名单匿名）。
package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/config"
	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/internal/zerogate"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// Plugin 认证插件。
type Plugin struct {
	Auth     *crypto.LocalAuthSettings
	JWT      *crypto.JWTService
	Limiter  *crypto.LoginRateLimitService
	Captcha  *crypto.CaptchaService
	ZeroGate *zerogate.Manager
	Reader   *sql.DB // SystemRuntimeSettings 读取（status features）

	oidcMu       sync.Mutex
	oidcStates   map[string]oidcPendingState
	oidcExchange map[string]oidcPendingExchange
}

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID: "aitool.admin.auth", Name: "认证管理", Version: "1.0.0",
		Category:       pluginsdk.CategoryAdmin,
		Capabilities:   []pluginsdk.Capability{pluginsdk.CapAdminRoutes, pluginsdk.CapStorageRead},
		DefaultEnabled: true,
		Description:    "后台登录/JWT/首次设置/IP 防爆破",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/auth", Mount: p.mountRoutes})
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)

func (p *Plugin) mountRoutes(r chi.Router) {
	r.Get("/status", p.handleStatus)
	r.Get("/captcha", p.handleCaptcha)
	r.Post("/setup", p.handleSetup)
	r.Post("/login", p.handleLogin)
	r.Post("/refresh", p.handleRefresh)
	r.Post("/logout", p.handleLogout)
	r.Post("/change-password", p.handleChangePassword)
	r.Get("/oidc/login", p.handleOIDCLogin)
	r.Get("/oidc/callback", p.handleOIDCCallback)
	r.Post("/oidc/exchange", p.handleOIDCExchange)
	r.Post("/offline/challenge", p.handleOfflineLoginChallenge)
	r.Post("/offline/submit", p.handleOfflineSubmit)
	r.Post("/offline/poll", p.handleOfflineLoginPoll)
	r.Post("/offline/exchange", p.handleOfflineLoginExchange)
}

func (p *Plugin) requiresCaptcha(r *http.Request) bool {
	if p.Captcha == nil {
		return false
	}
	if p.Limiter == nil {
		return true
	}
	return p.Limiter.CaptchaRequired(clientIP(r))
}

func (p *Plugin) handleCaptcha(w http.ResponseWriter, r *http.Request) {
	if p.Captcha == nil {
		writeFail(w, http.StatusNotFound, "验证码未启用", "captcha_disabled")
		return
	}
	if p.Limiter != nil {
		if ip := clientIP(r); ip != "" {
			if remaining := p.Limiter.CheckLocked(ip); remaining != nil {
				w.Header().Set("Retry-After", strconv.Itoa(*remaining))
				writeFail(w, http.StatusTooManyRequests, fmt.Sprintf("操作过于频繁，IP 已被临时封禁，请 %d 秒后再试", *remaining), "rate_limited")
				return
			}
		}
	}
	ch, err := p.Captcha.Generate()
	if err != nil {
		writeFail(w, http.StatusInternalServerError, "生成验证码失败", domain.ErrInternal)
		return
	}
	writeOK(w, ch, "")
}

// writeOK 统一成功信封。
func writeOK(w http.ResponseWriter, data any, message string) {
	writeJSON(w, http.StatusOK, domain.OK[any](data, message))
}

func writeFail(w http.ResponseWriter, status int, message, code string) {
	// .NET 的失败响应是非泛型 ApiResponse.Fail(...)：没有 data 键。
	writeJSON(w, status, domain.Failure(message, code))
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	_ = enc.Encode(body)
}

func readBody(w http.ResponseWriter, r *http.Request, dest any) bool {
	defer func() { _ = r.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || json.Unmarshal(data, dest) != nil {
		writeFail(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return false
	}
	return true
}

// handleStatus 对齐 .NET：裸对象非信封；features 读 SystemRuntimeSettings。
func (p *Plugin) handleStatus(w http.ResponseWriter, r *http.Request) {
	hasPassword := p.Auth.HasConfiguredPassword()
	isAuthenticated := false
	authSubject := ""
	if sub, ok := r.Context().Value(pluginsdk.CtxKeyAuthSubject).(string); ok && sub != "" {
		isAuthenticated = true
		authSubject = sub
	}
	feats := p.loadFeatureFlags(r.Context())
	oidcEnabled := false
	oidcAutoRedirect := false
	allowLocalLogin := true
	approvalEnabled := false
	offlineFallbackReady := false
	zerogateIssuer := ""
	if p.ZeroGate != nil {
		snap := p.ZeroGate.Snapshot()
		oidcEnabled = snap.IsOIDCActive()
		approvalEnabled = snap.IsApprovalActive()
		offlineFallbackReady = p.ZeroGate.IsOfflineFallbackReady()
		if oidcEnabled {
			oidcAutoRedirect = snap.OIDCAutoRedirect
			allowLocalLogin = snap.AllowLocalLogin
			zerogateIssuer = snap.IssuerURL
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"hasPassword":          hasPassword,
		"isAuthenticated":      isAuthenticated,
		"authSubject":          authSubject,
		"captchaRequired":      p.requiresCaptcha(r),
		"oidcEnabled":          oidcEnabled,
		"oidcAutoRedirect":     oidcAutoRedirect,
		"allowLocalLogin":      allowLocalLogin,
		"approvalEnabled":      approvalEnabled,
		"offlineFallbackReady": offlineFallbackReady,
		"zerogateIssuer":       zerogateIssuer,
		"version":              config.EffectiveVersion(),
		"buildTime":            config.EffectiveBuildTime(),
		"features":             feats,
	})
}

// loadFeatureFlags 读取运行时设置（库不可读时全 false 兜底，登录页仍可用）。
func (p *Plugin) loadFeatureFlags(ctx context.Context) map[string]any {
	tabs := map[string]any{
		"invocations": false, "diagnosticDumps": false, "simulator": false,
		"protocolDiagnostics": false, "sqlMigrations": false, "proxyProfiles": false,
	}
	feats := map[string]any{
		"oauthEnabled": false, "oauthInspectionEnabled": false,
		"developerEnabled": false, "developerTabs": tabs,
	}
	if p.Reader == nil {
		return feats
	}
	var s domain.SystemRuntimeSettings
	found, err := storage.QueryFirst(ctx, p.Reader, &s, `Id = 1`)
	if err != nil || !found {
		return feats
	}
	tabs["invocations"] = s.DeveloperTraceEnabled
	tabs["diagnosticDumps"] = s.DeveloperFailureDumpEnabled
	tabs["simulator"] = s.DeveloperSimulatorEnabled
	tabs["protocolDiagnostics"] = s.DeveloperProtocolDiagnosticsEnabled
	tabs["sqlMigrations"] = s.DeveloperSqlMigrationsEnabled
	tabs["proxyProfiles"] = s.DeveloperProxyProfilesEnabled
	feats["oauthEnabled"] = s.CodexFeaturesEnabled
	feats["oauthInspectionEnabled"] = s.CodexInspectionEnabled
	feats["developerEnabled"] = s.DeveloperFeaturesEnabled
	return feats
}

type credentials struct {
	Password        string `json:"password"`
	ConfirmPassword string `json:"confirmPassword"`
	RefreshToken    string `json:"refreshToken"`
	CaptchaID       string `json:"captchaId"`
	CaptchaCode     string `json:"captchaCode"`
}

// tokenPayload 对齐 .NET tokens 匿名对象形状。
type tokenPayload struct {
	AccessToken           string `json:"accessToken"`
	RefreshToken          string `json:"refreshToken"`
	AccessTokenExpiresAt  string `json:"accessTokenExpiresAt"`
	RefreshTokenExpiresAt string `json:"refreshTokenExpiresAt"`
}

func toPayload(t crypto.TokenPair) tokenPayload {
	return tokenPayload{
		AccessToken:           t.AccessToken,
		RefreshToken:          t.RefreshToken,
		AccessTokenExpiresAt:  isoLocal(t.AccessTokenExpiresAt),
		RefreshTokenExpiresAt: isoLocal(t.RefreshTokenExpiresAt),
	}
}

// isoLocal 对齐 System.Text.Json 的 DateTimeOffset 文本形态（小数秒最多 7 位去尾零 + ±hh:mm）。
func isoLocal(t time.Time) string {
	return domain.FormatDbTimeJSON(t)
}

func (p *Plugin) handleLogin(w http.ResponseWriter, r *http.Request) {
	if p.ZeroGate != nil && !p.ZeroGate.EffectiveAllowLocalLogin() {
		writeFail(w, http.StatusForbidden, "已启用 ZeroGate 强制单点登录，本地密码登录已关闭", "local_login_disabled")
		return
	}
	var req credentials
	if !readBody(w, r, &req) {
		return
	}
	// 防爆破：锁定时 200 + rate_limited（附带精确封禁剩余秒数与 Retry-After 头）
	ip := clientIP(r)
	if ip != "" && p.Limiter != nil {
		if remaining := p.Limiter.CheckLocked(ip); remaining != nil {
			w.Header().Set("Retry-After", strconv.Itoa(*remaining))
			writeFail(w, http.StatusOK, fmt.Sprintf("登录失败次数过多，IP 已被临时封禁，请 %d 秒后再试", *remaining), "rate_limited")
			return
		}
	}
	if strings.TrimSpace(req.Password) == "" {
		writeFail(w, http.StatusBadRequest, "密码不能为空", "password_required")
		return
	}
	if !p.Auth.HasConfiguredPassword() {
		writeFail(w, http.StatusBadRequest, "尚未设置后台密码，请先完成初始化设置", "setup_required")
		return
	}
	if p.requiresCaptcha(r) {
		if strings.TrimSpace(req.CaptchaID) == "" || strings.TrimSpace(req.CaptchaCode) == "" {
			writeFail(w, http.StatusBadRequest, "请输入验证码", "captcha_required")
			return
		}
		if !p.Captcha.Verify(req.CaptchaID, req.CaptchaCode) {
			if ip != "" && p.Limiter != nil {
				p.Limiter.RecordFailure(ip)
			}
			writeFail(w, http.StatusOK, "验证码错误或已过期，请刷新后重试", "invalid_captcha")
			return
		}
	}
	res := crypto.VerifyPassword(req.Password, mustHash(w, p.Auth))
	if !res.OK {
		if ip != "" && p.Limiter != nil {
			p.Limiter.RecordFailure(ip)
		}
		writeFail(w, http.StatusOK, "密码错误", "invalid_credentials")
		return
	}
	if ip != "" && p.Limiter != nil {
		p.Limiter.RecordSuccess(ip)
	}
	// 旧 MD5 透明升级（失败不影响本次登录）
	if res.NeedsUpgrade {
		_ = p.Auth.SavePasswordHash(crypto.HashPassword(req.Password))
	}
	tokens, err := p.JWT.IssueTokens(r.Context(), "admin")
	if err != nil {
		writeFail(w, http.StatusInternalServerError, "签发令牌失败", domain.ErrInternal)
		return
	}
	writeOK(w, toPayload(tokens), "登录成功")
}

func (p *Plugin) handleRefresh(w http.ResponseWriter, r *http.Request) {
	var req credentials
	if !readBody(w, r, &req) {
		return
	}
	ip := clientIP(r)
	if ip != "" && p.Limiter != nil {
		if remaining := p.Limiter.CheckLocked(ip); remaining != nil {
			w.Header().Set("Retry-After", strconv.Itoa(*remaining))
			writeFail(w, http.StatusOK, fmt.Sprintf("尝试次数过多，IP 已被临时封禁，请 %d 秒后再试", *remaining), "rate_limited")
			return
		}
	}
	if strings.TrimSpace(req.RefreshToken) == "" {
		writeFail(w, http.StatusBadRequest, "refreshToken 不能为空", "refresh_token_required")
		return
	}
	tokens, err := p.JWT.Refresh(r.Context(), req.RefreshToken)
	if err != nil {
		if ip != "" && p.Limiter != nil {
			p.Limiter.RecordFailure(ip)
		}
		writeFail(w, http.StatusOK, "refresh token 无效或已过期，请重新登录", "invalid_refresh_token")
		return
	}
	if ip != "" && p.Limiter != nil {
		p.Limiter.RecordSuccess(ip)
	}
	writeOK(w, toPayload(tokens), "")
}

func (p *Plugin) handleLogout(w http.ResponseWriter, r *http.Request) {
	var req credentials
	// logout 请求体可缺省（对齐 .NET LogoutRequest? 容忍），不得在空 Body 时误写 400 头。
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
		if data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)); err == nil && strings.TrimSpace(string(data)) != "" {
			_ = json.Unmarshal(data, &req)
		}
	}
	if strings.TrimSpace(req.RefreshToken) != "" {
		p.JWT.Revoke(r.Context(), req.RefreshToken)
	}
	if p.ZeroGate != nil && p.ZeroGate.IsApprovalActive() {
		_ = p.ZeroGate.RevokeElevations(r.Context())
	}
	writeOK(w, "已登出", "")
}

func (p *Plugin) handleSetup(w http.ResponseWriter, r *http.Request) {
	var req credentials
	if !readBody(w, r, &req) {
		return
	}
	if p.Auth.HasConfiguredPassword() {
		writeFail(w, http.StatusBadRequest, "后台密码已设置，如需修改请联系管理员", "already_setup")
		return
	}
	if strings.TrimSpace(req.Password) == "" {
		writeFail(w, http.StatusBadRequest, "密码不能为空", "password_required")
		return
	}
	if len(req.Password) < 6 {
		writeFail(w, http.StatusBadRequest, "密码长度至少 6 位", "password_too_short")
		return
	}
	if req.Password != req.ConfirmPassword {
		writeFail(w, http.StatusBadRequest, "两次输入的密码不一致", "password_mismatch")
		return
	}
	ok, err := p.Auth.TrySetInitialPassword(req.Password)
	if err != nil {
		writeFail(w, http.StatusInternalServerError, "保存密码失败", domain.ErrInternal)
		return
	}
	if !ok {
		writeFail(w, http.StatusConflict, "后台密码已由另一个请求设置", "already_setup")
		return
	}
	tokens, err := p.JWT.IssueTokens(r.Context(), "admin")
	if err != nil {
		writeFail(w, http.StatusInternalServerError, "签发令牌失败", domain.ErrInternal)
		return
	}
	writeOK(w, toPayload(tokens), "密码设置成功")
}

type changePasswordRequest struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
	ConfirmPassword string `json:"confirmPassword"`
}

func (p *Plugin) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	sub, _ := r.Context().Value(pluginsdk.CtxKeyAuthSubject).(string)
	if strings.TrimSpace(sub) == "" {
		writeFail(w, http.StatusUnauthorized, "未认证", "unauthenticated")
		return
	}
	ip := clientIP(r)
	if ip != "" && p.Limiter != nil {
		if remaining := p.Limiter.CheckLocked(ip); remaining != nil {
			w.Header().Set("Retry-After", strconv.Itoa(*remaining))
			writeFail(w, http.StatusOK, fmt.Sprintf("尝试次数过多，IP 已被临时封禁，请 %d 秒后再试", *remaining), "rate_limited")
			return
		}
	}
	var req changePasswordRequest
	if !readBody(w, r, &req) {
		return
	}
	if !p.Auth.HasConfiguredPassword() {
		writeFail(w, http.StatusBadRequest, "尚未设置后台密码，请先完成初始化设置", "setup_required")
		return
	}
	if strings.TrimSpace(req.CurrentPassword) == "" {
		writeFail(w, http.StatusBadRequest, "当前密码不能为空", "current_password_required")
		return
	}
	if strings.TrimSpace(req.NewPassword) == "" {
		writeFail(w, http.StatusBadRequest, "新密码不能为空", "password_required")
		return
	}
	if len(req.NewPassword) < 6 {
		writeFail(w, http.StatusBadRequest, "新密码长度至少 6 位", "password_too_short")
		return
	}
	if req.NewPassword != req.ConfirmPassword {
		writeFail(w, http.StatusBadRequest, "两次输入的新密码不一致", "password_mismatch")
		return
	}
	if req.NewPassword == req.CurrentPassword {
		writeFail(w, http.StatusBadRequest, "新密码不能与当前密码相同", "password_unchanged")
		return
	}
	hash := mustHash(w, p.Auth)
	if hash == "" {
		return
	}
	if res := crypto.VerifyPassword(req.CurrentPassword, hash); !res.OK {
		if ip != "" && p.Limiter != nil {
			p.Limiter.RecordFailure(ip)
		}
		writeFail(w, http.StatusOK, "当前密码错误", "invalid_credentials")
		return
	}
	if err := p.Auth.SavePasswordHash(crypto.HashPassword(req.NewPassword)); err != nil {
		writeFail(w, http.StatusInternalServerError, "保存新密码失败", domain.ErrInternal)
		return
	}
	if ip != "" && p.Limiter != nil {
		p.Limiter.RecordSuccess(ip)
	}
	// 修改密码后吊销全部历史 refresh token，确保已泄露的旧会话立即失效。
	_ = p.JWT.RevokeAll(r.Context())
	tokens, err := p.JWT.IssueTokens(r.Context(), sub)
	if err != nil {
		writeFail(w, http.StatusInternalServerError, "签发令牌失败", domain.ErrInternal)
		return
	}
	writeOK(w, toPayload(tokens), "密码修改成功")
}

func mustHash(w http.ResponseWriter, l *crypto.LocalAuthSettings) string {
	hash, err := l.GetPasswordHash()
	if err != nil {
		writeFail(w, http.StatusInternalServerError, err.Error(), "auth_config_error")
		return ""
	}
	return hash
}

// clientIP 提取客户端真实 IP（仅直连为本地回环反代时才信任 X-Forwarded-For / X-Real-IP）。
func clientIP(r *http.Request) string {
	return crypto.ExtractClientIP(r)
}

// ---- JWT 守卫（宿主经 kernel.Options.Guard 注入） ----

// JWTGuard 构建真实 /api 守卫：白名单匿名，其余要求 Bearer access token。
func JWTGuard(jwtSvc *crypto.JWTService, whitelist []string) func(next http.Handler) http.Handler {
	allow := make(map[string]struct{}, len(whitelist))
	for _, p := range whitelist {
		allow[p] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := allow[r.URL.Path]; ok {
				// 对齐 .NET：白名单匿名放行，但携带合法 Bearer 时仍注入身份
				//（status 的 isAuthenticated 依赖此语义）
				if claims, err := parseBearer(jwtSvc, r.Header.Get("Authorization")); err == nil {
					ctx := context.WithValue(r.Context(), pluginsdk.CtxKeyAuthSubject, claims.Subject)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			claims, err := parseBearer(jwtSvc, r.Header.Get("Authorization"))
			if err != nil {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"success":false,"data":null,"message":"未认证","errorCode":"unauthenticated"}`))
				return
			}
			ctx := context.WithValue(r.Context(), pluginsdk.CtxKeyAuthSubject, claims.Subject)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func parseBearer(jwtSvc *crypto.JWTService, header string) (*crypto.Claims, error) {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return nil, errUnauthenticated
	}
	return jwtSvc.ParseAccessToken(strings.TrimSpace(header[len(prefix):]))
}

type staticError string

func (e staticError) Error() string { return string(e) }

const errUnauthenticated staticError = "unauthenticated"
