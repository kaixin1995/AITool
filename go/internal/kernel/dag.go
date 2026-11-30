package kernel

import (
	"fmt"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// topoSort 按依赖做拓扑排序（返回激活顺序）；缺失依赖与循环依赖显式报错。
// optional 依赖缺失不阻断；必选依赖缺失报错。
func topoSort(entries []*pluginEntry) ([]string, error) {
	byID := make(map[string]*pluginEntry, len(entries))
	for _, e := range entries {
		byID[e.manifest.ID] = e
	}
	state := make(map[string]int, len(entries)) // 0=未访问 1=访问中 2=完成
	var order []string
	var visit func(id string) error
	visit = func(id string) error {
		switch state[id] {
		case 1:
			return fmt.Errorf("kernel: 插件依赖存在环: %s", id)
		case 2:
			return nil
		}
		e, ok := byID[id]
		if !ok {
			// 按需递归进入的依赖缺失：由调用方在依赖校验阶段处理
			return nil
		}
		state[id] = 1
		for _, dep := range e.manifest.Dependencies {
			depEntry, exists := byID[dep.ID]
			if !exists {
				if dep.Optional {
					continue
				}
				return fmt.Errorf("kernel: 插件 %s 的必选依赖 %s 未注册", id, dep.ID)
			}
			if err := visit(dep.ID); err != nil {
				return err
			}
			_ = depEntry
		}
		state[id] = 2
		order = append(order, id)
		return nil
	}
	for _, e := range entries {
		if err := visit(e.manifest.ID); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// activeDepsSatisfied 校验 id 的必选依赖是否全部处于 Active。
func (k *Kernel) activeDepsSatisfied(m pluginsdk.PluginManifest) error {
	for _, dep := range m.Dependencies {
		e, ok := k.registry.get(dep.ID)
		if !ok || e.state != pluginsdk.StateActive {
			if dep.Optional {
				continue
			}
			return fmt.Errorf("kernel: 依赖插件 %s 未激活", dep.ID)
		}
	}
	return nil
}
