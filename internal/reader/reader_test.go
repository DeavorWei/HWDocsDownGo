package reader

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"

	"hwdocsdown/internal/store"
)

func writeZipFile(t *testing.T, zipPath string, files map[string][]byte) {
	t.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("create zip %s: %v", zipPath, err)
	}
	zw := zip.NewWriter(f)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			_ = f.Close()
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write(files[name]); err != nil {
			_ = f.Close()
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		t.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}
}

func writeZipStrings(t *testing.T, zipPath string, files map[string]string) {
	t.Helper()
	raw := make(map[string][]byte, len(files))
	for name, content := range files {
		raw[name] = []byte(content)
	}
	writeZipFile(t, zipPath, raw)
}

func makeZipReader(t *testing.T, files map[string]string) *zip.Reader {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write([]byte(files[name])); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("open zip reader: %v", err)
	}
	return zr
}

func openZipReaderAt(t *testing.T, zipPath string) *zip.ReadCloser {
	t.Helper()
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("open zip %s: %v", zipPath, err)
	}
	return zr
}

func gbkBytes(t *testing.T, s string) []byte {
	t.Helper()
	out, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(s))
	if err != nil {
		t.Fatalf("encode GBK: %v", err)
	}
	return out
}

func newTestRepo(t *testing.T) *store.Repository {
	t.Helper()
	db, err := store.InitDB(filepath.Join(t.TempDir(), "reader_test.db"))
	if err != nil {
		t.Fatalf("init store DB: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql DB: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return store.NewRepository(db)
}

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

func TestHDXCanonicalNavURLNormalizationAndGB2312Asset(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "real_layout.hdx")
	gbkHTML := gbkBytes(t, `<html><head><meta http-equiv="Content-Type" content="text/html; charset=gb2312"></head><body><h1>中文标题</h1></body></html>`)
	writeZipFile(t, zipPath, map[string][]byte{
		"resources/navi.xml":            []byte(`<navi><topic id="1" txt="概述" url="dc/index_dc_v3.html"><topic id="2" txt="规格" url="dc/spec.html#sec1"/></topic></navi>`),
		"newnavi.xml":                   []byte(`<navi><topic id="9" txt="不应出现" url="other.html"/></navi>`),
		"resources/dc/index_dc_v3.html": gbkHTML,
		"resources/dc/spec.html":        []byte(`<html><body>spec</body></html>`),
		"dc/legacy.html":                []byte(`<html><body>legacy</body></html>`),
	})
	zr := openZipReaderAt(t, zipPath)
	defer zr.Close()

	toc, err := ParseTOCFromZip(&zr.Reader, "HDX")
	if err != nil {
		t.Fatalf("parse HDX TOC: %v", err)
	}
	if len(toc) != 1 {
		t.Fatalf("expected only resources/navi.xml nodes, got %+v", toc)
	}
	if toc[0].Title != "概述" || toc[0].URL != "resources/dc/index_dc_v3.html" {
		t.Fatalf("unexpected primary node: %+v", toc[0])
	}
	if len(toc[0].Children) != 1 || toc[0].Children[0].URL != "resources/dc/spec.html#sec1" {
		t.Fatalf("expected normalized child URL with fragment, got %+v", toc[0].Children)
	}

	// 兼容旧客户端：只传 dc/... 时通过 resources/ 回退命中同一资源。
	data, ct, err := readAssetFromZip(&zr.Reader, "dc/index_dc_v3.html")
	if err != nil {
		t.Fatalf("read GB2312 HTML via resources/ fallback: %v", err)
	}
	if ct != "text/html; charset=gb2312" {
		t.Fatalf("expected gb2312 Content-Type, got %q", ct)
	}
	if strings.Contains(strings.ToLower(ct), "utf-8") {
		t.Fatalf("gb2312 must not be overridden with utf-8: %q", ct)
	}
	if !bytes.Contains(data, gbkBytes(t, "中文标题")) {
		t.Fatalf("GBK asset bytes were altered")
	}

	_, ct, err = readAssetFromZip(&zr.Reader, "resources/dc/index_dc_v3.html")
	if err != nil || ct != "text/html; charset=gb2312" {
		t.Fatalf("direct GB2312 HTML read failed: ct=%q err=%v", ct, err)
	}
}

func TestHTMLContentTypeDetection(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"meta-gb2312", []byte(`<html><head><meta http-equiv="Content-Type" content="text/html; charset=gb2312"></head></html>`), "text/html; charset=gb2312"},
		{"meta-gbk", []byte(`<html><head><meta charset="gbk"></head></html>`), "text/html; charset=gbk"},
		{"utf8-no-meta", []byte(`<html><body>中文</body></html>`), "text/html; charset=utf-8"},
		{"unknown-encoding-no-meta", []byte{0xff, 0xfe, 0x00}, "text/html"},
	}
	for _, tc := range cases {
		if got := htmlContentType(tc.data); got != tc.want {
			t.Errorf("%s: htmlContentType = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestHDXNavXMLGBKCharset(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "gbk_nav.hdx")
	navGBK := gbkBytes(t, `<?xml version="1.0" encoding="gb2312"?><navi><topic id="1" txt="概述" url="dc/index.html"/></navi>`)
	writeZipFile(t, zipPath, map[string][]byte{
		"resources/navi.xml": navGBK,
	})
	zr := openZipReaderAt(t, zipPath)
	defer zr.Close()
	toc, err := ParseTOCFromZip(&zr.Reader, "HDX")
	if err != nil || len(toc) != 1 || toc[0].Title != "概述" || toc[0].URL != "resources/dc/index.html" {
		t.Fatalf("expected GB2312 nav XML decoded, got %+v err=%v", toc, err)
	}
}

func TestHDXMalformedNavErrorsAndFallsThrough(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "broken.hdx")
	writeZipFile(t, broken, map[string][]byte{
		"resources/navi.xml": []byte(`<navi><topic id="1" txt="坏" url="dc/a.html"`),
	})
	zr := openZipReaderAt(t, broken)
	defer zr.Close()
	if _, err := ParseTOCFromZip(&zr.Reader, "HDX"); err == nil {
		t.Fatal("expected error for malformed nav XML")
	}

	fallback := filepath.Join(dir, "fallback.hdx")
	writeZipFile(t, fallback, map[string][]byte{
		"resources/navi.xml": []byte(`<navi><topic id="1" txt="坏" url="dc/a.html"`),
		"newnavi.xml":        []byte(`<navi><topic id="2" txt="备用" url="pages/ok.html"/></navi>`),
	})
	zr2 := openZipReaderAt(t, fallback)
	defer zr2.Close()
	toc, err := ParseTOCFromZip(&zr2.Reader, "HDX")
	if err != nil || len(toc) != 1 || toc[0].Title != "备用" || toc[0].URL != "pages/ok.html" {
		t.Fatalf("expected fallback newnavi.xml TOC, got %+v err=%v", toc, err)
	}
}

func TestGBKEncodedZipEntryNames(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "gbk_names.hdx")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	addGBKEntry := func(name string, data []byte) {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate, NonUTF8: true}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = f.Close()
			t.Fatalf("create GBK zip entry %q: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			_ = f.Close()
			t.Fatalf("write GBK zip entry %q: %v", name, err)
		}
	}
	addGBKEntry("resources/navi.xml", []byte(`<navi><topic id="1" txt="中文" url="中文/index.html"/></navi>`))
	addGBKEntry(string(gbkBytes(t, "resources/中文/index.html")), []byte(`<html><body>ok</body></html>`))
	if err := zw.Close(); err != nil {
		_ = f.Close()
		t.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}

	zr := openZipReaderAt(t, zipPath)
	defer zr.Close()
	toc, err := ParseTOCFromZip(&zr.Reader, "HDX")
	if err != nil || len(toc) != 1 || toc[0].URL != "resources/中文/index.html" {
		t.Fatalf("expected GBK entry name decoded in TOC, got %+v err=%v", toc, err)
	}
	if _, _, err := readAssetFromZip(&zr.Reader, "中文/index.html"); err != nil {
		t.Fatalf("expected GBK entry name decoded in asset lookup: %v", err)
	}
}

