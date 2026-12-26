package houp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"hwdocsdown/internal/auth"
	"hwdocsdown/internal/config"
	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/proxy"
	"hwdocsdown/internal/store"
)

const (
	DefaultCertID     = "houp-client-default"
	DefaultIssueURL   = "https://houp.huawei.com/clientservice/v1/cert/icslite/issue"
	DefaultRenewURL   = "https://s.houp.huawei.com/clientservice/v1/cert/renew"
	settingClientMark = "houp_client_mark"
	certRenewHorizon  = 30 * 24 * time.Hour
)

// CertStatus 证书脱敏状态（不含任何私钥/PEM）
type CertStatus struct {
	HasCert    bool      `json:"hasCert"`
	DeviceID   string    `json:"deviceId"`
	Subject    string    `json:"subject,omitempty"`
	NotBefore  time.Time `json:"notBefore,omitempty"`
	NotAfter   time.Time `json:"notAfter,omitempty"`
	NeedsRenew bool      `json:"needsRenew"`
}

// CertManager 管理 HOUP mTLS 客户端证书（RSA-4096 + SHA512WithRSA，私钥经 DPAPI/AES 加密）
type CertManager struct {
	repo               *store.Repository
	httpClient         *http.Client
	authProv           crawler.AuthProvider
	issueURL           string
	renewURL           string
	deviceID           string
	keyBits            int
	insecureSkipVerify bool
	rootCAs            *x509.CertPool

	renewMu sync.Mutex
	mu      sync.RWMutex
	tlsCert *tls.Certificate
	meta    *store.Certificate
}

// generateRandomClientMark 对齐 ICSLite IcsLiteSplash.createClientMark：随机生成 32 位小写 hex + "Lite"（36 字符）
func generateRandomClientMark() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		logger.Warn("生成随机 HOUP clientMark 失败，回退为设备派生标识", zap.Error(err))
		return FormatClientMark("")
	}
	return hex.EncodeToString(buf) + "Lite"
}

func resolvePersistentClientMark(repo *store.Repository, fallbackDeviceID string) string {
	if repo != nil {
		if existing := strings.TrimSpace(repo.GetSetting(settingClientMark, "")); existing != "" {
			if len(existing) == 36 && strings.HasSuffix(existing, "Lite") {
				return existing
			}
			logger.Warn("本地 HOUP clientMark 格式无效，将重新生成", zap.Int("existingLength", len(existing)))
		}
		mark := generateRandomClientMark()
		if err := repo.SetSetting(settingClientMark, mark); err != nil {
			logger.Warn("持久化 HOUP clientMark 失败，重启后可能重新签发客户端证书", zap.Error(err))
		}
		return mark
	}
	return FormatClientMark(fallbackDeviceID)
}

// FormatClientMark 对齐 ICSLite IcsLiteSplash.createClientMark：生成 36 位 "<32位小写hex>Lite" 客户端标识
func FormatClientMark(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) == 36 && strings.HasSuffix(s, "Lite") {
		return s
	}
	if s == "" {
		s = auth.GetDeviceID()
	}
	sum := sha256.Sum256([]byte("icslite-client-mark|" + s))
	return hex.EncodeToString(sum[:16]) + "Lite"
}

// buildHOUPCookie 合并 Uniportal OAuth2 SSO Cookie 与系统设置中的自定义 Cookie（绝不记录明文）
func buildHOUPCookie(authProv crawler.AuthProvider) (cookieStr string, hasSSO bool, hasCustom bool) {
	var parts []string
	if authProv != nil {
		if sc := sanitizeCookieHeader(authProv.GetSSOCookie()); sc != "" {
			parts = append(parts, sc)
			hasSSO = true
		}
	}
	cfg := config.GetConfig()
	if cc := sanitizeCookieHeader(cfg.CustomCookie); cc != "" {
		parts = append(parts, cc)
		hasCustom = true
	}
	return strings.Join(parts, "; "), hasSSO, hasCustom
}

