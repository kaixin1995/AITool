package core

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/tlsconfig"
	"github.com/kaixin1995/AITool/go/internal/zerogate"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

func (p *Plugin) suggestZeroGateRedirectURI(r *http.Request) string {
	if p.d.TLS != nil {
		st := enrichTLSStatusEntryURL(p.d.TLS.Status(), r)
		if st.EntryURL != "" {
			return strings.TrimRight(st.EntryURL, "/") + "/api/auth/oidc/callback"
		}
	}
	return zerogate.SuggestRedirectURI(r)
}

func (p *Plugin) getZeroGateStatus(w http.ResponseWriter, r *http.Request) {
	suggested := p.suggestZeroGateRedirectURI(r)
	if p.d.ZeroGate == nil {
		def := zerogate.DefaultSettings()
		ok(w, zerogate.Status{
			Settings: zerogate.PublicSettings{
				IssuerURL:          def.IssuerURL,
				AllowLocalLogin:    def.AllowLocalLogin,
				OIDCScopes:         def.OIDCScopes,
				AllowedGroups:      def.AllowedGroups,
				ApprovalChannel:    def.ApprovalChannel,
				ApprovalTTLSeconds: def.ApprovalTTLSeconds,
				ApprovalActions:    def.ApprovalActions,
			},
			EffectiveLocalLogin:  true,
			SuggestedRedirectURI: suggested,
			ActionCatalog:        zerogate.ActionCatalog(),
		}, "")
		return
	}
	ok(w, p.d.ZeroGate.Status(suggested), "")
}

func (p *Plugin) putZeroGateSettings(w http.ResponseWriter, r *http.Request) {
	if p.d.ZeroGate == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用 ZeroGate 集成模块", "zerogate_unavailable")
		return
	}
	var in zerogate.UpdateRequest
	if !readBody(w, r, &in) {
		return
	}
	if _, err := p.d.ZeroGate.Update(in); err != nil {
		fail(w, http.StatusBadRequest, err.Error(), "zerogate_update_failed")
		return
	}
	// 保存后若已配置完整凭证，顺带尽力拉取一次离线信任包，让状态立即更新
	if p.d.ZeroGate.IsOIDCActive() || p.d.ZeroGate.IsApprovalActive() {
		sctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		_, _ = p.d.ZeroGate.SyncOfflineTrust(sctx)
		cancel()
	}
	ok(w, p.d.ZeroGate.Status(p.suggestZeroGateRedirectURI(r)), "ZeroGate 配置已保存")
}

func (p *Plugin) testZeroGateConnection(w http.ResponseWriter, r *http.Request) {
	if p.d.ZeroGate == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用 ZeroGate 集成模块", "zerogate_unavailable")
		return
	}
	var in struct {
		IssuerURL    string `json:"issuerUrl"`
		ClientID     string `json:"clientId"`
		ClientSecret string `json:"clientSecret"`
	}
	if !readBody(w, r, &in) {
		return
	}
	res, err := p.d.ZeroGate.TestConnection(r.Context(), in.IssuerURL, in.ClientID, in.ClientSecret)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error(), "zerogate_test_failed")
		return
	}
	ok(w, res, res.Message)
}

func (p *Plugin) startZeroGateApproval(w http.ResponseWriter, r *http.Request) {
	if p.d.ZeroGate == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用 ZeroGate 高危审批模块", "zerogate_unavailable")
		return
	}
	var in zerogate.StartApprovalInput
	if !readBody(w, r, &in) {
		return
	}
	resp, err := p.d.ZeroGate.StartApproval(r.Context(), r, in)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error(), "zerogate_approval_create_failed")
		return
	}
	ok(w, resp, "")
}

func (p *Plugin) waitZeroGateApproval(w http.ResponseWriter, r *http.Request) {
	if p.d.ZeroGate == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用 ZeroGate 高危审批模块", "zerogate_unavailable")
		return
	}
	ticketID := chi.URLParam(r, "ticketId")
	timeoutSec := 25
	if raw := strings.TrimSpace(r.URL.Query().Get("timeout")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 55 {
			timeoutSec = n
		}
	}
	st, err := p.d.ZeroGate.WaitApproval(r.Context(), r, ticketID, timeoutSec)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error(), "zerogate_approval_wait_failed")
		return
	}
	ok(w, st, "")
}

