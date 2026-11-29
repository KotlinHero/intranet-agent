//go:build windows

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/KotlinHero/intranet-agent/internal/config"
	"github.com/KotlinHero/intranet-agent/internal/service"
)

// winService 是 installer.Service 的 Windows 实现。
type winService struct{}

// Installed 判断服务是否已注册（不需要管理员权限即可查询）。
func (winService) Installed() (bool, error) {
	m, err := mgr.Connect()
	if err != nil {
		return false, fmt.Errorf("连接服务管理器失败（需要管理员权限）: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(service.Name)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return false, nil
		}
		return false, err
	}
	s.Close()
	return true, nil
}

// Stop 停止服务并等到真正停下（更新 exe 前必须先停，否则文件被占用）。
func (winService) Stop() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("连接服务管理器失败（需要管理员权限）: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(service.Name)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return nil
		}
		return err
	}
	defer s.Close()

	st, err := s.Query()
	if err != nil || st.State == svc.Stopped {
		return nil
	}
	if _, err := s.Control(svc.Stop); err != nil {
		return err
	}
	return waitStopped(s)
}

// Ensure 保证服务存在且在运行：不存在则创建（自动启动 + 崩溃恢复），已存在则重启。
func (winService) Ensure(exe, cfgPath string) (bool, error) {
	m, err := mgr.Connect()
	if err != nil {
		return false, fmt.Errorf("连接服务管理器失败（需要管理员权限）: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(service.Name)
	created := false
	if err != nil {
		if !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return false, fmt.Errorf("打开服务失败: %w", err)
		}
		s, err = m.CreateService(service.Name, exe, mgr.Config{
			DisplayName: service.DisplayName,
			Description: "内网站点隧道 agent：按门户下发的站点维持 ssh -R 隧道",
			StartType:   mgr.StartAutomatic,
		}, "run", "--config", cfgPath)
		if err != nil {
			return false, fmt.Errorf("创建服务失败: %w", err)
		}
		created = true
	}
	defer s.Close()

	if created {
		// 崩溃/更新退出后由 SCM 自动拉起；更新流程正是靠这个在替换 exe 后重启。
		if err := s.SetRecoveryActions(recoveryActions(), 86400); err != nil {
			fmt.Printf("警告：设置恢复策略失败（更新后不会自动拉起）: %v\n", err)
		}
	} else if err := s.UpdateConfig(mgr.Config{
		// 修好“旧安装把服务指到下载目录”的情况：一律改回数据目录里的副本。
		BinaryPathName: syscall.EscapeArg(exe) + " run --config " + syscall.EscapeArg(cfgPath),
		StartType:      mgr.StartAutomatic,
	}); err != nil {
		fmt.Printf("警告：更新服务启动路径失败（继续用原来的）: %v\n", err)
	}

	// 已存在的服务先停再起：换过 exe 或配置后必须重启才生效。
	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		_, _ = s.Control(svc.Stop)
		if err := waitStopped(s); err != nil {
			return created, err
		}
	}
	if err := s.Start(); err != nil {
		return created, fmt.Errorf("启动服务失败: %w", err)
	}
	return created, nil
}

// State 返回服务当前状态名（RUNNING / STOPPED / …）。
func (winService) State() (string, error) {
	m, err := mgr.Connect()
	if err != nil {
		return "", err
	}
	defer m.Disconnect()

	s, err := m.OpenService(service.Name)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return "NOT_INSTALLED", nil
		}
		return "", err
	}
	defer s.Close()

	st, err := s.Query()
	if err != nil {
		return "", err
	}
	return stateName(st.State), nil
}

func recoveryActions() []mgr.RecoveryAction {
	return []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 15 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
	}
}

func waitStopped(s *mgr.Service) error {
	for i := 0; i < 20; i++ {
		st, err := s.Query()
		if err != nil {
			return err
		}
		if st.State == svc.Stopped {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errors.New("等待服务停止超时")
}

func stateName(s svc.State) string {
	switch s {
	case svc.Stopped:
		return "STOPPED"
	case svc.StartPending:
		return "START_PENDING"
	case svc.StopPending:
		return "STOP_PENDING"
	case svc.Running:
		return "RUNNING"
	case svc.ContinuePending:
		return "CONTINUE_PENDING"
	case svc.PausePending:
		return "PAUSE_PENDING"
	case svc.Paused:
		return "PAUSED"
	default:
		return fmt.Sprintf("STATE_%d", s)
	}
}

// cmdInstall 注册并启动 Windows 服务。需要管理员权限。
// 手工分步安装用；一步到位请直接跑 setup。
func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	cfgPath := fs.String("config", config.Path(), "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if _, err := config.Load(*cfgPath); err != nil {
		return fmt.Errorf("先运行 init（%w）", err)
	}

	ws := winService{}
	installed, err := ws.Installed()
	if err != nil {
		return err
	}
	if installed {
		return errors.New("服务已存在，先执行 uninstall（想一步到位请用 setup）")
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if _, err := ws.Ensure(exe, *cfgPath); err != nil {
		return err
	}

	fmt.Printf("服务 %s 已安装并启动\n  可执行文件: %s\n  配置: %s\n", service.Name, exe, *cfgPath)
	fmt.Println("查看状态: sc query " + service.Name)
	return nil
}

// cmdUninstall 停止并删除服务。
func cmdUninstall(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}

	ws := winService{}
	if err := ws.Stop(); err != nil {
		return err
	}

	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("连接服务管理器失败（需要管理员权限）: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(service.Name)
	if err != nil {
		return fmt.Errorf("服务不存在: %w", err)
	}
	defer s.Close()
	if err := s.Delete(); err != nil {
		return fmt.Errorf("删除服务失败: %w", err)
	}
	fmt.Printf("服务 %s 已删除\n", service.Name)
	return nil
}
