package browserdl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"hwdocsdown/internal/crawler"
)

// ---------------- 测试替身与线协议辅助 ----------------

type wave1aFakeEnqueuer struct {
	mu           sync.Mutex
	tasks        []TaskDTO
	existingURLs map[string]bool
	failURLs     map[string]bool
	dupURLs      []string
	dupFileNames []string
}

func (f *wave1aFakeEnqueuer) EnqueueBrowserTask(t TaskDTO) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failURLs != nil && f.failURLs[t.DownloadURL] {
		return "", fmt.Errorf("模拟入队失败: %s", t.FileName)
	}
	f.tasks = append(f.tasks, t)
	return fmt.Sprintf("TASK-%d", len(f.tasks)), nil
}

func (f *wave1aFakeEnqueuer) HasDuplicateTask(fileName, downloadURL string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dupFileNames = append(f.dupFileNames, fileName)
	f.dupURLs = append(f.dupURLs, downloadURL)
	return f.existingURLs[downloadURL]
}

func (f *wave1aFakeEnqueuer) snapshotTasks() []TaskDTO {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]TaskDTO(nil), f.tasks...)
}

func (f *wave1aFakeEnqueuer) duplicateCalls() (urls, fileNames []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.dupURLs...), append([]string(nil), f.dupFileNames...)
}

func wave1aNewTestHandler(enq TaskEnqueuer, dir string) *Handler {
	return NewHandler(enq, ConfigProvider{
		GetDefaultDir: func() string { return dir },
	})
}

// wave1aWireRequest 是真实浏览器发送的 RequestWebsocketMsgDto 帧结构。
type wave1aWireRequest struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func wave1aRequestFrame(t *testing.T, msgType, message string) []byte {
	t.Helper()
	b, err := json.Marshal(wave1aWireRequest{Type: msgType, Message: message})
	if err != nil {
		t.Fatalf("marshal request frame: %v", err)
	}
	return b
}

func wave1aMustMarshal(t *testing.T, v interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}

func wave1aMarshalResponse(t *testing.T, resp WSResponse) string {
	t.Helper()
	return wave1aMustMarshal(t, resp)
}

// wave1aAssertWireResponse 断言响应字段与真实线上 JSON 完全一致：仅 type/message 两个字符串键。
func wave1aAssertWireResponse(t *testing.T, resp WSResponse, wantType, wantMessage string) {
	t.Helper()
	if resp.Type != wantType || resp.Message != wantMessage {
		t.Fatalf("unexpected response: type=%q message=%q, want type=%q message=%q",
			resp.Type, resp.Message, wantType, wantMessage)
	}
	got := wave1aMarshalResponse(t, resp)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got), &raw); err != nil {
		t.Fatalf("response is not valid JSON (%v): %s", err, got)
	}
	if len(raw) != 2 {
		t.Fatalf("wire response must contain exactly type/message, got %s", got)
	}
	for _, forbidden := range []string{"code", "data", "payload"} {
		if _, ok := raw[forbidden]; ok {
			t.Fatalf("wire response must not contain %q: %s", forbidden, got)
		}
	}
	for _, key := range []string{"type", "message"} {
		val, ok := raw[key]
		if !ok {
			t.Fatalf("wire response missing %q: %s", key, got)
		}
		var s string
		if err := json.Unmarshal(val, &s); err != nil {
			t.Fatalf("wire response field %q must be a JSON string, got %s", key, val)
		}
	}
	want := wave1aMustMarshal(t, WSResponse{Type: wantType, Message: wantMessage})
	if got != want {
		t.Fatalf("golden response mismatch:\n got: %s\nwant: %s", got, want)
	}
}

// ---------------- 10 类真实 RPC 的黄金契约测试 ----------------

func TestWave1AVersionRPCGoldenContract(t *testing.T) {
	h := wave1aNewTestHandler(&wave1aFakeEnqueuer{}, t.TempDir())
	for _, msgType := range []string{
		MsgSupportVersion,
		MsgSupportHOUPVersion,
		MsgSupportNCEEasyGetVer,
		MsgICSLiteCommonVersion,
	} {
		msgType := msgType
		t.Run(msgType, func(t *testing.T) {
			resp := h.DispatchMessage(wave1aRequestFrame(t, msgType, "client-version"))
			wave1aAssertWireResponse(t, resp, msgType, CompatVersion)
			want := `{"type":"` + msgType + `","message":"10000"}`
			if got := wave1aMarshalResponse(t, resp); got != want {
				t.Fatalf("golden mismatch:\n got: %s\nwant: %s", got, want)
			}
		})
	}
}

