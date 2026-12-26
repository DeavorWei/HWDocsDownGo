package api

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"

	"hwdocsdown/internal/auth"
	"hwdocsdown/internal/browserdl"
	"hwdocsdown/internal/config"
	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/downloader"
	"hwdocsdown/internal/houp"
	"hwdocsdown/internal/proxy"
	"hwdocsdown/internal/reader"
	"hwdocsdown/internal/scanner"
	"hwdocsdown/internal/schedule"
	"hwdocsdown/internal/store"
	"hwdocsdown/internal/verify"
)

type apiEnvelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type apiTestHarness struct {
	router      *gin.Engine
	handler     *ServerHandler
	repo        *store.Repository
	downManager *downloader.DownloadManager
	uniAuth     *auth.UniportalAuth
	offlineQ    *browserdl.OfflineQueueClient
	houpClient  *houp.Client
	icsClient   *crawler.ICSLiteClient
	proxyMgr    *proxy.Manager
	downloadDir string
}

func newAPITestHarness(t *testing.T) *apiTestHarness {
	t.Helper()

	origDB := store.DB
	origCfg := config.GlobalConfig
	t.Cleanup(func() {
		store.DB = origDB
		config.GlobalConfig = origCfg
	})

	tmpWD := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpWD); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	dbPath := filepath.Join(tmpWD, "HWDDGoData", "test.db")
	db, err := store.InitDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	repo := store.NewRepository(db)
	cfg := config.InitConfig(repo)

	httpClient := crawler.NewHttpClient()
	catCrawler := crawler.NewCategoryCrawler(httpClient, repo)
	docCrawler := crawler.NewDocCrawler(httpClient, repo)
	icsClient := crawler.NewICSLiteClient(httpClient, repo)
	engine := crawler.NewCrawlerEngine(catCrawler, docCrawler, repo)
	dm := downloader.NewDownloadManager(repo, docCrawler)
	t.Cleanup(func() { dm.StopAll() })
	sc := scanner.NewLocalScanner(repo)

	h := NewServerHandler(repo, catCrawler, docCrawler, engine, dm, sc, make(chan os.Signal, 1))
	h.SetICSLiteClient(icsClient)

	uniAuth := auth.NewUniportalAuth(repo)
	oq := browserdl.NewOfflineQueueClient(httpClient)
	h.SetPhase2Components(uniAuth, nil, nil, oq)

	pm := proxy.NewManager(repo)
	_ = pm.Update(proxy.ModeNone, "", "", "", false)
	hcm := houp.NewCertManager(repo, "TEST-DEV")
	hc := houp.NewClient(hcm, uniAuth)
	v := verify.NewVerifier(filepath.Join(tmpWD, "HWDDGoData", "verify"))
	sch := schedule.NewScheduler(repo, icsClient, v.CRL, filepath.Join(tmpWD, "HWDDGoData", "backups"))
	sch.SetHOUPCertManager(hcm)
	rm := reader.NewReaderManager(repo)
	t.Cleanup(func() { rm.CloseAll() })
	h.SetPhase3Components(pm, hcm, hc, v, sch, rm)

	staticFS := fstest.MapFS{
		"index.html": {Data: []byte("<html><body>HWDocsDownGo</body></html>")},
	}
	r := SetupRouter(h, staticFS)

	return &apiTestHarness{
		router:      r,
		handler:     h,
		repo:        repo,
		downManager: dm,
		uniAuth:     uniAuth,
		offlineQ:    oq,
		houpClient:  hc,
		icsClient:   icsClient,
		proxyMgr:    pm,
		downloadDir: cfg.DownloadDir,
	}
}

func doJSONReq(t *testing.T, r http.Handler, method, target string, body interface{}, headers map[string]string) (*httptest.ResponseRecorder, apiEnvelope) {
	t.Helper()
	var readerBody io.Reader
	if body != nil {
		switch v := body.(type) {
		case string:
			readerBody = strings.NewReader(v)
		default:
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			readerBody = bytes.NewReader(b)
		}
	}
	req := httptest.NewRequest(method, target, readerBody)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var env apiEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return w, env
}

