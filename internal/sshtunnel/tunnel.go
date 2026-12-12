// Package sshtunnel 管理一条从站点机到 A 的远程端口转发（ssh -R）。
//
// 有两种实现：
//   - native（默认）：进程内 golang.org/x/crypto/ssh 的 tcpip-forward，单 exe 零外部依赖；
//   - external：起 Git Bash 的 ssh.exe（旧实现，保留一版回退）。
//
// 一条隧道一个独立连接/进程：增删站点只影响自己，某条绑定失败不会拖垮全部。
package sshtunnel

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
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
	Mode           string // ""/"native" | "external"
	SSHPath        string // external：C:/Program Files/Git/usr/bin/ssh.exe
	KeyPath        string
	KnownHostsPath string // native/external 共用；由 portal 下发后写入，避免 TOFU

	// Compress 打开站点侧 HTTP 压缩：把转发目标改成进程内的 compressproxy，
	// 让 gzip 发生在数据进入 SSH 之前（B 的上行才是真正的瓶颈）。启动失败自动回退直连。
	Compress bool
	// Logf 可选：压缩决策 / 上游错误 / 回退原因（调用方按 debug 级别接日志）。
	Logf func(format string, args ...interface{})
}

// Proc 是一条已启动的隧道。reconcile 只依赖这两个方法。
type Proc interface {
	Wait() error
	Stop(timeout time.Duration) error
}

// Start 按 Mode 选择实现。
func Start(ctx context.Context, s Spec) (Proc, error) {
	switch normalizeMode(s.Mode) {
	case "external":
		return startExternal(ctx, s)
	case "native":
		return startNative(ctx, s)
	default:
		return nil, fmt.Errorf("未知 sshMode: %q（只能是 native 或 external）", s.Mode)
	}
}

func normalizeMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "native":
		return "native"
	case "external":
		return "external"
	default:
		return strings.ToLower(strings.TrimSpace(mode))
	}
}

// Probe 做一次真正的 SSH 探测：连接、认证，并在 A 上申请一个随机端口再释放。
// 用来验证“密钥/主机密钥/sshd 转发权限”都通，而不是只看 ssh.exe 是否存在。
func Probe(ctx context.Context, s Spec) error {
	if normalizeMode(s.Mode) == "external" {
		if strings.TrimSpace(s.SSHPath) == "" {
			return fmt.Errorf("sshPath 为空")
		}
		if _, err := os.Stat(s.SSHPath); err != nil {
			return fmt.Errorf("ssh.exe 不存在: %s", s.SSHPath)
		}
		return nil
	}

	client, err := dialNative(ctx, s)
	if err != nil {
		return err
	}
	defer client.Close()

	ln, err := client.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("SSH 认证通过，但 A 拒绝端口转发: %w", err)
	}
	return ln.Close()
}

// knownHostsMu 串行化 known_hosts 的读/写，避免多条隧道同时 TOFU 时写坏文件。
var knownHostsMu sync.Mutex

// WriteKnownHosts 用门户下发的 A 主机公钥重写 known_hosts。
// 空 keys 表示门户没配置，保持现状（native 会走 TOFU）。
func WriteKnownHosts(path, host string, port int, keys []string) error {
	clean := make([]string, 0, len(keys))
	for _, k := range keys {
		if strings.TrimSpace(k) != "" {
			clean = append(clean, strings.TrimSpace(k))
		}
	}
	if len(clean) == 0 {
		return nil
	}
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("knownHostsPath 为空")
	}
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("uplink.host 为空")
	}

	addr := knownhosts.Normalize(net.JoinHostPort(host, strconv.Itoa(port)))
	lines := make([]string, 0, len(clean))
	for _, raw := range clean {
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(raw))
		if err != nil {
			return fmt.Errorf("hostKey 不是合法的 OpenSSH 公钥: %w", err)
		}
		lines = append(lines, knownhosts.Line([]string{addr}, pub))
	}

	knownHostsMu.Lock()
	defer knownHostsMu.Unlock()

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".known_hosts-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)

	if _, err := tmp.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		return err
	}
	return os.Rename(name, path)
}
