package downloader

import (
	"crypto/sha1"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/config"
	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
)

type DownloadManager struct {
	repo              *store.Repository
	docCrawler        *crawler.DocCrawler
	authProvider      crawler.AuthProvider
	tlsConfigProvider func(host string) *tls.Config
	rateLimiter       *RateLimiter
	cpuMonitor        *CPUMonitor
	onExtractComplete func(dir string)
	runners           map[string]*DownloadTaskRunner
	queuedSet         map[string]bool
	taskQueue         chan string // taskId 队列
	mu                sync.Mutex
	listeners         []func(event ProgressEvent)
	listenerMu        sync.RWMutex
	stopChan          chan struct{}
	stopOnce          sync.Once
}

func NewDownloadManager(repo *store.Repository, docCrawler *crawler.DocCrawler) *DownloadManager {
	cfg := config.GetConfig()
	cpuMon := NewCPUMonitor(cfg.EnableCPUThrottle)
	cpuMon.Start()
	dm := &DownloadManager{
		repo:        repo,
		docCrawler:  docCrawler,
		rateLimiter: NewRateLimiter(cfg.RateLimitKBps),
		cpuMonitor:  cpuMon,
		runners:     make(map[string]*DownloadTaskRunner),
		queuedSet:   make(map[string]bool),
		taskQueue:   make(chan string, 2000),
		stopChan:    make(chan struct{}),
	}
	logger.SafeGo("download-worker-loop", dm.workerLoop)
	return dm
}

// SetAuthProvider 绑定动态 OAuth2 SSO 认证提供者
func (dm *DownloadManager) SetAuthProvider(p crawler.AuthProvider) {
	dm.mu.Lock()
	dm.authProvider = p
	dm.mu.Unlock()
}

// SetTLSConfigProvider 注入按域名动态获取 TLS 配置的回调（如 HOUP mTLS 客户端证书）
func (dm *DownloadManager) SetTLSConfigProvider(fn func(host string) *tls.Config) {
	dm.mu.Lock()
	dm.tlsConfigProvider = fn
	dm.mu.Unlock()
}

// SetRateLimitKBps 动态设置全局下载限速（KB/s，0 不限速）
func (dm *DownloadManager) SetRateLimitKBps(kbps int) {
	if dm.rateLimiter != nil {
		dm.rateLimiter.SetLimitKBps(kbps)
	}
}

// SetCPUThrottleEnabled 动态开关 CPU 退避保护
func (dm *DownloadManager) SetCPUThrottleEnabled(enabled bool) {
	if dm.cpuMonitor != nil {
		dm.cpuMonitor.SetEnabled(enabled)
	}
}

// SetOnExtractComplete 设置解压完成后回调（用于自动触发本地扫描入库）
func (dm *DownloadManager) SetOnExtractComplete(fn func(dir string)) {
	dm.mu.Lock()
	dm.onExtractComplete = fn
	dm.mu.Unlock()
}

// Subscribe 订阅下载进度事件
func (dm *DownloadManager) Subscribe(listener func(event ProgressEvent)) {
	dm.listenerMu.Lock()
	defer dm.listenerMu.Unlock()
	dm.listeners = append(dm.listeners, listener)
}

func (dm *DownloadManager) broadcast(event ProgressEvent) {
	dm.listenerMu.RLock()
	defer dm.listenerMu.RUnlock()
	for _, l := range dm.listeners {
		l(event)
	}
}