func (p *Plugin) cancelZeroGateApproval(w http.ResponseWriter, r *http.Request) {
	if p.d.ZeroGate == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用 ZeroGate 高危审批模块", "zerogate_unavailable")
		return
	}
	ticketID := chi.URLParam(r, "ticketId")
	if err := p.d.ZeroGate.CancelApproval(r.Context(), r, ticketID); err != nil {
		fail(w, http.StatusBadRequest, err.Error(), "zerogate_approval_cancel_failed")
		return
	}
	ok(w, map[string]any{"ok": true}, "已取消审批单")
}

func (p *Plugin) syncZeroGateOfflineTrust(w http.ResponseWriter, r *http.Request) {
	if p.d.ZeroGate == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用 ZeroGate 集成模块", "zerogate_unavailable")
		return
	}
	st, err := p.d.ZeroGate.SyncOfflineTrust(r.Context())
	if err != nil {
		fail(w, http.StatusBadGateway, err.Error(), "zerogate_offline_sync_failed")
		return
	}
	msg := "已同步 ZeroGate 离线信任包"
	if st != nil && !st.Enabled {
		msg = "ZeroGate 侧该应用未启用离线信任包（offlineTrustDays = 0）"
	}
	ok(w, st, msg)
}

func (p *Plugin) startZeroGateOfflineApproval(w http.ResponseWriter, r *http.Request) {
	if p.d.ZeroGate == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用 ZeroGate 高危审批模块", "zerogate_unavailable")
		return
	}
	var in zerogate.StartApprovalInput
	if !readBody(w, r, &in) {
		return
	}
	ch, err := p.d.ZeroGate.CreateOfflineApprovalChallenge(r.Context(), r, in)
	if err != nil {
		switch {
		case errors.Is(err, zerogate.ErrZeroGateOnline):
			fail(w, http.StatusConflict, err.Error(), "zerogate_online_use_normal_flow")
		case errors.Is(err, zerogate.ErrOfflineTrustUnavailable):
			fail(w, http.StatusServiceUnavailable, err.Error(), "offline_trust_unavailable")
		default:
			fail(w, http.StatusBadRequest, err.Error(), "zerogate_offline_approval_create_failed")
		}
		return
	}
	ok(w, ch, "")
}

func (p *Plugin) pollZeroGateOfflineApproval(w http.ResponseWriter, r *http.Request) {
	if p.d.ZeroGate == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用 ZeroGate 高危审批模块", "zerogate_unavailable")
		return
	}
	var in struct {
		CID       string `json:"cid"`
		PollToken string `json:"pollToken"`
	}
	if !readBody(w, r, &in) {
		return
	}
	actor, _ := r.Context().Value(pluginsdk.CtxKeyAuthSubject).(string)
	res, err := p.d.ZeroGate.PollOfflineChallenge(in.CID, in.PollToken, zerogate.OfflineActionApprove, actor)
	if err != nil {
		fail(w, http.StatusForbidden, err.Error(), "zerogate_offline_approval_poll_failed")
		return
	}
	ok(w, res, "")
}

func (p *Plugin) submitZeroGateOfflineApproval(w http.ResponseWriter, r *http.Request) {
	if p.d.ZeroGate == nil {
		fail(w, http.StatusNotImplemented, "当前运行环境未启用 ZeroGate 高危审批模块", "zerogate_unavailable")
		return
	}
	defer func() { _ = r.Body.Close() }()
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		fail(w, http.StatusBadRequest, "读取离线回填码失败", "invalid_body")
		return
	}
	res, err := p.d.ZeroGate.SubmitOfflineProofForAction(r.Context(), r, rawBody, zerogate.OfflineActionApprove)
	if err != nil {
		switch {
		case errors.Is(err, zerogate.ErrOfflineChallengeNotFound):
			fail(w, http.StatusNotFound, err.Error(), "offline_challenge_expired")
		case errors.Is(err, zerogate.ErrOfflineTrustUnavailable):
			fail(w, http.StatusServiceUnavailable, err.Error(), "offline_trust_unavailable")
		case errors.Is(err, zerogate.ErrOfflineProofInvalid):
			fail(w, http.StatusUnauthorized, err.Error(), "offline_proof_invalid")
		default:
			fail(w, http.StatusBadRequest, err.Error(), "zerogate_offline_approval_submit_failed")
		}
		return
	}
	ok(w, res, "")
}

var _ = tlsconfig.ModeHTTPS