func TestWave1ADefaultDirGoldenContract(t *testing.T) {
	dir := t.TempDir()
	h := wave1aNewTestHandler(&wave1aFakeEnqueuer{}, dir)
	resp := h.DispatchMessage(wave1aRequestFrame(t, MsgSupportDefaultDir, ""))
	wave1aAssertWireResponse(t, resp, MsgSupportDefaultDir, dir)
	want := `{"type":"support_default_dir","message":` + wave1aMustMarshal(t, dir) + `}`
	if got := wave1aMarshalResponse(t, resp); got != want {
		t.Fatalf("golden mismatch:\n got: %s\nwant: %s", got, want)
	}
}

func TestWave1ANewDirGoldenContractDoesNotCreateDirectory(t *testing.T) {
	dir := t.TempDir()
	h := wave1aNewTestHandler(&wave1aFakeEnqueuer{}, dir)
	sub := filepath.Join(dir, "CreatedByNewDir", "ShouldNeverExist")

	// 真实浏览器可能传入 JSON 子目录描述；此处必须被忽略，且不得创建任何目录。
	message := wave1aMustMarshal(t, map[string]string{"path": sub})
	resp := h.DispatchMessage(wave1aRequestFrame(t, MsgSupportNewDir, message))
	wantMessage := `{"path":` + wave1aMustMarshal(t, dir) + `,"number":"5","speed":"","speedType":"0","backupDownloadDirs":[]}`
	wave1aAssertWireResponse(t, resp, MsgSupportDefaultDir, wantMessage)

	if _, err := os.Stat(filepath.Join(dir, "CreatedByNewDir")); !os.IsNotExist(err) {
		t.Fatalf("support_new_dir must not create directories, stat err=%v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("support_new_dir created unexpected entries: %v", entries)
	}

	// 纯字符串子目录同样应被忽略。
	resp = h.DispatchMessage(wave1aRequestFrame(t, MsgSupportNewDir, "AnotherSubDir"))
	wave1aAssertWireResponse(t, resp, MsgSupportDefaultDir, wantMessage)
	if _, err := os.Stat(filepath.Join(dir, "AnotherSubDir")); !os.IsNotExist(err) {
		t.Fatalf("support_new_dir must ignore plain subdir input, stat err=%v", err)
	}
}

func TestWave1AChooseDirGoldenContract(t *testing.T) {
	dir := t.TempDir()
	chosen := filepath.Join(dir, "Picked")
	h := NewHandler(&wave1aFakeEnqueuer{}, ConfigProvider{
		GetDefaultDir: func() string { return dir },
		ChooseDir: func(initialDir string) (string, error) {
			if initialDir != dir {
				return "", fmt.Errorf("unexpected initial dir %q", initialDir)
			}
			return chosen, nil
		},
	})
	resp := h.DispatchMessage(wave1aRequestFrame(t, MsgSupportChooseDir, ""))
	wave1aAssertWireResponse(t, resp, MsgSupportChooseDir, chosen)

	// 选择目录不改写全局默认下载目录（与 ICSLite 一致）
	resp = h.DispatchMessage(wave1aRequestFrame(t, MsgSupportDefaultDir, ""))
	wave1aAssertWireResponse(t, resp, MsgSupportDefaultDir, dir)

	// 取消/出错时回退当前目录。
	hErr := NewHandler(&wave1aFakeEnqueuer{}, ConfigProvider{
		GetDefaultDir: func() string { return dir },
		ChooseDir:     func(string) (string, error) { return "", errors.New("cancelled") },
	})
	resp = hErr.DispatchMessage(wave1aRequestFrame(t, MsgSupportChooseDir, ""))
	wave1aAssertWireResponse(t, resp, MsgSupportChooseDir, dir)

	// 未提供选择器时直接返回当前目录。
	hNil := wave1aNewTestHandler(&wave1aFakeEnqueuer{}, dir)
	resp = hNil.DispatchMessage(wave1aRequestFrame(t, MsgSupportChooseDir, ""))
	wave1aAssertWireResponse(t, resp, MsgSupportChooseDir, dir)
}

func TestWave1ARepeatTaskGoldenContract(t *testing.T) {
	enq := &wave1aFakeEnqueuer{existingURLs: map[string]bool{
		"https://download.huawei.com/dl/a.zip?x=1&y=2": true,
	}}
	h := wave1aNewTestHandler(enq, t.TempDir())

	// 真实 double-encoded 数组：包含需要 trim 的 URL、HTML 转义 URL、已带 repeated=true 的未重复任务。
	taskJSON := `[` +
		`{"taskType":"doc","fileName":"a.zip","downloadUrl":"  https://download.huawei.com/dl/a.zip?x=1&y=2  ","downloadDir":"","repeated":false,"offeringDir":""},` +
		`{"taskType":"doc","filename":"a2.zip","downloadUrl":"https://download.huawei.com/dl/a.zip?x=1&amp;y=2","downloadDir":"","repeated":false,"offeringDir":""},` +
		`{"taskType":"doc","fileName":"b.zip","downloadUrl":"https://download.huawei.com/dl/b.zip","downloadDir":"","repeated":true,"offeringDir":""}]`

	resp := h.DispatchMessage(wave1aRequestFrame(t, MsgSupportRepeatTask, taskJSON))
	if resp.Type != MsgSupportRepeatTask {
		t.Fatalf("repeat type = %q, want %q", resp.Type, MsgSupportRepeatTask)
	}
	var out []TaskDTO
	if err := json.Unmarshal([]byte(resp.Message), &out); err != nil {
		t.Fatalf("repeat message must be a JSON array string: %v (%s)", err, resp.Message)
	}
	if len(out) != 3 {
		t.Fatalf("repeat must return ALL incoming tasks, got %d: %+v", len(out), out)
	}
	wantRepeated := []bool{true, true, false}
	for i, want := range wantRepeated {
		if out[i].Repeated != want {
			t.Fatalf("task[%d].Repeated = %v, want %v (all incoming tasks must be set)", i, out[i].Repeated, want)
		}
	}
	if out[1].FileName != "a2.zip" {
		t.Fatalf("lowercase filename alias not populated inside message: %+v", out[1])
	}
	if out[2].FileName != "b.zip" || out[2].DownloadURL != "https://download.huawei.com/dl/b.zip" {
		t.Fatalf("non-duplicate task not returned intact: %+v", out[2])
	}

	// 查重必须只传 URL（fileName 为空），且同时检查 trimmed 原始 URL 与 HTML 反转义 URL。
	calls, callNames := enq.duplicateCalls()
	wantCalls := []string{
		"https://download.huawei.com/dl/a.zip?x=1&y=2",
		"https://download.huawei.com/dl/a.zip?x=1&amp;y=2",
		"https://download.huawei.com/dl/a.zip?x=1&y=2",
		"https://download.huawei.com/dl/b.zip",
	}
	if strings.Join(calls, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("duplicate URL checks = %q, want %q", calls, wantCalls)
	}
	for i, name := range callNames {
		if name != "" {
			t.Fatalf("duplicate check #%d must be URL-only, got fileName %q", i, name)
		}
	}

	// 线上报文仍旧只能是 type/message。
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(wave1aMarshalResponse(t, resp)), &raw); err != nil {
		t.Fatalf("marshal repeat response: %v", err)
	}
	if len(raw) != 2 {
		t.Fatalf("repeat wire response must contain only type/message, got %v", raw)
	}
}

