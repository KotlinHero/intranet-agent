package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KotlinHero/intranet-agent/internal/config"
	"github.com/KotlinHero/intranet-agent/internal/keyfile"
	"github.com/KotlinHero/intranet-agent/internal/portal"
	"github.com/KotlinHero/intranet-agent/internal/sshtunnel"
	"github.com/KotlinHero/intranet-agent/internal/update"
)

// cmdCheck 做一次端到端诊断：配置、ssh、密钥、门户接口、下发内容。
// 出问题时把这段输出贴出来就能定位，比截图点按钮强。
func cmdCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	cfgPath := fs.String("config", config.Path(), "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ok := true
	mark := func(good bool, format string, a ...any) {
		sign := "✓"
		if !good {
			sign = "✗"
			ok = false
		}
		fmt.Printf("  %s %s\n", sign, fmt.Sprintf(format, a...))
	}

	fmt.Println("配置")
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		mark(false, "读取 %s: %v", *cfgPath, err)
		return fmt.Errorf("配置不可用")
	}
	mark(true, "%s（agentId=%s, portal=%s, sshMode=%s）", *cfgPath, cfg.AgentID, cfg.Portal, cfg.SSHMode)

	fmt.Println("本机")
	mark(true, "主机名 %s", hostname())
	if cfg.Native() {
		if _, err := os.Stat(cfg.SSHKeyPath); err != nil {
			mark(false, "私钥不存在: %s（先跑 intranet-agent keygen）", cfg.SSHKeyPath)
		} else if pub, err := keyfile.DerivePublic(cfg.SSHKeyPath); err != nil {
			mark(false, "私钥不可用: %v", err)
		} else {
			mark(true, "私钥 %s（公钥 %s…）", cfg.SSHKeyPath, shortKey(pub))
		}
	} else {
		if fi, err := os.Stat(cfg.SSHPath); err != nil {
			mark(false, "ssh 不存在: %s（在 agent.json 里改 sshPath）", cfg.SSHPath)
		} else {
			mark(true, "ssh %s（%d 字节）", cfg.SSHPath, fi.Size())
		}
		if _, err := os.Stat(cfg.SSHKeyPath); err != nil {
			mark(false, "私钥不存在: %s（先跑 intranet-agent keygen）", cfg.SSHKeyPath)
		} else {
			mark(true, "私钥 %s", cfg.SSHKeyPath)
		}
	}
	if cfg.KnownHostsPath == "" {
		fmt.Println("  ! known_hosts 未配置：首次连接会接受并记录 A 的主机密钥（TOFU）")
	} else if fi, err := os.Stat(cfg.KnownHostsPath); err == nil {
		mark(true, "known_hosts %s（%d 字节）", cfg.KnownHostsPath, fi.Size())
	} else {
		fmt.Printf("  ! known_hosts 尚不存在（%s）：首次连接按 TOFU 写入\n", cfg.KnownHostsPath)
	}

	fmt.Println("门户")
	client := portal.New(cfg.Portal, cfg.AccessClientID, cfg.AccessClientSecret, cfg.AgentToken)
	client.AgentID = cfg.AgentID
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	desired, err := client.Desired(ctx, 0, 0)
	if err != nil {
		mark(false, "拉取期望状态失败: %v", err)
		fmt.Printf("\n结论：%s\n", failText(ok))
		return fmt.Errorf("诊断失败")
	}
	mark(true, "期望状态 revision=%d，下发 %d 个站点", desired.Revision, len(desired.Sites))
	mark(desired.Uplink.Host != "", "上行目标 %s@%s:%d（%d 个 host key）",
		desired.Uplink.User, desired.Uplink.Host, desired.Uplink.Port, len(desired.Uplink.HostKeys))

	for _, s := range desired.Sites {
		fmt.Printf("    - %-10s 127.0.0.1:%d -> %s\n", s.Slug, s.LocalPort, s.Target)
	}

	if cfg.KnownHostsPath == "" {
		if cfg.Native() {
			mark(false, "native 模式未配置 known_hosts 路径")
		}
	} else if err := sshtunnel.WriteKnownHosts(cfg.KnownHostsPath, desired.Uplink.Host, desired.Uplink.Port, desired.Uplink.HostKeys); err != nil {
		mark(false, "写入 known_hosts 失败: %v", err)
	} else if len(desired.Uplink.HostKeys) > 0 {
		mark(true, "已用门户下发的 host key 更新 known_hosts")
	}

	// 真连一次：认证 + 在 A 上申请随机端口（验证转发权限），而不是只看文件存在。
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelProbe()
	if err := sshtunnel.Probe(probeCtx, specForCheck(cfg, desired.Uplink)); err != nil {
		mark(false, "SSH 探测失败: %v", err)
	} else if cfg.Native() {
		mark(true, "SSH 认证与端口转发权限正常")
	} else {
		mark(true, "ssh.exe 存在（external 模式未做认证探测）")
	}

	fmt.Printf("\n结论：%s\n", failText(ok))
	if !ok {
		return fmt.Errorf("诊断未全部通过")
	}
	return nil
}

func cmdStatus(args []string) error {
	// M2 的 status 与 check 输出一致：真正的实时状态在门户的导航页上。
	return cmdCheck(args)
}

func failText(ok bool) string {
	if ok {
		return "全部通过"
	}
	return "有项目未通过（见上面的 ✗）"
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "?"
	}
	return h
}

// specForCheck 让 check 也能复用 ssh 参数拼装逻辑（打印出来方便排查）。
func specForCheck(cfg *config.Config, u portal.Uplink) sshtunnel.Spec {
	return sshtunnel.Spec{
		Uplink:         sshtunnel.Uplink{User: u.User, Host: u.Host, Port: u.Port},
		Mode:           cfg.SSHMode,
		SSHPath:        cfg.SSHPath,
		KeyPath:        cfg.SSHKeyPath,
		KnownHostsPath: cfg.KnownHostsPath,
	}
}

func shortKey(pub string) string {
	pub = strings.TrimSpace(pub)
	if len(pub) <= 24 {
		return pub
	}
	return pub[:24]
}

// cmdRollback 把 agent.prev.exe 换回来。CLI 场景下需要手工重启服务。
func cmdRollback(args []string) error {
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	cfgPath := fs.String("config", config.Path(), "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_ = cfgPath

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := update.ManualRollback(update.Options{DataDir: filepath.Dir(exe), CurrentExe: exe}); err != nil {
		if errors.Is(err, update.ErrNeedRestart) {
			fmt.Println("已回滚到上一个版本，请重启服务：")
			fmt.Println("  sc stop intranet-agent && sc start intranet-agent")
			return nil
		}
		return err
	}
	fmt.Println("当前已是唯一版本，无需回滚")
	return nil
}

// cmdLogs 打印/跟踪本地日志文件。
func cmdLogs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	cfgPath := fs.String("config", config.Path(), "配置文件路径")
	lines := fs.Int("n", 50, "打印最后 N 行")
	follow := fs.Bool("f", false, "持续跟踪（Ctrl+C 退出）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	path := filepath.Join(filepath.Dir(*cfgPath), "logs", "agent.log")
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读取 %s 失败: %w", path, err)
	}
	all := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if *lines > 0 && len(all) > *lines {
		all = all[len(all)-*lines:]
	}
	fmt.Println(strings.Join(all, "\n"))

	if !*follow {
		return nil
	}

	// 轮询式 follow：够用且不引入任何依赖
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	buf := make([]byte, 4096)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			_, _ = os.Stdout.Write(buf[:n])
		}
		if err != nil {
			time.Sleep(300 * time.Millisecond)
		}
	}
}
