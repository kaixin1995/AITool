package codex

// Codex OAuth 账号管理 API（对齐 .NET CodexApiController）。
//
// 规范路由前缀 /api/admin/oauth；/api/admin/codex 仅作为旧客户端兼容别名（宿主把 Mount 挂到两个前缀）。
// 受 OAuth 账号功能总开关保护：关闭时全部 404 {"message":"OAuth 账号功能未启用"}。响应为**裸对象**
// （非 ApiResponse 包装）：失败形态为 BadRequest(new { message }) / NotFound(new { message })，
// 策略类错误带 code；模型绑定失败是 [ApiController] 自动 400 / 415（internal/mvcbind）；
// 空 NotFound() 是 ProblemDetails 404；未处理异常 500 {"message":"服务器内部异常"}。
//
// 执行顺序对齐 MVC 管线：模型绑定（含自动 400）先于动作过滤器（功能开关），再进入动作。

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	// AdminRoutePrefix 规范路由前缀。
	AdminRoutePrefix = "/api/admin/oauth"
	// AdminLegacyRoutePrefix 旧客户端兼容别名。
	AdminLegacyRoutePrefix = "/api/admin/codex"

	oauthSessionTTL     = 10 * time.Minute
	oauthBoundTimeout   = 20 * time.Second // BoundClients.CodexOAuth 把共享 HttpClient 的超时改为 20s
	modelsBoundTimeout  = 30 * time.Second
	persistTimeout      = 30 * time.Second
	importRequestLimit  = 10 * 1024 * 1024
	quotaUsageMaxSpread = 366 * 24 * time.Hour

	// guidRoute {id:guid} 路由约束（Guid.TryParse 的 D / N 格式）；不匹配的请求不属于本路由，交给宿主兜底。
	guidRoute = `{id:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[0-9a-fA-F]{32}}`

	clrGuid         = "System.Guid"
	clrNullableGuid = "System.Nullable`1[System.Guid]"
)

// InspectionHandler 账号额度巡检 HTTP 处理器接口（Phase 7 巡检插件注入）。
type InspectionHandler interface {
	Run(w http.ResponseWriter, r *http.Request)
	Status(w http.ResponseWriter, r *http.Request)
	LastRun(w http.ResponseWriter, r *http.Request)
	Logs(w http.ResponseWriter, r *http.Request)
}

// AdminDeps 管理端点依赖。
type AdminDeps struct {
	Writer *sql.DB
	Reader *sql.DB
	// OAuth 共享 token 客户端（未配置网络绑定或非绑定路径时使用；nil = 默认客户端）。
	OAuth *OAuthClient
	// ModelFetcher / Versions 共享模型拉取器（nil = 按默认构造）。
	ModelFetcher *ModelFetcher
	Versions     VersionResolver
	// EnsureClientFresh 拉取上游模型前按需保鲜 CodexCli 客户端版本模板（可空；失败静默不阻塞）。
	EnsureClientFresh func(ctx context.Context)
	Provisioner  *Provisioner
	Quota        *QuotaService
	Cooldown     *CooldownService
	ResetCredits *ResetCreditsService
	// ModelRecovery 模型拉取的 401 恢复链（对齐 ModelCredentialRecovery.FetchAsync）。
	ModelRecovery *oauthcore.ModelRefetch
	// WeeklyAnchor 周额度自动固定服务（可空）。
	WeeklyAnchor *WeeklyAnchorService
	// Pricing 额度周期成本估算（nil = 不估算；*pricing.Service 同时满足 PeriodPricing）。
	Pricing *pricing.Service
	// Cache 配置变更后的缓存失效钩子（可空）。
	Cache oauthcore.CacheInvalidator
	// Network 账号/操作绑定的出口网络客户端工厂（nil = 不绑定，走共享客户端）。
	Network netpolicy.BoundClientFactory
	// Operations 登录/导入的操作级网络上下文构造方（nil = 网络策略服务不可用）。
	Operations netpolicy.OperationPreparer
	// FeatureEnabled OAuth 账号功能总开关（false → 全部 404）。
	FeatureEnabled func(ctx context.Context) (bool, error)
	// InspectionEnabled 账号额度巡检开关（Phase 7 巡检插件接入后生效）。
	InspectionEnabled func(ctx context.Context) (bool, error)
	// Inspection 巡检端点处理器（nil → 501）。
	Inspection InspectionHandler
	Now        func() time.Time
	Logger     *slog.Logger
}

// AdminAPI Codex OAuth 账号管理端点。
type AdminAPI struct {
	d        AdminDeps
	mu       sync.Mutex
	sessions map[string]oauthSession
}

// NewAdminAPI 创建管理端点。
func NewAdminAPI(d AdminDeps) *AdminAPI {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return &AdminAPI{d: d, sessions: map[string]oauthSession{}}
}

// oauthSession 登录会话暂存（state → verifier，TTL 10min）。
type oauthSession struct {
	state                string
	verifier             string
	expiresAt            time.Time
	network              netpolicy.NetworkOperationContext
	updateNetworkPolicy  bool
	reauthorizeAccountID *string
}