func TestWave1ADownloadGoldenContract(t *testing.T) {
	dir := t.TempDir()
	callbackCount := 0
	enq := &wave1aFakeEnqueuer{}
	h := NewHandler(enq, ConfigProvider{
		GetDefaultDir:     func() string { return dir },
		OnOpenDownloadTab: func() { callbackCount++ },
	})

	incoming := []map[string]interface{}{
		{
			"taskType":    "doc",
			"fileName":    "A&amp;B.zip",
			"downloadUrl": "  //download.huawei.com/dl/a.zip?x=1&y=2  ",
			"downloadDir": "",
			"repeated":    false,
			"offeringDir": "CE Docs/CloudEngine 6800",
		},
		{
			"taskType":    "doc",
			"fileName":    "escape.zip",
			"downloadUrl": "https://download.huawei.com/dl/escape.zip",
			"downloadDir": "",
			"repeated":    false,
			"offeringDir": "../../Windows/System32",
		},
		{
			"taskType":    "doc",
			"fileName":    "evil.exe",
			"downloadUrl": "https://evil.example.com/dl/evil.exe",
			"downloadDir": "",
			"repeated":    false,
			"offeringDir": "Evil",
		},
		{
			"taskType":    "doc",
			"fileName":    "evil_partno.exe",
			"downloadUrl": "https://evil.example.com/dl/evil.exe?partNo=3001",
			"downloadDir": "",
			"repeated":    false,
			"offeringDir": "Evil",
		},
		{
			"taskType":    "doc",
			"fileName":    "part.bin",
			"downloadUrl": "https://download-cdn.huawei.com/fw/fw.bin?partNo=3001",
			"downloadDir": "",
			"repeated":    false,
			"offeringDir": "Part No",
		},
		{
			"taskType":    "doc",
			"fileName":    "inside.zip",
			"downloadUrl": "https://download.huawei.com/dl/inside.zip",
			"downloadDir": filepath.Join(dir, "Custom"),
			"repeated":    false,
			"offeringDir": "",
		},
		{
			"taskType":    "doc",
			"fileName":    "outside.zip",
			"downloadUrl": "https://download.huawei.com/dl/outside.zip",
			"downloadDir": filepath.Join(dir, "..", "Outside"),
			"repeated":    false,
			"offeringDir": "",
		},
	}
	arrayJSON, err := json.Marshal(incoming)
	if err != nil {
		t.Fatalf("marshal incoming tasks: %v", err)
	}

	resp := h.DispatchMessage(wave1aRequestFrame(t, MsgSupportDL, string(arrayJSON)))
	wave1aAssertWireResponse(t, resp, MsgSupportDL, "true")
	if got, want := wave1aMarshalResponse(t, resp), `{"type":"support_dl","message":"true"}`; got != want {
		t.Fatalf("golden mismatch: got %s want %s", got, want)
	}
	if callbackCount != 1 {
		t.Fatalf("support_dl must call OnOpenDownloadTab once, got %d", callbackCount)
	}

	tasks := enq.snapshotTasks()
	if len(tasks) != 4 {
		t.Fatalf("expected 4 accepted tasks, got %d: %+v", len(tasks), tasks)
	}
	byName := make(map[string]TaskDTO, len(tasks))
	for _, task := range tasks {
		byName[task.FileName] = task
	}

	if a, ok := byName["A&B.zip"]; !ok {
		t.Fatalf("HTML-unescaped fileName A&B.zip not enqueued: %+v", tasks)
	} else {
		if a.DownloadURL != "https://download.huawei.com/dl/a.zip?x=1&y=2" {
			t.Fatalf("scheme-less URL not normalized: %q", a.DownloadURL)
		}
		if want := filepath.Join(dir, "CE_Docs", "CloudEngine_6800"); a.DownloadDir != want {
			t.Fatalf("offeringDir sanitization/downloadDir = %q, want %q", a.DownloadDir, want)
		}
	}
	if part, ok := byName["part.bin"]; !ok {
		t.Fatalf("partNo URL task not enqueued: %+v", tasks)
	} else if want := filepath.Join(dir, "Part_No"); part.DownloadDir != want {
		t.Fatalf("partNo offeringDir downloadDir = %q, want %q", part.DownloadDir, want)
	}
	if inside, ok := byName["inside.zip"]; !ok {
		t.Fatalf("task with in-root browser downloadDir not enqueued: %+v", tasks)
	} else if want := filepath.Join(dir, "Custom"); inside.DownloadDir != want {
		t.Fatalf("in-root browser downloadDir = %q, want %q", inside.DownloadDir, want)
	}
	if outside, ok := byName["outside.zip"]; !ok {
		t.Fatalf("task with out-of-root browser downloadDir should fall back to root, not be dropped: %+v", tasks)
	} else if outside.DownloadDir != dir {
		t.Fatalf("out-of-root browser downloadDir = %q, want root %q", outside.DownloadDir, dir)
	}
	for _, rejected := range []string{"escape.zip", "evil.exe", "evil_partno.exe"} {
		if _, ok := byName[rejected]; ok {
			t.Fatalf("task %q must not be enqueued", rejected)
		}
	}

	// icslite_common_dl：全被拒绝时返回 false 且绝不切换下载页。
	cbBefore := callbackCount
	rejectedJSON, _ := json.Marshal([]map[string]interface{}{
		{"fileName": "evil2.exe", "downloadUrl": "https://evil.example.com/dl/evil2.exe", "offeringDir": ""},
	})
	resp = h.DispatchMessage(wave1aRequestFrame(t, MsgICSLiteCommonDL, string(rejectedJSON)))
	wave1aAssertWireResponse(t, resp, MsgICSLiteCommonDL, "false")
	if callbackCount != cbBefore {
		t.Fatalf("icslite_common_dl must not call OnOpenDownloadTab, count=%d", callbackCount)
	}
	if len(enq.snapshotTasks()) != 4 {
		t.Fatalf("rejected icslite_common_dl batch must not enqueue tasks")
	}

	// icslite_common_dl：有任务入队时返回 true，但不切换下载页。
	commonJSON, _ := json.Marshal([]map[string]interface{}{
		{"fileName": "c.zip", "downloadUrl": "https://download.huawei.com/dl/c.zip", "offeringDir": "C"},
	})
	resp = h.DispatchMessage(wave1aRequestFrame(t, MsgICSLiteCommonDL, string(commonJSON)))
	wave1aAssertWireResponse(t, resp, MsgICSLiteCommonDL, "true")
	if callbackCount != cbBefore {
		t.Fatalf("icslite_common_dl must not call OnOpenDownloadTab, count=%d", callbackCount)
	}
	tasks = enq.snapshotTasks()
	if len(tasks) != 5 {
		t.Fatalf("expected 5 enqueued tasks after common dl, got %d", len(tasks))
	}
	if last := tasks[len(tasks)-1]; last.FileName != "c.zip" || last.DownloadDir != filepath.Join(dir, "C") {
		t.Fatalf("unexpected common dl task: %+v", last)
	}
}

