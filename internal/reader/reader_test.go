package reader

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func TestParseHDXAndHWICSTOCAndReadAssetSecurity(t *testing.T) {
	dir := t.TempDir()
	hdxPath := filepath.Join(dir, "sample.hdx")
	f, err := os.Create(hdxPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	nw, _ := zw.Create("newnavi.xml")
	_, _ = nw.Write([]byte(`<navi><topic id="1" txt="概述" url="pages/intro.html"><topic id="2" txt="规格" url="pages/spec.html"/></topic></navi>`))
	pw, _ := zw.Create("pages/intro.html")
	_, _ = pw.Write([]byte("<h1>Hello HDX</h1>"))
	_ = zw.Close()
	_ = f.Close()

	zr, err := zip.OpenReader(hdxPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()

	toc, err := ParseTOCFromZip(&zr.Reader, "HDX")
	if err != nil || len(toc) != 1 || len(toc[0].Children) != 1 {
		t.Fatalf("unexpected HDX TOC: %+v err=%v", toc, err)
	}

	if _, err := sanitizeZipAssetPath("../../etc/passwd"); err == nil {
		t.Fatal("expected traversal blocked")
	}
	if _, err := sanitizeZipAssetPath("/abs/path.html"); err == nil {
		t.Fatal("expected abs path blocked")
	}
	safe, err := sanitizeZipAssetPath("pages/intro.html")
	if err != nil {
		t.Fatal(err)
	}
	data, ct, err := readAssetFromZip(&zr.Reader, safe)
	if err != nil || string(data) != "<h1>Hello HDX</h1>" || ct == "" {
		t.Fatalf("unexpected asset: %q ct=%q err=%v", string(data), ct, err)
	}

	// TOC Diff
	oldTOC := []TOCNode{{Title: "概述", URL: "pages/intro.html", Children: []TOCNode{{Title: "旧章节", URL: "old.html"}}}}
	newTOC := []TOCNode{{Title: "概述", URL: "pages/intro_v2.html", Children: []TOCNode{{Title: "新章节", URL: "new.html"}}}}
	diff := DiffTOC(oldTOC, newTOC)
	if len(diff.Added) != 1 || len(diff.Removed) != 1 || len(diff.Modified) != 1 {
		t.Fatalf("unexpected diff: %+v", diff)
	}
}
