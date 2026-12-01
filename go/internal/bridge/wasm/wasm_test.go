//go:build wasm_plugins

package wasm

import (
	"context"
	"testing"
)

func TestWazeroRouteScorerSandboxExecution(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine()
	defer eng.Close(ctx)

	if !eng.Enabled() {
		t.Fatal("expected wasm engine enabled under -tags wasm_plugins")
	}

	// Minimal valid WebAssembly 1.0 module:
	// (module (func (export "score") (param i32) (result i32) (i32.add (local.get 0) (i32.const 10))))
	wasmBin := []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, // magic + version
		0x01, 0x06, 0x01, 0x60, 0x01, 0x7f, 0x01, 0x7f, // type section: (i32) -> i32
		0x03, 0x02, 0x01, 0x00, // func section
		0x07, 0x09, 0x01, 0x05, 's', 'c', 'o', 'r', 'e', 0x00, 0x00, // export "score"
		0x0a, 0x09, 0x01, 0x07, 0x00, 0x20, 0x00, 0x41, 0x0a, 0x6a, 0x0b, // code: local.get 0 + i32.const 10
	}

	if err := eng.LoadBytes(ctx, ModuleSpec{ID: "wasm.scorer", Name: "Example Wasm Scorer", TimeoutMillis: 200}, wasmBin); err != nil {
		t.Fatalf("LoadBytes failed: %v", err)
	}
	got, err := eng.CallInt32(ctx, "wasm.scorer", "score", 32)
	if err != nil || got != 42 {
		t.Fatalf("CallInt32 score(32) = %d, err = %v (want 42)", got, err)
	}
	if err := eng.Unload(ctx, "wasm.scorer"); err != nil {
		t.Fatalf("Unload failed: %v", err)
	}
}
