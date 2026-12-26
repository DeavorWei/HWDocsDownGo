package verify

import (
	"crypto"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"time"

	"github.com/smallstep/pkcs7"
	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

const (
	// 对齐 ICSLite 验签失败错误码（DownloadHoupErrorConstants / DownloadFileServiceHandler）
	ErrCodeSigDelete   = "20003" // 清理既有签名校验文件失败
	ErrCodeSigDownload = "20004" // 签名校验文件不存在或下载失败
	ErrCodeSigInvalid  = "20005" // 数字签名校验不通过
	ErrCodeCertRevoked = "20005" // 签名证书已被 CRL 吊销（ICSLite 统一归类 20005）

	maxUnauthenticatedCMSFileBytes = 64 * 1024 * 1024
)

var (
	ErrSigFileMissing = errors.New("签名文件不存在或下载失败")
	ErrSigInvalid     = errors.New("数字签名校验不通过")
	ErrCertRevoked    = errors.New("签名证书已被 CRL 吊销")

	oidHuaweiCMSCodeSign       = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 2011, 201, 1, 3, 4}
	oidSignatureTimeStampToken = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 16, 2, 14}
	oidSHA256                  = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}
	oidSHA384                  = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 2}
	oidSHA512                  = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 3}
	oidSHA1                    = asn1.ObjectIdentifier{1, 3, 14, 3, 2, 26}
)

// fileStreamHasher 实现 smallstep/pkcs7.Hasher 接口，对分离文件进行 64KB 流式哈希，避免大文件整包读入内存 OOM
type fileStreamHasher struct {
	filePath string
}

func (fsh *fileStreamHasher) Hash(hashFunc crypto.Hash, _ io.Reader) ([]byte, error) {
	if !hashFunc.Available() {
		return nil, fmt.Errorf("不支持的摘要算法: %v", hashFunc)
	}
	f, err := os.Open(fsh.filePath)
	if err != nil {
		return nil, fmt.Errorf("打开待校验文件失败: %w", err)
	}
	defer f.Close()
	h := hashFunc.New()
	buf := make([]byte, 64*1024)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return nil, fmt.Errorf("流式读取待校验文件失败: %w", err)
	}
	return h.Sum(nil), nil
}

// certFields 生成用于失败诊断的证书标识字段（主题、序列号、SHA-256 指纹与有效期），不记录任何私钥或签名内容。
func certFields(cert *x509.Certificate) []zap.Field {
	if cert == nil {
		return nil
	}
	fp := sha256.Sum256(cert.Raw)
	fields := []zap.Field{
		zap.String("certSubject", cert.Subject.String()),
		zap.String("certFingerprintSHA256", hex.EncodeToString(fp[:])),
		zap.Time("certNotBefore", cert.NotBefore),
		zap.Time("certNotAfter", cert.NotAfter),
	}
	if cert.SerialNumber != nil {
		fields = append(fields, zap.String("certSerial", cert.SerialNumber.String()))
	}
	return fields
}

// CMSVerifyOptions 控制 CMS 验签策略
type CMSVerifyOptions struct {
	TrustStore      *x509.CertPool
	CRL             *CRLManager
	ExpectedEKUOIDs []asn1.ObjectIdentifier
	SkipEKUCheck    bool
}

func loadDefaultTrustStore() (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(HuaweiIntegrityRootCAG2PEM)) {
		return nil, fmt.Errorf("解析内置华为完整性根证书 (G2) 失败")
	}
	return pool, nil
}

// VerifyCMSDetachedFile 验证分离式 CMS/PKCS#7 (.p7s) 签名（流式哈希、单 SignerInfo、华为 EKU OID、DigitalSignature KeyUsage、RFC3161 TSA 及 CRL 吊销核验）
func VerifyCMSDetachedFile(filePath, sigPath string, trustStore *x509.CertPool, crl *CRLManager) (string, error) {
	return VerifyCMSDetachedFileWithOptions(filePath, sigPath, CMSVerifyOptions{
		TrustStore:      trustStore,
		CRL:             crl,
		ExpectedEKUOIDs: []asn1.ObjectIdentifier{oidHuaweiCMSCodeSign},
	})
}