func TestWave1AUnknownTypeGoldenContract(t *testing.T) {
	h := wave1aNewTestHandler(&wave1aFakeEnqueuer{}, t.TempDir())
	resp := h.DispatchMessage(wave1aRequestFrame(t, "support_unknown_type", "whatever"))
	wave1aAssertWireResponse(t, resp, "Service", "404")
	if got := wave1aMarshalResponse(t, resp); got != `{"type":"Service","message":"404"}` {
		t.Fatalf("golden mismatch: %s", got)
	}

	resp = h.DispatchMessage([]byte(`{"message":"missing type"}`))
	wave1aAssertWireResponse(t, resp, "Service", "404")
}

func TestWave1ALegacyFallbackOnlyWhenMessageEmpty(t *testing.T) {
	dir := t.TempDir()

	// message 为空：回退到旧版 tasks 字段。
	enq := &wave1aFakeEnqueuer{}
	h := wave1aNewTestHandler(enq, dir)
	legacy := TaskDTO{TaskType: "doc", FileName: "legacy.zip", DownloadURL: "https://download.huawei.com/dl/legacy.zip"}
	frame := wave1aMustMarshal(t, map[string]interface{}{
		"type":    MsgSupportDL,
		"message": "",
		"tasks":   []TaskDTO{legacy},
	})
	resp := h.DispatchMessage([]byte(frame))
	wave1aAssertWireResponse(t, resp, MsgSupportDL, "true")
	tasks := enq.snapshotTasks()
	if len(tasks) != 1 || tasks[0].FileName != "legacy.zip" {
		t.Fatalf("legacy tasks fallback failed: %+v", tasks)
	}

	// message 为空：回退到旧版 data 字段（单个任务对象）。
	enq2 := &wave1aFakeEnqueuer{}
	h2 := wave1aNewTestHandler(enq2, dir)
	frame = wave1aMustMarshal(t, map[string]interface{}{
		"type":    MsgICSLiteCommonDL,
		"message": "",
		"data":    legacy,
	})
	resp = h2.DispatchMessage([]byte(frame))
	wave1aAssertWireResponse(t, resp, MsgICSLiteCommonDL, "true")
	tasks = enq2.snapshotTasks()
	if len(tasks) != 1 || tasks[0].FileName != "legacy.zip" {
		t.Fatalf("legacy data fallback failed: %+v", tasks)
	}

	// message 非空：即使同时带了旧版 tasks，也绝不能用旧字段覆盖标准 message。
	enq3 := &wave1aFakeEnqueuer{}
	h3 := wave1aNewTestHandler(enq3, dir)
	newTask := TaskDTO{FileName: "message.zip", DownloadURL: "https://download.huawei.com/dl/message.zip"}
	frame = wave1aMustMarshal(t, map[string]interface{}{
		"type":    MsgICSLiteCommonDL,
		"message": wave1aMustMarshal(t, []TaskDTO{newTask}),
		"tasks":   []TaskDTO{{FileName: "legacy-ignored.zip", DownloadURL: "https://download.huawei.com/dl/ignored.zip"}},
	})
	resp = h3.DispatchMessage([]byte(frame))
	wave1aAssertWireResponse(t, resp, MsgICSLiteCommonDL, "true")
	tasks = enq3.snapshotTasks()
	if len(tasks) != 1 || tasks[0].FileName != "message.zip" {
		t.Fatalf("message must take precedence over legacy tasks: %+v", tasks)
	}
}

