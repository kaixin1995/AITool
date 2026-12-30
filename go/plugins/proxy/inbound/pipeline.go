package inbound

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/virtualizer"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
)

type inboundRequest struct {
	ClientProtocol   string
	ModelName        string
	RawBody          []byte
	EnableStreaming  bool
	ReasoningEffort  string
	Source           string
	IsEmbeddings     bool
	IsCompletions    bool
	IsCompact        bool
	HasCompactTrig   bool
	SessionSeed      string
	Restriction      *ReferenceRestriction
	UnknownFamilies  []UnknownItemFamily
	IncomingHeaders  http.Header
	AnthropicErrFmt  bool
	EmitWSFrame      func(sseBlock string) error
	OnTurnSuccess    func(completedID, completedOut string, cand *metadata.RouteTarget, actualProto string, restriction *ReferenceRestriction)
}

type pipeline struct {
	d Deps
}

func newPipeline(d Deps) *pipeline {
	if d.Forwarder == nil {
		d.Forwarder = proxycore.NewForwarder()
	}
	if d.Policy == nil && d.Circuits != nil {
		d.Policy = proxycore.NewCandidatePolicy(d.Reader, d.Circuits, proxycore.NewSessionAffinity())
	}
	return &pipeline{d: d}
}

func (p *pipeline) authenticateKey(w http.ResponseWriter, r *http.Request, anthropicErr bool) (*domain.ProxyAccessKey, bool) {
	token := extractAccessToken(r)
	if token == "" {
		if anthropicErr {
			writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "Missing API key or Authorization header.")
		} else {
			writeErrorWithCode(w, http.StatusUnauthorized, "Missing or invalid API key.", "authentication_error", "invalid_access_key")
		}
		return nil, false
	}
	if p.d.Cache == nil {
		if anthropicErr {
			writeAnthropicError(w, http.StatusInternalServerError, "api_error", "Metadata cache is not initialized.")
		} else {
			writeError(w, http.StatusInternalServerError, "Metadata cache is not initialized.", "server_error")
		}
		return nil, false
	}
	ak, err := p.d.Cache.ValidateAccessKey(r.Context(), token)
	if err != nil || ak == nil {
		if anthropicErr {
			writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "Invalid or disabled API key.")
		} else {
			writeErrorWithCode(w, http.StatusUnauthorized, "Invalid or disabled API key.", "authentication_error", "invalid_access_key")
		}
		return nil, false
	}
	return ak, true
}

func (p *pipeline) isAllowedRouteModel(ak *domain.ProxyAccessKey, modelName string) bool {
	if ak == nil || strings.TrimSpace(ak.AllowedRouteNames) == "" || strings.TrimSpace(ak.AllowedRouteNames) == "[]" {
		return true
	}
	var arr []string
	if err := json.Unmarshal([]byte(ak.AllowedRouteNames), &arr); err != nil {
		// 非空但损坏的路由白名单 JSON 必须 fail-closed（拒绝），防止退化为全放行。
		return false
	}
	if len(arr) == 0 {
		return true
	}
	target := strings.ToLower(strings.TrimSpace(modelName))
	for _, s := range arr {
		if strings.ToLower(strings.TrimSpace(s)) == target {
			return true
		}
	}
	return false
}

func (p *pipeline) checkAllowedRouteModel(w http.ResponseWriter, ak *domain.ProxyAccessKey, modelName string, anthropicErr bool) bool {
	if p.isAllowedRouteModel(ak, modelName) {
		return true
	}
	msg := fmt.Sprintf("API key is not permitted to access model %q.", modelName)
	if w != nil {
		if anthropicErr {
			writeAnthropicError(w, http.StatusForbidden, "permission_error", msg)
		} else {
			writeErrorWithCode(w, http.StatusForbidden, msg, "permission_error", "route_forbidden")
		}
	}
	return false
}

