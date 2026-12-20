package crypto

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/logging"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

// dotnetFixture 黄金夹具（go/test/fixtures/dotnet-crypto.json，
// 由 .NET 8 真实实现生成：Rfc2898DeriveBytes / MD5 / JwtSecurityToken / HMACSHA256）。
type dotnetFixture struct {
	Password          string `json:"password"`
	Pbkdf2Hash        string `json:"pbkdf2Hash"`
	MD5Hash           string `json:"md5Hash"`
	WrongPasswordHash string `json:"wrongPasswordHash"`
	SigningKey        string `json:"signingKey"`
	JWT               string `json:"jwt"`
	JWTExpectedExp    int64  `json:"jwtExpectedExp"`
	Refresh           string `json:"refresh"`
	ProtectedRefresh  string `json:"protectedRefresh"`
}

func loadDotnetFixture(t *testing.T) dotnetFixture {
	t.Helper()
	data, err := os.ReadFile("../../test/fixtures/dotnet-crypto.json")
	if err != nil {
		t.Skipf("黄金夹具缺失: %v", err)
	}
	var f dotnetFixture
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// G1.4 DoD：Go 交叉验签 .NET 真实哈希 100% 通过。
func TestCrossVerifyDotnetPasswordHash(t *testing.T) {
	f := loadDotnetFixture(t)
	res := VerifyPassword(f.Password, f.Pbkdf2Hash)
	if !res.OK || res.NeedsUpgrade {
		t.Fatalf(".NET PBKDF2 哈希验签失败: %+v", res)
	}
	// 错误密码必须拒绝
	if VerifyPassword("wrong-password", f.Pbkdf2Hash).OK {
		t.Fatal("错误密码被接受")
	}
	// 旧 MD5：校验通过并要求升级
	res = VerifyPassword("old-pass", f.MD5Hash)
	if !res.OK || !res.NeedsUpgrade {
		t.Fatalf(".NET MD5 兼容验签失败: %+v", res)
	}
	if VerifyPassword("nope", f.MD5Hash).OK {
		t.Fatal("MD5 错误密码被接受")
	}
	// Go 自产哈希自验 + 格式一致性
	mine := HashPassword("another-pass")
	if !VerifyPassword("another-pass", mine).OK {
		t.Fatal("自产哈希校验失败")
	}
	if mine[:len("pbkdf2$100000$")] != "pbkdf2$100000$" {
		t.Fatalf("格式前缀异常: %s", mine)
	}
	// .NET 错误密码哈希样本：验证派生长度自适应路径
	if VerifyPassword("Secret-Pass-123", "pbkdf2$100000$AAAAAAAAAAAAAAAAAAAAAA==$"+f.WrongPasswordHash).OK {
		t.Fatal("错误哈希样本被接受")
	}
}

func TestCrossVerifyDotnetJWT(t *testing.T) {
	f := loadDotnetFixture(t)
	svc, err := NewJWTService(JWTOptions{
		Issuer: "AITool", Audience: "AITool", SigningKey: f.SigningKey,
		AccessTokenMinutes: 15, RefreshTokenDays: 7,
	}, testWriterDB(t))
	if err != nil {
		t.Fatal(err)
	}
	// 从夹具载荷动态解出 nbf（夹具用静态未来时间戳，避免过期漂移）
	parts2 := strings.Split(f.JWT, ".")
	if len(parts2) != 3 {
		t.Fatal("JWT 形态异常")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts2[1])
	if err != nil {
		t.Fatal(err)
	}
	var pl struct {
		Nbf int64 `json:"nbf"`
	}
	if err := json.Unmarshal(payload, &pl); err != nil {
		t.Fatal(err)
	}
	claims, err := svc.ParseAccessTokenAt(f.JWT, time.Unix(pl.Nbf+60, 0))
	if err != nil {
		t.Fatalf(".NET JWT 验签失败: %v", err)
	}
	if claims.Subject != "admin" || claims.Expires.Unix() != f.JWTExpectedExp {
		t.Fatalf("claims 不符: %+v expectedExp=%d", claims, f.JWTExpectedExp)
	}
	// 自产 token 往返 + refresh 轮换全链路（真实库）
	pair, err := svc.IssueTokens(context.Background(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	back, err := svc.ParseAccessToken(pair.AccessToken)
	if err != nil || back.Subject != "admin" {
		t.Fatalf("自产 token 校验失败: %v %+v", err, back)
	}
	pair2, err := svc.Refresh(context.Background(), pair.RefreshToken)
	if err != nil {
		t.Fatalf("refresh 轮换失败: %v", err)
	}
	if pair2.RefreshToken == pair.RefreshToken {
		t.Fatal("轮换应产生新 refresh token")
	}
	// 旧 token 已被消费，二次使用必须失败
	if _, err := svc.Refresh(context.Background(), pair.RefreshToken); err == nil {
		t.Fatal("旧 refresh token 复用未被拒绝")
	}
	// 吊销
	svc.Revoke(context.Background(), pair2.RefreshToken)
	if _, err := svc.Refresh(context.Background(), pair2.RefreshToken); err == nil {
		t.Fatal("吊销后的 token 仍可轮换")
	}
}

func TestCrossVerifyDotnetRefreshProtect(t *testing.T) {
	f := loadDotnetFixture(t)
	got := ProtectRefreshToken([]byte(f.SigningKey), f.Refresh)
	if got != f.ProtectedRefresh {
		t.Fatalf("HMAC 大写 hex 不一致:\n got %s\n exp %s", got, f.ProtectedRefresh)
	}
}

func TestVaultRoundtripAndPurposeBinding(t *testing.T) {
	dir := t.TempDir()
	v, err := OpenVault(dir + "/.aitool-master.key")
	if err != nil {
		t.Fatal(err)
	}
	pt := []byte("proxy-password-秘密")
	sealed, err := v.Encrypt("proxy_profile", pt)
	if err != nil {
		t.Fatal(err)
	}
	back, err := v.Decrypt("proxy_profile", sealed)
	if err != nil || string(back) != string(pt) {
		t.Fatalf("往返失败: %v %s", err, back)
	}
	// 跨 purpose 解密必须失败（AAD 绑定）
	if _, err := v.Decrypt("session_isolation", sealed); err == nil {
		t.Fatal("跨用途解密未被拒绝")
	}
	// 密钥复用：重开同一 keyPath 可解
	v2, err := OpenVault(dir + "/.aitool-master.key")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v2.Decrypt("proxy_profile", sealed); err != nil {
		t.Fatalf("重开密钥库解密失败: %v", err)
	}
}

func TestLocalAuthSettingsLifecycle(t *testing.T) {
	dir := t.TempDir()
	l := NewLocalAuthSettings(dir + "/.aitool-auth.json")

	if l.HasConfiguredPassword() {
		t.Fatal("初始不应有密码")
	}
	ok, err := l.TrySetInitialPassword("secret-6")
	if err != nil || !ok {
		t.Fatalf("首次设置失败: %v %v", ok, err)
	}
	// 二次设置拒绝
	if ok2, _ := l.TrySetInitialPassword("another"); ok2 {
		t.Fatal("二次设置未被拒绝")
	}
	hash, err := l.GetPasswordHash()
	if err != nil || hash == "" {
		t.Fatalf("读取哈希失败: %v", err)
	}
	if !VerifyPassword("secret-6", hash).OK {
		t.Fatal("设置后密码校验失败")
	}
	// bootstrap token：设置密码后被清空
	l2 := NewLocalAuthSettings(dir + "/other-auth.json")
	if _, err := l2.GetBootstrapToken(); err != nil {
		t.Fatal(err)
	}
	if !l2.IsBootstrapTokenValid(mustBootstrap(t, l2)) {
		t.Fatal("bootstrap 校验失败")
	}
	if _, err := l2.TrySetInitialPassword("password-9"); err != nil {
		t.Fatal(err)
	}
	// 对齐 .NET 语义：清空后 GetBootstrapToken 自动再生（自愈），setup 端点由
	// HasConfiguredPassword 先行拒绝，token 校验不再是对抗面
	if !l2.IsBootstrapTokenValid(mustBootstrap(t, l2)) {
		t.Fatal("bootstrap 自动再生后应可通过校验")
	}
	if ok3, _ := l2.TrySetInitialPassword("third-pass"); ok3 {
		t.Fatal("已设置密码后再次 setup 未被拒绝")
	}
	// 泄露默认值哈希拦截（含大小写无关及 HasConfiguredPassword / ResolveSigningKey / GetPasswordHash）
	sampleSum := sha256.Sum256([]byte("sample-leaked-value"))
	upperFP := strings.ToUpper(hex.EncodeToString(sampleSum[:]))
	lowerFP := strings.ToLower(hex.EncodeToString(sampleSum[:]))
	if !matchesPublished("sample-leaked-value", upperFP) || !matchesPublished("sample-leaked-value", lowerFP) {
		t.Fatal("matchesPublished 应对大小写 hex 均匹配")
	}
	if matchesPublished("anything", PublishedSigningKeyHash) || matchesPublished("", PublishedPasswordHashHash) {
		t.Fatal("非泄露值或空值不应命中")
	}
	// O_EXCL 锁文件 + 陈旧锁（>30s）自动回收 + 并发排他初始化
	staleAuth := NewLocalAuthSettings(dir + "/stale-lock.json")
	staleLockPath := dir + "/stale-lock.json.lock"
	if err := os.WriteFile(staleLockPath, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleTime := time.Now().Add(-time.Minute)
	if err := os.Chtimes(staleLockPath, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}
	if ok, err := staleAuth.TrySetInitialPassword("recovered-secret"); err != nil || !ok {
		t.Fatalf("陈旧锁应自动回收并允许设置初始密码: ok=%v err=%v", ok, err)
	}
	concurrentAuth := NewLocalAuthSettings(dir + "/concurrent.json")
	var wg sync.WaitGroup
	var wins sync.Map
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if ok, err := concurrentAuth.TrySetInitialPassword("secret-pass"); err == nil && ok {
				wins.Store(idx, true)
			}
		}(i)
	}
	wg.Wait()
	winCount := 0
	wins.Range(func(_, _ any) bool { winCount++; return true })
	if winCount != 1 {
		t.Fatalf("并发首次设密应仅有 1 个成功者, 实际=%d", winCount)
	}
	// 损坏文件 fail-closed
	if err := os.WriteFile(dir+"/broken.json", []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	l3 := NewLocalAuthSettings(dir + "/broken.json")
	if _, err := l3.GetPasswordHash(); err == nil {
		t.Fatal("损坏文件应报错而非静默重置")
	}
	// 签名密钥解析：配置优先 + 泄露默认拒绝
	key, err := l.ResolveSigningKey("this-is-a-very-long-signing-key-with-32-bytes!")
	if err != nil || key != "this-is-a-very-long-signing-key-with-32-bytes!" {
		t.Fatalf("配置密钥解析异常: %v", err)
	}
	if _, err := l.ResolveSigningKey("short"); err == nil {
		t.Fatal("短密钥应报错")
	}
	// 本地文件自动生成 ≥32 字节
	auto, err := NewLocalAuthSettings(dir + "/auto.json").ResolveSigningKey("")
	if err != nil || len([]byte(auto)) < 32 {
		t.Fatalf("自动生成密钥异常: %v len=%d", err, len(auto))
	}
}

func mustBootstrap(t *testing.T, l *LocalAuthSettings) string {
	t.Helper()
	tok, err := l.GetBootstrapToken()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestRateLimitLockout(t *testing.T) {
	s := NewLoginRateLimitService()
	for i := 0; i < 4; i++ {
		s.RecordFailure("1.2.3.4")
		if s.CheckLocked("1.2.3.4") != nil {
			t.Fatalf("第 %d 次失败不应锁定", i+1)
		}
	}
	s.RecordFailure("1.2.3.4") // 第 5 次 → 锁定
	remaining := s.CheckLocked("1.2.3.4")
	if remaining == nil || *remaining <= 0 || *remaining > 15*60 {
		t.Fatalf("锁定剩余秒数异常: %v", remaining)
	}
	// 其他 IP 不受影响
	if s.CheckLocked("5.6.7.8") != nil {
		t.Fatal("无关 IP 被误锁")
	}
	s.RecordSuccess("1.2.3.4")
	if s.CheckLocked("1.2.3.4") != nil {
		t.Fatal("成功后应清除锁定")
	}
}

// testWriterDB 构建临时库写连接。
func testWriterDB(t *testing.T) *sql.DB {
	t.Helper()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "jwt.db"), logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	return b.Writer()
}

func TestVaultDBSecretSIV(t *testing.T) {
	dir := t.TempDir()
	v, err := OpenVault(filepath.Join(dir, ".aitool-master.key"))
	if err != nil {
		t.Fatal(err)
	}

	// 空串保留空串（兼容 SQL col <> ''）
	if got := v.SealDBSecret(""); got != "" {
		t.Fatalf("空串加密应保持空串，got=%q", got)
	}
	if got, err := v.UnsealDBSecret(""); err != nil || got != "" {
		t.Fatalf("空串解密应保持空串，got=%q err=%v", got, err)
	}

	// 确定性与往返
	pt := "sk-proj-secret-token-中文-123"
	c1 := v.SealDBSecret(pt)
	c2 := v.SealDBSecret(pt)
	if c1 != c2 {
		t.Fatalf("确定性 SIV 两次加密应一致: %q != %q", c1, c2)
	}
	if !strings.HasPrefix(c1, DBSecretPrefix) || strings.Contains(c1, pt) {
		t.Fatalf("密文格式或泄露异常: %q", c1)
	}
	// 幂等性
	if c3 := v.SealDBSecret(c1); c3 != c1 {
		t.Fatalf("幂等重复加密应保持不变: %q != %q", c3, c1)
	}
	// 解密还原
	back, err := v.UnsealDBSecret(c1)
	if err != nil || back != pt {
		t.Fatalf("解密还原失败: got=%q err=%v", back, err)
	}
	// 历史明文直通
	if leg, err := v.UnsealDBSecret("legacy-plain"); err != nil || leg != "legacy-plain" {
		t.Fatalf("历史明文应原样返回: got=%q err=%v", leg, err)
	}
	// 篡改密文 fail-closed
	tampered := c1[:len(c1)-2] + "AA"
	if tampered == c1 {
		tampered = c1[:len(c1)-2] + "BB"
	}
	if _, err := v.UnsealDBSecret(tampered); err == nil {
		t.Fatal("篡改密文未被拒绝")
	}
	// 错误密钥 fail-closed
	vOther, err := OpenVault(filepath.Join(dir, "other.key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vOther.UnsealDBSecret(c1); err == nil {
		t.Fatal("错误密钥解密未被拒绝")
	}
}

func TestResolveMasterKeyPath(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "aitool.db")
	credDir := filepath.Join(dir, "creds")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credKey := filepath.Join(credDir, "master.key")
	if err := os.WriteFile(credKey, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("AI_TOOL_MASTER_KEY_FILE", "/custom/env/master.key")
	t.Setenv("CREDENTIALS_DIRECTORY", credDir)
	if got := ResolveMasterKeyPath("/flag/master.key", dbPath); got != "/flag/master.key" {
		t.Fatalf("flag 优先级应最高: %q", got)
	}
	if got := ResolveMasterKeyPath("", dbPath); got != "/custom/env/master.key" {
		t.Fatalf("env 优先级应次之: %q", got)
	}
	t.Setenv("AI_TOOL_MASTER_KEY_FILE", "")
	if got := ResolveMasterKeyPath("", dbPath); got != credKey {
		t.Fatalf("CREDENTIALS_DIRECTORY 应生效: got=%q want=%q", got, credKey)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	wantFallback := filepath.Join(dir, ".aitool-master.key")
	if got := ResolveMasterKeyPath("", dbPath); got != wantFallback {
		t.Fatalf("默认回退路径异常: got=%q want=%q", got, wantFallback)
	}
}
