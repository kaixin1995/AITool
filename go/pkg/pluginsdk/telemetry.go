package pluginsdk

import (
	"encoding/json"
	"time"
)

// jsonArgs 别名：工具/MCP 参数原始 JSON。
type jsonArgs = json.RawMessage

// TelemetrySinkPlugin 扩展点 12：可观测性 Sink（订阅 EventBus 的请求完成/账号禁用/熔断事件等）。
type TelemetrySinkPlugin interface {
	Plugin
}

// Event 事件总线信封。
type Event struct {
	Topic     string
	Time      time.Time
	Payload   any
	RequestID string
}
