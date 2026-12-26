package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/auth"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
)

const (
	ModeNone   = "none"
	ModeSystem = "system"
	ModeManual = "manual"

	settingProxyMode = "proxy_mode"
	settingProxyURL  = "proxy_url"
	settingProxyUser = "proxy_user"
	settingProxyPass = "proxy_password"
)

// ErrInvalidProxyTestInput 标识代理测试请求参数或目标地址非法（由 API 映射为 HTTP 400）
var ErrInvalidProxyTestInput = errors.New("invalid proxy test input")

// ProxyConfig 代理配置（返回给前端时清空明文密码，仅标记 hasPassword）
type ProxyConfig struct {
	Mode        string `json:"mode"` // none | system | manual
	URL         string `json:"url"`
	User        string `json:"user"`
	Password    string `json:"password,omitempty"`
	HasPassword bool   `json:"hasPassword"`
}

// Manager 动态代理管理器（全局可热切换，供 crawler / downloader / auth / houp 共用）
type Manager struct {
	repo              *store.Repository
	mu                sync.RWMutex
	mode              string
	url               string
	user              string
	pass              string
	rootCAs           *x509.CertPool
	allowLoopbackTest bool
}

var (
	globalMu  sync.RWMutex
	globalMgr *Manager
)

func NewManager(repo *store.Repository) *Manager {
	m := &Manager{repo: repo, mode: ModeSystem}
	m.Load()
	globalMu.Lock()
	globalMgr = m
	globalMu.Unlock()
	return m
}

// SetRootCAs 注入自定义 TLS 根证书池（供企业 CA 或 HTTPS 单元测试使用）
func (m *Manager) SetRootCAs(pool *x509.CertPool) {
	m.mu.Lock()
	m.rootCAs = pool
	m.mu.Unlock()
}

// GlobalProxyFunc 提供可直接挂入 http.Transport.Proxy 的动态代理函数
func GlobalProxyFunc(req *http.Request) (*url.URL, error) {
	globalMu.RLock()
	m := globalMgr
	globalMu.RUnlock()
	if m == nil {
		return http.ProxyFromEnvironment(req)
	}
	return m.ProxyFunc(req)
}

func (m *Manager) Load() {
	if m.repo == nil {
		return
	}
	rawMode := strings.ToLower(strings.TrimSpace(m.repo.GetSetting(settingProxyMode, ModeSystem)))
	mode := rawMode
	if mode != ModeNone && mode != ModeSystem && mode != ModeManual {
		mode = ModeSystem
		if rawMode != "" {
			logger.Warn("代理配置中的模式无效，已回退为系统代理",
				zap.String("storedMode", rawMode),
				zap.String("fallbackMode", mode),
			)
		}
	}
	pass := m.repo.GetSetting(settingProxyPass, "")
	if dec, err := auth.DecryptSecret(pass); err == nil {
		pass = dec
	} else if pass != "" {
		// 解密失败时仍沿用原始存储值（保持既有行为），但必须留下诊断记录，避免代理认证失败无从排查
		logger.Warn("代理密码解密失败，已沿用原始存储值（代理认证可能失败）", zap.Error(err))
	}
	proxyURL := strings.TrimSpace(m.repo.GetSetting(settingProxyURL, ""))
	user := strings.TrimSpace(m.repo.GetSetting(settingProxyUser, ""))
	m.mu.Lock()
	m.mode = mode
	m.url = proxyURL
	m.user = user
	m.pass = pass
	m.mu.Unlock()
	logger.Debug("代理配置已从数据库加载",
		zap.String("mode", mode),
		zap.String("url", redactProxyURLForLog(proxyURL)),
		zap.Bool("hasUser", user != ""),
		zap.Bool("hasPassword", pass != ""),
	)
}

func (m *Manager) GetConfig() ProxyConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return ProxyConfig{
		Mode:        m.mode,
		URL:         m.url,
		User:        m.user,
		HasPassword: m.pass != "",
	}
}

func normalizeManualProxyURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("代理地址格式无效: %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "socks5" && scheme != "socks5h" {
		return "", fmt.Errorf("不支持的代理协议: %s", u.Scheme)
	}
	return raw, nil
}

var logURLPattern = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.\-]*://[^\s"'<>]+`)

