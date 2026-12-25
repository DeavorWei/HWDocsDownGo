package houp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"hwdocsdown/internal/auth"
	"hwdocsdown/internal/store"
)

const (
	DefaultCertID    = "houp-client-default"
	DefaultIssueURL  = "https://houp.huawei.com/clientservice/v1/cert/icslite/issue"
	DefaultRenewURL  = "https://s.houp.huawei.com/clientservice/v1/cert/renew"
	certRenewHorizon = 30 * 24 * time.Hour
)

// CertStatus 证书脱敏状态（不含任何私钥/PEM）
type CertStatus struct {
	HasCert     bool      `json:"hasCert"`
	DeviceID    string    `json:"deviceId"`
	Subject     string    `json:"subject,omitempty"`
	NotBefore   time.Time `json:"notBefore,omitempty"`
	NotAfter    time.Time `json:"notAfter,omitempty"`
	NeedsRenew  bool      `json:"needsRenew"`
}

// CertManager 管理 HOUP mTLS 客户端证书（RSA-4096 + SHA512WithRSA，私钥经 DPAPI/AES 加密）
type CertManager struct {
	repo       *store.Repository
	httpClient *http.Client
	issueURL   string
	renewURL   string
	deviceID   string
	keyBits    int

	mu      sync.RWMutex
	tlsCert *tls.Certificate
	meta    *store.Certificate
}

func NewCertManager(repo *store.Repository, deviceID string) *CertManager {
	if deviceID == "" {
		deviceID = auth.GetDeviceID()
	}
	cm := &CertManager{
		repo:       repo,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		issueURL:   DefaultIssueURL,
		renewURL:   DefaultRenewURL,
		deviceID:   deviceID,
		keyBits:    4096,
	}
	cm.loadFromRepo()
	return cm
}

// SetEndpoints 供单元测试替换证书签发与续期地址
func (cm *CertManager) SetEndpoints(issueURL, renewURL string) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	if issueURL != "" {
		cm.issueURL = issueURL
	}
	if renewURL != "" {
		cm.renewURL = renewURL
	}
}

// SetKeyBits 仅用于加速单元测试（默认 4096）
func (cm *CertManager) SetKeyBits(bits int) {
	if bits >= 2048 {
		cm.keyBits = bits
	}
}

func (cm *CertManager) SetHTTPClient(client *http.Client) {
	if client != nil {
		cm.mu.Lock()
		cm.httpClient = client
		cm.mu.Unlock()
	}
}

func (cm *CertManager) loadFromRepo() {
	if cm.repo == nil {
		return
	}
	rec, err := cm.repo.GetCertificate(DefaultCertID)
	if err != nil || rec == nil || rec.CertPEM == "" || rec.KeyPEMEnc == "" {
		return
	}
	keyPEM, err := auth.DecryptSecret(rec.KeyPEMEnc)
	if err != nil {
		return
	}
	tlsCert, err := tls.X509KeyPair([]byte(rec.CertPEM), []byte(keyPEM))
	if err != nil {
		return
	}
	cm.mu.Lock()
	cm.tlsCert = &tlsCert
	cm.meta = rec
	cm.mu.Unlock()
}

// GenerateKeyAndCSR 生成 RSA-4096 私钥与 SHA512WithRSA CSR（Subject: C=CN, O=Huawei, OU=ICS_LITE, CN=<deviceId>）
func (cm *CertManager) GenerateKeyAndCSR() (keyPEM []byte, csrPEM []byte, err error) {
	bits := cm.keyBits
	if bits == 0 {
		bits = 4096
	}
	priv, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		return nil, nil, fmt.Errorf("生成 RSA 密钥失败: %w", err)
	}
	tmpl := &x509.CertificateRequest{
		Subject: pkix.Name{
			Country:            []string{"CN"},
			Organization:       []string{"Huawei"},
			OrganizationalUnit: []string{"ICS_LITE"},
			CommonName:         cm.deviceID,
		},
		SignatureAlgorithm: x509.SHA512WithRSA,
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, tmpl, priv)
	if err != nil {
		return nil, nil, fmt.Errorf("生成 CSR 失败: %w", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})
	csrPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	return keyPEM, csrPEM, nil
}

