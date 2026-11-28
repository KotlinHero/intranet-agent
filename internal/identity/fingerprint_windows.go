//go:build windows

package identity

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"strings"
)

// Fingerprint 用来识别"克隆镜像撞 ID"：即使 MachineGuid 相同，
// 主机名或网卡 MAC 不同也能区分出来。
//
// 注意它只是提示性的：运维仍可能把两台机器的三样都做成一样。
func Fingerprint() string {
	parts := []string{
		mustGUID(),
		strings.ToLower(hostname()),
		strings.ToLower(firstMAC()),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:])[:16]
}

func mustGUID() string {
	v, err := machineGUID()
	if err != nil {
		return ""
	}
	return strings.ToLower(v)
}

func hostname() string {
	h, err := osHostname()
	if err != nil {
		return ""
	}
	return h
}

func firstMAC() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, it := range ifaces {
		if it.Flags&net.FlagLoopback != 0 || len(it.HardwareAddr) == 0 {
			continue
		}
		return it.HardwareAddr.String()
	}
	return ""
}
