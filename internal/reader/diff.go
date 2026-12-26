package reader

import (
	"archive/zip"
	"crypto/sha256"
	"fmt"
	"io"
	"strings"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

// DiffEntry TOC 变更条目
type DiffEntry struct {
	Path   string `json:"path"`
	Title  string `json:"title"`
	OldURL string `json:"oldUrl,omitempty"`
	NewURL string `json:"newUrl,omitempty"`
}

// TOCDiffResult 两版文档目录对比结果
type TOCDiffResult struct {
	Added    []DiffEntry `json:"added"`
	Removed  []DiffEntry `json:"removed"`
	Modified []DiffEntry `json:"modified"`
}

func joinTOCPath(prefix, title string) string {
	if prefix == "" {
		return title
	}
	if title == "" {
		return prefix
	}
	return prefix + " / " + title
}

// matchSibling 在同级节点中为新节点寻找旧节点：优先非空 ID，其次标题与 URL 双匹配，再按 URL 或顺序匹配 Title。
// used 记录已经匹配过的旧节点，从而保留重复同级标题并避免同标题不同 URL 错配。
func matchSibling(oldNodes []TOCNode, used []bool, want TOCNode) int {
	if want.ID != "" {
		for i := range oldNodes {
			if !used[i] && oldNodes[i].ID == want.ID {
				return i
			}
		}
	}
	if want.Title != "" && want.URL != "" {
		for i := range oldNodes {
			if !used[i] && oldNodes[i].Title == want.Title && oldNodes[i].URL == want.URL {
				return i
			}
		}
	}
	if want.URL != "" {
		for i := range oldNodes {
			if !used[i] && oldNodes[i].URL == want.URL {
				return i
			}
		}
	}
	if want.Title != "" {
		for i := range oldNodes {
			if !used[i] && oldNodes[i].Title == want.Title {
				return i
			}
		}
	}
	return -1
}

func collectAdded(n TOCNode, prefix string, res *TOCDiffResult) {
	curPath := joinTOCPath(prefix, n.Title)
	if n.Title != "" {
		res.Added = append(res.Added, DiffEntry{Path: curPath, Title: n.Title, NewURL: n.URL})
	}
	for _, c := range n.Children {
		collectAdded(c, curPath, res)
	}
}

func collectRemoved(n TOCNode, prefix string, res *TOCDiffResult) {
	curPath := joinTOCPath(prefix, n.Title)
	if n.Title != "" {
		res.Removed = append(res.Removed, DiffEntry{Path: curPath, Title: n.Title, OldURL: n.URL})
	}
	for _, c := range n.Children {
		collectRemoved(c, curPath, res)
	}
}

func zipLookupPathFromURL(raw string) string {
	u := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if i := strings.IndexAny(u, "#?"); i >= 0 {
		u = u[:i]
	}
	return strings.TrimPrefix(u, "/")
}

// zipEntrySHA256 计算 TOC URL 对应 ZIP 条目内容的 SHA-256；返回 (hash, found, truncated)。
// 若单条目超出 maxAssetBytes，标记 truncated=true 以便调用方保守判定内容已变更而不做截断哈希误判。
func zipEntrySHA256(zr *zip.Reader, assetPath string) ([32]byte, bool, bool) {
	var zero [32]byte
	lookup := zipLookupPathFromURL(assetPath)
	if zr == nil || lookup == "" {
		return zero, false, false
	}
	f := findZipEntry(zr, lookup)
	if f == nil && !strings.HasPrefix(strings.ToLower(lookup), "resources/") {
		f = findZipEntry(zr, "resources/"+lookup)
	}
	if f == nil {
		return zero, false, false
	}
	rc, err := f.Open()
	if err != nil {
		logger.Warn("计算目录条目内容哈希时打开条目失败，按内容未变更处理",
			zap.String("asset", lookup), zap.Error(err))
		return zero, false, false
	}
	defer rc.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(rc, maxAssetBytes+1))
	if err != nil {
		logger.Warn("读取目录条目内容哈希失败，按内容未变更处理",
			zap.String("asset", lookup), zap.Error(err))
		return zero, false, false
	}
	if n > maxAssetBytes {
		logger.Warn("目录条目超过内容哈希上限，保守判定内容已变更",
			zap.String("asset", lookup), zap.Int("maxBytes", maxAssetBytes))
		return zero, true, true
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, true, false
}

func diffTOCSiblings(oldNodes, newNodes []TOCNode, prefix string, oldZip, newZip *zip.Reader, res *TOCDiffResult) {
	matchedOld := make([]bool, len(oldNodes))
	for i := range newNodes {
		nn := newNodes[i]
		idx := matchSibling(oldNodes, matchedOld, nn)
		if idx < 0 {
			collectAdded(nn, prefix, res)
			continue
		}
		matchedOld[idx] = true
		on := oldNodes[idx]
		curPath := joinTOCPath(prefix, nn.Title)
		contentChanged := false
		if oldZip != nil && newZip != nil && on.URL != "" && on.URL == nn.URL {
			oldHash, oldOK, oldTrunc := zipEntrySHA256(oldZip, on.URL)
			newHash, newOK, newTrunc := zipEntrySHA256(newZip, nn.URL)
			if oldOK != newOK || oldTrunc || newTrunc || (oldOK && newOK && oldHash != newHash) {
				contentChanged = true
			}
		}
		if (on.Title != nn.Title || on.URL != nn.URL || contentChanged) && (on.Title != "" || nn.Title != "") {
			res.Modified = append(res.Modified, DiffEntry{
				Path:   curPath,
				Title:  nn.Title,
				OldURL: on.URL,
				NewURL: nn.URL,
			})
		}
		diffTOCSiblings(on.Children, nn.Children, curPath, oldZip, newZip, res)
	}
	for i := range oldNodes {
		if !matchedOld[i] {
			collectRemoved(oldNodes[i], prefix, res)
		}
	}
}

// DiffTOC 对比两个版本的目录树，产出新增 / 删除 / 链接变更清单。
// 同级节点递归匹配，结果顺序完全由目录遍历顺序决定，不依赖 Go map 迭代顺序。
func DiffTOC(oldNodes, newNodes []TOCNode) TOCDiffResult {
	return DiffTOCWithZips(oldNodes, newNodes, nil, nil)
}

// DiffTOCWithZips 在 DiffTOC 的基础上额外比较 ZIP 内资源内容的 SHA-256，
// 使得 TOC URL 未变但 HTML 内容变化的条目也进入 Modified。
func DiffTOCWithZips(oldNodes, newNodes []TOCNode, oldZip, newZip *zip.Reader) TOCDiffResult {
	res := TOCDiffResult{
		Added:    []DiffEntry{},
		Removed:  []DiffEntry{},
		Modified: []DiffEntry{},
	}
	diffTOCSiblings(oldNodes, newNodes, "", oldZip, newZip, &res)
	return res
}

// DiffLibraries 对比两个本地文档库的目录树与资源内容。
func (m *ReaderManager) DiffLibraries(libA, libB string) (TOCDiffResult, error) {
	start := time.Now()
	empty := TOCDiffResult{Added: []DiffEntry{}, Removed: []DiffEntry{}, Modified: []DiffEntry{}}
	if m.repo == nil {
		logger.Error("离线阅读器目录对比失败: 仓库未初始化",
			zap.String("side", "diff"), zap.String("libA", libA), zap.String("libB", libB))
		return empty, fmt.Errorf("仓库未初始化")
	}
	libAInfo, err := m.repo.GetLocalLibraryByID(libA)
	if err != nil {
		logLibraryLookupFailure("libA", libA, err)
		return empty, fmt.Errorf("未找到文档库: %s", libA)
	}
	libBInfo, err := m.repo.GetLocalLibraryByID(libB)
	if err != nil {
		logLibraryLookupFailure("libB", libB, err)
		return empty, fmt.Errorf("未找到文档库: %s", libB)
	}
	entryA, err := m.acquireZip(libA, libAInfo.FilePath)
	if err != nil {
		logger.Error("离线阅读器目录对比失败: 打开 libA 文档包失败",
			zap.String("libId", libA), zap.String("format", libAInfo.Format), zap.Error(err))
		return empty, err
	}
	defer m.releaseZip(entryA)
	entryB, err := m.acquireZip(libB, libBInfo.FilePath)
	if err != nil {
		logger.Error("离线阅读器目录对比失败: 打开 libB 文档包失败",
			zap.String("libId", libB), zap.String("format", libBInfo.Format), zap.Error(err))
		return empty, err
	}
	defer m.releaseZip(entryB)
	tocA, err := ParseTOCFromZip(&entryA.zr.Reader, libAInfo.Format)
	if err != nil {
		logger.Error("离线阅读器目录对比失败: 解析 libA 目录树失败",
			zap.String("libId", libA), zap.String("format", libAInfo.Format), zap.Error(err))
		return empty, err
	}
	tocB, err := ParseTOCFromZip(&entryB.zr.Reader, libBInfo.Format)
	if err != nil {
		logger.Error("离线阅读器目录对比失败: 解析 libB 目录树失败",
			zap.String("libId", libB), zap.String("format", libBInfo.Format), zap.Error(err))
		return empty, err
	}
	res := DiffTOCWithZips(tocA, tocB, &entryA.zr.Reader, &entryB.zr.Reader)
	logger.Info("离线阅读器完成两版本文档库目录对比",
		zap.String("libA", libA),
		zap.String("libB", libB),
		zap.Int("added", len(res.Added)),
		zap.Int("removed", len(res.Removed)),
		zap.Int("modified", len(res.Modified)),
		zap.Duration("elapsed", time.Since(start)),
	)
	return res, nil
}
