package downloader

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/config"
	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/proxy"
	"hwdocsdown/internal/store"
	"hwdocsdown/internal/verify"
)

const (
	defaultMaxDownloadRetries = 3
	defaultRetryBackoff       = 1 * time.Second
)

// diskFreeBytesFunc 允许单元测试注入自定义磁盘剩余空间检测函数
var diskFreeBytesFunc = GetDiskFreeBytes

type downloadError struct {
	msg              string
	errCode          string
	redirectURL      string
	retryable        bool
	transportErr     bool
	rangeUnsupported bool
	cleanupTemp      bool
	cause            error
}

func (e *downloadError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	if e.cause != nil {
		return e.cause.Error()
	}
	return "download error"
}

func (e *downloadError) Unwrap() error { return e.cause }

func isTransportError(err error) bool {
	var de *downloadError
	return errors.As(err, &de) && de.transportErr
}

func isRangeUnsupportedError(err error) bool {
	var de *downloadError
	return errors.As(err, &de) && de.rangeUnsupported
}

type DownloadTaskRunner struct {
	task              *store.DownloadTask
	repo              *store.Repository
	docCrawler        *crawler.DocCrawler
	authProvider      crawler.AuthProvider
	tlsConfigProvider func(host string) *tls.Config
	verifier          *verify.Verifier
	rateLimiter       *RateLimiter
	cpuMonitor        *CPUMonitor
	onExtractComplete func(dir string)
	smoother          *SpeedSmoother
	ctx               context.Context
	cancel            context.CancelFunc
	suppressEvents    atomic.Bool
	onProgress        func(event ProgressEvent)
	downloadDir       string
	maxRetries        int
	retryBackoff      time.Duration
}

func NewTaskRunner(
	task *store.DownloadTask,
	repo *store.Repository,
	docCrawler *crawler.DocCrawler,
	downloadDir string,
	onProgress func(event ProgressEvent),
) *DownloadTaskRunner {
	ctx, cancel := context.WithCancel(context.Background())
	return &DownloadTaskRunner{
		task:         task,
		repo:         repo,
		docCrawler:   docCrawler,
		smoother:     NewSpeedSmoother(20),
		ctx:          ctx,
		cancel:       cancel,
		onProgress:   onProgress,
		downloadDir:  downloadDir,
		maxRetries:   defaultMaxDownloadRetries,
		retryBackoff: defaultRetryBackoff,
	}
}

// SetRetryPolicy 配置瞬态错误最大重试次数与退避间隔（便于测试调小退避时长）
func (r *DownloadTaskRunner) SetRetryPolicy(maxRetries int, backoff time.Duration) {
	if maxRetries >= 0 {
		r.maxRetries = maxRetries
	}
	if backoff > 0 {
		r.retryBackoff = backoff
	}
}

func (r *DownloadTaskRunner) effectiveMaxRetries() int {
	if r.maxRetries < 0 {
		return 0
	}
	return r.maxRetries
}

func (r *DownloadTaskRunner) effectiveRetryBackoff() time.Duration {
	if r.retryBackoff <= 0 {
		return defaultRetryBackoff
	}
	return r.retryBackoff
}

// SetRuntimeExtras 注入动态 OAuth2、限速器、CPU 退避器及解压回调
func (r *DownloadTaskRunner) SetRuntimeExtras(
	authProvider crawler.AuthProvider,
	rateLimiter *RateLimiter,
	cpuMonitor *CPUMonitor,
	onExtractComplete func(dir string),
) {
	r.authProvider = authProvider
	r.rateLimiter = rateLimiter
	r.cpuMonitor = cpuMonitor
	r.onExtractComplete = onExtractComplete
}

func (r *DownloadTaskRunner) Cancel() {
	r.cancel()
}

// CancelSilent 静默取消任务（用于清除/删除任务记录场景，不再回写数据库或广播暂停事件）
func (r *DownloadTaskRunner) CancelSilent() {
	r.suppressEvents.Store(true)
	r.cancel()
}

// SetTLSConfigProvider 设置按域名动态获取 TLS 配置（用于 HOUP mTLS 下载）
func (r *DownloadTaskRunner) SetTLSConfigProvider(fn func(host string) *tls.Config) {
	r.tlsConfigProvider = fn
}

// SetVerifier 注入签名验签器（供 sw/houp 下载完成后自动拉取 .p7s/.asc 校验）
func (r *DownloadTaskRunner) SetVerifier(v *verify.Verifier) {
	r.verifier = v
}

func (r *DownloadTaskRunner) tlsConfigForURL(rawURL string) *tls.Config {
	if r.tlsConfigProvider != nil {
		if u, err := url.Parse(rawURL); err == nil {
			if cfg := r.tlsConfigProvider(strings.ToLower(u.Hostname())); cfg != nil {
				return cfg
			}
		}
	}
	return &tls.Config{MinVersion: tls.VersionTLS12}
}

func isHuaweiCookieHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "huawei.com" || strings.HasSuffix(h, ".huawei.com") ||
		h == "huawei.cn" || strings.HasSuffix(h, ".huawei.cn") ||
		h == "huawei.ru" || strings.HasSuffix(h, ".huawei.ru")
}

func (r *DownloadTaskRunner) isHTMLDocumentAllowed() bool {
	if strings.EqualFold(strings.TrimSpace(r.task.SourceType), "main_html") {
		return true
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(r.task.FileName)))
	if ext == ".html" || ext == ".htm" {
		return true
	}
	docType := strings.ToLower(strings.TrimSpace(r.task.DocType))
	return docType == "html" || docType == "htm" || docType == "main_html"
}

func (r *DownloadTaskRunner) shouldAdoptHeaderFileName() bool {
	cur := strings.TrimSpace(r.task.FileName)
	if cur == "" || filepath.Ext(cur) == "" {
		return true
	}
	if strings.HasPrefix(r.task.DocNID, "URL_") || strings.HasPrefix(cur, "URL_") {
		return true
	}
	return false
}

func (r *DownloadTaskRunner) adoptFileNameForFinalPath(finalPath, headerFileName string) string {
	hdrName := strings.TrimSpace(headerFileName)
	if hdrName == "" || !r.shouldAdoptHeaderFileName() {
		return finalPath
	}
	adopted := sanitizeFileName(hdrName)
	if adopted == "" || adopted == r.task.FileName {
		return finalPath
	}
	newFinal := filepath.Join(filepath.Dir(finalPath), fmt.Sprintf("[%s]%s", r.task.DocNID, adopted))
	r.task.FileName = adopted
	r.task.SavePath = newFinal
	return newFinal
}

