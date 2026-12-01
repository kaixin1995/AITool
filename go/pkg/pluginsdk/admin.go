package pluginsdk

import (
	"context"
	"encoding/json"
)

// AdminModulePlugin 扩展点 11：管理端 API 模块插件。
type AdminModulePlugin interface {
	Plugin
}

// 特性开关 → 插件 ID 的历史映射（老前端开关与内核状态双向同步，Phase 2 落地）。
const (
	SwitchOAuthFeatures           = "OAuthFeaturesEnabled"
	SwitchDeveloperFeatures       = "DeveloperFeaturesEnabled"
	SwitchDeveloperTrace          = "DeveloperTraceEnabled"
	SwitchDeveloperDumps          = "DeveloperDumpsEnabled"
	SwitchDeveloperDiagnostics    = "DeveloperDiagnosticsEnabled"
	SwitchDeveloperHeaderProfiles = "DeveloperHeaderProfilesEnabled"
	SwitchDeveloperSqlMigrations  = "DeveloperSqlMigrationsEnabled"
	SwitchAccountInspection       = "OAuthInspectionEnabled"
)

// PagedRequest 管理端通用分页入参。
type PagedRequest struct {
	Page     int    `json:"page"`
	PageSize int    `json:"pageSize"`
	Keyword  string `json:"keyword"`
}

// ControlPlaneAction 插件中心控制面动作（内核自带 /api/admin/plugins/*）。
type ControlPlaneAction string

const (
	ControlList      ControlPlaneAction = "list"
	ControlEnable    ControlPlaneAction = "enable"
	ControlDisable   ControlPlaneAction = "disable"
	ControlReload    ControlPlaneAction = "reload"
	ControlGetConfig ControlPlaneAction = "get-config"
	ControlSetConfig ControlPlaneAction = "set-config"
)

// PluginInfo 控制面返回的插件状态视图。
type PluginInfo struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	Version         string          `json:"version"`
	Category        string          `json:"category"`
	Source          string          `json:"source,omitempty"`
	State           PluginState     `json:"state"`
	Capabilities    []Capability    `json:"capabilities"`
	Dependencies    []string        `json:"dependencies"`
	Dependents      []string        `json:"dependents,omitempty"`
	ExtensionPoints []string        `json:"extensionPoints,omitempty"`
	DefaultEnabled  bool            `json:"defaultEnabled"`
	Config          json.RawMessage `json:"config,omitempty"`
	Error           string          `json:"error,omitempty"`
}

// PluginControlPlane 插件中心控制面（由内核实现，宿主挂载 /api/admin/plugins）。
type PluginControlPlane interface {
	List(ctx context.Context) ([]PluginInfo, error)
	Enable(ctx context.Context, id string) error
	Disable(ctx context.Context, id string) error
	Reload(ctx context.Context, id string) error
	GetConfig(ctx context.Context, id string) (json.RawMessage, error)
	SetConfig(ctx context.Context, id string, cfg json.RawMessage) error
}
