package api

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"hwdocsdown/internal/auth"
	"hwdocsdown/internal/browserdl"
	"hwdocsdown/internal/config"
	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/downloader"
	"hwdocsdown/internal/houp"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/proxy"
	"hwdocsdown/internal/reader"
	"hwdocsdown/internal/scanner"
	"hwdocsdown/internal/schedule"
	"hwdocsdown/internal/store"
	"hwdocsdown/internal/verify"
)

type ServerHandler struct {
	repo           *store.Repository
	catCrawler     *crawler.CategoryCrawler
	docCrawler     *crawler.DocCrawler
	icsLiteClient  *crawler.ICSLiteClient
	uniportalAuth  *auth.UniportalAuth
	browserHandler *browserdl.Handler
	compatServer   *browserdl.CompatServer
	offlineQueue   *browserdl.OfflineQueueClient
	proxyMgr       *proxy.Manager
	houpCertMgr    *houp.CertManager
	houpClient     *houp.Client
	verifier       *verify.Verifier
	scheduler      *schedule.Scheduler
	readerMgr      *reader.ReaderManager
	crawlerEngine  *crawler.CrawlerEngine
	downManager    *downloader.DownloadManager
	localScanner   *scanner.LocalScanner
	wsUpgrader     websocket.Upgrader
	hub            *WSHub
	quitChan       chan os.Signal
}

func NewServerHandler(
	repo *store.Repository,
	catCrawler *crawler.CategoryCrawler,
	docCrawler *crawler.DocCrawler,
	crawlerEngine *crawler.CrawlerEngine,
	downManager *downloader.DownloadManager,
	localScanner *scanner.LocalScanner,
	quitChan chan os.Signal,
) *ServerHandler {
	hub := NewWSHub()
	h := &ServerHandler{
		repo:          repo,
		catCrawler:    catCrawler,
		docCrawler:    docCrawler,
		crawlerEngine: crawlerEngine,
		downManager:   downManager,
		localScanner:  localScanner,
		hub:           hub,
		quitChan:      quitChan,
		wsUpgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool {
				origin := r.Header.Get("Origin")
				return isLocalOrigin(origin)
			},
		},
	}

	// 监听下载管理器的进度并推送到 WebSocket
	downManager.Subscribe(func(event downloader.ProgressEvent) {
		h.hub.Broadcast(map[string]interface{}{
			"type": "DOWNLOAD_PROGRESS",
			"data": event,
		})
		if event.Status == downloader.StatusFailed &&
			(strings.Contains(event.ErrorMsg, "登录") || strings.Contains(event.ErrorMsg, "Cookie") || strings.Contains(event.ErrorMsg, "权限")) {
			h.hub.Broadcast(map[string]interface{}{
				"type": "DOWNLOAD_AUTH_REQUIRED",
				"data": gin.H{
					"taskId":   event.TaskID,
					"docNid":   event.DocNID,
					"docName":  event.DocName,
					"errorMsg": event.ErrorMsg,
				},
			})
		}
	})

	// 监听爬虫结束事件并广播
	crawlerEngine.SetOnFinished(func(success bool, msg string) {
		logger.Info("爬虫引擎任务完成", zap.Bool("success", success), zap.String("msg", msg))
		h.hub.Broadcast(map[string]interface{}{
			"type": "CRAWLER_FINISHED",
			"data": gin.H{
				"isBusy":  false,
				"success": success,
				"msg":     msg,
			},
		})
	})

	// 监听 WSF 安全拦截暂停事件并广播（任务挂起等待用户点击继续，不发送 FINISHED）
	crawlerEngine.SetOnBlocked(func(reason string) {
		logger.Warn("爬虫引擎因网关安全拦截暂停，等待用户继续", zap.String("reason", reason))
		st := crawlerEngine.GetStatus()
		h.hub.Broadcast(map[string]interface{}{
			"type": "CRAWLER_WSF_BLOCKED",
			"data": gin.H{
				"reason":          reason,
				"paused":          true,
				"pendingProducts": st.PendingProducts,
				"remainingLines":  st.RemainingLines,
			},
		})
	})

	// 订阅实时日志并推送到 WebSocket
	logger.SubscribeLog(func(level string, msg string) {
		h.hub.Broadcast(map[string]interface{}{
			"type": "SYSTEM_LOG",
			"data": gin.H{
				"level": level,
				"msg":   msg,
			},
		})
	})

	return h
}

