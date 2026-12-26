//go:build !windows

package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

const aesPrefix = "aes:"

func deriveMachineKey() []byte {
	host, _ := os.Hostname()
	home, _ := os.UserHomeDir()
	sum := sha256.Sum256([]byte("hwdocsdown-secret-v1|" + host + "|" + home))
	return sum[:]
}

// EncryptSecret 非 Windows 平台使用本机特征派生密钥 + AES-256-GCM 加密
func EncryptSecret(plaintext string) (result string, err error) {
	defer func() {
		if err != nil {
			logger.Error("AES 凭据加密失败",
				zap.Int("plaintextBytes", len(plaintext)),
				zap.Error(err),
			)
		}
	}()
	if plaintext == "" {
		return "", nil
	}
	if strings.HasPrefix(plaintext, aesPrefix) {
		return plaintext, nil
	}
	block, err := aes.NewCipher(deriveMachineKey())
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return aesPrefix + base64.StdEncoding.EncodeToString(ct), nil
}

// DecryptSecret 非 Windows 平台解密 AES-256-GCM 密文（兼容未加密历史明文）
func DecryptSecret(ciphertext string) (plain string, err error) {
	defer func() {
		if err != nil {
			logger.Error("AES 凭据解密失败",
				zap.Int("ciphertextBytes", len(ciphertext)),
				zap.Error(err),
			)
		}
	}()
	if ciphertext == "" {
		return "", nil
	}
	if !strings.HasPrefix(ciphertext, aesPrefix) {
		return ciphertext, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(ciphertext, aesPrefix))
	if err != nil {
		return "", fmt.Errorf("解码 AES 密文失败: %w", err)
	}
	block, err := aes.NewCipher(deriveMachineKey())
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return "", fmt.Errorf("AES 密文长度异常")
	}
	pt, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", fmt.Errorf("AES 解密失败: %w", err)
	}
	return string(pt), nil
}
