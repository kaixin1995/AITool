package pluginsdk

import "context"

// GatewayToolPlugin 扩展点 12：统一工具插件。
// 实现一个即同时暴露到 HTTP 工具端点（/v1/tools/*）与无状态 MCP 端点（/mcp/aitool）。
type GatewayToolPlugin interface {
	Plugin
	ToolName() string
	Description() string
	// InputSchema JSON Schema（MCP tools/list 原样返回）。
	InputSchema() []byte
	Execute(ctx context.Context, rt Runtime, args jsonArgs) (ToolResult, error)
}

// ToolResult 工具执行结果。
type ToolResult struct {
	Content string `json:"content"` // 文本内容（MCP text content）
	IsError bool   `json:"isError,omitempty"`
}

// 内置工具名约定。
const (
	ToolWebSearch     = "aitool_search"
	ToolDescribeImage = "aitool_describe_image"
)
