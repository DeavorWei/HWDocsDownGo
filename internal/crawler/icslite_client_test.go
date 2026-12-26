package crawler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"hwdocsdown/internal/store"
)

func TestSuggestProdNames(t *testing.T) {
	all := []string{"CloudEngine 5800", "CloudEngine 6800", "NetEngine 8000", "USG6000E"}
	res := SuggestProdNames("cloudengine 68", all, 5)
	if len(res) == 0 || res[0] != "CloudEngine 6800" {
		t.Fatalf("expected CloudEngine 6800 first, got %v", res)
	}
	res2 := SuggestProdNames("neteng", all, 5)
	if len(res2) != 1 || res2[0] != "NetEngine 8000" {
		t.Fatalf("expected NetEngine 8000, got %v", res2)
	}

	// 同起始位置保持原始输入顺序（对齐 OnlineQueryUtils.java）
	tied := SuggestProdNames("AB", []string{"ZAB", "AAB"}, 5)
	if len(tied) != 2 || tied[0] != "ZAB" || tied[1] != "AAB" {
		t.Fatalf("expected stable input order [ZAB AAB] on tied startIdx, got %v", tied)
	}
}

type stubAuthProvider struct {
	uuid   string
	cookie string
}

func (s stubAuthProvider) GetSSOUUID() string   { return s.uuid }
func (s stubAuthProvider) GetSSOCookie() string { return s.cookie }