// VerifyCMSDetachedFileWithOptions 使用显式策略验证分离式 CMS/PKCS#7 (.p7s) 签名
func VerifyCMSDetachedFileWithOptions(filePath, sigPath string, opts CMSVerifyOptions) (string, error) {
	trustStore := opts.TrustStore
	if trustStore == nil {
		var err error
		trustStore, err = loadDefaultTrustStore()
		if err != nil {
			return "", err
		}
	}
	if _, err := os.Stat(filePath); err != nil {
		return "", fmt.Errorf("待校验文件不存在或无法访问: %w", err)
	}
	sigBytes, err := os.ReadFile(sigPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: %v", ErrSigFileMissing, err)
		}
		return "", fmt.Errorf("读取 CMS 签名文件失败: %w", err)
	}
	p7, err := pkcs7.Parse(sigBytes)
	if err != nil {
		return "", fmt.Errorf("%w: 解析 PKCS#7/CMS 签名失败: %v", ErrSigInvalid, err)
	}

	// 对齐 CMSVerify.checkSingedData：强制要求且仅允许 1 个 SignerInfo
	if len(p7.Signers) != 1 {
		return "", fmt.Errorf("%w: CMS 签名必须仅包含 1 个 SignerInfo，实际 %d 个", ErrSigInvalid, len(p7.Signers))
	}

	signer := p7.GetOnlySigner()
	if signer == nil {
		return "", fmt.Errorf("%w: 未在 CMS 签名中找到对应的签名者证书", ErrSigInvalid)
	}

	// 对齐 CMSVerify.checkCertUsage：校验 KeyUsageDigitalSignature 与期望 EKU OID (1.3.6.1.4.1.2011.201.1.3.4)
	if signer.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		logger.Warn("CMS 签名证书缺少 DigitalSignature KeyUsage",
			append(certFields(signer),
				zap.String("filePath", filePath),
				zap.String("sigPath", sigPath),
			)...,
		)
		return "", fmt.Errorf("%w: CMS 签名证书缺少 DigitalSignature KeyUsage", ErrSigInvalid)
	}
	if !opts.SkipEKUCheck && len(opts.ExpectedEKUOIDs) > 0 {
		for _, wantOID := range opts.ExpectedEKUOIDs {
			if !certHasEKUOID(signer, wantOID) {
				logger.Warn("CMS 签名证书缺少必需的扩展密钥用法 OID",
					append(certFields(signer),
						zap.String("filePath", filePath),
						zap.String("sigPath", sigPath),
						zap.String("requiredOID", wantOID.String()),
					)...,
				)
				return "", fmt.Errorf("%w: CMS 签名证书缺少必需的扩展密钥用法 OID (%s)", ErrSigInvalid, wantOID.String())
			}
		}
	}

	// 规范化 BER -> DER 并严格解析 SignerInfo（解析失败时 fail-closed，避免跳过 signed attributes / TSA 检测）
	sigDER, err := berToDER(sigBytes)
	if err != nil {
		return "", fmt.Errorf("%w: 规范化 CMS BER/DER 结构失败: %v", ErrSigInvalid, err)
	}
	si, err := parseCMSSignerInfoASN1(sigDER)
	if err != nil {
		return "", fmt.Errorf("%w: 解析 CMS SignerInfo ASN.1 结构失败: %v", ErrSigInvalid, err)
	}

	// 尝试提取并校验 RFC3161 TSA 时间戳令牌（signatureTimeStampToken）
	verifyTime, hasTSA, tsErr := extractAndVerifyTimestamp(si, trustStore, opts.CRL)
	if tsErr != nil {
		return "", tsErr
	}
	if !hasTSA {
		verifyTime = time.Now().UTC()
	}

	// 按签发者、证书角色与校验时间点核验 CRL 吊销状态（签名者证书与证书链中的全部证书）
	if opts.CRL != nil {
		if opts.CRL.IsRevokedAtForRole(signer, verifyTime, false) {
			logger.Warn("CMS 签名证书已被 CRL 吊销",
				append(certFields(signer),
					zap.String("filePath", filePath),
					zap.String("sigPath", sigPath),
					zap.Time("verifyTime", verifyTime),
					zap.Bool("hasTSA", hasTSA),
				)...,
			)
			return "", fmt.Errorf("%w: CMS 签名证书已被 CRL 吊销 (serial=%s)", ErrCertRevoked, signer.SerialNumber.String())
		}
		for _, cert := range p7.Certificates {
			if opts.CRL.IsRevokedAtForRole(cert, verifyTime, cert.IsCA) {
				logger.Warn("CMS 证书链中证书已被 CRL 吊销",
					append(certFields(cert),
						zap.String("filePath", filePath),
						zap.String("sigPath", sigPath),
						zap.Time("verifyTime", verifyTime),
						zap.Bool("hasTSA", hasTSA),
						zap.Bool("isCA", cert.IsCA),
					)...,
				)
				return "", fmt.Errorf("%w: CMS 证书链中证书已被 CRL 吊销 (serial=%s)", ErrCertRevoked, cert.SerialNumber.String())
			}
		}
	}

	// 流式哈希校验：优先通过 pkcs7.Hasher 流式读取文件（杜绝 2GB+ 文件 OOM）
	hasAuthAttrs := len(si.AuthenticatedAttributes) > 0
	if hasAuthAttrs {
		p7.Hasher = &fileStreamHasher{filePath: filePath}
		p7.Content = nil
	} else {
		fi, sErr := os.Stat(filePath)
		if sErr != nil {
			return "", fmt.Errorf("获取待校验文件大小失败: %w", sErr)
		}
		if fi.Size() > maxUnauthenticatedCMSFileBytes {
			return "", fmt.Errorf("%w: 不含已签名属性的 CMS 签名不支持超过 %d MB 的大文件", ErrSigInvalid, maxUnauthenticatedCMSFileBytes/(1024*1024))
		}
		contentBytes, rErr := os.ReadFile(filePath)
		if rErr != nil {
			return "", fmt.Errorf("读取待校验文件失败: %w", rErr)
		}
		p7.Content = contentBytes
	}

	// 有 TSA 时按经验证的 TSA GenTime 验链；无 TSA 时必须强制按当前 UTC 时间验链，杜绝伪造回拨 signingTime 绕过过期校验
	if err := p7.VerifyWithChainAtTime(trustStore, verifyTime); err != nil {
		logger.Warn("CMS 签名与证书链校验失败",
			append(certFields(signer),
				zap.String("filePath", filePath),
				zap.String("sigPath", sigPath),
				zap.Time("verifyTime", verifyTime),
				zap.Bool("hasTSA", hasTSA),
			)...,
		)
		if hasTSA {
			return "", fmt.Errorf("%w: CMS 签名与证书链(TSA时间=%s)校验失败: %v", ErrSigInvalid, verifyTime.Format(time.RFC3339), err)
		}
		return "", fmt.Errorf("%w: CMS 签名链校验失败: %v", ErrSigInvalid, err)
	}

	return signer.Subject.CommonName, nil
}

