// Package proxywiring 宿主桥接适配器：把微内核各独立插件（egress / session_isolation /
// upstream_reference / oauthcore / headerprofile）适配为 proxy/inbound 所需的解耦端口，
// 保持 plugins/* 之间零横向直接依赖。
package proxywiring

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/bridge/declarative"
	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/plugins/guards/session_isolation"
	"github.com/kaixin1995/AITool/go/plugins/guards/upstream_reference"
	"github.com/kaixin1995/AITool/go/plugins/network/egress"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
)

// EgressAdapter 出口网络适配器（G5.1 + SiteCatalog 客户端解析）。
type EgressAdapter struct {
	Plugin *egress.Plugin
}

func (a *EgressAdapter) ResolveForForward(ctx context.Context, cand *metadata.RouteTarget, purpose string) (inbound.EgressResolution, error) {
	if a == nil || a.Plugin == nil || a.Plugin.Store() == nil || a.Plugin.Transport() == nil {
		return inbound.EgressResolution{}, nil
	}
	var acct *egress.AccountIdentity
	if cand != nil && cand.AccountIdentity != nil {
		acct = cand.AccountIdentity
	}
	egURL := ""
	if cand != nil {
		egURL = cand.EgressProxyUrl
	}
	res, err := a.Plugin.Store().ResolveForward(ctx, egress.ForwardRequestInput{
		AccountIdentity: acct,
		EgressProxyURL:  egURL,
	})
	if err != nil {
		return inbound.EgressResolution{}, err
	}
	lease, err := a.Plugin.Transport().Acquire(ctx, res.Configuration, res.IsolationKey, purpose)
	if err != nil {
		return inbound.EgressResolution{}, err
	}
	return inbound.EgressResolution{
		Client:  lease.Client(),
		Release: lease.Release,
	}, nil
}

// ResolveCatalogClient 供管理面 SiteCatalog 按站点出口选择器构造受约束出站客户端（Fail-Closed）。
func (a *EgressAdapter) ResolveCatalogClient(ctx context.Context, egressProxyURL string) (*http.Client, func(), error) {
	if a == nil || a.Plugin == nil || a.Plugin.Store() == nil || a.Plugin.Transport() == nil {
		if strings.TrimSpace(egressProxyURL) != "" {
			return nil, nil, errors.New("egress plugin unavailable for configured proxy URL")
		}
		return http.DefaultClient, nil, nil
	}
	res, err := a.Plugin.Store().ResolveForward(ctx, egress.ForwardRequestInput{
		EgressProxyURL: egressProxyURL,
	})
	if err != nil {
		return nil, nil, err
	}
	lease, err := a.Plugin.Transport().Acquire(ctx, res.Configuration, res.IsolationKey, "site-catalog")
	if err != nil {
		return nil, nil, err
	}
	return lease.Client(), lease.Release, nil
}

// SessionAdapter 衍生会话隔离适配器（G5.2）。
type SessionAdapter struct {
	Service *session_isolation.Service
}

func (a *SessionAdapter) Capture(clientScope string, headers http.Header, body []byte, fallbackSeed string) any {
	return session_isolation.Capture(clientScope, headerToFlatMap(headers), string(body), fallbackSeed)
}

func (a *SessionAdapter) Apply(ctx context.Context, captured any, cand *metadata.RouteTarget, protocolType string, isAntigravity bool, preparedBody []byte, forwardHeaders http.Header) ([]byte, http.Header, error) {
	if a == nil || a.Service == nil {
		return preparedBody, forwardHeaders, nil
	}
	ic, ok := captured.(session_isolation.IsolationContext)
	if !ok {
		return preparedBody, forwardHeaders, nil
	}
	acct := toIsolationAccount(cand.AccountIdentity)
	res, err := a.Service.Apply(ctx, ic, acct, protocolType, isAntigravity, string(preparedBody), headerToFlatMap(forwardHeaders))
	if err != nil {
		return nil, nil, err
	}
	merged := make(http.Header, len(res.ForwardHeaders))
	for k, v := range res.ForwardHeaders {
		if strings.TrimSpace(k) != "" && v != "" {
			merged.Set(k, v)
		}
	}
	return []byte(res.PreparedRequestBody), merged, nil
}

