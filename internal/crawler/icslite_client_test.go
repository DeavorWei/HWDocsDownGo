package crawler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
}

type stubAuthProvider struct {
	uuid   string
	cookie string
}

func (s stubAuthProvider) GetSSOUUID() string   { return s.uuid }
func (s stubAuthProvider) GetSSOCookie() string { return s.cookie }

func TestICSLiteClientEndpoints(t *testing.T) {
	var gotUA, gotSSOUUID, gotCookie, gotProdVer string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotSSOUUID = r.Header.Get("ssouuid")
		gotCookie = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/icsliteweb/api/clientdocinfo/getprodnames":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": []string{"CloudEngine 6800", "NetEngine 8000"},
			})
		case "/icsliteweb/api/clientdocinfo/getprodvers":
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
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": map[string]interface{}{
					"total": 1,
					"docList": []map[string]interface{}{
						{"docName": "CE6800 Datasheet", "nid": "EDOC999", "fileType": "EFT-pdf"},
					},
				},
			})
		case "/icsliteweb/rest/v1/docofflineinfos":
			var req []OfflineCheckItem
			_ = json.NewDecoder(r.Body).Decode(&req)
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
	if gotUA == "" || gotSSOUUID != "test-uuid-123" {
		t.Fatalf("expected ICSLite UA and ssouuid header, got UA=%q ssouuid=%q cookie=%q", gotUA, gotSSOUUID, gotCookie)
	}
	vers, err := client.FetchProdVersions(ctx, "CloudEngine 6800", "")
	if err != nil || len(vers) != 2 {
		t.Fatalf("FetchProdVersions failed: %v %v", vers, err)
	}
	if gotProdVer != "all" {
		t.Fatalf("expected empty prodVer to default to \"all\", got %q", gotProdVer)
	}
	vers2, err := client.FetchProdVersions(ctx, "CloudEngine 6800", "V300")
	if err != nil || len(vers2) != 2 || gotProdVer != "V300" {
		t.Fatalf("FetchProdVersions with prefix failed: vers=%v gotProdVer=%q err=%v", vers2, gotProdVer, err)
	}
	if _, err := client.FetchProdVersions(ctx, "   ", ""); err == nil {
		t.Fatalf("expected error for blank prodName")
	}
	docs, err := client.FetchDocInfos(ctx, "CloudEngine 6800", "V300R025C00", "zh", "supporte")
	if err != nil || len(docs) != 1 || docs[0].Place != "/docs/ce6800.hdx" {
		t.Fatalf("FetchDocInfos failed: %+v %v", docs, err)
	}
	office, err := client.FetchOfficeDocs(ctx, OfficeQueryReq{DocName: "CE6800"})
	if err != nil || office.Total != 1 || len(office.Rows) != 1 {
		t.Fatalf("FetchOfficeDocs failed: %+v %v", office, err)
	}

	// 超过 10 条测试分批调用
	var items []OfflineCheckItem
	for i := 0; i < 12; i++ {
		items = append(items, OfflineCheckItem{DocID: "DOC", ResType: "hdx", Lang: "zh"})
	}
	offRes, err := client.CheckDocsOffline(ctx, items)
	if err != nil || len(offRes) != 12 {
		t.Fatalf("CheckDocsOffline expected 12 results, got %d err=%v", len(offRes), err)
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
