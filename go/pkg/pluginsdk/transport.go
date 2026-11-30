package pluginsdk

import (
	"context"
	"net/http"
	"time"
)

// UpstreamTransportPlugin 扩展点 4：上游传输、客户端指纹与网络隔离插件容器契约。
type UpstreamTransportPlugin interface {
	Plugin
}

// EmulationRequest 客户端特征伪装的输入（站点/模型/映射三层合并由调用方预处理）。
type EmulationRequest struct {
	PresetName  string // 预设档案名（OpenCode/ClaudeCode/CodexCli/ZCode/WorkBuddy/Antigravity/Custom…）
	Model       string
	ExtraHeader http.Header // 站点/模型/映射层的显式覆盖（最底层注入模板、显式配置覆盖）
}

// HeaderEmulationProvider 请求头模板预设 + 动态占位符求值。
type HeaderEmulationProvider interface {
	ResolveHeaders(ctx context.Context, req *EmulationRequest) (http.Header, error)
}

// UpstreamSendRequest 见 hooks.go（临发视图）。发送边界可调整头序/分块/压缩。
type UpstreamSendBoundary interface {
	Name() string
	// Apply 临发包前调整：旧残留头剥离、强制头序、chunked（ContentLength=-1）等。
	Apply(ctx context.Context, req *UpstreamSendRequest) error
}

// EgressIdentity 出口网络身份（64 池 LRU 按 Identity/Purpose/Mode/ProfileId/Revision 分池）。
type EgressIdentity struct {
	ProviderKey string // codex/google/kimi/xai/device-oauth/""=普通站点
	AccountID   string
	Purpose     string // forward/login/quota/model/…
	Mode        int    // 0=Legacy 1=Direct 2=ProxyProfile
	ProfileID   string
	Revision    int64 // 代理方案版本；变更即新池
}

// EgressLease 出口网络租约：持有期间连接池 entry 不被回收；用完必须 Release。
type EgressLease interface {
	Client() *http.Client // 禁自动重定向/禁 Cookie/显式代理凭据的客户端
	Release()
}

// EgressNetworkProvider 三态账号出口网络（Fail-Closed：Profile 不可用绝不静默直连）。
type EgressNetworkProvider interface {
	Acquire(ctx context.Context, ident EgressIdentity) (EgressLease, error)
}

// 保活/超时常用值（热路径与传输插件共享，避免魔法数散落）。
const (
	DefaultConnectTimeout    = 15 * time.Second
	DefaultFirstByteTimeout  = 120 * time.Second
	DefaultStreamIdleTimeout = 300 * time.Second
)
