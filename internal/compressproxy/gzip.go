package compressproxy

import (
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
)

// compressibleExt 按扩展名判定"值得压缩"。
// 必须看扩展名：老 Tomcat 把 .js/.jsc 按 application/octet-stream 发出来，
// 只看 MIME 会漏掉最贵的那些文件。
var compressibleExt = map[string]bool{
	".js": true, ".mjs": true, ".jsc": true, ".css": true, ".json": true,
	".map": true, ".svg": true, ".xml": true, ".txt": true, ".html": true,
	".htm": true, ".csv": true, ".wasm": true,
}

// incompressibleExt 是已经压过的格式，明确不压（避免白烧 CPU）。
var incompressibleExt = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".ico": true, ".bmp": true, ".woff": true, ".woff2": true, ".ttf": true,
	".otf": true, ".eot": true, ".zip": true, ".gz": true, ".rar": true,
	".7z": true, ".mp4": true, ".webm": true, ".mp3": true, ".pdf": true,
}

// responseCompressible 判断一个响应值不值得压。扩展名优先，MIME 兜底。
func responseCompressible(reqPath, contentType string) bool {
	ext := strings.ToLower(path.Ext(reqPath))
	if compressibleExt[ext] {
		return true
	}
	if incompressibleExt[ext] {
		return false
	}
	if i := strings.IndexByte(contentType, ';'); i >= 0 {
		contentType = contentType[:i]
	}
	ct := strings.ToLower(strings.TrimSpace(contentType))
	switch {
	case strings.HasPrefix(ct, "text/event-stream"):
		return false // SSE 要逐条刷新，压了反而增加延迟
	case strings.HasPrefix(ct, "text/"):
		return true
	case ct == "application/json", ct == "application/javascript",
		ct == "application/xml", ct == "application/xhtml+xml",
		ct == "application/x-javascript", ct == "image/svg+xml":
		return true
	}
	return false
}

// acceptsGzip 解析 Accept-Encoding，认得 q=0（明确拒绝）。
func acceptsGzip(r *http.Request) bool {
	for _, v := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(v, ",") {
			fields := strings.Split(part, ";")
			if !strings.EqualFold(strings.TrimSpace(fields[0]), "gzip") {
				continue
			}
			q := 1.0
			for _, param := range fields[1:] {
				param = strings.TrimSpace(param)
				if strings.HasPrefix(param, "q=") {
					if f, err := strconv.ParseFloat(strings.TrimPrefix(param, "q="), 64); err == nil {
						q = f
					}
				}
			}
			if q > 0 {
				return true
			}
		}
	}
	return false
}

// addVary 保证 Vary 里只有一份 Accept-Encoding。
func addVary(h http.Header, value string) {
	for _, existing := range h.Values("Vary") {
		for _, item := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(item), value) {
				return
			}
		}
	}
	h.Add("Vary", value)
}

type gzipConfig struct {
	minSize int64
	logf    func(string, ...interface{})
}

// withGzip 在写响应头时决定是否 gzip；包在 ReverseProxy 的 ResponseWriter 外面。
func withGzip(next http.Handler, cfg gzipConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		cw := &compressWriter{ResponseWriter: w, req: r, minSize: cfg.minSize, logf: cfg.logf}
		defer cw.Close() // ReverseProxy 不会替我们写 gzip 结束标记
		next.ServeHTTP(cw, r)
	})
}

// compressWriter 决定并执行压缩。
type compressWriter struct {
	http.ResponseWriter
	req         *http.Request
	minSize     int64
	logf        func(string, ...interface{})
	gz          *gzip.Writer
	out         *countWriter
	raw         int64
	wroteHeader bool
	compressing bool
}

// Unwrap 让 http.ResponseController 找到底层的 Flush/Hijack。
func (w *compressWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Hijack 透传：101 升级（WebSocket）不能被压缩层挡住。
func (w *compressWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("底层 ResponseWriter 不支持 Hijack")
	}
	return hj.Hijack()
}

func (w *compressWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	if w.shouldCompress(code) {
		h := w.Header()
		h.Del("Content-Length") // 压完长度变了，交给 chunked
		h.Set("Content-Encoding", "gzip")
		addVary(h, "Accept-Encoding")
		w.compressing = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *compressWriter) shouldCompress(code int) bool {
	if code != http.StatusOK {
		return false
	}
	if w.req.Method == http.MethodHead {
		return false
	}
	if w.req.Header.Get("Range") != "" || w.req.Header.Get("Upgrade") != "" {
		return false
	}
	h := w.Header()
	if h.Get("Content-Encoding") != "" || h.Get("Content-Range") != "" {
		return false
	}
	if strings.Contains(strings.ToLower(h.Get("Cache-Control")), "no-transform") {
		return false
	}
	if n, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); err == nil && n < w.minSize {
		return false
	}
	return responseCompressible(w.req.URL.Path, h.Get("Content-Type"))
}

func (w *compressWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !w.compressing {
		return w.ResponseWriter.Write(p)
	}
	if w.gz == nil {
		w.out = &countWriter{w: w.ResponseWriter}
		w.gz = gzip.NewWriter(w.out)
	}
	w.raw += int64(len(p))
	return w.gz.Write(p)
}

// Flush 逐块刷出去：反代 FlushInterval=-1，SSE/大文件导出不能被攒住。
func (w *compressWriter) Flush() {
	if w.gz != nil {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Close 写 gzip 结束标记，并记录压缩比（debug 日志）。
func (w *compressWriter) Close() error {
	if w.gz == nil {
		return nil
	}
	err := w.gz.Close()
	if w.logf != nil && w.raw > 0 && w.out != nil {
		pct := 100 - int(w.out.n*100/w.raw)
		w.logf("compressproxy: %s %d -> %d (-%d%%)", w.req.URL.RequestURI(), w.raw, w.out.n, pct)
	}
	return err
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
