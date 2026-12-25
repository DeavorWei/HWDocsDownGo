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
	"testing"
	"time"

	"hwdocsdown/internal/store"
)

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
		_ = r.ParseForm()
		csrBlock, _ := pem.Decode([]byte(r.FormValue("certReqFile")))
		if csrBlock == nil {
			t.Errorf("missing CSR PEM")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		csr, err := x509.ParseCertificateRequest(csrBlock.Bytes)
		if err != nil {
			t.Errorf("bad CSR: %v", err)
			return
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
}
