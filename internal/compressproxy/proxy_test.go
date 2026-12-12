package compressproxy

import (
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newTestProxy 起一个假上游 + 压缩代理，返回代理的基地址。
func newTestProxy(t *testing.T, upstream http.HandlerFunc) string {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)

	p, err := New(up.Listener.Addr().String(), Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return "http://" + p.Addr()
}

// newClient 关掉自动解压/自动加 Accept-Encoding，方便断言线上字节。
func newClient() *http.Client {
	return &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableCompression: true},
	}
}

func get(t *testing.T, url string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := newClient().Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func gunzip(t *testing.T, r io.Reader) string {
	t.Helper()
	zr, err := gzip.NewReader(r)
	if err != nil {
		t.Fatalf("不是合法 gzip: %v", err)
	}
	defer zr.Close()
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("解压失败: %v", err)
	}
	return string(b)
}

var cssBody = strings.Repeat(".toolbar .btn { color: #123456; margin: 0 4px; }\n", 160)

func TestCompressesTextWhenClientAcceptsGzip(t *testing.T) {
	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Header().Set("Content-Length", strconv.Itoa(len(cssBody)))
		_, _ = io.WriteString(w, cssBody)
	})

	resp := get(t, url+"/app/main.css", map[string]string{"Accept-Encoding": "gzip, deflate"})
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q，期望 gzip", got)
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Vary")), "accept-encoding") {
		t.Fatalf("Vary 缺少 Accept-Encoding: %v", resp.Header)
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Fatalf("压缩后不应保留 Content-Length，得到 %q", resp.Header.Get("Content-Length"))
	}
	if body := gunzip(t, resp.Body); body != cssBody {
		t.Fatalf("解压后内容不一致（%d vs %d 字节）", len(body), len(cssBody))
	}
}

func TestNoCompressionWithoutAcceptEncoding(t *testing.T) {
	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		_, _ = io.WriteString(w, cssBody)
	})
	resp := get(t, url+"/app/main.css", nil)
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("客户端没发 Accept-Encoding 不该压")
	}
}

func TestNoCompressionWhenGzipRefused(t *testing.T) {
	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		_, _ = io.WriteString(w, cssBody)
	})
	resp := get(t, url+"/app/main.css", map[string]string{"Accept-Encoding": "gzip;q=0"})
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("q=0 表示明确拒绝，不该压")
	}
}

func TestAlreadyCompressedPassedThrough(t *testing.T) {
	var buf strings.Builder
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(cssBody))
	_ = zw.Close()
	encoded := buf.String()

	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(encoded)))
		_, _ = io.WriteString(w, encoded)
	})

	resp := get(t, url+"/app/main.css", map[string]string{"Accept-Encoding": "gzip"})
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q", got)
	}
	b, _ := io.ReadAll(resp.Body)
	if string(b) != encoded {
		t.Fatalf("已压缩的响应被改动过（%d vs %d 字节）", len(b), len(encoded))
	}
}

func TestRangeRequestNotCompressed(t *testing.T) {
	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Accept-Ranges", "bytes")
		_, _ = io.WriteString(w, cssBody)
	})
	resp := get(t, url+"/app/ext-all.js", map[string]string{
		"Accept-Encoding": "gzip",
		"Range":           "bytes=0-99",
	})
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("Range 请求不能压缩（会破坏断点续传）")
	}
}

func TestHeadNotCompressed(t *testing.T) {
	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Header().Set("Content-Length", strconv.Itoa(len(cssBody)))
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, cssBody)
		}
	})
	req, _ := http.NewRequest(http.MethodHead, url+"/app/main.css", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := newClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("HEAD 不该压缩")
	}
	if resp.Header.Get("Content-Length") != strconv.Itoa(len(cssBody)) {
		t.Fatalf("HEAD 的 Content-Length 被改坏了: %v", resp.Header)
	}
}

func TestSSENotCompressed(t *testing.T) {
	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 1\n\n")
	})
	resp := get(t, url+"/events", map[string]string{"Accept-Encoding": "gzip"})
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("SSE 不该压缩")
	}
}

func TestSmallResponseNotCompressed(t *testing.T) {
	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok")
	})
	resp := get(t, url+"/ping", map[string]string{"Accept-Encoding": "gzip"})
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("小响应不该压")
	}
}

func TestNoTransformHonored(t *testing.T) {
	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Header().Set("Cache-Control", "no-transform")
		_, _ = io.WriteString(w, cssBody)
	})
	resp := get(t, url+"/app/main.css", map[string]string{"Accept-Encoding": "gzip"})
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("no-transform 的响应不该压")
	}
}

func TestPreservesHost(t *testing.T) {
	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "host="+r.Host)
	})
	req, _ := http.NewRequest(http.MethodGet, url+"/lsehr/index.html", nil)
	req.Host = "demo.example.com"
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := newClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "host=demo.example.com" {
		t.Fatalf("Host 没透传: %q", body)
	}
}

func TestNotModifiedPassedThrough(t *testing.T) {
	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", "\"abc\"")
		w.WriteHeader(http.StatusNotModified)
	})
	resp := get(t, url+"/app/main.css", map[string]string{"Accept-Encoding": "gzip"})
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("304 不该带 Content-Encoding")
	}
}

func TestUpstreamDownReturns502(t *testing.T) {
	// 先占一个端口再关掉，得到一个必定连不上的地址。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := ln.Addr().String()
	_ = ln.Close()

	p, err := New(target, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	resp, err := newClient().Get("http://" + p.Addr() + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d，期望 502", resp.StatusCode)
	}
}

func TestCompressedResponseStreams(t *testing.T) {
	firstFlushed := make(chan struct{})
	release := make(chan struct{})

	url := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "first-chunk\n")
		w.(http.Flusher).Flush()
		close(firstFlushed)
		<-release
		_, _ = io.WriteString(w, "second-chunk\n")
	})

	resp := get(t, url+"/stream", map[string]string{"Accept-Encoding": "gzip"})
	if resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q", resp.Header.Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	got := make(chan string, 1)
	go func() {
		buf := make([]byte, len("first-chunk\n"))
		if _, err := io.ReadFull(zr, buf); err != nil {
			got <- "ERR: " + err.Error()
			return
		}
		got <- string(buf)
	}()

	select {
	case s := <-got:
		if s != "first-chunk\n" {
			t.Fatalf("第一块 = %q", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("第一块没有及时刷出（响应被缓冲了）")
	}

	<-firstFlushed
	close(release)
	rest, _ := io.ReadAll(zr)
	if string(rest) != "second-chunk\n" {
		t.Fatalf("剩余内容 = %q", rest)
	}
}
