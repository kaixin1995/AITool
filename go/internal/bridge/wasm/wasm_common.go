// Package wasm 提供 Tier 3B 纯 Go 零 CGO wazero Wasm 沙箱扩展桥（G9.4）：
// 默认构建（无 -tags wasm_plugins）仅编译空桩，不引入 wazero，占 0 字节运行时内存；
// 显式指定 -tags wasm_plugins 时启用完整 wazero 沙箱执行（路由评分 / JSON 过滤 / 额度表达式）。
package wasm

import "context"

// ModuleSpec 单个 .wasm 插件模块配置。
type ModuleSpec struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Path          string `json:"path"`
	MemoryPages   uint32 `json:"memoryPages,omitempty"`
	TimeoutMillis int    `json:"timeoutMillis,omitempty"`
}

// RuntimeStatus 报告当前构建是否启用 Wasm 运行时及已加载模块数。
type RuntimeStatus struct {
	Enabled      bool     `json:"enabled"`
	LoadedIDs    []string `json:"loadedIds"`
	BuildTagHint string   `json:"buildTagHint"`
}

// Engine 接口同时被禁用桩与 wazero 引擎实现。
type Engine interface {
	Enabled() bool
	Status() RuntimeStatus
	LoadBytes(ctx context.Context, spec ModuleSpec, wasmBytes []byte) error
	CallInt32(ctx context.Context, moduleID, funcName string, arg int32) (int32, error)
	Unload(ctx context.Context, moduleID string) error
	Close(ctx context.Context) error
}