// SetICSLiteClient 注入 ICSLiteWeb 客户端
func (h *ServerHandler) SetICSLiteClient(c *crawler.ICSLiteClient) {
	h.icsLiteClient = c
}

func success(c *gin.Context, data interface{}) {
	c.JSON(http.StatusOK, gin.H{
		"code":    0,
		"message": "success",
		"data":    data,
	})
}

func fail(c *gin.Context, code int, msg string) {
	fields := []zap.Field{
		zap.String("method", c.Request.Method),
		zap.String("path", c.Request.URL.Path),
		zap.Int("bizCode", code),
		zap.String("message", msg),
	}
	if code >= 500 {
		logger.Error("API 业务处理失败", fields...)
	} else {
		logger.Warn("API 请求参数或状态拒绝", fields...)
	}
	c.JSON(http.StatusOK, gin.H{
		"code":    code,
		"message": msg,
		"data":    nil,
	})
}

// GetCategories 获取大类及二级产品线
func (h *ServerHandler) GetCategories(c *gin.Context) {
	cats, err := h.repo.GetAllCategories()
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, cats)
}

// GetProducts 获取产品线下的产品系列 (支持可选按 series/naviGroup 过滤)
func (h *ServerHandler) GetProducts(c *gin.Context) {
	lineID := c.Query("lineId")
	if lineID == "" {
		fail(c, 400, "lineId 不能为空")
		return
	}
	series := c.Query("series")
	var prods []store.Product
	var err error
	if series != "" {
		prods, err = h.repo.GetProductsByProductLineIDAndSeries(lineID, series)
	} else {
		prods, err = h.repo.GetProductsByProductLineID(lineID)
	}
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, prods)
}

// GetSubModelsAndVersions 获取产品下的子型号和版本
func (h *ServerHandler) GetSubModelsAndVersions(c *gin.Context) {
	productID := c.Query("productId")
	if productID == "" {
		fail(c, 400, "productId 不能为空")
		return
	}
	subModels, versions, err := h.repo.GetSubModelsAndVersions(productID)
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, gin.H{
		"subModels": subModels,
		"versions":  versions,
	})
}

// GetDocCategories 获取资料分类/标签列表
func (h *ServerHandler) GetDocCategories(c *gin.Context) {
	productID := c.Query("productId")
	lineID := c.Query("lineId")
	categoryID := c.Query("categoryId")
	cats, err := h.repo.GetDocCategories(productID, lineID, categoryID)
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, cats)
}

// QueryDocuments 多条件筛选文档
func (h *ServerHandler) QueryDocuments(c *gin.Context) {
	var q store.DocFilterQuery
	if err := c.ShouldBindQuery(&q); err != nil {
		fail(c, 400, "参数格式错误")
		return
	}
	if c.Query("isRegex") == "true" || c.Query("isRegex") == "1" {
		q.IsRegex = true
	}
	res, err := h.repo.QueryDocuments(q)
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, res)
}

// GetFilteredDocNIDs 获取当前筛选条件下的所有文档 NID 列表 (用于跨页全选与批量下载)
func (h *ServerHandler) GetFilteredDocNIDs(c *gin.Context) {
	var q store.DocFilterQuery
	if err := c.ShouldBindQuery(&q); err != nil {
		fail(c, 400, "参数格式错误")
		return
	}
	if c.Query("isRegex") == "true" || c.Query("isRegex") == "1" {
		q.IsRegex = true
	}
	nids, err := h.repo.QueryDocumentNIDs(q)
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, nids)
}

