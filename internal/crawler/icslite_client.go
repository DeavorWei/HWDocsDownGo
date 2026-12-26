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

// FlexString 兼容华为 icsliteweb 接口中同一字段既可能为字符串又可能为数字的 JSON 结构
type FlexString string

func (f *FlexString) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = ""
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var str string
		if err := json.Unmarshal(data, &str); err == nil {
			*f = FlexString(str)
			return nil
		}
	}
	*f = FlexString(strings.Trim(s, `"`))
	return nil
}

// ICSLiteNetworkInfo 对应 ICSLite NetworkInfoDto（网元关联文档包）
type ICSLiteNetworkInfo struct {
	ProductName    string     `json:"productName"`
	ProductVersion string     `json:"productVersion"`
	ProjectID      string     `json:"projectId"`
	LibName        string     `json:"libName"`
	LibVersion     string     `json:"libVersion"`
	Lang           string     `json:"lang"`
	PackageSize    FlexString `json:"packageSize"`
	IssueDate      string     `json:"issueDate"`
	DocDownloadURL string     `json:"docDownloadUrl"`
	Place          string     `json:"place"`
	OnlineURL      string     `json:"onlineUrl"`
	UpdateType     FlexString `json:"updateType"`
	LibID          string     `json:"libId"`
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
	LibType          FlexString           `json:"libType"`
	IssueDate        string               `json:"issueDate"`
	CustomerName     string               `json:"customerName"`
	AutoUpdateToMe   string               `json:"autoUpdateToMe"`
	AutoUpdateFromMe string               `json:"autoUpdateFromMe"`
	UpdateType       FlexString           `json:"updateType"`
	UpgradeType      FlexString           `json:"upgradeType"`
	PackageSize      FlexString           `json:"packageSize"`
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

// ICSLiteDocNode 对应 ICSLite DocNodeDto（/icsliteweb/rest/v1/getdocinfosbynids 返回结构）
type ICSLiteDocNode struct {
	NID              string `json:"nid"`
	Mid              string `json:"mid"`
	Name             string `json:"name"`
	Top              string `json:"top"`
	Lang             string `json:"lang"`
	Status           string `json:"status"`
	Security         string `json:"security"`
	Description      string `json:"description"`
	Keywords         string `json:"keywords"`
	ContentDef       string `json:"contentDef"`
	PublishTime      string `json:"publishTime"`
	LastUpdateTime   string `json:"lastUpdateTime"`
	LastUpdateBy     string `json:"lastUpdateBy"`
	MidLang          string `json:"midLang"`
	RefNID           string `json:"refNid"`
	CreateBy         string `json:"createBy"`
	CreateTime       string `json:"createTime"`
	ESLastUpdateTime string `json:"esLastUpdateTime"`
	RID              string `json:"rid"`
	Direct           string `json:"direct"`
}

var officeFileTypeMap = map[string]string{
	"FT-txt":     "txt",
	"FT-xls":     "excel",
	"FT-htm":     "html",
	"FT-word":    "word",
	"FT-ppt":     "ppt",
	"FT-pdf":     "pdf",
	"FT-media":   "media",
	"FT-others":  "others",
	"EFT-xls":    "excel",
	"EFT-htm":    "html",
	"EFT-word":   "word",
	"EFT-ppt":    "ppt",
	"EFT-pdf":    "pdf",
	"EFT-media":  "media",
	"EFT-others": "others",
}

func checkICSLiteEnvelopeCode(code interface{}, msg, message string) error {
	if code == nil {
		return nil
	}
	var codeStr string
	switch v := code.(type) {
	case string:
		codeStr = strings.TrimSpace(v)
	case float64:
		codeStr = strconv.FormatInt(int64(v), 10)
	case int:
		codeStr = strconv.Itoa(v)
	case int64:
		codeStr = strconv.FormatInt(v, 10)
	default:
		codeStr = strings.TrimSpace(fmt.Sprintf("%v", v))
	}
	lower := strings.ToLower(codeStr)
	if codeStr == "" || codeStr == "0" || codeStr == "200" || lower == "success" || lower == "ok" || lower == "<nil>" {
		return nil
	}
	detail := strings.TrimSpace(msg)
	if detail == "" {
		detail = strings.TrimSpace(message)
	}
	if detail != "" {
		return fmt.Errorf("ICSLite 接口返回业务失败 (code=%s): %s", codeStr, detail)
	}
	return fmt.Errorf("ICSLite 接口返回业务失败 (code=%s)", codeStr)
}

func stripOfficeFileTypePrefix(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	parts := strings.Split(s, "-")
	for i := len(parts) - 1; i >= 0; i-- {
		if tok := strings.TrimSpace(parts[i]); tok != "" {
			return tok
		}
	}
	return ""
}

func mapOfficeTypeID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if mapped, ok := officeFileTypeMap[s]; ok {
		return mapped
	}
	return ""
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
		logger.Debug("命中 ICSLite 产品名内存缓存", zap.Int("count", len(out)))
		return out, nil
	}
	c.cacheMu.RUnlock()

	fullURL := c.baseURL + icsLiteProdNamesPath
	logger.Info("开始拉取 ICSLite 全量产品名列表", zap.String("url", fullURL))
	body, err := c.doICSLiteReq(ctx, "GET", fullURL, nil, "")
	if err != nil {
		logger.Error("拉取 ICSLite 全量产品名失败", zap.Error(err))
		return nil, fmt.Errorf("获取全量产品名失败: %w", err)
	}

	var envelope struct {
		Code    interface{} `json:"code"`
		Msg     string      `json:"msg"`
		Message string      `json:"message"`
		Data    []string    `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && (envelope.Data != nil || envelope.Code != nil) {
		if err := checkICSLiteEnvelopeCode(envelope.Code, envelope.Msg, envelope.Message); err != nil {
			logger.Warn("ICSLite 全量产品名接口返回业务错误", zap.Error(err))
			return nil, err
		}
		if envelope.Data == nil {
			return []string{}, nil
		}
		c.setProdNamesCache(envelope.Data)
		logger.Info("拉取 ICSLite 全量产品名成功", zap.Int("count", len(envelope.Data)))
		return envelope.Data, nil
	}

	var direct []string
	if err := json.Unmarshal(body, &direct); err == nil {
		c.setProdNamesCache(direct)
		logger.Info("拉取 ICSLite 全量产品名成功(数组格式)", zap.Int("count", len(direct)))
		return direct, nil
	}
	logger.Error("解析 ICSLite 全量产品名 JSON 失败", zap.Int("bodyBytes", len(body)))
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

	// 对齐 OnlineQueryUtils.java:77-82：仅按匹配起始位置稳定排序，相同起始位置保持原始输入顺序
	sort.SliceStable(matches, func(i, j int) bool {
		return matches[i].startIdx < matches[j].startIdx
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
	name := strings.TrimSpace(prodName)
	if name == "" {
		return nil, fmt.Errorf("获取产品版本列表失败: prodname 不能为空")
	}
	// 注：原版 onlinequery.js 仅在用户输入非空版本前缀时调用 getprodvers；
	// 华为线上接口对 prodver 有非空校验（空串返回 400 BINDING_ERROR），故当调用方未传前缀时兜底为 "all"。
	ver := strings.TrimSpace(prodVer)
	if ver == "" {
		ver = "all"
	}

	q := url.Values{}
	q.Set("prodname", name)
	q.Set("prodver", ver)
	q.Set("lang", "all")
	q.Set("domaintype", "all")

	fullURL := c.baseURL + icsLiteProdVersPath + "?" + q.Encode()
	logger.Debug("查询 ICSLite 产品版本列表", zap.String("prodName", name), zap.String("prodVer", ver))
	body, err := c.doICSLiteReq(ctx, "GET", fullURL, nil, "")
	if err != nil {
		logger.Warn("查询 ICSLite 产品版本列表失败", zap.String("prodName", name), zap.String("prodVer", ver), zap.Error(err))
		return nil, fmt.Errorf("获取产品版本列表失败: %w", err)
	}
	var env struct {
		Code    interface{} `json:"code"`
		Msg     string      `json:"msg"`
		Message string      `json:"message"`
		Data    []string    `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err == nil && (env.Data != nil || env.Code != nil) {
		if err := checkICSLiteEnvelopeCode(env.Code, env.Msg, env.Message); err != nil {
			logger.Warn("查询 ICSLite 产品版本列表返回业务错误", zap.String("prodName", name), zap.Error(err))
			return nil, err
		}
		if env.Data == nil {
			return []string{}, nil
		}
		logger.Debug("获取 ICSLite 产品版本列表成功", zap.String("prodName", name), zap.Int("versionCount", len(env.Data)))
		return env.Data, nil
	}
	var direct []string
	if err := json.Unmarshal(body, &direct); err == nil {
		logger.Debug("获取 ICSLite 产品版本列表成功(数组格式)", zap.String("prodName", name), zap.Int("versionCount", len(direct)))
		return direct, nil
	}
	logger.Warn("解析 ICSLite 产品版本列表 JSON 失败", zap.String("prodName", name), zap.Int("bodyBytes", len(body)))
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
	logger.Debug("查询 ICSLite 文档包列表",
		zap.String("prodName", strings.TrimSpace(prodName)),
		zap.String("prodVer", strings.TrimSpace(prodVer)),
		zap.String("lang", normalizeLang(lang)),
		zap.String("domainType", normalizeDomain(domainType)),
	)
	body, err := c.doICSLiteReq(ctx, "GET", fullURL, nil, "")
	if err != nil {
		logger.Warn("查询 ICSLite 文档包列表失败", zap.String("prodName", prodName), zap.Error(err))
		return nil, fmt.Errorf("获取 ICSLite 文档包列表失败: %w", err)
	}

	var envRaw struct {
		Code    interface{}     `json:"code"`
		Msg     string          `json:"msg"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	envelopeErr := json.Unmarshal(body, &envRaw)
	if envelopeErr == nil {
		if err := checkICSLiteEnvelopeCode(envRaw.Code, envRaw.Msg, envRaw.Message); err != nil {
			logger.Warn("查询 ICSLite 文档包列表返回业务错误", zap.String("prodName", prodName), zap.Error(err))
			return nil, err
		}
		trimmedData := strings.TrimSpace(string(envRaw.Data))
		if trimmedData == "" || trimmedData == "null" {
			return []ICSLiteLibInfo{}, nil
		}
		var list []ICSLiteLibInfo
		if err2 := json.Unmarshal(envRaw.Data, &list); err2 == nil {
			for i := range list {
				normalizeLibInfoPlace(&list[i])
			}
			logger.Debug("获取 ICSLite 文档包列表成功", zap.String("prodName", prodName), zap.Int("count", len(list)))
			return list, nil
		}
		var innerStr string
		if err2 := json.Unmarshal(envRaw.Data, &innerStr); err2 == nil {
			if strings.TrimSpace(innerStr) == "" {
				return []ICSLiteLibInfo{}, nil
			}
			if err3 := json.Unmarshal([]byte(innerStr), &list); err3 == nil {
				for i := range list {
					normalizeLibInfoPlace(&list[i])
				}
				logger.Debug("获取 ICSLite 文档包列表成功(字符串包裹格式)", zap.String("prodName", prodName), zap.Int("count", len(list)))
				return list, nil
			} else {
				logger.Warn("解析 ICSLite 文档包内层 JSON 失败",
					zap.String("prodName", strings.TrimSpace(prodName)),
					zap.String("prodVer", strings.TrimSpace(prodVer)),
					zap.Int("bodyBytes", len(body)),
					zap.Error(err3),
				)
				return nil, fmt.Errorf("解析 ICSLite 文档包内层 JSON 失败: %w", err3)
			}
		}
		logger.Warn("解析 ICSLite 文档包响应 data 字段失败",
			zap.String("prodName", strings.TrimSpace(prodName)),
			zap.String("prodVer", strings.TrimSpace(prodVer)),
			zap.Int("dataBytes", len(envRaw.Data)),
			zap.Int("bodyBytes", len(body)),
		)
		return nil, fmt.Errorf("解析 ICSLite 文档包响应 data 字段失败")
	}

	var direct []ICSLiteLibInfo
	if err := json.Unmarshal(body, &direct); err == nil {
		for i := range direct {
			normalizeLibInfoPlace(&direct[i])
		}
		logger.Debug("获取 ICSLite 文档包列表成功(数组格式)", zap.String("prodName", strings.TrimSpace(prodName)), zap.Int("count", len(direct)))
		return direct, nil
	}
	logger.Warn("解析 ICSLite 文档包列表 JSON 失败",
		zap.String("prodName", strings.TrimSpace(prodName)),
		zap.String("prodVer", strings.TrimSpace(prodVer)),
		zap.Int("bodyBytes", len(body)),
		zap.Error(envelopeErr),
	)
	return nil, fmt.Errorf("解析 ICSLite 文档包列表 JSON 失败")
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

// FetchOfficeDocs 检索 PDF/Office/多媒体单文档（对齐 OnlineQueryBusinessHandler.getOfficeDocuments：POST JSON Body + 0-based pageIndex）
func (c *ICSLiteClient) FetchOfficeDocs(ctx context.Context, req OfficeQueryReq) (*OfficeQueryResp, error) {
	if req.PageIndex < 0 {
		req.PageIndex = 0
	}
	if req.PageSize <= 0 {
		req.PageSize = 20
	} else if req.PageSize > 100 {
		req.PageSize = 100
	}
	req.Lang = normalizeLang(req.Lang)
	domain := strings.ToLower(strings.TrimSpace(req.DomainType))
	if domain != "support" && domain != "supporte" {
		domain = "supporte"
	}
	req.DomainType = domain
	if strings.TrimSpace(req.DocType) == "" {
		req.DocType = "all"
	}
	if strings.TrimSpace(req.SortAsc) == "" {
		req.SortAsc = "0"
	}

	// 对齐 Java OnlineQueryBusinessHandler.java:284：将 OfficeOnlineQueryDto 转为 Map<String,String> 后 POST JSON Body
	payloadMap := map[string]string{
		"docName":    strings.TrimSpace(req.DocName),
		"lang":       req.Lang,
		"domainType": req.DomainType,
		"docType":    strings.TrimSpace(req.DocType),
		"sortAsc":    strings.TrimSpace(req.SortAsc),
		"pageIndex":  strconv.Itoa(req.PageIndex),
		"pageSize":   strconv.Itoa(req.PageSize),
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		logger.Warn("编码 ICSLite Office 文档检索参数失败", zap.String("docName", req.DocName), zap.Error(err))
		return nil, fmt.Errorf("编码 Office 检索参数失败: %w", err)
	}

	fullURL := c.baseURL + icsLiteOfficeDocsPath
	body, err := c.doICSLiteReq(ctx, "POST", fullURL, payload, "application/json; charset=utf-8")
	if err != nil {
		logger.Warn("检索 ICSLite Office 文档请求失败",
			zap.String("docName", req.DocName),
			zap.String("lang", req.Lang),
			zap.String("domainType", req.DomainType),
			zap.Int("pageIndex", req.PageIndex),
			zap.Int("pageSize", req.PageSize),
			zap.Error(err),
		)
		return nil, fmt.Errorf("检索 Office 文档失败: %w", err)
	}

	var env struct {
		Code    interface{} `json:"code"`
		Msg     string      `json:"msg"`
		Message string      `json:"message"`
		Data    struct {
			Total    int              `json:"total"`
			DocList  []OfficeDocItem  `json:"docList"`
			TypeList []OfficeTypeTerm `json:"typeList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		logger.Warn("解析 ICSLite Office 文档列表 JSON 失败",
			zap.String("docName", req.DocName),
			zap.Int("bodyBytes", len(body)),
			zap.Error(err),
		)
		return nil, fmt.Errorf("解析 Office 文档列表 JSON 失败: %w", err)
	}
	if err := checkICSLiteEnvelopeCode(env.Code, env.Msg, env.Message); err != nil {
		logger.Warn("ICSLite Office 文档检索返回业务错误", zap.String("docName", req.DocName), zap.Error(err))
		return nil, err
	}

	rows := env.Data.DocList
	if rows == nil {
		rows = []OfficeDocItem{}
	}
	var typeList []OfficeTypeTerm
	if req.DomainType == "support" {
		for i := range rows {
			rows[i].FileType = stripOfficeFileTypePrefix(rows[i].FileType)
		}
		typeList = make([]OfficeTypeTerm, len(env.Data.TypeList))
		copy(typeList, env.Data.TypeList)
		for i := range typeList {
			typeList[i].TypeID = mapOfficeTypeID(typeList[i].TypeID)
		}
	} else {
		// supporte 域对齐 Java：清空每条 fileType 且不返回 typeList
		for i := range rows {
			rows[i].FileType = ""
		}
		typeList = []OfficeTypeTerm{}
	}
	logger.Debug("ICSLite Office 文档检索成功",
		zap.String("docName", req.DocName),
		zap.String("domainType", req.DomainType),
		zap.Int("pageIndex", req.PageIndex),
		zap.Int("total", env.Data.Total),
		zap.Int("rowCount", len(rows)),
	)

	return &OfficeQueryResp{
		Total:    env.Data.Total,
		Rows:     rows,
		TypeList: typeList,
	}, nil
}

