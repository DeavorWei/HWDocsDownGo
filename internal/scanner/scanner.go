package scanner

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/config"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
	"hwdocsdown/internal/version"
)

type LocalScanner struct {
	repo *store.Repository
}

func NewLocalScanner(repo *store.Repository) *LocalScanner {
	return &LocalScanner{repo: repo}
}

type ScanResult struct {
	TotalScannedFiles    int                  `json:"totalScannedFiles"`
	MatchedDocsCount     int                  `json:"matchedDocsCount"`
	ParsedLibrariesCount int                  `json:"parsedLibrariesCount"`
	UpdatedDocs          []Doc                `json:"updatedDocs"`
	Libraries            []store.LocalLibrary `json:"libraries"`
}

type Doc struct {
	NID          string `json:"nid"`
	Name         string `json:"name"`
	LocalPath    string `json:"localPath"`
	PublishDate  string `json:"publishDate"`
	IsNewVersion bool   `json:"isNewVersion"`
}

// ScanDirectory 扫描指定目录并自动打标已下载文档
func (s *LocalScanner) ScanDirectory(dirPath string) (*ScanResult, error) {
	start := time.Now()
	if dirPath == "" {
		logger.Warn("扫描本地文档失败: 目录路径为空")
		return nil, os.ErrNotExist
	}

	if fi, err := os.Stat(dirPath); err != nil {
		if os.IsNotExist(err) {
			logger.Warn("扫描本地文档失败: 目标目录不存在", zap.String("dirPath", dirPath))
			return nil, err
		}
		logger.Warn("扫描本地文档: 目标目录状态检查失败，仍尝试继续遍历",
			zap.String("dirPath", dirPath), zap.Error(err))
	} else if !fi.IsDir() {
		logger.Warn("扫描本地文档: 目标路径不是目录", zap.String("dirPath", dirPath))
	}

	logger.Info("开始扫描本地文档目录", zap.String("dirPath", dirPath))

	// 1. 获取数据库中所有文档并构建内存倒排索引
	allDocsResult, err := s.repo.QueryDocuments(store.DocFilterQuery{Page: 1, PageSize: 100000})
	if err != nil {
		logger.Error("扫描文档失败: 查询数据库文档错误", zap.Error(err))
		return nil, err
	}
	allDocs := allDocsResult.Items
	logger.Debug("加载数据库全量文档用于文件名与特征比对", zap.Int("dbDocsCount", len(allDocs)))

	// 构建 Hash 索引：NID 索引、规范化文档名索引、规范化文件名索引、LibID+Version+Lang 索引、产品名+版本+文档名索引、去版本号文档名+纯版本索引
	nidDocMap := make(map[string]*store.Document, len(allDocs))
	exactNameMap := make(map[string]*store.Document, len(allDocs))
	exactFileNameMap := make(map[string]*store.Document, len(allDocs))
	libKeyDocMap := make(map[string]*store.Document, len(allDocs))
	prodVerDocMap := make(map[string]*store.Document, len(allDocs))
	baseNameVerDocMap := make(map[string]*store.Document, len(allDocs))

	for i := range allDocs {
		d := &allDocs[i]
		if d.NID != "" {
			nidDocMap[strings.ToUpper(d.NID)] = d
		}
		normName := normalizeName(d.Name)
		if normName != "" {
			exactNameMap[normName] = d
		}
		normFileName := normalizeName(d.FileName)
		if normFileName != "" {
			exactFileNameMap[normFileName] = d
		}
		if d.LibID != "" {
			key := strings.ToUpper(d.LibID + "|" + d.LibVersion + "|" + d.Lang)
			libKeyDocMap[key] = d
		}
		if d.ProductName != "" && d.VersionName != "" && d.Name != "" {
			key := normalizeName(d.ProductName) + "|" + normalizeName(d.VersionName) + "|" + normalizeName(d.Name)
			prodVerDocMap[key] = d
		}
		if d.Name != "" && (strings.EqualFold(d.DocType, "HDX") || strings.EqualFold(d.DocType, "HWICS")) {
			pureVer := version.NormalizeProductVersion(d.VersionName, d.Name)
			if pureVer != "" {
				baseKey := version.StripVersionAndFormat(d.Name, strings.ToUpper(d.DocType))
				bKey := normalizeName(baseKey) + "|" + normalizeName(pureVer)
				if _, exists := baseNameVerDocMap[bKey]; !exists || d.LibID != "" {
					baseNameVerDocMap[bKey] = d
				}
			}
		}
	}

	totalFiles := 0
	matchedMap := make(map[string]string) // nid -> localPath
	var updatedDocs []Doc
	var parsedLibs []store.LocalLibrary
	skippedTempFiles := 0
	skippedInvalidFiles := 0
	metaParseFailures := 0
	walkErrors := 0

	// 2. 遍历本地目录
	err = filepath.Walk(dirPath, func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			walkErrors++
			logger.Warn("扫描本地目录时访问路径失败，已跳过", zap.String("path", path), zap.Error(err))
			return nil
		}
		if info.IsDir() {
			return nil
		}
		// 忽略临时文件与分片续传指针文件
		lowerName := strings.ToLower(info.Name())
		if strings.HasSuffix(lowerName, ".tmp") || strings.HasSuffix(lowerName, ".info") || strings.HasSuffix(lowerName, ".info.tmp") {
			skippedTempFiles++
			return nil
		}

		totalFiles++
		fileName := info.Name()
		extLower := strings.ToLower(filepath.Ext(fileName))
		upperFileName := strings.ToUpper(fileName)
		baseWithoutExt := normalizeName(strings.TrimSuffix(fileName, filepath.Ext(fileName)))
		normFileName := normalizeName(fileName)

		var targetDoc *store.Document
		matchRule := ""

		// 规则 1: 检查文件名中是否包含 [NID] 或以 NID 为特征
		for nid, d := range nidDocMap {
			if strings.Contains(upperFileName, nid) {
				targetDoc = d
				matchRule = "filename_nid"
				break
			}
		}

		// 规则 2: 精准全字匹配 (去除符号与空格后一致)
		if targetDoc == nil {
			if d, ok := exactFileNameMap[normFileName]; ok {
				targetDoc = d
				matchRule = "exact_filename"
			} else if d, ok := exactNameMap[normFileName]; ok {
				targetDoc = d
				matchRule = "exact_docname"
			} else if d, ok := exactFileNameMap[baseWithoutExt]; ok {
				targetDoc = d
				matchRule = "exact_filename_noext"
			} else if d, ok := exactNameMap[baseWithoutExt]; ok {
				targetDoc = d
				matchRule = "exact_docname_noext"
			}
		}

		// 防御性校验：检查文件是否为登录重定向生成的伪 HTML 页面或 0 字节损坏文件（仅告警跳过入库，绝不擅自删除用户磁盘文件）
		var pkgMeta *LocalPackageMeta
		if extLower == ".hdx" || extLower == ".hwics" {
			if isBad, reason := IsCorruptedOrAuthHtmlFile(path); isBad {
				skippedInvalidFiles++
				logger.Warn("扫描检测到疑似伪 HTML 登录页或 0 字节损坏文档包，已跳过入库（保留原文件未删除）",
					zap.String("path", path),
					zap.String("reason", reason),
				)
				return nil
			}
			if meta, mErr := ParseLocalPackageMeta(path); mErr == nil {
				pkgMeta = meta
				logger.Debug("成功解析本地文档包 profile.xml",
					zap.String("fileName", fileName),
					zap.String("format", meta.Format),
					zap.String("productName", meta.ProductName),
					zap.String("productVersion", meta.ProductVersion),
					zap.String("libId", meta.LibID),
					zap.String("libVersion", meta.LibVersion),
					zap.String("issueDate", meta.IssueDate),
				)
				// 规则 3: 若文件名未能匹配，使用 profile.xml 精确匹配数据库记录
				if targetDoc == nil {
					if meta.LibID != "" {
						key := strings.ToUpper(meta.LibID + "|" + meta.LibVersion + "|" + meta.Lang)
						if d, ok := libKeyDocMap[key]; ok {
							targetDoc = d
							matchRule = "profile_libid"
						}
					}
					if targetDoc == nil && meta.ProductName != "" && meta.ProductVersion != "" && meta.LibName != "" {
						key := normalizeName(meta.ProductName) + "|" + normalizeName(meta.ProductVersion) + "|" + normalizeName(meta.LibName)
						if d, ok := prodVerDocMap[key]; ok {
							targetDoc = d
							matchRule = "profile_prod_ver_name"
						}
					}
					// 规则 3c: 剥离版本号与格式后，用 profile.xml 的 libName + pureProductVersion 匹配网页爬取文档
					if targetDoc == nil && meta.LibName != "" && meta.ProductVersion != "" {
						pureVer := version.NormalizeProductVersion(meta.ProductVersion, "")
						baseKey := version.StripVersionAndFormat(meta.LibName, strings.ToUpper(meta.Format))
						bKey := normalizeName(baseKey) + "|" + normalizeName(pureVer)
						if d, ok := baseNameVerDocMap[bKey]; ok {
							targetDoc = d
							matchRule = "profile_base_name_ver"
						}
					}
				}
			} else {
				metaParseFailures++
				logger.Warn("解析本地文档包 profile.xml 失败（可能非标准包或损坏）", zap.String("path", path), zap.Error(mErr))
			}
		}

		if targetDoc != nil {
			if pkgMeta == nil {
				// 非 hdx/hwics 文件再执行伪 HTML 校验（仅告警跳过，绝不删除用户文件）
				if isBad, reason := IsCorruptedOrAuthHtmlFile(path); isBad {
					skippedInvalidFiles++
					logger.Warn("扫描检测到疑似伪 HTML 登录页或 0 字节损坏文件，已跳过打标（保留原文件未删除）",
						zap.String("path", path),
						zap.String("reason", reason),
						zap.String("docName", targetDoc.Name),
					)
					return nil
				}
			}

			if _, already := matchedMap[targetDoc.NID]; !already {
				matchedMap[targetDoc.NID] = path
				logger.Debug("本地文件精准匹配到文档",
					zap.String("rule", matchRule),
					zap.String("nid", targetDoc.NID),
					zap.String("docName", targetDoc.Name),
					zap.String("versionName", targetDoc.VersionName),
					zap.String("filePath", path),
				)
				updatedDocs = append(updatedDocs, Doc{
					NID:          targetDoc.NID,
					Name:         targetDoc.Name,
					LocalPath:    path,
					PublishDate:  targetDoc.PublishDate,
					IsNewVersion: targetDoc.IsNewVersion,
				})
			}
		} else if pkgMeta != nil {
			logger.Debug("本地文档包未在文档中心数据库中找到匹配记录",
				zap.String("fileName", fileName),
				zap.String("productName", pkgMeta.ProductName),
				zap.String("productVersion", pkgMeta.ProductVersion),
				zap.String("libName", pkgMeta.LibName),
				zap.String("libId", pkgMeta.LibID),
			)
		}

		if pkgMeta != nil {
			matchedNID := ""
			if targetDoc != nil {
				matchedNID = targetDoc.NID
			}
			parsedLibs = append(parsedLibs, pkgMeta.ToStoreLibrary(path, info, matchedNID))
		}

		return nil
	})

	if err != nil {
		logger.Error("遍历本地目录失败", zap.String("dirPath", dirPath), zap.Error(err))
		return nil, err
	}

	// 判断当前扫描路径是否为全局 DownloadDir 的严格子目录：若是子目录，仅增量更新，绝不误清其他目录下的已下载/文档库状态
	isSubtreeScan := false
	if rootDir := strings.TrimSpace(config.GetConfig().DownloadDir); rootDir != "" {
		absRoot, err1 := filepath.Abs(filepath.Clean(rootDir))
		absScan, err2 := filepath.Abs(filepath.Clean(dirPath))
		if err1 == nil && err2 == nil {
			if rel, rErr := filepath.Rel(absRoot, absScan); rErr == nil && rel != "." && rel != "" && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
				isSubtreeScan = true
			}
		} else {
			logger.Warn("扫描本地文档: 解析下载根目录/扫描目录绝对路径失败，按全量扫描处理",
				zap.String("dirPath", dirPath),
				zap.String("downloadDir", rootDir),
				zap.NamedError("rootDirErr", err1),
				zap.NamedError("scanDirErr", err2),
			)
		}
	}

	syncFailed := false
	if isSubtreeScan {
		if len(matchedMap) > 0 {
			if err := s.repo.BatchUpdateDocsDownloaded(matchedMap); err != nil {
				syncFailed = true
				logger.Error("子目录增量扫描更新文档下载状态失败",
					zap.String("dirPath", dirPath), zap.Int("matchedDocs", len(matchedMap)), zap.Error(err))
			}
		}
		failedLibWrites := 0
		for i := range parsedLibs {
			if err := s.repo.UpsertLocalLibrary(&parsedLibs[i]); err != nil {
				failedLibWrites++
				syncFailed = true
				if failedLibWrites <= 3 {
					logger.Error("子目录增量扫描写入本地文档库记录失败",
						zap.String("libId", parsedLibs[i].ID),
						zap.String("fileName", parsedLibs[i].FileName),
						zap.Error(err),
					)
				}
			}
		}
		if failedLibWrites > 3 {
			logger.Error("子目录增量扫描写入本地文档库记录失败过多（仅展示前 3 条）",
				zap.Int("failedLibs", failedLibWrites), zap.Int("parsedLibs", len(parsedLibs)))
		}
		logger.Info("子目录增量扫描同步完成（保留其他目录既有状态）",
			zap.String("dirPath", dirPath),
			zap.Int("matchedDocs", len(matchedMap)),
			zap.Int("parsedLibs", len(parsedLibs)),
			zap.Int("failedLibWrites", failedLibWrites),
			zap.Duration("elapsed", time.Since(start)),
		)
	} else {
		// 3. 全量状态同步（匹配到的打标 1，本地未匹配到/已被删除的重置为 0）
		if err := s.repo.SyncDownloadedDocs(matchedMap); err != nil {
			syncFailed = true
			logger.Error("同步本地文档下载状态失败", zap.String("dirPath", dirPath), zap.Error(err))
		} else {
			logger.Info("同步本地文档下载状态成功", zap.Int("matchedDocs", len(matchedMap)))
		}

		// 4. 同步解析出的本地 .hdx/.hwics 文档库档案
		if err := s.repo.SyncLocalLibraries(parsedLibs); err != nil {
			syncFailed = true
			logger.Error("同步本地文档库档案失败",
				zap.String("dirPath", dirPath), zap.Int("parsedLibs", len(parsedLibs)), zap.Error(err))
		}
	}

	logger.Info("本地下载目录扫描完成",
		zap.String("dirPath", dirPath),
		zap.Int("totalFiles", totalFiles),
		zap.Int("matchedDocs", len(matchedMap)),
		zap.Int("parsedLibs", len(parsedLibs)),
		zap.Int("skippedTempFiles", skippedTempFiles),
		zap.Int("skippedInvalidFiles", skippedInvalidFiles),
		zap.Int("metaParseFailures", metaParseFailures),
		zap.Int("walkErrors", walkErrors),
		zap.Bool("subtreeScan", isSubtreeScan),
		zap.Bool("syncFailed", syncFailed),
		zap.Duration("elapsed", time.Since(start)),
	)

	return &ScanResult{
		TotalScannedFiles:    totalFiles,
		MatchedDocsCount:     len(matchedMap),
		ParsedLibrariesCount: len(parsedLibs),
		UpdatedDocs:          updatedDocs,
		Libraries:            parsedLibs,
	}, nil
}

