package verify

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"hwdocsdown/internal/proxy"
)

// CRLManager 管理华为官方 CRL 吊销列表下载、缓存与证书序列号核验
type CRLManager struct {
	cachePath string
	crlURL    string
	mu        sync.RWMutex
	revoked   map[string]bool
	updatedAt time.Time
}

func NewCRLManager(cacheDir string) *CRLManager {
	if cacheDir == "" {
		cacheDir = filepath.Join("HWDDGoData", "verify")
	}
	m := &CRLManager{
		cachePath: filepath.Join(cacheDir, "huawei.crl"),
		crlURL:    HuaweiCRLURL,
		revoked:   make(map[string]bool),
	}
	_ = m.loadFromDisk()
	return m
}

func (m *CRLManager) SetCRLURL(u string) {
	m.mu.Lock()
	m.crlURL = u
	m.mu.Unlock()
}

func (m *CRLManager) loadFromDisk() error {
	data, err := os.ReadFile(m.cachePath)
	if err != nil {
		return err
	}
	return m.LoadCRLBytes(data)
}

// LoadCRLBytes 解析 DER 编码 CRL 并更新吊销集合
func (m *CRLManager) LoadCRLBytes(der []byte) error {
	list, err := x509.ParseRevocationList(der)
	if err != nil {
		return fmt.Errorf("解析 CRL 失败: %w", err)
	}
	set := make(map[string]bool, len(list.RevokedCertificateEntries))
	for _, entry := range list.RevokedCertificateEntries {
		if entry.SerialNumber != nil {
			set[entry.SerialNumber.String()] = true
		}
	}
	m.mu.Lock()
	m.revoked = set
	m.updatedAt = time.Now()
	m.mu.Unlock()
	return nil
}

// Update 下载并缓存最新 CRL
func (m *CRLManager) Update(ctx context.Context) (int, error) {
	m.mu.RLock()
	crlURL := m.crlURL
	m.mu.RUnlock()

	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy:           proxy.GlobalProxyFunc,
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	req, err := http.NewRequestWithContext(ctx, "GET", crlURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("下载 CRL 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("下载 CRL HTTP 错误: %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return 0, err
	}
	if err := m.LoadCRLBytes(data); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(m.cachePath), 0755); err == nil {
		_ = os.WriteFile(m.cachePath, data, 0644)
	}
	return m.Count(), nil
}

func (m *CRLManager) IsRevoked(serial *big.Int) bool {
	if serial == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.revoked[serial.String()]
}

func (m *CRLManager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.revoked)
}
