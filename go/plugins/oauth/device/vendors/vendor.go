// Package vendors 定义 Device OAuth 12 厂商通用扩展点及 8 组协议适配器。
package vendors

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/headerprofile"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// ModelCatalogScope 模型目录权限范围。
type ModelCatalogScope int

const (
	CatalogAccountScoped ModelCatalogScope = 0
	CatalogPublicCatalog ModelCatalogScope = 1
)

// ErrModelUnauthorized 触发 ModelRefetch 的 401 标记错误（消息含 401 unauthorized）。
var ErrModelUnauthorized = errors.New("401 unauthorized: 上游模型目录返回 HTTP 401，账号凭证被拒绝")

// ErrCallbackUnsupported 默认不支持粘贴回调的厂商返回此错误。
var ErrCallbackUnsupported = errors.New("该厂商不支持回调地址粘贴，请使用轮询登录")

// TokenSet 单次登录/刷新获得的凭据集。
type TokenSet struct {
	AccessToken  string
	RefreshToken *string
	ExpiresAt    *time.Time
}

// StartResult 发起登录会话的返回载荷。
type StartResult struct {
	AuthorizeURL string
	UserCode     *string
	Instructions string
	SessionJSON  string
}

// PollResult 轮询/回调完成的结果。
type PollResult struct {
	IsPending          bool
	IsDenied           bool
	IsExpired          bool
	Error              *string
	Tokens             *TokenSet
	Email              *string
	ExternalUserID     *string
	DisplayName        *string
	ExtraJSON          *string
	NextAuthorizeURL   *string
	UpdatedSessionJSON *string
}

// Window 额度窗口 DTO（兼容前端 DeviceOAuthWindow 与巡检解析）。
type Window struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	UsedPercent        *float64 `json:"usedPercent"`
	ResetLabel         string   `json:"resetLabel"`
	ResetAtUtc         *string  `json:"resetAtUtc"`
	LimitWindowSeconds *int64   `json:"limitWindowSeconds"`
	resetAtTime        *time.Time
}

// ResetAt 返回解析后的 UTC 重置时间（供巡检与排序使用）。
func (w Window) ResetAt() *time.Time { return w.resetAtTime }

// WithResetAt 同时填充 JSON RFC3339 文本与内部 *time.Time。
func (w Window) WithResetAt(t *time.Time) Window {
	if t != nil {
		u := t.UTC()
		w.resetAtTime = &u
		s := u.Format(time.RFC3339Nano)
		w.ResetAtUtc = &s
	} else {
		w.resetAtTime = nil
		w.ResetAtUtc = nil
	}
	return w
}

// QuotaResult 额度查询/缓存解析结果。
type QuotaResult struct {
	Success                 bool
	Error                   *string
	CredentialInvalid       bool
	UpstreamUnauthorized    bool
	AccessTokenUnauthorized bool
	PlanType                *string
	RawJSON                 string
	Windows                 []Window
}

// ChatSiteConfig 聊天转发站点配置；nil 表示仅额度托管。
type ChatSiteConfig struct {
	BaseURL                  string
	ProtocolType             string
	SupportsOpenAI           bool
	SupportsAnthropic        bool
	SupportsResponses        bool
	ExtraHeaders             map[string]string
	DomainIdentityHeaderName string
}

// ModelSpec 默认静态模型条目。
type ModelSpec struct {
	Slug        string
	DisplayName string
}

// RemoteModel 上游拉取的远端模型条目。
type RemoteModel struct {
	Slug        string
	DisplayName string
}

// Vendor 单厂商适配契约（对齐 .NET IDeviceOAuthVendor）。
type Vendor interface {
	VendorKey() string
	Label() string
	DefaultModels() []ModelSpec
	SupportsModelFetch() bool
	CatalogScope() ModelCatalogScope
	ChatSiteConfig() *ChatSiteConfig
	RefreshLead() time.Duration
	StartSignIn(ctx context.Context) (StartResult, error)
	PollSignIn(ctx context.Context, sessionJSON string) (PollResult, error)
	CompleteWithCallback(ctx context.Context, sessionJSON, callbackURL string) (PollResult, error)
	RefreshToken(ctx context.Context, current TokenSet, extraJSON *string) (TokenSet, error)
	FetchModels(ctx context.Context, token TokenSet, extraJSON *string) ([]RemoteModel, error)
	QueryQuota(ctx context.Context, token TokenSet, extraJSON *string) (QuotaResult, error)
	ParseCachedQuota(rawJSON string) *QuotaResult
}

// HeaderProfileLookup 按 Key 查询请求头档案（Claude 公共模型目录读取 ClaudeCodeDesktop UA 用）。
type HeaderProfileLookup interface {
	GetByKey(key string) (headerprofile.Profile, bool)
}

