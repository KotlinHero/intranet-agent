// Package logging 是一个极简的分级日志器。
//
// 不能用 log/slog：那是 Go 1.21+ 的东西，而本项目必须钉在 1.20（Win7）。
package logging

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Level 是日志级别。
type Level int

// 级别定义。
const (
	Debug Level = iota
	Info
	Warn
	Error
)

// Parse 解析级别名。
func Parse(v string) Level {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "debug":
		return Debug
	case "warn", "warning":
		return Warn
	case "error":
		return Error
	default:
		return Info
	}
}

func (l Level) String() string {
	switch l {
	case Debug:
		return "DEBUG"
	case Warn:
		return "WARN"
	case Error:
		return "ERROR"
	default:
		return "INFO"
	}
}

// Logger 并发安全，按 `时间 级别 消息 key=value` 输出。
type Logger struct {
	mu    sync.Mutex
	w     io.Writer
	level Level
}

// NewFile 构造写文件的 Logger；文件超过 maxBytes 时轮转为 .1（只保留一份历史）。
// 服务模式下 stderr 没人看，必须落文件。
func NewFile(level Level, path string, maxBytes int64) (*Logger, io.Closer, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, err
	}
	if fi, err := os.Stat(path); err == nil && maxBytes > 0 && fi.Size() > maxBytes {
		_ = os.Remove(path + ".1")
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, nil, err
	}
	return New(level, f), f, nil
}

// New 构造 Logger。
func New(level Level, w io.Writer) *Logger {
	if w == nil {
		w = os.Stderr
	}
	return &Logger{w: w, level: level}
}

// Debug 记录调试日志。
func (l *Logger) Debug(msg string, kv ...any) { l.log(Debug, msg, kv...) }

// Info 记录信息日志。
func (l *Logger) Info(msg string, kv ...any) { l.log(Info, msg, kv...) }

// Warn 记录告警日志。
func (l *Logger) Warn(msg string, kv ...any) { l.log(Warn, msg, kv...) }

// Error 记录错误日志。
func (l *Logger) Error(msg string, kv ...any) { l.log(Error, msg, kv...) }

func (l *Logger) log(lv Level, msg string, kv ...any) {
	if lv < l.level {
		return
	}
	var b strings.Builder
	b.WriteString(time.Now().Format("2006-01-02T15:04:05.000Z07:00"))
	b.WriteByte(' ')
	b.WriteString(lv.String())
	b.WriteByte(' ')
	b.WriteString(msg)
	for i := 0; i+1 < len(kv); i += 2 {
		fmt.Fprintf(&b, " %v=%v", kv[i], kv[i+1])
	}
	b.WriteByte('\n')

	l.mu.Lock()
	_, _ = io.WriteString(l.w, b.String())
	l.mu.Unlock()
}
