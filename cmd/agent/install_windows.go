//go:build windows

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/KotlinHero/intranet-agent/internal/config"
	"github.com/KotlinHero/intranet-agent/internal/service"
)

// cmdInstall 注册并启动 Windows 服务。需要管理员权限。
func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	cfgPath := fs.String("config", config.Path(), "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("先运行 init（%w）", err)
	}
	_ = cfg

	exe, err := os.Executable()
	if err != nil {
		return err
	}

	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("连接服务管理器失败（需要管理员权限）: %w", err)
	}
	defer m.Disconnect()

	if s, err := m.OpenService(service.Name); err == nil {
		s.Close()
		return errors.New("服务已存在，先执行 uninstall")
	}

	s, err := m.CreateService(service.Name, exe, mgr.Config{
		DisplayName: service.DisplayName,
		Description: "内网站点隧道 agent：按门户下发的站点维持 ssh -R 隧道",
		StartType:   mgr.StartAutomatic,
	}, "run", "--config", *cfgPath)
	if err != nil {
		return fmt.Errorf("创建服务失败: %w", err)
	}
	defer s.Close()

	// 崩溃/更新退出后由 SCM 自动拉起；更新流程正是靠这个在替换 exe 后重启。
	err = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 15 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
	}, 86400)
	if err != nil {
		fmt.Printf("警告：设置恢复策略失败（更新后不会自动拉起）: %v\n", err)
	}

	if err := s.Start(); err != nil {
		return fmt.Errorf("启动服务失败: %w", err)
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

	if _, err := s.Control(svc.Stop); err == nil {
		// 等服务真正停下
		for i := 0; i < 20; i++ {
			st, err := s.Query()
			if err != nil || st.State == svc.Stopped {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	if err := s.Delete(); err != nil {
		return fmt.Errorf("删除服务失败: %w", err)
	}
	fmt.Printf("服务 %s 已删除\n", service.Name)
	return nil
}
