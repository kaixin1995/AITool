package auth

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/zerogate"
)

// handleOfflineLoginChallenge 生成 120 秒单次有效的 ZeroGate 失联应急登录二维码挑战。
// 先以 2.5 秒超时探活 ZeroGate /readyz：若在线返回 409 Conflict 防降级。
func (p *Plugin) handleOfflineLoginChallenge(w http.ResponseWriter, r *http.Request) {
	if p.ZeroGate == nil || !p.ZeroGate.IsOIDCActive() {
		writeFail(w, http.StatusBadRequest, "ZeroGate OIDC 单点登录未启用", "oidc_disabled")
		return
	}
	if ip := clientIP(r); ip != "" && p.Limiter != nil {
		if remaining := p.Limiter.CheckLocked(ip); remaining != nil {
			w.Header().Set("Retry-After", strconv.Itoa(*remaining))
			writeFail(w, http.StatusTooManyRequests, fmt.Sprintf("尝试次数过多，IP 已被临时封禁，请 %d 秒后再试", *remaining), "rate_limited")
			return
		}
	}

	ch, err := p.ZeroGate.CreateOfflineLoginChallenge(r.Context(), r)
	if err != nil {
		switch {
		case errors.Is(err, zerogate.ErrZeroGateOnline):
			writeFail(w, http.StatusConflict, err.Error(), "zerogate_online_use_normal_flow")
		case errors.Is(err, zerogate.ErrOfflineTrustUnavailable):
			writeFail(w, http.StatusServiceUnavailable, err.Error(), "offline_trust_unavailable")
		default:
			writeFail(w, http.StatusBadRequest, err.Error(), "offline_challenge_failed")
		}
		return
	}
	writeOK(w, ch, "")
}

// handleOfflineSubmit 统一接收手机端直连 cb POST 裸 Proof JSON 或浏览器粘贴 zgoff1.<base64url> 回填码。
// 该端点处于匿名白名单，天然豁免 Cookie / JWT / CSRF，仅凭 128-bit cid + 硬件 P-256 签名 + 已验签 trustJwt 放行。
func (p *Plugin) handleOfflineSubmit(w http.ResponseWriter, r *http.Request) {
	if p.ZeroGate == nil {
		writeFail(w, http.StatusBadRequest, "ZeroGate 模块未启用", "zerogate_unavailable")
		return
	}
	if ip := clientIP(r); ip != "" && p.Limiter != nil {
		if remaining := p.Limiter.CheckLocked(ip); remaining != nil {
			w.Header().Set("Retry-After", strconv.Itoa(*remaining))
			writeFail(w, http.StatusTooManyRequests, fmt.Sprintf("尝试次数过多，IP 已被临时封禁，请 %d 秒后再试", *remaining), "rate_limited")
			return
		}
	}

	defer func() { _ = r.Body.Close() }()
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		writeFail(w, http.StatusBadRequest, "读取离线凭证请求体失败", domain.ErrInvalidBody)
		return
	}

	res, err := p.ZeroGate.SubmitOfflineProof(r.Context(), r, rawBody)
	if err != nil {
		if ip := clientIP(r); ip != "" && p.Limiter != nil {
			p.Limiter.RecordFailure(ip)
		}
		switch {
		case errors.Is(err, zerogate.ErrOfflineChallengeNotFound):
			writeFail(w, http.StatusNotFound, err.Error(), "offline_challenge_expired")
		case errors.Is(err, zerogate.ErrOfflineTrustUnavailable):
			writeFail(w, http.StatusServiceUnavailable, err.Error(), "offline_trust_unavailable")
		case errors.Is(err, zerogate.ErrOfflineProofInvalid):
			writeFail(w, http.StatusUnauthorized, err.Error(), "offline_proof_invalid")
		default:
			writeFail(w, http.StatusBadRequest, err.Error(), "offline_submit_failed")
		}
		return
	}
	if ip := clientIP(r); ip != "" && p.Limiter != nil {
		p.Limiter.RecordSuccess(ip)
	}
	// 返回扁平 JSON（含 ok: true），同时兼容 ZeroGate 手机直连回传与前端 httpPost 解析。
	writeJSON(w, http.StatusOK, res)
}

// handleOfflineLoginPoll 供浏览器使用 (cid, pollToken) 轮询手机直连回调是否已验证通过。
func (p *Plugin) handleOfflineLoginPoll(w http.ResponseWriter, r *http.Request) {
	if p.ZeroGate == nil || !p.ZeroGate.IsOIDCActive() {
		writeFail(w, http.StatusBadRequest, "ZeroGate OIDC 单点登录未启用", "oidc_disabled")
		return
	}
	var in struct {
		CID       string `json:"cid"`
		PollToken string `json:"pollToken"`
	}
	if !readBody(w, r, &in) {
		return
	}
	res, err := p.ZeroGate.PollOfflineChallenge(in.CID, in.PollToken, zerogate.OfflineActionLogin, "")
	if err != nil {
		writeFail(w, http.StatusForbidden, err.Error(), "offline_poll_denied")
		return
	}
	writeOK(w, res, "")
}

// handleOfflineLoginExchange 一次性消费离线登录交换码，签发严格上限 30 分钟且无 RefreshToken 的应急会话。
func (p *Plugin) handleOfflineLoginExchange(w http.ResponseWriter, r *http.Request) {
	if p.ZeroGate == nil || !p.ZeroGate.IsOIDCActive() {
		writeFail(w, http.StatusBadRequest, "ZeroGate OIDC 单点登录未启用", "oidc_disabled")
		return
	}
	var in struct {
		Code string `json:"code"`
	}
	if !readBody(w, r, &in) {
		return
	}
	code := strings.TrimSpace(in.Code)
	if code == "" {
		writeFail(w, http.StatusBadRequest, "缺少离线登录交换码", "offline_code_required")
		return
	}
	subject, ok := p.ZeroGate.ConsumeOfflineLoginExchange(code)
	if !ok {
		writeFail(w, http.StatusUnauthorized, "离线登录凭证已过期或已使用，请重新扫码验证", "offline_code_invalid")
		return
	}
	tokens, err := p.JWT.IssueEmergencyTokens(subject, zerogate.OfflineEmergencySessionTTL)
	if err != nil {
		writeFail(w, http.StatusInternalServerError, "签发应急会话令牌失败", domain.ErrInternal)
		return
	}
	writeOK(w, toPayload(tokens), "离线应急登录成功（会话最长有效 30 分钟）")
}