// AddDownloadTask 添加下载任务
func (h *ServerHandler) AddDownloadTask(c *gin.Context) {
	var req struct {
		NIDs []string `json:"nids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.NIDs) == 0 {
		logger.Warn("API 添加下载任务失败: 参数为空或格式错误")
		fail(c, 400, "请提供要下载的文档 NID 列表")
		return
	}

	logger.Info("API 接收到添加下载任务请求", zap.Int("nidCount", len(req.NIDs)))
	var addedTasks []*store.DownloadTask
	for _, nid := range req.NIDs {
		doc, err := h.repo.GetDocumentByNID(nid)
		if err == nil && doc != nil {
			t, err := h.downManager.AddTask(doc)
			if err == nil {
				addedTasks = append(addedTasks, t)
			}
		} else {
			logger.Warn("未在数据库中找到文档记录", zap.String("nid", nid))
		}
	}

	success(c, gin.H{
		"addedCount": len(addedTasks),
		"tasks":      addedTasks,
	})
}

// GetAllTasks 获取所有下载任务
func (h *ServerHandler) GetAllTasks(c *gin.Context) {
	tasks, err := h.repo.GetAllDownloadTasks()
	if err != nil {
		logger.Error("API 获取下载任务失败", zap.Error(err))
		fail(c, 500, err.Error())
		return
	}
	success(c, tasks)
}

// PauseTask 暂停任务
func (h *ServerHandler) PauseTask(c *gin.Context) {
	taskID := c.Param("id")
	logger.Info("API 触发暂停下载任务", zap.String("taskId", taskID))
	h.downManager.PauseTask(taskID)
	success(c, true)
}

// ResumeTask 继续任务
func (h *ServerHandler) ResumeTask(c *gin.Context) {
	taskID := c.Param("id")
	logger.Info("API 触发恢复下载任务", zap.String("taskId", taskID))
	err := h.downManager.ResumeTask(taskID)
	if err != nil {
		logger.Error("API 恢复下载任务失败", zap.String("taskId", taskID), zap.Error(err))
		fail(c, 500, err.Error())
		return
	}
	success(c, true)
}

// DeleteTask 软删除任务（移入回收站）
func (h *ServerHandler) DeleteTask(c *gin.Context) {
	taskID := c.Param("id")
	logger.Info("API 触发移入回收站下载任务", zap.String("taskId", taskID))
	if err := h.downManager.SoftDeleteTask(taskID); err != nil {
		logger.Error("API 移入回收站失败", zap.String("taskId", taskID), zap.Error(err))
		fail(c, 500, err.Error())
		return
	}
	success(c, true)
}

// ClearDownloadTasks 一键清除下载任务记录（只删除数据库记录，绝不删除本地文件）
func (h *ServerHandler) ClearDownloadTasks(c *gin.Context) {
	scope := strings.TrimSpace(c.Query("scope"))
	if scope == "" && c.Request.ContentLength > 0 {
		var req struct {
			Scope string `json:"scope"`
		}
		_ = c.ShouldBindJSON(&req)
		scope = strings.TrimSpace(req.Scope)
	}
	if scope == "" {
		scope = "all"
	}

	logger.Info("API 接收到一键清除下载任务记录请求（不删除本地文件）", zap.String("scope", scope))
	cleared, err := h.downManager.ClearTaskRecords(scope)
	if err != nil {
		logger.Warn("API 一键清除下载任务记录失败", zap.String("scope", scope), zap.Error(err))
		fail(c, 400, err.Error())
		return
	}
	success(c, gin.H{
		"scope":        scope,
		"clearedCount": cleared,
	})
}

// TriggerLocalScan 触发本地扫描与自动打标
func (h *ServerHandler) TriggerLocalScan(c *gin.Context) {
	var req struct {
		DirPath string `json:"dirPath"`
	}
	c.ShouldBindJSON(&req)

	cfg := config.GetConfig()
	dirPath := req.DirPath
	if dirPath == "" {
		dirPath = cfg.DownloadDir
	}
	logger.Info("API 接收到触发本地扫描请求", zap.String("dirPath", dirPath))

	res, err := h.localScanner.ScanDirectory(dirPath)
	if err != nil {
		logger.Error("API 本地目录扫描执行失败", zap.String("dirPath", dirPath), zap.Error(err))
		fail(c, 500, "本地目录扫描失败: "+err.Error())
		return
	}
	success(c, res)
}

func (h *ServerHandler) crawlerCallbacks() (func(string), func(int, int, string)) {
	onLog := func(msg string) {
		h.hub.Broadcast(map[string]interface{}{
			"type": "CRAWLER_LOG",
			"data": msg,
		})
	}

	onProgress := func(cur, tot int, item string) {
		h.hub.Broadcast(map[string]interface{}{
			"type": "CRAWLER_PROGRESS",
			"data": gin.H{
				"current": cur,
				"total":   tot,
				"item":    item,
			},
		})
	}
	return onLog, onProgress
}

// StartCrawl 启动在线爬虫（支持全量、大类、产品线、产品系列或单个型号）
func (h *ServerHandler) StartCrawl(c *gin.Context) {
	var req struct {
		CategoryID       string `json:"categoryId"`
		LineID           string `json:"lineId"`
		Series           string `json:"series"`
		ProductID        string `json:"productId"`
		UseICSLiteEngine *bool  `json:"useIcsLiteEngine"`
	}
	c.ShouldBindJSON(&req)
	if req.UseICSLiteEngine != nil {
		config.SetUseICSLiteEngine(h.repo, *req.UseICSLiteEngine)
	}
	logger.Info("API 接收到启动爬虫请求",
		zap.String("categoryId", req.CategoryID),
		zap.String("lineId", req.LineID),
		zap.String("series", req.Series),
		zap.String("productId", req.ProductID),
		zap.Bool("useIcsLiteEngine", config.GetConfig().UseICSLiteEngine),
	)

	onLog, onProgress := h.crawlerCallbacks()

	if req.CategoryID != "" || req.LineID != "" || req.Series != "" || req.ProductID != "" {
		err := h.crawlerEngine.StartScopedCrawl(req.CategoryID, req.LineID, req.Series, req.ProductID, onLog, onProgress)
		if err != nil {
			logger.Warn("API 启动定向爬取失败", zap.Error(err))
			fail(c, 400, err.Error())
			return
		}
		success(c, "已启动定向爬取任务")
		return
	}

	err := h.crawlerEngine.StartFullCrawl(onLog, onProgress)
	if err != nil {
		logger.Warn("API 启动全量爬取失败", zap.Error(err))
		fail(c, 400, err.Error())
		return
	}
	success(c, "已启动全量深度文档爬取")
}

// StopCrawl 停止爬虫
func (h *ServerHandler) StopCrawl(c *gin.Context) {
	logger.Info("API 接收到停止爬虫请求")
	h.crawlerEngine.Stop()
	success(c, "已发送停止爬虫指令")
}

// ContinueCrawl 从 WSF 拦截暂停的断点继续爬取
func (h *ServerHandler) ContinueCrawl(c *gin.Context) {
	logger.Info("API 接收到断点继续爬取请求")
	onLog, onProgress := h.crawlerCallbacks()
	if err := h.crawlerEngine.Continue(onLog, onProgress); err != nil {
		logger.Warn("API 继续爬取失败", zap.Error(err))
		fail(c, 400, err.Error())
		return
	}
	success(c, "已从当前断点继续爬取")
}

// SetCrawlEngineMode 切换爬虫中心“优先使用 ICSLite 新引擎”开关
func (h *ServerHandler) SetCrawlEngineMode(c *gin.Context) {
	var req struct {
		UseICSLiteEngine bool `json:"useIcsLiteEngine"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, 400, "参数格式错误")
		return
	}
	config.SetUseICSLiteEngine(h.repo, req.UseICSLiteEngine)
	logger.Info("API 切换爬虫引擎模式", zap.Bool("useIcsLiteEngine", req.UseICSLiteEngine))
	success(c, h.crawlerEngine.GetStatus())
}

