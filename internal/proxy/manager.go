package proxy

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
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
	repo *store.Repository
	mu   sync.RWMutex
	mode string
	url  string
	user string
	pass string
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
	mode := strings.ToLower(strings.TrimSpace(m.repo.GetSetting(settingProxyMode, ModeSystem)))
	if mode != ModeNone && mode != ModeSystem && mode != ModeManual {
		mode = ModeSystem
	}
	pass := m.repo.GetSetting(settingProxyPass, "")
	if dec, err := auth.DecryptSecret(pass); err == nil {
		pass = dec
	}
	m.mu.Lock()
	m.mode = mode
	m.url = strings.TrimSpace(m.repo.GetSetting(settingProxyURL, ""))
	m.user = strings.TrimSpace(m.repo.GetSetting(settingProxyUser, ""))
	m.pass = pass
	m.mu.Unlock()
	logger.Debug("代理配置已从数据库加载",
		zap.String("mode", mode),
		zap.String("url", m.url),
		zap.Bool("hasUser", m.user != ""),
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

func (m *Manager) Update(mode, proxyURL, user, password string, keepExistingPass bool) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != ModeNone && mode != ModeSystem && mode != ModeManual {
		return fmt.Errorf("不支持的代理模式: %s", mode)
	}
	proxyURL = strings.TrimSpace(proxyURL)
	if mode == ModeManual && proxyURL != "" {
		if !strings.Contains(proxyURL, "://") {
			proxyURL = "http://" + proxyURL
		}
		if _, err := url.Parse(proxyURL); err != nil {
			return fmt.Errorf("代理地址格式无效: %w", err)
		}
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
		_ = m.repo.SetSetting(settingProxyMode, mode)
		_ = m.repo.SetSetting(settingProxyURL, proxyURL)
		_ = m.repo.SetSetting(settingProxyUser, strings.TrimSpace(user))
		if finalPass != "" {
			if enc, err := auth.EncryptSecret(finalPass); err == nil {
				_ = m.repo.SetSetting(settingProxyPass, enc)
			}
		} else {
			_ = m.repo.SetSetting(settingProxyPass, "")
		}
	}
	logger.Info("代理配置已更新",
		zap.String("mode", mode),
		zap.String("url", proxyURL),
		zap.Bool("hasUser", strings.TrimSpace(user) != ""),
		zap.Bool("hasPassword", finalPass != ""),
	)
	return nil
}

// ProxyFunc 动态解析当前请求应使用的代理 URL
func (m *Manager) ProxyFunc(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	host := strings.ToLower(req.URL.Hostname())
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return nil, nil
	}
	m.mu.RLock()
	mode, rawURL, user, pass := m.mode, m.url, m.user, m.pass
	m.mu.RUnlock()

	switch mode {
	case ModeNone:
		return nil, nil
	case ModeManual:
		if rawURL == "" {
			return nil, nil
		}
		u, err := url.Parse(rawURL)
		if err != nil {
			logger.Warn("解析手动代理 URL 失败", zap.String("rawUrl", rawURL), zap.Error(err))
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

// TestProxy 测试代理连通性
func (m *Manager) TestProxy(ctx context.Context, testURL string) (int, int64, error) {
	if strings.TrimSpace(testURL) == "" {
		testURL = "https://support.huawei.com/"
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy:           m.ProxyFunc,
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	req, err := http.NewRequestWithContext(ctx, "HEAD", testURL, nil)
	if err != nil {
		return 0, 0, err
	}
	logger.Info("开始测试代理连通性", zap.String("testUrl", testURL), zap.String("mode", m.GetConfig().Mode))
	start := time.Now()
	resp, err := client.Do(req)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		logger.Warn("代理连通性测试失败", zap.String("testUrl", testURL), zap.Int64("latencyMs", latencyMs), zap.Error(err))
		return 0, latencyMs, err
	}
	_ = resp.Body.Close()
	logger.Info("代理连通性测试成功", zap.String("testUrl", testURL), zap.Int("status", resp.StatusCode), zap.Int64("latencyMs", latencyMs))
	return resp.StatusCode, latencyMs, nil
}