// AddTask 添加文档下载任务 (排队去重与无锁通道投递)
func (dm *DownloadManager) AddTask(doc *store.Document) (*store.DownloadTask, error) {
	dm.mu.Lock()
	taskID := fmt.Sprintf("TASK-%s", doc.NID)

	if dm.queuedSet[taskID] {
		dm.mu.Unlock()
		return dm.repo.GetDownloadTaskByID(taskID)
	}

	if runner, exists := dm.runners[taskID]; exists {
		if runner.task.Status == int(StatusDownloading) || runner.task.Status == int(StatusQueued) {
			dm.mu.Unlock()
			return runner.task, nil
		}
	}

	task := &store.DownloadTask{
		ID:              taskID,
		DocNID:          doc.NID,
		DocName:         doc.Name,
		DocType:         doc.DocType,
		FileName:        doc.FileName,
		DownloadURL:     doc.DownloadURL,
		SourceType:      ClassifyDownloadSource(doc.DownloadURL, doc.PartNo),
		PlacePath:       doc.PlacePath,
		TotalBytes:      doc.FileSizeBytes,
		DownloadedBytes: 0,
		Status:          int(StatusQueued),
		Progress:        0,
		SpeedKBps:       0,
		CreatedAt:       time.Now(),
		UpdatedAt:       time.Now(),
	}

	if err := dm.repo.CreateDownloadTask(task); err != nil {
		dm.mu.Unlock()
		logger.Error("保存下载任务记录失败", zap.String("taskId", taskID), zap.Error(err))
		return nil, err
	}

	dm.queuedSet[taskID] = true
	dm.mu.Unlock()

	// 【关键修复】：通道发送移到互斥锁外，防止任务队列阻塞时锁住整个 DownloadManager
	select {
	case dm.taskQueue <- taskID:
	default:
		logger.Warn("下载队列已满，将在后台异步等待排队", zap.String("taskId", taskID))
		logger.SafeGo("async-enqueue-"+taskID, func() {
			dm.taskQueue <- taskID
		})
	}

	logger.Info("添加下载任务到队列",
		zap.String("taskId", taskID),
		zap.String("docName", doc.Name),
		zap.String("docType", doc.DocType),
	)
	return task, nil
}

// BatchAddTasks 批量添加下载任务
func (dm *DownloadManager) BatchAddTasks(docs []store.Document) ([]*store.DownloadTask, error) {
	logger.Info("批量添加下载任务", zap.Int("count", len(docs)))
	var tasks []*store.DownloadTask
	for _, d := range docs {
		t, err := dm.AddTask(&d)
		if err == nil && t != nil {
			tasks = append(tasks, t)
		}
	}
	logger.Info("批量添加下载任务完成", zap.Int("enqueued", len(tasks)))
	return tasks, nil
}

// PauseTask 暂停任务
func (dm *DownloadManager) PauseTask(taskID string) {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	delete(dm.queuedSet, taskID)
	if runner, exists := dm.runners[taskID]; exists {
		runner.Cancel()
		delete(dm.runners, taskID)
		logger.Info("下载任务已暂停", zap.String("taskId", taskID))
	}
}

// ResumeTask 继续任务
func (dm *DownloadManager) ResumeTask(taskID string) error {
	task, err := dm.repo.GetDownloadTaskByID(taskID)
	if err != nil {
		logger.Error("恢复下载任务失败: 未找到任务", zap.String("taskId", taskID), zap.Error(err))
		return err
	}

	dm.mu.Lock()
	if dm.queuedSet[taskID] {
		dm.mu.Unlock()
		return nil
	}
	task.Status = int(StatusQueued)
	dm.repo.CreateDownloadTask(task)
	dm.queuedSet[taskID] = true
	dm.mu.Unlock()

	select {
	case dm.taskQueue <- taskID:
	default:
		logger.SafeGo("async-enqueue-"+taskID, func() {
			dm.taskQueue <- taskID
		})
	}
	logger.Info("下载任务已恢复排队", zap.String("taskId", taskID))
	return nil
}

