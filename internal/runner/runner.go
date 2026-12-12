// Package runner 是 agent 的主循环：登记 → 拉期望状态 → 收敛 → 上报。
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/KotlinHero/intranet-agent/internal/config"
	"github.com/KotlinHero/intranet-agent/internal/identity"
	"github.com/KotlinHero/intranet-agent/internal/keyfile"
	"github.com/KotlinHero/intranet-agent/internal/logging"
	"github.com/KotlinHero/intranet-agent/internal/portal"
	"github.com/KotlinHero/intranet-agent/internal/reconcile"
	"github.com/KotlinHero/intranet-agent/internal/sshtunnel"
	"github.com/KotlinHero/intranet-agent/internal/update"
)

// Options 是主循环参数。
type Options struct {
	Config  *config.Config
	Version string
	Log     *logging.Logger

	// Starter 可注入（测试用）；nil 时用真实的 sshtunnel.Start。
	Starter reconcile.Starter
	// HealthyAfter 进程活多久算健康（默认 3s）。
	HealthyAfter time.Duration
	// PollWait 长轮询挂起时长（默认 25s）。
	PollWait time.Duration
	// StatusEvery 状态上报间隔（默认 15s）。
	StatusEvery time.Duration
	// CurrentExe 当前可执行文件路径（自动更新要把它改名）。
	CurrentExe string
	// Fetcher 用于下载更新包（需带认证）。nil 时走匿名 HTTP（仅测试）。
	Fetcher func(ctx context.Context, path string, w io.Writer) error
}

