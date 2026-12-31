package zerogate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// ActionDef 可受 ZeroGate 高危审批保护的操作定义。
type ActionDef struct {
	Key            string `json:"key"`
	Title          string `json:"title"`
	Description    string `json:"description"`
	RiskLevel      string `json:"riskLevel"` // "normal" | "high" | "critical"
	DefaultEnabled bool   `json:"defaultEnabled"`
}

// ApprovalRequiredData 428 Precondition Required 返回给前端弹窗的元数据。
type ApprovalRequiredData struct {
	ActionKey      string `json:"actionKey"`
	ActionTitle    string `json:"actionTitle"`
	RiskLevel      string `json:"riskLevel"`
	Method         string `json:"method"`
	Path           string `json:"path"`
	TargetResource string `json:"targetResource"`
}

var actionCatalog = []ActionDef{
	{
		Key:            "oauth.export",
		Title:          "导出 OAuth 凭证",
		Description:    "导出 Codex / Kimi 等 OAuth 账号的敏感 Token 凭证文件",
		RiskLevel:      "critical",
		DefaultEnabled: true,
	},
	{
		Key:            "sites.export",
		Title:          "导出站点与上游密钥",
		Description:    "导出所有站点配置及包含明文 API Key 的备份文件",
		RiskLevel:      "critical",
		DefaultEnabled: true,
	},
	{
		Key:            "sites.delete",
		Title:          "删除站点（含批量删除）",
		Description:    "级联删除站点、模型映射与相关路由规则",
		RiskLevel:      "high",
		DefaultEnabled: true,
	},
	{
		Key:            "oauth.delete",
		Title:          "删除 OAuth 账号",
		Description:    "删除已绑定的 Codex / Google / Kimi / xAI / Device OAuth 账号",
		RiskLevel:      "high",
		DefaultEnabled: true,
	},
	{
		Key:            "system.tls_update",
		Title:          "修改 HTTPS / 域名绑定设置",
		Description:    "修改单端口 HTTP/HTTPS 协议模式、绑定域名或证书路径",
		RiskLevel:      "critical",
		DefaultEnabled: true,
	},
	{
		Key:            "system.clear_logs",
		Title:          "清空使用日志",
		Description:    "手动删除 UsageLogs 使用记录与统计缓存",
		RiskLevel:      "high",
		DefaultEnabled: true,
	},
	{
		Key:            "sql_migrations.execute",
		Title:          "执行 SQL 迁移脚本",
		Description:    "在调试工具中执行本地 SQL 迁移脚本",
		RiskLevel:      "critical",
		DefaultEnabled: true,
	},
	{
		Key:            "access_keys.plain",
		Title:          "查看 / 复制访问密钥明文",
		Description:    "读取已保存的代理访问密钥完整明文",
		RiskLevel:      "high",
		DefaultEnabled: false,
	},
	{
		Key:            "access_keys.delete",
		Title:          "删除访问密钥",
		Description:    "永久删除某个代理访问密钥（已配置该密钥的客户端将立即失效）",
		RiskLevel:      "high",
		DefaultEnabled: false,
	},
	{
		Key:            "zerogate.settings_update",
		Title:          "修改 ZeroGate 安全设置",
		Description:    "变更 ZeroGate OIDC 登录或高危审批规则（建议验证审批通道畅通后再启用）",
		RiskLevel:      "critical",
		DefaultEnabled: false,
	},
	{
		Key:            "client_sync.manage",
		Title:          "管理桌面端凭据同步令牌",
		Description:    "签发、轮换或修改桌面客户端（AIToolManager）同步 Codex / Google 凭据与日志的授权令牌",
		RiskLevel:      "critical",
		DefaultEnabled: true,
	},
}

var actionCatalogMap = func() map[string]ActionDef {
	m := make(map[string]ActionDef, len(actionCatalog))
	for _, a := range actionCatalog {
		m[a.Key] = a
	}
	return m
}()

