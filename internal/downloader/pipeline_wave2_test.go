package downloader

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"

	"hwdocsdown/internal/config"
	"hwdocsdown/internal/store"
	"hwdocsdown/internal/verify"
)

func TestDeriveSignatureURLs(t *testing.T) {
	pgp, cms := DeriveSignatureURLs("https://download.huawei.com/dl/download.do?actionFlag=download&nid=1&partNo=3001")
	if !strings.Contains(pgp, "partNo=x001") || !strings.Contains(cms, "partNo=x002") {
		t.Fatalf("3001 derivation mismatch: pgp=%q cms=%q", pgp, cms)
	}
	pgpH, cmsH := DeriveSignatureURLs("https://download.huawei.com/dl/download.do?nid=2&partNo=H005")
	if !strings.Contains(pgpH, "partNo=Hp005") || !strings.Contains(cmsH, "partNo=Hc005") {
		t.Fatalf("H005 derivation mismatch: pgp=%q cms=%q", pgpH, cmsH)
	}
	// 小写 h001 归属 x001/x002 分支（与 3001 对齐）
	pgpSmallH, cmsSmallH := DeriveSignatureURLs("https://download.huawei.com/dl/download.do?nid=2&partNo=h001&saveType=asc")
	if !strings.Contains(pgpSmallH, "partNo=x001") || !strings.Contains(cmsSmallH, "partNo=x002") || strings.Contains(pgpSmallH, "saveType=") {
		t.Fatalf("h001/saveType derivation mismatch: pgp=%q cms=%q", pgpSmallH, cmsSmallH)
	}
	pgp4, cms4 := DeriveSignatureURLs("https://download.huawei.com/dl/download.do?nid=3&partNo=4001")
	if !strings.Contains(pgp4, "partNo=4x001") || !strings.Contains(cms4, "partNo=x002") {
		t.Fatalf("4001 derivation mismatch: pgp=%q cms=%q", pgp4, cms4)
	}
	pgpOld, cmsOld := DeriveSignatureURLs("https://download.houp.huawei.com/files/pkg.bin?x=1&saveType=p7s")
	if pgpOld != "https://download.houp.huawei.com/files/pkg.bin.asc?x=1" || cmsOld != "https://download.houp.huawei.com/files/pkg.bin.p7s?x=1" {
		t.Fatalf("old HOUP saveType derivation mismatch: pgp=%q cms=%q", pgpOld, cmsOld)
	}
	// 签名文件自身（partNo 或 .asc/.p7s 后缀）不得再派生签名 URL，且 ClassifyDownloadSource 归类 normal
	if p, c := DeriveSignatureURLs("https://download.huawei.com/dl?partNo=x001"); p != "" || c != "" {
		t.Fatalf("sig URL must not re-derive: pgp=%q cms=%q", p, c)
	}
	if p, c := DeriveSignatureURLs("https://download.houp.huawei.com/files/pkg.bin.p7s"); p != "" || c != "" {
		t.Fatalf(".p7s URL must not re-derive: pgp=%q cms=%q", p, c)
	}
	if got := ClassifyDownloadSource("https://download.houp.huawei.com/files/pkg.bin.asc", ""); got != "normal" {
		t.Fatalf("expected .asc HOUP URL classified as normal, got %q", got)
	}
}