// Run 阻塞运行，直到 ctx 结束。
func Run(ctx context.Context, o Options) error {
	log := o.Log
	if log == nil {
		log = logging.New(logging.Info, os.Stderr)
	}
	cfg := o.Config

	if o.Starter == nil {
		o.Starter = func(spec sshtunnel.Spec) (reconcile.Proc, error) {
			return sshtunnel.Start(ctx, spec)
		}
	}
	if o.HealthyAfter <= 0 {
		o.HealthyAfter = 3 * time.Second
	}
	if o.PollWait <= 0 {
		o.PollWait = 25 * time.Second
	}
	if o.StatusEvery <= 0 {
		o.StatusEvery = 15 * time.Second
	}

	client := portal.New(cfg.Portal, cfg.AccessClientID, cfg.AccessClientSecret, cfg.AgentToken)
	client.AgentID = cfg.AgentID // 门户靠它把手动更新只发给这台机器
	if o.Fetcher == nil {
		o.Fetcher = client.Download
	}
	log.Info("agent 启动", "agentId", cfg.AgentID, "version", o.Version, "portal", cfg.Portal)

	// 1) 登记（失败不致命：可能只是还没配好公钥同步，隧道仍可按已有密钥工作）
	if err := registerWithRetry(ctx, client, cfg, o.Version, log); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		log.Warn("登记失败，继续尝试拉取期望状态", "err", err)
	}

	// 2) 首次拉期望状态，拿到上行目标（A 的地址由门户下发）
	desired, err := client.Desired(ctx, 0, 0)
	if err != nil {
		log.Error("拉取期望状态失败", "err", err)
		return err
	}

	// 先落 known_hosts 再建隧道：门户下发的 A 主机公钥优先于 TOFU。
	// 用签名避免每 25s 长轮询都重写一次文件；host key 轮换（revision 不变）也能生效。
	hostKeysSig := ""
	applyHostKeys := func(u portal.Uplink) {
		if cfg.KnownHostsPath == "" {
			return
		}
		sig := fmt.Sprintf("%s:%d|%s", u.Host, u.Port, strings.Join(u.HostKeys, "\n"))
		if sig == hostKeysSig {
			return
		}
		if err := sshtunnel.WriteKnownHosts(cfg.KnownHostsPath, u.Host, u.Port, u.HostKeys); err != nil {
			log.Warn("写入 known_hosts 失败，将沿用现有文件", "err", err)
			return
		}
		hostKeysSig = sig
	}
	applyHostKeys(desired.Uplink)

	base := sshtunnel.Spec{
		Uplink: sshtunnel.Uplink{
			User: desired.Uplink.User,
			Host: desired.Uplink.Host,
			Port: desired.Uplink.Port,
		},
		Mode:           cfg.SSHMode,
		SSHPath:        cfg.SSHPath,
		KeyPath:        cfg.SSHKeyPath,
		KnownHostsPath: cfg.KnownHostsPath,
		// 站点侧压缩：gzip 发生在数据进隧道之前（隧道是瓶颈）。
		Compress: cfg.CompressEnabled(),
		Logf: func(format string, args ...interface{}) {
			log.Debug(fmt.Sprintf(format, args...))
		},
	}
	rec := reconcile.New(base, o.Starter, o.HealthyAfter)
	rec.OnChange = func(st reconcile.Status) {
		if st.State == "degraded" || st.State == "failed" {
			log.Warn("隧道状态变化", "slug", st.Slug, "state", st.State, "err", st.LastError)
			return
		}
		log.Info("隧道状态变化", "slug", st.Slug, "state", st.State)
	}
	rec.Apply(toSpecs(desired.Sites))
	log.Info("已按期望状态收敛", "revision", desired.Revision,
		"sites", len(desired.Sites), "running", rec.Running(),
		"uplink", fmt.Sprintf("%s@%s:%d", base.Uplink.User, base.Uplink.Host, base.Uplink.Port))

	revision := desired.Revision

	// 首次拉取就可能带有更新指令
	if stop, err := maybeUpdate(ctx, o, cfg, desired.Agent, log); stop {
		rec.StopAll()
		return err
	}

	// 3) 状态上报 + 长轮询
	statusCh := make(chan struct{}, 1)
	go statusLoop(ctx, client, cfg, o.Version, rec, o.StatusEvery, log, statusCh)

	for {
		started := time.Now()
		next, err := client.Desired(ctx, revision, o.PollWait)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			log.Warn("拉取期望状态失败", "err", err)
			if !sleep(ctx, 5*time.Second) {
				break
			}
			continue
		}

		applyHostKeys(next.Uplink)

		if next.Revision != revision {
			if changed := rec.Apply(toSpecs(next.Sites)); changed {
				log.Info("期望状态变化", "revision", next.Revision,
					"sites", len(next.Sites), "running", rec.Running())
			}
			revision = next.Revision
			notify(statusCh)
		}

		if stop, err := maybeUpdate(ctx, o, cfg, next.Agent, log); stop {
			rec.StopAll()
			return err
		}

		// 防抖：万一服务端没有按 wait 挂起（配置错误/代理超时），别把 CPU 跑满。
		if elapsed := time.Since(started); elapsed < 200*time.Millisecond {
			if !sleep(ctx, 200*time.Millisecond) {
				break
			}
		}
	}

	// 4) 退出：停掉全部隧道，尽量回报一次
	rec.StopAll()
	log.Info("agent 已停止，隧道已关闭")

	reportCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Status(reportCtx, statusOf(cfg, o.Version, rec)); err != nil {
		log.Warn("最终状态上报失败", "err", err)
	}
	return nil
}

// maybeUpdate 检查并执行自动更新。返回 stop=true 表示调用方应停止主循环
// （已经替换了 exe，需要退出让服务管理器用新版本拉起）。
func maybeUpdate(ctx context.Context, o Options, cfg *config.Config, in *portal.AgentUpdate, log *logging.Logger) (bool, error) {
	if in == nil {
		return false, nil
	}
	d := &update.Desire{
		TargetVersion: in.TargetVersion,
		MinSupported:  in.MinSupported,
		DownloadPath:  in.DownloadPath,
		SHA256:        in.SHA256,
		Size:          in.Size,
		Force:         in.Force,
	}
	if !update.ShouldUpdate(o.Version, d) {
		return false, nil
	}
	if o.CurrentExe == "" {
		log.Warn("未提供可执行文件路径，跳过自动更新")
		return false, nil
	}

	err := update.Apply(ctx, update.Options{
		DataDir:    filepath.Dir(o.CurrentExe),
		CurrentExe: o.CurrentExe,
		Version:    o.Version,
		Window:     cfg.UpdateWindow,
		BaseURL:    cfg.Portal,
		Fetcher:    o.Fetcher,
	}, *d, func(format string, a ...any) { log.Info(fmt.Sprintf(format, a...)) })

	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, update.ErrNeedRestart):
		log.Info("自动更新已就绪，退出等待服务重启", "target", d.TargetVersion)
		return true, err
	default:
		log.Warn("自动更新失败（将继续用当前版本运行）", "err", err)
		return false, nil
	}
}