// Mount 把端点挂到子路由（宿主对 /api/admin/oauth 与 /api/admin/codex 各挂一次）。
func (a *AdminAPI) Mount(r chi.Router) {
	r.Post("/start-oauth", a.startOAuth)
	r.Post("/complete-oauth", a.completeOAuth)
	r.Post("/import-credential", a.importCredential)
	r.Get("/accounts", a.listAccounts)
	r.Post("/accounts/{id}/refresh-quota", a.refreshQuota)
	r.Post("/accounts/{id}/anchor-weekly", a.anchorWeekly)
	r.Post("/accounts/{id}/reset-quota", a.resetQuota)
	r.Post("/accounts/{id}/toggle", a.toggle)
	r.Delete("/accounts/{id}", a.deleteAccount)
	r.Put("/accounts/{id}", a.updateAccount)
	r.Post("/accounts/{id}/refresh-token", a.refreshToken)
	r.Get("/accounts/{id}/fetch-models", a.fetchModels)
	r.Post("/accounts/{id}/import-selected-models", a.importSelectedModels)
	r.Post("/accounts/batch-apply-models", a.batchApplyModels)
	r.Get("/accounts/{id}/reset-credits", a.resetCredits)
	r.Post("/accounts/{id}/consume-reset-credit", a.consumeResetCredit)
	r.Post("/accounts/export-credentials", a.exportCredentials)
	r.Get("/accounts/"+guidRoute+"/quota-periods", a.quotaPeriods)
	r.Get("/accounts/"+guidRoute+"/quota-usage", a.quotaUsage)
	// 巡检（Phase 7 统一巡检调度插件）
	r.Route("/inspection", func(sr chi.Router) {
		sr.Post("/run", a.dispatchInspection(func(h InspectionHandler, w http.ResponseWriter, r *http.Request) { h.Run(w, r) }))
		sr.Get("/status", a.dispatchInspection(func(h InspectionHandler, w http.ResponseWriter, r *http.Request) { h.Status(w, r) }))
		sr.Get("/last-run", a.dispatchInspection(func(h InspectionHandler, w http.ResponseWriter, r *http.Request) { h.LastRun(w, r) }))
		sr.Get("/logs", a.dispatchInspection(func(h InspectionHandler, w http.ResponseWriter, r *http.Request) { h.Logs(w, r) }))
	})
}

// ---- 守卫（动作过滤器：在模型绑定之后执行） ----

func (a *AdminAPI) featureOn(w http.ResponseWriter, r *http.Request) bool {
	if a.d.FeatureEnabled == nil {
		return true
	}
	enabled, err := a.d.FeatureEnabled(r.Context())
	if err != nil {
		a.internalError(w, err)
		return false
	}
	if !enabled {
		notFoundMessage(w, "OAuth 账号功能未启用")
		return false
	}
	return true
}

// dispatchInspection 巡检端点：AccountInspectionToggleAttribute（OAuth 功能或巡检开关关闭 → 404）。
func (a *AdminAPI) dispatchInspection(fn func(InspectionHandler, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.featureOn(w, r) {
			return
		}
		if a.d.InspectionEnabled != nil {
			enabled, err := a.d.InspectionEnabled(r.Context())
			if err != nil {
				a.internalError(w, err)
				return
			}
			if !enabled {
				notFoundMessage(w, "账号额度巡检未启用")
				return
			}
		}
		if a.d.Inspection == nil {
			mvcbind.WriteJSON(w, http.StatusNotImplemented, mvcbind.JSONContentType, bareMessage{"账号额度巡检尚未实现（Phase 7）"})
			return
		}
		fn(a.d.Inspection, w, r)
	}
}

// ---- 响应辅助 ----

// bareMessage .NET 的 BadRequest(new { message = ... }) / NotFound(new { message = ... })。
type bareMessage struct {
	Message string `json:"message"`
}

// bareCodeMessage 带 code 的失败（NetworkPolicyException）。
type bareCodeMessage struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeBare(w http.ResponseWriter, status int, v any) {
	mvcbind.WriteJSON(w, status, mvcbind.JSONContentType, v)
}

func badRequestMessage(w http.ResponseWriter, message string) {
	writeBare(w, http.StatusBadRequest, bareMessage{message})
}

func notFoundMessage(w http.ResponseWriter, message string) {
	writeBare(w, http.StatusNotFound, bareMessage{message})
}

func (a *AdminAPI) internalError(w http.ResponseWriter, err error) {
	a.logError("未处理异常", "scope", "codex-admin", "error", err)
	mvcbind.WriteInternalError(w)
}

// policyBadRequest NetworkPolicyException → 400 { code, message }。
func policyBadRequest(w http.ResponseWriter, err error) bool {
	var pe *netpolicy.PolicyError
	if errors.As(err, &pe) {
		writeBare(w, http.StatusBadRequest, bareCodeMessage{Code: pe.Code, Message: pe.Message})
		return true
	}
	return false
}

func (a *AdminAPI) now() time.Time { return a.d.Now() }

// invalidate 配置变更后的缓存失效（对齐 _metadataCache.Invalidate*）。
func (a *AdminAPI) invalidate(routeTargets, codexAccounts bool) {
	if a.d.Cache == nil {
		return
	}
	if routeTargets {
		a.d.Cache.InvalidateRouteTargets()
	}
	if codexAccounts {
		a.d.Cache.InvalidateCodexAccounts()
	}
}

func (a *AdminAPI) logError(msg string, args ...any) {
	if a.d.Logger != nil {
		a.d.Logger.Error(msg, args...)
	}
}

func (a *AdminAPI) logWarn(msg string, args ...any) {
	if a.d.Logger != nil {
		a.d.Logger.Warn(msg, args...)
	}
}

// ---- 模型绑定 ----

var errBodyRead = errors.New("读取请求体失败")

// bindID 路由参数 Guid id：Guid.TryParse（N / D / B / P 格式，统一为 D 格式小写）。
func bindID(e *mvcbind.Errors, r *http.Request) string {
	raw := chi.URLParam(r, "id")
	id, ok := mvcbind.ParseGuid(raw)
	if !ok {
		e.AddInvalidValue("id", raw)
	}
	return id
}

// idParam 绑定路由参数 Guid id 并检查功能开关；返回 false 时已写出响应。
func (a *AdminAPI) idParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	e := mvcbind.NewErrors()
	id := bindID(e, r)
	if e.Invalid() {
		mvcbind.WriteValidation(w, e)
		return "", false
	}
	return id, a.featureOn(w, r)
}

// bindResult 合并请求体与参数的绑定错误；有失败时写出响应（415 优先于 400）并返回 true。
func (a *AdminAPI) bindResult(w http.ResponseWriter, res mvcbind.BodyResult, e *mvcbind.Errors) bool {
	if res.Internal {
		a.internalError(w, errBodyRead)
		return true
	}
	e.AddAll(res.Errs)
	if res.UnsupportedMedia {
		mvcbind.WriteUnsupportedMediaType(w)
		return true
	}
	if e.Invalid() {
		mvcbind.WriteValidation(w, e)
		return true
	}
	return false
}

