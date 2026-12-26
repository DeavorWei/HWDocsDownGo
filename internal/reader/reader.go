package reader

import (
	"archive/zip"
	"bytes"
	"container/list"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"go.uber.org/zap"
	"golang.org/x/text/encoding/simplifiedchinese"
	"gorm.io/gorm"

	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
)

const (
	maxPoolSize          = 16
	maxAssetBytes        = 20 * 1024 * 1024 // 20MB 单资源读取上限
	maxTOCXMLBytes       = 10 * 1024 * 1024
	maxHWICSIncludeDepth = 5      // 对齐 ICSLite SaxParserPid.parseRefPid: times+1 > 5
	maxHWICSTOCNodes     = 100000 // 防恶意菱形 DAG map 包含导致内存/CPU 爆炸

	hwicsMetaPath    = "resources/infocenter_service/metadata/topic_meta.xml"
	hwicsPidMetaPath = "resources/infocenter_service/metadata/pid_meta.xml"
	hwicsMetadataDir = "resources/infocenter_service/metadata/"
	hwicsMapDir      = "resources/infocenter_service/map/"
)

var (
	htmlCharsetRe = regexp.MustCompile(`(?i)charset\s*=\s*["']?([a-zA-Z0-9_-]+)`)
	xmlEncodingRe = regexp.MustCompile(`(?i)encoding\s*=\s*["'][^"']+["']`)

	// errAssetNotFound 标识包内不存在目标资源，用于与读取失败/文档包损坏区分日志级别
	errAssetNotFound = errors.New("包内未找到资源")
)

// TOCNode 标准化离线文档目录节点
type TOCNode struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	URL      string    `json:"url"`
	Children []TOCNode `json:"children,omitempty"`
}

type poolEntry struct {
	libID   string
	path    string
	zr      *zip.ReadCloser
	refs    int
	evicted bool
	closed  bool
}

// ReaderManager 有界 LRU 16 句柄 .hdx/.hwics 离线阅读管理器
type ReaderManager struct {
	repo    *store.Repository
	mu      sync.Mutex
	entries map[string]*list.Element
	lru     *list.List
}

func NewReaderManager(repo *store.Repository) *ReaderManager {
	return &ReaderManager{
		repo:    repo,
		entries: make(map[string]*list.Element),
		lru:     list.New(),
	}
}

// acquireZip 获取 ZIP 句柄并增加引用计数；调用方必须配对调用 releaseZip。
func (m *ReaderManager) acquireZip(libID, filePath string) (*poolEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if elem, ok := m.entries[libID]; ok {
		entry := elem.Value.(*poolEntry)
		if entry.path == filePath {
			entry.refs++
			m.lru.MoveToFront(elem)
			return entry, nil
		}
		// 同一文档库的文件路径发生变化：淘汰旧句柄，等待所有读者释放后关闭。
		entry.evicted = true
		m.lru.Remove(elem)
		delete(m.entries, libID)
		if entry.refs <= 0 {
			m.closeEntryLocked(entry)
		}
	}

	zr, err := zip.OpenReader(filePath)
	if err != nil {
		logger.Error("离线阅读器打开文档包 ZIP 失败", zap.String("libId", libID), zap.String("fileName", filepath.Base(filePath)), zap.Error(err))
		return nil, fmt.Errorf("打开文档包失败: %w", err)
	}

	if m.lru.Len() >= maxPoolSize {
		if oldest := m.lru.Back(); oldest != nil {
			oe := oldest.Value.(*poolEntry)
			oe.evicted = true
			m.lru.Remove(oldest)
			delete(m.entries, oe.libID)
			if oe.refs <= 0 {
				m.closeEntryLocked(oe)
			}
			logger.Debug("离线阅读器 LRU 句柄池淘汰最久未用文档包", zap.String("evictedLibId", oe.libID))
		}
	}

	entry := &poolEntry{libID: libID, path: filePath, zr: zr, refs: 1}
	elem := m.lru.PushFront(entry)
	m.entries[libID] = elem
	logger.Debug("离线阅读器打开并缓存文档包句柄",
		zap.String("libId", libID), zap.String("fileName", filepath.Base(filePath)), zap.Int("poolSize", m.lru.Len()))
	return entry, nil
}

// releaseZip 释放一次引用；被淘汰的句柄在最后一个引用释放时关闭。
func (m *ReaderManager) releaseZip(entry *poolEntry) {
	if entry == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry.refs > 0 {
		entry.refs--
	}
	if entry.refs == 0 && entry.evicted {
		m.closeEntryLocked(entry)
	}
}

func (m *ReaderManager) closeEntryLocked(entry *poolEntry) {
	if entry == nil || entry.closed {
		return
	}
	entry.closed = true
	if err := entry.zr.Close(); err != nil {
		logger.Warn("离线阅读器关闭文档包句柄失败",
			zap.String("libId", entry.libID), zap.String("fileName", filepath.Base(entry.path)), zap.Error(err))
	}
}

