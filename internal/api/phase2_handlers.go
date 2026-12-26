package api

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"hwdocsdown/internal/auth"
	"hwdocsdown/internal/browserdl"
	"hwdocsdown/internal/config"
	"hwdocsdown/internal/downloader"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
)

const maxOfflineQueuePullSize = 1500

// SetPhase2Components 注入 Phase 2 组件（Uniportal OAuth2、浏览器接管、51299 兼容服务、云端离线队列）
func (h *ServerHandler) SetPhase2Components(
	uniAuth *auth.UniportalAuth,
	bh *browserdl.Handler,
	cs *browserdl.CompatServer,
	oq *browserdl.OfflineQueueClient,
) {
	h.uniportalAuth = uniAuth
	h.browserHandler = bh
	h.compatServer = cs
	h.offlineQueue = oq
}

// ---------------- Uniportal OAuth2 认证 ----------------

func (h *ServerHandler) GetAuthStatus(c *gin.Context) {
	if h.uniportalAuth == nil {
		fail(c, 500, "认证模块未初始化")
		return
	}
	success(c, h.uniportalAuth.GetStatus())
}

func (h *ServerHandler) StartAuthLogin(c *gin.Context) {
	if h.uniportalAuth == nil {
		fail(c, 500, "认证模块未初始化")
		return
	}
	var req struct {
		Lang       string `json:"lang"`
		OpenWindow bool   `json:"openWindow"`
	}
	bindJSONOptional(c, &req)
	if req.OpenWindow && h.uniportalAuth.IsInteractiveLoginPending() {
		fail(c, 409, "已有华为账号登录窗口正在进行，请先完成或关闭该窗口")
		return
	}
	nonce, err := h.uniportalAuth.NewLoginNonce()
	if err != nil {
		fail(c, 500, "生成登录 Nonce 失败: "+err.Error())
		return
	}
	loginURL := h.uniportalAuth.BuildLoginURL(req.Lang)
	logger.Info("API 启动 Uniportal OAuth2 登录流程", zap.String("lang", req.Lang), zap.Bool("openWindow", req.OpenWindow))
	opened := false
	autoCapture := false
	warning := ""
	if req.OpenWindow {
		startErr := h.uniportalAuth.StartInteractiveLogin(loginURL, nonce)
		switch {
		case startErr == nil:
			opened = true
			autoCapture = true
		case errors.Is(startErr, auth.ErrInteractiveLoginPending):
			fail(c, 409, "已有华为账号登录窗口正在进行，请先完成或关闭该窗口")
			return
		case errors.Is(startErr, auth.ErrNoLoginBrowser):
			if oErr := auth.OpenLoginWindow(loginURL); oErr != nil {
				logger.Warn("打开系统浏览器登录窗口失败", errorField(oErr))
				warning = "未找到 Edge/Chrome，且无法自动拉起系统浏览器，请手动打开登录链接并粘贴 mtoken"
			} else {
				opened = true
				warning = "未找到可内嵌的 Edge/Chrome，无法自动接收登录结果：请登录后手动粘贴 mtoken 或 intoProgram 载荷"
			}
			h.uniportalAuth.SetLoginError(warning)
		default:
			logger.Warn("启动内嵌登录窗口失败", errorField(startErr))
			fail(c, 500, "启动登录窗口失败: "+startErr.Error())
			return
		}
	}
	success(c, gin.H{
		"loginUrl":    loginURL,
		"nonce":       nonce,
		"opened":      opened,
		"autoCapture": autoCapture,
		"warning":     warning,
	})
}

