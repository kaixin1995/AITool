package oauthcore

// CacheInvalidator 配置变更后的元数据缓存分域失效钩子（对齐 .NET ProxyRequestMetadataCache 的
// InvalidateRouteTargets / InvalidateModelMetadata / InvalidateCodexAccounts 等方法）。
// 各 OAuth 供给器与管理插件只依赖本接口；宿主以实际的元数据缓存实现。
type CacheInvalidator interface {
	InvalidateRouteTargets()
	InvalidateModelMetadata()
	InvalidateCodexAccounts()
}

// CacheHooks 以函数实现 CacheInvalidator（nil 函数为空操作）。
type CacheHooks struct {
	RouteTargets  func()
	ModelMetadata func()
	CodexAccounts func()
}

func (h *CacheHooks) InvalidateRouteTargets() {
	if h.RouteTargets != nil {
		h.RouteTargets()
	}
}

func (h *CacheHooks) InvalidateModelMetadata() {
	if h.ModelMetadata != nil {
		h.ModelMetadata()
	}
}

func (h *CacheHooks) InvalidateCodexAccounts() {
	if h.CodexAccounts != nil {
		h.CodexAccounts()
	}
}

// InvalidateAll 三个域指向同一函数（Go 元数据缓存当前整体失效）。
func InvalidateAll(f func()) CacheInvalidator {
	return &CacheHooks{RouteTargets: f, ModelMetadata: f, CodexAccounts: f}
}