// CloseAll 停机时释放全部已打开的 ZIP 句柄；仍被读取中的句柄延迟到释放时关闭。
func (m *ReaderManager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	closed := 0
	pendingRelease := 0
	for elem := m.lru.Front(); elem != nil; elem = elem.Next() {
		entry := elem.Value.(*poolEntry)
		entry.evicted = true
		if entry.refs <= 0 {
			if !entry.closed {
				closed++
			}
			m.closeEntryLocked(entry)
		} else {
			pendingRelease++
		}
	}
	m.lru.Init()
	m.entries = make(map[string]*list.Element)
	logger.Info("离线阅读器关闭全部文档包句柄",
		zap.Int("closedCount", closed), zap.Int("pendingReleaseCount", pendingRelease))
}

// logLibraryLookupFailure 区分“文档库不存在”（用户输入问题）与“数据库查询失败”（系统错误）
func logLibraryLookupFailure(side, libID string, err error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		logger.Warn("离线阅读器未找到文档库", zap.String("side", side), zap.String("libId", libID), zap.Error(err))
		return
	}
	logger.Error("离线阅读器查询文档库失败", zap.String("side", side), zap.String("libId", libID), zap.Error(err))
}

func (m *ReaderManager) resolveLibrary(libID string) (*store.LocalLibrary, *poolEntry, error) {
	if m.repo == nil {
		logger.Error("离线阅读器访问失败: 仓库未初始化", zap.String("side", "resolve"), zap.String("libId", libID))
		return nil, nil, fmt.Errorf("仓库未初始化")
	}
	lib, err := m.repo.GetLocalLibraryByID(libID)
	if err != nil {
		logLibraryLookupFailure("resolve", libID, err)
		return nil, nil, fmt.Errorf("未找到文档库: %s", libID)
	}
	entry, err := m.acquireZip(libID, lib.FilePath)
	if err != nil {
		return nil, nil, err
	}
	return lib, entry, nil
}

// GetHomePage 返回规范化后的文档库主页路径。
func (m *ReaderManager) GetHomePage(libID string) (string, error) {
	if m.repo == nil {
		logger.Error("离线阅读器读取主页失败: 仓库未初始化", zap.String("side", "homepage"), zap.String("libId", libID))
		return "", fmt.Errorf("仓库未初始化")
	}
	lib, err := m.repo.GetLocalLibraryByID(libID)
	if err != nil {
		logLibraryLookupFailure("homepage", libID, err)
		return "", fmt.Errorf("未找到文档库: %s", libID)
	}
	return normalizeTOCURL(lib.HomePage, ""), nil
}

// GetTOC 解析 HDX (resources/navi.xml / newnavi.xml / nav/*.xml / nav.xml / toc.xml) 或 HWICS (docnav / map) 目录树
func (m *ReaderManager) GetTOC(libID string) ([]TOCNode, error) {
	lib, entry, err := m.resolveLibrary(libID)
	if err != nil {
		return nil, err
	}
	defer m.releaseZip(entry)
	nodes, err := ParseTOCFromZip(&entry.zr.Reader, lib.Format)
	if err != nil {
		logger.Warn("离线阅读器解析目录树失败", zap.String("libId", libID), zap.String("format", lib.Format), zap.Error(err))
		return nil, err
	}
	logger.Debug("离线阅读器解析目录树成功", zap.String("libId", libID), zap.String("format", lib.Format), zap.Int("topNodes", len(nodes)))
	return nodes, nil
}

// ParseTOCFromZip 直接从 zip.Reader 提取目录树（便于单元测试）
func ParseTOCFromZip(zr *zip.Reader, format string) ([]TOCNode, error) {
	if zr == nil {
		return nil, fmt.Errorf("文档包为空")
	}
	if strings.EqualFold(format, "HWICS") {
		return parseHWICSTOC(zr)
	}
	return parseHDXTOC(zr)
}

type namedZipFile struct {
	f    *zip.File
	name string
	low  string
}

func isPureASCIIBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func normalizedZipEntryName(f *zip.File) string {
	if f == nil {
		return ""
	}
	raw := f.Name
	name := raw
	if raw != "" && !isPureASCIIBytes(raw) {
		// 对齐 downloader：未置 ZIP UTF-8 标志位 (Flags & 0x800) 且非纯 ASCII 时优先按 GBK 解码，
		// 避免 0xC2 0x80 等碰巧符合 UTF-8 规则的 GBK 字节序列误判；若显式带 UTF-8 标志位则保持 UTF-8。
		utf8FlagSet := (f.Flags&0x800) != 0 && !f.NonUTF8
		if !utf8FlagSet || !utf8.ValidString(raw) {
			if decoded := decodeGBKBytes([]byte(raw)); decoded != "" {
				name = decoded
			}
		}
	}
	name = strings.ReplaceAll(name, "\\", "/")
	name = strings.TrimPrefix(name, "/")
	return name
}

