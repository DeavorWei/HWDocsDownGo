package verify

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/smallstep/pkcs7"
)

func TestEmbeddedHuaweiKeysRootCAAndCRLParse(t *testing.T) {
	if _, err := loadDefaultTrustStore(); err != nil {
		t.Fatalf("failed to parse embedded Huawei Root CA G2: %v", err)
	}
	kr, err := loadDefaultPGPKeyRing()
	if err != nil || len(kr) < 2 {
		t.Fatalf("failed to parse embedded Huawei OpenPGP keys (RSA+ECC): %v (len=%d)", err, len(kr))
	}
	// 验证内嵌华为 libsign_crls.crl 自动兜底加载
	crl := NewCRLManager(t.TempDir())
	if crl.LoadedFrom() != "embedded" {
		t.Fatalf("expected embedded fallback CRL loaded, got %q (direct load err=%v)", crl.LoadedFrom(), crl.LoadCRLBytes(embeddedHuaweiCRL))
	}
	if crl.Count() == 0 {
		t.Log("embedded Huawei CRL parsed cleanly (0 revoked entries)")
	}
}

func makeTestCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey, *x509.CertPool) {
	return makeTestCAWithCN(t, "Test Root CA")
}

func makeTestCAWithCN(t *testing.T, cn string) (*x509.Certificate, *ecdsa.PrivateKey, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-365 * 24 * time.Hour),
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
	return caCert, caKey, pool
}

func makeLeafCert(t *testing.T, caCert *x509.Certificate, caKey *ecdsa.PrivateKey, serial int64, cn string, notBefore, notAfter time.Time, ku x509.KeyUsage, ekus []x509.ExtKeyUsage, customEKUs []asn1.ObjectIdentifier) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:       big.NewInt(serial),
		Subject:            pkix.Name{CommonName: cn},
		NotBefore:          notBefore,
		NotAfter:           notAfter,
		KeyUsage:           ku,
		ExtKeyUsage:        ekus,
		UnknownExtKeyUsage: customEKUs,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, k
}