func certHasEKUOID(cert *x509.Certificate, want asn1.ObjectIdentifier) bool {
	if cert == nil {
		return false
	}
	for _, oid := range cert.UnknownExtKeyUsage {
		if oid.Equal(want) {
			return true
		}
	}
	return false
}

// ---------------- CMS ASN.1 结构辅助解析（提取 AuthenticatedAttributes 与 RFC3161 TSA Token） ----------------

type asn1ContentInfo struct {
	ContentType asn1.ObjectIdentifier
	Content     asn1.RawValue `asn1:"explicit,optional,tag:0"`
}

type asn1SignedData struct {
	Version          int
	DigestAlgorithms asn1.RawValue
	EncapContentInfo asn1.RawValue
	Certificates     asn1.RawValue    `asn1:"optional,tag:0"`
	CRLs             asn1.RawValue    `asn1:"optional,tag:1"`
	SignerInfos      []asn1SignerInfo `asn1:"set"`
}

type asn1Attribute struct {
	Type   asn1.ObjectIdentifier
	Values asn1.RawValue `asn1:"set"`
}

type asn1SignerInfo struct {
	Version                   int
	SID                       asn1.RawValue
	DigestAlgorithm           pkix.AlgorithmIdentifier
	AuthenticatedAttributes   []asn1Attribute `asn1:"optional,tag:0"`
	DigestEncryptionAlgorithm pkix.AlgorithmIdentifier
	EncryptedDigest           []byte
	UnauthenticatedAttributes []asn1Attribute `asn1:"optional,tag:1"`
}

