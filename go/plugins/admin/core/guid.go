package core

import "crypto/rand"

// guidRandByte 密码学随机字节（新建实体 Id；非安全敏感仅保证唯一性）。
func guidRandByte() byte {
	var b [1]byte
	_, _ = rand.Read(b[:])
	return b[0]
}
