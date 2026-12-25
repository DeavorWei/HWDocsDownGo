package houp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// Client 封装 HOUP 软件搜索与文档关联接口（支持 mTLS 证书与动态代理）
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

// ConvertToPBIID 对齐 ICSLite convertToPbiId：domain == "1" -> PBI2-，否则 PBI1-
func ConvertToPBIID(id, domain string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "PBI1-") || strings.HasPrefix(id, "PBI2-") {
		return id
	}
	if strings.TrimSpace(domain) == "1" {
		return "PBI2-" + id
	}
	return "PBI1-" + id
}

func (c *Client) newHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy:               proxy.GlobalProxyFunc,
		MaxIdleConns:        20,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     60 * time.Second,
	}
	if c.certMgr != nil {
		tr.TLSClientConfig = c.certMgr.GetTLSConfig()
	}
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: tr,
	}
}

func (c *Client) doJSON(ctx context.Context, method, fullURL string, payload interface{}) (json.RawMessage, error) {
	var bodyReader io.Reader
	var bodyBytes int
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		bodyBytes = len(b)
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("lang", "zh")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", crawler.BuildICSLiteUserAgent("zh", "enterprise"))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	cookieStr, hasSSO, hasCustom := buildHOUPCookie(c.authProv)
	if cookieStr != "" {
		req.Header.Set("Cookie", cookieStr)
	}
	if c.authProv != nil {
		if uuid := c.authProv.GetSSOUUID(); uuid != "" && strings.Contains(fullURL, "/icsliteweb/") {
			req.Header.Set("ssouuid", uuid)
		}
	}

	hasCert := c.certMgr != nil && c.certMgr.GetStatus().HasCert
	logger.Debug("发起 HOUP 接口请求",
		zap.String("method", method),
		zap.String("url", fullURL),
		zap.Int("payloadBytes", bodyBytes),
		zap.Bool("hasCert", hasCert),
		zap.Bool("hasSsoCookie", hasSSO),
		zap.Bool("hasCustomCookie", hasCustom),
	)

	start := time.Now()
	resp, err := c.newHTTPClient().Do(req)
	latency := time.Since(start)
	if err != nil {
		logger.Error("HOUP 接口网络请求失败",
			zap.String("method", method),
			zap.String("url", fullURL),
			zap.Bool("hasCert", hasCert),
			zap.Duration("latency", latency),
			zap.Error(err),
		)
		return nil, fmt.Errorf("HOUP 请求失败: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		logger.Error("读取 HOUP 响应失败", zap.String("url", fullURL), zap.Error(err))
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
			zap.Bool("hasCert", hasCert),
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
	logger.Debug("HOUP 接口请求成功",
		zap.String("method", method),
		zap.String("url", fullURL),
		zap.Int("status", resp.StatusCode),
		zap.Int("bytes", len(data)),
		zap.Duration("latency", latency),
	)
	return json.RawMessage(data), nil
}

func (c *Client) GetProductLines(ctx context.Context, query url.Values) (json.RawMessage, error) {
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/softwarelist/productline?"+query.Encode(), nil)
}

func (c *Client) GetProducts(ctx context.Context, query url.Values) (json.RawMessage, error) {
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/softwarelist/product?"+query.Encode(), nil)
}

func (c *Client) GetVersions(ctx context.Context, query url.Values) (json.RawMessage, error) {
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/softwarelist/version?"+query.Encode(), nil)
}

func (c *Client) GetFiles(ctx context.Context, query url.Values) (json.RawMessage, error) {
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/softwarelist/file?"+query.Encode(), nil)
}

func (c *Client) Suggest(ctx context.Context, keyword string) (json.RawMessage, error) {
	q := url.Values{}
	q.Set("keyword", strings.TrimSpace(keyword))
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/softwarelist/search/suggest?"+q.Encode(), nil)
}

func (c *Client) GetDocDetails(ctx context.Context, payload interface{}) (json.RawMessage, error) {
	return c.doJSON(ctx, "POST", c.baseURL+"/clientservice/v1/document/detail/list", payload)
}

func (c *Client) GetVersionProperties(ctx context.Context, query url.Values) (json.RawMessage, error) {
	return c.doJSON(ctx, "GET", c.baseURL+"/clientservice/v1/version/release/properties?"+query.Encode(), nil)
}

func (c *Client) GetSoftVersions(ctx context.Context, payload interface{}) (json.RawMessage, error) {
	return c.doJSON(ctx, "POST", c.softVerURL, payload)
}
