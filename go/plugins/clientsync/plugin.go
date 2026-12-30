package clientsync

// 桌面同步插件（aitool.clientsync）：
//   - 管理端 (/api/admin/client-sync/*)：创建/编辑/轮换/停用/删除客户端令牌，查看高危同步审计日志；
//   - 同步端 (/sync/v1/*)：HMAC-SHA256 + Nonce 防重放保护的 Codex / Google 账号查询、凭据租约、轮换回推与本地用量日志回传。

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/codex"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/google"
)

// 用量日志数值与时间窗口防污染上限。
const (
	maxUsageTokenValue    = 100_000_000 // 单次请求单类 Token 上限（100M）
	maxUsageDurationMs    = 86_400_000  // 单次请求最大耗时 24h
	maxUsageFutureSkew    = 10 * time.Minute
	maxUsagePastRetention = 365 * 24 * time.Hour
	maxUsageEventKeyLen   = 256
	maxUsageSessionIDLen  = 256
)

// codexLocalAccessKeyID 为所有通过 AIToolManager 直连回传的 Codex 日志预留一个固定虚拟 AccessKeyId，
// 保持 ProxyUsageLogs 表非空约束与历史查询兼容（非网关密钥，仅用于区分与统计）。
const codexLocalAccessKeyID = "00000000-0000-0000-0000-000000000000"

// codexLeaseRefreshLead 租约下发时若剩余有效期低于此阈值，先由服务端在凭据锁内刷新再下发，
// 尽可能拉长本地 access_token 寿命，避免本地与服务端同时触发 refresh_token 轮换。
const codexLeaseRefreshLead = 48 * time.Hour

// googleLeaseRefreshLead Google access_token 通常 1 小时过期，剩余 <20 分钟时下发前先刷新，
// 保证桌面端（15 分钟阈值）拿到租约后直接跳过本地二次刷新。
const googleLeaseRefreshLead = 20 * time.Minute

// Deps 插件依赖。
type Deps struct {
	Writer       *sql.DB
	Reader       *sql.DB
	CodexPlugin  *codex.Plugin
	GooglePlugin *google.Plugin
	Cache        *metadata.Cache
	Pricing      *pricing.Service
	// SiteUsageHook 收到本地直连调用日志后通知巡检缓存失效（对齐 SiteUsageTracker.Record）。
	SiteUsageHook func(siteID string, at time.Time)
	// AnalyticsInvalidator 日志落库后触发统计看板缓存版本递增（可选）。
	AnalyticsInvalidator func()
	Now                  func() time.Time
	Logger               *slog.Logger
}

// Plugin 桌面客户端安全同步插件。
type Plugin struct {
	d       Deps
	store   *Store
	limiter *crypto.LoginRateLimitService
	nonces  *nonceTracker
}

// NewPlugin 构建客户端同步插件。
func NewPlugin(d Deps) *Plugin {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	return &Plugin{
		d:       d,
		store:   &Store{Writer: d.Writer, Reader: d.Reader, Now: d.Now, Logger: d.Logger},
		limiter: crypto.NewLoginRateLimitService(),
		nonces:  newNonceTracker(),
	}
}

func (p *Plugin) now() time.Time {
	if p.d.Now != nil {
		return p.d.Now()
	}
	return time.Now()
}

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "桌面客户端安全同步",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryAdmin,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapAdminRoutes,
			pluginsdk.CapSecretsRead,
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
		},
		DefaultEnabled: true,
		Description:    "为 AIToolManager 等桌面端提供 HMAC-SHA256 签名认证的 Codex/Google 凭据租约与本地调用日志回传。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminRoutePrefix, Mount: p.mountAdminRoutes})
	reg.MountInbound(pluginsdk.RouteMount{Pattern: SyncRoutePrefix, Mount: p.mountSyncRoutes})
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)

// ---- 管理端路由（受 /api JWT + ZeroGate 高危审批保护） ----

func (p *Plugin) mountAdminRoutes(r chi.Router) {
	r.Get("/clients", p.adminListClients)
	r.Post("/clients", p.adminCreateClient)
	r.Put("/clients/{id}", p.adminUpdateClient)
	r.Post("/clients/{id}/rotate", p.adminRotateClient)
	r.Delete("/clients/{id}", p.adminDeleteClient)
	r.Get("/audits", p.adminListAudits)
}

type adminCreateClientRequest struct {
	Name         string   `json:"name"`
	Scopes       []string `json:"scopes"`
	AllowedCIDRs []string `json:"allowedCidrs"`
	ExpiresAt    *string  `json:"expiresAt"`
}

type adminUpdateClientRequest struct {
	Name         string   `json:"name"`
	Scopes       []string `json:"scopes"`
	AllowedCIDRs []string `json:"allowedCidrs"`
	IsEnabled    bool     `json:"isEnabled"`
	ExpiresAt    *string  `json:"expiresAt"`
}

func (p *Plugin) adminListClients(w http.ResponseWriter, r *http.Request) {
	records, err := p.store.ListClients(r.Context())
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "查询同步客户端列表失败", domain.ErrInternal)
		return
	}
	items := make([]ClientDTO, 0, len(records))
	for _, rec := range records {
		items = append(items, rec.ToDTO())
	}
	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"items":         items,
		"allScopes":     AllScopes,
		"defaultScopes": DefaultScopes,
	}, ""))
}

func (p *Plugin) adminCreateClient(w http.ResponseWriter, r *http.Request) {
	var req adminCreateClientRequest
	if !readAdminJSON(w, r, &req) {
		return
	}
	scopes := req.Scopes
	if len(scopes) == 0 {
		scopes = DefaultScopes
	}
	exp, ok := parseOptionalTime(w, req.ExpiresAt)
	if !ok {
		return
	}
	rec, plainToken, err := p.store.CreateClient(r.Context(), req.Name, scopes, req.AllowedCIDRs, exp)
	if err != nil {
		writeSyncError(w, http.StatusBadRequest, err.Error(), domain.ErrInvalidBody)
		return
	}
	p.store.AppendAudit(r.Context(), &rec.ID, rec.Name, "admin_create_client", "", nil,
		crypto.ExtractClientIP(r), true, fmt.Sprintf("scopes=%v cidrs=%v", rec.Scopes, rec.AllowedCIDRs))
	writeSyncJSON(w, http.StatusOK, domain.OK[any](IssuedClientDTO{
		Client: rec.ToDTO(),
		Token:  plainToken,
	}, "同步令牌已创建，请立即复制保存（此后不再展示明文）"))
}

func (p *Plugin) adminUpdateClient(w http.ResponseWriter, r *http.Request) {
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeSyncError(w, http.StatusBadRequest, "无效的客户端 ID", domain.ErrInvalidBody)
		return
	}
	var req adminUpdateClientRequest
	if !readAdminJSON(w, r, &req) {
		return
	}
	exp, validTime := parseOptionalTime(w, req.ExpiresAt)
	if !validTime {
		return
	}
	updated, err := p.store.UpdateClient(r.Context(), id, req.Name, req.Scopes, req.AllowedCIDRs, req.IsEnabled, exp)
	if err != nil {
		writeSyncError(w, http.StatusBadRequest, err.Error(), domain.ErrInvalidBody)
		return
	}
	if updated == nil {
		writeSyncError(w, http.StatusNotFound, "同步客户端不存在", domain.ErrNotFound)
		return
	}
	p.store.AppendAudit(r.Context(), &updated.ID, updated.Name, "admin_update_client", "", nil,
		crypto.ExtractClientIP(r), true, fmt.Sprintf("enabled=%v scopes=%v cidrs=%v", updated.IsEnabled, updated.Scopes, updated.AllowedCIDRs))
	writeSyncJSON(w, http.StatusOK, domain.OK[any](updated.ToDTO(), "已更新"))
}

func (p *Plugin) adminRotateClient(w http.ResponseWriter, r *http.Request) {
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeSyncError(w, http.StatusBadRequest, "无效的客户端 ID", domain.ErrInvalidBody)
		return
	}
	updated, plainToken, err := p.store.RotateClientToken(r.Context(), id)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "轮换令牌失败", domain.ErrInternal)
		return
	}
	if updated == nil {
		writeSyncError(w, http.StatusNotFound, "同步客户端不存在", domain.ErrNotFound)
		return
	}
	p.store.AppendAudit(r.Context(), &updated.ID, updated.Name, "admin_rotate_token", "", nil,
		crypto.ExtractClientIP(r), true, "rotated keyPrefix="+updated.KeyPrefix)
	writeSyncJSON(w, http.StatusOK, domain.OK[any](IssuedClientDTO{
		Client: updated.ToDTO(),
		Token:  plainToken,
	}, "同步令牌已轮换，旧令牌立即失效"))
}

func (p *Plugin) adminDeleteClient(w http.ResponseWriter, r *http.Request) {
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeSyncError(w, http.StatusBadRequest, "无效的客户端 ID", domain.ErrInvalidBody)
		return
	}
	existing, _ := p.store.FindByID(r.Context(), id)
	deleted, err := p.store.DeleteClient(r.Context(), id)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "删除失败", domain.ErrInternal)
		return
	}
	if !deleted {
		writeSyncError(w, http.StatusNotFound, "同步客户端不存在", domain.ErrNotFound)
		return
	}
	name := id
	if existing != nil {
		name = existing.Name
	}
	p.store.AppendAudit(r.Context(), &id, name, "admin_delete_client", "", nil, crypto.ExtractClientIP(r), true, "deleted")
	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{"deleted": true}, "已删除"))
}

