//go:build windows

package auth

import (
	"encoding/base64"
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

const (
	cryptprotectUIForbidden = 0x1
	dpapiPrefix             = "dpapi:"
)

var (
	modCrypt32             = syscall.NewLazyDLL("crypt32.dll")
	modKernel32            = syscall.NewLazyDLL("kernel32.dll")
	procCryptProtectData   = modCrypt32.NewProc("CryptProtectData")
	procCryptUnprotectData = modCrypt32.NewProc("CryptUnprotectData")
	procLocalFree          = modKernel32.NewProc("LocalFree")
)

type dataBlob struct {
	cbData uint32
	pbData *byte
}

func newBlob(b []byte) *dataBlob {
	if len(b) == 0 {
		return &dataBlob{}
	}
	return &dataBlob{
		cbData: uint32(len(b)),
		pbData: &b[0],
	}
}

func (b *dataBlob) toBytes() []byte {
	if b.cbData == 0 || b.pbData == nil {
		return nil
	}
	out := make([]byte, b.cbData)
	copy(out, unsafe.Slice(b.pbData, b.cbData))
	return out
}

// EncryptSecret 使用 Windows DPAPI (CurrentUser) 加密敏感凭据
func EncryptSecret(plaintext string) (result string, err error) {
	defer func() {
		if err != nil {
			logger.Error("DPAPI 凭据加密失败",
				zap.Int("plaintextBytes", len(plaintext)),
				zap.Error(err),
			)
		}
	}()
	if plaintext == "" {
		return "", nil
	}
	if strings.HasPrefix(plaintext, dpapiPrefix) {
		return plaintext, nil
	}
	in := newBlob([]byte(plaintext))
	var out dataBlob
	r, _, callErr := procCryptProtectData.Call(
		uintptr(unsafe.Pointer(in)),
		0,
		0,
		0,
		0,
		cryptprotectUIForbidden,
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		return "", fmt.Errorf("CryptProtectData 失败: %w", callErr)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	return dpapiPrefix + base64.StdEncoding.EncodeToString(out.toBytes()), nil
}

// DecryptSecret 使用 Windows DPAPI 解密凭据（兼容未加密历史明文）
func DecryptSecret(ciphertext string) (plain string, err error) {
	defer func() {
		if err != nil {
			logger.Error("DPAPI 凭据解密失败",
				zap.Int("ciphertextBytes", len(ciphertext)),
				zap.Error(err),
			)
		}
	}()
	if ciphertext == "" {
		return "", nil
	}
	if !strings.HasPrefix(ciphertext, dpapiPrefix) {
		return ciphertext, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(ciphertext, dpapiPrefix))
	if err != nil {
		return "", fmt.Errorf("解码 DPAPI 密文失败: %w", err)
	}
	in := newBlob(raw)
	var out dataBlob
	r, _, callErr := procCryptUnprotectData.Call(
		uintptr(unsafe.Pointer(in)),
		0,
		0,
		0,
		0,
		cryptprotectUIForbidden,
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		return "", fmt.Errorf("CryptUnprotectData 失败: %w", callErr)
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	return string(out.toBytes()), nil
}
