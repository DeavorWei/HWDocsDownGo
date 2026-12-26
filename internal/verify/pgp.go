package verify

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

func loadDefaultPGPKeyRing() (openpgp.EntityList, error) {
	var all openpgp.EntityList
	var errs []string
	for name, raw := range map[string]string{"RSA": HuaweiPGPRSAPublicKey, "ECC": HuaweiPGPECCPublicKey} {
		list, err := openpgp.ReadArmoredKeyRing(strings.NewReader(raw))
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		all = append(all, list...)
	}
	if len(errs) > 0 {
		return all, fmt.Errorf("解析内置华为 OpenPGP 公钥存在失败 (%s)", strings.Join(errs, "; "))
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("未能加载内置华为 OpenPGP 公钥")
	}
	return all, nil
}

func readFirstPGPSignaturePacket(sigBytes []byte) (*packet.Signature, error) {
	var pktReader io.Reader
	if blk, aErr := armor.Decode(bytes.NewReader(sigBytes)); aErr == nil && blk != nil && blk.Body != nil {
		pktReader = blk.Body
	} else {
		pktReader = bytes.NewReader(sigBytes)
	}

	pr := packet.NewReader(pktReader)
	for {
		p, rErr := pr.Next()
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return nil, fmt.Errorf("签名文件中未包含有效的 OpenPGP 签名包")
			}
			return nil, fmt.Errorf("解析 OpenPGP 签名包失败: %w", rErr)
		}
		switch v := p.(type) {
		case *packet.Compressed:
			pr = packet.NewReader(v.Body)
		case *packet.Signature:
			return v, nil
		}
	}
}

func findPGPKeyByIDIgnoreExpiry(kr openpgp.EntityList, keyID uint64) (*packet.PublicKey, string) {
	for _, entity := range kr {
		if entity == nil {
			continue
		}
		var identityName string
		for k := range entity.Identities {
			identityName = k
			break
		}
		if entity.PrimaryKey != nil && entity.PrimaryKey.KeyId == keyID {
			return entity.PrimaryKey, identityName
		}
		for _, sub := range entity.Subkeys {
			if sub.PublicKey != nil && sub.PublicKey.KeyId == keyID {
				return sub.PublicKey, identityName
			}
		}
	}
	return nil, ""
}

// VerifyPGPDetachedFile 对齐 ICSLite PGPVerifyServiceImpl：
// 按签名 KeyID 匹配内置/自定义公钥并执行 32KB 流式验签，忽略公钥到期时间（兼容 2026-01-19 到期的华为 ECC 公钥）。
func VerifyPGPDetachedFile(filePath, sigPath string, customKeyRing openpgp.EntityList) (string, error) {
	kr := customKeyRing
	if len(kr) == 0 {
		var err error
		kr, err = loadDefaultPGPKeyRing()
		if err != nil {
			logger.Warn("加载内置华为 OpenPGP 公钥环失败",
				zap.String("filePath", filePath),
				zap.String("sigPath", sigPath),
				zap.Error(err),
			)
			return "", err
		}
	}
	sigBytes, err := os.ReadFile(sigPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: %v", ErrSigFileMissing, err)
		}
		return "", fmt.Errorf("读取 PGP 签名文件失败: %w", err)
	}

	sig, err := readFirstPGPSignaturePacket(sigBytes)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrSigInvalid, err)
	}

	var keyID uint64
	if sig.IssuerKeyId != nil {
		keyID = *sig.IssuerKeyId
	} else if len(sig.IssuerFingerprint) >= 8 {
		// RFC 4880/9580 v4 指纹末 8 字节即为 KeyID
		fp := sig.IssuerFingerprint
		for i := len(fp) - 8; i < len(fp); i++ {
			keyID = (keyID << 8) | uint64(fp[i])
		}
	}
	logger.Debug("OpenPGP 签名包解析完成",
		zap.String("filePath", filePath),
		zap.String("sigPath", sigPath),
		zap.String("keyId", fmt.Sprintf("%016X", keyID)),
		zap.String("issuerFingerprint", hex.EncodeToString(sig.IssuerFingerprint)),
		zap.String("hash", sig.Hash.String()),
		zap.Int("keyCount", len(kr)),
	)

	pubKey, signerName := findPGPKeyByIDIgnoreExpiry(kr, keyID)
	if pubKey == nil {
		knownKeyIDs := make([]string, 0, len(kr))
		for _, entity := range kr {
			if entity == nil || entity.PrimaryKey == nil {
				continue
			}
			knownKeyIDs = append(knownKeyIDs, fmt.Sprintf("%016X", entity.PrimaryKey.KeyId))
		}
		logger.Warn("OpenPGP 签名未找到匹配的签发公钥",
			zap.String("filePath", filePath),
			zap.String("sigPath", sigPath),
			zap.String("keyId", fmt.Sprintf("%016X", keyID)),
			zap.String("issuerFingerprint", hex.EncodeToString(sig.IssuerFingerprint)),
			zap.Strings("knownKeyIds", knownKeyIDs),
		)
		return "", fmt.Errorf("%w: 未在公钥环中找到匹配的签发 KeyID (%016X)", ErrSigInvalid, keyID)
	}

	targetFile, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("打开待校验文件失败: %w", err)
	}
	defer targetFile.Close()

	if !sig.Hash.Available() {
		return "", fmt.Errorf("%w: 不支持的 OpenPGP 摘要算法 %v", ErrSigInvalid, sig.Hash)
	}
	h := sig.Hash.New()
	buf := make([]byte, 32*1024)
	if _, err := io.CopyBuffer(h, targetFile, buf); err != nil {
		return "", fmt.Errorf("流式读取待校验文件失败: %w", err)
	}

	if err := pubKey.VerifySignature(h, sig); err != nil {
		logger.Warn("OpenPGP 签名校验失败",
			zap.String("filePath", filePath),
			zap.String("sigPath", sigPath),
			zap.String("keyId", fmt.Sprintf("%016X", keyID)),
			zap.String("signer", signerName),
			zap.Error(err),
		)
		return "", fmt.Errorf("%w: OpenPGP 签名校验失败: %v", ErrSigInvalid, err)
	}
	return signerName, nil
}
