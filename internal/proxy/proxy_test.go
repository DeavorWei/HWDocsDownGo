package proxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hwdocsdown/internal/store"
)

func TestProxyManagerModesAndPersistence(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	repo := store.NewRepository(db)
	m := NewManager(repo)

	if err := m.Update(ModeManual, "http://127.0.0.1:8888", "alice", "secret", false); err != nil {
		t.Fatal(err)
	}
	cfg := m.GetConfig()
	if cfg.Mode != ModeManual || !cfg.HasPassword || cfg.Password != "" {
		t.Fatalf("expected password masked, got %+v", cfg)
	}

	target, _ := url.Parse("https://support.huawei.com/enterprise")
	pu, err := GlobalProxyFunc(&http.Request{URL: target})
	if err != nil || pu == nil || pu.Host != "127.0.0.1:8888" {
		t.Fatalf("unexpected proxy url: %v err=%v", pu, err)
	}
	if pu.User.Username() != "alice" {
		t.Fatalf("expected proxy user alice, got %v", pu.User)
	}

	// Localhost must bypass proxy
	localTarget, _ := url.Parse("http://127.0.0.1:8088/api/settings")
	puLocal, err := GlobalProxyFunc(&http.Request{URL: localTarget})
	if err != nil || puLocal != nil {
		t.Fatalf("expected localhost bypass, got %v err=%v", puLocal, err)
	}

	_ = m.Update(ModeNone, "", "", "", false)
	puNone, err := GlobalProxyFunc(&http.Request{URL: target})
	if err != nil || puNone != nil {
		t.Fatalf("expected ModeNone nil proxy, got %v err=%v", puNone, err)
	}
}

func TestProxyTestDraftGETBodyAndTLS(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "proxy_test.db"))
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	repo := store.NewRepository(db)
	m := NewManager(repo)
	_ = m.Update(ModeNone, "", "", "", false)

	// 1. 默认禁止测试本机回环、私有内网与云元数据地址，防止代理绕过假阳性与内网 SSRF
	for _, restrictedURL := range []string{
		"http://127.0.0.1:8088/",
		"http://localhost.:8088/",
		"http://api.localhost:8088/",
		"http://127.1/",
		"http://0.0.0.0:8088/",
		"http://0.1.2.3/",
		"http://10.0.0.1/",
		"http://192.168.1.1/",
		"http://169.254.169.254/latest/meta-data/",
		"http://198.18.0.1/",
		"http://240.0.0.1/",
	} {
		if _, _, err := m.TestProxy(context.Background(), restrictedURL); err == nil || !strings.Contains(err.Error(), "回环") {
			t.Fatalf("expected restricted testURL %q rejected, got %v", restrictedURL, err)
		}
	}

	// 启动模拟正向代理 + 目标服务（使用自签 CA 验证默认 TLS 校验开启）
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Proxy Test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	srvKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, _ := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	srvKeyDER, _ := x509.MarshalECPrivateKey(srvKey)
	tlsCert, _ := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER}),
	)

	var seenMethod string
	emptyBody := false
	statusToReturn := http.StatusOK
	tlsTarget := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		w.WriteHeader(statusToReturn)
		if !emptyBody {
			_, _ = w.Write([]byte("ok-body"))
		}
	}))
	tlsTarget.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	tlsTarget.StartTLS()
	defer tlsTarget.Close()

	// 允许单测显式访问本机测试服务
	m.allowLoopbackTest = true

	// 2. 未注入 RootCAs 时，默认开启 TLS 校验必须拒绝自签 HTTPS
	if _, _, err := m.TestProxyWithConfig(context.Background(), &ProxyConfig{Mode: ModeNone}, false, tlsTarget.URL); err == nil {
		t.Fatal("expected TLS verification failure for untrusted CA by default")
	}

	// 3. 注入 RootCAs 后，GET + 200 + 非空响应体成功
	m.SetRootCAs(caPool)
	code, _, err := m.TestProxyWithConfig(context.Background(), &ProxyConfig{Mode: ModeNone}, false, tlsTarget.URL)
	if err != nil || code != 200 || seenMethod != http.MethodGet {
		t.Fatalf("expected GET 200 pass, got code=%d method=%q err=%v", code, seenMethod, err)
	}

	// 4. 空响应体必须失败
	emptyBody = true
	if _, _, err := m.TestProxyWithConfig(context.Background(), &ProxyConfig{Mode: ModeNone}, false, tlsTarget.URL); err == nil {
		t.Fatal("expected empty response body rejected")
	}
	emptyBody = false

	// 5. 非 2xx 状态码必须失败
	statusToReturn = http.StatusForbidden
	if _, _, err := m.TestProxyWithConfig(context.Background(), &ProxyConfig{Mode: ModeNone}, false, tlsTarget.URL); err == nil {
		t.Fatal("expected non-2xx status rejected")
	}
	statusToReturn = http.StatusOK

	// 6. 草稿代理测试不落盘，且真正走草稿代理
	var proxyHits atomic.Int32
	fakeProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.Header.Get("Proxy-Authorization") == "" {
			t.Errorf("expected Proxy-Authorization header from draft proxy")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied-ok"))
	}))
	defer fakeProxy.Close()

	draft := &ProxyConfig{Mode: ModeManual, URL: fakeProxy.URL, User: "u1", Password: "p1"}
	code, _, err = m.TestProxyWithConfig(context.Background(), draft, false, "http://example.invalid/ping")
	if err != nil || code != 200 || proxyHits.Load() != 1 {
		t.Fatalf("draft proxy test failed: code=%d hits=%d err=%v", code, proxyHits.Load(), err)
	}
	// 已保存配置仍必须保持 ModeNone，绝不被草稿覆盖
	if got := m.GetConfig(); got.Mode != ModeNone || got.URL != "" {
		t.Fatalf("draft test mutated persisted proxy config: %+v", got)
	}
}

func TestWinHTTPProxyParsingAndBypass(t *testing.T) {
	httpsURL, _ := url.Parse("https://support.huawei.com")
	httpURL, _ := url.Parse("http://support.huawei.com")

	// 分号与空白分隔 + 精确协议匹配
	if got := pickProxyForScheme("http=10.0.0.1:8080 https=10.0.0.2:8443;ftp=10.0.0.3:21", httpsURL); got != "10.0.0.2:8443" {
		t.Fatalf("expected https proxy 10.0.0.2:8443, got %q", got)
	}
	// 严禁错配 ftp= 代理给 https 请求
	if got := pickProxyForScheme("ftp=10.0.0.3:21", httpsURL); got != "" {
		t.Fatalf("must NOT fall back to ftp proxy for https, got %q", got)
	}
	// socks= 正确映射为 socks5://
	if got := pickProxyForScheme("socks=10.0.0.4:1080", httpURL); got != "socks5://10.0.0.4:1080" {
		t.Fatalf("expected socks5://10.0.0.4:1080, got %q", got)
	}

	// 通配符 bypass 匹配（分号、空白、前/中/后缀 *、<local>）
	bypass := "*.huawei.com; 10.* *corp* <local>"
	for _, host := range []string{"support.huawei.com", "10.20.30.40", "mycorp.internal", "intranet"} {
		if !shouldBypassHost(host, bypass) {
			t.Errorf("expected host %q bypassed by %q", host, bypass)
		}
	}
	for _, host := range []string{"example.com", "192.168.1.1"} {
		if shouldBypassHost(host, bypass) {
			t.Errorf("expected host %q NOT bypassed by %q", host, bypass)
		}
	}
}
