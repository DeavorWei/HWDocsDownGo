package downloader

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hwdocsdown/internal/store"
)

func TestChunkPlanAndAtomicState(t *testing.T) {
	// 验证默认 100MB 粒度切分
	plan250 := BuildChunkPlan("https://download.huawei.com/dl/big.bin", 250*1024*1024, DefaultChunkSize)
	if len(plan250.Chunks) != 3 {
		t.Fatalf("expected 3 chunks for 250MB, got %d", len(plan250.Chunks))
	}

	dir := t.TempDir()
	tmpPath := filepath.Join(dir, "sample.bin.tmp")
	totalSize := int64(300 * 1024)
	st := BuildChunkPlan("https://download.huawei.com/dl/sample.bin", totalSize, 100*1024)
	if len(st.Chunks) != 3 {
		t.Fatalf("expected 3 chunks, got %d", len(st.Chunks))
	}
	st.UpdateChunkProgress(0, 100*1024, true)
	st.UpdateChunkProgress(1, 50*1024, false)
	if err := st.SaveAtomic(tmpPath); err != nil {
		t.Fatalf("SaveAtomic failed: %v", err)
	}

	// 1. 临时文件不存在时，LoadChunkState 必须返回 nil
	if loaded := LoadChunkState(tmpPath, "https://download.huawei.com/dl/sample.bin", totalSize); loaded != nil {
		t.Fatalf("expected nil when temp file does not exist, got %+v", loaded)
	}

	// 2. 临时文件体积不匹配时，LoadChunkState 必须返回 nil
	if err := os.WriteFile(tmpPath, make([]byte, 128), 0644); err != nil {
		t.Fatal(err)
	}
	if loaded := LoadChunkState(tmpPath, "https://download.huawei.com/dl/sample.bin", totalSize); loaded != nil {
		t.Fatalf("expected nil when temp file size mismatches, got %+v", loaded)
	}

	// 3. 临时文件存在且大小与 totalBytes 一致时正常加载
	if err := os.WriteFile(tmpPath, make([]byte, totalSize), 0644); err != nil {
		t.Fatal(err)
	}
	loaded := LoadChunkState(tmpPath, "https://download.huawei.com/dl/sample.bin", totalSize)
	if loaded == nil || loaded.TotalDownloaded() != 150*1024 {
		t.Fatalf("unexpected loaded chunk state: %+v", loaded)
	}
	RemoveChunkState(tmpPath)
	if _, err := os.Stat(ChunkInfoPath(tmpPath)); !os.IsNotExist(err) {
		t.Fatalf("expected .info removed")
	}
}

func TestRateLimiterAndSpeedSmoother(t *testing.T) {
	rl := NewRateLimiter(0)
	if err := rl.Wait(context.Background(), 1024*1024); err != nil {
		t.Fatalf("unlimited Wait failed: %v", err)
	}
	rl.SetLimitKBps(100)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_ = rl.Wait(ctx, 100*1024)

	ss := NewSpeedSmoother(20)
	avg := 0.0
	for i := 1; i <= 5; i++ {
		avg = ss.Add(float64(i * 100))
	}
	if avg != 300 {
		t.Fatalf("expected smoother avg 300, got %v", avg)
	}
}

func TestClassifyAndHOUPFallback(t *testing.T) {
	if got := ClassifyDownloadSource("https://download.huawei.com/dl/download.do?partNo=6001", ""); got != "hdx" {
		t.Fatalf("expected hdx, got %s", got)
	}
	if got := ClassifyDownloadSource("https://download.huawei.com/dl/download.do?partNo=Hp12", ""); got != "pgp_sig" {
		t.Fatalf("expected pgp_sig, got %s", got)
	}
	raw := "https://download.houp.huawei.com/dl?token=a%2Bb%20c&nid=ABC&partNo=3001&sig=X%2FY"
	fb, ok := BuildHOUPFallbackURL(raw)
	if !ok {
		t.Fatal("expected fallback ok")
	}
	want := "https://download.huawei.com/dl/download.do?token=a%2Bb%20c&nid=ABC&partNo=3001&sig=X%2FY&actionFlag=download"
	if fb != want {
		t.Fatalf("BuildHOUPFallbackURL re-encoded or mutated query:\n got: %s\nwant: %s", fb, want)
	}

	rawWithFlag := "https://download.houp.huawei.com/dl?actionFlag=download&token=a%20b"
	fb2, ok2 := BuildHOUPFallbackURL(rawWithFlag)
	if !ok2 || fb2 != "https://download.huawei.com/dl/download.do?actionFlag=download&token=a%20b" {
		t.Fatalf("unexpected fallback with existing actionFlag: ok=%v url=%s", ok2, fb2)
	}
}

func TestExtractZipSafeBlocksZipSlip(t *testing.T) {
	dir := t.TempDir()
	badZip := filepath.Join(dir, "evil.zip")
	f, err := os.Create(badZip)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("../../evil.txt")
	_, _ = w.Write([]byte("boom"))
	_ = zw.Close()
	_ = f.Close()

	if err := ExtractZipSafe(badZip, filepath.Join(dir, "out")); err == nil {
		t.Fatal("expected ZipSlip attack blocked")
	}

	goodZip := filepath.Join(dir, "good.zip")
	gf, _ := os.Create(goodZip)
	gzw := zip.NewWriter(gf)
	gw, _ := gzw.Create("sub/hello.txt")
	_, _ = gw.Write([]byte("world"))
	_ = gzw.Close()
	_ = gf.Close()

	outDir := filepath.Join(dir, "good_out")
	if err := ExtractZipSafe(goodZip, outDir); err != nil {
		t.Fatalf("expected safe zip extract ok, got %v", err)
	}
	content, err := os.ReadFile(filepath.Join(outDir, "sub", "hello.txt"))
	if err != nil || string(content) != "world" {
		t.Fatalf("unexpected extracted content: %q err=%v", string(content), err)
	}
}

func TestExportTasksCSV(t *testing.T) {
	data, err := ExportTasksCSV([]store.DownloadTask{{ID: "T1", DocNID: "N1", DocName: "手册", Status: int(StatusCompleted), UpdatedAt: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatal("expected UTF-8 BOM")
	}
	if strings.Contains(string(data), "=CMD") {
		t.Fatal("unexpected formula")
	}
}