// queryParam 查询参数原值（键忽略大小写）。
func queryParam(r *http.Request, name string) (string, bool) {
	for key, values := range r.URL.Query() {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0], true
		}
	}
	return "", false
}

// bindInt32Query int? 参数：缺失 / 空白 → nil；解析失败 → "The value 'x' is not valid."。
func bindInt32Query(e *mvcbind.Errors, r *http.Request, name string) *int {
	raw, ok := queryParam(r, name)
	if !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	n, valid := mvcbind.ParseInt32(raw)
	if !valid {
		e.AddInvalidValue(name, raw)
		return nil
	}
	return &n
}

// bindGuidQuery Guid? 参数（返回 D 格式小写）。
func bindGuidQuery(e *mvcbind.Errors, r *http.Request, name string) *string {
	raw, ok := queryParam(r, name)
	if !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	id, valid := mvcbind.ParseGuid(raw)
	if !valid {
		e.AddInvalidValue(name, raw)
		return nil
	}
	return &id
}

// bindTimeQuery 非空 DateTimeOffset 参数：缺失 → 零值（动作自行校验）；空白或解析失败 → "The value 'x' is not valid."。
func bindTimeQuery(e *mvcbind.Errors, r *http.Request, name string) time.Time {
	raw, ok := queryParam(r, name)
	if !ok {
		return time.Time{}
	}
	t, err := mvcbind.ParseDateTimeOffset(raw)
	if err != nil {
		e.AddInvalidValue(name, raw)
		return time.Time{}
	}
	return t
}

// ---- 出口网络绑定的客户端 ----

func (a *AdminAPI) sharedOAuth() *OAuthClient {
	if a.d.OAuth != nil {
		return a.d.OAuth
	}
	return NewOAuthClient(nil)
}

// oauthForOperation 登录等未落库操作的操作级绑定客户端（CreateForOperation）。
func (a *AdminAPI) oauthForOperation(op netpolicy.NetworkOperationContext, purpose string) *OAuthClient {
	if a.d.Network != nil {
		return NewOAuthClient(&http.Client{Transport: a.d.Network.NewOperationRoundTripper(op, purpose), Timeout: oauthBoundTimeout})
	}
	return a.sharedOAuth()
}

// oauthForAccount 账号绑定的客户端（CreateForAccount）：每次发送按账号最新策略解析。
func (a *AdminAPI) oauthForAccount(accountID, purpose string) *OAuthClient {
	if a.d.Network != nil {
		rt := a.d.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: "codex", AccountID: accountID}, purpose)
		return NewOAuthClient(&http.Client{Transport: rt, Timeout: oauthBoundTimeout})
	}
	return a.sharedOAuth()
}

func (a *AdminAPI) modelFetcherForAccount(accountID, purpose string) *ModelFetcher {
	if a.d.Network != nil {
		rt := a.d.Network.NewRoundTripper(netpolicy.AccountIdentity{ProviderKey: "codex", AccountID: accountID}, purpose)
		return NewModelFetcher(&http.Client{Transport: rt, Timeout: modelsBoundTimeout}, a.d.Versions)
	}
	if a.d.ModelFetcher != nil {
		return a.d.ModelFetcher
	}
	return NewModelFetcher(nil, a.d.Versions)
}

// ---- DTO ----

// dtoTime System.Text.Json 的 DateTimeOffset? 形态（nil → null）。
type dtoTime struct{ t *time.Time }

func dtoTimeDb(t domain.DbTime) dtoTime { v := t.Time; return dtoTime{&v} }
func dtoTimePtr(p *time.Time) dtoTime   { return dtoTime{p} }
func dtoTimePtrDb(p *domain.DbTime) dtoTime {
	if p == nil {
		return dtoTime{}
	}
	v := p.Time
	return dtoTime{&v}
}
func (d dtoTime) MarshalJSON() ([]byte, error) {
	if d.t == nil {
		return []byte("null"), nil
	}
	return []byte(strconv.Quote(domain.FormatDbTimeJSON(*d.t))), nil
}

type quotaWindowDTO struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	UsedPercent        *float64 `json:"usedPercent"`
	ResetLabel         string   `json:"resetLabel"`
	ResetAtUTC         dtoTime  `json:"resetAtUtc"`
	LimitWindowSeconds *float64 `json:"limitWindowSeconds"`
}

type accountSummary struct {
	ID                         string           `json:"id"`
	DisplayName                string           `json:"displayName"`
	Email                      *string          `json:"email"`
	AccountID                  *string          `json:"accountId"`
	PlanType                   *string          `json:"planType"`
	IsEnabled                  bool             `json:"isEnabled"`
	RequiresReauth             bool             `json:"requiresReauth"`
	IsQuotaCooling             bool             `json:"isQuotaCooling"`
	QuotaCoolingUntil          dtoTime          `json:"quotaCoolingUntil"`
	AutoDisableThreshold       *float64         `json:"autoDisableThreshold"`
	Windows                    []quotaWindowDTO `json:"windows"`
	FiveHourUsedPercent        *float64         `json:"fiveHourUsedPercent"`
	WeeklyUsedPercent          *float64         `json:"weeklyUsedPercent"`
	ResetCreditsAvailableCount *int             `json:"resetCreditsAvailableCount"`
	LastQuotaCheckedAt         dtoTime          `json:"lastQuotaCheckedAt"`
	TokenExpiresAt             dtoTime          `json:"tokenExpiresAt"`
	CreatedAt                  dtoTime          `json:"createdAt"`
	WeeklyAnchorMode           int              `json:"weeklyAnchorMode"`
	AnchoredWeeklyResetAt      dtoTime          `json:"anchoredWeeklyResetAt"`
	LastWeeklyAnchorAt         dtoTime          `json:"lastWeeklyAnchorAt"`
	LastWeeklyAnchorError      *string          `json:"lastWeeklyAnchorError"`
	Message                    *string          `json:"message"`
}

