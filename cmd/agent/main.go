// agent 是内网站点机上的常驻程序。
//
// 它不做界面、不存站点清单，只做一件事：把门户下发的期望状态收敛成
// 一组 ssh -R 远程转发（默认进程内实现），并上报状态。子命令见 README。
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/crypto/ssh"

	"github.com/KotlinHero/intranet-agent/internal/config"
	"github.com/KotlinHero/intranet-agent/internal/identity"
	"github.com/KotlinHero/intranet-agent/internal/keyfile"
	"github.com/KotlinHero/intranet-agent/internal/logging"
	"github.com/KotlinHero/intranet-agent/internal/runner"
	"github.com/KotlinHero/intranet-agent/internal/service"
	"github.com/KotlinHero/intranet-agent/internal/update"
)

// version 由 -ldflags "-X main.version=..." 注入。
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "version", "-v", "--version":
		fmt.Println(version)
	case "keygen":
		err = cmdKeygen(os.Args[2:])
	case "init":
		err = cmdInit(os.Args[2:])
	case "run":
		err = cmdRun(os.Args[2:])
	case "check":
		err = cmdCheck(os.Args[2:])
	case "status":
		err = cmdStatus(os.Args[2:])
	case "install":
		err = cmdInstall(os.Args[2:])
	case "uninstall":
		err = cmdUninstall(os.Args[2:])
	case "rollback":
		err = cmdRollback(os.Args[2:])
	case "logs":
		err = cmdLogs(os.Args[2:])
	case "help", "-h", "--help":
		usage()
	default:
		err = fmt.Errorf("未知子命令: %q", os.Args[1])
	}

	if err != nil {
		if errors.Is(err, update.ErrNeedRestart) {
			// 更新/回滚已完成：退出码 2，由 SCM 恢复策略用新 exe 拉起
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, "错误:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `intranet-agent —— 内网站点隧道 agent

用法:
  intranet-agent version
  intranet-agent keygen   [--out 路径]
  intranet-agent init     --portal URL [--agent-token T] [--ssh-mode native|external] [--ssh-path 路径] [--known-hosts 路径] [--dir 目录]
  intranet-agent run      （前台运行；服务模式下由 SCM 调用）
  intranet-agent check | status | install | uninstall | logs | rollback   （M2）

agent.json 默认路径: `+config.Path()+`
`)
}

// cmdKeygen 生成 ed25519 密钥，私钥写文件（OpenSSH 格式），公钥打印到 stdout。
// 公钥直接贴到 A 上 tunnel 账号的 authorized_keys —— M2 起改为 agent 自动上报给门户。
func cmdKeygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	out := fs.String("out", filepath.Join(config.DefaultDir(), "id_ed25519"), "私钥输出路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if _, err := os.Stat(*out); err == nil {
		return fmt.Errorf("%s 已存在，先备份再删除", *out)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o700); err != nil {
		return err
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}

	// OpenSSH 私钥格式：Win7 上 Git Bash 的 ssh.exe 能直接读。
	block, err := ssh.MarshalPrivateKey(priv, "intranet-agent")
	if err != nil {
		return fmt.Errorf("序列化私钥失败: %w", err)
	}
	if err := os.WriteFile(*out, pem.EncodeToMemory(block), 0o600); err != nil {
		return err
	}

	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return err
	}
	authorized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	fmt.Printf("私钥: %s\n\n公钥（登记时由 agent 自动上报，不需要手工粘贴）：\n\n%s\n\n", *out, authorized)
	if err := keyfile.WritePublic(*out); err != nil {
		fmt.Printf("警告: 写 %s.pub 失败（不影响私钥）: %v\n", *out, err)
	}
	return nil
}

// cmdInit 生成 agent.json。agentId 缺省由物理机派生（MachineGuid）。
func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	portalURL := fs.String("portal", "", "门户地址，例如 https://intranet.example.com")
	clientID := fs.String("client-id", "", "已废弃：Cloudflare Access Service Token 的 Client ID")
	clientSecret := fs.String("client-secret", "", "已废弃：Cloudflare Access Service Token 的 Secret")
	agentToken := fs.String("agent-token", "", "X-Agent-Token（可选，纵深防御）")
	sshMode := fs.String("ssh-mode", config.SSHModeNative, "隧道实现：native（进程内，默认）| external（ssh.exe）")
	sshPath := fs.String("ssh-path", "", "external 模式的 ssh.exe 路径，例如 C:\\Program Files\\Git\\usr\\bin\\ssh.exe")
	knownHosts := fs.String("known-hosts", "", "known_hosts 路径（native 默认 <dir>\\known_hosts）")
	keyPath := fs.String("key-path", "", "私钥路径（默认 <dir>\\id_ed25519）")
	dir := fs.String("dir", config.DefaultDir(), "数据目录")
	force := fs.Bool("force", false, "覆盖已存在的配置")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *portalURL == "" {
		return errors.New("必须提供 --portal")
	}

	cfgPath := filepath.Join(*dir, config.FileName)
	if _, err := os.Stat(cfgPath); err == nil && !*force {
		return fmt.Errorf("%s 已存在（加 --force 覆盖）", cfgPath)
	}
	if *keyPath == "" {
		*keyPath = filepath.Join(*dir, "id_ed25519")
	}

	id, err := identity.ID()
	if err != nil {
		return fmt.Errorf("无法派生 agentId: %w", err)
	}

	c := &config.Config{
		Portal:             strings.TrimRight(*portalURL, "/"),
		AccessClientID:     *clientID,
		AccessClientSecret: *clientSecret,
		AgentToken:         *agentToken,
		AgentID:            id,
		SSHMode:            *sshMode,
		SSHPath:            *sshPath,
		KnownHostsPath:     *knownHosts,
		SSHKeyPath:         *keyPath,
		LogLevel:           "info",
	}
	if c.SSHMode == config.SSHModeExternal && c.SSHPath == "" {
		c.SSHPath = `C:\Program Files\Git\usr\bin\ssh.exe`
	}
	c.ApplyDefaults(cfgPath)
	if err := c.Validate(); err != nil {
		return err
	}
	if err := c.Save(cfgPath); err != nil {
		return err
	}

	fmt.Printf("已写入 %s\n  agentId: %s（主机 %s）\n  portal : %s\n  sshMode: %s\n  known_hosts: %s\n",
		cfgPath, c.AgentID, identity.Label(), c.Portal, c.SSHMode, c.KnownHostsPath)
	if c.SSHMode == config.SSHModeExternal {
		fmt.Printf("  ssh    : %s\n", c.SSHPath)
	}
	fmt.Println("\n下一步: intranet-agent check（诊断连通性）")
	return nil
}

// cmdRun 前台运行 / 服务模式运行。M2 在这里接上调和循环。
func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cfgPath := fs.String("config", config.Path(), "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// 先处理"上次更新留下的现场"，再加载配置。
	// 顺序很重要：新版本如果连配置都解析不了，也要能被计一次失败并最终回滚。
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	reconcileErr := update.ReconcileOnStart(update.Options{
		DataDir: filepath.Dir(exe), CurrentExe: exe, Version: version,
	})

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	dataDir := filepath.Dir(*cfgPath)
	logger, closer, err := logging.NewFile(logging.Parse(cfg.LogLevel),
		filepath.Join(dataDir, "logs", "agent.log"), 5<<20)
	if err != nil {
		return fmt.Errorf("打开日志文件失败: %w", err)
	}
	defer closer.Close()

	switch {
	case errors.Is(reconcileErr, update.ErrNeedRestart):
		logger.Warn("更新未生效，已回滚，等待重启")
		return reconcileErr
	case reconcileErr != nil:
		logger.Warn("处理上次更新状态失败", "err", reconcileErr)
	}

	run := func(ctx context.Context) error {
		return runner.Run(ctx, runner.Options{
			Config:     cfg,
			Version:    version,
			Log:        logger,
			CurrentExe: exe,
		})
	}

	if service.IsWindowsService() {
		return service.Run(run)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx)
}