func (p *Plugin) adminListAudits(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	items, err := p.store.ListAudits(r.Context(), limit)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "查询审计日志失败", domain.ErrInternal)
		return
	}
	writeSyncJSON(w, http.StatusOK, domain.OK[any](items, ""))
}

// ---- 桌面端同步路由（/sync/v1/*，全链路 HMAC-SHA256 + Nonce 防重放） ----

func (p *Plugin) mountSyncRoutes(r chi.Router) {
	r.Use(p.syncAuthMiddleware)

	r.Get("/ping", p.handlePing)

	// Codex 账号查询、凭据租约、本地轮换回推与调用日志回传
	r.With(p.requireScope(ScopeCodexRead)).Get("/codex/accounts", p.handleListCodexAccounts)
	r.With(p.requireScope(ScopeCodexRead)).Post("/codex/accounts/{id}/refresh-quota", p.handleRefreshCodexQuota)
	r.With(p.requireScope(ScopeCodexLease)).Post("/codex/accounts/{id}/lease", p.handleLeaseCodexCredential)
	r.With(p.requireScope(ScopeCodexReport)).Post("/codex/accounts/{id}/report-credential", p.handleReportCodexCredential)
	r.With(p.requireScope(ScopeCodexUsage)).Post("/codex/usage-logs", p.handleIngestCodexUsageLogs)

	// Google (Antigravity) 账号查询、远端刷额、凭据与专属指纹租约、老号指纹绑定与本地用量回传
	r.With(p.requireScope(ScopeGoogleRead)).Get("/google/accounts", p.handleListGoogleAccounts)
	r.With(p.requireScope(ScopeGoogleRead)).Post("/google/accounts/{id}/refresh-quota", p.handleRefreshGoogleQuota)
	r.With(p.requireScope(ScopeGoogleLease)).Post("/google/accounts/{id}/lease", p.handleLeaseGoogleCredential)
	r.With(p.requireScope(ScopeGoogleReport)).Post("/google/accounts/{id}/bind-device-profile", p.handleBindGoogleDeviceProfile)
	r.With(p.requireScope(ScopeGoogleUsage)).Post("/google/usage-logs", p.handleIngestGoogleUsageLogs)
}

func (p *Plugin) handlePing(w http.ResponseWriter, r *http.Request) {
	c := clientFromContext(r.Context())
	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"ok":         true,
		"clientId":   c.ID,
		"clientName": c.Name,
		"scopes":     c.Scopes,
		"serverTime": domain.FormatDbTimeJSON(p.now()),
		"providers": map[string]bool{
			"codex":  p.d.CodexPlugin != nil,
			"google": p.d.GooglePlugin != nil,
		},
	}, "连接正常"))
}

// ---- Codex 同步端点 ----

type syncQuotaWindow struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	UsedPercent        *float64 `json:"usedPercent"`
	ResetLabel         string   `json:"resetLabel"`
	ResetAtUTC         *string  `json:"resetAtUtc"`
	LimitWindowSeconds *float64 `json:"limitWindowSeconds"`
}

type syncCodexAccountDTO struct {
	ID                  string            `json:"id"`
	DisplayName         string            `json:"displayName"`
	Email               *string           `json:"email"`
	AccountID           *string           `json:"accountId"`
	PlanType            *string           `json:"planType"`
	LinkedSiteID        string            `json:"linkedSiteId"`
	IsEnabled           bool              `json:"isEnabled"`
	RequiresReauth      bool              `json:"requiresReauth"`
	IsQuotaCooling      bool              `json:"isQuotaCooling"`
	QuotaCoolingUntil   *string           `json:"quotaCoolingUntil"`
	FiveHourUsedPercent *float64          `json:"fiveHourUsedPercent"`
	WeeklyUsedPercent   *float64          `json:"weeklyUsedPercent"`
	Windows             []syncQuotaWindow `json:"windows"`
	LastQuotaCheckedAt  *string           `json:"lastQuotaCheckedAt"`
	TokenExpiresAt      *string           `json:"tokenExpiresAt"`
	CreatedAt           string            `json:"createdAt"`
}

func (p *Plugin) handleListCodexAccounts(w http.ResponseWriter, r *http.Request) {
	rows, err := p.d.Reader.QueryContext(r.Context(), `SELECT Id, DisplayName, Email, AccountId, PlanType, LinkedSiteId,
		IsEnabled, RequiresReauth, IsQuotaCooling, QuotaCoolingUntil, LastQuotaRawJson, LastQuotaCheckedAt, TokenExpiresAt, CreatedAt
		FROM CodexAccounts ORDER BY CreatedAt DESC`)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "查询 Codex 账号列表失败", domain.ErrInternal)
		return
	}
	defer rows.Close()
	items := make([]syncCodexAccountDTO, 0)
	for rows.Next() {
		var dto syncCodexAccountDTO
		var email, acctID, plan, coolingUntil, quotaRaw, quotaChecked, tokenExp, created sql.NullString
		var enabledInt, reauthInt, coolingInt int
		if err := rows.Scan(&dto.ID, &dto.DisplayName, &email, &acctID, &plan, &dto.LinkedSiteID,
			&enabledInt, &reauthInt, &coolingInt, &coolingUntil, &quotaRaw, &quotaChecked, &tokenExp, &created); err != nil {
			writeSyncError(w, http.StatusInternalServerError, "解析 Codex 账号失败", domain.ErrInternal)
			return
		}
		dto.Email = nullStr(email)
		dto.AccountID = nullStr(acctID)
		dto.PlanType = nullStr(plan)
		dto.IsEnabled = enabledInt != 0
		dto.RequiresReauth = reauthInt != 0
		dto.IsQuotaCooling = coolingInt != 0
		dto.QuotaCoolingUntil = formatNullTime(coolingUntil)
		dto.LastQuotaCheckedAt = formatNullTime(quotaChecked)
		dto.TokenExpiresAt = formatNullTime(tokenExp)
		if t := parseStoredTime(created); t != nil {
			dto.CreatedAt = domain.FormatDbTimeJSON(*t)
		}
		if quotaRaw.Valid && strings.TrimSpace(quotaRaw.String) != "" {
			var obs *time.Time
			if t := parseStoredTime(quotaChecked); t != nil {
				obs = t
			}
			parsed := codex.ParseUsage(quotaRaw.String, obs)
			dto.Windows = make([]syncQuotaWindow, 0, len(parsed.Windows))
			for _, win := range parsed.Windows {
				var resetStr *string
				if win.ResetAtUTC != nil {
					s := domain.FormatDbTimeJSON(*win.ResetAtUTC)
					resetStr = &s
				}
				dto.Windows = append(dto.Windows, syncQuotaWindow{
					ID:                 win.ID,
					Label:              win.Label,
					UsedPercent:        win.UsedPercent,
					ResetLabel:         win.ResetLabel,
					ResetAtUTC:         resetStr,
					LimitWindowSeconds: win.LimitWindowSeconds,
				})
				if win.ID == "five-hour" && dto.FiveHourUsedPercent == nil {
					dto.FiveHourUsedPercent = win.UsedPercent
				}
				if win.ID == "weekly" && dto.WeeklyUsedPercent == nil {
					dto.WeeklyUsedPercent = win.UsedPercent
				}
			}
		} else {
			dto.Windows = []syncQuotaWindow{}
		}
		items = append(items, dto)
	}
	if err := rows.Err(); err != nil {
		writeSyncError(w, http.StatusInternalServerError, "读取 Codex 账号列表失败", domain.ErrInternal)
		return
	}
	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"accounts":   items,
		"serverTime": domain.FormatDbTimeJSON(p.now()),
	}, ""))
}

func (p *Plugin) handleRefreshCodexQuota(w http.ResponseWriter, r *http.Request) {
	if p.d.CodexPlugin == nil {
		writeSyncError(w, http.StatusServiceUnavailable, "Codex 插件未启用", "provider_unavailable")
		return
	}
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeSyncError(w, http.StatusBadRequest, "无效的账号 ID", domain.ErrInvalidBody)
		return
	}
	info, err := p.d.CodexPlugin.Quota().Query(r.Context(), id, true)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "刷新额度失败: "+err.Error(), domain.ErrInternal)
		return
	}
	if info == nil || !info.Success {
		msg := "刷新额度失败"
		if info != nil && info.Error != "" {
			msg = info.Error
		}
		writeSyncError(w, http.StatusBadGateway, msg, "quota_refresh_failed")
		return
	}
	wins := make([]syncQuotaWindow, 0, len(info.Windows))
	for _, win := range info.Windows {
		var resetStr *string
		if win.ResetAtUTC != nil {
			s := domain.FormatDbTimeJSON(*win.ResetAtUTC)
			resetStr = &s
		}
		wins = append(wins, syncQuotaWindow{
			ID:                 win.ID,
			Label:              win.Label,
			UsedPercent:        win.UsedPercent,
			ResetLabel:         win.ResetLabel,
			ResetAtUTC:         resetStr,
			LimitWindowSeconds: win.LimitWindowSeconds,
		})
	}
	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"accountId":           id,
		"planType":            info.PlanType,
		"fiveHourUsedPercent": info.FiveHourUsed,
		"weeklyUsedPercent":   info.WeeklyUsed,
		"windows":             wins,
		"checkedAt":           domain.FormatDbTimeJSON(info.CheckedAt),
	}, ""))
}

type leaseCodexRequest struct {
	ForceRefresh bool `json:"forceRefresh"`
}

