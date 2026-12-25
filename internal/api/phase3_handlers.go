package api

import (
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"hwdocsdown/internal/browserdl"
	"hwdocsdown/internal/config"
	"hwdocsdown/internal/houp"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/proxy"
	"hwdocsdown/internal/reader"
	"hwdocsdown/internal/schedule"
	"hwdocsdown/internal/store"
	"hwdocsdown/internal/verify"
)

// SetPhase3Components 注入 Phase 3 组件（代理、HOUP mTLS/软件搜索、验签、定时巡检、离线阅读）
func (h *ServerHandler) SetPhase3Components(
	pm *proxy.Manager,
	hcm *houp.CertManager,
	hc *houp.Client,
	v *verify.Verifier,
	sch *schedule.Scheduler,
	rm *reader.ReaderManager,
) {
	h.proxyMgr = pm
	h.houpCertMgr = hcm
	h.houpClient = hc
	h.verifier = v
	h.scheduler = sch
	h.readerMgr = rm
}

// ---------------- 代理管理 ----------------

func (h *ServerHandler) GetProxyConfig(c *gin.Context) {
	if h.proxyMgr == nil {
		fail(c, 500, "代理模块未初始化")
		return
	}
	success(c, h.proxyMgr.GetConfig())
}

func (h *ServerHandler) UpdateProxyConfig(c *gin.Context) {
	if h.proxyMgr == nil {
		fail(c, 500, "代理模块未初始化")
		return
	}
	var req struct {
		Mode             string `json:"mode"`
		URL              string `json:"url"`
		User             string `json:"user"`
		Password         string `json:"password"`
		KeepExistingPass bool   `json:"keepExistingPass"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, 400, "参数格式错误")
		return
	}
	logger.Info("API 更新代理配置", zap.String("mode", req.Mode), zap.String("url", req.URL))
	if err := h.proxyMgr.Update(req.Mode, req.URL, req.User, req.Password, req.KeepExistingPass); err != nil {
		fail(c, 400, err.Error())
		return
	}
	success(c, h.proxyMgr.GetConfig())
}

func (h *ServerHandler) TestProxyConfig(c *gin.Context) {
	if h.proxyMgr == nil {
		fail(c, 500, "代理模块未初始化")
		return
	}
	var req struct {
		TestURL string `json:"testUrl"`
	}
	_ = c.ShouldBindJSON(&req)
	status, latencyMs, err := h.proxyMgr.TestProxy(c.Request.Context(), req.TestURL)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, gin.H{"statusCode": status, "latencyMs": latencyMs})
}

// ---------------- HOUP mTLS 与找软件 ----------------

func (h *ServerHandler) GetHOUPCertStatus(c *gin.Context) {
	if h.houpCertMgr == nil {
		fail(c, 500, "HOUP 证书模块未初始化")
		return
	}
	success(c, h.houpCertMgr.GetStatus())
}

func (h *ServerHandler) IssueHOUPCert(c *gin.Context) {
	if h.houpCertMgr == nil {
		fail(c, 500, "HOUP 证书模块未初始化")
		return
	}
	logger.Info("API 接收到签发 HOUP mTLS 客户端证书请求")
	st, err := h.houpCertMgr.IssueCert(c.Request.Context())
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, st)
}

func (h *ServerHandler) RenewHOUPCert(c *gin.Context) {
	if h.houpCertMgr == nil {
		fail(c, 500, "HOUP 证书模块未初始化")
		return
	}
	logger.Info("API 接收到续期 HOUP mTLS 客户端证书请求")
	st, err := h.houpCertMgr.RenewCert(c.Request.Context())
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, st)
}

func (h *ServerHandler) houpQueryPassthrough(c *gin.Context, fn func(url.Values) (interface{}, error)) {
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	raw, err := fn(c.Request.URL.Query())
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, raw)
}

func (h *ServerHandler) GetHOUPProductLines(c *gin.Context) {
	h.houpQueryPassthrough(c, func(q url.Values) (interface{}, error) { return h.houpClient.GetProductLines(c.Request.Context(), q) })
}

func (h *ServerHandler) GetHOUPProducts(c *gin.Context) {
	h.houpQueryPassthrough(c, func(q url.Values) (interface{}, error) { return h.houpClient.GetProducts(c.Request.Context(), q) })
}

func (h *ServerHandler) GetHOUPVersions(c *gin.Context) {
	h.houpQueryPassthrough(c, func(q url.Values) (interface{}, error) { return h.houpClient.GetVersions(c.Request.Context(), q) })
}

func (h *ServerHandler) GetHOUPFiles(c *gin.Context) {
	h.houpQueryPassthrough(c, func(q url.Values) (interface{}, error) { return h.houpClient.GetFiles(c.Request.Context(), q) })
}

func (h *ServerHandler) GetHOUPSuggest(c *gin.Context) {
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	raw, err := h.houpClient.Suggest(c.Request.Context(), c.Query("keyword"))
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, raw)
}

func (h *ServerHandler) GetHOUPDocDetails(c *gin.Context) {
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	var payload interface{}
	if err := c.ShouldBindJSON(&payload); err != nil {
		fail(c, 400, "参数格式错误")
		return
	}
	raw, err := h.houpClient.GetDocDetails(c.Request.Context(), payload)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, raw)
}

func (h *ServerHandler) GetHOUPVersionProperties(c *gin.Context) {
	h.houpQueryPassthrough(c, func(q url.Values) (interface{}, error) { return h.houpClient.GetVersionProperties(c.Request.Context(), q) })
}

func (h *ServerHandler) GetHOUPSoftVersions(c *gin.Context) {
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	var payload interface{}
	if err := c.ShouldBindJSON(&payload); err != nil {
		fail(c, 400, "参数格式错误")
		return
	}
	raw, err := h.houpClient.GetSoftVersions(c.Request.Context(), payload)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, raw)
}

func (h *ServerHandler) DownloadHOUPSoftware(c *gin.Context) {
	var req struct {
		FileName    string `json:"fileName"`
		DownloadURL string `json:"downloadUrl"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.DownloadURL == "" {
		fail(c, 400, "downloadUrl 不能为空")
		return
	}
	if !browserdl.IsAllowedDownloadURL(req.DownloadURL) {
		fail(c, 403, "拒绝非华为白名单域名直链")
		return
	}
	logger.Info("API 入队 HOUP 软件直链下载", zap.String("fileName", req.FileName), zap.String("url", req.DownloadURL))
	task, err := h.downManager.AddDirectURLTask(req.FileName, req.DownloadURL, "", "houp")
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, task)
}

