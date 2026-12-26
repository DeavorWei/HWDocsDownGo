package api

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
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
		failWithFields(c, 400, "参数格式错误", errorField(err))
		return
	}
	logger.Info("API 更新代理配置",
		zap.String("mode", req.Mode),
		zap.String("url", sanitizeURLForLog(req.URL)),
		zap.Bool("authProvided", req.User != "" || req.Password != ""),
		zap.Bool("keepExistingPass", req.KeepExistingPass),
	)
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
		Mode             string `json:"mode"`
		URL              string `json:"url"`
		User             string `json:"user"`
		Password         string `json:"password"`
		KeepExistingPass bool   `json:"keepExistingPass"`
		TestURL          string `json:"testUrl"`
	}
	if c.Request.Body != nil {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			failWithFields(c, 400, "代理测试请求参数格式错误: "+err.Error(), errorField(err))
			return
		}
	}
	hasDraftFields := strings.TrimSpace(req.URL) != "" || strings.TrimSpace(req.User) != "" || req.Password != ""
	var draft *proxy.ProxyConfig
	if strings.TrimSpace(req.Mode) != "" {
		draft = &proxy.ProxyConfig{
			Mode:     req.Mode,
			URL:      req.URL,
			User:     req.User,
			Password: req.Password,
		}
	} else if hasDraftFields {
		fail(c, 400, "测试草稿代理配置时必须指定 mode (none/system/manual)")
		return
	}
	status, latencyMs, err := h.proxyMgr.TestProxyWithConfig(c.Request.Context(), draft, req.KeepExistingPass, req.TestURL)
	if err != nil {
		fields := []zap.Field{
			zap.String("mode", req.Mode),
			zap.String("proxyUrl", sanitizeURLForLog(req.URL)),
			zap.String("testUrl", sanitizeURLForLog(req.TestURL)),
			zap.Bool("usingSavedConfig", draft == nil),
			zap.Bool("keepExistingPass", req.KeepExistingPass),
			zap.Int("statusCode", status),
			zap.Int64("latencyMs", latencyMs),
			errorField(err),
		}
		if errors.Is(err, proxy.ErrInvalidProxyTestInput) {
			failWithFields(c, 400, err.Error(), fields...)
			return
		}
		failWithFields(c, 502, err.Error(), fields...)
		return
	}
	logger.Info("API 代理连通性测试成功",
		zap.String("mode", req.Mode),
		zap.String("proxyUrl", sanitizeURLForLog(req.URL)),
		zap.String("testUrl", sanitizeURLForLog(req.TestURL)),
		zap.Bool("usingSavedConfig", draft == nil),
		zap.Int("statusCode", status),
		zap.Int64("latencyMs", latencyMs),
	)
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
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	var req houp.SoftwareFileSearchReq
	if c.Request.Method == http.MethodPost {
		if err := c.ShouldBindJSON(&req); err != nil {
			failWithFields(c, 400, "参数格式错误", errorField(err))
			return
		}
	} else {
		q := c.Request.URL.Query()
		req = houp.SoftwareFileSearchReq{
			Domain:        q.Get("domain"),
			ProductID:     q.Get("productId"),
			VersionID:     q.Get("versionId"),
			VersionName:   q.Get("versionName"),
			ProductLineID: q.Get("productLineId"),
			ProductName:   q.Get("productName"),
		}
	}
	raw, err := h.houpClient.GetFiles(c.Request.Context(), req)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, raw)
}

func (h *ServerHandler) ApplyHOUPSoftwareFile(c *gin.Context) {
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	var req houp.SoftwareApplyReq
	if err := c.ShouldBindJSON(&req); err != nil {
		failWithFields(c, 400, "参数格式错误", errorField(err))
		return
	}
	raw, err := h.houpClient.ApplySoftwareFile(c.Request.Context(), req)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, raw)
}