// Deps 构造 12 厂商的公共依赖。
type Deps struct {
	HTTPClient *http.Client // 非网络绑定场景的默认客户端（metadata-only 查询使用）
	Profiles   HeaderProfileLookup
	Now        func() time.Time
}

// Registry 注册表（按固定顺序保留全部 12 厂商元数据 + 网络绑定工厂）。
type Registry struct {
	deps    Deps
	ordered []Vendor
	byKey   map[string]Vendor
}

// NewRegistry 创建包含 12 个内置厂商的注册表。
func NewRegistry(d Deps) *Registry {
	if d.HTTPClient == nil {
		d.HTTPClient = &http.Client{Timeout: 20 * time.Second}
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	list := []Vendor{
		NewMiniMaxVendor(d.HTTPClient, false, d.Now),
		NewMiniMaxVendor(d.HTTPClient, true, d.Now),
		NewWorkBuddyVendor(d.HTTPClient, false, d.Now),
		NewWorkBuddyVendor(d.HTTPClient, true, d.Now),
		NewQoderVendor(d.HTTPClient, false, d.Now),
		NewQoderVendor(d.HTTPClient, true, d.Now),
		NewTraeVendor(d.HTTPClient, false, d.Now),
		NewTraeVendor(d.HTTPClient, true, d.Now),
		NewKiroVendor(d.HTTPClient, d.Now),
		NewCopilotVendor(d.HTTPClient, d.Now),
		NewClaudeVendor(d.HTTPClient, d.Profiles, d.Now),
		NewZCodeVendor(d.HTTPClient, d.Now),
	}
	byKey := make(map[string]Vendor, len(list))
	for _, v := range list {
		byKey[strings.ToLower(v.VendorKey())] = v
	}
	return &Registry{deps: d, ordered: list, byKey: byKey}
}

// All 返回全部已注册厂商（只读元数据视图）。
func (r *Registry) All() []Vendor {
	out := make([]Vendor, len(r.ordered))
	copy(out, r.ordered)
	return out
}

// Find 按 vendorKey 查找厂商（大小写不敏感）。
func (r *Registry) Find(key string) Vendor {
	return r.byKey[strings.ToLower(strings.TrimSpace(key))]
}

// NewBound 创建携带账号/操作专用 HTTP 客户端的新厂商实例（对齐 NetworkBoundDeviceOAuthVendorFactory）。
func (r *Registry) NewBound(key string, client *http.Client) (Vendor, error) {
	if client == nil {
		client = r.deps.HTTPClient
	}
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "minimax-cn":
		return NewMiniMaxVendor(client, false, r.deps.Now), nil
	case "minimax-global":
		return NewMiniMaxVendor(client, true, r.deps.Now), nil
	case "workbuddy-cn":
		return NewWorkBuddyVendor(client, false, r.deps.Now), nil
	case "workbuddy-global":
		return NewWorkBuddyVendor(client, true, r.deps.Now), nil
	case "qoder":
		return NewQoderVendor(client, false, r.deps.Now), nil
	case "qoder-cn":
		return NewQoderVendor(client, true, r.deps.Now), nil
	case "trae-cn":
		return NewTraeVendor(client, false, r.deps.Now), nil
	case "trae-global":
		return NewTraeVendor(client, true, r.deps.Now), nil
	case "kiro":
		return NewKiroVendor(client, r.deps.Now), nil
	case "copilot":
		return NewCopilotVendor(client, r.deps.Now), nil
	case "claude":
		return NewClaudeVendor(client, r.deps.Profiles, r.deps.Now), nil
	case "zcode":
		return NewZCodeVendor(client, r.deps.Now), nil
	default:
		return nil, netpolicy.Err("unknown_vendor", "The OAuth vendor is not registered.")
	}
}

// ---- Policy-validated wrapper (对齐 NetworkBoundDeviceOAuthVendorFactory.ValidatedVendor) ----

// PolicyValidator 发送前后校验账号/操作网络策略的回调。
type PolicyValidator func(ctx context.Context) error

// BoundVendorFactory 为每个操作/账号构造绑定了出口网络的 Vendor 实例。
type BoundVendorFactory struct {
	Registry       *Registry
	Operations     netpolicy.OperationPreparer
	NetworkFactory netpolicy.BoundClientFactory
	ResolveOp      func(ctx context.Context, op netpolicy.NetworkOperationContext) error
	ResolveAccount func(ctx context.Context, account netpolicy.AccountIdentity) error
	RequestTimeout time.Duration
}