func (r *DownloadTaskRunner) checkDiskSpace(dir string, neededBytes int64) error {
	if neededBytes <= 0 {
		return nil
	}
	freeBytes, err := diskFreeBytesFunc(dir)
	if err != nil || freeBytes == 0 {
		return nil
	}
	if freeBytes < uint64(neededBytes) {
		needMB := (neededBytes + 1024*1024 - 1) / (1024 * 1024)
		freeMB := freeBytes / (1024 * 1024)
		return &downloadError{
			msg:     fmt.Sprintf("磁盘剩余空间不足（至少需要 %d MB，当前可用 %d MB）", needMB, freeMB),
			errCode: "01",
		}
	}
	return nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (r *DownloadTaskRunner) persistFallbackURL(fbURL string) {
	r.task.DownloadURL = fbURL
	r.task.Status = int(StatusDownloading)
	r.task.ErrorMsg = ""
	r.task.ErrorCode = ""
	r.task.RedirectURL = ""
	if r.repo != nil {
		_ = r.repo.CreateDownloadTask(r.task)
	}
}

func (r *DownloadTaskRunner) Run() error {
	r.task.Status = int(StatusDownloading)
	r.notifyProgress(0)

	// 1. 获取最新下载直链（若任务本身已携带直链如 icsliteweb/浏览器推送则跳过二次解析）
	downloadURL := strings.TrimSpace(r.task.DownloadURL)
	fileName := strings.TrimSpace(r.task.FileName)
	if downloadURL == "" {
		fileInfo, err := r.docCrawler.FetchDocFileInfo(r.task.DocNID)
		if err != nil {
			r.fail(fmt.Sprintf("获取下载链接失败: %v", err))
			return err
		}
		downloadURL = fileInfo.DownloadURL
		if fileName == "" {
			fileName = fileInfo.FileName
		}
		if fileInfo.Type != "" && filepath.Ext(fileName) == "" {
			fileName = fileName + "." + fileInfo.Type
		}
	}
	if fileName == "" {
		fileName = r.task.DocName
	}
	// 确保合法的文件名
	fileName = sanitizeFileName(fileName)

	// 保存路径使用 [NID]文件名 隔离，杜绝不同产品同名手册覆写删除先前文件
	targetDir := r.downloadDir
	if customDir := strings.TrimSpace(r.task.DownloadDir); customDir != "" {
		cleanBase := filepath.Clean(r.downloadDir)
		cleanTarget := filepath.Clean(customDir)
		if rel, rErr := filepath.Rel(cleanBase, cleanTarget); rErr == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
			targetDir = cleanTarget
		}
	}
	_ = os.MkdirAll(targetDir, 0755)
	uniqueName := fmt.Sprintf("[%s]%s", r.task.DocNID, fileName)
	finalPath := filepath.Join(targetDir, uniqueName)
	tempPath := finalPath + ".tmp"
	r.task.FileName = fileName
	r.task.SavePath = finalPath
	r.task.DownloadURL = downloadURL
	_ = r.repo.UpdateDownloadTaskProgress(r.task.ID, r.task.DownloadedBytes, r.task.TotalBytes, r.task.Progress, r.task.SpeedKBps, r.task.Status, r.task.ErrorMsg, finalPath, fileName)

	// 检查并清理已有伪 HTML 登录网页文件或 0 字节损坏文件
	if !r.isHTMLDocumentAllowed() {
		if _, statErr := os.Stat(finalPath); statErr == nil {
			if isBad, reason := isFileCorruptedOrAuthHtml(finalPath); isBad {
				logger.Warn("检测到历史伪 HTML 登录文件，已自动清理", zap.String("finalPath", finalPath), zap.String("reason", reason))
				_ = os.Remove(finalPath)
				r.repo.UpdateDocDownloaded(r.task.DocNID, 0, "")
			}
		}
	}

	// 2. 检查配置中的线程数 (1-32，默认 1)
	cfg := config.GetConfig()
	fileThreads := 1
	if cfg.FileThreads > 1 {
		fileThreads = cfg.FileThreads
	}
	if fileThreads > 32 {
		fileThreads = 32
	}

	// 3. 若线程数大于 1，探测服务器是否支持 Range 分片并发
	if fileThreads > 1 {
		totalBytes, supportsRange, probeMeta, probeTransportErr := r.probeRangeSupport(downloadURL)
		if probeMeta.SHA256 != "" && strings.TrimSpace(r.task.SHA256) == "" {
			r.task.SHA256 = probeMeta.SHA256
			_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, r.task.RedirectURL, r.task.SHA256, r.task.VerifyStatus)
		}
		if probeMeta.FileName != "" {
			newFinal := r.adoptFileNameForFinalPath(finalPath, probeMeta.FileName)
			if newFinal != finalPath {
				finalPath = newFinal
				tempPath = finalPath + ".tmp"
				_ = r.repo.UpdateDownloadTaskProgress(r.task.ID, r.task.DownloadedBytes, r.task.TotalBytes, r.task.Progress, r.task.SpeedKBps, r.task.Status, r.task.ErrorMsg, finalPath, r.task.FileName)
			}
		}
		logger.Debug("完成下载源 Range 分片探测",
			zap.String("taskId", r.task.ID),
			zap.String("docName", r.task.DocName),
			zap.Bool("supportsRange", supportsRange),
			zap.Int64("totalBytes", totalBytes),
			zap.Bool("probeTransportErr", probeTransportErr),
			zap.Int("configThreads", fileThreads),
		)

		// 仅在 HOUP 节点发生传输层 IO 错误时回退官网下载直链并持久化 URL
		if probeTransportErr && r.ctx.Err() == nil && ClassifyDownloadSource(downloadURL, "") == "houp" {
			if fbURL, ok := BuildHOUPFallbackURL(downloadURL); ok {
				logger.Warn("HOUP 节点探测发生传输错误，自动回退官网下载直链", zap.String("taskId", r.task.ID), zap.String("fallback", fbURL))
				_ = os.Remove(tempPath)
				RemoveChunkState(tempPath)
				r.persistFallbackURL(fbURL)
				return r.downloadSingleThread(fbURL, tempPath, finalPath)
			}
		}

		if supportsRange && totalBytes >= int64(fileThreads)*64*1024 {
			logger.Info("启动单文件多线程加速下载",
				zap.String("taskId", r.task.ID),
				zap.String("docName", r.task.DocName),
				zap.Int("threads", fileThreads),
				zap.Int64("totalBytes", totalBytes),
			)
			err := r.downloadMultiThread(downloadURL, tempPath, finalPath, totalBytes, fileThreads)
			if err != nil && r.ctx.Err() == nil {
				if isRangeUnsupportedError(err) {
					logger.Warn("服务器分片响应不满足 Range 协议，自动回退单流下载", zap.String("taskId", r.task.ID), zap.Error(err))
					r.task.Status = int(StatusDownloading)
					r.task.ErrorMsg = ""
					r.task.ErrorCode = ""
					err = r.downloadSingleThread(downloadURL, tempPath, finalPath)
				}
				if err != nil && r.ctx.Err() == nil && isTransportError(err) && ClassifyDownloadSource(downloadURL, "") == "houp" {
					if fbURL, ok := BuildHOUPFallbackURL(downloadURL); ok {
						logger.Warn("HOUP 节点下载发生传输错误，自动回退官网下载直链", zap.String("taskId", r.task.ID), zap.String("fallback", fbURL))
						_ = os.Remove(tempPath)
						RemoveChunkState(tempPath)
						r.persistFallbackURL(fbURL)
						return r.downloadSingleThread(fbURL, tempPath, finalPath)
					}
				}
			}
			return err
		}
	}

	logger.Info("启动单流下载任务",
		zap.String("taskId", r.task.ID),
		zap.String("docName", r.task.DocName),
		zap.String("sourceType", r.task.SourceType),
	)

	// 4. 默认或单线程下载（仅当 HOUP 节点发生传输层 IO 错误时自动回退官网下载链接）
	err := r.downloadSingleThread(downloadURL, tempPath, finalPath)
	if err != nil && r.ctx.Err() == nil && isTransportError(err) && ClassifyDownloadSource(downloadURL, "") == "houp" {
		if fbURL, ok := BuildHOUPFallbackURL(downloadURL); ok {
			logger.Warn("HOUP 节点下载发生传输错误，自动回退官网下载直链", zap.String("taskId", r.task.ID), zap.String("fallback", fbURL))
			_ = os.Remove(tempPath)
			RemoveChunkState(tempPath)
			r.persistFallbackURL(fbURL)
			return r.downloadSingleThread(fbURL, tempPath, finalPath)
		}
	}
	return err
}

func (r *DownloadTaskRunner) applyHeaders(req *http.Request) {
	cfg := config.GetConfig()
	req.Header.Del("Referer")
	req.Header.Del("Cookie")
	req.Header.Del("ssouuid")
	req.Header.Set("User-Agent", crawler.BuildICSLiteUserAgent("zh", "enterprise"))

	if req.URL == nil || !isHuaweiCookieHost(req.URL.Hostname()) {
		return
	}

	var cookieParts []string
	if r.authProvider != nil {
		if ssoCookie := strings.TrimSpace(r.authProvider.GetSSOCookie()); ssoCookie != "" {
			cookieParts = append(cookieParts, ssoCookie)
		}
		if ssoUUID := strings.TrimSpace(r.authProvider.GetSSOUUID()); ssoUUID != "" && strings.Contains(req.URL.Path, "/icsliteweb/") {
			req.Header.Set("ssouuid", ssoUUID)
		}
	}
	if strings.TrimSpace(cfg.CustomCookie) != "" {
		cleaned := strings.ReplaceAll(cfg.CustomCookie, "\r", "")
		cleaned = strings.ReplaceAll(cleaned, "\n", " ")
		cleaned = strings.TrimSpace(cleaned)
		if cleaned != "" {
			cookieParts = append(cookieParts, cleaned)
		}
	}
	if len(cookieParts) > 0 {
		req.Header.Set("Cookie", strings.Join(cookieParts, "; "))
	}
}

func sanitizeRedirectRequest(req *http.Request, reapply func(*http.Request)) {
	// Go net/http 在重定向时会自动添加 Referer 并复制自定义头（如 ssouuid），
	// 必须清除 Referer 并按新目标域名/路径重新约束 Cookie 与 ssouuid。
	req.Header.Del("Referer")
	if reapply != nil {
		reapply(req)
		return
	}
	if req.URL == nil || !isHuaweiCookieHost(req.URL.Hostname()) {
		req.Header.Del("Cookie")
		req.Header.Del("ssouuid")
	} else if !strings.Contains(req.URL.Path, "/icsliteweb/") {
		req.Header.Del("ssouuid")
	}
}

func newDownloadHttpClient(timeout time.Duration, maxIdleConns int) *http.Client {
	client, _ := newDownloadHttpClientWithTrace(timeout, maxIdleConns)
	return client
}

func newDownloadHttpClientWithTrace(timeout time.Duration, maxIdleConns int) (*http.Client, *[]http.Header) {
	return newDownloadHttpClientWithTraceTLS(timeout, maxIdleConns, nil)
}

func newDownloadHttpClientWithTraceTLS(timeout time.Duration, maxIdleConns int, tlsCfg *tls.Config) (*http.Client, *[]http.Header) {
	return newDownloadHttpClientWithTraceTLSReapply(timeout, maxIdleConns, tlsCfg, nil)
}

