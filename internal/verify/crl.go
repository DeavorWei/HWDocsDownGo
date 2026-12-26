package verify

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/proxy"
)

//go:embed embedded_huawei.crl
var embeddedHuaweiCRL []byte

type revokedEntry struct {
	Serial         *big.Int
	RevocationTime time.Time
	ReasonCode     int
}

// CRLManager 管理华为官方 CRL 吊销列表下载、内嵌兜底、签发者验签与按签发者+时间点核验吊销状态
type CRLManager struct {
	cachePath   string
	crlURL      string
	httpClient  *http.Client
	rootCAs     *x509.CertPool
	issuerCerts []*x509.Certificate

	mu              sync.RWMutex
	revokedByIssuer map[string]map[string]revokedEntry
	revokedCount    int
	updatedAt       time.Time
	nextUpdate      time.Time
	loadedFrom      string
}

func parseDefaultHuaweiRootCert() *x509.Certificate {
	blk, _ := pem.Decode([]byte(HuaweiIntegrityRootCAG2PEM))
	if blk == nil {
		return nil
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return nil
	}
	return cert
}

func NewCRLManager(cacheDir string) *CRLManager {
	if cacheDir == "" {
		cacheDir = filepath.Join("HWDDGoData", "verify")
	}
	var issuers []*x509.Certificate
	if root := parseDefaultHuaweiRootCert(); root != nil {
		issuers = append(issuers, root)
	} else {
		logger.Warn("解析内置华为完整性根证书失败，CRL 签发者信任链不可用")
	}
	m := &CRLManager{
		cachePath:       filepath.Join(cacheDir, "huawei.crl"),
		crlURL:          HuaweiCRLURL,
		issuerCerts:     issuers,
		revokedByIssuer: make(map[string]map[string]revokedEntry),
	}
	if err := m.loadFromDisk(); err != nil {
		// 磁盘缓存不存在或解析失败时，回退至打包内置的华为官方 libsign_crls.crl
		if os.IsNotExist(err) {
			logger.Debug("未找到磁盘 CRL 缓存，回退使用内置 CRL", zap.String("cachePath", m.cachePath))
		} else {
			logger.Warn("加载磁盘 CRL 缓存失败，回退使用内置 CRL",
				zap.String("cachePath", m.cachePath),
				zap.Error(err),
			)
		}
		if len(embeddedHuaweiCRL) > 0 {
			if eErr := m.LoadCRLBytes(embeddedHuaweiCRL); eErr == nil {
				m.mu.Lock()
				m.loadedFrom = "embedded"
				m.mu.Unlock()
				logger.Info("已加载内置华为默认 CRL",
					zap.Int("revokedCount", m.Count()),
					zap.Time("nextUpdate", m.NextUpdate()),
				)
			} else {
				logger.Warn("加载内置华为默认 CRL 失败", zap.Error(eErr))
			}
		} else {
			logger.Warn("未找到磁盘 CRL 缓存且内置 CRL 为空，CRL 吊销检查可能不生效", zap.String("cachePath", m.cachePath))
		}
	}
	return m
}

func (m *CRLManager) SetCRLURL(u string) {
	m.mu.Lock()
	m.crlURL = u
	m.mu.Unlock()
}

// SetRootCAs 注入自定义 TLS 根证书池（供企业 CA 或 HTTPS 单元测试使用）
func (m *CRLManager) SetRootCAs(pool *x509.CertPool) {
	m.mu.Lock()
	m.rootCAs = pool
	m.mu.Unlock()
}

// SetHTTPClient 注入自定义 HTTP 客户端（供测试使用）
func (m *CRLManager) SetHTTPClient(client *http.Client) {
	m.mu.Lock()
	m.httpClient = client
	m.mu.Unlock()
}

// SetIssuerCerts 配置用于校验 CRL 签名的可信签发者证书列表
func (m *CRLManager) SetIssuerCerts(certs []*x509.Certificate) {
	m.mu.Lock()
	m.issuerCerts = append([]*x509.Certificate(nil), certs...)
	m.mu.Unlock()
}

func (m *CRLManager) loadFromDisk() error {
	data, err := os.ReadFile(m.cachePath)
	if err != nil {
		return err
	}
	if err := m.LoadCRLBytes(data); err != nil {
		return err
	}
	m.mu.Lock()
	m.loadedFrom = "disk"
	m.mu.Unlock()
	logger.Info("已从磁盘缓存加载华为 CRL",
		zap.String("cachePath", m.cachePath),
		zap.Int("revokedCount", m.Count()),
		zap.Time("nextUpdate", m.NextUpdate()),
	)
	return nil
}

