//go:build !windows

package main

import "errors"

func cmdInstall([]string) error {
	return errors.New("Windows 服务安装仅在 Windows 上可用")
}

func cmdUninstall([]string) error {
	return errors.New("Windows 服务卸载仅在 Windows 上可用")
}
