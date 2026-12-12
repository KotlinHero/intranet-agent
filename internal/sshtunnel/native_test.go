package sshtunnel

import (
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// testSSHServer 是一个最小的 sshd：只实现 tcpip-forward / cancel-tcpip-forward /
// keepalive，把 A 上进来的 TCP 连接通过 forwarded-tcpip 送回客户端。
type testSSHServer struct {
	addr     string
	hostKey  ssh.PublicKey
	ln       net.Listener
	sconn    *ssh.ServerConn
	mu       sync.Mutex
	forwards map[string]net.Listener
}

func startTestSSHServer(t *testing.T) *testSSHServer {
	t.Helper()

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return nil, nil
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &testSSHServer{
		addr:     ln.Addr().String(),
		hostKey:  hostSigner.PublicKey(),
		ln:       ln,
		forwards: map[string]net.Listener{},
	}

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		sconn, chans, reqs, err := ssh.NewServerConn(conn, cfg)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.sconn = sconn
		s.mu.Unlock()

		defer func() {
			s.mu.Lock()
			for _, fl := range s.forwards {
				_ = fl.Close()
			}
			s.forwards = map[string]net.Listener{}
			s.mu.Unlock()
		}()

		go func() {
			for ch := range chans {
				_ = ch.Reject(ssh.UnknownChannelType, "test server")
			}
		}()

		for req := range reqs {
			switch req.Type {
			case "tcpip-forward":
				var m struct {
					Addr string
					Port uint32
				}
				if err := ssh.Unmarshal(req.Payload, &m); err != nil {
					_ = req.Reply(false, nil)
					continue
				}
				fl, err := net.Listen("tcp", net.JoinHostPort(m.Addr, strconv.Itoa(int(m.Port))))
				if err != nil {
					_ = req.Reply(false, nil)
					continue
				}
				actual := fl.Addr().(*net.TCPAddr)
				key := net.JoinHostPort(m.Addr, strconv.Itoa(actual.Port))
				s.mu.Lock()
				s.forwards[key] = fl
				s.mu.Unlock()

				if m.Port == 0 {
					_ = req.Reply(true, ssh.Marshal(struct{ Port uint32 }{uint32(actual.Port)}))
				} else {
					_ = req.Reply(true, nil)
				}

				go s.serveForward(sconn, fl, m.Addr, actual.Port)

			case "cancel-tcpip-forward":
				var m struct {
					Addr string
					Port uint32
				}
				if err := ssh.Unmarshal(req.Payload, &m); err == nil {
					key := net.JoinHostPort(m.Addr, strconv.Itoa(int(m.Port)))
					s.mu.Lock()
					if fl, ok := s.forwards[key]; ok {
						_ = fl.Close()
						delete(s.forwards, key)
					}
					s.mu.Unlock()
				}
				_ = req.Reply(true, nil)

			case "keepalive@openssh.com":
				_ = req.Reply(true, nil)

			default:
				_ = req.Reply(false, nil)
			}
		}
	}()

	t.Cleanup(func() {
		s.mu.Lock()
		for _, fl := range s.forwards {
			_ = fl.Close()
		}
		s.forwards = map[string]net.Listener{}
		sconn := s.sconn
		s.mu.Unlock()
		if sconn != nil {
			_ = sconn.Close()
		}
		_ = ln.Close()
	})

	return s
}

func (s *testSSHServer) serveForward(sconn *ssh.ServerConn, fl net.Listener, addr string, port int) {
	for {
		c, err := fl.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			remote := c.RemoteAddr().(*net.TCPAddr)
			payload := struct {
				Addr       string
				Port       uint32
				OriginAddr string
				OriginPort uint32
			}{Addr: addr, Port: uint32(port), OriginAddr: remote.IP.String(), OriginPort: uint32(remote.Port)}

			ch, chReqs, err := sconn.OpenChannel("forwarded-tcpip", ssh.Marshal(&payload))
			if err != nil {
				return
			}
			go ssh.DiscardRequests(chReqs)
			go func() {
				_, _ = io.Copy(ch, c)
				_ = ch.Close()
			}()
			_, _ = io.Copy(c, ch)
			_ = c.Close()
		}()
	}
}

