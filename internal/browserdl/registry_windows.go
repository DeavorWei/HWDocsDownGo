//go:build windows

package browserdl

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"go.uber.org/zap"
	"golang.org/x/sys/windows/registry"

	"hwdocsdown/internal/logger"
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
	commandKey := protocolKeyPath + `\shell\open\command`
	k, err := registry.OpenKey(registry.CURRENT_USER, commandKey, registry.QUERY_VALUE)
	if err != nil {
		logger.Debug("查询 HWToolICSLite 协议注册状态失败",
			zap.String("registryKey", `HKCU\`+commandKey),
			zap.Bool("notExist", errors.Is(err, registry.ErrNotExist)),
			zap.Error(err),
		)
		return ProtocolStatus{Supported: true, Registered: false}
	}
	defer k.Close()
	cmd, _, err := k.GetStringValue("")
	if err != nil {
		logger.Debug("读取 HWToolICSLite 协议启动命令失败",
			zap.String("registryKey", `HKCU\`+commandKey),
			zap.Bool("notExist", errors.Is(err, registry.ErrNotExist)),
			zap.Error(err),
		)
		return ProtocolStatus{Supported: true, Registered: false}
	}
	return ProtocolStatus{Supported: true, Registered: strings.TrimSpace(cmd) != "", Command: cmd}
}

// RegisterProtocol 注册 HWToolICSLite:// 自定义协议到当前用户 HKCU（无需管理员权限）
func RegisterProtocol() error {
	exePath, err := os.Executable()
	if err != nil {
		logger.Error("注册 HWToolICSLite 协议失败：获取可执行文件路径失败", zap.Error(err))
		return fmt.Errorf("获取可执行文件路径失败: %w", err)
	}
	root, _, err := registry.CreateKey(registry.CURRENT_USER, protocolKeyPath, registry.SET_VALUE)
	if err != nil {
		logger.Error("注册 HWToolICSLite 协议失败：创建注册表键失败",
			zap.String("registryKey", `HKCU\`+protocolKeyPath),
			zap.Error(err),
		)
		return fmt.Errorf("创建注册表键失败: %w", err)
	}
	defer root.Close()
	if err := root.SetStringValue("", "URL:HWToolICSLite Launcher"); err != nil {
		logger.Error("注册 HWToolICSLite 协议失败：写入协议描述失败",
			zap.String("registryKey", `HKCU\`+protocolKeyPath),
			zap.Error(err),
		)
		return err
	}
	if err := root.SetStringValue("URL Protocol", ""); err != nil {
		logger.Error("注册 HWToolICSLite 协议失败：写入 URL Protocol 值失败",
			zap.String("registryKey", `HKCU\`+protocolKeyPath),
			zap.Error(err),
		)
		return err
	}

	iconKey, _, err := registry.CreateKey(registry.CURRENT_USER, protocolKeyPath+`\DefaultIcon`, registry.SET_VALUE)
	if err != nil {
		logger.Error("注册 HWToolICSLite 协议失败：创建协议图标键失败",
			zap.String("registryKey", `HKCU\`+protocolKeyPath+`\DefaultIcon`),
			zap.Error(err),
		)
		return fmt.Errorf("创建协议图标键失败: %w", err)
	}
	defer iconKey.Close()
	if err := iconKey.SetStringValue("", fmt.Sprintf(`"%s",0`, exePath)); err != nil {
		logger.Error("注册 HWToolICSLite 协议失败：写入协议图标失败",
			zap.String("registryKey", `HKCU\`+protocolKeyPath+`\DefaultIcon`),
			zap.Error(err),
		)
		return err
	}

	cmdKey, _, err := registry.CreateKey(registry.CURRENT_USER, protocolKeyPath+`\shell\open\command`, registry.SET_VALUE)
	if err != nil {
		logger.Error("注册 HWToolICSLite 协议失败：创建协议命令键失败",
			zap.String("registryKey", `HKCU\`+protocolKeyPath+`\shell\open\command`),
			zap.Error(err),
		)
		return fmt.Errorf("创建协议命令键失败: %w", err)
	}
	defer cmdKey.Close()
	if err := cmdKey.SetStringValue("", fmt.Sprintf(`"%s" --dl-start "%%1"`, exePath)); err != nil {
		logger.Error("注册 HWToolICSLite 协议失败：写入打开命令失败",
			zap.String("registryKey", `HKCU\`+protocolKeyPath+`\shell\open\command`),
			zap.Error(err),
		)
		return err
	}
	logger.Info("HWToolICSLite 自定义协议注册成功",
		zap.String("registryKey", `HKCU\`+protocolKeyPath),
		zap.String("exePath", exePath),
	)
	return nil
}

// UnregisterProtocol 注销 HWToolICSLite:// 协议
func UnregisterProtocol() error {
	subKeys := []string{
		protocolKeyPath + `\shell\open\command`,
		protocolKeyPath + `\shell\open`,
		protocolKeyPath + `\shell`,
		protocolKeyPath + `\DefaultIcon`,
	}
	cleanupFailures := 0
	for _, key := range subKeys {
		if err := registry.DeleteKey(registry.CURRENT_USER, key); err != nil && !errors.Is(err, registry.ErrNotExist) {
			cleanupFailures++
			logger.Warn("注销 HWToolICSLite 协议时清理子键失败",
				zap.String("registryKey", `HKCU\`+key),
				zap.Error(err),
			)
		}
	}
	if err := registry.DeleteKey(registry.CURRENT_USER, protocolKeyPath); err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			logger.Debug("HWToolICSLite 协议未注册，无需注销", zap.String("registryKey", `HKCU\`+protocolKeyPath))
		} else {
			logger.Error("注销 HWToolICSLite 协议失败：删除主键失败",
				zap.String("registryKey", `HKCU\`+protocolKeyPath),
				zap.Int("subKeyCleanupFailures", cleanupFailures),
				zap.Error(err),
			)
		}
		return err
	}
	logger.Info("HWToolICSLite 自定义协议已注销",
		zap.String("registryKey", `HKCU\`+protocolKeyPath),
		zap.Int("subKeyCleanupFailures", cleanupFailures),
	)
	return nil
}
