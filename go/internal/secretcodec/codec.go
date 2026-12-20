// Package secretcodec 提供数据库敏感字段加解密编解码器的零依赖叶子契约与全局注册表。
package secretcodec

import (
	"context"
	"database/sql"
	"sync/atomic"
)

// DBSecretPrefix 数据库加密敏感列密文前缀（确定性 SIV-XChaCha20-Poly1305）。
const DBSecretPrefix = "aitool:siv:v1:"

// SecretCodec 数据库敏感字段加解密编解码器（由 crypto.Vault 实现）。
type SecretCodec interface {
	SealDBSecret(plaintext string) string
	UnsealDBSecret(stored string) (string, error)
}

type codecBox struct {
	codec SecretCodec
}

var activeCodec atomic.Pointer[codecBox]

// Set 注册进程级数据库敏感字段编解码器（nil 表示关闭加密）。
func Set(c SecretCodec) {
	if c == nil {
		activeCodec.Store(nil)
		return
	}
	activeCodec.Store(&codecBox{codec: c})
}

// Active 返回当前注册的数据库编解码器（未设置时返回 nil）。
func Active() SecretCodec {
	if box := activeCodec.Load(); box != nil {
		return box.codec
	}
	return nil
}

type rawReadCtxKey struct{}

// WithRawRead 标记查询跳过驱动层自动解密，直接读取物理密文（供启动加密器与审计测试使用）。
func WithRawRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, rawReadCtxKey{}, true)
}

// IsRawRead 判断当前查询是否要求读取未解密的物理值。
func IsRawRead(ctx context.Context) bool {
	v, _ := ctx.Value(rawReadCtxKey{}).(bool)
	return v
}

// SealText 使用当前全局编解码器对字符串加密；未启用编解码器时原样返回。
func SealText(s string) string {
	c := Active()
	if c == nil {
		return s
	}
	return c.SealDBSecret(s)
}

// SealPtr 返回加密后的字符串新指针，不修改原指针指向的值。
func SealPtr(p *string) *string {
	if p == nil {
		return nil
	}
	sealed := SealText(*p)
	return &sealed
}

// SealArg 对 SQL 参数（string / *string / sql.NullString / nil）执行加密；其余类型原样透传。
func SealArg(v any) any {
	c := Active()
	if c == nil || v == nil {
		return v
	}
	switch val := v.(type) {
	case string:
		return c.SealDBSecret(val)
	case *string:
		if val == nil {
			return nil
		}
		return c.SealDBSecret(*val)
	case sql.NullString:
		if !val.Valid {
			return nil
		}
		return c.SealDBSecret(val.String)
	default:
		return v
	}
}
