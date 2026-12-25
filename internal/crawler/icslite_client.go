package crawler

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
	"hwdocsdown/internal/version"
)

const (
	icsLiteBaseURL          = "https://support.huawei.com"
	icsLiteProdNamesPath    = "/icsliteweb/api/clientdocinfo/getprodnames?lang=all&domaintype=all"
	icsLiteProdVersPath     = "/icsliteweb/api/clientdocinfo/getprodvers"
	icsLiteDocInfosPath     = "/icsliteweb/api/clientdocinfo/getdocinfos"
	icsLiteOfficeDocsPath   = "/icsliteweb/api/clientdocinfo/getofficedocinfos"
	icsLiteDocByNIDsPath    = "/icsliteweb/rest/v1/getdocinfosbynids"
	icsLiteDocOfflinePath   = "/icsliteweb/rest/v1/docofflineinfos"
	icsLiteProdNameCacheTTL = 6 * time.Hour
	icsLiteOfflineBatchSize = 10
)

var reURLNID = regexp.MustCompile(`(?i)[?&]nid=([^&]+)`)

// ICSLiteNetworkInfo 对应 ICSLite NetworkInfoDto（网元关联文档包）
type ICSLiteNetworkInfo struct {
	ProductName    string `json:"productName"`
	ProductVersion string `json:"productVersion"`
	ProjectID      string `json:"projectId"`
	LibName        string `json:"libName"`
	LibVersion     string `json:"libVersion"`
	Lang           string `json:"lang"`
	PackageSize    string `json:"packageSize"`
	IssueDate      string `json:"issueDate"`
	DocDownloadURL string `json:"docDownloadUrl"`
	Place          string `json:"place"`
	OnlineURL      string `json:"onlineUrl"`
	UpdateType     string `json:"updateType"`
	LibID          string `json:"libId"`
}

// ICSLiteLibInfo 对应 ICSLite LibInfoDto（HDX/HWICS 文档包）
type ICSLiteLibInfo struct {
	ProductName      string               `json:"productName"`
	ProductVersion   string               `json:"productVersion"`
	ProjectID        string               `json:"projectId"`
	Lang             string               `json:"lang"`
	LibID            string               `json:"libId"`
	LibName          string               `json:"libName"`
	LibVersion       string               `json:"libVersion"`
	LibType          string               `json:"libType"`
	IssueDate        string               `json:"issueDate"`
	CustomerName     string               `json:"customerName"`
	AutoUpdateToMe   string               `json:"autoUpdateToMe"`
	AutoUpdateFromMe string               `json:"autoUpdateFromMe"`
	UpdateType       string               `json:"updateType"`
	UpgradeType      string               `json:"upgradeType"`
	PackageSize      string               `json:"packageSize"`
	DocDownloadURL   string               `json:"docDownloadUrl"`
	Place            string               `json:"place"`
	OnlineURL        string               `json:"onlineUrl"`
	LibPlatFormType  string               `json:"libPlatFormType"`
	NetworkInfoList  []ICSLiteNetworkInfo `json:"networkInfoList"`
}

// OfficeQueryReq 对应 ICSLite OfficeOnlineQueryDto
type OfficeQueryReq struct {
	DocName    string `json:"docName"`
	Lang       string `json:"lang"`
	DomainType string `json:"domainType"`
	DocType    string `json:"docType"`
	SortAsc    string `json:"sortAsc"`
	PageIndex  int    `json:"pageIndex"`
	PageSize   int    `json:"pageSize"`
}

// OfficeDocItem 对应 ICSLite OfficeDocInfoDto
type OfficeDocItem struct {
	DocName        string `json:"docName"`
	Lang           string `json:"lang"`
	ContentDef     string `json:"contentDef"`
	FileType       string `json:"fileType"`
	Mid            string `json:"mid"`
	NID            string `json:"nid"`
	IssueDate      string `json:"issueDate"`
	DocDownloadURL string `json:"docDownloadUrl"`
	OnlineURL      string `json:"onlineUrl"`
}