func newDownloadHttpClientWithTraceTLSReapply(timeout time.Duration, maxIdleConns int, tlsCfg *tls.Config, reapply func(*http.Request)) (*http.Client, *[]http.Header) {
	if tlsCfg == nil {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	var redirectHeaders []http.Header
	var mu sync.Mutex
	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.Response != nil {
				hdrCopy := req.Response.Header.Clone()
				mu.Lock()
				redirectHeaders = append(redirectHeaders, hdrCopy)
				mu.Unlock()
				if strings.TrimSpace(req.Response.Header.Get("ErrCode")) != "" {
					return http.ErrUseLastResponse
				}
			}
			urlStr := req.URL.String()
			if strings.Contains(req.URL.Host, "uniportal") ||
				strings.Contains(req.URL.Path, "login") ||
				strings.Contains(urlStr, "uniportal") ||
				(strings.Contains(urlStr, "redirect") && strings.Contains(urlStr, "login")) {
				return fmt.Errorf("AUTH_REQUIRED: 目标直链重定向至华为统一身份认证登录页 (%s)", urlStr)
			}
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			sanitizeRedirectRequest(req, reapply)
			return nil
		},
		Transport: &http.Transport{
			Proxy:                 proxy.GlobalProxyFunc,
			TLSClientConfig:       tlsCfg,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       60 * time.Second,
			MaxIdleConns:          maxIdleConns,
			MaxIdleConnsPerHost:   maxIdleConns,
		},
	}
	return client, &redirectHeaders
}

// verifyFileSHA256 流式计算文件 SHA-256 并与期望值比对（期望值为空则跳过）
func verifyFileSHA256(filePath, expectedHex string) (string, bool, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", false, err
	}
	actual := strings.ToLower(hex.EncodeToString(h.Sum(nil)))
	if expectedHex == "" {
		return actual, true, nil
	}
	return actual, strings.EqualFold(actual, expectedHex), nil
}

func isHtmlOrAuthPage(resp *http.Response, firstBuf []byte) (bool, string) {
	return isHtmlOrAuthPageAtOffset(resp, firstBuf, true)
}

func isHtmlOrAuthPageAtOffset(resp *http.Response, firstBuf []byte, isOffsetZero bool) (bool, string) {
	if resp != nil {
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.Contains(ct, "text/html") {
			return true, "返回内容为网页 (text/html)"
		}
	}
	if len(firstBuf) == 0 {
		return false, ""
	}
	limit := len(firstBuf)
	if limit > 4096 {
		limit = 4096
	}
	bodySnippet := strings.ToLower(string(firstBuf[:limit]))
	if strings.Contains(bodySnippet, "<!doctype html") ||
		strings.Contains(bodySnippet, "<html") ||
		strings.Contains(bodySnippet, "uniportal") {
		return true, "检测到统一认证登录页面内容"
	}
	if strings.Contains(bodySnippet, "login") {
		if isOffsetZero || strings.Contains(bodySnippet, "<head") || strings.Contains(bodySnippet, "<body") || strings.Contains(bodySnippet, "<form") || strings.Contains(bodySnippet, "<title") {
			return true, "检测到统一认证登录页面内容"
		}
	}
	return false, ""
}

func (r *DownloadTaskRunner) checkHTMLResponse(resp *http.Response, firstBuf []byte, isOffsetZero bool) (bool, string) {
	if r.isHTMLDocumentAllowed() {
		return false, ""
	}
	return isHtmlOrAuthPageAtOffset(resp, firstBuf, isOffsetZero)
}