type parsedCRL struct {
	RawIssuer  []byte
	IssuerName string
	ThisUpdate time.Time
	NextUpdate time.Time
	Entries    []revokedEntry
	checkSig   func(issuer *x509.Certificate) error
}

func crlIssuerKey(rawIssuer []byte, issuerName string) string {
	if len(rawIssuer) > 0 {
		return "raw:" + hex.EncodeToString(rawIssuer)
	}
	return "name:" + issuerName
}

func parseSingleCRL(der []byte) (*parsedCRL, error) {
	if rl, err := x509.ParseRevocationList(der); err == nil {
		entries := make([]revokedEntry, 0, len(rl.RevokedCertificateEntries))
		for _, entry := range rl.RevokedCertificateEntries {
			if entry.SerialNumber != nil {
				entries = append(entries, revokedEntry{
					Serial:         entry.SerialNumber,
					RevocationTime: entry.RevocationTime.UTC(),
					ReasonCode:     entry.ReasonCode,
				})
			}
		}
		return &parsedCRL{
			RawIssuer:  rl.RawIssuer,
			IssuerName: rl.Issuer.String(),
			ThisUpdate: rl.ThisUpdate,
			NextUpdate: rl.NextUpdate,
			Entries:    entries,
			checkSig:   func(issuer *x509.Certificate) error { return rl.CheckSignatureFrom(issuer) },
		}, nil
	}

	// 兼容华为官方 X.509 v1 CRL（libsign_crls.crl 省略 v2 version 字段，x509.ParseRevocationList 会报 unsupported crl version）
	//nolint:staticcheck // 需要兼容华为官方 X.509 v1 CRL
	certList, err := x509.ParseDERCRL(der)
	if err != nil {
		return nil, fmt.Errorf("解析 CRL 失败: %w", err)
	}
	rawIssuer, rawErr := asn1.Marshal(certList.TBSCertList.Issuer)
	if rawErr != nil {
		logger.Debug("序列化 CRL 签发者名称失败，将按名称匹配签发者", zap.Error(rawErr))
	}
	var issuerName pkix.Name
	issuerName.FillFromRDNSequence(&certList.TBSCertList.Issuer)
	entries := make([]revokedEntry, 0, len(certList.TBSCertList.RevokedCertificates))
	for _, entry := range certList.TBSCertList.RevokedCertificates {
		if entry.SerialNumber != nil {
			entries = append(entries, revokedEntry{
				Serial:         entry.SerialNumber,
				RevocationTime: entry.RevocationTime.UTC(),
			})
		}
	}
	return &parsedCRL{
		RawIssuer:  rawIssuer,
		IssuerName: issuerName.String(),
		ThisUpdate: certList.TBSCertList.ThisUpdate,
		NextUpdate: certList.TBSCertList.NextUpdate,
		Entries:    entries,
		checkSig:   func(issuer *x509.Certificate) error { return issuer.CheckCRLSignature(certList) },
	}, nil
}

const maxCRLZipExtractBytes = 10 * 1024 * 1024

// extractCRLAndCertsFromZip 对齐 ICSLite CrlUpdateServiceHandler：华为官方 CRL 端点下发 libsign.zip，
// 内含 libsign_crls.crl 与可能的 CA 证书文件，需自动检测 ZIP 魔数并安全解压提取。
func extractCRLAndCertsFromZip(raw []byte) ([]*parsedCRL, []*x509.Certificate, bool, error) {
	if len(raw) < 4 || raw[0] != 'P' || raw[1] != 'K' || raw[2] != 0x03 || raw[3] != 0x04 {
		return nil, nil, false, nil
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, nil, true, fmt.Errorf("打开 CRL ZIP 包失败: %w", err)
	}
	var lists []*parsedCRL
	var certs []*x509.Certificate
	var totalRead int64
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		ext := filepath.Ext(f.Name)
		lowExt := string(bytes.ToLower([]byte(ext)))
		if lowExt != ".crl" && lowExt != ".crt" && lowExt != ".cer" && lowExt != ".pem" {
			continue
		}
		rc, oErr := f.Open()
		if oErr != nil {
			return nil, nil, true, oErr
		}
		remain := maxCRLZipExtractBytes - totalRead
		if remain <= 0 {
			_ = rc.Close()
			return nil, nil, true, fmt.Errorf("CRL ZIP 解压体积超出安全上限 (%d 字节)", maxCRLZipExtractBytes)
		}
		entryBytes, rErr := io.ReadAll(io.LimitReader(rc, remain+1))
		_ = rc.Close()
		if rErr != nil {
			return nil, nil, true, rErr
		}
		totalRead += int64(len(entryBytes))
		if totalRead > maxCRLZipExtractBytes {
			return nil, nil, true, fmt.Errorf("CRL ZIP 解压体积超出安全上限 (%d 字节)", maxCRLZipExtractBytes)
		}
		if subLists, subCerts, pErr := parseCRLAndCertBundle(entryBytes); pErr == nil {
			lists = append(lists, subLists...)
			certs = append(certs, subCerts...)
		} else if cert, cErr := x509.ParseCertificate(entryBytes); cErr == nil {
			certs = append(certs, cert)
		} else {
			logger.Debug("CRL ZIP 内文件无法解析为 CRL 或证书，已跳过",
				zap.String("entry", f.Name),
				zap.Int("entryBytes", len(entryBytes)),
				zap.String("parseCrlError", pErr.Error()),
				zap.String("parseCertError", cErr.Error()),
			)
		}
	}
	if len(lists) == 0 {
		return nil, nil, true, fmt.Errorf("CRL ZIP 包中未解析出有效 CRL 条目")
	}
	return lists, certs, true, nil
}