// NewBoundVendorFactory 构造绑定工厂。
func NewBoundVendorFactory(reg *Registry, ops netpolicy.OperationPreparer, netFactory netpolicy.BoundClientFactory) *BoundVendorFactory {
	return &BoundVendorFactory{
		Registry:       reg,
		Operations:     ops,
		NetworkFactory: netFactory,
		RequestTimeout: 20 * time.Second,
	}
}

// PrepareOperation 创建并校验未落库操作级网络上下文。
func (f *BoundVendorFactory) PrepareOperation(ctx context.Context, selection *netpolicy.AccountNetworkSelection) (netpolicy.NetworkOperationContext, error) {
	return netpolicy.PrepareOperation(ctx, f.Operations, selection)
}

// ForOperation 返回绑定到操作级出口网络的 Vendor。
func (f *BoundVendorFactory) ForOperation(vendorKey string, op netpolicy.NetworkOperationContext, purpose string) (Vendor, error) {
	if f.Registry.Find(vendorKey) == nil {
		return nil, netpolicy.Err("unknown_vendor", "The OAuth vendor is not registered.")
	}
	timeout := f.timeout()
	var client *http.Client
	if f.NetworkFactory != nil {
		client = &http.Client{
			Transport: f.NetworkFactory.NewOperationRoundTripper(op, purpose),
			Timeout:   timeout,
			CheckRedirect: disableAllRedirects,
		}
	} else {
		client = &http.Client{Timeout: timeout, CheckRedirect: disableAllRedirects}
	}
	inner, err := f.Registry.NewBound(vendorKey, client)
	if err != nil {
		return nil, err
	}
	return &validatedVendor{
		inner:   inner,
		timeout: timeout,
		validate: func(ctx context.Context) error {
			if f.ResolveOp != nil {
				return f.ResolveOp(ctx, op)
			}
			return nil
		},
	}, nil
}

// ForAccount 返回绑定到持久账号出口网络的 Vendor。
func (f *BoundVendorFactory) ForAccount(vendorKey, accountID string, deleted bool, purpose string) (Vendor, error) {
	if accountID == "" || accountID == "00000000-0000-0000-0000-000000000000" || deleted {
		return nil, netpolicy.Err("account_not_found", "The account does not exist.")
	}
	if f.Registry.Find(vendorKey) == nil {
		return nil, netpolicy.Err("unknown_vendor", "The OAuth vendor is not registered.")
	}
	ident := netpolicy.AccountIdentity{ProviderKey: "device-oauth", AccountID: accountID}
	timeout := f.timeout()
	var client *http.Client
	if f.NetworkFactory != nil {
		client = &http.Client{
			Transport: f.NetworkFactory.NewRoundTripper(ident, purpose),
			Timeout:   timeout,
			CheckRedirect: disableAllRedirects,
		}
	} else {
		client = &http.Client{Timeout: timeout, CheckRedirect: disableAllRedirects}
	}
	inner, err := f.Registry.NewBound(vendorKey, client)
	if err != nil {
		return nil, err
	}
	return &validatedVendor{
		inner:   inner,
		timeout: timeout,
		validate: func(ctx context.Context) error {
			if f.ResolveAccount != nil {
				return f.ResolveAccount(ctx, ident)
			}
			return nil
		},
	}, nil
}

func (f *BoundVendorFactory) timeout() time.Duration {
	if f.RequestTimeout > 0 {
		return f.RequestTimeout
	}
	return 20 * time.Second
}

func disableAllRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

type validatedVendor struct {
	inner    Vendor
	timeout  time.Duration
	validate PolicyValidator
}

func (v *validatedVendor) VendorKey() string                  { return v.inner.VendorKey() }
func (v *validatedVendor) Label() string                      { return v.inner.Label() }
func (v *validatedVendor) DefaultModels() []ModelSpec         { return v.inner.DefaultModels() }
func (v *validatedVendor) SupportsModelFetch() bool           { return v.inner.SupportsModelFetch() }
func (v *validatedVendor) CatalogScope() ModelCatalogScope    { return v.inner.CatalogScope() }
func (v *validatedVendor) ChatSiteConfig() *ChatSiteConfig    { return v.inner.ChatSiteConfig() }
func (v *validatedVendor) RefreshLead() time.Duration         { return v.inner.RefreshLead() }
func (v *validatedVendor) ParseCachedQuota(raw string) *QuotaResult { return v.inner.ParseCachedQuota(raw) }

func (v *validatedVendor) StartSignIn(ctx context.Context) (StartResult, error) {
	return runValidated(ctx, v.timeout, v.validate, nil, func(bctx context.Context) (StartResult, error) {
		return v.inner.StartSignIn(bctx)
	})
}