func windowDTOs(windows []QuotaWindow) []quotaWindowDTO {
	out := make([]quotaWindowDTO, 0, len(windows))
	for _, w := range windows {
		out = append(out, quotaWindowDTO{ID: w.ID, Label: w.Label, UsedPercent: w.UsedPercent, ResetLabel: w.ResetLabel,
			ResetAtUTC: dtoTimePtr(w.ResetAtUTC), LimitWindowSeconds: w.LimitWindowSeconds})
	}
	return out
}

// summary 对齐 ToSummary：从最近一次额度查询的原始响应解析窗口（供前端画进度条，无需每次单独刷新）。
// 解析在同一个 try 里：任一步异常整体吞掉（.NET catch { }），此前已赋值的窗口保留。
func (a *AdminAPI) summary(acct *domain.CodexAccount, message *string) accountSummary {
	s := accountSummary{
		ID: acct.Id, DisplayName: acct.DisplayName, Email: acct.Email, AccountID: acct.AccountId, PlanType: acct.PlanType,
		IsEnabled: acct.IsEnabled, RequiresReauth: acct.RequiresReauth, IsQuotaCooling: acct.IsQuotaCooling,
		QuotaCoolingUntil: dtoTimePtrDb(acct.QuotaCoolingUntil), AutoDisableThreshold: acct.AutoDisableThreshold,
		LastQuotaCheckedAt: dtoTimePtrDb(acct.LastQuotaCheckedAt), TokenExpiresAt: dtoTimePtrDb(acct.TokenExpiresAt),
		CreatedAt: dtoTimeDb(acct.CreatedAt),
		WeeklyAnchorMode: acct.WeeklyAnchorMode, AnchoredWeeklyResetAt: dtoTimePtrDb(acct.AnchoredWeeklyResetAt),
		LastWeeklyAnchorAt: dtoTimePtrDb(acct.LastWeeklyAnchorAt), LastWeeklyAnchorError: acct.LastWeeklyAnchorError,
		Message: message,
	}
	if acct.LastQuotaRawJson == nil || *acct.LastQuotaRawJson == "" {
		return s
	}
	raw := *acct.LastQuotaRawJson
	func() {
		defer func() { _ = recover() }()
		var observedAt *time.Time
		if acct.LastQuotaCheckedAt != nil {
			observedAt = &acct.LastQuotaCheckedAt.Time
		}
		parsed := ParseUsage(raw, observedAt)
		if observedAt == nil {
			for i := range parsed.Windows {
				parsed.Windows[i].ResetAtUTC = nil
				parsed.Windows[i].ResetLabel = "-"
			}
		}
		s.Windows = windowDTOs(parsed.Windows)
		for _, w := range parsed.Windows {
			if w.ID == "five-hour" && s.FiveHourUsedPercent == nil {
				s.FiveHourUsedPercent = w.UsedPercent
			}
			if w.ID == "weekly" && s.WeeklyUsedPercent == nil {
				s.WeeklyUsedPercent = w.UsedPercent
			}
		}
		// rate_limit_reset_credits.available_count：Number → GetInt32()（非整数 / 越界抛异常被吞）；String → int.TryParse。
		var root map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &root) != nil || root == nil {
			return
		}
		credits, ok := root["rate_limit_reset_credits"]
		if !ok {
			credits, ok = root["rateLimitResetCredits"]
		}
		if !ok {
			return
		}
		var creditsObj map[string]json.RawMessage
		if json.Unmarshal(credits, &creditsObj) != nil || creditsObj == nil {
			return
		}
		count, ok := creditsObj["available_count"]
		if !ok {
			count, ok = creditsObj["availableCount"]
		}
		if !ok {
			return
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(string(count)), 10, 32); err == nil && isJSONInteger(count) {
			v := int(n)
			s.ResetCreditsAvailableCount = &v
			return
		}
		var text string
		if json.Unmarshal(count, &text) == nil {
			if n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 32); err == nil {
				v := int(n)
				s.ResetCreditsAvailableCount = &v
			}
		}
	}()
	return s
}

