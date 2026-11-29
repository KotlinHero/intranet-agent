// Package installer 把"在这台机器上装好 agent"收敛成一次可重入的操作。
//
// 为什么要单独一个包：`keygen` / `init` / `install` 三个子命令各自都是"不存在时
// 才成立"的语义，凑起来跑第二次就报错。而双击 exe 的用户会重跑（改密码、修配置、
// 升级版本），所以安装这条路径必须幂等，且每一步都能单独测。
package installer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/KotlinHero/intranet-agent/internal/config"
	"github.com/KotlinHero/intranet-agent/internal/identity"
	"github.com/KotlinHero/intranet-agent/internal/keyfile"
)

// ExeName 是复制到数据目录后的文件名。服务注册的就是这个路径，
// 自动更新也以 exe 所在目录为 DataDir —— 所以绝不能让服务指向"下载"目录。
const ExeName = "intranet-agent.exe"

// steps 是安装流程的步数（[1/5] 那个 5）。
const steps = 5

// Service 是安装流程需要的 Windows 服务操作。抽成接口是为了让状态矩阵能单测。
type Service interface {
	Installed() (bool, error)
	Stop() error
	// Ensure 保证服务存在并在运行：不存在则创建（自动启动 + 崩溃恢复），
	// 已存在则重启。created 表示这次是新创建的吗。
	Ensure(exe, cfgPath string) (created bool, err error)
	State() (string, error)
}

// Options 是一次安装的全部输入。
type Options struct {
	Dir        string                                                        // 数据目录（默认 %ProgramData%\intranet-agent）
	ExePath    string                                                        // 当前正在运行的 exe
	Portal     string                                                        // 门户地址
	AgentToken string                                                        // X-Agent-Token；空表示沿用配置里的旧值
	Force      bool                                                          // 重新生成密钥（旧公钥作废，需要重新登记）
	Out        io.Writer                                                     // 过程输出，nil = 丢弃
	Svc        Service                                                       // 必填
	Probe      func(ctx context.Context, cfg *config.Config) (string, error) // nil = 跳过诊断
	AgentID    func() (string, error)                                        // 测试注入；nil = identity.ID
}

// Report 是安装结果，用来打印收尾信息。
type Report struct {
	AgentID        string
	ExePath        string
	KeyCreated     bool
	ConfigChanged  bool
	ProbeSummary   string
	ProbeErr       error
	ServiceCreated bool
	ServiceState   string
}

// Merge 把本次输入合并到已有配置：机器相关的字段（agentId / sshMode / 密钥路径）
// 一律保留，只有门户地址与令牌以本次输入为准。token 为空时沿用旧值，这样
// "只想改门户地址"的重跑不会把令牌抹掉。
func Merge(cur *config.Config, in Options, agentID string) *config.Config {
	cfg := &config.Config{}
	if cur != nil {
		*cfg = *cur
	}
	cfg.Portal = strings.TrimRight(strings.TrimSpace(in.Portal), "/")
	if t := strings.TrimSpace(in.AgentToken); t != "" {
		cfg.AgentToken = t
	}
	if cfg.AgentID == "" {
		cfg.AgentID = agentID
	}
	if cfg.SSHMode == "" {
		cfg.SSHMode = config.SSHModeNative
	}
	dir := in.Dir
	if dir == "" {
		dir = config.DefaultDir()
	}
	if strings.TrimSpace(cfg.SSHKeyPath) == "" {
		cfg.SSHKeyPath = filepath.Join(dir, "id_ed25519")
	}
	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}

	cfgPath := filepath.Join(dir, config.FileName)
	cfg.ApplyDefaults(cfgPath)
	return cfg
}