// probeRangeSupport 探测目标服务器是否支持 Range 分片及获取文件真实总大小（携带目标域名 mTLS 配置，优先 HEAD 再回退 GET Range=0-0）
func (r *DownloadTaskRunner) probeRangeSupport(downloadURL string) (totalBytes int64, supportsRange bool, hdrMeta DownloadHeaderMeta, isTransportErr bool) {
	tlsCfg := r.tlsConfigForURL(downloadURL)

	// 1. 优先尝试 HEAD（30s 超时）
	headReq, err := http.NewRequestWithContext(r.ctx, http.MethodHead, downloadURL, nil)
	if err == nil {
		r.applyHeaders(headReq)
		headClient, headRedirects := newDownloadHttpClientWithTraceTLSReapply(30*time.Second, 10, tlsCfg, r.applyHeaders)
		headResp, headErr := headClient.Do(headReq)
		if headErr == nil {
			headMeta := ExtractDownloadHeaders(headResp, *headRedirects)
			_, _ = io.Copy(io.Discard, io.LimitReader(headResp.Body, 4096))
			headResp.Body.Close()

			if headMeta.ErrInfo.HasExplicitErrCode || headResp.StatusCode == http.StatusUnauthorized || headResp.StatusCode == http.StatusForbidden {
				return 0, false, headMeta, false
			}
			if headResp.StatusCode == http.StatusOK && headMeta.SupportsRange && headMeta.TotalSize > 0 {
				return headMeta.TotalSize, true, headMeta, false
			}
			hdrMeta = headMeta
		} else if r.ctx.Err() == nil && !strings.Contains(headErr.Error(), "AUTH_REQUIRED") {
			// HEAD 网络错误时继续回退尝试一次 GET Range=0-0，若同样发生传输错误则返回 isTransportErr=true
			isTransportErr = true
		} else {
			return 0, false, DownloadHeaderMeta{}, false
		}
	}

	// 2. 回退 GET Range: bytes=0-0（30s 超时，沿用同一 TLS 配置）
	getReq, err := http.NewRequestWithContext(r.ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return 0, false, hdrMeta, false
	}
	r.applyHeaders(getReq)
	getReq.Header.Set("Range", "bytes=0-0")

	getClient, getRedirects := newDownloadHttpClientWithTraceTLSReapply(30*time.Second, 10, tlsCfg, r.applyHeaders)
	resp, err := getClient.Do(getReq)
	if err != nil {
		if r.ctx.Err() != nil || strings.Contains(err.Error(), "AUTH_REQUIRED") {
			return 0, false, hdrMeta, false
		}
		return 0, false, hdrMeta, true
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	getMeta := ExtractDownloadHeaders(resp, *getRedirects)
	if getMeta.FileName == "" && hdrMeta.FileName != "" {
		getMeta.FileName = hdrMeta.FileName
	}
	if getMeta.SHA256 == "" && hdrMeta.SHA256 != "" {
		getMeta.SHA256 = hdrMeta.SHA256
	}
	if resp.StatusCode == http.StatusPartialContent {
		if start, end, total, ok := ParseContentRange(resp.Header.Get("Content-Range")); ok && start == 0 && end == 0 && total > 0 {
			return total, true, getMeta, false
		}
	}
	return getMeta.TotalSize, false, getMeta, false
}

// downloadMultiThread 单文件多线程（1-32）分片并发下载
func (r *DownloadTaskRunner) downloadMultiThread(downloadURL, tempPath, finalPath string, totalBytes int64, numThreads int) error {
	r.task.TotalBytes = totalBytes

	// 加载或初始化分片断点续传状态 (.info 原子持久化)
	chunkState := LoadChunkState(tempPath, downloadURL, totalBytes)
	if chunkState == nil {
		// 预分配前先校验目标磁盘可用空间
		if diskErr := r.checkDiskSpace(filepath.Dir(tempPath), totalBytes); diskErr != nil {
			var de *downloadError
			if errors.As(diskErr, &de) && de.errCode != "" {
				r.task.ErrorCode = de.errCode
				_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, r.task.VerifyStatus)
			}
			r.fail(diskErr.Error())
			return diskErr
		}
		// 预先创建并调整临时文件大小
		file, err := os.OpenFile(tempPath, os.O_CREATE|os.O_RDWR, 0644)
		if err != nil {
			r.fail(fmt.Sprintf("创建临时文件失败: %v", err))
			return err
		}
		if err := file.Truncate(totalBytes); err != nil {
			file.Close()
			_ = os.Remove(tempPath)
			r.fail(fmt.Sprintf("预分配文件空间失败: %v", err))
			return err
		}
		file.Close()

		// 对齐 ICSLite FilePointTaskHandler：大文件固定按 100MiB (DefaultChunkSize) 切分，小文件保持线程数均分
		chunkSize := totalBytes / int64(numThreads)
		if totalBytes > DefaultChunkSize {
			chunkSize = DefaultChunkSize
		}
		if chunkSize <= 0 {
			chunkSize = totalBytes
		}
		chunkState = BuildChunkPlan(downloadURL, totalBytes, chunkSize)
		_ = chunkState.SaveAtomic(tempPath)
	}

	var downloadedBytes int64 = chunkState.TotalDownloaded()

	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()

	var wg sync.WaitGroup
	errChan := make(chan error, len(chunkState.Chunks)+1)

	// 进度与速度统计定时器 + 2s 周期性原子刷新 .info
	stopTicker := make(chan struct{})
	tickerDone := make(chan struct{})
	go func() {
		defer close(tickerDone)
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		lastTime := time.Now()
		lastSave := time.Now()
		lastBytes := downloadedBytes

		for {
			select {
			case <-stopTicker:
				return
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				current := atomic.LoadInt64(&downloadedBytes)
				elapsed := now.Sub(lastTime).Seconds()
				if elapsed > 0 {
					rawSpeed := float64(current-lastBytes) / elapsed / 1024.0
					if r.smoother != nil {
						rawSpeed = r.smoother.Add(rawSpeed)
					}
					r.task.DownloadedBytes = current
					r.notifyProgress(rawSpeed)
					lastTime = now
					lastBytes = current
				}
				if now.Sub(lastSave) >= 2*time.Second {
					_ = chunkState.SaveAtomic(tempPath)
					lastSave = now
				}
			}
		}
	}()

	sharedTransport := &http.Transport{
		Proxy:                 proxy.GlobalProxyFunc,
		TLSClientConfig:       r.tlsConfigForURL(downloadURL),
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          numThreads,
		MaxIdleConnsPerHost:   numThreads,
	}
	defer sharedTransport.CloseIdleConnections()

	var diagMu sync.Mutex
	var diagErrCode, diagRedirectURL, diagSHA256, diagFileName string
	var needCleanupTemp atomic.Bool
	// 对齐 ICSLite DownloadSingleTaskDto：单文件分片并发槽位上限为 3
	maxChunkWorkers := numThreads
	if maxChunkWorkers > 3 {
		maxChunkWorkers = 3
	}
	if maxChunkWorkers <= 0 {
		maxChunkWorkers = 1
	}
	workerSem := make(chan struct{}, maxChunkWorkers)
	maxRetries := r.effectiveMaxRetries()
	retryBackoff := r.effectiveRetryBackoff()

	for i := range chunkState.Chunks {
		ch := chunkState.Chunks[i]
		expectedLen := ch.End - ch.Start + 1
		if ch.Done && ch.Downloaded == expectedLen {
			continue
		}
		if ch.Downloaded >= expectedLen {
			chunkState.UpdateChunkProgress(ch.Index, expectedLen, true)
			continue
		}

		wg.Add(1)
		go func(chunkIdx int, origStart, origEnd, already int64) {
			defer wg.Done()
			select {
			case workerSem <- struct{}{}:
				defer func() { <-workerSem }()
			case <-ctx.Done():
				return
			}

			f, openErr := os.OpenFile(tempPath, os.O_WRONLY, 0644)
			if openErr != nil {
				select {
				case errChan <- &downloadError{msg: fmt.Sprintf("分片 %d 打开文件失败: %v", chunkIdx, openErr), cause: openErr}:
				default:
				}
				cancel()
				return
			}
			defer f.Close()

			expectedChunkLen := origEnd - origStart + 1
			chunkDownloaded := already
			buf := make([]byte, 64*1024)

			for attempt := 0; attempt <= maxRetries; attempt++ {
				if attempt > 0 {
					if sleepErr := sleepWithContext(ctx, retryBackoff*time.Duration(attempt)); sleepErr != nil {
						chunkState.UpdateChunkProgress(chunkIdx, chunkDownloaded, false)
						return
					}
				}

				curStart := origStart + chunkDownloaded
				if curStart > origEnd {
					chunkState.UpdateChunkProgress(chunkIdx, expectedChunkLen, true)
					_ = chunkState.SaveAtomic(tempPath)
					return
				}

				var redirectHeaders []http.Header
				var rMu sync.Mutex
				chunkClient := &http.Client{
					Timeout:   0,
					Transport: sharedTransport,
					CheckRedirect: func(req *http.Request, via []*http.Request) error {
						if req.Response != nil {
							hdrCopy := req.Response.Header.Clone()
							rMu.Lock()
							redirectHeaders = append(redirectHeaders, hdrCopy)
							rMu.Unlock()
							if strings.TrimSpace(req.Response.Header.Get("ErrCode")) != "" {
								return http.ErrUseLastResponse
							}
						}
						urlStr := req.URL.String()
						if strings.Contains(req.URL.Host, "uniportal") ||
							strings.Contains(req.URL.Path, "login") ||
							strings.Contains(urlStr, "uniportal") ||
							(strings.Contains(urlStr, "redirect") && strings.Contains(urlStr, "login")) {
							return fmt.Errorf("AUTH_REQUIRED: 目标直链重定向至华为统一身份认证登录页 (%s)", urlStr)
						}
						if len(via) >= 10 {
							return fmt.Errorf("stopped after 10 redirects")
						}
						sanitizeRedirectRequest(req, r.applyHeaders)
						return nil
					},
				}

				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
				if reqErr != nil {
					select {
					case errChan <- &downloadError{msg: reqErr.Error(), cause: reqErr}:
					default:
					}
					cancel()
					return
				}
				r.applyHeaders(req)
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", curStart, origEnd))

				resp, doErr := chunkClient.Do(req)
				if doErr != nil {
					if ctx.Err() != nil {
						chunkState.UpdateChunkProgress(chunkIdx, chunkDownloaded, false)
						return
					}
					if strings.Contains(doErr.Error(), "AUTH_REQUIRED") {
						needCleanupTemp.Store(true)
						select {
						case errChan <- &downloadError{msg: "该文档需要华为账号登录权限 (请录入有效 Cookie)", errCode: "401", cleanupTemp: true, cause: doErr}:
						default:
						}
						cancel()
						return
					}
					if attempt < maxRetries {
						logger.Warn("分片请求网络异常，准备重试",
							zap.String("taskId", r.task.ID),
							zap.Int("chunk", chunkIdx),
							zap.Int("attempt", attempt+1),
							zap.Error(doErr),
						)
						continue
					}
					select {
					case errChan <- &downloadError{msg: fmt.Sprintf("分片 %d 下载网络错误: %v", chunkIdx, doErr), errCode: "99", transportErr: true, cause: doErr}:
					default:
					}
					cancel()
					return
				}

				rMu.Lock()
				hdrsSnapshot := append([]http.Header(nil), redirectHeaders...)
				rMu.Unlock()
				hdrMeta := ExtractDownloadHeaders(resp, hdrsSnapshot)
				diagMu.Lock()
				if hdrMeta.SHA256 != "" && diagSHA256 == "" {
					diagSHA256 = hdrMeta.SHA256
				}
				if hdrMeta.FileName != "" && diagFileName == "" {
					diagFileName = hdrMeta.FileName
				}
				diagMu.Unlock()

				if hdrMeta.ErrInfo.HasExplicitErrCode {
					resp.Body.Close()
					needCleanupTemp.Store(true)
					diagMu.Lock()
					if diagErrCode == "" {
						diagErrCode = hdrMeta.ErrInfo.ErrCode
						diagRedirectURL = hdrMeta.ErrInfo.RedirectURL
					}
					diagMu.Unlock()
					select {
					case errChan <- &downloadError{
						msg:         fmt.Sprintf("%s (code=%s)", hdrMeta.ErrInfo.Message, hdrMeta.ErrInfo.ErrCode),
						errCode:     hdrMeta.ErrInfo.ErrCode,
						redirectURL: hdrMeta.ErrInfo.RedirectURL,
						cleanupTemp: true,
					}:
					default:
					}
					cancel()
					return
				}

				if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
					snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
					resp.Body.Close()
					needCleanupTemp.Store(true)
					errCode := strconv.Itoa(resp.StatusCode)
					errMsg := fmt.Sprintf("该文档需要华为账号登录权限 (HTTP %d，请录入有效 Cookie)", resp.StatusCode)
					if houpCode := ExtractHOUP401ErrorCode(snippet); houpCode != "" {
						errCode = houpCode
						errMsg = MapErrorCodeMessage(houpCode, "", "")
					}
					diagMu.Lock()
					if diagErrCode == "" {
						diagErrCode = errCode
					}
					diagMu.Unlock()
					select {
					case errChan <- &downloadError{msg: errMsg, errCode: errCode, cleanupTemp: true}:
					default:
					}
					cancel()
					return
				}

				if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
					resp.Body.Close()
					if attempt < maxRetries {
						logger.Warn("分片请求收到瞬态服务错误，准备重试",
							zap.String("taskId", r.task.ID),
							zap.Int("chunk", chunkIdx),
							zap.Int("status", resp.StatusCode),
							zap.Int("attempt", attempt+1),
						)
						continue
					}
					select {
					case errChan <- &downloadError{
						msg:     fmt.Sprintf("分片 %d HTTP 响应错误: %d", chunkIdx, resp.StatusCode),
						errCode: strconv.Itoa(resp.StatusCode),
					}:
					default:
					}
					cancel()
					return
				}

				// 【P0 防损坏校验】：多线程分片请求严禁接受 HTTP 200（否则整文件/HTML 将写入分片偏移导致损坏）
				if resp.StatusCode == http.StatusOK {
					snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
					resp.Body.Close()
					needCleanupTemp.Store(true)
					if isHtml, reason := r.checkHTMLResponse(resp, snippet, true); isHtml {
						select {
						case errChan <- &downloadError{
							msg:         fmt.Sprintf("下载失败：该文档需要华为账号登录权限 (%s，请录入有效 Cookie)", reason),
							errCode:     "401",
							cleanupTemp: true,
						}:
						default:
						}
					} else {
						select {
						case errChan <- &downloadError{
							msg:              fmt.Sprintf("分片 %d 服务器返回 HTTP 200 而非 206 Partial Content，拒绝写入偏移防文件损坏", chunkIdx),
							rangeUnsupported: true,
							cleanupTemp:      true,
						}:
						default:
						}
					}
					cancel()
					return
				}

				if resp.StatusCode != http.StatusPartialContent {
					resp.Body.Close()
					select {
					case errChan <- &downloadError{
						msg:     fmt.Sprintf("分片 %d HTTP 响应错误: %d", chunkIdx, resp.StatusCode),
						errCode: strconv.Itoa(resp.StatusCode),
					}:
					default:
					}
					cancel()
					return
				}

				// 严格校验 Content-Range 与请求的 start / end / totalBytes 完全一致
				crHeader := resp.Header.Get("Content-Range")
				crStart, crEnd, crTotal, crOK := ParseContentRange(crHeader)
				if !crOK || crStart != curStart || crEnd != origEnd || crTotal != totalBytes {
					resp.Body.Close()
					needCleanupTemp.Store(true)
					select {
					case errChan <- &downloadError{
						msg:              fmt.Sprintf("分片 %d Content-Range 不匹配 (收到 %q，期望 bytes %d-%d/%d)", chunkIdx, crHeader, curStart, origEnd, totalBytes),
						rangeUnsupported: true,
						cleanupTemp:      true,
					}:
					default:
					}
					cancel()
					return
				}

				// 先检查响应头是否为 HTML 页面（豁免 main_html / .html / .htm）
				if isHtml, reason := r.checkHTMLResponse(resp, nil, curStart == 0); isHtml {
					resp.Body.Close()
					needCleanupTemp.Store(true)
					select {
					case errChan <- &downloadError{
						msg:         fmt.Sprintf("下载失败：该文档需要华为账号登录权限 (%s，请录入有效 Cookie)", reason),
						errCode:     "401",
						cleanupTemp: true,
					}:
					default:
					}
					cancel()
					return
				}

				currentOffset := curStart
				firstRead := true
				needRetry := false

				for {
					select {
					case <-ctx.Done():
						resp.Body.Close()
						chunkState.UpdateChunkProgress(chunkIdx, chunkDownloaded, false)
						return
					default:
					}
					if r.cpuMonitor != nil {
						if err := r.cpuMonitor.WaitIfThrottled(ctx); err != nil {
							resp.Body.Close()
							chunkState.UpdateChunkProgress(chunkIdx, chunkDownloaded, false)
							return
						}
					}

					n, rErr := resp.Body.Read(buf)
					if n > 0 {
						if r.rateLimiter != nil {
							if err := r.rateLimiter.Wait(ctx, n); err != nil {
								resp.Body.Close()
								chunkState.UpdateChunkProgress(chunkIdx, chunkDownloaded, false)
								return
							}
						}
						if firstRead {
							firstRead = false
							if isHtml, reason := r.checkHTMLResponse(resp, buf[:n], curStart == 0); isHtml {
								resp.Body.Close()
								needCleanupTemp.Store(true)
								select {
								case errChan <- &downloadError{
									msg:         fmt.Sprintf("下载失败：该文档需要华为账号登录权限 (%s，请录入有效 Cookie)", reason),
									errCode:     "401",
									cleanupTemp: true,
								}:
								default:
								}
								cancel()
								return
							}
						}
						maxWrite := origEnd - currentOffset + 1
						if int64(n) > maxWrite {
							resp.Body.Close()
							needCleanupTemp.Store(true)
							select {
							case errChan <- &downloadError{
								msg:              fmt.Sprintf("分片 %d 响应字节数超出 Range 上界", chunkIdx),
								rangeUnsupported: true,
								cleanupTemp:      true,
							}:
							default:
							}
							cancel()
							return
						}
						if _, wErr := f.WriteAt(buf[:n], currentOffset); wErr != nil {
							resp.Body.Close()
							select {
							case errChan <- &downloadError{msg: fmt.Sprintf("分片 %d 写入错误: %v", chunkIdx, wErr), errCode: "01", cause: wErr}:
							default:
							}
							cancel()
							return
						}
						currentOffset += int64(n)
						chunkDownloaded += int64(n)
						atomic.AddInt64(&downloadedBytes, int64(n))
						chunkState.UpdateChunkProgress(chunkIdx, chunkDownloaded, false)
					}

					if rErr != nil {
						resp.Body.Close()
						if rErr == io.EOF {
							// 【P1 防静默截断】：仅当实际写入字节数精确等于分片预期长度时才标记 Done=true
							if chunkDownloaded == expectedChunkLen {
								chunkState.UpdateChunkProgress(chunkIdx, chunkDownloaded, true)
								_ = chunkState.SaveAtomic(tempPath)
								return
							}
							chunkState.UpdateChunkProgress(chunkIdx, chunkDownloaded, false)
							_ = chunkState.SaveAtomic(tempPath)
							if attempt < maxRetries {
								logger.Warn("分片提前 EOF 截断，将从已落盘位置续传重试",
									zap.String("taskId", r.task.ID),
									zap.Int("chunk", chunkIdx),
									zap.Int64("got", chunkDownloaded),
									zap.Int64("want", expectedChunkLen),
									zap.Int("attempt", attempt+1),
								)
								needRetry = true
								break
							}
							select {
							case errChan <- &downloadError{
								msg:          fmt.Sprintf("分片 %d 下载不完整(提前 EOF): 预期 %d 字节, 实际 %d 字节", chunkIdx, expectedChunkLen, chunkDownloaded),
								errCode:      "99",
								transportErr: true,
							}:
							default:
							}
							cancel()
							return
						}
						chunkState.UpdateChunkProgress(chunkIdx, chunkDownloaded, false)
						_ = chunkState.SaveAtomic(tempPath)
						if ctx.Err() != nil {
							return
						}
						if attempt < maxRetries {
							logger.Warn("分片读取中断，将从已落盘位置续传重试",
								zap.String("taskId", r.task.ID),
								zap.Int("chunk", chunkIdx),
								zap.Int("attempt", attempt+1),
								zap.Error(rErr),
							)
							needRetry = true
							break
						}
						select {
						case errChan <- &downloadError{
							msg:          fmt.Sprintf("分片 %d 读取中断: %v", chunkIdx, rErr),
							errCode:      "99",
							transportErr: true,
							cause:        rErr,
						}:
						default:
						}
						cancel()
						return
					}
				}

				if !needRetry {
					return
				}
			}
		}(ch.Index, ch.Start, ch.End, ch.Downloaded)
	}

	wg.Wait()
	close(stopTicker)
	<-tickerDone
	_ = chunkState.SaveAtomic(tempPath)

	diagMu.Lock()
	if diagSHA256 != "" {
		r.task.SHA256 = diagSHA256
	}
	if diagErrCode != "" {
		r.task.ErrorCode = diagErrCode
		r.task.RedirectURL = diagRedirectURL
	}
	adoptedHdrName := diagFileName
	diagMu.Unlock()

	if r.ctx.Err() != nil {
		r.pause()
		return nil
	}

	select {
	case err := <-errChan:
		if needCleanupTemp.Load() {
			_ = os.Remove(tempPath)
			RemoveChunkState(tempPath)
		}
		var de *downloadError
		if errors.As(err, &de) && de.errCode != "" && r.task.ErrorCode == "" {
			r.task.ErrorCode = de.errCode
		}
		if r.task.ErrorCode != "" || r.task.SHA256 != "" {
			_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, r.task.RedirectURL, r.task.SHA256, r.task.VerifyStatus)
		}
		r.fail(err.Error())
		return err
	default:
	}

	// 二次校验所有分片完整性，防止任何分片未满就落盘
	if !chunkState.AllChunksComplete() || chunkState.TotalDownloaded() != totalBytes {
		err := &downloadError{
			msg:          fmt.Sprintf("多线程分片校验不完整: 预期 %d 字节, 实际 %d 字节", totalBytes, chunkState.TotalDownloaded()),
			errCode:      "99",
			transportErr: true,
		}
		r.fail(err.Error())
		return err
	}

	// 流式校验 SHA-256（若响应头包含官方 SHA256）；校验失败立即清理 .tmp 与 .info 避免 Resume 死循环
	if expectedSHA := strings.TrimSpace(r.task.SHA256); expectedSHA != "" {
		r.task.VerifyStatus = "verifying"
		r.notifyProgress(0)
		actualSHA, ok, vErr := verifyFileSHA256(tempPath, expectedSHA)
		if vErr != nil || !ok {
			_ = os.Remove(tempPath)
			RemoveChunkState(tempPath)
			r.task.DownloadedBytes = 0
			r.task.VerifyStatus = "failed"
			r.task.ErrorCode = "SHA256_MISMATCH"
			_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, r.task.RedirectURL, actualSHA, "failed")
			r.fail(fmt.Sprintf("文件 SHA-256 校验失败: 预期 %s, 实际 %s", expectedSHA, actualSHA))
			return &downloadError{msg: "SHA-256 校验失败", errCode: "SHA256_MISMATCH"}
		}
		r.task.SHA256 = actualSHA
		r.task.VerifyStatus = "verified"
		_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, "", "", actualSHA, "verified")
		logger.Info("文件 SHA-256 完整性校验通过", zap.String("taskId", r.task.ID), zap.String("sha256", actualSHA))
	}

	// 若响应头提供合法 Content-Disposition 文件名且原任务无扩展名或为 URL_*，自动采纳
	if adoptedHdrName != "" {
		finalPath = r.adoptFileNameForFinalPath(finalPath, adoptedHdrName)
	}

	// 重命名为正式文件并清理续传元数据
	_ = os.Remove(finalPath)
	if err := os.Rename(tempPath, finalPath); err != nil {
		r.fail(fmt.Sprintf("重命名文件失败: %v", err))
		return err
	}
	RemoveChunkState(tempPath)

	// 完成处理
	r.task.Status = int(StatusCompleted)
	r.task.Progress = 100.0
	r.task.DownloadedBytes = totalBytes
	r.task.SpeedKBps = 0
	r.repo.UpdateDownloadTaskProgress(r.task.ID, totalBytes, totalBytes, 100.0, 0, int(StatusCompleted), "", finalPath, r.task.FileName)
	r.repo.UpdateDocDownloaded(r.task.DocNID, 1, finalPath)
	r.maybeAutoVerify(downloadURL, finalPath)
	r.maybeAutoExtract(finalPath)

	r.notifyProgress(0)
	logger.Info("多线程文档下载完成",
		zap.String("docName", r.task.DocName),
		zap.String("savePath", finalPath),
		zap.Int("threads", numThreads),
		zap.Int64("bytes", totalBytes),
	)
	return nil
}