func sanitizeCookieHeader(raw string) string {
	s := strings.ReplaceAll(raw, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func NewCertManager(repo *store.Repository, deviceID string) *CertManager {
	if deviceID == "" {
		deviceID = auth.GetDeviceID()
	}
	if repo == nil {
		logger.Warn("HOUP 证书管理器未配置本地存储，签发的证书不会持久化，重启后需重新签发")
	}
	clientMark := resolvePersistentClientMark(repo, deviceID)
	cm := &CertManager{
		repo:       repo,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		issueURL:   DefaultIssueURL,
		renewURL:   DefaultRenewURL,
		deviceID:   clientMark,
		keyBits:    4096,
	}
	cm.loadFromRepo()
	logger.Debug("HOUP 证书管理器初始化完成",
		zap.String("deviceId", cm.deviceID),
		zap.Bool("hasCert", cm.GetStatus().HasCert),
	)
	return cm
}

// SetInsecureSkipVerify 显式控制是否跳过 TLS 服务端证书校验（默认 false，开启校验）
func (cm *CertManager) SetInsecureSkipVerify(skip bool) {
	cm.mu.Lock()
	cm.insecureSkipVerify = skip
	cm.mu.Unlock()
}

// SetRootCAs 注入自定义根证书池（供企业内网 CA 或 TLS 单元测试使用）
func (cm *CertManager) SetRootCAs(pool *x509.CertPool) {
	cm.mu.Lock()
	cm.rootCAs = pool
	cm.mu.Unlock()
}

// SetAuthProvider 注入 Uniportal OAuth2 认证提供者（供签发/续期证书自动附带登录态 Cookie）
func (cm *CertManager) SetAuthProvider(p crawler.AuthProvider) {
	cm.mu.Lock()
	cm.authProv = p
	cm.mu.Unlock()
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
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			logger.Debug("未从本地数据库加载到 HOUP mTLS 证书（尚未签发）")
		} else {
			logger.Warn("读取本地 HOUP 客户端证书记录失败，将视为未签发",
				zap.String("certId", DefaultCertID),
				zap.String("deviceId", cm.deviceID),
				zap.Error(err),
			)
		}
		return
	}
	if rec == nil || rec.CertPEM == "" || rec.KeyPEMEnc == "" {
		logger.Debug("本地 HOUP mTLS 证书记录为空（证书或私钥缺失），需重新签发",
			zap.String("certId", DefaultCertID),
			zap.Bool("hasCertPem", rec != nil && rec.CertPEM != ""),
			zap.Bool("hasKeyPem", rec != nil && rec.KeyPEMEnc != ""),
		)
		return
	}
	keyPEM, err := auth.DecryptSecret(rec.KeyPEMEnc)
	if err != nil {
		logger.Warn("解密本地 HOUP 客户端证书私钥失败，需重新签发",
			zap.String("certId", DefaultCertID),
			zap.String("deviceId", cm.deviceID),
			zap.Int("ciphertextBytes", len(rec.KeyPEMEnc)),
			zap.Error(err),
		)
		return
	}
	tlsCert, err := tls.X509KeyPair([]byte(rec.CertPEM), []byte(keyPEM))
	if err != nil {
		logger.Warn("解析本地 HOUP 客户端证书与私钥对失败，需重新签发",
			zap.String("certId", DefaultCertID),
			zap.String("subject", rec.Subject),
			zap.Error(err),
		)
		return
	}
	if len(tlsCert.Certificate) > 0 {
		x509Cert, pErr := x509.ParseCertificate(tlsCert.Certificate[0])
		if pErr == nil {
			if !matchesExpectedSubject(x509Cert, cm.deviceID) {
				logger.Warn("本地 HOUP 客户端证书 Subject CN 与当前 clientMark 不一致，忽略旧证书需重新签发",
					zap.String("certId", DefaultCertID),
					zap.String("certCN", x509Cert.Subject.CommonName),
					zap.String("expectedCN", cm.deviceID),
				)
				return
			}
		} else {
			logger.Warn("解析本地 HOUP 客户端证书 X.509 内容失败，跳过 Subject 校验",
				zap.String("certId", DefaultCertID),
				zap.Error(pErr),
			)
		}
	} else {
		logger.Warn("本地 HOUP 客户端证书链为空，跳过 Subject 校验", zap.String("certId", DefaultCertID))
	}
	cm.mu.Lock()
	cm.tlsCert = &tlsCert
	cm.meta = rec
	cm.mu.Unlock()
	logger.Info("已从本地数据库恢复 HOUP mTLS 客户端证书",
		zap.String("deviceId", rec.DeviceID),
		zap.String("subject", rec.Subject),
		zap.Time("notAfter", rec.NotAfter),
	)
}

