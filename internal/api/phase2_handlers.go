package api

import (
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"hwdocsdown/internal/auth"
	"hwdocsdown/internal/browserdl"
	"hwdocsdown/internal/downloader"
	"hwdocsdown/internal/logger"
)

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
	_ = c.ShouldBindJSON(&req)
	nonce, err := h.uniportalAuth.NewLoginNonce()
	if err != nil {
		fail(c, 500, "生成登录 Nonce 失败: "+err.Error())
		return
	}
	loginURL := h.uniportalAuth.BuildLoginURL(req.Lang)
	logger.Info("API 启动 Uniportal OAuth2 登录流程", zap.String("lang", req.Lang), zap.Bool("openWindow", req.OpenWindow))
	if req.OpenWindow {
		if oErr := auth.OpenLoginWindow(loginURL); oErr != nil {
			logger.Warn("打开系统浏览器登录窗口失败", zap.Error(oErr))
		}
	}
	success(c, gin.H{
		"loginUrl": loginURL,
		"nonce":    nonce,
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
		fail(c, 400, "参数格式错误")
		return
	}
	// 若提供 nonce，则执行严格一次性校验；仅本地手工录入允许省略 nonce
	if req.Nonce != "" {
		if !h.uniportalAuth.VerifyAndConsumeNonce(req.Nonce) {
			fail(c, 403, "登录 Nonce 无效或已过期")
			return
		}
	}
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
	_ = h.uniportalAuth.Logout(c.Request.Context())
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
		fail(c, 400, "参数格式错误")
		return
	}
	if req.Enable {
		if err := h.compatServer.Start(); err != nil {
			fail(c, 500, "启动 51299 兼容监听失败: "+err.Error())
			return
		}
	} else {
		_ = h.compatServer.Stop(c.Request.Context())
	}
	success(c, gin.H{"compatRunning": h.compatServer.IsRunning()})
}

func (h *ServerHandler) HandleBrowserDLWebSocket(c *gin.Context) {
	if h.browserHandler == nil {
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

func (h *ServerHandler) PullOfflineQueue(c *gin.Context) {
	if h.offlineQueue == nil {
		fail(c, 500, "离线队列客户端未初始化")
		return
	}
	list, err := h.offlineQueue.FetchList(c.Request.Context(), 50)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	added := 0
	skipped := 0
	for _, item := range list {
		if !browserdl.IsAllowedDownloadURL(item.DownloadURL) {
			skipped++
			continue
		}
		if _, err := h.downManager.AddDirectURLTask(item.FileName, item.DownloadURL, "", "offline_queue"); err == nil {
			added++
		} else {
			skipped++
		}
	}
	logger.Info("API 拉取云端离线下载队列完成", zap.Int("total", len(list)), zap.Int("added", added), zap.Int("skipped", skipped))
	success(c, gin.H{
		"total":   len(list),
		"added":   added,
		"skipped": skipped,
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
		fail(c, 500, err.Error())
		return
	}
	success(c, true)
}

func (h *ServerHandler) PermanentDeleteTask(c *gin.Context) {
	taskID := c.Param("id")
	delFile := c.Query("deleteFile") == "1" || c.Query("deleteFile") == "true"
	logger.Info("API 彻底删除下载任务", zap.String("taskId", taskID), zap.Bool("deleteLocalFile", delFile))
	if err := h.downManager.PermanentDeleteTask(taskID, delFile); err != nil {
		fail(c, 500, err.Error())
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
