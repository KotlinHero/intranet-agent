//go:build windows

// Package console 处理"双击 exe 装自己"时躲不开的三件事：
//
//  1. 控制台代码页 —— Win7 中文版是 cp936，Go 写出去的是 UTF-8，不切就是乱码；
//  2. 权限 —— 注册服务必须管理员，非管理员时自己拉一个提权的自己；
//  3. 交互 —— 问几个问题、隐藏令牌输入、结束时等回车（否则窗口一闪而过）。
package console

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procGetConsoleWindow   = kernel32.NewProc("GetConsoleWindow")
	procSetConsoleOutputCP = kernel32.NewProc("SetConsoleOutputCP")
	procSetConsoleCP       = kernel32.NewProc("SetConsoleCP")

	// 输入回显是控制台输入模式的一位，x/sys 没有包，直接调。
	procGetConsoleMode = kernel32.NewProc("GetConsoleMode")
	procSetConsoleMode = kernel32.NewProc("SetConsoleMode")
)

const enableEchoInput = 0x0004

// HasConsole 判断当前进程是否挂着控制台窗口（双击 = 有；服务/管道 = 没有）。
func HasConsole() bool {
	h, _, _ := procGetConsoleWindow.Call()
	return h != 0
}

// EnableUTF8 把控制台切到 UTF-8（65001）。没有控制台时是空操作。
func EnableUTF8() {
	if !HasConsole() {
		return
	}
	_, _, _ = procSetConsoleOutputCP.Call(65001)
	_, _, _ = procSetConsoleCP.Call(65001)
}

// IsElevated 判断当前进程是否已提权（UAC 视角，不是"是否在 Administrators 组"）。
func IsElevated() bool {
	t, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return false
	}
	defer t.Close()
	return t.IsElevated()
}

// RelaunchElevated 用 "runas" 重新拉起自己（保留原参数），成功时返回 nil。
// 调用方拿到 nil 后应当直接退出，把控制权交给提权后的进程。
func RelaunchElevated(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}

	verb, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return err
	}
	file, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	argline, err := windows.UTF16PtrFromString(quoteArgs(args))
	if err != nil {
		return err
	}
	var dirPtr *uint16
	if cwd != "" {
		if dirPtr, err = windows.UTF16PtrFromString(cwd); err != nil {
			return err
		}
	}

	// SW_SHOWNORMAL：提权后的进程自己会开一个新控制台。
	if err := windows.ShellExecute(0, verb, file, argline, dirPtr, 1); err != nil {
		return err
	}
	return nil
}

// quoteArgs 把参数拼成 Windows 命令行。参数里有空格或引号时加双引号。
func quoteArgs(args []string) string {
	parts := make([]string, 0, len(args))
	for _, a := range args {
		if a == "" {
			parts = append(parts, `""`)
			continue
		}
		if strings.ContainsAny(a, " \t\"") {
			parts = append(parts, `"`+strings.ReplaceAll(a, `"`, `\"`)+`"`)
			continue
		}
		parts = append(parts, a)
	}
	return strings.Join(parts, " ")
}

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

// PromptSecret 读一行输入并尽量关闭回显（令牌不该留在屏幕上）。
func PromptSecret(label string) (string, error) {
	fmt.Printf("%s: ", label)
	restore := disableEcho()
	line, err := stdin.ReadString('\n')
	if restore != nil {
		restore()
	}
	fmt.Println()
	if err != nil && strings.TrimSpace(line) == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// Pause 等一次回车。没控制台时立刻返回，避免脚本调用被挂住。
func Pause(label string) {
	if !HasConsole() {
		return
	}
	fmt.Print(label)
	_, _ = stdin.ReadString('\n')
}

func disableEcho() (restore func()) {
	h, err := windows.GetStdHandle(windows.STD_INPUT_HANDLE)
	if err != nil || h == windows.InvalidHandle {
		return nil
	}
	var mode uint32
	if r, _, _ := procGetConsoleMode.Call(uintptr(h), uintptr(unsafe.Pointer(&mode))); r == 0 {
		return nil
	}
	_, _, _ = procSetConsoleMode.Call(uintptr(h), uintptr(mode&^enableEchoInput))
	return func() {
		_, _, _ = procSetConsoleMode.Call(uintptr(h), uintptr(mode))
	}
}

// ErrNoConsole 表示当前进程没有控制台，交互式安装无法进行。
var ErrNoConsole = errors.New("当前进程没有控制台，无法交互式安装")