// execute 统一路由展开、候选排序、故障转移、流/非流协议转换与遥测落库。
func (p *pipeline) execute(ctx context.Context, w http.ResponseWriter, r *http.Request, ak *domain.ProxyAccessKey, req *inboundRequest) (bool, *proxycore.ForwardResult, *ReferenceGuardError) {
	started := time.Now()
	reqID := newUUIDv7String()
	var hc *pluginsdk.HookContext
	var enteredHooks []pluginsdk.ProxyLifecycleHook
	outcome := &pluginsdk.RequestOutcome{}

	if p.d.PipelineHooks != nil {
		if hooks := p.d.PipelineHooks(); len(hooks) > 0 {
			hc = &pluginsdk.HookContext{
				RequestID: reqID,
				StartedAt: started.UTC(),
				Values:    make(map[string]any, 6),
				ValuesMu:  &sync.Mutex{},
				AccessKey: &pluginsdk.AccessKeyInfo{
					ID:                ak.Id,
					Name:              ak.KeyName,
					AllowedRouteNames: parseAllowedSlice(ak.AllowedRouteNames),
				},
				Envelope: &pluginsdk.ProxyRequestEnvelope{
					RequestID:       reqID,
					AccessKeyID:     ak.Id,
					AccessKeyName:   ak.KeyName,
					ClientProtocol:  pluginsdk.ProtocolKind(req.ClientProtocol),
					RequestPath:     requestPathForTrace(r, req),
					Model:           req.ModelName,
					Stream:          req.EnableStreaming,
					ReasoningEffort: req.ReasoningEffort,
					Source:          proxycore.SanitizeSource(req.Source),
					RawBody:         req.RawBody,
					Headers:         r.Header,
					RemoteAddr:      clientIPOnly(r.RemoteAddr),
					IsWebSocket:     req.EmitWSFrame != nil,
					SessionSeed:     req.SessionSeed,
				},
			}
			for _, h := range hooks {
				dec, gwErr := h.OnRequestReceived(ctx, hc)
				if dec == pluginsdk.DecisionAbort {
					status := http.StatusBadRequest
					code, msg := "hook_aborted", "request aborted"
					if gwErr != nil {
						if gwErr.StatusCode > 0 {
							status = gwErr.StatusCode
						}
						if gwErr.Code != "" {
							code = gwErr.Code
						}
						if gwErr.Message != "" {
							msg = gwErr.Message
						}
					}
					outcome.StatusCode = status
					outcome.ErrorMessage = msg
					outcome.DurationMs = time.Since(started).Milliseconds()
					for _, prev := range enteredHooks {
						prev.OnRequestFinished(ctx, hc, outcome)
					}
					p.writeReqError(w, r, req, status, code, msg, &code)
					return false, &proxycore.ForwardResult{StatusCode: status, ErrorMessage: msg}, nil
				}
				enteredHooks = append(enteredHooks, h)
			}
			// 允许前置生命周期钩子（如网关透明自动识图桥接）改写请求体并透传给后续路由与协议转换。
			if len(hc.Envelope.RawBody) > 0 {
				req.RawBody = hc.Envelope.RawBody
			}
			if wrapFn, ok := hc.Values["http_writer_wrap"].(func(http.ResponseWriter) (http.ResponseWriter, func())); ok && wrapFn != nil && w != nil && req.EmitWSFrame == nil {
				wrappedW, stopWrap := wrapFn(w)
				w = wrappedW
				defer stopWrap()
			}
			defer func() {
				outcome.DurationMs = time.Since(started).Milliseconds()
				for _, h := range enteredHooks {
					h.OnRequestFinished(ctx, hc, outcome)
				}
			}()
		}
	}

	rt := p.loadRuntimeSettings(ctx)
	routes, err := p.d.Cache.GetRouteTargets(ctx, req.ModelName)
	if err != nil {
		outcome.StatusCode = http.StatusInternalServerError
		outcome.ErrorMessage = "Failed to resolve routes: " + err.Error()
		p.writeReqError(w, r, req, http.StatusInternalServerError, "server_error", outcome.ErrorMessage, nil)
		return false, nil, nil
	}

	now := time.Now()
	available := filterAvailableRoutes(routes, now)
	if len(available) == 0 {
		msg := fmt.Sprintf("No available route found for model %q.", req.ModelName)
		code := "no_available_route"
		outcome.StatusCode = http.StatusForbidden
		outcome.ErrorMessage = msg
		p.writeReqError(w, r, req, http.StatusForbidden, "permission_error", msg, &code)
		return false, nil, nil
	}
	if req.Restriction != nil && strings.EqualFold(req.ClientProtocol, "Responses") {
		available = p.restrictReferenceRoutes(ctx, available, req.ClientProtocol, req.Restriction)
		if len(available) == 0 {
			refErr := &ReferenceGuardError{
				Code:    "reference_owner_mismatch",
				Message: "The reference owner is not available in the authorized route.",
			}
			outcome.StatusCode = refErr.HTTPStatus()
			outcome.ErrorMessage = refErr.Error()
			if len(enteredHooks) == 0 {
				p.recordGatewayRejection(ctx, r, reqID, req.ClientProtocol, req.ModelName, req.RawBody, refErr.HTTPStatus(), refErr.Code, "")
			}
			p.writeAttemptFailure(w, r, req, nil, refErr)
			return false, nil, refErr
		}
	}
	if len(req.UnknownFamilies) > 0 && strings.EqualFold(req.ClientProtocol, "Responses") {
		if !HasNativeResponsesRoute(available) {
			if itemType, hasTrulyUnknown := firstTrulyUnknownItemType(req.UnknownFamilies); hasTrulyUnknown {
				slog.Warn("Responses unknown item family cannot be converted",
					"model", req.ModelName, "families", FormatUnknownFamilies(req.UnknownFamilies))
				refErr := &ReferenceGuardError{
					Code:       "unsupported_item_type_for_conversion",
					Message:    fmt.Sprintf("请求包含协议转换不支持的条目类型 %q：当前可用站点均不支持 Responses 原生转发。请为该模型配置 Responses 原生站点后重试。", itemType),
					Diagnostic: "item_type=" + itemType,
				}
				outcome.StatusCode = refErr.HTTPStatus()
				outcome.ErrorMessage = refErr.Error()
				protoLabel := req.ClientProtocol
				if req.EmitWSFrame != nil {
					protoLabel = "ResponsesWebSocket"
				}
				if len(enteredHooks) == 0 {
					p.recordGatewayRejection(ctx, r, reqID, protoLabel, req.ModelName, req.RawBody, refErr.HTTPStatus(), refErr.Code, refErr.Diagnostic)
				}
				p.writeAttemptFailure(w, r, req, nil, refErr)
				return false, nil, refErr
			}
		}
		available = PreferNativeResponsesRoutes(available, req.UnknownFamilies)
	}

	convSeed := firstNonEmptyStr(proxycore.TryResolveConversationKey(r, req.ModelName, req.RawBody), req.SessionSeed)
	convKey := ""
	if rt.SessionAffinityEnabled && p.d.Policy != nil && p.d.Policy.Affinity != nil && convSeed != "" {
		convKey = ak.Id + ":" + req.ClientProtocol + ":" + convSeed
	}

	var ordered []*metadata.RouteTarget
	if p.d.Policy != nil {
		ordered = p.d.Policy.PreorderCandidates(ctx, available, rt.RouteQuotaOrderingEnabled, convKey)
	} else {
		ordered = available
	}

	tracker := proxycore.NewAttemptTracker(ordered)
	var capturedSession any
	if p.d.SessionGuard != nil {
		capturedSession = p.d.SessionGuard.Capture(ak.Id, r.Header, req.RawBody, convSeed)
	}

	attemptIdx := 0
	var lastRes *proxycore.ForwardResult
	var lastRefFault *ReferenceGuardError

	for i, cand := range ordered {
		if ctx.Err() != nil {
			outcome.Canceled = true
			if outcome.ErrorMessage == "" {
				outcome.ErrorMessage = ctx.Err().Error()
			}
			return false, &proxycore.ForwardResult{IsCanceled: true, ErrorMessage: ctx.Err().Error()}, nil
		}
		if !tracker.CanAttempt(cand) {
			continue
		}
		if p.d.Circuits != nil && p.d.Circuits.IsBlocked(cand.CircuitKey) {
			continue
		}

		actualProto := cand.ResolveProtocolForClient(req.ClientProtocol)

		if req.IsEmbeddings && !strings.EqualFold(actualProto, "OpenAI") {
			continue
		}
		if strings.EqualFold(req.ClientProtocol, "Responses") && reqHasPreviousResponseID(req.RawBody) &&
			(!strings.EqualFold(actualProto, "Responses") || protocore.IsCodexTarget(cand.BaseUrl)) {
			continue
		}

		// 若请求带有上游引用约束，严格校验 candidate owner + namespace。
		var ownerProvider, ownerAccount string
		var ownerKeyGen *string
		if strings.EqualFold(req.ClientProtocol, "Responses") {
			var oerr error
			ownerProvider, ownerAccount, ownerKeyGen, oerr = p.resolveReferenceOwner(ctx, cand)
			if req.Restriction != nil {
				if oerr != nil || ownerProvider != req.Restriction.OwnerProviderKey ||
					ownerAccount != req.Restriction.OwnerAccountID ||
					(p.d.RefGuard != nil && p.d.RefGuard.Namespace(actualProto, cand.BaseUrl) != req.Restriction.UpstreamNamespace) {
					continue
				}
			}
		}

		// 协议与引用归属检查全部通过后再认领候选，避免不兼容候选污染去重指纹。
		if !tracker.TryStart(cand) {
			continue
		}

		attemptIdx++
		hasMoreAfter := hasRemainingCandidate(ordered[i+1:], tracker, p.d.Circuits)

		res, canFallback, refFault, completedID, completedOut, bytesWritten := p.runSingleAttempt(
			ctx, w, r, ak, req, rt, cand, actualProto, reqID, attemptIdx, hasMoreAfter,
			capturedSession, ownerProvider, ownerAccount, ownerKeyGen, convKey, hc, enteredHooks,
		)
		applyAttemptToOutcome(outcome, attemptIdx, res)

		if res != nil && res.Success {
			outcome.Success = true
			if outcome.StatusCode == 0 {
				outcome.StatusCode = http.StatusOK
			}
			if req.OnTurnSuccess != nil {
				var lastOwner *ReferenceRestriction
				if p.d.RefGuard != nil && ownerProvider != "" && ownerAccount != "" {
					lastOwner = &ReferenceRestriction{
						OwnerProviderKey:  ownerProvider,
						OwnerAccountID:    ownerAccount,
						UpstreamNamespace: p.d.RefGuard.Namespace(actualProto, cand.BaseUrl),
					}
				}
				req.OnTurnSuccess(completedID, completedOut, cand, actualProto, lastOwner)
			}
			return true, res, nil
		}
		if res != nil && res.IsCanceled {
			outcome.Canceled = true
			return false, res, nil
		}
		if res != nil {
			lastRes = res
		}
		if refFault != nil {
			lastRefFault = refFault
		}

		// 若已写首字节、发生客户端错误阻断或引用守卫故障且无权回退，立刻终止。
		strictBlocked := res != nil && proxycore.ClientErrorBlocksFallback(rt.StrictClientErrorFallbackEnabled, res.StatusCode, firstNonEmptyStr(string(res.Body), res.ErrorMessage))
		if bytesWritten > 0 || !canFallback || strictBlocked {
			if lastRefFault != nil && outcome.ErrorMessage == "" {
				outcome.ErrorMessage = lastRefFault.Error()
			}
			if bytesWritten > 0 && w != nil && req.EmitWSFrame == nil {
				return false, lastRes, lastRefFault
			}
			p.writeAttemptFailure(w, r, req, lastRes, lastRefFault)
			return false, lastRes, lastRefFault
		}
	}

	if lastRefFault != nil && outcome.ErrorMessage == "" {
		outcome.ErrorMessage = lastRefFault.Error()
	}
	if outcome.StatusCode == 0 {
		outcome.StatusCode = http.StatusBadGateway
	}
	p.writeAttemptFailure(w, r, req, lastRes, lastRefFault)
	return false, lastRes, lastRefFault
}