// ---------------- Origin / URL / 目录清洗 ----------------

func TestWave1AIsAllowedOrigin(t *testing.T) {
	cases := []struct {
		name   string
		origin string
		custom []string
		want   bool
	}{
		{"empty", "", nil, false},
		{"blank", "   ", nil, false},
		{"null", "null", nil, false},
		{"official http", "http://support.huawei.com", nil, true},
		{"official https", "https://support.huawei.com", nil, true},
		{"official with port", "https://support.huawei.com:443/page", nil, true},
		{"official uppercase", "HTTPS://SUPPORT.HUAWEI.COM", nil, true},
		{"official cn", "https://info.support.huawei.cn", nil, true},
		{"official ru", "https://easyget.beta.huawei.ru", nil, true},
		{"netlive", "https://netlive-ae.gts.huawei.com", nil, true},
		{"localhost", "http://localhost:8088", nil, true},
		{"loopback", "http://127.0.0.1:51299", nil, true},
		{"subdomain not allowed", "https://sub.support.huawei.com", nil, false},
		{"suffix trick", "https://support.huawei.com.evil.com", nil, false},
		{"evil", "https://evil.example.com", nil, false},
		{"non-http scheme", "file://support.huawei.com", nil, false},
		{"custom host", "https://custom.corp.local", []string{"custom.corp.local"}, true},
		{"custom full origin", "https://custom.corp.local:8443", []string{"https://custom.corp.local"}, true},
		{"other custom rejected", "https://other.corp.local", []string{"custom.corp.local"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAllowedOrigin(tc.origin, tc.custom); got != tc.want {
				t.Fatalf("IsAllowedOrigin(%q, %v) = %v, want %v", tc.origin, tc.custom, got, tc.want)
			}
		})
	}
}

