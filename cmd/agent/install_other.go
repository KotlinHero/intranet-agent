//go:build !windows

package main

import "errors"

// winService 在非 Windows 上只是占位，让 setup 逻辑能编译（真机装不了服务）。
type winService struct{}

func (winService) Installed() (bool, error) { return false, nil }
func (winService) Stop() error              { return nil }

func (winService) Ensure(string, string) (bool, error) {
	return false, errors.New("Windows 服务安装仅在 Windows 上可用")
}

func (winService) State() (string, error) { return "NOT_INSTALLED", nil }

func cmdInstall([]string) error {
	return errors.New("Windows 服务安装仅在 Windows 上可用")
}

func cmdUninstall([]string) error {
	return errors.New("Windows 服务卸载仅在 Windows 上可用")
}
