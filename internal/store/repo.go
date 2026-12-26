package store

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/version"
)

func calcBaseGroupKey(name, docType string) string {
	return version.StripVersionAndFormat(name, docType)
}

type Repository struct {
	db    *gorm.DB
	favMu sync.Mutex
}

func NewRepository(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// UpsertCategories 批量保存大类与产品线
func (r *Repository) UpsertCategories(cats []Category) error {
	logger.Debug("批量持久化产品大类", zap.Int("count", len(cats)))
	return r.db.Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Create(&cats).Error
}

// UpsertProductLines 批量保存产品线
func (r *Repository) UpsertProductLines(lines []ProductLine) error {
	logger.Debug("批量持久化二级产品线", zap.Int("count", len(lines)))
	return r.db.Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Create(&lines).Error
}

// UpsertProducts 批量保存产品系列
func (r *Repository) UpsertProducts(prods []Product) error {
	logger.Debug("批量持久化产品型号", zap.Int("count", len(prods)))
	return r.db.Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Create(&prods).Error
}

// UpsertSubModels 批量保存子型号
func (r *Repository) UpsertSubModels(models []SubModel) error {
	logger.Debug("批量持久化子型号", zap.Int("count", len(models)))
	return r.db.Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Create(&models).Error
}

// UpsertVersions 批量保存版本
func (r *Repository) UpsertVersions(vers []Version) error {
	logger.Debug("批量持久化版本数据", zap.Int("count", len(vers)))
	return r.db.Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Create(&vers).Error
}

// UpsertDocuments 批量保存文档 (分批写入防锁表)
func (r *Repository) UpsertDocuments(docs []Document) error {
	if len(docs) == 0 {
		return nil
	}
	logger.Debug("分批持久化产品文档数据", zap.Int("count", len(docs)))
	return r.db.Clauses(clause.OnConflict{
		DoUpdates: clause.AssignmentColumns([]string{
			"product_name", "product_line_name", "category_name", "version_id", "version_name",
			"sub_model_id", "sub_model_name", "name", "doc_type", "doc_category", "doc_category_group",
			"file_name", "file_size_bytes", "file_size_str", "download_url", "part_no",
			"lib_id", "lib_version", "project_id", "place_path", "browse_url", "domain_type", "lang",
			"auto_update_to_me", "auto_update_from_me", "source_channel", "is_offline", "online_sha256",
			"publish_date", "publish_time", "last_update_time", "is_new_version", "crawl_time", "updated_at",
		}),
	}).CreateInBatches(&docs, 200).Error
}

// GetAllCategories 获取所有大类及产品线
func (r *Repository) GetAllCategories() ([]Category, error) {
	var cats []Category
	err := r.db.Preload("Lines").Find(&cats).Error
	return cats, err
}

// GetProductLinesByCategoryID 根据大类获取产品线
func (r *Repository) GetProductLinesByCategoryID(catID string) ([]ProductLine, error) {
	var lines []ProductLine
	err := r.db.Where("category_id = ?", catID).Find(&lines).Error
	return lines, err
}

// GetProductByID 根据 ID 获取产品型号
func (r *Repository) GetProductByID(id string) (*Product, error) {
	var prod Product
	err := r.db.Where("id = ?", id).First(&prod).Error
	if err != nil {
		return nil, err
	}
	return &prod, nil
}

// GetProductLineByID 根据 ID 获取产品线
func (r *Repository) GetProductLineByID(id string) (*ProductLine, error) {
	var line ProductLine
	err := r.db.Where("id = ?", id).First(&line).Error
	if err != nil {
		return nil, err
	}
	return &line, nil
}

// GetCategoryByID 根据 ID 获取大类
func (r *Repository) GetCategoryByID(id string) (*Category, error) {
	var cat Category
	err := r.db.Preload("Lines").Where("id = ?", id).First(&cat).Error
	if err != nil {
		return nil, err
	}
	return &cat, nil
}

// GetProductsByProductLineID 获取产品线下的产品系列
func (r *Repository) GetProductsByProductLineID(lineID string) ([]Product, error) {
	var prods []Product
	err := r.db.Where("product_line_id = ?", lineID).Order("created_at ASC, id ASC").Find(&prods).Error
	return prods, err
}

// GetProductsByProductLineIDAndSeries 根据产品线和系列名称获取产品列表 (支持同一型号归属多个系列标签)
func (r *Repository) GetProductsByProductLineIDAndSeries(lineID, series string) ([]Product, error) {
	var prods []Product
	query := r.db.Where("product_line_id = ?", lineID)
	if series != "" {
		query = query.Where("instr(',' || navi_group || ',', ',' || ? || ',') > 0", series)
	}
	err := query.Order("created_at ASC, id ASC").Find(&prods).Error
	return prods, err
}

// GetSubModelsAndVersions 获取产品的子型号和版本
func (r *Repository) GetSubModelsAndVersions(productID string) ([]SubModel, []Version, error) {
	var subModels []SubModel
	var versions []Version
	if err := r.db.Where("product_id = ?", productID).Find(&subModels).Error; err != nil {
		return nil, nil, err
	}
	if err := r.db.Where("product_id = ?", productID).Find(&versions).Error; err != nil {
		return nil, nil, err
	}
	return subModels, versions, nil
}

// DocFilterQuery 文档筛选查询参数
type DocFilterQuery struct {
	CategoryID       string `form:"categoryId" json:"categoryId"`
	ProductLineID    string `form:"productLineId" json:"productLineId"`
	Series           string `form:"series" json:"series"`           // 产品系列（如：园区交换机、园区网络解决方案等）
	ProductID        string `form:"productId" json:"productId"`        // 具体产品型号
	VersionID        string `form:"versionId" json:"versionId"`
	SubModelID       string `form:"subModelId" json:"subModelId"`
	DocType          string `form:"docType" json:"docType"`          // 全部, HDX, CHM, PDF, 多媒体 等
	DocCategory      string `form:"docCategory" json:"docCategory"`      // 产品文档包, 资料书架, 方案概述, 特性描述 等
	DocCategoryGroup string `form:"docCategoryGroup" json:"docCategoryGroup"` // 文档合集, 了解产品, 了解方案 等
	IsDownloaded     *int   `form:"isDownloaded" json:"isDownloaded"`     // 0 或 1，空表示全部
	Keyword          string `form:"keyword" json:"keyword"`
	IsRegex          bool   `form:"isRegex" json:"isRegex"`          // 是否开启正则表达式搜索
	Page             int    `form:"page,default=1" json:"page"`
	PageSize         int    `form:"pageSize,default=20" json:"pageSize"`
}

// DocFilterResult 文档筛选分页返回
type DocFilterResult struct {
	Total    int64      `json:"total"`
	Page     int        `json:"page"`
	PageSize int        `json:"pageSize"`
	Items    []Document `json:"items"`
}

// buildDocFilterQuery 构造文档组合筛选的 GORM 查询对象
func (r *Repository) buildDocFilterQuery(q DocFilterQuery) (*gorm.DB, error) {
	query := r.db.Model(&Document{})

	if q.ProductID != "" {
		query = query.Where("product_id = ?", q.ProductID)
	} else if q.Series != "" && q.ProductLineID != "" {
		// 根据产品线与系列过滤 (支持同一型号多系列标签)
		var pids []string
		r.db.Model(&Product{}).Where("product_line_id = ? AND instr(',' || navi_group || ',', ',' || ? || ',') > 0", q.ProductLineID, q.Series).Pluck("id", &pids)
		if len(pids) > 0 {
			query = query.Where("product_id IN ?", pids)
		} else {
			return nil, nil
		}
	} else if q.ProductLineID != "" {
		// 根据产品线过滤
		var pids []string
		r.db.Model(&Product{}).Where("product_line_id = ?", q.ProductLineID).Pluck("id", &pids)
		if len(pids) > 0 {
			query = query.Where("product_id IN ?", pids)
		} else {
			return nil, nil
		}
	} else if q.CategoryID != "" {
		// 根据产品大类过滤
		var lineIDs []string
		r.db.Model(&ProductLine{}).Where("category_id = ?", q.CategoryID).Pluck("id", &lineIDs)
		if len(lineIDs) > 0 {
			var pids []string
			r.db.Model(&Product{}).Where("product_line_id IN ?", lineIDs).Pluck("id", &pids)
			if len(pids) > 0 {
				query = query.Where("product_id IN ?", pids)
			} else {
				return nil, nil
			}
		} else {
			return nil, nil
		}
	}

	if q.VersionID != "" {
		query = query.Where("version_id = ?", q.VersionID)
	}
	if q.SubModelID != "" {
		query = query.Where("sub_model_id = ?", q.SubModelID)
	}
	if q.DocType != "" && strings.ToUpper(q.DocType) != "ALL" {
		query = query.Where("doc_type = ? OR UPPER(doc_type) = ?", q.DocType, strings.ToUpper(q.DocType))
	}
	if q.DocCategory != "" && strings.ToUpper(q.DocCategory) != "ALL" {
		query = query.Where("doc_category = ?", q.DocCategory)
	}
	if q.DocCategoryGroup != "" && strings.ToUpper(q.DocCategoryGroup) != "ALL" {
		query = query.Where("doc_category_group = ?", q.DocCategoryGroup)
	}
	if q.IsDownloaded != nil {
		query = query.Where("is_downloaded = ?", *q.IsDownloaded)
	}

	return query, nil
}

// QueryDocumentNIDs 获取当前筛选条件下的所有文档 NID 列表（用于跨页全选与批量下载）
func (r *Repository) QueryDocumentNIDs(q DocFilterQuery) ([]string, error) {
	query, err := r.buildDocFilterQuery(q)
	if err != nil {
		return nil, err
	}
	if query == nil {
		return []string{}, nil
	}

	kwText := strings.TrimSpace(q.Keyword)
	isRegexSearch := q.IsRegex || strings.HasPrefix(kwText, "regex:")
	if strings.HasPrefix(kwText, "regex:") {
		kwText = strings.TrimPrefix(kwText, "regex:")
		kwText = strings.TrimSpace(kwText)
	}

	// 1. 正则表达式模式
	if isRegexSearch && kwText != "" {
		re, err := regexp.Compile("(?i)" + kwText)
		if err != nil {
			return []string{}, nil
		}
		var candidateDocs []Document
		if err := query.Find(&candidateDocs).Error; err != nil {
			return nil, err
		}
		var nids []string
		for _, d := range candidateDocs {
			if re.MatchString(d.Name) ||
				re.MatchString(d.FileName) ||
				re.MatchString(d.ProductName) ||
				re.MatchString(d.NID) ||
				re.MatchString(d.DocCategory) ||
				re.MatchString(d.DocCategoryGroup) ||
				re.MatchString(d.ProductLineName) ||
				re.MatchString(d.CategoryName) {
				nids = append(nids, d.NID)
			}
		}
		return nids, nil
	}

	// 2. 多关键词 AND 模式
	if kwText != "" {
		tokens := strings.Fields(kwText)
		for _, token := range tokens {
			kw := "%" + token + "%"
			query = query.Where("(name LIKE ? OR file_name LIKE ? OR product_name LIKE ? OR nid LIKE ? OR doc_category LIKE ? OR doc_category_group LIKE ? OR product_line_name LIKE ? OR category_name LIKE ?)",
				kw, kw, kw, kw, kw, kw, kw, kw)
		}
	}

	var nids []string
	if err := query.Pluck("nid", &nids).Error; err != nil {
		return nil, err
	}
	return nids, nil
}

// QueryDocuments 多条件组合筛选文档 (支持多关键词 AND 检索与正则表达式高级搜索)
func (r *Repository) QueryDocuments(q DocFilterQuery) (*DocFilterResult, error) {
	query, err := r.buildDocFilterQuery(q)
	if err != nil {
		return nil, err
	}
	if query == nil {
		return &DocFilterResult{Total: 0, Page: q.Page, PageSize: q.PageSize, Items: []Document{}}, nil
	}

	if q.Page <= 0 {
		q.Page = 1
	}
	if q.PageSize <= 0 {
		q.PageSize = 20
	}
	offset := (q.Page - 1) * q.PageSize

	kwText := strings.TrimSpace(q.Keyword)
	isRegexSearch := q.IsRegex || strings.HasPrefix(kwText, "regex:")
	if strings.HasPrefix(kwText, "regex:") {
		kwText = strings.TrimPrefix(kwText, "regex:")
		kwText = strings.TrimSpace(kwText)
	}

	// ---------------- 1. 正则表达式搜索模式 ----------------
	if isRegexSearch && kwText != "" {
		re, err := regexp.Compile("(?i)" + kwText)
		if err != nil {
			logger.Warn("用户输入的正则表达式不合法", zap.String("pattern", kwText), zap.Error(err))
			return &DocFilterResult{Total: 0, Page: q.Page, PageSize: q.PageSize, Items: []Document{}}, nil
		}

		var candidateDocs []Document
		if err := query.Order("is_downloaded DESC, is_new_version DESC, publish_date DESC, name ASC").Find(&candidateDocs).Error; err != nil {
			return nil, err
		}

		var matchedDocs []Document
		for _, d := range candidateDocs {
			if re.MatchString(d.Name) ||
				re.MatchString(d.FileName) ||
				re.MatchString(d.ProductName) ||
				re.MatchString(d.NID) ||
				re.MatchString(d.DocCategory) ||
				re.MatchString(d.DocCategoryGroup) ||
				re.MatchString(d.ProductLineName) ||
				re.MatchString(d.CategoryName) {
				matchedDocs = append(matchedDocs, d)
			}
		}

		total := int64(len(matchedDocs))
		var docs []Document
		if offset >= len(matchedDocs) {
			docs = []Document{}
		} else {
			end := offset + q.PageSize
			if end > len(matchedDocs) {
				end = len(matchedDocs)
			}
			docs = matchedDocs[offset:end]
		}

		r.fillHasLocalOlderVersion(docs)
		return &DocFilterResult{
			Total:    total,
			Page:     q.Page,
			PageSize: q.PageSize,
			Items:    docs,
		}, nil
	}

	// ---------------- 2. 多关键词 AND 联合搜索模式 (空格分隔多个关键词) ----------------
	if kwText != "" {
		tokens := strings.Fields(kwText)
		for _, token := range tokens {
			kw := "%" + token + "%"
			query = query.Where("(name LIKE ? OR file_name LIKE ? OR product_name LIKE ? OR nid LIKE ? OR doc_category LIKE ? OR doc_category_group LIKE ? OR product_line_name LIKE ? OR category_name LIKE ?)",
				kw, kw, kw, kw, kw, kw, kw, kw)
		}
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, err
	}

	var docs []Document
	err = query.Order("is_downloaded DESC, is_new_version DESC, publish_date DESC, name ASC").Offset(offset).Limit(q.PageSize).Find(&docs).Error
	if err != nil {
		return nil, err
	}

	r.fillHasLocalOlderVersion(docs)

	return &DocFilterResult{
		Total:    total,
		Page:     q.Page,
		PageSize: q.PageSize,
		Items:    docs,
	}, nil
}

// fillHasLocalOlderVersion 针对当前页文档集合：
// 1. 为最新版本打标本地是否存在同系列历史旧版 (HasLocalOlderVersion)
// 2. 为非最新版本填充更高版本摘要提示 (LatestVersionHint / LatestVersionNID / IsCurrentBranchLatest)，避免日期更新但产品版本号较低时引起误解
func (r *Repository) fillHasLocalOlderVersion(docs []Document) {
	if len(docs) == 0 {
		return
	}

	var productIDs []string
	pidSet := make(map[string]bool)
	var oldDocNames []string
	oldNameSet := make(map[string]bool)
	var oldVersions []string
	oldVerSet := make(map[string]bool)
	for _, d := range docs {
		if d.ProductID != "" && !pidSet[d.ProductID] {
			pidSet[d.ProductID] = true
			productIDs = append(productIDs, d.ProductID)
		}
		if !d.IsNewVersion {
			if d.Name != "" && !oldNameSet[d.Name] {
				oldNameSet[d.Name] = true
				oldDocNames = append(oldDocNames, d.Name)
			}
			if d.VersionName != "" && !oldVerSet[d.VersionName] {
				oldVerSet[d.VersionName] = true
				oldVersions = append(oldVersions, d.VersionName)
			}
		}
	}

	var siblingDocs []Document
	if len(productIDs) > 0 {
		q := r.db.Model(&Document{}).
			Select("nid, product_id, product_name, version_name, lib_id, lib_version, lang, name, doc_type, publish_date, publish_time, is_new_version, is_downloaded")
		if len(oldVersions) > 0 {
			q = q.Where("product_id IN ? AND (is_downloaded = 1 OR is_new_version = 1 OR version_name IN ?)", productIDs, oldVersions)
		} else {
			q = q.Where("product_id IN ? AND (is_downloaded = 1 OR is_new_version = 1)", productIDs)
		}
		q.Find(&siblingDocs)
	}

	// 跨产品 ID 同名手册补充检索（如 S1700/S3700 共用文档包但归属不同 product_id）
	seenNID := make(map[string]bool, len(siblingDocs))
	for _, sd := range siblingDocs {
		seenNID[sd.NID] = true
	}
	if len(oldDocNames) > 0 {
		var crossDocs []Document
		r.db.Model(&Document{}).
			Where("name IN ? AND is_new_version = 1", oldDocNames).
			Select("nid, product_id, product_name, version_name, lib_id, lib_version, lang, name, doc_type, publish_date, publish_time, is_new_version, is_downloaded").
			Find(&crossDocs)
		for _, cd := range crossDocs {
			if !seenNID[cd.NID] {
				seenNID[cd.NID] = true
				siblingDocs = append(siblingDocs, cd)
			}
		}
	}

	downloadedGroupMap := make(map[string][]Document)
	latestByProdGroup := make(map[string][]Document)
	latestByNameGroup := make(map[string][]Document)
	allByProdGroup := make(map[string][]Document)

	for _, sd := range siblingDocs {
		baseKey := calcBaseGroupKey(sd.Name, sd.DocType)
		pKey := sd.ProductID + "::" + baseKey
		allByProdGroup[pKey] = append(allByProdGroup[pKey], sd)
		if sd.IsDownloaded == 1 {
			downloadedGroupMap[pKey] = append(downloadedGroupMap[pKey], sd)
		}
		if sd.IsNewVersion {
			latestByProdGroup[pKey] = append(latestByProdGroup[pKey], sd)
			latestByNameGroup[baseKey] = append(latestByNameGroup[baseKey], sd)
		}
	}

	toVerInfo := func(d Document) version.DocVersionInfo {
		return version.DocVersionInfo{
			LibName:        d.Name,
			LibID:          d.LibID,
			ProductVersion: version.NormalizeProductVersion(d.VersionName, d.Name),
			LibVersion:     d.LibVersion,
			IssueDate:      d.PublishDate,
			PublishTime:    d.PublishTime,
		}
	}

	for i := range docs {
		baseKey := calcBaseGroupKey(docs[i].Name, docs[i].DocType)
		pKey := docs[i].ProductID + "::" + baseKey

		if docs[i].IsNewVersion {
			if dlist, ok := downloadedGroupMap[pKey]; ok {
				curInfo := toVerInfo(docs[i])
				for _, dl := range dlist {
					if dl.NID != docs[i].NID || version.CompareDocVersion(toVerInfo(dl), curInfo) < 0 {
						docs[i].HasLocalOlderVersion = true
						break
					}
				}
			}
			continue
		}

		// 非最新版本：查找同系列（同语言优先）中版本最高的候选文档，用于向前端解释为何标记为旧版
		candidates := latestByProdGroup[pKey]
		if len(candidates) == 0 {
			candidates = latestByNameGroup[baseKey]
		}
		curInfo := toVerInfo(docs[i])
		var best *Document
		var bestInfo version.DocVersionInfo
		for idx := range candidates {
			cand := candidates[idx]
			if cand.NID == docs[i].NID {
				continue
			}
			if docs[i].Lang != "" && cand.Lang != "" && !strings.EqualFold(docs[i].Lang, cand.Lang) {
				continue
			}
			cInfo := toVerInfo(cand)
			if version.CompareDocVersion(cInfo, curInfo) > 0 {
				if best == nil || version.CompareDocVersion(cInfo, bestInfo) > 0 {
					cCopy := cand
					best = &cCopy
					bestInfo = cInfo
				}
			}
		}
		if best != nil {
			docs[i].LatestVersionNID = best.NID
			curVer := curInfo.ProductVersion
			bestVer := bestInfo.ProductVersion
			sameBranch := curVer != "" && bestVer != "" && strings.EqualFold(curVer, bestVer)
			if !sameBranch && curVer != "" && bestVer != "" {
				// 更高产品版本（如 26.1.0 > 25.3.0）：确认在当前分支内是否存在更新修订
				docs[i].IsCurrentBranchLatest = true
				for idx := range allByProdGroup[pKey] {
					cand := allByProdGroup[pKey][idx]
					if cand.NID == docs[i].NID {
						continue
					}
					if docs[i].Lang != "" && cand.Lang != "" && !strings.EqualFold(docs[i].Lang, cand.Lang) {
						continue
					}
					cInfo := toVerInfo(cand)
					if strings.EqualFold(cInfo.ProductVersion, curVer) && version.CompareDocVersion(cInfo, curInfo) > 0 {
						docs[i].IsCurrentBranchLatest = false
						break
					}
				}
			}

			var parts []string
			if bestVer != "" {
				parts = append(parts, bestVer)
			}
			if best.LibVersion != "" {
				parts = append(parts, "修订"+best.LibVersion)
			}
			if best.PublishDate != "" {
				parts = append(parts, best.PublishDate)
			}
			prefix := "存在更高产品版本"
			if sameBranch {
				prefix = "同版本存在新修订"
			}
			if len(parts) > 0 {
				docs[i].LatestVersionHint = prefix + ": " + strings.Join(parts, " · ")
			} else {
				docs[i].LatestVersionHint = prefix + ": " + best.NID
			}
		}
	}
}

// GetDocCategories 获取数据库中已有的所有资料分类标签列表（如：产品文档包、资料书架、方案概述、特性描述等）
func (r *Repository) GetDocCategories(productID, productLineID, categoryID string) ([]string, error) {
	query := r.db.Model(&Document{}).Where("doc_category != '' AND doc_category IS NOT NULL")
	if productID != "" {
		query = query.Where("product_id = ?", productID)
	} else if productLineID != "" {
		var pids []string
		r.db.Model(&Product{}).Where("product_line_id = ?", productLineID).Pluck("id", &pids)
		if len(pids) > 0 {
			query = query.Where("product_id IN ?", pids)
		}
	} else if categoryID != "" {
		var lineIDs []string
		r.db.Model(&ProductLine{}).Where("category_id = ?", categoryID).Pluck("id", &lineIDs)
		if len(lineIDs) > 0 {
			var pids []string
			r.db.Model(&Product{}).Where("product_line_id IN ?", lineIDs).Pluck("id", &pids)
			if len(pids) > 0 {
				query = query.Where("product_id IN ?", pids)
			}
		}
	}
	var cats []string
	err := query.Distinct("doc_category").Pluck("doc_category", &cats).Error
	return cats, err
}

// GetDocumentByNID 根据 nid 获取单个文档
func (r *Repository) GetDocumentByNID(nid string) (*Document, error) {
	var doc Document
	err := r.db.Where("nid = ?", nid).First(&doc).Error
	if err != nil {
		return nil, err
	}
	return &doc, nil
}

// UpdateDocDownloaded 更新文档下载状态与本地路径
func (r *Repository) UpdateDocDownloaded(nid string, isDownloaded int, localPath string) error {
	return r.db.Model(&Document{}).Where("nid = ?", nid).Updates(map[string]interface{}{
		"is_downloaded": isDownloaded,
		"local_path":    localPath,
		"updated_at":    time.Now(),
	}).Error
}

// SyncDownloadedDocs 全量同步已下载文档状态（双向对齐：匹配到的打标 1，磁盘不存在的重置为 0）
func (r *Repository) SyncDownloadedDocs(nidPathMap map[string]string) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		now := time.Now()

		// 1. 如果匹配结果为空，说明本地无任何已下载文档，全部置 0
		if len(nidPathMap) == 0 {
			return tx.Model(&Document{}).Where("is_downloaded = ?", 1).Updates(map[string]interface{}{
				"is_downloaded": 0,
				"local_path":    "",
				"updated_at":    now,
			}).Error
		}

		// 2. 提取匹配的 NID 列表
		matchedNIDs := make([]string, 0, len(nidPathMap))
		for nid := range nidPathMap {
			matchedNIDs = append(matchedNIDs, nid)
		}

		// 3. 将不在 matchedNIDs 范围内但此前被标记为已下载的文档重置为 0
		if err := tx.Model(&Document{}).Where("is_downloaded = ? AND nid NOT IN ?", 1, matchedNIDs).Updates(map[string]interface{}{
			"is_downloaded": 0,
			"local_path":    "",
			"updated_at":    now,
		}).Error; err != nil {
			return err
		}

		// 4. 批量更新当前匹配到的文档为已下载
		for nid, path := range nidPathMap {
			if err := tx.Model(&Document{}).Where("nid = ?", nid).Updates(map[string]interface{}{
				"is_downloaded": 1,
				"local_path":    path,
				"updated_at":    now,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// BatchUpdateDocsDownloaded 批量更新文档已下载状态（事务批处理防锁库与提升写入性能）
func (r *Repository) BatchUpdateDocsDownloaded(nidPathMap map[string]string) error {
	if len(nidPathMap) == 0 {
		return nil
	}
	return r.db.Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		for nid, path := range nidPathMap {
			if err := tx.Model(&Document{}).Where("nid = ?", nid).Updates(map[string]interface{}{
				"is_downloaded": 1,
				"local_path":    path,
				"updated_at":    now,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// ResetAllDocsDownloaded 重置所有文档的已下载状态为 0 (带 Where 条件规避 GORM v2 安全更新拦截)
func (r *Repository) ResetAllDocsDownloaded() error {
	return r.db.Model(&Document{}).Where("is_downloaded = ?", 1).Updates(map[string]interface{}{
		"is_downloaded": 0,
		"local_path":    "",
		"updated_at":    time.Now(),
	}).Error
}

// CreateDownloadTask 创建或更新下载任务
func (r *Repository) CreateDownloadTask(task *DownloadTask) error {
	return r.db.Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Create(task).Error
}

// GetDownloadTaskByID 根据 ID 精确获取单个下载任务 (主键索引查询)
func (r *Repository) GetDownloadTaskByID(id string) (*DownloadTask, error) {
	var task DownloadTask
	err := r.db.Where("id = ?", id).First(&task).Error
	if err != nil {
		return nil, err
	}
	return &task, nil
}

// UpdateDownloadTaskProgress 更新下载任务进度与路径 (可选附带 savePath 与 fileName)
func (r *Repository) UpdateDownloadTaskProgress(id string, downloaded int64, total int64, progress float64, speed float64, status int, errMsg string, extra ...string) error {
	updates := map[string]interface{}{
		"downloaded_bytes": downloaded,
		"total_bytes":      total,
		"progress":         progress,
		"speed_kbps":       speed,
		"status":           status,
		"error_msg":        errMsg,
		"updated_at":       time.Now(),
	}
	if len(extra) > 0 && extra[0] != "" {
		updates["save_path"] = extra[0]
	}
	if len(extra) > 1 && extra[1] != "" {
		updates["file_name"] = extra[1]
	}
	return r.db.Model(&DownloadTask{}).Where("id = ?", id).Updates(updates).Error
}

// GetAllDownloadTasks 获取所有未移入回收站的下载任务 (下载中与排队中置顶，已完成排在最后，并自动回填对齐已完成任务的本地文件路径)
func (r *Repository) GetAllDownloadTasks() ([]DownloadTask, error) {
	var tasks []DownloadTask
	err := r.db.Where("deleted_at_soft IS NULL").Order(`
		CASE status 
			WHEN 1 THEN 1 
			WHEN 0 THEN 2 
			WHEN 4 THEN 3 
			WHEN 3 THEN 4 
			WHEN 2 THEN 5 
			ELSE 6 
		END ASC,
		CASE WHEN status = 2 THEN updated_at END DESC,
		created_at ASC, id ASC`).Find(&tasks).Error
	if err != nil {
		return nil, err
	}

	// 自动补偿与对齐已完成任务的保存路径 (若历史记录中 save_path 为空，则从关联文档表回填)
	for i := range tasks {
		if tasks[i].SavePath == "" && tasks[i].DocNID != "" {
			var doc Document
			if err := r.db.Select("local_path, file_name").Where("nid = ?", tasks[i].DocNID).First(&doc).Error; err == nil {
				if doc.LocalPath != "" {
					tasks[i].SavePath = doc.LocalPath
					_ = r.db.Model(&DownloadTask{}).Where("id = ?", tasks[i].ID).Update("save_path", doc.LocalPath)
				}
				if tasks[i].FileName == "" && doc.FileName != "" {
					tasks[i].FileName = doc.FileName
					_ = r.db.Model(&DownloadTask{}).Where("id = ?", tasks[i].ID).Update("file_name", doc.FileName)
				}
			}
		}
	}

	return tasks, nil
}

// UpdateDownloadTaskDiagnostics 更新下载任务错误码、跳转指引、SHA256 与校验状态
func (r *Repository) UpdateDownloadTaskDiagnostics(id, errCode, redirectURL, sha256Hex, verifyStatus string) error {
	return r.db.Model(&DownloadTask{}).Where("id = ?", id).Updates(map[string]interface{}{
		"error_code":    errCode,
		"redirect_url":  redirectURL,
		"sha256":        sha256Hex,
		"verify_status": verifyStatus,
		"updated_at":    time.Now(),
	}).Error
}

// SyncLocalLibraries 全量同步本地解析出的文档库记录（保留已有升级与下线检测状态）
func (r *Repository) SyncLocalLibraries(libs []LocalLibrary) error {
	return r.db.Transaction(func(tx *gorm.DB) error {
		if len(libs) == 0 {
			return tx.Where("1 = 1").Delete(&LocalLibrary{}).Error
		}
		ids := make([]string, 0, len(libs))
		for _, lib := range libs {
			ids = append(ids, lib.ID)
		}
		if err := tx.Where("id NOT IN ?", ids).Delete(&LocalLibrary{}).Error; err != nil {
			return err
		}
		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"file_path", "file_name", "file_size", "mod_time", "format",
				"lib_id", "lib_name", "lib_version", "lib_type", "project_id",
				"product_name", "product_version", "product_version_id", "upgrade_type",
				"issue_date", "lang",
				"customer_name", "home_page", "auto_update_to_me", "auto_update_from_me",
				"matched_nid", "updated_at",
			}),
		}).CreateInBatches(&libs, 100).Error
	})
}

// GetAllLocalLibraries 获取所有本地已解析文档库
func (r *Repository) GetAllLocalLibraries() ([]LocalLibrary, error) {
	var libs []LocalLibrary
	err := r.db.Order("product_name ASC, product_version DESC, lib_name ASC").Find(&libs).Error
	return libs, err
}

// GetLocalLibraryByID 按 ID 获取本地文档库
func (r *Repository) GetLocalLibraryByID(id string) (*LocalLibrary, error) {
	var lib LocalLibrary
	if err := r.db.Where("id = ?", id).First(&lib).Error; err != nil {
		return nil, err
	}
	return &lib, nil
}

// UpsertLocalLibrary 新增或更新单个本地文档库记录
func (r *Repository) UpsertLocalLibrary(lib *LocalLibrary) error {
	return r.db.Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Create(lib).Error
}

// DeleteDownloadTask 删除下载任务
func (r *Repository) DeleteDownloadTask(id string) error {
	return r.db.Where("id = ?", id).Delete(&DownloadTask{}).Error
}

// GetTrashedDownloadTasks 获取回收站中的下载任务
func (r *Repository) GetTrashedDownloadTasks() ([]DownloadTask, error) {
	var tasks []DownloadTask
	err := r.db.Where("deleted_at_soft IS NOT NULL").Order("deleted_at_soft DESC").Find(&tasks).Error
	return tasks, err
}

// SoftDeleteDownloadTask 软删除下载任务（移入回收站）
func (r *Repository) SoftDeleteDownloadTask(id string) error {
	now := time.Now()
	return r.db.Model(&DownloadTask{}).Where("id = ?", id).Updates(map[string]interface{}{
		"deleted_at_soft": &now,
		"updated_at":      now,
	}).Error
}

// RestoreDownloadTask 从回收站还原下载任务
func (r *Repository) RestoreDownloadTask(id string) error {
	return r.db.Model(&DownloadTask{}).Where("id = ?", id).Updates(map[string]interface{}{
		"deleted_at_soft": nil,
		"updated_at":      time.Now(),
	}).Error
}

// PermanentDeleteDownloadTask 永久删除下载任务记录
func (r *Repository) PermanentDeleteDownloadTask(id string) error {
	return r.db.Where("id = ?", id).Delete(&DownloadTask{}).Error
}

// ClearDownloadTasks 按范围一键清空下载任务记录（仅删除数据库记录，绝不删除本地文件）
// 支持 scope: all(默认，清空队列全部非回收站记录) | completed | failed | pending | downloading | trash
func (r *Repository) ClearDownloadTasks(scope string) ([]string, int64, error) {
	normScope := strings.ToLower(strings.TrimSpace(scope))
	if normScope == "" {
		normScope = "all"
	}

	var deletedIDs []string
	var affected int64

	err := r.db.Transaction(func(tx *gorm.DB) error {
		q := tx.Model(&DownloadTask{})
		switch normScope {
		case "all":
			q = q.Where("deleted_at_soft IS NULL")
		case "completed":
			q = q.Where("deleted_at_soft IS NULL AND status = ?", 2)
		case "failed":
			q = q.Where("deleted_at_soft IS NULL AND status IN ?", []int{3, 4})
		case "pending":
			q = q.Where("deleted_at_soft IS NULL AND status = ?", 0)
		case "downloading":
			q = q.Where("deleted_at_soft IS NULL AND status = ?", 1)
		case "trash":
			q = q.Where("deleted_at_soft IS NOT NULL")
		default:
			return gorm.ErrInvalidData
		}

		if err := q.Pluck("id", &deletedIDs).Error; err != nil {
			return err
		}
		if len(deletedIDs) == 0 {
			return nil
		}

		res := tx.Where("id IN ?", deletedIDs).Delete(&DownloadTask{})
		if res.Error != nil {
			return res.Error
		}
		affected = res.RowsAffected
		return nil
	})
	if err != nil {
		logger.Error("清空下载任务记录失败", zap.String("scope", normScope), zap.Error(err))
		return nil, 0, err
	}
	logger.Info("已清空下载任务数据库记录（本地文件保持不变）",
		zap.String("scope", normScope),
		zap.Int64("clearedCount", affected),
	)
	return deletedIDs, affected, nil
}

// FindDuplicateDownloadTask 检索是否已有同名或同直链的未删除任务
func (r *Repository) FindDuplicateDownloadTask(fileName, downloadURL string) (*DownloadTask, error) {
	var task DownloadTask
	q := r.db.Where("deleted_at_soft IS NULL")
	if fileName != "" && downloadURL != "" {
		q = q.Where("file_name = ? OR download_url = ?", fileName, downloadURL)
	} else if downloadURL != "" {
		q = q.Where("download_url = ?", downloadURL)
	} else if fileName != "" {
		q = q.Where("file_name = ?", fileName)
	} else {
		return nil, gorm.ErrRecordNotFound
	}
	if err := q.First(&task).Error; err != nil {
		return nil, err
	}
	return &task, nil
}

// UpdateDownloadTaskUnzipPath 更新下载任务解压目录
func (r *Repository) UpdateDownloadTaskUnzipPath(id, unzipPath string) error {
	return r.db.Model(&DownloadTask{}).Where("id = ?", id).Updates(map[string]interface{}{
		"unzip_path": unzipPath,
		"updated_at": time.Now(),
	}).Error
}

// GetCertificate 获取 HOUP mTLS 客户端证书
func (r *Repository) GetCertificate(id string) (*Certificate, error) {
	var cert Certificate
	if err := r.db.Where("id = ?", id).First(&cert).Error; err != nil {
		return nil, err
	}
	return &cert, nil
}

// SaveCertificate 保存或更新 HOUP mTLS 客户端证书
func (r *Repository) SaveCertificate(cert *Certificate) error {
	return r.db.Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Create(cert).Error
}

const MaxFavoriteDocs = 200

// AddFavorite 添加或更新收藏文档（新增时在互斥锁与事务内原子校验 200 条上限）
func (r *Repository) AddFavorite(fav *FavoriteDoc) error {
	if fav == nil || strings.TrimSpace(fav.NID) == "" {
		return fmt.Errorf("收藏文档 NID 不能为空")
	}
	r.favMu.Lock()
	defer r.favMu.Unlock()

	return r.db.Transaction(func(tx *gorm.DB) error {
		var existing int64
		if err := tx.Model(&FavoriteDoc{}).Where("nid = ?", fav.NID).Count(&existing).Error; err != nil {
			return err
		}
		if existing == 0 {
			var total int64
			if err := tx.Model(&FavoriteDoc{}).Count(&total).Error; err != nil {
				return err
			}
			if total >= MaxFavoriteDocs {
				return fmt.Errorf("收藏文档数量已达上限 (%d 条)，请先清理后再添加", MaxFavoriteDocs)
			}
		}
		return tx.Clauses(clause.OnConflict{
			UpdateAll: true,
		}).Create(fav).Error
	})
}

// HasFavorite 检查文档是否已收藏
func (r *Repository) HasFavorite(nid string) bool {
	var cnt int64
	if err := r.db.Model(&FavoriteDoc{}).Where("nid = ?", strings.TrimSpace(nid)).Count(&cnt).Error; err != nil {
		return false
	}
	return cnt > 0
}

// RemoveFavorite 取消收藏文档
func (r *Repository) RemoveFavorite(nid string) error {
	return r.db.Where("nid = ?", nid).Delete(&FavoriteDoc{}).Error
}

// GetAllFavorites 获取全部收藏文档
func (r *Repository) GetAllFavorites() ([]FavoriteDoc, error) {
	var list []FavoriteDoc
	err := r.db.Order("updated_at DESC").Find(&list).Error
	return list, err
}

// SaveOfflineQueueItems 批量保存或更新云端离线下载队列暂存条目
func (r *Repository) SaveOfflineQueueItems(items []OfflineQueueItem) error {
	if len(items) == 0 {
		return nil
	}
	return r.db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"file_name", "download_url", "task_type", "offering_dir",
			"repeated", "status", "updated_at",
		}),
	}).CreateInBatches(&items, 100).Error
}

