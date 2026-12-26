package api

import (
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

// isLocalOrigin 严格解析 Origin URL，仅允许本机 localhost / 127.0.0.1 / ::1 的 http(s) 来源，杜绝前缀/userinfo 绕过
func isLocalOrigin(origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Path != "" && u.Path != "/" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// sensitiveQueryKeyParts 查询参数名包含这些片段时视为敏感信息，在访问日志中脱敏
var sensitiveQueryKeyParts = []string{
	"token", "auth", "cookie", "session", "passw", "passwd", "secret",
	"credential", "signature", "sign", "nonce", "mtoken", "apikey", "accesskey", "privatekey",
}

// sanitizeQueryForLog 对访问日志中的查询串做脱敏，避免凭据/签名随 URL 落日志
func sanitizeQueryForLog(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "<unparsable-query>"
	}
	for key := range values {
		lower := strings.ToLower(key)
		for _, part := range sensitiveQueryKeyParts {
			if strings.Contains(lower, part) {
				for i := range values[key] {
					values[key][i] = "***"
				}
				break
			}
		}
	}
	return values.Encode()
}

// SetupRouter 配置 Gin HTTP 路由
func SetupRouter(h *ServerHandler, staticFS fs.FS) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	// 自定义 Panic 恢复：保留 500 响应，同时把 Panic 值与堆栈写入结构化日志（默认 gin.Recovery 只写 stderr）
	r.Use(gin.CustomRecovery(func(c *gin.Context, recovered interface{}) {
		logger.Error("HTTP 请求处理发生 Panic，已恢复并返回 500",
			zap.Any("panic", recovered),
			zap.String("stack", string(debug.Stack())),
			zap.String("method", c.Request.Method),
			zap.String("path", c.Request.URL.Path),
			zap.String("clientIp", c.ClientIP()),
		)
		c.AbortWithStatus(http.StatusInternalServerError)
	}))

	// 【安全加固】：CORS / CSRF 中间件严格拦截非本地 Origin（仅放行主端口 ICSLite 兼容 WS 由其专用白名单校验）
	r.Use(func(c *gin.Context) {
		origin := strings.TrimSpace(c.Request.Header.Get("Origin"))
		isCompatWS := c.Request.URL.Path == "/icslite/websocket/dl/message/processing"
		if origin != "" && !isCompatWS && !isLocalOrigin(origin) {
			// 该分支在访问日志中间件之前直接 Abort，需在此显式记录被拒绝的非本地来源请求
			logger.Warn("HTTP API 拒绝非本地 Origin 的跨域请求",
				zap.String("method", c.Request.Method),
				zap.String("path", c.Request.URL.Path),
				zap.String("origin", origin),
				zap.String("clientIp", c.ClientIP()),
			)
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"code":    403,
				"message": "拒绝非本地来源的跨域请求",
			})
			return
		}
		if origin != "" && isLocalOrigin(origin) {
			c.Writer.Header().Set("Access-Control-Allow-Origin", origin)
			c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		c.Writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Origin, Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization")
		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	})

	// API 分级访问日志中间件：正常 2xx 记 DEBUG，4xx 记 WARN，5xx 记 ERROR
	r.Use(func(c *gin.Context) {
		path := c.Request.URL.Path
		if !strings.HasPrefix(path, "/api/") {
			c.Next()
			return
		}
		start := time.Now()
		c.Next()
		status := c.Writer.Status()
		latency := time.Since(start)
		fields := []zap.Field{
			zap.String("method", c.Request.Method),
			zap.String("path", path),
			zap.String("query", sanitizeQueryForLog(c.Request.URL.RawQuery)),
			zap.Int("status", status),
			zap.Duration("latency", latency),
			zap.Int("respBytes", c.Writer.Size()),
			zap.String("clientIp", c.ClientIP()),
		}
		switch {
		case status >= 500:
			logger.Error("HTTP API 服务端错误", fields...)
		case status >= 400:
			logger.Warn("HTTP API 客户端请求异常", fields...)
		default:
			logger.Debug("HTTP API 请求完成", fields...)
		}
	})

	// API 路由组
	apiGroup := r.Group("/api")
	{
		apiGroup.GET("/categories", h.GetCategories)
		apiGroup.GET("/products", h.GetProducts)
		apiGroup.GET("/submodels-versions", h.GetSubModelsAndVersions)
		apiGroup.GET("/doc-categories", h.GetDocCategories)
		apiGroup.GET("/documents", h.QueryDocuments)
		apiGroup.GET("/documents/nids", h.GetFilteredDocNIDs)
		apiGroup.POST("/download", h.AddDownloadTask)
		apiGroup.GET("/tasks", h.GetAllTasks)
		apiGroup.GET("/tasks/trash", h.GetTrashedTasks)
		apiGroup.GET("/tasks/export", h.ExportTasksCSV)
		apiGroup.POST("/tasks/clear", h.ClearDownloadTasks)
		apiGroup.DELETE("/tasks", h.ClearDownloadTasks)
		apiGroup.POST("/tasks/:id/pause", h.PauseTask)
		apiGroup.POST("/tasks/:id/resume", h.ResumeTask)
		apiGroup.POST("/tasks/:id/restore", h.RestoreTask)
		apiGroup.DELETE("/tasks/:id/permanent", h.PermanentDeleteTask)
		apiGroup.DELETE("/tasks/:id", h.DeleteTask)
		apiGroup.POST("/scan", h.TriggerLocalScan)

		// Uniportal OAuth2 认证接口
		apiGroup.GET("/auth/status", h.GetAuthStatus)
		apiGroup.POST("/auth/login/start", h.StartAuthLogin)
		apiGroup.POST("/auth/mtoken-callback", h.AuthMTokenCallback)
		apiGroup.POST("/auth/logout", h.AuthLogout)

		// 浏览器下载接管与云端离线队列接口
		apiGroup.GET("/browser-dl/status", h.GetBrowserDLStatus)
		apiGroup.POST("/browser-dl/register", h.RegisterBrowserDLProtocol)
		apiGroup.POST("/browser-dl/unregister", h.UnregisterBrowserDLProtocol)
		apiGroup.POST("/browser-dl/compat/toggle", h.ToggleBrowserDLCompat)
		apiGroup.GET("/browser-dl/offline-queue/count", h.GetOfflineQueueCount)
		apiGroup.GET("/browser-dl/offline-queue/items", h.GetOfflineQueueItems)
		apiGroup.POST("/browser-dl/offline-queue/pull", h.PullOfflineQueue)
		apiGroup.POST("/browser-dl/offline-queue/enqueue", h.EnqueueOfflineQueueItems)
		apiGroup.POST("/browser-dl/offline-queue/delete", h.DeleteOfflineQueueItems)

		// 爬虫接口
		apiGroup.POST("/crawl/start", h.StartCrawl)
		apiGroup.POST("/crawl/stop", h.StopCrawl)
		apiGroup.POST("/crawl/continue", h.ContinueCrawl)
		apiGroup.POST("/crawl/engine-mode", h.SetCrawlEngineMode)
		apiGroup.GET("/crawl/status", h.GetCrawlStatus)
		apiGroup.GET("/category-sync/status", h.GetCategorySyncStatus)
		apiGroup.POST("/category-sync/start", h.StartCategorySync)

		apiGroup.GET("/statistics", h.GetStatistics)
		apiGroup.GET("/local-libraries", h.GetLocalLibraries)

		// ICSLite 官方文档接口直查
		apiGroup.GET("/icslite/prodnames", h.GetICSLiteProdNames)
		apiGroup.GET("/icslite/prodvers", h.GetICSLiteProdVersions)
		apiGroup.GET("/icslite/docs", h.GetICSLiteDocs)
		apiGroup.POST("/icslite/office-docs", h.SearchICSLiteOfficeDocs)
		apiGroup.POST("/icslite/check-offline", h.CheckICSLiteDocsOffline)

		apiGroup.GET("/settings", h.GetSettings)
		apiGroup.POST("/settings", h.UpdateSettings)
		apiGroup.POST("/system/open-folder", h.OpenFolder)
		apiGroup.POST("/system/shutdown", h.Shutdown)

		// 代理管理
		apiGroup.GET("/system/proxy", h.GetProxyConfig)
		apiGroup.POST("/system/proxy", h.UpdateProxyConfig)
		apiGroup.POST("/system/proxy/test", h.TestProxyConfig)

		// HOUP mTLS 与找软件
		apiGroup.GET("/houp/cert/status", h.GetHOUPCertStatus)
		apiGroup.POST("/houp/cert/issue", h.IssueHOUPCert)
		apiGroup.POST("/houp/cert/renew", h.RenewHOUPCert)
		apiGroup.GET("/houp/productlines", h.GetHOUPProductLines)
		apiGroup.GET("/houp/products", h.GetHOUPProducts)
		apiGroup.GET("/houp/versions", h.GetHOUPVersions)
		apiGroup.GET("/houp/files", h.GetHOUPFiles)
		apiGroup.POST("/houp/files", h.GetHOUPFiles)
		apiGroup.POST("/houp/files/apply", h.ApplyHOUPSoftwareFile)
		apiGroup.POST("/houp/apply/file", h.GetHOUPApplyFiles)
		apiGroup.GET("/houp/apply/list", h.GetHOUPApplyList)
		apiGroup.POST("/houp/doc-types", h.GetHOUPDocTypes)
		apiGroup.GET("/houp/suggest", h.GetHOUPSuggest)
		apiGroup.POST("/houp/doc-details", h.GetHOUPDocDetails)
		apiGroup.GET("/houp/version-properties", h.GetHOUPVersionProperties)
		apiGroup.POST("/houp/soft-versions", h.GetHOUPSoftVersions)
		apiGroup.POST("/houp/download", h.DownloadHOUPSoftware)

		// CMS / OpenPGP 签名校验与 CRL
		apiGroup.POST("/verify/file", h.VerifyLocalFile)
		apiGroup.POST("/verify/crl/update", h.UpdateCRL)

		// 收藏夹
		apiGroup.GET("/favorites", h.GetFavorites)
		apiGroup.POST("/favorites", h.AddFavorite)
		apiGroup.DELETE("/favorites/:nid", h.RemoveFavorite)

		// 后台定时巡检
		apiGroup.GET("/schedule/status", h.GetScheduleStatus)
		apiGroup.POST("/schedule/run/:job", h.RunScheduleJob)

		// HDX / HWICS 离线阅读与 TOC 对比
		apiGroup.GET("/reader/libraries", h.GetReaderLibraries)
		apiGroup.GET("/reader/toc/:libId", h.GetReaderTOC)
		apiGroup.GET("/reader/asset/:libId/*filepath", h.GetReaderAsset)
		apiGroup.GET("/reader/diff", h.DiffReaderTOC)
	}

	// WebSocket 端点
	r.GET("/ws", h.HandleWebSocket)
	// 主端口同步暴露 ICSLite 兼容浏览器接管 WS 端点（作为 51299 备用）
	r.GET("/icslite/websocket/dl/message/processing", h.HandleBrowserDLWebSocket)

	// 嵌入式静态资源与 SPA 页面
	if staticFS != nil {
		indexHTML, indexErr := fs.ReadFile(staticFS, "index.html")
		if indexErr != nil {
			logger.Error("读取嵌入式前端入口 index.html 失败，SPA 兜底页面将为空", errorField(indexErr))
		}
		r.NoRoute(func(c *gin.Context) {
			if strings.HasPrefix(c.Request.URL.Path, "/api/") {
				// 未注册的 /api 路由（含方法不匹配）会落入 SPA 兜底并返回 index.html，显式告警便于发现前后端接口不一致
				logger.Warn("HTTP 请求了未注册的 API 路由，已回退到 SPA 页面",
					zap.String("method", c.Request.Method),
					zap.String("path", c.Request.URL.Path),
					zap.String("query", sanitizeQueryForLog(c.Request.URL.RawQuery)),
					zap.String("clientIp", c.ClientIP()),
				)
			}
			// 禁止浏览器缓存嵌入式前端，避免程序升级后仍加载旧版页面
			c.Header("Cache-Control", "no-store, no-cache, must-revalidate")
			c.Header("Pragma", "no-cache")
			c.Header("Expires", "0")
			path := strings.TrimPrefix(c.Request.URL.Path, "/")
			if path != "" && path != "index.html" {
				if data, err := fs.ReadFile(staticFS, path); err == nil {
					mimeType := mime.TypeByExtension(filepath.Ext(path))
					if mimeType == "" {
						mimeType = "application/octet-stream"
					}
					c.Data(http.StatusOK, mimeType, data)
					return
				}
			}
			c.Data(http.StatusOK, "text/html; charset=utf-8", indexHTML)
		})
	}

	return r
}