func TestCMSVerifyStreamingEKUKeyUsageMultiSignerAndCRL(t *testing.T) {
	dir := t.TempDir()
	caCert, caKey, pool := makeTestCA(t)

	now := time.Now()
	leafCert, leafKey := makeLeafCert(
		t, caCert, caKey, 99, "Test Huawei Signer",
		now.Add(-time.Hour), now.Add(24*time.Hour),
		x509.KeyUsageDigitalSignature,
		nil,
		[]asn1.ObjectIdentifier{oidHuaweiCMSCodeSign},
	)

	payload := bytes.Repeat([]byte("huawei-firmware-streaming-payload-"), 2048)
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
	crl.SetIssuerCerts([]*x509.Certificate{caCert})

	// 1. 合法流式 CMS 验签通过
	signer, err := VerifyCMSDetachedFile(payloadPath, sigPath, pool, crl)
	if err != nil || signer != "Test Huawei Signer" {
		t.Fatalf("expected valid CMS verify, signer=%q err=%v", signer, err)
	}

	// 2. 文件篡改拦截
	if _, err := VerifyCMSDetachedFile(tamperedPath, sigPath, pool, crl); err == nil {
		t.Fatal("expected tampered payload rejected")
	}

	// 3. 缺少华为 EKU OID (1.3.6.1.4.1.2011.201.1.3.4) 必须拒绝
	noEKUCert, noEKUKey := makeLeafCert(
		t, caCert, caKey, 100, "No EKU Signer",
		now.Add(-time.Hour), now.Add(24*time.Hour),
		x509.KeyUsageDigitalSignature,
		[]x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		nil,
	)
	sdNoEKU, _ := pkcs7.NewSignedData(payload)
	_ = sdNoEKU.AddSigner(noEKUCert, noEKUKey, pkcs7.SignerInfoConfig{})
	sdNoEKU.Detach()
	sigNoEKU, _ := sdNoEKU.Finish()
	sigNoEKUPath := filepath.Join(dir, "no_eku.p7s")
	_ = os.WriteFile(sigNoEKUPath, sigNoEKU, 0644)
	if _, err := VerifyCMSDetachedFile(payloadPath, sigNoEKUPath, pool, crl); err == nil || !strings.Contains(err.Error(), "OID") {
		t.Fatalf("expected missing Huawei EKU OID rejected, got %v", err)
	}

	// 4. 缺少 KeyUsageDigitalSignature 必须拒绝
	noKUCert, noKUKey := makeLeafCert(
		t, caCert, caKey, 101, "No KU Signer",
		now.Add(-time.Hour), now.Add(24*time.Hour),
		x509.KeyUsageKeyEncipherment,
		nil,
		[]asn1.ObjectIdentifier{oidHuaweiCMSCodeSign},
	)
	sdNoKU, _ := pkcs7.NewSignedData(payload)
	_ = sdNoKU.AddSigner(noKUCert, noKUKey, pkcs7.SignerInfoConfig{})
	sdNoKU.Detach()
	sigNoKU, _ := sdNoKU.Finish()
	sigNoKUPath := filepath.Join(dir, "no_ku.p7s")
	_ = os.WriteFile(sigNoKUPath, sigNoKU, 0644)
	if _, err := VerifyCMSDetachedFile(payloadPath, sigNoKUPath, pool, crl); err == nil || !strings.Contains(err.Error(), "DigitalSignature") {
		t.Fatalf("expected missing DigitalSignature KeyUsage rejected, got %v", err)
	}

	// 5. 多 SignerInfo 必须拒绝
	sdMulti, _ := pkcs7.NewSignedData(payload)
	_ = sdMulti.AddSigner(leafCert, leafKey, pkcs7.SignerInfoConfig{})
	_ = sdMulti.AddSigner(leafCert, leafKey, pkcs7.SignerInfoConfig{})
	sdMulti.Detach()
	sigMulti, _ := sdMulti.Finish()
	sigMultiPath := filepath.Join(dir, "multi.p7s")
	_ = os.WriteFile(sigMultiPath, sigMulti, 0644)
	if _, err := VerifyCMSDetachedFile(payloadPath, sigMultiPath, pool, crl); err == nil || !strings.Contains(err.Error(), "SignerInfo") {
		t.Fatalf("expected multi-signer CMS rejected, got %v", err)
	}

	// 6. CRL 签发者签名校验与证书吊销拦截 (20005)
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
	if err := crl.LoadCRLBytesWithIssuer(crlDER, caCert); err != nil {
		t.Fatalf("LoadCRLBytesWithIssuer valid failed: %v", err)
	}
	// 用错误签发者密钥伪造的 CRL 必须被拒绝
	wrongCA, wrongKey, _ := makeTestCA(t)
	badCRLDER, _ := x509.CreateRevocationList(rand.Reader, crlTmpl, wrongCA, wrongKey)
	if err := crl.LoadCRLBytesWithIssuer(badCRLDER, caCert); err == nil {
		t.Fatal("expected forged CRL with mismatched issuer rejected")
	}
	if _, err := VerifyCMSDetachedFile(payloadPath, sigPath, pool, crl); err == nil || !errors.Is(err, ErrCertRevoked) {
		t.Fatalf("expected ErrCertRevoked (20005), got %v", err)
	}
}

