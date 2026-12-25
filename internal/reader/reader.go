package reader

import (
	"archive/zip"
	"container/list"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
)

const (
	maxPoolSize     = 16
	maxAssetBytes   = 20 * 1024 * 1024 // 20MB 单资源读取上限
	maxTOCXMLBytes  = 10 * 1024 * 1024
)

// TOCNode 标准化离线文档目录节点
type TOCNode struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	URL      string    `json:"url"`
	Children []TOCNode `json:"children,omitempty"`
}

type poolEntry struct {
	libID string
	path  string
	zr    *zip.ReadCloser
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

func (m *ReaderManager) openZip(libID, filePath string) (*zip.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if elem, ok := m.entries[libID]; ok {
		entry := elem.Value.(*poolEntry)
		if entry.path == filePath {
			m.lru.MoveToFront(elem)
			return entry.zr, nil
		}
		_ = entry.zr.Close()
		m.lru.Remove(elem)
		delete(m.entries, libID)
	}
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		logger.Error("离线阅读器打开文档包 ZIP 失败", zap.String("libId", libID), zap.String("filePath", filePath), zap.Error(err))
		return nil, fmt.Errorf("打开文档包失败: %w", err)
	}
	if m.lru.Len() >= maxPoolSize {
		oldest := m.lru.Back()
		if oldest != nil {
			oe := oldest.Value.(*poolEntry)
			_ = oe.zr.Close()
			delete(m.entries, oe.libID)
			m.lru.Remove(oldest)
			logger.Debug("离线阅读器 LRU 句柄池淘汰最久未用文档包", zap.String("evictedLibId", oe.libID))
		}
	}
	elem := m.lru.PushFront(&poolEntry{libID: libID, path: filePath, zr: zr})
	m.entries[libID] = elem
	logger.Debug("离线阅读器打开并缓存文档包句柄", zap.String("libId", libID), zap.String("filePath", filePath), zap.Int("poolSize", m.lru.Len()))
	return zr, nil
}

// CloseAll 停机时释放全部已打开的 ZIP 句柄
func (m *ReaderManager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, elem := range m.entries {
		_ = elem.Value.(*poolEntry).zr.Close()
		delete(m.entries, id)
	}
	m.lru.Init()
}

func (m *ReaderManager) resolveLibrary(libID string) (*store.LocalLibrary, *zip.ReadCloser, error) {
	if m.repo == nil {
		return nil, nil, fmt.Errorf("仓库未初始化")
	}
	lib, err := m.repo.GetLocalLibraryByID(libID)
	if err != nil {
		return nil, nil, fmt.Errorf("未找到文档库: %s", libID)
	}
	zr, err := m.openZip(libID, lib.FilePath)
	if err != nil {
		return nil, nil, err
	}
	return lib, zr, nil
}

// GetTOC 解析 HDX (newnavi.xml / nav/*.xml / nav.xml / toc.xml) 或 HWICS (resources/infocenter_service/map/*.xml) 目录树
func (m *ReaderManager) GetTOC(libID string) ([]TOCNode, error) {
	lib, zr, err := m.resolveLibrary(libID)
	if err != nil {
		return nil, err
	}
	nodes, err := ParseTOCFromZip(&zr.Reader, lib.Format)
	if err != nil {
		logger.Warn("离线阅读器解析目录树失败", zap.String("libId", libID), zap.String("format", lib.Format), zap.Error(err))
		return nil, err
	}
	logger.Debug("离线阅读器解析目录树成功", zap.String("libId", libID), zap.String("format", lib.Format), zap.Int("topNodes", len(nodes)))
	return nodes, nil
}

// ParseTOCFromZip 直接从 zip.Reader 提取目录树（便于单元测试）
func ParseTOCFromZip(zr *zip.Reader, format string) ([]TOCNode, error) {
	var candidates []*zip.File
	isHWICS := strings.EqualFold(format, "HWICS")
	for _, f := range zr.File {
		norm := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(f.Name, "\\", "/"), "/"))
		if isHWICS {
			if strings.HasPrefix(norm, "resources/infocenter_service/map/") && strings.HasSuffix(norm, ".xml") {
				candidates = append(candidates, f)
			}
		} else {
			if norm == "newnavi.xml" || norm == "nav.xml" || norm == "documents.xml" || norm == "toc.xml" ||
				(strings.HasPrefix(norm, "nav/") && strings.HasSuffix(norm, ".xml")) {
				candidates = append(candidates, f)
			}
		}
	}
	if len(candidates) == 0 {
		// 通用回退：查找任意 navi/toc xml
		for _, f := range zr.File {
			norm := strings.ToLower(strings.ReplaceAll(f.Name, "\\", "/"))
			if strings.HasSuffix(norm, ".xml") && (strings.Contains(norm, "navi") || strings.Contains(norm, "toc")) {
				candidates = append(candidates, f)
			}
		}
	}
	var all []TOCNode
	for _, f := range candidates {
		rc, err := f.Open()
		if err != nil {
			continue
		}
		data, rErr := io.ReadAll(io.LimitReader(rc, maxTOCXMLBytes))
		_ = rc.Close()
		if rErr != nil {
			continue
		}
		nodes := parseXMLTopics(data)
		all = append(all, nodes...)
	}
	return all, nil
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

func convertXMLTopic(t xmlTopic) (TOCNode, bool) {
	title := firstNonEmpty(t.Txt, t.Text, t.Title, t.Name)
	href := firstNonEmpty(t.URL, t.Href)
	var children []TOCNode
	for _, c := range t.Children {
		if cn, ok := convertXMLTopic(c); ok {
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
		URL:      strings.TrimPrefix(strings.ReplaceAll(href, "\\", "/"), "/"),
		Children: children,
	}, true
}

func parseXMLTopics(data []byte) []TOCNode {
	var root struct {
		XMLName xml.Name
		Items   []xmlTopic `xml:",any"`
	}
	if err := xml.Unmarshal(data, &root); err != nil {
		return nil
	}
	var nodes []TOCNode
	for _, it := range root.Items {
		if n, ok := convertXMLTopic(it); ok {
			if n.Title == "" && n.URL == "" {
				nodes = append(nodes, n.Children...)
			} else {
				nodes = append(nodes, n)
			}
		}
	}
	return nodes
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
	_, zr, err := m.resolveLibrary(libID)
	if err != nil {
		return nil, "", err
	}
	data, ct, err := readAssetFromZip(&zr.Reader, safePath)
	if err != nil {
		logger.Debug("离线阅读器读取资源未命中", zap.String("libId", libID), zap.String("safePath", safePath), zap.Error(err))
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
	wantLower := strings.ToLower(safePath)
	for _, f := range zr.File {
		nameNorm := strings.TrimPrefix(strings.ReplaceAll(f.Name, "\\", "/"), "/")
		if strings.ToLower(nameNorm) == wantLower {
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
			ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(safePath)))
			if ct == "" {
				ct = "application/octet-stream"
			}
			if strings.HasPrefix(ct, "text/html") && !strings.Contains(ct, "charset") {
				ct = "text/html; charset=utf-8"
			}
			return data, ct, nil
		}
	}
	return nil, "", fmt.Errorf("包内未找到资源: %s", safePath)
}
