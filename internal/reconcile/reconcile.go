// Package reconcile 把"期望的站点集合"收敛成"一组远程转发"。
//
// 每条隧道一个 supervisor goroutine：
//   - 启动失败/中途退出 → 指数退避重启（1,2,4,…,60s）
//   - 进程活过 healthyAfter 才报 running（ssh 认证失败往往是"起来 1 秒就退"，
//     不能只看 Start 成功）
//   - 站点被删除或参数变化 → 停掉旧进程，按新参数重建
package reconcile

import (
	"fmt"
	"sync"
	"time"

	"github.com/KotlinHero/intranet-agent/internal/sshtunnel"
)

// Proc 是一条隧道（真实实现是 sshtunnel 的 native/external；测试用假实现）。
type Proc interface {
	Wait() error
	Stop(timeout time.Duration) error
}

// Starter 启动一条隧道。
type Starter func(spec sshtunnel.Spec) (Proc, error)

// Spec 描述一条期望的隧道。
type Spec struct {
	Slug      string
	LocalPort int
	Target    string
}

// Status 是某条隧道的运行态。
type Status struct {
	Slug      string
	State     string // starting|running|degraded|failed
	Since     time.Time
	LastError string
}

// Reconciler 管理全部 supervisor。
type Reconciler struct {
	starter      Starter
	base         sshtunnel.Spec // 上行地址/密钥/ssh 路径（不含站点字段）
	healthyAfter time.Duration

	// OnChange 在状态变化时被调用（用于日志/上报）。
	OnChange func(Status)

	mu    sync.Mutex
	sups  map[string]*supervisor
	tally map[string]Status
}

// New 构造 Reconciler。base 里的 Slug/LocalPort/Target 会被站点数据覆盖。
func New(base sshtunnel.Spec, starter Starter, healthyAfter time.Duration) *Reconciler {
	if healthyAfter <= 0 {
		healthyAfter = 3 * time.Second
	}
	return &Reconciler{
		starter:      starter,
		base:         base,
		healthyAfter: healthyAfter,
		sups:         map[string]*supervisor{},
		tally:        map[string]Status{},
	}
}

// Apply 让实际状态向期望状态收敛。返回是否有变化。
func (r *Reconciler) Apply(desired []Spec) bool {
	want := make(map[string]Spec, len(desired))
	for _, s := range desired {
		want[s.Slug] = s
	}

	changed := false

	r.mu.Lock()
	// 停掉不再需要的 / 参数变化的
	for slug, sup := range r.sups {
		d, ok := want[slug]
		if !ok || sup.spec() != d {
			sup.stop()
			delete(r.sups, slug)
			delete(r.tally, slug)
			changed = true
		}
	}
	// 启动缺失的
	for slug, d := range want {
		if _, ok := r.sups[slug]; ok {
			continue
		}
		sup := newSupervisor(r.base, d, r.starter, r.healthyAfter, r.setStatus)
		r.sups[slug] = sup
		go sup.loop()
		changed = true
	}
	r.mu.Unlock()

	return changed
}

// Statuses 返回当前全部隧道状态（按 slug 排序）。
func (r *Reconciler) Statuses() []Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Status, 0, len(r.tally))
	for _, s := range r.tally {
		out = append(out, s)
	}
	sortStatuses(out)
	return out
}

// StopAll 停掉全部隧道（退出时调用）。
func (r *Reconciler) StopAll() {
	r.mu.Lock()
	sups := make([]*supervisor, 0, len(r.sups))
	for _, sup := range r.sups {
		sups = append(sups, sup)
	}
	r.sups = map[string]*supervisor{}
	r.mu.Unlock()

	for _, sup := range sups {
		sup.stop()
	}
}

// Running 返回处于 running 的隧道数。
func (r *Reconciler) Running() int {
	n := 0
	for _, s := range r.Statuses() {
		if s.State == "running" {
			n++
		}
	}
	return n
}