func decodeGBKBytes(data []byte) string {
	if out, err := simplifiedchinese.GBK.NewDecoder().Bytes(data); err == nil {
		return string(out)
	}
	if out, err := simplifiedchinese.GB18030.NewDecoder().Bytes(data); err == nil {
		return string(out)
	}
	return ""
}

func collectNamedZipFiles(zr *zip.Reader) []namedZipFile {
	entries := make([]namedZipFile, 0, len(zr.File))
	for _, f := range zr.File {
		name := normalizedZipEntryName(f)
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		entries = append(entries, namedZipFile{f: f, name: name, low: strings.ToLower(name)})
	}
	return entries
}

func readZipEntryBytes(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("文件 %s 超出 %d 字节安全上限", f.Name, limit)
	}
	return data, nil
}

func newXMLDecoder(data []byte) *xml.Decoder {
	if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		data = data[3:]
	}
	// 未声明编码且不是合法 UTF-8 的 XML，按 GB18030 兜底解码。
	if !utf8.Valid(data) && !xmlEncodingRe.Match(data) {
		if out, err := simplifiedchinese.GB18030.NewDecoder().Bytes(data); err == nil {
			data = out
		}
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(strings.TrimSpace(charset)) {
		case "", "utf-8", "utf8", "us-ascii", "ascii":
			return input, nil
		case "gb2312", "gbk", "gb18030", "x-gbk", "cp936", "ms936", "gb_2312-80":
			return simplifiedchinese.GB18030.NewDecoder().Reader(input), nil
		default:
			return nil, fmt.Errorf("不支持的 XML 字符集: %s", charset)
		}
	}
	return dec
}

// normalizeTOCURL 将导航中的相对地址归一化为包内可用的相对路径，保留 #fragment。
func normalizeTOCURL(rawURL, baseDir string) string {
	u := strings.TrimSpace(strings.ReplaceAll(rawURL, "\\", "/"))
	if u == "" {
		return ""
	}
	lower := strings.ToLower(u)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(u, "//") {
		return u
	}
	fragment := ""
	if i := strings.Index(u, "#"); i >= 0 {
		fragment = u[i:]
		u = u[:i]
	}
	if u == "" {
		return fragment
	}
	u = strings.TrimPrefix(u, "/")
	baseDir = strings.Trim(strings.ReplaceAll(baseDir, "\\", "/"), "/")
	if baseDir != "" && !strings.HasPrefix(strings.ToLower(u), strings.ToLower(baseDir)+"/") {
		u = baseDir + "/" + u
	}
	clean := strings.TrimPrefix(path.Clean(u), "/")
	return clean + fragment
}

type xmlTopic struct {
	ID       string     `xml:"id,attr"`
	Txt      string     `xml:"txt,attr"`
	Text     string     `xml:"text,attr"`
	Name     string     `xml:"name,attr"`
	Title    string     `xml:"title,attr"`
	URL      string     `xml:"url,attr"`
	Href     string     `xml:"href,attr"`
	Children []xmlTopic `xml:",any"`
}

func convertXMLTopic(t xmlTopic, baseDir string) (TOCNode, bool) {
	title := firstNonEmpty(t.Txt, t.Text, t.Title, t.Name)
	href := normalizeTOCURL(firstNonEmpty(t.URL, t.Href), baseDir)
	var children []TOCNode
	for _, c := range t.Children {
		if cn, ok := convertXMLTopic(c, baseDir); ok {
			children = append(children, cn)
		}
	}
	if title == "" && href == "" && len(children) == 0 {
		return TOCNode{}, false
	}
	if title == "" && len(children) > 0 {
		// 包装节点穿透
		return TOCNode{ID: t.ID, Children: children}, true
	}
	return TOCNode{
		ID:       t.ID,
		Title:    title,
		URL:      href,
		Children: children,
	}, true
}

func parseXMLTopicsWithBase(data []byte, baseDir string) ([]TOCNode, error) {
	var root struct {
		XMLName xml.Name
		Items   []xmlTopic `xml:",any"`
	}
	if err := newXMLDecoder(data).Decode(&root); err != nil {
		return nil, err
	}
	var nodes []TOCNode
	for _, it := range root.Items {
		if n, ok := convertXMLTopic(it, baseDir); ok {
			if n.Title == "" && n.URL == "" {
				nodes = append(nodes, n.Children...)
			} else {
				nodes = append(nodes, n)
			}
		}
	}
	return nodes, nil
}

