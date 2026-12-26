package houp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hwdocsdown/internal/store"
)

type fakeAuthProvider struct {
	cookie string
	uuid   string
}

func (f fakeAuthProvider) GetSSOCookie() string { return f.cookie }
func (f fakeAuthProvider) GetSSOUUID() string   { return f.uuid }

type testPKI struct {
	caCert     *x509.Certificate
	caKey      *ecdsa.PrivateKey
	caPool     *x509.CertPool
	serverCert tls.Certificate
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test HOUP Root CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	srvCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		t.Fatal(err)
	}
	srvKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER})
	tlsSrvCert, err := tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	if err != nil {
		t.Fatal(err)
	}

	return &testPKI{
		caCert:     caCert,
		caKey:      caKey,
		caPool:     pool,
		serverCert: tlsSrvCert,
	}
}

func (p *testPKI) signCSR(t *testing.T, csr *x509.CertificateRequest, serial int64, validFor time.Duration) string {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      csr.Subject,
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(validFor),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, csr.PublicKey, p.caKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestCertManagerRealTLSAndMTLS(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "houp.db"))
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	repo := store.NewRepository(db)
	pki := newTestPKI(t)

	var issueCalls, renewCalls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
			t.Errorf("expected application/json Content-Type, got %q", r.Header.Get("Content-Type"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !strings.Contains(r.Header.Get("User-Agent"), "ICS Lite") {
			t.Errorf("expected ICS Lite User-Agent, got %q", r.Header.Get("User-Agent"))
		}
		if !strings.Contains(r.Header.Get("Cookie"), "hwssotinter3=demo") {
			t.Errorf("expected SSO Cookie header, got %q", r.Header.Get("Cookie"))
		}
		var reqBody struct {
			CertReqFile string `json:"certReqFile"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Errorf("decode JSON body failed: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		csrBlock, _ := pem.Decode([]byte(reqBody.CertReqFile))
		if csrBlock == nil {
			t.Errorf("missing CSR PEM in JSON certReqFile")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		csr, err := x509.ParseCertificateRequest(csrBlock.Bytes)
		if err != nil {
			t.Errorf("bad CSR: %v", err)
			return
		}
		if err := csr.CheckSignature(); err != nil {
			t.Errorf("invalid CSR signature: %v", err)
		}
		if csr.SignatureAlgorithm != x509.SHA512WithRSA {
			t.Errorf("expected SHA512WithRSA CSR, got %v", csr.SignatureAlgorithm)
		}
		if len(csr.Subject.CommonName) != 36 || !strings.HasSuffix(csr.Subject.CommonName, "Lite") {
			t.Errorf("expected 36-char *Lite CN, got %q", csr.Subject.CommonName)
		}
		if len(csr.Subject.Country) != 1 || csr.Subject.Country[0] != "CN" ||
			len(csr.Subject.Organization) != 1 || csr.Subject.Organization[0] != "Huawei" ||
			len(csr.Subject.OrganizationalUnit) != 1 || csr.Subject.OrganizationalUnit[0] != "ICS_LITE" {
			t.Errorf("unexpected CSR Subject RDNs: %+v", csr.Subject)
		}

		switch r.URL.Path {
		case "/issue":
			issueCalls.Add(1)
			if r.TLS == nil || len(r.TLS.PeerCertificates) != 0 {
				t.Errorf("expected /issue without client mTLS cert, got %d peer certs", len(r.TLS.PeerCertificates))
			}
			certPEM := pki.signCSR(t, csr, 10, 10*24*time.Hour) // < 30d => NeedsRenew=true
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code":   0,
				"result": map[string]string{"certContent": certPEM},
			})
		case "/renew":
			renewCalls.Add(1)
			if r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
				t.Errorf("expected /renew to authenticate with existing mTLS client cert, got %d peer certs", len(r.TLS.PeerCertificates))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.TLS.PeerCertificates[0].Subject.CommonName != csr.Subject.CommonName {
				t.Errorf("peer cert CN %q != CSR CN %q", r.TLS.PeerCertificates[0].Subject.CommonName, csr.Subject.CommonName)
			}
			certPEM := pki.signCSR(t, csr, 11, 90*24*time.Hour) // > 30d => NeedsRenew=false
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code":   0,
				"result": map[string]string{"certContent": certPEM},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    pki.caPool,
	}
	srv.StartTLS()
	defer srv.Close()

	cm := NewCertManager(repo, "DEV123456")
	cm.SetAuthProvider(fakeAuthProvider{cookie: "hwssotinter3=demo"})
	cm.SetKeyBits(2048)
	cm.SetRootCAs(pki.caPool)
	cm.SetEndpoints(srv.URL+"/issue", srv.URL+"/renew")

	// 默认必须开启服务端 TLS 证书校验
	if cm.GetTLSConfig().InsecureSkipVerify {
		t.Fatal("expected GetTLSConfig().InsecureSkipVerify == false by default")
	}
	if cm.GetNonMTLSTLSConfig().InsecureSkipVerify {
		t.Fatal("expected GetNonMTLSTLSConfig().InsecureSkipVerify == false by default")
	}

	// 验证 GenerateKeyAndCSR 使用 PKCS#8 PRIVATE KEY
	keyPEM, _, err := cm.GenerateKeyAndCSR()
	if err != nil {
		t.Fatalf("GenerateKeyAndCSR failed: %v", err)
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil || kb.Type != "PRIVATE KEY" {
		t.Fatalf("expected PKCS#8 PRIVATE KEY PEM, got %+v", kb)
	}

	// 签发前调用 RenewCert 必须立即报错且不发请求
	if _, err := cm.RenewCert(rCtx()); err == nil {
		t.Fatal("expected RenewCert to fail when no client certificate is held")
	}
	if renewCalls.Load() != 0 {
		t.Fatalf("RenewCert without cert must not contact server, got %d calls", renewCalls.Load())
	}

	// 1. 首次签发（无 mTLS 客户端证书）
	st, err := cm.IssueCert(rCtx())
	if err != nil {
		t.Fatalf("IssueCert failed: %v", err)
	}
	if !st.HasCert || !st.NeedsRenew {
		t.Fatalf("expected HasCert=true and NeedsRenew=true (10d expiry), got %+v", st)
	}
	if len(cm.GetTLSConfig().Certificates) != 1 {
		t.Fatal("expected TLSConfig to include issued cert")
	}
	if len(cm.GetNonMTLSTLSConfig().Certificates) != 0 {
		t.Fatal("expected NonMTLSTLSConfig to omit client cert")
	}

	// 2. 重建 CertManager 验证随机 clientMark 与证书从 DB 持久化恢复
	cmReload := NewCertManager(repo, "DIFFERENT_FALLBACK_ID")
	cmReload.SetAuthProvider(fakeAuthProvider{cookie: "hwssotinter3=demo"})
	cmReload.SetKeyBits(2048)
	cmReload.SetRootCAs(pki.caPool)
	cmReload.SetEndpoints(srv.URL+"/issue", srv.URL+"/renew")
	if !cmReload.GetStatus().HasCert || cmReload.GetStatus().DeviceID != st.DeviceID {
		t.Fatalf("expected reloaded cert with persisted clientMark %q, got %+v", st.DeviceID, cmReload.GetStatus())
	}

	// 3. EnsureValidCert 自动触发 mTLS 续期，续期后不再重复续期
	if err := cmReload.EnsureValidCert(rCtx()); err != nil {
		t.Fatalf("EnsureValidCert failed: %v", err)
	}
	if renewCalls.Load() != 1 {
		t.Fatalf("expected 1 renew call, got %d", renewCalls.Load())
	}
	if cmReload.GetStatus().NeedsRenew {
		t.Fatalf("expected NeedsRenew=false after 90d renewal, got %+v", cmReload.GetStatus())
	}
	if err := cmReload.EnsureValidCert(rCtx()); err != nil {
		t.Fatalf("second EnsureValidCert failed: %v", err)
	}
	if renewCalls.Load() != 1 {
		t.Fatalf("expected no duplicate renew call, got %d", renewCalls.Load())
	}
	if issueCalls.Load() != 1 {
		t.Fatalf("expected 1 issue call, got %d", issueCalls.Load())
	}

	// 4. 修改 repo 中的 clientMark 后，旧证书 Subject CN 不匹配应被忽略
	if err := repo.SetSetting(settingClientMark, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaLite"); err != nil {
		t.Fatal(err)
	}
	cmMismatch := NewCertManager(repo, "")
	if cmMismatch.GetStatus().HasCert {
		t.Fatalf("expected mismatched CN cert ignored on load, got %+v", cmMismatch.GetStatus())
	}
}

func TestCertManagerDefaultTLSVerifiesServerCert(t *testing.T) {
	pki := newTestPKI(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0})
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{pki.serverCert}}
	srv.StartTLS()
	defer srv.Close()

	// 未注入 RootCAs 且默认 InsecureSkipVerify=false 时，应拒绝自签名测试 CA
	cm := NewCertManager(nil, "DEV123456")
	cm.SetKeyBits(2048)
	cm.SetEndpoints(srv.URL+"/issue", srv.URL+"/renew")
	if _, err := cm.IssueCert(rCtx()); err == nil {
		t.Fatal("expected TLS certificate verification failure for untrusted test CA")
	}
}

func TestCertManagerAuthAndErrorHandling(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/unauth":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"用户登录失效，请重新登录","code":"houp-119-30001","cause":"","action":""}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"40001","msg":"invalid csr payload"}`))
		}
	}))
	defer srv.Close()

	cm := NewCertManager(nil, "DEV123456")
	cm.SetKeyBits(2048)
	cm.SetEndpoints(srv.URL+"/unauth", srv.URL+"/bad")

	_, err := cm.IssueCert(rCtx())
	if err == nil || !strings.Contains(err.Error(), "登录态") || !strings.Contains(err.Error(), "houp-119-30001") {
		t.Fatalf("expected clear 401 auth error, got %v", err)
	}

	cm.SetEndpoints(srv.URL+"/bad", srv.URL+"/bad")
	_, err = cm.IssueCert(rCtx())
	if err == nil || !strings.Contains(err.Error(), "invalid csr payload") || !strings.Contains(err.Error(), "40001") {
		t.Fatalf("expected error detail from msg/code, got %v", err)
	}
}
