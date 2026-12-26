package downloader

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/store"
)

type testAuthProvider struct {
	cookie string
	uuid   string
}

func (a testAuthProvider) GetSSOCookie() string { return a.cookie }
func (a testAuthProvider) GetSSOUUID() string   { return a.uuid }

func newTestRepo(t *testing.T) (*store.Repository, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.InitDB(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return store.NewRepository(db), dir
}

func TestMultiThreadDownload(t *testing.T) {
	testData := make([]byte, 512*1024)
	for i := range testData {
		testData[i] = byte(i % 256)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		rangeHeader := r.Header.Get("Range")
		if rangeHeader == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(testData)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(testData)
			return
		}
		if strings.HasPrefix(rangeHeader, "bytes=") {
			parts := strings.Split(strings.TrimPrefix(rangeHeader, "bytes="), "-")
			start, _ := strconv.Atoi(parts[0])
			end := len(testData) - 1
			if len(parts) > 1 && parts[1] != "" {
				end, _ = strconv.Atoi(parts[1])
			}
			if start >= len(testData) || end >= len(testData) || start > end {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(testData)))
			w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(testData[start : end+1])
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer ts.Close()

	repo, tempDir := newTestRepo(t)
	task := &store.DownloadTask{
		ID:         "TASK-TEST001",
		DocNID:     "TEST001",
		DocName:    "Test Multi-thread Document",
		FileName:   "test_doc.zip",
		TotalBytes: int64(len(testData)),
	}
	_ = repo.CreateDownloadTask(task)

	runner := NewTaskRunner(task, repo, crawler.NewDocCrawler(crawler.NewHttpClient(), repo), tempDir, nil)
	tempPath := filepath.Join(tempDir, "test_doc.zip.tmp")
	finalPath := filepath.Join(tempDir, "test_doc.zip")

	if err := runner.downloadMultiThread(ts.URL, tempPath, finalPath, int64(len(testData)), 4); err != nil {
		t.Fatalf("downloadMultiThread failed: %v", err)
	}
	data, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatalf("ReadFile finalPath failed: %v", err)
	}
	if !bytes.Equal(data, testData) {
		t.Errorf("Downloaded data does not match expected testData")
	}
}

func TestMultiThreadRejectsHTTP200AndBadContentRange(t *testing.T) {
	payload := bytes.Repeat([]byte("A"), 256*1024)

	// Case 1: 服务器忽略 Range 返回 HTTP 200（绝不能写入偏移破坏文件）
	srv200 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv200.Close()

	repo, dir := newTestRepo(t)
	task := &store.DownloadTask{ID: "TASK-200", DocNID: "N200", FileName: "doc.bin"}
	_ = repo.CreateDownloadTask(task)
	runner := NewTaskRunner(task, repo, nil, dir, nil)
	runner.SetRetryPolicy(1, 5*time.Millisecond)
	tmpPath := filepath.Join(dir, "doc.bin.tmp")
	finalPath := filepath.Join(dir, "doc.bin")

	err := runner.downloadMultiThread(srv200.URL, tmpPath, finalPath, int64(len(payload)), 4)
	if err == nil || !isRangeUnsupportedError(err) {
		t.Fatalf("expected rangeUnsupported error for HTTP 200, got %v", err)
	}
	if _, statErr := os.Stat(finalPath); !os.IsNotExist(statErr) {
		t.Fatal("finalPath must NOT exist when server returns HTTP 200 to ranged request")
	}
	if _, statErr := os.Stat(tmpPath); !os.IsNotExist(statErr) {
		t.Fatal("tempPath must be cleaned up when server returns HTTP 200 to ranged request")
	}

	// Case 2: 服务器返回 HTTP 206 但 Content-Range 与请求不匹配
	srvBadCR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-100/999999")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[:101])
	}))
	defer srvBadCR.Close()

	task2 := &store.DownloadTask{ID: "TASK-BADCR", DocNID: "NBADCR", FileName: "doc2.bin"}
	_ = repo.CreateDownloadTask(task2)
	runner2 := NewTaskRunner(task2, repo, nil, dir, nil)
	err = runner2.downloadMultiThread(srvBadCR.URL, filepath.Join(dir, "doc2.bin.tmp"), filepath.Join(dir, "doc2.bin"), int64(len(payload)), 4)
	if err == nil || !isRangeUnsupportedError(err) {
		t.Fatalf("expected rangeUnsupported error for mismatched Content-Range, got %v", err)
	}
}