func (p *pipeline) runSingleAttempt(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	ak *domain.ProxyAccessKey,
	req *inboundRequest,
	rt *domain.SystemRuntimeSettings,
	cand *metadata.RouteTarget,
	actualProto string,
	reqID string,
	attemptIdx int,
	hasMoreAfter bool,
	capturedSession any,
	ownerProvider, ownerAccount string,
	ownerKeyGen *string,
	convKey string,
	hc *pluginsdk.HookContext,
	enteredHooks []pluginsdk.ProxyLifecycleHook,
) (res *proxycore.ForwardResult, canFallback bool, refFault *ReferenceGuardError, completedID string, completedOut string, bytesWritten int64) {
	// 并发限流控制
	if p.d.Concurrency != nil && cand.MaxConcurrency > 0 {
		mode := proxycore.AcquireMode(rt.ConcurrencyMode)
		queueTimeout := time.Duration(maxInt(rt.ConcurrencyQueueTimeoutSeconds, 1)) * time.Second
		limitKey := cand.SiteId + "|" + cand.SiteKeyId + "|" + cand.SiteModelName
		slot := p.d.Concurrency.Acquire(ctx, limitKey, cand.MaxConcurrency, mode, queueTimeout)
		if !slot.Acquired {
			failRes := &proxycore.ForwardResult{
				StatusCode:   http.StatusTooManyRequests,
				ErrorMessage: "model concurrency limit reached",
			}
			p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, false, req.EnableStreaming, req.RawBody, req.IncomingHeaders, "", "", "application/json", failRes)
			return failRes, true, nil, "", "", 0
		}
		defer slot.Release()
	}

	// 发送边界凭据校验
	apiKey := cand.ApiKey
	var oauthLease *OAuthLease
	oauthReleased := false
	releaseOAuthLease := func() {
		if oauthReleased || oauthLease == nil || oauthLease.Release == nil {
			return
		}
		oauthReleased = true
		oauthLease.Release()
	}
	defer releaseOAuthLease()
	if p.d.OAuth != nil {
		lease, lerr := p.d.OAuth.ResolveCredential(ctx, cand)
		if lerr != nil {
			if isRequestCanceledErr(ctx, lerr) {
				cancelRes := &proxycore.ForwardResult{
					IsCanceled:   true,
					ErrorMessage: lerr.Error(),
				}
				convertedAttempt := !strings.EqualFold(req.ClientProtocol, actualProto)
				p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, false, convertedAttempt, cancelRes)
				p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, convertedAttempt, req.EnableStreaming, req.RawBody, req.IncomingHeaders, "", "", "application/json", cancelRes)
				return cancelRes, false, nil, "", "", 0
			}
			failRes := &proxycore.ForwardResult{
				StatusCode:   http.StatusBadGateway,
				ErrorMessage: "forward_credential_invalid: " + lerr.Error(),
			}
			convertedAttempt := !strings.EqualFold(req.ClientProtocol, actualProto)
			p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, hasMoreAfter, convertedAttempt, failRes)
			p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, convertedAttempt, req.EnableStreaming, req.RawBody, req.IncomingHeaders, "", "", "application/json", failRes)
			return failRes, true, nil, "", "", 0
		}
		if lease != nil {
			oauthLease = lease
			if lease.APIKey != "" {
				apiKey = lease.APIKey
			}
		}
	}

	// 出口网络解析（Fail-Closed，不得静音回退直连；在凭据门内读取以对齐 .NET StartForwardAsync）
	var egressClient *http.Client
	if p.d.Egress != nil {
		eg, egErr := p.d.Egress.ResolveForForward(ctx, cand, "proxy")
		if egErr != nil {
			releaseOAuthLease()
			if isRequestCanceledErr(ctx, egErr) {
				cancelRes := &proxycore.ForwardResult{
					IsCanceled:   true,
					ErrorMessage: egErr.Error(),
				}
				convertedAttempt := !strings.EqualFold(req.ClientProtocol, actualProto)
				p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, false, convertedAttempt, cancelRes)
				p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, convertedAttempt, req.EnableStreaming, req.RawBody, req.IncomingHeaders, "", "", "application/json", cancelRes)
				return cancelRes, false, nil, "", "", 0
			}
			failRes := &proxycore.ForwardResult{
				StatusCode:   http.StatusBadGateway,
				ErrorMessage: "egress policy failed: " + egErr.Error(),
			}
			convertedAttempt := !strings.EqualFold(req.ClientProtocol, actualProto)
			p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, hasMoreAfter, convertedAttempt, failRes)
			p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, convertedAttempt, req.EnableStreaming, req.RawBody, req.IncomingHeaders, "", "", "application/json", failRes)
			if p.d.Policy != nil {
				p.d.Policy.RecordFailure(ctx, cand, failRes.StatusCode, failRes.ErrorMessage, 0, rt.TieredRouteCooldownEnabled)
			}
			return failRes, true, nil, "", "", 0
		}
		egressClient = eg.Client
		if eg.Release != nil {
			defer eg.Release()
		}
	}
	// 凭据与出口策略均已读取完毕，在发起上游网络 I/O 前立即释放 device-oauth 门锁，
	// 避免长流式请求串行阻塞并发请求，并防止上游 401 回调 RefreshForAccount 时重入自死锁。
	releaseOAuthLease()

	isPassthrough := strings.EqualFold(req.ClientProtocol, actualProto)
	summarizeCompact := (req.IsCompact || req.HasCompactTrig) && !isPassthrough
	compactAsStream := req.EnableStreaming && summarizeCompact && !req.IsCompact && req.EmitWSFrame == nil

	extraCompat := p.declarativeCompatFor(cand, req.ModelName)
	preparedBody, virtBody, virtSession, targetPath, _, bridgeMode, prepErr := prepareCandidateRequest(
		req.ClientProtocol, actualProto, req.RawBody, cand,
		req.EnableStreaming && !summarizeCompact && !(req.IsCompact && isPassthrough),
		req.ReasoningEffort, req.IsEmbeddings, req.IsCompletions,
		req.IsCompact, summarizeCompact, false, req.IncomingHeaders, req.Source, p.d.HeaderProfiles, p.d.Converters, extraCompat...,
	)
	if prepErr != nil {
		failRes := &proxycore.ForwardResult{
			StatusCode:   http.StatusBadRequest,
			ErrorMessage: "protocol conversion failed: " + prepErr.Error(),
		}
		p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, hasMoreAfter, bridgeMode, failRes)
		p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, bridgeMode, req.EnableStreaming, req.RawBody, req.IncomingHeaders, "", "", "application/json", failRes)
		return failRes, true, nil, "", "", 0
	}

	isAntigravity := isGoogleManagedTarget(cand.BaseUrl, cand.ManagedSource)
	headers, herr := resolveCandidateHeaders(cand, actualProto, isAntigravity, req.IncomingHeaders, p.d.HeaderProfiles, preparedBody)
	if herr != nil {
		failRes := &proxycore.ForwardResult{
			StatusCode:   http.StatusBadRequest,
			ErrorMessage: "candidate header invalid: " + herr.Error(),
		}
		p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, hasMoreAfter, bridgeMode, failRes)
		p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, bridgeMode, req.EnableStreaming, preparedBody, req.IncomingHeaders, "", "", "application/json", failRes)
		return failRes, true, nil, "", "", 0
	}
	if strings.EqualFold(actualProto, "Responses") && protocore.IsCodexTarget(cand.BaseUrl) && hasCodexResponsesLiteHeader(headers) {
		preparedBody = protocore.EnsureCodexResponsesLiteParallelToolCallsFalse(preparedBody)
	}

	// 会话隔离重映射
	if p.d.SessionGuard != nil && capturedSession != nil {
		var serr error
		preparedBody, headers, serr = p.d.SessionGuard.Apply(ctx, capturedSession, cand, actualProto, isAntigravity, preparedBody, headers)
		if serr != nil {
			failRes := &proxycore.ForwardResult{
				StatusCode:   http.StatusBadRequest,
				ErrorMessage: "session isolation failed: " + serr.Error(),
			}
			p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, hasMoreAfter, bridgeMode, failRes)
			p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, bridgeMode, req.EnableStreaming, preparedBody, headers, "", "", "application/json", failRes)
			return failRes, true, nil, "", "", 0
		}
	}

	reqTimeoutSec := resolveRequestTimeoutSeconds(rt)
	idleTimeoutSec := resolveStreamIdleTimeoutSeconds(rt)

	if hc != nil && len(enteredHooks) > 0 {
		upReq := &pluginsdk.UpstreamSendRequest{
			Method:  http.MethodPost,
			URL:     strings.TrimRight(cand.BaseUrl, "/") + "/" + strings.TrimLeft(targetPath, "/"),
			Header:  headers.Clone(),
			Body:    preparedBody,
			Timeout: time.Duration(reqTimeoutSec) * time.Second,
			Values: map[string]any{
				"targetSiteId":     cand.SiteId,
				"targetSiteName":   cand.SiteName,
				"attemptedModel":   cand.UpstreamModelName,
				"targetBaseUrl":    cand.BaseUrl,
				"upstreamProtocol": actualProto,
				"forwardingMode":   forwardingModeOf(bridgeMode),
			},
		}
		for _, h := range enteredHooks {
			if dec, gwErr := h.BeforeUpstreamSend(ctx, hc, upReq); dec == pluginsdk.DecisionAbort {
				msg := "upstream send aborted by hook"
				code := http.StatusBadRequest
				if gwErr != nil {
					if gwErr.StatusCode > 0 {
						code = gwErr.StatusCode
					}
					if gwErr.Message != "" {
						msg = gwErr.Message
					}
				}
				abortRes := &proxycore.ForwardResult{StatusCode: code, ErrorMessage: msg}
				p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, bridgeMode, req.EnableStreaming, preparedBody, headers, "", "", "application/json", abortRes)
				return abortRes, true, nil, "", "", 0
			}
		}
		preparedBody = upReq.Body
		if upReq.Header != nil {
			headers = upReq.Header
		}
	}

	fwdReq := &proxycore.ForwardRequest{
		TargetBaseURL:            cand.BaseUrl,
		EndpointPathMode:         cand.EndpointPathMode,
		TargetPath:               targetPath,
		TargetAPIKey:             apiKey,
		ProtocolType:             actualProto,
		TargetModelName:          cand.SiteModelName,
		RequestBody:              req.RawBody,
		PreparedRequestBody:      preparedBody,
		EnableStreaming:          req.EnableStreaming && !req.IsCompact && !summarizeCompact,
		RequestTimeoutSeconds:    reqTimeoutSec,
		RetryCount:               maxInt(rt.ProxyRetryCount, 0),
		RateLimitRetryCount:      maxInt(rt.RateLimitRetryCount, 0),
		ForwardHeaders:           headers,
		ManagedSource:            cand.ManagedSource,
		IsGoogleAccount:          isAntigravity,
		StreamIdleTimeoutSeconds: idleTimeoutSec,
		Client:                   egressClient,
	}
	if oauthLease != nil {
		if oauthLease.RefreshToken != nil {
			fwdReq.RefreshAPIKeyEx = func(oldKey string) (string, bool, error) {
				return oauthLease.RefreshToken(ctx, oldKey)
			}
		}
		if oauthLease.InvalidateSnapshot != nil {
			fwdReq.InvalidateCredential = func(oldKey string) {
				oauthLease.InvalidateSnapshot(ctx, oldKey)
			}
		}
		if oauthLease.DisableAccount != nil {
			fwdReq.DisableCredential = func() {
				oauthLease.DisableAccount(ctx, "upstream_403_forbidden", apiKey)
			}
		}
	}

	var commitCtx *ReferenceCommitContext
	if p.d.RefGuard != nil && strings.EqualFold(req.ClientProtocol, "Responses") && ownerProvider != "" && ownerAccount != "" {
		commitCtx = &ReferenceCommitContext{
			ClientScope:        ak.Id,
			OwnerProviderKey:   ownerProvider,
			OwnerAccountID:     ownerAccount,
			UpstreamNamespace:  p.d.RefGuard.Namespace(actualProto, cand.BaseUrl),
			OwnerKeyGeneration: ownerKeyGen,
			Restriction:        req.Restriction,
		}
	}

	// 流式客户端路径（当 client要求 stream=true 且并非仅输出单条 compact JSON）
	if req.EnableStreaming && !req.IsCompact && !summarizeCompact {
		captureBodies := shouldCaptureBodies(hc)
		loopDetection, extendedHeadBuffer := readEnhancementStreamFlags(hc)
		sRes, sFB, sRef, sID, sOut, sBytes, upBody, cliBody := p.executeStreamingAttempt(
			ctx, w, r, ak, req, rt, cand, actualProto, reqID, attemptIdx, hasMoreAfter,
			fwdReq, bridgeMode, commitCtx, convKey, captureBodies, loopDetection, extendedHeadBuffer, virtBody, virtSession,
		)
		ct := "text/event-stream"
		if sRes != nil && !sRes.Success && sBytes == 0 && len(sRes.Body) > 0 {
			ct = "application/json"
		}
		p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, bridgeMode, true, preparedBody, headers, upBody, cliBody, ct, sRes)
		return sRes, sFB, sRef, sID, sOut, sBytes
	}

	// 非流式（含 Compact 摘要重试与本地兜底）
	fwdRes := p.d.Forwarder.Forward(ctx, fwdReq)
	compactCanRetry := (req.IsCompact || req.HasCompactTrig) && req.Restriction == nil &&
		(p.d.Converters == nil || p.d.Converters.Compact == nil || !p.d.Converters.Compact.ContainsOpaqueCompact(req.RawBody)) &&
		!hasPreviousResponseOrConv(req.RawBody)

	adaptedBody, ok, errMsg := adaptNonStreamResponse(req.ClientProtocol, actualProto, fwdRes, virtBody, cand, req.IsCompletions, summarizeCompact, p.d.Converters, virtSession)
	if !ok && fwdRes != nil && fwdRes.Success {
		fwdRes.Success = false
		fwdRes.ErrorMessage = errMsg
	}

	retryShape := isCompactShapeFailure(fwdRes)
	compactRetried := false
	if compactCanRetry && fwdRes != nil && !fwdRes.IsCanceled && !fwdRes.Success && (retryShape || summarizeCompact && fwdRes.StatusCode >= 200 && fwdRes.StatusCode < 300) {
		compactRetried = true
		summarizeCompact = true
		plainPrep, plainVirtBody, _, plainPath, _, _, plainErr := prepareCandidateRequest(
			req.ClientProtocol, actualProto, req.RawBody, cand,
			false, req.ReasoningEffort, false, false, true, true, true, req.IncomingHeaders, req.Source, p.d.HeaderProfiles, p.d.Converters, extraCompat...,
		)
		if plainErr != nil {
			p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, hasMoreAfter, bridgeMode, fwdRes)
			p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, bridgeMode, false, fwdReq.PreparedRequestBody, headers, string(fwdRes.Body), string(adaptedBody), "application/json", fwdRes)
			return fwdRes, true, nil, "", "", 0
		}
		if p.d.SessionGuard != nil && capturedSession != nil {
			if isoBody, isoHdrs, serr := p.d.SessionGuard.Apply(ctx, capturedSession, cand, actualProto, isAntigravity, plainPrep, headers); serr == nil {
				plainPrep = isoBody
				fwdReq.ForwardHeaders = isoHdrs
			}
		}
		fwdReq.PreparedRequestBody = plainPrep
		fwdReq.TargetPath = plainPath
		fwdReq.EnableStreaming = false
		fwdRes = p.d.Forwarder.Forward(ctx, fwdReq)
		adaptedBody, ok, errMsg = adaptNonStreamResponse(req.ClientProtocol, actualProto, fwdRes, plainVirtBody, cand, req.IsCompletions, true, p.d.Converters, nil)
		if !ok && fwdRes != nil && fwdRes.Success {
			fwdRes.Success = false
			fwdRes.ErrorMessage = errMsg
		}
	}

	if compactCanRetry && fwdRes != nil && !fwdRes.Success && !fwdRes.IsCanceled &&
		(retryShape || (compactRetried && fwdRes.StatusCode >= 200 && fwdRes.StatusCode < 300)) &&
		fwdRes.StatusCode != 401 && fwdRes.StatusCode != 403 && fwdRes.StatusCode != 429 &&
		p.d.Converters != nil && p.d.Converters.Compact != nil && p.d.Converters.Compact.BuildLocalCompactResp != nil {
		if localBody, err := p.d.Converters.Compact.BuildLocalCompactResp(req.RawBody); err == nil && len(localBody) > 0 {
			adaptedBody = localBody
			fwdRes.Success = true
			fwdRes.StatusCode = http.StatusOK
			fwdRes.ErrorMessage = ""
			summarizeCompact = true
			isPassthrough = false
		}
	}

	if fwdRes.IsCanceled {
		p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, false, bridgeMode, fwdRes)
		p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, bridgeMode, false, fwdReq.PreparedRequestBody, headers, string(fwdRes.Body), string(adaptedBody), "application/json", fwdRes)
		return fwdRes, false, nil, "", "", 0
	}

	if fwdRes.Success && commitCtx != nil && p.d.RefGuard != nil {
		if rerr := p.d.RefGuard.CommitOutput(ctx, *commitCtx, string(adaptedBody), isPassthrough && !summarizeCompact); rerr != nil {
			fwdRes.Success = false
			fwdRes.StatusCode = rerr.HTTPStatus()
			fwdRes.ErrorMessage = rerr.Error()
			p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, hasMoreAfter, bridgeMode, fwdRes)
			p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, bridgeMode, false, fwdReq.PreparedRequestBody, headers, string(fwdRes.Body), string(adaptedBody), "application/json", fwdRes)
			return fwdRes, true, rerr, "", "", 0
		}
		completedID, completedOut = extractCompletedFieldsFromJSON(adaptedBody)
	}

	strictBlocked := !fwdRes.Success && proxycore.ClientErrorBlocksFallback(rt.StrictClientErrorFallbackEnabled, fwdRes.StatusCode, firstNonEmptyStr(string(fwdRes.Body), fwdRes.ErrorMessage))
	canFB := !fwdRes.Success && hasMoreAfter && !strictBlocked
	p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, canFB, bridgeMode, fwdRes)
	upstreamSnap := string(fwdRes.Body)
	clientSnap := string(adaptedBody)
	if !fwdRes.Success && len(fwdRes.Body) > 0 {
		clientSnap = upstreamSnap
	}
	p.notifyAttemptHooks(ctx, hc, enteredHooks, cand, actualProto, bridgeMode, false, fwdReq.PreparedRequestBody, headers, upstreamSnap, clientSnap, "application/json", fwdRes)

	if fwdRes.Success {
		if p.d.Circuits != nil {
			p.d.Circuits.Succeed(cand.CircuitKey)
		}
		if p.d.Policy != nil && p.d.Policy.Affinity != nil && convKey != "" {
			p.d.Policy.Affinity.RecordSuccess(convKey, cand.CircuitKey)
		}
		if (compactAsStream || (req.EmitWSFrame != nil && summarizeCompact)) &&
			p.d.Converters != nil && p.d.Converters.Compact != nil && p.d.Converters.Compact.CompactResponseAsSse != nil {
			if sseBytes, err := p.d.Converters.Compact.CompactResponseAsSse(adaptedBody); err == nil && len(sseBytes) > 0 {
				if req.EmitWSFrame != nil {
					for _, frame := range extractWebSocketPayloadsFromSSE(string(sseBytes)) {
						_ = req.EmitWSFrame(frame)
					}
				} else {
					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					w.Header().Set("Cache-Control", "no-cache")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(sseBytes)
				}
				return fwdRes, false, nil, completedID, completedOut, int64(len(sseBytes))
			}
		}
		if req.EmitWSFrame != nil {
			frames := extractWebSocketPayloadsFromSSE(string(adaptedBody))
			if len(frames) == 0 && strings.TrimSpace(string(adaptedBody)) != "" {
				var respObj map[string]any
				if json.Unmarshal(adaptedBody, &respObj) == nil && respObj != nil {
					if wrapped, werr := json.Marshal(map[string]any{
						"type":     "response.completed",
						"response": respObj,
					}); werr == nil {
						frames = []string{string(wrapped)}
					}
				}
			}
			for _, frame := range frames {
				_ = req.EmitWSFrame(frame)
			}
			return fwdRes, false, nil, completedID, completedOut, int64(len(adaptedBody))
		}
		w.Header().Set("Content-Type", "application/json")
		status := fwdRes.StatusCode
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write(adaptedBody)
		return fwdRes, false, nil, completedID, completedOut, int64(len(adaptedBody))
	}

	if !strictBlocked && p.d.Policy != nil {
		p.d.Policy.RecordFailure(ctx, cand, fwdRes.StatusCode, firstNonEmptyStr(string(fwdRes.Body), fwdRes.ErrorMessage), fwdRes.RetryAfterSeconds, rt.TieredRouteCooldownEnabled)
	}
	return fwdRes, canFB, nil, "", "", 0
}