// ListOfflineQueueItems 获取全部本地暂存的云端离线下载条目
func (r *Repository) ListOfflineQueueItems() ([]OfflineQueueItem, error) {
	var list []OfflineQueueItem
	err := r.db.Order("updated_at DESC, created_at DESC").Find(&list).Error
	return list, err
}

// GetOfflineQueueItemsByIDs 按 ID 列表获取暂存的云端离线下载条目
func (r *Repository) GetOfflineQueueItemsByIDs(ids []string) ([]OfflineQueueItem, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var list []OfflineQueueItem
	err := r.db.Where("id IN ?", ids).Find(&list).Error
	return list, err
}

// DeleteOfflineQueueItems 按 ID 列表删除暂存条目
func (r *Repository) DeleteOfflineQueueItems(ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	res := r.db.Where("id IN ?", ids).Delete(&OfflineQueueItem{})
	return res.RowsAffected, res.Error
}

// ClearOfflineQueueItems 清空全部本地暂存的云端离线下载条目
func (r *Repository) ClearOfflineQueueItems() (int64, error) {
	res := r.db.Where("1 = 1").Delete(&OfflineQueueItem{})
	return res.RowsAffected, res.Error
}

// UpdateLocalLibraryUpgradeStatus 更新本地文档库升级与下线检测状态（全字段兼容接口）
func (r *Repository) UpdateLocalLibraryUpgradeStatus(id string, hasUpgrade bool, latestVer, latestURL string, isOffline bool) error {
	return r.db.Model(&LocalLibrary{}).Where("id = ?", id).Updates(map[string]interface{}{
		"has_upgrade":           hasUpgrade,
		"latest_online_version": latestVer,
		"latest_download_url":   latestURL,
		"is_offline":            isOffline,
		"updated_at":            time.Now(),
	}).Error
}

