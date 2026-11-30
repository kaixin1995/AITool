package kernel

import (
	"fmt"
	"sync"
)

// ServiceBus 类型安全服务总线：插件间按 interface 解耦调用。
type ServiceBus struct {
	mu       sync.RWMutex
	services map[string]any
	owners   map[string]string // name → provider pluginID（禁用摘除用）
}

func newServiceBus() *ServiceBus {
	return &ServiceBus{services: map[string]any{}, owners: map[string]string{}}
}

// Provide 注册服务；同名重复注册报错。
func (b *ServiceBus) Provide(name string, svc any, owner string) error {
	if name == "" || svc == nil {
		return fmt.Errorf("kernel: 服务名与实例均不可为空")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, dup := b.services[name]; dup {
		return fmt.Errorf("kernel: 服务 %s 已由 %s 注册", name, b.owners[name])
	}
	b.services[name] = svc
	b.owners[name] = owner
	return nil
}

// Resolve 按名称解析。
func (b *ServiceBus) Resolve(name string) (any, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	svc, ok := b.services[name]
	return svc, ok
}

// RemoveByOwner 摘除某插件提供的全部服务。
func (b *ServiceBus) RemoveByOwner(owner string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for name, o := range b.owners {
		if o == owner {
			delete(b.services, name)
			delete(b.owners, name)
		}
	}
}