func writeTestKey(t *testing.T, dir string) (keyPath string, pub ssh.PublicKey) {
	t.Helper()
	pubKey, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "test")
	if err != nil {
		t.Fatal(err)
	}
	keyPath = filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	pub, err = ssh.NewPublicKey(pubKey)
	if err != nil {
		t.Fatal(err)
	}
	return keyPath, pub
}

func writeKnownHosts(t *testing.T, path, addr string, pub ssh.PublicKey) {
	t.Helper()
	line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, pub)
	if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func splitHostPort(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

func TestNativeTunnelForwardsHTTP(t *testing.T) {
	server := startTestSSHServer(t)
	host, port := splitHostPort(t, server.addr)

	dir := t.TempDir()
	keyPath, _ := writeTestKey(t, dir)
	knownHostsPath := filepath.Join(dir, "known_hosts")
	writeKnownHosts(t, knownHostsPath, server.addr, server.hostKey)

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello-through-tunnel")
	}))
	defer target.Close()

	localPort := freePort(t)
	spec := Spec{
		LocalPort:      localPort,
		Target:         target.Listener.Addr().String(),
		Uplink:         Uplink{User: "tunnel", Host: host, Port: port},
		Mode:           "native",
		KeyPath:        keyPath,
		KnownHostsPath: knownHostsPath,
	}

	tun, err := startNative(context.Background(), spec)
	if err != nil {
		t.Fatalf("startNative: %v", err)
	}
	defer func() { _ = tun.Stop(3 * time.Second) }()

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", localPort))
	if err != nil {
		t.Fatalf("through tunnel: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "hello-through-tunnel" {
		t.Fatalf("body = %q", body)
	}

	if err := tun.Stop(3 * time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// 停止后 A 上的端口应被释放
	deadline := time.Now().Add(3 * time.Second)
	for {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", localPort))
		if err == nil {
			_ = ln.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("端口 %d 未释放: %v", localPort, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNativeTunnelRejectsChangedHostKey(t *testing.T) {
	server := startTestSSHServer(t)
	host, port := splitHostPort(t, server.addr)

	dir := t.TempDir()
	keyPath, _ := writeTestKey(t, dir)
	knownHostsPath := filepath.Join(dir, "known_hosts")

	// 故意写一个不同的 host key
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherSigner, err := ssh.NewSignerFromKey(otherPriv)
	if err != nil {
		t.Fatal(err)
	}
	writeKnownHosts(t, knownHostsPath, server.addr, otherSigner.PublicKey())

	_, err = startNative(context.Background(), Spec{
		LocalPort:      freePort(t),
		Target:         "127.0.0.1:1",
		Uplink:         Uplink{User: "tunnel", Host: host, Port: port},
		Mode:           "native",
		KeyPath:        keyPath,
		KnownHostsPath: knownHostsPath,
	})
	if err == nil || !strings.Contains(err.Error(), "主机密钥") {
		t.Fatalf("expected host key mismatch, got %v", err)
	}
}

func TestWriteKnownHosts(t *testing.T) {
	server := startTestSSHServer(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "known_hosts")

	host, port := splitHostPort(t, server.addr)
	if err := WriteKnownHosts(path, host, port, []string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(server.hostKey)))}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := knownhosts.Normalize(server.addr)
	if !strings.Contains(string(b), want) {
		t.Fatalf("known_hosts = %q, want host %s", b, want)
	}
}
func TestNativeTunnelTOFU(t *testing.T) {
	server := startTestSSHServer(t)
	host, port := splitHostPort(t, server.addr)

	dir := t.TempDir()
	keyPath, _ := writeTestKey(t, dir)
	knownHostsPath := filepath.Join(dir, "known_hosts") // 不存在

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "tofu-ok")
	}))
	defer target.Close()

	localPort := freePort(t)
	tun, err := startNative(context.Background(), Spec{
		LocalPort:      localPort,
		Target:         target.Listener.Addr().String(),
		Uplink:         Uplink{User: "tunnel", Host: host, Port: port},
		Mode:           "native",
		KeyPath:        keyPath,
		KnownHostsPath: knownHostsPath,
	})
	if err != nil {
		t.Fatalf("startNative: %v", err)
	}
	defer func() { _ = tun.Stop(3 * time.Second) }()

	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(fmt.Sprintf("http://127.0.0.1:%d/", localPort))
	if err != nil {
		t.Fatalf("through tunnel: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "tofu-ok" {
		t.Fatalf("body = %q", body)
	}

	b, err := os.ReadFile(knownHostsPath)
	if err != nil {
		t.Fatalf("known_hosts 未写入: %v", err)
	}
	if !strings.Contains(string(b), knownhosts.Normalize(server.addr)) {
		t.Fatalf("known_hosts = %q", b)
	}
}