func TestHWICSDocNavWithMapIncludesAndCycle(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "layout.hwics")
	writeZipStrings(t, zipPath, map[string]string{
		"resources/infocenter_service/metadata/topic_meta.xml": `<?xml version="1.0" encoding="UTF-8"?>
<topics>
  <topic id="t1" title="主题一"><content url="dc/t1.html"/></topic>
  <topic id="t2"><content url="dc/t2.html" title="主题二"/></topic>
</topics>`,
		"resources/infocenter_service/metadata/pid_meta.xml": `<?xml version="1.0" encoding="UTF-8"?>
<pids>
  <pid id="map_root" name="基础配置"/>
</pids>`,
		"resources/infocenter_service/metadata/docnav.xml": `<?xml version="1.0" encoding="UTF-8"?>
<docNav>
  <navItem id="root" value="产品文档">
    <docCategory id="cat1" value="配置指南">
      <doc id="map_root"/>
    </docCategory>
  </navItem>
</docNav>`,
		"resources/infocenter_service/map/map_root.xml":  `<map><topic id="t1"/><topic pid_id="map_child"/></map>`,
		"resources/infocenter_service/map/map_child.xml": `<map><topic pid_id="map_root"/><topic id="t2"/></map>`,
	})
	zr := openZipReaderAt(t, zipPath)
	defer zr.Close()
	toc, err := ParseTOCFromZip(&zr.Reader, "HWICS")
	if err != nil {
		t.Fatalf("parse HWICS TOC: %v", err)
	}
	if len(toc) != 1 || toc[0].Title != "产品文档" {
		t.Fatalf("unexpected HWICS top nodes: %+v", toc)
	}
	cats := toc[0].Children
	if len(cats) != 1 || cats[0].Title != "配置指南" {
		t.Fatalf("unexpected HWICS categories: %+v", cats)
	}
	docs := cats[0].Children
	if len(docs) != 1 || docs[0].Title != "基础配置" {
		t.Fatalf("unexpected HWICS docs: %+v", docs)
	}
	topics := docs[0].Children
	if len(topics) != 2 {
		t.Fatalf("expected 2 topics after include expansion and cycle guard, got %+v", topics)
	}
	if topics[0].Title != "主题一" || topics[0].URL != "resources/dc/t1.html" {
		t.Fatalf("unexpected first topic: %+v", topics[0])
	}
	if topics[1].Title != "主题二" || topics[1].URL != "resources/dc/t2.html" {
		t.Fatalf("unexpected second topic: %+v", topics[1])
	}
}