// Run 执行安装。所有步骤都幂等：重复执行只会更新变化的部分。
func Run(ctx context.Context, o Options) (*Report, error) {
	out := o.Out
	if out == nil {
		out = io.Discard
	}
	if o.Svc == nil {
		return nil, errors.New("installer: 缺少 Service 实现")
	}
	dir := o.Dir
	if dir == "" {
		dir = config.DefaultDir()
	}
	cfgPath := filepath.Join(dir, config.FileName)
	keyPath := filepath.Join(dir, "id_ed25519")
	targetExe := filepath.Join(dir, ExeName)

	agentIDFn := o.AgentID
	if agentIDFn == nil {
		agentIDFn = identity.ID
	}
	agentID, err := agentIDFn()
	if err != nil {
		return nil, fmt.Errorf("无法派生 agentId: %w", err)
	}

	rep := &Report{AgentID: agentID, ExePath: targetExe}

	step := func(n int, format string, a ...any) {
		fmt.Fprintf(out, "[%d/%d] %s ... ", n, steps, fmt.Sprintf(format, a...))
	}
	ok := func(format string, a ...any) {
		fmt.Fprintf(out, "✓ %s\n", fmt.Sprintf(format, a...))
	}
	fail := func(format string, a ...any) {
		fmt.Fprintf(out, "✗ %s\n", fmt.Sprintf(format, a...))
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建数据目录 %s 失败: %w", dir, err)
	}

	// [1/5] 密钥
	step(1, "生成 ed25519 密钥")
	if _, statErr := os.Stat(keyPath); statErr == nil && !o.Force {
		ok("%s（已存在，保留）", keyPath)
	} else {
		if o.Force {
			_ = os.Remove(keyPath)
			_ = os.Remove(keyPath + ".pub")
		}
		pub, genErr := keyfile.Generate(keyPath)
		if genErr != nil {
			fail("%v", genErr)
			return nil, genErr
		}
		rep.KeyCreated = true
		ok("%s（%s…）", keyPath, shortKey(pub))
	}

	// [2/5] 程序就位：服务必须从数据目录运行，否则用户清掉下载目录服务就没了。
	step(2, "复制程序到数据目录")
	if same, _ := sameFile(o.ExePath, targetExe); same {
		ok("已在此目录运行（%s）", targetExe)
	} else {
		if installed, instErr := o.Svc.Installed(); instErr == nil && installed {
			// 正在被服务占用的 exe 无法覆盖，先停。
			fmt.Fprintf(out, "（停止旧服务） ")
			if stopErr := o.Svc.Stop(); stopErr != nil {
				fail("停止旧服务失败: %v", stopErr)
				return nil, stopErr
			}
		}
		if copyErr := copyExe(o.ExePath, targetExe); copyErr != nil {
			fail("%v", copyErr)
			return nil, copyErr
		}
		ok("%s", targetExe)
	}

	// [3/5] 配置
	step(3, "写入 agent.json")
	cur, loadErr := config.Load(cfgPath)
	if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
		// 配置坏了也要能修：继续按"没有旧配置"处理，下面的 Save 会覆盖它。
		fmt.Fprintf(out, "（旧配置无法解析：%v） ", loadErr)
		cur = nil
	}
	cfg := Merge(cur, o, agentID)
	if err := cfg.Validate(); err != nil {
		fail("%v", err)
		return nil, err
	}
	if cur == nil || *cur != *cfg {
		rep.ConfigChanged = true
	}
	if err := cfg.Save(cfgPath); err != nil {
		fail("%v", err)
		return nil, err
	}
	ok("agentId=%s  portal=%s  sshMode=%s", cfg.AgentID, cfg.Portal, cfg.SSHMode)

	// [4/5] 诊断：失败不阻塞安装（门户暂时不可达时也该把服务装好，等它自己重连）。
	step(4, "连接门户（诊断）")
	if o.Probe == nil {
		ok("跳过（--skip-probe）")
	} else {
		summary, probeErr := o.Probe(ctx, cfg)
		if probeErr != nil {
			rep.ProbeErr = probeErr
			fmt.Fprintf(out, "! %v（不影响安装，服务起来后会持续重试）\n", probeErr)
		} else {
			rep.ProbeSummary = summary
			ok("%s", summary)
		}
	}

	// [5/5] 服务
	step(5, "安装并启动 Windows 服务")
	created, ensureErr := o.Svc.Ensure(targetExe, cfgPath)
	if ensureErr != nil {
		fail("%v", ensureErr)
		return rep, ensureErr
	}
	rep.ServiceCreated = created
	if state, stateErr := o.Svc.State(); stateErr == nil {
		rep.ServiceState = state
	}
	ok("%s=%s", "intranet-agent", firstNonEmpty(rep.ServiceState, "已启动"))

	return rep, nil
}

func shortKey(pub string) string {
	pub = strings.TrimSpace(pub)
	if len(pub) <= 24 {
		return pub
	}
	return pub[:24]
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// sameFile 判断两个路径是否指向同一个文件。
func sameFile(a, b string) (bool, error) {
	if strings.TrimSpace(a) == "" {
		return false, nil
	}
	fa, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false, nil // 目标不存在 = 需要复制
	}
	return os.SameFile(fa, fb), nil
}

// copyExe 原子复制（同目录临时文件 + rename），避免半截 exe 被服务拉起。
func copyExe(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("打开 %s 失败: %w", src, err)
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".agent-exe-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return fmt.Errorf("复制到 %s 失败: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return fmt.Errorf("覆盖 %s 失败（服务是否还在运行？）: %w", dst, err)
	}
	return nil
}
