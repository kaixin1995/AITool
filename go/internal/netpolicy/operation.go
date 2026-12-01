package netpolicy

// 登录/导入等「未落库操作」的网络操作上下文与选择构造（对齐 NetworkBoundOAuthClientFactory 的静态辅助）。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
)

// OperationPreparer 操作级网络上下文的构造方（*egress.PolicyStore 结构化满足；
// 对齐 NetworkBoundOAuthClientFactory.BeginOperationAsync）。
type OperationPreparer interface {
	BeginOperation(ctx context.Context, selection *AccountNetworkSelection) (NetworkOperationContext, error)
}

// NewGuidN 32 位十六进制（无连字符）——对齐 Guid.NewGuid().ToString("N")。
func NewGuidN() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b)
}

// PrepareOperation 对齐 PrepareOperationAsync：preparer 为 nil（网络策略服务不可用）时只允许无选择，
// 否则报 network_policy_unavailable；无选择时直接给出 Legacy 操作上下文。
func PrepareOperation(ctx context.Context, preparer OperationPreparer, selection *AccountNetworkSelection) (NetworkOperationContext, error) {
	if preparer != nil {
		return preparer.BeginOperation(ctx, selection)
	}
	if selection != nil {
		return NetworkOperationContext{}, Err("network_policy_unavailable", "Network policy services are unavailable.")
	}
	return NetworkOperationContext{
		IsolationKey: NewGuidN(),
		Selection:    AccountNetworkSelection{Mode: ModeLegacy},
	}, nil
}

// ImportSelection 对齐 NetworkBoundOAuthClientFactory.ImportSelection：未指定网络模式 → 无选择（nil）；
// 此时若带了代理方案 Id 则非法（A network mode is required）。
func ImportSelection(networkMode *int, proxyProfileID *string) (*AccountNetworkSelection, error) {
	if networkMode == nil {
		if proxyProfileID != nil {
			return nil, Err("invalid_network_selection", "A network mode is required.")
		}
		return nil, nil
	}
	return &AccountNetworkSelection{Mode: *networkMode, ProxyProfileID: proxyProfileID}, nil
}

// BoundClientFactory 账号/操作绑定的出口网络 RoundTripper（*egress.ClientFactory 结构化满足；
// 对齐 NetworkBoundOAuthClientFactory.CreateForAccount / CreateForOperation）。
// 每次发送按账号最新策略解析；绝不替换注入或共享的客户端。
type BoundClientFactory interface {
	NewRoundTripper(account AccountIdentity, purpose string) http.RoundTripper
	NewOperationRoundTripper(operation NetworkOperationContext, purpose string) http.RoundTripper
}
