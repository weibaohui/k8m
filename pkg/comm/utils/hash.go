package utils

import (
	"crypto/sha256"
	"encoding/hex"
)

// SHA256Hex 返回字符串的 SHA-256 十六进制摘要，用于仅保存凭证的不可逆等价值。
func SHA256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
