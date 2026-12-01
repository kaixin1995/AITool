package egress

// 操作级客户端工厂 + 转发链策略解析（对齐 .NET AccountNetworkClientFactory.cs /
// ForwardNetworkPolicyResolver.cs）。

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"

	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"strings"
)

// ClientFactory 每次发送前重新解析策略的客户端工厂。
type ClientFactory struct {
	Resolver  *PolicyStore
	Transport *TransportPool
}

// NewRoundTripper 账号绑定 RoundTripper：每次 RoundTrip 解析账号最新策略（不冻结）。
func (f *ClientFactory) NewRoundTripper(account AccountIdentity, purpose string) http.RoundTripper {
	scope := accountScope(account)
	return &policyRoundTripper{
		resolve: func(ctx context.Context) (ResolvedConfiguration, error) {
			return f.Resolver.ResolveForAccount(ctx, account)
		},
		transport: f.Transport,
		scope:     scope,
		purpose:   purpose,
	}
}

// NewOperationRoundTripper 操作级 RoundTripper（登录等冻结选择路径）。
func (f *ClientFactory) NewOperationRoundTripper(operation NetworkOperationContext, purpose string) http.RoundTripper {
	if operation.Account != nil {
		// 账号绑定操作用最新账号策略，而非冻结可能过期的选择。
		return f.NewRoundTripper(*operation.Account, purpose)
	}
	return &policyRoundTripper{
		resolve: func(ctx context.Context) (ResolvedConfiguration, error) {
			return f.Resolver.Resolve(ctx, operation)
		},
		transport: f.Transport,
		scope:     operation.IsolationKey,
		purpose:   purpose,
	}
}

func accountScope(account AccountIdentity) string {
	return account.ProviderKey + ":" + strings.ToLower(account.AccountID)
}

// policyRoundTripper 每次 RoundTrip：解析策略 → 池租约 → 发送 → 响应体关闭归还租约。
type policyRoundTripper struct {
	resolve   func(ctx context.Context) (ResolvedConfiguration, error)
	transport *TransportPool
	scope     string
	purpose   string
}

// RoundTrip 实现 http.RoundTripper。
func (p *policyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if req.URL == nil || !req.URL.IsAbs() ||
		(req.URL.Scheme != "http" && req.URL.Scheme != "https") ||
		req.URL.User != nil {
		return nil, policyErr("invalid_network_request", "A valid HTTP or HTTPS request is required.")
	}
	// 跳转响应体也需要租约保活：读完全部消费后再 Release。
	cfg, err := p.resolve(req.Context())
	if err != nil {
		return nil, err
	}
	lease, err := p.transport.Acquire(req.Context(), cfg, p.scope, p.purpose)
	if err != nil {
		return nil, err
	}
	// http/https 代理的显式凭据：Proxy-Authorization 逐请求注入（不落共享默认头）。
	if cfg.Mode == ModeProxyProfile && cfg.Credentials != nil && cfg.ProxyEndpoint != nil {
		scheme := strings.ToLower(cfg.ProxyEndpoint.Scheme)
		if scheme == "http" || scheme == "https" {
			// http.Transport 的 Proxy 函数在连接建立期读取请求头；此处克隆请求附加。
			req2 := req.Clone(req.Context())
			if req2.Header.Get("Proxy-Authorization") == "" {
				req2.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString(
					[]byte(cfg.Credentials.UserName+":"+cfg.Credentials.Password)))
			}
			req = req2
		}
	}
	resp, err := lease.Client().Do(req)
	if err != nil {
		lease.Release()
		return nil, err
	}
	resp.Body = &leasedBody{ReadCloser: resp.Body, lease: lease}
	return resp, nil
}

// leasedBody 响应体包装：关闭（或 EOF）即归还池租约。
type leasedBody struct {
	io.ReadCloser
	lease *Lease
	once  closeOnce
}

func (b *leasedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n == 0 && err == io.EOF && len(p) != 0 {
		b.release()
	}
	return n, err
}

func (b *leasedBody) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}

func (b *leasedBody) release() {
	if b.once.take() {
		b.lease.Release()
	}
}

type closeOnce struct {
	done bool
}

func (c *closeOnce) take() bool {
	if c.done {
		return false
	}
	c.done = true
	return true
}

// ---- 转发链解析 ----