// OfficeTypeTerm 对应 ICSLite OfficeTypeTermDto
type OfficeTypeTerm struct {
	TypeID  string `json:"typeId"`
	ZhName  string `json:"zhName"`
	EnName  string `json:"enName"`
	Postfix string `json:"postfix"`
	Count   int    `json:"count"`
}

// OfficeQueryResp 对应 OfficeQueryResultDto
type OfficeQueryResp struct {
	Total    int              `json:"total"`
	Rows     []OfficeDocItem  `json:"rows"`
	TypeList []OfficeTypeTerm `json:"typeList"`
}

// OfflineCheckItem 对应 ICSLite OfflineQueryDto
type OfflineCheckItem struct {
	DocID     string `json:"docId"`
	LibID     string `json:"libId"`
	LibVer    string `json:"libVer,omitempty"`
	IssueDate string `json:"issueDate,omitempty"`
	ResType   string `json:"resType"` // "hdx" | "ics"
	Lang      string `json:"lang"`
}

// OfflineCheckResult 对应 ICSLite DocOfflineInfoDto
type OfflineCheckResult struct {
	DocID     string `json:"docId"`
	IsOffline bool   `json:"isOffline"`
}

// ICSLiteClient 华为官方 ICSLite 客户端接口集群（/icsliteweb/*）
type ICSLiteClient struct {
	httpClient *HttpClient
	repo       *store.Repository
	baseURL    string

	cacheMu        sync.RWMutex
	prodNamesCache []string
	prodNamesExp   time.Time
}

// NewICSLiteClient 创建 ICSLiteClient
func NewICSLiteClient(httpClient *HttpClient, repo *store.Repository) *ICSLiteClient {
	return &ICSLiteClient{
		httpClient: httpClient,
		repo:       repo,
		baseURL:    icsLiteBaseURL,
	}
}

// SetBaseURL 用于单元测试指向 httptest.Server
func (c *ICSLiteClient) SetBaseURL(baseURL string) {
	c.baseURL = strings.TrimRight(baseURL, "/")
}

// BuildICSLiteUserAgent 生成与官方 ICSLite 客户端一致的 User-Agent
func BuildICSLiteUserAgent(lang, scene string) string {
	if lang == "" {
		lang = "zh"
	}
	if scene != "carrier" {
		scene = "enterprise"
	}
	return fmt.Sprintf("ICS Lite / 26.2603.3;Windows 11;%s;%s;icslite_verify_version", lang, scene)
}

func (c *ICSLiteClient) doICSLiteReq(ctx context.Context, method, fullURL string, body []byte, contentType string) ([]byte, error) {
	headers := map[string]string{
		"User-Agent": BuildICSLiteUserAgent("zh", "enterprise"),
	}
	if contentType != "" {
		headers["Content-Type"] = contentType
	}
	return c.httpClient.DoRequestWithHeaders(ctx, method, fullURL, body, "https://support.huawei.com/", headers)
}

func normalizeLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "zh", "en":
		return strings.ToLower(strings.TrimSpace(lang))
	default:
		return "all"
	}
}

func normalizeDomain(domain string) string {
	switch strings.ToLower(strings.TrimSpace(domain)) {
	case "support", "supporte":
		return strings.ToLower(strings.TrimSpace(domain))
	default:
		return "all"
	}
}