// redactProxyURLForLog 返回可安全写入日志的 URL：移除 userinfo、查询串与片段，
// 避免代理密码、Token 或文档下载签名参数落盘；无法解析时返回安全占位。
func redactProxyURLForLog(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// sanitizeURLsForLog 将错误文本中的 URL 同样脱敏，避免 net/http 错误携带原始代理地址或签名查询串。
func sanitizeURLsForLog(text string) string {
	return logURLPattern.ReplaceAllStringFunc(text, func(match string) string {
		u, err := url.Parse(match)
		if err != nil || u.Host == "" {
			return "<redacted-url>"
		}
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	})
}

func (m *Manager) Update(mode, proxyURL, user, password string, keepExistingPass bool) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != ModeNone && mode != ModeSystem && mode != ModeManual {
		logger.Warn("拒绝更新代理配置：不支持的代理模式", zap.String("mode", mode))
		return fmt.Errorf("不支持的代理模式: %s", mode)
	}
	var err error
	if mode == ModeManual {
		rawProxyURL := proxyURL
		proxyURL, err = normalizeManualProxyURL(proxyURL)
		if err != nil {
			logger.Warn("拒绝更新代理配置：代理地址格式无效",
				zap.String("mode", mode),
				zap.String("url", redactProxyURLForLog(rawProxyURL)),
			)
			return err
		}
	} else {
		proxyURL = strings.TrimSpace(proxyURL)
	}

	m.mu.Lock()
	m.mode = mode
	m.url = proxyURL
	m.user = strings.TrimSpace(user)
	if !keepExistingPass || password != "" {
		m.pass = password
	}
	finalPass := m.pass
	m.mu.Unlock()

	if m.repo != nil {
		persistSetting := func(key, value string) {
			if sErr := m.repo.SetSetting(key, value); sErr != nil {
				// 不记录 value，避免代理密码等敏感值进入日志
				logger.Error("保存代理配置失败", zap.String("setting", key), zap.Error(sErr))
			}
		}
		persistSetting(settingProxyMode, mode)
		persistSetting(settingProxyURL, proxyURL)
		persistSetting(settingProxyUser, strings.TrimSpace(user))
		if finalPass != "" {
			if enc, err := auth.EncryptSecret(finalPass); err == nil {
				persistSetting(settingProxyPass, enc)
			} else {
				logger.Error("加密代理密码失败，拒绝明文落盘", zap.Error(err))
			}
		} else {
			persistSetting(settingProxyPass, "")
		}
	}
	logger.Info("代理配置已更新",
		zap.String("mode", mode),
		zap.String("url", redactProxyURLForLog(proxyURL)),
		zap.Bool("hasUser", strings.TrimSpace(user) != ""),
		zap.Bool("hasPassword", finalPass != ""),
	)
	return nil
}

func resolveProxyURL(mode, rawURL, user, pass string, req *http.Request, allowLoopbackProxy bool) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	host := strings.ToLower(req.URL.Hostname())
	if !allowLoopbackProxy && isLoopbackHost(host) {
		return nil, nil
	}
	switch mode {
	case ModeNone:
		return nil, nil
	case ModeManual:
		if rawURL == "" {
			return nil, nil
		}
		u, err := url.Parse(rawURL)
		if err != nil {
			return nil, err
		}
		if user != "" {
			u.User = url.UserPassword(user, pass)
		}
		return u, nil
	default:
		return DetectSystemProxyURL(req.URL)
	}
}

func stripIPZone(h string) string {
	if idx := strings.IndexByte(h, '%'); idx >= 0 {
		return h[:idx]
	}
	return h
}

func isRestrictedTestIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		// 拦截 0.0.0.0/8 (this-network)、CGNAT 100.64.0.0/10、169.254.0.0/16 云元数据、
		// 192.0.0.0/24 (IETF 协议保留)、198.18.0.0/15 (基准测试) 与 240.0.0.0/4 (保留段)
		if ip4[0] == 0 {
			return true
		}
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		if ip4[0] == 169 && ip4[1] == 254 {
			return true
		}
		if ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 0 {
			return true
		}
		if ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19) {
			return true
		}
		if ip4[0] >= 240 {
			return true
		}
	}
	return false
}

func isRestrictedTestHost(host string) bool {
	if isLoopbackHost(host) {
		return true
	}
	h := stripIPZone(strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), "."))
	if ip := net.ParseIP(h); isRestrictedTestIP(ip) {
		return true
	}
	if ip := parseLegacyIPv4(h); isRestrictedTestIP(ip) {
		return true
	}
	return false
}

// parseLegacyIPv4 解析 127.1 / 127.0.1 / 0 / 2130706433 / 0x7f000001 等非标准 IPv4 简写，防止绕过回环拦截
func parseLegacyIPv4(h string) net.IP {
	parts := strings.Split(h, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return nil
	}
	vals := make([]uint64, len(parts))
	for i, p := range parts {
		if p == "" {
			return nil
		}
		v, err := strconv.ParseUint(p, 0, 32)
		if err != nil {
			return nil
		}
		vals[i] = v
	}
	var addr uint32
	switch len(vals) {
	case 1:
		addr = uint32(vals[0])
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return nil
		}
		addr = uint32((vals[0] << 24) | vals[1])
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return nil
		}
		addr = uint32((vals[0] << 24) | (vals[1] << 16) | vals[2])
	case 4:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xff || vals[3] > 0xff {
			return nil
		}
		addr = uint32((vals[0] << 24) | (vals[1] << 16) | (vals[2] << 8) | vals[3])
	}
	return net.IPv4(byte(addr>>24), byte(addr>>16), byte(addr>>8), byte(addr))
}