func parseXMLTopics(data []byte) []TOCNode {
	nodes, _ := parseXMLTopicsWithBase(data, "")
	return nodes
}

func parseHDXTOC(zr *zip.Reader) ([]TOCNode, error) {
	entries := collectNamedZipFiles(zr)
	used := make(map[*zip.File]bool, len(entries))
	var errs []string

	// 主候选按优先级逐个尝试，任一成功立即返回，不拼接其它 XML。
	canonical := []string{"resources/navi.xml", "newnavi.xml", "nav.xml", "documents.xml", "toc.xml"}
	for _, want := range canonical {
		for _, e := range entries {
			if used[e.f] || e.low != want {
				continue
			}
			used[e.f] = true
			nodes, err := parseHDXNavFile(e)
			if err == nil {
				return nodes, nil
			}
			errs = append(errs, e.name+": "+err.Error())
			break
		}
	}

	var navGroup []namedZipFile
	for _, e := range entries {
		if used[e.f] {
			continue
		}
		if strings.HasPrefix(e.low, "nav/") && strings.HasSuffix(e.low, ".xml") {
			navGroup = append(navGroup, e)
			used[e.f] = true
		}
	}
	sort.SliceStable(navGroup, func(i, j int) bool { return navGroup[i].low < navGroup[j].low })
	if len(navGroup) > 0 {
		var nodes []TOCNode
		ok := false
		for _, e := range navGroup {
			ns, err := parseHDXNavFile(e)
			if err != nil {
				errs = append(errs, e.name+": "+err.Error())
				continue
			}
			ok = true
			nodes = append(nodes, ns...)
		}
		if ok {
			return nodes, nil
		}
	}

	var fallback []namedZipFile
	for _, e := range entries {
		if used[e.f] || !strings.HasSuffix(e.low, ".xml") {
			continue
		}
		if strings.Contains(e.low, "navi") || strings.Contains(e.low, "toc") {
			fallback = append(fallback, e)
			used[e.f] = true
		}
	}
	sort.SliceStable(fallback, func(i, j int) bool { return fallback[i].low < fallback[j].low })
	if len(fallback) > 0 {
		var nodes []TOCNode
		ok := false
		for _, e := range fallback {
			ns, err := parseHDXNavFile(e)
			if err != nil {
				errs = append(errs, e.name+": "+err.Error())
				continue
			}
			ok = true
			nodes = append(nodes, ns...)
		}
		if ok {
			return nodes, nil
		}
	}

	if len(errs) > 0 {
		return nil, fmt.Errorf("解析 HDX 目录 XML 失败: %s", strings.Join(errs, "; "))
	}
	return nil, fmt.Errorf("HDX 文档包中未找到目录文件")
}

func parseHDXNavFile(e namedZipFile) ([]TOCNode, error) {
	data, err := readZipEntryBytes(e.f, maxTOCXMLBytes)
	if err != nil {
		return nil, err
	}
	baseDir := path.Dir(e.name)
	if baseDir == "." || baseDir == "/" {
		baseDir = ""
	}
	return parseXMLTopicsWithBase(data, baseDir)
}

type xmlElem struct {
	name     string
	attrs    map[string]string
	children []*xmlElem
	text     string
}

func parseXMLTree(data []byte) (*xmlElem, error) {
	dec := newXMLDecoder(data)
	var stack []*xmlElem
	var root *xmlElem
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			el := &xmlElem{name: t.Name.Local, attrs: make(map[string]string, len(t.Attr))}
			for _, a := range t.Attr {
				key := strings.ToLower(a.Name.Local)
				if _, exists := el.attrs[key]; !exists {
					el.attrs[key] = a.Value
				}
			}
			if len(stack) > 0 {
				stack[len(stack)-1].children = append(stack[len(stack)-1].children, el)
			} else if root == nil {
				root = el
			}
			stack = append(stack, el)
		case xml.EndElement:
			_ = t
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text += string(t)
			}
		}
	}
	if root == nil {
		return nil, fmt.Errorf("XML 内容为空")
	}
	return root, nil
}

func elemAttr(el *xmlElem, keys ...string) string {
	if el == nil {
		return ""
	}
	for _, k := range keys {
		if v := strings.TrimSpace(el.attrs[k]); v != "" {
			return v
		}
	}
	return ""
}

func elementTitle(el *xmlElem) string {
	if el == nil {
		return ""
	}
	if v := elemAttr(el, "title", "name", "value", "txt", "text", "label", "caption", "displayname"); v != "" {
		return v
	}
	if len(el.children) == 0 {
		return strings.TrimSpace(el.text)
	}
	return ""
}

type hwicsTopicMeta struct {
	URL   string
	Title string
}

type hwicsPidMeta struct {
	ID   string
	Name string
	Tags map[string]bool
}