type codexLeaseDTO struct {
	ID             string  `json:"id"`
	DisplayName    string  `json:"displayName"`
	Email          *string `json:"email"`
	AccountID      *string `json:"accountId"`
	PlanType       *string `json:"planType"`
	LinkedSiteID   string  `json:"linkedSiteId"`
	AccessToken    string  `json:"accessToken"`
	RefreshToken   string  `json:"refreshToken"`
	IDToken        string  `json:"idToken"`
	TokenExpiresAt *string `json:"tokenExpiresAt"`
	LastRefreshAt  *string `json:"lastRefreshAt"`
	Refreshed      bool    `json:"refreshed"`
}

func (p *Plugin) handleLeaseCodexCredential(w http.ResponseWriter, r *http.Request) {
	c := clientFromContext(r.Context())
	remoteIP := crypto.ExtractClientIP(r)
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeSyncError(w, http.StatusBadRequest, "无效的账号 ID", domain.ErrInvalidBody)
		return
	}
	var req leaseCodexRequest
	if raw := bodyFromContext(r.Context()); len(bytesTrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			writeSyncError(w, http.StatusBadRequest, "请求体 JSON 格式错误", domain.ErrInvalidBody)
			return
		}
	}

	acct, err := p.loadCodexAccountFull(r.Context(), id)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "读取 Codex 账号失败", domain.ErrInternal)
		return
	}
	if acct == nil {
		writeSyncError(w, http.StatusNotFound, "Codex 账号不存在", domain.ErrNotFound)
		return
	}
	if acct.RequiresReauth {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "codex", &acct.Id, remoteIP, false, "account requires reauth")
		writeSyncError(w, http.StatusConflict, "该 Codex 账号需要重新授权，请先在 AI-Tool 后台重新登录", "requires_reauth")
		return
	}
	// 注：刻意不拦截 IsEnabled=false —— 用户常在 AI-Tool 代理侧禁用部分账号，专门留给桌面端 AIToolManager 独占使用。

	refreshed := false
	needRefresh := req.ForceRefresh ||
		acct.AccessToken == nil || strings.TrimSpace(*acct.AccessToken) == "" ||
		acct.TokenExpiresAt == nil || !acct.TokenExpiresAt.Time.After(p.now().Add(codexLeaseRefreshLead))

	if needRefresh && p.d.CodexPlugin != nil && acct.RefreshToken != nil && strings.TrimSpace(*acct.RefreshToken) != "" {
		stale := ""
		if acct.AccessToken != nil {
			stale = *acct.AccessToken
		}
		if newAccess, rerr := p.d.CodexPlugin.Refresher().RefreshForAccount(r.Context(), acct.Id, stale); rerr == nil && strings.TrimSpace(newAccess) != "" {
			if latest, lerr := p.loadCodexAccountFull(r.Context(), acct.Id); lerr == nil && latest != nil {
				acct = latest
				refreshed = true
			}
		} else if rerr != nil {
			// 若强制刷新或原 access_token 不可用，则直接报错，不把已失效令牌发给桌面端
			if req.ForceRefresh || acct.AccessToken == nil || strings.TrimSpace(*acct.AccessToken) == "" || (acct.TokenExpiresAt != nil && !acct.TokenExpiresAt.Time.After(p.now())) {
				p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "codex", &acct.Id, remoteIP, false, "refresh failed: "+rerr.Error())
				writeSyncError(w, http.StatusBadGateway, "服务端刷新 Codex 令牌失败: "+rerr.Error(), "refresh_failed")
				return
			}
		}
	}

	if acct.AccessToken == nil || strings.TrimSpace(*acct.AccessToken) == "" {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "codex", &acct.Id, remoteIP, false, "empty access token")
		writeSyncError(w, http.StatusConflict, "该账号缺少有效的 access_token", "missing_access_token")
		return
	}

	var expStr, lastRefStr *string
	if acct.TokenExpiresAt != nil {
		s := domain.FormatDbTimeJSON(acct.TokenExpiresAt.Time)
		expStr = &s
	}
	if acct.LastRefreshAt != nil {
		s := domain.FormatDbTimeJSON(acct.LastRefreshAt.Time)
		lastRefStr = &s
	}
	resp := codexLeaseDTO{
		ID:             acct.Id,
		DisplayName:    acct.DisplayName,
		Email:          acct.Email,
		AccountID:      acct.AccountId,
		PlanType:       acct.PlanType,
		LinkedSiteID:   acct.LinkedSiteId,
		AccessToken:    derefStr(acct.AccessToken),
		RefreshToken:   derefStr(acct.RefreshToken),
		IDToken:        derefStr(acct.IdToken),
		TokenExpiresAt: expStr,
		LastRefreshAt:  lastRefStr,
		Refreshed:      refreshed,
	}
	p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "codex", &acct.Id, remoteIP, true,
		fmt.Sprintf("email=%s refreshed=%v", derefStr(acct.Email), refreshed))
	writeSyncJSON(w, http.StatusOK, domain.OK[any](resp, ""))
}

type reportCodexCredentialRequest struct {
	PreviousRefreshToken string  `json:"previousRefreshToken"`
	AccessToken          string  `json:"accessToken"`
	RefreshToken         string  `json:"refreshToken"`
	IDToken              string  `json:"idToken"`
	LastRefresh          *string `json:"lastRefresh"`
}

// handleReportCodexCredential 接收本地 Codex 客户端主动触发 OAuth 轮换后的最新凭据，
// 在账号凭据锁内比对版本后安全回写 AI-Tool（防止两端 refresh_token 踩踏）。
func (p *Plugin) handleReportCodexCredential(w http.ResponseWriter, r *http.Request) {
	c := clientFromContext(r.Context())
	remoteIP := crypto.ExtractClientIP(r)
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeSyncError(w, http.StatusBadRequest, "无效的账号 ID", domain.ErrInvalidBody)
		return
	}
	var req reportCodexCredentialRequest
	if err := json.Unmarshal(bodyFromContext(r.Context()), &req); err != nil {
		writeSyncError(w, http.StatusBadRequest, "请求体 JSON 格式错误", domain.ErrInvalidBody)
		return
	}
	req.AccessToken = strings.TrimSpace(req.AccessToken)
	req.RefreshToken = strings.TrimSpace(req.RefreshToken)
	req.IDToken = strings.TrimSpace(req.IDToken)
	req.PreviousRefreshToken = strings.TrimSpace(req.PreviousRefreshToken)
	if req.AccessToken == "" && req.RefreshToken == "" {
		writeSyncError(w, http.StatusBadRequest, "accessToken 与 refreshToken 不能同时为空", domain.ErrInvalidBody)
		return
	}

	release, err := codex.LockCredentials(r.Context(), id)
	if err != nil {
		writeSyncError(w, http.StatusServiceUnavailable, "获取凭据锁失败", domain.ErrInternal)
		return
	}
	defer release()

	acct, err := p.loadCodexAccountFull(r.Context(), id)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "读取 Codex 账号失败", domain.ErrInternal)
		return
	}
	if acct == nil {
		writeSyncError(w, http.StatusNotFound, "Codex 账号不存在", domain.ErrNotFound)
		return
	}
	if acct.RequiresReauth {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "report_credential", "codex", &acct.Id, remoteIP, false, "account requires reauth")
		writeSyncError(w, http.StatusConflict, "该 Codex 账号需要重新授权，请先在 AI-Tool 后台重新登录", "requires_reauth")
		return
	}

	// 核验上报凭据的 workspace (account_id) 与当前账号一致（查 id_token 与 access_token JWT），杜绝串号污染。
	wantWS := strings.TrimSpace(derefStr(acct.AccountId))
	if req.IDToken != "" {
		claims := codex.ParseJWT(req.IDToken)
		if claims == nil {
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "report_credential", "codex", &acct.Id, remoteIP, false, "malformed id_token")
			writeSyncError(w, http.StatusBadRequest, "上报的 idToken 格式无效", "invalid_id_token")
			return
		}
		if wantWS != "" && (claims.AccountID == nil || !strings.EqualFold(strings.TrimSpace(*claims.AccountID), wantWS)) {
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "report_credential", "codex", &acct.Id, remoteIP, false, "id_token account_id mismatch")
			writeSyncError(w, http.StatusConflict, "上报凭据的 workspace account_id 与目标账号不一致，已拒绝回写", "identity_mismatch")
			return
		}
	}
	if req.AccessToken != "" && wantWS != "" {
		if claims := codex.ParseJWT(req.AccessToken); claims != nil && claims.AccountID != nil && strings.TrimSpace(*claims.AccountID) != "" {
			if !strings.EqualFold(strings.TrimSpace(*claims.AccountID), wantWS) {
				p.store.AppendAudit(r.Context(), &c.ID, c.Name, "report_credential", "codex", &acct.Id, remoteIP, false, "access_token account_id mismatch")
				writeSyncError(w, http.StatusConflict, "上报凭据的 workspace account_id 与目标账号不一致，已拒绝回写", "identity_mismatch")
				return
			}
		} else if atAccountID := extractCodexJWTAccountID(req.AccessToken); atAccountID != "" && !strings.EqualFold(atAccountID, wantWS) {
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "report_credential", "codex", &acct.Id, remoteIP, false, "access_token account_id mismatch")
			writeSyncError(w, http.StatusConflict, "上报凭据的 workspace account_id 与目标账号不一致，已拒绝回写", "identity_mismatch")
			return
		}
	}

	// 乐观锁：库内已有 refresh_token 时，若上报了新的不同 refresh_token，必须提供匹配的 previousRefreshToken（恒定时间比对），
	// 防止盲覆盖服务端已轮换的权威凭据（返回 409 credential_conflict 引导桌面端自动拉取服务端最新版）。
	currentRT := strings.TrimSpace(derefStr(acct.RefreshToken))
	if currentRT != "" {
		rtChanging := req.RefreshToken != "" && !secureEqual(currentRT, req.RefreshToken)
		if rtChanging && (req.PreviousRefreshToken == "" || !secureEqual(currentRT, req.PreviousRefreshToken)) {
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "report_credential", "codex", &acct.Id, remoteIP, false, "missing or mismatched previousRefreshToken on rotation")
			writeSyncError(w, http.StatusConflict, "服务端凭据已更新，请重新拉取最新凭据", "credential_conflict")
			return
		}
		if req.PreviousRefreshToken != "" && !secureEqual(currentRT, req.PreviousRefreshToken) && !secureEqual(currentRT, req.RefreshToken) {
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "report_credential", "codex", &acct.Id, remoteIP, false, "stale previousRefreshToken")
			writeSyncError(w, http.StatusConflict, "服务端凭据已更新，请重新拉取最新凭据", "credential_conflict")
			return
		}
	}

	// 幂等检查：完全一致则直接返回成功。
	if (req.AccessToken == "" || secureEqual(req.AccessToken, derefStr(acct.AccessToken))) &&
		(req.RefreshToken == "" || secureEqual(req.RefreshToken, derefStr(acct.RefreshToken))) &&
		(req.IDToken == "" || secureEqual(req.IDToken, derefStr(acct.IdToken))) {
		writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{"updated": false}, "凭据已是最新"))
		return
	}

	now := p.now()
	if req.AccessToken != "" && !secureEqual(req.AccessToken, derefStr(acct.AccessToken)) {
		if exp := extractJWTExp(req.AccessToken); exp != nil && exp.Before(now.Add(-maxClockSkew)) {
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "report_credential", "codex", &acct.Id, remoteIP, false, "expired access_token")
			writeSyncError(w, http.StatusBadRequest, "上报的 accessToken 已过期，已拒绝回写", "expired_access_token")
			return
		}
	}

	updated := *acct
	if req.AccessToken != "" {
		v := req.AccessToken
		updated.AccessToken = &v
	}
	if req.RefreshToken != "" {
		v := req.RefreshToken
		updated.RefreshToken = &v
	}
	if req.IDToken != "" {
		v := req.IDToken
		updated.IdToken = &v
	}
	if exp := extractJWTExp(req.AccessToken); exp != nil {
		t := domain.NewDbTime(*exp)
		updated.TokenExpiresAt = &t
	}
	lr := domain.NewDbTime(now)
	updated.LastRefreshAt = &lr

	synced, saveErr := codex.SaveCredentials(r.Context(), p.d.Writer, acct.Id, &updated, false, p.d.Logger)
	if saveErr != nil {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "report_credential", "codex", &acct.Id, remoteIP, false, "save failed: "+saveErr.Error())
		writeSyncError(w, http.StatusInternalServerError, "回写凭据失败: "+saveErr.Error(), domain.ErrInternal)
		return
	}
	if p.d.Cache != nil {
		p.d.Cache.Invalidate()
	}
	p.store.AppendAudit(r.Context(), &c.ID, c.Name, "report_credential", "codex", &acct.Id, remoteIP, true,
		fmt.Sprintf("siteSynced=%v", synced))
	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"updated":    true,
		"siteSynced": synced,
	}, "本地轮换凭据已同步至 AI-Tool"))
}

