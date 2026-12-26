//go:build windows

package browserdl

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const protocolKeyPath = `Software\Classes\HWToolICSLite`

// ProtocolStatus 自定义 URL Protocol 注册状态
type ProtocolStatus struct {
	Supported  bool   `json:"supported"`
	Registered bool   `json:"registered"`
	Command    string `json:"command,omitempty"`
}

// GetProtocolStatus 查询 HKCU\Software\Classes\HWToolICSLite 注册状态
func GetProtocolStatus() ProtocolStatus {
	k, err := registry.OpenKey(registry.CURRENT_USER, protocolKeyPath+`\shell\open\command`, registry.QUERY_VALUE)
	if err != nil {
		return ProtocolStatus{Supported: true, Registered: false}
	}
	defer k.Close()
	cmd, _, err := k.GetStringValue("")
	if err != nil {
		return ProtocolStatus{Supported: true, Registered: false}
	}
	return ProtocolStatus{Supported: true, Registered: strings.TrimSpace(cmd) != "", Command: cmd}
}

// RegisterProtocol 注册 HWToolICSLite:// 自定义协议到当前用户 HKCU（无需管理员权限）
func RegisterProtocol() error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("获取可执行文件路径失败: %w", err)
	}
	root, _, err := registry.CreateKey(registry.CURRENT_USER, protocolKeyPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("创建注册表键失败: %w", err)
	}
	defer root.Close()
	if err := root.SetStringValue("", "URL:HWToolICSLite Launcher"); err != nil {
		return err
	}
	if err := root.SetStringValue("URL Protocol", ""); err != nil {
		return err
	}

	iconKey, _, err := registry.CreateKey(registry.CURRENT_USER, protocolKeyPath+`\DefaultIcon`, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("创建协议图标键失败: %w", err)
	}
	defer iconKey.Close()
	if err := iconKey.SetStringValue("", fmt.Sprintf(`"%s",0`, exePath)); err != nil {
		return err
	}

	cmdKey, _, err := registry.CreateKey(registry.CURRENT_USER, protocolKeyPath+`\shell\open\command`, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("创建协议命令键失败: %w", err)
	}
	defer cmdKey.Close()
	return cmdKey.SetStringValue("", fmt.Sprintf(`"%s" --dl-start "%%1"`, exePath))
}

// UnregisterProtocol 注销 HWToolICSLite:// 协议
func UnregisterProtocol() error {
	_ = registry.DeleteKey(registry.CURRENT_USER, protocolKeyPath+`\shell\open\command`)
	_ = registry.DeleteKey(registry.CURRENT_USER, protocolKeyPath+`\shell\open`)
	_ = registry.DeleteKey(registry.CURRENT_USER, protocolKeyPath+`\shell`)
	_ = registry.DeleteKey(registry.CURRENT_USER, protocolKeyPath+`\DefaultIcon`)
	return registry.DeleteKey(registry.CURRENT_USER, protocolKeyPath)
}
