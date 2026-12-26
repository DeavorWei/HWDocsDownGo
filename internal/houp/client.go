package houp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/proxy"
)

const (
	DefaultHOUPBaseURL    = "https://s.houp.huawei.com"
	DefaultSoftVerListURL = "https://support.huawei.com/icsliteweb/api/soft/version/list"
)

// SoftwareFileSearchReq 对应 ICSLite SoftwareSearchBusinessHandler.getSoftware (POST JSON)
type SoftwareFileSearchReq struct {
	Domain        string `json:"domain"`
	ProductID     string `json:"productId"`
	VersionID     string `json:"versionId"`
	VersionName   string `json:"versionName"`
	ProductLineID string `json:"productLineId"`
	ProductName   string `json:"productName"`
}

// SoftwareApplyReq 对应 ICSLite SoftwareSearchBusinessHandler.getSoftwareApply (POST JSON)
type SoftwareApplyReq struct {
	Domain        string `json:"domain"`
	ProductID     string `json:"productId"`
	VersionID     string `json:"versionId"`
	VersionName   string `json:"versionName"`
	ProductLineID string `json:"productLineId"`
	NID           string `json:"nid"`
}

// SoftwareDocTypeReq 对应 ICSLite SoftwareBaseSearchDto (POST /clientservice/v1/softwarelist/document/type)
type SoftwareDocTypeReq struct {
	Domain          string `json:"domain,omitempty"`
	ProductLineID   string `json:"productLineId,omitempty"`
	ProductLineName string `json:"productLineName,omitempty"`
	ProductID       string `json:"productId,omitempty"`
	ProductName     string `json:"productName,omitempty"`
	VersionID       string `json:"versionId,omitempty"`
	VersionName     string `json:"versionName,omitempty"`
	Lang            string `json:"lang"`
}

// Client 封装 HOUP 软件搜索与文档关联接口（支持 mTLS 证书、自动续期与动态代理）
type Client struct {
	certMgr    *CertManager
	authProv   crawler.AuthProvider
	baseURL    string
	softVerURL string
}

func NewClient(certMgr *CertManager, authProv crawler.AuthProvider) *Client {
	return &Client{
		certMgr:    certMgr,
		authProv:   authProv,
		baseURL:    DefaultHOUPBaseURL,
		softVerURL: DefaultSoftVerListURL,
	}
}

func (c *Client) SetBaseURLs(houpBase, softVerURL string) {
	if houpBase != "" {
		c.baseURL = strings.TrimRight(houpBase, "/")
	}
	if softVerURL != "" {
		c.softVerURL = softVerURL
	}
}

// ConvertToPBIID 对齐 ICSLite SoftwareSearchBusinessHandler.convertToPbiId：
// 任意以 "PBI" 开头的 ID 原样保留；否则 domain == "1" 加 "PBI2-"，其余加 "PBI1-"
func ConvertToPBIID(id, domain string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "PBI") {
		return id
	}
	if strings.TrimSpace(domain) == "1" {
		return "PBI2-" + id
	}
	return "PBI1-" + id
}

func (c *Client) newHTTPClient(useMTLS bool) *http.Client {
	tr := &http.Transport{
		Proxy:               proxy.GlobalProxyFunc,
		MaxIdleConns:        20,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     60 * time.Second,
	}
	if c.certMgr != nil {
		if useMTLS {
			tr.TLSClientConfig = c.certMgr.GetTLSConfig()
		} else {
			tr.TLSClientConfig = c.certMgr.GetNonMTLSTLSConfig()
		}
	}
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: tr,
	}
}

func isSuccessCode(codeStr string) bool {
	lower := strings.ToLower(strings.TrimSpace(codeStr))
	return lower == "" || lower == "0" || lower == "200" || lower == "success" || lower == "ok" || lower == "<nil>"
}

