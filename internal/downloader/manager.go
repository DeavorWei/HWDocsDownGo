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
	"hwdocsdown/internal/verify"
)

const defaultMaxConcurrentDownloads = 5

type queuedTask struct {
	id  string
	gen uint64
}

type DownloadManager struct {
	repo              *store.Repository
	docCrawler        *crawler.DocCrawler
	authProvider      crawler.AuthProvider
	tlsConfigProvider func(host string) *tls.Config
	verifier          *verify.Verifier
	rateLimiter       *RateLimiter
	cpuMonitor        *CPUMonitor
	onExtractComplete func(dir string)
	runners           map[string]*DownloadTaskRunner
	queuedGen         map[string]uint64
	pendingRequeue    map[string]bool
	nextGen           uint64
	taskQueue         chan queuedTask // 带代次令牌的 taskId 队列，防止暂停/软删后旧队列项重复触发
	mu                sync.Mutex
	slotMu            sync.Mutex
	slotCond          *sync.Cond
	maxWorkers        int
	activeWorkers     int
	listeners         []func(event ProgressEvent)
	listenerMu        sync.RWMutex
	stopChan          chan struct{}
	stopOnce          sync.Once
}

func NewDownloadManager(repo *store.Repository, docCrawler *crawler.DocCrawler) *DownloadManager {
	cfg := config.GetConfig()
	cpuMon := NewCPUMonitor(cfg.EnableCPUThrottle)
	cpuMon.Start()
	maxWorkers := defaultMaxConcurrentDownloads
	if cfg.MaxConcurrent > 0 {
		maxWorkers = cfg.MaxConcurrent
	}
	dm := &DownloadManager{
		repo:           repo,
		docCrawler:     docCrawler,
		rateLimiter:    NewRateLimiter(cfg.RateLimitKBps),
		cpuMonitor:     cpuMon,
		runners:        make(map[string]*DownloadTaskRunner),
		queuedGen:      make(map[string]uint64),
		pendingRequeue: make(map[string]bool),
		taskQueue:      make(chan queuedTask, 2000),
		maxWorkers:     maxWorkers,
		stopChan:       make(chan struct{}),
	}
	dm.slotCond = sync.NewCond(&dm.slotMu)
	logger.SafeGo("download-worker-loop", dm.workerLoop)
	return dm
}

// SetVerifier 注入数字签名验签器（供下载完成后对 sw/houp 文件自动拉取 .p7s/.asc 并校验）
func (dm *DownloadManager) SetVerifier(v *verify.Verifier) {
	dm.mu.Lock()
	dm.verifier = v
	dm.mu.Unlock()
}

// SetMaxConcurrent 动态热更新最大并发下载任务数（无需重启生效）
func (dm *DownloadManager) SetMaxConcurrent(n int) {
	if n <= 0 {
		return
	}
	if n > 32 {
		n = 32
	}
	dm.slotMu.Lock()
	dm.maxWorkers = n
	dm.slotCond.Broadcast()
	dm.slotMu.Unlock()
	logger.Info("下载管理器最大并发数已热更新", zap.Int("maxWorkers", n))
}

