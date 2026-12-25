package houp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

func TestCertManagerIssueAndTLSConfig(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "houp.db"))
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	repo := store.NewRepository(db)

	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(20 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		if len(csr.Subject.CommonName) != 36 || !strings.HasSuffix(csr.Subject.CommonName, "Lite") {
			t.Errorf("expected 36-char *Lite CN, got %q", csr.Subject.CommonName)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(2),
			Subject:      csr.Subject,
			NotBefore:    time.Now().Add(-time.Minute),
			NotAfter:     time.Now().Add(10 * 24 * time.Hour),
		}
		certDER, _ := x509.CreateCertificate(rand.Reader, tmpl, caCert, csr.PublicKey, caKey)
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code":   0,
			"result": map[string]string{"certContent": string(certPEM)},
		})
	}))
	defer srv.Close()

	cm := NewCertManager(repo, "DEV123456")
	cm.SetAuthProvider(fakeAuthProvider{cookie: "hwssotinter3=demo"})
	cm.SetKeyBits(2048) // accelerate test
	cm.SetEndpoints(srv.URL+"/issue", srv.URL+"/renew")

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

	// 验证续期同样走 JSON 格式且成功
	st2, err := cm.RenewCert(rCtx())
	if err != nil {
		t.Fatalf("RenewCert failed: %v", err)
	}
	if !st2.HasCert {
		t.Fatalf("expected HasCert=true after renew")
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

	_, err = cm.RenewCert(rCtx())
	if err == nil || !strings.Contains(err.Error(), "invalid csr payload") || !strings.Contains(err.Error(), "40001") {
		t.Fatalf("expected error detail from msg/code, got %v", err)
	}
}
