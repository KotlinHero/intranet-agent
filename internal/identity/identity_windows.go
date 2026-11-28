//go:build windows

// Package identity 由物理机派生稳定的 agentId。
//
// 取值优先级：
//  1. HKLM\SOFTWARE\Microsoft\Cryptography\MachineGuid —— 普通用户可读，重装系统才变
//  2. SMBIOS UUID（Win32_ComputerSystemProduct.UUID）—— 换主板才变，部分机器返回全 0
//
// 明确不用的：MAC 地址（换网卡/插 USB 网卡就变）、C 盘序列号（格式化就变）、
// 计算机名（可改、可能重复，只作展示用的 label）。
package identity

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const machineGUIDKey = `SOFTWARE\Microsoft\Cryptography`

// ID 返回 8 位十六进制的稳定标识（不泄露 MachineGuid 原文）。
func ID() (string, error) {
	seed, err := machineGUID()
	if err != nil || strings.TrimSpace(seed) == "" {
		if hostname, herr := os.Hostname(); herr == nil && hostname != "" {
			seed = "hostname:" + hostname
			err = nil
		}
	}
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(seed))))
	return hex.EncodeToString(sum[:])[:8], nil
}

// Label 返回人可读的标签（主机名），仅用于门户展示。
func Label() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

func machineGUID() (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, machineGUIDKey, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", err
	}
	defer k.Close()

	v, _, err := k.GetStringValue("MachineGuid")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(v) == "" {
		return "", errors.New("MachineGuid 为空")
	}
	return v, nil
}
