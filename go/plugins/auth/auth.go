// Package auth 认证管理插件（G1.5）：
// GET /api/auth/status + POST setup/login/refresh/logout（对齐 .NET AuthApiController 五端点），
// /api JWT 守卫（Bearer HS256，白名单匿名）。
package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/config"
	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// Plugin 认证插件。
type Plugin struct {
	Auth    *crypto.LocalAuthSettings
	JWT     *crypto.JWTService
	Limiter *crypto.LoginRateLimitService
	Reader  *sql.DB // SystemRuntimeSettings 读取（status features）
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
	r.Post("/setup", p.handleSetup)
	r.Post("/login", p.handleLogin)
	r.Post("/refresh", p.handleRefresh)
	r.Post("/logout", p.handleLogout)
}

// writeOK 统一成功信封。
func writeOK(w http.ResponseWriter, data any, message string) {
	writeJSON(w, http.StatusOK, domain.APIResponse[any]{Success: true, Data: data, Message: message})
}

func writeFail(w http.ResponseWriter, status int, message, code string) {
	writeJSON(w, status, domain.APIResponse[any]{Success: false, Data: nil, Message: message, ErrorCode: code})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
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
	if sub, ok := r.Context().Value(pluginsdk.CtxKeyAuthSubject).(string); ok && sub != "" {
		isAuthenticated = true
	}
	feats := p.loadFeatureFlags(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"hasPassword":     hasPassword,
		"isAuthenticated": isAuthenticated,
		"version":         config.Version,
		"buildTime":       config.BuildTime,
		"features":        feats,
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
	BootstrapToken  string `json:"bootstrapToken"`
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

func isoLocal(t interface{ Format(string) string }) string {
	return t.Format("2006-01-02T15:04:05.ffffffZ07:00")
}

func (p *Plugin) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req credentials
	if !readBody(w, r, &req) {
		return
	}
	// 防爆破：锁定时 200 + rate_limited（对齐 .NET Ok(Fail)）
	ip := clientIP(r)
	if ip != "" {
		if remaining := p.Limiter.CheckLocked(ip); remaining != nil {
			writeFail(w, http.StatusOK, "登录失败次数过多，请稍后再试", "rate_limited")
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
	res := crypto.VerifyPassword(req.Password, mustHash(w, p.Auth))
	if !res.OK {
		if ip != "" {
			p.Limiter.RecordFailure(ip)
		}
		writeFail(w, http.StatusOK, "密码错误", "invalid_credentials")
		return
	}
	if ip != "" {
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
	if strings.TrimSpace(req.RefreshToken) == "" {
		writeFail(w, http.StatusBadRequest, "refreshToken 不能为空", "refresh_token_required")
		return
	}
	tokens, err := p.JWT.Refresh(r.Context(), req.RefreshToken)
	if err != nil {
		writeFail(w, http.StatusOK, "refresh token 无效或已过期，请重新登录", "invalid_refresh_token")
		return
	}
	writeOK(w, toPayload(tokens), "")
}

func (p *Plugin) handleLogout(w http.ResponseWriter, r *http.Request) {
	var req credentials
	// logout 请求体可缺省（对齐 .NET LogoutRequest? 容忍）
	_ = readBody(w, r, &req)
	if strings.TrimSpace(req.RefreshToken) != "" {
		p.JWT.Revoke(r.Context(), req.RefreshToken)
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
	// 回环不等于本机（反代存在）：初始化令牌定长校验
	if !p.Auth.IsBootstrapTokenValid(req.BootstrapToken) {
		writeFail(w, http.StatusForbidden, "首次设置须携带部署本地初始化令牌，或通过安全配置预置密码哈希", "local_setup_required")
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

func mustHash(w http.ResponseWriter, l *crypto.LocalAuthSettings) string {
	hash, err := l.GetPasswordHash()
	if err != nil {
		writeFail(w, http.StatusInternalServerError, err.Error(), "auth_config_error")
		return ""
	}
	return hash
}

// clientIP 提取直连 IP（.NET 仅在回环直连时信任 X-Forwarded-For 的语义在此简化为
// 直连 IP；反代场景由部署层决定，Phase 5 网络策略阶段补齐信任链）。
func clientIP(r *http.Request) string {
	addr := r.RemoteAddr
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		addr = addr[:i]
	}
	return strings.Trim(addr, "[]")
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
