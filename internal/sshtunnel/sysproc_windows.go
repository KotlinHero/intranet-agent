//go:build windows

package sshtunnel

import "syscall"

// CREATE_NO_WINDOW：external 模式下从服务里起 ssh.exe 时不弹出黑框。
// 这是 Windows 服务里跑子进程最容易被忽略的一条 —— 不设的话医院机器上每次
// 重连都会闪一下窗口。native 模式没有子进程，不受影响。
const createNoWindow = 0x08000000

func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}