func readEnhancementStreamFlags(hc *pluginsdk.HookContext) (loopDetection, extendedHeadBuffer bool) {
	if hc == nil || hc.Values == nil {
		return false, false
	}
	if v, ok := hc.Values["gateway.enhancements.loop_detection"].(bool); ok {
		loopDetection = v
	}
	if v, ok := hc.Values["gateway.enhancements.extended_head_buffer"].(bool); ok {
		extendedHeadBuffer = v
	}
	return loopDetection, extendedHeadBuffer
}

func (p *pipeline) executeStreamingAttempt(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	ak *domain.ProxyAccessKey,
	req *inboundRequest,
	rt *domain.SystemRuntimeSettings,
	cand *metadata.RouteTarget,
	actualProto string,
	reqID string,
	attemptIdx int,
	hasMoreAfter bool,
	fwdReq *proxycore.ForwardRequest,
	bridgeMode bool,
	commitCtx *ReferenceCommitContext,
	convKey string,
	captureBodies bool,
	loopDetection bool,
	extendedHeadBuffer bool,
	virtBody []byte,
	virtSession *virtualizer.Session,
) (*proxycore.ForwardResult, bool, *ReferenceGuardError, string, string, int64, string, string) {
	started := time.Now()
	resp, connectFail, _ := p.d.Forwarder.SendWithRetry(ctx, fwdReq)
	if resp == nil {
		if connectFail == nil {
			connectFail = &proxycore.ForwardResult{StatusCode: http.StatusBadGateway, ErrorMessage: "upstream connect failed"}
		}
		errBody := string(connectFail.Body)
		if connectFail.IsCanceled {
			p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, false, bridgeMode, connectFail)
			return connectFail, false, nil, "", "", 0, errBody, errBody
		}
		strictBlocked := proxycore.ClientErrorBlocksFallback(rt.StrictClientErrorFallbackEnabled, connectFail.StatusCode, firstNonEmptyStr(string(connectFail.Body), connectFail.ErrorMessage))
		canFB := hasMoreAfter && !strictBlocked
		p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, canFB, bridgeMode, connectFail)
		if !strictBlocked && p.d.Policy != nil {
			p.d.Policy.RecordFailure(ctx, cand, connectFail.StatusCode, firstNonEmptyStr(string(connectFail.Body), connectFail.ErrorMessage), connectFail.RetryAfterSeconds, rt.TieredRouteCooldownEnabled)
		}
		return connectFail, canFB, nil, "", "", 0, errBody, errBody
	}
	defer resp.Body.Close()

	idleTimeout := time.Duration(resolveStreamIdleTimeoutSeconds(rt)) * time.Second
	out := bridgeSSEStream(
		ctx, w, req.EmitWSFrame, resp, started,
		req.ClientProtocol, actualProto, cand.SiteModelName, virtBody,
		req.IsCompletions, rt.StreamHeadBufferEnabled, loopDetection, extendedHeadBuffer, idleTimeout,
		p.d.Converters, p.d.RefGuard, commitCtx, captureBodies, virtSession,
	)

	if out.Result.IsCanceled {
		p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, false, bridgeMode, &out.Result)
		return &out.Result, false, nil, "", "", out.BytesWritten, out.UpstreamResponseBody, out.ClientResponseBody
	}

	failStatus := out.Result.StatusCode
	if out.FailureStatusCode >= 400 {
		failStatus = out.FailureStatusCode
	}
	strictBlocked := !out.Result.Success && !out.ClientWriteFailed &&
		proxycore.ClientErrorBlocksFallback(rt.StrictClientErrorFallbackEnabled, failStatus, out.Result.ErrorMessage)
	canFB := !out.Result.Success && out.BytesWritten == 0 && out.CanFallback && hasMoreAfter && !strictBlocked && !out.ClientWriteFailed
	p.recordUsage(ak, req, cand, actualProto, reqID, attemptIdx, canFB, bridgeMode, &out.Result)

	if out.Result.Success {
		if p.d.Circuits != nil {
			p.d.Circuits.Succeed(cand.CircuitKey)
		}
		if p.d.Policy != nil && p.d.Policy.Affinity != nil && convKey != "" {
			p.d.Policy.Affinity.RecordSuccess(convKey, cand.CircuitKey)
		}
		return &out.Result, false, nil, out.CompletedID, out.CompletedOut, out.BytesWritten, out.UpstreamResponseBody, out.ClientResponseBody
	}

	if !out.ClientWriteFailed && !strictBlocked && p.d.Policy != nil {
		p.d.Policy.RecordFailure(ctx, cand, failStatus, out.Result.ErrorMessage, out.Result.RetryAfterSeconds, rt.TieredRouteCooldownEnabled)
	}
	return &out.Result, canFB, out.ReferenceFault, "", "", out.BytesWritten, out.UpstreamResponseBody, out.ClientResponseBody
}

