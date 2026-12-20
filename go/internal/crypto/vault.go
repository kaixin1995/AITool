package crypto

import (
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/secretcodec"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	// DBSecretPrefix 数据库加密敏感列密文前缀（确定性 SIV-XChaCha20-Poly1305）。
	DBSecretPrefix = secretcodec.DBSecretPrefix
	dbSecretAAD    = "aitool:db:secret:v1"
)

var (
	dbSecretAADBytes  = []byte(dbSecretAAD)
	dbSecretMACPrefix = append([]byte(dbSecretAAD), 0)
)

// Vault 便携密钥库（G1.4）：.aitool-master.key + XChaCha20-Poly1305 + purpose AAD。
// 取代 .NET DataProtection 的本机绑定密文（老密文经 aitool-migrate import-secrets 重加密）。
// 另派生独立子密钥（sivMacKey / sivEncKey）支持数据库敏感字段确定性 SIV 加密（兼容精确 WHERE 查重与乐观锁条件写）。
type Vault struct {
	aead      cipher.AEAD
	sivMacKey []byte
	sivAEAD   cipher.AEAD
}

func deriveSubkey(master []byte, domainLabel string) []byte {
	mac := hmac.New(sha256.New, master)
	_, _ = mac.Write([]byte(domainLabel))
	return mac.Sum(nil)
}

// ResolveMasterKeyPath 按优先级解析主密钥路径：
//  1. 显式 --master-key 参数
//  2. AI_TOOL_MASTER_KEY_FILE 环境变量
//  3. systemd LoadCredentialEncrypted / LoadCredential 挂载的 $CREDENTIALS_DIRECTORY/master.key
//  4. 数据库同目录 .aitool-master.key
func ResolveMasterKeyPath(flagPath, dbPath string) string {
	if p := strings.TrimSpace(flagPath); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv("AI_TOOL_MASTER_KEY_FILE")); p != "" {
		return p
	}
	if credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY")); credDir != "" {
		cand := filepath.Join(credDir, "master.key")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	dbDir := filepath.Dir(dbPath)
	if dbDir == "" {
		dbDir = "."
	}
	return filepath.Join(dbDir, ".aitool-master.key")
}

// OpenVault 打开/初始化密钥库（master key 32B 随机，0600 权限）。
// 先尝试直接读取，仅当文件不存在时才创建父目录并生成新密钥，兼容只读 systemd $CREDENTIALS_DIRECTORY。
func OpenVault(keyPath string) (*Vault, error) {
	key, err := os.ReadFile(keyPath)
	if os.IsNotExist(err) {
		if mkErr := os.MkdirAll(filepath.Dir(keyPath), 0o700); mkErr != nil && !os.IsExist(mkErr) {
			return nil, fmt.Errorf("vault: 创建密钥目录失败: %w", mkErr)
		}
		key = make([]byte, chacha20poly1305.KeySize)
		if _, rErr := rand.Read(key); rErr != nil {
			return nil, rErr
		}
		if wErr := os.WriteFile(keyPath, key, 0o600); wErr != nil {
			return nil, fmt.Errorf("vault: 写入 master key 失败: %w", wErr)
		}
	} else if err != nil {
		return nil, err
	}
	if len(key) != chacha20poly1305.KeySize {
		return nil, fmt.Errorf("vault: master key 长度异常（%d 字节，应为 %d）", len(key), chacha20poly1305.KeySize)
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	sivMacKey := deriveSubkey(key, "aitool:db-secret:siv-mac:v1")
	sivEncKey := deriveSubkey(key, "aitool:db-secret:siv-enc:v1")
	sivAEAD, err := chacha20poly1305.NewX(sivEncKey)
	if err != nil {
		return nil, err
	}
	return &Vault{
		aead:      aead,
		sivMacKey: sivMacKey,
		sivAEAD:   sivAEAD,
	}, nil
}

// Encrypt purpose 作为 AAD 绑定用途（防跨用途串用密文）。
// 输出：nonce(24B) || ciphertext+tag。
func (v *Vault) Encrypt(purpose string, plaintext []byte) ([]byte, error) {
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return v.aead.Seal(nonce, nonce, plaintext, []byte(purpose)), nil
}

// Decrypt purpose 校验失败（AAD 不匹配）返回错误。
func (v *Vault) Decrypt(purpose string, sealed []byte) ([]byte, error) {
	if len(sealed) < chacha20poly1305.NonceSizeX {
		return nil, fmt.Errorf("vault: 密文过短")
	}
	return v.aead.Open(nil, sealed[:chacha20poly1305.NonceSizeX], sealed[chacha20poly1305.NonceSizeX:], []byte(purpose))
}

// SealDBSecret 确定性加密数据库敏感列文本（HMAC-SHA256 Synthetic IV + XChaCha20-Poly1305）。
// 幂等（已带 DBSecretPrefix 则直接返回），空串原样保留以兼容 SQL `col <> ''` 语义。
func (v *Vault) SealDBSecret(plaintext string) string {
	if v == nil || v.sivAEAD == nil || plaintext == "" || strings.HasPrefix(plaintext, DBSecretPrefix) {
		return plaintext
	}
	mac := hmac.New(sha256.New, v.sivMacKey)
	_, _ = mac.Write(dbSecretMACPrefix)
	_, _ = mac.Write([]byte(plaintext))
	var sumBuf [sha256.Size]byte
	sum := mac.Sum(sumBuf[:0])

	sealed := make([]byte, chacha20poly1305.NonceSizeX, chacha20poly1305.NonceSizeX+len(plaintext)+v.sivAEAD.Overhead())
	copy(sealed, sum[:chacha20poly1305.NonceSizeX])
	sealed = v.sivAEAD.Seal(sealed, sealed[:chacha20poly1305.NonceSizeX], []byte(plaintext), dbSecretAADBytes)
	return DBSecretPrefix + base64.RawStdEncoding.EncodeToString(sealed)
}

// UnsealDBSecret 解密数据库敏感列文本；无 DBSecretPrefix 视为历史明文兼容原样返回。
// 密文损坏、被篡改或密钥不匹配时 fail closed 返回错误。
func (v *Vault) UnsealDBSecret(stored string) (string, error) {
	if v == nil || v.sivAEAD == nil || !strings.HasPrefix(stored, DBSecretPrefix) {
		return stored, nil
	}
	encoded := strings.TrimPrefix(stored, DBSecretPrefix)
	if len(encoded) < 54 {
		return "", fmt.Errorf("vault: 数据库密文长度异常")
	}
	raw := make([]byte, base64.RawStdEncoding.DecodedLen(len(encoded)))
	n, err := base64.RawStdEncoding.Decode(raw, []byte(encoded))
	if err != nil {
		return "", fmt.Errorf("vault: 数据库密文解码失败: %w", err)
	}
	raw = raw[:n]
	if len(raw) < chacha20poly1305.NonceSizeX+v.sivAEAD.Overhead() {
		return "", fmt.Errorf("vault: 数据库密文长度异常")
	}
	pt, err := v.sivAEAD.Open(nil, raw[:chacha20poly1305.NonceSizeX], raw[chacha20poly1305.NonceSizeX:], dbSecretAADBytes)
	if err != nil {
		return "", fmt.Errorf("vault: 数据库密文解密校验失败: %w", err)
	}
	return string(pt), nil
}