// downloadSingleThread 单流标准下载（支持断点续传、瞬态重试与完整性断言）
func (r *DownloadTaskRunner) downloadSingleThread(downloadURL, tempPath, finalPath string) error {
	maxRetries := r.effectiveMaxRetries()
	retryBackoff := r.effectiveRetryBackoff()

	var totalBytes int64
	var downloadedSoFar int64
	var adoptedHdrName string

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			if sleepErr := sleepWithContext(r.ctx, retryBackoff*time.Duration(attempt)); sleepErr != nil {
				r.pause()
				return nil
			}
		}

		var existingBytes int64
		if fi, err := os.Stat(tempPath); err == nil {
			existingBytes = fi.Size()
			// 若此前为预分配截断文件或残存破损文件，重置为 0
			if r.task.TotalBytes > 0 && existingBytes >= r.task.TotalBytes {
				existingBytes = 0
				_ = os.Remove(tempPath)
			}
		}

		req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, downloadURL, nil)
		if err != nil {
			r.fail(fmt.Sprintf("创建下载请求失败: %v", err))
			return err
		}

		r.applyHeaders(req)
		if existingBytes > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", existingBytes))
		}

		client, redirectHeaders := newDownloadHttpClientWithTraceTLSReapply(0, 10, r.tlsConfigForURL(downloadURL), r.applyHeaders)
		resp, err := client.Do(req)
		if err != nil {
			if r.ctx.Err() != nil {
				r.pause()
				return nil
			}
			if strings.Contains(err.Error(), "AUTH_REQUIRED") {
				_ = os.Remove(tempPath)
				r.fail("下载失败：该文档需要华为账号登录权限 (请在【系统设置】中录入有效登录态 Cookie)")
				return &downloadError{msg: err.Error(), errCode: "401", cause: err}
			}
			if attempt < maxRetries {
				logger.Warn("单流下载连接异常，准备重试",
					zap.String("taskId", r.task.ID),
					zap.Int("attempt", attempt+1),
					zap.Error(err),
				)
				continue
			}
			r.fail(fmt.Sprintf("连接服务器失败: %v", err))
			return &downloadError{msg: fmt.Sprintf("连接服务器失败: %v", err), errCode: "99", transportErr: true, cause: err}
		}

		// 提取华为官方响应头诊断信息（ErrCode / ErrDescZh / ErrRedirectUrl / SHA256 / FileName）
		hdrMeta := ExtractDownloadHeaders(resp, *redirectHeaders)
		if hdrMeta.FileName != "" && adoptedHdrName == "" {
			adoptedHdrName = hdrMeta.FileName
		}
		if hdrMeta.SHA256 != "" {
			r.task.SHA256 = hdrMeta.SHA256
			_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, r.task.RedirectURL, r.task.SHA256, r.task.VerifyStatus)
		} else if resp.StatusCode == http.StatusOK && r.task.SHA256 != "" {
			r.task.SHA256 = ""
			r.task.VerifyStatus = ""
			_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, r.task.RedirectURL, "", "")
		}
		if hdrMeta.ErrInfo.HasExplicitErrCode {
			resp.Body.Close()
			_ = os.Remove(tempPath)
			r.task.ErrorCode = hdrMeta.ErrInfo.ErrCode
			r.task.RedirectURL = hdrMeta.ErrInfo.RedirectURL
			_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, r.task.RedirectURL, r.task.SHA256, r.task.VerifyStatus)
			logger.Warn("下载响应头返回官方诊断错误码",
				zap.String("taskId", r.task.ID),
				zap.String("errCode", hdrMeta.ErrInfo.ErrCode),
				zap.String("message", hdrMeta.ErrInfo.Message),
				zap.String("redirectUrl", hdrMeta.ErrInfo.RedirectURL),
			)
			r.fail(hdrMeta.ErrInfo.Message)
			return &downloadError{
				msg:         fmt.Sprintf("%s (code=%s)", hdrMeta.ErrInfo.Message, hdrMeta.ErrInfo.ErrCode),
				errCode:     hdrMeta.ErrInfo.ErrCode,
				redirectURL: hdrMeta.ErrInfo.RedirectURL,
			}
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
			resp.Body.Close()
			_ = os.Remove(tempPath)
			errCode := strconv.Itoa(resp.StatusCode)
			errMsg := fmt.Sprintf("下载失败：该文档需要华为账号登录权限 (HTTP %d，请录入有效 Cookie)", resp.StatusCode)
			if houpCode := ExtractHOUP401ErrorCode(snippet); houpCode != "" {
				errCode = houpCode
				errMsg = MapErrorCodeMessage(houpCode, "", "")
			}
			r.task.ErrorCode = errCode
			_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, "")
			r.fail(errMsg)
			return &downloadError{msg: errMsg, errCode: errCode}
		}

		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			if attempt < maxRetries {
				logger.Warn("单流下载收到瞬态服务错误，准备重试",
					zap.String("taskId", r.task.ID),
					zap.Int("status", resp.StatusCode),
					zap.Int("attempt", attempt+1),
				)
				continue
			}
			errMsg := fmt.Sprintf("HTTP 响应错误: %d", resp.StatusCode)
			r.task.ErrorCode = strconv.Itoa(resp.StatusCode)
			_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, "")
			r.fail(errMsg)
			return &downloadError{msg: errMsg, errCode: r.task.ErrorCode}
		}

		var file *os.File
		var openErr error
		if resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK {
			// 仅对 200/206 响应检查 Content-Type 是否为 HTML 登录页（避免将 404/416 HTML 错误页误报为 401）
			if isHtml, reason := r.checkHTMLResponse(resp, nil, existingBytes == 0); isHtml {
				resp.Body.Close()
				_ = os.Remove(tempPath)
				errMsg := fmt.Sprintf("下载失败：该文档需要华为账号登录权限 (%s，请录入有效 Cookie)", reason)
				r.task.ErrorCode = "401"
				_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, "")
				r.fail(errMsg)
				return &downloadError{msg: errMsg, errCode: "401"}
			}
		}
		if resp.StatusCode == http.StatusPartialContent {
			if hdrMeta.TotalSize > 0 {
				totalBytes = hdrMeta.TotalSize
			} else if resp.ContentLength > 0 {
				totalBytes = existingBytes + resp.ContentLength
			}
			if diskErr := r.checkDiskSpace(filepath.Dir(tempPath), totalBytes-existingBytes); diskErr != nil {
				resp.Body.Close()
				r.task.ErrorCode = "01"
				_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, "")
				r.fail(diskErr.Error())
				return diskErr
			}
			file, openErr = os.OpenFile(tempPath, os.O_WRONLY|os.O_APPEND, 0644)
		} else if resp.StatusCode == http.StatusOK {
			existingBytes = 0
			totalBytes = resp.ContentLength
			if diskErr := r.checkDiskSpace(filepath.Dir(tempPath), totalBytes); diskErr != nil {
				resp.Body.Close()
				r.task.ErrorCode = "01"
				_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, "")
				r.fail(diskErr.Error())
				return diskErr
			}
			file, openErr = os.Create(tempPath)
		} else {
			resp.Body.Close()
			_ = os.Remove(tempPath)
			errMsg := fmt.Sprintf("HTTP 响应错误: %d", resp.StatusCode)
			r.task.ErrorCode = strconv.Itoa(resp.StatusCode)
			_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, "")
			r.fail(errMsg)
			return &downloadError{msg: errMsg, errCode: r.task.ErrorCode}
		}

		if openErr != nil {
			resp.Body.Close()
			r.fail(fmt.Sprintf("打开本地文件失败: %v", openErr))
			return openErr
		}

		r.task.TotalBytes = totalBytes
		r.task.DownloadedBytes = existingBytes

		buf := make([]byte, 64*1024)
		downloadedSoFar = existingBytes
		lastTime := time.Now()
		var bytesSinceLastTime int64
		firstReadOfResp := true
		needRetry := false

		for {
			select {
			case <-r.ctx.Done():
				file.Close()
				resp.Body.Close()
				r.pause()
				return nil
			default:
			}
			if r.cpuMonitor != nil {
				if err := r.cpuMonitor.WaitIfThrottled(r.ctx); err != nil {
					file.Close()
					resp.Body.Close()
					r.pause()
					return nil
				}
			}

			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				if r.rateLimiter != nil {
					if err := r.rateLimiter.Wait(r.ctx, n); err != nil {
						file.Close()
						resp.Body.Close()
						r.pause()
						return nil
					}
				}
				// 对每次响应（含续传响应）的首个数据块均检查是否为 HTML 网页/登录页
				if firstReadOfResp {
					firstReadOfResp = false
					if isHtml, reason := r.checkHTMLResponse(resp, buf[:n], existingBytes == 0); isHtml {
						file.Close()
						resp.Body.Close()
						_ = os.Remove(tempPath)
						errMsg := fmt.Sprintf("下载失败：该文档需要华为账号登录权限 (%s，请录入有效 Cookie)", reason)
						r.task.ErrorCode = "401"
						_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, "")
						r.fail(errMsg)
						return &downloadError{msg: errMsg, errCode: "401"}
					}
				}

				if _, writeErr := file.Write(buf[:n]); writeErr != nil {
					file.Close()
					resp.Body.Close()
					r.task.ErrorCode = "01"
					_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, "")
					r.fail(fmt.Sprintf("写入磁盘失败: %v", writeErr))
					return &downloadError{msg: fmt.Sprintf("写入磁盘失败: %v", writeErr), errCode: "01", cause: writeErr}
				}
				downloadedSoFar += int64(n)
				bytesSinceLastTime += int64(n)
				r.task.DownloadedBytes = downloadedSoFar

				now := time.Now()
				elapsed := now.Sub(lastTime)
				if elapsed >= 500*time.Millisecond {
					rawSpeed := float64(bytesSinceLastTime) / elapsed.Seconds() / 1024.0
					if r.smoother != nil {
						rawSpeed = r.smoother.Add(rawSpeed)
					}
					r.notifyProgress(rawSpeed)
					lastTime = now
					bytesSinceLastTime = 0
				}
			}

			if readErr != nil {
				file.Close()
				resp.Body.Close()
				if readErr == io.EOF {
					// 若已知总大小但提前 EOF，则按瞬态截断重试续传
					if r.task.TotalBytes > 0 && downloadedSoFar < r.task.TotalBytes {
						if attempt < maxRetries {
							logger.Warn("单流下载提前 EOF 截断，准备断点续传重试",
								zap.String("taskId", r.task.ID),
								zap.Int64("got", downloadedSoFar),
								zap.Int64("want", r.task.TotalBytes),
								zap.Int("attempt", attempt+1),
							)
							needRetry = true
							break
						}
						_ = os.Remove(tempPath)
						errMsg := fmt.Sprintf("文件下载不完整: 预期 %d 字节, 实际获得 %d 字节", r.task.TotalBytes, downloadedSoFar)
						r.task.ErrorCode = "99"
						_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, "")
						r.fail(errMsg)
						return &downloadError{msg: errMsg, errCode: "99", transportErr: true}
					}
					break
				}
				if r.ctx.Err() != nil {
					r.pause()
					return nil
				}
				if attempt < maxRetries {
					logger.Warn("单流下载读取中断，准备断点续传重试",
						zap.String("taskId", r.task.ID),
						zap.Int("attempt", attempt+1),
						zap.Error(readErr),
					)
					needRetry = true
					break
				}
				r.task.ErrorCode = "99"
				_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, "", r.task.SHA256, "")
				r.fail(fmt.Sprintf("下载中断: %v", readErr))
				return &downloadError{msg: fmt.Sprintf("下载中断: %v", readErr), errCode: "99", transportErr: true, cause: readErr}
			}
		}

		if !needRetry {
			break
		}
	}

	// 退出读取循环后强制断言长度一致性与有效性
	if downloadedSoFar <= 0 {
		_ = os.Remove(tempPath)
		errMsg := "下载失败：获得文件大小为 0 字节，可能需要登录权限或直链已失效"
		r.fail(errMsg)
		return &downloadError{msg: errMsg}
	}

	if r.task.TotalBytes > 0 && downloadedSoFar != r.task.TotalBytes {
		_ = os.Remove(tempPath)
		errMsg := fmt.Sprintf("文件下载不完整: 预期 %d 字节, 实际获得 %d 字节", r.task.TotalBytes, downloadedSoFar)
		r.fail(errMsg)
		return &downloadError{msg: errMsg, errCode: "99", transportErr: true}
	}
	if totalBytes <= 0 {
		totalBytes = downloadedSoFar
		r.task.TotalBytes = downloadedSoFar
	}

	// 流式校验 SHA-256（若响应头包含官方 SHA256）；校验失败立即清理 .tmp 与 .info 避免 Resume 死循环
	if expectedSHA := strings.TrimSpace(r.task.SHA256); expectedSHA != "" {
		r.task.VerifyStatus = "verifying"
		r.notifyProgress(0)
		actualSHA, ok, vErr := verifyFileSHA256(tempPath, expectedSHA)
		if vErr != nil || !ok {
			_ = os.Remove(tempPath)
			RemoveChunkState(tempPath)
			r.task.DownloadedBytes = 0
			r.task.VerifyStatus = "failed"
			r.task.ErrorCode = "SHA256_MISMATCH"
			_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, r.task.RedirectURL, actualSHA, "failed")
			r.fail(fmt.Sprintf("文件 SHA-256 校验失败: 预期 %s, 实际 %s", expectedSHA, actualSHA))
			return &downloadError{msg: "SHA-256 校验失败", errCode: "SHA256_MISMATCH"}
		}
		r.task.SHA256 = actualSHA
		r.task.VerifyStatus = "verified"
		_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, "", "", actualSHA, "verified")
		logger.Info("文件 SHA-256 完整性校验通过", zap.String("taskId", r.task.ID), zap.String("sha256", actualSHA))
	}

	// 若响应头提供合法 Content-Disposition 文件名且原任务无扩展名或为 URL_*，自动采纳
	if adoptedHdrName != "" {
		finalPath = r.adoptFileNameForFinalPath(finalPath, adoptedHdrName)
	}

	// 重命名为正式文件
	_ = os.Remove(finalPath)
	if err := os.Rename(tempPath, finalPath); err != nil {
		r.fail(fmt.Sprintf("重命名文件失败: %v", err))
		return err
	}

	// 完成处理
	r.task.Status = int(StatusCompleted)
	r.task.Progress = 100.0
	r.task.SpeedKBps = 0
	r.repo.UpdateDownloadTaskProgress(r.task.ID, totalBytes, totalBytes, 100.0, 0, int(StatusCompleted), "", finalPath, r.task.FileName)
	r.repo.UpdateDocDownloaded(r.task.DocNID, 1, finalPath)
	r.maybeAutoVerify(downloadURL, finalPath)
	r.maybeAutoExtract(finalPath)

	r.notifyProgress(0)
	logger.Info("文档下载完成",
		zap.String("docName", r.task.DocName),
		zap.String("savePath", finalPath),
		zap.Int64("bytes", totalBytes),
	)
	return nil
}