func (a *SessionAdapter) DeriveReferenceOwner(ctx context.Context, cand *metadata.RouteTarget) (string, string, string, error) {
	if cand == nil {
		return "", "", "", errors.New("nil candidate")
	}
	if a == nil || a.Service == nil {
		if cand.AccountIdentity != nil {
			return cand.AccountIdentity.ProviderKey, cand.AccountIdentity.AccountID, "", nil
		}
		return "site", cand.SiteId, "", nil
	}
	var sitePtr, siteKeyPtr *string
	if cand.SiteId != "" {
		s := cand.SiteId
		sitePtr = &s
	}
	if cand.SiteKeyId != "" {
		k := cand.SiteKeyId
		siteKeyPtr = &k
	}
	var extra map[string]string
	if strings.TrimSpace(cand.ExtraHeadersJson) != "" {
		_ = json.Unmarshal([]byte(cand.ExtraHeadersJson), &extra)
	}
	derived, err := a.Service.DeriveReferenceOwner(ctx, toIsolationAccount(cand.AccountIdentity), sitePtr, siteKeyPtr, cand.ApiKey, extra)
	if err != nil {
		return "", "", "", err
	}
	return derived.Owner.ProviderKey, derived.Owner.AccountID, derived.KeyGeneration, nil
}

func toIsolationAccount(in *netpolicy.AccountIdentity) *session_isolation.AccountIdentity {
	if in == nil {
		return nil
	}
	return &session_isolation.AccountIdentity{
		ProviderKey: in.ProviderKey,
		AccountID:   in.AccountID,
	}
}

func headerToFlatMap(h http.Header) map[string]string {
	if len(h) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(h))
	for k, vals := range h {
		if len(vals) > 0 {
			out[k] = vals[0]
		}
	}
	return out
}

// ReferenceAdapter Responses 引用守卫适配器（G5.3）。
type ReferenceAdapter struct {
	Guard *upstream_reference.Guard
}

func (a *ReferenceAdapter) ResolveRequest(ctx context.Context, clientScope string, rawBody []byte) (*inbound.ReferenceRestriction, *inbound.ReferenceGuardError) {
	res, err := a.ResolveRequestDetailed(ctx, clientScope, rawBody, inbound.UnknownItemPolicyReject)
	if err != nil {
		return nil, err
	}
	return res.Restriction, nil
}

func (a *ReferenceAdapter) ResolveRequestDetailed(ctx context.Context, clientScope string, rawBody []byte, policy inbound.UnknownItemPolicy) (inbound.ReferenceResolution, *inbound.ReferenceGuardError) {
	if a == nil || a.Guard == nil {
		return inbound.ReferenceResolution{}, nil
	}
	upPolicy := upstream_reference.PolicyWarn
	if policy == inbound.UnknownItemPolicyReject {
		upPolicy = upstream_reference.PolicyReject
	}
	res, err := a.Guard.ResolveRequestDetailed(ctx, clientScope, string(rawBody), upPolicy)
	if err != nil {
		return inbound.ReferenceResolution{}, mapRefErr(err)
	}
	var out inbound.ReferenceResolution
	if res.Restriction != nil {
		out.Restriction = &inbound.ReferenceRestriction{
			OwnerProviderKey:  res.Restriction.OwnerProviderKey,
			OwnerAccountID:    res.Restriction.OwnerAccountID,
			UpstreamNamespace: res.Restriction.UpstreamNamespace,
		}
	}
	if len(res.UnknownFamilies) > 0 {
		out.UnknownFamilies = make([]inbound.UnknownItemFamily, 0, len(res.UnknownFamilies))
		for _, f := range res.UnknownFamilies {
			out.UnknownFamilies = append(out.UnknownFamilies, inbound.UnknownItemFamily{
				Type:      f.Type,
				Fields:    append([]string(nil), f.Fields...),
				KnownType: f.KnownType,
			})
		}
	}
	return out, nil
}

func (a *ReferenceAdapter) CommitOutput(ctx context.Context, commitCtx inbound.ReferenceCommitContext, bodyOrEventJSON string, native bool) *inbound.ReferenceGuardError {
	if a == nil || a.Guard == nil {
		return nil
	}
	var rest *upstream_reference.Restriction
	if commitCtx.Restriction != nil {
		rest = &upstream_reference.Restriction{
			OwnerProviderKey:  commitCtx.Restriction.OwnerProviderKey,
			OwnerAccountID:    commitCtx.Restriction.OwnerAccountID,
			UpstreamNamespace: commitCtx.Restriction.UpstreamNamespace,
		}
	}
	uCtx := upstream_reference.Context{
		ClientScope: commitCtx.ClientScope,
		Owner: upstream_reference.OwnerIdentity{
			ProviderKey: commitCtx.OwnerProviderKey,
			AccountID:   commitCtx.OwnerAccountID,
		},
		UpstreamNamespace:  commitCtx.UpstreamNamespace,
		OwnerKeyGeneration: commitCtx.OwnerKeyGeneration,
		Restriction:        rest,
	}
	if err := a.Guard.CommitOutput(ctx, uCtx, bodyOrEventJSON, native); err != nil {
		return mapRefErr(err)
	}
	return nil
}

func (a *ReferenceAdapter) Namespace(protocol, origin string) string {
	return upstream_reference.Namespace(protocol, origin)
}