func (h *ServerHandler) AuthMTokenCallback(c *gin.Context) {
	if h.uniportalAuth == nil {
		fail(c, 500, "认证模块未初始化")
		return
	}
	var req struct {
		MToken string `json:"mtoken"`
		Nonce  string `json:"nonce"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		failWithFields(c, 400, "参数格式错误", errorField(err))
		return
	}
	// 若提供 nonce，则执行严格一次性校验；仅本地手工录入允许省略 nonce
	if req.Nonce != "" {
		if !h.uniportalAuth.VerifyAndConsumeNonce(req.Nonce) {
			fail(c, 403, "登录 Nonce 无效或已过期")
			return
		}
	}
	// 手动提交时关闭可能仍打开的内嵌登录窗口，避免并发回调
	h.uniportalAuth.CancelInteractiveLogin()
	if err := h.uniportalAuth.ExchangeMToken(c.Request.Context(), req.MToken); err != nil {
		fail(c, 401, err.Error())
		return
	}
	success(c, h.uniportalAuth.GetStatus())
}

func (h *ServerHandler) AuthLogout(c *gin.Context) {
	if h.uniportalAuth == nil {
		fail(c, 500, "认证模块未初始化")
		return
	}
	if err := h.uniportalAuth.Logout(c.Request.Context()); err != nil {
		logger.Warn("API 退出 Uniportal 登录失败", errorField(err))
	}
	success(c, h.uniportalAuth.GetStatus())
}

// ---------------- 浏览器下载接管与云端离线队列 ----------------

func (h *ServerHandler) GetBrowserDLStatus(c *gin.Context) {
	ps := browserdl.GetProtocolStatus()
	compatRunning := false
	if h.compatServer != nil {
		compatRunning = h.compatServer.IsRunning()
	}
	success(c, gin.H{
		"protocol":      ps,
		"compatRunning": compatRunning,
		"compatAddr":    "ws://" + browserdl.CompatDefaultAddr + browserdl.CompatWSPath,
	})
}

func (h *ServerHandler) RegisterBrowserDLProtocol(c *gin.Context) {
	if err := browserdl.RegisterProtocol(); err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, browserdl.GetProtocolStatus())
}

func (h *ServerHandler) UnregisterBrowserDLProtocol(c *gin.Context) {
	if err := browserdl.UnregisterProtocol(); err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, browserdl.GetProtocolStatus())
}

func (h *ServerHandler) ToggleBrowserDLCompat(c *gin.Context) {
	if h.compatServer == nil {
		fail(c, 500, "兼容服务未初始化")
		return
	}
	var req struct {
		Enable bool `json:"enable"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		failWithFields(c, 400, "参数格式错误", errorField(err))
		return
	}
	if req.Enable {
		if err := h.compatServer.Start(); err != nil {
			fail(c, 500, "启动 51299 兼容监听失败: "+err.Error())
			return
		}
	} else {
		if err := h.compatServer.Stop(c.Request.Context()); err != nil {
			logger.Warn("停止 51299 兼容监听失败", errorField(err))
		}
	}
	compatRunning := h.compatServer.IsRunning()
	logger.Info("API 切换浏览器下载接管兼容服务", zap.Bool("enable", req.Enable), zap.Bool("compatRunning", compatRunning))
	success(c, gin.H{"compatRunning": compatRunning})
}

func (h *ServerHandler) HandleBrowserDLWebSocket(c *gin.Context) {
	if h.browserHandler == nil {
		logger.Warn("浏览器下载接管 WebSocket 处理器未初始化，拒绝连接",
			zap.String("path", c.Request.URL.Path),
			zap.String("clientIp", c.ClientIP()),
		)
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	h.browserHandler.ServeWS(c.Writer, c.Request)
}

func (h *ServerHandler) GetOfflineQueueCount(c *gin.Context) {
	if h.offlineQueue == nil {
		fail(c, 500, "离线队列客户端未初始化")
		return
	}
	cnt, err := h.offlineQueue.FetchCount(c.Request.Context())
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, gin.H{"count": cnt})
}

func offlineQueueItemID(downloadURL, fileName string) string {
	sum := sha1.Sum([]byte(strings.TrimSpace(downloadURL) + "|" + strings.TrimSpace(fileName)))
	return "OQ_" + strings.ToUpper(hex.EncodeToString(sum[:6]))
}

func (h *ServerHandler) refreshStagedRepeatedFlags(items []store.OfflineQueueItem) []store.OfflineQueueItem {
	if h.downManager == nil {
		return items
	}
	for i := range items {
		items[i].Repeated = h.downManager.HasDuplicateTask(items[i].FileName, items[i].DownloadURL)
	}
	return items
}

