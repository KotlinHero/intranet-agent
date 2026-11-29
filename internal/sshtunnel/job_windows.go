//go:build windows

package sshtunnel

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 仅 external 模式使用：Windows 上子进程默认不会随父进程退出 —— agent 被杀掉后
// ssh 会变孤儿，下次启动就抢不到端口（"remote port forwarding failed"）。
// 用一个 KILL_ON_JOB_CLOSE 的 Job Object 把所有 ssh 关在里面，
// 父进程句柄一关（进程死掉时由系统关闭），子进程随之被终止。
// native 模式没有子进程，不需要这段。

var (
	jobOnce   sync.Once
	jobHandle windows.Handle
	jobErr    error
)

func initJob() {
	jobOnce.Do(func() {
		h, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			jobErr = err
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
			BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
				LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
			},
		}
		if _, err := windows.SetInformationJobObject(
			h,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		); err != nil {
			jobErr = err
			_ = windows.CloseHandle(h)
			return
		}
		jobHandle = h
	})
}

// assignToJob 把刚启动的子进程放进 job（Win7 没有 PROC_THREAD_ATTRIBUTE_JOB_LIST，
// 只能在 Start 之后 assign，存在极小的竞态窗口）。
func assignToJob(pid int) {
	initJob()
	if jobErr != nil || jobHandle == 0 {
		return
	}
	p, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(p)
	_ = windows.AssignProcessToJobObject(jobHandle, p)
}
