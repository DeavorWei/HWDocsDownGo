package verify

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

// VerifyResult 统一完整性验签结果（含对齐 ICSLite 的 20003/20004/20005 错误码）
type VerifyResult struct {
	Valid     bool   `json:"valid"`
	Format    string `json:"format"` // cms | pgp
	Signer    string `json:"signer,omitempty"`
	ErrorCode string `json:"errorCode,omitempty"`
	Message   string `json:"message"`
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

func classifyVerifyErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrCertRevoked):
		return ErrCodeCertRevoked
	case errors.Is(err, ErrSigFileMissing):
		return ErrCodeSigDownload
	default:
		return ErrCodeSigInvalid
	}
}

// VerifyFile 自动按签名文件扩展名 (.p7s / .asc / .sig) 选择校验方式
func (v *Verifier) VerifyFile(filePath, sigPath string) VerifyResult {
	ext := strings.ToLower(filepath.Ext(sigPath))
	logger.Info("开始执行本地文件签名完整性校验",
		zap.String("filePath", filePath),
		zap.String("sigPath", sigPath),
		zap.String("ext", ext),
	)
	switch ext {
	case ".p7s", ".cms", ".pkcs7":
		signer, err := VerifyCMSDetachedFile(filePath, sigPath, nil, v.CRL)
		if err != nil {
			code := classifyVerifyErrorCode(err)
			logger.Warn("CMS 数字签名校验失败",
				zap.String("filePath", filePath),
				zap.String("sigPath", sigPath),
				zap.String("errorCode", code),
				zap.Error(err),
			)
			return VerifyResult{Valid: false, Format: "cms", ErrorCode: code, Message: err.Error()}
		}
		logger.Info("CMS 数字签名校验通过", zap.String("filePath", filePath), zap.String("signer", signer))
		return VerifyResult{Valid: true, Format: "cms", Signer: signer, Message: "CMS 数字签名与证书链校验通过"}
	case ".asc", ".sig", ".pgp", ".gpg":
		signer, err := VerifyPGPDetachedFile(filePath, sigPath, nil)
		if err != nil {
			code := classifyVerifyErrorCode(err)
			logger.Warn("OpenPGP 分离签名校验失败",
				zap.String("filePath", filePath),
				zap.String("sigPath", sigPath),
				zap.String("errorCode", code),
				zap.Error(err),
			)
			return VerifyResult{Valid: false, Format: "pgp", ErrorCode: code, Message: err.Error()}
		}
		logger.Info("OpenPGP 分离签名校验通过", zap.String("filePath", filePath), zap.String("signer", signer))
		return VerifyResult{Valid: true, Format: "pgp", Signer: signer, Message: "OpenPGP 分离签名校验通过"}
	default:
		logger.Warn("不支持的签名文件格式", zap.String("sigPath", sigPath), zap.String("ext", ext))
		return VerifyResult{Valid: false, Format: ext, ErrorCode: ErrCodeSigInvalid, Message: fmt.Sprintf("不支持的签名文件格式: %s", ext)}
	}
}
