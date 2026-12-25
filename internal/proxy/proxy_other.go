//go:build !windows

package proxy

import (
	"net/http"
	"net/url"
)

// DetectSystemProxyURL 非 Windows 平台复用标准环境变量代理 (HTTP_PROXY / HTTPS_PROXY / NO_PROXY)
func DetectSystemProxyURL(target *url.URL) (*url.URL, error) {
	if target == nil {
		return nil, nil
	}
	return http.ProxyFromEnvironment(&http.Request{URL: target})
}
