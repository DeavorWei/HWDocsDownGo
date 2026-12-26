package crawler

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/config"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
)

const (
	checkpointSettingKey = "crawl_checkpoint"
	wsfPausedReason      = "华为网关 WSF Check 校验拦截，任务已暂停并保存断点，请录入 Cookie 后点击【继续爬取】"
)

type CrawlScope struct {
	CategoryID string `json:"categoryId,omitempty"`
	LineID     string `json:"lineId,omitempty"`
	Series     string `json:"series,omitempty"`
	ProductID  string `json:"productId,omitempty"`
}

func (s CrawlScope) isEmpty() bool {
	return s.CategoryID == "" && s.LineID == "" && s.Series == "" && s.ProductID == ""
}

// CrawlCheckpoint 爬虫中断时的断点快照，支持落盘并在重启后继续
type CrawlCheckpoint struct {
	Scope              CrawlScope          `json:"scope"`
	RestartScope       bool                `json:"restartScope,omitempty"`
	PendingProducts    []store.Product     `json:"pendingProducts,omitempty"`
	CurrentLineName    string              `json:"currentLineName,omitempty"`
	CurrentLineCat     string              `json:"currentLineCat,omitempty"`
	LineDone           int                 `json:"lineDone,omitempty"`
	LineTotal          int                 `json:"lineTotal,omitempty"`
	RemainingLines     []store.ProductLine `json:"remainingLines,omitempty"`
	RemainingLineStart int                 `json:"remainingLineStart,omitempty"`
	TotalLines         int                 `json:"totalLines,omitempty"`
	AccumProducts      int                 `json:"accumProducts,omitempty"`
	AccumDocs          int                 `json:"accumDocs,omitempty"`
	Reason             string              `json:"reason,omitempty"`
	SavedAt            time.Time           `json:"savedAt,omitempty"`
}

// CrawlEngineStatus 爬虫引擎运行状态（供前端刷新页面后恢复暂停/继续界面与引擎模式）
type CrawlEngineStatus struct {
	IsBusy           bool   `json:"isBusy"`
	Paused           bool   `json:"paused"`
	Blocked          bool   `json:"blocked"`
	BlockedReason    string `json:"blockedReason,omitempty"`
	CanContinue      bool   `json:"canContinue"`
	PendingProducts  int    `json:"pendingProducts"`
	RemainingLines   int    `json:"remainingLines"`
	UseICSLiteEngine bool   `json:"useIcsLiteEngine"`
}

type engineState int

const (
	stateIdle engineState = iota
	stateRunning
	statePausedBlocked
)

type CrawlerEngine struct {
	catCrawler    *CategoryCrawler
	docCrawler    *DocCrawler
	icsLiteClient *ICSLiteClient
	repo          *store.Repository
	state         engineState
	mu            sync.Mutex
	cancelFunc    context.CancelFunc
	checkpoint    *CrawlCheckpoint
	onFinished    func(success bool, msg string)
	onBlocked     func(reason string)
	limiter       *AdaptiveRateLimiter
	shutdown      bool
}

// SetICSLiteClient 注入 ICSLite 新引擎客户端（开启新引擎开关后优先调用免 WSF 接口）
func (e *CrawlerEngine) SetICSLiteClient(c *ICSLiteClient) {
	e.mu.Lock()
	e.icsLiteClient = c
	e.mu.Unlock()
}

func (e *CrawlerEngine) activeEngineLabel() string {
	e.mu.Lock()
	hasICS := e.icsLiteClient != nil
	e.mu.Unlock()
	if config.GetConfig().UseICSLiteEngine && hasICS {
		return "ICSLite 新引擎优先（免 WSF，未命中自动回退网页接口）"
	}
	return "纯网页接口模式（supportgateway）"
}

func (e *CrawlerEngine) fetchProductDocsWithStrategy(
	workerCtx context.Context,
	prod store.Product,
	lineName, catName, workerTag string,
	send func(string, ...interface{}),
) (docs []store.Document, viaICSLite bool, subErr error, docErr error) {
	e.mu.Lock()
	icsClient := e.icsLiteClient
	e.mu.Unlock()

	if config.GetConfig().UseICSLiteEngine && icsClient != nil {
		icsDocs, matched, icsErr := icsClient.FetchDocInfosForProduct(workerCtx, prod, lineName, catName)
		if workerCtx.Err() != nil {
			return nil, true, nil, workerCtx.Err()
		}
		if len(icsDocs) > 0 {
			logger.Info(fmt.Sprintf("%s ⚡ 型号 [%s] 通过 ICSLite 新引擎入库 %d 篇文档包", workerTag, prod.Name, len(icsDocs)),
				zap.String("product", prod.Name),
				zap.Strings("matchedNames", matched),
				zap.Int("docCount", len(icsDocs)),
			)
			return icsDocs, true, nil, nil
		}
		if icsErr != nil {
			logger.Warn(fmt.Sprintf("%s 型号 [%s] ICSLite 查询异常，回退网页接口", workerTag, prod.Name),
				zap.String("product", prod.Name),
				zap.Error(icsErr),
			)
		}
		if send != nil {
			send("   %s ↩️ 型号 [%s] ICSLite 新引擎未匹配到文档包，自动回退网页接口...", workerTag, prod.Name)
		}
	}

	if _, _, sErr := e.catCrawler.FetchSubModelsAndVersionsWithContext(workerCtx, prod.ID); sErr != nil {
		if workerCtx.Err() != nil || IsWsfCheckError(sErr) {
			return nil, false, sErr, nil
		}
		subErr = sErr
		logger.Warn(fmt.Sprintf("%s 型号 [%s] 子型号与版本抓取失败: %v", workerTag, prod.Name, sErr))
	}

	const maxTaskRetries = 2
	for taskAttempt := 1; taskAttempt <= maxTaskRetries; taskAttempt++ {
		docs, docErr = e.docCrawler.FetchDocsByProductWithContext(workerCtx, prod, lineName, catName)
		if docErr == nil || IsWsfCheckError(docErr) || workerCtx.Err() != nil {
			break
		}
		if taskAttempt < maxTaskRetries {
			backoff := time.Duration(taskAttempt*1500) * time.Millisecond
			logger.Warn(fmt.Sprintf("%s 抓取型号文档异常，执行退避后重试 (%d/%d)", workerTag, taskAttempt, maxTaskRetries),
				zap.String("product", prod.Name),
				zap.Duration("backoff", backoff),
				zap.Error(docErr),
			)
			select {
			case <-workerCtx.Done():
				return nil, false, subErr, workerCtx.Err()
			case <-time.After(backoff):
			}
		}
	}
	return docs, false, subErr, docErr
}

