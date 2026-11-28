// Package sshtunnel 管一条 `ssh -N -R` 子进程：拼参数、启动、停止。
//
// 一条隧道一个进程（不是一个进程挂多个 -R）：
//   - 增删站点只影响自己那条，其他站点零中断；
//   - 某条隧道绑定失败不会拖垮全部。
//
// Windows 特有的一点：从服务里起子进程必须隐藏控制台窗口，见 sysproc_windows.go。
package sshtunnel

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"time"
)

// Uplink 是上行目标（公网服务器 A）。由门户下发，不写在本地配置里。
type Uplink struct {
	User string `json:"user"` // 建议专用账号 tunnel
	Host string `json:"host"`
	Port int    `json:"port"`
}

// Spec 描述一条隧道。
type Spec struct {
	Slug      string // 站点标识，仅用于日志
	LocalPort int    // A 上的监听端口（portal 分配，20000+）
	Target    string // 内网目标 host:port，从本机解析并连接

	Uplink         Uplink
	SSHPath        string // C:\Program Files\Git\usr\bin\ssh.exe
	KeyPath        string
	KnownHostsPath string // 由 portal 下发，避免首次连接 TOFU
}

// Args 拼出 ssh 参数。
//
// 几个不能省的：
//   - ExplicitHostKeyChecking: 首次连接就验证主机密钥（配合 portal 下发的 known_hosts）
//   - ExitOnForwardFailure:   绑定失败立刻退出，而不是假装建好了
//   - ServerAliveInterval:    心跳，断线能被 agent 感知
//   - 显式 127.0.0.1 绑定:    A 上只监听回环，由 cloudflared/portal 访问
func (s Spec) Args() []string {
	args := []string{
		"-N",
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ConnectTimeout=15",
		"-o", "LogLevel=ERROR",
	}
	if s.KnownHostsPath != "" {
		args = append(args, "-o", "UserKnownHostsFile="+s.KnownHostsPath)
	}
	if s.KeyPath != "" {
		args = append(args, "-i", s.KeyPath, "-o", "IdentitiesOnly=yes")
	}
	args = append(args,
		"-R", fmt.Sprintf("127.0.0.1:%d:%s", s.LocalPort, s.Target),
		"-p", strconv.Itoa(s.Uplink.Port),
		s.Uplink.User+"@"+s.Uplink.Host,
	)
	return args
}

// Running 是一条已启动的隧道。
type Running struct {
	Slug      string
	LocalPort int
	Cmd       *exec.Cmd
	StartedAt time.Time
}

// Start 启动隧道进程（不等待认证完成 —— 用 IsUp 判断）。
func Start(ctx context.Context, s Spec) (*Running, error) {
	cmd := exec.CommandContext(ctx, s.SSHPath, s.Args()...)
	cmd.SysProcAttr = sysProcAttr()
	// 不让子进程继承服务的控制台；输出丢弃，错误通过退出码 + IsUp 反馈。
	cmd.Stdout = nil
	cmd.Stderr = nil

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 ssh 失败: %w", err)
	}
	return &Running{Slug: s.Slug, LocalPort: s.LocalPort, Cmd: cmd, StartedAt: time.Now()}, nil
}

// Stop 先礼后兵：先 terminate，超时再 kill。
func (r *Running) Stop(timeout time.Duration) error {
	if r.Cmd == nil || r.Cmd.Process == nil {
		return nil
	}
	_ = r.Cmd.Process.Kill()
	done := make(chan error, 1)
	go func() { done <- r.Cmd.Wait() }()

	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("停止 ssh 超时（slug=%s）", r.Slug)
	}
}
