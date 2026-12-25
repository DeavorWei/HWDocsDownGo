//go:build !windows

package auth

import (
	"os/exec"
	"runtime"
)

// OpenLoginWindow 在非 Windows 平台使用系统浏览器打开官方 Uniportal 登录页
func OpenLoginWindow(loginURL string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", loginURL).Start()
	}
	return exec.Command("xdg-open", loginURL).Start()
}