func isLoopbackHost(host string) bool {
	h := stripIPZone(strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), "."))
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || h == "127.0.0.1" || h == "::1" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return true
	}
	if ip := parseLegacyIPv4(h); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return true
	}
	return false
}

// ProxyFunc 动态解析当前请求应使用的代理 URL
func (m *Manager) ProxyFunc(req *http.Request) (*url.URL, error) {
	m.mu.RLock()
	mode, rawURL, user, pass := m.mode, m.url, m.user, m.pass
	m.mu.RUnlock()
	return resolveProxyURL(mode, rawURL, user, pass, req, false)
}

// TestProxy 测试当前已保存代理配置的连通性
func (m *Manager) TestProxy(ctx context.Context, testURL string) (int, int64, error) {
	return m.TestProxyWithConfig(ctx, nil, true, testURL)
}

// TestProxyWithConfig 支持在不落盘的前提下测试草稿代理配置（对齐 ICSLite NetworkSettingTest）：
// 使用 GET 请求、5s 连接 / 5s 响应头超时、默认开启 TLS 校验、禁止回环地址绕过误报，要求 2xx 且非空响应体。
func (m *Manager) TestProxyWithConfig(ctx context.Context, draft *ProxyConfig, keepExistingPass bool, testURL string) (int, int64, error) {
	testURL = strings.TrimSpace(testURL)
	if testURL == "" {
		testURL = "https://support.huawei.com/"
	}
	logTestURL := redactProxyURLForLog(testURL)
	parsedTarget, err := url.Parse(testURL)
	if err != nil || (parsedTarget.Scheme != "http" && parsedTarget.Scheme != "https") || parsedTarget.Host == "" {
		logger.Warn("拒绝代理连通性测试：测试地址无效", zap.String("testUrl", logTestURL))
		return 0, 0, fmt.Errorf("%w: 无效的测试地址: %q（仅允许 http/https URL）", ErrInvalidProxyTestInput, testURL)
	}

	m.mu.RLock()
	mode, rawURL, user, pass := m.mode, m.url, m.user, m.pass
	rootCAs := m.rootCAs
	allowLoopback := m.allowLoopbackTest
	m.mu.RUnlock()

	validateTestTarget := func(target *url.URL) error {
		if target == nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
			return fmt.Errorf("%w: 无效的测试地址（仅允许 http/https URL）", ErrInvalidProxyTestInput)
		}
		if allowLoopback {
			return nil
		}
		th := target.Hostname()
		if isRestrictedTestHost(th) {
			return fmt.Errorf("%w: 测试地址不允许指向本机回环、私有内网或链路本地地址 (%s)", ErrInvalidProxyTestInput, th)
		}
		cleanHost := stripIPZone(strings.TrimRight(th, "."))
		if net.ParseIP(cleanHost) == nil {
			dnsCtx, dnsCancel := context.WithTimeout(ctx, 2*time.Second)
			ips, lErr := net.DefaultResolver.LookupIPAddr(dnsCtx, cleanHost)
			dnsCancel()
			if lErr == nil {
				for _, ipAddr := range ips {
					if isRestrictedTestIP(ipAddr.IP) {
						return fmt.Errorf("%w: 测试地址 (%s) 解析到受限回环/内网地址 (%s)，禁止用于代理连通性测试", ErrInvalidProxyTestInput, th, ipAddr.IP.String())
					}
				}
			}
		}
		return nil
	}

	if err := validateTestTarget(parsedTarget); err != nil {
		logger.Warn("代理连通性测试目标未通过安全校验",
			zap.String("testUrl", logTestURL),
			zap.String("error", sanitizeURLsForLog(err.Error())),
		)
		return 0, 0, err
	}

	if draft != nil {
		mode = strings.ToLower(strings.TrimSpace(draft.Mode))
		if mode == "" {
			mode = ModeSystem
		}
		if mode != ModeNone && mode != ModeSystem && mode != ModeManual {
			logger.Warn("拒绝代理连通性测试：不支持的代理模式", zap.String("mode", draft.Mode))
			return 0, 0, fmt.Errorf("%w: 不支持的代理模式: %s", ErrInvalidProxyTestInput, draft.Mode)
		}
		rawURL = strings.TrimSpace(draft.URL)
		if mode == ModeManual {
			rawInputURL := rawURL
			rawURL, err = normalizeManualProxyURL(rawURL)
			if err != nil {
				logger.Warn("拒绝代理连通性测试：代理地址格式无效",
					zap.String("mode", mode),
					zap.String("proxyUrl", redactProxyURLForLog(rawInputURL)),
				)
				return 0, 0, fmt.Errorf("%w: %v", ErrInvalidProxyTestInput, err)
			}
		}
		user = strings.TrimSpace(draft.User)
		if !keepExistingPass || draft.Password != "" {
			pass = draft.Password
		}
	}

	proxyFn := func(req *http.Request) (*url.URL, error) {
		return resolveProxyURL(mode, rawURL, user, pass, req, allowLoopback)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, testURL, nil)
	if err != nil {
		logger.Warn("构造代理连通性测试请求失败",
			zap.String("testUrl", logTestURL),
			zap.String("error", sanitizeURLsForLog(err.Error())),
		)
		return 0, 0, fmt.Errorf("%w: %v", ErrInvalidProxyTestInput, err)
	}
	resolvedProxy, resolveErr := proxyFn(req)
	if resolveErr != nil {
		logger.Warn("解析代理地址失败，测试请求可能无法发出",
			zap.String("testUrl", logTestURL),
			zap.String("mode", mode),
			zap.String("proxyUrl", redactProxyURLForLog(rawURL)),
			zap.String("error", sanitizeURLsForLog(resolveErr.Error())),
		)
	}

	dialer := &net.Dialer{Timeout: 5 * time.Second}
	// 直连测试（未走代理）时在拨号阶段二次校验真实目标 IP（剥离 IPv6 %zone），彻底拦截 DNS 重绑定至回环/内网/云元数据地址
	if !allowLoopback && resolvedProxy == nil {
		dialer.Control = func(network, address string, c syscall.RawConn) error {
			h, _, sErr := net.SplitHostPort(address)
			if sErr == nil {
				if ip := net.ParseIP(stripIPZone(h)); isRestrictedTestIP(ip) {
					return fmt.Errorf("%w: 直连测试目标解析为受限回环/内网地址 (%s)，拒绝连接", ErrInvalidProxyTestInput, ip.String())
				}
			}
			return nil
		}
	}

	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("代理测试重定向次数过多")
			}
			if err := validateTestTarget(r.URL); err != nil {
				return err
			}
			return nil
		},
		Transport: &http.Transport{
			Proxy:                 proxyFn,
			DialContext:           dialer.DialContext,
			ResponseHeaderTimeout: 5 * time.Second,
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
				RootCAs:    rootCAs,
			},
		},
	}

	proxyHost := ""
	if resolvedProxy != nil {
		proxyHost = resolvedProxy.Host
	}
	logger.Info("开始测试代理连通性",
		zap.String("testUrl", logTestURL),
		zap.String("mode", mode),
		zap.Bool("isDraft", draft != nil),
		zap.Bool("viaProxy", resolvedProxy != nil),
		zap.String("proxyHost", proxyHost),
	)
	start := time.Now()
	resp, err := client.Do(req)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		logger.Warn("代理连通性测试失败",
			zap.String("testUrl", logTestURL),
			zap.String("mode", mode),
			zap.Bool("viaProxy", resolvedProxy != nil),
			zap.Int64("latencyMs", latencyMs),
			zap.String("error", sanitizeURLsForLog(err.Error())),
		)
		return 0, latencyMs, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Warn("代理连通性测试失败：响应状态码非 2xx",
			zap.String("testUrl", logTestURL),
			zap.String("mode", mode),
			zap.Int("status", resp.StatusCode),
			zap.Int64("latencyMs", latencyMs),
		)
		return resp.StatusCode, latencyMs, fmt.Errorf("代理连通性测试返回非 2xx 状态码: HTTP %d", resp.StatusCode)
	}
	probeBuf := make([]byte, 1)
	n, rErr := resp.Body.Read(probeBuf)
	if n == 0 && (rErr == io.EOF || rErr != nil) {
		logger.Warn("代理连通性测试失败：响应体为空",
			zap.String("testUrl", logTestURL),
			zap.String("mode", mode),
			zap.Int("status", resp.StatusCode),
			zap.Int64("latencyMs", latencyMs),
			zap.String("error", sanitizeURLsForLog(fmt.Sprint(rErr))),
		)
		return resp.StatusCode, latencyMs, fmt.Errorf("代理连通性测试返回空响应体 (HTTP %d)", resp.StatusCode)
	}
	logger.Info("代理连通性测试成功",
		zap.String("testUrl", logTestURL),
		zap.String("mode", mode),
		zap.Int("status", resp.StatusCode),
		zap.Int64("latencyMs", latencyMs),
	)
	return resp.StatusCode, latencyMs, nil
}