func matchesExpectedSubject(cert *x509.Certificate, expectedCN string) bool {
	if cert == nil {
		return false
	}
	if strings.TrimSpace(cert.Subject.CommonName) != strings.TrimSpace(expectedCN) {
		return false
	}
	hasVal := func(list []string, want string) bool {
		for _, v := range list {
			if strings.EqualFold(strings.TrimSpace(v), want) {
				return true
			}
		}
		return false
	}
	return hasVal(cert.Subject.Country, "CN") &&
		hasVal(cert.Subject.Organization, "Huawei") &&
		hasVal(cert.Subject.OrganizationalUnit, "ICS_LITE")
}

// GenerateKeyAndCSR 生成 RSA-4096 私钥与 SHA512WithRSA CSR（Subject: C=CN, O=Huawei, OU=ICS_LITE, CN=<deviceId>）
func (cm *CertManager) GenerateKeyAndCSR() (keyPEM []byte, csrPEM []byte, err error) {
	bits := cm.keyBits
	if bits == 0 {
		bits = 4096
	}
	start := time.Now()
	logger.Debug("开始生成 HOUP 客户端 RSA 密钥与 CSR",
		zap.Int("keyBits", bits),
		zap.String("cn", cm.deviceID),
	)
	priv, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		logger.Error("生成 HOUP RSA 密钥失败", zap.Int("keyBits", bits), zap.Error(err))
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
		logger.Error("生成 HOUP CSR 失败", zap.Error(err))
		return nil, nil, fmt.Errorf("生成 CSR 失败: %w", err)
	}
	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		logger.Error("编码 PKCS#8 私钥失败", zap.Error(err))
		return nil, nil, fmt.Errorf("编码 PKCS#8 私钥失败: %w", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8Bytes})
	csrPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	logger.Debug("HOUP RSA 密钥与 CSR 生成完成",
		zap.Int("keyBits", bits),
		zap.Int("csrBytes", len(csrPEM)),
		zap.Duration("elapsed", time.Since(start)),
	)
	return keyPEM, csrPEM, nil
}

// IssueCert 向 HOUP 提交 CSR 签发客户端证书并加密持久化私钥
func (cm *CertManager) IssueCert(ctx context.Context) (*CertStatus, error) {
	logger.Info("开始向 HOUP 申请签发 mTLS 客户端证书",
		zap.String("endpoint", cm.issueURL),
		zap.String("deviceId", cm.deviceID),
	)
	keyPEM, csrPEM, err := cm.GenerateKeyAndCSR()
	if err != nil {
		return nil, err
	}
	return cm.submitCSR(ctx, cm.issueURL, keyPEM, csrPEM, false)
}

// RenewCert 当证书距过期不足 30 天时向 s.houp.huawei.com 续期（强制使用当前 mTLS 证书认证）
func (cm *CertManager) RenewCert(ctx context.Context) (*CertStatus, error) {
	cm.mu.RLock()
	hasCert := cm.tlsCert != nil
	cm.mu.RUnlock()
	if !hasCert {
		logger.Warn("尝试续期 HOUP 客户端证书，但当前未持有有效证书",
			zap.String("endpoint", cm.renewURL),
			zap.String("deviceId", cm.deviceID),
		)
		return nil, fmt.Errorf("当前未持有有效的 HOUP 客户端证书，无法续期，请先执行签发")
	}
	logger.Info("开始向 HOUP 续期 mTLS 客户端证书",
		zap.String("endpoint", cm.renewURL),
		zap.String("deviceId", cm.deviceID),
	)
	keyPEM, csrPEM, err := cm.GenerateKeyAndCSR()
	if err != nil {
		return nil, err
	}
	return cm.submitCSR(ctx, cm.renewURL, keyPEM, csrPEM, true)
}

// EnsureValidCert 对齐 ICSLite CertificateInterceptor：在 HOUP 请求前以单飞方式自动检查并续期临近过期证书
func (cm *CertManager) EnsureValidCert(ctx context.Context) error {
	st := cm.GetStatus()
	if !st.HasCert || !st.NeedsRenew {
		return nil
	}
	cm.renewMu.Lock()
	defer cm.renewMu.Unlock()
	st = cm.GetStatus()
	if !st.HasCert || !st.NeedsRenew {
		logger.Debug("HOUP 客户端证书续期检查通过（无需续期或已由其他请求完成）",
			zap.String("deviceId", st.DeviceID),
			zap.Bool("hasCert", st.HasCert),
			zap.Bool("needsRenew", st.NeedsRenew),
		)
		return nil
	}
	if !st.NotAfter.IsZero() && time.Now().After(st.NotAfter) {
		logger.Warn("HOUP 客户端证书已过期，将尝试用现有证书发起续期（可能因 mTLS 握手失败）",
			zap.String("deviceId", st.DeviceID),
			zap.Time("notAfter", st.NotAfter),
		)
	}
	_, err := cm.RenewCert(ctx)
	return err
}