// ---- 本地 Codex 调用日志批量幂等回传 ----

type ingestUsageLogsRequest struct {
	Entries []ingestUsageEntry `json:"entries"`
}

type ingestUsageEntry struct {
	EventKey            string `json:"eventKey"`
	AccountID           string `json:"accountId"`
	LinkedSiteID        string `json:"linkedSiteId"`
	SessionID           string `json:"sessionId"`
	TurnID              string `json:"turnId"`
	Model               string `json:"model"`
	Status              string `json:"status"` // success / fail / canceled
	ErrorMessage        string `json:"errorMessage"`
	HttpStatusCode      *int   `json:"httpStatusCode"`
	InputTokens         int    `json:"inputTokens"`  // 不含缓存的新输入
	CachedTokens        int    `json:"cachedTokens"` // 缓存命中输入
	OutputTokens        int    `json:"outputTokens"`
	TotalTokens         int    `json:"totalTokens"`
	IsStreaming         bool   `json:"isStreaming"`
	FirstTokenLatencyMs int    `json:"firstTokenLatencyMs"`
	TotalDurationMs     int    `json:"totalDurationMs"`
	ReasoningEffort     string `json:"reasoningEffort"`
	RequestedAt         string `json:"requestedAt"` // RFC3339
}

// handleIngestCodexUsageLogs 批量幂等写入 ProxyUsageLogs（Source 固定为 "codex"，与现有可视化分析/额度周期完全无缝复用）。
func (p *Plugin) handleIngestCodexUsageLogs(w http.ResponseWriter, r *http.Request) {
	c := clientFromContext(r.Context())
	remoteIP := crypto.ExtractClientIP(r)

	var req ingestUsageLogsRequest
	if err := json.Unmarshal(bodyFromContext(r.Context()), &req); err != nil {
		writeSyncError(w, http.StatusBadRequest, "请求体 JSON 格式错误", domain.ErrInvalidBody)
		return
	}
	if len(req.Entries) == 0 {
		writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
			"inserted": 0, "duplicates": 0, "skipped": 0,
		}, ""))
		return
	}
	if len(req.Entries) > maxUsageBatchSize {
		writeSyncError(w, http.StatusBadRequest, fmt.Sprintf("单批最多允许 %d 条日志", maxUsageBatchSize), domain.ErrInvalidBody)
		return
	}

	// 预加载 CodexAccounts 的 Id -> LinkedSiteId 以及 LinkedSiteId 合法集合，防止伪造归属。
	acctToSite, validSites, err := p.loadCodexSiteLookup(r.Context())
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "加载 Codex 站点映射失败", domain.ErrInternal)
		return
	}
	codexModelAliases := p.loadModelLibraryDisplayMap(r.Context())

	tx, err := p.d.Writer.BeginTx(r.Context(), nil)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "开启入库事务失败", domain.ErrInternal)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	inserted := 0
	duplicates := 0
	skipped := 0
	seenSiteTimes := map[string]time.Time{}

	stmt, err := tx.PrepareContext(r.Context(), `INSERT OR IGNORE INTO ProxyUsageLogs
		(Id, SessionDigest, ParentSessionDigest, RequestId, AccessKeyId, ProtocolType, ForwardingMode,
		 RequestModel, AttemptedModel, TargetSiteId, Status, Source, RetryCount, RateLimitRetries,
		 AttemptIndex, IsFinalResult, FallbackTriggered, ErrorMessage, HttpStatusCode, ErrorCategory,
		 InputTokens, CachedTokens, OutputTokens, TotalTokens, IsStreaming, IsStreamInterrupted,
		 FirstTokenLatencyMs, StreamDurationMs, TotalDurationMs, ReasoningEffort, RequestedAt)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "准备日志写入语句失败", domain.ErrInternal)
		return
	}
	defer stmt.Close()

	now := p.now()
	for _, e := range req.Entries {
		eventKey := strings.TrimSpace(e.EventKey)
		if eventKey == "" || len(eventKey) > maxUsageEventKeyLen {
			skipped++
			continue
		}
		targetSiteID := ""
		if aid, ok := mvcbind.ParseGuid(e.AccountID); ok {
			targetSiteID = acctToSite[strings.ToLower(aid)]
		}
		if targetSiteID == "" {
			if sid, ok := mvcbind.ParseGuid(e.LinkedSiteID); ok && validSites[strings.ToLower(sid)] {
				targetSiteID = strings.ToLower(sid)
			}
		}
		if targetSiteID == "" {
			skipped++
			continue
		}

		reqAt := now
		if strings.TrimSpace(e.RequestedAt) != "" {
			parsed, perr := mvcbind.ParseDateTimeOffset(e.RequestedAt)
			if perr != nil {
				skipped++
				continue
			}
			// 拒绝越界的未来/远古时间戳，防止污染统计看板与额度周期窗口。
			if parsed.After(now.Add(maxUsageFutureSkew)) || parsed.Before(now.Add(-maxUsagePastRetention)) {
				skipped++
				continue
			}
			reqAt = parsed
		}

		status := strings.ToLower(strings.TrimSpace(e.Status))
		switch status {
		case "success", "fail", "canceled":
		case "error":
			status = "fail"
		default:
			status = "success"
		}

		inTok := clampInt(e.InputTokens, 0, maxUsageTokenValue)
		cachedTok := clampInt(e.CachedTokens, 0, maxUsageTokenValue)
		outTok := clampInt(e.OutputTokens, 0, maxUsageTokenValue)
		totalTok := inTok + cachedTok + outTok
		if totalTok == 0 && e.TotalTokens > 0 {
			totalTok = clampInt(e.TotalTokens, 0, maxUsageTokenValue)
		}

		model := strings.TrimSpace(e.Model)
		if model == "" {
			model = "codex"
		} else if canonical, ok := codexModelAliases[strings.ToLower(model)]; ok && canonical != "" {
			model = canonical
		}
		if len(model) > 190 {
			model = model[:190]
		}
		errMsg := strings.TrimSpace(e.ErrorMessage)
		if len(errMsg) > 1900 {
			errMsg = errMsg[:1900]
		}
		effort := strings.TrimSpace(e.ReasoningEffort)
		if len(effort) > 48 {
			effort = effort[:48]
		}

		// 绑定 targetSiteID + eventKey，避免不同账号间同名 eventKey 互相吞并。
		rowID := deterministicUUID("codex-local-row:" + targetSiteID + ":" + eventKey)
		reqID := deterministicUUID("codex-local-req:" + targetSiteID + ":" + eventKey)
		var sessionDigest any
		if sid := strings.TrimSpace(e.SessionID); sid != "" {
			if len(sid) > maxUsageSessionIDLen {
				sid = sid[:maxUsageSessionIDLen]
			}
			h := sha256.Sum256([]byte(sid))
			sessionDigest = hex.EncodeToString(h[:])
		}
		var httpCode any
		if e.HttpStatusCode != nil && *e.HttpStatusCode >= 100 && *e.HttpStatusCode <= 599 {
			httpCode = *e.HttpStatusCode
		}
		var errCat any
		if status != "success" {
			errCat = "local_codex"
		}

		totalDur := clampInt(e.TotalDurationMs, 0, maxUsageDurationMs)
		ttft := clampInt(e.FirstTokenLatencyMs, 0, totalDur)
		if totalDur == 0 {
			ttft = clampInt(e.FirstTokenLatencyMs, 0, maxUsageDurationMs)
		}
		streamDur := 0
		if totalDur > ttft {
			streamDur = totalDur - ttft
		}

		res, ierr := stmt.ExecContext(r.Context(),
			rowID, sessionDigest, nil, reqID, codexLocalAccessKeyID, "Responses", "local-direct",
			model, model, targetSiteID, status, "codex", 0, 0,
			1, 1, 0, errMsg, httpCode, errCat,
			inTok, cachedTok, outTok, totalTok, boolToInt(e.IsStreaming), 0,
			ttft, streamDur, totalDur, effort, domain.FormatDbTime(reqAt),
		)
		if ierr != nil {
			writeSyncError(w, http.StatusInternalServerError, "写入用量日志失败", domain.ErrInternal)
			return
		}
		affected, _ := res.RowsAffected()
		if affected > 0 {
			inserted++
			if prev, exists := seenSiteTimes[targetSiteID]; !exists || reqAt.After(prev) {
				seenSiteTimes[targetSiteID] = reqAt
			}
		} else {
			duplicates++
		}
	}

	if err := tx.Commit(); err != nil {
		writeSyncError(w, http.StatusInternalServerError, "提交用量日志事务失败", domain.ErrInternal)
		return
	}
	committed = true

	if p.d.SiteUsageHook != nil {
		for siteID, at := range seenSiteTimes {
			p.d.SiteUsageHook(siteID, at)
		}
	}
	if inserted > 0 && p.d.AnalyticsInvalidator != nil {
		p.d.AnalyticsInvalidator()
	}

	p.store.AppendAudit(r.Context(), &c.ID, c.Name, "ingest_usage_logs", "codex", nil, remoteIP, true,
		fmt.Sprintf("inserted=%d duplicates=%d skipped=%d", inserted, duplicates, skipped))

	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"inserted":   inserted,
		"duplicates": duplicates,
		"skipped":    skipped,
	}, ""))
}

// ---- Google (Antigravity) 同步端点（独立设备指纹 + 防双端撞车独占租约 + 本机用量回传） ----

type syncGoogleAccountDTO struct {
	ID                       string            `json:"id"`
	DisplayName              string            `json:"displayName"`
	Email                    *string           `json:"email"`
	AccountKind              string            `json:"accountKind"`
	ProjectID                *string           `json:"projectId"`
	SubscriptionTier         *string           `json:"subscriptionTier"`
	CreditAmount             *int              `json:"creditAmount"`
	LinkedSiteID             string            `json:"linkedSiteId"`
	IsEnabled                bool              `json:"isEnabled"`
	ManuallyDisabled         bool              `json:"manuallyDisabled"`
	RequiresReauth           bool              `json:"requiresReauth"`
	DisabledByUpstream       bool              `json:"disabledByUpstream"`
	IsQuotaCooling           bool              `json:"isQuotaCooling"`
	QuotaCoolingUntil        *string           `json:"quotaCoolingUntil"`
	HasDeviceProfile         bool              `json:"hasDeviceProfile"`
	DeviceProfileFingerprint string            `json:"deviceProfileFingerprint"`
	Windows                  []syncQuotaWindow `json:"windows"`
	LastQuotaCheckedAt       *string           `json:"lastQuotaCheckedAt"`
	TokenExpiresAt           *string           `json:"tokenExpiresAt"`
	CreatedAt                string            `json:"createdAt"`
}

func (p *Plugin) handleListGoogleAccounts(w http.ResponseWriter, r *http.Request) {
	rows, err := p.d.Reader.QueryContext(r.Context(), `SELECT Id, DisplayName, Email, AccountKind, ProjectId, SubscriptionTier,
		CreditAmount, LinkedSiteId, IsEnabled, ManuallyDisabled, RequiresReauth, DisabledByUpstream, IsQuotaCooling, QuotaCoolingUntil,
		LastQuotaRawJson, LastQuotaCheckedAt, DeviceProfileJson, TokenExpiresAt, CreatedAt
		FROM GoogleAccounts ORDER BY CreatedAt DESC`)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "查询 Google 账号列表失败", domain.ErrInternal)
		return
	}
	defer rows.Close()
	items := make([]syncGoogleAccountDTO, 0)
	for rows.Next() {
		var dto syncGoogleAccountDTO
		var email, projID, tier, coolingUntil, quotaRaw, quotaChecked, dpJSON, tokenExp, created sql.NullString
		var credit sql.NullInt64
		var enabledInt, manualInt, reauthInt, upstreamInt, coolingInt int
		if err := rows.Scan(&dto.ID, &dto.DisplayName, &email, &dto.AccountKind, &projID, &tier,
			&credit, &dto.LinkedSiteID, &enabledInt, &manualInt, &reauthInt, &upstreamInt, &coolingInt, &coolingUntil,
			&quotaRaw, &quotaChecked, &dpJSON, &tokenExp, &created); err != nil {
			writeSyncError(w, http.StatusInternalServerError, "解析 Google 账号失败", domain.ErrInternal)
			return
		}
		dto.Email = nullStr(email)
		dto.ProjectID = nullStr(projID)
		dto.SubscriptionTier = nullStr(tier)
		if credit.Valid {
			v := int(credit.Int64)
			dto.CreditAmount = &v
		}
		dto.IsEnabled = enabledInt != 0
		dto.ManuallyDisabled = manualInt != 0
		dto.RequiresReauth = reauthInt != 0
		dto.DisabledByUpstream = upstreamInt != 0
		dto.IsQuotaCooling = coolingInt != 0
		dto.QuotaCoolingUntil = formatNullTime(coolingUntil)
		dto.LastQuotaCheckedAt = formatNullTime(quotaChecked)
		dto.TokenExpiresAt = formatNullTime(tokenExp)
		if dp := google.ParseDeviceProfileJSON(nullStr(dpJSON)); dp != nil {
			dto.HasDeviceProfile = true
			dto.DeviceProfileFingerprint = dp.ShortFingerprint()
		}
		if t := parseStoredTime(created); t != nil {
			dto.CreatedAt = domain.FormatDbTimeJSON(*t)
		}
		if quotaRaw.Valid && strings.TrimSpace(quotaRaw.String) != "" {
			parsed := google.ParseAt(quotaRaw.String, p.now())
			dto.Windows = make([]syncQuotaWindow, 0, len(parsed))
			for _, win := range parsed {
				u := win.UsedPercent
				var resetStr *string
				if win.ResetAtUtc != nil {
					s := domain.FormatDbTimeJSON(*win.ResetAtUtc)
					resetStr = &s
				}
				dto.Windows = append(dto.Windows, syncQuotaWindow{
					ID:                 win.Id,
					Label:              win.Label,
					UsedPercent:        &u,
					ResetLabel:         win.ResetLabel,
					ResetAtUTC:         resetStr,
					LimitWindowSeconds: win.LimitWindowSeconds,
				})
			}
		} else {
			dto.Windows = []syncQuotaWindow{}
		}
		items = append(items, dto)
	}
	if err := rows.Err(); err != nil {
		writeSyncError(w, http.StatusInternalServerError, "读取 Google 账号列表失败", domain.ErrInternal)
		return
	}
	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"accounts":   items,
		"serverTime": domain.FormatDbTimeJSON(p.now()),
	}, ""))
}

func (p *Plugin) handleRefreshGoogleQuota(w http.ResponseWriter, r *http.Request) {
	if p.d.GooglePlugin == nil {
		writeSyncError(w, http.StatusServiceUnavailable, "Google 插件未启用", "provider_unavailable")
		return
	}
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeSyncError(w, http.StatusBadRequest, "无效的账号 ID", domain.ErrInvalidBody)
		return
	}
	acct, err := p.loadGoogleAccountFull(r.Context(), id)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "读取 Google 账号失败", domain.ErrInternal)
		return
	}
	if acct == nil {
		writeSyncError(w, http.StatusNotFound, "Google 账号不存在", domain.ErrNotFound)
		return
	}
	info, err := p.d.GooglePlugin.Quota().Query(r.Context(), acct, true)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "刷新 Google 额度失败: "+err.Error(), domain.ErrInternal)
		return
	}
	if info == nil || !info.Success {
		msg := "刷新 Google 额度失败"
		if info != nil && info.Error != nil && strings.TrimSpace(*info.Error) != "" {
			msg = *info.Error
		}
		writeSyncError(w, http.StatusBadGateway, msg, "quota_refresh_failed")
		return
	}
	wins := make([]syncQuotaWindow, 0, len(info.Windows))
	for _, win := range info.Windows {
		u := win.UsedPercent
		var resetStr *string
		if win.ResetAtUtc != nil {
			s := domain.FormatDbTimeJSON(*win.ResetAtUtc)
			resetStr = &s
		}
		wins = append(wins, syncQuotaWindow{
			ID:                 win.ID,
			Label:              win.Label,
			UsedPercent:        &u,
			ResetLabel:         win.ResetLabel,
			ResetAtUTC:         resetStr,
			LimitWindowSeconds: win.LimitWindowSeconds,
		})
	}
	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"accountId": id,
		"planType":  info.PlanType,
		"windows":   wins,
		"checkedAt": domain.FormatDbTimeJSON(info.CheckedAt),
	}, ""))
}

type leaseGoogleRequest struct {
	ForceRefresh     bool `json:"forceRefresh"`
	ExclusiveDesktop bool `json:"exclusiveDesktop"`
}

func (p *Plugin) handleLeaseGoogleCredential(w http.ResponseWriter, r *http.Request) {
	c := clientFromContext(r.Context())
	remoteIP := crypto.ExtractClientIP(r)
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeSyncError(w, http.StatusBadRequest, "无效的账号 ID", domain.ErrInvalidBody)
		return
	}
	var req leaseGoogleRequest
	if raw := bodyFromContext(r.Context()); len(bytesTrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			writeSyncError(w, http.StatusBadRequest, "请求体 JSON 格式错误", domain.ErrInvalidBody)
			return
		}
	}
	acct, err := p.loadGoogleAccountFull(r.Context(), id)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "读取 Google 账号失败", domain.ErrInternal)
		return
	}
	if acct == nil {
		writeSyncError(w, http.StatusNotFound, "Google 账号不存在", domain.ErrNotFound)
		return
	}
	if acct.DisabledByUpstream {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "google", &acct.Id, remoteIP, false, "account disabled by upstream")
		writeSyncError(w, http.StatusConflict, "该 Google 账号已被上游封禁或停用，拒绝下发凭据", "disabled_by_upstream")
		return
	}
	if acct.RequiresReauth {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "google", &acct.Id, remoteIP, false, "account requires reauth")
		writeSyncError(w, http.StatusConflict, "该 Google 账号需要重新授权", "requires_reauth")
		return
	}
	// 注：允许 IsEnabled=false（仅在 AI-Tool 代理侧手动停用、预留给桌面端 AIToolManager 独占使用的账号）正常租约下发。

	refreshed := false
	needRefresh := req.ForceRefresh ||
		acct.AccessToken == nil || strings.TrimSpace(*acct.AccessToken) == "" ||
		acct.TokenExpiresAt == nil || !acct.TokenExpiresAt.Time.After(p.now().Add(googleLeaseRefreshLead))

	if needRefresh && p.d.GooglePlugin != nil && acct.RefreshToken != nil && strings.TrimSpace(*acct.RefreshToken) != "" {
		stale := derefStr(acct.AccessToken)
		if latest, rerr := p.d.GooglePlugin.Refresher().RefreshAccountSnapshot(r.Context(), acct.Id, stale); rerr == nil && latest != nil {
			acct = latest
			refreshed = true
		} else if rerr != nil {
			if req.ForceRefresh || strings.TrimSpace(stale) == "" || (acct.TokenExpiresAt != nil && !acct.TokenExpiresAt.Time.After(p.now())) {
				p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "google", &acct.Id, remoteIP, false, "refresh failed: "+rerr.Error())
				writeSyncError(w, http.StatusBadGateway, "刷新 Google 凭据失败: "+rerr.Error(), "refresh_failed")
				return
			}
		}
	}

	if acct.DisabledByUpstream {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "google", &acct.Id, remoteIP, false, "account disabled by upstream")
		writeSyncError(w, http.StatusConflict, "该 Google 账号已被上游封禁或停用，拒绝下发凭据", "disabled_by_upstream")
		return
	}
	if acct.RequiresReauth {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "google", &acct.Id, remoteIP, false, "account requires reauth")
		writeSyncError(w, http.StatusConflict, "该 Google 账号需要重新授权", "requires_reauth")
		return
	}
	if acct.AccessToken == nil || strings.TrimSpace(*acct.AccessToken) == "" {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "google", &acct.Id, remoteIP, false, "empty access token")
		writeSyncError(w, http.StatusConflict, "该 Google 账号缺少有效的 access_token", "missing_access_token")
		return
	}
	if acct.TokenExpiresAt != nil && !acct.TokenExpiresAt.Time.After(p.now()) {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "google", &acct.Id, remoteIP, false, "access token expired")
		writeSyncError(w, http.StatusConflict, "该 Google 账号的 access_token 已过期且未能刷新", "token_expired")
		return
	}

	// 确保每个 Google 账号绑定一套全局唯一、长期固定的 4 元组设备指纹（一账号一指纹，防止多号关联封号）。
	deviceProfile, generatedNewProfile, dpErr := google.EnsureAccountDeviceProfile(r.Context(), p.d.Writer, p.d.Reader, acct.Id)
	if dpErr != nil {
		p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "google", &acct.Id, remoteIP, false, "ensure device profile failed: "+dpErr.Error())
		writeSyncError(w, http.StatusInternalServerError, "准备账号专属设备指纹失败", domain.ErrInternal)
		return
	}

	// 安全防封号核心：开启桌面独占租约时，在账号锁与写事务内复核并原子停用 AI-Tool 代理池调度（防止并发重新启用导致双 IP/双客户端撞车）。
	proxyEnabled := acct.IsEnabled
	proxyDisabledByLease := false
	if req.ExclusiveDesktop {
		disabled, derr := p.disableGoogleProxyForDesktopExclusivity(r.Context(), acct.Id, acct.LinkedSiteId)
		if derr != nil {
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "google", &acct.Id, remoteIP, false, "disable proxy failed: "+derr.Error())
			writeSyncError(w, http.StatusInternalServerError, "停用代理池独占保护失败", domain.ErrInternal)
			return
		}
		proxyEnabled = false
		proxyDisabledByLease = disabled
	}

	var expStr, lastRefStr *string
	if acct.TokenExpiresAt != nil {
		s := domain.FormatDbTimeJSON(acct.TokenExpiresAt.Time)
		expStr = &s
	}
	if acct.LastRefreshAt != nil {
		s := domain.FormatDbTimeJSON(acct.LastRefreshAt.Time)
		lastRefStr = &s
	}
	p.store.AppendAudit(r.Context(), &c.ID, c.Name, "lease_credential", "google", &acct.Id, remoteIP, true,
		fmt.Sprintf("email=%s refreshed=%v exclusive=%v proxyDisabled=%v fp=%s(new=%v)",
			derefStr(acct.Email), refreshed, req.ExclusiveDesktop, proxyDisabledByLease, deviceProfile.ShortFingerprint(), generatedNewProfile))

	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"id":                   acct.Id,
		"displayName":          acct.DisplayName,
		"email":                acct.Email,
		"accountKind":          acct.AccountKind,
		"projectId":            acct.ProjectId,
		"subscriptionTier":     acct.SubscriptionTier,
		"linkedSiteId":         acct.LinkedSiteId,
		"accessToken":          derefStr(acct.AccessToken),
		"refreshToken":         derefStr(acct.RefreshToken),
		"tokenExpiresAt":       expStr,
		"lastRefreshAt":        lastRefStr,
		"refreshed":            refreshed,
		"deviceProfile":        deviceProfile,
		"proxyEnabled":         proxyEnabled,
		"proxyDisabledByLease": proxyDisabledByLease,
	}, ""))
}

type bindGoogleDeviceProfileRequest struct {
	DeviceProfile google.DeviceProfile `json:"deviceProfile"`
	Force         bool                 `json:"force"`
}

// handleBindGoogleDeviceProfile 将桌面端已有老号的原始设备指纹安全固化到 AI-Tool，避免老号迁入后变更指纹触发风控。
func (p *Plugin) handleBindGoogleDeviceProfile(w http.ResponseWriter, r *http.Request) {
	c := clientFromContext(r.Context())
	remoteIP := crypto.ExtractClientIP(r)
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeSyncError(w, http.StatusBadRequest, "无效的账号 ID", domain.ErrInvalidBody)
		return
	}
	var req bindGoogleDeviceProfileRequest
	if err := json.Unmarshal(bodyFromContext(r.Context()), &req); err != nil {
		writeSyncError(w, http.StatusBadRequest, "请求体 JSON 格式错误", domain.ErrInvalidBody)
		return
	}
	acct, err := p.loadGoogleAccountFull(r.Context(), id)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "读取 Google 账号失败", domain.ErrInternal)
		return
	}
	if acct == nil {
		writeSyncError(w, http.StatusNotFound, "Google 账号不存在", domain.ErrNotFound)
		return
	}
	updated, bound, berr := google.BindAccountDeviceProfile(r.Context(), p.d.Writer, p.d.Reader, acct.Id, req.DeviceProfile, req.Force)
	if berr != nil {
		switch {
		case errors.Is(berr, google.ErrDeviceProfileAlreadyBound):
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "bind_device_profile", "google", &acct.Id, remoteIP, false, "already bound fp="+bound.ShortFingerprint())
			writeSyncError(w, http.StatusConflict, "该账号已绑定固定设备指纹（若确认替换请显式开启强制覆盖）", "profile_already_bound")
		case errors.Is(berr, google.ErrDeviceProfileConflict):
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "bind_device_profile", "google", &acct.Id, remoteIP, false, "fingerprint conflict with another account")
			writeSyncError(w, http.StatusConflict, "该设备指纹已被其他 Google 账号占用，禁止多号共享同一设备指纹", "profile_conflict")
		case errors.Is(berr, google.ErrInvalidDeviceProfile):
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "bind_device_profile", "google", &acct.Id, remoteIP, false, berr.Error())
			writeSyncError(w, http.StatusBadRequest, berr.Error(), domain.ErrInvalidBody)
		case errors.Is(berr, sql.ErrNoRows):
			writeSyncError(w, http.StatusNotFound, "Google 账号不存在", domain.ErrNotFound)
		default:
			p.store.AppendAudit(r.Context(), &c.ID, c.Name, "bind_device_profile", "google", &acct.Id, remoteIP, false, "internal bind error")
			writeSyncError(w, http.StatusInternalServerError, "绑定设备指纹失败", domain.ErrInternal)
		}
		return
	}
	p.store.AppendAudit(r.Context(), &c.ID, c.Name, "bind_device_profile", "google", &acct.Id, remoteIP, true,
		fmt.Sprintf("updated=%v force=%v fp=%s", updated, req.Force, bound.ShortFingerprint()))
	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"updated":                  updated,
		"deviceProfile":            bound,
		"deviceProfileFingerprint": bound.ShortFingerprint(),
	}, "设备指纹已绑定"))
}

// handleIngestGoogleUsageLogs 批量幂等回传本机 Antigravity 直连调用日志，复用 AI-Tool 原有 Google 托管站点统计与看板。
func (p *Plugin) handleIngestGoogleUsageLogs(w http.ResponseWriter, r *http.Request) {
	c := clientFromContext(r.Context())
	remoteIP := crypto.ExtractClientIP(r)

	var req ingestUsageLogsRequest
	if err := json.Unmarshal(bodyFromContext(r.Context()), &req); err != nil {
		writeSyncError(w, http.StatusBadRequest, "请求体 JSON 格式错误", domain.ErrInvalidBody)
		return
	}
	if len(req.Entries) == 0 {
		writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
			"inserted": 0, "duplicates": 0, "skipped": 0,
		}, ""))
		return
	}
	if len(req.Entries) > maxUsageBatchSize {
		writeSyncError(w, http.StatusBadRequest, fmt.Sprintf("单批最多允许 %d 条日志", maxUsageBatchSize), domain.ErrInvalidBody)
		return
	}

	acctToSite, validSites, err := p.loadGoogleSiteLookup(r.Context())
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "加载 Google 站点映射失败", domain.ErrInternal)
		return
	}
	modelResolver, _ := google.BuildModelAliasResolver(r.Context(), p.d.Reader)

	tx, err := p.d.Writer.BeginTx(r.Context(), nil)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "开启入库事务失败", domain.ErrInternal)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	inserted := 0
	duplicates := 0
	skipped := 0
	seenSiteTimes := map[string]time.Time{}

	stmt, err := tx.PrepareContext(r.Context(), `INSERT OR IGNORE INTO ProxyUsageLogs
		(Id, SessionDigest, ParentSessionDigest, RequestId, AccessKeyId, ProtocolType, ForwardingMode,
		 RequestModel, AttemptedModel, TargetSiteId, Status, Source, RetryCount, RateLimitRetries,
		 AttemptIndex, IsFinalResult, FallbackTriggered, ErrorMessage, HttpStatusCode, ErrorCategory,
		 InputTokens, CachedTokens, OutputTokens, TotalTokens, IsStreaming, IsStreamInterrupted,
		 FirstTokenLatencyMs, StreamDurationMs, TotalDurationMs, ReasoningEffort, RequestedAt)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		writeSyncError(w, http.StatusInternalServerError, "准备日志写入语句失败", domain.ErrInternal)
		return
	}
	defer stmt.Close()

	now := p.now()
	for _, e := range req.Entries {
		eventKey := strings.TrimSpace(e.EventKey)
		if eventKey == "" || len(eventKey) > maxUsageEventKeyLen {
			skipped++
			continue
		}
		targetSiteID := ""
		if aid, ok := mvcbind.ParseGuid(e.AccountID); ok {
			targetSiteID = acctToSite[strings.ToLower(aid)]
		}
		if targetSiteID == "" {
			if sid, ok := mvcbind.ParseGuid(e.LinkedSiteID); ok && validSites[strings.ToLower(sid)] {
				targetSiteID = strings.ToLower(sid)
			}
		}
		if targetSiteID == "" {
			skipped++
			continue
		}

		reqAt := now
		if strings.TrimSpace(e.RequestedAt) != "" {
			parsed, perr := mvcbind.ParseDateTimeOffset(e.RequestedAt)
			if perr != nil {
				skipped++
				continue
			}
			if parsed.After(now.Add(maxUsageFutureSkew)) || parsed.Before(now.Add(-maxUsagePastRetention)) {
				skipped++
				continue
			}
			reqAt = parsed
		}

		status := strings.ToLower(strings.TrimSpace(e.Status))
		switch status {
		case "success", "fail", "canceled":
		case "error":
			status = "fail"
		default:
			status = "success"
		}

		inTok := clampInt(e.InputTokens, 0, maxUsageTokenValue)
		cachedTok := clampInt(e.CachedTokens, 0, maxUsageTokenValue)
		outTok := clampInt(e.OutputTokens, 0, maxUsageTokenValue)
		totalTok := inTok + cachedTok + outTok
		if totalTok == 0 && e.TotalTokens > 0 {
			totalTok = clampInt(e.TotalTokens, 0, maxUsageTokenValue)
		}

		model := strings.TrimSpace(e.Model)
		if model == "" {
			model = "antigravity"
		} else if modelResolver != nil {
			if resolved, ok := modelResolver.Resolve(e.AccountID, targetSiteID, model); ok && resolved != "" {
				model = resolved
			}
		}
		if len(model) > 190 {
			model = model[:190]
		}
		errMsg := strings.TrimSpace(e.ErrorMessage)
		if len(errMsg) > 1900 {
			errMsg = errMsg[:1900]
		}
		effort := strings.TrimSpace(e.ReasoningEffort)
		if len(effort) > 48 {
			effort = effort[:48]
		}

		rowID := deterministicUUID("google-local-row:" + targetSiteID + ":" + eventKey)
		reqID := deterministicUUID("google-local-req:" + targetSiteID + ":" + eventKey)
		var sessionDigest any
		if sid := strings.TrimSpace(e.SessionID); sid != "" {
			if len(sid) > maxUsageSessionIDLen {
				sid = sid[:maxUsageSessionIDLen]
			}
			h := sha256.Sum256([]byte(sid))
			sessionDigest = hex.EncodeToString(h[:])
		}
		var httpCode any
		if e.HttpStatusCode != nil && *e.HttpStatusCode >= 100 && *e.HttpStatusCode <= 599 {
			httpCode = *e.HttpStatusCode
		}
		var errCat any
		if status != "success" {
			errCat = "local_antigravity"
		}

		totalDur := clampInt(e.TotalDurationMs, 0, maxUsageDurationMs)
		ttft := clampInt(e.FirstTokenLatencyMs, 0, totalDur)
		if totalDur == 0 {
			ttft = clampInt(e.FirstTokenLatencyMs, 0, maxUsageDurationMs)
		}
		streamDur := 0
		if totalDur > ttft {
			streamDur = totalDur - ttft
		}

		res, ierr := stmt.ExecContext(r.Context(),
			rowID, sessionDigest, nil, reqID, codexLocalAccessKeyID, "Gemini", "local-direct",
			model, model, targetSiteID, status, domain.SourceAntigravity, 0, 0,
			1, 1, 0, errMsg, httpCode, errCat,
			inTok, cachedTok, outTok, totalTok, boolToInt(e.IsStreaming), 0,
			ttft, streamDur, totalDur, effort, domain.FormatDbTime(reqAt),
		)
		if ierr != nil {
			writeSyncError(w, http.StatusInternalServerError, "写入 Google 用量日志失败", domain.ErrInternal)
			return
		}
		affected, _ := res.RowsAffected()
		if affected > 0 {
			inserted++
			if prev, exists := seenSiteTimes[targetSiteID]; !exists || reqAt.After(prev) {
				seenSiteTimes[targetSiteID] = reqAt
			}
		} else {
			duplicates++
		}
	}

	if err := tx.Commit(); err != nil {
		writeSyncError(w, http.StatusInternalServerError, "提交 Google 用量日志事务失败", domain.ErrInternal)
		return
	}
	committed = true

	if p.d.SiteUsageHook != nil {
		// 无论账号是否处于桌面独占禁用态，收到新用量日志后均通知巡检器失效额度缓存；
		// 巡检器内建 ManuallyDisabled 守卫，仅刷新额度与周期统计，绝不会自动重新启用桌面独占号。
		for siteID, at := range seenSiteTimes {
			p.d.SiteUsageHook(siteID, at)
		}
	}
	if inserted > 0 && p.d.AnalyticsInvalidator != nil {
		p.d.AnalyticsInvalidator()
	}

	p.store.AppendAudit(r.Context(), &c.ID, c.Name, "ingest_usage_logs", "google", nil, remoteIP, true,
		fmt.Sprintf("inserted=%d duplicates=%d skipped=%d", inserted, duplicates, skipped))

	writeSyncJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"inserted":   inserted,
		"duplicates": duplicates,
		"skipped":    skipped,
	}, ""))
}

