package storage

import (
	"context"

	"github.com/kaixin1995/AITool/go/internal/secretcodec"
)

// DBSecretPrefix 数据库加密敏感列密文前缀（确定性 SIV-XChaCha20-Poly1305）。
const DBSecretPrefix = secretcodec.DBSecretPrefix

// SecretCodec 数据库敏感字段加解密编解码器（由 crypto.Vault 实现）。
type SecretCodec = secretcodec.SecretCodec

// SetSecretCodec 注册进程级数据库敏感字段编解码器（nil 表示关闭加密）。
func SetSecretCodec(c SecretCodec) { secretcodec.Set(c) }

// ActiveSecretCodec 返回当前注册的数据库编解码器（未设置时返回 nil）。
func ActiveSecretCodec() SecretCodec { return secretcodec.Active() }

// WithRawRead 标记查询跳过驱动层自动解密，直接读取物理密文（供启动加密器与审计测试使用）。
func WithRawRead(ctx context.Context) context.Context { return secretcodec.WithRawRead(ctx) }

// IsRawRead 判断当前查询是否要求读取未解密的物理值。
func IsRawRead(ctx context.Context) bool { return secretcodec.IsRawRead(ctx) }

// SealText 使用当前全局编解码器对字符串加密；未启用编解码器时原样返回。
func SealText(s string) string { return secretcodec.SealText(s) }

// SealPtr 返回加密后的字符串新指针，不修改原指针指向的值。
func SealPtr(p *string) *string { return secretcodec.SealPtr(p) }

// SealArg 对 SQL 参数（string / *string / sql.NullString / nil）执行加密；其余类型原样透传。
func SealArg(v any) any { return secretcodec.SealArg(v) }