func (cm *CertManager) clientForCSR(endpoint string, useMTLS bool) *http.Client {
	cm.mu.RLock()
	baseClient := cm.httpClient
	hasCert := cm.tlsCert != nil
	rootCAs := cm.rootCAs
	skipVerify := cm.insecureSkipVerify
	cm.mu.RUnlock()

	var tr *http.Transport
	if baseClient != nil {
		if baseTr, ok := baseClient.Transport.(*http.Transport); ok && baseTr != nil {
			tr = baseTr.Clone()
		}
	}
	if tr == nil {
		tr = &http.Transport{
			Proxy:           proxy.GlobalProxyFunc,
			MaxIdleConns:    10,
			IdleConnTimeout: 60 * time.Second,
		}
	}
	if useMTLS && hasCert && strings.HasPrefix(strings.ToLower(endpoint), "https://") {
		tr.TLSClientConfig = cm.GetTLSConfig()
	} else if strings.HasPrefix(strings.ToLower(endpoint), "https://") && (rootCAs != nil || skipVerify) {
		tlsCfg := &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: skipVerify,
			RootCAs:            rootCAs,
		}
		tr.TLSClientConfig = tlsCfg
	}
	timeout := 30 * time.Second
	if baseClient != nil && baseClient.Timeout > 0 {
		timeout = baseClient.Timeout
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}

