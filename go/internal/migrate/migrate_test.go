package migrate

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/storage"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

// G1.6 DoD：导出包 → Vault 重加密 → 写回 → 解密回读全链路 + verify-db 结构校验。
func TestImportSecretsEndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	b, err := sqlite.Open(filepath.Join(dir, "m.db"), logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close() //nolint:errcheck
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	vault, err := crypto.OpenVault(filepath.Join(dir, ".aitool-master.key"))
	if err != nil {
		t.Fatal(err)
	}

	// 造两条老库行：ProxyProfile（Protected 字段占位）+ v1 会话密钥
	ppID := "99999999-8888-7777-6666-555555555555"
	pp := &domain.ProxyProfile{
		Id: ppID, Key: "p-1", Name: "出口一", ProxyUrl: "http://proxy:8080", Revision: 1,
		IsEnabled: true, SortOrder: 0, CreatedAt: domain.NowDbTime(),
	}
	if err := storage.Insert(ctx, b.Writer(), pp); err != nil {
		t.Fatal(err)
	}
	keyPlain := make([]byte, 32)
	for i := range keyPlain {
		keyPlain[i] = byte(i)
	}
	// 导出包（模拟 .NET 解密产物）
	exportPath := filepath.Join(dir, "export.json")
	payload := `{"proxyProfiles":[{"id":"` + ppID + `","username":"alice","password":"p@ssw0rd-中文","legacyConfiguration":"http://alice:p%40ss@proxy:8080"}],` +
		`"sessionIsolationKeys":[{"id":1,"plainBase64":"` + base64.StdEncoding.EncodeToString(keyPlain) + `"}]}`
	if err := writeFile(exportPath, payload); err != nil {
		t.Fatal(err)
	}

	rep, err := ImportSecrets(ctx, b.Writer(), vault, exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ProxyProfileFields != 3 || rep.SessionKeys != 1 {
		t.Fatalf("报告异常: %+v", rep)
	}

	// 回读解密（与 egress/secrets.go 保持完全一致的分字段 purpose + 原始密文字节）
	var back domain.ProxyProfile
	if _, err := storage.QueryFirst(ctx, b.Reader(), &back, `Id = ? COLLATE NOCASE`, ppID); err != nil {
		t.Fatal(err)
	}
	dec := []byte(deref(back.ProtectedPassword))
	plain, err := vault.Decrypt("egress-proxy-profile-credentials.99999999888877776666555555555555.password", dec)
	if err != nil || string(plain) != "p@ssw0rd-中文" {
		t.Fatalf("密码解密不符: %v %s", err, plain)
	}
	// 跨 purpose 拒绝
	if _, err := vault.Decrypt("egress-proxy-profile-credentials.99999999888877776666555555555555.username", dec); err == nil {
		t.Fatal("跨用途解密未被拒绝")
	}

	// 会话密钥 v2 Raw 化 + 指纹
	var sk domain.SessionIsolationKey
	if _, err := storage.QueryFirst(ctx, b.Reader(), &sk, `Id = 1`); err != nil {
		t.Fatal(err)
	}
	if sk.Version != 2 {
		t.Fatalf("应升级 v2, got %d", sk.Version)
	}
	stored, err := base64.StdEncoding.DecodeString(sk.ProtectedKey)
	if err != nil || len(stored) != 32 {
		t.Fatalf("Raw 密钥形态异常: %v len=%d", err, len(stored))
	}
	for i := range keyPlain {
		if stored[i] != keyPlain[i] {
			t.Fatal("密钥字节不一致")
		}
	}

	// verify-db
	repDB, err := VerifyDB(ctx, b.Reader())
	if err != nil {
		t.Fatal(err)
	}
	if repDB.Tables != 30 || len(repDB.MissingTables) != 0 || !repDB.PluginStates {
		t.Fatalf("verify-db 异常: tables=%d missing=%v pluginStates=%v", repDB.Tables, repDB.MissingTables, repDB.PluginStates)
	}
	if repDB.RowCounts["ProxyProfiles"] != 1 {
		t.Fatalf("行计数异常: %v", repDB.RowCounts)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func writeFile(path, content string) error {
	return osWriteFile(path, []byte(content))
}

func osWriteFile(path string, data []byte) error { return os.WriteFile(path, data, 0o600) }
