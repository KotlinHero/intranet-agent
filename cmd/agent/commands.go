package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/KotlinHero/intranet-agent/internal/config"
	"github.com/KotlinHero/intranet-agent/internal/portal"
	"github.com/KotlinHero/intranet-agent/internal/sshtunnel"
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
	mark(true, "%s（agentId=%s, portal=%s）", *cfgPath, cfg.AgentID, cfg.Portal)

	fmt.Println("本机")
	mark(true, "主机名 %s", hostname())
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
	if cfg.KnownHostsPath == "" {
		fmt.Println("  ! known_hosts 未配置：首次连接会接受并记录 A 的主机密钥（TOFU）")
	} else {
		mark(true, "known_hosts %s", cfg.KnownHostsPath)
	}

	fmt.Println("门户")
	client := portal.New(cfg.Portal, cfg.AccessClientID, cfg.AccessClientSecret, cfg.AgentToken)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	desired, err := client.Desired(ctx, 0, 0)
	if err != nil {
		mark(false, "拉取期望状态失败: %v", err)
		fmt.Printf("\n结论：%s\n", failText(ok))
		return fmt.Errorf("诊断失败")
	}
	mark(true, "期望状态 revision=%d，下发 %d 个站点", desired.Revision, len(desired.Sites))
	mark(desired.Uplink.Host != "", "上行目标 %s@%s:%d",
		desired.Uplink.User, desired.Uplink.Host, desired.Uplink.Port)

	for _, s := range desired.Sites {
		fmt.Printf("    - %-10s 127.0.0.1:%d -> %s\n", s.Slug, s.LocalPort, s.Target)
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
		SSHPath:        cfg.SSHPath,
		KeyPath:        cfg.SSHKeyPath,
		KnownHostsPath: cfg.KnownHostsPath,
	}
}