// GetCrawlStatus 获取爬虫运行状态
func (h *ServerHandler) GetCrawlStatus(c *gin.Context) {
	success(c, h.crawlerEngine.GetStatus())
}

// GetStatistics 获取统计
func (h *ServerHandler) GetStatistics(c *gin.Context) {
	stats, err := h.repo.GetStatistics()
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, stats)
}

// GetSettings 获取配置
func (h *ServerHandler) GetSettings(c *gin.Context) {
	cfg := config.GetConfig()
	success(c, cfg)
}

// GetCategorySyncStatus 获取分类树同步状态
func (h *ServerHandler) GetCategorySyncStatus(c *gin.Context) {
	st := h.catCrawler.GetSyncStatus()
	success(c, st)
}

// StartCategorySync 手动触发产品分类树同步
func (h *ServerHandler) StartCategorySync(c *gin.Context) {
	if h.catCrawler.GetSyncStatus().IsSyncing {
		logger.Warn("API 触发同步分类树被拒: 当前已有同步正在进行中")
		fail(c, 400, "产品分类树正在同步中，请稍候")
		return
	}
	logger.Info("API 接收到手动触发产品分类树同步请求")
	logger.SafeGo("manual-category-sync", func() {
		h.catCrawler.SyncAllCategoriesAndProducts(func(st crawler.CategorySyncStatus) {
			h.hub.Broadcast(map[string]interface{}{
				"type": "CATEGORY_SYNC_PROGRESS",
				"data": st,
			})
		}, func(st crawler.CategorySyncStatus) {
			h.hub.Broadcast(map[string]interface{}{
				"type": "CATEGORY_SYNC_FINISHED",
				"data": st,
			})
		})
	})
	success(c, "已启动产品分类树同步")
}