// IssueCert 向 HOUP 提交 CSR 签发客户端证书并加密持久化私钥
func (cm *CertManager) IssueCert(ctx context.Context) (*CertStatus, error) {
	keyPEM, csrPEM, err := cm.GenerateKeyAndCSR()
	if err != nil {
		return nil, err
	}
	return cm.submitCSR(ctx, cm.issueURL, keyPEM, csrPEM)
}

// RenewCert 当证书距过期不足 30 天时自动向 s.houp.huawei.com 续期
func (cm *CertManager) RenewCert(ctx context.Context) (*CertStatus, error) {
	keyPEM, csrPEM, err := cm.GenerateKeyAndCSR()
	if err != nil {
		return nil, err
	}
	return cm.submitCSR(ctx, cm.renewURL, keyPEM, csrPEM)
}

func (cm *CertManager) submitCSR(ctx context.Context, endpoint string, keyPEM, csrPEM []byte) (*CertStatus, error) {
	form := url.Values{}
	form.Set("certReqFile", string(csrPEM))

	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("lang", "zh")

	cm.mu.RLock()
	client := cm.httpClient
	cm.mu.RUnlock()

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 HOUP 证书服务失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	var env struct {
		Code    interface{} `json:"code"`
		Message string      `json:"message"`
		Result  struct {
			CertContent string `json:"certContent"`
		} `json:"result"`
		Data struct {
			CertContent string `json:"certContent"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("解析 HOUP 证书响应失败: %w", err)
	}
	certPEMStr := strings.TrimSpace(env.Result.CertContent)
	if certPEMStr == "" {
		certPEMStr = strings.TrimSpace(env.Data.CertContent)
	}
	if certPEMStr == "" {
		return nil, fmt.Errorf("HOUP 未返回有效 certContent (HTTP %d): %s", resp.StatusCode, env.Message)
	}

	tlsCert, err := tls.X509KeyPair([]byte(certPEMStr), keyPEM)
	if err != nil {
		return nil, fmt.Errorf("校验签发证书与私钥失败: %w", err)
	}
	var notBefore, notAfter time.Time
	var subject string
	if len(tlsCert.Certificate) > 0 {
		if x509Cert, pErr := x509.ParseCertificate(tlsCert.Certificate[0]); pErr == nil {
			notBefore = x509Cert.NotBefore
			notAfter = x509Cert.NotAfter
			subject = x509Cert.Subject.String()
		}
	}

	encKey, err := auth.EncryptSecret(string(keyPEM))
	if err != nil {
		return nil, fmt.Errorf("加密私钥失败: %w", err)
	}
	now := time.Now()
	rec := &store.Certificate{
		ID:        DefaultCertID,
		DeviceID:  cm.deviceID,
		CertPEM:   certPEMStr,
		KeyPEMEnc: encKey,
		Subject:   subject,
		NotBefore: notBefore,
		NotAfter:  notAfter,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if cm.repo != nil {
		if err := cm.repo.SaveCertificate(rec); err != nil {
			return nil, err
		}
	}
	cm.mu.Lock()
	cm.tlsCert = &tlsCert
	cm.meta = rec
	cm.mu.Unlock()

	st := cm.GetStatus()
	return &st, nil
}

// GetStatus 返回脱敏证书状态
func (cm *CertManager) GetStatus() CertStatus {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	if cm.meta == nil || cm.tlsCert == nil {
		return CertStatus{HasCert: false, DeviceID: cm.deviceID}
	}
	needsRenew := !cm.meta.NotAfter.IsZero() && time.Until(cm.meta.NotAfter) < certRenewHorizon
	return CertStatus{
		HasCert:    true,
		DeviceID:   cm.meta.DeviceID,
		Subject:    cm.meta.Subject,
		NotBefore:  cm.meta.NotBefore,
		NotAfter:   cm.meta.NotAfter,
		NeedsRenew: needsRenew,
	}
}

// GetTLSConfig 返回可用于 HOUP mTLS 请求的 tls.Config
func (cm *CertManager) GetTLSConfig() *tls.Config {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	cfg := &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS12,
	}
	if cm.tlsCert != nil {
		cfg.Certificates = []tls.Certificate{*cm.tlsCert}
	}
	return cfg
}