func (p *pipeline) recordUsage(
	ak *domain.ProxyAccessKey,
	req *inboundRequest,
	cand *metadata.RouteTarget,
	actualProto string,
	reqID string,
	attemptIdx int,
	fallbackTriggered bool,
	bridgeMode bool,
	res *proxycore.ForwardResult,
) {
	if p.d.Telemetry == nil && p.d.TraceHook == nil {
		return
	}
	if res == nil {
		return
	}
	mode := "direct"
	if bridgeMode {
		mode = "bridge"
	}
	status := "fail"
	if res.IsCanceled {
		status = "canceled"
	} else if res.Success {
		status = "success"
	}
	var httpCode *int
	if res.StatusCode > 0 {
		code := res.StatusCode
		httpCode = &code
	}
	retryCount := attemptIdx
	if res.Success || res.IsCanceled {
		retryCount = maxInt(attemptIdx-1, 0)
	}
	entry := &domain.ProxyUsageLog{
		Id:                  newUUIDv7String(),
		RequestId:           reqID,
		AccessKeyId:         ak.Id,
		ProtocolType:        req.ClientProtocol,
		ForwardingMode:      &mode,
		RequestModel:        req.ModelName,
		AttemptedModel:      cand.UpstreamModelName,
		TargetSiteId:        cand.SiteId,
		Status:              status,
		Source:              proxycore.SanitizeSource(req.Source),
		RetryCount:          retryCount,
		RateLimitRetries:    res.RateLimitRetryCount,
		AttemptIndex:        attemptIdx,
		IsFinalResult:       res.Success || res.IsCanceled || !fallbackTriggered,
		FallbackTriggered:   fallbackTriggered && !res.Success && !res.IsCanceled,
		ErrorMessage:        errorMessageForLog(res),
		HttpStatusCode:      httpCode,
		InputTokens:         int(res.InputTokens),
		CachedTokens:        int(res.CachedTokens),
		OutputTokens:        int(res.OutputTokens),
		TotalTokens:         int(res.InputTokens + res.CachedTokens + res.OutputTokens),
		IsStreaming:         req.EnableStreaming,
		IsStreamInterrupted: res.IsStreamInterrupted,
		FirstTokenLatencyMs: int(res.FirstTokenMs),
		StreamDurationMs:    int(res.StreamDurationMs),
		TotalDurationMs:     int(res.TotalDurationMs),
		ReasoningEffort:     firstNonEmptyStr(cand.OverrideReasoningEffort, req.ReasoningEffort),
		RequestedAt:         domain.DbTime{Time: time.Now().UTC()},
	}
	if p.d.Telemetry != nil {
		p.d.Telemetry.Enqueue(entry)
	}
	if p.d.TraceHook != nil {
		p.d.TraceHook.OnUsageLog(entry)
	}
}

