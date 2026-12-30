package inbound

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/metadata"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/virtualizer"
	core "github.com/kaixin1995/AITool/go/plugins/proxy/core"
)

// TargetExecInput 供后台探测与在线对话测试复用的单目标执行请求（复用入站完整的安全守卫与协议桥）。
type TargetExecInput struct {
	ClientProtocol           string
	ActualProtocol           string
	Candidate                *metadata.RouteTarget
	RawBody                  []byte
	EnableStreaming          bool
	ReasoningEffort          string
	SessionClientScope       string
	TimeoutSeconds           int
	StreamIdleTimeoutSeconds int
	RetryCount               int
	RateLimitRetryCount      int
	ConcurrencyMode          int
	QueueTimeoutSeconds      int
	EgressPurpose            string
}

// TargetExecResult 非流式单目标执行结果。
type TargetExecResult struct {
	Forward        *core.ForwardResult
	RequestBody    []byte
	ActualProtocol string
	AdaptedBody    []byte
}

// TargetStreamHandle 流式单目标建连句柄（调用方负责 Close Resp.Body 与调用 Release）。
type TargetStreamHandle struct {
	Resp           *http.Response
	Failed         *core.ForwardResult
	ActualProtocol string
	RequestBody    []byte
	Release        func()
}

func (p *Plugin) prepareTargetForward(
	ctx context.Context,
	in TargetExecInput,
) (fwdReq *core.ForwardRequest, actualProto string, preparedBody []byte, virtBody []byte, virtSession *virtualizer.Session, release func(), earlyFail *core.ForwardResult) {
	cand := in.Candidate
	if cand == nil {
		return nil, "", nil, nil, nil, nil, &core.ForwardResult{StatusCode: http.StatusBadRequest, ErrorMessage: "candidate is nil"}
	}
	actualProto = strings.TrimSpace(in.ActualProtocol)
	if actualProto == "" {
		actualProto = cand.ProtocolType
	}
	if actualProto == "" {
		actualProto = in.ClientProtocol
	}
	if actualProto == "" {
		actualProto = "OpenAI"
	}

	var rels []func()
	releaseAll := func() {
		for i := len(rels) - 1; i >= 0; i-- {
			if rels[i] != nil {
				rels[i]()
			}
		}
	}

	if p.d.Concurrency != nil && cand.MaxConcurrency > 0 {
		mode := core.AcquireMode(in.ConcurrencyMode)
		qt := time.Duration(maxInt(in.QueueTimeoutSeconds, 1)) * time.Second
		limitKey := cand.SiteId + "|" + cand.SiteKeyId + "|" + cand.SiteModelName
		slot := p.d.Concurrency.Acquire(ctx, limitKey, cand.MaxConcurrency, mode, qt)
		if !slot.Acquired {
			return nil, actualProto, nil, nil, nil, nil, &core.ForwardResult{
				StatusCode:   http.StatusTooManyRequests,
				ErrorMessage: "model concurrency limit reached",
			}
		}
		rels = append(rels, slot.Release)
	}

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
			releaseAll()
			if isRequestCanceledErr(ctx, lerr) {
				return nil, actualProto, nil, nil, nil, nil, &core.ForwardResult{
					IsCanceled:   true,
					ErrorMessage: lerr.Error(),
				}
			}
			return nil, actualProto, nil, nil, nil, nil, &core.ForwardResult{
				StatusCode:   http.StatusBadGateway,
				ErrorMessage: "forward_credential_invalid: " + lerr.Error(),
			}
		}
		if lease != nil {
			oauthLease = lease
			if lease.APIKey != "" {
				apiKey = lease.APIKey
			}
		}
	}

	purpose := strings.TrimSpace(in.EgressPurpose)
	if purpose == "" {
		purpose = "proxy"
	}
	var egressClient *http.Client
	if p.d.Egress != nil {
		eg, egErr := p.d.Egress.ResolveForForward(ctx, cand, purpose)
		if egErr != nil {
			releaseOAuthLease()
			releaseAll()
			if isRequestCanceledErr(ctx, egErr) {
				return nil, actualProto, nil, nil, nil, nil, &core.ForwardResult{
					IsCanceled:   true,
					ErrorMessage: egErr.Error(),
				}
			}
			return nil, actualProto, nil, nil, nil, nil, &core.ForwardResult{
				StatusCode:   http.StatusBadGateway,
				ErrorMessage: "egress policy failed: " + egErr.Error(),
			}
		}
		egressClient = eg.Client
		if eg.Release != nil {
			rels = append(rels, eg.Release)
		}
	}
	// 凭据与出口策略均已读取完毕，立即释放 device-oauth 门锁，避免阻塞并发或 401 刷新自死锁。
	releaseOAuthLease()

	var extraCompat []protocore.CompatibilityRule
	if p.d.DeclarativeCompat != nil && cand != nil {
		if cand.SiteModelName != "" {
			extraCompat = append(extraCompat, p.d.DeclarativeCompat(cand.SiteModelName)...)
		}
		if len(extraCompat) == 0 && cand.ExternalModelName != "" {
			extraCompat = append(extraCompat, p.d.DeclarativeCompat(cand.ExternalModelName)...)
		}
	}
	prepBody, vBody, vSess, targetPath, _, _, prepErr := prepareCandidateRequest(
		in.ClientProtocol, actualProto, in.RawBody, cand,
		in.EnableStreaming, in.ReasoningEffort, false, false, false, false, false, nil, "", p.d.HeaderProfiles, p.d.Converters, extraCompat...,
	)
	if prepErr != nil {
		releaseAll()
		return nil, actualProto, in.RawBody, vBody, vSess, nil, &core.ForwardResult{
			StatusCode:   http.StatusBadRequest,
			ErrorMessage: "protocol conversion failed: " + prepErr.Error(),
		}
	}
	isAntigravity := isGoogleManagedTarget(cand.BaseUrl, cand.ManagedSource)
	headers, herr := resolveCandidateHeaders(cand, actualProto, isAntigravity, nil, p.d.HeaderProfiles, prepBody)
	if herr != nil {
		releaseAll()
		return nil, actualProto, prepBody, vBody, vSess, nil, &core.ForwardResult{
			StatusCode:   http.StatusBadRequest,
			ErrorMessage: "candidate header invalid: " + herr.Error(),
		}
	}
	if strings.EqualFold(actualProto, "Responses") && protocore.IsCodexTarget(cand.BaseUrl) && hasCodexResponsesLiteHeader(headers) {
		prepBody = protocore.EnsureCodexResponsesLiteParallelToolCallsFalse(prepBody)
	}

	if p.d.SessionGuard != nil && strings.TrimSpace(in.SessionClientScope) != "" {
		captured := p.d.SessionGuard.Capture(in.SessionClientScope, nil, in.RawBody, cand.SiteId+":"+cand.SiteModelName)
		isoBody, isoHdrs, serr := p.d.SessionGuard.Apply(ctx, captured, cand, actualProto, isAntigravity, prepBody, headers)
		if serr != nil {
			releaseAll()
			return nil, actualProto, prepBody, vBody, vSess, nil, &core.ForwardResult{
				StatusCode:   http.StatusBadRequest,
				ErrorMessage: "session isolation failed: " + serr.Error(),
			}
		}
		prepBody = isoBody
		headers = isoHdrs
	}

	timeoutSec := in.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	idleTimeoutSec := in.StreamIdleTimeoutSeconds
	if idleTimeoutSec <= 0 {
		idleTimeoutSec = maxInt(timeoutSec, 120)
	}
	fwdReq = &core.ForwardRequest{
		TargetBaseURL:            cand.BaseUrl,
		EndpointPathMode:         cand.EndpointPathMode,
		TargetPath:               targetPath,
		TargetAPIKey:             apiKey,
		ProtocolType:             actualProto,
		TargetModelName:          cand.SiteModelName,
		RequestBody:              in.RawBody,
		PreparedRequestBody:      prepBody,
		// 与主代理链路 pipeline.go 保持一致：EnableStreaming 表示调用方是否为流式。
		// 当调用方非流式（ForwardTarget）而 prepBody 因 Codex/强制流式渠道被设为 stream:true 时，
		// Forwarder.Forward 会走 forceUpstreamStream 将 SSE 完整缓冲并聚合成 JSON 写回 res.Body。
		EnableStreaming:          in.EnableStreaming,
		RequestTimeoutSeconds:    timeoutSec,
		RetryCount:               maxInt(in.RetryCount, 0),
		RateLimitRetryCount:      maxInt(in.RateLimitRetryCount, 0),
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
	return fwdReq, actualProto, prepBody, vBody, vSess, releaseAll, nil
}

