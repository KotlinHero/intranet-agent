// Package compressproxy 在站点机（B）上做一层"先压缩、再进隧道"的 HTTP 反代。
//
// 为什么需要它：门户的 gzip 在隧道另一端，只压 A→浏览器；真正贵的是 B→A
// （实测 12–76 KB/s）。老 Tomcat 把 .js 按 application/octet-stream 发出来，
// 自己的压缩白名单不认它，于是 717 KB 的 ext-all.js 原样过隧道要十几秒。
// 在这里压，压缩发生在数据进入 SSH channel 之前；门户 / Caddy / 浏览器看到的
// 都是标准的 Content-Encoding: gzip，不需要任何协议改动。
//
// 边界：只做 HTTP（门户反代到站点的永远是 HTTP/1.1）；只监听 127.0.0.1；
// 不缓存、不改写 URL 与 Host；101 / SSE / Range / 已压缩的响应一律原样流式透传。
package compressproxy

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

const (
	// defaultMinSize 以下不压：省不了几个字节，反而多一层开销。
	defaultMinSize = 1024

	upstreamDialTimeout = 5 * time.Second
	upstreamIdleTimeout = 120 * time.Second
	serverReadTimeout   = 30 * time.Second
	serverIdleTimeout   = 120 * time.Second
)

// Options 是压缩代理的可调项。
type Options struct {
	// Logf 记录压缩决策与上游错误；nil 表示静默。只在 debug 级别调用。
	Logf func(format string, args ...interface{})
	// MinSize 是最小压缩体积（字节）；<=0 时用 1024。
	MinSize int64
}

// Proxy 是站点机上的一个 HTTP 反代实例，对应一条隧道。
type Proxy struct {
	ln      net.Listener
	srv     *http.Server
	tr      *http.Transport
	target  string
	logf    func(string, ...interface{})
	minSize int64
}

// New 启动代理并返回；调用方应把 Addr() 作为 ssh -R 的转发目标。
func New(target string, opts Options) (*Proxy, error) {
	if strings.TrimSpace(target) == "" {
		return nil, fmt.Errorf("target 为空")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("监听回环端口失败: %w", err)
	}

	p := &Proxy{
		ln:      ln,
		target:  target,
		logf:    opts.Logf,
		minSize: opts.MinSize,
	}
	if p.minSize <= 0 {
		p.minSize = defaultMinSize
	}
	p.tr = newUpstreamTransport()

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: target})
			// SetURL 会把 Host 改成上游地址；老系统（Tomcat/Apache-Coyote）靠
			// 请求里的 Host 生成绝对跳转，必须原样还原成客户端发来的那个。
			pr.Out.Host = pr.In.Host
		},
		Transport:     p.tr,
		FlushInterval: -1, // 流式透传：SSE / 大文件导出不能被攒住
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if p.logf != nil {
				p.logf("compressproxy: 上游不可达 %s: %v", r.URL.RequestURI(), err)
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "内网目标不可达")
		},
	}

	p.srv = &http.Server{
		Handler:           withGzip(rp, gzipConfig{minSize: p.minSize, logf: p.logf}),
		ReadHeaderTimeout: serverReadTimeout,
		IdleTimeout:       serverIdleTimeout,
		ErrorLog:          newErrorLogger(opts.Logf),
	}

	go func() { _ = p.srv.Serve(ln) }()
	return p, nil
}

// Addr 是代理监听地址（127.0.0.1:port）。
func (p *Proxy) Addr() string {
	if p == nil || p.ln == nil {
		return ""
	}
	return p.ln.Addr().String()
}

// Close 关闭监听与全部活动连接；可重复调用。
func (p *Proxy) Close() error {
	if p == nil {
		return nil
	}
	_ = p.srv.Close()
	p.tr.CloseIdleConnections()
	return nil
}

// newUpstreamTransport 复用到内网目标的连接。
//
// 站点机到目标在同一局域网，建连不贵，但老 Tomcat 的 accept/JSP 初始化不便宜；
// 复用热连接能让"点开页面"少几次握手。DisableCompression 必须为 true：我们不
// 让 Transport 自己加 Accept-Encoding，否则会看不到上游真实响应、也没法缓存。
func newUpstreamTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: upstreamDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       upstreamIdleTimeout,
		DisableCompression:    true,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// newErrorLogger 把 net/http 的内部错误接到 Logf（默认丢弃：服务模式下 stderr 没人看）。
func newErrorLogger(logf func(string, ...interface{})) *log.Logger {
	if logf == nil {
		return log.New(io.Discard, "", 0)
	}
	return log.New(logWriter{f: logf}, "", 0)
}

type logWriter struct{ f func(string, ...interface{}) }

func (w logWriter) Write(p []byte) (int, error) {
	w.f("compressproxy: %s", strings.TrimSpace(string(p)))
	return len(p), nil
}