func TestExtractZipExpectFileAndGBKNames(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "bundle.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	// 写入一个 GBK 编码条目名（模拟 Windows 打包的无 UTF-8 标志位中文名）
	gbkName, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("目录/中文手册.hdx"))
	if err != nil {
		t.Fatal(err)
	}
	hdr := &zip.FileHeader{Name: string(gbkName), Method: zip.Deflate, NonUTF8: true}
	w1, _ := zw.CreateHeader(hdr)
	_, _ = w1.Write([]byte("hdx-binary-payload"))
	w2, _ := zw.Create("other/ignored.txt")
	_, _ = w2.Write([]byte("ignored"))
	_ = zw.Close()
	_ = f.Close()

	// 1. PlacePath 定向提取仅提取目标文件
	expectDir := filepath.Join(dir, "expect_out")
	extracted, err := ExtractZipExpectFile(zipPath, expectDir, "/目录/中文手册.hdx")
	if err != nil {
		t.Fatalf("ExtractZipExpectFile failed: %v", err)
	}
	data, err := os.ReadFile(extracted)
	if err != nil || string(data) != "hdx-binary-payload" {
		t.Fatalf("unexpected extracted payload: %q err=%v", string(data), err)
	}
	if _, err := os.Stat(filepath.Join(expectDir, "ignored.txt")); !os.IsNotExist(err) {
		t.Fatal("ExtractZipExpectFile should not extract unrelated files")
	}
	// 精确路径不匹配时必须返回错误（禁止按同名 basename 误提取其他目录文件）
	if _, err := ExtractZipExpectFile(zipPath, expectDir, "/wrong_dir/中文手册.hdx"); err == nil {
		t.Fatal("expected ExtractZipExpectFile to fail when exact path is absent")
	}

	// 2. ExtractZipSafe 正常解码 GBK 文件名（包括 0xC2 0x80 等碰巧符合 UTF-8 编码规则的 GBK 字节序列）
	fullDir := filepath.Join(dir, "full_out")
	if err := ExtractZipSafe(zipPath, fullDir); err != nil {
		t.Fatalf("ExtractZipSafe GBK failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fullDir, "目录", "中文手册.hdx")); err != nil {
		t.Fatalf("expected GBK-decoded path in ExtractZipSafe: %v", err)
	}
}

func TestExportTasksCSVCap10000(t *testing.T) {
	tasks := make([]store.DownloadTask, MaxCSVExportRows+50)
	now := time.Now()
	for i := range tasks {
		tasks[i] = store.DownloadTask{ID: "T", DocNID: "N", UpdatedAt: now}
	}
	tasks[0].DocName = "\n=CMD()"
	tasks[1].DocName = "  +SUM(A1)"
	tasks[2].DocName = "＝全角公式"
	raw, err := ExportTasksCSV(tasks)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != MaxCSVExportRows+1 {
		t.Fatalf("expected %d rows (1 header + %d max), got %d", MaxCSVExportRows+1, MaxCSVExportRows, len(rows))
	}
	for idx := 1; idx <= 3; idx++ {
		if !strings.HasPrefix(rows[idx][2], "'") {
			t.Fatalf("row %d formula payload not escaped: %q", idx, rows[idx][2])
		}
	}
}

func TestCPUMonitorRolling3SamplesAndYield(t *testing.T) {
	m := NewCPUMonitor(true)
	var win [cpuSampleWindowLen]float64
	var cnt, idx int
	// 对齐 ICSLite：按截断取整严格 >70 限速（70.9 不触发），<50 解除（50.0 不解除）
	m.recordSample(70.9, &win, &cnt, &idx)
	if m.IsThrottled() {
		t.Fatal("avg 70.9 (int 70) must NOT throttle under strict >70")
	}
	m.recordSample(85.0, &win, &cnt, &idx)
	if !m.IsThrottled() {
		t.Fatal("expected throttled immediately once rolling average int > 70")
	}
	// 1ms 协作让出应很快返回（远小于旧版 80ms）
	start := time.Now()
	if err := m.WaitIfThrottled(context.Background()); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 50*time.Millisecond {
		t.Fatalf("WaitIfThrottled took too long: %v", time.Since(start))
	}
	// 均值恰为 50.0 时保持退避，低于 50 后解除
	m.recordSample(50.0, &win, &cnt, &idx)
	m.recordSample(50.0, &win, &cnt, &idx)
	m.recordSample(50.0, &win, &cnt, &idx)
	if !m.IsThrottled() {
		t.Fatal("avg 50.0 must stay throttled under strict <50")
	}
	m.recordSample(20.0, &win, &cnt, &idx)
	if m.IsThrottled() {
		t.Fatal("expected unthrottled when rolling average int < 50")
	}
}