// AddDirectURLTask 添加浏览器接管或软件直链下载任务
func (dm *DownloadManager) AddDirectURLTask(fileName, downloadURL, downloadDir, sourceType string) (*store.DownloadTask, error) {
	cleanURL := strings.TrimSpace(downloadURL)
	if cleanURL == "" {
		return nil, fmt.Errorf("downloadUrl 不能为空")
	}
	sum := sha1.Sum([]byte(cleanURL + "|" + fileName))
	shortHash := strings.ToUpper(hex.EncodeToString(sum[:6]))
	nid := "URL_" + shortHash
	taskID := "TASK-" + nid

	if sourceType == "" {
		sourceType = ClassifyDownloadSource(cleanURL, "")
	}
	docType := strings.ToUpper(strings.TrimPrefix(filepath.Ext(fileName), "."))
	if docType == "" {
		docType = strings.ToUpper(sourceType)
	}

	dm.mu.Lock()
	if dm.queuedSet[taskID] {
		dm.mu.Unlock()
		return dm.repo.GetDownloadTaskByID(taskID)
	}
	task := &store.DownloadTask{
		ID:            taskID,
		DocNID:        nid,
		DocName:       fileName,
		DocType:       docType,
		FileName:      fileName,
		DownloadURL:   cleanURL,
		DownloadDir:   strings.TrimSpace(downloadDir),
		SourceType:    sourceType,
		Status:        int(StatusQueued),
		DeletedAtSoft: nil,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}
	if task.DocName == "" {
		task.DocName = nid
	}
	if err := dm.repo.CreateDownloadTask(task); err != nil {
		dm.mu.Unlock()
		return nil, err
	}
	dm.queuedSet[taskID] = true
	dm.mu.Unlock()

	select {
	case dm.taskQueue <- taskID:
	default:
		logger.SafeGo("async-enqueue-"+taskID, func() {
			dm.taskQueue <- taskID
		})
	}
	logger.Info("已入队直链下载任务", zap.String("taskId", taskID), zap.String("fileName", fileName), zap.String("sourceType", sourceType))
	return task, nil
}

// HasDuplicateTask 检查是否已有同名或同直链的活跃/已完成任务
func (dm *DownloadManager) HasDuplicateTask(fileName, downloadURL string) bool {
	t, err := dm.repo.FindDuplicateDownloadTask(fileName, downloadURL)
	return err == nil && t != nil
}

// CancelTask 取消并删除下载任务
func (dm *DownloadManager) CancelTask(taskID string) {
	dm.PauseTask(taskID)
	_ = dm.repo.DeleteDownloadTask(taskID)
	logger.Info("下载任务已移除", zap.String("taskId", taskID))
}

// SoftDeleteTask 暂停并将任务移入回收站
func (dm *DownloadManager) SoftDeleteTask(taskID string) error {
	dm.PauseTask(taskID)
	return dm.repo.SoftDeleteDownloadTask(taskID)
}

// RestoreTask 从回收站恢复任务
func (dm *DownloadManager) RestoreTask(taskID string) error {
	return dm.repo.RestoreDownloadTask(taskID)
}

// PermanentDeleteTask 永久删除任务（可选删除本地文件）
func (dm *DownloadManager) PermanentDeleteTask(taskID string, deleteLocalFile bool) error {
	dm.PauseTask(taskID)
	if deleteLocalFile {
		if t, err := dm.repo.GetDownloadTaskByID(taskID); err == nil && t != nil && t.SavePath != "" {
			cfg := config.GetConfig()
			cleanBase := filepath.Clean(cfg.DownloadDir)
			cleanTarget := filepath.Clean(t.SavePath)
			if rel, rErr := filepath.Rel(cleanBase, cleanTarget); rErr == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
				_ = os.Remove(cleanTarget)
				_ = os.Remove(cleanTarget + ".tmp")
				RemoveChunkState(cleanTarget + ".tmp")
			}
		}
	}
	return dm.repo.PermanentDeleteDownloadTask(taskID)
}

