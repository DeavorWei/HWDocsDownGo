package crawler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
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
	var gotUA, gotSSOUUID, gotCookie string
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