func (p *pipeline) resolveReferenceOwner(ctx context.Context, cand *metadata.RouteTarget) (string, string, *string, error) {
	if p.d.SessionGuard != nil {
		prov, acct, gen, err := p.d.SessionGuard.DeriveReferenceOwner(ctx, cand)
		if err != nil {
			return "", "", nil, err
		}
		if gen != "" {
			return prov, acct, &gen, nil
		}
		return prov, acct, nil, nil
	}
	if cand.AccountIdentity != nil {
		return cand.AccountIdentity.ProviderKey, cand.AccountIdentity.AccountID, nil, nil
	}
	return "site", cand.SiteId, nil, nil
}

func (p *pipeline) writeAttemptFailure(w http.ResponseWriter, r *http.Request, req *inboundRequest, res *proxycore.ForwardResult, refFault *ReferenceGuardError) {
	if refFault != nil {
		safeCode := SafeReferenceCode(refFault.Code)
		msg := refFault.Error()
		if safeCode == "unsupported_item_type_for_conversion" {
			msg = refFault.Message
		}
		p.writeReqError(w, r, req, refFault.HTTPStatus(), "invalid_request_error", msg, &safeCode)
		return
	}
	if res != nil && res.StatusCode >= 400 && len(res.Body) > 0 && req.EmitWSFrame == nil {
		if req.AnthropicErrFmt {
			msg := res.ErrorMessage
			if msg == "" {
				msg = string(res.Body)
			}
			writeAnthropicError(w, res.StatusCode, "api_error", msg)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(res.Body)
		return
	}
	status := http.StatusBadGateway
	msg := "All upstream routes failed."
	if res != nil {
		if res.StatusCode >= 400 {
			status = res.StatusCode
		}
		if res.ErrorMessage != "" {
			msg = res.ErrorMessage
		}
	}
	errType, errCode := classifyStandardGatewayError(status, msg, req.AnthropicErrFmt)
	p.writeReqError(w, r, req, status, errType, msg, errCode)
}

func classifyStandardGatewayError(status int, msg string, anthropicFmt bool) (string, *string) {
	if status == http.StatusTooManyRequests {
		if proxycore.LooksLikeQuotaExhaustion(msg) {
			code := "insufficient_quota"
			if anthropicFmt {
				return "rate_limit_error", &code
			}
			return "insufficient_quota", &code
		}
		code := "rate_limit_exceeded"
		return "rate_limit_error", &code
	}
	switch status {
	case http.StatusPaymentRequired:
		code := "insufficient_quota"
		return "insufficient_quota", &code
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "invalid_request_error", nil
	case http.StatusUnauthorized:
		return "authentication_error", nil
	case http.StatusForbidden:
		return "permission_error", nil
	case http.StatusNotFound:
		return "not_found_error", nil
	case http.StatusServiceUnavailable, 529:
		if anthropicFmt {
			return "overloaded_error", nil
		}
		return "service_unavailable_error", nil
	case http.StatusGatewayTimeout:
		code := "upstream_timeout"
		if anthropicFmt {
			return "api_error", &code
		}
		return "timeout_error", &code
	default:
		if anthropicFmt {
			return "api_error", nil
		}
		return "server_error", nil
	}
}

func (p *pipeline) writeReqError(w http.ResponseWriter, _ *http.Request, req *inboundRequest, status int, errType, msg string, code *string) {
	if req.EmitWSFrame != nil {
		return
	}
	if req.AnthropicErrFmt {
		writeAnthropicError(w, status, errType, msg)
		return
	}
	errObj := map[string]any{
		"message": msg,
		"type":    errType,
	}
	if code != nil && *code != "" {
		errObj["code"] = *code
	}
	writeJSON(w, status, map[string]any{"error": errObj})
}

func (p *pipeline) loadRuntimeSettings(ctx context.Context) *domain.SystemRuntimeSettings {
	if p.d.Cache != nil {
		if rt, err := p.d.Cache.GetRuntimeSettings(ctx); err == nil && rt != nil {
			return rt
		}
	}
	return &domain.SystemRuntimeSettings{
		ProxyRequestTimeoutSeconds:     60,
		ProxyRetryCount:                1,
		RateLimitRetryCount:            1,
		ProxyStreamIdleTimeoutSeconds:  0,
		ConcurrencyQueueTimeoutSeconds: 15,
		RouteQuotaOrderingEnabled:      true,
		SessionAffinityEnabled:         true,
		TieredRouteCooldownEnabled:     true,
		StreamHeadBufferEnabled:        true,
		ResponsesUnknownItemPolicy:     strPtr("warn"),
	}
}

func resolveRequestTimeoutSeconds(rt *domain.SystemRuntimeSettings) int {
	if rt != nil && rt.ProxyRequestTimeoutSeconds > 0 {
		return rt.ProxyRequestTimeoutSeconds
	}
	return 60
}

func resolveStreamIdleTimeoutSeconds(rt *domain.SystemRuntimeSettings) int {
	if rt != nil && rt.ProxyStreamIdleTimeoutSeconds > 0 {
		return rt.ProxyStreamIdleTimeoutSeconds
	}
	return resolveRequestTimeoutSeconds(rt)
}

// HasNativeResponsesRoute 判断是否存在支持 Responses 原生透传的路由。
func HasNativeResponsesRoute(routes []*metadata.RouteTarget) bool {
	for _, r := range routes {
		if r != nil && strings.EqualFold(r.ResolveProtocolForClient("Responses"), "Responses") {
			return true
		}
	}
	return false
}

// firstTrulyUnknownItemType 返回首个真正未知的条目类型（KnownType == false）；
// 若全部条目均为已知家族携带未来扩展字段（KnownType == true），则允许跨协议桥接转换。
func firstTrulyUnknownItemType(families []UnknownItemFamily) (string, bool) {
	for _, f := range families {
		if !f.KnownType {
			return f.Type, true
		}
	}
	return "", false
}

// PreferNativeResponsesRoutes 当存在未知条目家族时收敛到原生 Responses 路由（上游是协议权威）；
// 若无任何原生路由则原样保留，交由调用方返回 unsupported_item_type_for_conversion 精确错误。
func PreferNativeResponsesRoutes(routes []*metadata.RouteTarget, families []UnknownItemFamily) []*metadata.RouteTarget {
	if len(families) == 0 {
		return routes
	}
	native := make([]*metadata.RouteTarget, 0, len(routes))
	for _, r := range routes {
		if r != nil && strings.EqualFold(r.ResolveProtocolForClient("Responses"), "Responses") {
			native = append(native, r)
		}
	}
	if len(native) > 0 {
		return native
	}
	return routes
}

func (p *pipeline) restrictReferenceRoutes(ctx context.Context, routes []*metadata.RouteTarget, clientProto string, restriction *ReferenceRestriction) []*metadata.RouteTarget {
	if restriction == nil || len(routes) == 0 {
		return routes
	}
	out := make([]*metadata.RouteTarget, 0, len(routes))
	for _, cand := range routes {
		actualProto := cand.ResolveProtocolForClient(clientProto)
		ownerProvider, ownerAccount, _, err := p.resolveReferenceOwner(ctx, cand)
		if err != nil || ownerProvider != restriction.OwnerProviderKey || ownerAccount != restriction.OwnerAccountID {
			continue
		}
		if p.d.RefGuard != nil && p.d.RefGuard.Namespace(actualProto, cand.BaseUrl) != restriction.UpstreamNamespace {
			continue
		}
		out = append(out, cand)
	}
	return out
}

func (p *pipeline) recordUnknownItemsAdmitted(ctx context.Context, r *http.Request, reqID, clientProto, modelName string, rawBody []byte, families []UnknownItemFamily) {
	if p.d.GatewayDiag == nil || len(families) == 0 {
		return
	}
	var hdrs http.Header
	reqPath, remoteAddr, source := "/v1/responses", "", "proxy"
	if r != nil {
		hdrs = r.Header
		reqPath = r.URL.Path
		remoteAddr = r.RemoteAddr
		source = resolveSource(r)
	}
	p.d.GatewayDiag.OnUnknownItemsAdmitted(ctx, reqID, clientProto, source, reqPath, modelName, hdrs, rawBody, remoteAddr, families)
}

func (p *pipeline) recordGatewayRejection(ctx context.Context, r *http.Request, reqID, clientProto, modelName string, rawBody []byte, statusCode int, category, diagnostic string) {
	var hdrs http.Header
	reqPath, remoteAddr, source := "/v1/responses", "", "proxy"
	if r != nil {
		hdrs = r.Header
		if r.URL != nil && r.URL.Path != "" {
			reqPath = r.URL.Path
		}
		remoteAddr = r.RemoteAddr
		source = resolveSource(r)
	}
	slog.Warn("gateway rejected inbound request",
		"requestId", reqID,
		"protocol", clientProto,
		"source", source,
		"path", reqPath,
		"model", modelName,
		"status", statusCode,
		"code", category,
		"diagnostic", diagnostic,
	)
	if p.d.GatewayDiag == nil {
		return
	}
	p.d.GatewayDiag.OnGatewayRejected(ctx, reqID, clientProto, source, reqPath, modelName, hdrs, rawBody, remoteAddr, statusCode, category, diagnostic)
}

func extractAccessToken(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
		return auth
	}
	if key := strings.TrimSpace(r.Header.Get("x-api-key")); key != "" {
		return key
	}
	if key := strings.TrimSpace(r.Header.Get("x-goog-api-key")); key != "" {
		return key
	}
	return ""
}