// ForwardTarget 非流式执行单目标（复用完整 OAuth / Egress / SessionIsolation / ProtocolBridge）。
func (p *Plugin) ForwardTarget(ctx context.Context, in TargetExecInput) TargetExecResult {
	in.EnableStreaming = false
	fwdReq, actualProto, prepBody, vBody, vSess, rel, early := p.prepareTargetForward(ctx, in)
	if early != nil {
		return TargetExecResult{Forward: early, RequestBody: in.RawBody, ActualProtocol: actualProto}
	}
	if rel != nil {
		defer rel()
	}
	res := p.d.Forwarder.Forward(ctx, fwdReq)
	adapted := res.Body
	if res.Success && (!strings.EqualFold(in.ClientProtocol, actualProto) || (vSess != nil && vSess.Active())) {
		if converted, ok, _ := adaptNonStreamResponse(in.ClientProtocol, actualProto, res, vBody, in.Candidate, false, false, p.d.Converters, vSess); ok && len(converted) > 0 {
			adapted = converted
		}
	}
	return TargetExecResult{
		Forward:        res,
		RequestBody:    prepBody,
		ActualProtocol: actualProto,
		AdaptedBody:    adapted,
	}
}

// OpenTargetStream 打开上游流式 SSE 连接（带 401 刷新/429 退避/重试与完整释放钩子）。
func (p *Plugin) OpenTargetStream(ctx context.Context, in TargetExecInput) TargetStreamHandle {
	in.EnableStreaming = true
	fwdReq, actualProto, prepBody, _, _, rel, early := p.prepareTargetForward(ctx, in)
	if early != nil {
		return TargetStreamHandle{Failed: early, ActualProtocol: actualProto, RequestBody: in.RawBody}
	}
	fwdReq.EnableStreaming = true
	resp, failRes, _ := p.d.Forwarder.SendWithRetry(ctx, fwdReq)
	if failRes != nil || resp == nil {
		if rel != nil {
			rel()
		}
		return TargetStreamHandle{
			Failed:         failRes,
			ActualProtocol: actualProto,
			RequestBody:    prepBody,
		}
	}
	return TargetStreamHandle{
		Resp:           resp,
		ActualProtocol: actualProto,
		RequestBody:    prepBody,
		Release:        rel,
	}
}