func TestWave1ADownloadURLWhitelists(t *testing.T) {
	if !IsAllowedDownloadURL("https://download.huawei.com/dl/download.do?nid=1") {
		t.Fatal("expected download.huawei.com allowed")
	}
	if !IsAllowedDownloadURL("https://download.houp.huawei.com/dl/a.hdx") {
		t.Fatal("expected download.houp.huawei.com allowed")
	}
	if IsAllowedDownloadURL("https://evil.example.com/payload.exe") {
		t.Fatal("expected non-huawei download URL rejected")
	}
	if IsAllowedDownloadURL("//download.huawei.com/dl/a.zip") {
		t.Fatal("expected scheme-less URL rejected before normalization")
	}

	allowed := []string{
		"https://download.huawei.com/dl/a.zip",
		"https://support.huawei.com/icsliteweb/a",
		"https://support.huawei.cn/a",
		"https://support.huawei.ru/a",
		"https://huawei.com/a",
		"https://a.b.huawei.com/a",
	}
	for _, raw := range allowed {
		if !IsAllowedOfflineDownloadURL(raw) {
			t.Fatalf("IsAllowedOfflineDownloadURL(%q) = false, want true", raw)
		}
	}
	rejected := []string{
		"",
		"http://download.huawei.com/a",
		"https://evil.example.com/a",
		"https://evil-huawei.com/a",
		"https://not-huawei.cn/a",
		"https://huawei.com.evil.com/a",
		"https://download.huawei.com.evil.com/a",
		"ftp://download.huawei.com/a",
		"//download.huawei.com/a",
		"https://evil.example.com/?u=download.huawei.com",
	}
	for _, raw := range rejected {
		if IsAllowedOfflineDownloadURL(raw) {
			t.Fatalf("IsAllowedOfflineDownloadURL(%q) = true, want false", raw)
		}
	}
}

func TestWave1ASanitizeOfferingDir(t *testing.T) {
	if _, err := SanitizeOfferingDir(`../../Windows/System32`); err == nil {
		t.Fatal("expected traversal blocked")
	}
	if _, err := SanitizeOfferingDir(`CE/../../Windows`); err == nil {
		t.Fatal("expected nested traversal blocked")
	}
	if _, err := SanitizeOfferingDir(`C:\Windows`); err == nil {
		t.Fatal("expected abs path blocked")
	}
	if _, err := SanitizeOfferingDir(`/etc/passwd`); err == nil {
		t.Fatal("expected unix abs path blocked")
	}
	if _, err := SanitizeOfferingDir(`\\server\share`); err == nil {
		t.Fatal("expected UNC path blocked")
	}

	got, err := SanitizeOfferingDir(`Switches/CloudEngine 6800`)
	if err != nil {
		t.Fatalf("unexpected sanitize error: %v", err)
	}
	if want := filepath.Join("Switches", "CloudEngine_6800"); got != want {
		t.Fatalf("SanitizeOfferingDir spaces = %q, want %q", got, want)
	}

	if _, err := SanitizeOfferingDir(`a:b`); err == nil {
		t.Fatal("expected Windows drive-relative path blocked")
	}
	got, err = SanitizeOfferingDir(`ab:c*d?"e<f>g|h`)
	if err != nil {
		t.Fatalf("unexpected sanitize error for illegal chars: %v", err)
	}
	if got != "abcdefgh" {
		t.Fatalf("SanitizeOfferingDir illegal chars = %q", got)
	}

	if got, err := SanitizeOfferingDir(""); err != nil || got != "" {
		t.Fatalf("SanitizeOfferingDir empty = %q, err=%v", got, err)
	}
	if got, err := SanitizeOfferingDir("CE\\Docs"); err != nil || got != filepath.Join("CE", "Docs") {
		t.Fatalf("SanitizeOfferingDir backslash = %q, err=%v", got, err)
	}
}

func TestWave1ATaskDTOFilenameAlias(t *testing.T) {
	var lower TaskDTO
	if err := json.Unmarshal([]byte(`{"filename":"a.zip","downloadUrl":"https://download.huawei.com/a.zip"}`), &lower); err != nil {
		t.Fatalf("unmarshal filename alias: %v", err)
	}
	if lower.FileName != "a.zip" {
		t.Fatalf("filename alias did not populate FileName: %+v", lower)
	}
	var camel TaskDTO
	if err := json.Unmarshal([]byte(`{"fileName":"b.zip"}`), &camel); err != nil {
		t.Fatalf("unmarshal fileName: %v", err)
	}
	if camel.FileName != "b.zip" {
		t.Fatalf("fileName did not populate FileName: %+v", camel)
	}
}

// ---------------- 真实 WebSocket 握手、广播与 CompatServer 生命周期 ----------------

func wave1aDialWS(t *testing.T, wsURL, origin string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	return dialer.Dial(wsURL, header)
}

func wave1aWaitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

func wave1aReadWS(t *testing.T, c *websocket.Conn) string {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, data, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read websocket message: %v", err)
	}
	return string(data)
}