func resolveSafeOfferingTargetDir(offeringDir string) string {
	cleanSub, err := browserdl.SanitizeOfferingDir(offeringDir)
	if err != nil || cleanSub == "" {
		return ""
	}
	base := strings.TrimSpace(config.GetConfig().DownloadDir)
	if base == "" {
		return ""
	}
	cleanBase := filepath.Clean(base)
	joined := filepath.Clean(filepath.Join(cleanBase, filepath.FromSlash(cleanSub)))
	rel, rErr := filepath.Rel(cleanBase, joined)
	if rErr != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return ""
	}
	return joined
}

func (h *ServerHandler) GetOfflineQueueItems(c *gin.Context) {
	items, err := h.repo.ListOfflineQueueItems()
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	items = h.refreshStagedRepeatedFlags(items)
	success(c, items)
}

func (h *ServerHandler) PullOfflineQueue(c *gin.Context) {
	if h.offlineQueue == nil {
		fail(c, 500, "离线队列客户端未初始化")
		return
	}
	var req struct {
		AutoEnqueue bool `json:"autoEnqueue"`
	}
	if c.Request.Body != nil {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			failWithFields(c, 400, "请求参数格式错误", errorField(err))
			return
		}
	}
	if c.Query("autoEnqueue") == "1" || strings.EqualFold(c.Query("autoEnqueue"), "true") {
		req.AutoEnqueue = true
	}

	// 对齐 ICSLite 离线队列拉取协议：先查数量，再按 min(count, 1500) 拉取明细
	cnt, err := h.offlineQueue.FetchCount(c.Request.Context())
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	if cnt <= 0 {
		existing, listErr := h.repo.ListOfflineQueueItems()
		if listErr != nil {
			logger.Warn("API 读取离线队列暂存列表失败", errorField(listErr))
		}
		existing = h.refreshStagedRepeatedFlags(existing)
		success(c, gin.H{
			"count":   0,
			"total":   0,
			"staged":  0,
			"added":   0,
			"skipped": 0,
			"items":   existing,
		})
		return
	}
	pullSize := cnt
	if pullSize > maxOfflineQueuePullSize {
		pullSize = maxOfflineQueuePullSize
	}
	list, err := h.offlineQueue.FetchList(c.Request.Context(), pullSize)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}

	now := time.Now()
	var validItems []store.OfflineQueueItem
	skipped := 0
	invalidSkipped := 0
	for _, item := range list {
		rawURL := strings.TrimSpace(item.DownloadURL)
		fileName := strings.TrimSpace(item.FileName)
		// 对齐 ICSLite：要求文件名非空，且云端离线队列仅允许 HTTPS .huawei.com / .huawei.cn / .huawei.ru
		if fileName == "" || !browserdl.IsAllowedOfflineDownloadURL(rawURL) {
			skipped++
			invalidSkipped++
			continue
		}
		cleanOffering, offErr := browserdl.SanitizeOfferingDir(item.OfferingDir)
		if offErr != nil {
			cleanOffering = ""
		}
		repeated := item.Repeated
		if h.downManager != nil && h.downManager.HasDuplicateTask(fileName, rawURL) {
			repeated = true
		}
		validItems = append(validItems, store.OfflineQueueItem{
			ID:          offlineQueueItemID(rawURL, fileName),
			FileName:    fileName,
			DownloadURL: rawURL,
			TaskType:    strings.TrimSpace(item.TaskType),
			OfferingDir: cleanOffering,
			Repeated:    repeated,
			Status:      "staged",
			CreatedAt:   now,
			UpdatedAt:   now,
		})
	}

	added := 0
	staged := 0
	enqueueFailed := 0
	var firstEnqueueErr error
	firstFailedFile := ""
	if req.AutoEnqueue {
		if h.downManager == nil {
			fail(c, 500, "下载管理器未初始化")
			return
		}
		var enqueuedIDs []string
		var fallbackStage []store.OfflineQueueItem
		for _, it := range validItems {
			targetDir := resolveSafeOfferingTargetDir(it.OfferingDir)
			if _, err := h.downManager.AddDirectURLTask(it.FileName, it.DownloadURL, targetDir, "offline_queue"); err == nil {
				added++
				enqueuedIDs = append(enqueuedIDs, it.ID)
			} else {
				skipped++
				enqueueFailed++
				if firstEnqueueErr == nil {
					firstEnqueueErr = err
					firstFailedFile = it.FileName
				}
				fallbackStage = append(fallbackStage, it)
			}
		}
		// 清理已被自动入队的旧暂存条目，并将入队失败的合法条目保留至暂存表供重试
		if len(enqueuedIDs) > 0 {
			if _, dErr := h.repo.DeleteOfflineQueueItems(enqueuedIDs); dErr != nil {
				fail(c, 500, "已入队部分任务但清理旧暂存条目失败: "+dErr.Error())
				return
			}
		}
		if len(fallbackStage) > 0 {
			if sErr := h.repo.SaveOfflineQueueItems(fallbackStage); sErr != nil {
				fail(c, 500, "保存未入队暂存条目失败: "+sErr.Error())
				return
			}
			staged = len(fallbackStage)
		}
	} else if len(validItems) > 0 {
		if err := h.repo.SaveOfflineQueueItems(validItems); err != nil {
			fail(c, 500, "暂存离线队列失败: "+err.Error())
			return
		}
		staged = len(validItems)
	}

	allStaged, listErr := h.repo.ListOfflineQueueItems()
	if listErr != nil {
		fail(c, 500, "读取离线队列暂存列表失败: "+listErr.Error())
		return
	}
	allStaged = h.refreshStagedRepeatedFlags(allStaged)
	summaryFields := []zap.Field{
		zap.Int("remoteCount", cnt),
		zap.Int("fetched", len(list)),
		zap.Int("staged", staged),
		zap.Int("added", added),
		zap.Int("skipped", skipped),
		zap.Int("invalidSkipped", invalidSkipped),
		zap.Int("enqueueFailed", enqueueFailed),
		zap.Bool("autoEnqueue", req.AutoEnqueue),
	}
	if firstEnqueueErr != nil {
		summaryFields = append(summaryFields,
			zap.String("firstFailedFile", firstFailedFile),
			errorField(firstEnqueueErr),
		)
	}
	logger.Info("API 拉取云端离线下载队列完成", summaryFields...)
	success(c, gin.H{
		"count":   cnt,
		"total":   len(list),
		"staged":  staged,
		"added":   added,
		"skipped": skipped,
		"items":   allStaged,
	})
}

