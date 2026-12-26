package houp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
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

func rCtx() context.Context {
	return context.Background()
}

func TestConvertToPBIID(t *testing.T) {
	cases := []struct {
		id, domain, want string
	}{
		{"12345", "1", "PBI2-12345"},
		{"12345", "2", "PBI1-12345"},
		{"12345", "0", "PBI1-12345"},
		{"PBI2-999", "2", "PBI2-999"},
		{"PBI1-888", "1", "PBI1-888"},
		{"PBI99-777", "1", "PBI99-777"},
		{"", "1", ""},
	}
	for _, tc := range cases {
		if got := ConvertToPBIID(tc.id, tc.domain); got != tc.want {
			t.Errorf("ConvertToPBIID(%q, %q) = %q, want %q", tc.id, tc.domain, got, tc.want)
		}
	}
}

func TestClientAllEndpointsAndMTLSContracts(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "client.db"))
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	repo := store.NewRepository(db)
	pki := newTestPKI(t)

	var renewHits atomic.Int32
	houpSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("lang") != "zh" {
			t.Errorf("%s %s: expected lang=zh header, got %q", r.Method, r.URL.Path, r.Header.Get("lang"))
		}
		if !strings.Contains(r.Header.Get("User-Agent"), "ICS Lite") {
			t.Errorf("%s %s: expected ICS Lite User-Agent, got %q", r.Method, r.URL.Path, r.Header.Get("User-Agent"))
		}

		switch r.URL.Path {
		case "/issue", "/renew":
			var reqBody struct {
				CertReqFile string `json:"certReqFile"`
			}
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			blk, _ := pem.Decode([]byte(reqBody.CertReqFile))
			csr, _ := x509.ParseCertificateRequest(blk.Bytes)
			validFor := 10 * 24 * time.Hour // issue short-lived cert to test auto-renew
			if r.URL.Path == "/renew" {
				renewHits.Add(1)
				validFor = 90 * 24 * time.Hour
			}
			certPEM := pki.signCSR(t, csr, 100+int64(renewHits.Load()), validFor)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code":   0,
				"result": map[string]string{"certContent": certPEM},
			})
			return
		}

		// 所有 HOUP 业务接口必须携带 mTLS 客户端证书和 Cookie
		if r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
			t.Errorf("%s %s: expected mTLS client cert, got %d", r.Method, r.URL.Path, len(r.TLS.PeerCertificates))
		}
		if !strings.Contains(r.Header.Get("Cookie"), "hwssotinter3=tok") {
			t.Errorf("%s %s: expected SSO Cookie header, got %q", r.Method, r.URL.Path, r.Header.Get("Cookie"))
		}

		switch r.URL.Path {
		case "/clientservice/v1/softwarelist/productline":
			if r.Method != http.MethodGet || r.URL.Query().Get("domain") != "2" {
				t.Errorf("productline bad request: %s %s", r.Method, r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code":0,"result":[{"id":"PL1","name":"Switch"}]}`))
		case "/clientservice/v1/softwarelist/product":
			if r.Method != http.MethodGet || r.URL.Query().Get("productLineId") != "PL1" {
				t.Errorf("product bad request: %s %s", r.Method, r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code":0,"result":[{"id":"P1","name":"CE16800"}]}`))
		case "/clientservice/v1/softwarelist/version":
			if r.Method != http.MethodGet || r.URL.Query().Get("productId") != "P1" {
				t.Errorf("version bad request: %s %s", r.Method, r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code":0,"result":[{"id":"V1","name":"V200R023"}]}`))
		case "/clientservice/v1/softwarelist/file":
			if r.Method != http.MethodPost {
				t.Errorf("GetFiles must be POST, got %s", r.Method)
			}
			if r.URL.RawQuery != "" {
				t.Errorf("GetFiles must send JSON body without query string, got %q", r.URL.RawQuery)
			}
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("GetFiles decode body failed: %v", err)
			}
			if body["domain"] == "1" {
				if body["productId"] != "PBI2-10" || body["versionId"] != "PBI2-20" || body["productLineId"] != "PBI2-30" {
					t.Errorf("unexpected carrier PBI body: %+v", body)
				}
			} else {
				if body["productId"] != "PBI1-10" || body["versionId"] != "PBI1-20" || body["productLineId"] != "PBI2-30" {
					t.Errorf("unexpected enterprise PBI body: %+v", body)
				}
			}
			_, _ = w.Write([]byte(`{"code":0,"result":{"files":[{"name":"pkg.cc"}]}}`))
		case "/clientservice/v1/softwarelist/file/apply":
			if r.Method != http.MethodPost {
				t.Errorf("ApplySoftwareFile must be POST, got %s", r.Method)
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["productId"] != "PBI1-10" || body["nid"] != "NID1" {
				t.Errorf("unexpected apply body: %+v", body)
			}
			_, _ = w.Write([]byte(`{"code":0,"result":{"applyStatus":"ok"}}`))
		case "/clientservice/v1/apply/file":
			if r.Method != http.MethodPost {
				t.Errorf("GetApplyFiles must be POST, got %s", r.Method)
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["domain"] != "2" || body["applyNum"] != "APP-001" {
				t.Errorf("unexpected apply/file body: %+v", body)
			}
			_, _ = w.Write([]byte(`{"code":0,"result":[{"file":"a.bin"}]}`))
		case "/clientservice/v1/apply/list":
			if r.Method != http.MethodGet || r.URL.Query().Get("domain") != "1" {
				t.Errorf("apply/list bad request: %s %s", r.Method, r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code":0,"result":[{"applyNum":"APP-001"}]}`))
		case "/clientservice/v1/softwarelist/document/type":
			if r.Method != http.MethodPost {
				t.Errorf("GetDocumentTypes must be POST, got %s", r.Method)
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["lang"] != "zh" || body["productName"] != "CE16800" || body["versionName"] != "V200R023" {
				t.Errorf("unexpected document/type body: %+v", body)
			}
			_, _ = w.Write([]byte(`{"code":0,"result":["HDX","PDF"]}`))
		case "/clientservice/v1/softwarelist/search/suggest":
			if r.Method != http.MethodGet ||
				r.URL.Query().Get("domain") != "1" ||
				r.URL.Query().Get("keyword") != "Cloud" ||
				r.URL.Query().Get("size") != "15" {
				t.Errorf("suggest bad request: %s %s", r.Method, r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code":0,"result":["CloudEngine"]}`))
		case "/clientservice/v1/document/detail/list":
			if r.Method != http.MethodPost {
				t.Errorf("GetDocDetails must be POST, got %s", r.Method)
			}
			_, _ = w.Write([]byte(`{"code":0,"result":[{"docId":"DOC1"}]}`))
		case "/clientservice/v1/version/release/properties":
			if r.Method != http.MethodGet || r.URL.Query().Get("lang") != "zh" || r.URL.Query().Get("versionId") != "V1" {
				t.Errorf("version/release/properties bad request: %s %s", r.Method, r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code":0,"result":{"eol":"2030-01-01"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	houpSrv.TLS = &tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    pki.caPool,
	}
	houpSrv.StartTLS()
	defer houpSrv.Close()

	// 独立的 support.huawei.com 测试服务，断言绝不发送 HOUP mTLS 客户端证书和 HOUP Cookie，但发送 ssouuid
	softVerFail := false
	supportSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.PeerCertificates) != 0 {
			t.Errorf("GetSoftVersions must NOT send HOUP mTLS client cert, got %d", len(r.TLS.PeerCertificates))
		}
		if r.Header.Get("Cookie") != "" {
			t.Errorf("GetSoftVersions must NOT send HOUP Cookie, got %q", r.Header.Get("Cookie"))
		}
		if r.Header.Get("ssouuid") != "uuid-999" {
			t.Errorf("GetSoftVersions expected ssouuid=uuid-999, got %q", r.Header.Get("ssouuid"))
		}
		if softVerFail {
			_, _ = w.Write([]byte(`{"code":-1,"msg":"version query error"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":[{"version":"V200R023C00"}]}`))
	}))
	supportSrv.TLS = &tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientAuth:   tls.RequestClientCert,
	}
	supportSrv.StartTLS()
	defer supportSrv.Close()

	authProv := fakeAuthProvider{cookie: "hwssotinter3=tok", uuid: "uuid-999"}
	cm := NewCertManager(repo, "DEV1")
	cm.SetAuthProvider(authProv)
	cm.SetKeyBits(2048)
	cm.SetRootCAs(pki.caPool)
	cm.SetEndpoints(houpSrv.URL+"/issue", houpSrv.URL+"/renew")
	if _, err := cm.IssueCert(rCtx()); err != nil {
		t.Fatalf("IssueCert failed: %v", err)
	}

	c := NewClient(cm, authProv)
	c.SetBaseURLs(houpSrv.URL, supportSrv.URL+"/icsliteweb/api/soft/version/list")

	// 1. GetProductLines（同时验证首次 HOUP 调用前自动触发 EnsureValidCert 续期）
	pl, err := c.GetProductLines(rCtx(), url.Values{"domain": {"2"}})
	if err != nil || !strings.Contains(string(pl), `"PL1"`) || strings.Contains(string(pl), `"result"`) {
		t.Fatalf("GetProductLines unexpected: err=%v body=%s", err, string(pl))
	}
	if renewHits.Load() != 1 {
		t.Fatalf("expected auto-renew triggered once before HOUP request, got %d", renewHits.Load())
	}

	// 2. GetProducts
	if prod, err := c.GetProducts(rCtx(), url.Values{"productLineId": {"PL1"}}); err != nil || !strings.Contains(string(prod), `"CE16800"`) {
		t.Fatalf("GetProducts failed: err=%v body=%s", err, string(prod))
	}
	// 3. GetVersions
	if ver, err := c.GetVersions(rCtx(), url.Values{"productId": {"P1"}}); err != nil || !strings.Contains(string(ver), `"V200R023"`) {
		t.Fatalf("GetVersions failed: err=%v body=%s", err, string(ver))
	}
	// 4. GetFiles (enterprise + carrier)
	if files, err := c.GetFiles(rCtx(), SoftwareFileSearchReq{
		Domain: "2", ProductID: "10", VersionID: "20", ProductLineID: "PBI2-30", ProductName: "CE16800", VersionName: "V200R023",
	}); err != nil || !strings.Contains(string(files), `"pkg.cc"`) {
		t.Fatalf("GetFiles enterprise failed: err=%v body=%s", err, string(files))
	}
	if _, err := c.GetFiles(rCtx(), SoftwareFileSearchReq{
		Domain: "1", ProductID: "10", VersionID: "20", ProductLineID: "30",
	}); err != nil {
		t.Fatalf("GetFiles carrier failed: %v", err)
	}
	// 5. ApplySoftwareFile
	if applyRes, err := c.ApplySoftwareFile(rCtx(), SoftwareApplyReq{
		Domain: "2", ProductID: "10", VersionID: "20", ProductLineID: "30", NID: "NID1",
	}); err != nil || !strings.Contains(string(applyRes), `"applyStatus"`) {
		t.Fatalf("ApplySoftwareFile failed: err=%v body=%s", err, string(applyRes))
	}
	// 6. GetApplyFiles
	if af, err := c.GetApplyFiles(rCtx(), "2", "APP-001"); err != nil || !strings.Contains(string(af), `"a.bin"`) {
		t.Fatalf("GetApplyFiles failed: err=%v body=%s", err, string(af))
	}
	// 7. GetApplyList
	if al, err := c.GetApplyList(rCtx(), "1"); err != nil || !strings.Contains(string(al), `"APP-001"`) {
		t.Fatalf("GetApplyList failed: err=%v body=%s", err, string(al))
	}
	// 8. GetDocumentTypes
	if dt, err := c.GetDocumentTypes(rCtx(), SoftwareDocTypeReq{ProductName: "CE16800", VersionName: "V200R023"}); err != nil || !strings.Contains(string(dt), `"HDX"`) {
		t.Fatalf("GetDocumentTypes failed: err=%v body=%s", err, string(dt))
	}
	// 9. Suggest (+ validation)
	if sg, err := c.Suggest(rCtx(), "1", "Cloud", 15); err != nil || !strings.Contains(string(sg), `"CloudEngine"`) {
		t.Fatalf("Suggest failed: err=%v body=%s", err, string(sg))
	}
	if _, err := c.Suggest(rCtx(), "3", "Cloud", 10); err == nil {
		t.Fatal("expected Suggest to reject invalid domain=3")
	}
	if _, err := c.Suggest(rCtx(), "2", "   ", 10); err == nil {
		t.Fatal("expected Suggest to reject empty keyword")
	}
	// 10. GetDocDetails
	if dd, err := c.GetDocDetails(rCtx(), map[string]interface{}{"ids": []string{"DOC1"}}); err != nil || !strings.Contains(string(dd), `"DOC1"`) {
		t.Fatalf("GetDocDetails failed: err=%v body=%s", err, string(dd))
	}
	// 11. GetVersionProperties (auto-injects lang=zh)
	if vp, err := c.GetVersionProperties(rCtx(), url.Values{"versionId": {"V1"}}); err != nil || !strings.Contains(string(vp), `"2030-01-01"`) {
		t.Fatalf("GetVersionProperties failed: err=%v body=%s", err, string(vp))
	}
	// 12. GetSoftVersions (non-mTLS + ServiceResponse.data unwrapping + code=-1 error)
	sv, err := c.GetSoftVersions(rCtx(), map[string]string{"product": "CE16800"})
	if err != nil || !strings.Contains(string(sv), `"V200R023C00"`) || strings.Contains(string(sv), `"data"`) {
		t.Fatalf("GetSoftVersions unexpected: err=%v body=%s", err, string(sv))
	}
	softVerFail = true
	if _, err := c.GetSoftVersions(rCtx(), map[string]string{"product": "CE16800"}); err == nil || !strings.Contains(err.Error(), "version query error") {
		t.Fatalf("expected ServiceResponse code=-1 error, got %v", err)
	}
}

func TestClientEnvelopeBusinessError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":"houp-500","message":"backend overloaded","result":null}`))
	}))
	defer srv.Close()

	c := NewClient(nil, nil)
	c.SetBaseURLs(srv.URL, srv.URL)
	_, err := c.Suggest(rCtx(), "2", "Cloud", 10)
	if err == nil || !strings.Contains(err.Error(), "houp-500") || !strings.Contains(err.Error(), "backend overloaded") {
		t.Fatalf("expected business error from HOUP envelope, got %v", err)
	}
}
