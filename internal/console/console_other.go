//go:build !windows

// Package console 在非 Windows 上的退化实现：只为了让 `go test ./...` 和
// 本地调试能跑通。真正的行为见 console_windows.go。
package console

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// HasConsole 判断 stdin 是不是字符设备（管道/重定向时不算）。
func HasConsole() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// Stdout 在非 Windows 上就是 os.Stdout（终端本来就是 UTF-8）。
func Stdout() io.Writer { return os.Stdout }

// IsElevated 在非 Windows 上恒为 true。
func IsElevated() bool { return true }

// ErrNotSupported 表示该系统不支持自提权重启。
var ErrNotSupported = errors.New("自动提升权限仅在 Windows 上可用")

// RelaunchElevated 在非 Windows 上不支持。
func RelaunchElevated(args []string) error { return ErrNotSupported }

var stdin = bufio.NewReader(os.Stdin)

// Prompt 读一行输入，空输入时返回 def。
func Prompt(label, def string) (string, error) {
	if def != "" {
		fmt.Printf("%s [%s]: ", label, def)
	} else {
		fmt.Printf("%s: ", label)
	}
	line, err := stdin.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return "", err
	}
	if v := strings.TrimSpace(line); v != "" {
		return v, nil
	}
	return def, nil
}

// PromptSecret 读一行输入（非 Windows 上不做回显处理）。
func PromptSecret(label string) (string, error) {
	fmt.Printf("%s: ", label)
	line, err := stdin.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// Pause 等一次回车。
func Pause(label string) {
	if !HasConsole() {
		return
	}
	fmt.Print(label)
	_, _ = stdin.ReadString('\n')
}
