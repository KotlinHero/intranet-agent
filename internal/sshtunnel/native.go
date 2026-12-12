package sshtunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/KotlinHero/intranet-agent/internal/compressproxy"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// nativeTunnel 是一条进程内 SSH 远程转发。
//
// 与 ssh.exe 的对应关系：
//   - client.Listen("tcp", "127.0.0.1:<port>")  ==  ssh -R 127.0.0.1:<port>:<target>
//   - Accept 到的连接是 A 上进来的；再从本机 net.Dial 到 target，双向拷贝
//   - 连接断开/心跳失败 -> Wait 返回 -> reconcile 退避重连
type nativeTunnel struct {
	client *ssh.Client
	ln     net.Listener
	proxy  *compressproxy.Proxy // 站点侧压缩代理；nil 表示直连

	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	wg     sync.WaitGroup

	proxyOnce sync.Once
	err       error // 由 client.Wait 的 goroutine 写，done 关闭后读
}

func startNative(ctx context.Context, s Spec) (*nativeTunnel, error) {
	client, err := dialNative(ctx, s)
	if err != nil {
		return nil, err
	}

	// 站点侧压缩：先起一个只监听回环的 HTTP 反代，把 ssh -R 的转发目标指向它。
	// 失败不致命 —— 退回直连，站点照常可用，只是不省字节（Logf 里能看到原因）。
	dialTarget := s.Target
	var cp *compressproxy.Proxy
	if s.Compress {
		p, perr := compressproxy.New(s.Target, compressproxy.Options{Logf: s.Logf})
		if perr != nil {
			if s.Logf != nil {
				s.Logf("站点压缩代理启动失败，回退直连: %v", perr)
			}
		} else {
			cp = p
			dialTarget = p.Addr()
		}
	}

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(s.LocalPort))
	ln, err := client.Listen("tcp", addr)
	if err != nil {
		if cp != nil {
			_ = cp.Close()
		}
		_ = client.Close()
		return nil, fmt.Errorf("A 上绑定 %s 失败: %w", addr, err)
	}

	tctx, cancel := context.WithCancel(ctx)
	t := &nativeTunnel{
		client: client,
		ln:     ln,
		proxy:  cp,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		defer t.closeProxy()
		t.accept(tctx, dialTarget)
	}()
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		t.keepalive()
	}()
	go func() {
		t.err = client.Wait()
		t.closeProxy()
		close(t.done)
	}()

	return t, nil
}

// dialNative 建立并认证 SSH 连接；Probe 也复用它。
func dialNative(ctx context.Context, s Spec) (*ssh.Client, error) {
	if s.Uplink.Host == "" {
		return nil, fmt.Errorf("uplink.host 为空")
	}
	if s.KeyPath == "" {
		return nil, fmt.Errorf("sshKeyPath 为空")
	}
	if s.KnownHostsPath == "" {
		return nil, fmt.Errorf("knownHostsPath 为空（native 模式需要）")
	}

	key, err := os.ReadFile(s.KeyPath)
	if err != nil {
		return nil, fmt.Errorf("读取私钥失败: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			return nil, fmt.Errorf("私钥有口令，agent 不支持交互式口令")
		}
		return nil, fmt.Errorf("解析私钥失败: %w", err)
	}

	addr := net.JoinHostPort(s.Uplink.Host, strconv.Itoa(s.Uplink.Port))
	cfg := &ssh.ClientConfig{
		User:            s.Uplink.User,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: knownHostsCallback(s.KnownHostsPath),
		Timeout:         15 * time.Second,
	}

	d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("连接 %s 失败: %w", addr, err)
	}

	// NewClientConn 不认 ClientConfig.Timeout：握手/认证自己设截止时间。
	_ = raw.SetDeadline(time.Now().Add(15 * time.Second))
	conn, chans, reqs, err := ssh.NewClientConn(raw, addr, cfg)
	if err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("SSH 握手/认证失败: %w", err)
	}
	_ = raw.SetDeadline(time.Time{})

	return ssh.NewClient(conn, chans, reqs), nil
}

// knownHostsCallback 严格校验证书；文件里没有该主机时按 TOFU 追加（与
// ssh 的 accept-new 等价）。门户下发了 hostKeys 时文件一定存在，走严格校验。
func knownHostsCallback(path string) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		knownHostsMu.Lock()
		defer knownHostsMu.Unlock()

		cb, err := knownhosts.New(path)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("读取 known_hosts %s 失败: %w", path, err)
		}
		if err == nil {
			checkErr := cb(hostname, remote, key)
			if checkErr == nil {
				return nil
			}
			var ke *knownhosts.KeyError
			if errors.As(checkErr, &ke) && len(ke.Want) > 0 {
				return fmt.Errorf("A 的主机密钥与 known_hosts 不一致（换机或中间人？）: %w", checkErr)
			}
			// 未知主机（Want 为空）：落到下面的 TOFU 追加
			if !errors.As(checkErr, &ke) {
				return checkErr
			}
		}

		line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key)
		return appendKnownHost(path, line)
	}
}

func appendKnownHost(path, line string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	// 读旧内容 + 追加 + 原子替换：避免写到一半崩溃留下半行，导致下次
	// knownhosts 解析失败。
	old, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".known_hosts-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)

	if _, err := tmp.Write(old); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(line + "\n"); err != nil {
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

func (t *nativeTunnel) accept(ctx context.Context, target string) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	for {
		conn, err := t.ln.Accept()
		if err != nil {
			return
		}

		t.wg.Add(1)
		go func() {
			defer t.wg.Done()
			defer conn.Close()

			dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			dst, err := d.DialContext(dctx, "tcp", target)
			cancel()
			if err != nil {
				return
			}
			defer dst.Close()
			proxyConns(ctx, conn, dst)
		}()
	}
}

// proxyConns 双向拷贝，并保留半关闭（CloseWrite）；ctx 取消时强制关闭两端，
// 避免 Stop 等 io.Copy 卡住。
func proxyConns(ctx context.Context, a, b net.Conn) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = a.Close()
			_ = b.Close()
		case <-done:
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		closeWrite(a)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		closeWrite(b)
	}()
	wg.Wait()
	close(done)
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// closeProxy 关掉压缩代理（可重复调用）。
func (t *nativeTunnel) closeProxy() {
	if t.proxy == nil {
		return
	}
	t.proxyOnce.Do(func() { _ = t.proxy.Close() })
}

func (t *nativeTunnel) keepalive() {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()

	fails := 0
	for {
		select {
		case <-t.done:
			return
		case <-tick.C:
			ch := make(chan error, 1)
			go func() {
				_, _, err := t.client.SendRequest("keepalive@openssh.com", true, nil)
				ch <- err
			}()

			select {
			case <-t.done:
				return
			case err := <-ch:
				if err != nil {
					fails++
					if fails >= 3 {
						_ = t.client.Close()
						return
					}
					continue
				}
				fails = 0
			case <-time.After(10 * time.Second):
				_ = t.client.Close()
				return
			}
		}
	}
}

func (t *nativeTunnel) Wait() error {
	<-t.done
	if t.err == nil {
		return fmt.Errorf("SSH 连接已关闭")
	}
	return t.err
}

func (t *nativeTunnel) Stop(timeout time.Duration) error {
	t.once.Do(func() {
		t.cancel()
		_ = t.client.Close()
		_ = t.ln.Close()
		t.closeProxy()
	})

	wait := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(wait)
	}()
	select {
	case <-wait:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("停止 SSH 隧道超时")
	}
}