func registerWithRetry(ctx context.Context, client *portal.Client, cfg *config.Config, version string, log *logging.Logger) error {
	req, err := buildRegister(cfg, version)
	if err != nil {
		return err
	}

	backoff := 3 * time.Second
	for attempt := 1; ; attempt++ {
		err = client.Register(ctx, req)
		if err == nil {
			log.Info("已登记到门户", "agentId", cfg.AgentID, "label", req.Label)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt >= 3 {
			return err
		}
		log.Warn("登记失败，稍后重试", "err", err, "attempt", attempt)
		if !sleep(ctx, backoff) {
			return ctx.Err()
		}
		backoff *= 2
	}
}

// BuildRegister 供安装时的诊断使用：SSH 探测前必须先把公钥登记到门户，
// 否则 A 的 authorized_keys 里还没有这把密钥（首次安装必然认证失败）。
func BuildRegister(cfg *config.Config, version string) (portal.RegisterRequest, error) {
	return buildRegister(cfg, version)
}

// buildRegister 组装登记请求。公钥从私钥文件推导（只读私钥，不出网）。
func buildRegister(cfg *config.Config, version string) (portal.RegisterRequest, error) {
	pub, err := publicKeyFromPrivate(cfg.SSHKeyPath)
	if err != nil {
		return portal.RegisterRequest{}, fmt.Errorf("读取私钥失败（%s）: %w", cfg.SSHKeyPath, err)
	}
	return portal.RegisterRequest{
		AgentID:     cfg.AgentID,
		Label:       identity.Label(),
		Fingerprint: identity.Fingerprint(),
		PublicKey:   pub,
		Version:     version,
	}, nil
}

// publicKeyFromPrivate 拿公钥：优先读 .pub；没有就在进程内从私钥推导。
// 不再依赖 Git Bash 的 ssh-keygen —— 服务以 SYSTEM 运行，PATH 里不一定有它。
func publicKeyFromPrivate(keyPath string) (string, error) {
	if b, err := os.ReadFile(keyPath + ".pub"); err == nil {
		v := strings.TrimSpace(string(b))
		if v != "" {
			return v, nil
		}
	}
	pub, err := keyfile.DerivePublic(keyPath)
	if err != nil {
		return "", fmt.Errorf("读取/解析私钥失败（%s）: %w", keyPath, err)
	}
	return pub, nil
}

func statusOf(cfg *config.Config, version string, rec *reconcile.Reconciler) portal.StatusReport {
	sites := rec.Statuses()
	rep := portal.StatusReport{
		AgentID:      cfg.AgentID,
		AgentVersion: version,
		Arch:         runtime.GOARCH,
		SSHOK:        rec.Running() > 0 || len(sites) == 0,
	}
	for _, s := range sites {
		rep.Sites = append(rep.Sites, portal.SiteStatus{
			Slug:      s.Slug,
			State:     s.State,
			Since:     s.Since.Format(time.RFC3339),
			LastError: s.LastError,
		})
	}
	return rep
}

func statusLoop(ctx context.Context, client *portal.Client, cfg *config.Config, version string,
	rec *reconcile.Reconciler, every time.Duration, log *logging.Logger, wake <-chan struct{}) {

	send := func() {
		reportCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := client.Status(reportCtx, statusOf(cfg, version, rec)); err != nil && ctx.Err() == nil {
			log.Debug("状态上报失败", "err", err)
		}
	}

	t := time.NewTicker(every)
	defer t.Stop()
	send()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			send()
		case <-wake:
			send()
		}
	}
}

func toSpecs(list []portal.Site) []reconcile.Spec {
	out := make([]reconcile.Spec, 0, len(list))
	for _, s := range list {
		out = append(out, reconcile.Spec{Slug: s.Slug, LocalPort: s.LocalPort, Target: s.Target})
	}
	return out
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