func isJSONInteger(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return false
	}
	for i, c := range s {
		if i == 0 && c == '-' {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// ---- 账号加载 ----

func (a *AdminAPI) account(r *http.Request, id string) (*domain.CodexAccount, error) {
	return loadAccountById(r.Context(), a.d.Reader, id)
}

// reload 重新读取账号（供给器返回的是内存对象；响应以库内最新为准，读不到则用内存对象）。
func (a *AdminAPI) reload(r *http.Request, acct *domain.CodexAccount) *domain.CodexAccount {
	latest, err := loadAccountById(r.Context(), a.d.Reader, acct.Id)
	if err != nil || latest == nil {
		return acct
	}
	return latest
}

// ---- start-oauth ----

type startOAuthRequest struct {
	NetworkSelection     *netpolicy.AccountNetworkSelection `json:"networkSelection"`
	DisplayName          *string                            `json:"displayName"`
	ReauthorizeAccountID *string                            `json:"reauthorizeAccountId"`
}

var startOAuthSpec = mvcbind.BodySpec{
	Param:      "req",
	Type:       "AITool.Web.Controllers.Admin.StartOAuthRequest",
	AllowEmpty: true,
	GuidPaths:  []mvcbind.GuidPath{{Path: "$.reauthorizeAccountId", ClrType: clrNullableGuid}},
	TypeNames:  map[string]string{"$.networkSelection.mode": "AITool.Domain.Operations.NetworkMode"},
}

// startOAuth 启动 OAuth 登录，返回授权 URL 与 state。
func (a *AdminAPI) startOAuth(w http.ResponseWriter, r *http.Request) {
	var req startOAuthRequest
	if !mvcbind.ReadBody(w, r, &req, startOAuthSpec) {
		return
	}
	if !a.featureOn(w, r) {
		return
	}
	authorizeURL, state, err := a.StartLogin(r.Context(), req.NetworkSelection, req.ReauthorizeAccountID)
	if err != nil {
		switch {
		case errors.Is(err, ErrReauthorizeTargetMissing):
			notFoundMessage(w, "原账号不存在，请刷新列表。")
		case errors.Is(err, ErrReauthorizeNetworkSelection):
			badRequestMessage(w, "重新登录沿用原账号网络策略，请先在账号设置中修改。")
		case policyBadRequest(w, err):
		default:
			a.internalError(w, err)
		}
		return
	}
	writeBare(w, http.StatusOK, struct {
		URL   string `json:"url"`
		State string `json:"state"`
	}{authorizeURL, state})
}

// 登录流程的哨兵错误（管理端点映射文案；插件统一接口原样返回）。
var (
	// ErrReauthorizeTargetMissing 重新登录的目标账号不存在（或为 Guid.Empty）。
	ErrReauthorizeTargetMissing = errors.New("codex: reauthorize target missing")
	// ErrReauthorizeNetworkSelection 重新登录不得携带网络选择（沿用原账号策略）。
	ErrReauthorizeNetworkSelection = errors.New("codex: reauthorize network selection not allowed")
	// ErrLoginStateInvalid 回调的 state 不存在（从未签发或已使用）。
	ErrLoginStateInvalid = errors.New("codex: login state invalid")
	// ErrLoginStateExpired 回调的 state 已过 10 分钟有效期。
	ErrLoginStateExpired = errors.New("codex: login state expired")
)

// exchangeError 授权码交换失败（保留上游原因）。
type exchangeError struct{ err error }

func (e exchangeError) Error() string { return "codex: oauth exchange failed: " + e.err.Error() }
func (e exchangeError) Unwrap() error { return e.err }

// StartLogin 发起登录（对齐 StartOAuth 的动作体；也是插件统一接口 Login 的 Codex 实现）：
// 校验重新登录目标与网络选择，建立 state 会话（10 分钟）并返回授权 URL。
func (a *AdminAPI) StartLogin(ctx context.Context, networkSelection *netpolicy.AccountNetworkSelection,
	reauthorizeAccountID *string) (authorizeURL, state string, err error) {
	a.cleanupExpiredSessions()
	var operation netpolicy.NetworkOperationContext
	if reauthorizeAccountID != nil {
		id, _ := mvcbind.ParseGuid(*reauthorizeAccountID)
		if id == emptyGUID {
			return "", "", ErrReauthorizeTargetMissing
		}
		acct, err := loadAccountById(ctx, a.d.Reader, id)
		if err != nil {
			return "", "", err
		}
		if acct == nil {
			return "", "", ErrReauthorizeTargetMissing
		}
		if networkSelection != nil {
			return "", "", ErrReauthorizeNetworkSelection
		}
		operation = netpolicy.NetworkOperationContext{
			Account:      &netpolicy.AccountIdentity{ProviderKey: "codex", AccountID: id},
			IsolationKey: netpolicy.NewGuidN(),
			Selection:    netpolicy.AccountNetworkSelection{Mode: netpolicy.ModeLegacy},
		}
	} else {
		op, err := netpolicy.PrepareOperation(ctx, a.d.Operations, networkSelection)
		if err != nil {
			return "", "", err
		}
		operation = op
	}
	oauth := a.oauthForOperation(operation, "login-start")
	state, verifier, err := oauth.CreateOAuthSession()
	if err != nil {
		return "", "", err
	}
	authorizeURL, err = oauth.BuildAuthorizeURL(state, verifier)
	if err != nil {
		return "", "", err
	}
	a.mu.Lock()
	a.sessions[state] = oauthSession{state: state, verifier: verifier, expiresAt: a.now().Add(oauthSessionTTL),
		network: operation, updateNetworkPolicy: networkSelection != nil, reauthorizeAccountID: reauthorizeAccountID}
	a.mu.Unlock()
	return authorizeURL, state, nil
}

func (a *AdminAPI) cleanupExpiredSessions() {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, v := range a.sessions {
		if v.expiresAt.Before(now) {
			delete(a.sessions, k)
		}
	}
}

// ---- complete-oauth ----

type completeOAuthRequest struct {
	CallbackURL *string `json:"callbackUrl"`
	DisplayName *string `json:"displayName"`
}

var completeOAuthSpec = mvcbind.BodySpec{
	Param: "req",
	Type:  "AITool.Web.Controllers.Admin.CompleteOAuthRequest",
}

// completeOAuth 完成 OAuth 登录：用户粘贴回调 URL，校验 state 后交换 token 并建账号。
func (a *AdminAPI) completeOAuth(w http.ResponseWriter, r *http.Request) {
	var req completeOAuthRequest
	if !mvcbind.ReadBody(w, r, &req, completeOAuthSpec) {
		return
	}
	if !a.featureOn(w, r) {
		return
	}
	if req.CallbackURL == nil || strings.TrimSpace(*req.CallbackURL) == "" {
		badRequestMessage(w, "回调 URL 不能为空")
		return
	}
	// new Uri(callbackUrl) 接受相对 URI；仅格式非法才算解析失败。
	u, err := url.Parse(*req.CallbackURL)
	if err != nil {
		badRequestMessage(w, "回调 URL 格式无法解析")
		return
	}
	query, _ := url.ParseQuery(u.RawQuery)
	code, state := query.Get("code"), query.Get("state")
	if code == "" || state == "" {
		badRequestMessage(w, "回调 URL 缺少 code 或 state")
		return
	}
	summary, reauth, err := a.CompleteLogin(r.Context(), state, code, req.DisplayName)
	if err != nil {
		var exchangeErr exchangeError
		switch {
		case errors.Is(err, ErrLoginStateInvalid):
			badRequestMessage(w, "state 无效或已过期（10 分钟），请重新开始登录")
		case errors.Is(err, ErrLoginStateExpired):
			badRequestMessage(w, "state 已过期，请重新开始登录")
		case errors.As(err, &exchangeErr):
			badRequestMessage(w, "授权码交换失败："+exchangeErr.err.Error())
		case isWorkspaceRequired(err):
			writeBare(w, http.StatusBadRequest, bareCodeMessage{Code: "codex_workspace_required", Message: err.Error()})
		case policyBadRequest(w, err):
		case reauth && errors.Is(err, ErrAccountNotFound):
			// 重新登录被拒（InvalidOperationException）。
			writeBare(w, http.StatusBadRequest, bareCodeMessage{Code: "codex_reauthorization_rejected", Message: err.Error()})
		default:
			a.internalError(w, err)
		}
		return
	}
	writeBare(w, http.StatusOK, summary)
}

// CompleteLogin 完成登录（对齐 CompleteOAuth 的动作体；也是插件统一接口 CompleteLogin 的 Codex 实现）：
// 一次性消费 state，交换授权码，供给（或原地更新）账号。reauth 表示本次为重新登录。
// displayName 仅新建账号时生效（去空白；空白视为未提供）。
func (a *AdminAPI) CompleteLogin(ctx context.Context, state, code string, displayName *string) (summary accountSummary, reauth bool, err error) {
	a.mu.Lock()
	session, ok := a.sessions[state]
	delete(a.sessions, state)
	a.mu.Unlock()
	if !ok {
		return summary, false, ErrLoginStateInvalid
	}
	if session.expiresAt.Before(a.now()) {
		return summary, false, ErrLoginStateExpired
	}
	tokens, err := a.oauthForOperation(session.network, "login-exchange").ExchangeCode(ctx, code, session.verifier)
	if err != nil {
		a.logWarn("OAuth code exchange failed", "error", err)
		return summary, false, exchangeError{err}
	}
	claims := ParseJWT(tokens.IDToken)
	input := ProvisionInput{
		// 未自定义名时传 null：默认名统一由 provisioner 生成（邮箱 + plan 后缀）。
		AccessToken:    tokens.AccessToken,
		RefreshToken:   tokens.RefreshToken,
		IdToken:        tokens.IDToken,
		TokenExpiresAt: timeValuePtr(a.now().Add(time.Duration(tokenLifetime(tokens.ExpiresIn)) * time.Second)),
	}
	reauth = session.reauthorizeAccountID != nil
	if !reauth && displayName != nil && strings.TrimSpace(*displayName) != "" {
		input.DisplayName = strPtr(strings.TrimSpace(*displayName))
	}
	if claims != nil {
		input.AccountId, input.Email, input.PlanType = claims.AccountID, claims.Email, claims.PlanType
	}
	var acct *domain.CodexAccount
	if reauth {
		acct, err = a.d.Provisioner.Reauthorize(ctx, *session.reauthorizeAccountID, &input)
	} else {
		acct, err = a.d.Provisioner.ProvisionFromTokens(ctx, input, &session.network, session.updateNetworkPolicy)
	}
	if err != nil {
		return summary, reauth, err
	}
	latest, lerr := loadAccountById(ctx, a.d.Reader, acct.Id)
	if lerr != nil || latest == nil {
		latest = acct
	}
	return a.summary(latest, nil), reauth, nil
}

func isWorkspaceRequired(err error) bool {
	var wr *WorkspaceRequiredError
	return errors.As(err, &wr)
}

// tokenLifetime expires_in > 0 ? expires_in : 3600。
func tokenLifetime(expiresIn int) int64 {
	if expiresIn > 0 {
		return int64(expiresIn)
	}
	return 3600
}

// ---- import-credential ----

type importFailure struct {
	FileName *string `json:"fileName"`
	Error    *string `json:"error"`
}

type importResult struct {
	Successes []accountSummary `json:"successes"`
	Failures  []importFailure  `json:"failures"`
}

type uploadFile struct {
	filename string
	content  string
	fromForm bool
}

// importCredential 导入凭证文件（multipart 多文件 或 raw body 单文件）。
func (a *AdminAPI) importCredential(w http.ResponseWriter, r *http.Request) {
	e := mvcbind.NewErrors()
	networkMode := bindInt32Query(e, r, "networkMode")
	proxyProfileID := bindGuidQuery(e, r, "proxyProfileId")
	name, namePresent := queryParam(r, "name")
	if e.Invalid() {
		mvcbind.WriteValidation(w, e)
		return
	}
	if !a.featureOn(w, r) {
		return
	}
	selection, err := netpolicy.ImportSelection(networkMode, proxyProfileID)
	if err != nil {
		policyBadRequest(w, err)
		return
	}
	operation, err := netpolicy.PrepareOperation(r.Context(), a.d.Operations, selection)
	if err != nil {
		if !policyBadRequest(w, err) {
			a.internalError(w, err)
		}
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, importRequestLimit)
	files, ok := a.readImportBody(w, r, name)
	if !ok {
		return
	}
	result := importResult{Successes: []accountSummary{}, Failures: []importFailure{}}
	for _, f := range files {
		parsed := ParseCredential(f.content, f.filename)
		if !f.fromForm && !namePresent {
			// raw body 分支：name 查询参数缺失即 null（.NET 的 fileName: null）。
			parsed.FileName = nil
		}
		if !parsed.Success {
			result.Failures = append(result.Failures, importFailure{FileName: parsed.FileName, Error: parsed.Error})
			continue
		}
		input := ProvisionInput{
			// 默认名统一由 provisioner 生成；parser 解析出的 DisplayName 不再作为供给默认名。
			AccessToken:    derefOr(parsed.AccessToken, ""),
			RefreshToken:   derefOr(parsed.RefreshToken, ""),
			IdToken:        derefOr(parsed.IDToken, ""),
			AccountId:      parsed.AccountID,
			Email:          parsed.Email,
			PlanType:       parsed.PlanType,
			TokenExpiresAt: parsed.TokenExpiresAt,
		}
		acct, err := a.d.Provisioner.ProvisionFromTokens(r.Context(), input, &operation, selection != nil)
		if err != nil {
			if isWorkspaceRequired(err) {
				result.Failures = append(result.Failures, importFailure{FileName: parsed.FileName, Error: strPtr(err.Error())})
				continue
			}
			if policyBadRequest(w, err) {
				return
			}
			a.internalError(w, err)
			return
		}
		result.Successes = append(result.Successes, a.summary(a.reload(r, acct), nil))
	}
	if len(result.Failures) > 0 {
		writeBare(w, http.StatusMultiStatus, result)
		return
	}
	writeBare(w, http.StatusOK, struct {
		Successes []accountSummary `json:"successes"`
	}{result.Successes})
}

// readImportBody 读取导入内容；ok=false 表示已写出错误响应（413 / 500）。
//   - 表单请求（multipart / x-www-form-urlencoded）含文件 → 文件列表（按请求中的 part 顺序）；
//   - 其余 → 单个原文。无文件的表单请求体已被表单解析消费，原文为空（对齐 Request.Form 之后再读 Body）。
func (a *AdminAPI) readImportBody(w http.ResponseWriter, r *http.Request, name string) ([]uploadFile, bool) {
	mediaType, _, parseErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case parseErr == nil && strings.HasPrefix(mediaType, "multipart/"):
		reader, err := r.MultipartReader()
		if err != nil {
			a.internalError(w, err)
			return nil, false
		}
		var files []uploadFile
		var total int64
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				a.internalError(w, err)
				return nil, false
			}
			if part.FileName() == "" {
				_ = part.Close()
				continue
			}
			content, err := io.ReadAll(io.LimitReader(part, importRequestLimit+1))
			_ = part.Close()
			if err != nil {
				if isTooLarge(err) {
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					return nil, false
				}
				a.internalError(w, err)
				return nil, false
			}
			total += int64(len(content))
			if total > importRequestLimit {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return nil, false
			}
			files = append(files, uploadFile{filename: part.FileName(), content: trimBOM(content), fromForm: true})
		}
		if len(files) > 0 {
			return files, true
		}
		return []uploadFile{{content: ""}}, true
	case parseErr == nil && mediaType == "application/x-www-form-urlencoded":
		_, _ = io.Copy(io.Discard, r.Body)
		return []uploadFile{{content: ""}}, true
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		if isTooLarge(err) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return nil, false
		}
		a.internalError(w, err)
		return nil, false
	}
	return []uploadFile{{filename: name, content: trimBOM(body)}}, true
}