// parseCRLAndCertBundle 对齐 ICSLite FileToX509.extractCRLsAndCerts：
// 华为官方 libsign_crls.crl 为多个 DER/PEM X.509 CRL 与中间 CA 证书串联混装包（亦支持官方 libsign.zip），需同时提取 CRL 与证书。
func parseCRLAndCertBundle(raw []byte) ([]*parsedCRL, []*x509.Certificate, error) {
	if len(raw) == 0 {
		return nil, nil, fmt.Errorf("CRL 数据为空")
	}
	if zLists, zCerts, isZip, zErr := extractCRLAndCertsFromZip(raw); isZip {
		return zLists, zCerts, zErr
	}
	var lists []*parsedCRL
	var certs []*x509.Certificate

	if bytes.Contains(raw, []byte("-----BEGIN")) {
		rest := bytes.TrimSpace(raw)
		for len(rest) > 0 {
			blk, next := pem.Decode(rest)
			if blk == nil {
				break
			}
			rest = bytes.TrimSpace(next)
			if cert, cErr := x509.ParseCertificate(blk.Bytes); cErr == nil {
				certs = append(certs, cert)
				continue
			}
			if list, err := parseSingleCRL(blk.Bytes); err == nil {
				lists = append(lists, list)
			} else {
				logger.Debug("CRL PEM 块无法解析为证书或 CRL，已跳过",
					zap.Int("blockBytes", len(blk.Bytes)),
					zap.Error(err),
				)
			}
		}
		if len(lists) == 0 {
			return nil, nil, fmt.Errorf("未在 PEM 数据中解析出有效 CRL")
		}
		return lists, certs, nil
	}

	// 支持单个 DER CRL 或多个串联的 DER ASN.1 CRL + X.509 证书混装包（绝不可对二进制 DER 执行 TrimSpace）
	rest := raw
	for len(rest) > 0 {
		var elem asn1.RawValue
		next, err := asn1.Unmarshal(rest, &elem)
		if err != nil {
			if len(lists) > 0 {
				break
			}
			return nil, nil, fmt.Errorf("解析 CRL DER 结构失败: %w", err)
		}
		if list, pErr := parseSingleCRL(elem.FullBytes); pErr == nil {
			lists = append(lists, list)
		} else if cert, cErr := x509.ParseCertificate(elem.FullBytes); cErr == nil {
			certs = append(certs, cert)
		} else {
			return nil, nil, pErr
		}
		rest = next
	}
	if len(lists) == 0 {
		return nil, nil, fmt.Errorf("未解析出有效 CRL")
	}
	return lists, certs, nil
}

// LoadCRLBytes 解析 DER/PEM CRL 并强制使用可信签发者证书验签后加载（绝不接受未验签或未知签发者的 CRL）
func (m *CRLManager) LoadCRLBytes(der []byte) error {
	m.mu.RLock()
	issuers := append([]*x509.Certificate(nil), m.issuerCerts...)
	m.mu.RUnlock()
	if len(issuers) == 0 {
		return fmt.Errorf("未配置任何可信 CRL 签发者证书，拒绝加载未验签 CRL")
	}
	return m.loadCRLBytesInternal(der, issuers, true)
}