func TestDownloadManagerDynamicMaxConcurrentSidecarDeleteAndRestore(t *testing.T) {
	repo, tempDir := newTestRepo(t)
	config.InitConfig(repo)

	dm := NewDownloadManager(repo, nil)
	defer dm.StopAll()

	if dm.MaxConcurrent() != 5 {
		t.Fatalf("expected default MaxConcurrent=5, got %d", dm.MaxConcurrent())
	}
	dm.SetMaxConcurrent(8)
	if dm.MaxConcurrent() != 8 {
		t.Fatalf("expected hot-reloaded MaxConcurrent=8, got %d", dm.MaxConcurrent())
	}

	// PermanentDeleteTask(deleteLocalFile=true) 同步删除 .asc / .p7s 签名边车
	dlDir := config.GetConfig().DownloadDir
	baseFile := filepath.Join(dlDir, "sidecar_test_pkg.bin")
	_ = os.WriteFile(baseFile, []byte("bin"), 0644)
	_ = os.WriteFile(baseFile+".asc", []byte("asc"), 0644)
	_ = os.WriteFile(baseFile+".p7s", []byte("p7s"), 0644)
	_ = repo.CreateDownloadTask(&store.DownloadTask{
		ID:       "TASK-SIDECAR",
		DocNID:   "SIDECAR",
		FileName: "sidecar_test_pkg.bin",
		SavePath: baseFile,
		Status:   int(StatusCompleted),
	})
	if err := dm.PermanentDeleteTask("TASK-SIDECAR", true); err != nil {
		t.Fatalf("PermanentDeleteTask failed: %v", err)
	}
	for _, p := range []string{baseFile, baseFile + ".asc", baseFile + ".p7s"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected %s deleted on PermanentDeleteTask", p)
		}
	}

	// RestoreTask 对未完成任务自动重新入队（状态恢复为 Queued）
	_ = repo.CreateDownloadTask(&store.DownloadTask{
		ID:       "TASK-RESTORE",
		DocNID:   "RESTORE",
		FileName: "r.hdx",
		SavePath: filepath.Join(tempDir, "r.hdx"),
		Status:   int(StatusPaused),
	})
	_ = dm.SoftDeleteTask("TASK-RESTORE")
	if err := dm.RestoreTask("TASK-RESTORE"); err != nil {
		t.Fatalf("RestoreTask failed: %v", err)
	}
	restored, _ := repo.GetDownloadTaskByID("TASK-RESTORE")
	if restored == nil || restored.DeletedAtSoft != nil {
		t.Fatalf("expected task restored from trash, got %+v", restored)
	}
}

func TestAutoVerifySidecarErrorCodes20004And20005(t *testing.T) {
	repo, dir := newTestRepo(t)
	v := verify.NewVerifier(filepath.Join(dir, "verify"))

	// Case 1: 签名文件全部 404 -> ErrorCode 20004 (ErrCodeSigDownload)
	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("partNo") == "3001" {
			_, _ = w.Write([]byte("software-package-bytes"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv404.Close()

	task1 := &store.DownloadTask{
		ID:          "TASK-V20004",
		DocNID:      "V20004",
		FileName:    "fw.bin",
		DownloadURL: srv404.URL + "/dl?nid=1&partNo=3001",
		SourceType:  "sw",
	}
	_ = repo.CreateDownloadTask(task1)
	r1 := NewTaskRunner(task1, repo, nil, dir, nil)
	r1.SetVerifier(v)
	r1.SetRetryPolicy(3, 2*time.Millisecond)
	if err := r1.Run(); err != nil {
		t.Fatalf("download itself should succeed: %v", err)
	}
	if task1.VerifyStatus != "failed" || task1.ErrorCode != "20004" {
		t.Fatalf("expected verify failed with code 20004, got status=%q code=%q", task1.VerifyStatus, task1.ErrorCode)
	}

	// Case 2: 签名文件下载成功但内容非法 -> ErrorCode 20005 (ErrCodeSigInvalid)
	srvBadSig := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("partNo") {
		case "3001":
			_, _ = w.Write([]byte("software-package-bytes"))
		case "x002":
			_, _ = w.Write([]byte("not-a-valid-cms-signature"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srvBadSig.Close()

	task2 := &store.DownloadTask{
		ID:          "TASK-V20005",
		DocNID:      "V20005",
		FileName:    "fw2.bin",
		DownloadURL: srvBadSig.URL + "/dl?nid=2&partNo=3001",
		SourceType:  "sw",
	}
	_ = repo.CreateDownloadTask(task2)
	r2 := NewTaskRunner(task2, repo, nil, dir, nil)
	r2.SetVerifier(v)
	r2.SetRetryPolicy(3, 2*time.Millisecond)
	if err := r2.Run(); err != nil {
		t.Fatalf("download itself should succeed: %v", err)
	}
	if task2.VerifyStatus != "failed" || task2.ErrorCode != "20005" {
		t.Fatalf("expected verify failed with code 20005, got status=%q code=%q", task2.VerifyStatus, task2.ErrorCode)
	}
}