func isTooLarge(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe)
}

// trimBOM StreamReader 默认按 BOM 探测编码（UTF-8 BOM 被吃掉）。
func trimBOM(b []byte) string { return string(bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})) }

func derefOr(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}

func timeValuePtr(t time.Time) *time.Time { return &t }

// ---- accounts ----

// listAccounts 列出全部 OAuth 账号（含状态/额度缓存字段）。
func (a *AdminAPI) listAccounts(w http.ResponseWriter, r *http.Request) {
	if !a.featureOn(w, r) {
		return
	}
	rows, err := a.d.Reader.QueryContext(r.Context(), `SELECT `+provisionAccountColumns+` FROM CodexAccounts ORDER BY CreatedAt DESC`)
	if err != nil {
		a.internalError(w, err)
		return
	}
	defer rows.Close()
	out := []accountSummary{}
	for rows.Next() {
		acct, err := scanProvisionAccount(rows)
		if err != nil {
			a.internalError(w, err)
			return
		}
		out = append(out, a.summary(acct, nil))
	}
	if err := rows.Err(); err != nil {
		a.internalError(w, err)
		return
	}
	writeBare(w, http.StatusOK, out)
}

// refreshQuota 查询指定账号额度（forceRefresh 穿透 30s 缓存）。
func (a *AdminAPI) refreshQuota(w http.ResponseWriter, r *http.Request) {
	id, ok := a.idParam(w, r)
	if !ok {
		return
	}
	acct, err := a.account(r, id)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if acct == nil {
		notFoundMessage(w, "账号不存在")
		return
	}
	info, err := a.d.Quota.QueryAccount(r.Context(), acct, true)
	if err != nil {
		a.internalError(w, err)
		return
	}
	writeBare(w, http.StatusOK, quotaInfoDTOOf(info))
}

