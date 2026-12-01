;; Tier 3B Wasm Example Module (for -tags wasm_plugins / wazero sandbox)
;; Equivalent compiled binary in internal/bridge/wasm/wasm_test.go adds +10 to base route score.
(module
  (func (export "score") (param $base i32) (result i32)
    (i32.add (local.get $base) (i32.const 10))
  )
)