// ForwardResolution 转发链解析结果。
type ForwardResolution struct {
	Configuration ResolvedConfiguration
	IsolationKey  string
	// OrdinaryLegacy 普通站点选择器命中全局关/无选择的历史默认（遥测用）。
	OrdinaryLegacy bool
}

// legacyIdentityKey 进程内随机 HMAC 键：避免池键暴露 legacy URL 凭据的可重放摘要。
var legacyIdentityKey = func() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}()

// ForwardRequestInput 转发请求的网络决策输入（对齐 .NET ProxyForwardRequest 网络面）。
type ForwardRequestInput struct {
	AccountIdentity *AccountIdentity
	NetworkContext  *NetworkOperationContext
	// EgressProxyURL 站点/模型映射出口选择器：空/None/direct/profile:<id>/方案 Key/完整 URL。
	EgressProxyURL string
}

// ResolveForward 转发链解析：账号策略优先（不冻结进路由快照），
// Legacy 落站点选择器（保持历史全局开关默认）。
func (s *PolicyStore) ResolveForward(ctx context.Context, request ForwardRequestInput) (ForwardResolution, error) {
	ctxCtx := ctx
	if request.AccountIdentity != nil && request.NetworkContext != nil && request.NetworkContext.Account != nil &&
		*request.AccountIdentity != *request.NetworkContext.Account {
		return ForwardResolution{}, policyErr("account_network_identity_conflict", "The forwarding account identity does not match its network context.")
	}
	account := request.AccountIdentity
	if account == nil && request.NetworkContext != nil {
		account = request.NetworkContext.Account
	}
	isolation := "ordinary-forward"
	if request.NetworkContext != nil && account == nil {
		isolation = request.NetworkContext.IsolationKey
	}
	if account != nil {
		isolation = "account:" + account.ProviderKey + ":" + strings.ReplaceAll(strings.ToLower(account.AccountID), "-", "")
	}
	var configuration ResolvedConfiguration
	if account != nil {
		// 账号策略每次发送重读；非 Legacy 即定案（不得 fail-open 到站点选择器）。
		var err error
		configuration, err = s.ResolveForAccount(ctxCtx, *account)
		if err != nil {
			return ForwardResolution{}, err
		}
		if configuration.Mode != ModeLegacy {
			return ForwardResolution{Configuration: configuration, IsolationKey: isolation}, nil
		}
	} else if request.NetworkContext != nil {
		var err error
		configuration, err = s.Resolve(ctxCtx, *request.NetworkContext)
		if err != nil {
			return ForwardResolution{}, err
		}
		if configuration.Mode != ModeLegacy {
			return ForwardResolution{Configuration: configuration, IsolationKey: isolation}, nil
		}
	}

	raw := strings.TrimSpace(request.EgressProxyURL)
	if raw == "" {
		return ForwardResolution{Configuration: LegacyConfig(), IsolationKey: isolation,
			OrdinaryLegacy: account == nil && request.NetworkContext == nil}, nil
	}
	// 普通站点选择器保持历史全局关默认（DeveloperProxyProfilesEnabled 关 = Legacy）。
	enabled, err := s.proxyProfilesEnabled(ctxCtx)
	if err != nil {
		return ForwardResolution{}, err
	}
	if !enabled {
		return ForwardResolution{Configuration: LegacyConfig(), IsolationKey: isolation,
			OrdinaryLegacy: account == nil && request.NetworkContext == nil}, nil
	}
	lower := strings.ToLower(raw)
	if lower == "none" || lower == "direct" {
		return ForwardResolution{Configuration: DirectConfig(), IsolationKey: isolation}, nil
	}

	var profileID string
	if strings.HasPrefix(lower, "profile:") {
		id := strings.TrimSpace(raw[len("profile:"):])
		if !isGUID(id) || id == "00000000-0000-0000-0000-000000000000" {
			return ForwardResolution{}, policyErr("invalid_proxy_profile_reference", "The selected proxy profile reference is invalid.")
		}
		profileID = strings.ToLower(id)
	} else if !strings.Contains(raw, "://") {
		// legacy Key 解析为身份（而非丢失受保护凭据的脱敏 URL）。
		id, err := s.lookupProfileIDByKey(ctxCtx, raw)
		if err != nil {
			return ForwardResolution{}, err
		}
		profileID = id
	} else {
		// 完整 legacy URL：端点+凭据直解析；进程随机 HMAC 指纹作稳定非秘密身份。
		endpoint, credentials, normErr := TryNormalizeProxyURL(raw)
		if normErr != "" {
			return ForwardResolution{}, policyErr("invalid_egress_proxy", "The selected egress proxy endpoint is invalid.")
		}
		endpointURL, perr := urlParseAbsolute(endpoint)
		if perr != nil {
			return ForwardResolution{}, policyErr("invalid_egress_proxy", "The selected egress proxy endpoint is invalid.")
		}
		mac := hmac.New(sha256.New, legacyIdentityKey)
		_, _ = mac.Write([]byte(raw))
		sum := mac.Sum(nil)
		profileID = formatGUIDFromBytes(sum[:16])
		return ForwardResolution{
			Configuration: ResolvedConfiguration{
				Mode:            ModeProxyProfile,
				ProxyProfileID:  profileID,
				ProfileRevision: 1,
				ProxyEndpoint:   endpointURL,
				Credentials:     credentials,
			},
			IsolationKey: isolation,
		}, nil
	}

	// 账号解析器重读全局开关/端点/revision/启用态/密钥。
	selection := AccountNetworkSelection{Mode: ModeProxyProfile, ProxyProfileID: &profileID}
	configuration, err = s.Resolve(ctxCtx, NetworkOperationContext{
		Account:      account,
		IsolationKey: isolation,
		Selection:    selection,
	})
	if err != nil {
		return ForwardResolution{}, err
	}
	return ForwardResolution{Configuration: configuration, IsolationKey: isolation}, nil
}