func mapRefErr(err error) *inbound.ReferenceGuardError {
	var re *upstream_reference.ReferenceError
	if errors.As(err, &re) && re != nil {
		return &inbound.ReferenceGuardError{
			Code:       re.Code,
			Message:    re.Message,
			Diagnostic: re.Diagnostic,
		}
	}
	return &inbound.ReferenceGuardError{
		Code:    "reference_error",
		Message: err.Error(),
	}
}

// OAuthAdapter 发送边界凭据重验、401 刷新/吊销、403 禁用适配器（G6.1~G6.5）。
type OAuthAdapter struct {
	Resolver       *oauthcore.Resolver
	Invalidator    *oauthcore.InvalidationService
	Refreshers     map[string]oauthcore.RefreshProvider
	GoogleDisabler func(ctx context.Context, siteID, reason string, staleToken *string) bool
}

func (a *OAuthAdapter) ResolveCredential(ctx context.Context, cand *metadata.RouteTarget) (*inbound.OAuthLease, error) {
	if a == nil || a.Resolver == nil || cand == nil {
		return nil, nil
	}
	var acctRef *oauthcore.AccountRef
	if cand.AccountIdentity != nil {
		acctRef = &oauthcore.AccountRef{
			ProviderKey: cand.AccountIdentity.ProviderKey,
			AccountID:   cand.AccountIdentity.AccountID,
		}
	}
	lease, err := a.Resolver.Resolve(ctx, oauthcore.ForwardRequestInput{
		SiteID:        cand.SiteId,
		TargetAPIKey:  cand.ApiKey,
		TargetBaseURL: cand.BaseUrl,
		ManagedSource: cand.ManagedSource,
		Account:       acctRef,
	})
	if err != nil {
		return nil, err
	}
	out := &inbound.OAuthLease{
		APIKey:  lease.APIKey,
		Release: lease.Release,
	}
	snap := lease.Snapshot
	if snap != nil {
		if ref, ok := a.Refreshers[strings.ToLower(snap.Provider)]; ok && ref != nil {
			out.RefreshToken = func(rctx context.Context, staleToken string) (string, bool, error) {
				tok, rerr := ref.RefreshForAccount(rctx, snap.AccountID, staleToken)
				if rerr != nil {
					var refused *oauthcore.RefreshRefusedError
					if errors.As(rerr, &refused) {
						return "", true, rerr
					}
					return "", false, rerr
				}
				return tok, false, nil
			}
		}
		if a.Invalidator != nil {
			out.InvalidateSnapshot = func(ictx context.Context, sentToken string) {
				_ = a.Invalidator.Invalidate(ictx, sentToken, snap)
			}
		}
		if strings.EqualFold(snap.Provider, "google") && a.GoogleDisabler != nil {
			out.DisableAccount = func(dctx context.Context, reason, sentToken string) {
				var ptr *string
				if sentToken != "" {
					ptr = &sentToken
				}
				a.GoogleDisabler(dctx, snap.SiteID, reason, ptr)
			}
		}
	}
	return out, nil
}

// VaultAdapter 适配 *crypto.Vault 到 egress.SecretVault / pluginsdk.SecretVault（带 context 形参）。
type VaultAdapter struct {
	Vault *crypto.Vault
}

func (v *VaultAdapter) Encrypt(_ context.Context, purpose string, plaintext []byte) ([]byte, error) {
	return v.Vault.Encrypt(purpose, plaintext)
}

func (v *VaultAdapter) Decrypt(_ context.Context, purpose string, ciphertext []byte) ([]byte, error) {
	return v.Vault.Decrypt(purpose, ciphertext)
}

// HeaderProfilesAdapter 请求头模板档案适配器。
type HeaderProfilesAdapter struct {
	Catalog     *headerprofile.Catalog
	Declarative *declarative.Engine
}

func (a *HeaderProfilesAdapter) GetActiveHeaders(key string) (map[string]string, bool) {
	if a == nil || strings.TrimSpace(key) == "" {
		return nil, false
	}
	if a.Catalog != nil {
		if parsed, ok := a.Catalog.GetActiveHeaders(key); ok {
			return parsed, true
		}
	}
	if a.Declarative != nil {
		if hdrs, ok := a.Declarative.RawHeaderPreset(key); ok && len(hdrs) > 0 {
			return hdrs, true
		}
	}
	return nil, false
}

// GetByKey 实现 vendors.HeaderProfileLookup 按 Key 查询单个桌面/CLI 请求头档案。
func (a *HeaderProfilesAdapter) GetByKey(key string) (headerprofile.Profile, bool) {
	if a == nil || a.Catalog == nil || strings.TrimSpace(key) == "" {
		return headerprofile.Profile{}, false
	}
	p, err := a.Catalog.GetByKey(key)
	if err != nil || p == nil {
		return headerprofile.Profile{}, false
	}
	return *p, true
}