func (dm *DownloadManager) MaxConcurrent() int {
	dm.slotMu.Lock()
	defer dm.slotMu.Unlock()
	return dm.maxWorkers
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
	logger.Info("下载管理器全局限速已热更新", zap.Int("rateLimitKBps", kbps))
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

func (dm *DownloadManager) isStopped() bool {
	select {
	case <-dm.stopChan:
		return true
	default:
		return false
	}
}

func (dm *DownloadManager) enqueueToken(item queuedTask) {
	select {
	case <-dm.stopChan:
		return
	case dm.taskQueue <- item:
	default:
		logger.Warn("下载队列已满，将在后台异步等待排队", zap.String("taskId", item.id))
		logger.SafeGo("async-enqueue-"+item.id, func() {
			select {
			case <-dm.stopChan:
				logger.Debug("下载管理器已停止，放弃异步排队", zap.String("taskId", item.id))
			case dm.taskQueue <- item:
			}
		})
	}
}

// AddTask 添加文档下载任务 (排队去重与无锁通道投递)
func (dm *DownloadManager) AddTask(doc *store.Document) (*store.DownloadTask, error) {
	dm.mu.Lock()
	taskID := fmt.Sprintf("TASK-%s", doc.NID)

	if _, queued := dm.queuedGen[taskID]; queued {
		dm.mu.Unlock()
		existing, err := dm.repo.GetDownloadTaskByID(taskID)
		if err != nil {
			logger.Error("读取已排队下载任务失败", zap.String("taskId", taskID), zap.Error(err))
		}
		return existing, err
	}

	if runner, exists := dm.runners[taskID]; exists {
		if runner.task.Status == int(StatusDownloading) || runner.task.Status == int(StatusQueued) {
			dm.mu.Unlock()
			return runner.task, nil
		}
		// 旧 runner 正在退出收尾：落盘为 Queued 并登记 pendingRequeue，待旧 runner 完全退场后再自动入队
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
			logger.Error("旧任务退场重排队时保存下载任务记录失败", zap.String("taskId", taskID), zap.Error(err))
			return nil, err
		}
		dm.pendingRequeue[taskID] = true
		dm.mu.Unlock()
		return task, nil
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

	dm.nextGen++
	gen := dm.nextGen
	dm.queuedGen[taskID] = gen
	dm.mu.Unlock()

	// 【关键修复】：通道发送移到互斥锁外，防止任务队列阻塞时锁住整个 DownloadManager
	dm.enqueueToken(queuedTask{id: taskID, gen: gen})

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
	failed := 0
	for _, d := range docs {
		t, err := dm.AddTask(&d)
		if err == nil && t != nil {
			tasks = append(tasks, t)
		} else if err != nil {
			failed++
			logger.Warn("批量添加下载任务失败: 单条任务入队失败",
				zap.String("docNid", d.NID),
				zap.String("docName", d.Name),
				zap.Error(err),
			)
		}
	}
	logger.Info("批量添加下载任务完成", zap.Int("requested", len(docs)), zap.Int("enqueued", len(tasks)), zap.Int("failed", failed))
	return tasks, nil
}

// PauseTask 暂停任务并作废队列中尚未执行的旧代次令牌；活跃 runner 仅触发 Cancel，由 executeTask 退出时清理，防止并发双跑
func (dm *DownloadManager) PauseTask(taskID string) {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	delete(dm.queuedGen, taskID)
	delete(dm.pendingRequeue, taskID)
	if runner, exists := dm.runners[taskID]; exists {
		runner.Cancel()
		logger.Info("下载任务已触发暂停", zap.String("taskId", taskID))
	} else {
		// 若任务尚未被 worker 取走，更新数据库状态为 Paused，防止陈旧队列项执行
		task, err := dm.repo.GetDownloadTaskByID(taskID)
		if err != nil {
			logger.Warn("暂停任务时读取下载任务记录失败", zap.String("taskId", taskID), zap.Error(err))
		} else if task == nil {
			logger.Warn("暂停任务时未找到下载任务记录", zap.String("taskId", taskID))
		} else if task.Status == int(StatusQueued) {
			if wErr := dm.repo.UpdateDownloadTaskProgress(taskID, task.DownloadedBytes, task.TotalBytes, task.Progress, 0, int(StatusPaused), ""); wErr != nil {
				logger.Error("暂停排队中的下载任务失败: 保存 Paused 状态出错", zap.String("taskId", taskID), zap.Error(wErr))
			}
		}
	}
}

// ResumeTask 继续任务（若旧 runner 正在退出收尾，则登记 pendingRequeue 待其退场后自动无缝重入队）
func (dm *DownloadManager) ResumeTask(taskID string) error {
	task, err := dm.repo.GetDownloadTaskByID(taskID)
	if err != nil {
		logger.Error("恢复下载任务失败: 未找到任务", zap.String("taskId", taskID), zap.Error(err))
		return err
	}
	if task.DeletedAtSoft != nil {
		return fmt.Errorf("任务已移入回收站，请先还原后再继续: %s", taskID)
	}

	dm.mu.Lock()
	if _, queued := dm.queuedGen[taskID]; queued {
		dm.mu.Unlock()
		return nil
	}
	if _, running := dm.runners[taskID]; running {
		task.Status = int(StatusQueued)
		if err := dm.repo.CreateDownloadTask(task); err != nil {
			dm.mu.Unlock()
			logger.Error("恢复下载任务失败: 旧协程退出前保存排队状态出错", zap.String("taskId", taskID), zap.Error(err))
			return err
		}
		dm.pendingRequeue[taskID] = true
		dm.mu.Unlock()
		logger.Info("旧下载协程正在退出，已登记待其退场后自动恢复排队", zap.String("taskId", taskID))
		return nil
	}
	task.Status = int(StatusQueued)
	if err := dm.repo.CreateDownloadTask(task); err != nil {
		dm.mu.Unlock()
		logger.Error("恢复下载任务失败: 保存排队状态出错", zap.String("taskId", taskID), zap.Error(err))
		return err
	}
	dm.nextGen++
	gen := dm.nextGen
	dm.queuedGen[taskID] = gen
	dm.mu.Unlock()

	dm.enqueueToken(queuedTask{id: taskID, gen: gen})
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
	if _, queued := dm.queuedGen[taskID]; queued {
		dm.mu.Unlock()
		existing, err := dm.repo.GetDownloadTaskByID(taskID)
		if err != nil {
			logger.Error("读取已排队直链下载任务失败", zap.String("taskId", taskID), zap.Error(err))
		}
		return existing, err
	}
	if runner, running := dm.runners[taskID]; running {
		dm.mu.Unlock()
		return runner.task, nil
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
		logger.Error("保存直链下载任务记录失败", zap.String("taskId", taskID), zap.String("fileName", fileName), zap.Error(err))
		return nil, err
	}
	dm.nextGen++
	gen := dm.nextGen
	dm.queuedGen[taskID] = gen
	dm.mu.Unlock()

	dm.enqueueToken(queuedTask{id: taskID, gen: gen})
	logger.Info("已入队直链下载任务", zap.String("taskId", taskID), zap.String("fileName", fileName), zap.String("sourceType", sourceType))
	return task, nil
}

// HasDuplicateTask 检查是否已有同名或同直链的活跃/已完成任务
func (dm *DownloadManager) HasDuplicateTask(fileName, downloadURL string) bool {
	t, err := dm.repo.FindDuplicateDownloadTask(fileName, downloadURL)
	if err != nil {
		logger.Debug("检查重复下载任务失败", zap.String("fileName", fileName), zap.Error(err))
	}
	return err == nil && t != nil
}

// CancelTask 取消并删除下载任务
func (dm *DownloadManager) CancelTask(taskID string) {
	dm.PauseTask(taskID)
	if err := dm.repo.DeleteDownloadTask(taskID); err != nil {
		logger.Error("删除下载任务记录失败", zap.String("taskId", taskID), zap.Error(err))
		return
	}
	logger.Info("下载任务已移除", zap.String("taskId", taskID))
}

// SoftDeleteTask 暂停并将任务移入回收站
func (dm *DownloadManager) SoftDeleteTask(taskID string) error {
	dm.PauseTask(taskID)
	if err := dm.repo.SoftDeleteDownloadTask(taskID); err != nil {
		logger.Error("移入回收站失败: 软删除下载任务记录出错", zap.String("taskId", taskID), zap.Error(err))
		return err
	}
	return nil
}

// RestoreTask 从回收站恢复任务，若原任务未完成则自动重新入队
func (dm *DownloadManager) RestoreTask(taskID string) error {
	if err := dm.repo.RestoreDownloadTask(taskID); err != nil {
		logger.Error("从回收站恢复下载任务失败: 还原记录出错", zap.String("taskId", taskID), zap.Error(err))
		return err
	}
	task, err := dm.repo.GetDownloadTaskByID(taskID)
	if err != nil || task == nil {
		return nil
	}
	if task.Status != int(StatusCompleted) {
		return dm.ResumeTask(taskID)
	}
	return nil
}

// PermanentDeleteTask 永久删除任务（可选删除本地文件及关联的 .tmp/.info/.asc/.p7s 签名边车文件）
func (dm *DownloadManager) PermanentDeleteTask(taskID string, deleteLocalFile bool) error {
	dm.PauseTask(taskID)
	if deleteLocalFile {
		t, err := dm.repo.GetDownloadTaskByID(taskID)
		if err != nil {
			logger.Warn("永久删除任务时读取任务记录失败，跳过本地文件清理", zap.String("taskId", taskID), zap.Error(err))
		} else if t != nil && t.SavePath != "" {
			cfg := config.GetConfig()
			cleanBase := filepath.Clean(cfg.DownloadDir)
			cleanTarget := filepath.Clean(t.SavePath)
			if rel, rErr := filepath.Rel(cleanBase, cleanTarget); rErr == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
				for _, p := range []string{cleanTarget, cleanTarget + ".tmp", cleanTarget + ".asc", cleanTarget + ".p7s"} {
					if rmErr := os.Remove(p); rmErr != nil && !os.IsNotExist(rmErr) {
						logger.Warn("永久删除下载任务时清理本地文件失败", zap.String("taskId", taskID), zap.String("path", p), zap.Error(rmErr))
					}
				}
				RemoveChunkState(cleanTarget + ".tmp")
			} else {
				logger.Warn("永久删除下载任务跳过本地文件清理: 保存路径不在下载目录内",
					zap.String("taskId", taskID),
					zap.String("savePath", cleanTarget),
					zap.String("downloadDir", cleanBase),
				)
			}
		}
	}
	if err := dm.repo.PermanentDeleteDownloadTask(taskID); err != nil {
		logger.Error("永久删除下载任务记录失败", zap.String("taskId", taskID), zap.Error(err))
		return err
	}
	return nil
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
		logger.Warn("清除下载任务队列失败: 不支持的清除范围", zap.String("scope", scope))
		return 0, fmt.Errorf("不支持的清除范围: %s", scope)
	}

	dm.mu.Lock()
	deletedIDs, affected, err := dm.repo.ClearDownloadTasks(normScope)
	if err != nil {
		dm.mu.Unlock()
		logger.Error("清除下载任务队列失败", zap.String("scope", normScope), zap.Error(err))
		return 0, err
	}
	cancelledRunners := 0
	for _, tid := range deletedIDs {
		delete(dm.queuedGen, tid)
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

func (dm *DownloadManager) acquireWorkerSlot() bool {
	dm.slotMu.Lock()
	defer dm.slotMu.Unlock()
	if dm.isStopped() {
		return false
	}
	for dm.activeWorkers >= dm.maxWorkers {
		dm.slotCond.Wait()
		if dm.isStopped() {
			return false
		}
	}
	if dm.isStopped() {
		return false
	}
	dm.activeWorkers++
	return true
}

func (dm *DownloadManager) releaseWorkerSlot() {
	dm.slotMu.Lock()
	if dm.activeWorkers > 0 {
		dm.activeWorkers--
	}
	dm.slotCond.Broadcast()
	dm.slotMu.Unlock()
}

func (dm *DownloadManager) workerLoop() {
	logger.Info("下载管理器工作池启动", zap.Int("maxWorkers", dm.MaxConcurrent()))

	for {
		// 优先响应停机信号，杜绝 StopAll 后继续出队启动新 runner
		if dm.isStopped() {
			logger.Info("下载管理器工作池停止")
			return
		}
		select {
		case <-dm.stopChan:
			logger.Info("下载管理器工作池停止")
			return
		case item := <-dm.taskQueue:
			if dm.isStopped() {
				logger.Info("下载管理器工作池停止")
				return
			}
			if !dm.acquireWorkerSlot() {
				return
			}
			logger.SafeGo("task-worker-"+item.id, func() {
				defer dm.releaseWorkerSlot()
				dm.executeTask(item)
			})
		}
	}
}

func (dm *DownloadManager) executeTask(item queuedTask) {
	taskID := item.id
	logger.Debug("开始调度执行下载任务", zap.String("taskId", taskID), zap.Uint64("gen", item.gen))

	dm.mu.Lock()
	if dm.isStopped() {
		dm.mu.Unlock()
		return
	}
	expectedGen, stillQueued := dm.queuedGen[taskID]
	if !stillQueued || expectedGen != item.gen {
		dm.mu.Unlock()
		return
	}
	if _, active := dm.runners[taskID]; active {
		dm.mu.Unlock()
		return
	}
	task, err := dm.repo.GetDownloadTaskByID(taskID)
	if err != nil || task == nil || task.DeletedAtSoft != nil || task.Status != int(StatusQueued) {
		delete(dm.queuedGen, taskID)
		dm.mu.Unlock()
		if err != nil {
			logger.Error("调度下载任务失败: 读取任务记录出错，已跳过该队列项", zap.String("taskId", taskID), zap.Error(err))
		} else {
			logger.Debug("任务状态已变更或已移入回收站，跳过陈旧队列项", zap.String("taskId", taskID))
		}
		return
	}

	cfg := config.GetConfig()
	downloadDir := cfg.DownloadDir

	runner := NewTaskRunner(task, dm.repo, dm.docCrawler, downloadDir, func(event ProgressEvent) {
		dm.broadcast(event)
	})
	runner.SetRuntimeExtras(dm.authProvider, dm.rateLimiter, dm.cpuMonitor, dm.onExtractComplete)
	runner.SetTLSConfigProvider(dm.tlsConfigProvider)
	runner.SetVerifier(dm.verifier)
	delete(dm.queuedGen, taskID)
	dm.runners[taskID] = runner
	dm.mu.Unlock()

	startTime := time.Now()
	runErr := runner.Run()
	logger.Debug("下载任务执行结束",
		zap.String("taskId", taskID),
		zap.Duration("elapsed", time.Since(startTime)),
		zap.Int("finalStatus", runner.task.Status),
		zap.String("runError", safeErrForLog(runErr)),
	)

	dm.mu.Lock()
	if cur, ok := dm.runners[taskID]; ok && cur == runner {
		delete(dm.runners, taskID)
	}
	var requeue *queuedTask
	if dm.pendingRequeue[taskID] && !dm.isStopped() {
		delete(dm.pendingRequeue, taskID)
		t, tErr := dm.repo.GetDownloadTaskByID(taskID)
		if tErr != nil {
			logger.Warn("待重新排队的下载任务读取失败，放弃本次自动重排队", zap.String("taskId", taskID), zap.Error(tErr))
		} else if t != nil && t.DeletedAtSoft == nil {
			if uErr := dm.repo.UpdateDownloadTaskProgress(taskID, t.DownloadedBytes, t.TotalBytes, t.Progress, 0, int(StatusQueued), ""); uErr != nil {
				logger.Warn("待重新排队的下载任务状态回写失败", zap.String("taskId", taskID), zap.Error(uErr))
			}
			dm.nextGen++
			gen := dm.nextGen
			dm.queuedGen[taskID] = gen
			requeue = &queuedTask{id: taskID, gen: gen}
		}
	}
	dm.mu.Unlock()
	if requeue != nil {
		dm.enqueueToken(*requeue)
	}
}

// StopAll 优雅终止所有正在运行的下载任务
func (dm *DownloadManager) StopAll() {
	dm.stopOnce.Do(func() {
		close(dm.stopChan)
	})
	if dm.slotCond != nil {
		dm.slotMu.Lock()
		dm.slotCond.Broadcast()
		dm.slotMu.Unlock()
	}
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
	dm.queuedGen = make(map[string]uint64)
	dm.pendingRequeue = make(map[string]bool)
}