// proxyProfilesEnabled 全局开关读数。
func (s *PolicyStore) proxyProfilesEnabled(ctx context.Context) (bool, error) {
	var enabled int
	err := s.Reader.QueryRowContext(ctx, "SELECT DeveloperProxyProfilesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&enabled)
	if err != nil {
		if err == io.EOF || strings.Contains(err.Error(), "no rows") {
			return false, nil
		}
		return false, err
	}
	return enabled == 1, nil
}

// lookupProfileIDByKey legacy Key（大小写不敏感）→ 方案 Id。
func (s *PolicyStore) lookupProfileIDByKey(ctx context.Context, key string) (string, error) {
	rows, err := s.Reader.QueryContext(ctx, "SELECT Id, [Key] FROM ProxyProfiles")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var found string
	for rows.Next() {
		var id, rowKey string
		if err := rows.Scan(&id, &rowKey); err != nil {
			return "", err
		}
		if strings.EqualFold(rowKey, key) {
			if found != "" {
				return "", policyErr("proxy_profile_not_found", "The selected proxy profile does not exist.")
			}
			found = strings.ToLower(id)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if found == "" {
		return "", policyErr("proxy_profile_not_found", "The selected proxy profile does not exist.")
	}
	return found, nil
}

// formatGUIDFromBytes 16 字节 → 连字符 GUID 文本（.NET new Guid(span) 语义）。
func formatGUIDFromBytes(b []byte) string {
	h := hexOf(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func hexOf(b []byte) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, x := range b {
		out = append(out, hexdigits[x>>4], hexdigits[x&0x0f])
	}
	return string(out)
}

// BeginOperation 对齐 NetworkBoundOAuthClientFactory.BeginOperationAsync：登录等未落库操作的操作级上下文——
// 隔离键 = 新 Guid（N 格式），选择缺省 Legacy；先解析一次以冻结代理方案修订号（非代理方案为 nil）。
func (s *PolicyStore) BeginOperation(ctx context.Context, selection *AccountNetworkSelection) (NetworkOperationContext, error) {
	chosen := AccountNetworkSelection{Mode: ModeLegacy}
	if selection != nil {
		chosen = *selection
	}
	operation := NetworkOperationContext{
		IsolationKey: netpolicy.NewGuidN(),
		Selection:    chosen,
	}
	resolved, err := s.Resolve(ctx, operation)
	if err != nil {
		return NetworkOperationContext{}, err
	}
	if resolved.Mode == ModeProxyProfile {
		revision := resolved.ProfileRevision
		operation.ExpectedProfileRevision = &revision
	}
	return operation, nil
}