func (r *DownloadTaskRunner) downloadSidecarWithRetry(sigURL, sigPath string) error {
	maxRetries := r.effectiveMaxRetries()
	if maxRetries < 3 {
		maxRetries = 3
	}
	backoff := 500 * time.Millisecond
	if r.retryBackoff > 0 && r.retryBackoff < backoff {
		backoff = r.retryBackoff
	}
	client, _ := newDownloadHttpClientWithTraceTLSReapply(30*time.Second, 4, r.tlsConfigForURL(sigURL), r.applyHeaders)
	var lastErr error
	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			if err := sleepWithContext(r.ctx, backoff); err != nil {
				return err
			}
		}
		req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, sigURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		r.applyHeaders(req)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		resp.Body.Close()
		if readErr != nil || len(data) == 0 {
			lastErr = fmt.Errorf("签名文件为空或读取失败: %v", readErr)
			continue
		}
		if wErr := os.WriteFile(sigPath, data, 0644); wErr != nil {
			_ = os.Remove(sigPath)
			lastErr = wErr
			continue
		}
		return nil
	}
	_ = os.Remove(sigPath)
	return fmt.Errorf("下载签名文件失败: %v", lastErr)
}

// maybeAutoVerify 对齐 ICSLite VerifyFileDownloadThread：sw/houp 软件下载完成后自动拉取 .p7s/.asc 边车并执行验签
func (r *DownloadTaskRunner) maybeAutoVerify(downloadURL, finalPath string) {
	if r.verifier == nil {
		return
	}
	// 签名文件自身（URL 路径或落盘文件名以 .asc/.p7s 结尾）跳过二次验签，对齐 ProcessorChain.java:43-47
	if hasSignatureExtension(finalPath) {
		return
	}
	if parsed, pErr := url.Parse(strings.TrimSpace(downloadURL)); pErr == nil && hasSignatureExtension(parsed.Path) {
		return
	}
	src := strings.ToLower(strings.TrimSpace(r.task.SourceType))
	if src == "" {
		src = ClassifyDownloadSource(downloadURL, "")
	}
	if src != "sw" && src != "houp" {
		return
	}
	pgpURL, cmsURL := DeriveSignatureURLs(downloadURL)
	if pgpURL == "" && cmsURL == "" {
		return
	}

	r.task.VerifyStatus = "verifying"
	r.notifyProgress(0)

	// 对齐 DownloadFileServiceHandler.java:174-183：重新拉取前先清理旧签名文件，清理失败报 20003
	for _, staleSig := range []string{finalPath + ".p7s", finalPath + ".asc"} {
		if _, sErr := os.Stat(staleSig); sErr == nil {
			if rmErr := os.Remove(staleSig); rmErr != nil && !os.IsNotExist(rmErr) {
				r.task.VerifyStatus = "failed"
				r.task.ErrorCode = verify.ErrCodeSigDelete
				_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, r.task.RedirectURL, r.task.SHA256, "failed")
				logger.Warn("清理旧签名文件失败", zap.String("taskId", r.task.ID), zap.String("sigPath", staleSig), zap.Error(rmErr))
				return
			}
		}
	}

	// 优先拉取 CMS (.p7s)，若不可用回退拉取 OpenPGP (.asc)；全部失败报 20004
	var sigPath string
	if cmsURL != "" {
		cand := finalPath + ".p7s"
		if err := r.downloadSidecarWithRetry(cmsURL, cand); err == nil {
			sigPath = cand
		}
	}
	if sigPath == "" && pgpURL != "" {
		cand := finalPath + ".asc"
		if err := r.downloadSidecarWithRetry(pgpURL, cand); err == nil {
			sigPath = cand
		}
	}

	if sigPath == "" {
		r.task.VerifyStatus = "failed"
		r.task.ErrorCode = verify.ErrCodeSigDownload
		_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, r.task.RedirectURL, r.task.SHA256, "failed")
		logger.Warn("下载完成后自动获取签名文件失败", zap.String("taskId", r.task.ID), zap.String("errorCode", r.task.ErrorCode))
		return
	}

	res := r.verifier.VerifyFile(finalPath, sigPath)
	if res.Valid {
		r.task.VerifyStatus = "verified"
		r.task.ErrorCode = ""
		_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, "", r.task.RedirectURL, r.task.SHA256, "verified")
		logger.Info("下载后自动数字签名校验通过", zap.String("taskId", r.task.ID), zap.String("format", res.Format), zap.String("signer", res.Signer))
		return
	}
	r.task.VerifyStatus = "failed"
	r.task.ErrorCode = res.ErrorCode
	if r.task.ErrorCode == "" {
		r.task.ErrorCode = verify.ErrCodeSigInvalid
	}
	_ = r.repo.UpdateDownloadTaskDiagnostics(r.task.ID, r.task.ErrorCode, r.task.RedirectURL, r.task.SHA256, "failed")
	logger.Warn("下载后自动数字签名校验未通过",
		zap.String("taskId", r.task.ID),
		zap.String("errorCode", r.task.ErrorCode),
		zap.String("message", res.Message),
	)
}