func (v *validatedVendor) PollSignIn(ctx context.Context, sessionJSON string) (PollResult, error) {
	return runValidated(ctx, v.timeout, v.validate, failedPoll, func(bctx context.Context) (PollResult, error) {
		return v.inner.PollSignIn(bctx, sessionJSON)
	})
}

func (v *validatedVendor) CompleteWithCallback(ctx context.Context, sessionJSON, callbackURL string) (PollResult, error) {
	return runValidated(ctx, v.timeout, v.validate, failedPoll, func(bctx context.Context) (PollResult, error) {
		return v.inner.CompleteWithCallback(bctx, sessionJSON, callbackURL)
	})
}

func (v *validatedVendor) RefreshToken(ctx context.Context, current TokenSet, extraJSON *string) (TokenSet, error) {
	return runValidated(ctx, v.timeout, v.validate, nil, func(bctx context.Context) (TokenSet, error) {
		return v.inner.RefreshToken(bctx, current, extraJSON)
	})
}

func (v *validatedVendor) FetchModels(ctx context.Context, token TokenSet, extraJSON *string) ([]RemoteModel, error) {
	return runValidated(ctx, v.timeout, v.validate, func(m []RemoteModel) bool { return len(m) == 0 }, func(bctx context.Context) ([]RemoteModel, error) {
		return v.inner.FetchModels(bctx, token, extraJSON)
	})
}

func (v *validatedVendor) QueryQuota(ctx context.Context, token TokenSet, extraJSON *string) (QuotaResult, error) {
	return runValidated(ctx, v.timeout, v.validate, func(q QuotaResult) bool { return !q.Success }, func(bctx context.Context) (QuotaResult, error) {
		return v.inner.QueryQuota(bctx, token, extraJSON)
	})
}

func failedPoll(r PollResult) bool {
	return r.Tokens == nil && (r.IsDenied || r.IsExpired || (r.Error != nil && *r.Error != ""))
}

func runValidated[T any](ctx context.Context, timeout time.Duration, validate PolicyValidator, failed func(T) bool, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if validate != nil {
		if err := validate(bctx); err != nil {
			return zero, err
		}
	}
	res, err := fn(bctx)
	if err != nil {
		if bctx.Err() != nil {
			return zero, err
		}
		if validate != nil {
			if verr := validate(bctx); verr != nil {
				var pe *netpolicy.PolicyError
				if errors.As(verr, &pe) {
					return zero, verr
				}
			}
		}
		return zero, err
	}
	if failed != nil && failed(res) && validate != nil && bctx.Err() == nil {
		if verr := validate(bctx); verr != nil {
			var pe *netpolicy.PolicyError
			if errors.As(verr, &pe) {
				return zero, verr
			}
		}
	}
	return res, nil
}

// ---- 公共小工具函数 ----

func strPtr(s string) *string    { return &s }
func floatPtr(v float64) *float64 { return &v }
func int64Ptr(v int64) *int64  { return &v }

func optStrPtr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func base64URL(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func newUUID() string {
	b := randomBytes(16)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func newUUIDNoDash() string {
	return strings.ReplaceAll(newUUID(), "-", "")
}

func pkcePair(verifierBytes int) (verifier, challenge string) {
	verifier = base64URL(randomBytes(verifierBytes))
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64URL(sum[:])
	return verifier, challenge
}

func readBodyLimited(r *http.Response, limit int64) (string, error) {
	if limit <= 0 {
		limit = 8 << 20
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit))
	return string(data), err
}

func truncateText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func jsonGetString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func jsonGetNumber(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func jsonGetBool(m map[string]any, key string) (bool, bool) {
	if m == nil {
		return false, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return false, false
	}
	b, ok := v.(bool)
	return b, ok
}

func jsonGetMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	sub, _ := v.(map[string]any)
	return sub
}

func tryParseObject(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil
	}
	return m
}

func tryGetExtraString(extraJSON *string, key string) string {
	if extraJSON == nil || strings.TrimSpace(*extraJSON) == "" {
		return ""
	}
	return jsonGetString(tryParseObject(*extraJSON), key)
}

func postFormJSON(ctx context.Context, client *http.Client, targetURL string, form url.Values) (int, map[string]any, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	text, err := readBodyLimited(resp, 4<<20)
	if err != nil {
		return resp.StatusCode, nil, "", err
	}
	return resp.StatusCode, tryParseObject(text), text, nil
}

func refreshRefusedError(msg string) error {
	return &oauthcore.RefreshRefusedError{Reason: msg}
}

func isRefreshRefusedErr(err error) bool {
	var rerr *oauthcore.RefreshRefusedError
	return errors.As(err, &rerr)
}

var _ = sync.Mutex{}
