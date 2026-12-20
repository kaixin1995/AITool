package session_isolation

// 部署级派生密钥存储（对齐 .NET SessionIsolationKeyStore.cs）。
// Go 原生只写 v2 裸 base64（71bde58 裁决：密钥直存库内，无外部钥匙圈依赖）；
// .NET v1 DataProtection 密文行对 Go 不可解 → 按 UndecryptablePersistedKey 语义
// 自愈轮换（密钥/标记/引用冲突墓碑单事务原子提交）。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

const (
	// StorageVersionV2 裸 base64 存储版本。
	StorageVersionV2 = 2
	// StorageVersionV1Legacy .NET DataProtection 密文行（Go 不可解）。
	StorageVersionV1Legacy = 1
	// SingletonId 单例行 Id。
	SingletonId = 1
	// maxStoredKeyLen 存储串上限（绑定敌意 DB 内容）。
	maxStoredKeyLen = 4096
)

// rotationUnreadableMessage 轮换后读不回 = 存储失效（fail-closed 不循环轮换）。
const rotationUnreadableMessage = "The session isolation key was rotated but the replacement cannot be read back; the key storage is not functional."

// KeyStore 部署级密钥存储（实现 KeySource）。
type KeyStore struct {
	Writer *sql.DB
	Reader *sql.DB
}

// EnsureInitialized 启动时初始化/自愈（在任一请求持有写事务之前调用）。
func (s *KeyStore) EnsureInitialized(ctx context.Context) error {
	_, err := s.ReadKey(ctx)
	return err
}

// ReadKey 每次派生重读（无明文缓存遮蔽 DB 损伤：损伤在下次派生时自愈）。
func (s *KeyStore) ReadKey(ctx context.Context) ([]byte, error) {
	rows, metadata, err := s.readState(ctx, s.Reader)
	if err != nil {
		return nil, err
	}
	key, reason := unlock(rows, metadata)
	if key == nil {
		return s.rotate(ctx, reason)
	}
	if rows[0].Version == StorageVersionV1Legacy {
		// .NET v1 DataProtection 密文对 Go 不可解；按可读性校验失败的同一路径轮换。
		return s.rotate(ctx, reasonUndecryptable)
	}
	return key, nil
}

// TryReadCurrentGeneration 当前代际（无可用密钥返回空）。
func (s *KeyStore) TryReadCurrentGeneration(ctx context.Context) (string, error) {
	rows, metadata, err := s.readState(ctx, s.Reader)
	if err != nil {
		return "", err
	}
	key, _ := unlock(rows, metadata)
	if key == nil {
		return "", nil
	}
	return ComputeGeneration(key), nil
}

type keyRow struct {
	Version      int
	ProtectedKey string
}

type metadataRow struct {
	Version                 int
	ProtectedKeyFingerprint string
}

// readState 标记先读：并发原子初始化可能在两次读之间可见，轮换在写锁内重读。
type queryDB interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (s *KeyStore) readState(ctx context.Context, db queryDB) ([]keyRow, []metadataRow, error) {
	var metadata []metadataRow
	mrows, err := db.QueryContext(ctx, "SELECT Id, Version, ProtectedKeyFingerprint FROM SessionIsolationKeyMetadata LIMIT 2")
	if err != nil {
		return nil, nil, err
	}
	for mrows.Next() {
		var id, version int
		var fingerprint string
		if err := mrows.Scan(&id, &version, &fingerprint); err != nil {
			mrows.Close()
			return nil, nil, err
		}
		metadata = append(metadata, metadataRow{Version: version, ProtectedKeyFingerprint: fingerprint})
	}
	if err := mrows.Err(); err != nil {
		mrows.Close()
		return nil, nil, err
	}
	mrows.Close()

	var rows []keyRow
	krows, err := db.QueryContext(ctx, "SELECT Id, Version, ProtectedKey FROM SessionIsolationKeys LIMIT 2")
	if err != nil {
		return nil, nil, err
	}
	for krows.Next() {
		var id, version int
		var protectedKey string
		if err := krows.Scan(&id, &version, &protectedKey); err != nil {
			krows.Close()
			return nil, nil, err
		}
		rows = append(rows, keyRow{Version: version, ProtectedKey: protectedKey})
	}
	if err := krows.Err(); err != nil {
		krows.Close()
		return nil, nil, err
	}
	krows.Close()
	return rows, metadata, nil
}

type rotateReason int