// ActionCatalog 返回完整的高危操作目录副本。
func ActionCatalog() []ActionDef {
	return append([]ActionDef(nil), actionCatalog...)
}

// LookupAction 按 key 查询动作定义。
func LookupAction(key string) (ActionDef, bool) {
	a, ok := actionCatalogMap[strings.TrimSpace(key)]
	return a, ok
}

// MatchSensitiveRequest 将 HTTP 请求匹配为受控高危操作；未命中返回 false。
func MatchSensitiveRequest(method, rawPath string) (ActionDef, string, bool) {
	method = strings.ToUpper(strings.TrimSpace(method))
	p := strings.TrimSpace(rawPath)
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}

	switch {
	// 1. 导出 OAuth 凭证
	case method == http.MethodPost && (p == "/api/admin/oauth/accounts/export-credentials" || p == "/api/admin/codex/accounts/export-credentials"):
		return actionCatalogMap["oauth.export"], "Codex/OAuth 账号凭证", true
	case method == http.MethodGet && p == "/api/admin/kimi-accounts/export-credential":
		return actionCatalogMap["oauth.export"], "Kimi 账号凭证", true

	// 2. 导出站点与上游密钥
	case method == http.MethodGet && p == "/api/admin/sites/export":
		return actionCatalogMap["sites.export"], "全部站点与密钥", true

	// 3. 删除站点 / 批量删除站点
	case method == http.MethodPost && p == "/api/admin/sites/bulk-delete":
		return actionCatalogMap["sites.delete"], "批量删除站点", true
	case method == http.MethodDelete && matchSingleSegment(p, "/api/admin/sites/"):
		id := strings.TrimPrefix(p, "/api/admin/sites/")
		return actionCatalogMap["sites.delete"], "站点 " + shortID(id), true

	// 4. 删除 OAuth 账号
	case method == http.MethodDelete && matchOAuthAccountDelete(p):
		return actionCatalogMap["oauth.delete"], "OAuth 账号 " + shortID(lastSegment(p)), true

	// 5. 修改 TLS / 域名绑定
	case method == http.MethodPut && p == "/api/admin/system/tls":
		return actionCatalogMap["system.tls_update"], "HTTPS 与域名绑定配置", true

	// 6. 清空使用日志
	case method == http.MethodPost && p == "/api/admin/system/clear-usage-logs":
		return actionCatalogMap["system.clear_logs"], "ProxyUsageLogs", true

	// 7. 执行 SQL 迁移脚本
	case method == http.MethodPost && strings.HasPrefix(p, "/api/admin/sql-migrations/") && strings.HasSuffix(p, "/execute"):
		mid := strings.TrimSuffix(strings.TrimPrefix(p, "/api/admin/sql-migrations/"), "/execute")
		if mid != "" && !strings.Contains(mid, "/") {
			return actionCatalogMap["sql_migrations.execute"], "SQL 迁移 " + mid, true
		}

	// 8. 查看访问密钥明文
	case method == http.MethodGet && strings.HasPrefix(p, "/api/admin/access-keys/") && strings.HasSuffix(p, "/plain"):
		mid := strings.TrimSuffix(strings.TrimPrefix(p, "/api/admin/access-keys/"), "/plain")
		if mid != "" && !strings.Contains(mid, "/") {
			return actionCatalogMap["access_keys.plain"], "访问密钥 " + shortID(mid), true
		}

	// 9. 删除访问密钥
	case method == http.MethodPost && matchSingleSegment(p, "/api/admin/access-keys/delete/"):
		id := strings.TrimPrefix(p, "/api/admin/access-keys/delete/")
		return actionCatalogMap["access_keys.delete"], "访问密钥 " + shortID(id), true

	// 10. 修改 ZeroGate 自身配置
	case method == http.MethodPut && p == "/api/admin/system/zerogate":
		return actionCatalogMap["zerogate.settings_update"], "ZeroGate 零信任配置", true

	// 11. 签发 / 修改 / 轮换桌面同步客户端令牌（PUT 可能修改权限范围或放宽 IP 白名单，同属极高危）
	case method == http.MethodPost && p == "/api/admin/client-sync/clients":
		return actionCatalogMap["client_sync.manage"], "新建桌面同步客户端令牌", true
	case method == http.MethodPut && matchSingleSegment(p, "/api/admin/client-sync/clients/"):
		cid := strings.TrimPrefix(p, "/api/admin/client-sync/clients/")
		return actionCatalogMap["client_sync.manage"], "修改桌面同步令牌配置 " + shortID(cid), true
	case method == http.MethodPost && strings.HasPrefix(p, "/api/admin/client-sync/clients/") && strings.HasSuffix(p, "/rotate"):
		cid := strings.TrimSuffix(strings.TrimPrefix(p, "/api/admin/client-sync/clients/"), "/rotate")
		if cid != "" && !strings.Contains(cid, "/") {
			return actionCatalogMap["client_sync.manage"], "轮换桌面同步令牌 " + shortID(cid), true
		}
	}

	return ActionDef{}, "", false
}

