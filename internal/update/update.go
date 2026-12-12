// Package update 实现 agent 的自动更新：下载 → 校验 → 替换 → 让服务管理器重启。
//
// Windows 上不能覆盖正在运行的 exe，但**可以重命名**。所以流程是：
//
//	下载新版到 update/ → 校验 sha256 → 当前 exe 改名为 agent.prev.exe
//	→ 新文件复制回原路径 → 写 update.state → 退出(2)
//	→ 服务恢复策略（install 时已配）用新 exe 拉起
//
// 新版本连续起不来（或一直没上报新版本）会按 update.state 里的计数回滚。
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrNeedRestart 表示更新/回滚已完成，进程需要退出让服务管理器拉起。
// 调用方应把退出码设成非 0（与 install 时配置的恢复策略配合）。
var ErrNeedRestart = errors.New("需要重启以完成更新")

// Desire 是门户下发的更新指令。
type Desire struct {
	TargetVersion string `json:"targetVersion"`
	MinSupported  string `json:"minSupported"`
	DownloadPath  string `json:"downloadPath"`
	SHA256        string `json:"sha256"`
	Size          int64  `json:"size"`
	// Force 是运维在网页上手动点的更新：跳过维护窗口，立即执行。
	Force bool `json:"force,omitempty"`
}

// Options 是更新的运行参数。
type Options struct {
	DataDir    string       // 数据目录（update/、agent.prev.exe、update.state 都在这）
	CurrentExe string       // 当前可执行文件路径
	Version    string       // 当前版本
	Window     string       // 例如 "02:00-05:00" 或 "always"
	BaseURL    string       // 门户地址
	HTTP       *http.Client // 可注入（未提供 Fetcher 时使用）
	// Fetcher 负责带认证地下载 path 到 w（应为 portal.Client.Download）。
	// 提供后忽略 BaseURL/HTTP。
	Fetcher func(ctx context.Context, path string, w io.Writer) error
}

// state 是跨重启的更新状态。
type state struct {
	PendingVersion string `json:"pendingVersion"`
	PrevPath       string `json:"prevPath"`
	Attempts       int    `json:"attempts"`
}

const (
	stateFile  = "update.state"
	prevName   = "agent.prev.exe"
	brokenName = "agent.broken.exe"
)

// ShouldUpdate 判断是否需要更新（纯判断，便于测试）。
func ShouldUpdate(current string, d *Desire) bool {
	if d == nil || d.TargetVersion == "" {
		return false
	}
	if strings.EqualFold(d.TargetVersion, "hold") {
		return false
	}
	return CompareVersions(d.TargetVersion, current) > 0
}

// CompareVersions 语义版本比较（与 portal 侧同规则：主.次.补丁[-后缀]）。
func CompareVersions(a, b string) int {
	an, asuf := split(a)
	bn, bsuf := split(b)
	for i := 0; i < 3; i++ {
		var x, y int
		if i < len(an) {
			x = an[i]
		}
		if i < len(bn) {
			y = bn[i]
		}
		if x != y {
			if x > y {
				return 1
			}
			return -1
		}
	}
	switch {
	case asuf == bsuf:
		return 0
	case asuf == "":
		return 1
	case bsuf == "":
		return -1
	case asuf > bsuf:
		return 1
	default:
		return -1
	}
}

func split(v string) ([]int, string) {
	v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
	if i := strings.Index(v, "+"); i >= 0 {
		v = v[:i]
	}
	var suffix string
	if i := strings.Index(v, "-"); i >= 0 {
		suffix = v[i+1:]
		v = v[:i]
	}
	var nums []int
	for _, p := range strings.Split(v, ".") {
		if p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, suffix
		}
		nums = append(nums, n)
	}
	return nums, suffix
}

// InWindow 判断当前时间是否在允许更新的时间窗内。
//
// 支持 "always"、空串（视为 always）、"02:00-05:00"（可跨零点，如 "23:00-02:00"）。
func InWindow(now time.Time, window string) bool {
	w := strings.TrimSpace(strings.ToLower(window))
	if w == "" || w == "always" {
		return true
	}
	parts := strings.SplitN(w, "-", 2)
	if len(parts) != 2 {
		return true // 配置错误时不拦更新
	}
	start, ok1 := parseClock(parts[0])
	end, ok2 := parseClock(parts[1])
	if !ok1 || !ok2 {
		return true
	}

	cur := now.Hour()*60 + now.Minute()
	if start <= end {
		return cur >= start && cur < end
	}
	// 跨零点
	return cur >= start || cur < end
}

