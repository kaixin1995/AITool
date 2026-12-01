//go:build !wasm_plugins

package wasm

import (
	"context"
	"errors"
)

var ErrDisabled = errors.New("wasm bridge disabled in default build; compile with -tags wasm_plugins to enable wazero")

type noopEngine struct{}

// NewEngine 返回默认构建零开销空桩。
func NewEngine() Engine { return &noopEngine{} }

func (n *noopEngine) Enabled() bool { return false }
func (n *noopEngine) Status() RuntimeStatus {
	return RuntimeStatus{Enabled: false, LoadedIDs: []string{}, BuildTagHint: "-tags wasm_plugins"}
}
func (n *noopEngine) LoadBytes(context.Context, ModuleSpec, []byte) error { return ErrDisabled }
func (n *noopEngine) CallInt32(context.Context, string, string, int32) (int32, error) {
	return 0, ErrDisabled
}
func (n *noopEngine) Unload(context.Context, string) error { return nil }
func (n *noopEngine) Close(context.Context) error          { return nil }
