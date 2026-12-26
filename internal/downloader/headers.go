package downloader

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const maxRedirectHeaderLookback = 6

var (
	reSHA256Hex       = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	reContentRng      = regexp.MustCompile(`/(\d+)`)
	reFullContentRng  = regexp.MustCompile(`(?i)^bytes\s+(\d+)-(\d+)/(\d+)$`)
)

// DownloadErrorInfo 对齐 ICSLite NetWorkHelper / DownloadManangeUtils 错误头信息
type DownloadErrorInfo struct {
	ErrCode            string `json:"errCode"`
	ErrDescZh          string `json:"errDescZh"`
	ErrDescEn          string `json:"errDescEn"`
	RedirectURL        string `json:"redirectUrl"`
	Message            string `json:"message"`
	HasExplicitErrCode bool   `json:"-"`
}

// DownloadHeaderMeta 从最终响应及重定向链中提取的下载元数据
type DownloadHeaderMeta struct {
	ErrInfo       DownloadErrorInfo
	SHA256        string
	FileName      string
	TotalSize     int64
	SupportsRange bool
}

var supportErrorCodeMessages = map[string]string{
	"01":    "磁盘写入或文件完整性校验失败 (错误码 01)",
	"99":    "下载网络异常或连接中断 (错误码 99)",
	"107":   "HOUP 会话未登录或已失效，请重新登录",
	"400":   "下载请求参数异常 (HTTP 400)",
	"401":   "需要华为账号登录权限 (HTTP 401)",
	"403":   "当前账号无权访问该资源 (HTTP 403)",
	"404":   "目标文件不存在 (HTTP 404)",
	"416":   "分片 Range 请求超出文件范围 (HTTP 416)",
	"500":   "下载服务内部异常 (HTTP 500)",
	"1001":  "下载请求被服务端拒绝或触发权限校验失败 (错误码 1001)",
	"10002": "未登录或当前账号无下载权限，请先登录华为账号",
	"10003": "目标资源未发布或已下线",
	"10005": "目标文件不存在",
	"10009": "触发频繁下载限流，请稍后再试",
	"10010": "尚未签署华为软件许可协议，请点击指引链接完成签署",
	"10011": "下载权限申请审批尚未通过",
	"20003": "清理旧签名校验文件失败 (错误码 20003)",
	"20004": "下载完成但获取签名文件失败 (错误码 20004)",
	"20005": "下载完成但数字签名校验不通过或证书已吊销 (错误码 20005)",
}

// MapErrorCodeMessage 根据官方错误码返回可读中文提示
func MapErrorCodeMessage(code, descZh, descEn string) string {
	if strings.TrimSpace(descZh) != "" {
		return strings.TrimSpace(descZh)
	}
	if strings.TrimSpace(descEn) != "" {
		return strings.TrimSpace(descEn)
	}
	if msg, ok := supportErrorCodeMessages[strings.TrimSpace(code)]; ok {
		return msg
	}
	if code != "" {
		return fmt.Sprintf("下载失败 (错误码: %s)", code)
	}
	return ""
}

// ExtractHOUP401ErrorCode 对齐 ICSLite isLoginError：仅当 HOUP 401 响应体显式携带 errorCode=="107" 时返回 "107"，其余保留 HTTP 401
func ExtractHOUP401ErrorCode(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return ""
	}
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return ""
	}
	for _, key := range []string{"errorCode", "errCode", "code"} {
		if raw, ok := payload[key]; ok && raw != nil {
			var s string
			switch v := raw.(type) {
			case string:
				s = strings.TrimSpace(v)
			case float64:
				s = strconv.FormatInt(int64(v), 10)
			}
			if s == "107" {
				return "107"
			}
		}
	}
	return ""
}