// UpdateLocalLibraryUpgradeOnly 仅更新本地文档库升级状态字段，避免与下线巡检任务相互覆盖
func (r *Repository) UpdateLocalLibraryUpgradeOnly(id string, hasUpgrade bool, latestVer, latestURL string) error {
	return r.db.Model(&LocalLibrary{}).Where("id = ?", id).Updates(map[string]interface{}{
		"has_upgrade":           hasUpgrade,
		"latest_online_version": latestVer,
		"latest_download_url":   latestURL,
		"updated_at":            time.Now(),
	}).Error
}

// UpdateLocalLibraryOfflineOnly 仅更新本地文档库下线状态字段，避免与升级巡检任务相互覆盖
func (r *Repository) UpdateLocalLibraryOfflineOnly(id string, isOffline bool) error {
	return r.db.Model(&LocalLibrary{}).Where("id = ?", id).Updates(map[string]interface{}{
		"is_offline": isOffline,
		"updated_at": time.Now(),
	}).Error
}

// UpdateFavoriteLatestStatus 仅更新收藏文档的最新版本状态字段，避免整行覆写丢失并发修改
func (r *Repository) UpdateFavoriteLatestStatus(nid string, hasNew bool, latestVer, downloadURL, latestBrowseURL string) error {
	updates := map[string]interface{}{
		"has_new_version":   hasNew,
		"latest_version":    latestVer,
		"latest_browse_url": latestBrowseURL,
		"updated_at":        time.Now(),
	}
	if hasNew && strings.TrimSpace(downloadURL) != "" {
		updates["download_url"] = downloadURL
	}
	return r.db.Model(&FavoriteDoc{}).Where("nid = ?", nid).Updates(updates).Error
}

