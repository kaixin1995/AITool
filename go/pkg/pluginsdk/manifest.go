// Package pluginsdk 定义 AI-Tool 微内核的稳定插件契约层：
// Plugin 生命周期、12 大一等扩展点接口、清单与公共 DTO。
// 契约一旦发布尽量只增不改；内核与全部内置插件均依赖本包。
package pluginsdk

import "encoding/json"

// Capability 声明插件的能力/权限边界，内核据此做最小授权与审计。
type Capability string

const (
	CapNetworkOutbound Capability = "NetworkOutbound" // 允许发起出站网络请求
	CapStorageRead     Capability = "StorageRead"     // 允许读取 SQLite 存储
	CapStorageWrite    Capability = "StorageWrite"    // 允许写 SQLite 存储
	CapSecretsRead     Capability = "SecretsRead"     // 允许读取密钥库
	CapAdminRoutes     Capability = "AdminRoutes"     // 允许挂载 /api/admin/* 路由
	CapProxyHooks      Capability = "ProxyHooks"      // 允许参与代理热路径
	CapBackgroundJobs  Capability = "BackgroundJobs"  // 允许注册后台任务
)

// 插件分类（Category），用于插件中心展示与批量启停。
const (
	CategoryStorage    = "storage"
	CategoryNetwork    = "network"
	CategoryProxy      = "proxy"
	CategoryProtocol   = "protocol"
	CategoryOAuth      = "oauth"
	CategoryAdmin      = "admin"
	CategoryGateway    = "gateway"
	CategoryDevTools   = "devtools"
	CategoryFoundation = "foundation"
)

// PluginDep 描述插件对其他插件的依赖。
type PluginDep struct {
	ID       string `json:"id"`
	Optional bool   `json:"optional,omitempty"` // 可选依赖缺失不阻断启动
}

// PluginManifest 插件元信息清单。
type PluginManifest struct {
	ID             string          `json:"id"` // 全局唯一，如 "aitool.protocol.gemini"
	Name           string          `json:"name"`
	Version        string          `json:"version"`
	Category       string          `json:"category"`
	Source         string          `json:"source,omitempty"` // builtin / declarative / sidecar / wasm
	Dependencies   []PluginDep     `json:"dependencies,omitempty"`
	Capabilities   []Capability    `json:"capabilities,omitempty"`
	DefaultEnabled bool            `json:"defaultEnabled"`
	ConfigSchema   json.RawMessage `json:"configSchema,omitempty"` // JSON Schema，供插件中心生成配置表单
	Description    string          `json:"description,omitempty"`
}

// HasCapability 返回清单是否声明了某能力。
func (m PluginManifest) HasCapability(c Capability) bool {
	for _, v := range m.Capabilities {
		if v == c {
			return true
		}
	}
	return false
}

// DependsOn 返回清单是否直接依赖某插件。
func (m PluginManifest) DependsOn(id string) bool {
	for _, d := range m.Dependencies {
		if d.ID == id {
			return true
		}
	}
	return false
}