func (h *ServerHandler) GetHOUPApplyFiles(c *gin.Context) {
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	var req struct {
		Domain   string `json:"domain"`
		ApplyNum string `json:"applyNum"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.ApplyNum) == "" {
		failWithFields(c, 400, "applyNum 不能为空", errorField(err))
		return
	}
	raw, err := h.houpClient.GetApplyFiles(c.Request.Context(), req.Domain, req.ApplyNum)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, raw)
}

func (h *ServerHandler) GetHOUPApplyList(c *gin.Context) {
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	raw, err := h.houpClient.GetApplyList(c.Request.Context(), c.DefaultQuery("domain", "2"))
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, raw)
}

func (h *ServerHandler) GetHOUPDocTypes(c *gin.Context) {
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	var req houp.SoftwareDocTypeReq
	if err := c.ShouldBindJSON(&req); err != nil {
		failWithFields(c, 400, "参数格式错误", errorField(err))
		return
	}
	raw, err := h.houpClient.GetDocumentTypes(c.Request.Context(), req)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, raw)
}

func (h *ServerHandler) GetHOUPSuggest(c *gin.Context) {
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	domain := c.DefaultQuery("domain", "2")
	size := 0
	if s := strings.TrimSpace(c.Query("size")); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			size = v
		}
	}
	raw, err := h.houpClient.Suggest(c.Request.Context(), domain, c.Query("keyword"), size)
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
		failWithFields(c, 400, "参数格式错误", errorField(err))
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
	h.houpQueryPassthrough(c, func(q url.Values) (interface{}, error) {
		return h.houpClient.GetVersionProperties(c.Request.Context(), q)
	})
}

func (h *ServerHandler) GetHOUPSoftVersions(c *gin.Context) {
	if h.houpClient == nil {
		fail(c, 500, "HOUP 客户端未初始化")
		return
	}
	var payload interface{}
	if err := c.ShouldBindJSON(&payload); err != nil {
		failWithFields(c, 400, "参数格式错误", errorField(err))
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
		failWithFields(c, 400, "downloadUrl 不能为空", errorField(err))
		return
	}
	if !browserdl.IsAllowedDownloadURL(req.DownloadURL) {
		failWithFields(c, 403, "拒绝非华为白名单域名直链",
			zap.String("fileName", req.FileName),
			zap.String("url", sanitizeURLForLog(req.DownloadURL)),
		)
		return
	}
	logger.Info("API 入队 HOUP 软件直链下载", zap.String("fileName", req.FileName), zap.String("url", sanitizeURLForLog(req.DownloadURL)))
	task, err := h.downManager.AddDirectURLTask(req.FileName, req.DownloadURL, "", "houp")
	if err != nil {
		failWithFields(c, 500, err.Error(),
			zap.String("fileName", req.FileName),
			zap.String("url", sanitizeURLForLog(req.DownloadURL)),
			errorField(err),
		)
		return
	}
	success(c, task)
}

// ---------------- 文件签名校验与 CRL ----------------

// isPathConfinedToBase 严格校验目标路径位于基准目录内：
// 1. 逐段拦截 Windows 尾随空格/点号穿越段（如 ".. " / ".. ."，防止 Win32 CreateFileW 剥离尾随空格逃逸）；
// 2. 通过 filepath.Abs 与 filepath.EvalSymlinks（向上解析最近存在的祖先目录）防止符号链接/联接点逃逸。
func isPathConfinedToBase(baseDir, targetPath string) bool {
	if strings.TrimSpace(baseDir) == "" || strings.TrimSpace(targetPath) == "" {
		return false
	}
	// 先检查原始路径的每一段，拦截 Windows 尾随点/空格伪装段
	rawNorm := strings.ReplaceAll(targetPath, "\\", "/")
	for _, seg := range strings.Split(rawNorm, "/") {
		if seg == "" {
			continue
		}
		if seg == ".." || seg == "." {
			// 允许 "." 仅在规范化后由 Rel 判定；明确含 ".." 或尾随点空格伪装直接拒绝
			if seg == ".." {
				return false
			}
			continue
		}
		trimmed := strings.TrimRight(seg, " .")
		if trimmed == "" || trimmed == "." || trimmed == ".." {
			return false
		}
	}

	absBase, err1 := filepath.Abs(filepath.Clean(baseDir))
	absTarget, err2 := filepath.Abs(filepath.Clean(targetPath))
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}

	realBase := absBase
	if resolved, rErr := filepath.EvalSymlinks(absBase); rErr == nil {
		realBase = resolved
	}
	// 对目标路径解析符号链接（若叶节点尚不存在，则逐级向上解析最近的已存在目录再拼回后缀）
	realTarget := absTarget
	if resolved, rErr := filepath.EvalSymlinks(absTarget); rErr == nil {
		realTarget = resolved
	} else {
		cur := absTarget
		var tail []string
		for {
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			tail = append([]string{filepath.Base(cur)}, tail...)
			cur = parent
			if _, stErr := os.Stat(cur); stErr == nil {
				if resolvedParent, pErr := filepath.EvalSymlinks(cur); pErr == nil {
					parts := append([]string{resolvedParent}, tail...)
					realTarget = filepath.Join(parts...)
				}
				break
			}
		}
	}
	realRel, err := filepath.Rel(realBase, realTarget)
	if err != nil || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) || filepath.IsAbs(realRel) {
		return false
	}
	return true
}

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
		failWithFields(c, 400, "请提供 filePath 和 sigPath", errorField(err))
		return
	}
	// 安全约束：严格校验路径（含 Win32 尾随空格/点号与符号链接）均落在下载目录内
	base := config.GetConfig().DownloadDir
	if !isPathConfinedToBase(base, req.FilePath) || !isPathConfinedToBase(base, req.SigPath) {
		failWithFields(c, 403, "仅允许校验下载目录内的文件",
			zap.String("filePath", req.FilePath),
			zap.String("sigPath", req.SigPath),
		)
		return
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
	logger.Info("API 更新 CRL 完成", zap.Int("revokedCount", cnt))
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
		failWithFields(c, 400, "nid 不能为空", errorField(err))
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
		failWithFields(c, 400, err.Error(), zap.String("job", c.Param("job")), errorField(err))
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
	if hp, hpErr := h.readerMgr.GetHomePage(c.Param("libId")); hpErr == nil && hp != "" {
		c.Header("X-Reader-HomePage", hp)
	}
	success(c, nodes)
}

func (h *ServerHandler) GetReaderAsset(c *gin.Context) {
	if h.readerMgr == nil {
		logger.Warn("离线阅读器未初始化，拒绝资源请求",
			zap.String("libId", c.Param("libId")),
			zap.String("assetPath", strings.TrimPrefix(c.Param("filepath"), "/")),
		)
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	assetPath := strings.TrimPrefix(c.Param("filepath"), "/")
	data, ct, err := h.readerMgr.ReadAsset(c.Param("libId"), assetPath)
	if err != nil {
		logger.Debug("读取离线文档库资源失败",
			zap.String("libId", c.Param("libId")),
			zap.String("assetPath", assetPath),
			errorField(err),
		)
		c.String(http.StatusNotFound, err.Error())
		return
	}
	// CSP 沙箱头防护离线 HTML 中的潜在脚本逃逸（显式禁止脚本执行，与 iframe sandbox 对齐）
	c.Header("Content-Security-Policy", "default-src 'self' 'unsafe-inline' data:; script-src 'none'; frame-ancestors 'self'")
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
	diffRes, err := h.readerMgr.DiffLibraries(libA, libB)
	if err != nil {
		fail(c, 404, "对比离线文档库失败: "+err.Error())
		return
	}
	success(c, diffRes)
}