// disableGoogleProxyForDesktopExclusivity 在账号锁内原子停用 AI-Tool 代理池调度，确保本机桌面端独占该账号防双开封号。
func (p *Plugin) disableGoogleProxyForDesktopExclusivity(ctx context.Context, accountID, linkedSiteID string) (bool, error) {
	release, err := google.LockCredentials(ctx, accountID)
	if err != nil {
		return false, err
	}
	defer release()

	tx, err := p.d.Writer.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var enabledInt, manualInt int
	if err := tx.QueryRowContext(ctx, `SELECT IsEnabled, ManuallyDisabled FROM GoogleAccounts WHERE Id=? COLLATE NOCASE`, accountID).Scan(&enabledInt, &manualInt); err != nil {
		return false, err
	}
	wasProxyEnabled := enabledInt != 0
	needTxWrite := false
	if enabledInt != 0 || manualInt == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE GoogleAccounts SET IsEnabled=0, ManuallyDisabled=1 WHERE Id=? COLLATE NOCASE`, accountID); err != nil {
			return false, err
		}
		needTxWrite = true
	}
	if strings.TrimSpace(linkedSiteID) != "" {
		res, err := tx.ExecContext(ctx, `UPDATE Sites SET IsEnabled=0 WHERE Id=? COLLATE NOCASE AND IsEnabled<>0`, linkedSiteID)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			wasProxyEnabled = true
			needTxWrite = true
		}
	}
	// 清除任何挂起的配额恢复复查排程，防止后台巡检自动回启该桌面独占账号
	if res, err := tx.ExecContext(ctx, `DELETE FROM QuotaRecheckSchedules WHERE ProviderKey='google' AND AccountId=? COLLATE NOCASE`, accountID); err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			needTxWrite = true
		}
	}
	if !needTxWrite {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	committed = true
	if p.d.Cache != nil {
		p.d.Cache.Invalidate()
	}
	return wasProxyEnabled, nil
}

// ---- 数据库与辅助方法 ----

// loadModelLibraryDisplayMap 构建模型库 DisplayName/ModelName（忽略大小写）→ 规范 ModelName 映射，
// 用于将客户端上报的展示名自动归一化为模型库规范 slug。
func (p *Plugin) loadModelLibraryDisplayMap(ctx context.Context) map[string]string {
	out := map[string]string{}
	rows, err := p.d.Reader.QueryContext(ctx, `SELECT ModelName, DisplayName FROM ModelLibraryItems`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var modelName, displayName sql.NullString
		if rows.Scan(&modelName, &displayName) != nil {
			continue
		}
		slug := strings.TrimSpace(modelName.String)
		if slug == "" {
			continue
		}
		out[strings.ToLower(slug)] = slug
		if dn := strings.ToLower(strings.TrimSpace(displayName.String)); dn != "" {
			if _, exists := out[dn]; !exists {
				out[dn] = slug
			}
		}
	}
	return out
}

func (p *Plugin) loadCodexAccountFull(ctx context.Context, id string) (*domain.CodexAccount, error) {
	acct := &domain.CodexAccount{}
	var email, accountID, plan, access, refresh, idToken, expiresAt, lastRefresh sql.NullString
	var enabledInt, reauthInt int
	err := p.d.Reader.QueryRowContext(ctx, `SELECT Id, DisplayName, Email, AccountId, PlanType,
		AccessToken, RefreshToken, IdToken, TokenExpiresAt, LastRefreshAt, LinkedSiteId, IsEnabled, RequiresReauth
		FROM CodexAccounts WHERE Id=? COLLATE NOCASE`, id).
		Scan(&acct.Id, &acct.DisplayName, &email, &accountID, &plan,
			&access, &refresh, &idToken, &expiresAt, &lastRefresh, &acct.LinkedSiteId, &enabledInt, &reauthInt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	acct.Email = nullStr(email)
	acct.AccountId = nullStr(accountID)
	acct.PlanType = nullStr(plan)
	acct.AccessToken = nullStr(access)
	acct.RefreshToken = nullStr(refresh)
	acct.IdToken = nullStr(idToken)
	if t := parseStoredTime(expiresAt); t != nil {
		dt := domain.NewDbTime(*t)
		acct.TokenExpiresAt = &dt
	}
	if t := parseStoredTime(lastRefresh); t != nil {
		dt := domain.NewDbTime(*t)
		acct.LastRefreshAt = &dt
	}
	acct.IsEnabled = enabledInt != 0
	acct.RequiresReauth = reauthInt != 0
	return acct, nil
}

func (p *Plugin) loadGoogleAccountFull(ctx context.Context, id string) (*domain.GoogleAccount, error) {
	acct := &domain.GoogleAccount{}
	var email, projID, tier, access, refresh, expiresAt, lastRefresh sql.NullString
	var enabledInt, reauthInt, upstreamInt int
	err := p.d.Reader.QueryRowContext(ctx, `SELECT Id, DisplayName, Email, AccountKind, ProjectId, SubscriptionTier,
		AccessToken, RefreshToken, TokenExpiresAt, LastRefreshAt, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByUpstream
		FROM GoogleAccounts WHERE Id=? COLLATE NOCASE`, id).
		Scan(&acct.Id, &acct.DisplayName, &email, &acct.AccountKind, &projID, &tier,
			&access, &refresh, &expiresAt, &lastRefresh, &acct.LinkedSiteId, &enabledInt, &reauthInt, &upstreamInt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	acct.Email = nullStr(email)
	acct.ProjectId = nullStr(projID)
	acct.SubscriptionTier = nullStr(tier)
	acct.AccessToken = nullStr(access)
	acct.RefreshToken = nullStr(refresh)
	if t := parseStoredTime(expiresAt); t != nil {
		dt := domain.NewDbTime(*t)
		acct.TokenExpiresAt = &dt
	}
	if t := parseStoredTime(lastRefresh); t != nil {
		dt := domain.NewDbTime(*t)
		acct.LastRefreshAt = &dt
	}
	acct.IsEnabled = enabledInt != 0
	acct.RequiresReauth = reauthInt != 0
	acct.DisabledByUpstream = upstreamInt != 0
	return acct, nil
}

func (p *Plugin) loadCodexSiteLookup(ctx context.Context) (acctToSite map[string]string, validSites map[string]bool, err error) {
	return p.loadAccountSiteLookup(ctx, `SELECT Id, LinkedSiteId FROM CodexAccounts`)
}

func (p *Plugin) loadGoogleSiteLookup(ctx context.Context) (acctToSite map[string]string, validSites map[string]bool, err error) {
	return p.loadAccountSiteLookup(ctx, `SELECT Id, LinkedSiteId FROM GoogleAccounts`)
}

func (p *Plugin) loadAccountSiteLookup(ctx context.Context, query string) (acctToSite map[string]string, validSites map[string]bool, err error) {
	acctToSite = map[string]string{}
	validSites = map[string]bool{}
	rows, err := p.d.Reader.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, sid string
		if err := rows.Scan(&id, &sid); err != nil {
			return nil, nil, err
		}
		if nid, ok := mvcbind.ParseGuid(id); ok {
			if nsid, sok := mvcbind.ParseGuid(sid); sok {
				acctToSite[strings.ToLower(nid)] = strings.ToLower(nsid)
				validSites[strings.ToLower(nsid)] = true
			}
		}
	}
	return acctToSite, validSites, rows.Err()
}

var syncNamespaceUUID = uuid.MustParse("9f37f5e1-3b1d-4d62-a2c3-5f45f9b4c101")

func deterministicUUID(seed string) string {
	return uuid.NewSHA1(syncNamespaceUUID, []byte(seed)).String()
}

func readAdminJSON(w http.ResponseWriter, r *http.Request, dest any) bool {
	defer func() { _ = r.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || json.Unmarshal(raw, dest) != nil {
		writeSyncError(w, http.StatusBadRequest, "请求体格式错误", domain.ErrInvalidBody)
		return false
	}
	return true
}

func parseOptionalTime(w http.ResponseWriter, raw *string) (*time.Time, bool) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, true
	}
	t, err := mvcbind.ParseDateTimeOffset(strings.TrimSpace(*raw))
	if err != nil {
		writeSyncError(w, http.StatusBadRequest, "过期时间格式无效", domain.ErrInvalidBody)
		return nil, false
	}
	return &t, true
}

func extractJWTExp(jwt string) *time.Time {
	parts := strings.Split(strings.TrimSpace(jwt), ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := decodeBase64URL(parts[1])
	if err != nil {
		return nil
	}
	var payload struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.Exp <= 0 {
		return nil
	}
	t := time.Unix(payload.Exp, 0).UTC()
	return &t
}

// extractCodexJWTAccountID 从 Codex JWT access_token 中提取 chatgpt_account_id（非 JWT 或无该声明时返回空串）。
func extractCodexJWTAccountID(jwt string) string {
	parts := strings.Split(strings.TrimSpace(jwt), ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := decodeBase64URL(parts[1])
	if err != nil {
		return ""
	}
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil || payload == nil {
		return ""
	}
	if authObj, ok := payload["https://api.openai.com/auth"].(map[string]any); ok {
		if id, ok := authObj["chatgpt_account_id"].(string); ok {
			return strings.TrimSpace(id)
		}
	}
	if id, ok := payload["chatgpt_account_id"].(string); ok {
		return strings.TrimSpace(id)
	}
	return ""
}

func secureEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func decodeBase64URL(seg string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(seg, "="))
}

func nullStr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func formatNullTime(v sql.NullString) *string {
	if t := parseStoredTime(v); t != nil {
		s := domain.FormatDbTimeJSON(*t)
		return &s
	}
	return nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
