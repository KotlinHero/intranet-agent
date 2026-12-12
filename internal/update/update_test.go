package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestShouldUpdate(t *testing.T) {
	cases := []struct {
		current string
		desire  *Desire
		want    bool
	}{
		{"0.2.0", &Desire{TargetVersion: "0.3.0"}, true},
		{"0.2.0", &Desire{TargetVersion: "0.2.0"}, false},
		{"0.3.0", &Desire{TargetVersion: "0.2.9"}, false},
		{"0.2.0", &Desire{TargetVersion: "hold"}, false},
		{"0.2.0", nil, false},
		{"0.2.0", &Desire{}, false},
		{"0.3.0-m2", &Desire{TargetVersion: "0.3.0"}, true},
	}
	for _, c := range cases {
		if got := ShouldUpdate(c.current, c.desire); got != c.want {
			t.Errorf("ShouldUpdate(%q, %+v)=%v，期望 %v", c.current, c.desire, got, c.want)
		}
	}
}

func TestInWindow(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 11, 28, h, m, 0, 0, time.Local) }

	if !InWindow(at(3, 0), "02:00-05:00") {
		t.Fatal("03:00 应在窗口内")
	}
	if InWindow(at(6, 0), "02:00-05:00") {
		t.Fatal("06:00 应在窗口外")
	}
	if !InWindow(at(1, 0), "") || !InWindow(at(13, 0), "always") {
		t.Fatal("空/always 应始终允许")
	}
	if !InWindow(at(23, 30), "23:00-02:00") || !InWindow(at(1, 0), "23:00-02:00") {
		t.Fatal("跨零点窗口应生效")
	}
	if InWindow(at(12, 0), "23:00-02:00") {
		t.Fatal("跨零点窗口外应拒绝")
	}
}

// 造一个能返回指定内容与 checksum 的假门户。
func fakePortal(t *testing.T, body []byte) (*httptest.Server, string) {
	t.Helper()
	sum := sha256.Sum256(body)
	hexSum := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v1/binary" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Checksum-SHA256", hexSum)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, hexSum
}