func TestICSLiteClientEndpointsAndContracts(t *testing.T) {
	var offlineReqCount atomic.Int32
	var offlineBatchSizes []int
	var gotProdVer string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 对齐 IcsLiteWebInterceptor：/icsliteweb/* 不应携带 Cookie 或 Chrome sec-ch-ua
		if r.Header.Get("Cookie") != "" {
			t.Errorf("path %s should not send Cookie header, got %q", r.URL.Path, r.Header.Get("Cookie"))
		}
		if r.Header.Get("sec-ch-ua") != "" {
			t.Errorf("path %s should not send sec-ch-ua header, got %q", r.URL.Path, r.Header.Get("sec-ch-ua"))
		}
		if !strings.Contains(r.Header.Get("User-Agent"), "ICS Lite /") {
			t.Errorf("path %s expected ICSLite UA, got %q", r.URL.Path, r.Header.Get("User-Agent"))
		}

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/icsliteweb/api/clientdocinfo/getprodnames":
			// 公开产品名接口不在 IcsLiteWebInterceptor 白名单，不应发 ssouuid
			if r.Header.Get("ssouuid") != "" {
				t.Errorf("getprodnames should not send ssouuid, got %q", r.Header.Get("ssouuid"))
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": []string{"CloudEngine 6800", "NetEngine 8000"},
			})
		case "/icsliteweb/api/clientdocinfo/getprodvers":
			if r.Header.Get("ssouuid") != "test-uuid-123" {
				t.Errorf("getprodvers expected ssouuid header, got %q", r.Header.Get("ssouuid"))
			}
			pn := strings.TrimSpace(r.URL.Query().Get("prodname"))
			pv := strings.TrimSpace(r.URL.Query().Get("prodver"))
			if pn == "" || pv == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":10001,"msg":"BINDING_ERROR"}`))
				return
			}
			gotProdVer = pv
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": []string{"V300R024C00", "V300R025C00"},
			})
		case "/icsliteweb/api/clientdocinfo/getdocinfos":
			if r.Header.Get("ssouuid") != "test-uuid-123" {
				t.Errorf("getdocinfos expected ssouuid header, got %q", r.Header.Get("ssouuid"))
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": []map[string]interface{}{
					{
						"productName":     "CloudEngine 6800",
						"productVersion":  "V300R025C00",
						"libId":           "LIB001",
						"libName":         "CE6800 Docs",
						"libVersion":      "01",
						"lang":            "zh",
						"packageSize":     "1024",
						"docDownloadUrl":  "https://download.huawei.com/dl/download.do?nid=EDOC123&partNo=6001&mid=SUPE_DOC",
						"place":           "docs/ce6800.hdx",
						"libPlatFormType": "hdx",
						"issueDate":       "2026-01-01 00:00:00",
					},
				},
			})
		case "/icsliteweb/api/clientdocinfo/getofficedocinfos":
			if r.Method != http.MethodPost {
				t.Errorf("getofficedocinfos expected POST, got %s", r.Method)
			}
			if r.URL.RawQuery != "" {
				t.Errorf("getofficedocinfos must NOT put params in URL query, got %q", r.URL.RawQuery)
			}
			if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
				t.Errorf("getofficedocinfos expected application/json Content-Type, got %q", r.Header.Get("Content-Type"))
			}
			if r.Header.Get("ssouuid") != "test-uuid-123" {
				t.Errorf("getofficedocinfos expected ssouuid header, got %q", r.Header.Get("ssouuid"))
			}
			var bodyMap map[string]string
			if err := json.NewDecoder(r.Body).Decode(&bodyMap); err != nil {
				t.Errorf("decode office JSON body failed: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if bodyMap["pageIndex"] != "0" {
				t.Errorf("expected 0-based pageIndex \"0\", got %q", bodyMap["pageIndex"])
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": map[string]interface{}{
					"total": 1,
					"docList": []map[string]interface{}{
						{"docName": "CE6800 Datasheet", "nid": "EDOC999", "fileType": "EFT-pdf"},
					},
					"typeList": []map[string]interface{}{
						{"typeId": "FT-pdf", "zhName": "PDF", "count": 1},
						{"typeId": "FT-unknown", "zhName": "Other", "count": 1},
					},
				},
			})
		case "/icsliteweb/rest/v1/getdocinfosbynids":
			if r.Method != http.MethodPost {
				t.Errorf("getdocinfosbynids expected POST, got %s", r.Method)
			}
			if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
				t.Errorf("getdocinfosbynids expected application/json, got %q", r.Header.Get("Content-Type"))
			}
			var nids []string
			if err := json.NewDecoder(r.Body).Decode(&nids); err != nil || len(nids) != 1 || nids[0] != "EDOC1" {
				t.Errorf("unexpected nids body: %v err=%v", nids, err)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": []map[string]interface{}{
					{
						"nid":         "EDOC1",
						"mid":         "SUPE_DOC",
						"name":        "CE6800 特性描述",
						"lang":        "zh",
						"status":      "PUBLISHED",
						"publishTime": "2026-02-01 00:00:00",
					},
				},
			})
		case "/icsliteweb/rest/v1/docofflineinfos":
			if r.Method != http.MethodPost {
				t.Errorf("docofflineinfos expected POST, got %s", r.Method)
			}
			var req []OfflineCheckItem
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode offline req failed: %v", err)
			}
			offlineReqCount.Add(1)
			offlineBatchSizes = append(offlineBatchSizes, len(req))
			var out []OfflineCheckResult
			for _, it := range req {
				out = append(out, OfflineCheckResult{DocID: it.DocID, IsOffline: true})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "data": out})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	hc := NewHttpClient()
	hc.SetAuthProvider(stubAuthProvider{uuid: "test-uuid-123", cookie: "hwssotinter3=abc"})
	client := NewICSLiteClient(hc, nil)
	client.SetBaseURL(ts.URL)

	ctx := context.Background()
	names, err := client.FetchProdNames(ctx)
	if err != nil || len(names) != 2 {
		t.Fatalf("FetchProdNames failed: %v %v", names, err)
	}
	vers, err := client.FetchProdVersions(ctx, "CloudEngine 6800", "")
	if err != nil || len(vers) != 2 || gotProdVer != "all" {
		t.Fatalf("FetchProdVersions failed: vers=%v gotProdVer=%q err=%v", vers, gotProdVer, err)
	}
	docs, err := client.FetchDocInfos(ctx, "CloudEngine 6800", "V300R025C00", "zh", "supporte")
	if err != nil || len(docs) != 1 || docs[0].Place != "/docs/ce6800.hdx" {
		t.Fatalf("FetchDocInfos failed: %+v %v", docs, err)
	}

	// support 域：剥离 EFT- 前缀并映射 FT-pdf -> pdf，未知类型 -> ""
	officeSupport, err := client.FetchOfficeDocs(ctx, OfficeQueryReq{DocName: "CE6800", DomainType: "support", PageIndex: 0})
	if err != nil || officeSupport.Total != 1 || len(officeSupport.Rows) != 1 {
		t.Fatalf("FetchOfficeDocs(support) failed: %+v %v", officeSupport, err)
	}
	if officeSupport.Rows[0].FileType != "pdf" {
		t.Fatalf("expected support fileType stripped to pdf, got %q", officeSupport.Rows[0].FileType)
	}
	if len(officeSupport.TypeList) != 2 || officeSupport.TypeList[0].TypeID != "pdf" || officeSupport.TypeList[1].TypeID != "" {
		t.Fatalf("unexpected support typeList mapping: %+v", officeSupport.TypeList)
	}

	// supporte 域：清空 fileType 且 typeList 为空
	officeSupportE, err := client.FetchOfficeDocs(ctx, OfficeQueryReq{DocName: "CE6800", DomainType: "supporte", PageIndex: 0})
	if err != nil || len(officeSupportE.Rows) != 1 || officeSupportE.Rows[0].FileType != "" || len(officeSupportE.TypeList) != 0 {
		t.Fatalf("expected supporte blank fileType and empty typeList, got %+v err=%v", officeSupportE, err)
	}

	// FetchDocInfosByNIDs 解析 DocNodeDto
	nodes, err := client.FetchDocInfosByNIDs(ctx, []string{"EDOC1"})
	if err != nil || len(nodes) != 1 || nodes[0].NID != "EDOC1" || nodes[0].Mid != "SUPE_DOC" || nodes[0].Status != "PUBLISHED" {
		t.Fatalf("FetchDocInfosByNIDs failed: %+v err=%v", nodes, err)
	}

	// 12 条必须分为 2 批（10 + 2）
	var items []OfflineCheckItem
	for i := 0; i < 12; i++ {
		items = append(items, OfflineCheckItem{DocID: "DOC", ResType: "hdx", Lang: "zh"})
	}
	offRes, err := client.CheckDocsOffline(ctx, items)
	if err != nil || len(offRes) != 12 {
		t.Fatalf("CheckDocsOffline expected 12 results, got %d err=%v", len(offRes), err)
	}
	if offlineReqCount.Load() != 2 || len(offlineBatchSizes) != 2 || offlineBatchSizes[0] != 10 || offlineBatchSizes[1] != 2 {
		t.Fatalf("expected 2 batches [10, 2], got count=%d sizes=%v", offlineReqCount.Load(), offlineBatchSizes)
	}
}

func TestICSLiteClientEnvelopeErrorHandling(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":-1,"msg":"UPSTREAM_DENIED","data":null}`))
	}))
	defer ts.Close()

	client := NewICSLiteClient(NewHttpClient(), nil)
	client.SetBaseURL(ts.URL)
	ctx := context.Background()

	if _, err := client.FetchProdNames(ctx); err == nil || !strings.Contains(err.Error(), "UPSTREAM_DENIED") {
		t.Fatalf("expected FetchProdNames error on code=-1, got %v", err)
	}
	if _, err := client.FetchDocInfos(ctx, "CE6800", "", "zh", "all"); err == nil {
		t.Fatalf("expected FetchDocInfos error on code=-1")
	}
	if _, err := client.FetchOfficeDocs(ctx, OfficeQueryReq{DocName: "CE6800"}); err == nil {
		t.Fatalf("expected FetchOfficeDocs error on code=-1")
	}
	if _, err := client.FetchDocInfosByNIDs(ctx, []string{"EDOC1"}); err == nil {
		t.Fatalf("expected FetchDocInfosByNIDs error on code=-1")
	}
	if _, err := client.CheckDocsOffline(ctx, []OfflineCheckItem{{DocID: "EDOC1", ResType: "hdx", Lang: "zh"}}); err == nil {
		t.Fatalf("expected CheckDocsOffline error on code=-1")
	}
}

func TestResolveICSLiteCandidates(t *testing.T) {
	all := []string{
		"CloudEngine 12800",
		"CloudEngine 16800",
		"CloudEngine 5800",
		"CloudEngine 6800",
		"CloudEngine 7800",
		"CloudEngine 8800",
		"CloudEngine 9800",
		"S7700&S7900&S9700",
		"CloudCampus Solution",
		"S9300",
	}

	cases := []struct {
		in   string
		want string
	}{
		{"S9300", "S9300"},
		{"CloudEngine 12800&16800", "CloudEngine 12800"},
		{"CloudEngine 58&68&78&88&98", "CloudEngine 5800"},
		{"S7900", "S7700&S7900&S9700"},
		{"CloudCampus", "CloudCampus Solution"},
	}
	for _, tc := range cases {
		got := ResolveICSLiteCandidates(tc.in, all)
		found := false
		for _, c := range got {
			if c == tc.want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("ResolveICSLiteCandidates(%q) = %v, expected to include %q", tc.in, got, tc.want)
		}
	}
}

func TestFetchDocInfosNumericPackageSizeAndProductSave(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "ics.db"))
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	repo := store.NewRepository(db)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/icsliteweb/api/clientdocinfo/getprodnames":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": []string{"CloudEngine 12800", "CloudEngine 16800"},
			})
		case "/icsliteweb/api/clientdocinfo/getdocinfos":
			if r.URL.Query().Get("prodname") == "CloudEngine 12800" {
				inner := `[{"productName":"CloudEngine 12800, 12800E","productVersion":"V200R019C10","libId":"31180BRW","libName":"CE12800 产品文档","libPlatFormType":"hdx","libType":"0","libVersion":"13","lang":"zh","packageSize":234967737,"issueDate":"2023-07-28 00:00:00","docDownloadUrl":"https://download.huawei.com/edownload/e/download.do?actionFlag=download&partNo=6001&mid=SUPE_DOC&nid=EDOC1100136527","place":"/CE12800.hdx","networkInfoList":[]}]`
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "msg": "SUCCESS", "data": inner})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "msg": "SUCCESS", "data": "[]"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client := NewICSLiteClient(NewHttpClient(), repo)
	client.SetBaseURL(ts.URL)

	prod := store.Product{ID: "P12800", ProductLineID: "L_SW", Name: "CloudEngine 12800&16800"}
	docs, matched, err := client.FetchDocInfosForProduct(context.Background(), prod, "交换机", "企业网络")
	if err != nil {
		t.Fatalf("FetchDocInfosForProduct failed: %v", err)
	}
	if len(docs) != 1 || len(matched) != 1 || matched[0] != "CloudEngine 12800" {
		t.Fatalf("unexpected docs/matched: len=%d matched=%v", len(docs), matched)
	}
	if docs[0].FileSizeBytes != 234967737 || docs[0].ProductID != "P12800" || docs[0].ProductLineName != "交换机" || docs[0].CategoryName != "企业网络" || docs[0].VersionID != "P12800_V200R019C10" {
		t.Fatalf("unexpected mapped document: %+v", docs[0])
	}
	_, vers, err := repo.GetSubModelsAndVersions("P12800")
	if err != nil || len(vers) != 1 || vers[0].Name != "V200R019C10" {
		t.Fatalf("expected version row persisted, got %+v err=%v", vers, err)
	}
}
