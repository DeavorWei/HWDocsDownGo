//go:build windows

package proxy

import (
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"unsafe"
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
	return syscall.UTF16ToString(unsafe.Slice(p, 1024))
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

func pickProxyForScheme(raw string, target *url.URL) string {
	if !strings.Contains(raw, "=") {
		return raw
	}
	want := "http"
	if target != nil && target.Scheme != "" {
		want = strings.ToLower(target.Scheme)
	}
	var fallback string
	for _, entry := range strings.Split(raw, ";") {
		entry = strings.TrimSpace(entry)
		kv := strings.SplitN(entry, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		v := strings.TrimSpace(kv[1])
		if k == want && v != "" {
			return v
		}
		if fallback == "" && v != "" {
			fallback = v
		}
	}
	return fallback
}

func shouldBypassHost(host, bypass string) bool {
	host = strings.ToLower(host)
	for _, item := range strings.Split(bypass, ";") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		if item == "<local>" && !strings.Contains(host, ".") {
			return true
		}
		if item == host {
			return true
		}
		if strings.HasPrefix(item, "*") && strings.HasSuffix(host, item[1:]) {
			return true
		}
	}
	return false
}