func matchSingleSegment(p, prefix string) bool {
	if !strings.HasPrefix(p, prefix) {
		return false
	}
	rest := strings.TrimPrefix(p, prefix)
	return rest != "" && !strings.Contains(rest, "/")
}

func matchOAuthAccountDelete(p string) bool {
	for _, prefix := range []string{
		"/api/admin/oauth/accounts/",
		"/api/admin/codex/accounts/",
		"/api/admin/google-accounts/accounts/",
		"/api/admin/kimi-accounts/accounts/",
		"/api/admin/xai-accounts/accounts/",
		"/api/admin/device-oauth/accounts/",
	} {
		if matchSingleSegment(p, prefix) {
			return true
		}
	}
	return false
}

func lastSegment(p string) string {
	idx := strings.LastIndexByte(p, '/')
	if idx < 0 || idx+1 >= len(p) {
		return p
	}
	return p[idx+1:]
}

func shortID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > 12 {
		return id[:12] + "…"
	}
	return id
}

// ---- 审批票据跟踪与一次性消费防重放 ----

type trackedTicket struct {
	TicketID       string
	ActionKey      string
	Method         string
	Path           string
	Actor          string
	TargetResource string
	ExpiresAt      time.Time
	Offline        bool
}

type approvalTracker struct {
	mu       sync.Mutex
	tickets  map[string]trackedTicket
	consumed map[string]time.Time // ticketId -> purgeAfter
}

func newApprovalTracker() *approvalTracker {
	return &approvalTracker{
		tickets:  make(map[string]trackedTicket),
		consumed: make(map[string]time.Time),
	}
}

func (t *approvalTracker) pruneLocked(now time.Time) {
	for id, tk := range t.tickets {
		if now.After(tk.ExpiresAt) {
			delete(t.tickets, id)
		}
	}
	for id, until := range t.consumed {
		if now.After(until) {
			delete(t.consumed, id)
		}
	}
	// 上限兜底，防止异常情况下内存增长
	if len(t.tickets) > 512 {
		for id := range t.tickets {
			delete(t.tickets, id)
			if len(t.tickets) <= 256 {
				break
			}
		}
	}
}

func (t *approvalTracker) register(tk trackedTicket) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(time.Now())
	t.tickets[tk.TicketID] = tk
}

func (t *approvalTracker) get(ticketID string) (trackedTicket, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(time.Now())
	tk, ok := t.tickets[ticketID]
	return tk, ok
}

func (t *approvalTracker) remove(ticketID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.tickets, ticketID)
}

