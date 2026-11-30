// Package crypto 认证密码学底座（G1.4）：
// PBKDF2/MD5 密码哈希（与 .NET PasswordHasher 逐字节兼容，黄金夹具交叉验签）、
// HS256 JWT + HMAC 大写 hex RefreshToken、本地认证文件、XChaCha 密钥库。
package crypto

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	 stdpbkdf2 "crypto/pbkdf2"
	"crypto/sha256"
)

// 密码哈希格式常量（对齐 .NET PasswordHasher）。
const (
	Pbkdf2Prefix       = "pbkdf2$"
	DefaultIterations  = 100000
	defaultSaltBytes   = 16
	defaultHashBytes   = 32
)

// HashPassword 计算密码哈希：pbkdf2$100000$<saltB64>$<hashB64>（PBKDF2-HMAC-SHA256）。
func HashPassword(password string) string {
	salt := make([]byte, defaultSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		panic(fmt.Sprintf("crypto: 随机数不可用: %v", err))
	}
	// stdlib crypto/pbkdf2（Go 1.24+）：FIPS 就绪实现，与 .NET Rfc2898DeriveBytes(PBKDF2-HMAC-SHA256) 输出一致
	key, err := stdpbkdf2.Key(sha256.New, password, salt, DefaultIterations, defaultHashBytes)
	if err != nil {
		panic(fmt.Sprintf("crypto: pbkdf2 失败: %v", err))
	}
	return fmt.Sprintf("%s%d$%s$%s",
		Pbkdf2Prefix, DefaultIterations,
		base64.StdEncoding.EncodeToString(salt),
		base64.StdEncoding.EncodeToString(key))
}

// VerifyPasswordResult 校验结果。
type VerifyPasswordResult struct {
	OK           bool
	NeedsUpgrade bool // 旧 MD5 校验通过 → 调用方透明升级
}

// VerifyPassword 双格式兼容校验（定长比较防时序）。
func VerifyPassword(password, stored string) VerifyPasswordResult {
	if password == "" || stored == "" {
		return VerifyPasswordResult{}
	}
	if strings.HasPrefix(stored, Pbkdf2Prefix) {
		if verifyPbkdf2(password, stored) {
			return VerifyPasswordResult{OK: true}
		}
		return VerifyPasswordResult{}
	}
	// 旧格式：无盐 MD5（小写 hex，32 位）
	if verifyLegacyMD5(password, stored) {
		return VerifyPasswordResult{OK: true, NeedsUpgrade: true}
	}
	return VerifyPasswordResult{}
}

func verifyPbkdf2(password, stored string) bool {
	parts := strings.Split(stored[len(Pbkdf2Prefix):], "$")
	if len(parts) != 3 {
		return false
	}
	iterations, err := strconv.Atoi(parts[0])
	if err != nil || iterations <= 0 {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	expected, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(expected) == 0 {
		return false
	}
	actual, err := stdpbkdf2.Key(sha256.New, password, salt, iterations, len(expected))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

func verifyLegacyMD5(password, stored string) bool {
	sum := md5.Sum([]byte(password))
	actual := strings.ToLower(hex.EncodeToString(sum[:]))
	expected := strings.ToLower(stored)
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}

// ProtectRefreshToken RefreshToken 存储形态：大写 hex HMAC-SHA256(signingKey, token)
// （对齐 .NET ProtectRefresh；签名密钥轮换即旧 refresh 全失效——既定语义）。
func ProtectRefreshToken(signingKey []byte, token string) string {
	mac := hmacSha256(signingKey, []byte(token))
	return strings.ToUpper(hex.EncodeToString(mac))
}

// RandomRefreshToken 生成新 refresh token：base64(32 随机字节)（对齐 .NET）。
func RandomRefreshToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto: 随机数不可用: %v", err))
	}
	return base64.StdEncoding.EncodeToString(b)
}