func NewCrawlerEngine(catCrawler *CategoryCrawler, docCrawler *DocCrawler, repo *store.Repository) *CrawlerEngine {
	var limiter *AdaptiveRateLimiter
	if docCrawler != nil && docCrawler.client != nil {
		limiter = docCrawler.client.GetLimiter()
	}
	if limiter == nil && catCrawler != nil && catCrawler.client != nil {
		limiter = catCrawler.client.GetLimiter()
	}
	if limiter == nil {
		limiter = NewAdaptiveRateLimiter(8)
	}
	e := &CrawlerEngine{
		catCrawler: catCrawler,
		docCrawler: docCrawler,
		repo:       repo,
		limiter:    limiter,
	}
	e.loadPersistedCheckpoint()
	return e
}

func (e *CrawlerEngine) loadPersistedCheckpoint() {
	if e.repo == nil {
		return
	}
	raw := e.repo.GetSetting(checkpointSettingKey, "")
	if raw == "" {
		return
	}
	var cp CrawlCheckpoint
	if err := json.Unmarshal([]byte(raw), &cp); err != nil {
		logger.Warn("解析持久化爬虫断点失败，已忽略该断点", zap.Error(err))
		if clearErr := e.repo.SetSetting(checkpointSettingKey, ""); clearErr != nil {
			logger.Warn("清除无效爬虫断点失败", zap.Error(clearErr))
		}
		return
	}
	e.checkpoint = &cp
	e.state = statePausedBlocked
	logger.Info("检测到上次未完成的爬取断点，已进入暂停待继续状态",
		zap.Int("pendingProducts", len(cp.PendingProducts)),
		zap.Int("remainingLines", len(cp.RemainingLines)),
	)
}

func (e *CrawlerEngine) SetOnFinished(fn func(bool, string)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onFinished = fn
}

func (e *CrawlerEngine) SetOnBlocked(fn func(string)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onBlocked = fn
}

func (e *CrawlerEngine) IsBusy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state != stateIdle
}

func (e *CrawlerEngine) GetStatus() CrawlEngineStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := CrawlEngineStatus{
		IsBusy:           e.state != stateIdle,
		UseICSLiteEngine: config.GetConfig().UseICSLiteEngine,
	}
	if e.state == statePausedBlocked && e.checkpoint != nil {
		st.Paused = true
		st.Blocked = true
		st.BlockedReason = e.checkpoint.Reason
		if st.BlockedReason == "" {
			st.BlockedReason = wsfPausedReason
		}
		st.CanContinue = true
		st.PendingProducts = len(e.checkpoint.PendingProducts)
		st.RemainingLines = len(e.checkpoint.RemainingLines)
	}
	return st
}

func (e *CrawlerEngine) Stop() {
	e.mu.Lock()
	switch e.state {
	case stateRunning:
		cancel := e.cancelFunc
		e.mu.Unlock()
		if cancel != nil {
			logger.Info("接收到停止爬虫引擎指令，正在取消上下文...")
			cancel()
		}
		return
	case statePausedBlocked:
		e.state = stateIdle
		e.cancelFunc = nil
		e.clearCheckpointLocked()
		e.mu.Unlock()
		logger.Info("已清空暂停的爬取断点并停止任务")
		e.notifyFinished(false, "任务已停止")
		return
	default:
		e.mu.Unlock()
	}
}

// StopForShutdown 优雅停机时取消运行中的任务但保留已持久化的暂停断点，便于程序重启后继续
func (e *CrawlerEngine) StopForShutdown() {
	e.mu.Lock()
	e.shutdown = true
	cancel := e.cancelFunc
	if e.state == statePausedBlocked {
		e.state = stateIdle
		e.cancelFunc = nil
	}
	e.mu.Unlock()
	if cancel != nil {
		logger.Info("系统停机：正在取消爬虫上下文并保留暂停断点...")
		cancel()
	}
}

func (e *CrawlerEngine) notifyFinished(success bool, msg string) {
	e.mu.Lock()
	fn := e.onFinished
	e.mu.Unlock()
	if fn != nil {
		fn(success, msg)
	}
}

func (e *CrawlerEngine) notifyBlocked(reason string) {
	e.mu.Lock()
	fn := e.onBlocked
	e.mu.Unlock()
	if fn != nil {
		fn(reason)
	}
}

func (e *CrawlerEngine) saveCheckpointLocked(cp *CrawlCheckpoint) {
	if cp == nil {
		return
	}
	cp.SavedAt = time.Now()
	e.checkpoint = cp
	if e.repo != nil {
		if data, err := json.Marshal(cp); err == nil {
			if setErr := e.repo.SetSetting(checkpointSettingKey, string(data)); setErr != nil {
				logger.Error("保存爬虫断点失败，异常重启后可能无法恢复该任务",
					zap.Int("pendingProducts", len(cp.PendingProducts)),
					zap.Int("remainingLines", len(cp.RemainingLines)),
					zap.String("reason", cp.Reason),
					zap.Error(setErr),
				)
			} else {
				logger.Info("爬虫断点已保存",
					zap.Int("pendingProducts", len(cp.PendingProducts)),
					zap.Int("remainingLines", len(cp.RemainingLines)),
				)
			}
		} else {
			logger.Warn("序列化爬虫断点失败", zap.Error(err))
		}
	}
}

func (e *CrawlerEngine) clearCheckpointLocked() {
	e.checkpoint = nil
	if e.repo != nil {
		if err := e.repo.SetSetting(checkpointSettingKey, ""); err != nil {
			logger.Warn("清除爬虫断点失败", zap.Error(err))
		}
	}
}

func cloneCheckpoint(cp *CrawlCheckpoint) *CrawlCheckpoint {
	if cp == nil {
		return nil
	}
	c := *cp
	c.PendingProducts = append([]store.Product(nil), cp.PendingProducts...)
	c.RemainingLines = append([]store.ProductLine(nil), cp.RemainingLines...)
	return &c
}

func (e *CrawlerEngine) resetLimiterFromConfig() {
	cfg := config.GetConfig()
	threads := 1
	if cfg.CrawlerThreads > 0 {
		threads = cfg.CrawlerThreads
	}
	e.limiter.Reset(threads)
}

type crawlOutcomeKind int

const (
	outcomeContinue crawlOutcomeKind = iota
	outcomeFinished
	outcomeStopped
	outcomeFailed
	outcomeBlocked
)

type crawlOutcome struct {
	kind       crawlOutcomeKind
	message    string
	checkpoint *CrawlCheckpoint
}

func finishedOutcome(msg string) crawlOutcome {
	return crawlOutcome{kind: outcomeFinished, message: msg}
}

func failedOutcome(msg string) crawlOutcome {
	return crawlOutcome{kind: outcomeFailed, message: msg}
}

func stoppedOutcome() crawlOutcome {
	return crawlOutcome{kind: outcomeStopped, message: "任务已停止"}
}

func blockedOutcome(cp *CrawlCheckpoint, reason string) crawlOutcome {
	return crawlOutcome{kind: outcomeBlocked, message: reason, checkpoint: cp}
}