type asn1MessageImprint struct {
	HashAlgorithm pkix.AlgorithmIdentifier
	HashedMessage []byte
}

type asn1TSTInfo struct {
	Version        int
	Policy         asn1.ObjectIdentifier
	MessageImprint asn1MessageImprint
	SerialNumber   *big.Int
	GenTime        time.Time
}

func parseCMSSignerInfoASN1(sigBytes []byte) (*asn1SignerInfo, error) {
	var ci asn1ContentInfo
	if _, err := asn1.Unmarshal(sigBytes, &ci); err != nil {
		return nil, err
	}
	var sd asn1SignedData
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &sd); err != nil {
		return nil, err
	}
	if len(sd.SignerInfos) != 1 {
		return nil, fmt.Errorf("expected 1 SignerInfo, got %d", len(sd.SignerInfos))
	}
	return &sd.SignerInfos[0], nil
}

func hashForOID(oid asn1.ObjectIdentifier) (crypto.Hash, error) {
	switch {
	case oid.Equal(oidSHA256):
		return crypto.SHA256, nil
	case oid.Equal(oidSHA384):
		return crypto.SHA384, nil
	case oid.Equal(oidSHA512):
		return crypto.SHA512, nil
	case oid.Equal(oidSHA1):
		return crypto.SHA1, nil
	default:
		return 0, fmt.Errorf("不支持的 TSA 摘要算法 OID: %s", oid.String())
	}
}

