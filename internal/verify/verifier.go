package verify

import (
	"fmt"
	"path/filepath"
	"strings"
)

// VerifyResult 统一完整性验签结果
type VerifyResult struct {
	Valid   bool   `json:"valid"`
	Format  string `json:"format"` // cms | pgp
	Signer  string `json:"signer,omitempty"`
	Message string `json:"message"`
}

// Verifier 统一 CMS (.p7s) / OpenPGP (.asc) 验签服务
type Verifier struct {
	CRL *CRLManager
}

func NewVerifier(cacheDir string) *Verifier {
	return &Verifier{
		CRL: NewCRLManager(cacheDir),
	}
}

// VerifyFile 自动按签名文件扩展名 (.p7s / .asc / .sig) 选择校验方式
func (v *Verifier) VerifyFile(filePath, sigPath string) VerifyResult {
	ext := strings.ToLower(filepath.Ext(sigPath))
	switch ext {
	case ".p7s", ".cms", ".pkcs7":
		signer, err := VerifyCMSDetachedFile(filePath, sigPath, nil, v.CRL)
		if err != nil {
			return VerifyResult{Valid: false, Format: "cms", Message: err.Error()}
		}
		return VerifyResult{Valid: true, Format: "cms", Signer: signer, Message: "CMS 数字签名与证书链校验通过"}
	case ".asc", ".sig", ".pgp", ".gpg":
		signer, err := VerifyPGPDetachedFile(filePath, sigPath, nil)
		if err != nil {
			return VerifyResult{Valid: false, Format: "pgp", Message: err.Error()}
		}
		return VerifyResult{Valid: true, Format: "pgp", Signer: signer, Message: "OpenPGP 分离签名校验通过"}
	default:
		return VerifyResult{Valid: false, Format: ext, Message: fmt.Sprintf("不支持的签名文件格式: %s", ext)}
	}
}