// BackupSQLite 使用 SQLite VACUUM INTO 执行无锁热备份
func (r *Repository) BackupSQLite(destPath string) error {
	return r.db.Exec("VACUUM INTO ?", destPath).Error
}

// GetSetting 获取配置
func (r *Repository) GetSetting(key, defaultVal string) string {
	var s Setting
	if err := r.db.Where("key = ?", key).First(&s).Error; err != nil {
		return defaultVal
	}
	return s.Value
}

// SetSetting 保存配置
func (r *Repository) SetSetting(key, val string) error {
	s := Setting{Key: key, Value: val, UpdatedAt: time.Now()}
	return r.db.Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Create(&s).Error
}

// GetStatistics 概览统计数据
func (r *Repository) GetStatistics() (map[string]interface{}, error) {
	var catCount, lineCount, prodCount, docCount, downloadedCount, taskCount int64
	r.db.Model(&Category{}).Count(&catCount)
	r.db.Model(&ProductLine{}).Count(&lineCount)
	r.db.Model(&Product{}).Count(&prodCount)
	r.db.Model(&Document{}).Count(&docCount)
	r.db.Model(&Document{}).Where("is_downloaded = 1").Count(&downloadedCount)
	r.db.Model(&DownloadTask{}).Count(&taskCount)

	return map[string]interface{}{
		"categories": catCount,
		"lines":      lineCount,
		"products":   prodCount,
		"documents":  docCount,
		"downloaded": downloadedCount,
		"tasks":      taskCount,
	}, nil
}
