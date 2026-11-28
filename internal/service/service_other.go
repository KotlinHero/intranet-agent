//go:build !windows

package service

import (
	"context"
	"errors"
)

// Name 是服务名。
const Name = "intranet-agent"

// DisplayName 是服务显示名。
const DisplayName = "Intranet Site Agent"

// IsWindowsService 在非 Windows 上恒为 false（仅用于本地开发）。
func IsWindowsService() bool { return false }

// Run 在非 Windows 上直接报错。
func Run(func(ctx context.Context) error) error {
	return errors.New("Windows 服务模式仅在 Windows 上可用")
}
