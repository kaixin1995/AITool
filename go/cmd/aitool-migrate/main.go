// aitool-migrate 离线迁移 CLI（Phase 1 实现 import-secrets / verify-db；
// 当前为骨架占位，保证 workspace 构建完整）。
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "aitool-migrate: 子命令将在 Phase 1 提供（import-secrets / verify-db）")
	os.Exit(2)
}
