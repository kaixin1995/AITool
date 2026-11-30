// Package migrate 离线迁移工具（G1.6）：
// import-secrets——导入 .NET DataProtection 解密导出包，用 .aitool-master.key
// 重加密写回老库（ProxyProfiles 凭据 + SessionIsolationKeys v1→v2 Raw 化）；
// verify-db——老库结构校验（30 表 + PluginStates + 行计数报告）。
package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"

	"github.com/kaixin1995/AITool/go/internal/crypto"
)

// ExportPackage .NET 侧一次性导出包（DataProtection 解密后的明文形态；
// 导出脚本见 go/tools/dotnet-secret-export.example.cs，仅本地运行不入部署机）。
type ExportPackage struct {
	// ProxyProfiles 出站代理凭据（按 Profile Id 定位）。
	ProxyProfiles []ProxyProfileSecrets `json:"proxyProfiles"`
	// SessionIsolationKeys v1 会话隔离主密钥明文（Base64 原始字节）。
	SessionIsolationKeys []SessionKeySecret `json:"sessionIsolationKeys"`
}

type ProxyProfileSecrets struct {
	ID           string  `json:"id"` // ProxyProfiles.Id
	Username     *string `json:"username"`
	Password     *string `json:"password"`
	LegacyConfig *string `json:"legacyConfiguration"`
}

type SessionKeySecret struct {
	ID    int    `json:"id"` // SessionIsolationKeys.Id
	Plain string `json:"plainBase64"`
}

// ImportSecrets 执行导入：Vault 重加密 → 写回老库。幂等（重复导入同值安全）。
func ImportSecrets(ctx context.Context, db *sql.DB, vault *crypto.Vault, exportPath string) (ImportReport, error) {
	var rep ImportReport
	raw, err := os.ReadFile(exportPath)
	if err != nil {
		return rep, fmt.Errorf("migrate: 读取导出包失败: %w", err)
	}
	var pkg ExportPackage
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return rep, fmt.Errorf("migrate: 导出包 JSON 非法: %w", err)
	}

	for _, pp := range pkg.ProxyProfiles {
		if pp.Username != nil && *pp.Username != "" {
			if err := encryptInto(ctx, db, "ProxyProfiles", "ProtectedUsername", "Id = ?", pp.ID,
				vault, "proxy_profile", []byte(*pp.Username)); err != nil {
				return rep, err
			}
			rep.ProxyProfileFields++
		}
		if pp.Password != nil && *pp.Password != "" {
			if err := encryptInto(ctx, db, "ProxyProfiles", "ProtectedPassword", "Id = ?", pp.ID,
				vault, "proxy_profile", []byte(*pp.Password)); err != nil {
				return rep, err
			}
			rep.ProxyProfileFields++
		}
		if pp.LegacyConfig != nil && *pp.LegacyConfig != "" {
			if err := encryptInto(ctx, db, "ProxyProfiles", "ProtectedLegacyConfiguration", "Id = ?", pp.ID,
				vault, "proxy_profile", []byte(*pp.LegacyConfig)); err != nil {
				return rep, err
			}
			rep.ProxyProfileFields++
		}
	}

	for _, sk := range pkg.SessionIsolationKeys {
		plain, err := base64.StdEncoding.DecodeString(sk.Plain)
		if err != nil {
			return rep, fmt.Errorf("migrate: 会话密钥 %d Base64 非法: %w", sk.ID, err)
		}
		// v2 Raw 语义：Base64(原始 32 字节) 随库保存（.NET SessionIsolation:EnableRawV2 同构）
		rawStored := base64.StdEncoding.EncodeToString(plain)
		res, err := db.ExecContext(ctx,
			`UPDATE "SessionIsolationKeys" SET "Version" = 2, "ProtectedKey" = ? WHERE "Id" = ?`,
			rawStored, sk.ID)
		if err != nil {
			return rep, fmt.Errorf("migrate: 写会话密钥失败: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// 老库无此行：插入（元数据同步补指纹）
			fp := sha256Hex(rawStored)
			if _, err := db.ExecContext(ctx,
				`INSERT INTO "SessionIsolationKeys" ("Id","Version","ProtectedKey") VALUES (?,2,?)
				 ON CONFLICT("Id") DO UPDATE SET "Version"=2, "ProtectedKey"=excluded."ProtectedKey"`,
				sk.ID, rawStored); err != nil {
				return rep, fmt.Errorf("migrate: 插入会话密钥失败: %w", err)
			}
			_, _ = db.ExecContext(ctx,
				`INSERT INTO "SessionIsolationKeyMetadata" ("Id","Version","ProtectedKeyFingerprint") VALUES (?,2,?)
				 ON CONFLICT("Id") DO UPDATE SET "Version"=2, "ProtectedKeyFingerprint"=excluded."ProtectedKeyFingerprint"`,
				sk.ID, fp)
		} else {
			fp := sha256Hex(rawStored)
			_, _ = db.ExecContext(ctx,
				`UPDATE "SessionIsolationKeyMetadata" SET "Version" = 2, "ProtectedKeyFingerprint" = ? WHERE "Id" = ?`,
				fp, sk.ID)
		}
		rep.SessionKeys++
	}
	return rep, nil
}

