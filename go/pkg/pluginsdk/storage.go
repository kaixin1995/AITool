package pluginsdk

import (
	"context"
	"database/sql"
)

// StorageBackendPlugin 扩展点 9：存储底座。业务层一律经 Runtime.Storage() 使用。
type StorageBackendPlugin interface {
	Plugin
}

// StorageBackend 存储后端能力面（内置 sqlite 实现）。
type StorageBackend interface {
	// DB 底层连接（读写分离由实现内部保证：writer 串行 / reader 有界）。
	DB() *sql.DB
	// Name 后端名（sqlite/postgres…）。
	Name() string
	// Close 关闭全部连接（内核停机时调用）。
	Close() error
}

// SecretVault 密钥库： purpose AAD 绑定用途防串用（proxy_profile/session_isolation/gateway_enhancement…）。
type SecretVault interface {
	Encrypt(ctx context.Context, purpose string, plaintext []byte) ([]byte, error)
	Decrypt(ctx context.Context, purpose string, ciphertext []byte) ([]byte, error)
}