func (r *DownloadTaskRunner) maybeAutoExtract(finalPath string) {
	cfg := config.GetConfig()
	ext := strings.ToLower(filepath.Ext(finalPath))

	// 对齐 ICSLite DownloadFileServiceHandler.java:344-396：当任务显式携带 PlacePath 时仅执行定向提取，失败时绝不回退全量解压
	if placePath := strings.TrimSpace(r.task.PlacePath); placePath != "" && ext == ".zip" {
		extracted, err := ExtractZipExpectFile(finalPath, filepath.Dir(finalPath), placePath)
		if err != nil {
			logger.Warn("按 PlacePath 定向解压目标文件失败（按 ICSLite 语义中止，不回退全量解压）",
				zap.String("path", finalPath),
				zap.String("placePath", placePath),
				zap.Error(err),
			)
			return
		}
		r.task.UnzipPath = extracted
		_ = r.repo.UpdateDownloadTaskUnzipPath(r.task.ID, extracted)
		if !cfg.RemainOriginZip {
			_ = os.Remove(finalPath)
		}
		logger.Info("按 PlacePath 定向解压完成", zap.String("extracted", extracted))
		if r.onExtractComplete != nil {
			r.onExtractComplete(filepath.Dir(finalPath))
		}
		return
	}

	if !cfg.AutoExtractZip {
		return
	}
	if ext != ".zip" && ext != ".hdx" && ext != ".hwics" {
		return
	}
	unzipDir := strings.TrimSuffix(finalPath, filepath.Ext(finalPath))
	if err := ExtractZipSafe(finalPath, unzipDir); err != nil {
		logger.Warn("下载后自动解压失败", zap.String("path", finalPath), zap.Error(err))
		return
	}
	r.task.UnzipPath = unzipDir
	_ = r.repo.UpdateDownloadTaskUnzipPath(r.task.ID, unzipDir)
	if !cfg.RemainOriginZip && ext == ".zip" {
		_ = os.Remove(finalPath)
	}
	logger.Info("下载后自动解压完成", zap.String("unzipDir", unzipDir))
	if r.onExtractComplete != nil {
		r.onExtractComplete(filepath.Dir(finalPath))
	}
}