func TestMultiThreadRetriesTruncatedEOFAndRecovers(t *testing.T) {
	testData := make([]byte, 256*1024)
	for i := range testData {
		testData[i] = byte((i*7 + 3) % 256)
	}
	var truncOnce atomic.Bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
		parts := strings.Split(rng, "-")
		start, _ := strconv.Atoi(parts[0])
		end, _ := strconv.Atoi(parts[1])
		slice := testData[start : end+1]

		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(testData)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)

		// 首次请求分片 1（start > 0）时仅写一半并强行断开，制造提前 EOF 截断
		if start > 0 && truncOnce.CompareAndSwap(false, true) {
			half := len(slice) / 2
			_, _ = w.Write(slice[:half])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			return
		}
		_, _ = w.Write(slice)
	}))
	defer ts.Close()

	repo, dir := newTestRepo(t)
	task := &store.DownloadTask{ID: "TASK-EOF", DocNID: "NEOF", FileName: "eof.bin"}
	_ = repo.CreateDownloadTask(task)
	runner := NewTaskRunner(task, repo, nil, dir, nil)
	runner.SetRetryPolicy(3, 5*time.Millisecond)

	tmpPath := filepath.Join(dir, "eof.bin.tmp")
	finalPath := filepath.Join(dir, "eof.bin")
	if err := runner.downloadMultiThread(ts.URL, tmpPath, finalPath, int64(len(testData)), 4); err != nil {
		t.Fatalf("expected truncated chunk to retry and recover, got %v", err)
	}
	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, testData) {
		t.Fatal("recovered file content does not match expected testData")
	}
}

func TestSingleThreadRetriesAndResumes(t *testing.T) {
	payload := bytes.Repeat([]byte("HuaweiDocPayload1234567890"), 4096)
	var hits atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if n == 2 {
			// 写一半后强行断开，制造截断
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:len(payload)/2])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			return
		}
		// 第 3 次必须携带 Range 续传剩余部分
		rng := r.Header.Get("Range")
		if !strings.HasPrefix(rng, "bytes=") {
			t.Errorf("expected resumed Range header on attempt 3, got %q", rng)
		}
		start, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
		rem := payload[start:]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(rem)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(rem)
	}))
	defer ts.Close()

	repo, dir := newTestRepo(t)
	task := &store.DownloadTask{ID: "TASK-ST-RETRY", DocNID: "NSTR", FileName: "doc.hdx"}
	_ = repo.CreateDownloadTask(task)
	runner := NewTaskRunner(task, repo, nil, dir, nil)
	runner.SetRetryPolicy(3, 5*time.Millisecond)

	finalPath := filepath.Join(dir, "[NSTR]doc.hdx")
	if err := runner.downloadSingleThread(ts.URL, finalPath+".tmp", finalPath); err != nil {
		t.Fatalf("downloadSingleThread retry failed: %v", err)
	}
	got, err := os.ReadFile(finalPath)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("resumed single-thread payload mismatch: err=%v len=%d want=%d", err, len(got), len(payload))
	}
}

func TestSingleThreadHTMLDetectionOnResumeAndMainHTMLExemption(t *testing.T) {
	repo, dir := newTestRepo(t)

	// 1. 断点续传响应返回 HTML 登录页必须被拦截
	tsHTML := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Range", "bytes 10-59/60")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("<!DOCTYPE html><html><head></head><body>login</body></html>"))
	}))
	defer tsHTML.Close()

	taskBin := &store.DownloadTask{ID: "TASK-BIN", DocNID: "NBIN", FileName: "manual.hdx", TotalBytes: 60}
	_ = repo.CreateDownloadTask(taskBin)
	runnerBin := NewTaskRunner(taskBin, repo, nil, dir, nil)
	tmpBin := filepath.Join(dir, "[NBIN]manual.hdx.tmp")
	_ = os.WriteFile(tmpBin, []byte("0123456789"), 0644)
	if err := runnerBin.downloadSingleThread(tsHTML.URL, tmpBin, filepath.Join(dir, "[NBIN]manual.hdx")); err == nil {
		t.Fatal("expected HTML returned on resumed 206 response to be rejected")
	}
	if _, err := os.Stat(tmpBin); !os.IsNotExist(err) {
		t.Fatal("expected poisoned tmp file deleted on resumed HTML auth page")
	}

	// 2. main_html / .html 任务豁免 HTML 检测
	tsMainHTML := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!DOCTYPE html><html><body>Huawei Support Doc</body></html>"))
	}))
	defer tsMainHTML.Close()

	taskHTML := &store.DownloadTask{ID: "TASK-HTML", DocNID: "NHTML", FileName: "index.html", SourceType: "main_html"}
	_ = repo.CreateDownloadTask(taskHTML)
	runnerHTML := NewTaskRunner(taskHTML, repo, nil, dir, nil)
	finalHTML := filepath.Join(dir, "[NHTML]index.html")
	if err := runnerHTML.downloadSingleThread(tsMainHTML.URL, finalHTML+".tmp", finalHTML); err != nil {
		t.Fatalf("expected main_html download exempted from HTML auth check, got %v", err)
	}
}

