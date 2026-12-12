package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/KotlinHero/intranet-agent/internal/config"
	"github.com/KotlinHero/intranet-agent/internal/console"
	"github.com/KotlinHero/intranet-agent/internal/installer"
	"github.com/KotlinHero/intranet-agent/internal/portal"
	"github.com/KotlinHero/intranet-agent/internal/runner"
	"github.com/KotlinHero/intranet-agent/internal/sshtunnel"
)

// defaultPortal 由 -ldflags "-X main.defaultPortal=https://..." 注入。
// 它是安装时的默认门户地址，不是秘密 —— 真正的凭据只有 AGENT_TOKEN。
var defaultPortal = ""

// cmdSetup 是"双击 exe 就装好"的实现：生成密钥 → 复制自身到数据目录 →
// 写配置 → 诊断 → 安装并启动服务。每一步都幂等，可以反复跑。
//
// interactive 由"有没有控制台"决定：双击（有控制台）会问答并等回车；
// 从脚本里跑则要求把参数给全，缺了就报错。
func cmdSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	portalURL := fs.String("portal", defaultPortal, "门户地址，例如 https://intranet.example.com")
	agentToken := fs.String("agent-token", "", "X-Agent-Token（留空则沿用配置里的值）")
	dir := fs.String("dir", config.DefaultDir(), "数据目录")
	force := fs.Bool("force", false, "重新生成密钥（旧公钥作废，需要重新登记）")
	assumeYes := fs.Bool("yes", false, "不提问（缺参数直接失败）")
	skipProbe := fs.Bool("skip-probe", false, "跳过门户/SSH 诊断")
	if err := fs.Parse(args); err != nil {
		return err
	}

	interactive := console.HasConsole() && !*assumeYes

	// 先开日志：双击后窗口一片空白时（Win7 光栅字体、UAC 交接失败等），
	// 这份文件是唯一能拿到的证据。
	logFile, logPath, closeLog := openInstallLog(*dir)
	defer closeLog()

	out := console.Stdout()
	if logFile != nil {
		out = io.MultiWriter(console.Stdout(), logFile)
		fmt.Fprintf(logFile, "\n===== %s intranet-agent %s %s/%s admin=%v interactive=%v\n",
			time.Now().Format(time.RFC3339), version, runtime.GOOS, runtime.GOARCH, console.IsElevated(), interactive)
		fmt.Fprintf(logFile, "args=%q\n", os.Args[1:])
	}

	if interactive {
		fmt.Fprintf(out, "\n=== intranet-agent 安装程序  %s (%s/%s) ===\n", version, runtime.GOOS, runtime.GOARCH)
		if logPath != "" {
			fmt.Fprintf(out, "（过程同时写入 %s）\n", logPath)
		}
		fmt.Fprintln(out)
	}

	// 非交互模式下先把参数错误报出来，别让用户为了"缺 --portal"去提权。
	if !interactive && strings.TrimSpace(*portalURL) == "" {
		return errors.New("缺少门户地址：加 --portal https://<门户域名>")
	}

	// 注册服务需要管理员：没提权就拉起一个提权的自己，把参数原样带过去。
	if !console.IsElevated() {
		if !interactive {
			return errors.New("需要管理员权限（请在管理员命令行里运行）")
		}
		fmt.Fprintln(out, "需要管理员权限，正在请求提升（会弹出 UAC 确认）…")
		if err := console.RelaunchElevated(os.Args[1:]); err != nil {
			return fmt.Errorf("提升权限失败，请右键选择“以管理员身份运行”: %w", err)
		}
		return nil // 提权后的进程继续，父进程退出
	}

	cfgPath := filepath.Join(*dir, config.FileName)
	cur, _ := config.Load(cfgPath) // 读不到就用默认值

	if interactive {
		def := *portalURL
		if def == "" && cur != nil {
			def = cur.Portal
		}
		v, err := console.Prompt("门户地址", def)
		if err != nil {
			return err
		}
		*portalURL = v

		label := "AGENT_TOKEN（门户上配置的 X-Agent-Token）"
		if cur != nil && cur.AgentToken != "" {
			label = "AGENT_TOKEN（已配置，回车保留）"
		}
		tok, err := console.PromptSecret(label)
		if err != nil {
			return err
		}
		if tok != "" {
			*agentToken = tok
		}

		d, err := console.Prompt("数据目录", *dir)
		if err != nil {
			return err
		}
		if d != *dir {
			*dir = d
			cfgPath = filepath.Join(*dir, config.FileName)
			cur, _ = config.Load(cfgPath)
		}
		fmt.Fprintln(out)
	}

	if strings.TrimSpace(*portalURL) == "" {
		return errors.New("缺少门户地址：加 --portal https://<门户域名>")
	}

	ctx, stop := signalContext()
	defer stop()

	var probe func(context.Context, *config.Config) (string, error)
	if !*skipProbe {
		probe = probePortal
	}

	rep, err := installer.Run(ctx, installer.Options{
		Dir:        *dir,
		ExePath:    exePath(),
		Portal:     *portalURL,
		AgentToken: *agentToken,
		Force:      *force,
		Out:        out,
		Svc:        winService{},
		Probe:      probe,
	})
	if err != nil {
		fmt.Fprintf(out, "\n安装未完成: %v\n", err)
		if logPath != "" {
			fmt.Fprintf(out, "详细过程见 %s\n", logPath)
		}
		if interactive {
			console.Pause("\n按回车关闭窗口…")
		}
		return err
	}

	fmt.Fprintf(out, "\n完成。agentId=%s\n", rep.AgentID)
	fmt.Fprintf(out, "  门户    : %s\n", strings.TrimRight(*portalURL, "/"))
	fmt.Fprintf(out, "  数据目录: %s\n", *dir)
	fmt.Fprintf(out, "  服务    : intranet-agent = %s\n", firstNonEmpty(rep.ServiceState, "已启动"))
	if rep.ProbeErr != nil {
		fmt.Fprintf(out, "  诊断    : 未通过（%v）\n", rep.ProbeErr)
		fmt.Fprintln(out, "            服务已经在跑，会自动重试；先用 `intranet-agent check` 看细节。")
	}
	fmt.Fprintf(out, "\n回到门户网页：刷新后顶部会显示这台 agent（%s），\n新增站点时不需要手填这个 ID。\n", rep.AgentID)

	if interactive {
		console.Pause("\n按回车关闭窗口…")
	}
	return nil
}