// FetchDocInfosByNIDs 按 NID 批量查询文档节点详情（对齐 FollowProductServiceHandler & DocNodeDto）
func (c *ICSLiteClient) FetchDocInfosByNIDs(ctx context.Context, nids []string) ([]ICSLiteDocNode, error) {
	if len(nids) == 0 {
		return []ICSLiteDocNode{}, nil
	}
	payload, _ := json.Marshal(nids)
	fullURL := c.baseURL + icsLiteDocByNIDsPath
	body, err := c.doICSLiteReq(ctx, "POST", fullURL, payload, "application/json; charset=utf-8")
	if err != nil {
		logger.Warn("按 NID 批量查询文档请求失败", zap.Int("nidCount", len(nids)), zap.Error(err))
		return nil, fmt.Errorf("按 NID 批量查询文档失败: %w", err)
	}
	var env struct {
		Code    interface{}      `json:"code"`
		Msg     string           `json:"msg"`
		Message string           `json:"message"`
		Data    []ICSLiteDocNode `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		logger.Warn("解析按 NID 文档响应 JSON 失败",
			zap.Int("nidCount", len(nids)),
			zap.Int("bodyBytes", len(body)),
			zap.Error(err),
		)
		return nil, fmt.Errorf("解析按 NID 文档响应失败: %w", err)
	}
	if err := checkICSLiteEnvelopeCode(env.Code, env.Msg, env.Message); err != nil {
		logger.Warn("按 NID 批量查询文档返回业务错误", zap.Int("nidCount", len(nids)), zap.Error(err))
		return nil, err
	}
	if env.Data == nil {
		return []ICSLiteDocNode{}, nil
	}
	return env.Data, nil
}

// CheckDocsOffline 分批巡检文档下线状态（每批 10 条，校验业务 code 并上报批次异常）
func (c *ICSLiteClient) CheckDocsOffline(ctx context.Context, items []OfflineCheckItem) ([]OfflineCheckResult, error) {
	if len(items) == 0 {
		return []OfflineCheckResult{}, nil
	}
	fullURL := c.baseURL + icsLiteDocOfflinePath
	var results []OfflineCheckResult
	var batchErrs []string

	for start := 0; start < len(items); start += icsLiteOfflineBatchSize {
		end := start + icsLiteOfflineBatchSize
		if end > len(items) {
			end = len(items)
		}
		batch := items[start:end]
		payload, _ := json.Marshal(batch)
		body, err := c.doICSLiteReq(ctx, "POST", fullURL, payload, "application/json; charset=utf-8")
		if err != nil {
			logger.Warn("批次检测文档下线状态失败", zap.Int("batchStart", start), zap.Error(err))
			batchErrs = append(batchErrs, fmt.Sprintf("batch[%d:%d]: %v", start, end, err))
			continue
		}
		var env struct {
			Code    interface{}          `json:"code"`
			Msg     string               `json:"msg"`
			Message string               `json:"message"`
			Data    []OfflineCheckResult `json:"data"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			logger.Warn("批次检测文档下线状态响应解析失败",
				zap.Int("batchStart", start),
				zap.Int("batchEnd", end),
				zap.Int("bodyBytes", len(body)),
				zap.Error(err),
			)
			batchErrs = append(batchErrs, fmt.Sprintf("batch[%d:%d]: 解析响应失败: %v", start, end, err))
			continue
		}
		if err := checkICSLiteEnvelopeCode(env.Code, env.Msg, env.Message); err != nil {
			logger.Warn("批次检测文档下线状态返回业务错误",
				zap.Int("batchStart", start),
				zap.Int("batchEnd", end),
				zap.Error(err),
			)
			batchErrs = append(batchErrs, fmt.Sprintf("batch[%d:%d]: %v", start, end, err))
			continue
		}
		results = append(results, env.Data...)
	}
	if len(batchErrs) > 0 {
		totalBatches := (len(items) + icsLiteOfflineBatchSize - 1) / icsLiteOfflineBatchSize
		logger.Warn("检测文档下线状态存在失败批次",
			zap.Int("totalBatches", totalBatches),
			zap.Int("failedBatches", len(batchErrs)),
		)
		return results, fmt.Errorf("检测文档下线状态部分或全部失败: %s", strings.Join(batchErrs, "; "))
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
	if clean := strings.ReplaceAll(strings.TrimSpace(string(info.PackageSize)), ",", ""); clean != "" {
		v, err := strconv.ParseInt(clean, 10, 64)
		if err == nil && v > 0 {
			sizeBytes = v
		} else if err != nil {
			logger.Debug("ICSLite 文档包大小解析失败，按 0 处理",
				zap.String("nid", nid),
				zap.String("packageSize", clean),
				zap.Error(err),
			)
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
	return c.SaveLibInfosForProduct(items, store.Product{}, "", "", domainType)
}

var (
	reAllDigits = regexp.MustCompile(`^\d+$`)
	reSplitSep  = regexp.MustCompile(`[&,/]+|\s+and\s+`)
)

func splitCompoundTokens(s string) []string {
	parts := reSplitSep.Split(s, -1)
	var out []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// ResolveICSLiteCandidates 将企业网型号名解析为最多 8 个 icsliteweb 可命中的候选产品名
func ResolveICSLiteCandidates(webProdName string, allProdNames []string) []string {
	raw := strings.TrimSpace(webProdName)
	if raw == "" {
		return nil
	}
	if len(allProdNames) == 0 {
		return []string{raw}
	}

	lowerRaw := strings.ToLower(raw)
	for _, n := range allProdNames {
		if strings.ToLower(strings.TrimSpace(n)) == lowerRaw {
			return []string{n}
		}
	}

	// 展开复合型号名（例如 "CloudEngine 12800&16800" 或 "CloudEngine 58&68&78&88&98"）
	var terms []string
	seenTerm := make(map[string]bool)
	addTerm := func(t string) {
		t = strings.TrimSpace(t)
		lt := strings.ToLower(t)
		if t != "" && !seenTerm[lt] {
			seenTerm[lt] = true
			terms = append(terms, t)
		}
	}
	addTerm(raw)

	if strings.ContainsAny(raw, "&,/") {
		prefix := ""
		rest := raw
		if spIdx := strings.LastIndex(raw, " "); spIdx > 0 && strings.ContainsAny(raw[spIdx+1:], "&,/") {
			prefix = strings.TrimSpace(raw[:spIdx])
			rest = strings.TrimSpace(raw[spIdx+1:])
		}
		for _, tok := range splitCompoundTokens(rest) {
			expanded := tok
			if prefix != "" {
				if reAllDigits.MatchString(tok) && len(tok) == 2 {
					expanded = prefix + " " + tok + "00"
				} else if !strings.Contains(strings.ToLower(tok), strings.ToLower(prefix)) {
					expanded = prefix + " " + tok
				}
			}
			addTerm(expanded)
		}
	}

	const maxCandidates = 8
	var matched []string
	seenMatch := make(map[string]bool)
	addMatch := func(name string) {
		if len(matched) >= maxCandidates || seenMatch[name] {
			return
		}
		seenMatch[name] = true
		matched = append(matched, name)
	}

	// 1. 精确大小写不敏感匹配
	for _, term := range terms {
		lt := strings.ToLower(term)
		for _, n := range allProdNames {
			if strings.ToLower(strings.TrimSpace(n)) == lt {
				addMatch(n)
			}
		}
	}
	// 2. 复合产品名整词包含匹配（如 "S7900" -> "S7700&S7900&S9700"）
	for _, term := range terms {
		lt := strings.ToLower(term)
		for _, n := range allProdNames {
			if len(matched) >= maxCandidates {
				break
			}
			for _, part := range splitCompoundTokens(n) {
				if strings.ToLower(part) == lt {
					addMatch(n)
					break
				}
			}
		}
	}
	// 3. 前缀匹配（如 "CloudCampus" -> "CloudCampus Solution"）
	if len(matched) < maxCandidates {
		for _, term := range terms {
			lt := strings.ToLower(term)
			if len(lt) < 4 {
				continue
			}
			for _, n := range allProdNames {
				if len(matched) >= maxCandidates {
					break
				}
				ln := strings.ToLower(strings.TrimSpace(n))
				if strings.HasPrefix(ln, lt+" ") || strings.HasPrefix(ln, lt+"(") {
					addMatch(n)
				}
			}
		}
	}

	if len(matched) == 0 {
		return []string{raw}
	}
	return matched
}

// SaveLibInfosForProduct 转换并绑定产品线/型号/版本维度后入库
func (c *ICSLiteClient) SaveLibInfosForProduct(items []ICSLiteLibInfo, prod store.Product, lineName, catName, domainType string) ([]store.Document, error) {
	if len(items) == 0 {
		return []store.Document{}, nil
	}
	var docs []store.Document
	var versions []store.Version
	seenDoc := make(map[string]bool)
	seenVer := make(map[string]bool)
	now := time.Now()

	appendDoc := func(info ICSLiteLibInfo) {
		d := ConvertLibInfoToDoc(info, domainType)
		if prod.ID != "" {
			d.ProductID = prod.ID
		}
		if prod.Name != "" {
			d.ProductName = prod.Name
		}
		if lineName != "" {
			d.ProductLineName = lineName
		}
		if catName != "" {
			d.CategoryName = catName
		}
		if prod.ID != "" && d.VersionName != "" {
			d.VersionID = prod.ID + "_" + d.VersionName
			if !seenVer[d.VersionID] {
				seenVer[d.VersionID] = true
				versions = append(versions, store.Version{
					ID:        d.VersionID,
					ProductID: prod.ID,
					RawID:     d.VersionName,
					Name:      d.VersionName,
					CreatedAt: now,
					UpdatedAt: now,
				})
			}
		}
		if !seenDoc[d.NID] {
			seenDoc[d.NID] = true
			docs = append(docs, d)
		}
	}

	for _, item := range items {
		appendDoc(item)
		for _, net := range item.NetworkInfoList {
			appendDoc(ICSLiteLibInfo{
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
			})
		}
	}

	// 按系列（含语言隔离）用官方版本引擎标记最新
	groups := make(map[string][]*store.Document)
	for i := range docs {
		key := docs[i].ProductName + "::" + strings.ToLower(strings.TrimSpace(docs[i].Lang)) + "::" + version.StripVersionAndFormat(docs[i].Name, docs[i].DocType)
		groups[key] = append(groups[key], &docs[i])
	}
	toVerInfo := func(d *store.Document) version.DocVersionInfo {
		return version.DocVersionInfo{
			LibName:        d.Name,
			LibID:          d.LibID,
			ProductVersion: version.NormalizeProductVersion(d.VersionName, d.Name),
			LibVersion:     d.LibVersion,
			IssueDate:      d.PublishDate,
			PublishTime:    d.PublishTime,
		}
	}
	for groupKey, g := range groups {
		if len(g) == 1 {
			g[0].IsNewVersion = true
			continue
		}
		bestInfo := toVerInfo(g[0])
		for i := 1; i < len(g); i++ {
			cur := toVerInfo(g[i])
			if version.CompareDocVersion(cur, bestInfo) > 0 {
				bestInfo = cur
			}
		}
		for _, doc := range g {
			doc.IsNewVersion = (version.CompareDocVersion(toVerInfo(doc), bestInfo) == 0)
		}
		logger.Debug("ICSLite 文档分组版本裁决完成",
			zap.String("groupKey", groupKey),
			zap.Int("groupSize", len(g)),
			zap.String("latestVersion", bestInfo.ProductVersion),
			zap.String("latestLibVersion", bestInfo.LibVersion),
			zap.String("latestIssueDate", bestInfo.IssueDate),
		)
	}

	if c.repo != nil {
		if len(versions) > 0 {
			if err := c.repo.UpsertVersions(versions); err != nil {
				logger.Warn("ICSLite 写入版本记录失败",
					zap.String("product", prod.Name),
					zap.String("productId", prod.ID),
					zap.Int("versionCount", len(versions)),
					zap.Error(err),
				)
			}
		}
		if err := c.repo.UpsertDocuments(docs); err != nil {
			logger.Error("ICSLite 文档记录入库失败",
				zap.String("product", prod.Name),
				zap.String("productId", prod.ID),
				zap.Int("docCount", len(docs)),
				zap.Error(err),
			)
			return nil, err
		}
	}
	return docs, nil
}

// FetchDocInfosForProduct 面向爬虫中心的新引擎入口：自动解析候选产品名、拉取文档包并按产品维度入库
func (c *ICSLiteClient) FetchDocInfosForProduct(ctx context.Context, prod store.Product, lineName, catName string) ([]store.Document, []string, error) {
	allNames, namesErr := c.FetchProdNames(ctx)
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if namesErr != nil {
		logger.Debug("获取 ICSLite 全量产品名失败，候选产品名解析退化为原始名称",
			zap.String("product", prod.Name),
			zap.Error(namesErr),
		)
	}
	candidates := ResolveICSLiteCandidates(prod.Name, allNames)
	logger.Debug("解析 ICSLite 候选产品名",
		zap.String("product", prod.Name),
		zap.Strings("candidates", candidates),
	)
	var merged []ICSLiteLibInfo
	var matched []string
	var lastErr error
	seen := make(map[string]bool)

	for _, cand := range candidates {
		if ctx.Err() != nil {
			return nil, matched, ctx.Err()
		}
		items, err := c.FetchDocInfos(ctx, cand, "", "zh", "all")
		if err != nil {
			lastErr = err
			continue
		}
		if len(items) == 0 {
			continue
		}
		matched = append(matched, cand)
		for _, it := range items {
			nid := stableNIDForLibInfo(it)
			if !seen[nid] {
				seen[nid] = true
				merged = append(merged, it)
			}
		}
	}
	logger.Debug("ICSLite 候选产品名检索结束",
		zap.String("product", prod.Name),
		zap.Int("candidateCount", len(candidates)),
		zap.Strings("matchedNames", matched),
		zap.Int("mergedLibCount", len(merged)),
		zap.Error(lastErr),
	)

	if len(merged) == 0 {
		return nil, candidates, lastErr
	}
	docs, err := c.SaveLibInfosForProduct(merged, prod, lineName, catName, "all")
	if err != nil {
		return nil, matched, err
	}
	return docs, matched, nil
}
