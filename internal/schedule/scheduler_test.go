package schedule

import (
	"context"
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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/houp"
	"hwdocsdown/internal/store"
)

func newScheduleTestRepo(t *testing.T) (*store.Repository, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.InitDB(filepath.Join(dir, "sched.db"))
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

func TestRunOfflineCheckSendsRealNIDNotSyntheticLibID(t *testing.T) {
	repo, dir := newScheduleTestRepo(t)
	_ = repo.SyncLocalLibraries([]store.LocalLibrary{
		{
			ID:         "LIB_ABCDEF1234567890",
			FilePath:   filepath.Join(dir, "a.hdx"),
			FileName:   "a.hdx",
			Format:     "HDX",
			LibID:      "REAL_LIB_A",
			LibVersion: "02",
			IssueDate:  "2026-01-01",
			Lang:       "zh",
			MatchedNID: "EDOC1100999888",
		},
		{
			ID:         "LIB_0000111122223333",
			FilePath:   filepath.Join(dir, "b.hwics"),
			FileName:   "b.hwics",
			Format:     "HWICS",
			LibID:      "REAL_LIB_B",
			ProjectID:  "ICS_PROJ_B",
			LibVersion: "01",
			IssueDate:  "2026-01-02",
			Lang:       "en",
			MatchedNID: "", // 无 MatchedNID 时 HWICS 退回 ProjectID，且不传 LibVer
		},
	})

	var gotItems []crawler.OfflineCheckItem
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var items []crawler.OfflineCheckItem
		if err := json.NewDecoder(r.Body).Decode(&items); err != nil {
			t.Errorf("decode offline check body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotItems = items
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": 0,
			"data": []map[string]interface{}{
				{"docId": "EDOC1100999888", "isOffline": true},
				{"docId": "ICS_PROJ_B", "isOffline": false},
			},
		})
	}))
	defer srv.Close()

	ics := crawler.NewICSLiteClient(crawler.NewHttpClient(), repo)
	ics.SetBaseURL(srv.URL)
	s := NewScheduler(repo, ics, nil, filepath.Join(dir, "backups"))

	msg, err := s.TriggerJob(context.Background(), "offline_check")
	if err != nil {
		t.Fatalf("offline_check failed: %v", err)
	}
	if !strings.Contains(msg, "1 项已下线") {
		t.Fatalf("unexpected offline_check msg: %q", msg)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotItems) != 2 {
		t.Fatalf("expected 2 items sent, got %d", len(gotItems))
	}
	for _, it := range gotItems {
		if strings.HasPrefix(it.DocID, "LIB_") {
			t.Fatalf("RunOfflineCheck must NEVER send synthetic LIB_<hash> as docId, got %q", it.DocID)
		}
		if it.ResType == "ics" && (it.LibID != "ICS_PROJ_B" || it.LibVer != "") {
			t.Fatalf("HWICS offline check must send ProjectID as libId and omit libVer, got %+v", it)
		}
	}

	libA, _ := repo.GetLocalLibraryByID("LIB_ABCDEF1234567890")
	if libA == nil || !libA.IsOffline {
		t.Fatalf("expected libA marked offline, got %+v", libA)
	}
	libB, _ := repo.GetLocalLibraryByID("LIB_0000111122223333")
	if libB == nil || libB.IsOffline {
		t.Fatalf("expected libB not offline, got %+v", libB)
	}
}