// LoadCRLBytesWithIssuer 强制使用指定签发者证书校验 CRL 签名后加载
func (m *CRLManager) LoadCRLBytesWithIssuer(der []byte, issuer *x509.Certificate) error {
	if issuer == nil {
		return fmt.Errorf("CRL 签发者证书不能为空")
	}
	return m.loadCRLBytesInternal(der, []*x509.Certificate{issuer}, true)
}

func (m *CRLManager) loadCRLBytesInternal(der []byte, issuers []*x509.Certificate, requireIssuerMatch bool) error {
	lists, bundledCerts, err := parseCRLAndCertBundle(der)
	if err != nil {
		return err
	}

	// 将通过现有可信根链验证的随包中间证书加入可用签发者集合，以校验中间 CA 签发的 CRL
	effectiveIssuers := append([]*x509.Certificate(nil), issuers...)
	if len(bundledCerts) > 0 && len(issuers) > 0 {
		rootPool := x509.NewCertPool()
		interPool := x509.NewCertPool()
		for _, r := range issuers {
			if r != nil {
				rootPool.AddCert(r)
			}
		}
		for _, c := range bundledCerts {
			interPool.AddCert(c)
		}
		for _, c := range bundledCerts {
			if _, vErr := c.Verify(x509.VerifyOptions{
				Roots:         rootPool,
				Intermediates: interPool,
				KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
			}); vErr == nil {
				effectiveIssuers = append(effectiveIssuers, c)
			}
		}
	}

	byIssuer := make(map[string]map[string]revokedEntry)
	totalEntries := 0
	var latestNextUpdate time.Time
	now := time.Now()

	for _, list := range lists {
		// 1. 签发者与密码学签名校验
		matchedIssuer := false
		for _, issuer := range effectiveIssuers {
			if issuer == nil {
				continue
			}
			if bytes.Equal(list.RawIssuer, issuer.RawSubject) || list.IssuerName == issuer.Subject.String() {
				matchedIssuer = true
				if err := list.checkSig(issuer); err != nil {
					return fmt.Errorf("CRL 签名校验失败 (issuer=%s): %w", list.IssuerName, err)
				}
				break
			}
		}
		if requireIssuerMatch && !matchedIssuer {
			return fmt.Errorf("CRL 签发者 (%s) 与预期签发者不匹配", list.IssuerName)
		}

		// 2. 时间窗口检查（已过 NextUpdate 记录告警但仍保留既有吊销记录供离线校验）
		if !list.ThisUpdate.IsZero() && now.Add(5*time.Minute).Before(list.ThisUpdate) {
			return fmt.Errorf("CRL 生效时间尚未到达 (thisUpdate=%s)", list.ThisUpdate.Format(time.RFC3339))
		}
		if !list.NextUpdate.IsZero() {
			if list.NextUpdate.After(latestNextUpdate) {
				latestNextUpdate = list.NextUpdate
			}
			if now.After(list.NextUpdate) {
				logger.Warn("加载的 CRL 已超过 NextUpdate，建议联网刷新最新 CRL",
					zap.String("issuer", list.IssuerName),
					zap.Time("nextUpdate", list.NextUpdate),
				)
			}
		}

		ikey := crlIssuerKey(list.RawIssuer, list.IssuerName)
		bucket, ok := byIssuer[ikey]
		if !ok {
			bucket = make(map[string]revokedEntry)
			byIssuer[ikey] = bucket
		}
		for _, entry := range list.Entries {
			if entry.Serial == nil {
				continue
			}
			sKey := entry.Serial.String()
			if _, exists := bucket[sKey]; !exists {
				totalEntries++
			}
			bucket[sKey] = entry
		}
	}

	m.mu.Lock()
	m.revokedByIssuer = byIssuer
	m.revokedCount = totalEntries
	m.updatedAt = now
	m.nextUpdate = latestNextUpdate
	m.mu.Unlock()
	return nil
}