// ---------------- 文件签名校验与 CRL ----------------

func (h *ServerHandler) VerifyLocalFile(c *gin.Context) {
	if h.verifier == nil {
		fail(c, 500, "验签模块未初始化")
		return
	}
	var req struct {
		FilePath string `json:"filePath"`
		SigPath  string `json:"sigPath"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.FilePath == "" || req.SigPath == "" {
		fail(c, 400, "请提供 filePath 和 sigPath")
		return
	}
	// 安全约束：仅允许校验下载目录内的文件
	base := filepath.Clean(config.GetConfig().DownloadDir)
	for _, p := range []string{req.FilePath, req.SigPath} {
		rel, err := filepath.Rel(base, filepath.Clean(p))
		if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			fail(c, 403, "仅允许校验下载目录内的文件")
			return
		}
	}
	success(c, h.verifier.VerifyFile(req.FilePath, req.SigPath))
}

func (h *ServerHandler) UpdateCRL(c *gin.Context) {
	if h.verifier == nil || h.verifier.CRL == nil {
		fail(c, 500, "CRL 管理器未初始化")
		return
	}
	cnt, err := h.verifier.CRL.Update(c.Request.Context())
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, gin.H{"revokedCount": cnt})
}

// ---------------- 收藏夹 ----------------

func (h *ServerHandler) GetFavorites(c *gin.Context) {
	list, err := h.repo.GetAllFavorites()
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, list)
}

func (h *ServerHandler) AddFavorite(c *gin.Context) {
	var fav store.FavoriteDoc
	if err := c.ShouldBindJSON(&fav); err != nil || strings.TrimSpace(fav.NID) == "" {
		fail(c, 400, "nid 不能为空")
		return
	}
	now := time.Now()
	fav.CreatedAt = now
	fav.UpdatedAt = now
	if err := h.repo.AddFavorite(&fav); err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, fav)
}

func (h *ServerHandler) RemoveFavorite(c *gin.Context) {
	if err := h.repo.RemoveFavorite(c.Param("nid")); err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, true)
}

// ---------------- 后台定时巡检 ----------------

func (h *ServerHandler) GetScheduleStatus(c *gin.Context) {
	if h.scheduler == nil {
		fail(c, 500, "调度器未初始化")
		return
	}
	success(c, h.scheduler.GetStatuses())
}

func (h *ServerHandler) RunScheduleJob(c *gin.Context) {
	if h.scheduler == nil {
		fail(c, 500, "调度器未初始化")
		return
	}
	logger.Info("API 手动触发定时巡检任务", zap.String("job", c.Param("job")))
	msg, err := h.scheduler.TriggerJob(c.Request.Context(), c.Param("job"))
	if err != nil {
		fail(c, 400, err.Error())
		return
	}
	success(c, gin.H{"message": msg, "jobs": h.scheduler.GetStatuses()})
}

// ---------------- HDX/HWICS 离线阅读与目录对比 ----------------

func (h *ServerHandler) GetReaderLibraries(c *gin.Context) {
	h.GetLocalLibraries(c)
}

func (h *ServerHandler) GetReaderTOC(c *gin.Context) {
	if h.readerMgr == nil {
		fail(c, 500, "离线阅读器未初始化")
		return
	}
	nodes, err := h.readerMgr.GetTOC(c.Param("libId"))
	if err != nil {
		fail(c, 404, err.Error())
		return
	}
	success(c, nodes)
}

func (h *ServerHandler) GetReaderAsset(c *gin.Context) {
	if h.readerMgr == nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	assetPath := strings.TrimPrefix(c.Param("filepath"), "/")
	data, ct, err := h.readerMgr.ReadAsset(c.Param("libId"), assetPath)
	if err != nil {
		c.String(http.StatusNotFound, err.Error())
		return
	}
	// CSP 沙箱头防护离线 HTML 中的潜在脚本逃逸
	c.Header("Content-Security-Policy", "default-src 'self' 'unsafe-inline' data:; frame-ancestors 'self'")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, ct, data)
}

func (h *ServerHandler) DiffReaderTOC(c *gin.Context) {
	if h.readerMgr == nil {
		fail(c, 500, "离线阅读器未初始化")
		return
	}
	libA := c.Query("libA")
	libB := c.Query("libB")
	if libA == "" || libB == "" {
		fail(c, 400, "请指定 libA 和 libB")
		return
	}
	logger.Debug("API 执行离线文档库 TOC 对比", zap.String("libA", libA), zap.String("libB", libB))
	tocA, err := h.readerMgr.GetTOC(libA)
	if err != nil {
		fail(c, 404, "读取 libA 失败: "+err.Error())
		return
	}
	tocB, err := h.readerMgr.GetTOC(libB)
	if err != nil {
		fail(c, 404, "读取 libB 失败: "+err.Error())
		return
	}
	success(c, reader.DiffTOC(tocA, tocB))
}