type quotaInfoDTO struct {
	Success              bool             `json:"success"`
	UpstreamUnauthorized bool             `json:"upstreamUnauthorized"`
	Error                *string          `json:"error"`
	PlanType             *string          `json:"planType"`
	Windows              []quotaWindowDTO `json:"windows"`
	FiveHourUsedPercent  *float64         `json:"fiveHourUsedPercent"`
	WeeklyUsedPercent    *float64         `json:"weeklyUsedPercent"`
	RawJSON              *string          `json:"rawJson"`
	CheckedAt            dtoTime          `json:"checkedAt"`
}

// quotaInfoDTOOf 对齐 CodexQuotaInfo 的 System.Text.Json 形态（空串属性 → null）。
func quotaInfoDTOOf(info *QuotaInfo) quotaInfoDTO {
	var errText, plan, raw *string
	if info.Error != "" {
		errText = &info.Error
	}
	if info.PlanType != "" {
		plan = &info.PlanType
	}
	if info.RawJSON != "" {
		raw = &info.RawJSON
	}
	return quotaInfoDTO{
		Success: info.Success, UpstreamUnauthorized: info.UpstreamUnauthorized, Error: errText, PlanType: plan,
		Windows: windowDTOs(info.Windows), FiveHourUsedPercent: info.FiveHourUsed, WeeklyUsedPercent: info.WeeklyUsed,
		RawJSON: raw, CheckedAt: dtoTimePtr(&info.CheckedAt),
	}
}

// resetQuota 重置额度（清冷却 + 刷新 token + 恢复）。前端需二次确认。
func (a *AdminAPI) resetQuota(w http.ResponseWriter, r *http.Request) {
	id, ok := a.idParam(w, r)
	if !ok {
		return
	}
	result, err := a.d.Cooldown.Reset(r.Context(), id)
	if err != nil {
		switch {
		case policyBadRequest(w, err):
		case errors.Is(err, ErrAccountNotFound):
			// .NET：InvalidOperationException（账号不存在 / 凭证落盘失败等）→ 404。
			notFoundMessage(w, "账号不存在")
		default:
			a.internalError(w, err)
		}
		return
	}
	writeBare(w, http.StatusOK, resetQuotaBody(result))
}

