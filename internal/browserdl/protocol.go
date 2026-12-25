package browserdl

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

const (
	CompatDefaultAddr = "127.0.0.1:51299"
	CompatWSPath      = "/icslite/websocket/dl/message/processing"
	CompatVersion     = "10000"
	MaxWSMessageSize  = 1024000 // 对齐 ICSLite textBufferSize = 1024000

	MsgSupportVersion          = "support_websocket_server_version"
	MsgSupportHOUPVersion      = "support_websocket_houp_server_version"
	MsgSupportNCEEasyGetVer    = "support_websocket_nceeasyget_server_version"
	MsgICSLiteCommonVersion    = "icslite_common_websocket_server_version"
	MsgSupportDefaultDir       = "support_default_dir"
	MsgSupportNewDir           = "support_new_dir"
	MsgSupportChooseDir        = "support_choose_dir"
	MsgSupportRepeatTask       = "support_repeat_task"
	MsgSupportDL               = "support_dl"
	MsgICSLiteCommonDL         = "icslite_common_dl"
)

var defaultAllowedOriginHosts = map[string]bool{
	"localhost":                 true,
	"127.0.0.1":                 true,
	"support.huawei.com":        true,
	"support.huawei.cn":         true,
	"support.huawei.ru":         true,
	"info.support.huawei.com":   true,
	"info.support.huawei.cn":    true,
	"info.support.huawei.ru":    true,
	"easyget.beta.huawei.com":   true,
	"easyget.beta.huawei.cn":    true,
	"easyget.beta.huawei.ru":    true,
	"netlive.gts.huawei.com":    true,
	"netlive-de.gts.huawei.com": true,
	"netlive-mx.gts.huawei.com": true,
	"netlive-ae.gts.huawei.com": true,
}

var allowedDownloadHosts = map[string]bool{
	"download.huawei.com":      true,
	"download.houp.huawei.com": true,
	"support.huawei.com":       true,
	"houp.huawei.com":          true,
	"s.houp.huawei.com":        true,
}

// WSMessage 对应 ICSLite WebsocketMessageFactory JSON 报文
type WSMessage struct {
	Type    string      `json:"type"`
	Payload interface{} `json:"payload,omitempty"`
	Data    interface{} `json:"data,omitempty"`
	Dir     string      `json:"dir,omitempty"`
	Path    string      `json:"path,omitempty"`
	Tasks   []TaskDTO   `json:"tasks,omitempty"`
}

// TaskDTO 对应 ICSLite 浏览器下载接管任务 DTO
type TaskDTO struct {
	TaskType    string `json:"taskType"`
	FileName    string `json:"fileName"`
	DownloadURL string `json:"downloadUrl"`
	DownloadDir string `json:"downloadDir"`
	Repeated    bool   `json:"repeated"`
	OfferingDir string `json:"offeringDir"`
}

// WSResponse 返回给浏览器页面的统一 JSON 报文
type WSResponse struct {
	Type    string      `json:"type"`
	Code    int         `json:"code"`
	Data    interface{} `json:"data,omitempty"`
	Message string      `json:"message,omitempty"`
}

// IsAllowedOrigin 严格校验 Origin Host 是否在官方白名单或用户自定义白名单内
func IsAllowedOrigin(origin string, customHosts []string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if defaultAllowedOriginHosts[host] {
		return true
	}
	for _, ch := range customHosts {
		if strings.ToLower(strings.TrimSpace(ch)) == host && host != "" {
			return true
		}
	}
	return false
}

// IsAllowedDownloadURL 校验下发的下载直链仅限受信任的华为下载域名
func IsAllowedDownloadURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return allowedDownloadHosts[host]
}

// SanitizeOfferingDir 清洗浏览器传入的相对子目录，彻底防路径穿越
func SanitizeOfferingDir(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if filepath.IsAbs(s) || strings.Contains(s, ":") {
		return "", fmt.Errorf("禁止绝对路径或盘符: %s", raw)
	}
	norm := strings.ReplaceAll(s, "\\", "/")
	parts := strings.Split(norm, "/")
	var safe []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return "", fmt.Errorf("检测到非法路径穿越段: %s", raw)
		}
		for _, bad := range []string{"*", "?", "\"", "<", ">", "|"} {
			p = strings.ReplaceAll(p, bad, "_")
		}
		safe = append(safe, p)
	}
	return filepath.Join(safe...), nil
}
