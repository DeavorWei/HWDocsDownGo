package downloader

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

func TestExtractDownloadHeadersLookbackCap6(t *testing.T) {
	// 总计最多检查 6 个响应：1 个最终响应 + 最多 5 个最近的重定向头
	redirects := make([]http.Header, 6)
	for i := range redirects {
		redirects[i] = http.Header{}
	}
	// redirects[0] 是第 7 个（超出 6 个响应上限），不应被命中
	redirects[0].Set("ErrCode", "10002")
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}
	meta := ExtractDownloadHeaders(resp, redirects)
	if meta.ErrInfo.ErrCode != "" {
		t.Fatalf("expected 7th response (index 0) excluded by 6-response cap, got %q", meta.ErrInfo.ErrCode)
	}

	// redirects[1] 是第 6 个（刚好在上限内），应当被命中
	redirects[1].Set("ErrCode", "10009")
	meta2 := ExtractDownloadHeaders(resp, redirects)
	if meta2.ErrInfo.ErrCode != "10009" {
		t.Fatalf("expected 6th response (index 1) captured, got %q", meta2.ErrInfo.ErrCode)
	}
}

func TestExtractHOUP401ErrorCodeAndMappedCodes(t *testing.T) {
	if got := ExtractHOUP401ErrorCode([]byte(`{"errorCode":"107","msg":"unauth"}`)); got != "107" {
		t.Fatalf("expected 107, got %q", got)
	}
	if got := ExtractHOUP401ErrorCode([]byte(`{"code":107}`)); got != "107" {
		t.Fatalf("expected numeric 107, got %q", got)
	}
	if got := ExtractHOUP401ErrorCode([]byte(`not-json`)); got != "" {
		t.Fatalf("expected empty for non-json, got %q", got)
	}

	for _, code := range []string{"01", "99", "107", "500", "1001", "20003", "20004", "20005"} {
		msg := MapErrorCodeMessage(code, "", "")
		if msg == "" || strings.HasPrefix(msg, "下载失败 (错误码:") {
			t.Errorf("expected dedicated error message for code %s, got %q", code, msg)
		}
	}
}

func TestParseContentRange(t *testing.T) {
	s, e, total, ok := ParseContentRange("bytes 100-199/1000")
	if !ok || s != 100 || e != 199 || total != 1000 {
		t.Fatalf("unexpected parse result: %d-%d/%d ok=%v", s, e, total, ok)
	}
	for _, bad := range []string{"", "bytes */1000", "bytes 200-100/1000", "bytes 0-1000/1000", "items 0-10/100"} {
		if _, _, _, ok := ParseContentRange(bad); ok {
			t.Errorf("expected ParseContentRange(%q) to fail", bad)
		}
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
