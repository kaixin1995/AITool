package core

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/tlsconfig"
	"github.com/kaixin1995/AITool/go/internal/zerogate"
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

var _ = tlsconfig.ModeHTTPS
