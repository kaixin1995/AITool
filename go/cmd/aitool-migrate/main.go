// aitool-migrate 离线迁移 CLI（G1.6）。
// 用法：
//
//	aitool-migrate import-secrets --db <aitool.db> --key <.aitool-master.key> --export <dotnet-export.json>
//	aitool-migrate verify-db      --db <aitool.db>
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/migrate"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	dbPath := flag.String("db", "aitool.db", "SQLite 数据库路径")
	keyPath := flag.String("key", ".aitool-master.key", "master key 路径")
	masterKeyAlias := flag.String("master-key", "", "master key 路径（--key 别名）")
	exportPath := flag.String("export", "", "DataProtection 解密导出包 JSON 路径")
	flag.CommandLine.Parse(os.Args[2:]) //nolint:errcheck
	if *masterKeyAlias != "" {
		*keyPath = *masterKeyAlias
	}

	ctx := context.Background()
	switch os.Args[1] {
	case "import-secrets":
		if *exportPath == "" {
			fmt.Fprintln(os.Stderr, "import-secrets 需要 --export")
			os.Exit(2)
		}
		vault, err := crypto.OpenVault(*keyPath)
		must(err)
		b, err := sqlite.Open(*dbPath, logging.Discard())
		must(err)
		defer b.Close() //nolint:errcheck
		rep, err := migrate.ImportSecrets(ctx, b.Writer(), vault, *exportPath)
		must(err)
		out, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println("导入完成：", string(out))
	case "verify-db":
		b, err := sqlite.Open(*dbPath, logging.Discard())
		must(err)
		defer b.Close() //nolint:errcheck
		rep, err := migrate.VerifyDB(ctx, b.Reader())
		must(err)
		out, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println("校验报告：", string(out))
		if len(rep.MissingTables) > 0 {
			os.Exit(1)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "用法: aitool-migrate <import-secrets|verify-db> --db <path> [--key <path>] [--export <path>]")
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "失败:", err)
		os.Exit(1)
	}
}