func parseClock(v string) (int, bool) {
	parts := strings.SplitN(strings.TrimSpace(v), ":", 2)
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// ReconcileOnStart 在进程启动时调用，处理上一次更新留下的状态：
//   - 新版本已生效 → 清理 agent.prev.exe 与 state
//   - 没生效（连续 attempt）→ 回滚到 agent.prev.exe 并返回 ErrNeedRestart
func ReconcileOnStart(o Options) error {
	st, err := loadState(o.DataDir)
	if err != nil || st.PendingVersion == "" {
		// 没有待生效的更新：顺手清掉上次回滚留下的坏版本，别让它堆在磁盘上。
		_ = os.Remove(filepath.Join(o.DataDir, brokenName))
		return nil
	}

	if st.PendingVersion == o.Version {
		// 新版本起来了：更新成功，清理现场。
		_ = os.Remove(st.PrevPath)
		_ = os.Remove(filepath.Join(o.DataDir, stateFile))
		_ = os.Remove(filepath.Join(o.DataDir, brokenName))
		return nil
	}

	// 还是旧版本在跑：说明新 exe 没能启动（或者刚重启还没换成新版）。
	st.Attempts++
	if st.Attempts < 2 {
		_ = saveState(o.DataDir, st)
		return nil
	}

	// 回滚：注意不能直接覆盖正在运行的 exe，必须先把它改名腾出路径。
	if _, err := os.Stat(st.PrevPath); err != nil {
		_ = os.Remove(filepath.Join(o.DataDir, stateFile))
		return fmt.Errorf("需要回滚但找不到备份 %s: %w", st.PrevPath, err)
	}
	if err := replaceRunningExe(o.CurrentExe, st.PrevPath, filepath.Join(o.DataDir, brokenName)); err != nil {
		return fmt.Errorf("回滚失败: %w", err)
	}
	_ = os.Remove(filepath.Join(o.DataDir, stateFile))
	return ErrNeedRestart
}

// Apply 下载并替换，然后返回 ErrNeedRestart。
func Apply(ctx context.Context, o Options, d Desire, logf func(string, ...any)) error {
	if !ShouldUpdate(o.Version, &d) {
		return nil
	}
	// 手动更新（Force）不看维护窗口：运维既然点了按钮，就是要现在换。
	if !d.Force && !InWindow(time.Now(), o.Window) {
		logf("不在更新窗口内，跳过（窗口 %s）", o.Window)
		return nil
	}

	dir := filepath.Join(o.DataDir, "update")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "agent-"+d.TargetVersion+".exe.tmp")

	got, err := download(ctx, o, d, tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d.SHA256 != "" && !strings.EqualFold(got, d.SHA256) {
		_ = os.Remove(tmp)
		return fmt.Errorf("sha256 不符：期望 %s，实际 %s", d.SHA256, got)
	}
	// 校验通过才改成 .exe 后缀，避免半截文件被当成可执行文件
	final := filepath.Join(dir, "agent-"+d.TargetVersion+".exe")
	if err := os.Rename(tmp, final); err != nil {
		return err
	}

	prev := filepath.Join(o.DataDir, prevName)
	_ = os.Remove(prev)
	if err := os.Rename(o.CurrentExe, prev); err != nil {
		return fmt.Errorf("重命名当前 exe 失败（更新中止）: %w", err)
	}
	if err := copyFile(final, o.CurrentExe); err != nil {
		// 尽力恢复
		_ = copyFile(prev, o.CurrentExe)
		return fmt.Errorf("写入新 exe 失败（已回退）: %w", err)
	}

	if err := saveState(o.DataDir, state{PendingVersion: d.TargetVersion, PrevPath: prev}); err != nil {
		return err
	}
	logf("已替换为 %s，退出等待服务管理器重启", d.TargetVersion)
	return ErrNeedRestart
}

// ManualRollback 把 agent.prev.exe 换回来（rollback 子命令用）。
func ManualRollback(o Options) error {
	prev := filepath.Join(o.DataDir, prevName)
	if _, err := os.Stat(prev); err != nil {
		return fmt.Errorf("没有可回滚的备份（%s）", prev)
	}
	if err := replaceRunningExe(o.CurrentExe, prev, filepath.Join(o.DataDir, brokenName)); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(o.DataDir, stateFile))
	return ErrNeedRestart
}

// replaceRunningExe 在"当前 exe 正在运行"的前提下把它替换成 src。
//
// Windows 不允许覆盖正在运行的 exe，但允许重命名 —— 先把当前的挪开（brokenName），
// 再把 src 复制到原路径。复制失败时把原文件改回来。
func replaceRunningExe(currentExe, src, brokenPath string) error {
	_ = os.Remove(brokenPath)
	if err := os.Rename(currentExe, brokenPath); err != nil {
		return fmt.Errorf("重命名当前 exe 失败: %w", err)
	}
	if err := copyFile(src, currentExe); err != nil {
		_ = os.Rename(brokenPath, currentExe) // 尽力恢复
		return fmt.Errorf("写回旧版本失败: %w", err)
	}
	return nil
}

func download(ctx context.Context, o Options, d Desire, dst string) (string, error) {
	f, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	w := io.MultiWriter(f, h)

	if o.Fetcher != nil {
		if err := o.Fetcher(ctx, d.DownloadPath, w); err != nil {
			return "", err
		}
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(o.BaseURL, "/")+d.DownloadPath, nil)
		if err != nil {
			return "", err
		}
		client := o.HTTP
		if client == nil {
			client = &http.Client{Timeout: 5 * time.Minute}
		}
		res, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return "", fmt.Errorf("下载失败: HTTP %d", res.StatusCode)
		}
		if _, err := io.Copy(w, res.Body); err != nil {
			return "", err
		}
	}

	if err := f.Sync(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := dst + ".new"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func loadState(dir string) (state, error) {
	var st state
	b, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(b, &st)
	return st, err
}

func saveState(dir string, st state) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, stateFile), append(b, '\n'), 0o600)
}