func TestWave1AServeWSHandshakeAndMultiClientBroadcast(t *testing.T) {
	dir := t.TempDir()
	h := wave1aNewTestHandler(&wave1aFakeEnqueuer{}, dir)
	mux := http.NewServeMux()
	mux.HandleFunc(CompatWSPath, h.ServeWS)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + CompatWSPath

	// 空 Origin 必须被拒绝（对齐 WebSocketServerHandler.java:62）。
	if conn, resp, err := wave1aDialWS(t, wsURL, ""); err == nil {
		_ = conn.Close()
		t.Fatal("expected empty Origin handshake to be rejected")
	} else if resp != nil && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for empty Origin, got %d (%v)", resp.StatusCode, err)
	}
	// 非白名单 Origin 也必须被拒绝。
	if conn, _, err := wave1aDialWS(t, wsURL, "https://evil.example.com"); err == nil {
		_ = conn.Close()
		t.Fatal("expected disallowed Origin handshake to be rejected")
	}

	c1, _, err := wave1aDialWS(t, wsURL, "https://support.huawei.com")
	if err != nil {
		t.Fatalf("client1 handshake failed: %v", err)
	}
	defer c1.Close()
	c2, _, err := wave1aDialWS(t, wsURL, "https://support.huawei.com")
	if err != nil {
		t.Fatalf("client2 handshake failed: %v", err)
	}
	defer c2.Close()
	wave1aWaitFor(t, 2*time.Second, func() bool { return h.activeConnections() == 2 })

	versionFrame := wave1aRequestFrame(t, MsgSupportVersion, "")
	wantVersion := `{"type":"support_websocket_server_version","message":"10000"}`

	// 客户端 1 发起的请求，响应必须广播到所有活跃连接（含自己）。
	if err := c1.WriteMessage(websocket.TextMessage, versionFrame); err != nil {
		t.Fatalf("client1 write: %v", err)
	}
	for i, c := range []*websocket.Conn{c1, c2} {
		if got := wave1aReadWS(t, c); got != wantVersion {
			t.Fatalf("client %d version response = %s, want %s", i+1, got, wantVersion)
		}
	}

	// 客户端 2 发起的请求，同样广播到两个客户端。
	if err := c2.WriteMessage(websocket.TextMessage, wave1aRequestFrame(t, MsgSupportDefaultDir, "")); err != nil {
		t.Fatalf("client2 write: %v", err)
	}
	wantDefault := wave1aMarshalResponse(t, WSResponse{Type: MsgSupportDefaultDir, Message: dir})
	for i, c := range []*websocket.Conn{c2, c1} {
		if got := wave1aReadWS(t, c); got != wantDefault {
			t.Fatalf("client %d default dir response = %s, want %s", i+1, got, wantDefault)
		}
	}

	// 两个客户端并发发送：验证服务端按连接串行写，无并发写 panic，且每个请求都有响应。
	const perClient = 3
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for _, c := range []*websocket.Conn{c1, c2} {
		c := c
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perClient; i++ {
				if err := c.WriteMessage(websocket.TextMessage, versionFrame); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent client write: %v", err)
	}
	for i, c := range []*websocket.Conn{c1, c2} {
		for n := 0; n < perClient*2; n++ {
			if got := wave1aReadWS(t, c); got != wantVersion {
				t.Fatalf("client %d concurrent response #%d = %s, want %s", i+1, n, got, wantVersion)
			}
		}
	}

	// 关闭客户端 2 后，失效连接被清理，剩余连接仍可正常收发。
	_ = c2.Close()
	wave1aWaitFor(t, 2*time.Second, func() bool { return h.activeConnections() == 1 })
	if err := c1.WriteMessage(websocket.TextMessage, versionFrame); err != nil {
		t.Fatalf("client1 write after peer close: %v", err)
	}
	if got := wave1aReadWS(t, c1); got != wantVersion {
		t.Fatalf("client1 response after peer close = %s, want %s", got, wantVersion)
	}
}