func TestProbeNative(t *testing.T) {
	server := startTestSSHServer(t)
	host, port := splitHostPort(t, server.addr)

	dir := t.TempDir()
	keyPath, _ := writeTestKey(t, dir)
	knownHostsPath := filepath.Join(dir, "known_hosts")
	writeKnownHosts(t, knownHostsPath, server.addr, server.hostKey)

	err := Probe(context.Background(), Spec{
		Uplink:         Uplink{User: "tunnel", Host: host, Port: port},
		Mode:           "native",
		KeyPath:        keyPath,
		KnownHostsPath: knownHostsPath,
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
}

// TestNativeTunnelCompressesText 验证压缩接在隧道之前：
// ssh -R 的转发目标应该是进程内的 compressproxy，而不是内网 target。
func TestNativeTunnelCompressesText(t *testing.T) {
	server := startTestSSHServer(t)
	host, port := splitHostPort(t, server.addr)

	dir := t.TempDir()
	keyPath, _ := writeTestKey(t, dir)
	knownHostsPath := filepath.Join(dir, "known_hosts")
	writeKnownHosts(t, knownHostsPath, server.addr, server.hostKey)

	payload := strings.Repeat("function ext(){return 1}\n", 240) // ~5KB 文本
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "demo.example.com" {
			t.Errorf("上游收到的 Host = %q", r.Host)
		}
		// 模拟老 Tomcat：.js 按 application/octet-stream 发，且不压缩。
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = io.WriteString(w, payload)
	}))
	defer target.Close()

	localPort := freePort(t)
	tun, err := startNative(context.Background(), Spec{
		LocalPort:      localPort,
		Target:         target.Listener.Addr().String(),
		Uplink:         Uplink{User: "tunnel", Host: host, Port: port},
		Mode:           "native",
		KeyPath:        keyPath,
		KnownHostsPath: knownHostsPath,
		Compress:       true,
	})
	if err != nil {
		t.Fatalf("startNative: %v", err)
	}
	defer func() { _ = tun.Stop(3 * time.Second) }()

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/app/ext-all.js", localPort), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "demo.example.com"
	req.Header.Set("Accept-Encoding", "gzip")

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableCompression: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("经隧道请求: %v", err)
	}
	defer resp.Body.Close()

	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q，期望 gzip（压缩没接上？）", got)
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("响应不是合法 gzip: %v", err)
	}
	defer zr.Close()
	body, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("解压失败: %v", err)
	}
	if string(body) != payload {
		t.Fatalf("内容不一致（%d vs %d 字节）", len(body), len(payload))
	}
}

// TestNativeTunnelCompressOffKeepsRaw 保证关掉开关时仍是原始字节。
func TestNativeTunnelCompressOffKeepsRaw(t *testing.T) {
	server := startTestSSHServer(t)
	host, port := splitHostPort(t, server.addr)

	dir := t.TempDir()
	keyPath, _ := writeTestKey(t, dir)
	knownHostsPath := filepath.Join(dir, "known_hosts")
	writeKnownHosts(t, knownHostsPath, server.addr, server.hostKey)

	payload := strings.Repeat("body{margin:0}\n", 300)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = io.WriteString(w, payload)
	}))
	defer target.Close()

	localPort := freePort(t)
	tun, err := startNative(context.Background(), Spec{
		LocalPort:      localPort,
		Target:         target.Listener.Addr().String(),
		Uplink:         Uplink{User: "tunnel", Host: host, Port: port},
		Mode:           "native",
		KeyPath:        keyPath,
		KnownHostsPath: knownHostsPath,
		Compress:       false,
	})
	if err != nil {
		t.Fatalf("startNative: %v", err)
	}
	defer func() { _ = tun.Stop(3 * time.Second) }()

	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/app/main.css", localPort), nil)
	req.Header.Set("Accept-Encoding", "gzip")
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableCompression: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("Compress=false 时不该压缩，得到 %q", resp.Header.Get("Content-Encoding"))
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != payload {
		t.Fatalf("内容不一致（%d vs %d 字节）", len(body), len(payload))
	}
}