// UpdateSettings 更新配置 (下载目录已锁死，前端传参将被忽略)
func (h *ServerHandler) UpdateSettings(c *gin.Context) {
	var req struct {
		MaxConcurrent      int    `json:"maxConcurrent"`
		FileThreads        int    `json:"fileThreads"`
		CrawlerThreads     int    `json:"crawlerThreads"`
		RequestDelayMs     int    `json:"requestDelayMs"`
		CustomCookie       string `json:"customCookie"`
		AutoSyncCategories bool   `json:"autoSyncCategories"`
		LogLevel           string `json:"logLevel"`
		RateLimitKBps      *int   `json:"rateLimitKbps"`
		EnableCPUThrottle  *bool  `json:"enableCpuThrottle"`
		AutoExtractZip     *bool  `json:"autoExtractZip"`
		RemainOriginZip    *bool  `json:"remainOriginZip"`
		CompatICSLitePort  *bool  `json:"compatIcsLitePort"`
		CustomWSOrigins    *string `json:"customWsOrigins"`
		UseICSLiteEngine   *bool   `json:"useIcsLiteEngine"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		logger.Warn("API 更新配置失败: 参数解析错误", zap.Error(err))
		fail(c, 400, "参数格式错误")
		return
	}
	logger.Info("API 保存系统配置",
		zap.Int("maxConcurrent", req.MaxConcurrent),
		zap.Int("fileThreads", req.FileThreads),
		zap.Int("crawlerThreads", req.CrawlerThreads),
		zap.String("logLevel", req.LogLevel),
	)
	config.UpdateConfig(h.repo, req.MaxConcurrent, req.RequestDelayMs, req.CustomCookie, req.AutoSyncCategories, req.LogLevel, req.FileThreads, req.CrawlerThreads)

	cur := config.GetConfig()
	if h.downManager != nil && cur.MaxConcurrent > 0 {
		h.downManager.SetMaxConcurrent(cur.MaxConcurrent)
	}
	rateLimit := cur.RateLimitKBps
	if req.RateLimitKBps != nil {
		rateLimit = *req.RateLimitKBps
	}
	cpuThrottle := cur.EnableCPUThrottle
	if req.EnableCPUThrottle != nil {
		cpuThrottle = *req.EnableCPUThrottle
	}
	autoExtract := cur.AutoExtractZip
	if req.AutoExtractZip != nil {
		autoExtract = *req.AutoExtractZip
	}
	remainOrigin := cur.RemainOriginZip
	if req.RemainOriginZip != nil {
		remainOrigin = *req.RemainOriginZip
	}
	compatPort := cur.CompatICSLitePort
	if req.CompatICSLitePort != nil {
		compatPort = *req.CompatICSLitePort
	}
	wsOrigins := cur.CustomWSOrigins
	if req.CustomWSOrigins != nil {
		wsOrigins = *req.CustomWSOrigins
	}
	config.UpdateExtendedSettings(h.repo, rateLimit, cpuThrottle, autoExtract, remainOrigin, compatPort, wsOrigins)
	if req.UseICSLiteEngine != nil {
		config.SetUseICSLiteEngine(h.repo, *req.UseICSLiteEngine)
	}

	if h.downManager != nil {
		h.downManager.SetRateLimitKBps(rateLimit)
		h.downManager.SetCPUThrottleEnabled(cpuThrottle)
	}
	if h.compatServer != nil {
		if compatPort && !h.compatServer.IsRunning() {
			if err := h.compatServer.Start(); err != nil {
				logger.Warn("启动 51299 兼容服务失败", zap.Error(err))
			}
		} else if !compatPort && h.compatServer.IsRunning() {
			_ = h.compatServer.Stop(c.Request.Context())
		}
	}
	success(c, config.GetConfig())
}

// HandleWebSocket 处理 WebSocket 客户端连接 (接入 WSHub 异步多路复用)
func (h *ServerHandler) HandleWebSocket(c *gin.Context) {
	conn, err := h.wsUpgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}

	client := &WSClient{
		hub:  h.hub,
		conn: conn,
		send: make(chan []byte, 256),
	}

	h.hub.mu.Lock()
	h.hub.clients[client] = true
	h.hub.mu.Unlock()

	go client.WritePump()
	go client.ReadPump()
}

func (h *ServerHandler) BroadcastCategorySyncProgress(st crawler.CategorySyncStatus) {
	h.hub.Broadcast(map[string]interface{}{
		"type": "CATEGORY_SYNC_PROGRESS",
		"data": st,
	})
}

func (h *ServerHandler) BroadcastCategorySyncFinished(st crawler.CategorySyncStatus) {
	h.hub.Broadcast(map[string]interface{}{
		"type": "CATEGORY_SYNC_FINISHED",
		"data": st,
	})
}

// Shutdown 优雅关闭系统：广播停机通知并唤醒主进程退出信号
func (h *ServerHandler) Shutdown(c *gin.Context) {
	logger.Info("📢 收到 Web 端退出系统请求，正在触发主进程优雅停机...")

	// 1. 广播停机通知给所有 WebSocket 客户端
	h.hub.Broadcast(map[string]interface{}{
		"type": "SYSTEM_SHUTDOWN",
		"data": gin.H{"message": "系统正在安全关闭"},
	})

	// 2. 返回 HTTP 成功响应
	success(c, gin.H{
		"message": "系统正在优雅关闭，所有正在运行的任务已安全保存",
	})

	// 3. 异步向主进程发送中断信号触发 main.go 统一停机收尾
	logger.SafeGo("api-shutdown-trigger", func() {
		time.Sleep(300 * time.Millisecond)
		if h.quitChan != nil {
			select {
			case h.quitChan <- os.Interrupt:
			default:
			}
		} else {
			os.Exit(0)
		}
	})
}

// OpenFolder 打开本地文件所在目录并在 Windows 资源管理器中高亮选中该文件
func (h *ServerHandler) OpenFolder(c *gin.Context) {
	var req struct {
		Path string `json:"path"`
	}
	_ = c.ShouldBindJSON(&req)
	targetPath := strings.TrimSpace(req.Path)
	cfg := config.GetConfig()

	// 若传入路径为空，默认打开配置中的下载保存目录
	if targetPath == "" {
		targetPath = cfg.DownloadDir
	}
	if targetPath == "" {
		targetPath = "HWDDGoData/Downloads"
	}
	targetPath = filepath.Clean(targetPath)

	// 安全收敛：仅允许打开下载目录或数据根目录内的路径
	if cfg.DownloadDir != "" {
		allowedBases := []string{filepath.Clean(cfg.DownloadDir)}
		if cfg.DBPath != "" {
			allowedBases = append(allowedBases, filepath.Clean(filepath.Dir(cfg.DBPath)))
		}
		allowed := false
		for _, base := range allowedBases {
			if rel, rErr := filepath.Rel(base, targetPath); rErr == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
				allowed = true
				break
			}
		}
		if !allowed {
			fail(c, 403, "仅允许打开程序下载目录或数据目录内的路径")
			return
		}
	}

	// 检查路径是否存在
	fi, err := os.Stat(targetPath)
	if err != nil {
		// 若文件不存在，尝试打开其父目录
		parentDir := filepath.Dir(targetPath)
		if pFi, pErr := os.Stat(parentDir); pErr == nil && pFi.IsDir() {
			if runtime.GOOS == "windows" {
				_ = exec.Command("explorer.exe", parentDir).Start()
				success(c, gin.H{"opened": parentDir, "message": "目标文件不存在，已打开所在父目录"})
				return
			}
		}
		// 若父目录也不存在，退回到默认下载目录
		if cfg.DownloadDir != "" {
			if dFi, dErr := os.Stat(cfg.DownloadDir); dErr == nil && dFi.IsDir() {
				if runtime.GOOS == "windows" {
					_ = exec.Command("explorer.exe", cfg.DownloadDir).Start()
					success(c, gin.H{"opened": cfg.DownloadDir, "message": "已打开下载保存目录"})
					return
				}
			}
		}
		fail(c, 404, fmt.Sprintf("目标路径不存在: %s", targetPath))
		return
	}

	if runtime.GOOS == "windows" {
		var cmd *exec.Cmd
		if fi.IsDir() {
			cmd = exec.Command("explorer.exe", targetPath)
		} else {
			// 定位并选中文件: explorer.exe /select, "C:\path\to\file"
			cmd = exec.Command("explorer.exe", "/select,", targetPath)
		}
		if err := cmd.Start(); err != nil {
			logger.Error("打开 Windows 资源管理器失败", zap.String("path", targetPath), zap.Error(err))
			fail(c, 500, fmt.Sprintf("打开资源管理器失败: %v", err))
			return
		}
		success(c, gin.H{"opened": targetPath, "message": "已在资源管理器中打开"})
		return
	} else if runtime.GOOS == "darwin" {
		_ = exec.Command("open", "-R", targetPath).Start()
	} else {
		_ = exec.Command("xdg-open", filepath.Dir(targetPath)).Start()
	}

	success(c, gin.H{"opened": targetPath, "message": "已在资源管理器中打开"})
}