func (h *ServerHandler) EnqueueOfflineQueueItems(c *gin.Context) {
	if h.downManager == nil {
		fail(c, 500, "下载管理器未初始化")
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.IDs) == 0 {
		failWithFields(c, 400, "请至少选择一项要入队的离线下载条目", errorField(err), zap.Int("requestedIds", len(req.IDs)))
		return
	}
	items, err := h.repo.GetOfflineQueueItemsByIDs(req.IDs)
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	added := 0
	skipped := 0
	invalidSkipped := 0
	enqueueFailed := 0
	var firstEnqueueErr error
	firstFailedFile := ""
	var enqueuedIDs []string
	for _, it := range items {
		fileName := strings.TrimSpace(it.FileName)
		if fileName == "" || !browserdl.IsAllowedOfflineDownloadURL(it.DownloadURL) {
			skipped++
			invalidSkipped++
			continue
		}
		targetDir := resolveSafeOfferingTargetDir(it.OfferingDir)
		if _, err := h.downManager.AddDirectURLTask(fileName, it.DownloadURL, targetDir, "offline_queue"); err == nil {
			added++
			enqueuedIDs = append(enqueuedIDs, it.ID)
		} else {
			skipped++
			enqueueFailed++
			if firstEnqueueErr == nil {
				firstEnqueueErr = err
				firstFailedFile = fileName
			}
		}
	}
	if len(enqueuedIDs) > 0 {
		if _, delErr := h.repo.DeleteOfflineQueueItems(enqueuedIDs); delErr != nil {
			fail(c, 500, "任务已入队但清理暂存条目失败: "+delErr.Error())
			return
		}
	}
	remaining, listErr := h.repo.ListOfflineQueueItems()
	if listErr != nil {
		fail(c, 500, "读取剩余暂存条目失败: "+listErr.Error())
		return
	}
	remaining = h.refreshStagedRepeatedFlags(remaining)
	enqueueFields := []zap.Field{
		zap.Int("requested", len(req.IDs)),
		zap.Int("found", len(items)),
		zap.Int("added", added),
		zap.Int("skipped", skipped),
		zap.Int("invalidSkipped", invalidSkipped),
		zap.Int("enqueueFailed", enqueueFailed),
	}
	if firstEnqueueErr != nil {
		enqueueFields = append(enqueueFields,
			zap.String("firstFailedFile", firstFailedFile),
			errorField(firstEnqueueErr),
		)
	}
	logger.Info("API 批量入队暂存离线任务完成", enqueueFields...)
	success(c, gin.H{
		"added":     added,
		"skipped":   skipped,
		"remaining": remaining,
	})
}