func extractCertContentFromRaw(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var obj struct {
		CertContent string `json:"certContent"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil && strings.TrimSpace(obj.CertContent) != "" {
		return strings.TrimSpace(obj.CertContent)
	}
	var str string
	if err := json.Unmarshal(trimmed, &str); err == nil && strings.TrimSpace(str) != "" {
		if err2 := json.Unmarshal([]byte(str), &obj); err2 == nil && strings.TrimSpace(obj.CertContent) != "" {
			return strings.TrimSpace(obj.CertContent)
		}
		if strings.Contains(str, "BEGIN CERTIFICATE") {
			return strings.TrimSpace(str)
		}
	}
	return ""
}

func normalizeCertPEM(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "-----BEGIN CERTIFICATE-----") {
		return s
	}
	return "-----BEGIN CERTIFICATE-----\n" + s + "\n-----END CERTIFICATE-----\n"
}

func formatHOUPCode(v interface{}) string {
	if v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		return fmt.Sprintf("%.0f", t)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	}
}

func truncateSnippet(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func (cm *CertManager) submitCSR(ctx context.Context, endpoint string, keyPEM, csrPEM []byte, useMTLS bool) (*CertStatus, error) {
	// 对齐 ICSLite NetWorkMainHelper.getBodyFromParam / NetWorkHelper.getBodyJson：
	// HOUP 证书接口要求 application/json; charset=utf-8 的 JSON 请求体 {"certReqFile": "<PEM CSR>"}
	payloadBytes, err := json.Marshal(map[string]string{
		"certReqFile": string(csrPEM),
	})
	if err != nil {
		logger.Error("编码 HOUP CSR 请求体失败", zap.String("endpoint", endpoint), zap.Error(err))
		return nil, fmt.Errorf("编码 CSR 请求体失败: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(payloadBytes))
	if err != nil {
		logger.Error("构造 HOUP CSR 请求失败", zap.String("endpoint", endpoint), zap.Error(err))
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", crawler.BuildICSLiteUserAgent("zh", "enterprise"))
	req.Header.Set("lang", "zh")

	cm.mu.RLock()
	authProv := cm.authProv
	cm.mu.RUnlock()

	cookieStr, hasSSO, hasCustom := buildHOUPCookie(authProv)
	if cookieStr != "" {
		req.Header.Set("Cookie", cookieStr)
	} else {
		logger.Warn("请求 HOUP 证书接口时未检测到登录态 Cookie（未登录华为账号且未配置自定义 Cookie）",
			zap.String("endpoint", endpoint),
		)
	}

	client := cm.clientForCSR(endpoint, useMTLS)
	logger.Debug("发送 HOUP 证书签发/续期 HTTP 请求",
		zap.String("endpoint", endpoint),
		zap.Bool("useMTLS", useMTLS),
		zap.Bool("hasCert", cm.GetStatus().HasCert),
		zap.Bool("hasSsoCookie", hasSSO),
		zap.Bool("hasCustomCookie", hasCustom),
		zap.Int("payloadBytes", len(payloadBytes)),
	)

	start := time.Now()
	resp, err := client.Do(req)
	latency := time.Since(start)
	if err != nil {
		logger.Error("请求 HOUP 证书服务网络失败",
			zap.String("endpoint", endpoint),
			zap.Bool("useMTLS", useMTLS),
			zap.Bool("hasCert", cm.GetStatus().HasCert),
			zap.Bool("hasSsoCookie", hasSSO),
			zap.Bool("hasCustomCookie", hasCustom),
			zap.Duration("latency", latency),
			zap.Error(err),
		)
		return nil, fmt.Errorf("请求 HOUP 证书服务失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		logger.Error("读取 HOUP 证书服务响应体失败",
			zap.String("endpoint", endpoint),
			zap.Int("status", resp.StatusCode),
			zap.Bool("useMTLS", useMTLS),
			zap.Duration("latency", latency),
			zap.Error(err),
		)
		return nil, err
	}

	logger.Debug("收到 HOUP 证书服务响应",
		zap.String("endpoint", endpoint),
		zap.Int("status", resp.StatusCode),
		zap.Int("bodyBytes", len(body)),
		zap.Duration("latency", latency),
	)

	var env struct {
		Code     interface{}     `json:"code"`
		Message  string          `json:"message"`
		Msg      string          `json:"msg"`
		ErrorMsg string          `json:"errorMsg"`
		Cause    string          `json:"cause"`
		Action   string          `json:"action"`
		Result   json.RawMessage `json:"result"`
		Data     json.RawMessage `json:"data"`
	}
	parseErr := json.Unmarshal(body, &env)
	codeStr := formatHOUPCode(env.Code)
	errDetail := strings.TrimSpace(env.Message)
	if errDetail == "" {
		errDetail = strings.TrimSpace(env.Msg)
	}
	if errDetail == "" {
		errDetail = strings.TrimSpace(env.ErrorMsg)
	}
	if cause := strings.TrimSpace(env.Cause); cause != "" {
		if errDetail != "" {
			errDetail += " (" + cause + ")"
		} else {
			errDetail = cause
		}
	}
	if errDetail == "" {
		errDetail = truncateSnippet(string(body), 300)
	}

	if resp.StatusCode == http.StatusUnauthorized || strings.EqualFold(codeStr, "houp-119-30001") {
		logger.Warn("HOUP 证书服务鉴权失败（需要华为账号登录态）",
			zap.String("endpoint", endpoint),
			zap.Int("status", resp.StatusCode),
			zap.String("code", codeStr),
			zap.String("detail", errDetail),
			zap.Bool("hasSsoCookie", hasSSO),
			zap.Bool("hasCustomCookie", hasCustom),
		)
		return nil, fmt.Errorf("HOUP 签发证书需要华为账号登录态 (HTTP %d, code=%s: %s)，请先在【系统设置】中通过华为账号登录或粘贴已登录的 Cookie 后重试", resp.StatusCode, codeStr, errDetail)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Warn("HOUP 证书服务返回非 2xx 响应",
			zap.String("endpoint", endpoint),
			zap.Int("status", resp.StatusCode),
			zap.String("code", codeStr),
			zap.String("detail", errDetail),
			zap.Bool("useMTLS", useMTLS),
			zap.Bool("hasSsoCookie", hasSSO),
			zap.Bool("hasCustomCookie", hasCustom),
		)
	}

	if parseErr != nil {
		logger.Error("解析 HOUP 证书 JSON 响应失败",
			zap.String("endpoint", endpoint),
			zap.Int("status", resp.StatusCode),
			zap.String("code", codeStr),
			zap.Bool("useMTLS", useMTLS),
			zap.Duration("latency", latency),
			zap.String("bodySnippet", truncateSnippet(string(body), 300)),
			zap.Error(parseErr),
		)
		return nil, fmt.Errorf("解析 HOUP 证书响应失败 (HTTP %d): %w (响应片段: %s)", resp.StatusCode, parseErr, truncateSnippet(string(body), 200))
	}

	certPEMStr := extractCertContentFromRaw(env.Result)
	if certPEMStr == "" {
		certPEMStr = extractCertContentFromRaw(env.Data)
	}
	if certPEMStr == "" {
		logger.Error("HOUP 未返回有效 certContent",
			zap.String("endpoint", endpoint),
			zap.Int("status", resp.StatusCode),
			zap.String("code", codeStr),
			zap.String("detail", errDetail),
			zap.String("action", strings.TrimSpace(env.Action)),
			zap.Bool("useMTLS", useMTLS),
			zap.Bool("hasSsoCookie", hasSSO),
			zap.Bool("hasCustomCookie", hasCustom),
			zap.Duration("latency", latency),
			zap.String("bodySnippet", truncateSnippet(string(body), 400)),
		)
		if codeStr != "" {
			return nil, fmt.Errorf("HOUP 未返回有效 certContent (HTTP %d, code=%s): %s", resp.StatusCode, codeStr, errDetail)
		}
		return nil, fmt.Errorf("HOUP 未返回有效 certContent (HTTP %d): %s", resp.StatusCode, errDetail)
	}
	certPEMStr = normalizeCertPEM(certPEMStr)

	tlsCert, err := tls.X509KeyPair([]byte(certPEMStr), keyPEM)
	if err != nil {
		logger.Error("校验 HOUP 签发证书与本地私钥失败",
			zap.String("endpoint", endpoint),
			zap.Int("status", resp.StatusCode),
			zap.String("code", codeStr),
			zap.Error(err),
		)
		return nil, fmt.Errorf("校验签发证书与私钥失败: %w", err)
	}
	var notBefore, notAfter time.Time
	var subject string
	if len(tlsCert.Certificate) > 0 {
		x509Cert, pErr := x509.ParseCertificate(tlsCert.Certificate[0])
		if pErr != nil {
			logger.Error("解析 HOUP 签发 X509 证书失败",
				zap.String("endpoint", endpoint),
				zap.Int("status", resp.StatusCode),
				zap.String("code", codeStr),
				zap.Error(pErr),
			)
			return nil, fmt.Errorf("解析 HOUP 签发 X509 证书失败: %w", pErr)
		}
		if !matchesExpectedSubject(x509Cert, cm.deviceID) {
			logger.Error("HOUP 签发证书 Subject 不符合预期，拒绝安装证书",
				zap.String("endpoint", endpoint),
				zap.String("subject", x509Cert.Subject.String()),
				zap.String("expectedCN", cm.deviceID),
			)
			return nil, fmt.Errorf("HOUP 签发证书 Subject 不符合预期 (got=%q, expectedCN=%q)", x509Cert.Subject.String(), cm.deviceID)
		}
		notBefore = x509Cert.NotBefore
		notAfter = x509Cert.NotAfter
		subject = x509Cert.Subject.String()
	}

	encKey, err := auth.EncryptSecret(string(keyPEM))
	if err != nil {
		logger.Error("加密 HOUP 客户端私钥失败", zap.Error(err))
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
			logger.Error("持久化 HOUP 客户端证书到数据库失败",
				zap.String("certId", DefaultCertID),
				zap.String("deviceId", cm.deviceID),
				zap.Error(err),
			)
			return nil, err
		}
	}
	cm.mu.Lock()
	cm.tlsCert = &tlsCert
	cm.meta = rec
	cm.mu.Unlock()

	logger.Info("HOUP mTLS 客户端证书签发/续期成功",
		zap.String("endpoint", endpoint),
		zap.String("deviceId", cm.deviceID),
		zap.String("subject", subject),
		zap.Time("notBefore", notBefore),
		zap.Time("notAfter", notAfter),
		zap.Duration("latency", latency),
	)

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

// GetTLSConfig 返回可用于 HOUP mTLS 请求的 tls.Config（默认开启服务端证书与主机名校验）
func (cm *CertManager) GetTLSConfig() *tls.Config {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	cfg := &tls.Config{
		InsecureSkipVerify: cm.insecureSkipVerify,
		RootCAs:            cm.rootCAs,
		MinVersion:         tls.VersionTLS12,
	}
	if cm.tlsCert != nil {
		cfg.Certificates = []tls.Certificate{*cm.tlsCert}
	}
	return cfg
}

// GetNonMTLSTLSConfig 返回不带 HOUP 客户端证书的普通 TLS 配置（用于 support.huawei.com）
func (cm *CertManager) GetNonMTLSTLSConfig() *tls.Config {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return &tls.Config{
		InsecureSkipVerify: cm.insecureSkipVerify,
		RootCAs:            cm.rootCAs,
		MinVersion:         tls.VersionTLS12,
	}
}
