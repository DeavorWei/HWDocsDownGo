//go:build windows

package auth

import (
	"os/exec"
)

// OpenLoginWindow 在 Windows 上使用默认浏览器或 Edge/Chrome 应用窗口打开官方 Uniportal 登录页
func OpenLoginWindow(loginURL string) error {
	// 优先尝试独立应用窗口模式打开 Edge，无 Edge 时回退默认浏览器
	if edgePath, err := exec.LookPath("msedge.exe"); err == nil {
		return exec.Command(edgePath, "--app="+loginURL).Start()
	}
	return exec.Command("cmd", "/c", "start", "", loginURL).Start()
}