func (t *approvalTracker) consume(ticketID, actionKey, method, path, actor string, exp time.Time) error {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)

	if _, used := t.consumed[ticketID]; used {
		return errors.New("该审批票据已被消费，请重新发起审批")
	}
	tk, ok := t.tickets[ticketID]
	if !ok {
		return errors.New("该审批单不是由当前 AI-Tool 实例发起或已过期，请重新发起审批")
	}
	if tk.ActionKey != actionKey || tk.Method != method || tk.Path != path {
		return errors.New("审批票据与当前请求操作不匹配")
	}
	if tk.Actor != "" && actor != "" && tk.Actor != actor {
		return errors.New("审批票据与当前登录用户不匹配")
	}
	delete(t.tickets, ticketID)
	purgeAt := exp.Add(5 * time.Minute)
	if purgeAt.Before(now.Add(5 * time.Minute)) {
		purgeAt = now.Add(5 * time.Minute)
	}
	t.consumed[ticketID] = purgeAt
	return nil
}

func (t *approvalTracker) consumeOffline(token, actionKey, method, path, actor string) error {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)

	if _, used := t.consumed[token]; used {
		return errors.New("该离线审批票据已被消费，请重新扫码确认")
	}
	tk, ok := t.tickets[token]
	if !ok || !tk.Offline {
		return errors.New("离线审批票据无效或已过期，请重新扫码确认")
	}
	if now.After(tk.ExpiresAt) {
		delete(t.tickets, token)
		return errors.New("离线审批票据已过期，请重新扫码确认")
	}
	if tk.ActionKey != actionKey || tk.Method != method || tk.Path != path {
		return errors.New("离线审批票据与当前请求操作不匹配")
	}
	if tk.Actor != "" && actor != "" && tk.Actor != actor {
		return errors.New("离线审批票据与当前登录用户不匹配")
	}
	delete(t.tickets, token)
	t.consumed[token] = now.Add(10 * time.Minute)
	return nil
}

// StartApprovalInput 管理后台代理创建审批单入参。
type StartApprovalInput struct {
	ActionKey      string `json:"actionKey"`
	Method         string `json:"method"`
	Path           string `json:"path"`
	TargetResource string `json:"targetResource"`
	Detail         string `json:"detail"`
}

// StartApproval 为命中受控高危规则的请求在 ZeroGate 创建审批单并登记本地绑定。
func (m *Manager) StartApproval(ctx context.Context, r *http.Request, in StartApprovalInput) (*ApprovalCreateResponse, error) {
	snap := m.Snapshot()
	if !snap.IsApprovalActive() {
		return nil, errors.New("ZeroGate 高危审批未启用")
	}
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	path := normalizeRequestPath(in.Path)
	act, defaultTarget, ok := MatchSensitiveRequest(method, path)
	if !ok {
		return nil, errors.New("该操作不在高危审批保护范围内")
	}
	if in.ActionKey != "" && in.ActionKey != act.Key {
		return nil, errors.New("审批动作标识与请求路径不一致")
	}
	if !snap.ApprovalActions[act.Key] {
		return nil, errors.New("该操作的高危审批开关未启用")
	}

	actor := subjectFromRequest(r)
	sourceIP := crypto.ExtractClientIP(r)
	target := strings.TrimSpace(in.TargetResource)
	if target == "" {
		target = defaultTarget
	}
	detailLines := []string{
		fmt.Sprintf("操作：%s", act.Title),
		fmt.Sprintf("接口：%s %s", method, path),
		fmt.Sprintf("发起人：%s", actor),
	}
	if sourceIP != "" {
		detailLines = append(detailLines, fmt.Sprintf("来源 IP：%s", sourceIP))
	}
	if extra := strings.TrimSpace(in.Detail); extra != "" {
		detailLines = append(detailLines, fmt.Sprintf("附加说明：%s", extra))
	}

	createReq := ApprovalCreateRequest{
		ActionTitle:    "AI-Tool · " + act.Title,
		ActionDetail:   strings.Join(detailLines, "\n"),
		RiskLevel:      act.RiskLevel,
		SourceIP:       sourceIP,
		Actor:          actor,
		TargetResource: target,
		SessionID:      sessionIDFromRequest(r, actor),
		TTLSeconds:     snap.ApprovalTTLSeconds,
		Channel:        snap.ApprovalChannel,
	}

	var resp ApprovalCreateResponse
	if err := m.doApprovalJSON(ctx, 15*time.Second, http.MethodPost, "/api/v1/approvals", createReq, &resp); err != nil {
		return nil, err
	}
	if strings.TrimSpace(resp.TicketID) == "" {
		return nil, errors.New("ZeroGate 未返回有效审批单号")
	}

	// 兼容 ZeroGate v2.8+ 高权缓存：命中缓存时直接返回 approved + approvalJwt，需立刻用 JWKS 验签
	if resp.Status == "approved" && strings.TrimSpace(resp.ApprovalJWT) != "" {
		if _, err := m.jwks.VerifyApprovalJWT(ctx, snap.IssuerURL, resp.ApprovalJWT, snap.ClientID, resp.TicketID); err != nil {
			return nil, fmt.Errorf("高权缓存审批票据验签失败: %w", err)
		}
	}

	ttl := time.Duration(resp.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = time.Duration(snap.ApprovalTTLSeconds) * time.Second
	}
	// 本地票据有效期额外多留 6 分钟，覆盖审批通过后 5 分钟 approvalJwt 有效期
	m.approvals.register(trackedTicket{
		TicketID:       resp.TicketID,
		ActionKey:      act.Key,
		Method:         method,
		Path:           path,
		Actor:          actor,
		TargetResource: target,
		ExpiresAt:      time.Now().Add(ttl + 6*time.Minute),
	})
	return &resp, nil
}