func TestCMSVerifyRFC3161TimestampOnExpiredSigner(t *testing.T) {
	dir := t.TempDir()
	caCert, caKey, pool := makeTestCA(t)

	// 签名证书仅在未来 1 秒内有效，立即签发带 signed attributes 的 CMS + TSA，再等待证书过期后验证 TSA 时间点放行
	signTime := time.Now().UTC().Truncate(time.Second)
	expiredLeaf, expiredKey := makeLeafCert(
		t, caCert, caKey, 200, "Expired Timestamped Signer",
		signTime.Add(-24*time.Hour), signTime.Add(1*time.Second),
		x509.KeyUsageDigitalSignature,
		nil,
		[]asn1.ObjectIdentifier{oidHuaweiCMSCodeSign},
	)
	tsaCert, tsaKey := makeLeafCert(
		t, caCert, caKey, 201, "Test TSA",
		signTime.Add(-24*time.Hour), signTime.Add(24*time.Hour),
		x509.KeyUsageDigitalSignature,
		[]x509.ExtKeyUsage{x509.ExtKeyUsageTimeStamping},
		nil,
	)

	payload := []byte("timestamped-huawei-package")
	payloadPath := filepath.Join(dir, "pkg.bin")
	_ = os.WriteFile(payloadPath, payload, 0644)

	// 1. 构造含标准 signed attributes（含 signingTime = signTime）的 CMS 签名
	baseSD, err := pkcs7.NewSignedData(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := baseSD.AddSigner(expiredLeaf, expiredKey, pkcs7.SignerInfoConfig{}); err != nil {
		t.Fatal(err)
	}
	baseSD.Detach()
	baseDER, err := baseSD.Finish()
	if err != nil {
		t.Fatal(err)
	}

	// 2. 为该 EncryptedDigest 签发合法的 RFC3161 TSA Token（GenTime = signTime）
	si, err := parseCMSSignerInfoASN1(baseDER)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(si.EncryptedDigest)
	tstInfo := asn1TSTInfo{
		Version: 1,
		Policy:  asn1.ObjectIdentifier{1, 2, 3, 4},
		MessageImprint: asn1MessageImprint{
			HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256},
			HashedMessage: digest[:],
		},
		SerialNumber: big.NewInt(777),
		GenTime:      signTime,
	}
	tstDER, err := asn1.Marshal(tstInfo)
	if err != nil {
		t.Fatal(err)
	}
	tsaSD, err := pkcs7.NewSignedData(tstDER)
	if err != nil {
		t.Fatal(err)
	}
	if err := tsaSD.AddSigner(tsaCert, tsaKey, pkcs7.SignerInfoConfig{}); err != nil {
		t.Fatal(err)
	}
	tsaTokenDER, err := tsaSD.Finish()
	if err != nil {
		t.Fatal(err)
	}

	// 将 TSA Token 注入原 CMS 的 SignerInfo.UnauthenticatedAttributes
	var ci asn1ContentInfo
	if _, err := asn1.Unmarshal(baseDER, &ci); err != nil {
		t.Fatal(err)
	}
	var sdStruct asn1SignedData
	if _, err := asn1.Unmarshal(ci.Content.Bytes, &sdStruct); err != nil {
		t.Fatal(err)
	}
	sdStruct.SignerInfos[0].UnauthenticatedAttributes = []asn1Attribute{
		{
			Type: oidSignatureTimeStampToken,
			Values: asn1.RawValue{
				Class:      asn1.ClassUniversal,
				Tag:        asn1.TagSet,
				IsCompound: true,
				Bytes:      tsaTokenDER,
			},
		},
	}
	newSDBytes, err := asn1.Marshal(sdStruct)
	if err != nil {
		t.Fatal(err)
	}
	ci.Content = asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: newSDBytes}
	tsSigDER, err := asn1.Marshal(ci)
	if err != nil {
		t.Fatal(err)
	}

	// 等待签名证书自然过期，确保当前时间已超出 NotAfter
	time.Sleep(1200 * time.Millisecond)

	// 无 TSA 时通过 VerifyCMSDetachedFile 必须按当前时间验链并拒绝过期证书（防止伪造/回拨 signingTime 绕过过期拦截）
	basePath := filepath.Join(dir, "no_tsa.p7s")
	_ = os.WriteFile(basePath, baseDER, 0644)
	if _, err := VerifyCMSDetachedFile(payloadPath, basePath, pool, nil); err == nil {
		t.Fatal("expected VerifyCMSDetachedFile without TSA to reject expired cert even with signed signingTime")
	}

	// 将含 TSA 的 DER 转为不定长 BER（0x30 0x80 ... 0x00 0x00），验证 BER 归一化与 TSA 正常提取
	var rawCI asn1.RawValue
	if _, err := asn1.Unmarshal(tsSigDER, &rawCI); err != nil {
		t.Fatal(err)
	}
	berSig := append([]byte{0x30, 0x80}, rawCI.Bytes...)
	berSig = append(berSig, 0x00, 0x00)
	berSigPath := filepath.Join(dir, "with_tsa_ber.p7s")
	_ = os.WriteFile(berSigPath, berSig, 0644)

	tsSigPath := filepath.Join(dir, "with_tsa.p7s")
	_ = os.WriteFile(tsSigPath, tsSigDER, 0644)

	signer, err := VerifyCMSDetachedFile(payloadPath, tsSigPath, pool, nil)
	if err != nil || signer != "Expired Timestamped Signer" {
		t.Fatalf("expected TSA-timestamped expired signer to verify at GenTime, got signer=%q err=%v", signer, err)
	}
	signerBER, err := VerifyCMSDetachedFile(payloadPath, berSigPath, pool, nil)
	if err != nil || signerBER != "Expired Timestamped Signer" {
		t.Fatalf("expected BER indefinite-length TSA CMS to verify, got signer=%q err=%v", signerBER, err)
	}

	// 测试按签发者+吊销时间精确核验：
	// 1) 证书在 TSA GenTime 之后才被吊销 -> TSA 签名在吊销前产生，必须放行
	crlAfter := NewCRLManager(dir)
	crlAfter.SetIssuerCerts([]*x509.Certificate{caCert})
	crlAfterDER, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(10),
		ThisUpdate: signTime.Add(-time.Minute),
		NextUpdate: signTime.Add(24 * time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{
			{SerialNumber: big.NewInt(200), RevocationTime: signTime.Add(30 * time.Second)},
		},
	}, caCert, caKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := crlAfter.LoadCRLBytes(crlAfterDER); err != nil {
		t.Fatalf("LoadCRLBytes failed: %v", err)
	}
	if _, err := VerifyCMSDetachedFile(payloadPath, tsSigPath, pool, crlAfter); err != nil {
		t.Fatalf("expected TSA signed BEFORE revocation time to pass, got %v", err)
	}

	// 2) 证书在 TSA GenTime 之前已被吊销 -> 必须报 ErrCertRevoked (20005)
	crlBeforeDER, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:     big.NewInt(11),
		ThisUpdate: signTime.Add(-time.Hour),
		NextUpdate: signTime.Add(24 * time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{
			{SerialNumber: big.NewInt(200), RevocationTime: signTime.Add(-10 * time.Second)},
		},
	}, caCert, caKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := crlAfter.LoadCRLBytes(crlBeforeDER); err != nil {
		t.Fatalf("LoadCRLBytes failed: %v", err)
	}
	if _, err := VerifyCMSDetachedFile(payloadPath, tsSigPath, pool, crlAfter); err == nil || !errors.Is(err, ErrCertRevoked) {
		t.Fatalf("expected TSA signed AFTER revocation time rejected with ErrCertRevoked, got %v", err)
	}

	// 3) 未知签发者伪造的 CRL（同 CN 仿冒与异 CN 未知 CA）调用 LoadCRLBytes 均必须拒绝且不得清空既有吊销表
	spoofCA, spoofKey, _ := makeTestCA(t)
	spoofCRLDER, _ := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number: big.NewInt(1), ThisUpdate: time.Now().Add(-time.Minute), NextUpdate: time.Now().Add(time.Hour),
	}, spoofCA, spoofKey)
	if err := crlAfter.LoadCRLBytes(spoofCRLDER); err == nil {
		t.Fatal("expected LoadCRLBytes to reject forged CRL spoofing same CN")
	}
	otherCA, otherKey, _ := makeTestCAWithCN(t, "Other Trusted CA")
	otherCRLDER, _ := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number: big.NewInt(1), ThisUpdate: time.Now().Add(-time.Minute), NextUpdate: time.Now().Add(time.Hour),
	}, otherCA, otherKey)
	if err := crlAfter.LoadCRLBytes(otherCRLDER); err == nil {
		t.Fatal("expected LoadCRLBytes to reject CRL from untrusted issuer")
	}
	if crlAfter.Count() != 1 {
		t.Fatalf("rejected rogue CRL must not clear existing revocations, count=%d", crlAfter.Count())
	}

	// 4) 不同签发者的相同序列号互不污染（otherCA 签发的 serial=200 不应被 caCert 的 CRL 误判吊销）
	otherLeaf, _ := makeLeafCert(
		t, otherCA, otherKey, 200, "Other CA Same Serial",
		signTime.Add(-time.Hour), signTime.Add(24*time.Hour),
		x509.KeyUsageDigitalSignature, nil, []asn1.ObjectIdentifier{oidHuaweiCMSCodeSign},
	)
	if crlAfter.IsRevokedAt(otherLeaf, time.Now().UTC()) {
		t.Fatal("same serial from a different issuer must NOT be treated as revoked")
	}
}