func TestAPICORSLocalOnlyAndStaticSPA(t *testing.T) {
	h := newAPITestHarness(t)

	// 本地 Origin 放行且 OPTIONS 返回 204
	w, _ := doJSONReq(t, h.router, http.MethodOptions, "/api/settings", nil, map[string]string{"Origin": "http://localhost:8088"})
	if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "http://localhost:8088" {
		t.Fatalf("expected local origin CORS allowed, code=%d hdr=%q", w.Code, w.Header().Get("Access-Control-Allow-Origin"))
	}

	// 外部恶意 Origin、前缀仿冒与 userinfo 绕过必须直接拦截 403 且绝不回显 ACAO
	for _, badOrigin := range []string{
		"https://evil.example.com",
		"http://localhost.evil.com",
		"http://127.0.0.1.evil.com",
		"http://localhost@evil.com",
	} {
		wBad, _ := doJSONReq(t, h.router, http.MethodGet, "/api/settings", nil, map[string]string{"Origin": badOrigin})
		if wBad.Code != http.StatusForbidden || wBad.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("origin %q must be rejected with 403 and no ACAO, got code=%d acao=%q", badOrigin, wBad.Code, wBad.Header().Get("Access-Control-Allow-Origin"))
		}
		wPost, _ := doJSONReq(t, h.router, http.MethodPost, "/api/auth/logout", nil, map[string]string{"Origin": badOrigin})
		if wPost.Code != http.StatusForbidden {
			t.Fatalf("cross-site POST from %q must be blocked with 403, got %d", badOrigin, wPost.Code)
		}
	}

	// SPA 兜底返回 index.html 且禁用缓存
	wSPA := httptest.NewRecorder()
	h.router.ServeHTTP(wSPA, httptest.NewRequest(http.MethodGet, "/", nil))
	if wSPA.Code != http.StatusOK || !strings.Contains(wSPA.Body.String(), "HWDocsDownGo") || !strings.Contains(wSPA.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("unexpected SPA response: code=%d cc=%q", wSPA.Code, wSPA.Header().Get("Cache-Control"))
	}
}

func TestAPISettingsHotReloadAndProxyValidation(t *testing.T) {
	h := newAPITestHarness(t)

	// 1. Settings 获取与 MaxConcurrent 热更新
	_, env := doJSONReq(t, h.router, http.MethodGet, "/api/settings", nil, nil)
	if env.Code != 0 {
		t.Fatalf("GET /api/settings failed: %+v", env)
	}
	_, envUpd := doJSONReq(t, h.router, http.MethodPost, "/api/settings", map[string]interface{}{
		"maxConcurrent":  7,
		"requestDelayMs": 100,
		"fileThreads":    2,
		"crawlerThreads": 6,
		"logLevel":       "warn",
		"rateLimitKbps":  512,
	}, nil)
	if envUpd.Code != 0 || h.downManager.MaxConcurrent() != 7 {
		t.Fatalf("expected MaxConcurrent hot-reloaded to 7, got code=%d max=%d", envUpd.Code, h.downManager.MaxConcurrent())
	}

	// 2. Proxy 配置保存与 /api/system/proxy/test 参数校验（400 vs 502）
	_, envBadJSON := doJSONReq(t, h.router, http.MethodPost, "/api/system/proxy/test", "{bad-json", nil)
	if envBadJSON.Code != 400 {
		t.Fatalf("expected 400 for malformed proxy test JSON, got %+v", envBadJSON)
	}
	_, envMissingMode := doJSONReq(t, h.router, http.MethodPost, "/api/system/proxy/test", map[string]interface{}{
		"url": "http://10.0.0.2:8080",
	}, nil)
	if envMissingMode.Code != 400 {
		t.Fatalf("expected 400 when draft fields supplied without mode, got %+v", envMissingMode)
	}
	_, envLoopback := doJSONReq(t, h.router, http.MethodPost, "/api/system/proxy/test", map[string]interface{}{
		"mode":    "none",
		"testUrl": "http://169.254.169.254/latest/meta-data/",
	}, nil)
	if envLoopback.Code != 400 {
		t.Fatalf("expected 400 for restricted metadata/loopback testUrl, got %+v", envLoopback)
	}
	// 代理连通性失败（非参数错误）映射为 502：连接本地空闲端口上的无效代理服务
	_, envConnFail := doJSONReq(t, h.router, http.MethodPost, "/api/system/proxy/test", map[string]interface{}{
		"mode":    "manual",
		"url":     "http://127.0.0.1:1",
		"testUrl": "https://support.huawei.com/",
	}, nil)
	if envConnFail.Code != 502 {
		t.Fatalf("expected 502 for unreachable proxy connectivity failure, got %+v", envConnFail)
	}
}