// WaitApproval 出站长轮询 ZeroGate 审批结果；批准时验证 RS256 approvalJwt。
func (m *Manager) WaitApproval(ctx context.Context, r *http.Request, ticketID string, timeoutSeconds int) (*ApprovalStatusResponse, error) {
	snap := m.Snapshot()
	if !snap.IsApprovalActive() {
		return nil, errors.New("ZeroGate 高危审批未启用")
	}
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return nil, errors.New("审批单号不能为空")
	}
	tk, exists := m.approvals.get(ticketID)
	if !exists {
		return nil, errors.New("审批单不存在或已过期")
	}
	actor := subjectFromRequest(r)
	if tk.Actor != "" && actor != "" && tk.Actor != actor {
		return nil, errors.New("无权查询他人的审批单")
	}
	if timeoutSeconds < 1 {
		timeoutSeconds = 25
	}
	if timeoutSeconds > 55 {
		timeoutSeconds = 55
	}

	waitPath := fmt.Sprintf("/api/v1/approvals/%s/wait?timeout=%d", url.PathEscape(ticketID), timeoutSeconds)
	var st ApprovalStatusResponse
	if err := m.doApprovalJSON(ctx, time.Duration(timeoutSeconds+15)*time.Second, http.MethodGet, waitPath, nil, &st); err != nil {
		return nil, err
	}
	// 归一化 canceled / cancelled 拼写差异
	if strings.EqualFold(st.Status, "cancelled") || strings.EqualFold(st.Status, "canceled") {
		st.Status = "cancelled"
		m.approvals.remove(ticketID)
		return &st, nil
	}
	if st.Status == "rejected" || st.Status == "expired" {
		m.approvals.remove(ticketID)
		return &st, nil
	}
	if st.Status == "approved" {
		if _, err := m.jwks.VerifyApprovalJWT(ctx, snap.IssuerURL, st.ApprovalJWT, snap.ClientID, ticketID); err != nil {
			return nil, fmt.Errorf("审批已通过但票据验签失败: %w", err)
		}
	}
	return &st, nil
}