const (
	reasonFresh rotateReason = iota
	reasonInvalid
	reasonUndecryptable
)

// unlock 校验持久化状态并解锁密钥（返回 nil key + 原因表示需轮换）。
func unlock(rows []keyRow, metadata []metadataRow) ([]byte, rotateReason) {
	if len(rows) == 0 && len(metadata) == 0 {
		return nil, reasonFresh
	}
	if len(rows) != 1 || rows[0].Version != StorageVersionV2 ||
		strings.TrimSpace(rows[0].ProtectedKey) == "" || len(rows[0].ProtectedKey) > maxStoredKeyLen ||
		len(metadata) != 1 || metadata[0].Version != rows[0].Version ||
		!strings.EqualFold(metadata[0].ProtectedKeyFingerprint, fingerprint(rows[0].ProtectedKey)) {
		// v1 行的版本校验在此不匹配（v2 期望）→ 走 v1 分支前置判断。
		if len(rows) == 1 && rows[0].Version == StorageVersionV1Legacy &&
			len(metadata) == 1 && metadata[0].Version == rows[0].Version &&
			strings.EqualFold(metadata[0].ProtectedKeyFingerprint, fingerprint(rows[0].ProtectedKey)) {
			return nil, reasonUndecryptable
		}
		return nil, reasonInvalid
	}
	key, err := base64.StdEncoding.DecodeString(rows[0].ProtectedKey)
	if err != nil || len(key) != KeySizeBytes {
		return nil, reasonUndecryptable
	}
	return key, reasonFresh // reasonFresh 仅占位；key 非 nil 时忽略
}

// fingerprint 存储串 SHA-256 hex（非秘密指纹，检测密钥行丢失/替换）。
func fingerprint(stored string) string {
	sum := sha256.Sum256([]byte(stored))
	return hex.EncodeToString(sum[:])
}

// rotate 原子轮换：写者优先占位（并发初始化由 SQLite 仲裁），
// 已有可用标记则采纳并发赢家；否则密钥/标记/引用墓碑单事务替换。
func (s *KeyStore) rotate(ctx context.Context, reason rotateReason) ([]byte, error) {
	conn, err := s.Writer.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	candidate, err := randomKey()
	if err != nil {
		return nil, err
	}
	stored := base64.StdEncoding.EncodeToString(candidate)

	// 写者优先占位：INSERT ... ON CONFLICT DO NOTHING；SQLite 仲裁并发初始化。
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO SessionIsolationKeyMetadata (Id, Version, ProtectedKeyFingerprint) VALUES (?, ?, ?) ON CONFLICT (Id) DO NOTHING",
		SingletonId, StorageVersionV2, fingerprint(stored)); err != nil {
		return nil, err
	}
	rows, metadata, rerr := s.readState(ctx, conn)
	if rerr != nil {
		return nil, rerr
	}
	adopted, _ := unlock(rows, metadata)
	if adopted != nil {
		// 并发赢家已落库且可用 → 采纳（v2 原生环境无 v1 降级转换需求）。
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return nil, err
		}
		committed = true
		return adopted, nil
	}
	// 替换缺失/损坏状态：派生 owner 身份随轮换失效；冲突墓碑保留至 TTL，
	// 旧标识不得改派给其他 owner。
	if _, err := conn.ExecContext(ctx, "DELETE FROM SessionIsolationKeyMetadata"); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM SessionIsolationKeys"); err != nil {
		return nil, err
	}
	// 墓碑同事务落库：派生 owner 身份随轮换失效的旧标识不得改派给其他 owner。
	if _, err := conn.ExecContext(ctx,
		"UPDATE UpstreamReferenceOwners SET IsConflict=1 WHERE IsConflict=0"); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO SessionIsolationKeyMetadata (Id, Version, ProtectedKeyFingerprint) VALUES (?, ?, ?)",
		SingletonId, StorageVersionV2, fingerprint(stored)); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO SessionIsolationKeys (Id, Version, ProtectedKey) VALUES (?, ?, ?)",
		SingletonId, StorageVersionV2, stored); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, err
	}
	committed = true

	// 提交后新读校验：写不回读的存储 fail-closed 而非循环轮换。
	rows, metadata, rerr = s.readState(ctx, s.Reader)
	if rerr != nil {
		return nil, rerr
	}
	key, _ := unlock(rows, metadata)
	if key == nil {
		return nil, errors.New(rotationUnreadableMessage)
	}
	return key, nil
}