func TestApplyHeadersUAAndHostScopedCookie(t *testing.T) {
	repo, dir := newTestRepo(t)
	task := &store.DownloadTask{ID: "TASK-HDR", DocNID: "DOC123"}
	runner := NewTaskRunner(task, repo, nil, dir, nil)
	runner.SetRuntimeExtras(testAuthProvider{cookie: "hwssotinter3=secret", uuid: "uuid-abc"}, nil, nil, nil)

	// 1. 华为官网普通下载：携带 ICS Lite UA 与 Cookie，不带 Referer / browsehappy / ssouuid
	reqHW, _ := http.NewRequest("GET", "https://download.huawei.com/dl/file.hdx", nil)
	runner.applyHeaders(reqHW)
	if !strings.HasPrefix(reqHW.Header.Get("User-Agent"), "ICS Lite") || strings.Contains(reqHW.Header.Get("User-Agent"), "Chrome/") {
		t.Fatalf("unexpected User-Agent: %q", reqHW.Header.Get("User-Agent"))
	}
	if reqHW.Header.Get("Referer") != "" {
		t.Fatalf("Referer should not be sent, got %q", reqHW.Header.Get("Referer"))
	}
	if !strings.Contains(reqHW.Header.Get("Cookie"), "hwssotinter3=secret") || strings.Contains(reqHW.Header.Get("Cookie"), "browsehappy") {
		t.Fatalf("unexpected Cookie for huawei host: %q", reqHW.Header.Get("Cookie"))
	}
	if reqHW.Header.Get("ssouuid") != "" {
		t.Fatalf("ssouuid should only be sent for /icsliteweb/, got %q", reqHW.Header.Get("ssouuid"))
	}

	// 2. /icsliteweb/ 路径携带 ssouuid
	reqWeb, _ := http.NewRequest("GET", "https://support.huawei.com/icsliteweb/api/doc", nil)
	runner.applyHeaders(reqWeb)
	if reqWeb.Header.Get("ssouuid") != "uuid-abc" {
		t.Fatalf("expected ssouuid=uuid-abc, got %q", reqWeb.Header.Get("ssouuid"))
	}

	// 3. 第三方非华为域名禁止泄露 Cookie 与 ssouuid
	reqExt, _ := http.NewRequest("GET", "https://cdn.example.com/icsliteweb/file.hdx", nil)
	runner.applyHeaders(reqExt)
	if reqExt.Header.Get("Cookie") != "" || reqExt.Header.Get("ssouuid") != "" {
		t.Fatalf("non-Huawei host must NOT receive Cookie/ssouuid, got cookie=%q ssouuid=%q", reqExt.Header.Get("Cookie"), reqExt.Header.Get("ssouuid"))
	}
}