func sendPauseNotice(send func(string, ...interface{})) {
	if send != nil {
		send("⏸️ 爬取任务已暂停并保存当前断点，请在录入有效 Cookie 后点击页面上的【继续爬取】按钮恢复。")
	}
}

func (e *CrawlerEngine) completeRun(outcome crawlOutcome) {
	switch outcome.kind {
	case outcomeBlocked:
		reason := outcome.message
		if reason == "" {
			reason = wsfPausedReason
		}
		if outcome.checkpoint != nil && outcome.checkpoint.Reason == "" {
			outcome.checkpoint.Reason = reason
		}
		e.mu.Lock()
		if e.state != stateRunning {
			e.mu.Unlock()
			return
		}
		if outcome.checkpoint != nil {
			e.saveCheckpointLocked(outcome.checkpoint)
		}
		e.state = statePausedBlocked
		e.cancelFunc = nil
		st := CrawlEngineStatus{}
		if e.checkpoint != nil {
			st.PendingProducts = len(e.checkpoint.PendingProducts)
			st.RemainingLines = len(e.checkpoint.RemainingLines)
		}
		e.mu.Unlock()
		logger.Warn("爬虫任务因网关安全拦截已暂停，等待用户继续",
			zap.String("reason", reason),
			zap.Int("pendingProducts", st.PendingProducts),
			zap.Int("remainingLines", st.RemainingLines),
		)
		e.notifyBlocked(reason)
	case outcomeFinished, outcomeStopped, outcomeFailed:
		switch outcome.kind {
		case outcomeFinished:
			logger.Info("爬虫任务执行完成", zap.String("message", outcome.message))
		case outcomeStopped:
			logger.Info("爬虫任务已停止", zap.String("message", outcome.message))
		case outcomeFailed:
			logger.Error("爬虫任务执行失败", zap.String("message", outcome.message))
		}
		e.mu.Lock()
		if e.state == stateRunning {
			e.state = stateIdle
		}
		e.cancelFunc = nil
		shutdown := e.shutdown
		if !shutdown {
			e.clearCheckpointLocked()
		}
		e.mu.Unlock()
		if !shutdown {
			e.notifyFinished(outcome.kind == outcomeFinished, outcome.message)
		}
	}
}

func (e *CrawlerEngine) executeScope(
	ctx context.Context,
	scope CrawlScope,
	send func(string, ...interface{}),
	onProgress func(current, total int, currentItem string),
) crawlOutcome {
	switch {
	case scope.ProductID != "":
		return e.executeSingleProduct(ctx, scope, send, onProgress)
	case scope.Series != "" && scope.LineID != "":
		return e.executeSeriesCrawl(ctx, scope, send, onProgress)
	case scope.LineID != "":
		return e.executeLineCrawl(ctx, scope, send, onProgress)
	case scope.CategoryID != "":
		return e.executeCategoryCrawl(ctx, scope, send, onProgress)
	default:
		return e.executeFullCrawl(ctx, scope, send, onProgress)
	}
}

func (e *CrawlerEngine) singleProductBlockedOutcome(scope CrawlScope, prod store.Product, lineName string, send func(string, ...interface{})) crawlOutcome {
	logger.Warn("[爬虫-1] 网关 WSF 安全校验拦截，任务暂停并保存断点",
		zap.Int("workerId", 1),
		zap.String("product", prod.Name),
	)
	send("🚨 [爬虫-1]【安全拦截与自动熔断】检测到华为网关 WSF Check 校验拦截！请在系统设置中填入 Cookie。")
	sendPauseNotice(send)
	cp := &CrawlCheckpoint{
		Scope:           scope,
		RestartScope:    true,
		CurrentLineName: lineName,
		Reason:          wsfPausedReason,
	}
	return blockedOutcome(cp, wsfPausedReason)
}

func (e *CrawlerEngine) executeSingleProduct(
	ctx context.Context,
	scope CrawlScope,
	send func(string, ...interface{}),
	onProgress func(current, total int, currentItem string),
) crawlOutcome {
	productID := scope.ProductID
	var prod store.Product
	lineName := ""
	if found, err := e.repo.GetProductByID(productID); err == nil && found != nil {
		prod = *found
		lineName = found.ProductLineID
	} else {
		if err != nil {
			logger.Warn("读取产品型号信息失败，使用产品 ID 作为名称继续",
				zap.String("productId", productID),
				zap.Error(err),
			)
		}
		prod = store.Product{ID: productID, Name: productID}
	}

	workerCtx := WithWorkerContext(ctx, 1)
	logger.Info("[爬虫-1] 定向抓取单个型号", zap.Int("workerId", 1), zap.String("product", prod.Name), zap.String("productId", productID))
	send("🚀 [爬虫-1] 启动指定产品型号 [%s] 定向爬取...", prod.Name)
	if onProgress != nil {
		onProgress(1, 1, fmt.Sprintf("型号: %s ([爬虫-1])", prod.Name))
	}

	docs, viaICS, subErr, err := e.fetchProductDocsWithStrategy(workerCtx, prod, lineName, "", "[爬虫-1]", send)
	if ctx.Err() != nil {
		send("🛑 爬虫任务已被用户手动停止")
		return stoppedOutcome()
	}
	if IsWsfCheckError(subErr) || IsWsfCheckError(err) {
		return e.singleProductBlockedOutcome(scope, prod, lineName, send)
	}
	if err != nil {
		logger.Error("[爬虫-1] 抓取型号文档异常", zap.Int("workerId", 1), zap.String("product", prod.Name), zap.Error(err))
		send("⚠️ [爬虫-1] 抓取型号 [%s] 文档异常: %v", prod.Name, err)
		return failedOutcome("抓取文档异常")
	}

	if viaICS {
		send("🎉 [爬虫-1] ⚡ 产品型号 [%s] 通过 ICSLite 新引擎完成！共入库 %d 篇文档包（免 WSF）", prod.Name, len(docs))
	} else {
		send("🎉 [爬虫-1] 产品型号 [%s] 爬取完成！共入库 %d 篇产品文档", prod.Name, len(docs))
	}
	logger.Info("[爬虫-1] 型号定向爬取完成", zap.Int("workerId", 1), zap.String("product", prod.Name), zap.Bool("viaICSLite", viaICS), zap.Int("docCount", len(docs)))
	return finishedOutcome("产品型号爬取完成")
}

