package crypto

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 泄露指纹黑名单（历史分布式默认值指纹，非凭据本身；对齐 .NET LocalAuthSettings）。
const (
	PublishedSigningKeyHash   = "D6DCE5C94CE3624B62C44088605FD9A328B4D502A964FCEA64EEBDABCD20700D"
	PublishedPasswordHashHash = "4EA27369A05BE38CF475000B83A20671D39BA6AD0EC04AC86976FED748E6C554"
)

// matchesPublished 值是否命中泄露指纹（SHA256 hex，大小写无关）。
func matchesPublished(value, fingerprint string) bool {
	if value == "" {
		return false
	}
	sum := sha256.Sum256([]byte(value))
	return strings.EqualFold(hex.EncodeToString(sum[:]), fingerprint)
}

type authFile struct {
	SigningKey     string `json:"SigningKey"`
	PasswordHash   string `json:"PasswordHash"`
	BootstrapToken string `json:"BootstrapToken"`
}

// LocalAuthSettings 部署本地认证材料（.aitool-auth.json；绝不写进可分发配置）。
type LocalAuthSettings struct {
	mu   sync.Mutex
	path string
}

// NewLocalAuthSettings path 默认 <cwd>/.aitool-auth.json。
func NewLocalAuthSettings(path string) *LocalAuthSettings {
	if path == "" {
		path = ".aitool-auth.json"
	}
	return &LocalAuthSettings{path: path}
}

// ResolveSigningKey 解析 JWT 签名密钥：显式配置（非泄露默认）优先，否则读/生成本地文件。
func (l *LocalAuthSettings) ResolveSigningKey(configured string) (string, error) {
	if configured != "" && !matchesPublished(configured, PublishedSigningKeyHash) {
		if len([]byte(configured)) < 32 {
			return "", fmt.Errorf("crypto: Jwt:SigningKey 至少需要 32 UTF-8 字节（当前 %d）", len([]byte(configured)))
		}
		return configured, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	release, err := l.lockFile()
	if err != nil {
		return "", err
	}
	defer release()
	data, err := l.read()
	if err != nil {
		return "", err
	}
	if data.SigningKey == "" || matchesPublished(data.SigningKey, PublishedSigningKeyHash) {
		key := make([]byte, 48)
		if _, err := rand.Read(key); err != nil {
			return "", err
		}
		data.SigningKey = base64.StdEncoding.EncodeToString(key)
		if err := l.save(data); err != nil {
			return "", err
		}
	}
	if len([]byte(data.SigningKey)) < 32 {
		return "", fmt.Errorf("crypto: 本地签名密钥无效，请从安全备份恢复 .aitool-auth.json")
	}
	return data.SigningKey, nil
}

// HasConfiguredPassword 报告是否已设置密码哈希（泄露默认哈希视作未配置，拒绝认证并阻止跳过密码）。
func (l *LocalAuthSettings) HasConfiguredPassword() bool {
	data, err := l.read()
	if err != nil {
		return false
	}
	return data.PasswordHash != "" && !matchesPublished(data.PasswordHash, PublishedPasswordHashHash)
}

// GetPasswordHash 读取密码哈希；命中泄露指纹直接拒绝启动（不自动重置）。
func (l *LocalAuthSettings) GetPasswordHash() (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	data, err := l.read()
	if err != nil {
		return "", err
	}
	if matchesPublished(data.PasswordHash, PublishedPasswordHashHash) {
		return "", fmt.Errorf("crypto: 历史分发默认密码哈希已泄露，请通过安全部署配置设置新的 AdminAuth:PasswordHash；不会自动重置")
	}
	return data.PasswordHash, nil
}

// SavePasswordHash 原子写密码哈希。
func (l *LocalAuthSettings) SavePasswordHash(hash string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	release, err := l.lockFile()
	if err != nil {
		return err
	}
	defer release()
	data, err := l.read()
	if err != nil {
		return err
	}
	data.PasswordHash = hash
	return l.save(data)
}

// GetBootstrapToken 首次设置初始化令牌（自动生成 64 hex；持久化）。
func (l *LocalAuthSettings) GetBootstrapToken() (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	release, err := l.lockFile()
	if err != nil {
		return "", err
	}
	defer release()
	data, err := l.read()
	if err != nil {
		return "", err
	}
	if data.BootstrapToken == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		data.BootstrapToken = hex.EncodeToString(b)
		if err := l.save(data); err != nil {
			return "", err
		}
	}
	return data.BootstrapToken, nil
}

// IsBootstrapTokenValid 定长比较初始化令牌。
func (l *LocalAuthSettings) IsBootstrapTokenValid(candidate string) bool {
	if candidate == "" || len(candidate) > 1024 {
		return false
	}
	expected, err := l.GetBootstrapToken()
	if err != nil {
		return false
	}
	eh := sha256.Sum256([]byte(expected))
	ah := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(eh[:], ah[:]) == 1
}

// TrySetInitialPassword 仅未设置密码时可用；成功后清空初始化令牌。
func (l *LocalAuthSettings) TrySetInitialPassword(password string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	release, err := l.lockFile()
	if err != nil {
		return false, err
	}
	defer release()
	data, err := l.read()
	if err != nil {
		return false, err
	}
	if data.PasswordHash != "" && !matchesPublished(data.PasswordHash, PublishedPasswordHashHash) {
		return false, nil
	}
	data.PasswordHash = HashPassword(password)
	data.BootstrapToken = ""
	return true, l.save(data)
}

// lockFile 独占锁（O_EXCL + 陈旧锁自动回收，最多重试 ~2.5s）。
func (l *LocalAuthSettings) lockFile() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil && !os.IsExist(err) {
		return nil, err
	}
	lockPath := l.path + ".lock"
	for attempt := 0; ; attempt++ {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			return func() { _ = f.Close(); _ = os.Remove(lockPath) }, nil
		}
		if os.IsExist(err) {
			if info, serr := os.Stat(lockPath); serr == nil && time.Since(info.ModTime()) > 30*time.Second {
				_ = os.Remove(lockPath)
			}
		}
		if attempt >= 100 {
			return nil, fmt.Errorf("crypto: 本地认证文件锁获取失败: %w", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// read 损坏即 fail-closed（绝不静默换新凭据，对齐 .NET）。
func (l *LocalAuthSettings) read() (*authFile, error) {
	data, err := os.ReadFile(l.path)
	if err != nil {
		if os.IsNotExist(err) {
			return &authFile{}, nil
		}
		return nil, fmt.Errorf("crypto: 本地认证文件不可读: %w", err)
	}
	var af authFile
	if err := json.Unmarshal(data, &af); err != nil {
		return nil, fmt.Errorf("crypto: 本地认证文件损坏，请从安全备份恢复: %w", err)
	}
	return &af, nil
}

// save 临时文件 + fsync + 原子替换。
func (l *LocalAuthSettings) save(af *authFile) error {
	payload, err := json.Marshal(af)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", l.path, time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, l.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
