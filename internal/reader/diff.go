package reader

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

func flattenTOC(nodes []TOCNode, prefix string, out map[string]DiffEntry) {
	for _, n := range nodes {
		curPath := n.Title
		if prefix != "" {
			curPath = prefix + " / " + n.Title
		}
		if n.Title != "" {
			out[curPath] = DiffEntry{Path: curPath, Title: n.Title, OldURL: n.URL}
		}
		if len(n.Children) > 0 {
			flattenTOC(n.Children, curPath, out)
		}
	}
}

// DiffTOC 对比两个版本的目录树，产出新增 / 删除 / 链接变更清单
func DiffTOC(oldNodes, newNodes []TOCNode) TOCDiffResult {
	mapA := make(map[string]DiffEntry)
	mapB := make(map[string]DiffEntry)
	flattenTOC(oldNodes, "", mapA)
	flattenTOC(newNodes, "", mapB)

	res := TOCDiffResult{
		Added:    []DiffEntry{},
		Removed:  []DiffEntry{},
		Modified: []DiffEntry{},
	}
	for p, nb := range mapB {
		if oa, ok := mapA[p]; !ok {
			res.Added = append(res.Added, DiffEntry{Path: p, Title: nb.Title, NewURL: nb.OldURL})
		} else if oa.OldURL != nb.OldURL {
			res.Modified = append(res.Modified, DiffEntry{Path: p, Title: nb.Title, OldURL: oa.OldURL, NewURL: nb.OldURL})
		}
	}
	for p, oa := range mapA {
		if _, ok := mapB[p]; !ok {
			res.Removed = append(res.Removed, oa)
		}
	}
	return res
}
