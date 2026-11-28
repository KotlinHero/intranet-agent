//go:build !windows

package identity

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
)

// Fingerprint 在非 Windows 上退化为主机名哈希（仅本地开发用）。
func Fingerprint() string {
	h, _ := os.Hostname()
	sum := sha256.Sum256([]byte(h))
	return hex.EncodeToString(sum[:])[:16]
}