func extractAndVerifyTimestamp(si *asn1SignerInfo, trustStore *x509.CertPool, crl *CRLManager) (time.Time, bool, error) {
	if si == nil || len(si.UnauthenticatedAttributes) == 0 {
		return time.Time{}, false, nil
	}
	var tsTokenDER []byte
	for _, attr := range si.UnauthenticatedAttributes {
		if attr.Type.Equal(oidSignatureTimeStampToken) {
			var tokenVal asn1.RawValue
			if _, uErr := asn1.Unmarshal(attr.Values.Bytes, &tokenVal); uErr != nil {
				return time.Time{}, false, fmt.Errorf("%w: 解析 TSA 时间戳属性失败: %v", ErrSigInvalid, uErr)
			}
			tsTokenDER = tokenVal.FullBytes
			break
		}
	}
	if len(tsTokenDER) == 0 {
		return time.Time{}, false, nil
	}

	tsP7, err := pkcs7.Parse(tsTokenDER)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("%w: 解析 RFC3161 TSA Token 失败: %v", ErrSigInvalid, err)
	}
	if len(tsP7.Signers) != 1 {
		return time.Time{}, false, fmt.Errorf("%w: TSA Token 必须仅包含 1 个 SignerInfo，实际 %d 个", ErrSigInvalid, len(tsP7.Signers))
	}
	tsaSigner := tsP7.GetOnlySigner()
	if tsaSigner == nil {
		return time.Time{}, false, fmt.Errorf("%w: 未找到 TSA 签名证书", ErrSigInvalid)
	}
	tsaFields := append(certFields(tsaSigner), zap.String("certRole", "tsa"))
	warnTSA := func(msg string, extra ...zap.Field) {
		fields := append(append([]zap.Field{}, tsaFields...), extra...)
		logger.Warn(msg, fields...)
	}
	if tsaSigner.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		warnTSA("TSA 时间戳签名证书缺少 DigitalSignature KeyUsage")
		return time.Time{}, false, fmt.Errorf("%w: TSA 证书缺少 DigitalSignature KeyUsage", ErrSigInvalid)
	}
	hasTimeStampingEKU := false
	for _, eku := range tsaSigner.ExtKeyUsage {
		if eku == x509.ExtKeyUsageTimeStamping {
			hasTimeStampingEKU = true
			break
		}
	}
	if !hasTimeStampingEKU {
		warnTSA("TSA 时间戳签名证书缺少 id-kp-timeStamping EKU")
		return time.Time{}, false, fmt.Errorf("%w: TSA 证书缺少 id-kp-timeStamping EKU", ErrSigInvalid)
	}

	var tstInfo asn1TSTInfo
	if _, err := asn1.Unmarshal(tsP7.Content, &tstInfo); err != nil {
		warnTSA("解析 TSA TSTInfo 失败", zap.Error(err))
		return time.Time{}, false, fmt.Errorf("%w: 解析 TSTInfo 失败: %v", ErrSigInvalid, err)
	}
	hashAlgo, err := hashForOID(tstInfo.MessageImprint.HashAlgorithm.Algorithm)
	if err != nil {
		warnTSA("TSA 时间戳摘要算法不受支持", zap.Error(err))
		return time.Time{}, false, fmt.Errorf("%w: %v", ErrSigInvalid, err)
	}
	h := hashAlgo.New()
	_, _ = h.Write(si.EncryptedDigest)
	expectedDigest := h.Sum(nil)
	if subtle.ConstantTimeCompare(expectedDigest, tstInfo.MessageImprint.HashedMessage) != 1 {
		warnTSA("TSA MessageImprint 与 CMS 签名摘要不匹配", zap.Time("genTime", tstInfo.GenTime.UTC()))
		return time.Time{}, false, fmt.Errorf("%w: TSA MessageImprint 与 CMS 签名摘要不匹配", ErrSigInvalid)
	}

	genTime := tstInfo.GenTime.UTC()
	if crl != nil {
		if crl.IsRevokedAtForRole(tsaSigner, genTime, true) {
			warnTSA("TSA 签名证书已被 CRL 吊销", zap.Time("genTime", genTime))
			return time.Time{}, false, fmt.Errorf("%w: TSA 签名证书已被 CRL 吊销 (serial=%s)", ErrCertRevoked, tsaSigner.SerialNumber.String())
		}
		for _, cert := range tsP7.Certificates {
			if crl.IsRevokedAtForRole(cert, genTime, true) {
				logger.Warn("TSA 证书链中证书已被 CRL 吊销",
					append(certFields(cert),
						zap.String("certRole", "tsa-chain"),
						zap.Time("genTime", genTime),
						zap.Bool("isCA", cert.IsCA),
					)...,
				)
				return time.Time{}, false, fmt.Errorf("%w: TSA 证书链中证书已被 CRL 吊销 (serial=%s)", ErrCertRevoked, cert.SerialNumber.String())
			}
		}
	}

	if err := tsP7.VerifyWithChainAtTime(trustStore, genTime); err != nil {
		warnTSA("TSA 时间戳签名链校验失败", zap.Time("genTime", genTime))
		return time.Time{}, false, fmt.Errorf("%w: TSA 时间戳签名链校验失败: %v", ErrSigInvalid, err)
	}
	logger.Debug("CMS RFC3161 TSA 时间戳校验通过",
		append(certFields(tsaSigner),
			zap.String("certRole", "tsa"),
			zap.Time("genTime", genTime),
		)...,
	)
	return genTime, true, nil
}
