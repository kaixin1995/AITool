package pluginsdk

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
)

// RouteMount 路由挂载描述：chi 没有卸载 API，插件启停时内核整体重建路由树并原子替换。
type RouteMount struct {
	// Pattern 挂载前缀（如 "/api/admin/sites"、"/v1"）。
	Pattern string
	// Mount 在内核重建的子路由上注册具体端点；每次重建都会重新调用。
	Mount func(r chi.Router)
}

// InboundProtocolPlugin 扩展点 2：入站协议入口插件。
// 负责把外部客户端协议解析为统一 ProxyRequestEnvelope 并挂载对外端点。
type InboundProtocolPlugin interface {
	Plugin
	// ProtocolID 本入站协议标识。
	ProtocolID() ProtocolKind
	// Routes 对外端点集合（HTTP/WS）。
	Routes() []RouteMount
	// ParseEnvelope 从入站请求解析统一信封（AccessKey 校验由热路径统一做，
	// 本方法只负责协议形状解析：model/stream/effort/session seed 提取）。
	ParseEnvelope(ctx context.Context, r *http.Request, rawBody []byte) (*ProxyRequestEnvelope, *GatewayError)
	// FormatError 按客户端协议形态输出错误体（OpenAI error 对象/Anthropic error 事件/Responses error 事件）。
	FormatError(ctx context.Context, env *ProxyRequestEnvelope, gwErr *GatewayError) (status int, body []byte)
}