// unwrapHOUPEnvelope 对齐 HoupHttpsUtils.parseResult：校验业务码并提取顶层 result 字段
func unwrapHOUPEnvelope(data []byte) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return json.RawMessage(trimmed), nil
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawMap); err != nil {
		return json.RawMessage(trimmed), nil
	}
	var env struct {
		Code    interface{}     `json:"code"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return json.RawMessage(trimmed), nil
	}
	codeStr := formatHOUPCode(env.Code)
	if codeStr != "" && !isSuccessCode(codeStr) {
		detail := strings.TrimSpace(env.Message)
		if detail == "" {
			detail = strings.TrimSpace(env.Msg)
		}
		if detail == "" {
			detail = truncateSnippet(string(trimmed), 240)
		}
		return nil, fmt.Errorf("HOUP 业务返回失败 (code=%s): %s", codeStr, detail)
	}
	if resRaw, hasResult := rawMap["result"]; hasResult {
		resTrim := bytes.TrimSpace(resRaw)
		if len(resTrim) == 0 {
			return json.RawMessage("null"), nil
		}
		return json.RawMessage(resTrim), nil
	}
	return json.RawMessage(trimmed), nil
}

// unwrapServiceResponseEnvelope 对齐 ICSLite ServiceResponse：仅 code == -1 视为失败并解包 data
func unwrapServiceResponseEnvelope(data []byte) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return json.RawMessage(trimmed), nil
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &rawMap); err != nil {
		return json.RawMessage(trimmed), nil
	}
	var env struct {
		Code    interface{}     `json:"code"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return json.RawMessage(trimmed), nil
	}
	codeStr := formatHOUPCode(env.Code)
	if codeStr == "-1" {
		detail := strings.TrimSpace(env.Msg)
		if detail == "" {
			detail = strings.TrimSpace(env.Message)
		}
		return nil, fmt.Errorf("软件版本接口业务失败 (code=%s): %s", codeStr, detail)
	}
	if dataRaw, hasData := rawMap["data"]; hasData {
		dataTrim := bytes.TrimSpace(dataRaw)
		if len(dataTrim) == 0 {
			return json.RawMessage("null"), nil
		}
		return json.RawMessage(dataTrim), nil
	}
	return json.RawMessage(trimmed), nil
}

func (c *Client) doJSON(ctx context.Context, method, fullURL string, payload interface{}, useMTLS bool, isServiceResp bool) (json.RawMessage, error) {
	// 对齐 CertificateInterceptor：在 HOUP 请求前以单飞方式自动检查并续期临近过期证书
	if useMTLS && c.certMgr != nil {
		if err := c.certMgr.EnsureValidCert(ctx); err != nil {
			logger.Warn("HOUP 请求前自动续期证书失败（将继续尝试使用当前证书）",
				zap.String("method", method),
				zap.String("url", fullURL),
				zap.Error(err),
			)
		}
	}

	var bodyReader io.Reader
	var bodyBytes int
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			logger.Error("序列化 HOUP 请求体失败",
				zap.String("method", method),
				zap.String("url", fullURL),
				zap.Error(err),
			)
			return nil, err
		}
		bodyBytes = len(b)
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		logger.Error("构造 HOUP 请求失败",
			zap.String("method", method),
			zap.String("url", fullURL),
			zap.Error(err),
		)
		return nil, err
	}
	req.Header.Set("lang", "zh")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", crawler.BuildICSLiteUserAgent("zh", "enterprise"))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	var hasSSOCookie, hasCustomCookie bool
	if useMTLS {
		cookieStr, sso, custom := buildHOUPCookie(c.authProv)
		hasSSOCookie, hasCustomCookie = sso, custom
		if cookieStr != "" {
			req.Header.Set("Cookie", cookieStr)
		}
	}
	hasSSOUUID := false
	if c.authProv != nil && strings.Contains(fullURL, "/icsliteweb/") {
		if uuid := c.authProv.GetSSOUUID(); uuid != "" {
			req.Header.Set("ssouuid", uuid)
			hasSSOUUID = true
		}
	}

	hasCert := useMTLS && c.certMgr != nil && c.certMgr.GetStatus().HasCert
	logger.Debug("发起 HOUP 接口请求",
		zap.String("method", method),
		zap.String("url", fullURL),
		zap.Int("payloadBytes", bodyBytes),
		zap.Bool("useMTLS", useMTLS),
		zap.Bool("hasCert", hasCert),
		zap.Bool("hasSsoCookie", hasSSOCookie),
		zap.Bool("hasCustomCookie", hasCustomCookie),
		zap.Bool("hasSsoUuid", hasSSOUUID),
	)

	start := time.Now()
	resp, err := c.newHTTPClient(useMTLS).Do(req)
	latency := time.Since(start)
	if err != nil {
		logger.Error("HOUP 接口网络请求失败",
			zap.String("method", method),
			zap.String("url", fullURL),
			zap.Bool("useMTLS", useMTLS),
			zap.Bool("hasCert", hasCert),
			zap.Bool("hasSsoCookie", hasSSOCookie),
			zap.Bool("hasCustomCookie", hasCustomCookie),
			zap.Duration("latency", latency),
			zap.Error(err),
		)
		return nil, fmt.Errorf("HOUP 请求失败: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		logger.Error("读取 HOUP 响应失败",
			zap.String("method", method),
			zap.String("url", fullURL),
			zap.Int("status", resp.StatusCode),
			zap.Duration("latency", latency),
			zap.Error(err),
		)
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errEnv struct {
			Code    interface{} `json:"code"`
			Message string      `json:"message"`
			Msg     string      `json:"msg"`
		}
		_ = json.Unmarshal(data, &errEnv)
		codeStr := formatHOUPCode(errEnv.Code)
		detail := strings.TrimSpace(errEnv.Message)
		if detail == "" {
			detail = strings.TrimSpace(errEnv.Msg)
		}
		if detail == "" {
			detail = truncateSnippet(string(data), 240)
		}
		logger.Warn("HOUP 接口返回非 2xx 响应",
			zap.String("method", method),
			zap.String("url", fullURL),
			zap.Int("status", resp.StatusCode),
			zap.String("code", codeStr),
			zap.String("detail", detail),
			zap.Bool("useMTLS", useMTLS),
			zap.Bool("hasCert", hasCert),
			zap.Bool("hasSsoCookie", hasSSOCookie),
			zap.Bool("hasCustomCookie", hasCustomCookie),
			zap.Duration("latency", latency),
		)
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, fmt.Errorf("HOUP 鉴权失败 (HTTP 401, %s): 请先登录华为账号或配置有效 Cookie", detail)
		}
		if detail != "" {
			return nil, fmt.Errorf("HOUP HTTP 错误 (%d): %s", resp.StatusCode, detail)
		}
		return nil, fmt.Errorf("HOUP HTTP 错误: %d", resp.StatusCode)
	}

	var (
		result    json.RawMessage
		unwrapErr error
	)
	if isServiceResp {
		result, unwrapErr = unwrapServiceResponseEnvelope(data)
	} else {
		result, unwrapErr = unwrapHOUPEnvelope(data)
	}
	if unwrapErr != nil {
		logger.Warn("HOUP 接口业务返回失败",
			zap.String("method", method),
			zap.String("url", fullURL),
			zap.Int("status", resp.StatusCode),
			zap.Duration("latency", latency),
			zap.Error(unwrapErr),
		)
		return nil, unwrapErr
	}
	logger.Debug("HOUP 接口请求完成",
		zap.String("method", method),
		zap.String("url", fullURL),
		zap.Int("status", resp.StatusCode),
		zap.Int("responseBytes", len(data)),
		zap.Duration("latency", latency),
	)
	return result, nil
}