func TestAPIAuthNonceAndLogout(t *testing.T) {
	h := newAPITestHarness(t)

	_, stEnv := doJSONReq(t, h.router, http.MethodGet, "/api/auth/status", nil, nil)
	if stEnv.Code != 0 {
		t.Fatalf("GET /api/auth/status failed: %+v", stEnv)
	}

	_, startEnv := doJSONReq(t, h.router, http.MethodPost, "/api/auth/login/start", map[string]interface{}{
		"lang":       "zh",
		"openWindow": false,
	}, nil)
	if startEnv.Code != 0 {
		t.Fatalf("POST /api/auth/login/start failed: %+v", startEnv)
	}
	var startData struct {
		LoginURL string `json:"loginUrl"`
		Nonce    string `json:"nonce"`
	}
	_ = json.Unmarshal(startEnv.Data, &startData)
	if startData.Nonce == "" || !strings.Contains(startData.LoginURL, "uniportal") {
		t.Fatalf("unexpected login start payload: %+v", startData)
	}

	// 非法 Nonce 必须返回 403
	_, badNonceEnv := doJSONReq(t, h.router, http.MethodPost, "/api/auth/mtoken-callback", map[string]string{
		"mtoken": "abc",
		"nonce":  "forged-nonce",
	}, nil)
	if badNonceEnv.Code != 403 {
		t.Fatalf("expected 403 for invalid nonce, got %+v", badNonceEnv)
	}

	// Base64 intoProgram errorMsg 载荷应被正确解码并返 401
	errPayload := base64.StdEncoding.EncodeToString([]byte(`{"errorMsg":"user cancelled"}`))
	_, errCB := doJSONReq(t, h.router, http.MethodPost, "/api/auth/mtoken-callback", map[string]string{
		"mtoken": errPayload,
		"nonce":  startData.Nonce,
	}, nil)
	if errCB.Code != 401 || !strings.Contains(errCB.Message, "user cancelled") {
		t.Fatalf("expected 401 with decoded errorMsg, got %+v", errCB)
	}

	// 退出登录返回 0
	_, outEnv := doJSONReq(t, h.router, http.MethodPost, "/api/auth/logout", nil, nil)
	if outEnv.Code != 0 {
		t.Fatalf("POST /api/auth/logout failed: %+v", outEnv)
	}
}

