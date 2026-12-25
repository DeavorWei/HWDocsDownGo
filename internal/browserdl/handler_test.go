package browserdl

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"hwdocsdown/internal/crawler"
)

type fakeEnqueuer struct {
	tasks []TaskDTO
}

func (f *fakeEnqueuer) EnqueueBrowserTask(t TaskDTO) (string, error) {
	f.tasks = append(f.tasks, t)
	return "TASK-FAKE-1", nil
}

func (f *fakeEnqueuer) HasDuplicateTask(fileName, downloadURL string) bool {
	for _, t := range f.tasks {
		if t.FileName == fileName && t.DownloadURL == downloadURL {
			return true
		}
	}
	return false
}

func TestOriginAndURLWhitelists(t *testing.T) {
	if !IsAllowedOrigin("https://support.huawei.com", nil) {
		t.Fatal("expected support.huawei.com allowed")
	}
	if IsAllowedOrigin("https://evil.example.com", nil) {
		t.Fatal("expected evil origin rejected")
	}
	if !IsAllowedOrigin("https://custom.corp.local", []string{"custom.corp.local"}) {
		t.Fatal("expected custom origin allowed")
	}
	if !IsAllowedDownloadURL("https://download.huawei.com/dl/download.do?nid=1") {
		t.Fatal("expected download.huawei.com allowed")
	}
	if IsAllowedDownloadURL("https://evil.example.com/payload.exe") {
		t.Fatal("expected non-huawei download URL rejected")
	}
}

func TestSanitizeOfferingDir(t *testing.T) {
	if _, err := SanitizeOfferingDir(`../../Windows/System32`); err == nil {
		t.Fatal("expected traversal blocked")
	}
	if _, err := SanitizeOfferingDir(`C:\Windows`); err == nil {
		t.Fatal("expected abs path blocked")
	}
	got, err := SanitizeOfferingDir(`Switches/CloudEngine 6800`)
	if err != nil || got == "" {
		t.Fatalf("unexpected sanitize result: %q err=%v", got, err)
	}
}

func TestDispatchAllRPCTypes(t *testing.T) {
	tmpDir := t.TempDir()
	enq := &fakeEnqueuer{}
	h := NewHandler(enq, ConfigProvider{
		GetDefaultDir: func() string { return tmpDir },
	})

	for _, vt := range []string{MsgSupportVersion, MsgSupportHOUPVersion, MsgSupportNCEEasyGetVer, MsgICSLiteCommonVersion} {
		raw, _ := json.Marshal(WSMessage{Type: vt})
		resp := h.DispatchMessage(raw)
		if resp.Code != 0 || resp.Data != CompatVersion {
			t.Fatalf("version RPC %s failed: %+v", vt, resp)
		}
	}

	raw, _ := json.Marshal(WSMessage{Type: MsgSupportDefaultDir})
	if r := h.DispatchMessage(raw); r.Code != 0 || r.Data != tmpDir {
		t.Fatalf("default dir failed: %+v", r)
	}

	raw, _ = json.Marshal(WSMessage{
		Type: MsgICSLiteCommonDL,
		Tasks: []TaskDTO{
			{FileName: "ok.hdx", DownloadURL: "https://download.huawei.com/dl/a.hdx", OfferingDir: "CE/Docs"},
			{FileName: "bad.exe", DownloadURL: "https://evil.com/bad.exe"},
		},
	})
	resp := h.DispatchMessage(raw)
	if resp.Code != 0 || len(enq.tasks) != 1 {
		t.Fatalf("expected 1 accepted task, got resp=%+v tasks=%d", resp, len(enq.tasks))
	}

	raw, _ = json.Marshal(WSMessage{
		Type:  MsgSupportRepeatTask,
		Tasks: []TaskDTO{{FileName: "ok.hdx", DownloadURL: "https://download.huawei.com/dl/a.hdx"}},
	})
	rep := h.DispatchMessage(raw)
	if list, ok := rep.Data.([]TaskDTO); !ok || len(list) != 1 || !list[0].Repeated {
		t.Fatalf("expected repeated task match, got %+v", rep.Data)
	}
}

func TestOfflineQueueClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case offlineQueueCountPath:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "data": 2})
		case offlineQueueListPath:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": []TaskDTO{
					{FileName: "a.zip", DownloadURL: "https://download.huawei.com/dl/a.zip"},
				},
			})
		}
	}))
	defer srv.Close()

	c := NewOfflineQueueClient(crawler.NewHttpClient())
	c.SetBaseURL(srv.URL)
	cnt, err := c.FetchCount(context.Background())
	if err != nil || cnt != 2 {
		t.Fatalf("FetchCount got cnt=%d err=%v", cnt, err)
	}
	list, err := c.FetchList(context.Background(), 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("FetchList got list=%+v err=%v", list, err)
	}
}