func filterAvailableRoutes(routes []*metadata.RouteTarget, now time.Time) []*metadata.RouteTarget {
	nowLocal := now.Local()
	out := make([]*metadata.RouteTarget, 0, len(routes))
	for _, rt := range routes {
		if !metadata.IsTargetAvailable(nowLocal, rt) {
			continue
		}
		out = append(out, rt)
	}
	return out
}

func isAvailabilityMatch(mode, timeRangesJSON string, now time.Time) bool {
	return metadata.IsTargetAvailable(now.Local(), &metadata.RouteTarget{
		AvailabilityMode: mode,
		TimeRangesJson:   timeRangesJSON,
	})
}

func parseHHMM(s string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) < 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

func containsInt(xs []int, target int) bool {
	for _, x := range xs {
		if x == target {
			return true
		}
	}
	return false
}

func hasRemainingCandidate(rest []*metadata.RouteTarget, tracker *proxycore.AttemptTracker, circuits *proxycore.CircuitStore) bool {
	for _, c := range rest {
		if tracker.CanAttempt(c) && (circuits == nil || !circuits.IsBlocked(c.CircuitKey)) {
			return true
		}
	}
	return false
}

func hasPreviousResponseOrConv(raw []byte) bool {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return false
	}
	if v, ok := root["previous_response_id"].(string); ok && strings.TrimSpace(v) != "" {
		return true
	}
	if v := root["conversation"]; v != nil {
		return true
	}
	return false
}

