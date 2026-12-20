package sqlite_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/storage"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func strPtr(s string) *string { return &s }

func TestSealPlaintextSecretsAndTransparentUnseal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "seal.db")

	// 1. 以明文模式创建库并写入全部 10 张表的历史明文敏感数据
	plainBackend, err := sqlite.Open(dbPath, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if err := plainBackend.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}

	now := domain.NewDbTime(time.Now().UTC())
	secrets := map[string]string{
		"siteApiKey":       "sk-legacy-site-api-key-9911",
		"siteHeaders":      `{"X-Secret-Header":"hdr-val-9912"}`,
		"siteEgress":       "socks5://user:pass-9913@10.0.0.1:1080",
		"siteKeyVal":       "sk-legacy-sitekey-9914",
		"siteKeyEgress":    "http://proxy-user:pw-9915@10.0.0.2:8080",
		"modelHeaders":     `{"X-Model-Sec":"mval-9916"}`,
		"mappingHeaders":   `{"X-Map-Sec":"mpval-9917"}`,
		"mappingEgress":    "socks5://map:pw-9918@10.0.0.3:1080",
		"accessPlainKey":   "ak-legacy-plain-9919",
		"codexAccess":      "codex-at-9920",
		"codexRefresh":     "codex-rt-9921",
		"codexId":          "codex-id-9922",
		"googleAccess":     "google-at-9923",
		"googleRefresh":    "google-rt-9924",
		"kimiAccess":       "kimi-at-9925",
		"kimiRefresh":      "kimi-rt-9926",
		"xaiAccess":        "xai-at-9927",
		"xaiRefresh":       "xai-rt-9928",
		"deviceAccess":     "dev-at-9929",
		"deviceRefresh":    "dev-rt-9930",
		"deviceExtraJson":  `{"clientSecret":"dev-extra-9931"}`,
		"insertedSiteKey":  "sk-new-inserted-9932",
		"updatedSiteKey":   "sk-new-updated-9933",
	}

	w := plainBackend.Writer()
	if err := storage.Insert(ctx, w, &domain.Site{
		Id: "site-1", Name: "TestSite", BaseUrl: "https://api.example.com",
		EndpointPathMode: "standard-root", ApiKey: secrets["siteApiKey"],
		ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true,
		CreatedAt: now, ExtraHeadersJson: strPtr(secrets["siteHeaders"]),
		ClientEmulation: "None", EgressProxyUrl: strPtr(secrets["siteEgress"]),
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, w, &domain.SiteKey{
		Id: "sk-1", SiteId: "site-1", KeyValue: secrets["siteKeyVal"],
		Priority: 1, IsEnabled: true, CreatedAt: now,
		EgressProxyUrl: strPtr(secrets["siteKeyEgress"]),
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, w, &domain.ModelLibraryItem{
		Id: "mdl-1", ModelName: "gpt-test", DisplayName: "gpt-test",
		ModelType: "chat", ClientEmulation: "None",
		ExtraHeadersJson: strPtr(secrets["modelHeaders"]), IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, w, &domain.SiteModelMapping{
		Id: "map-1", SiteId: "site-1", ModelLibraryItemId: "mdl-1",
		RemoteModelName: "gpt-test", LastStatus: "ok", IsEnabled: true,
		ClientEmulation: "None", ExtraHeadersJson: strPtr(secrets["mappingHeaders"]),
		EgressProxyUrl: strPtr(secrets["mappingEgress"]),
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, w, &domain.ProxyAccessKey{
		Id: "pak-1", KeyName: "legacy", PlainKey: secrets["accessPlainKey"],
		AccessKeyHash: "HASH1", MaskedValue: "ak-***", IsEnabled: true, AllowedRouteNames: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, w, &domain.CodexAccount{
		Id: "codex-1", DisplayName: "c1", AccessToken: strPtr(secrets["codexAccess"]),
		RefreshToken: strPtr(secrets["codexRefresh"]), IdToken: strPtr(secrets["codexId"]),
		LinkedSiteId: "site-1", IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, w, &domain.GoogleAccount{
		Id: "google-1", DisplayName: "g1", AccountKind: "antigravity",
		AccessToken: strPtr(secrets["googleAccess"]), RefreshToken: strPtr(secrets["googleRefresh"]),
		LinkedSiteId: "site-1", IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, w, &domain.KimiAccount{
		Id: "kimi-1", DisplayName: "k1", AccessToken: strPtr(secrets["kimiAccess"]),
		RefreshToken: strPtr(secrets["kimiRefresh"]), LinkedSiteId: "site-1",
		IsEnabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, w, &domain.XaiAccount{
		Id: "xai-1", DisplayName: "x1", AccessToken: strPtr(secrets["xaiAccess"]),
		RefreshToken: strPtr(secrets["xaiRefresh"]), LinkedSiteId: "site-1",
		IsEnabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, w, &domain.DeviceOAuthAccount{
		Id: "dev-1", VendorKey: "claude", DisplayName: "d1",
		AccessToken: strPtr(secrets["deviceAccess"]), RefreshToken: strPtr(secrets["deviceRefresh"]),
		ExtraJson: strPtr(secrets["deviceExtraJson"]), LinkedSiteId: "site-1",
		IsEnabled: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	_ = plainBackend.Close()

	// 2. 开启加密密钥库并用 OpenWithVault 打开、执行启动加固
	vault, err := crypto.OpenVault(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	prevCodec := storage.ActiveSecretCodec()
	storage.SetSecretCodec(vault)
	t.Cleanup(func() { storage.SetSecretCodec(prevCodec) })

	b, err := sqlite.OpenWithVault(dbPath, vault, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	sealedRows, sealedFields, err := b.SealPlaintextSecrets(ctx, vault, false)
	if err != nil {
		t.Fatalf("SealPlaintextSecrets failed: %v", err)
	}
	if sealedRows != 10 || sealedFields != 21 {
		t.Fatalf("加密统计不符: rows=%d fields=%d (want 10, 21)", sealedRows, sealedFields)
	}
	// 幂等二次运行不应重复加密
	rows2, fields2, err := b.SealPlaintextSecrets(ctx, vault, false)
	if err != nil || rows2 != 0 || fields2 != 0 {
		t.Fatalf("幂等加密统计异常: rows=%d fields=%d err=%v", rows2, fields2, err)
	}

	// 3. 验证通过正常 Reader 读出均为还原后的明文
	var gotSite domain.Site
	if ok, err := storage.QueryFirst(ctx, b.Reader(), &gotSite, `Id = ?`, "site-1"); err != nil || !ok {
		t.Fatalf("QueryFirst Site failed: ok=%v err=%v", ok, err)
	}
	if gotSite.ApiKey != secrets["siteApiKey"] || *gotSite.ExtraHeadersJson != secrets["siteHeaders"] || *gotSite.EgressProxyUrl != secrets["siteEgress"] {
		t.Fatalf("Site 明文还原不匹配: %+v", gotSite)
	}
	var gotDev domain.DeviceOAuthAccount
	if ok, err := storage.QueryFirst(ctx, b.Reader(), &gotDev, `Id = ?`, "dev-1"); err != nil || !ok {
		t.Fatalf("QueryFirst DeviceOAuth failed: ok=%v err=%v", ok, err)
	}
	if *gotDev.AccessToken != secrets["deviceAccess"] || *gotDev.RefreshToken != secrets["deviceRefresh"] || *gotDev.ExtraJson != secrets["deviceExtraJson"] {
		t.Fatalf("DeviceOAuth 明文还原不匹配: %+v", gotDev)
	}

	// 4. 验证确定性 SIV WHERE 查询（如 RefreshToken=? 与 AccessToken IS ? AND RefreshToken IS ?）
	var matchedID string
	if err := b.Reader().QueryRowContext(ctx,
		`SELECT Id FROM CodexAccounts WHERE AccessToken IS ? AND RefreshToken IS ?`,
		storage.SealText(secrets["codexAccess"]), storage.SealText(secrets["codexRefresh"]),
	).Scan(&matchedID); err != nil || matchedID != "codex-1" {
		t.Fatalf("确定性 SIV WHERE 精确匹配失败: id=%q err=%v", matchedID, err)
	}

	// 5. 验证 storage.Insert / storage.Update 自动加密且不污染调用方结构体
	newSite := domain.Site{
		Id: "site-2", Name: "NewSite", BaseUrl: "https://api2.example.com",
		EndpointPathMode: "standard-root", ApiKey: secrets["insertedSiteKey"],
		ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true,
		CreatedAt: now, ClientEmulation: "None",
	}
	if err := storage.Insert(ctx, b.Writer(), &newSite); err != nil {
		t.Fatal(err)
	}
	if newSite.ApiKey != secrets["insertedSiteKey"] {
		t.Fatalf("storage.Insert 不应篡改调用方结构体字段, got=%q", newSite.ApiKey)
	}
	newSite.ApiKey = secrets["updatedSiteKey"]
	if err := storage.Update(ctx, b.Writer(), &newSite, `Id = ?`, "site-2"); err != nil {
		t.Fatal(err)
	}
	if newSite.ApiKey != secrets["updatedSiteKey"] {
		t.Fatalf("storage.Update 不应篡改调用方结构体字段, got=%q", newSite.ApiKey)
	}

	// 6. 验证 WithRawRead 看到的是密文
	var rawKey string
	if err := b.Reader().QueryRowContext(storage.WithRawRead(ctx), `SELECT ApiKey FROM Sites WHERE Id = ?`, "site-2").Scan(&rawKey); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rawKey, storage.DBSecretPrefix) {
		t.Fatalf("WithRawRead 应读取到密文前缀, got=%q", rawKey)
	}

	// 执行一次强制 VACUUM 确保后续新增/更新被彻底清零，然后关闭连接扫描物理数据库字节
	if _, _, err := b.SealPlaintextSecrets(ctx, vault, true); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()

	// 7. 使用原生无解码驱动打开，验证所有敏感列均为密文前缀
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	checkRawCol := func(table, col, where string) {
		t.Helper()
		var val sql.NullString
		if err := rawDB.QueryRow(`SELECT "`+col+`" FROM "`+table+`" WHERE `+where).Scan(&val); err != nil {
			t.Fatalf("raw query %s.%s: %v", table, col, err)
		}
		if !val.Valid || !strings.HasPrefix(val.String, storage.DBSecretPrefix) {
			t.Fatalf("raw %s.%s 未加密: %q", table, col, val.String)
		}
	}
	checkRawCol("Sites", "ApiKey", "Id='site-1'")
	checkRawCol("Sites", "ExtraHeadersJson", "Id='site-1'")
	checkRawCol("Sites", "EgressProxyUrl", "Id='site-1'")
	checkRawCol("Sites", "ApiKey", "Id='site-2'")
	checkRawCol("SiteKeys", "KeyValue", "Id='sk-1'")
	checkRawCol("SiteKeys", "EgressProxyUrl", "Id='sk-1'")
	checkRawCol("ModelLibraryItems", "ExtraHeadersJson", "Id='mdl-1'")
	checkRawCol("SiteModelMappings", "ExtraHeadersJson", "Id='map-1'")
	checkRawCol("SiteModelMappings", "EgressProxyUrl", "Id='map-1'")
	checkRawCol("ProxyAccessKeys", "PlainKey", "Id='pak-1'")
	checkRawCol("CodexAccounts", "AccessToken", "Id='codex-1'")
	checkRawCol("CodexAccounts", "RefreshToken", "Id='codex-1'")
	checkRawCol("CodexAccounts", "IdToken", "Id='codex-1'")
	checkRawCol("GoogleAccounts", "AccessToken", "Id='google-1'")
	checkRawCol("GoogleAccounts", "RefreshToken", "Id='google-1'")
	checkRawCol("KimiAccounts", "AccessToken", "Id='kimi-1'")
	checkRawCol("KimiAccounts", "RefreshToken", "Id='kimi-1'")
	checkRawCol("XaiAccounts", "AccessToken", "Id='xai-1'")
	checkRawCol("XaiAccounts", "RefreshToken", "Id='xai-1'")
	checkRawCol("DeviceOAuthAccounts", "AccessToken", "Id='dev-1'")
	checkRawCol("DeviceOAuthAccounts", "RefreshToken", "Id='dev-1'")
	checkRawCol("DeviceOAuthAccounts", "ExtraJson", "Id='dev-1'")
	_ = rawDB.Close()

	// 8. 扫描物理 .db 文件裸字节：任何明文敏感串均不可存在（验证 VACUUM + secure_delete 彻底擦除）
	rawBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for k, secret := range secrets {
		if bytes.Contains(rawBytes, []byte(secret)) {
			t.Fatalf("物理数据库文件中发现未擦除明文 (%s)", k)
		}
	}

	// 9. 错误密钥打开必须 fail-closed
	wrongVault, err := crypto.OpenVault(filepath.Join(dir, "wrong.key"))
	if err != nil {
		t.Fatal(err)
	}
	wrongBackend, err := sqlite.OpenWithVault(dbPath, wrongVault, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	defer wrongBackend.Close()
	var s domain.Site
	if _, err := storage.QueryFirst(ctx, wrongBackend.Reader(), &s, `Id = ?`, "site-1"); err == nil {
		t.Fatal("使用错误主密钥读取密文应 fail-closed 返回错误")
	}
}

func TestProxyUsageLogsLowerRequestIdIndex(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "idx.db")
	b, err := sqlite.Open(dbPath, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := b.Reader().QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT Id FROM ProxyUsageLogs WHERE LOWER(RequestId) = LOWER(?)`, "11111111-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	joined := strings.Join(details, " | ")
	if !strings.Contains(joined, "IX_ProxyUsageLogs_RequestId_Lower") {
		t.Fatalf("LOWER(RequestId) 未命中索引: %s", joined)
	}
}

func BenchmarkVaultSealUnseal(b *testing.B) {
	v, err := crypto.OpenVault(filepath.Join(b.TempDir(), "bench.key"))
	if err != nil {
		b.Fatal(err)
	}
	pt := "sk-proj-example-secret-token-with-realistic-length-0123456789abcdef"
	sealed := v.SealDBSecret(pt)
	b.Run("SealDBSecret", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = v.SealDBSecret(pt)
		}
	})
	b.Run("UnsealDBSecret", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := v.UnsealDBSecret(sealed); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkSQLiteScan50kPlainVsVault(b *testing.B) {
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "scan50k.db")
	v, err := crypto.OpenVault(filepath.Join(b.TempDir(), "bench.key"))
	if err != nil {
		b.Fatal(err)
	}
	seed, err := sqlite.Open(dbPath, logging.Discard())
	if err != nil {
		b.Fatal(err)
	}
	if err := seed.InitializeDatabase(ctx); err != nil {
		b.Fatal(err)
	}
	tx, err := seed.Writer().BeginTx(ctx, nil)
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO ProxyUsageLogs (
		Id, RequestId, AccessKeyId, ProtocolType, RequestModel, AttemptedModel, TargetSiteId,
		Status, Source, RetryCount, RateLimitRetries, AttemptIndex, IsFinalResult, FallbackTriggered,
		ErrorMessage, InputTokens, CachedTokens, OutputTokens, TotalTokens, IsStreaming, IsStreamInterrupted,
		FirstTokenLatencyMs, StreamDurationMs, TotalDurationMs, ReasoningEffort, RequestedAt
	) VALUES (?,?,?,?,?,?,?,?,?,0,0,1,1,0,'',1000,200,300,1500,1,0,120,800,920,'high','2026-12-07 02:00:00')`)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 50000; i++ {
		id := fmt.Sprintf("11111111-1111-1111-1111-%012d", i)
		if _, err := stmt.ExecContext(ctx, id, id, "ak-1", "OpenAI", "gpt-5.4", "gpt-5.4", "site-1", "success", "codex"); err != nil {
			b.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	_ = seed.Close()

	runScan := func(b *testing.B, r *sql.DB) {
		b.Helper()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rows, err := r.QueryContext(ctx, `SELECT Id, RequestId, ProtocolType, AttemptedModel, Status, Source, InputTokens, CachedTokens, OutputTokens, TotalTokens, RequestedAt FROM ProxyUsageLogs`)
			if err != nil {
				b.Fatal(err)
			}
			var id, rid, proto, mdl, st, src, reqAt string
			var inT, caT, outT, totT int
			for rows.Next() {
				if err := rows.Scan(&id, &rid, &proto, &mdl, &st, &src, &inT, &caT, &outT, &totT, &reqAt); err != nil {
					b.Fatal(err)
				}
			}
			_ = rows.Close()
		}
	}

	b.Run("Plain", func(b *testing.B) {
		be, err := sqlite.Open(dbPath, logging.Discard())
		if err != nil {
			b.Fatal(err)
		}
		defer be.Close()
		runScan(b, be.Reader())
	})
	b.Run("Vault", func(b *testing.B) {
		be, err := sqlite.OpenWithVault(dbPath, v, logging.Discard())
		if err != nil {
			b.Fatal(err)
		}
		defer be.Close()
		runScan(b, be.Reader())
	})
}

func TestProxyAccessKeyPlainSurvivesRestartEncrypted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ak.db")
	vault, err := crypto.OpenVault(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	prevCodec := storage.ActiveSecretCodec()
	storage.SetSecretCodec(vault)
	t.Cleanup(func() { storage.SetSecretCodec(prevCodec) })

	b, err := sqlite.OpenWithVault(dbPath, vault, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	plain := "sk-persist-encrypted-1234567890"
	pak := domain.ProxyAccessKey{
		Id: "pak-persist-1", KeyName: "persist", PlainKey: plain,
		AccessKeyHash: "HASH-PERSIST-1", MaskedValue: "sk-pers***7890",
		IsEnabled: true, AllowedRouteNames: "",
	}
	if err := storage.Insert(ctx, b.Writer(), &pak); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()

	// 模拟重启：重新打开、执行 InitializeDatabase（含 startupMigrations）与 SealPlaintextSecrets
	b2, err := sqlite.OpenWithVault(dbPath, vault, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	if err := b2.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b2.SealPlaintextSecrets(ctx, vault, false); err != nil {
		t.Fatal(err)
	}

	var rawVal string
	if err := b2.Reader().QueryRowContext(storage.WithRawRead(ctx), `SELECT PlainKey FROM ProxyAccessKeys WHERE Id = ?`, pak.Id).Scan(&rawVal); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rawVal, storage.DBSecretPrefix) {
		t.Fatalf("磁盘上 PlainKey 应保持密文前缀, got=%q", rawVal)
	}
	if strings.Contains(rawVal, plain) {
		t.Fatalf("磁盘密文不应包含明文密钥")
	}

	var got domain.ProxyAccessKey
	found, err := storage.QueryFirst(ctx, b2.Reader(), &got, `Id = ?`, pak.Id)
	if err != nil || !found {
		t.Fatalf("QueryFirst failed: found=%v err=%v", found, err)
	}
	if got.PlainKey != plain {
		t.Fatalf("透明解密结果不匹配: got=%q want=%q", got.PlainKey, plain)
	}
}