func TestProbeRangeSupportUsesMTLSAndHEADFallback(t *testing.T) {
	// 生成自签 CA + 服务端证书 + 客户端证书以验证 probeRangeSupport 携带 mTLS
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Probe CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	makeCert := func(serial int64, isClient bool) tls.Certificate {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "127.0.0.1"},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:   time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			KeyUsage:    x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		if isClient {
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		}
		der, _ := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
		kDER, _ := x509.MarshalECPrivateKey(k)
		c, _ := tls.X509KeyPair(
			pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kDER}),
		)
		return c
	}
	srvCert := makeCert(2, false)
	cliCert := makeCert(3, true)

	var headHits, getHits atomic.Int32
	rejectHEAD := false
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodHead {
			headHits.Add(1)
			if rejectHEAD {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", "1048576")
			w.Header().Set("Content-Disposition", `attachment; filename="probe.hdx"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		getHits.Add(1)
		w.Header().Set("Content-Range", "bytes 0-0/2097152")
		w.Header().Set("Content-Length", "1")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	}))
	ts.TLS = &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    caPool,
	}
	ts.StartTLS()
	defer ts.Close()

	repo, dir := newTestRepo(t)
	runner := NewTaskRunner(&store.DownloadTask{ID: "T-PROBE", DocNID: "NP"}, repo, nil, dir, nil)
	runner.SetTLSConfigProvider(func(host string) *tls.Config {
		return &tls.Config{RootCAs: caPool, Certificates: []tls.Certificate{cliCert}}
	})

	// 1. HEAD 成功路径
	total, ok, meta, isTrErr := runner.probeRangeSupport(ts.URL)
	if !ok || total != 1048576 || isTrErr || meta.FileName != "probe.hdx" {
		t.Fatalf("HEAD mTLS probe failed: total=%d ok=%v isTrErr=%v meta=%+v", total, ok, isTrErr, meta)
	}
	if headHits.Load() != 1 || getHits.Load() != 0 {
		t.Fatalf("expected 1 HEAD and 0 GET, got HEAD=%d GET=%d", headHits.Load(), getHits.Load())
	}

	// 2. HEAD 405 时自动回退 GET Range=0-0
	rejectHEAD = true
	total2, ok2, _, isTrErr2 := runner.probeRangeSupport(ts.URL)
	if !ok2 || total2 != 2097152 || isTrErr2 {
		t.Fatalf("GET fallback mTLS probe failed: total=%d ok=%v isTrErr=%v", total2, ok2, isTrErr2)
	}
	if getHits.Load() != 1 {
		t.Fatalf("expected 1 GET fallback, got %d", getHits.Load())
	}
}

func TestHOUP401ErrorCode107AndNotTransportError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errorCode":"107","message":"session expired"}`))
	}))
	defer ts.Close()

	repo, dir := newTestRepo(t)
	task := &store.DownloadTask{ID: "TASK-107", DocNID: "N107", FileName: "pkg.cc"}
	_ = repo.CreateDownloadTask(task)
	runner := NewTaskRunner(task, repo, nil, dir, nil)

	err := runner.downloadSingleThread(ts.URL, filepath.Join(dir, "pkg.cc.tmp"), filepath.Join(dir, "pkg.cc"))
	if err == nil {
		t.Fatal("expected 401 error")
	}
	if task.ErrorCode != "107" {
		t.Fatalf("expected task.ErrorCode=107, got %q", task.ErrorCode)
	}
	if isTransportError(err) {
		t.Fatal("HTTP 401 must NOT be classified as transport error (must not trigger HOUP fallback)")
	}
}

func TestSHA256MismatchCleansTempAndChunkState(t *testing.T) {
	payload := bytes.Repeat([]byte("corrupt-check-"), 1024)
	badSHA := strings.Repeat("a", 64)
	goodSum := sha256.Sum256(payload)
	if hex.EncodeToString(goodSum[:]) == badSHA {
		t.Fatal("unexpected sha collision")
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("SHA256", badSHA)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer ts.Close()

	repo, dir := newTestRepo(t)
	task := &store.DownloadTask{ID: "TASK-SHA", DocNID: "NSHA", FileName: "doc.hdx"}
	_ = repo.CreateDownloadTask(task)
	runner := NewTaskRunner(task, repo, nil, dir, nil)

	tmpPath := filepath.Join(dir, "[NSHA]doc.hdx.tmp")
	finalPath := filepath.Join(dir, "[NSHA]doc.hdx")
	_ = os.WriteFile(ChunkInfoPath(tmpPath), []byte("{}"), 0644)

	err := runner.downloadSingleThread(ts.URL, tmpPath, finalPath)
	if err == nil || task.ErrorCode != "SHA256_MISMATCH" {
		t.Fatalf("expected SHA256_MISMATCH, got err=%v code=%q", err, task.ErrorCode)
	}
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatal("expected tempPath deleted on SHA256 mismatch")
	}
	if _, err := os.Stat(ChunkInfoPath(tmpPath)); !os.IsNotExist(err) {
		t.Fatal("expected .info deleted on SHA256 mismatch")
	}
	if task.DownloadedBytes != 0 {
		t.Fatalf("expected DownloadedBytes reset to 0, got %d", task.DownloadedBytes)
	}
}