// openInstallLog 打开安装日志。数据目录不可写（非管理员）时退到 %TEMP%。
// 返回空路径表示日志不可用，不影响安装本身。
func openInstallLog(dir string) (*os.File, string, func()) {
	noop := func() {}
	target := filepath.Join(dir, "install.log")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		target = filepath.Join(os.TempDir(), "intranet-agent-install.log")
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, "", noop
	}
	return f, target, func() { f.Close() }
}

// probePortal 做一次"能拉到期望状态 + 能用密钥登录 A 并申请端口"的验证。
// 失败不阻塞安装，只把原因带回去。
func probePortal(ctx context.Context, cfg *config.Config) (string, error) {
	client := portal.New(cfg.Portal, cfg.AccessClientID, cfg.AccessClientSecret, cfg.AgentToken)
	client.AgentID = cfg.AgentID // 顺手让门户记下本机架构（网页"立即更新"要用）

	// 先把公钥登记到门户：门户会把它写进 A 的 authorized_keys（tunnel 账号）。
	// 这一步必须在 SSH 探测之前 —— 首次安装时 A 还不认识这把密钥，
	// 直接探测只会得到 "unable to authenticate ... [none publickey]"。
	reg, err := runner.BuildRegister(cfg, version)
	if err != nil {
		return "", fmt.Errorf("读取公钥失败: %w", err)
	}
	rctx, cancelReg := context.WithTimeout(ctx, 15*time.Second)
	defer cancelReg()
	if err := client.Register(rctx, reg); err != nil {
		return "", fmt.Errorf("向门户登记公钥失败（检查 AGENT_TOKEN）: %w", err)
	}

	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	desired, err := client.Desired(dctx, 0, 0)
	if err != nil {
		return "", fmt.Errorf("拉取期望状态失败: %w", err)
	}
	if desired.Uplink.Host == "" {
		return "", errors.New("门户没有配置上行目标（UPLINK_HOST/UPLINK_PORT/UPLINK_USER）")
	}

	// 顺手把 A 的主机公钥写进 known_hosts，省掉首次 TOFU。
	if cfg.KnownHostsPath != "" {
		_ = sshtunnel.WriteKnownHosts(cfg.KnownHostsPath, desired.Uplink.Host, desired.Uplink.Port, desired.Uplink.HostKeys)
	}

	pctx, cancelProbe := context.WithTimeout(ctx, 20*time.Second)
	defer cancelProbe()
	if err := sshtunnel.Probe(pctx, specForCheck(cfg, desired.Uplink)); err != nil {
		return "", fmt.Errorf("SSH 探测失败: %w", err)
	}

	return fmt.Sprintf("已登记，revision=%d，%d 个站点，上行 %s@%s:%d",
		desired.Revision, len(desired.Sites), desired.Uplink.User, desired.Uplink.Host, desired.Uplink.Port), nil
}

func exePath() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	return p
}

// signalContext 让安装过程能被 Ctrl+C 打断（SIGTERM 给服务管理器用）。
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
