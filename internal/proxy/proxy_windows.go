//go:build windows

package proxy

import (
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"unicode"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modWinHTTP                         = syscall.NewLazyDLL("winhttp.dll")
	modKernel32Proxy                   = syscall.NewLazyDLL("kernel32.dll")
	procWinHttpGetIEProxyConfigCurrent = modWinHTTP.NewProc("WinHttpGetIEProxyConfigForCurrentUser")
	procGlobalFree                     = modKernel32Proxy.NewProc("GlobalFree")
)

type winHttpCurrentUserIEProxyConfig struct {
	fAutoDetect       int32
	lpszAutoConfigUrl *uint16
	lpszProxy         *uint16
	lpszProxyBypass   *uint16
}

func utf16PtrToStringAndFree(p *uint16) string {
	if p == nil {
		return ""
	}
	defer procGlobalFree.Call(uintptr(unsafe.Pointer(p)))
	return windows.UTF16PtrToString(p)
}

// DetectSystemProxyURL 读取 Windows IE/WinHTTP 当前用户代理设置
func DetectSystemProxyURL(target *url.URL) (*url.URL, error) {
	var cfg winHttpCurrentUserIEProxyConfig
	r, _, _ := procWinHttpGetIEProxyConfigCurrent.Call(uintptr(unsafe.Pointer(&cfg)))
	if r == 0 {
		return http.ProxyFromEnvironment(&http.Request{URL: target})
	}
	_ = utf16PtrToStringAndFree(cfg.lpszAutoConfigUrl)
	proxyStr := strings.TrimSpace(utf16PtrToStringAndFree(cfg.lpszProxy))
	bypass := strings.TrimSpace(utf16PtrToStringAndFree(cfg.lpszProxyBypass))

	if proxyStr == "" {
		return http.ProxyFromEnvironment(&http.Request{URL: target})
	}
	if bypass != "" && target != nil && shouldBypassHost(target.Hostname(), bypass) {
		return nil, nil
	}
	chosen := pickProxyForScheme(proxyStr, target)
	if chosen == "" {
		return nil, nil
	}
	if !strings.Contains(chosen, "://") {
		chosen = "http://" + chosen
	}
	return url.Parse(chosen)
}

func splitWinHTTPList(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ';' || unicode.IsSpace(r)
	})
}

func pickProxyForScheme(raw string, target *url.URL) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "=") {
		return raw
	}
	want := "http"
	if target != nil && target.Scheme != "" {
		want = strings.ToLower(target.Scheme)
	}
	var socksFallback string
	for _, entry := range splitWinHTTPList(raw) {
		kv := strings.SplitN(entry, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		v := strings.TrimSpace(kv[1])
		if v == "" {
			continue
		}
		if k == want {
			return v
		}
		if k == "socks" && socksFallback == "" {
			if !strings.Contains(v, "://") {
				socksFallback = "socks5://" + v
			} else {
				socksFallback = v
			}
		}
	}
	// 不跨协议错配（例如绝不把 ftp= 代理返回给 https 请求）；仅在未命中精确协议时允许回退 socks=
	return socksFallback
}

// matchGlobFold 大小写不敏感通配符匹配（支持任意位置的 * 通配符，匹配 WinHTTP bypass 语法）
func matchGlobFold(pattern, text string) bool {
	p := strings.ToLower(pattern)
	t := strings.ToLower(text)
	pi, ti := 0, 0
	starIdx, matchIdx := -1, 0
	for ti < len(t) {
		if pi < len(p) && p[pi] == t[ti] {
			pi++
			ti++
		} else if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = ti
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			ti = matchIdx
		} else {
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

func shouldBypassHost(host, bypass string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	for _, item := range splitWinHTTPList(bypass) {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		if item == "<local>" && !strings.Contains(host, ".") {
			return true
		}
		if matchGlobFold(item, host) {
			return true
		}
	}
	return false
}
