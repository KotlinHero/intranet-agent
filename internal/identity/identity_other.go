//go:build !windows

package identity

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
)

// ID 在非 Windows 上退化为主机名哈希，仅用于开发/测试。
// 真正的实现见 identity_windows.go。
func ID() (string, error) {
	h, err := os.Hostname()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(strings.ToLower(h)))
	return hex.EncodeToString(sum[:])[:8], nil
}

// Label 返回人可读标签。
func Label() string {
	h, _ := os.Hostname()
	return h
}