type hwicsContext struct {
	files      map[string]*zip.File
	meta       map[string]hwicsTopicMeta
	pids       map[string]hwicsPidMeta
	pidOrder   []string
	nodeBudget int
}

func newHWICSContext(entries []namedZipFile) *hwicsContext {
	c := &hwicsContext{
		files:      make(map[string]*zip.File, len(entries)),
		meta:       make(map[string]hwicsTopicMeta),
		pids:       make(map[string]hwicsPidMeta),
		nodeBudget: maxHWICSTOCNodes,
	}
	for _, e := range entries {
		if _, exists := c.files[e.low]; !exists {
			c.files[e.low] = e.f
		}
	}
	return c
}

func (c *hwicsContext) loadPidMeta() {
	f, ok := c.files[hwicsPidMetaPath]
	if !ok {
		return
	}
	data, err := readZipEntryBytes(f, maxTOCXMLBytes)
	if err != nil {
		logger.Warn("读取 HWICS pid_meta.xml 失败，动态目录节点可能不完整",
			zap.String("entry", hwicsPidMetaPath), zap.Error(err))
		return
	}
	root, err := parseXMLTree(data)
	if err != nil {
		logger.Warn("解析 HWICS pid_meta.xml 失败，动态目录节点可能不完整",
			zap.String("entry", hwicsPidMetaPath), zap.Error(err))
		return
	}
	var walk func(*xmlElem)
	walk = func(el *xmlElem) {
		if strings.ToLower(el.name) == "pid" {
			id := elemAttr(el, "id", "pid", "pid_id")
			if id != "" {
				name := elemAttr(el, "name", "title", "value", "displayname")
				tags := make(map[string]bool)
				// 递归收集 <pid> 下直接子节点与 <tags><tag metanameid="..." valueid="..."/></tags> 嵌套标签
				var collectTags func(*xmlElem)
				collectTags = func(node *xmlElem) {
					for _, ch := range node.children {
						for _, attrKey := range []string{"valueid", "metavalueid", "id", "value"} {
							if tv := elemAttr(ch, attrKey); tv != "" {
								tags[tv] = true
							}
						}
						if txt := strings.TrimSpace(ch.text); txt != "" {
							tags[txt] = true
						}
						collectTags(ch)
					}
				}
				collectTags(el)
				if _, exists := c.pids[id]; !exists {
					c.pidOrder = append(c.pidOrder, id)
				}
				c.pids[id] = hwicsPidMeta{ID: id, Name: name, Tags: tags}
			}
			return
		}
		for _, ch := range el.children {
			walk(ch)
		}
	}
	walk(root)
}

func (c *hwicsContext) loadTopicMeta() {
	f, ok := c.files[hwicsMetaPath]
	if !ok {
		return
	}
	data, err := readZipEntryBytes(f, maxTOCXMLBytes)
	if err != nil {
		logger.Warn("读取 HWICS topic_meta.xml 失败，目录标题/链接可能不完整",
			zap.String("entry", hwicsMetaPath), zap.Error(err))
		return
	}
	root, err := parseXMLTree(data)
	if err != nil {
		logger.Warn("解析 HWICS topic_meta.xml 失败，目录标题/链接可能不完整",
			zap.String("entry", hwicsMetaPath), zap.Error(err))
		return
	}
	c.meta = parseHWICSTopicMeta(root)
}

func parseHWICSTopicMeta(root *xmlElem) map[string]hwicsTopicMeta {
	meta := make(map[string]hwicsTopicMeta)
	var walk func(*xmlElem)
	walk = func(el *xmlElem) {
		name := strings.ToLower(el.name)
		if name == "topic" {
			id := elemAttr(el, "id", "topic_id", "topicid")
			if id != "" {
				m := meta[id]
				if m.Title == "" {
					m.Title = elementTitle(el)
				}
				if m.URL == "" {
					m.URL = elemAttr(el, "url", "href")
				}
				for _, ch := range el.children {
					if strings.ToLower(ch.name) != "content" {
						continue
					}
					if m.URL == "" {
						m.URL = elemAttr(ch, "url", "href")
					}
					if m.Title == "" {
						m.Title = elementTitle(ch)
					}
					if m.URL != "" {
						break
					}
				}
				meta[id] = m
			}
		}
		if name == "content" {
			id := elemAttr(el, "id", "topic_id", "topicid")
			url := elemAttr(el, "url", "href")
			if id != "" && url != "" {
				m := meta[id]
				if m.URL == "" {
					m.URL = url
				}
				if m.Title == "" {
					m.Title = elementTitle(el)
				}
				meta[id] = m
			}
		}
		for _, ch := range el.children {
			walk(ch)
		}
	}
	if root != nil {
		walk(root)
	}
	return meta
}

