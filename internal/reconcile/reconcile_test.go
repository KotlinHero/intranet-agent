package reconcile

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/KotlinHero/intranet-agent/internal/sshtunnel"
)

// fakeProc 模拟一条隧道进程：Wait 阻塞到 Stop 或外部 kill。
type fakeProc struct {
	done      chan struct{}
	stopped   bool
	stopCount int
	mu        sync.Mutex
}

func newFakeProc() *fakeProc { return &fakeProc{done: make(chan struct{})} }

func (f *fakeProc) Wait() error {
	<-f.done
	return nil
}

func (f *fakeProc) Stop(timeout time.Duration) error {
	f.mu.Lock()
	f.stopped = true
	f.stopCount++
	f.mu.Unlock()
	select {
	case <-f.done:
	default:
		close(f.done)
	}
	return nil
}

func (f *fakeProc) exit() {
	select {
	case <-f.done:
	default:
		close(f.done)
	}
}

type recorder struct {
	mu    sync.Mutex
	specs []sshtunnel.Spec
	procs []*fakeProc
	fail  int // 前 N 次启动失败
	calls int
}

func (r *recorder) starter(spec sshtunnel.Spec) (Proc, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.fail > 0 {
		r.fail--
		return nil, errors.New("模拟启动失败")
	}
	p := newFakeProc()
	r.specs = append(r.specs, spec)
	r.procs = append(r.procs, p)
	return p, nil
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.specs)
}

func baseSpec() sshtunnel.Spec {
	return sshtunnel.Spec{
		Uplink:  sshtunnel.Uplink{User: "tunnel", Host: "1.2.3.4", Port: 22},
		SSHPath: "ssh", KeyPath: "key",
	}
}

func TestApplyStartsAndStops(t *testing.T) {
	rec := &recorder{}
	r := New(baseSpec(), rec.starter, 50*time.Millisecond)

	if !r.Apply([]Spec{{Slug: "demo", LocalPort: 20000, Target: "192.168.1.10:8080"}}) {
		t.Fatal("首次 Apply 应返回变化")
	}
	waitState(t, r, "demo", "running")

	spec := rec.specs[0]
	if spec.LocalPort != 20000 || spec.Target != "192.168.1.10:8080" || spec.Slug != "demo" {
		t.Fatalf("隧道参数不符: %+v", spec)
	}
	if spec.Uplink.Host != "1.2.3.4" || spec.SSHPath != "ssh" {
		t.Fatalf("上行/路径应来自 base: %+v", spec)
	}

	// 重复 Apply 同一期望：不应重启
	if r.Apply([]Spec{{Slug: "demo", LocalPort: 20000, Target: "192.168.1.10:8080"}}) {
		t.Fatal("相同期望不应产生变化")
	}
	if rec.count() != 1 {
		t.Fatalf("不应重复启动，实际 %d 次", rec.count())
	}

	// 删除站点 → 进程被停掉
	r.Apply(nil)
	if len(r.Statuses()) != 0 {
		t.Fatalf("删除后不应有状态: %+v", r.Statuses())
	}
	if !rec.procs[0].stopped {
		t.Fatal("进程应被停止")
	}
}

func TestApplyRestartsOnSpecChange(t *testing.T) {
	rec := &recorder{}
	r := New(baseSpec(), rec.starter, 50*time.Millisecond)
	defer r.StopAll()

	r.Apply([]Spec{{Slug: "oa", LocalPort: 20000, Target: "10.0.0.5:80"}})
	waitState(t, r, "oa", "running")

	// 端口变了（改造/重建）→ 必须重建进程
	r.Apply([]Spec{{Slug: "oa", LocalPort: 20001, Target: "10.0.0.5:80"}})
	waitState(t, r, "oa", "running")

	if rec.count() != 2 {
		t.Fatalf("参数变化应重建，实际启动 %d 次", rec.count())
	}
	if !rec.procs[0].stopped {
		t.Fatal("旧进程应被停止")
	}
	if rec.specs[1].LocalPort != 20001 {
		t.Fatalf("新端口应为 20001: %+v", rec.specs[1])
	}
}

func TestUnhealthyExitsAreReportedAndRetried(t *testing.T) {
	rec := &recorder{}
	r := New(baseSpec(), rec.starter, 200*time.Millisecond)
	defer r.StopAll()

	r.Apply([]Spec{{Slug: "demo", LocalPort: 20000, Target: "192.168.1.10:80"}})
	waitState(t, r, "demo", "starting")

	// 还没到 healthyAfter 就退出 → degraded + 退避重试
	rec.mu.Lock()
	proc := rec.procs[0]
	rec.mu.Unlock()
	proc.exit()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := statusOf(r, "demo")
		if st.State == "degraded" && st.LastError != "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("应报 degraded 并带错误信息，实际 %+v", r.Statuses())
}

func TestStarterFailureIsReported(t *testing.T) {
	rec := &recorder{fail: 1}
	r := New(baseSpec(), rec.starter, 50*time.Millisecond)
	defer r.StopAll()

	r.Apply([]Spec{{Slug: "oa", LocalPort: 20000, Target: "10.0.0.5:80"}})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := statusOf(r, "oa")
		if st.State == "degraded" && st.LastError != "" {
			// 退避后应重试成功并转为 running
			waitState(t, r, "oa", "running")
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("启动失败应报 degraded，实际 %+v", r.Statuses())
}

func TestStopAllStopsEveryTunnel(t *testing.T) {
	rec := &recorder{}
	r := New(baseSpec(), rec.starter, 50*time.Millisecond)

	r.Apply([]Spec{
		{Slug: "a", LocalPort: 20000, Target: "10.0.0.1:80"},
		{Slug: "b", LocalPort: 20001, Target: "10.0.0.2:80"},
	})
	waitState(t, r, "a", "running")
	waitState(t, r, "b", "running")

	r.StopAll()
	for _, p := range rec.procs {
		if !p.stopped {
			t.Fatal("StopAll 后进程应已停止")
		}
	}
}

func waitState(t *testing.T, r *Reconciler, slug, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st := statusOf(r, slug); st.State == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s 未达到 %s，实际 %+v", slug, want, r.Statuses())
}

func statusOf(r *Reconciler, slug string) Status {
	for _, s := range r.Statuses() {
		if s.Slug == slug {
			return s
		}
	}
	return Status{}
}
