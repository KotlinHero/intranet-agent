//go:build windows

// Package service 把 agent 挂成 Windows 服务。
//
// 注意：注册服务需要管理员权限（M2 的 install 会检查并给出明确提示）；
// 用户若没有管理员，只能退化成"登录时启动的计划任务"，重启后需要有人登录。
package service

import (
	"context"
	"errors"

	"golang.org/x/sys/windows/svc"
)

// Name 是服务名（sc query intranet-agent）。
const Name = "intranet-agent"

// DisplayName 是服务管理器里显示的名字。
const DisplayName = "Intranet Site Agent"

// IsWindowsService 判断当前进程是不是被 SCM 拉起来的。
func IsWindowsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

// Run 在当前进程内跑服务分发循环，阻塞到服务停止。
func Run(run func(ctx context.Context) error) error {
	return svc.Run(Name, &handler{run: run})
}

type handler struct {
	run func(ctx context.Context) error
}

func (h *handler) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown

	changes <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})

	go func() {
		defer close(done)
		if err := h.run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			// 服务里的错误只能通过事件日志/文件日志体现，M2 接上日志后写这里。
			_ = err
		}
	}()

	changes <- svc.Status{State: svc.Running, Accepts: accepted}

	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				cancel()
				<-done
				return false, 0
			}
		case <-done:
			return false, 0
		}
	}
}