func TestRunUpgradeCheckLangAllMaxCandidateAndHWICS(t *testing.T) {
	repo, dir := newScheduleTestRepo(t)
	_ = repo.SyncLocalLibraries([]store.LocalLibrary{
		{
			ID:               "LIB_HDX1",
			FilePath:         filepath.Join(dir, "ce.hdx"),
			FileName:         "ce.hdx",
			Format:           "HDX",
			ProductName:      "CE16800",
			ProductVersion:   "V300R024C00",
			LibID:            "AZP1",
			LibName:          "CE16800 Docs",
			LibVersion:       "01",
			Lang:             "zh",
			AutoUpdateFromMe: "C",
			AutoUpdateToMe:   "C",
		},
		{
			ID:             "LIB_HWICS_DISABLED",
			FilePath:       filepath.Join(dir, "ics.hwics"),
			FileName:       "ics.hwics",
			Format:         "HWICS",
			ProductName:    "CE16800",
			ProductVersion: "24.0.0",
			LibID:          "ICS9",
			LibName:        "CE16800 ICS",
			LibVersion:     "01",
			Lang:           "zh",
			UpgradeType:    "0", // 禁止升级
		},
	})

	var seenLangs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenLangs = append(seenLangs, r.URL.Query().Get("lang"))
		// 故意把低版本 02 排在高版本 05 之前，验证选择最大版本而非首次命中即 break
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": 0,
			"data": []map[string]interface{}{
				{
					"libId": "AZP1", "libName": "CE16800 Docs", "productName": "CE16800",
					"productVersion": "V300R024C00", "libVersion": "02", "lang": "zh",
					"autoUpdateFromMe": "C", "autoUpdateToMe": "C",
					"docDownloadUrl": "https://download.huawei.com/dl?partNo=6001&v=02",
				},
				{
					"libId": "AZP1", "libName": "CE16800 Docs", "productName": "CE16800",
					"productVersion": "V300R024C10", "libVersion": "05", "lang": "zh",
					"autoUpdateFromMe": "C", "autoUpdateToMe": "C",
					"docDownloadUrl": "https://download.huawei.com/dl?partNo=6001&v=05",
				},
				{
					"libId": "ICS9", "libName": "CE16800 ICS", "productName": "CE16800",
					"productVersion": "24.1.0", "libVersion": "02", "lang": "zh",
					"docDownloadUrl": "https://download.huawei.com/dl?partNo=4001&v=ics",
				},
			},
		})
	}))
	defer srv.Close()

	ics := crawler.NewICSLiteClient(crawler.NewHttpClient(), repo)
	ics.SetBaseURL(srv.URL)
	s := NewScheduler(repo, ics, nil, filepath.Join(dir, "backups"))

	msg, err := s.TriggerJob(context.Background(), "upgrade_check")
	if err != nil {
		t.Fatalf("upgrade_check failed: %v", err)
	}
	if !strings.Contains(msg, "发现 1 项可升级") {
		t.Fatalf("expected 1 upgradable (HDX only, HWICS upgradeType=0 skipped), got %q", msg)
	}
	for _, lang := range seenLangs {
		if lang != "all" {
			t.Errorf("expected upgrade_check to query lang=all, got %q", lang)
		}
	}
	libHDX, _ := repo.GetLocalLibraryByID("LIB_HDX1")
	if libHDX == nil || !libHDX.HasUpgrade || libHDX.LatestOnlineVersion != "V300R024C10 05" {
		t.Fatalf("expected highest HDX upgrade V300R024C10 05 selected, got %+v", libHDX)
	}
	libICS, _ := repo.GetLocalLibraryByID("LIB_HWICS_DISABLED")
	if libICS == nil || libICS.HasUpgrade {
		t.Fatalf("expected HWICS upgradeType=0 NOT upgraded, got %+v", libICS)
	}

	// 验证隔离列更新 + 拉取成功但无新版本时清除过期 HasUpgrade，同时绝不覆盖 IsOffline
	_ = repo.UpdateLocalLibraryOfflineOnly("LIB_HDX1", true)
	srvEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "data": []interface{}{}})
	}))
	defer srvEmpty.Close()
	ics.SetBaseURL(srvEmpty.URL)
	if _, err := s.TriggerJob(context.Background(), "upgrade_check"); err != nil {
		t.Fatalf("second upgrade_check failed: %v", err)
	}
	libHDXCleared, _ := repo.GetLocalLibraryByID("LIB_HDX1")
	if libHDXCleared == nil || libHDXCleared.HasUpgrade || libHDXCleared.LatestOnlineVersion != "" || !libHDXCleared.IsOffline {
		t.Fatalf("expected stale HasUpgrade cleared while IsOffline preserved, got %+v", libHDXCleared)
	}
}