func (e *CrawlerEngine) executeSeriesCrawl(
	ctx context.Context,
	scope CrawlScope,
	send func(string, ...interface{}),
	onProgress func(current, total int, currentItem string),
) crawlOutcome {
	line, lineErr := e.repo.GetProductLineByID(scope.LineID)
	if lineErr != nil {
		logger.Warn("读取产品线信息失败", zap.String("lineId", scope.LineID), zap.Error(lineErr))
	}
	lineName := scope.LineID
	linePID := scope.LineID
	if line != nil {
		lineName = line.Name
		if line.ProID != "" {
			linePID = line.ProID
		}
	}

	logger.Info("定向抓取产品系列", zap.String("lineName", lineName), zap.String("series", scope.Series))
	send("🚀 启动产品系列 [%s > %s] 定向深度爬取 (并发线程数: %d)...", lineName, scope.Series, e.limiter.GetLimit())

	allProds, repoErr := e.repo.GetProductsByProductLineIDAndSeries(scope.LineID, scope.Series)
	if repoErr != nil {
		logger.Warn("读取系列下产品型号失败",
			zap.String("lineId", scope.LineID),
			zap.String("series", scope.Series),
			zap.Error(repoErr),
		)
	}
	if len(allProds) == 0 {
		if _, err := e.catCrawler.FetchProductsByLineWithContext(ctx, scope.LineID, linePID); err != nil {
			if ctx.Err() != nil {
				send("🛑 爬虫任务已被用户手动停止")
				return stoppedOutcome()
			}
			if IsWsfCheckError(err) {
				sendPauseNotice(send)
				cp := &CrawlCheckpoint{
					Scope:           scope,
					RestartScope:    true,
					CurrentLineName: lineName,
					Reason:          wsfPausedReason,
				}
				return blockedOutcome(cp, wsfPausedReason)
			}
			logger.Warn("系列下未找到型号，刷新产品线型号树失败",
				zap.String("lineId", scope.LineID),
				zap.String("series", scope.Series),
				zap.Error(err),
			)
		}
		allProds, repoErr = e.repo.GetProductsByProductLineIDAndSeries(scope.LineID, scope.Series)
		if repoErr != nil {
			logger.Warn("刷新后读取系列下产品型号失败",
				zap.String("lineId", scope.LineID),
				zap.String("series", scope.Series),
				zap.Error(repoErr),
			)
		}
	}
	if ctx.Err() != nil {
		send("🛑 爬虫任务已被用户手动停止")
		return stoppedOutcome()
	}

	if len(allProds) == 0 {
		send("⚠️ 未在系列 [%s] 下找到有效产品型号", scope.Series)
		return failedOutcome("未找到该系列下的型号")
	}

	send("✅ 该系列下共发现 %d 个产品型号，启动并发抓取文档...", len(allProds))
	res := e.crawlProductsConcurrent(ctx, allProds, lineName, "", 0, len(allProds), send, onProgress)
	if ctx.Err() != nil {
		send("🛑 爬虫任务已被用户手动停止")
		return stoppedOutcome()
	}
	if res.blocked {
		sendPauseNotice(send)
		completed := len(allProds) - len(res.remaining)
		cp := &CrawlCheckpoint{
			Scope:           scope,
			PendingProducts: append([]store.Product(nil), res.remaining...),
			CurrentLineName: lineName,
			CurrentLineCat:  "",
			LineDone:        completed,
			LineTotal:       len(allProds),
			AccumProducts:   completed,
			AccumDocs:       res.docsCount,
			Reason:          wsfPausedReason,
		}
		return blockedOutcome(cp, wsfPausedReason)
	}

	send("🎉 产品系列 [%s > %s] 爬取完成！共收录 %d 个型号，%d 篇产品文档", lineName, scope.Series, len(allProds), res.docsCount)
	return finishedOutcome("产品系列爬取完成")
}

func (e *CrawlerEngine) executeLineCrawl(
	ctx context.Context,
	scope CrawlScope,
	send func(string, ...interface{}),
	onProgress func(current, total int, currentItem string),
) crawlOutcome {
	line, lineErr := e.repo.GetProductLineByID(scope.LineID)
	if lineErr != nil {
		logger.Warn("读取产品线信息失败", zap.String("lineId", scope.LineID), zap.Error(lineErr))
	}
	lineName := scope.LineID
	linePID := scope.LineID
	if line != nil {
		lineName = line.Name
		if line.ProID != "" {
			linePID = line.ProID
		}
	}

	logger.Info("定向抓取产品线", zap.String("lineName", lineName), zap.String("lineId", scope.LineID))
	send("🚀 启动指定产品线 [%s] 快速深度爬取 (并发线程数: %d)...", lineName, e.limiter.GetLimit())
	prods, err := e.catCrawler.FetchProductsByLineWithContext(ctx, scope.LineID, linePID)
	if err != nil {
		if ctx.Err() != nil {
			send("🛑 爬虫任务已被用户手动停止")
			return stoppedOutcome()
		}
		if IsWsfCheckError(err) {
			sendPauseNotice(send)
			cp := &CrawlCheckpoint{
				Scope:           scope,
				RestartScope:    true,
				CurrentLineName: lineName,
				Reason:          wsfPausedReason,
			}
			return blockedOutcome(cp, wsfPausedReason)
		}
		logger.Error("获取产品型号列表失败", zap.String("lineName", lineName), zap.Error(err))
		send("❌ 获取产品型号列表失败: %v", err)
		return failedOutcome("获取型号列表失败")
	}
	send("✅ 成功发现 %d 个产品型号，启动并发抓取型号版本与文档...", len(prods))

	res := e.crawlProductsConcurrent(ctx, prods, lineName, "", 0, len(prods), send, onProgress)
	if ctx.Err() != nil {
		send("🛑 爬虫任务已被用户手动停止")
		return stoppedOutcome()
	}
	if res.blocked {
		sendPauseNotice(send)
		completed := len(prods) - len(res.remaining)
		cp := &CrawlCheckpoint{
			Scope:           scope,
			PendingProducts: append([]store.Product(nil), res.remaining...),
			CurrentLineName: lineName,
			CurrentLineCat:  "",
			LineDone:        completed,
			LineTotal:       len(prods),
			AccumProducts:   completed,
			AccumDocs:       res.docsCount,
			Reason:          wsfPausedReason,
		}
		return blockedOutcome(cp, wsfPausedReason)
	}

	send("🎉 产品线 [%s] 爬取完成！共收录 %d 个型号，%d 篇产品文档", lineName, len(prods), res.docsCount)
	return finishedOutcome("产品线爬取完成")
}

type lineLoopResult struct {
	checkpoint    *CrawlCheckpoint
	accumProducts int
	accumDocs     int
	failedLines   int
}