// resetQuotaBody 重置结果的响应体（对齐 ResetQuota 的两种匿名对象）。
func resetQuotaBody(result QuotaResetResult) any {
	if !result.Completed {
		return struct {
			Message         string `json:"message"`
			Completed       bool   `json:"completed"`
			CoolingCleared  bool   `json:"coolingCleared"`
			UnconfirmedStep string `json:"unconfirmedStep"`
		}{
			Message:         fmt.Sprintf("重置未完成：%s未确认，账号可能仍在冷却或站点仍处于禁用，请重试；持续失败请检查数据库可用性。", result.UnconfirmedStep),
			Completed:       false,
			CoolingCleared:  result.CoolingCleared,
			UnconfirmedStep: result.UnconfirmedStep,
		}
	}
	return struct {
		Message   string `json:"message"`
		Completed bool   `json:"completed"`
	}{"已重置", true}
}

// ---- reset credits ----

type resetCreditDTO struct {
	ID        string  `json:"id"`
	Status    string  `json:"status"`
	GrantedAt dtoTime `json:"grantedAt"`
	ExpiresAt dtoTime `json:"expiresAt"`
}

type resetCreditsDTO struct {
	AvailableCount int              `json:"availableCount"`
	Credits        []resetCreditDTO `json:"credits"`
	Success        bool             `json:"success"`
	Error          *string          `json:"error"`
	RawJSON        *string          `json:"rawJson"`
}

func (a *AdminAPI) resetCredits(w http.ResponseWriter, r *http.Request) {
	id, ok := a.idParam(w, r)
	if !ok {
		return
	}
	acct, err := a.account(r, id)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if acct == nil {
		notFoundMessage(w, "账号不存在")
		return
	}
	info := a.d.ResetCredits.Query(r.Context(), acct)
	dto := resetCreditsDTO{AvailableCount: info.AvailableCount, Credits: []resetCreditDTO{}, Success: info.Success}
	if info.Error != "" {
		dto.Error = strPtr(info.Error)
	}
	if info.RawJSON != "" {
		dto.RawJSON = strPtr(info.RawJSON)
	}
	for _, c := range info.Credits {
		dto.Credits = append(dto.Credits, resetCreditDTO{ID: c.ID, Status: c.Status, GrantedAt: dtoTimePtr(c.GrantedAt), ExpiresAt: dtoTimePtr(c.ExpiresAt)})
	}
	writeBare(w, http.StatusOK, dto)
}

// consumeResetCredit 消耗一张 reset credit，执行真实额度重置。
func (a *AdminAPI) consumeResetCredit(w http.ResponseWriter, r *http.Request) {
	id, ok := a.idParam(w, r)
	if !ok {
		return
	}
	acct, err := a.account(r, id)
	if err != nil {
		a.internalError(w, err)
		return
	}
	if acct == nil {
		notFoundMessage(w, "账号不存在")
		return
	}
	success, errText := a.d.ResetCredits.Consume(r.Context(), acct, newGUIDD())
	if !success {
		badRequestMessage(w, errText)
		return
	}
	// 消耗成功后重新刷新额度（让前端能看到重置后的新额度）。
	_, _ = a.d.Quota.QueryAccount(r.Context(), acct, true)
	writeBare(w, http.StatusOK, bareMessage{"手动重置额度成功"})
}

// ---- export ----

type exportCredentialsRequest struct {
	AccountIds []string `json:"accountIds"`
}

var exportCredentialsSpec = mvcbind.BodySpec{
	Param:         "req",
	Type:          "AITool.Web.Controllers.Admin.ExportCredentialsRequest",
	RequiredProps: []mvcbind.PropRef{{Key: "accountIds", ClrName: "AccountIds"}},
	GuidPaths:     []mvcbind.GuidPath{{Path: "$.accountIds[*]", ClrType: clrGuid}},
}

type exportedCredential struct {
	AccountID    *string `json:"account_id"`
	Email        *string `json:"email"`
	DisplayName  *string `json:"display_name"`
	PlanType     *string `json:"plan_type"`
	AccessToken  *string `json:"access_token"`
	RefreshToken *string `json:"refresh_token"`
	IDToken      *string `json:"id_token"`
	TokenExpires *string `json:"token_expires_at"`
	CreatedAt    string  `json:"created_at"`
}

// exportCredentials 导出选中账号的凭证（access_token / refresh_token / id_token 等）。
func (a *AdminAPI) exportCredentials(w http.ResponseWriter, r *http.Request) {
	var req exportCredentialsRequest
	if !mvcbind.ReadBody(w, r, &req, exportCredentialsSpec) {
		return
	}
	if !a.featureOn(w, r) {
		return
	}
	if len(req.AccountIds) == 0 {
		badRequestMessage(w, "请至少选择一个账号")
		return
	}
	// Guid 集合匹配（Guid 相等与文本大小写 / 格式无关）。
	selected := map[string]bool{}
	for _, raw := range req.AccountIds {
		id, _ := mvcbind.ParseGuid(raw)
		selected[id] = true
	}
	accounts, err := listProvisionAccounts(r.Context(), a.d.Reader)
	if err != nil {
		a.internalError(w, err)
		return
	}
	credentials := []exportedCredential{}
	for _, acct := range accounts {
		key, _ := mvcbind.ParseGuid(acct.Id)
		if !selected[key] {
			continue
		}
		var expires *string
		if acct.TokenExpiresAt != nil {
			expires = strPtr(domain.FormatDbTimeO(acct.TokenExpiresAt.Time))
		}
		credentials = append(credentials, exportedCredential{
			AccountID: acct.AccountId, Email: acct.Email, DisplayName: strPtr(acct.DisplayName), PlanType: acct.PlanType,
			AccessToken: acct.AccessToken, RefreshToken: acct.RefreshToken, IDToken: acct.IdToken,
			TokenExpires: expires, CreatedAt: domain.FormatDbTimeO(acct.CreatedAt.Time),
		})
	}
	if len(credentials) == 0 {
		notFoundMessage(w, "未找到匹配的账号")
		return
	}
	writeBare(w, http.StatusOK, struct {
		Credentials []exportedCredential `json:"credentials"`
	}{credentials})
}