func TestPGPDetachedVerifyRoundTripAndExpiredKey(t *testing.T) {
	dir := t.TempDir()
	// 创建已过期密钥（创建于 2021-01-19，有效期 1 天，早于当前时间），模拟华为已过期 ECC 公钥
	pastTime := time.Date(2021, 1, 19, 0, 0, 0, 0, time.UTC)
	cfg := &packet.Config{
		Time:            func() time.Time { return pastTime },
		DefaultHash:     crypto.SHA256,
		KeyLifetimeSecs: 86400, // 1 天后过期
		Algorithm:       packet.PubKeyAlgoECDSA,
		Curve:           packet.CurveNistP256,
		DefaultCipher:   packet.CipherAES256,
	}
	entity, err := openpgp.NewEntity("Huawei Expired ECC Test", "", "support@huawei.com", cfg)
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte("pgp-signed-artifact-expired-key")
	var sigBuf bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&sigBuf, entity, bytes.NewReader(payload), cfg); err != nil {
		t.Fatal(err)
	}
	fp := filepath.Join(dir, "pkg.bin")
	sp := filepath.Join(dir, "pkg.bin.asc")
	_ = os.WriteFile(fp, payload, 0644)
	_ = os.WriteFile(sp, sigBuf.Bytes(), 0644)

	// 必须忽略密钥到期时间并验签通过（对齐 PGPVerifyServiceImpl.java）
	signer, err := VerifyPGPDetachedFile(fp, sp, openpgp.EntityList{entity})
	if err != nil || !strings.Contains(signer, "Huawei Expired ECC Test") {
		t.Fatalf("expected expired PGP key verification to pass like ICSLite, got signer=%q err=%v", signer, err)
	}

	// 篡改文件必须拦截
	badFP := filepath.Join(dir, "pkg_bad.bin")
	_ = os.WriteFile(badFP, []byte("bad"), 0644)
	if _, err := VerifyPGPDetachedFile(badFP, sp, openpgp.EntityList{entity}); err == nil || !errors.Is(err, ErrSigInvalid) {
		t.Fatalf("expected tampered PGP rejected with ErrSigInvalid, got %v", err)
	}
}

