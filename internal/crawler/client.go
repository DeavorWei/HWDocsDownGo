package crawler

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/config"
	"hwdocsdown/internal/logger"
)

type HttpClient struct {
	client       *http.Client
	isFirstReq   bool
	reqMu        sync.Mutex
	limiter      *AdaptiveRateLimiter
	authProvider AuthProvider
	authMu       sync.RWMutex
}

// SetAuthProvider 绑定动态 SSO 认证提供者（用于免 F12 OAuth2 凭据自动注入）
func (c *HttpClient) SetAuthProvider(p AuthProvider) {
	c.authMu.Lock()
	c.authProvider = p
	c.authMu.Unlock()
}

func (c *HttpClient) getAuthProvider() AuthProvider {
	c.authMu.RLock()
	defer c.authMu.RUnlock()
	return c.authProvider
}

func NewHttpClient() *HttpClient {
	jar, _ := cookiejar.New(nil)
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20,
		IdleConnTimeout:     90 * time.Second,
	}
	cfg := config.GetConfig()
	initialThreads := 8
	if cfg.CrawlerThreads > 0 {
		initialThreads = cfg.CrawlerThreads
	}
	return &HttpClient{
		client: &http.Client{
			Jar:       jar,
			Transport: tr,
			Timeout:   30 * time.Second,
		},
		isFirstReq: true,
		limiter:    NewAdaptiveRateLimiter(initialThreads),
	}
}

// SetProxyFunc 注入动态代理函数（热更新即时生效）
func (c *HttpClient) SetProxyFunc(fn func(*http.Request) (*url.URL, error)) {
	if c.client == nil {
		logger.Warn("设置 HTTP 代理失败：HTTP 客户端尚未初始化")
		return
	}
	if tr, ok := c.client.Transport.(*http.Transport); ok && tr != nil {
		tr.Proxy = fn
		logger.Debug("已更新 HTTP 客户端动态代理函数", zap.Bool("proxyEnabled", fn != nil))
		return
	}
	logger.Warn("设置 HTTP 代理失败：底层 Transport 不是 *http.Transport，动态代理配置未生效")
}

// GetLimiter 获取自适应限流协调器
func (c *HttpClient) GetLimiter() *AdaptiveRateLimiter {
	return c.limiter
}

// SetLimiter 设置自适应限流协调器
func (c *HttpClient) SetLimiter(l *AdaptiveRateLimiter) {
	c.limiter = l
}

// IsWsfCheckError 判断错误是否为华为网关 WSF 校验拦截
func IsWsfCheckError(err error) bool {
	if err == nil {
		return false
	}
	errMsg := strings.ToLower(err.Error())
	return strings.Contains(errMsg, "wsf check error") || strings.Contains(errMsg, "support-productservice-010001")
}

// 对应 ICSLite IcsLiteWebInterceptor.AUTH_URL_KEY_SET：仅白名单 /icsliteweb/ 接口发送 ssouuid（且均不发送 Cookie/Referer/sec-*）
var icsLiteSSOUUIDPaths = []string{
	"/icsliteweb/api/clientdocinfo/getdocinfos",
	"/icsliteweb/api/clientdocinfo/getprodvers",
	"/icsliteweb/api/clientdocinfo/getofficedocinfos",
	"/icsliteweb/api/offlinedownload/list/count",
	"/icsliteweb/api/offlinedownload/list",
	"/icsliteweb/api/soft/version/list",
	"/icsliteweb/api/collect/log",
	"/icsliteweb/api/collect/verify/log",
	"/icsliteweb/api/upgrade/role/match",
	"/icsliteweb/api/privacy/record",
	"/icsliteweb/api/privacy/resign/query",
	"/icsliteweb/api/oauth2/queryuserupgraderinfo",
	"/icsliteweb/api/oauth2/permission/applyactiveaccount",
	"/icsliteweb/rest/v1/hdxreadingpartnerformap",
	"/icsliteweb/api/client/uem/pv/create",
	"/icsliteweb/api/client/uem/available/query",
	"/icsliteweb/api/client/uem/pp/create",
	"/icsliteweb/api/client/tangent/iknow/appdata/create",
}

func isICSLiteWebRequest(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return strings.Contains(rawURL, "/icsliteweb/")
	}
	return strings.HasPrefix(u.Path, "/icsliteweb/")
}