func TestAPIOfflineQueueStagingEnqueueAndDeleteFlow(t *testing.T) {
	h := newAPITestHarness(t)
	// 停止后台下载 worker，使测试完全离线自包含（AddDirectURLTask 仍正常落库，绝不发起外网请求）
	h.downManager.StopAll()

	var mu sync.Mutex
	var seenListSize string
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/icsliteweb/api/offlinedownload/list/count":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "data": 2500})
		case "/icsliteweb/api/offlinedownload/list":
			mu.Lock()
			seenListSize = r.URL.Query().Get("size")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": []map[string]interface{}{
					{
						"filename":    "CE6800_Docs.hdx",
						"downloadUrl": "https://cdn-eu.huawei.cn/files/CE6800_Docs.hdx",
						"offeringDir": "Switches/CE6800",
						"taskType":    "doc",
					},
					{
						"filename":    "evil.exe",
						"downloadUrl": "https://evil.example.com/evil.exe",
					},
					{
						"filename":    "   ",
						"downloadUrl": "https://download.huawei.com/files/blank.bin",
					},
					{
						"filename":    "NetEngine.hwics",
						"downloadUrl": "https://download.huawei.ru/files/NetEngine.hwics",
						"offeringDir": "..*/escape",
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockSrv.Close()
	h.offlineQ.SetBaseURL(mockSrv.URL)

	// 1. 拉取暂存：先查 count(2500) -> 限幅 size=1500 -> 允许 .huawei.cn/.huawei.ru，跳过非华为域名与空文件名
	_, pullEnv := doJSONReq(t, h.router, http.MethodPost, "/api/browser-dl/offline-queue/pull", map[string]bool{"autoEnqueue": false}, nil)
	if pullEnv.Code != 0 {
		t.Fatalf("pull offline queue failed: %+v", pullEnv)
	}
	mu.Lock()
	gotSize := seenListSize
	mu.Unlock()
	if gotSize != "1500" {
		t.Fatalf("expected pull size capped at 1500, got %q", gotSize)
	}
	var pullData struct {
		Count   int                      `json:"count"`
		Total   int                      `json:"total"`
		Staged  int                      `json:"staged"`
		Added   int                      `json:"added"`
		Skipped int                      `json:"skipped"`
		Items   []store.OfflineQueueItem `json:"items"`
	}
	_ = json.Unmarshal(pullEnv.Data, &pullData)
	if pullData.Count != 2500 || pullData.Staged != 2 || pullData.Skipped != 2 || pullData.Added != 0 || len(pullData.Items) != 2 {
		t.Fatalf("unexpected staging result: %+v", pullData)
	}
	// 验证 offeringDir 清洗效果（合法保留，..*/escape 清空拒绝穿越）
	for _, it := range pullData.Items {
		if it.FileName == "NetEngine.hwics" && it.OfferingDir != "" {
			t.Fatalf("expected traversal offeringDir cleared, got %q", it.OfferingDir)
		}
		if it.FileName == "CE6800_Docs.hdx" && filepath.ToSlash(it.OfferingDir) != "Switches/CE6800" {
			t.Fatalf("expected Switches/CE6800 offeringDir preserved, got %q", it.OfferingDir)
		}
	}

	// 2. 查询暂存列表
	_, listEnv := doJSONReq(t, h.router, http.MethodGet, "/api/browser-dl/offline-queue/items", nil, nil)
	if listEnv.Code != 0 {
		t.Fatalf("GET offline-queue/items failed: %+v", listEnv)
	}

	// 3. 选 1 项入队并验证从暂存移除 + 再次 autoEnqueue=true 自动清理剩余暂存项
	firstID := pullData.Items[0].ID
	secondID := pullData.Items[1].ID
	_, enqEnv := doJSONReq(t, h.router, http.MethodPost, "/api/browser-dl/offline-queue/enqueue", map[string]interface{}{
		"ids": []string{firstID},
	}, nil)
	if enqEnv.Code != 0 {
		t.Fatalf("enqueue offline queue item failed: %+v", enqEnv)
	}
	var enqData struct {
		Added     int                      `json:"added"`
		Remaining []store.OfflineQueueItem `json:"remaining"`
	}
	_ = json.Unmarshal(enqEnv.Data, &enqData)
	if enqData.Added != 1 || len(enqData.Remaining) != 1 || enqData.Remaining[0].ID != secondID {
		t.Fatalf("unexpected enqueue result: %+v", enqData)
	}

	// autoEnqueue=true 必须清理已被入队的旧暂存项
	_, autoEnv := doJSONReq(t, h.router, http.MethodPost, "/api/browser-dl/offline-queue/pull", map[string]bool{"autoEnqueue": true}, nil)
	if autoEnv.Code != 0 {
		t.Fatalf("autoEnqueue pull failed: %+v", autoEnv)
	}
	remaining, _ := h.repo.ListOfflineQueueItems()
	if len(remaining) != 0 {
		t.Fatalf("expected autoEnqueue to clear matching staged rows, got %d", len(remaining))
	}
}

func TestAPIHOUPAndICSLiteEndpoints(t *testing.T) {
	h := newAPITestHarness(t)

	var mu sync.Mutex
	var seenSuggestDomain, seenSuggestSize string
	var seenFilesMethod string
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "productline"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "result": []map[string]string{{"productLineId": "PL1", "productLineName": "Switch"}}})
		case strings.Contains(r.URL.Path, "product") && !strings.Contains(r.URL.Path, "file"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "result": []map[string]string{{"productId": "P1", "productName": "CE6800"}}})
		case strings.Contains(r.URL.Path, "version"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "result": []map[string]string{{"versionId": "V1", "versionName": "V300R024C00"}}})
		case strings.Contains(r.URL.Path, "softwarelist/document/type"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "result": []string{"HDX", "PDF"}})
		case strings.Contains(r.URL.Path, "suggest"):
			mu.Lock()
			seenSuggestDomain = r.URL.Query().Get("domain")
			seenSuggestSize = r.URL.Query().Get("size")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "result": []string{"CloudEngine"}})
		case strings.Contains(r.URL.Path, "softwarelist"):
			mu.Lock()
			seenFilesMethod = r.Method
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "result": []map[string]string{{"fileName": "ce.bin", "downloadUrl": "https://download.huawei.com/ce.bin"}}})
		case r.URL.Path == "/icsliteweb/api/clientdocinfo/getprodnames":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "data": []string{"CE6800", "NetEngine 8000"}})
		case r.URL.Path == "/icsliteweb/api/clientdocinfo/getprodvers":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "data": []string{"V300R024C00"}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "data": []interface{}{}})
		}
	}))
	defer mockSrv.Close()
	h.houpClient.SetBaseURLs(mockSrv.URL, mockSrv.URL+"/softver")
	h.icsClient.SetBaseURL(mockSrv.URL)

	if _, env := doJSONReq(t, h.router, http.MethodGet, "/api/houp/cert/status", nil, nil); env.Code != 0 {
		t.Fatalf("cert status failed: %+v", env)
	}
	if _, env := doJSONReq(t, h.router, http.MethodGet, "/api/houp/productlines?domain=1", nil, nil); env.Code != 0 {
		t.Fatalf("houp productlines failed: %+v", env)
	}
	_, filesEnv := doJSONReq(t, h.router, http.MethodPost, "/api/houp/files", map[string]string{
		"domain": "2", "productId": "1001", "versionId": "2002",
	}, nil)
	mu.Lock()
	gotMethod := seenFilesMethod
	mu.Unlock()
	if filesEnv.Code != 0 || gotMethod != http.MethodPost {
		t.Fatalf("POST /api/houp/files failed: env=%+v method=%q", filesEnv, gotMethod)
	}
	_, sugEnv := doJSONReq(t, h.router, http.MethodGet, "/api/houp/suggest?domain=1&keyword=CE&size=10", nil, nil)
	mu.Lock()
	gotDom, gotSz := seenSuggestDomain, seenSuggestSize
	mu.Unlock()
	if sugEnv.Code != 0 || gotDom != "1" || gotSz != "10" {
		t.Fatalf("GET /api/houp/suggest failed: env=%+v domain=%q size=%q", sugEnv, gotDom, gotSz)
	}
	if _, env := doJSONReq(t, h.router, http.MethodPost, "/api/houp/doc-types", map[string]string{"domain": "2", "lang": "zh"}, nil); env.Code != 0 {
		t.Fatalf("POST /api/houp/doc-types failed: %+v", env)
	}
	// 非白名单域名必须返回 403
	if _, env := doJSONReq(t, h.router, http.MethodPost, "/api/houp/download", map[string]string{
		"fileName": "bad.bin", "downloadUrl": "https://evil.example.com/bad.bin",
	}, nil); env.Code != 403 {
		t.Fatalf("expected 403 for non-Huawei HOUP download URL, got %+v", env)
	}
	// ICSLite prodnames & prodvers
	if _, env := doJSONReq(t, h.router, http.MethodGet, "/api/icslite/prodnames?q=CE", nil, nil); env.Code != 0 {
		t.Fatalf("GET /api/icslite/prodnames failed: %+v", env)
	}
	if _, env := doJSONReq(t, h.router, http.MethodGet, "/api/icslite/prodvers?productName=CE6800", nil, nil); env.Code != 0 {
		t.Fatalf("GET /api/icslite/prodvers failed: %+v", env)
	}
}

