package browserdl

import (
	"encoding/json"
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

	MsgSupportVersion       = "support_websocket_server_version"
	MsgSupportHOUPVersion   = "support_websocket_houp_server_version"
	MsgSupportNCEEasyGetVer = "support_websocket_nceeasyget_server_version"
	MsgICSLiteCommonVersion = "icslite_common_websocket_server_version"
	MsgSupportDefaultDir    = "support_default_dir"
	MsgSupportNewDir        = "support_new_dir"
	MsgSupportChooseDir     = "support_choose_dir"
	MsgSupportRepeatTask    = "support_repeat_task"
	MsgSupportDL            = "support_dl"
	MsgICSLiteCommonDL      = "icslite_common_dl"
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

// WSMessage 对应 ICSLite RequestWebsocketMsgDto 报文。
// 标准帧为 {"type":"...","message":"..."}；Payload/Data/Dir/Path/Tasks 仅作为
// 旧版客户端在 message 为空时的兼容回退，不再出现在标准线上报文中。
type WSMessage struct {
	Type    string `json:"type"`
	Message string `json:"message"`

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

// UnmarshalJSON 兼容浏览器与云端离线队列同时使用 fileName / filename 两种键名，
// 保证 {"filename":"a.zip"} 也能干净地填充 FileName。
func (t *TaskDTO) UnmarshalJSON(data []byte) error {
	type taskDTOAlias TaskDTO
	aux := struct {
		*taskDTOAlias
		LowerFileName *string `json:"filename"`
	}{
		taskDTOAlias: (*taskDTOAlias)(t),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if strings.TrimSpace(t.FileName) == "" && aux.LowerFileName != nil {
		t.FileName = *aux.LowerFileName
	}
	return nil
}

// WSResponse 对应 ICSLite WebsocketMessageDto 报文。
// 线上 JSON 仅包含 {"type":"...","message":"..."} 两个字符串字段。
type WSResponse struct {
	Type    string `json:"type"`
	Message string `json:"message"`

	// Deprecated: 仅为兼容历史调用方保留，序列化时不会输出；
	// 新协议不再携带 code / data。
	Code int         `json:"-"`
	Data interface{} `json:"-"`
}

// IsAllowedOrigin 严格校验 Origin Host 是否在官方白名单或用户自定义白名单内。
// 空/空白 Origin（非浏览器直连、伪造请求）一律拒绝。
func IsAllowedOrigin(origin string, customHosts []string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	if defaultAllowedOriginHosts[host] {
		return true
	}
	for _, ch := range customHosts {
		if customOriginHost(ch) == host {
			return true
		}
	}
	return false
}

// customOriginHost 将自定义 Origin 配置（主机名或完整 URL）归一化为小写主机名。
func customOriginHost(entry string) string {
	s := strings.TrimSpace(entry)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// IsAllowedDownloadURL 校验下发的下载直链仅限受信任的华为 HTTPS 下载域名
func IsAllowedDownloadURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	if u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return allowedDownloadHosts[host]
}

// redactURLForLog 返回可安全写入日志的 URL：移除 userinfo、查询串与片段，
// 避免文档下载签名参数或凭据落盘；无法解析时返回安全占位。
func redactURLForLog(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// clipForLog 截断由外部输入决定长度的日志字段，避免超长报文淹没日志。
func clipForLog(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "...(truncated)"
}

// isAbsoluteOfferingDir 判断 offeringDir 是否为绝对路径或带盘符路径（跨平台检测）。
func isAbsoluteOfferingDir(s string) bool {
	if filepath.IsAbs(s) || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "\\") {
		return true
	}
	if len(s) >= 2 && s[1] == ':' {
		c := s[0]
		if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') {
			return true
		}
	}
	return false
}

// SanitizeOfferingDir 清洗浏览器传入的相对子目录，彻底防路径穿越。
// 先剥离非法文件名字符并替换空白，再拦截任何 . / .. / 全点号 / Windows 尾随点空格穿越段。
func SanitizeOfferingDir(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if isAbsoluteOfferingDir(s) {
		return "", fmt.Errorf("禁止绝对路径或盘符: %s", raw)
	}
	norm := strings.ReplaceAll(s, "\\", "/")
	parts := strings.Split(norm, "/")
	var safe []string
	for _, p := range parts {
		origTrim := strings.TrimSpace(p)
		if origTrim == "" {
			continue
		}
		if origTrim == ".." || strings.TrimRight(origTrim, " .") == ".." {
			return "", fmt.Errorf("检测到非法路径穿越段: %s", raw)
		}
		cleaned := strings.Map(func(r rune) rune {
			switch r {
			case ' ', '\t':
				return '_'
			case '*', '?', '"', '<', '>', '|', ':':
				return -1
			default:
				return r
			}
		}, origTrim)
		cleaned = strings.TrimRight(cleaned, " .")
		if cleaned == "" {
			// 若原始段为单点 "." 忽略；若含多个点（如 "..*" 或 "..."）视为非法穿越段拒绝
			if origTrim == "." {
				continue
			}
			return "", fmt.Errorf("检测到非法路径段: %s", raw)
		}
		if cleaned == "." || cleaned == ".." || strings.Trim(cleaned, ".") == "" {
			return "", fmt.Errorf("检测到非法路径穿越段: %s", raw)
		}
		safe = append(safe, cleaned)
	}
	return filepath.Join(safe...), nil
}
