package scanner

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func writeTestZip(t *testing.T, zipPath string, files map[string]string) {
	t.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

func TestParseLocalPackageMetaHDXAndHWICS(t *testing.T) {
	dir := t.TempDir()
	hdxPath := filepath.Join(dir, "renamed.hdx")
	writeTestZip(t, hdxPath, map[string]string{
		"profile.xml": `<?xml version="1.0" encoding="UTF-8"?>
<profile>
  <libId>HDX_LIB_01</libId>
  <libVersion>03</libVersion>
  <libName>CloudEngine 6800 Product Documentation</libName>
  <productType>CloudEngine 6800</productType>
  <productVersion>V300R025C00</productVersion>
  <issueDate>2026-02-01</issueDate>
  <language>zh</language>
  <libType>0</libType>
  <homePage>resources/hedex-homepage.html</homePage>
  <autoUpdateFromMe>C</autoUpdateFromMe>
  <autoUpdateToMe>C</autoUpdateToMe>
</profile>`,
	})

	meta, err := ParseLocalPackageMeta(hdxPath)
	if err != nil {
		t.Fatalf("ParseLocalPackageMeta hdx failed: %v", err)
	}
	if meta.Format != "HDX" || meta.LibID != "HDX_LIB_01" || meta.ProductVersion != "V300R025C00" || meta.LibVersion != "03" {
		t.Fatalf("unexpected hdx meta: %+v", meta)
	}

	hwicsPath := filepath.Join(dir, "pkg.hwics")
	writeTestZip(t, hwicsPath, map[string]string{
		"resources/infocenter_service/profile.xml": `<?xml version="1.0" encoding="UTF-8"?>
<profile>
  <productid>P001</productid>
  <productname>NetEngine 8000</productname>
  <productversion>V800R024C00</productversion>
  <projectid>PROJ_99</projectid>
  <resourcelibname>NE8000 Docs</resourcelibname>
  <language>zh</language>
  <resourcelibversion>05</resourcelibversion>
  <issuedate>2026-03-01</issuedate>
  <libid>ICS_LIB_99</libid>
</profile>`,
	})

	meta2, err := ParseLocalPackageMeta(hwicsPath)
	if err != nil {
		t.Fatalf("ParseLocalPackageMeta hwics failed: %v", err)
	}
	if meta2.Format != "HWICS" || meta2.ProjectID != "PROJ_99" || meta2.ProductName != "NetEngine 8000" {
		t.Fatalf("unexpected hwics meta: %+v", meta2)
	}
}