func (c *hwicsContext) mapFileFor(ref string) (*zip.File, string, bool) {
	ref = strings.TrimSpace(strings.ReplaceAll(ref, "\\", "/"))
	ref = strings.TrimPrefix(ref, "/")
	if ref == "" {
		return nil, "", false
	}
	lower := strings.ToLower(ref)
	var candidates []string
	if strings.HasSuffix(lower, ".xml") {
		candidates = append(candidates, lower)
		if !strings.Contains(lower, "/") {
			candidates = append(candidates, hwicsMapDir+lower)
		}
	} else if strings.Contains(lower, "/") {
		candidates = append(candidates, lower+".xml", hwicsMapDir+lower+".xml")
	} else {
		candidates = append(candidates, hwicsMapDir+lower+".xml")
	}
	for _, cand := range candidates {
		if f, ok := c.files[cand]; ok {
			return f, cand, true
		}
	}
	return nil, "", false
}

func (c *hwicsContext) resolveMapRef(ref string, visited map[string]bool, depth int) ([]TOCNode, bool) {
	if depth > maxHWICSIncludeDepth || c.nodeBudget <= 0 {
		return nil, false
	}
	f, key, ok := c.mapFileFor(ref)
	if !ok {
		return nil, false
	}
	return c.expandMapFile(f, key, visited, depth), true
}

func (c *hwicsContext) expandMapFile(f *zip.File, key string, visited map[string]bool, depth int) []TOCNode {
	if depth > maxHWICSIncludeDepth || c.nodeBudget <= 0 || visited[key] {
		return nil
	}
	visited[key] = true
	defer delete(visited, key)
	data, err := readZipEntryBytes(f, maxTOCXMLBytes)
	if err != nil {
		logger.Warn("读取 HWICS 目录 map 文件失败，已跳过该节点", zap.String("entry", key), zap.Error(err))
		return nil
	}
	root, err := parseXMLTree(data)
	if err != nil {
		logger.Warn("解析 HWICS 目录 map XML 失败，已跳过该节点", zap.String("entry", key), zap.Error(err))
		return nil
	}
	return c.expandMapElement(root, visited, depth)
}

func (c *hwicsContext) normalizeAssetURL(raw string) string {
	return normalizeTOCURL(raw, "resources")
}

func (c *hwicsContext) expandMapElement(el *xmlElem, visited map[string]bool, depth int) []TOCNode {
	if el == nil || c.nodeBudget <= 0 {
		return nil
	}
	if ref := elemAttr(el, "pid_id", "pidid"); ref != "" {
		if nodes, ok := c.resolveInclude(ref, el, visited, depth+1); ok {
			return nodes
		}
	}
	title := elementTitle(el)
	id := elemAttr(el, "id", "topic_id", "topicid")
	url := elemAttr(el, "url", "href")
	if id != "" {
		if m, ok := c.meta[id]; ok {
			if url == "" {
				url = m.URL
			}
			if title == "" {
				title = m.Title
			}
		}
	}
	var children []TOCNode
	for _, ch := range el.children {
		if c.nodeBudget <= 0 {
			break
		}
		children = append(children, c.expandMapElement(ch, visited, depth)...)
	}
	if url == "" && title == "" {
		return children
	}
	if title == "" {
		title = firstNonEmpty(id, url)
	}
	if url != "" {
		url = c.normalizeAssetURL(url)
	}
	c.nodeBudget--
	return []TOCNode{{ID: id, Title: title, URL: url, Children: children}}
}

func (c *hwicsContext) resolveInclude(ref string, el *xmlElem, visited map[string]bool, depth int) ([]TOCNode, bool) {
	if depth > maxHWICSIncludeDepth || c.nodeBudget <= 0 {
		return nil, false
	}
	if nodes, ok := c.resolveMapRef(ref, visited, depth); ok {
		return nodes, true
	}
	if m, ok := c.meta[ref]; ok {
		title := elementTitle(el)
		if title == "" {
			title = m.Title
		}
		if title == "" {
			title = ref
		}
		c.nodeBudget--
		return []TOCNode{{ID: ref, Title: title, URL: c.normalizeAssetURL(m.URL)}}, true
	}
	return nil, false
}

func pidMatchesIncludeExpr(tags map[string]bool, expr string) bool {
	if len(tags) == 0 {
		return false
	}
	groups := strings.Split(expr, ";")
	hasGroup := false
	for _, g := range groups {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		hasGroup = true
		matchedGroup := false
		for _, val := range strings.Split(g, ",") {
			val = strings.TrimSpace(val)
			if val != "" && tags[val] {
				matchedGroup = true
				break
			}
		}
		if !matchedGroup {
			return false
		}
	}
	return hasGroup
}

