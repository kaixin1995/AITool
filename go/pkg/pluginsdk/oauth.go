package pluginsdk

import (
	"context"
	"time"
)

// AuthFlowKind OAuth 登录形态。
type AuthFlowKind string

const (
	FlowPkceCallback    AuthFlowKind = "pkce_callback"    // 授权码回调贴回（Codex/Google）
	FlowDeviceCodePoll  AuthFlowKind = "device_code_poll" // RFC 8628 设备码轮询（Kimi/通用厂商）
	FlowPluginPoll      AuthFlowKind = "plugin_poll"      // 登录会话轮询（WorkBuddy）
	FlowCredentialImport AuthFlowKind = "credential_import" // 凭证 JSON 导入（xAI）
)

// OAuthProviderPlugin 扩展点 7：统一 OAuth 账号供给与配额插件。
// 全部厂商平权：4 专用栈与 12 设备码厂商同构。
type OAuthProviderPlugin interface {
	Plugin
	VendorKey() string // codex/google/kimi/xai/workbuddy-cn/.../zcode
	AuthFlowKind() AuthFlowKind
	// DisplayName 前端展示名。
	DisplayName() string
	// Login 发起登录：返回前端展示载荷（授权 URL/设备码/轮询会话）。
	Login(ctx context.Context, rt Runtime) (any, error)
	// CompleteLogin 完成登录（回调贴回/轮询成功），返回写入账号表的载荷。
	CompleteLogin(ctx context.Context, rt Runtime, state map[string]any) (any, error)
	// Refresh 刷新凭据（预防性巡检与 401 单飞共用；实现内部自串行化）。
	Refresh(ctx context.Context, rt Runtime, account map[string]any) (map[string]any, error)
	// FetchModels 拉取并规范化该账号可用模型列表。
	FetchModels(ctx context.Context, rt Runtime, account map[string]any) ([]string, error)
	// FetchQuota 拉取原始配额并解析为窗口列表。
	FetchQuota(ctx context.Context, rt Runtime, account map[string]any) ([]QuotaWindow, error)
	// SelectDisablePercent 自动禁用判定口径：如 Antigravity 只取全部 Gemini 窗口最大值、
	// WorkBuddy 排除 wb_credits/wb_extra/wb_total 三积分窗口。
	SelectDisablePercent(windows []QuotaWindow) float64
}

// QuotaWindow 配额窗口（解析后的统一形态；Raw 保留原始 JSON 供落库回放）。
type QuotaWindow struct {
	Key          string         `json:"key"`          // five_hour/weekly/wb_credits/gemini-5h…
	Label        string         `json:"label,omitempty"`
	UsedPercent  float64        `json:"usedPercent"`
	ResetAt      time.Time      `json:"resetAt,omitempty"`
	DisplayOnly  bool           `json:"displayOnly,omitempty"` // 仅展示，不参与禁用判定
	Raw          map[string]any `json:"raw,omitempty"`
}

// 可选能力接口（Go 类型断言按需启用）：

// CooldownRecoverable Codex 式被动冷却（usage_limit_reached → QuotaCoolingUntil 到期恢复）。
type CooldownRecoverable interface {
	CooldownUntil(ctx context.Context, rt Runtime, account map[string]any) (time.Time, bool)
	ApplyCooldown(ctx context.Context, rt Runtime, account map[string]any, until time.Time) error
}

// ResetCreditsCapable Codex 手动重置 credits 查询/消耗。
type ResetCreditsCapable interface {
	ResetCreditsInfo(ctx context.Context, rt Runtime, account map[string]any) (any, error)
	ConsumeResetCredit(ctx context.Context, rt Runtime, account map[string]any) error
}

// QuotaHistoryCapable Codex 周期历史曲线。
type QuotaHistoryCapable interface {
	FetchQuotaHistory(ctx context.Context, rt Runtime, account map[string]any, since time.Time) (any, error)
}

// ExtraRoutesProvider 厂商专属管理接口（挂 /api/admin 下）。
type ExtraRoutesProvider interface {
	ExtraAdminRoutes() []RouteMount
}