func TestWave1ACompatServerStartStop(t *testing.T) {
	h := wave1aNewTestHandler(&wave1aFakeEnqueuer{}, t.TempDir())
	cs := NewCompatServer("127.0.0.1:0", h)
	if cs.IsRunning() {
		t.Fatal("new CompatServer must not be running")
	}
	if err := cs.Start(); err != nil {
		t.Fatalf("start CompatServer: %v", err)
	}
	defer func() { _ = cs.Stop(context.Background()) }()
	if !cs.IsRunning() {
		t.Fatal("CompatServer should be running after Start")
	}
	addr := cs.Addr()
	if addr == "" || strings.HasSuffix(addr, ":0") {
		t.Fatalf("Addr() = %q, want actual bound address", addr)
	}
	wsURL := "ws://" + addr + CompatWSPath
	wantVersion := `{"type":"support_websocket_server_version","message":"10000"}`

	conn, _, err := wave1aDialWS(t, wsURL, "https://support.huawei.com")
	if err != nil {
		t.Fatalf("dial CompatServer: %v", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, wave1aRequestFrame(t, MsgSupportVersion, "")); err != nil {
		t.Fatalf("write via CompatServer: %v", err)
	}
	if got := wave1aReadWS(t, conn); got != wantVersion {
		t.Fatalf("CompatServer version response = %s, want %s", got, wantVersion)
	}
	_ = conn.Close()
	wave1aWaitFor(t, 2*time.Second, func() bool { return h.activeConnections() == 0 })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := cs.Stop(ctx); err != nil {
		t.Fatalf("stop CompatServer: %v", err)
	}
	if cs.IsRunning() {
		t.Fatal("CompatServer should not be running after Stop")
	}
	if c, _, err := wave1aDialWS(t, wsURL, "https://support.huawei.com"); err == nil {
		_ = c.Close()
		t.Fatal("expected dial to fail after Stop")
	}

	// Stop 后必须可以重新 Start（并绑定新的随机端口）。
	if err := cs.Start(); err != nil {
		t.Fatalf("restart CompatServer: %v", err)
	}
	if !cs.IsRunning() {
		t.Fatal("CompatServer should be running after restart")
	}
	wsURL2 := "ws://" + cs.Addr() + CompatWSPath
	conn2, _, err := wave1aDialWS(t, wsURL2, "https://support.huawei.com")
	if err != nil {
		t.Fatalf("dial restarted CompatServer: %v", err)
	}
	if err := conn2.WriteMessage(websocket.TextMessage, wave1aRequestFrame(t, MsgSupportVersion, "")); err != nil {
		t.Fatalf("write via restarted CompatServer: %v", err)
	}
	if got := wave1aReadWS(t, conn2); got != wantVersion {
		t.Fatalf("restarted CompatServer version response = %s, want %s", got, wantVersion)
	}
	_ = conn2.Close()
	wave1aWaitFor(t, 2*time.Second, func() bool { return h.activeConnections() == 0 })
	if err := cs.Stop(ctx); err != nil {
		t.Fatalf("stop restarted CompatServer: %v", err)
	}
	if cs.IsRunning() {
		t.Fatal("CompatServer should not be running after second Stop")
	}
}

// ---------------- 云端离线队列 ----------------

func TestWave1AOfflineQueueClientEnvelopeCodes(t *testing.T) {
	okList := []map[string]interface{}{
		{"filename": "a.zip", "downloadUrl": "https://download.huawei.com/dl/a.zip"},
		{"fileName": "b.zip", "downloadUrl": "https://download.huawei.com/dl/b.zip"},
	}
	cases := []struct {
		name      string
		code      interface{}
		countData interface{}
		listData  interface{}
		wantErr   bool
		wantCount int
		wantNames []string
	}{
		{name: "ok", code: 0, countData: 2, listData: okList, wantCount: 2, wantNames: []string{"a.zip", "b.zip"}},
		{name: "ok empty", code: 0, countData: 0, listData: nil, wantCount: 0},
		{name: "code -1", code: -1, countData: 5, listData: okList, wantErr: true},
		{name: "code -3", code: -3, countData: 5, listData: okList, wantCount: 0},
		{name: "code -3 ignores bad data", code: -3, countData: "ignored", listData: "ignored", wantCount: 0},
		{name: "string code -1", code: "-1", countData: 5, listData: okList, wantErr: true},
		{name: "string code -3", code: "-3", countData: 5, listData: "ignored", wantCount: 0},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case offlineQueueCountPath:
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": tc.code, "data": tc.countData})
				case offlineQueueListPath:
					_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": tc.code, "data": tc.listData})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			client := NewOfflineQueueClient(crawler.NewHttpClient())
			client.SetBaseURL(srv.URL)

			count, err := client.FetchCount(context.Background())
			if tc.wantErr {
				if err == nil {
					t.Fatal("FetchCount: expected error for code -1")
				}
			} else {
				if err != nil {
					t.Fatalf("FetchCount: %v", err)
				}
				if count != tc.wantCount {
					t.Fatalf("FetchCount = %d, want %d", count, tc.wantCount)
				}
			}

			list, err := client.FetchList(context.Background(), 10)
			if tc.wantErr {
				if err == nil {
					t.Fatal("FetchList: expected error for code -1")
				}
			} else {
				if err != nil {
					t.Fatalf("FetchList: %v", err)
				}
				if list == nil {
					t.Fatal("FetchList returned nil slice, want empty slice")
				}
				if len(list) != len(tc.wantNames) {
					t.Fatalf("FetchList len = %d, want %d: %+v", len(list), len(tc.wantNames), list)
				}
				for i, name := range tc.wantNames {
					if list[i].FileName != name {
						t.Fatalf("FetchList[%d].FileName = %q, want %q", i, list[i].FileName, name)
					}
				}
			}
		})
	}
}
