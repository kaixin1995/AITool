//go:build wasm_plugins

package wasm

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

type loadedModule struct {
	spec ModuleSpec
	mod  api.Module
}

type wazeroEngine struct {
	mu      sync.Mutex
	rt      wazero.Runtime
	modules map[string]loadedModule
}

// NewEngine 构建启用 memory caps 与 context 超时取消的零 CGO wazero 沙箱引擎。
func NewEngine() Engine {
	cfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(64). // 64 pages = 4 MiB max per sandbox instance
		WithCloseOnContextDone(true)
	return &wazeroEngine{
		rt:      wazero.NewRuntimeWithConfig(context.Background(), cfg),
		modules: make(map[string]loadedModule),
	}
}

func (e *wazeroEngine) Enabled() bool { return true }

func (e *wazeroEngine) Status() RuntimeStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	ids := make([]string, 0, len(e.modules))
	for id := range e.modules {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return RuntimeStatus{Enabled: true, LoadedIDs: ids, BuildTagHint: "wasm_plugins active"}
}

func (e *wazeroEngine) LoadBytes(ctx context.Context, spec ModuleSpec, wasmBytes []byte) error {
	if spec.ID == "" {
		return fmt.Errorf("wasm module id required")
	}
	compiled, err := e.rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		return err
	}
	mod, err := e.rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName(spec.ID))
	if err != nil {
		_ = compiled.Close(ctx)
		return err
	}

	e.mu.Lock()
	if old, ok := e.modules[spec.ID]; ok {
		_ = old.mod.Close(ctx)
	}
	e.modules[spec.ID] = loadedModule{spec: spec, mod: mod}
	e.mu.Unlock()
	return nil
}

func (e *wazeroEngine) CallInt32(ctx context.Context, moduleID, funcName string, arg int32) (int32, error) {
	e.mu.Lock()
	lm, ok := e.modules[moduleID]
	e.mu.Unlock()
	if !ok {
		return 0, fmt.Errorf("wasm module not loaded: %s", moduleID)
	}
	timeout := time.Duration(lm.spec.TimeoutMillis) * time.Millisecond
	if timeout <= 0 {
		timeout = 500 * time.Millisecond
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fn := lm.mod.ExportedFunction(funcName)
	if fn == nil {
		return 0, fmt.Errorf("wasm exported function not found: %s", funcName)
	}
	res, err := fn.Call(cctx, uint64(uint32(arg)))
	if err != nil {
		return 0, err
	}
	if len(res) == 0 {
		return 0, nil
	}
	return int32(res[0]), nil
}

func (e *wazeroEngine) Unload(ctx context.Context, moduleID string) error {
	e.mu.Lock()
	lm, ok := e.modules[moduleID]
	delete(e.modules, moduleID)
	e.mu.Unlock()
	if ok && lm.mod != nil {
		return lm.mod.Close(ctx)
	}
	return nil
}

func (e *wazeroEngine) Close(ctx context.Context) error {
	e.mu.Lock()
	e.modules = map[string]loadedModule{}
	e.mu.Unlock()
	return e.rt.Close(ctx)
}