func TestApplyReplacesExeAndWritesState(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "intranet-agent.exe")
	if err := os.WriteFile(exe, []byte("OLD-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	newBody := []byte("NEW-BINARY-CONTENT")
	srv, sum := fakePortal(t, newBody)

	o := Options{DataDir: dir, CurrentExe: exe, Version: "0.2.0", Window: "always", BaseURL: srv.URL}
	err := Apply(context.Background(), o, Desire{
		TargetVersion: "0.3.0", DownloadPath: "/api/agent/v1/binary", SHA256: sum, Size: int64(len(newBody)),
	}, t.Logf)
	if err != ErrNeedRestart {
		t.Fatalf("应返回 ErrNeedRestart，得到 %v", err)
	}

	got, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(newBody) {
		t.Fatalf("exe 未被替换: %q", got)
	}

	prev, err := os.ReadFile(filepath.Join(dir, prevName))
	if err != nil || string(prev) != "OLD-BINARY" {
		t.Fatalf("应保留旧版本备份: %q err=%v", prev, err)
	}

	st, err := loadState(dir)
	if err != nil || st.PendingVersion != "0.3.0" {
		t.Fatalf("state 未写入: %+v err=%v", st, err)
	}
}

func TestApplyRejectsBadChecksum(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "agent.exe")
	if err := os.WriteFile(exe, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv, _ := fakePortal(t, []byte("TAMPERED"))

	o := Options{DataDir: dir, CurrentExe: exe, Version: "0.1.0", Window: "always", BaseURL: srv.URL}
	err := Apply(context.Background(), o, Desire{
		TargetVersion: "0.2.0", DownloadPath: "/api/agent/v1/binary",
		SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
	}, t.Logf)
	if err == nil {
		t.Fatal("checksum 不符应报错")
	}
	if err == ErrNeedRestart {
		t.Fatal("checksum 不符不应触发重启")
	}

	got, _ := os.ReadFile(exe)
	if string(got) != "OLD" {
		t.Fatalf("校验失败不应改动 exe: %q", got)
	}
}

func TestApplyRespectsWindow(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "agent.exe")
	_ = os.WriteFile(exe, []byte("OLD"), 0o755)
	srv, sum := fakePortal(t, []byte("NEW"))

	// 窗口设成一个不可能包含"现在"的区间
	now := time.Now()
	outside := "00:00-00:01"
	if now.Hour() == 0 && now.Minute() == 0 {
		outside = "12:00-12:01"
	}

	o := Options{DataDir: dir, CurrentExe: exe, Version: "0.1.0", Window: outside, BaseURL: srv.URL}
	if err := Apply(context.Background(), o, Desire{
		TargetVersion: "0.2.0", DownloadPath: "/api/agent/v1/binary", SHA256: sum,
	}, t.Logf); err != nil {
		t.Fatalf("窗口外应静默跳过，得到 %v", err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "OLD" {
		t.Fatal("窗口外不应替换 exe")
	}
}

func TestReconcileOnStart(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "agent.exe")
	prev := filepath.Join(dir, prevName)

	// 1) 新版本已生效 → 清理现场
	_ = os.WriteFile(exe, []byte("NEW"), 0o755)
	_ = os.WriteFile(prev, []byte("OLD"), 0o755)
	_ = saveState(dir, state{PendingVersion: "0.3.0", PrevPath: prev})

	if err := ReconcileOnStart(Options{DataDir: dir, CurrentExe: exe, Version: "0.3.0"}); err != nil {
		t.Fatalf("新版本启动应成功清理: %v", err)
	}
	if _, err := os.Stat(prev); !os.IsNotExist(err) {
		t.Fatal("应删除 agent.prev.exe")
	}
	if _, err := os.Stat(filepath.Join(dir, stateFile)); !os.IsNotExist(err) {
		t.Fatal("应删除 update.state")
	}

	// 2) 首次仍是旧版本 → 只计数
	_ = os.WriteFile(exe, []byte("NEW"), 0o755)
	_ = os.WriteFile(prev, []byte("OLD"), 0o755)
	_ = saveState(dir, state{PendingVersion: "0.3.0", PrevPath: prev})

	if err := ReconcileOnStart(Options{DataDir: dir, CurrentExe: exe, Version: "0.2.0"}); err != nil {
		t.Fatalf("第一次应只计数: %v", err)
	}
	st, _ := loadState(dir)
	if st.Attempts != 1 {
		t.Fatalf("attempts 应为 1，得到 %d", st.Attempts)
	}

	// 3) 第二次仍是旧版本 → 回滚并要重启
	err := ReconcileOnStart(Options{DataDir: dir, CurrentExe: exe, Version: "0.2.0"})
	if err != ErrNeedRestart {
		t.Fatalf("第二次应触发回滚，得到 %v", err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "OLD" {
		t.Fatalf("应回滚到旧版本，实际 %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, stateFile)); !os.IsNotExist(err) {
		t.Fatal("回滚后应清理 state")
	}
}

func TestManualRollback(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "agent.exe")
	_ = os.WriteFile(exe, []byte("NEW"), 0o755)

	if err := ManualRollback(Options{DataDir: dir, CurrentExe: exe}); err == nil {
		t.Fatal("没有备份时应报错")
	}

	_ = os.WriteFile(filepath.Join(dir, prevName), []byte("OLD"), 0o755)
	if err := ManualRollback(Options{DataDir: dir, CurrentExe: exe}); err != ErrNeedRestart {
		t.Fatalf("应返回 ErrNeedRestart，得到 %v", err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "OLD" {
		t.Fatalf("应回滚为旧内容，实际 %q", got)
	}
}

// 网页上手动点的更新（Force）必须跳过维护窗口。
func TestApplyForceSkipsWindow(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "agent.exe")
	if err := os.WriteFile(exe, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	newBody := []byte("NEW-FORCED")
	srv, sum := fakePortal(t, newBody)

	// "00:00-00:00" 在任何时刻都不在窗口内。
	o := Options{DataDir: dir, CurrentExe: exe, Version: "0.2.0", Window: "00:00-00:00", BaseURL: srv.URL}
	err := Apply(context.Background(), o, Desire{
		TargetVersion: "0.3.0", DownloadPath: "/api/agent/v1/binary",
		SHA256: sum, Size: int64(len(newBody)), Force: true,
	}, t.Logf)
	if err != ErrNeedRestart {
		t.Fatalf("Force 更新应无视窗口执行，得到 %v", err)
	}
	got, err := os.ReadFile(exe)
	if err != nil || string(got) != string(newBody) {
		t.Fatalf("exe 未被替换: %q err=%v", got, err)
	}
}

// 非 Force 时窗口外必须原样不动（与上面形成对照）。
func TestApplySkipsOutsideWindow(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "agent.exe")
	if err := os.WriteFile(exe, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv, sum := fakePortal(t, []byte("NEW"))

	o := Options{DataDir: dir, CurrentExe: exe, Version: "0.2.0", Window: "00:00-00:00", BaseURL: srv.URL}
	if err := Apply(context.Background(), o, Desire{
		TargetVersion: "0.3.0", DownloadPath: "/api/agent/v1/binary", SHA256: sum,
	}, t.Logf); err != nil {
		t.Fatalf("窗口外应静默跳过，得到 %v", err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "OLD" {
		t.Fatalf("窗口外不应改动 exe: %q", got)
	}
}
