//go:build !windows

package browserdl

import (
	"fmt"
	"runtime"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

// ProtocolStatus 自定义 URL Protocol 注册状态
type ProtocolStatus struct {
	Supported  bool   `json:"supported"`
	Registered bool   `json:"registered"`
	Command    string `json:"command,omitempty"`
}

func GetProtocolStatus() ProtocolStatus {
	return ProtocolStatus{Supported: false, Registered: false}
}

func RegisterProtocol() error {
	logger.Warn("当前操作系统不支持注册 HWToolICSLite URL Protocol", zap.String("os", runtime.GOOS))
	return fmt.Errorf("当前操作系统不支持注册 Windows URL Protocol")
}

func UnregisterProtocol() error {
	logger.Debug("当前操作系统不支持注销 HWToolICSLite URL Protocol，跳过", zap.String("os", runtime.GOOS))
	return nil
}
