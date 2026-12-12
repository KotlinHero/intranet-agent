package sshtunnel

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KotlinHero/intranet-agent/internal/compressproxy"
)

// strictHostKeySetting 决定主机密钥校验策略。
// known_hosts 有内容才严格校验；文件不存在/为空时退回 accept-new（TOFU），
// 并让 ssh 自己写回这个文件。
func strictHostKeySetting(knownHostsPath string) string {
	if knownHostsPath != "" {
		if fi, err := os.Stat(knownHostsPath); err == nil && fi.Size() > 0 {
			return "StrictHostKeyChecking=yes"
		}
	}
	return "StrictHostKeyChecking=accept-new"
}

// Args 拼出 ssh 参数。
//
// 几个不能省的：
//   - ExitOnForwardFailure: 绑定失败立刻退出，而不是假装建好了
//   - ServerAliveInterval:  心跳，断线能被 agent 感知
//   - 显式 127.0.0.1 绑定:  A 上只监听回环，由 cloudflared/portal 访问
func (s Spec) Args() []string {
	args := []string{
		"-N",
		"-T",
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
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

// Running 是一条已启动的 ssh.exe 隧道。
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
	proxy   *compressproxy.Proxy // 站点侧压缩代理；nil 表示直连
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

// startExternal 启动 ssh.exe 子进程（不等待认证完成 —— 用 healthyAfter 判断）。
func startExternal(ctx context.Context, s Spec) (*Running, error) {
	if strings.TrimSpace(s.SSHPath) == "" {
		return nil, fmt.Errorf("external 模式需要 sshPath")
	}

	// 与 native 一致：把转发目标换成进程内的压缩代理，让 gzip 发生在隧道之前。
	// 失败不致命，退回直连。
	var cp *compressproxy.Proxy
	if s.Compress {
		p, perr := compressproxy.New(s.Target, compressproxy.Options{Logf: s.Logf})
		if perr != nil {
			if s.Logf != nil {
				s.Logf("站点压缩代理启动失败，回退直连: %v", perr)
			}
		} else {
			cp = p
			s.Target = p.Addr()
		}
	}

	cmd := exec.CommandContext(ctx, s.SSHPath, s.Args()...)
	cmd.SysProcAttr = sysProcAttr()

	buf := &tailBuffer{}
	cmd.Stdout = nil
	cmd.Stderr = buf // 保留末尾输出，退出时用于定位（认证失败 / 端口被占 / 网络不可达）

	if err := cmd.Start(); err != nil {
		if cp != nil {
			_ = cp.Close()
		}
		return nil, fmt.Errorf("启动 ssh 失败: %w", err)
	}
	assignToJob(cmd.Process.Pid)

	r := &Running{
		Slug: s.Slug, LocalPort: s.LocalPort, Cmd: cmd, StartedAt: time.Now(),
		done: make(chan struct{}), stderr: buf, proxy: cp,
	}
	go func() {
		r.waitErr = cmd.Wait()
		if r.proxy != nil {
			_ = r.proxy.Close()
		}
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
	if r.proxy != nil {
		_ = r.proxy.Close()
	}

	select {
	case <-r.done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("停止 ssh 超时（slug=%s）", r.Slug)
	}
}