func (h *ServerHandler) DeleteOfflineQueueItems(c *gin.Context) {
	var req struct {
		IDs      []string `json:"ids"`
		ClearAll bool     `json:"clearAll"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		failWithFields(c, 400, "请求参数格式错误", errorField(err))
		return
	}
	var deleted int64
	var err error
	if req.ClearAll {
		deleted, err = h.repo.ClearOfflineQueueItems()
	} else if len(req.IDs) > 0 {
		deleted, err = h.repo.DeleteOfflineQueueItems(req.IDs)
	} else {
		fail(c, 400, "请指定要删除的条目 ID 或设置 clearAll=true")
		return
	}
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	remaining, listErr := h.repo.ListOfflineQueueItems()
	if listErr != nil {
		logger.Warn("API 删除离线队列暂存条目后读取剩余列表失败", errorField(listErr))
	}
	remaining = h.refreshStagedRepeatedFlags(remaining)
	logger.Info("API 删除离线队列暂存条目",
		zap.Bool("clearAll", req.ClearAll),
		zap.Int("requestedIds", len(req.IDs)),
		zap.Int64("deleted", deleted),
	)
	success(c, gin.H{
		"deleted":   deleted,
		"remaining": remaining,
	})
}

// ---------------- 回收站与 CSV 导出 ----------------

func (h *ServerHandler) GetTrashedTasks(c *gin.Context) {
	tasks, err := h.repo.GetTrashedDownloadTasks()
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, tasks)
}

func (h *ServerHandler) RestoreTask(c *gin.Context) {
	taskID := c.Param("id")
	logger.Info("API 从回收站恢复下载任务", zap.String("taskId", taskID))
	if err := h.downManager.RestoreTask(taskID); err != nil {
		failWithFields(c, 500, err.Error(), zap.String("taskId", taskID), errorField(err))
		return
	}
	success(c, true)
}

func (h *ServerHandler) PermanentDeleteTask(c *gin.Context) {
	taskID := c.Param("id")
	delFile := c.Query("deleteFile") == "1" || c.Query("deleteFile") == "true"
	logger.Info("API 彻底删除下载任务", zap.String("taskId", taskID), zap.Bool("deleteLocalFile", delFile))
	if err := h.downManager.PermanentDeleteTask(taskID, delFile); err != nil {
		failWithFields(c, 500, err.Error(), zap.String("taskId", taskID), zap.Bool("deleteLocalFile", delFile), errorField(err))
		return
	}
	success(c, true)
}

func (h *ServerHandler) ExportTasksCSV(c *gin.Context) {
	tasks, err := h.repo.GetAllDownloadTasks()
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	data, err := downloader.ExportTasksCSV(tasks)
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	fileName := fmt.Sprintf("hwdocs_tasks_%s.csv", time.Now().Format("20060102_150405"))
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, fileName))
	c.Data(http.StatusOK, "text/csv; charset=utf-8", data)
}

// BroadcastSwitchTab 通知前端切换至指定页签（例如浏览器推送 support_dl 时切换到下载管理）
func (h *ServerHandler) BroadcastSwitchTab(tab string) {
	h.hub.Broadcast(map[string]interface{}{
		"type": "SWITCH_TAB",
		"data": gin.H{"tab": tab},
	})
}
