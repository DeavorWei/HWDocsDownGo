package downloader

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractDownloadHeadersWithRedirects(t *testing.T) {
	validSHA := sha256.Sum256([]byte("hello"))
	validSHAHex := hex.EncodeToString(validSHA[:])

	prior := http.Header{}
	prior.Set("ErrCode", "10010")
	prior.Set("ErrDescZh", "请先签署软件许可协议")
	prior.Set("ErrRedirectUrl", "https://support.huawei.com/sign")

	hdr := http.Header{}
	hdr.Set("SHA256", validSHAHex)
	hdr.Set("Content-Disposition", `attachment; filename="CloudEngine%20Docs.hdx"`)
	hdr.Set("Content-Range", "bytes 0-10/1024")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     hdr,
	}

	meta := ExtractDownloadHeaders(resp, []http.Header{prior})
	if meta.SHA256 != validSHAHex {
		t.Fatalf("SHA256 mismatch: got %q want %q", meta.SHA256, validSHAHex)
	}
	if meta.FileName != "CloudEngine Docs.hdx" {
		t.Fatalf("FileName mismatch: got %q", meta.FileName)
	}
	if meta.TotalSize != 1024 || !meta.SupportsRange {
		t.Fatalf("expected range total 1024, got %d %v", meta.TotalSize, meta.SupportsRange)
	}
	if meta.ErrInfo.ErrCode != "10010" || meta.ErrInfo.Message != "请先签署软件许可协议" || meta.ErrInfo.RedirectURL != "https://support.huawei.com/sign" {
		t.Fatalf("unexpected err info: %+v", meta.ErrInfo)
	}
}

func TestVerifyFileSHA256(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "sample.bin")
	payload := []byte("hwdocsdown-integrity-test")
	if err := os.WriteFile(fp, payload, 0644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	got, ok, err := verifyFileSHA256(fp, hexSum)
	if err != nil || !ok || got != hexSum {
		t.Fatalf("expected sha256 verify pass, got=%s ok=%v err=%v", got, ok, err)
	}

	_, ok, err = verifyFileSHA256(fp, "0000000000000000000000000000000000000000000000000000000000000000")
	if err != nil || ok {
		t.Fatalf("expected sha256 mismatch, got ok=%v err=%v", ok, err)
	}
}

func TestExtractDownloadHeadersBlocksUnsafeRedirectScheme(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusFound,
		Header: http.Header{
			"ErrCode":        []string{"10010"},
			"ErrRedirectUrl": []string{"javascript:alert(1)"},
		},
	}
	meta := ExtractDownloadHeaders(resp, nil)
	if meta.ErrInfo.RedirectURL != "" {
		t.Fatalf("expected javascript URL blocked, got %q", meta.ErrInfo.RedirectURL)
	}
}
