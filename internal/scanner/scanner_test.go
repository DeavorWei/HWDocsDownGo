package scanner

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"hwdocsdown/internal/store"
)

func TestLocalScanner(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "scanner_test_*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tempDir)

	dbPath := filepath.Join(tempDir, "test.db")
	db, err := store.InitDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	repo := store.NewRepository(db)

	docs := []store.Document{
		{
			NID:          "EDOC1100512860",
			Name:         "CloudEngine 6800 V300R025C00 配置指南(pdf)",
			FileName:     "CloudEngine 6800 V300R025C00 配置指南.pdf",
			IsDownloaded: 0,
		},
		{
			NID:          "EDOC1100512861",
			Name:         "指南", // 短文本测试，不应因其他文件包含“指南”二字而误打标
			FileName:     "指南.pdf",
			IsDownloaded: 0,
		},
	}
	_ = repo.UpsertDocuments(docs)

	// 创建本地模拟文件
	file1 := filepath.Join(tempDir, "[EDOC1100512860]CloudEngine 6800 V300R025C00 配置指南.pdf")
	_ = os.WriteFile(file1, []byte("fake content 1"), 0644)

	// 创建一个包含“指南”但属于其他无关文档的文件
	file2 := filepath.Join(tempDir, "某种完全无关的其他设备配置指南.pdf")
	_ = os.WriteFile(file2, []byte("fake content 2"), 0644)

	scanner := NewLocalScanner(repo)
	res, err := scanner.ScanDirectory(tempDir)
	if err != nil {
		t.Fatalf("ScanDirectory failed: %v", err)
	}

	if res.MatchedDocsCount != 1 {
		t.Errorf("Expected 1 matched doc (EDOC1100512860), got %d", res.MatchedDocsCount)
	}

	d1, _ := repo.GetDocumentByNID("EDOC1100512860")
	if d1.IsDownloaded != 1 {
		t.Errorf("EDOC1100512860 should be marked as downloaded (is_downloaded=1)")
	}

	d2, _ := repo.GetDocumentByNID("EDOC1100512861")
	if d2.IsDownloaded != 0 {
		t.Errorf("EDOC1100512861 ('指南') should NOT be falsely matched to irrelevant file")
	}
}

func TestLocalScanner_ProfileBaseNameVersionMatch(t *testing.T) {
	tempDir := t.TempDir()
	db, err := store.InitDB(filepath.Join(tempDir, "scanner_profile.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	}()
	repo := store.NewRepository(db)

	// 数据库里是网页爬取的文档（无 LibID，标题带版本号和 (hdx)，VersionName 带产品名前缀）
	_ = repo.UpsertDocuments([]store.Document{
		{
			NID:          "EDOC1100511678",
			ProductName:  "S7700&S8700&S9700&S12700&S16700",
			VersionName:  "S7700&S8700&S9700&S12700&S16700 V600R025C00",
			Name:         "CloudEngine S16700 V600R025C00 产品文档(hdx)",
			DocType:      "HDX",
			FileName:     "CloudEngine S16700 V600R025C00 产品文档(hdx).hdx",
			IsDownloaded: 0,
		},
	})

	// 本地文件名不含 [NID]，仅在 profile.xml 中携带 libName 与 productVersion
	hdxPath := filepath.Join(tempDir, "CloudEngine S16700_V600R025C00_02_zh_AZP1009U.hdx")
	f, err := os.Create(hdxPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("profile.xml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<profile>
  <libId>AZP1009U</libId>
  <libVersion>02</libVersion>
  <libName>CloudEngine S16700 产品文档</libName>
  <productType>CloudEngine S16700</productType>
  <productVersion>V600R025C00</productVersion>
  <issueDate>2026-03-03</issueDate>
  <language>zh</language>
</profile>`))
	_ = zw.Close()
	_ = f.Close()

	sc := NewLocalScanner(repo)
	res, err := sc.ScanDirectory(tempDir)
	if err != nil {
		t.Fatalf("ScanDirectory failed: %v", err)
	}
	if res.MatchedDocsCount != 1 {
		t.Fatalf("expected 1 matched doc via profile base name + version, got %d", res.MatchedDocsCount)
	}
	doc, _ := repo.GetDocumentByNID("EDOC1100511678")
	if doc == nil || doc.IsDownloaded != 1 {
		t.Fatalf("expected EDOC1100511678 to be marked downloaded")
	}
	libs, _ := repo.GetAllLocalLibraries()
	if len(libs) != 1 || libs[0].MatchedNID != "EDOC1100511678" {
		t.Fatalf("expected local library MatchedNID=EDOC1100511678, got %+v", libs)
	}
}