// ImportReport 导入结果。
type ImportReport struct {
	ProxyProfileFields int
	SessionKeys        int
}

func encryptInto(ctx context.Context, db *sql.DB, table, col, where string, whereArg string,
	vault *crypto.Vault, purpose string, plaintext []byte) error {
	sealed, err := vault.Encrypt(purpose, plaintext)
	if err != nil {
		return fmt.Errorf("migrate: 加密失败（%s.%s）: %w", table, col, err)
	}
	sealedB64 := base64.StdEncoding.EncodeToString(sealed)
	q := fmt.Sprintf(`UPDATE "%s" SET "%s" = ? WHERE %s`, table, col, where)
	if _, err := db.ExecContext(ctx, q, sealedB64, whereArg); err != nil {
		return fmt.Errorf("migrate: 写回失败（%s.%s）: %w", table, col, err)
	}
	return nil
}

// VerifyReport 老库校验报告。
type VerifyReport struct {
	Tables        int
	MissingTables []string
	RowCounts     map[string]int64
	PluginStates  bool
}

var expectedTables = []string{
	"Sites", "SiteKeys", "CodexAccounts", "CodexQuotaPeriods", "GoogleAccounts", "KimiAccounts",
	"XaiAccounts", "DeviceOAuthAccounts", "ModelLibraryItems", "SiteModelMappings",
	"ModelHealthMonitors", "DetectionTasks", "DetectionTaskExecutions", "ProxyRouteEntries",
	"ProxyRouteRules", "ProxyAccessKeys", "ProxyUsageLogs", "GatewayRequestMetrics",
	"CompatibilityProfiles", "UpstreamReferenceOwners", "AccountPools", "AccountPoolMembers",
	"SystemRuntimeSettings", "QuotaRecheckSchedules", "AccountNetworkPolicies", "ProxyProfiles",
	"SessionIsolationKeys", "SessionIsolationKeyMetadata", "SqlMigrationExecutions", "RefreshToken",
}

// VerifyDB 结构校验（只读）。
func VerifyDB(ctx context.Context, db *sql.DB) (VerifyReport, error) {
	rep := VerifyReport{RowCounts: map[string]int64{}}
	for _, t := range expectedTables {
		var n int
		err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, t).Scan(&n)
		if err != nil {
			return rep, err
		}
		if n == 0 {
			rep.MissingTables = append(rep.MissingTables, t)
			continue
		}
		rep.Tables++
		var rows int64
		if err := db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM "%s"`, t)).Scan(&rows); err == nil {
			rep.RowCounts[t] = rows
		}
	}
	var hasPluginStates int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='PluginStates'`).Scan(&hasPluginStates)
	rep.PluginStates = hasPluginStates > 0
	return rep, nil
}

func sha256Hex(s string) string {
	sum := sha256Sum([]byte(s))
	return hexEncode(sum)
}

func sha256Sum(b []byte) []byte {
	h := sha256.New()
	h.Write(b)
	return h.Sum(nil)
}

func hexEncode(b []byte) string { return hex.EncodeToString(b) }
