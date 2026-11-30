// Package session_isolation G5.2 衍生会话隔离（对齐 .NET SessionIsolationDeriver.cs /
// SessionIsolationKeyStore.cs / AccountSessionIsolationService.cs）。
// 部署级 256-bit 派生密钥 + 版本化 HMAC 会话标识（按 client/provider/account 域隔离）；
// 令牌/路由/熔断/工作区/请求状态一律不参与派生。
package session_isolation

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// DerivationProtocolVersion 派生线协议版本（第一个 HMAC 字段）；
// 与密钥存储格式版本解耦：存储 v1→v2 迁移不得改变任何派生标识（逐字节一致）。
const DerivationProtocolVersion = 1

// MaxFieldUTF8Bytes 单字段上限（绑定敌意输入的工作/内存量；不截断不归一化）。
const MaxFieldUTF8Bytes = 1024 * 1024

// KeySizeBytes 部署级派生密钥长度（256-bit）。
const KeySizeBytes = 32

// Derivation 单次派生结果（十六进制值 + 密钥代际指纹）。
type Derivation struct {
	Value         string
	KeyGeneration string
}

// KeySource 密钥供给抽象（Deriver 只依赖读取；每次派生重读、无明文缓存遮蔽 DB 损伤）。
type KeySource interface {
	ReadKey(ctx context.Context) ([]byte, error)
}

// Deriver 版本化 HMAC 会话标识派生器。
type Deriver struct {
	keySource KeySource
}

// NewDeriver 创建派生器。
func NewDeriver(keySource KeySource) *Deriver {
	return &Deriver{keySource: keySource}
}

// Derive 定长 64 字符小写十六进制 HMAC-SHA256。
func (d *Deriver) Derive(ctx context.Context, clientScope, providerKey, accountID, fieldDomain, seed string) (string, error) {
	digest, _, err := d.deriveCore(ctx, clientScope, providerKey, accountID, fieldDomain, seed)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(digest), nil
}

// DerivePositiveInt63 Google 兼容不变十进制 [1, Int63Max]，至多 19 位。
func (d *Deriver) DerivePositiveInt63(ctx context.Context, clientScope, providerKey, accountID, fieldDomain, seed string) (string, error) {
	digest, _, err := d.deriveCore(ctx, clientScope, providerKey, accountID, fieldDomain, seed)
	if err != nil {
		return "", err
	}
	value := binary.BigEndian.Uint64(digest) & 0x7fffffffffffffff
	if value == 0 {
		value = 1
	}
	return strconv.FormatUint(value, 10), nil
}

// DeriveInt64 完整有符号 Int64 线上值（大端解释，与十六进制会话同域隔离）。
func (d *Deriver) DeriveInt64(ctx context.Context, clientScope, providerKey, accountID, fieldDomain, seed string) (string, error) {
	digest, _, err := d.deriveCore(ctx, clientScope, providerKey, accountID, fieldDomain, seed)
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(int64(binary.BigEndian.Uint64(digest)), 10), nil
}

// DeriveUUID 会话稳定 UUID（D 格式，RFC 4122 v4 形态）：Antigravity 官方封套
// conversation/trajectory 标识（轨迹随会话稳定、步号递增）。
func (d *Deriver) DeriveUUID(ctx context.Context, clientScope, providerKey, accountID, fieldDomain, seed string) (string, error) {
	digest, _, err := d.deriveCore(ctx, clientScope, providerKey, accountID, fieldDomain, seed)
	if err != nil {
		return "", err
	}
	guidBytes := make([]byte, 16)
	copy(guidBytes, digest[:16])
	guidBytes[6] = (guidBytes[6] & 0x0F) | 0x40
	guidBytes[8] = (guidBytes[8] & 0x3F) | 0x80
	return formatGUIDD([16]byte(guidBytes)), nil
}

// DeriveWithGeneration 带密钥代际的派生。
func (d *Deriver) DeriveWithGeneration(ctx context.Context, clientScope, providerKey, accountID, fieldDomain, seed string) (Derivation, error) {
	digest, generation, err := d.deriveCore(ctx, clientScope, providerKey, accountID, fieldDomain, seed)
	if err != nil {
		return Derivation{}, err
	}
	return Derivation{Value: hex.EncodeToString(digest), KeyGeneration: generation}, nil
}

// deriveCore 六字段有序 HMAC（.NET v1 线编码：每字段 4 字节无符号大端长度 + 严格 UTF-8）。
// 字符串不 trim/大小写折叠/归一化/截断/拼接；GUID 为 D 格式（小写连字符）。
func (d *Deriver) deriveCore(ctx context.Context, clientScope, providerKey, accountID, fieldDomain, seed string) ([]byte, string, error) {
	if strings.TrimSpace(clientScope) == "" || strings.TrimSpace(providerKey) == "" ||
		strings.TrimSpace(fieldDomain) == "" {
		return nil, "", errors.New("session_isolation: 派生字段不能为空白")
	}
	if accountID == "" || accountID == "00000000-0000-0000-0000-000000000000" {
		return nil, "", errors.New("session_isolation: 需要具体账号身份")
	}
	fields := []string{
		strconv.Itoa(DerivationProtocolVersion),
		clientScope,
		providerKey,
		strings.ToLower(accountID),
		fieldDomain,
		seed,
	}
	for _, field := range fields {
		if len(field) > MaxFieldUTF8Bytes || utf8.RuneCountInString(field) > MaxFieldUTF8Bytes {
			return nil, "", errors.New("session_isolation: 字段超出 UTF-8 大小限制")
		}
	}
	key, err := d.keySource.ReadKey(ctx)
	if err != nil {
		return nil, "", err
	}
	generation := ComputeGeneration(key)
	mac := hmac.New(sha256.New, key)
	var length [4]byte
	for _, field := range fields {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		binary.BigEndian.PutUint32(length[:], uint32(len(field)))
		_, _ = mac.Write(length[:])
		_, _ = mac.Write([]byte(field))
	}
	digest := mac.Sum(nil)
	return digest, generation, nil
}

// ComputeGeneration 密钥代际指纹（SHA-256 hex，非秘密存储字符串）。
func ComputeGeneration(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}

// formatGUIDD 16 字节 → .NET Guid "D" 格式（小写连字符；混合端序与 Guid 构造一致）。
func formatGUIDD(b [16]byte) string {
	return fmt.Sprintf("%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		b[3], b[2], b[1], b[0], b[5], b[4], b[7], b[6], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
}

// randomKey 生成部署级随机密钥。
func randomKey() ([]byte, error) {
	key := make([]byte, KeySizeBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return key, nil
}