func (c *hwicsContext) expandDocNavElement(el *xmlElem, visited map[string]bool) []TOCNode {
	if el == nil || c.nodeBudget <= 0 {
		return nil
	}
	tag := strings.ToLower(el.name)
	if tag != "navitem" && tag != "doccategory" && tag != "doc" {
		var out []TOCNode
		for _, ch := range el.children {
			out = append(out, c.expandDocNavElement(ch, visited)...)
		}
		return out
	}

	// 动态文档节点：<doc type="dynamic" includemetavalueid="..."> 从 pid_meta.xml 按 ";"(交集) 与 ","(组内并集) 语义展开
	if tag == "doc" && strings.EqualFold(elemAttr(el, "type"), "dynamic") {
		incExpr := strings.TrimSpace(elemAttr(el, "includemetavalueid"))
		if incExpr != "" && len(c.pidOrder) > 0 {
			var dynNodes []TOCNode
			for _, pid := range c.pidOrder {
				pm := c.pids[pid]
				if !pidMatchesIncludeExpr(pm.Tags, incExpr) {
					continue
				}
				mapNodes, _ := c.resolveMapRef(pid, visited, 1)
				title := firstNonEmpty(pm.Name, pid)
				c.nodeBudget--
				dynNodes = append(dynNodes, TOCNode{ID: pid, Title: title, Children: mapNodes})
			}
			if len(dynNodes) > 0 {
				return dynNodes
			}
		}
	}

	title := elementTitle(el)
	ref := elemAttr(el, "pid", "pid_id", "pidid", "id")
	ownURL := elemAttr(el, "url", "href")
	if tag == "doc" && ref != "" {
		if pm, ok := c.pids[ref]; ok && title == "" && pm.Name != "" {
			title = pm.Name
		}
	}
	var mapNodes []TOCNode
	if ref != "" {
		if nodes, ok := c.resolveMapRef(ref, visited, 1); ok {
			mapNodes = nodes
		} else if m, ok := c.meta[ref]; ok {
			if title == "" {
				title = m.Title
			}
			if ownURL == "" {
				ownURL = m.URL
			}
		}
	}
	var children []TOCNode
	for _, ch := range el.children {
		children = append(children, c.expandDocNavElement(ch, visited)...)
	}
	all := make([]TOCNode, 0, len(mapNodes)+len(children))
	all = append(all, mapNodes...)
	all = append(all, children...)
	if ownURL != "" {
		ownURL = c.normalizeAssetURL(ownURL)
	}
	if title == "" && ownURL == "" {
		return all
	}
	if title == "" {
		title = firstNonEmpty(ref, ownURL)
	}
	c.nodeBudget--
	return []TOCNode{{ID: ref, Title: title, URL: ownURL, Children: all}}
}

func parseHWICSTOC(zr *zip.Reader) ([]TOCNode, error) {
	entries := collectNamedZipFiles(zr)
	ctx := newHWICSContext(entries)
	ctx.loadTopicMeta()
	ctx.loadPidMeta()

	var docnavs []namedZipFile
	for _, e := range entries {
		if !strings.HasPrefix(e.low, hwicsMetadataDir) {
			continue
		}
		base := path.Base(e.low)
		if strings.HasPrefix(base, "docnav") && strings.HasSuffix(base, ".xml") {
			docnavs = append(docnavs, e)
		}
	}
	if len(docnavs) > 0 {
		sort.SliceStable(docnavs, func(i, j int) bool { return docnavs[i].low < docnavs[j].low })
		var nodes []TOCNode
		var errs []string
		ok := false
		for _, e := range docnavs {
			data, err := readZipEntryBytes(e.f, maxTOCXMLBytes)
			if err != nil {
				errs = append(errs, e.name+": "+err.Error())
				continue
			}
			root, err := parseXMLTree(data)
			if err != nil {
				errs = append(errs, e.name+": "+err.Error())
				continue
			}
			ok = true
			nodes = append(nodes, ctx.expandDocNavElement(root, make(map[string]bool))...)
		}
		if ok {
			return nodes, nil
		}
		return nil, fmt.Errorf("解析 HWICS docnav 失败: %s", strings.Join(errs, "; "))
	}
	return ctx.fallbackMapTOC(entries)
}