func extractCompletedFieldsFromJSON(body []byte) (string, string) {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil || root == nil {
		return "", ""
	}
	id, _ := root["id"].(string)
	outB, err := json.Marshal(root["output"])
	if err != nil || string(outB) == "null" {
		return id, "[]"
	}
	return id, string(outB)
}

func errorMessageForLog(res *proxycore.ForwardResult) string {
	if res == nil || res.Success {
		return ""
	}
	if res.ErrorMessage != "" {
		return res.ErrorMessage
	}
	return string(res.Body)
}

func firstNonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

func stringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func newUUIDv7String() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	ms := uint64(time.Now().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	b[6] = (b[6] & 0x0f) | 0x70
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[:4]) + "-" + hex.EncodeToString(b[4:6]) + "-" +
		hex.EncodeToString(b[6:8]) + "-" + hex.EncodeToString(b[8:10]) + "-" + hex.EncodeToString(b[10:])
}

func writeAnthropicError(w http.ResponseWriter, status int, errType, message string) {
	writeJSON(w, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	})
}

func parseAllowedSlice(raw string) []string {
	m := parseAllowed(raw)
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func (p *pipeline) declarativeCompatFor(cand *metadata.RouteTarget, reqModel string) []protocore.CompatibilityRule {
	if p.d.DeclarativeCompat == nil || cand == nil {
		return nil
	}
	if cand.SiteModelName != "" {
		if r := p.d.DeclarativeCompat(cand.SiteModelName); len(r) > 0 {
			return r
		}
	}
	if cand.ExternalModelName != "" {
		if r := p.d.DeclarativeCompat(cand.ExternalModelName); len(r) > 0 {
			return r
		}
	}
	if reqModel != "" {
		return p.d.DeclarativeCompat(reqModel)
	}
	return nil
}

func isRequestCanceledErr(ctx context.Context, err error) bool {
	return (ctx != nil && ctx.Err() != nil) || errors.Is(err, context.Canceled)
}

func applyAttemptToOutcome(out *pluginsdk.RequestOutcome, attemptIdx int, res *proxycore.ForwardResult) {
	if out == nil || res == nil {
		return
	}
	out.AttemptCount = attemptIdx
	if res.StatusCode > 0 {
		out.StatusCode = res.StatusCode
	}
	if res.ErrorMessage != "" {
		out.ErrorMessage = res.ErrorMessage
	}
	out.InputTokens += res.InputTokens
	out.CachedTokens += res.CachedTokens
	out.OutputTokens += res.OutputTokens
	out.TotalTokens = out.InputTokens + out.CachedTokens + out.OutputTokens
	if res.FirstTokenMs > 0 && out.FirstTokenMs == 0 {
		out.FirstTokenMs = res.FirstTokenMs
	}
}

func (p *pipeline) notifyAttemptHooks(
	ctx context.Context,
	hc *pluginsdk.HookContext,
	hooks []pluginsdk.ProxyLifecycleHook,
	cand *metadata.RouteTarget,
	actualProto string,
	bridgeMode bool,
	isStreaming bool,
	prepBody []byte,
	headers http.Header,
	upstreamRespBody string,
	clientRespBody string,
	contentType string,
	res *proxycore.ForwardResult,
) {
	if hc == nil || len(hooks) == 0 || res == nil {
		return
	}
	if !shouldCaptureBodies(hc) {
		return
	}
	fwdMode := forwardingModeOf(bridgeMode)
	status := "failed"
	if res.IsCanceled {
		status = "canceled"
	} else if res.Success {
		status = "success"
	}
	flatHdrs := make(map[string]string, len(headers))
	for k, vs := range headers {
		if len(vs) > 0 {
			flatHdrs[k] = strings.Join(vs, ", ")
		}
	}
	attemptResp := upstreamRespBody
	if attemptResp == "" {
		attemptResp = clientRespBody
	}
	finalResp := clientRespBody
	if finalResp == "" {
		finalResp = upstreamRespBody
	}
	prepBodyStr := ""
	if hc.Values["devtools.trace.id"] != nil {
		prepBodyStr = string(prepBody)
	}
	hc.Values["devtools.final_response_body"] = finalResp
	hc.Values["devtools.content_type"] = contentType
	hc.Values["devtools.is_streaming"] = isStreaming
	hc.Values["devtools.trace.attempt"] = map[string]any{
		"targetSiteId":           cand.SiteId,
		"targetSiteName":         cand.SiteName,
		"attemptedModel":         cand.UpstreamModelName,
		"forwardingMode":         fwdMode,
		"upstreamProtocolType":   actualProto,
		"status":                 status,
		"statusCode":             res.StatusCode,
		"errorMessage":           errorMessageForLog(res),
		"preparedRequestBody":    prepBodyStr,
		"preparedRequestHeaders": flatHdrs,
		"responseBody":           attemptResp,
		"responseContentType":    contentType,
		"isStreaming":            isStreaming,
		"inputTokens":            res.InputTokens,
		"cachedTokens":           res.CachedTokens,
		"outputTokens":           res.OutputTokens,
		"totalDurationMs":        res.TotalDurationMs,
	}
	for _, h := range hooks {
		_, _ = h.OnUpstreamResponseHead(ctx, hc, res.StatusCode, nil)
	}
}

func shouldCaptureBodies(hc *pluginsdk.HookContext) bool {
	return hc != nil && (hc.Values["devtools.trace.id"] != nil || hc.Values["devtools.dumps.ctx"] != nil)
}

func forwardingModeOf(bridgeMode bool) string {
	if bridgeMode {
		return "bridge"
	}
	return "direct"
}

func clientIPOnly(remoteAddr string) string {
	s := strings.TrimSpace(remoteAddr)
	if s == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(s); err == nil && host != "" {
		return host
	}
	return s
}

func reqHasPreviousResponseID(raw []byte) bool {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return false
	}
	v, ok := root["previous_response_id"].(string)
	return ok && strings.TrimSpace(v) != ""
}

func requestPathForTrace(r *http.Request, req *inboundRequest) string {
	if r != nil && r.URL != nil {
		if p := strings.TrimSpace(r.URL.Path); p != "" {
			return p
		}
	}
	if req != nil {
		switch {
		case req.IsCompact:
			return "/v1/responses/compact"
		case req.IsEmbeddings:
			return "/v1/embeddings"
		case req.IsCompletions:
			return "/v1/completions"
		case strings.EqualFold(req.ClientProtocol, "Anthropic"):
			return "/v1/messages"
		case strings.EqualFold(req.ClientProtocol, "Responses"):
			return "/v1/responses"
		case strings.EqualFold(req.ClientProtocol, "Gemini"):
			return "/v1beta/models"
		}
	}
	return "/v1/chat/completions"
}

func init() { _ = errors.Is }
func init() { _ = sql.ErrNoRows }