// runLines 顺序遍历产品线并并发爬取各产品线下的型号文档，支持在任意位置被 WSF 拦截时精准记录断点
func (e *CrawlerEngine) runLines(
	ctx context.Context,
	lines []store.ProductLine,
	startIndex, totalLines int,
	scope CrawlScope,
	lineCatName func(store.ProductLine) string,
	accumProducts, accumDocs int,
	verboseProductLine bool,
	send func(string, ...interface{}),
	onProgress func(current, total int, currentItem string),
) (crawlOutcome, lineLoopResult) {
	result := lineLoopResult{accumProducts: accumProducts, accumDocs: accumDocs}
	for j, line := range lines {
		if ctx.Err() != nil {
			send("🛑 爬虫任务已被用户手动停止")
			return stoppedOutcome(), result
		}
		lineIdx := startIndex + j
		if onProgress != nil {
			onProgress(lineIdx+1, totalLines, fmt.Sprintf("产品线: %s", line.Name))
		}
		send("   [%d/%d] 正在分析产品线: %s (PID: %s)...", lineIdx+1, totalLines, line.Name, line.ProID)
		prods, err := e.catCrawler.FetchProductsByLineWithContext(ctx, line.ID, line.ProID)
		if err != nil {
			if ctx.Err() != nil {
				send("🛑 爬虫任务已被用户手动停止")
				return stoppedOutcome(), result
			}
			if IsWsfCheckError(err) {
				logger.Warn("抓取产品线型号树触发网关 WSF 拦截，任务暂停并保存断点",
					zap.String("lineName", line.Name),
					zap.String("lineId", line.ID),
				)
				sendPauseNotice(send)
				cp := &CrawlCheckpoint{
					Scope:              scope,
					RemainingLines:     append([]store.ProductLine(nil), lines[j:]...),
					RemainingLineStart: lineIdx,
					TotalLines:         totalLines,
					AccumProducts:      result.accumProducts,
					AccumDocs:          result.accumDocs,
					Reason:             wsfPausedReason,
				}
				return blockedOutcome(cp, wsfPausedReason), result
			}
			logger.Warn("产品线型号树抓取失败，跳过该产品线",
				zap.String("lineName", line.Name),
				zap.String("lineId", line.ID),
				zap.String("linePid", line.ProID),
				zap.Error(err),
			)
			result.failedLines++
			send("   ⚠️ 产品线 [%s] 获取型号异常: %v", line.Name, err)
			continue
		}
		if verboseProductLine {
			send("   └─ 成功收录 %d 个产品型号，启动 %d 线程并发解析文档...", len(prods), e.limiter.GetLimit())
		}

		catName := lineCatName(line)
		res := e.crawlProductsConcurrent(ctx, prods, line.Name, catName, 0, len(prods), send, onProgress)
		if ctx.Err() != nil {
			send("🛑 爬虫任务已被用户手动停止")
			return stoppedOutcome(), result
		}
		result.accumDocs += res.docsCount
		completedInBatch := len(prods) - len(res.remaining)
		if res.blocked {
			result.accumProducts += completedInBatch
			sendPauseNotice(send)
			cp := &CrawlCheckpoint{
				Scope:              scope,
				PendingProducts:    append([]store.Product(nil), res.remaining...),
				CurrentLineName:    line.Name,
				CurrentLineCat:     catName,
				LineDone:           completedInBatch,
				LineTotal:          len(prods),
				RemainingLines:     append([]store.ProductLine(nil), lines[j+1:]...),
				RemainingLineStart: lineIdx + 1,
				TotalLines:         totalLines,
				AccumProducts:      result.accumProducts,
				AccumDocs:          result.accumDocs,
				Reason:             wsfPausedReason,
			}
			return blockedOutcome(cp, wsfPausedReason), result
		}
		result.accumProducts += len(prods)
	}
	logger.Info("产品线遍历完成",
		zap.Int("lines", len(lines)),
		zap.Int("failedLines", result.failedLines),
		zap.Int("accumProducts", result.accumProducts),
		zap.Int("accumDocs", result.accumDocs),
	)
	return crawlOutcome{kind: outcomeContinue}, result
}

func (e *CrawlerEngine) executeCategoryCrawl(
	ctx context.Context,
	scope CrawlScope,
	send func(string, ...interface{}),
	onProgress func(current, total int, currentItem string),
) crawlOutcome {
	cat, catErr := e.repo.GetCategoryByID(scope.CategoryID)
	if catErr != nil {
		logger.Warn("读取产品大类信息失败", zap.String("categoryId", scope.CategoryID), zap.Error(catErr))
	}
	catName := scope.CategoryID
	if cat != nil && cat.Name != "" {
		catName = cat.Name
	}

	logger.Info("定向抓取产品大类", zap.String("catName", catName), zap.String("categoryId", scope.CategoryID))
	send("🚀 启动产品大类 [%s] 全量深度爬取 (并发线程数: %d)...", catName, e.limiter.GetLimit())

	lines, repoErr := e.repo.GetProductLinesByCategoryID(scope.CategoryID)
	if repoErr != nil {
		logger.Warn("读取分类下产品线失败", zap.String("categoryId", scope.CategoryID), zap.Error(repoErr))
	}
	if len(lines) == 0 {
		if _, err := e.catCrawler.FetchCategories(); err != nil {
			if ctx.Err() != nil {
				send("🛑 爬虫任务已被用户手动停止")
				return stoppedOutcome()
			}
			if IsWsfCheckError(err) {
				sendPauseNotice(send)
				cp := &CrawlCheckpoint{
					Scope:           scope,
					RestartScope:    true,
					CurrentLineName: catName,
					Reason:          wsfPausedReason,
				}
				return blockedOutcome(cp, wsfPausedReason)
			}
			logger.Warn("分类下无产品线且刷新分类树失败",
				zap.String("categoryId", scope.CategoryID),
				zap.String("catName", catName),
				zap.Error(err),
			)
		}
		lines, repoErr = e.repo.GetProductLinesByCategoryID(scope.CategoryID)
		if repoErr != nil {
			logger.Warn("刷新后读取分类下产品线失败", zap.String("categoryId", scope.CategoryID), zap.Error(repoErr))
		}
	}

	send("✅ 该大类下共发现 %d 条二级产品线", len(lines))
	outcome, result := e.runLines(
		ctx, lines, 0, len(lines), scope,
		func(store.ProductLine) string { return catName },
		0, 0, false, send, onProgress,
	)
	if outcome.kind != outcomeContinue {
		return outcome
	}

	send("🎉 产品大类 [%s] 爬取完成！共处理 %d 条产品线，%d 个型号，%d 篇产品文档",
		catName, len(lines), result.accumProducts, result.accumDocs)
	return finishedOutcome("大类爬取完成")
}