func (r *DownloadTaskRunner) notifyProgress(speedKBps float64) {
	if r.suppressEvents.Load() {
		return
	}
	var progress float64
	var speedStr string

	if r.task.Status == int(StatusCompleted) {
		progress = 100.0
		speedKBps = 0
		speedStr = ""
		r.task.DownloadedBytes = r.task.TotalBytes
	} else if r.task.Status == int(StatusFailed) || r.task.Status == int(StatusPaused) {
		if r.task.TotalBytes > 0 {
			progress = float64(r.task.DownloadedBytes) / float64(r.task.TotalBytes) * 100.0
		}
		speedKBps = 0
		speedStr = ""
	} else if r.task.TotalBytes > 0 {
		progress = float64(r.task.DownloadedBytes) / float64(r.task.TotalBytes) * 100.0
		if progress > 99.9 {
			progress = 99.9 // 未完成落盘校验前最高展示 99.9%，杜绝提前假死
		}
		if speedKBps > 1024 {
			speedStr = fmt.Sprintf("%.2f MB/s", speedKBps/1024.0)
		} else {
			speedStr = fmt.Sprintf("%.1f KB/s", speedKBps)
		}
	} else {
		if speedKBps > 1024 {
			speedStr = fmt.Sprintf("%.2f MB/s", speedKBps/1024.0)
		} else {
			speedStr = fmt.Sprintf("%.1f KB/s", speedKBps)
		}
	}

	r.task.Progress = progress
	r.task.SpeedKBps = speedKBps

	// 存库
	r.repo.UpdateDownloadTaskProgress(r.task.ID, r.task.DownloadedBytes, r.task.TotalBytes, progress, speedKBps, r.task.Status, r.task.ErrorMsg, r.task.SavePath, r.task.FileName)

	if r.onProgress != nil {
		r.onProgress(ProgressEvent{
			TaskID:          r.task.ID,
			DocNID:          r.task.DocNID,
			DocName:         r.task.DocName,
			FileName:        r.task.FileName,
			SavePath:        r.task.SavePath,
			TotalBytes:      r.task.TotalBytes,
			DownloadedBytes: r.task.DownloadedBytes,
			Progress:        progress,
			SpeedKBps:       speedKBps,
			SpeedStr:        speedStr,
			Status:          TaskStatus(r.task.Status),
			StatusStr:       TaskStatus(r.task.Status).String(),
			ErrorMsg:        r.task.ErrorMsg,
			ErrorCode:       r.task.ErrorCode,
			RedirectURL:     r.task.RedirectURL,
			SHA256:          r.task.SHA256,
			VerifyStatus:    r.task.VerifyStatus,
		})
	}
}

func (r *DownloadTaskRunner) fail(msg string) {
	r.task.Status = int(StatusFailed)
	r.task.ErrorMsg = msg
	logger.Error("❌ 文档下载失败",
		zap.String("taskId", r.task.ID),
		zap.String("docNid", r.task.DocNID),
		zap.String("docName", r.task.DocName),
		zap.String("error", msg),
	)
	r.notifyProgress(0)
}

func (r *DownloadTaskRunner) pause() {
	r.task.Status = int(StatusPaused)
	r.notifyProgress(0)
}

// sanitizeFileName 安全清洗文件名 (先截取文件名 Base 消除路径穿越，再过滤非法字符及 Windows 系统保留设备名)
func sanitizeFileName(name string) string {
	// 1. 先截取纯文件名，彻底消除 ../ 和绝对路径穿越
	name = filepath.Base(filepath.Clean(name))

	// 2. 替换文件名中的非法字符
	invalid := []string{"/", "\\", ":", "*", "?", "\"", "<", ">", "|", "\r", "\n", "\t"}
	result := name
	for _, char := range invalid {
		result = strings.ReplaceAll(result, char, "_")
	}
	result = strings.TrimSpace(result)
	result = strings.Trim(result, ".")

	if result == "" || result == "." || result == ".." {
		result = fmt.Sprintf("doc_%d", time.Now().Unix())
	}

	// 3. 过滤 Windows 系统保留设备名
	upper := strings.ToUpper(result)
	reserved := []string{"CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9"}
	for _, res := range reserved {
		if upper == res || strings.HasPrefix(upper, res+".") {
			result = "_" + result
			break
		}
	}
	return result
}

// isFileCorruptedOrAuthHtml 检查文件是否为登录重定向生成的伪 HTML 页面或 0 字节损坏文件
func isFileCorruptedOrAuthHtml(filePath string) (bool, string) {
	fi, err := os.Stat(filePath)
	if err != nil {
		return true, "无法读取文件状态"
	}
	if fi.Size() == 0 {
		return true, "文件大小为 0 字节"
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	if ext != ".html" && ext != ".htm" {
		if fi.Size() < 500*1024 {
			f, err := os.Open(filePath)
			if err != nil {
				return false, ""
			}
			defer f.Close()
			buf := make([]byte, 512)
			n, _ := f.Read(buf)
			if n > 0 {
				content := strings.ToLower(string(buf[:n]))
				if strings.Contains(content, "<!doctype html") ||
					strings.Contains(content, "<html") ||
					strings.Contains(content, "uniportal") ||
					strings.Contains(content, "login") ||
					strings.Contains(content, "<head>") {
					return true, "文件内容为 HTML 登录或重定向网页"
				}
			}
		}
	}
	return false, ""
}
