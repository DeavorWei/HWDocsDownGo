//go:build !windows

package browserdl

import "fmt"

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
	return fmt.Errorf("当前操作系统不支持注册 Windows URL Protocol")
}

func UnregisterProtocol() error {
	return nil
}