func (r *Reconciler) setStatus(s Status) {
	r.mu.Lock()
	prev, existed := r.tally[s.Slug]
	r.tally[s.Slug] = s
	hook := r.OnChange
	r.mu.Unlock()

	// 只在"状态或错误信息变化"时回调，避免运行中每次都刷日志。
	if hook != nil && (!existed || prev.State != s.State || prev.LastError != s.LastError) {
		hook(s)
	}
}

type supervisor struct {
	base         sshtunnel.Spec
	want         Spec
	starter      Starter
	healthyAfter time.Duration
	report       func(Status)

	mu       sync.Mutex
	proc     Proc
	stopCh   chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func newSupervisor(base sshtunnel.Spec, d Spec, starter Starter, healthyAfter time.Duration, report func(Status)) *supervisor {
	s := &supervisor{
		base: base, want: d, starter: starter,
		healthyAfter: healthyAfter, report: report,
		stopCh: make(chan struct{}), done: make(chan struct{}),
	}
	return s
}

func (s *supervisor) spec() Spec { return s.want }

func (s *supervisor) loop() {
	defer close(s.done)

	s.report(Status{Slug: s.want.Slug, State: "starting", Since: time.Now()})

	backoff := time.Second
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}

		full := s.base
		full.Slug = s.want.Slug
		full.LocalPort = s.want.LocalPort
		full.Target = s.want.Target

		proc, err := s.starter(full)
		if err != nil {
			s.report(Status{Slug: s.want.Slug, State: "degraded", Since: time.Now(), LastError: err.Error()})
			if !s.sleep(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		}

		s.setProc(proc)

		// 进程活过 healthyAfter 才认为真的连上了（ssh 认证失败通常秒退）。
		healthyOrExited := make(chan error, 1)
		go func() { healthyOrExited <- proc.Wait() }()

		timer := time.NewTimer(s.healthyAfter)
		select {
		case <-s.stopCh:
			timer.Stop()
			_ = proc.Stop(5 * time.Second)
			return
		case err := <-healthyOrExited:
			timer.Stop()
			s.setProc(nil)
			if err != nil {
				s.report(Status{Slug: s.want.Slug, State: "degraded", Since: time.Now(), LastError: err.Error()})
			} else {
				s.report(Status{Slug: s.want.Slug, State: "degraded", Since: time.Now(), LastError: "ssh 已退出"})
			}
			if !s.sleep(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
			continue
		case <-timer.C:
			s.report(Status{Slug: s.want.Slug, State: "running", Since: time.Now()})
			backoff = time.Second // 稳定运行过，退避重置
		}

		// 等进程结束（或收到停止信号）
		select {
		case <-s.stopCh:
			_ = proc.Stop(5 * time.Second)
			return
		case err := <-healthyOrExited:
			s.setProc(nil)
			msg := "ssh 已退出"
			if err != nil {
				msg = err.Error()
			}
			s.report(Status{Slug: s.want.Slug, State: "degraded", Since: time.Now(), LastError: msg})
			if !s.sleep(backoff) {
				return
			}
			backoff = nextBackoff(backoff)
		}
	}
}

func (s *supervisor) stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
		<-s.done
	})
}

func (s *supervisor) setProc(p Proc) {
	s.mu.Lock()
	s.proc = p
	s.mu.Unlock()
}

// sleep 返回 false 表示收到停止信号。
func (s *supervisor) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.stopCh:
		return false
	case <-t.C:
		return true
	}
}

func nextBackoff(cur time.Duration) time.Duration {
	next := cur * 2
	if next > time.Minute {
		next = time.Minute
	}
	return next
}

func sortStatuses(list []Status) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].Slug < list[j-1].Slug; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}

// Describe 把状态压成一行，供 status 命令使用。
func (s Status) Describe() string {
	errPart := ""
	if s.LastError != "" {
		errPart = "  (" + s.LastError + ")"
	}
	return fmt.Sprintf("%-10s %-9s %s%s", s.Slug, s.State, s.Since.Format("15:04:05"), errPart)
}