func TestDiskSpacePrecheckAndAdoptContentDispositionFileName(t *testing.T) {
	payload := bytes.Repeat([]byte("Z"), 64*1024)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="CE16800_Guide.hdx"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer ts.Close()

	repo, dir := newTestRepo(t)

	// 1. 磁盘空间不足预检拦截
	origDiskFn := diskFreeBytesFunc
	diskFreeBytesFunc = func(path string) (uint64, error) { return 1024, nil }
	taskLow := &store.DownloadTask{ID: "TASK-LOW", DocNID: "NLOW", FileName: "low.hdx"}
	_ = repo.CreateDownloadTask(taskLow)
	runnerLow := NewTaskRunner(taskLow, repo, nil, dir, nil)
	err := runnerLow.downloadSingleThread(ts.URL, filepath.Join(dir, "low.tmp"), filepath.Join(dir, "low.hdx"))
	diskFreeBytesFunc = origDiskFn
	if err == nil || taskLow.ErrorCode != "01" {
		t.Fatalf("expected disk space error with code 01, got err=%v code=%q", err, taskLow.ErrorCode)
	}

	// 2. 无扩展名 / URL_* 任务自动采纳 Content-Disposition 文件名
	taskURL := &store.DownloadTask{ID: "TASK-URL_123", DocNID: "URL_123", DocName: "URL_123", FileName: "URL_123", DownloadURL: ts.URL}
	_ = repo.CreateDownloadTask(taskURL)
	runnerURL := NewTaskRunner(taskURL, repo, nil, dir, nil)
	if err := runnerURL.Run(); err != nil {
		t.Fatalf("URL task Run failed: %v", err)
	}
	if taskURL.FileName != "CE16800_Guide.hdx" {
		t.Fatalf("expected adopted filename CE16800_Guide.hdx, got %q", taskURL.FileName)
	}
	expectedPath := filepath.Join(dir, "[URL_123]CE16800_Guide.hdx")
	if _, err := os.Stat(expectedPath); err != nil {
		t.Fatalf("expected file saved at %s: %v", expectedPath, err)
	}
}

func TestSanitizeFileName(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"normal_name.pdf", "normal_name.pdf"},
		{"special*name?test.pdf", "special_name_test.pdf"},
		{"../../../etc/passwd", "passwd"},
		{"CON.txt", "_CON.txt"},
		{"aux.pdf", "_aux.pdf"},
		{"...", "doc_"},
		{"   hello world.pdf   ", "hello world.pdf"},
	}

	for _, tt := range tests {
		got := sanitizeFileName(tt.input)
		if tt.input == "..." {
			if strings.Contains(got, ".") && len(got) <= 3 {
				t.Errorf("sanitizeFileName(%q) = %q, should be safe", tt.input, got)
			}
		} else if got != tt.expected {
			t.Errorf("sanitizeFileName(%q) = %q, expected %q", tt.input, got, tt.expected)
		}
	}
}

func TestDownloadManager_ClearTaskRecords_DoesNotDeleteFiles(t *testing.T) {
	repo, tempDir := newTestRepo(t)

	localFile := filepath.Join(tempDir, "keep_me.hdx")
	if err := os.WriteFile(localFile, []byte("precious local document"), 0644); err != nil {
		t.Fatal(err)
	}

	_ = repo.CreateDownloadTask(&store.DownloadTask{
		ID:       "TASK-KEEP1",
		DocNID:   "KEEP1",
		DocName:  "Keep Local File Doc",
		FileName: "keep_me.hdx",
		SavePath: localFile,
		Status:   int(StatusCompleted),
	})

	dm := NewDownloadManager(repo, nil)
	defer dm.StopAll()

	cleared, err := dm.ClearTaskRecords("all")
	if err != nil {
		t.Fatalf("ClearTaskRecords failed: %v", err)
	}
	if cleared != 1 {
		t.Fatalf("expected 1 cleared record, got %d", cleared)
	}

	tasks, _ := repo.GetAllDownloadTasks()
	if len(tasks) != 0 {
		t.Fatalf("expected 0 remaining tasks, got %d", len(tasks))
	}

	content, err := os.ReadFile(localFile)
	if err != nil {
		t.Fatalf("local file must NOT be deleted when clearing task records: %v", err)
	}
	if string(content) != "precious local document" {
		t.Fatalf("local file content altered: %q", string(content))
	}
}