func shouldSendICSLiteSSOUUID(rawURL string) bool {
	u, err := url.Parse(rawURL)
	path := rawURL
	if err == nil {
		path = u.Path
	}
	for _, prefix := range icsLiteSSOUUIDPaths {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// isRetryableHTTPStatus 判断非 2xx HTTP 状态码是否属于可重试的临时/频控异常
func isRetryableHTTPStatus(statusCode int, respBodyStr string) bool {
	if statusCode == http.StatusTooManyRequests || statusCode == http.StatusRequestTimeout {
		return true
	}
	if statusCode >= 500 {
		return true
	}
	return IsRateLimitError(statusCode, respBodyStr, nil)
}

// DoRequest 发起带有完整现代 Chrome 浏览器特性的 HTTP 请求 (支持 Context 取消、自适应降级与随机退避自愈)
func (c *HttpClient) DoRequest(ctx context.Context, method, urlStr string, body []byte, referer string) ([]byte, error) {
	return c.DoRequestWithHeaders(ctx, method, urlStr, body, referer, nil)
}

// DoRequestWithHeaders 支持自定义附加请求头（如 ICSLite UA、Content-Type），自动注入 AuthProvider SSO Cookie 与 ssouuid
func (c *HttpClient) DoRequestWithHeaders(ctx context.Context, method, urlStr string, body []byte, referer string, extraHeaders map[string]string) ([]byte, error) {
	cfg := config.GetConfig()
	logCanceled := func(stage string, attempt int) {
		if ctx == nil {
			return
		}
		logger.Debug("HTTP 请求因上下文取消而中止",
			zap.String("url", urlStr),
			zap.String("stage", stage),
			zap.Int("attempt", attempt),
			zap.Error(ctx.Err()),
		)
	}
	if cfg.RequestDelayMs > 0 {
		if ctx != nil {
			select {
			case <-ctx.Done():
				logCanceled("requestDelay", 0)
				return nil, ctx.Err()
			case <-time.After(time.Duration(cfg.RequestDelayMs) * time.Millisecond):
			}
		} else {
			time.Sleep(time.Duration(cfg.RequestDelayMs) * time.Millisecond)
		}
	}

	if ctx == nil {
		ctx = context.Background()
	}

	// 若存在限流退避冷却期，全局协程在此异步等待，并自带随机微抖动避免瞬时风暴
	if c.limiter != nil {
		if err := c.limiter.WaitCooldown(ctx); err != nil {
			logCanceled("cooldownWait", 0)
			return nil, err
		}
	}

	// 组装 Header 与 Cookie（合并静态 CustomCookie 与动态 OAuth2 SSO Cookie）
	cookieStr := "supportelang=zh; lang=zh; support_last_vist=enterprise; browsehappy=browsehappy"
	var ssoUUID string
	if ap := c.getAuthProvider(); ap != nil {
		if sc := strings.TrimSpace(ap.GetSSOCookie()); sc != "" {
			cookieStr = cookieStr + "; " + sc
		}
		ssoUUID = strings.TrimSpace(ap.GetSSOUUID())
	}
	if strings.TrimSpace(cfg.CustomCookie) != "" {
		cleanedCookie := strings.ReplaceAll(cfg.CustomCookie, "\r", "")
		cleanedCookie = strings.ReplaceAll(cleanedCookie, "\n", " ")
		cleanedCookie = strings.TrimSpace(cleanedCookie)
		if cleanedCookie != "" {
			cookieStr = cookieStr + "; " + cleanedCookie
		}
	}

	c.reqMu.Lock()
	if c.isFirstReq {
		logger.Info("🌐 [首次网络请求] 发起 HTTP 请求",
			zap.String("method", method),
			zap.String("url", urlStr),
			zap.Bool("hasCookie", strings.TrimSpace(cfg.CustomCookie) != "" || ssoUUID != ""),
		)
		c.isFirstReq = false
	} else {
		logger.Debug("发起 HTTP 请求",
			zap.String("method", method),
			zap.String("url", urlStr),
			zap.Int("bodySize", len(body)),
		)
	}
	c.reqMu.Unlock()

	// 重试机制（最多 5 次，为 429 限流随机退避自愈提供充裕窗口）
	const maxAttempts = 5
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			logCanceled("beforeAttempt", attempt)
			return nil, ctx.Err()
		}

		// 若在重试前遇到其他协程触发的冷却期，等待冷却
		if attempt > 1 && c.limiter != nil {
			if err := c.limiter.WaitCooldown(ctx); err != nil {
				logCanceled("retryCooldownWait", attempt)
				return nil, err
			}
		}

		// 【关键修复】：每次重试必须根据源 body 切片重新创建 Reader，避免 POST 重试时 Body 耗尽
		var reqBody io.Reader
		if len(body) > 0 {
			reqBody = bytes.NewReader(body)
		}

		req, err := http.NewRequestWithContext(ctx, method, urlStr, reqBody)
		if err != nil {
			logger.Error("创建 HTTP 请求失败", zap.String("method", method), zap.String("url", urlStr), zap.Error(err))
			return nil, fmt.Errorf("创建请求失败: %w", err)
		}

		isICSLite := isICSLiteWebRequest(urlStr)
		if isICSLite {
			// 对齐 IcsLiteWebInterceptor：/icsliteweb/* 不附带 Chrome sec-*、Origin、Referer 及 Cookie，仅白名单路径发送 ssouuid
			req.Header.Set("Accept", "application/json, text/plain, */*")
			if len(body) > 0 {
				req.Header.Set("Content-Type", "application/json; charset=utf-8")
			}
			if ssoUUID != "" && shouldSendICSLiteSSOUUID(urlStr) {
				req.Header.Set("ssouuid", ssoUUID)
			}
		} else {
			// 完整对齐现代 Chrome 浏览器标头规范（用于企业网文档页与非 /icsliteweb/ 接口）
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/151.0.0.0 Safari/537.36")
			req.Header.Set("Accept", "application/json, text/plain, */*")
			req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7,zh-HK;q=0.6,ja;q=0.5")
			req.Header.Set("sec-ch-ua", `"Not=A?Brand";v="99", "Google Chrome";v="151", "Chromium";v="151"`)
			req.Header.Set("sec-ch-ua-mobile", "?0")
			req.Header.Set("sec-ch-ua-platform", `"Windows"`)
			req.Header.Set("sec-fetch-dest", "empty")
			req.Header.Set("sec-fetch-mode", "cors")
			req.Header.Set("sec-fetch-site", "same-origin")

			if len(body) > 0 {
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Origin", "https://support.huawei.com")
			}
			if referer != "" {
				req.Header.Set("Referer", referer)
			} else {
				req.Header.Set("Referer", "https://support.huawei.com/enterprise/zh/index.html")
			}
			req.Header.Set("Cookie", cookieStr)
		}
		for k, v := range extraHeaders {
			if strings.TrimSpace(v) == "" {
				continue
			}
			if isICSLite {
				lk := strings.ToLower(strings.TrimSpace(k))
				if lk == "cookie" || lk == "referer" || lk == "origin" || strings.HasPrefix(lk, "sec-") {
					continue
				}
			}
			req.Header.Set(k, v)
		}

		startTime := time.Now()
		httpCli := c.client
		if isICSLite && httpCli != nil && httpCli.Jar != nil {
			// 对齐 IcsLiteWebInterceptor：浅拷贝客户端并清空 CookieJar，杜绝共享 Jar 自动附带 Cookie
			cloned := *httpCli
			cloned.Jar = nil
			httpCli = &cloned
		}
		resp, err := httpCli.Do(req)
		latency := time.Since(startTime)

		if err != nil {
			if ctx.Err() != nil {
				logCanceled("httpDo", attempt)
				return nil, ctx.Err()
			}
			lastErr = err
			var backoff time.Duration = time.Duration(attempt*800) * time.Millisecond
			if c.limiter != nil {
				b, _, _ := c.limiter.ReportError(0, "", err)
				if b > 0 {
					backoff = b
				}
			}
			if attempt >= maxAttempts {
				logger.Warn("HTTP 请求连接失败，已达最大重试次数",
					zap.String("method", method),
					zap.String("url", urlStr),
					zap.Int("attempt", attempt),
					zap.Int("maxAttempts", maxAttempts),
					zap.Duration("latency", latency),
					zap.Error(err),
				)
				break
			}
			logger.Warn("HTTP 请求连接失败，执行随机退避重试...",
				zap.String("method", method),
				zap.String("url", urlStr),
				zap.Int("attempt", attempt),
				zap.Int("maxAttempts", maxAttempts),
				zap.Duration("latency", latency),
				zap.Duration("backoff", backoff),
				zap.Error(err),
			)
			select {
			case <-ctx.Done():
				logCanceled("retryBackoff", attempt)
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
			continue
		}

		respBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			logger.Warn("读取 HTTP 响应体失败",
				zap.String("url", urlStr),
				zap.Int("status", resp.StatusCode),
				zap.Int("attempt", attempt),
				zap.Int("maxAttempts", maxAttempts),
				zap.Error(err),
			)
			continue
		}

		// 成功返回 2xx
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if strings.Contains(string(respBody), `"WSF check error"`) {
				logger.Warn("🚨 接口被华为安全网关拦截 (WSF Check Error)",
					zap.String("url", urlStr),
					zap.Int("status", resp.StatusCode),
					zap.Duration("latency", latency),
					zap.String("response", truncate(string(respBody), 150)),
					zap.String("suggestion", "请在【系统设置】中粘贴有效浏览器 Cookie 后重试"),
				)
				return nil, fmt.Errorf("华为安全网关拦截 (WSF check error): %s", string(respBody))
			}

			// 上报成功请求，帮助自适应协调器探测并发健康状态
			if c.limiter != nil {
				c.limiter.ReportSuccess()
			}

			logger.Debug("HTTP 请求成功",
				zap.String("url", urlStr),
				zap.Int("status", resp.StatusCode),
				zap.Int("bytes", len(respBody)),
				zap.Duration("latency", latency),
			)
			return respBody, nil
		}

		// 400 WSF 拦截
		respBodyStr := string(respBody)
		if resp.StatusCode == 400 && strings.Contains(respBodyStr, "WSF check error") {
			logger.Warn("🚨 接口被华为安全网关拦截 (WSF Check Error 400)",
				zap.String("url", urlStr),
				zap.Int("status", resp.StatusCode),
				zap.Duration("latency", latency),
				zap.String("response", truncate(respBodyStr, 150)),
				zap.String("suggestion", "请在【系统设置】中粘贴有效浏览器 Cookie 后重试"),
			)
			return nil, fmt.Errorf("华为安全网关拦截 (WSF check error): %s", respBodyStr)
		}

		// 确定性客户端错误（如 400 参数校验失败、401/403/404 等非频控 4xx）：直接返回，不重试且不污染全局限流器
		if !isRetryableHTTPStatus(resp.StatusCode, respBodyStr) {
			logger.Warn("HTTP 响应返回不可重试状态码，直接终止请求",
				zap.String("url", urlStr),
				zap.Int("status", resp.StatusCode),
				zap.Duration("latency", latency),
				zap.String("response", truncate(respBodyStr, 150)),
			)
			return nil, fmt.Errorf("HTTP 状态码错误: %d, 返回内容: %s", resp.StatusCode, truncate(respBodyStr, 100))
		}

		// 遇到 429 限流或 5xx 等可重试异常：触发随机退避并调减并发线程数
		var backoff time.Duration = time.Duration(attempt*1000) * time.Millisecond
		var currentLimit int
		if c.limiter != nil {
			backoff, currentLimit, _ = c.limiter.ReportError(resp.StatusCode, respBodyStr, nil)
		}

		lastErr = fmt.Errorf("HTTP 状态码错误: %d, 返回内容: %s", resp.StatusCode, truncate(respBodyStr, 100))
		if attempt >= maxAttempts {
			logger.Warn("HTTP 响应状态码异常，已达最大重试次数",
				zap.String("method", method),
				zap.String("url", urlStr),
				zap.Int("status", resp.StatusCode),
				zap.Int("attempt", attempt),
				zap.Int("maxAttempts", maxAttempts),
				zap.Duration("latency", latency),
				zap.Int("currentConcurrencyLimit", currentLimit),
				zap.String("response", truncate(respBodyStr, 150)),
			)
			break
		}

		logger.Warn("HTTP 响应状态码异常，执行随机退避重试",
			zap.String("method", method),
			zap.String("url", urlStr),
			zap.Int("status", resp.StatusCode),
			zap.Int("attempt", attempt),
			zap.Int("maxAttempts", maxAttempts),
			zap.Duration("latency", latency),
			zap.Duration("backoff", backoff),
			zap.Int("currentConcurrencyLimit", currentLimit),
			zap.String("response", truncate(respBodyStr, 150)),
		)

		select {
		case <-ctx.Done():
			logCanceled("statusRetryBackoff", attempt)
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
	}

	logger.Error(fmt.Sprintf("HTTP 请求重试 %d 次后仍失败", maxAttempts), zap.String("method", method), zap.String("url", urlStr), zap.Error(lastErr))
	return nil, lastErr
}

func truncate(s string, maxLen int) string {
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}
