package verify

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/smallstep/pkcs7"
)

func TestEmbeddedHuaweiKeysAndRootCAParse(t *testing.T) {
	if _, err := loadDefaultTrustStore(); err != nil {
		t.Fatalf("failed to parse embedded Huawei Root CA G2: %v", err)
	}
	kr, err := loadDefaultPGPKeyRing()
	if err != nil || len(kr) == 0 {
		t.Fatalf("failed to parse embedded Huawei OpenPGP keys: %v (len=%d)", err, len(kr))
	}
}

func TestCMSVerifyTamperAndCRL(t *testing.T) {
	dir := t.TempDir()

	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Root CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(99),
		Subject:      pkix.Name{CommonName: "Test Signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
	}
	leafDER, _ := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	leafCert, _ := x509.ParseCertificate(leafDER)

	payload := []byte("huawei-firmware-payload-ok")
	sd, err := pkcs7.NewSignedData(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := sd.AddSigner(leafCert, leafKey, pkcs7.SignerInfoConfig{}); err != nil {
		t.Fatal(err)
	}
	sd.Detach()
	sigDER, err := sd.Finish()
	if err != nil {
		t.Fatal(err)
	}

	payloadPath := filepath.Join(dir, "fw.bin")
	tamperedPath := filepath.Join(dir, "fw_bad.bin")
	sigPath := filepath.Join(dir, "fw.bin.p7s")
	_ = os.WriteFile(payloadPath, payload, 0644)
	_ = os.WriteFile(tamperedPath, []byte("tampered"), 0644)
	_ = os.WriteFile(sigPath, sigDER, 0644)

	crl := NewCRLManager(dir)
	signer, err := VerifyCMSDetachedFile(payloadPath, sigPath, pool, crl)
	if err != nil || signer != "Test Signer" {
		t.Fatalf("expected valid CMS verify, signer=%q err=%v", signer, err)
	}
	if _, err := VerifyCMSDetachedFile(tamperedPath, sigPath, pool, crl); err == nil {
		t.Fatal("expected tampered payload rejected")
	}

	// CRL revocation check
	crlTmpl := &x509.RevocationList{
		Number:     big.NewInt(1),
		ThisUpdate: time.Now().Add(-time.Minute),
		NextUpdate: time.Now().Add(time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{
			{SerialNumber: big.NewInt(99), RevocationTime: time.Now()},
		},
	}
	crlDER, err := x509.CreateRevocationList(rand.Reader, crlTmpl, caCert, caKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := crl.LoadCRLBytes(crlDER); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCMSDetachedFile(payloadPath, sigPath, pool, crl); err == nil {
		t.Fatal("expected revoked cert rejected")
	}
}

func TestPGPDetachedVerifyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	entity, err := openpgp.NewEntity("Test", "", "test@example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("pgp-signed-artifact")
	var sigBuf bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&sigBuf, entity, bytes.NewReader(payload), nil); err != nil {
		t.Fatal(err)
	}
	fp := filepath.Join(dir, "pkg.bin")
	sp := filepath.Join(dir, "pkg.bin.asc")
	_ = os.WriteFile(fp, payload, 0644)
	_ = os.WriteFile(sp, sigBuf.Bytes(), 0644)

	if _, err := VerifyPGPDetachedFile(fp, sp, openpgp.EntityList{entity}); err != nil {
		t.Fatalf("expected valid PGP verify, got %v", err)
	}
	badFP := filepath.Join(dir, "pkg_bad.bin")
	_ = os.WriteFile(badFP, []byte("bad"), 0644)
	if _, err := VerifyPGPDetachedFile(badFP, sp, openpgp.EntityList{entity}); err == nil {
		t.Fatal("expected tampered PGP rejected")
	}
}