func (e *CrawlerEngine) executeFullCrawl(
	ctx context.Context,
	scope CrawlScope,
	send func(string, ...interface{}),
	onProgress func(current, total int, currentItem string),
) crawlOutcome {
	send("🚀 启动华为官网全量深度文档爬取任务 (初始并发线程数: %d)...", e.limiter.GetLimit())
	startTime := time.Now()

	send("【步骤 1/3】正在连接华为官网，抓取全部产品大类与产品线列表...")
	categories, err := e.catCrawler.FetchCategories()
	if err != nil {
		if ctx.Err() != nil {
			send("🛑 爬虫任务已被用户手动停止")
			return stoppedOutcome()
		}
		if IsWsfCheckError(err) {
			sendPauseNotice(send)
			cp := &CrawlCheckpoint{
				Scope:        scope,
				RestartScope: true,
				Reason:       wsfPausedReason,
			}
			return blockedOutcome(cp, wsfPausedReason)
		}
		send("❌ 获取产品分类失败: %v", err)
		return failedOutcome("获取分类失败")
	}
	send("✅ 成功获取并入库 %d 个产品大类", len(categories))

	var allLines []store.ProductLine
	for _, cat := range categories {
		lines, err := e.repo.GetProductLinesByCategoryID(cat.ID)
		if err != nil {
			logger.Warn("读取分类下产品线失败",
				zap.String("categoryId", cat.ID),
				zap.String("categoryName", cat.Name),
				zap.Error(err),
			)
		}
		allLines = append(allLines, lines...)
	}
	totalLines := len(allLines)
	send("✅ 共找到 %d 条二级产品线", totalLines)
	send("【步骤 2/3】开始遍历所有产品线，抓取各产品线下的型号树与系列列表...")

	outcome, result := e.runLines(
		ctx, allLines, 0, totalLines, scope,
		func(line store.ProductLine) string { return line.CategoryID },
		0, 0, true, send, onProgress,
	)
	if outcome.kind != outcomeContinue {
		return outcome
	}

	elapsed := time.Since(startTime).Round(time.Second)
	logger.Info("全量爬取任务完成",
		zap.Duration("elapsed", elapsed),
		zap.Int("lines", totalLines),
		zap.Int("failedLines", result.failedLines),
		zap.Int("products", result.accumProducts),
		zap.Int("docs", result.accumDocs),
	)
	send("🎉 全量爬取任务完成！耗时: %v", elapsed)
	send("📊 统计报告: 产品线 = %d 条, 产品型号 = %d 个, 成功入库文档 = %d 篇",
		totalLines, result.accumProducts, result.accumDocs)
	return finishedOutcome("全量爬取完成")
}

func (e *CrawlerEngine) executeCheckpoint(
	ctx context.Context,
	cp *CrawlCheckpoint,
	send func(string, ...interface{}),
	onProgress func(current, total int, currentItem string),
) crawlOutcome {
	if cp.RestartScope || (len(cp.PendingProducts) == 0 && len(cp.RemainingLines) == 0) {
		send("🔄 正在从断点恢复爬取（重新执行被拦截的爬取范围）...")
		return e.executeScope(ctx, cp.Scope, send, onProgress)
	}

	accumProducts := cp.AccumProducts
	accumDocs := cp.AccumDocs

	if len(cp.PendingProducts) > 0 {
		baseDone := cp.LineDone
		total := cp.LineTotal
		if total <= 0 {
			total = baseDone + len(cp.PendingProducts)
		}
		send("🔄 [断点续爬] 继续产品线 [%s] 剩余 %d 个型号...", cp.CurrentLineName, len(cp.PendingProducts))
		res := e.crawlProductsConcurrent(ctx, cp.PendingProducts, cp.CurrentLineName, cp.CurrentLineCat, baseDone, total, send, onProgress)
		if ctx.Err() != nil {
			send("🛑 爬虫任务已被用户手动停止")
			return stoppedOutcome()
		}
		accumDocs += res.docsCount
		completedInBatch := len(cp.PendingProducts) - len(res.remaining)
		accumProducts += completedInBatch
		if res.blocked {
			sendPauseNotice(send)
			newDone := baseDone + completedInBatch
			newCP := &CrawlCheckpoint{
				Scope:              cp.Scope,
				PendingProducts:    append([]store.Product(nil), res.remaining...),
				CurrentLineName:    cp.CurrentLineName,
				CurrentLineCat:     cp.CurrentLineCat,
				LineDone:           newDone,
				LineTotal:          total,
				RemainingLines:     append([]store.ProductLine(nil), cp.RemainingLines...),
				RemainingLineStart: cp.RemainingLineStart,
				TotalLines:         cp.TotalLines,
				AccumProducts:      accumProducts,
				AccumDocs:          accumDocs,
				Reason:             wsfPausedReason,
			}
			return blockedOutcome(newCP, wsfPausedReason)
		}
		cp.PendingProducts = nil
		cp.LineDone = total
	}

	if len(cp.RemainingLines) > 0 {
		var lineCatName func(store.ProductLine) string
		verboseProductLine := false
		if cp.Scope.isEmpty() {
			lineCatName = func(line store.ProductLine) string { return line.CategoryID }
			verboseProductLine = true
		} else {
			catName := cp.Scope.CategoryID
			if cat, _ := e.repo.GetCategoryByID(cp.Scope.CategoryID); cat != nil && cat.Name != "" {
				catName = cat.Name
			}
			lineCatName = func(store.ProductLine) string { return catName }
		}
		totalLines := cp.TotalLines
		if totalLines < cp.RemainingLineStart+len(cp.RemainingLines) {
			totalLines = cp.RemainingLineStart + len(cp.RemainingLines)
		}
		outcome, result := e.runLines(
			ctx, cp.RemainingLines, cp.RemainingLineStart, totalLines, cp.Scope,
			lineCatName, accumProducts, accumDocs, verboseProductLine, send, onProgress,
		)
		if outcome.kind != outcomeContinue {
			return outcome
		}
		accumProducts = result.accumProducts
		accumDocs = result.accumDocs
	}

	// 按爬取范围生成与原流程一致的完成日志
	if cp.Scope.isEmpty() {
		send("🎉 全量爬取任务完成！")
		send("📊 统计报告: 产品线 = %d 条, 产品型号 = %d 个, 成功入库文档 = %d 篇",
			cp.TotalLines, accumProducts, accumDocs)
		return finishedOutcome("全量爬取完成")
	}
	if cp.Scope.CategoryID != "" && cp.Scope.LineID == "" && cp.Scope.Series == "" && cp.Scope.ProductID == "" {
		catName := cp.Scope.CategoryID
		if cat, _ := e.repo.GetCategoryByID(cp.Scope.CategoryID); cat != nil && cat.Name != "" {
			catName = cat.Name
		}
		send("🎉 产品大类 [%s] 爬取完成！共处理 %d 条产品线，%d 个型号，%d 篇产品文档",
			catName, cp.TotalLines, accumProducts, accumDocs)
		return finishedOutcome("大类爬取完成")
	}
	if cp.Scope.Series != "" && cp.Scope.LineID != "" {
		send("🎉 产品系列 [%s > %s] 爬取完成！共收录 %d 个型号，%d 篇产品文档",
			cp.CurrentLineName, cp.Scope.Series, cp.LineTotal, accumDocs)
		return finishedOutcome("产品系列爬取完成")
	}
	if cp.Scope.LineID != "" {
		send("🎉 产品线 [%s] 爬取完成！共收录 %d 个型号，%d 篇产品文档",
			cp.CurrentLineName, cp.LineTotal, accumDocs)
		return finishedOutcome("产品线爬取完成")
	}
	send("🎉 断点续爬任务完成")
	return finishedOutcome("爬取完成")
}