func (c *hwicsContext) fallbackMapTOC(entries []namedZipFile) ([]TOCNode, error) {
	var maps []namedZipFile
	for _, e := range entries {
		if strings.HasPrefix(e.low, hwicsMapDir) && strings.HasSuffix(e.low, ".xml") {
			maps = append(maps, e)
		}
	}
	if len(maps) == 0 {
		return nil, fmt.Errorf("HWICS 文档包中未找到目录文件")
	}
	sort.SliceStable(maps, func(i, j int) bool { return maps[i].low < maps[j].low })

	referenced := make(map[string]bool)
	for _, e := range maps {
		data, err := readZipEntryBytes(e.f, maxTOCXMLBytes)
		if err != nil {
			logger.Warn("扫描 HWICS 目录 map 引用关系时读取条目失败", zap.String("entry", e.name), zap.Error(err))
			continue
		}
		root, err := parseXMLTree(data)
		if err != nil {
			logger.Warn("扫描 HWICS 目录 map 引用关系时解析 XML 失败", zap.String("entry", e.name), zap.Error(err))
			continue
		}
		var walk func(*xmlElem)
		walk = func(el *xmlElem) {
			if ref := elemAttr(el, "pid_id", "pidid"); ref != "" {
				if _, key, ok := c.mapFileFor(ref); ok {
					referenced[key] = true
				}
			}
			for _, ch := range el.children {
				walk(ch)
			}
		}
		walk(root)
	}

	var roots []namedZipFile
	for _, e := range maps {
		if !referenced[e.low] {
			roots = append(roots, e)
		}
	}
	if len(roots) == 0 {
		roots = maps
	}
	var nodes []TOCNode
	for _, e := range roots {
		nodes = append(nodes, c.expandMapFile(e.f, e.low, make(map[string]bool), 1)...)
	}
	return nodes, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// ReadAsset 安全读取 ZIP 内静态资源（严防 ../ 穿越与绝对路径）
func (m *ReaderManager) ReadAsset(libID, assetPath string) ([]byte, string, error) {
	safePath, err := sanitizeZipAssetPath(assetPath)
	if err != nil {
		logger.Warn("离线阅读器拒绝非法资源路径", zap.String("libId", libID), zap.String("assetPath", assetPath), zap.Error(err))
		return nil, "", err
	}
	_, entry, err := m.resolveLibrary(libID)
	if err != nil {
		return nil, "", err
	}
	defer m.releaseZip(entry)
	data, ct, err := readAssetFromZip(&entry.zr.Reader, safePath)
	if err != nil {
		if errors.Is(err, errAssetNotFound) {
			logger.Debug("离线阅读器读取资源未命中", zap.String("libId", libID), zap.String("safePath", safePath), zap.Error(err))
		} else {
			logger.Warn("离线阅读器读取资源失败（文档包可能损坏或资源超出大小上限）",
				zap.String("libId", libID), zap.String("safePath", safePath), zap.Error(err))
		}
		return nil, "", err
	}
	return data, ct, nil
}

func sanitizeZipAssetPath(raw string) (string, error) {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if s == "" {
		return "", fmt.Errorf("资源路径为空")
	}
	if strings.HasPrefix(s, "/") || strings.Contains(s, ":") {
		return "", fmt.Errorf("禁止绝对路径或盘符: %s", raw)
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return "", fmt.Errorf("检测到非法路径穿越: %s", raw)
		}
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+s), "/")
	if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("非法资源路径: %s", raw)
	}
	return cleaned, nil
}

func readAssetFromZip(zr *zip.Reader, safePath string) ([]byte, string, error) {
	if zr == nil {
		return nil, "", fmt.Errorf("文档包为空")
	}
	f := findZipEntry(zr, safePath)
	if f == nil && !strings.HasPrefix(strings.ToLower(safePath), "resources/") {
		f = findZipEntry(zr, "resources/"+safePath)
	}
	if f == nil {
		return nil, "", fmt.Errorf("%w: %s", errAssetNotFound, safePath)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, "", err
	}
	data, rErr := io.ReadAll(io.LimitReader(rc, maxAssetBytes+1))
	_ = rc.Close()
	if rErr != nil {
		return nil, "", rErr
	}
	if len(data) > maxAssetBytes {
		return nil, "", fmt.Errorf("资源大小超过 %d 字节上限", maxAssetBytes)
	}
	ext := strings.ToLower(filepath.Ext(safePath))
	ct := mime.TypeByExtension(ext)
	if ct == "" {
		ct = "application/octet-stream"
	}
	if ext == ".html" || ext == ".htm" || strings.HasPrefix(strings.ToLower(ct), "text/html") {
		ct = htmlContentType(data)
	}
	return data, ct, nil
}

func htmlContentType(data []byte) string {
	head := data
	if len(head) > 2*1024 {
		head = head[:2*1024]
	}
	if m := htmlCharsetRe.FindSubmatch(head); len(m) == 2 {
		if charset := string(m[1]); charset != "" {
			return "text/html; charset=" + charset
		}
	}
	if utf8.Valid(data) {
		return "text/html; charset=utf-8"
	}
	return "text/html"
}

func findZipEntry(zr *zip.Reader, want string) *zip.File {
	if zr == nil {
		return nil
	}
	wantLower := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(want, "\\", "/"), "/"))
	if wantLower == "" {
		return nil
	}
	for _, f := range zr.File {
		name := normalizedZipEntryName(f)
		if strings.ToLower(strings.TrimPrefix(name, "/")) == wantLower {
			return f
		}
	}
	return nil
}