func (c *Client) GetProductLines(ctx context.Context, query url.Values) (json.RawMessage, error) {
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/softwarelist/productline?"+query.Encode(), nil, true, false)
}

func (c *Client) GetProducts(ctx context.Context, query url.Values) (json.RawMessage, error) {
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/softwarelist/product?"+query.Encode(), nil, true, false)
}

func (c *Client) GetVersions(ctx context.Context, query url.Values) (json.RawMessage, error) {
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/softwarelist/version?"+query.Encode(), nil, true, false)
}

// GetFiles 对齐 SoftwareSearchBusinessHandler.getSoftware：POST JSON Body 且对三个节点 ID 执行 ConvertToPBIID
func (c *Client) GetFiles(ctx context.Context, req SoftwareFileSearchReq) (json.RawMessage, error) {
	domain := strings.TrimSpace(req.Domain)
	if domain == "" {
		domain = "2"
	}
	body := map[string]string{
		"domain":        domain,
		"productId":     ConvertToPBIID(req.ProductID, domain),
		"versionId":     ConvertToPBIID(req.VersionID, domain),
		"versionName":   strings.TrimSpace(req.VersionName),
		"productLineId": ConvertToPBIID(req.ProductLineID, domain),
		"productName":   strings.TrimSpace(req.ProductName),
	}
	return c.doJSON(ctx, "POST", c.baseURL+"/clientservice/v1/softwarelist/file", body, true, false)
}

