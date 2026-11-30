package crypto

import (
	"crypto/cipher"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/crypto/chacha20poly1305"
)

// Vault 便携密钥库（G1.4）：.aitool-master.key + XChaCha20-Poly1305 + purpose AAD。
// 取代 .NET DataProtection 的本机绑定密文（老密文经 aitool-migrate import-secrets 重加密）。
type Vault struct {
	aead cipher.AEAD
}

// OpenVault 打开/初始化密钥库（master key 32B 随机，0600 权限）。
func OpenVault(keyPath string) (*Vault, error) {
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil && !os.IsExist(err) {
		return nil, fmt.Errorf("vault: 创建密钥目录失败: %w", err)
	}
	key, err := os.ReadFile(keyPath)
	if os.IsNotExist(err) {
		key = make([]byte, chacha20poly1305.KeySize)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		if err := os.WriteFile(keyPath, key, 0o600); err != nil {
			return nil, fmt.Errorf("vault: 写入 master key 失败: %w", err)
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
	return &Vault{aead: aead}, nil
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
