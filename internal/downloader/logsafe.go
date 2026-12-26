package downloader

import (
	"net/url"
	"strings"
)

// safeURLForLog 返回脱敏后的 URL：仅保留 scheme://host/path，查询串与 fragment 一律抹去，
// 避免签名参数、token 等凭据进入日志；存在查询串时以 ?<redacted> 标记，便于排查是哪个环节。
func safeURLForLog(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return "<invalid-url>"
	}
	safe := u.Scheme + "://" + u.Host + u.Path
	if u.RawQuery != "" || u.ForceQuery {
		safe += "?<redacted>"
	}
	return safe
}

// safeErrForLog 返回可安全落日志的错误文本：剥离其中所有 http(s) URL 的查询串与 fragment，
// 保留主机、路径与错误原因。http.Client.Do 的错误默认会携带完整请求 URL（含签名参数），
// 因此来自网络层的 error 统一经此函数后再记录。
func safeErrForLog(err error) string {
	if err == nil {
		return ""
	}
	return redactURLQueries(err.Error())
}

// redactURLQueries 从任意文本中剥离 http(s) URL 的查询串与 fragment，其余内容原样保留。
func redactURLQueries(text string) string {
	if !strings.Contains(text, "http") {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	rest := text
	for {
		idx := strings.Index(rest, "http")
		if idx < 0 {
			b.WriteString(rest)
			return b.String()
		}
		prefixLen := 0
		switch {
		case strings.HasPrefix(rest[idx:], "https://"):
			prefixLen = len("https://")
		case strings.HasPrefix(rest[idx:], "http://"):
			prefixLen = len("http://")
		}
		if prefixLen == 0 {
			b.WriteString(rest[:idx+len("http")])
			rest = rest[idx+len("http"):]
			continue
		}
		b.WriteString(rest[:idx])
		rest = rest[idx:]
		end := len(rest)
		for i := prefixLen; i < len(rest); i++ {
			if isURLTextTerminator(rest[i]) {
				end = i
				break
			}
		}
		token := rest[:end]
		cut := len(token)
		if q := strings.IndexAny(token, "?#"); q >= 0 {
			cut = q
		}
		b.WriteString(stripURLUserInfo(token[:cut]))
		if cut < len(token) {
			b.WriteString("?<redacted>")
		}
		rest = rest[end:]
	}
}

// stripURLUserInfo 去除 URL authority 段中的 user:password@ 凭据部分，其余保持不变。
func stripURLUserInfo(urlText string) string {
	idx := strings.Index(urlText, "://")
	if idx < 0 {
		return urlText
	}
	authorityStart := idx + 3
	authorityEnd := len(urlText)
	if slash := strings.IndexByte(urlText[authorityStart:], '/'); slash >= 0 {
		authorityEnd = authorityStart + slash
	}
	at := strings.LastIndexByte(urlText[authorityStart:authorityEnd], '@')
	if at < 0 {
		return urlText
	}
	return urlText[:authorityStart] + urlText[authorityStart+at+1:]
}

func isURLTextTerminator(c byte) bool {
	switch c {
	case 32, 9, 10, 13, 34, 39, 60, 62, 41:
		return true
	default:
		return false
	}
}