// FetchProdNames 获取全量产品名列表（免鉴权，自带 6h 内存缓存）
func (c *ICSLiteClient) FetchProdNames(ctx context.Context) ([]string, error) {
	c.cacheMu.RLock()
	if len(c.prodNamesCache) > 0 && time.Now().Before(c.prodNamesExp) {
		out := make([]string, len(c.prodNamesCache))
		copy(out, c.prodNamesCache)
		c.cacheMu.RUnlock()
		return out, nil
	}
	c.cacheMu.RUnlock()

	fullURL := c.baseURL + icsLiteProdNamesPath
	body, err := c.doICSLiteReq(ctx, "GET", fullURL, nil, "")
	if err != nil {
		return nil, fmt.Errorf("获取全量产品名失败: %w", err)
	}

	var envelope struct {
		Code interface{} `json:"code"`
		Data []string    `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && envelope.Data != nil {
		c.setProdNamesCache(envelope.Data)
		return envelope.Data, nil
	}

	var direct []string
	if err := json.Unmarshal(body, &direct); err == nil {
		c.setProdNamesCache(direct)
		return direct, nil
	}
	return nil, fmt.Errorf("解析全量产品名 JSON 失败")
}

func (c *ICSLiteClient) setProdNamesCache(names []string) {
	c.cacheMu.Lock()
	c.prodNamesCache = make([]string, len(names))
	copy(c.prodNamesCache, names)
	c.prodNamesExp = time.Now().Add(icsLiteProdNameCacheTTL)
	c.cacheMu.Unlock()
}

// SuggestProdNames 基于最长公共子串 DP 算法实现产品名模糊联想（完整移植 OnlineQueryUtils.getMaxCommonSubStrLen）
func SuggestProdNames(query string, allNames []string, limit int) []string {
	q := strings.ToUpper(strings.TrimSpace(query))
	if q == "" || len(allNames) == 0 {
		return []string{}
	}

	type matchItem struct {
		name      string
		startIdx  int
		maxLength int
	}

	qRunes := []rune(q)
	qLen := len(qRunes)
	bestLen := 0
	var matches []matchItem
	seen := make(map[string]bool)

	for _, name := range allNames {
		if name == "" {
			continue
		}
		nRunes := []rune(strings.ToUpper(name))
		nLen := len(nRunes)
		dp := make([]int, qLen+1)
		maxL := 0
		startIdx := 0
		for i := 0; i < nLen; i++ {
			for j := qLen; j >= 1; j-- {
				if nRunes[i] == qRunes[j-1] {
					dp[j] = dp[j-1] + 1
					if dp[j] > maxL {
						maxL = dp[j]
						startIdx = i - maxL + 1
					}
				} else {
					dp[j] = 0
				}
			}
		}
		if maxL == 0 || maxL < bestLen {
			continue
		}
		if maxL > bestLen {
			bestLen = maxL
			matches = matches[:0]
			seen = make(map[string]bool)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		matches = append(matches, matchItem{name: name, startIdx: startIdx, maxLength: maxL})
	}

	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].startIdx != matches[j].startIdx {
			return matches[i].startIdx < matches[j].startIdx
		}
		return matches[i].name < matches[j].name
	})

	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	res := make([]string, len(matches))
	for i, m := range matches {
		res[i] = m.name
	}
	return res
}

// FetchProdVersions 获取指定产品全部版本清单
func (c *ICSLiteClient) FetchProdVersions(ctx context.Context, prodName, prodVer string) ([]string, error) {
	q := url.Values{}
	q.Set("prodname", strings.TrimSpace(prodName))
	q.Set("prodver", strings.TrimSpace(prodVer))
	q.Set("lang", "all")
	q.Set("domaintype", "all")

	fullURL := c.baseURL + icsLiteProdVersPath + "?" + q.Encode()
	body, err := c.doICSLiteReq(ctx, "GET", fullURL, nil, "")
	if err != nil {
		return nil, fmt.Errorf("获取产品版本列表失败: %w", err)
	}
	var env struct {
		Code interface{} `json:"code"`
		Data []string    `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err == nil && env.Data != nil {
		return env.Data, nil
	}
	var direct []string
	if err := json.Unmarshal(body, &direct); err == nil {
		return direct, nil
	}
	return nil, fmt.Errorf("解析产品版本列表 JSON 失败")
}

// FetchDocInfos 获取 HDX/HWICS 文档包列表（含直链、ZIP内路径 place、大小与网元包）
func (c *ICSLiteClient) FetchDocInfos(ctx context.Context, prodName, prodVer, lang, domainType string) ([]ICSLiteLibInfo, error) {
	q := url.Values{}
	q.Set("prodname", strings.TrimSpace(prodName))
	q.Set("prodver", strings.TrimSpace(prodVer))
	q.Set("lang", normalizeLang(lang))
	q.Set("domaintype", normalizeDomain(domainType))

	fullURL := c.baseURL + icsLiteDocInfosPath + "?" + q.Encode()
	body, err := c.doICSLiteReq(ctx, "GET", fullURL, nil, "")
	if err != nil {
		return nil, fmt.Errorf("获取 ICSLite 文档包列表失败: %w", err)
	}

	var env struct {
		Code interface{}      `json:"code"`
		Data []ICSLiteLibInfo `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err == nil && env.Data != nil {
		for i := range env.Data {
			normalizeLibInfoPlace(&env.Data[i])
		}
		return env.Data, nil
	}

	var envStr struct {
		Code interface{} `json:"code"`
		Data string      `json:"data"`
	}
	if err := json.Unmarshal(body, &envStr); err == nil && envStr.Data != "" {
		var list []ICSLiteLibInfo
		if err2 := json.Unmarshal([]byte(envStr.Data), &list); err2 == nil {
			for i := range list {
				normalizeLibInfoPlace(&list[i])
			}
			return list, nil
		}
	}

	return []ICSLiteLibInfo{}, nil
}

func normalizeLibInfoPlace(info *ICSLiteLibInfo) {
	if info.Place != "" && !strings.HasPrefix(info.Place, "/") {
		info.Place = "/" + info.Place
	}
	for i := range info.NetworkInfoList {
		if info.NetworkInfoList[i].Place != "" && !strings.HasPrefix(info.NetworkInfoList[i].Place, "/") {
			info.NetworkInfoList[i].Place = "/" + info.NetworkInfoList[i].Place
		}
	}
}

// FetchOfficeDocs 检索 PDF/Office/多媒体单文档
func (c *ICSLiteClient) FetchOfficeDocs(ctx context.Context, req OfficeQueryReq) (*OfficeQueryResp, error) {
	if req.PageIndex <= 0 {
		req.PageIndex = 1
	}
	if req.PageSize <= 0 {
		req.PageSize = 20
	}
	req.Lang = normalizeLang(req.Lang)
	req.DomainType = normalizeDomain(req.DomainType)

	form := url.Values{}
	form.Set("docName", req.DocName)
	form.Set("lang", req.Lang)
	form.Set("domainType", req.DomainType)
	form.Set("docType", req.DocType)
	form.Set("sortAsc", req.SortAsc)
	form.Set("pageIndex", strconv.Itoa(req.PageIndex))
	form.Set("pageSize", strconv.Itoa(req.PageSize))

	fullURL := c.baseURL + icsLiteOfficeDocsPath + "?" + form.Encode()
	body, err := c.doICSLiteReq(ctx, "POST", fullURL, nil, "application/x-www-form-urlencoded")
	if err != nil {
		return nil, fmt.Errorf("检索 Office 文档失败: %w", err)
	}

	var env struct {
		Code interface{} `json:"code"`
		Data struct {
			Total    int              `json:"total"`
			DocList  []OfficeDocItem  `json:"docList"`
			TypeList []OfficeTypeTerm `json:"typeList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("解析 Office 文档列表 JSON 失败: %w", err)
	}
	return &OfficeQueryResp{
		Total:    env.Data.Total,
		Rows:     env.Data.DocList,
		TypeList: env.Data.TypeList,
	}, nil
}

// FetchDocInfosByNIDs 按 NID 批量查询文档节点详情
func (c *ICSLiteClient) FetchDocInfosByNIDs(ctx context.Context, nids []string) ([]ICSLiteLibInfo, error) {
	if len(nids) == 0 {
		return []ICSLiteLibInfo{}, nil
	}
	payload, _ := json.Marshal(nids)
	fullURL := c.baseURL + icsLiteDocByNIDsPath
	body, err := c.doICSLiteReq(ctx, "POST", fullURL, payload, "application/json")
	if err != nil {
		return nil, fmt.Errorf("按 NID 批量查询文档失败: %w", err)
	}
	var env struct {
		Code interface{}      `json:"code"`
		Data []ICSLiteLibInfo `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("解析按 NID 文档响应失败: %w", err)
	}
	for i := range env.Data {
		normalizeLibInfoPlace(&env.Data[i])
	}
	return env.Data, nil
}

// CheckDocsOffline 分批巡检文档下线状态（每批 10 条，对齐 ICSLite）
func (c *ICSLiteClient) CheckDocsOffline(ctx context.Context, items []OfflineCheckItem) ([]OfflineCheckResult, error) {
	if len(items) == 0 {
		return []OfflineCheckResult{}, nil
	}
	fullURL := c.baseURL + icsLiteDocOfflinePath
	var results []OfflineCheckResult

	for start := 0; start < len(items); start += icsLiteOfflineBatchSize {
		end := start + icsLiteOfflineBatchSize
		if end > len(items) {
			end = len(items)
		}
		batch := items[start:end]
		payload, _ := json.Marshal(batch)
		body, err := c.doICSLiteReq(ctx, "POST", fullURL, payload, "application/json")
		if err != nil {
			logger.Warn("批次检测文档下线状态失败", zap.Int("batchStart", start), zap.Error(err))
			continue
		}
		var env struct {
			Code interface{}          `json:"code"`
			Data []OfflineCheckResult `json:"data"`
		}
		if err := json.Unmarshal(body, &env); err == nil {
			results = append(results, env.Data...)
		}
	}
	return results, nil
}

// ExtractNIDFromURL 从下载 URL 中提取 nid 参数
func ExtractNIDFromURL(rawURL string) string {
	m := reURLNID.FindStringSubmatch(rawURL)
	if len(m) > 1 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func stableNIDForLibInfo(info ICSLiteLibInfo) string {
	if nid := ExtractNIDFromURL(info.DocDownloadURL); nid != "" {
		return nid
	}
	key := fmt.Sprintf("%s|%s|%s|%s|%s", info.LibPlatFormType, info.LibID, info.ProjectID, info.ProductVersion, info.LibVersion+"_"+info.Lang)
	sum := sha1.Sum([]byte(key))
	return "ICS_" + strings.ToUpper(hex.EncodeToString(sum[:8]))
}

// ConvertLibInfoToDoc 将 ICSLiteLibInfo 转换为 store.Document
func ConvertLibInfoToDoc(info ICSLiteLibInfo, domainType string) store.Document {
	nid := stableNIDForLibInfo(info)
	docType := strings.ToUpper(strings.TrimSpace(info.LibPlatFormType))
	if docType == "HWICS" || docType == "ICS" {
		docType = "HWICS"
	} else if docType == "" {
		docType = "HDX"
	}
	var sizeBytes int64
	if clean := strings.ReplaceAll(strings.TrimSpace(info.PackageSize), ",", ""); clean != "" {
		if v, err := strconv.ParseInt(clean, 10, 64); err == nil && v > 0 {
			sizeBytes = v
		}
	}
	pubDate := ExtractPublishDate(info.IssueDate, "")
	fileName := info.LibName
	if info.Place != "" {
		parts := strings.Split(info.Place, "/")
		if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
			fileName = last
		}
	}
	if fileName == "" {
		fileName = nid + "." + strings.ToLower(docType)
	}
	now := time.Now()
	return store.Document{
		NID:              nid,
		ProductName:      info.ProductName,
		VersionName:      info.ProductVersion,
		Name:             info.LibName,
		DocType:          docType,
		DocCategory:      "产品文档包",
		DocCategoryGroup: "ICSLite直查",
		FileName:         fileName,
		FileSizeBytes:    sizeBytes,
		FileSizeStr:      FormatBytes(sizeBytes),
		DownloadURL:      info.DocDownloadURL,
		PublishDate:      pubDate,
		PublishTime:      info.IssueDate,
		LibID:            info.LibID,
		LibVersion:       info.LibVersion,
		ProjectID:        info.ProjectID,
		PlacePath:        info.Place,
		BrowseURL:        info.OnlineURL,
		DomainType:       domainType,
		Lang:             info.Lang,
		AutoUpdateToMe:   info.AutoUpdateToMe,
		AutoUpdateFromMe: info.AutoUpdateFromMe,
		SourceChannel:    "icsliteweb",
		CrawlTime:        now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
}

// SaveLibInfosToRepo 将 ICSLiteLibInfo（含网元关联包）批量转换并入库
func (c *ICSLiteClient) SaveLibInfosToRepo(items []ICSLiteLibInfo, domainType string) ([]store.Document, error) {
	if len(items) == 0 {
		return []store.Document{}, nil
	}
	var docs []store.Document
	seen := make(map[string]bool)
	for _, item := range items {
		d := ConvertLibInfoToDoc(item, domainType)
		if !seen[d.NID] {
			seen[d.NID] = true
			docs = append(docs, d)
		}
		for _, net := range item.NetworkInfoList {
			netInfo := ICSLiteLibInfo{
				ProductName:     net.ProductName,
				ProductVersion:  net.ProductVersion,
				ProjectID:       net.ProjectID,
				LibID:           net.LibID,
				LibName:         net.LibName,
				LibVersion:      net.LibVersion,
				Lang:            net.Lang,
				PackageSize:     net.PackageSize,
				IssueDate:       net.IssueDate,
				DocDownloadURL:  net.DocDownloadURL,
				Place:           net.Place,
				OnlineURL:       net.OnlineURL,
				LibPlatFormType: "HWICS",
			}
			nd := ConvertLibInfoToDoc(netInfo, domainType)
			if !seen[nd.NID] {
				seen[nd.NID] = true
				docs = append(docs, nd)
			}
		}
	}

	// 按系列用官方版本引擎标记最新
	groups := make(map[string][]*store.Document)
	for i := range docs {
		key := docs[i].ProductName + "::" + version.StripVersionAndFormat(docs[i].Name, docs[i].DocType)
		groups[key] = append(groups[key], &docs[i])
	}
	for _, g := range groups {
		if len(g) == 1 {
			g[0].IsNewVersion = true
			continue
		}
		bestIdx := 0
		for i := 1; i < len(g); i++ {
			a := version.DocVersionInfo{
				LibName:        g[i].Name,
				LibID:          g[i].LibID,
				ProductVersion: g[i].VersionName,
				LibVersion:     g[i].LibVersion,
				IssueDate:      g[i].PublishDate,
				PublishTime:    g[i].PublishTime,
			}
			b := version.DocVersionInfo{
				LibName:        g[bestIdx].Name,
				LibID:          g[bestIdx].LibID,
				ProductVersion: g[bestIdx].VersionName,
				LibVersion:     g[bestIdx].LibVersion,
				IssueDate:      g[bestIdx].PublishDate,
				PublishTime:    g[bestIdx].PublishTime,
			}
			if version.CompareDocVersion(a, b) > 0 {
				bestIdx = i
			}
		}
		for i, doc := range g {
			doc.IsNewVersion = (i == bestIdx)
		}
	}

	if c.repo != nil {
		if err := c.repo.UpsertDocuments(docs); err != nil {
			return nil, err
		}
	}
	return docs, nil
}