type crawlWorkerTask struct {
	index    int
	total    int
	prod     store.Product
	lineName string
	catName  string
}

type batchCrawlResult struct {
	docsCount int
	blocked   bool
	remaining []store.Product
}

// crawlProductsConcurrent 并发抓取产品型号列表（支持 1-32 线程自适应降级，遇错随机退避，WSF 拦截时精确收集未完成型号）
func (e *CrawlerEngine) crawlProductsConcurrent(
	ctx context.Context,
	prods []store.Product,
	lineName, catName string,
	baseDone, total int,
	send func(string, ...interface{}),
	onProgress func(current, total int, currentItem string),
) batchCrawlResult {
	if len(prods) == 0 {
		return batchCrawlResult{}
	}
	batchStart := time.Now()

	effectiveTotal := total
	if effectiveTotal <= 0 {
		effectiveTotal = baseDone + len(prods)
	}

	// 注册并发限制变动时的 UI / 日志通知回调
	e.limiter.SetOnLimitChange(func(oldLimit, newLimit int, reason string, backoff time.Duration) {
		if newLimit < oldLimit {
			if newLimit == 1 {
				send("   🚨【并发自适应】%s (执行随机退避 %v，切换为 1 线程安全模式)...", reason, backoff.Round(time.Millisecond))
			} else {
				send("   ⚠️【并发自适应】%s (执行随机退避 %v)...", reason, backoff.Round(time.Millisecond))
			}
		} else if newLimit > oldLimit {
			send("   ✨【并发平滑恢复】%s...", reason)
		}
	})

	// 获取当前自适应协调器允许的并发线程数
	numWorkers := e.limiter.GetLimit()
	if numWorkers > len(prods) {
		numWorkers = len(prods)
	}
	if numWorkers < 1 {
		numWorkers = 1
	}

	logger.Info("启动产品型号并发爬取池",
		zap.Int("workers", numWorkers),
		zap.Int("prodsCount", len(prods)),
		zap.String("lineName", lineName),
		zap.Int("baseDone", baseDone),
		zap.Int("total", effectiveTotal),
	)

	tasks := make([]crawlWorkerTask, len(prods))
	for i, p := range prods {
		tasks[i] = crawlWorkerTask{
			index:    baseDone + i + 1,
			total:    effectiveTotal,
			prod:     p,
			lineName: lineName,
			catName:  catName,
		}
	}
	completed := make([]atomic.Bool, len(prods))

	var totalDocsCount int64
	var completedCount int64
	var failedCount int64
	var nextIndex int64 = -1
	var wsfBlocked atomic.Bool
	var wg sync.WaitGroup

	reportWsf := func(workerTag string, prod store.Product, workerID int) {
		if wsfBlocked.CompareAndSwap(false, true) {
			logger.Warn(fmt.Sprintf("%s 触发华为网关安全拦截", workerTag),
				zap.Int("workerId", workerID),
				zap.String("product", prod.Name),
			)
			send("   %s 🚨【安全拦截与自动熔断】检测到华为网关 WSF Check 校验拦截！请在系统设置中填入 Cookie。", workerTag)
			if onProgress != nil {
				onProgress(baseDone+int(atomic.LoadInt64(&completedCount)), effectiveTotal, fmt.Sprintf("🚨 触发安全拦截: 型号 %s (%s)", prod.Name, workerTag))
			}
		}
	}

	for w := 1; w <= numWorkers; w++ {
		wg.Add(1)
		workerID := w
		logger.SafeGo(fmt.Sprintf("crawler-worker-%d", workerID), func() {
			defer wg.Done()
			workerTag := fmt.Sprintf("[爬虫-%d]", workerID)

			for {
				select {
				case <-ctx.Done():
					return
				default:
				}

				if wsfBlocked.Load() {
					return
				}

				// 【自适应降线程核心逻辑】：若当前工作协程编号大于系统当前允许的并发上限，优雅退出
				if workerID > e.limiter.GetLimit() {
					logger.Info(fmt.Sprintf("%s 当前并发线程上限已调减为 %d，协程优雅退出", workerTag, e.limiter.GetLimit()),
						zap.Int("workerId", workerID),
						zap.Int("currentLimit", e.limiter.GetLimit()),
					)
					return
				}

				// 从任务队列中原子领取任务
				idx := int(atomic.AddInt64(&nextIndex, 1))
				if idx >= len(tasks) {
					return
				}
				task := tasks[idx]

				if wsfBlocked.Load() {
					return
				}

				prod := task.prod
				send("   %s [%d/%d] 正在抓取型号: %s (PID: %s)...", workerTag, task.index, task.total, prod.Name, prod.ID)
				logger.Debug(FormatWorkerMsg(workerTag, "爬虫工作协程开始抓取型号"),
					zap.Int("workerId", workerID),
					zap.String("product", prod.Name),
					zap.String("pid", prod.ID),
				)

				workerCtx := WithWorkerContext(ctx, workerID)
				docs, viaICS, subErr, err := e.fetchProductDocsWithStrategy(workerCtx, prod, task.lineName, task.catName, workerTag, send)
				if ctx.Err() != nil {
					return
				}
				if IsWsfCheckError(subErr) || IsWsfCheckError(err) {
					reportWsf(workerTag, prod, workerID)
					return
				}

				if err == nil && len(docs) > 0 {
					atomic.AddInt64(&totalDocsCount, int64(len(docs)))
					if viaICS {
						send("   %s ⚡ 型号 [%s] 通过 ICSLite 新引擎发现并入库 %d 篇文档包（免 WSF）", workerTag, prod.Name, len(docs))
					} else {
						send("   %s 📄 型号 [%s] 发现并入库 %d 篇产品文档", workerTag, prod.Name, len(docs))
						logger.Info(fmt.Sprintf("%s 📄 型号 [%s] 发现并入库 %d 篇产品文档", workerTag, prod.Name, len(docs)),
							zap.Int("workerId", workerID),
							zap.String("product", prod.Name),
							zap.Int("docCount", len(docs)),
						)
					}
				} else if err != nil {
					atomic.AddInt64(&failedCount, 1)
					logger.Warn(fmt.Sprintf("%s 型号 [%s] 抓取文档失败: %v", workerTag, prod.Name, err),
						zap.Int("workerId", workerID),
						zap.String("product", prod.Name),
						zap.String("pid", prod.ID),
						zap.Error(err),
					)
				}

				completed[idx].Store(true)
				done := atomic.AddInt64(&completedCount, 1)
				if onProgress != nil {
					onProgress(baseDone+int(done), effectiveTotal, fmt.Sprintf("型号: %s (%s)", prod.Name, workerTag))
				}
			}
		})
	}

	wg.Wait()

	var remaining []store.Product
	if wsfBlocked.Load() {
		remaining = make([]store.Product, 0)
		for i := range prods {
			if !completed[i].Load() {
				remaining = append(remaining, prods[i])
			}
		}
	}
	logger.Info("产品型号并发抓取批次结束",
		zap.String("lineName", lineName),
		zap.Int("prodsCount", len(prods)),
		zap.Int("docsCount", int(atomic.LoadInt64(&totalDocsCount))),
		zap.Int64("completedCount", atomic.LoadInt64(&completedCount)),
		zap.Int64("failedCount", atomic.LoadInt64(&failedCount)),
		zap.Int("remainingCount", len(remaining)),
		zap.Bool("blocked", wsfBlocked.Load()),
		zap.Duration("elapsed", time.Since(batchStart)),
	)
	return batchCrawlResult{
		docsCount: int(totalDocsCount),
		blocked:   wsfBlocked.Load(),
		remaining: remaining,
	}
}

