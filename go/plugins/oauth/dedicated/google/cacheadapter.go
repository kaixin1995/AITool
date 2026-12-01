package google

// 缓存失效适配器（宿主把 metadata cache 的总失效钩子接进分域接口）。

// cacheAdapter 把单一失效函数包装为 CacheInvalidator（对齐 oauthcore.InvalidateAll 的宿主形态）。
type cacheAdapter struct{ invalidate func() }

// NewCacheAdapter 宿主装配用：分域失效统一落到总失效钩子。
func NewCacheAdapter(invalidate func()) CacheInvalidator {
	return cacheAdapter{invalidate: invalidate}
}

func (a cacheAdapter) InvalidateRouteTargets()   { a.invalidate() }
func (a cacheAdapter) InvalidateModelMetadata()  { a.invalidate() }
func (a cacheAdapter) InvalidateGoogleAccounts() { a.invalidate() }