func normalizeName(s string) string {
	s = strings.ToLower(s)
	// 移除标点符号与空格
	replacer := strings.NewReplacer(
		" ", "",
		"_", "",
		"-", "",
		",", "",
		"，", "",
		".", "",
		"(", "",
		")", "",
		"（", "",
		"）", "",
		"[", "",
		"]", "",
		"【", "",
		"】", "",
	)
	return replacer.Replace(s)
}

// IsCorruptedOrAuthHtmlFile 检查文件是否为登录重定向生成的伪 HTML 页面或 0 字节损坏文件
func IsCorruptedOrAuthHtmlFile(filePath string) (bool, string) {
	fi, err := os.Stat(filePath)
	if err != nil {
		logger.Warn("扫描校验文件状态失败，按无法读取处理", zap.String("fileName", filepath.Base(filePath)), zap.Error(err))
		return true, "无法读取文件状态"
	}
	if fi.Size() == 0 {
		return true, "文件大小为 0 字节"
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	// 对于 zip, hdx, hwics, chm, pdf, docx, 7z 等非 html 格式，若大小较小且内容是 HTML 则为重定向假文件
	if ext != ".html" && ext != ".htm" {
		if fi.Size() < 500*1024 { // 小于 500KB 嗅探文件头
			f, err := os.Open(filePath)
			if err != nil {
				logger.Warn("扫描校验时打开文件失败，跳过伪 HTML 内容检测", zap.String("fileName", filepath.Base(filePath)), zap.Error(err))
				return false, ""
			}
			defer f.Close()
			buf := make([]byte, 512)
			n, readErr := f.Read(buf)
			if readErr != nil && readErr != io.EOF {
				logger.Warn("扫描校验时读取文件头失败", zap.String("fileName", filepath.Base(filePath)), zap.Error(readErr))
			}
			if n > 0 {
				// 合法 ZIP 魔数（PK\x03\x04 / PK\x05\x06）绝不误判为 HTML 登录页（防止内部条目名含 login.html 误杀）
				if (ext == ".zip" || ext == ".hdx" || ext == ".hwics") && n >= 4 &&
					buf[0] == 'P' && buf[1] == 'K' && (buf[2] == 0x03 || buf[2] == 0x05) {
					return false, ""
				}
				content := strings.ToLower(string(buf[:n]))
				if strings.Contains(content, "<!doctype html") ||
					strings.Contains(content, "<html") ||
					strings.Contains(content, "<head>") ||
					strings.Contains(content, "<title>") ||
					strings.Contains(content, "uniportal") {
					return true, "文件内容为 HTML 登录或重定向网页"
				}
			}
		}
	}
	return false, ""
}