func TestRunFavoriteCheckLangAllAndMaxCandidate(t *testing.T) {
	repo, dir := newScheduleTestRepo(t)
	_ = repo.AddFavorite(&store.FavoriteDoc{
		NID:            "FAV1",
		DocName:        "CE Docs",
		ProductName:    "CE16800",
		ProductVersion: "V300R024C00",
		LibID:          "AZP1",
		LibVersion:     "01",
		LibType:        "HDX",
		Lang:           "zh",
		AutoUpdate:     true,
	})

	var gotLang string
	returnEmpty := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLang = r.URL.Query().Get("lang")
		if returnEmpty {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "data": []interface{}{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": 0,
			"data": []map[string]interface{}{
				{"libId": "AZP1", "libName": "CE Docs", "productVersion": "V300R024C00", "libVersion": "02", "lang": "zh", "autoUpdateToMe": "C", "libPlatFormType": "HDX", "docDownloadUrl": "https://download.huawei.com/dl?partNo=6001&v=02", "onlineUrl": "https://support.huawei.com/doc/02"},
				{"libId": "AZP1", "libName": "CE Docs", "productVersion": "V300R024C00", "libVersion": "09", "lang": "zh", "autoUpdateToMe": "C", "libPlatFormType": "HDX", "docDownloadUrl": "https://download.huawei.com/dl?partNo=6001&v=09", "onlineUrl": "https://support.huawei.com/doc/09"},
				{"libId": "AZP1", "libName": "CE Docs", "productVersion": "V300R025C00", "libVersion": "10", "lang": "zh", "autoUpdateToMe": "0", "libPlatFormType": "HDX", "docDownloadUrl": "https://download.huawei.com/dl?partNo=6001&v=10"},
			},
		})
	}))
	defer srv.Close()

	ics := crawler.NewICSLiteClient(crawler.NewHttpClient(), repo)
	ics.SetBaseURL(srv.URL)
	s := NewScheduler(repo, ics, nil, filepath.Join(dir, "backups"))
	if _, err := s.TriggerJob(context.Background(), "favorite_check"); err != nil {
		t.Fatalf("favorite_check failed: %v", err)
	}
	if gotLang != "all" {
		t.Fatalf("expected favorite_check to query lang=all, got %q", gotLang)
	}
	favs, _ := repo.GetAllFavorites()
	if len(favs) != 1 || !favs[0].HasNewVersion || favs[0].LatestVersion != "V300R024C00 09" || favs[0].LatestBrowseURL != "https://support.huawei.com/doc/09" {
		t.Fatalf("expected highest eligible favorite version 09 (filtering autoUpdateToMe=0) + LatestBrowseURL, got %+v", favs)
	}

	// 无更新候选时自动重置 HasNewVersion/LatestVersion/LatestBrowseURL
	returnEmpty = true
	if _, err := s.TriggerJob(context.Background(), "favorite_check"); err != nil {
		t.Fatalf("second favorite_check failed: %v", err)
	}
	favsAfter, _ := repo.GetAllFavorites()
	if len(favsAfter) != 1 || favsAfter[0].HasNewVersion || favsAfter[0].LatestVersion != "" || favsAfter[0].LatestBrowseURL != "" {
		t.Fatalf("expected stale favorite flags cleared when no newer candidate, got %+v", favsAfter)
	}
}

func TestCertRenewAndBackupJob(t *testing.T) {
	repo, dir := newScheduleTestRepo(t)

	// 构建真实 TLS 测试 CA 验证 cert_renew 自动续期
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Sched CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(365 * 24 * time.Hour),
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
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, _ := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	srvKeyDER, _ := x509.MarshalECPrivateKey(srvKey)
	tlsCert, _ := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER}),
	)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CertReqFile string `json:"certReqFile"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		blk, _ := pem.Decode([]byte(body.CertReqFile))
		csr, _ := x509.ParseCertificateRequest(blk.Bytes)
		validFor := 10 * 24 * time.Hour
		if r.URL.Path == "/renew" {
			validFor = 90 * 24 * time.Hour
		}
		cDER, _ := x509.CreateCertificate(rand.Reader, &x509.Certificate{
			SerialNumber: big.NewInt(10), Subject: csr.Subject,
			NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(validFor),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		}, caCert, csr.PublicKey, caKey)
		cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cDER})
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "result": map[string]string{"certContent": string(cPEM)}})
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCert}, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: caPool}
	srv.StartTLS()
	defer srv.Close()

	cm := houp.NewCertManager(repo, "DEV1")
	cm.SetKeyBits(2048)
	cm.SetRootCAs(caPool)
	cm.SetEndpoints(srv.URL+"/issue", srv.URL+"/renew")
	if _, err := cm.IssueCert(context.Background()); err != nil {
		t.Fatalf("IssueCert failed: %v", err)
	}

	backupDir := filepath.Join(dir, "backups")
	s := NewScheduler(repo, nil, nil, backupDir)
	s.SetHOUPCertManager(cm)

	msg, err := s.TriggerJob(context.Background(), "cert_renew")
	if err != nil || !strings.Contains(msg, "已自动续期") || cm.GetStatus().NeedsRenew {
		t.Fatalf("cert_renew failed: msg=%q err=%v st=%+v", msg, err, cm.GetStatus())
	}

	// 触发 SQLite 热备并验证旧备份清理
	_ = os.MkdirAll(backupDir, 0755)
	for _, oldName := range []string{"hwdocs_20200101_000001.db", "hwdocs_20200101_000002.db", "hwdocs_20200101_000003.db", "hwdocs_20200101_000004.db", "hwdocs_20200101_000005.db"} {
		_ = os.WriteFile(filepath.Join(backupDir, oldName), []byte("old"), 0644)
	}
	if _, err := s.TriggerJob(context.Background(), "backup_and_crl"); err != nil {
		t.Fatalf("backup_and_crl failed: %v", err)
	}
	entries, _ := os.ReadDir(backupDir)
	if len(entries) != MaxKeepBackups {
		t.Fatalf("expected %d kept backups after pruning, got %d", MaxKeepBackups, len(entries))
	}

	statuses := s.GetStatuses()
	if len(statuses) != 5 {
		t.Fatalf("expected 5 registered jobs, got %d", len(statuses))
	}
	if _, err := s.TriggerJob(context.Background(), "unknown_job"); err == nil {
		t.Fatal("expected error for unknown job")
	}
}
