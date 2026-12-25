package verify

import (
	"crypto/x509"
	"fmt"
	"os"

	"github.com/smallstep/pkcs7"
)

func loadDefaultTrustStore() (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(HuaweiIntegrityRootCAG2PEM)) {
		return nil, fmt.Errorf("解析内置华为完整性根证书 (G2) 失败")
	}
	return pool, nil
}

// VerifyCMSDetachedFile 验证分离式 CMS/PKCS#7 (.p7s) 签名并校验 CRL 吊销状态
func VerifyCMSDetachedFile(filePath, sigPath string, trustStore *x509.CertPool, crl *CRLManager) (string, error) {
	if trustStore == nil {
		var err error
		trustStore, err = loadDefaultTrustStore()
		if err != nil {
			return "", err
		}
	}
	sigBytes, err := os.ReadFile(sigPath)
	if err != nil {
		return "", fmt.Errorf("读取 CMS 签名文件失败: %w", err)
	}
	contentBytes, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("读取待校验文件失败: %w", err)
	}
	p7, err := pkcs7.Parse(sigBytes)
	if err != nil {
		return "", fmt.Errorf("解析 PKCS#7/CMS 签名失败: %w", err)
	}
	p7.Content = contentBytes

	if err := p7.VerifyWithChain(trustStore); err != nil {
		return "", fmt.Errorf("CMS 签名链校验失败: %w", err)
	}

	signer := p7.GetOnlySigner()
	if signer != nil && crl != nil && crl.IsRevoked(signer.SerialNumber) {
		return "", fmt.Errorf("CMS 签名证书已被 CRL 吊销 (serial=%s)", signer.SerialNumber.String())
	}
	// 同时检查证书链上所有中间证书是否被吊销
	if crl != nil {
		for _, cert := range p7.Certificates {
			if crl.IsRevoked(cert.SerialNumber) {
				return "", fmt.Errorf("CMS 证书链中证书已被 CRL 吊销 (serial=%s)", cert.SerialNumber.String())
			}
		}
	}
	if signer != nil {
		return signer.Subject.CommonName, nil
	}
	return "", nil
}
