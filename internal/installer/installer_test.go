package installer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KotlinHero/intranet-agent/internal/config"
)

// fakeService 记录调用顺序，并按需报告"已安装"。
type fakeService struct {
	exists   bool // 服务是否已注册
	stopped  int
	ensured  int
	lastExe  string
	lastCfg  string
	state    string
	failStop error
}

func (f *fakeService) Installed() (bool, error) { return f.exists, nil }

// Stop 只停不删 —— 服务注册仍在，这是替换 exe 时的真实语义。
func (f *fakeService) Stop() error {
	if f.failStop != nil {
		return f.failStop
	}
	f.stopped++
	f.state = "STOPPED"
	return nil
}

func (f *fakeService) Ensure(exe, cfgPath string) (bool, error) {
	f.ensured++
	f.lastExe, f.lastCfg = exe, cfgPath
	created := !f.exists
	f.exists = true
	f.state = "RUNNING"
	return created, nil
}

func (f *fakeService) State() (string, error) { return f.state, nil }

func newHarness(t *testing.T) (dir string, srcExe string) {
	t.Helper()
	dir = t.TempDir()
	srcExe = filepath.Join(dir, "downloads", "intranet-agent.exe")
	if err := os.MkdirAll(filepath.Dir(srcExe), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcExe, []byte("fake-exe-bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, srcExe
}

func fixedID(string) func() (string, error) {
	return func() (string, error) { return "0123abcd", nil }
}

func TestRunFreshInstall(t *testing.T) {
	dir, srcExe := newHarness(t)
	svc := &fakeService{}
	var out bytes.Buffer

	rep, err := Run(context.Background(), Options{
		Dir:        dir,
		ExePath:    srcExe,
		Portal:     "https://intranet.example.com/",
		AgentToken: "tok",
		Out:        &out,
		Svc:        svc,
		AgentID:    fixedID(""),
		Probe: func(context.Context, *config.Config) (string, error) {
			return "revision=7", nil
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !rep.KeyCreated {
		t.Error("首次安装应当生成密钥")
	}
	if !rep.ConfigChanged {
		t.Error("首次安装应当写配置")
	}
	if rep.ProbeSummary != "revision=7" || rep.ProbeErr != nil {
		t.Errorf("probe = %q / %v", rep.ProbeSummary, rep.ProbeErr)
	}
	if !rep.ServiceCreated || rep.ServiceState != "RUNNING" {
		t.Errorf("service = created:%v state:%q", rep.ServiceCreated, rep.ServiceState)
	}
	if rep.AgentID != "0123abcd" {
		t.Errorf("agentId = %q", rep.AgentID)
	}

	// 密钥
	if _, err := os.Stat(filepath.Join(dir, "id_ed25519")); err != nil {
		t.Fatalf("私钥不存在: %v", err)
	}
	// exe 被复制到数据目录
	got, err := os.ReadFile(filepath.Join(dir, ExeName))
	if err != nil {
		t.Fatalf("exe 未复制: %v", err)
	}
	if string(got) != "fake-exe-bytes" {
		t.Errorf("exe 内容不对: %q", got)
	}
	// 服务指向数据目录里的 exe，而不是下载目录
	if svc.lastExe != filepath.Join(dir, ExeName) {
		t.Errorf("服务 exe = %q，应为数据目录里的副本", svc.lastExe)
	}
	// 配置
	cfg, err := config.Load(filepath.Join(dir, config.FileName))
	if err != nil {
		t.Fatalf("配置不可读: %v", err)
	}
	if cfg.Portal != "https://intranet.example.com" {
		t.Errorf("portal = %q（应去掉尾部斜杠）", cfg.Portal)
	}
	if cfg.AgentToken != "tok" || cfg.AgentID != "0123abcd" {
		t.Errorf("cfg = %+v", cfg)
	}
	if cfg.SSHMode != config.SSHModeNative {
		t.Errorf("sshMode = %q", cfg.SSHMode)
	}
	if !strings.Contains(out.String(), "[5/5]") {
		t.Errorf("输出缺少步骤标记:\n%s", out.String())
	}
}

func TestRunIsIdempotent(t *testing.T) {
	dir, srcExe := newHarness(t)
	svc := &fakeService{}
	opts := Options{
		Dir: dir, ExePath: srcExe, Portal: "https://intranet.example.com",
		AgentToken: "tok", Svc: svc, AgentID: fixedID(""),
	}
	if _, err := Run(context.Background(), opts); err != nil {
		t.Fatalf("首次: %v", err)
	}

	rep, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("重跑: %v", err)
	}
	if rep.KeyCreated {
		t.Error("重跑不应重新生成密钥")
	}
	if rep.ConfigChanged {
		t.Error("重跑且参数未变，配置不应被改写")
	}
	if rep.ServiceCreated {
		t.Error("重跑不应重复创建服务")
	}
	if svc.ensured != 2 {
		t.Errorf("Ensure 调用 %d 次，应为 2（服务重启是幂等的一部分）", svc.ensured)
	}
}

func TestRunKeepsTokenWhenEmpty(t *testing.T) {
	dir, srcExe := newHarness(t)
	svc := &fakeService{}
	if _, err := Run(context.Background(), Options{
		Dir: dir, ExePath: srcExe, Portal: "https://old.example.com",
		AgentToken: "old-token", Svc: svc, AgentID: fixedID(""),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := Run(context.Background(), Options{
		Dir: dir, ExePath: srcExe, Portal: "https://new.example.com",
		Svc: svc, AgentID: fixedID(""),
	}); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(filepath.Join(dir, config.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Portal != "https://new.example.com" {
		t.Errorf("portal = %q，应更新", cfg.Portal)
	}
	if cfg.AgentToken != "old-token" {
		t.Errorf("token = %q，空输入时应沿用旧值", cfg.AgentToken)
	}
}

func TestRunForceRegeneratesKey(t *testing.T) {
	dir, srcExe := newHarness(t)
	svc := &fakeService{}
	if _, err := Run(context.Background(), Options{
		Dir: dir, ExePath: srcExe, Portal: "https://intranet.example.com",
		Svc: svc, AgentID: fixedID(""),
	}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "id_ed25519"))
	if err != nil {
		t.Fatal(err)
	}

	rep, err := Run(context.Background(), Options{
		Dir: dir, ExePath: srcExe, Portal: "https://intranet.example.com",
		Force: true, Svc: svc, AgentID: fixedID(""),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.KeyCreated {
		t.Error("--force 应重新生成密钥")
	}
	after, err := os.ReadFile(filepath.Join(dir, "id_ed25519"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before, after) {
		t.Error("--force 后私钥没变")
	}
}

func TestRunStopsServiceBeforeReplacingExe(t *testing.T) {
	dir, srcExe := newHarness(t)
	svc := &fakeService{exists: true, state: "RUNNING"}

	rep, err := Run(context.Background(), Options{
		Dir: dir, ExePath: srcExe, Portal: "https://intranet.example.com",
		Svc: svc, AgentID: fixedID(""),
	})
	if err != nil {
		t.Fatal(err)
	}
	if svc.stopped != 1 {
		t.Errorf("Stop 调用 %d 次，应为 1（否则覆盖不了正在运行的 exe）", svc.stopped)
	}
	if rep.ServiceCreated {
		t.Error("服务已存在时不应报告 created")
	}
}

func TestRunSkipsCopyWhenAlreadyInPlace(t *testing.T) {
	dir, srcExe := newHarness(t)
	svc := &fakeService{exists: true, state: "RUNNING"}

	target := filepath.Join(dir, ExeName)
	if err := os.WriteFile(target, []byte("already-here"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := Run(context.Background(), Options{
		Dir: dir, ExePath: target, Portal: "https://intranet.example.com",
		Svc: svc, AgentID: fixedID(""),
	}); err != nil {
		t.Fatal(err)
	}
	if svc.stopped != 0 {
		t.Errorf("exe 已在目标位置时不应停服务（Stop=%d）", svc.stopped)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "already-here" {
		t.Errorf("目标 exe 被覆盖了: %q", got)
	}
	_ = srcExe
}

func TestRunProbeFailureIsNotFatal(t *testing.T) {
	dir, srcExe := newHarness(t)
	svc := &fakeService{}
	boom := errors.New("dial tcp: 超时")

	rep, err := Run(context.Background(), Options{
		Dir: dir, ExePath: srcExe, Portal: "https://intranet.example.com",
		Svc: svc, AgentID: fixedID(""),
		Probe: func(context.Context, *config.Config) (string, error) { return "", boom },
	})
	if err != nil {
		t.Fatalf("诊断失败不应让安装失败: %v", err)
	}
	if !errors.Is(rep.ProbeErr, boom) {
		t.Errorf("ProbeErr = %v", rep.ProbeErr)
	}
	if svc.ensured != 1 {
		t.Error("诊断失败后仍应安装服务")
	}
}

func TestRunSkipsProbeWhenNil(t *testing.T) {
	dir, srcExe := newHarness(t)
	var out bytes.Buffer
	if _, err := Run(context.Background(), Options{
		Dir: dir, ExePath: srcExe, Portal: "https://intranet.example.com",
		Svc: &fakeService{}, AgentID: fixedID(""), Out: &out,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "跳过") {
		t.Errorf("未打印跳过提示:\n%s", out.String())
	}
}

func TestMergePreservesMachineFields(t *testing.T) {
	cur := &config.Config{
		Portal:         "https://old.example.com",
		AgentID:        "deadbeef",
		AgentToken:     "old",
		SSHMode:        config.SSHModeExternal,
		SSHPath:        `C:\Program Files\Git\usr\bin\ssh.exe`,
		SSHKeyPath:     `D:\keys\id_ed25519`,
		KnownHostsPath: `D:\keys\known_hosts`,
		LogLevel:       "debug",
		UpdateWindow:   "always",
	}
	got := Merge(cur, Options{Dir: t.TempDir(), Portal: "https://new.example.com/"}, "ignored")
	if got.AgentID != "deadbeef" {
		t.Errorf("agentId 被改了: %q", got.AgentID)
	}
	if got.SSHMode != config.SSHModeExternal || got.SSHPath == "" {
		t.Errorf("external 模式被覆盖: %+v", got)
	}
	if got.SSHKeyPath != cur.SSHKeyPath || got.KnownHostsPath != cur.KnownHostsPath {
		t.Errorf("密钥/known_hosts 路径被覆盖: %+v", got)
	}
	if got.LogLevel != "debug" || got.UpdateWindow != "always" {
		t.Errorf("日志/更新窗口被覆盖: %+v", got)
	}
	if got.Portal != "https://new.example.com" {
		t.Errorf("portal = %q", got.Portal)
	}
}

func TestMergeSetsDefaults(t *testing.T) {
	dir := t.TempDir()
	got := Merge(nil, Options{Dir: dir, Portal: "https://intranet.example.com", AgentToken: "t"}, "cafebabe")
	if got.AgentID != "cafebabe" {
		t.Errorf("agentId = %q", got.AgentID)
	}
	if got.SSHMode != config.SSHModeNative {
		t.Errorf("sshMode = %q", got.SSHMode)
	}
	if got.SSHKeyPath != filepath.Join(dir, "id_ed25519") {
		t.Errorf("sshKeyPath = %q", got.SSHKeyPath)
	}
	if got.KnownHostsPath != filepath.Join(dir, "known_hosts") {
		t.Errorf("knownHostsPath = %q", got.KnownHostsPath)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}

func TestRunReplacesBrokenConfig(t *testing.T) {
	dir, srcExe := newHarness(t)
	if err := os.WriteFile(filepath.Join(dir, config.FileName), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := Run(context.Background(), Options{
		Dir: dir, ExePath: srcExe, Portal: "https://intranet.example.com",
		Svc: &fakeService{}, AgentID: fixedID(""),
	})
	if err != nil {
		t.Fatalf("坏配置应被覆盖而不是报错: %v", err)
	}
	if !rep.ConfigChanged {
		t.Error("坏配置被覆盖时应报告 ConfigChanged")
	}
	if _, err := config.Load(filepath.Join(dir, config.FileName)); err != nil {
		t.Errorf("覆盖后的配置仍不可读: %v", err)
	}
}