func (e *CrawlerEngine) beginCrawl() (context.Context, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.state == statePausedBlocked {
		return nil, fmt.Errorf("存在已暂停的爬取任务，请先点击【继续爬取】或停止当前任务")
	}
	if e.state == stateRunning {
		return nil, fmt.Errorf("爬虫任务正在运行中，请勿重复启动")
	}
	e.state = stateRunning
	e.clearCheckpointLocked()
	ctx, cancel := context.WithCancel(context.Background())
	e.cancelFunc = cancel
	return ctx, nil
}

// StartFullCrawl 启动全量深度爬取（大类 -> 产品线 -> 型号 -> 版本 -> 文档）
func (e *CrawlerEngine) StartFullCrawl(onLog func(string), onProgress func(current, total int, currentItem string)) error {
	ctx, err := e.beginCrawl()
	if err != nil {
		logger.Warn("尝试启动全量爬虫失败：已有任务正在运行或处于暂停状态", zap.Error(err))
		return err
	}

	threads := 1
	if cfg := config.GetConfig(); cfg.CrawlerThreads > 0 {
		threads = cfg.CrawlerThreads
	}
	logger.Info("启动全量深度文档爬取任务", zap.Int("crawlerThreads", threads), zap.String("engineMode", e.activeEngineLabel()))
	e.resetLimiterFromConfig()

	logger.SafeGo("full-crawl-main", func() {
		send := func(format string, a ...interface{}) {
			msg := fmt.Sprintf(format, a...)
			logger.Info(msg)
			if onLog != nil {
				onLog(msg)
			}
		}
		send("⚙️ 当前爬虫引擎模式: %s", e.activeEngineLabel())
		outcome := e.executeFullCrawl(ctx, CrawlScope{}, send, onProgress)
		if ctx.Err() != nil && outcome.kind == outcomeBlocked {
			outcome = stoppedOutcome()
		}
		e.completeRun(outcome)
	})

	return nil
}

// StartScopedCrawl 定向抓取指定层级（产品大类 / 二级产品线 / 产品系列 / 产品型号）
func (e *CrawlerEngine) StartScopedCrawl(
	categoryID, lineID, series, productID string,
	onLog func(string),
	onProgress func(current, total int, currentItem string),
) error {
	// 【关键修复】：若入参全为空，在未加锁前直接分流至 StartFullCrawl，杜绝自锁
	if categoryID == "" && lineID == "" && series == "" && productID == "" {
		return e.StartFullCrawl(onLog, onProgress)
	}

	scope := CrawlScope{
		CategoryID: categoryID,
		LineID:     lineID,
		Series:     series,
		ProductID:  productID,
	}
	ctx, err := e.beginCrawl()
	if err != nil {
		logger.Warn("尝试启动定向爬虫失败：已有任务正在运行或处于暂停状态", zap.Error(err))
		return err
	}

	threads := 1
	if cfg := config.GetConfig(); cfg.CrawlerThreads > 0 {
		threads = cfg.CrawlerThreads
	}
	logger.Info("启动定向爬取任务",
		zap.String("categoryId", categoryID),
		zap.String("lineId", lineID),
		zap.String("series", series),
		zap.String("productId", productID),
		zap.Int("crawlerThreads", threads),
		zap.String("engineMode", e.activeEngineLabel()),
	)
	e.resetLimiterFromConfig()

	logger.SafeGo("scoped-crawl-main", func() {
		send := func(format string, a ...interface{}) {
			msg := fmt.Sprintf(format, a...)
			logger.Info(msg)
			if onLog != nil {
				onLog(msg)
			}
		}
		send("⚙️ 当前爬虫引擎模式: %s", e.activeEngineLabel())
		outcome := e.executeScope(ctx, scope, send, onProgress)
		if ctx.Err() != nil && outcome.kind == outcomeBlocked {
			outcome = stoppedOutcome()
		}
		e.completeRun(outcome)
	})

	return nil
}

// Continue 从最近一次 WSF 拦截保存的断点继续爬取剩余全部工作
func (e *CrawlerEngine) Continue(onLog func(string), onProgress func(current, total int, currentItem string)) error {
	e.mu.Lock()
	if e.state != statePausedBlocked || e.checkpoint == nil {
		e.mu.Unlock()
		return fmt.Errorf("当前没有已暂停的爬取任务可继续")
	}
	cp := cloneCheckpoint(e.checkpoint)
	e.state = stateRunning
	ctx, cancel := context.WithCancel(context.Background())
	e.cancelFunc = cancel
	e.mu.Unlock()

	logger.Info("从断点继续爬取任务",
		zap.String("categoryId", cp.Scope.CategoryID),
		zap.String("lineId", cp.Scope.LineID),
		zap.String("series", cp.Scope.Series),
		zap.String("productId", cp.Scope.ProductID),
		zap.Int("pendingProducts", len(cp.PendingProducts)),
		zap.Int("remainingLines", len(cp.RemainingLines)),
	)
	e.resetLimiterFromConfig()

	logger.SafeGo("crawl-resume-main", func() {
		send := func(format string, a ...interface{}) {
			msg := fmt.Sprintf(format, a...)
			logger.Info(msg)
			if onLog != nil {
				onLog(msg)
			}
		}
		send("⚙️ 当前爬虫引擎模式: %s", e.activeEngineLabel())
		outcome := e.executeCheckpoint(ctx, cp, send, onProgress)
		if ctx.Err() != nil && outcome.kind == outcomeBlocked {
			outcome = stoppedOutcome()
		}
		e.completeRun(outcome)
	})

	return nil
}

// StartLineCrawl 单独抓取某个指定产品线 (兼容旧调用)
func (e *CrawlerEngine) StartLineCrawl(lineID string, onLog func(string)) error {
	return e.StartScopedCrawl("", lineID, "", "", onLog, nil)
}