// ClearTaskRecords 一键清除下载队列记录（仅删除数据库记录并停止受影响的活跃任务，绝不删除任何本地文件）
func (dm *DownloadManager) ClearTaskRecords(scope string) (int64, error) {
	normScope := strings.ToLower(strings.TrimSpace(scope))
	if normScope == "" {
		normScope = "all"
	}
	switch normScope {
	case "all", "completed", "failed", "pending", "downloading", "trash":
	default:
		return 0, fmt.Errorf("不支持的清除范围: %s", scope)
	}

	dm.mu.Lock()
	deletedIDs, affected, err := dm.repo.ClearDownloadTasks(normScope)
	if err != nil {
		dm.mu.Unlock()
		return 0, err
	}
	cancelledRunners := 0
	for _, tid := range deletedIDs {
		delete(dm.queuedSet, tid)
		if runner, exists := dm.runners[tid]; exists {
			runner.CancelSilent()
			delete(dm.runners, tid)
			cancelledRunners++
		}
	}
	dm.mu.Unlock()

	logger.Info("下载任务队列一键清除完成（仅删除记录，未删除本地文件）",
		zap.String("scope", normScope),
		zap.Int64("clearedRecords", affected),
		zap.Int("cancelledActiveRunners", cancelledRunners),
		zap.Bool("deleteLocalFiles", false),
	)
	return affected, nil
}

func (dm *DownloadManager) workerLoop() {
	cfg := config.GetConfig()
	maxWorkers := 3
	if cfg.MaxConcurrent > 0 {
		maxWorkers = cfg.MaxConcurrent
	}
	sem := make(chan struct{}, maxWorkers)
	logger.Info("下载管理器工作池启动", zap.Int("maxWorkers", maxWorkers))

	for {
		select {
		case <-dm.stopChan:
			logger.Info("下载管理器工作池停止")
			return
		case taskID := <-dm.taskQueue:
			sem <- struct{}{}
			logger.SafeGo("task-worker-"+taskID, func() {
				defer func() { <-sem }()
				dm.executeTask(taskID)
			})
		}
	}
}

func (dm *DownloadManager) executeTask(taskID string) {
	logger.Debug("开始调度执行下载任务", zap.String("taskId", taskID))
	task, err := dm.repo.GetDownloadTaskByID(taskID)
	if err != nil || task == nil {
		logger.Warn("任务未找到，跳过执行", zap.String("taskId", taskID))
		dm.mu.Lock()
		delete(dm.queuedSet, taskID)
		dm.mu.Unlock()
		return
	}

	cfg := config.GetConfig()
	downloadDir := cfg.DownloadDir

	runner := NewTaskRunner(task, dm.repo, dm.docCrawler, downloadDir, func(event ProgressEvent) {
		dm.broadcast(event)
	})
	dm.mu.Lock()
	runner.SetRuntimeExtras(dm.authProvider, dm.rateLimiter, dm.cpuMonitor, dm.onExtractComplete)
	runner.SetTLSConfigProvider(dm.tlsConfigProvider)
	delete(dm.queuedSet, taskID)
	dm.runners[taskID] = runner
	dm.mu.Unlock()

	startTime := time.Now()
	_ = runner.Run()
	logger.Debug("下载任务执行结束", zap.String("taskId", taskID), zap.Duration("elapsed", time.Since(startTime)))

	dm.mu.Lock()
	delete(dm.runners, taskID)
	dm.mu.Unlock()
}

// StopAll 优雅终止所有正在运行的下载任务
func (dm *DownloadManager) StopAll() {
	dm.stopOnce.Do(func() {
		close(dm.stopChan)
	})
	if dm.cpuMonitor != nil {
		dm.cpuMonitor.Stop()
	}
	dm.mu.Lock()
	defer dm.mu.Unlock()
	for tid, runner := range dm.runners {
		runner.Cancel()
		logger.Info("退出系统: 已终止下载任务", zap.String("taskId", tid))
	}
	dm.runners = make(map[string]*DownloadTaskRunner)
	dm.queuedSet = make(map[string]bool)
}