func TestHWICSMapFallbackWithoutDocNav(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "fallback.hwics")
	writeZipStrings(t, zipPath, map[string]string{
		"resources/infocenter_service/metadata/topic_meta.xml": `<topics><topic id="t1" title="主题一"><content url="dc/t1.html"/></topic></topics>`,
		"resources/infocenter_service/map/root.xml":            `<map><topic pid_id="child"/></map>`,
		"resources/infocenter_service/map/child.xml":           `<map><topic id="t1"/></map>`,
	})
	zr := openZipReaderAt(t, zipPath)
	defer zr.Close()
	toc, err := ParseTOCFromZip(&zr.Reader, "HWICS")
	if err != nil {
		t.Fatalf("parse HWICS fallback TOC: %v", err)
	}
	if len(toc) != 1 || toc[0].URL != "resources/dc/t1.html" || toc[0].Title != "主题一" {
		t.Fatalf("unexpected fallback TOC: %+v", toc)
	}
}

func TestReaderManagerConcurrentLRUAndCloseAll(t *testing.T) {
	repo := newTestRepo(t)
	dir := t.TempDir()
	const libCount = 20
	ids := make([]string, 0, libCount)
	for i := 0; i < libCount; i++ {
		id := fmt.Sprintf("lib-%02d", i)
		ids = append(ids, id)
		zipPath := filepath.Join(dir, id+".hdx")
		nav := fmt.Sprintf(`<navi><topic id="1" txt="文档%02d" url="dc/index.html"/></navi>`, i)
		writeZipFile(t, zipPath, map[string][]byte{
			"resources/navi.xml":      []byte(nav),
			"resources/dc/index.html": []byte(`<html><head><meta charset="gb2312"></head><body>中文</body></html>`),
		})
		lib := &store.LocalLibrary{
			ID:       id,
			FilePath: zipPath,
			FileName: filepath.Base(zipPath),
			Format:   "HDX",
			LibName:  "lib " + id,
			HomePage: `\resources\dc\index.html#top`,
		}
		if err := repo.UpsertLocalLibrary(lib); err != nil {
			t.Fatalf("upsert library %s: %v", id, err)
		}
	}

	m := NewReaderManager(repo)
	defer m.CloseAll()

	home, err := m.GetHomePage(ids[0])
	if err != nil || home != "resources/dc/index.html#top" {
		t.Fatalf("GetHomePage = %q, err=%v", home, err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for round := 0; round < 30; round++ {
				id := ids[(g*5+round*3)%libCount]
				toc, err := m.GetTOC(id)
				if err != nil {
					errCh <- fmt.Errorf("GetTOC(%s): %w", id, err)
					return
				}
				if len(toc) != 1 || toc[0].URL != "resources/dc/index.html" {
					errCh <- fmt.Errorf("GetTOC(%s) unexpected TOC: %+v", id, toc)
					return
				}
				data, ct, err := m.ReadAsset(id, "dc/index.html")
				if err != nil {
					errCh <- fmt.Errorf("ReadAsset(%s): %w", id, err)
					return
				}
				if len(data) == 0 || !strings.Contains(strings.ToLower(ct), "gb2312") {
					errCh <- fmt.Errorf("ReadAsset(%s) unexpected: len=%d ct=%q", id, len(data), ct)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	m.mu.Lock()
	poolLen := len(m.entries)
	lruLen := m.lru.Len()
	m.mu.Unlock()
	if poolLen > maxPoolSize || lruLen > maxPoolSize {
		t.Fatalf("LRU pool exceeds limit: entries=%d lru=%d", poolLen, lruLen)
	}
	if poolLen >= libCount {
		t.Fatalf("expected LRU evictions with %d libraries, pool still has %d entries", libCount, poolLen)
	}

	// CloseAll 时仍有读者持有句柄：不能提前关闭 ZIP，必须等到 releaseZip。
	active, err := m.acquireZip(ids[0], filepath.Join(dir, ids[0]+".hdx"))
	if err != nil {
		t.Fatalf("acquireZip active: %v", err)
	}
	m.CloseAll()
	if !active.evicted {
		t.Fatal("CloseAll must mark the pool entry evicted")
	}
	if active.closed {
		t.Fatal("CloseAll must not close a ZIP that is still referenced")
	}
	m.releaseZip(active)
	if !active.closed {
		t.Fatal("releaseZip must close an evicted ZIP when refs reach zero")
	}
	m.mu.Lock()
	if len(m.entries) != 0 || m.lru.Len() != 0 {
		entriesLeft, lruLeft := len(m.entries), m.lru.Len()
		m.mu.Unlock()
		t.Fatalf("CloseAll left pool state: entries=%d lru=%d", entriesLeft, lruLeft)
	}
	m.mu.Unlock()

	if _, err := m.GetTOC(ids[1]); err != nil {
		t.Fatalf("GetTOC after CloseAll: %v", err)
	}
	m.CloseAll()
}

func TestReaderManagerPathChangeDelaysClose(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "one.hdx")
	p2 := filepath.Join(dir, "two.hdx")
	writeZipFile(t, p1, map[string][]byte{"resources/navi.xml": []byte(`<navi><topic id="1" txt="一" url="dc/a.html"/></navi>`)})
	writeZipFile(t, p2, map[string][]byte{"resources/navi.xml": []byte(`<navi><topic id="2" txt="二" url="dc/b.html"/></navi>`)})

	m := NewReaderManager(nil)
	oldEntry, err := m.acquireZip("lib", p1)
	if err != nil {
		t.Fatalf("acquire old: %v", err)
	}
	newEntry, err := m.acquireZip("lib", p2)
	if err != nil {
		t.Fatalf("acquire new: %v", err)
	}
	if newEntry == oldEntry {
		t.Fatal("path change must create a new pool entry")
	}
	if !oldEntry.evicted {
		t.Fatal("old entry must be marked evicted on path change")
	}
	if oldEntry.closed {
		t.Fatal("old entry must stay open while referenced")
	}
	m.releaseZip(oldEntry)
	if !oldEntry.closed {
		t.Fatal("old entry must close after its last reference is released")
	}
	m.releaseZip(newEntry)
	m.CloseAll()
	if !newEntry.closed {
		t.Fatal("CloseAll must close an unreferenced pool entry")
	}
}

func TestDiffTOCDuplicateSiblingTitles(t *testing.T) {
	oldTOC := []TOCNode{
		{Title: "章节", URL: "a.html"},
		{Title: "章节", URL: "b.html"},
	}
	newTOC := []TOCNode{
		{Title: "章节", URL: "a.html"},
		{Title: "章节", URL: "b.html"},
		{Title: "章节", URL: "c.html"},
	}
	diff := DiffTOC(oldTOC, newTOC)
	if len(diff.Added) != 1 || len(diff.Removed) != 0 || len(diff.Modified) != 0 {
		t.Fatalf("unexpected duplicate-title diff: %+v", diff)
	}
	if diff.Added[0].Path != "章节" || diff.Added[0].NewURL != "c.html" {
		t.Fatalf("unexpected added entry: %+v", diff.Added[0])
	}
}

func TestDiffTOCDeterministicOrder(t *testing.T) {
	oldTOC := []TOCNode{
		{ID: "a", Title: "A", URL: "a.html", Children: []TOCNode{
			{ID: "a1", Title: "A1", URL: "a1.html"},
			{ID: "a2", Title: "A2", URL: "a2.html"},
		}},
		{ID: "b", Title: "B", URL: "b.html"},
		{ID: "c", Title: "C", URL: "c.html"},
	}
	newTOC := []TOCNode{
		{ID: "a", Title: "A", URL: "a.html", Children: []TOCNode{
			{ID: "a1", Title: "A1", URL: "a1_v2.html"},
			{ID: "a3", Title: "A3", URL: "a3.html"},
		}},
		{ID: "b", Title: "B", URL: "b.html"},
		{ID: "d", Title: "D", URL: "d.html"},
	}
	wantAdded := []DiffEntry{
		{Path: "A / A3", Title: "A3", NewURL: "a3.html"},
		{Path: "D", Title: "D", NewURL: "d.html"},
	}
	wantRemoved := []DiffEntry{
		{Path: "A / A2", Title: "A2", OldURL: "a2.html"},
		{Path: "C", Title: "C", OldURL: "c.html"},
	}
	wantModified := []DiffEntry{
		{Path: "A / A1", Title: "A1", OldURL: "a1.html", NewURL: "a1_v2.html"},
	}
	first := DiffTOC(oldTOC, newTOC)
	if !reflect.DeepEqual(first.Added, wantAdded) || !reflect.DeepEqual(first.Removed, wantRemoved) || !reflect.DeepEqual(first.Modified, wantModified) {
		t.Fatalf("unexpected diff order: %+v", first)
	}
	for i := 0; i < 25; i++ {
		got := DiffTOC(oldTOC, newTOC)
		if !reflect.DeepEqual(got, first) {
			t.Fatalf("non-deterministic diff at iteration %d: %+v", i, got)
		}
	}
}

func TestDiffTOCWithZipsContentOnlyChange(t *testing.T) {
	oldZip := makeZipReader(t, map[string]string{
		"resources/index.html": "<html><body>旧内容</body></html>",
		"resources/same.html":  "<html><body>same</body></html>",
	})
	newZip := makeZipReader(t, map[string]string{
		"resources/index.html": "<html><body>新内容</body></html>",
		"resources/same.html":  "<html><body>same</body></html>",
	})
	oldTOC := []TOCNode{
		{Title: "首页", URL: "resources/index.html"},
		{Title: "不变", URL: "resources/same.html"},
	}
	newTOC := []TOCNode{
		{Title: "首页", URL: "resources/index.html"},
		{Title: "不变", URL: "resources/same.html"},
	}
	if diff := DiffTOC(oldTOC, newTOC); len(diff.Added) != 0 || len(diff.Removed) != 0 || len(diff.Modified) != 0 {
		t.Fatalf("DiffTOC without zips should not report content changes: %+v", diff)
	}
	diff := DiffTOCWithZips(oldTOC, newTOC, oldZip, newZip)
	if len(diff.Added) != 0 || len(diff.Removed) != 0 || len(diff.Modified) != 1 {
		t.Fatalf("unexpected content-only diff: %+v", diff)
	}
	mod := diff.Modified[0]
	if mod.Path != "首页" || mod.OldURL != "resources/index.html" || mod.NewURL != "resources/index.html" {
		t.Fatalf("unexpected modified entry: %+v", mod)
	}
}

func TestDiffLibrariesContentOnlyChange(t *testing.T) {
	repo := newTestRepo(t)
	dir := t.TempDir()
	makeLib := func(id, zipName, body string) {
		p := filepath.Join(dir, zipName)
		writeZipFile(t, p, map[string][]byte{
			"resources/navi.xml":      []byte(`<navi><topic id="1" txt="首页" url="dc/index.html"/></navi>`),
			"resources/dc/index.html": []byte(body),
		})
		if err := repo.UpsertLocalLibrary(&store.LocalLibrary{
			ID:       id,
			FilePath: p,
			FileName: zipName,
			Format:   "HDX",
			LibName:  id,
		}); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}
	makeLib("diff-a", "a.hdx", `<html><head><meta charset="utf-8"></head><body>旧内容</body></html>`)
	makeLib("diff-b", "b.hdx", `<html><head><meta charset="utf-8"></head><body>新内容</body></html>`)

	m := NewReaderManager(repo)
	defer m.CloseAll()
	diff, err := m.DiffLibraries("diff-a", "diff-b")
	if err != nil {
		t.Fatalf("DiffLibraries: %v", err)
	}
	if len(diff.Added) != 0 || len(diff.Removed) != 0 || len(diff.Modified) != 1 {
		t.Fatalf("unexpected library diff: %+v", diff)
	}
	mod := diff.Modified[0]
	if mod.Path != "首页" || mod.OldURL != "resources/dc/index.html" || mod.NewURL != "resources/dc/index.html" {
		t.Fatalf("unexpected modified entry: %+v", mod)
	}
	if _, err := m.DiffLibraries("diff-a", "missing"); err == nil {
		t.Fatal("expected error for missing library")
	}
}