// CancelApproval 代理取消指定审批单。
func (m *Manager) CancelApproval(ctx context.Context, r *http.Request, ticketID string) error {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return errors.New("审批单号不能为空")
	}
	if tk, exists := m.approvals.get(ticketID); exists {
		actor := subjectFromRequest(r)
		if tk.Actor != "" && actor != "" && tk.Actor != actor {
			return errors.New("无权取消他人的审批单")
		}
	}
	m.approvals.remove(ticketID)
	if !m.IsApprovalActive() {
		return nil
	}
	return m.doApprovalJSON(ctx, 10*time.Second, http.MethodPost, "/api/v1/approvals/"+url.PathEscape(ticketID)+"/cancel", nil, nil)
}

// ApprovalGuard 紧接 JWTGuard 之后的高危操作审批守卫中间件。
// 未启用审批或未命中已勾选高危规则时零开销直通；命中且缺少票据时返回 428 引导前端透明拉起 ZeroGate 审批弹窗。
func ApprovalGuard(mgr *Manager) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if mgr == nil {
				next.ServeHTTP(w, r)
				return
			}
			snap := mgr.Snapshot()
			if !snap.IsApprovalActive() {
				next.ServeHTTP(w, r)
				return
			}
			// 仅对已认证请求生效（白名单匿名请求跳过）
			actor, _ := r.Context().Value(pluginsdk.CtxKeyAuthSubject).(string)
			if strings.TrimSpace(actor) == "" {
				next.ServeHTTP(w, r)
				return
			}
			path := normalizeRequestPath(r.URL.Path)
			act, target, matched := MatchSensitiveRequest(r.Method, path)
			if !matched || !snap.ApprovalActions[act.Key] {
				next.ServeHTTP(w, r)
				return
			}

			rawToken := strings.TrimSpace(r.Header.Get(HeaderApprovalToken))
			if rawToken == "" {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusPreconditionRequired)
				msg := fmt.Sprintf("「%s」已开启 ZeroGate 高危审批，请在手机端批准后继续", act.Title)
				code := "zerogate_approval_required"
				_ = json.NewEncoder(w).Encode(domain.APIResponse[ApprovalRequiredData]{
					Success: false,
					Data: ApprovalRequiredData{
						ActionKey:      act.Key,
						ActionTitle:    act.Title,
						RiskLevel:      act.RiskLevel,
						Method:         strings.ToUpper(r.Method),
						Path:           path,
						TargetResource: target,
					},
					Message:   &msg,
					ErrorCode: &code,
				})
				return
			}

			if strings.HasPrefix(rawToken, OfflineApprovalTokenPrefix) {
				if err := mgr.approvals.consumeOffline(rawToken, act.Key, strings.ToUpper(r.Method), path, actor); err != nil {
					writeApprovalInvalid(w, err.Error())
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			claims, err := mgr.jwks.VerifyApprovalJWT(r.Context(), snap.IssuerURL, rawToken, snap.ClientID, "")
			if err != nil {
				writeApprovalInvalid(w, "ZeroGate 审批票据无效或已过期："+err.Error())
				return
			}
			if err := mgr.approvals.consume(claims.TicketID, act.Key, strings.ToUpper(r.Method), path, actor, claims.ExpiresAt); err != nil {
				writeApprovalInvalid(w, err.Error())
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func writeApprovalInvalid(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(domain.Failure(msg, "zerogate_approval_invalid"))
}

func normalizeRequestPath(p string) string {
	p = strings.TrimSpace(p)
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		p = p[:idx]
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	return p
}

func subjectFromRequest(r *http.Request) string {
	if r != nil {
		if sub, ok := r.Context().Value(pluginsdk.CtxKeyAuthSubject).(string); ok && strings.TrimSpace(sub) != "" {
			return strings.TrimSpace(sub)
		}
	}
	return "admin"
}

func sessionIDFromRequest(r *http.Request, actor string) string {
	if r == nil {
		return ""
	}
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(actor + "|" + raw))
	return "aitool_" + hex.EncodeToString(sum[:12])
}