func TestVerifierErrorCodesAndCRLTLSUpdate(t *testing.T) {
	dir := t.TempDir()
	v := NewVerifier(dir)

	// 1. 签名文件不存在 -> 20004 (ErrCodeSigDownload)
	fp := filepath.Join(dir, "a.bin")
	_ = os.WriteFile(fp, []byte("hello"), 0644)
	res := v.VerifyFile(fp, filepath.Join(dir, "missing.asc"))
	if res.Valid || res.ErrorCode != "20004" {
		t.Fatalf("expected errorCode 20004 for missing sig, got %+v", res)
	}

	// 2. CRLManager.Update 默认验证 TLS 服务端证书
	caCert, caKey, pool := makeTestCA(t)
	srvKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(50), Subject: pkix.Name{CommonName: "127.0.0.1"},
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

	crlDER, _ := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number: big.NewInt(2), ThisUpdate: time.Now().Add(-time.Minute), NextUpdate: time.Now().Add(time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{SerialNumber: big.NewInt(12345), RevocationTime: time.Now()}},
	}, caCert, caKey)

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(crlDER)
	}))
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}}
	ts.StartTLS()
	defer ts.Close()

	crlMgr := NewCRLManager(t.TempDir())
	crlMgr.SetCRLURL(ts.URL)
	crlMgr.SetIssuerCerts([]*x509.Certificate{caCert})
	// 未设置 RootCAs 时必须拒绝自签 HTTPS
	if _, err := crlMgr.Update(context.Background()); err == nil {
		t.Fatal("expected CRLManager.Update to verify TLS cert by default")
	}
	// 设置 RootCAs 后成功拉取并落盘（覆盖直接 DER 与华为官方 libsign.zip 两种格式）
	crlMgr.SetRootCAs(pool)
	cnt, err := crlMgr.Update(context.Background())
	if err != nil || cnt != 1 || !crlMgr.IsRevoked(big.NewInt(12345)) {
		t.Fatalf("CRLManager.Update with RootCAs failed: cnt=%d err=%v", cnt, err)
	}

	// 验证 libsign.zip（内含 libsign_crls.crl）自动解压加载
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	zf, _ := zw.Create("libsign_crls.crl")
	_, _ = zf.Write(crlDER)
	_ = zw.Close()

	crlMgrZip := NewCRLManager(t.TempDir())
	crlMgrZip.SetIssuerCerts([]*x509.Certificate{caCert})
	if err := crlMgrZip.LoadCRLBytes(zipBuf.Bytes()); err != nil || !crlMgrZip.IsRevoked(big.NewInt(12345)) {
		t.Fatalf("LoadCRLBytes failed on libsign.zip bundle: err=%v count=%d", err, crlMgrZip.Count())
	}

	// 验证 TSA/CA 角色对 SUPERSEDED(4) 吊销原因码豁免，而叶子签名者仍判吊销
	supersededCRL, _ := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number: big.NewInt(3), ThisUpdate: time.Now().Add(-time.Hour), NextUpdate: time.Now().Add(time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{
			{SerialNumber: big.NewInt(50), RevocationTime: time.Now().Add(-time.Minute), ReasonCode: 4},
		},
	}, caCert, caKey)
	if err := crlMgrZip.LoadCRLBytes(supersededCRL); err != nil {
		t.Fatal(err)
	}
	srvCert, _ := x509.ParseCertificate(srvDER)
	if !crlMgrZip.IsRevokedAtForRole(srvCert, time.Now().UTC(), false) {
		t.Fatal("leaf cert with superseded reason should still be revoked")
	}
	if crlMgrZip.IsRevokedAtForRole(srvCert, time.Now().UTC(), true) {
		t.Fatal("TSA/CA cert with superseded(4) reason must be exempted per ICSLite CrlWrapper")
	}
}