// Update 下载并缓存最新 CRL（默认开启 TLS 服务端证书校验）
func (m *CRLManager) Update(ctx context.Context) (int, error) {
	m.mu.RLock()
	crlURL := m.crlURL
	customClient := m.httpClient
	rootCAs := m.rootCAs
	m.mu.RUnlock()

	start := time.Now()
	client := customClient
	if client == nil {
		client = &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				Proxy: proxy.GlobalProxyFunc,
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
					RootCAs:    rootCAs,
				},
			},
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, crlURL, nil)
	if err != nil {
		logger.Warn("构造 CRL 下载请求失败", zap.String("url", crlURL), zap.Error(err))
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		logger.Warn("下载 CRL 失败",
			zap.String("url", crlURL),
			zap.Duration("elapsed", time.Since(start)),
			zap.Error(err),
		)
		return 0, fmt.Errorf("下载 CRL 失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		logger.Warn("下载 CRL 返回非 200 状态码",
			zap.String("url", crlURL),
			zap.Int("status", resp.StatusCode),
			zap.Duration("elapsed", time.Since(start)),
		)
		return 0, fmt.Errorf("下载 CRL HTTP 错误: %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		logger.Warn("读取 CRL 响应体失败",
			zap.String("url", crlURL),
			zap.Int("partialBytes", len(data)),
			zap.Duration("elapsed", time.Since(start)),
			zap.Error(err),
		)
		return 0, err
	}
	if err := m.LoadCRLBytes(data); err != nil {
		logger.Warn("解析或验签下载的 CRL 失败",
			zap.String("url", crlURL),
			zap.Int("bytes", len(data)),
			zap.Duration("elapsed", time.Since(start)),
			zap.Error(err),
		)
		return 0, err
	}
	cacheWritten := false
	cacheDir := filepath.Dir(m.cachePath)
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		logger.Error("创建 CRL 缓存目录失败，新 CRL 将无法持久化",
			zap.String("dir", cacheDir),
			zap.Error(err),
		)
	} else if err := os.WriteFile(m.cachePath, data, 0644); err != nil {
		logger.Error("写入 CRL 磁盘缓存失败，新 CRL 将无法持久化",
			zap.String("cachePath", m.cachePath),
			zap.Error(err),
		)
	} else {
		cacheWritten = true
	}
	m.mu.Lock()
	m.loadedFrom = "network"
	m.mu.Unlock()
	revokedCount := m.Count()
	logger.Info("CRL 更新完成",
		zap.String("url", crlURL),
		zap.Int("revokedCount", revokedCount),
		zap.Int("bytes", len(data)),
		zap.Bool("cacheWritten", cacheWritten),
		zap.Duration("elapsed", time.Since(start)),
		zap.Time("nextUpdate", m.NextUpdate()),
	)
	return revokedCount, nil
}

// IsRevokedAt 按证书签发者 + 序列号 + 验证时间点核验是否已吊销（默认作为叶子签名证书校验）
func (m *CRLManager) IsRevokedAt(cert *x509.Certificate, at time.Time) bool {
	return m.IsRevokedAtForRole(cert, at, false)
}

// IsRevokedAtForRole 对齐 ICSLite CrlWrapper.isRevoked：
// - 使用严格 revocationTime < verifyTime 判断（签发于吊销时间点之前或当时的合法 TSA 签名不被回溯吊销）；
// - 对 TSA/CA 证书，豁免非密钥泄露类原因码 AFFILIATION_CHANGED(3) / SUPERSEDED(4) / CESSATION_OF_OPERATION(5)。
func (m *CRLManager) IsRevokedAtForRole(cert *x509.Certificate, at time.Time, isTSAOrCA bool) bool {
	if cert == nil || cert.SerialNumber == nil {
		return false
	}
	ikey := crlIssuerKey(cert.RawIssuer, cert.Issuer.String())
	sKey := cert.SerialNumber.String()
	m.mu.RLock()
	bucket := m.revokedByIssuer[ikey]
	entry, found := bucket[sKey]
	if !found && len(cert.RawIssuer) > 0 {
		if nameBucket := m.revokedByIssuer["name:"+cert.Issuer.String()]; nameBucket != nil {
			entry, found = nameBucket[sKey]
		}
	}
	m.mu.RUnlock()
	if !found {
		return false
	}
	if isTSAOrCA {
		switch entry.ReasonCode {
		case 3, 4, 5: // affiliationChanged, superseded, cessationOfOperation
			return false
		}
	}
	if entry.RevocationTime.IsZero() || at.IsZero() {
		return true
	}
	return at.UTC().After(entry.RevocationTime.UTC())
}

// IsRevoked 兼容旧接口：检查任意签发者下是否存在该序列号的吊销记录
func (m *CRLManager) IsRevoked(serial *big.Int) bool {
	if serial == nil {
		return false
	}
	sKey := serial.String()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, bucket := range m.revokedByIssuer {
		if _, ok := bucket[sKey]; ok {
			return true
		}
	}
	return false
}

func (m *CRLManager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.revokedCount
}

func (m *CRLManager) NextUpdate() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.nextUpdate
}

func (m *CRLManager) IsExpired() bool {
	m.mu.RLock()
	nu := m.nextUpdate
	m.mu.RUnlock()
	return !nu.IsZero() && time.Now().After(nu)
}

func (m *CRLManager) LoadedFrom() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.loadedFrom
}