func TestAPIReaderTOCHeaderCSPVerifyFavoritesScheduleAndTasks(t *testing.T) {
	h := newAPITestHarness(t)

	// 1. 构造真实本地 .hdx 文件并入库，验证 Reader TOC (X-Reader-HomePage) + Asset CSP + Diff
	hdxPath := filepath.Join(h.downloadDir, "sample.hdx")
	f, err := os.Create(hdxPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	wNav, _ := zw.Create("resources/navi.xml")
	_, _ = wNav.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><navi><node name="Intro" url="intro.html"/></navi>`))
	wPage, _ := zw.Create("resources/intro.html")
	_, _ = wPage.Write([]byte(`<html><body><h1>Hello Offline</h1></body></html>`))
	_ = zw.Close()
	_ = f.Close()

	_ = h.repo.UpsertLocalLibrary(&store.LocalLibrary{
		ID:       "LIB_READER_1",
		FilePath: hdxPath,
		FileName: "sample.hdx",
		Format:   "HDX",
		HomePage: "resources/intro.html",
	})

	wTOC, envTOC := doJSONReq(t, h.router, http.MethodGet, "/api/reader/toc/LIB_READER_1", nil, nil)
	if envTOC.Code != 0 || wTOC.Header().Get("X-Reader-HomePage") != "resources/intro.html" {
		t.Fatalf("expected X-Reader-HomePage header, env=%+v hdr=%q", envTOC, wTOC.Header().Get("X-Reader-HomePage"))
	}

	wAsset := httptest.NewRecorder()
	h.router.ServeHTTP(wAsset, httptest.NewRequest(http.MethodGet, "/api/reader/asset/LIB_READER_1/resources/intro.html", nil))
	if wAsset.Code != http.StatusOK || !strings.Contains(wAsset.Header().Get("Content-Security-Policy"), "script-src 'none'") || wAsset.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected reader asset response: code=%d csp=%q nosniff=%q", wAsset.Code, wAsset.Header().Get("Content-Security-Policy"), wAsset.Header().Get("X-Content-Type-Options"))
	}

	// 2. VerifyLocalFile 越界路径（含 Windows 尾随空格 ".. " 伪装）拦截 403，目录内缺失签名返回 20004
	for _, badPath := range []string{
		filepath.Join(h.downloadDir, "..", "outside.bin"),
		h.downloadDir + `\sub\.. \.. \outside.bin`,
		h.downloadDir + `\sub\...\outside.bin`,
	} {
		if _, envTrav := doJSONReq(t, h.router, http.MethodPost, "/api/verify/file", map[string]string{
			"filePath": badPath,
			"sigPath":  filepath.Join(h.downloadDir, "a.asc"),
		}, nil); envTrav.Code != 403 {
			t.Fatalf("expected 403 for verify path %q outside DownloadDir, got %+v", badPath, envTrav)
		}
	}
	_, envMiss := doJSONReq(t, h.router, http.MethodPost, "/api/verify/file", map[string]string{
		"filePath": hdxPath,
		"sigPath":  filepath.Join(h.downloadDir, "missing.asc"),
	}, nil)
	if envMiss.Code != 0 || !strings.Contains(string(envMiss.Data), `"20004"`) {
		t.Fatalf("expected verify result errorCode 20004 for missing sig, got %+v data=%s", envMiss, string(envMiss.Data))
	}

	// 3. Favorites CRUD + Schedule Status
	if _, env := doJSONReq(t, h.router, http.MethodPost, "/api/favorites", map[string]interface{}{
		"nid": "FAV_API_1", "docName": "Test Doc", "autoUpdate": true,
	}, nil); env.Code != 0 {
		t.Fatalf("POST /api/favorites failed: %+v", env)
	}
	if _, env := doJSONReq(t, h.router, http.MethodGet, "/api/favorites", nil, nil); env.Code != 0 || !strings.Contains(string(env.Data), "FAV_API_1") {
		t.Fatalf("GET /api/favorites failed: %+v", env)
	}
	if _, env := doJSONReq(t, h.router, http.MethodDelete, "/api/favorites/FAV_API_1", nil, nil); env.Code != 0 {
		t.Fatalf("DELETE /api/favorites failed: %+v", env)
	}

	if _, env := doJSONReq(t, h.router, http.MethodGet, "/api/schedule/status", nil, nil); env.Code != 0 || !strings.Contains(string(env.Data), "cert_renew") {
		t.Fatalf("GET /api/schedule/status failed: %+v", env)
	}
	if _, env := doJSONReq(t, h.router, http.MethodPost, "/api/schedule/run/unknown_job", nil, nil); env.Code != 400 {
		t.Fatalf("expected 400 for unknown schedule job, got %+v", env)
	}
	if _, env := doJSONReq(t, h.router, http.MethodPost, "/api/schedule/run/cert_renew", nil, nil); env.Code != 0 {
		t.Fatalf("POST /api/schedule/run/cert_renew failed: %+v", env)
	}

	// 4. Tasks 列表、软删/回收站/恢复、CSV 导出与清空
	_ = h.repo.CreateDownloadTask(&store.DownloadTask{
		ID: "TASK-CSV1", DocNID: "CSV1", DocName: "=CMD()", FileName: "a.pdf", Status: int(downloader.StatusCompleted),
	})
	wCSV := httptest.NewRecorder()
	h.router.ServeHTTP(wCSV, httptest.NewRequest(http.MethodGet, "/api/tasks/export", nil))
	if wCSV.Code != http.StatusOK || !bytes.HasPrefix(wCSV.Body.Bytes(), []byte{0xEF, 0xBB, 0xBF}) || !strings.Contains(wCSV.Body.String(), "'=CMD()") {
		t.Fatalf("unexpected CSV export response: code=%d body=%q", wCSV.Code, wCSV.Body.String())
	}
	if _, env := doJSONReq(t, h.router, http.MethodDelete, "/api/tasks/TASK-CSV1", nil, nil); env.Code != 0 {
		t.Fatalf("soft delete task failed: %+v", env)
	}
	if _, env := doJSONReq(t, h.router, http.MethodGet, "/api/tasks/trash", nil, nil); env.Code != 0 || !strings.Contains(string(env.Data), "TASK-CSV1") {
		t.Fatalf("GET /api/tasks/trash failed: %+v", env)
	}
	if _, env := doJSONReq(t, h.router, http.MethodPost, "/api/tasks/TASK-CSV1/restore", nil, nil); env.Code != 0 {
		t.Fatalf("restore task failed: %+v", env)
	}
	if _, env := doJSONReq(t, h.router, http.MethodPost, "/api/tasks/clear", map[string]string{"scope": "all"}, nil); env.Code != 0 {
		t.Fatalf("clear tasks failed: %+v", env)
	}
}