// ApplySoftwareFile 对齐 SoftwareSearchBusinessHandler.getSoftwareApply：POST JSON + PBI 转换 + nid
func (c *Client) ApplySoftwareFile(ctx context.Context, req SoftwareApplyReq) (json.RawMessage, error) {
	domain := strings.TrimSpace(req.Domain)
	if domain == "" {
		domain = "2"
	}
	body := map[string]string{
		"domain":        domain,
		"productId":     ConvertToPBIID(req.ProductID, domain),
		"versionId":     ConvertToPBIID(req.VersionID, domain),
		"versionName":   strings.TrimSpace(req.VersionName),
		"productLineId": ConvertToPBIID(req.ProductLineID, domain),
		"nid":           strings.TrimSpace(req.NID),
	}
	return c.doJSON(ctx, "POST", c.baseURL+"/clientservice/v1/softwarelist/file/apply", body, true, false)
}

// GetApplyFiles 对齐 ApplySearchBusinessHandler：POST /clientservice/v1/apply/file
func (c *Client) GetApplyFiles(ctx context.Context, domain, applyNum string) (json.RawMessage, error) {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = "2"
	}
	body := map[string]string{
		"domain":   domain,
		"applyNum": strings.TrimSpace(applyNum),
	}
	return c.doJSON(ctx, "POST", c.baseURL+"/clientservice/v1/apply/file", body, true, false)
}

// GetApplyList 对齐 ApplySearchBusinessHandler：GET /clientservice/v1/apply/list?domain=...
func (c *Client) GetApplyList(ctx context.Context, domain string) (json.RawMessage, error) {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = "2"
	}
	q := url.Values{}
	q.Set("domain", domain)
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/apply/list?"+q.Encode(), nil, true, false)
}

// GetDocumentTypes 对齐 SoftwareSearchBusinessHandler.getDocumentType：POST /clientservice/v1/softwarelist/document/type
func (c *Client) GetDocumentTypes(ctx context.Context, req SoftwareDocTypeReq) (json.RawMessage, error) {
	if strings.TrimSpace(req.Lang) == "" {
		req.Lang = "zh"
	} else {
		req.Lang = strings.TrimSpace(req.Lang)
	}
	req.Domain = strings.TrimSpace(req.Domain)
	req.ProductLineID = strings.TrimSpace(req.ProductLineID)
	req.ProductLineName = strings.TrimSpace(req.ProductLineName)
	req.ProductID = strings.TrimSpace(req.ProductID)
	req.ProductName = strings.TrimSpace(req.ProductName)
	req.VersionID = strings.TrimSpace(req.VersionID)
	req.VersionName = strings.TrimSpace(req.VersionName)
	return c.doJSON(ctx, "POST", c.baseURL+"/clientservice/v1/softwarelist/document/type", req, true, false)
}

// Suggest 对齐 SoftwareSearchBusinessHandler.getSuggestProduct：GET ?domain=<1|2>&keyword=<kw>[&size=<n>]
func (c *Client) Suggest(ctx context.Context, domain, keyword string, size int) (json.RawMessage, error) {
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = "2"
	}
	if domain != "1" && domain != "2" {
		logger.Warn("HOUP 搜索请求 domain 参数无效", zap.String("domain", domain))
		return nil, fmt.Errorf("无效的 domain 参数 %q（仅允许 1=运营商 或 2=企业）", domain)
	}
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		logger.Warn("HOUP 搜索请求 keyword 为空")
		return nil, fmt.Errorf("keyword 不能为空")
	}
	q := url.Values{}
	q.Set("domain", domain)
	q.Set("keyword", kw)
	if size > 0 {
		q.Set("size", strconv.Itoa(size))
	}
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/softwarelist/search/suggest?"+q.Encode(), nil, true, false)
}

func (c *Client) GetDocDetails(ctx context.Context, payload interface{}) (json.RawMessage, error) {
	return c.doJSON(ctx, "POST", c.baseURL+"/clientservice/v1/document/detail/list", payload, true, false)
}

func (c *Client) GetVersionProperties(ctx context.Context, query url.Values) (json.RawMessage, error) {
	q := url.Values{}
	for k, vals := range query {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	if strings.TrimSpace(q.Get("lang")) == "" {
		q.Set("lang", "zh")
	}
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/version/release/properties?"+q.Encode(), nil, true, false)
}

// GetSoftVersions 请求 support.huawei.com，不附带 HOUP 客户端 mTLS 证书，并解包 ServiceResponse.data
func (c *Client) GetSoftVersions(ctx context.Context, payload interface{}) (json.RawMessage, error) {
	return c.doJSON(ctx, "POST", c.softVerURL, payload, false, true)
}