// ParseContentRange 严格解析 HTTP 206 的 Content-Range: bytes <start>-<end>/<total>
func ParseContentRange(cr string) (start, end, total int64, ok bool) {
	m := reFullContentRng.FindStringSubmatch(strings.TrimSpace(cr))
	if len(m) != 4 {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(m[1], 10, 64)
	e, err2 := strconv.ParseInt(m[2], 10, 64)
	t, err3 := strconv.ParseInt(m[3], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	if s < 0 || e < s || t <= 0 || e >= t {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

// ParseContentDispositionFileName 解析 Content-Disposition 中的文件名
func ParseContentDispositionFileName(cd string) string {
	cd = strings.TrimSpace(cd)
	if cd == "" {
		return ""
	}
	parts := strings.Split(cd, ";")
	// 优先 filename*=UTF-8''...
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if strings.HasPrefix(strings.ToLower(p), "filename*=") {
			val := p[len("filename*="):]
			if idx := strings.Index(val, "''"); idx != -1 {
				val = val[idx+2:]
			}
			val = strings.Trim(val, "\"")
			if dec, err := url.QueryUnescape(val); err == nil && dec != "" {
				return dec
			}
			if val != "" {
				return val
			}
		}
	}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if strings.HasPrefix(strings.ToLower(p), "filename=") {
			val := strings.Trim(p[len("filename="):], "\"")
			if dec, err := url.QueryUnescape(val); err == nil && dec != "" {
				return dec
			}
			return val
		}
	}
	return ""
}

// ExtractDownloadHeaders 回溯最终响应及前置重定向头（总计最多 6 个响应）提取 ErrCode / ErrDesc / ErrRedirectUrl / SHA256
func ExtractDownloadHeaders(resp *http.Response, redirectHeaders []http.Header) DownloadHeaderMeta {
	meta := DownloadHeaderMeta{}
	if resp == nil {
		return meta
	}

	// 1. 提取当前响应头基本信息
	sha := strings.TrimSpace(resp.Header.Get("SHA256"))
	if reSHA256Hex.MatchString(sha) {
		meta.SHA256 = strings.ToLower(sha)
	}
	meta.FileName = ParseContentDispositionFileName(resp.Header.Get("Content-Disposition"))

	cr := resp.Header.Get("Content-Range")
	ar := strings.ToLower(strings.TrimSpace(resp.Header.Get("Accept-Ranges")))
	if cr != "" {
		if _, _, total, ok := ParseContentRange(cr); ok {
			meta.SupportsRange = true
			meta.TotalSize = total
		} else if m := reContentRng.FindStringSubmatch(cr); len(m) > 1 {
			if total, err := strconv.ParseInt(m[1], 10, 64); err == nil && total > 0 {
				meta.SupportsRange = true
				meta.TotalSize = total
			}
		}
	} else if ar == "bytes" {
		meta.SupportsRange = true
	}
	if meta.TotalSize <= 0 && resp.ContentLength > 0 {
		meta.TotalSize = resp.ContentLength
	}

	// 2. 先检查最终响应头，再逆序回溯重定向头，总计最多检查 maxRedirectHeaderLookback (6) 个响应
	candidates := make([]http.Header, 0, maxRedirectHeaderLookback)
	candidates = append(candidates, resp.Header)
	for i := len(redirectHeaders) - 1; i >= 0 && len(candidates) < maxRedirectHeaderLookback; i-- {
		candidates = append(candidates, redirectHeaders[i])
	}

	for _, hdr := range candidates {
		code := strings.TrimSpace(hdr.Get("ErrCode"))
		if code == "" {
			continue
		}
		descZh := strings.TrimSpace(hdr.Get("ErrDescZh"))
		descEn := strings.TrimSpace(hdr.Get("ErrDescEn"))
		redirectURL := strings.TrimSpace(hdr.Get("ErrRedirectUrl"))
		if redirectURL != "" && !isSafeHTTPURL(redirectURL) {
			redirectURL = ""
		}
		meta.ErrInfo = DownloadErrorInfo{
			ErrCode:            code,
			ErrDescZh:          descZh,
			ErrDescEn:          descEn,
			RedirectURL:        redirectURL,
			Message:            MapErrorCodeMessage(code, descZh, descEn),
			HasExplicitErrCode: true,
		}
		break
	}

	// 3. 若未带 ErrCode 但 HTTP 状态非 2xx，生成标准错误映射
	if meta.ErrInfo.ErrCode == "" && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		code := strconv.Itoa(resp.StatusCode)
		meta.ErrInfo = DownloadErrorInfo{
			ErrCode: code,
			Message: MapErrorCodeMessage(code, "", ""),
		}
	}

	return meta
}

func isSafeHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}
