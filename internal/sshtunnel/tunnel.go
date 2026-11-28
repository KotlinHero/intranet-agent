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
	"strings"
	"sync"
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

// strictHostKeySetting 决定主机密钥校验策略。
func strictHostKeySetting(knownHostsPath string) string {
	if knownHostsPath != "" {
		return "StrictHostKeyChecking=yes"
	}
	return "StrictHostKeyChecking=accept-new"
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
		// 有 known_hosts（由 portal 下发）就严格校验；没有则首次接受并记录（TOFU）。
		// 后者是 M2 的权宜：M3 由 portal 下发 A 的主机密钥后改成严格模式。
		"-o", strictHostKeySetting(s.KnownHostsPath),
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
//
// 进程的 Wait 只允许调一次，所以这里在 Start 时就启动一个 goroutine 等待，
// 其他调用方一律等 done 通道 —— 避免 reconcile 与 Stop 同时 Wait 报错。
type Running struct {
	Slug      string
	LocalPort int
	Cmd       *exec.Cmd
	StartedAt time.Time

	done    chan struct{}
	waitErr error
	stderr  *tailBuffer
}

// tailBuffer 只保留最近 2KB 输出，用来把 ssh 的错误原因带回给上层。
type tailBuffer struct {
	mu   sync.Mutex
	data []byte
}

const tailLimit = 2048

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.data = append(t.data, p...)
	if len(t.data) > tailLimit {
		t.data = t.data[len(t.data)-tailLimit:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.data))
}

// Start 启动隧道进程（不等待认证完成 —— 用 IsUp 判断）。
func Start(ctx context.Context, s Spec) (*Running, error) {
	cmd := exec.CommandContext(ctx, s.SSHPath, s.Args()...)
	cmd.SysProcAttr = sysProcAttr()

	buf := &tailBuffer{}
	cmd.Stdout = nil
	cmd.Stderr = buf // 保留末尾输出，退出时用于定位（认证失败 / 端口被占 / 网络不可达）

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 ssh 失败: %w", err)
	}
	assignToJob(cmd.Process.Pid)

	r := &Running{
		Slug: s.Slug, LocalPort: s.LocalPort, Cmd: cmd, StartedAt: time.Now(),
		done: make(chan struct{}), stderr: buf,
	}
	go func() {
		r.waitErr = cmd.Wait()
		close(r.done)
	}()
	return r, nil
}

// Wait 阻塞到进程退出，错误里带上 ssh 的最后几行输出。
func (r *Running) Wait() error {
	if r == nil || r.done == nil {
		return nil
	}
	<-r.done

	tail := ""
	if r.stderr != nil {
		tail = r.stderr.String()
	}
	if r.waitErr == nil {
		if tail != "" {
			return fmt.Errorf("ssh 已退出: %s", tail)
		}
		return fmt.Errorf("ssh 已退出")
	}
	if tail != "" {
		return fmt.Errorf("%v: %s", r.waitErr, tail)
	}
	return r.waitErr
}

// Stop 结束进程并等它真的退出。
func (r *Running) Stop(timeout time.Duration) error {
	if r == nil || r.Cmd == nil || r.Cmd.Process == nil {
		return nil
	}
	_ = r.Cmd.Process.Kill()

	select {
	case <-r.done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("停止 ssh 超时（slug=%s）", r.Slug)
	}
}
