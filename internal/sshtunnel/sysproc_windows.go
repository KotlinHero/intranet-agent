//go:build windows

package sshtunnel

import "syscall"

// CREATE_NO_WINDOW：从服务里起 ssh.exe 时不弹出黑框。
// 这是 Windows 服务里跑子进程最容易被忽略的一条 —— 不设的话医院机器上每次
// 重连都会闪一下窗口。
const createNoWindow = 0x08000000

func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}
