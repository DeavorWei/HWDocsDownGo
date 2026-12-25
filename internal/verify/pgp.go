package verify

import (
	"fmt"
	"os"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
)

func loadDefaultPGPKeyRing() (openpgp.EntityList, error) {
	var all openpgp.EntityList
	for _, raw := range []string{HuaweiPGPRSAPublicKey, HuaweiPGPECCPublicKey} {
		list, err := openpgp.ReadArmoredKeyRing(strings.NewReader(raw))
		if err != nil {
			continue
		}
		all = append(all, list...)
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("未能加载内置华为 OpenPGP 公钥")
	}
	return all, nil
}

// VerifyPGPDetachedFile 使用 OpenPGP 公钥环验证分离式签名文件 (.asc)
func VerifyPGPDetachedFile(filePath, sigPath string, customKeyRing openpgp.EntityList) (string, error) {
	kr := customKeyRing
	if len(kr) == 0 {
		var err error
		kr, err = loadDefaultPGPKeyRing()
		if err != nil {
			return "", err
		}
	}
	targetFile, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("打开待校验文件失败: %w", err)
	}
	defer targetFile.Close()

	sigFile, err := os.Open(sigPath)
	if err != nil {
		return "", fmt.Errorf("打开 PGP 签名文件失败: %w", err)
	}
	defer sigFile.Close()

	// 先尝试 Armored 签名，失败后回退二进制签名
	signer, err := openpgp.CheckArmoredDetachedSignature(kr, targetFile, sigFile, nil)
	if err != nil {
		if _, seekErr := targetFile.Seek(0, 0); seekErr != nil {
			return "", err
		}
		if _, seekErr := sigFile.Seek(0, 0); seekErr != nil {
			return "", err
		}
		signer, err = openpgp.CheckDetachedSignature(kr, targetFile, sigFile, nil)
		if err != nil {
			return "", fmt.Errorf("OpenPGP 签名校验失败: %w", err)
		}
	}
	var name string
	if signer != nil {
		for k := range signer.Identities {
			name = k
			break
		}
	}
	return name, nil
}
