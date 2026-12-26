package schedule

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/houp"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
	"hwdocsdown/internal/verify"
	"hwdocsdown/internal/version"
)

const (
	MaxKeepBackups = 5
)

// JobStatus 定时任务运行状态
type JobStatus struct {
	Name      string    `json:"name"`
	Interval  string    `json:"interval"`
	LastRunAt time.Time `json:"lastRunAt,omitempty"`
	LastMsg   string    `json:"lastMsg,omitempty"`
	LastError string    `json:"lastError,omitempty"`
}

// Scheduler 后台定时巡检调度器（6h 升级检查 / 12h 下线检查 / 6h 收藏更新 / 12h HOUP 证书自动续期 / 24h SQLite 热备 + CRL 刷新）
type Scheduler struct {
	repo          *store.Repository
	icsLiteClient *crawler.ICSLiteClient
	crlMgr        *verify.CRLManager
	houpCertMgr   *houp.CertManager
	backupDir     string
	runOnStart    bool

	mu       sync.RWMutex
	statuses map[string]*JobStatus
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func NewScheduler(repo *store.Repository, ics *crawler.ICSLiteClient, crl *verify.CRLManager, backupDir string) *Scheduler {
	if backupDir == "" {
		backupDir = filepath.Join("HWDDGoData", "backups")
	}
	return &Scheduler{
		repo:          repo,
		icsLiteClient: ics,
		crlMgr:        crl,
		backupDir:     backupDir,
		statuses: map[string]*JobStatus{
			"upgrade_check":  {Name: "upgrade_check", Interval: "6h"},
			"offline_check":  {Name: "offline_check", Interval: "12h"},
			"favorite_check": {Name: "favorite_check", Interval: "6h"},
			"cert_renew":     {Name: "cert_renew", Interval: "12h"},
			"backup_and_crl": {Name: "backup_and_crl", Interval: "24h"},
		},
	}
}

// SetHOUPCertManager 注入 HOUP 证书管理器，开启定时自动续期巡检
func (s *Scheduler) SetHOUPCertManager(cm *houp.CertManager) {
	s.mu.Lock()
	s.houpCertMgr = cm
	s.mu.Unlock()
}

// SetRunOnStart 控制启动时是否异步执行一次初始巡检（默认 false，可按需开启）
func (s *Scheduler) SetRunOnStart(enabled bool) {
	s.mu.Lock()
	s.runOnStart = enabled
	s.mu.Unlock()
}

func (s *Scheduler) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	s.mu.RLock()
	initialRun := s.runOnStart
	s.mu.RUnlock()
	logger.Info("后台定时巡检调度器启动",
		zap.Int("jobs", len(s.statuses)),
		zap.Bool("runOnStart", initialRun),
		zap.String("backupDir", s.backupDir),
	)

	s.spawnJob(ctx, "upgrade_check", 6*time.Hour, s.RunUpgradeCheck)
	s.spawnJob(ctx, "offline_check", 12*time.Hour, s.RunOfflineCheck)
	s.spawnJob(ctx, "favorite_check", 6*time.Hour, s.RunFavoriteCheck)
	s.spawnJob(ctx, "cert_renew", 12*time.Hour, s.RunCertRenewCheck)
	s.spawnJob(ctx, "backup_and_crl", 24*time.Hour, s.RunBackupAndCRL)
}

func (s *Scheduler) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
	logger.Info("后台定时巡检调度器已停止")
}

func (s *Scheduler) spawnJob(ctx context.Context, name string, interval time.Duration, fn func(context.Context) (string, error)) {
	s.mu.RLock()
	initialRun := s.runOnStart
	s.mu.RUnlock()

	s.wg.Add(1)
	// 使用 SafeGo 包装，单个定时任务发生 Panic 时记录堆栈而不拖垮整个进程
	logger.SafeGo("scheduler-"+name, func() {
		defer s.wg.Done()
		logger.Debug("定时任务调度循环已启动", zap.String("job", name), zap.Duration("interval", interval))
		if initialRun {
			select {
			case <-ctx.Done():
				logger.Debug("定时任务在首次执行前已被取消", zap.String("job", name))
				return
			default:
				s.execAndRecord(ctx, name, fn)
			}
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.execAndRecord(ctx, name, fn)
			}
		}
	})
}

func (s *Scheduler) execAndRecord(ctx context.Context, name string, fn func(context.Context) (string, error)) (string, error) {
	start := time.Now()
	msg, err := fn(ctx)
	duration := time.Since(start)
	s.mu.Lock()
	st, ok := s.statuses[name]
	if !ok {
		st = &JobStatus{Name: name}
		s.statuses[name] = st
	}
	st.LastRunAt = time.Now()
	st.LastMsg = msg
	if err != nil {
		st.LastError = err.Error()
		logger.Error("定时任务执行失败",
			zap.String("job", name),
			zap.Duration("duration", duration),
			zap.String("msg", msg),
			zap.Error(err),
		)
	} else {
		st.LastError = ""
		logger.Info("定时任务执行完成",
			zap.String("job", name),
			zap.Duration("duration", duration),
			zap.String("msg", msg),
		)
	}
	s.mu.Unlock()
	return msg, err
}

func (s *Scheduler) GetStatuses() []JobStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]JobStatus, 0, len(s.statuses))
	for _, st := range s.statuses {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Scheduler) TriggerJob(ctx context.Context, name string) (string, error) {
	switch name {
	case "upgrade_check":
		return s.execAndRecord(ctx, name, s.RunUpgradeCheck)
	case "offline_check":
		return s.execAndRecord(ctx, name, s.RunOfflineCheck)
	case "favorite_check":
		return s.execAndRecord(ctx, name, s.RunFavoriteCheck)
	case "cert_renew":
		return s.execAndRecord(ctx, name, s.RunCertRenewCheck)
	case "backup_and_crl":
		return s.execAndRecord(ctx, name, s.RunBackupAndCRL)
	default:
		logger.Warn("收到未知的定时任务触发请求", zap.String("job", name))
		return "", fmt.Errorf("未知的定时任务: %s", name)
	}
}

func inferOnlineItemFormat(item crawler.ICSLiteLibInfo) string {
	// 对齐 ICSLite LibInfoDto / OnlineQueryConverter：优先使用权威字段 LibPlatFormType
	if pf := strings.ToUpper(strings.TrimSpace(item.LibPlatFormType)); pf != "" {
		if pf == "HWICS" || pf == "ICS" {
			return "HWICS"
		}
		if pf == "HDX" {
			return "HDX"
		}
	}
	u := strings.ToLower(strings.TrimSpace(item.DocDownloadURL))
	name := strings.ToLower(strings.TrimSpace(item.LibName))
	if strings.Contains(u, "partno=4001") || strings.HasSuffix(u, ".hwics") || strings.Contains(name, ".hwics") {
		return "HWICS"
	}
	return "HDX"
}

// RunUpgradeCheck 巡检本地 HDX/HWICS 文档库：使用 lang=all 查询并按格式分流选出系列内最高合规升级版本
func (s *Scheduler) RunUpgradeCheck(ctx context.Context) (string, error) {
	if s.repo == nil || s.icsLiteClient == nil {
		logger.Debug("升级巡检跳过：依赖未初始化")
		return "跳过（依赖未初始化）", nil
	}
	libs, err := s.repo.GetAllLocalLibraries()
	if err != nil {
		logger.Error("升级巡检读取本地文档库失败", zap.Error(err))
		return "", err
	}
	logger.Debug("开始升级巡检", zap.Int("localLibraries", len(libs)))
	checked, upgraded := 0, 0
	var errs []string
	for _, lib := range libs {
		if ctx.Err() != nil {
			logger.Debug("升级巡检被取消", zap.Error(ctx.Err()))
			errs = append(errs, ctx.Err().Error())
			break
		}
		if lib.ProductName == "" || lib.LibID == "" {
			continue
		}
		checked++
		// 对齐 ICSLite UpgradeInfoSchedule：使用 lang="all" 拉取全语言候选再在本地按语言与格式精确过滤
		onlineItems, fErr := s.icsLiteClient.FetchDocInfos(ctx, lib.ProductName, "", "all", "all")
		if fErr != nil {
			logger.Warn("升级巡检拉取在线文档信息失败",
				zap.String("productName", lib.ProductName),
				zap.String("libId", lib.LibID),
				zap.String("lang", lib.Lang),
				zap.Error(fErr),
			)
			errs = append(errs, fmt.Sprintf("%s(%s): %v", lib.ProductName, lib.LibID, fErr))
			continue
		}
		cur := version.DocVersionInfo{
			Format:           lib.Format,
			LibName:          lib.LibName,
			LibID:            lib.LibID,
			ProductName:      lib.ProductName,
			ProductVersion:   lib.ProductVersion,
			ProductVersionID: lib.ProductVersionID,
			LibVersion:       lib.LibVersion,
			Lang:             lib.Lang,
			IssueDate:        lib.IssueDate,
			AutoUpdateFromMe: lib.AutoUpdateFromMe,
			AutoUpdateToMe:   lib.AutoUpdateToMe,
			UpgradeType:      lib.UpgradeType,
		}
		candidates := make([]version.DocVersionInfo, 0, len(onlineItems))
		for _, item := range onlineItems {
			// 对齐 SeriesLibUtils：语言精确匹配（空白与非空白互不混配）
			if !strings.EqualFold(strings.TrimSpace(lib.Lang), strings.TrimSpace(item.Lang)) {
				continue
			}
			// 对齐 OnlineQueryConverter：仅使用 UpgradeType，空白映射为 "1"，绝不与 UpdateType 混用
			upgradeType := strings.TrimSpace(string(item.UpgradeType))
			if upgradeType == "" {
				upgradeType = "1"
			}
			candidates = append(candidates, version.DocVersionInfo{
				Format:           inferOnlineItemFormat(item),
				LibName:          item.LibName,
				LibID:            item.LibID,
				ProductName:      item.ProductName,
				ProductVersion:   item.ProductVersion,
				LibVersion:       item.LibVersion,
				Lang:             item.Lang,
				IssueDate:        item.IssueDate,
				AutoUpdateFromMe: item.AutoUpdateFromMe,
				AutoUpdateToMe:   item.AutoUpdateToMe,
				UpgradeType:      upgradeType,
				DownloadURL:      item.DocDownloadURL,
			})
		}
		if best, ok := version.SelectBestUpgradeCandidate(cur, candidates); ok && best != nil {
			latestVer := strings.TrimSpace(best.ProductVersion + " " + best.LibVersion)
			if uErr := s.repo.UpdateLocalLibraryUpgradeOnly(lib.ID, true, latestVer, best.DownloadURL); uErr != nil {
				logger.Warn("升级巡检更新本地库可升级标记失败",
					zap.String("localId", lib.ID),
					zap.String("productName", lib.ProductName),
					zap.String("libId", lib.LibID),
					zap.Error(uErr),
				)
				errs = append(errs, fmt.Sprintf("update %s: %v", lib.ID, uErr))
				continue
			}
			upgraded++
			logger.Debug("升级巡检标记可升级",
				zap.String("localId", lib.ID),
				zap.String("libId", lib.LibID),
				zap.String("latestVersion", latestVer),
			)
		} else {
			// 对齐 UpgradeLibBusinessHandler：拉取成功但无合规新版本时，清除过期的可升级标记
			if uErr := s.repo.UpdateLocalLibraryUpgradeOnly(lib.ID, false, "", ""); uErr != nil {
				logger.Warn("升级巡检清除本地库可升级标记失败",
					zap.String("localId", lib.ID),
					zap.String("libId", lib.LibID),
					zap.Error(uErr),
				)
				errs = append(errs, fmt.Sprintf("clear %s: %v", lib.ID, uErr))
			}
		}
	}
	summary := fmt.Sprintf("已巡检 %d 个本地文档库，发现 %d 项可升级", checked, upgraded)
	if len(errs) > 0 {
		return summary, fmt.Errorf("升级巡检存在 %d 项异常: %s", len(errs), strings.Join(errs, "; "))
	}
	return summary, nil
}

// RunOfflineCheck 检查本地文档库是否已在官网下线（发送真实文档 NID 或 LibID，绝不发送本地合成 LIB_<hash> 主键）
func (s *Scheduler) RunOfflineCheck(ctx context.Context) (string, error) {
	if s.repo == nil || s.icsLiteClient == nil {
		logger.Debug("下线巡检跳过：依赖未初始化")
		return "跳过（依赖未初始化）", nil
	}
	libs, err := s.repo.GetAllLocalLibraries()
	if err != nil {
		logger.Error("下线巡检读取本地文档库失败", zap.Error(err))
		return "", err
	}
	var req []crawler.OfflineCheckItem
	libsByDocID := make(map[string][]store.LocalLibrary)
	seenDocID := make(map[string]bool)
	for _, lib := range libs {
		if lib.LibID == "" && lib.ProjectID == "" {
			continue
		}
		resType := "hdx"
		reqLibID := strings.TrimSpace(lib.LibID)
		reqLibVer := lib.LibVersion
		if strings.EqualFold(lib.Format, "HWICS") {
			// 对齐 ICSLite OnlineQueryBusinessHandler.java:139-145：HWICS 下线校验传 projectId 作为 libId 且不传 libVer
			resType = "ics"
			if strings.TrimSpace(lib.ProjectID) != "" {
				reqLibID = strings.TrimSpace(lib.ProjectID)
			}
			reqLibVer = ""
		}
		docID := strings.TrimSpace(lib.MatchedNID)
		if docID == "" {
			docID = reqLibID
		}
		if docID == "" {
			continue
		}
		libsByDocID[docID] = append(libsByDocID[docID], lib)
		if !seenDocID[docID] {
			seenDocID[docID] = true
			req = append(req, crawler.OfflineCheckItem{
				DocID:     docID,
				LibID:     reqLibID,
				LibVer:    reqLibVer,
				IssueDate: lib.IssueDate,
				ResType:   resType,
				Lang:      lib.Lang,
			})
		}
	}
	if len(req) == 0 {
		logger.Debug("下线巡检无需检查项", zap.Int("localLibraries", len(libs)))
		return "已检查 0 项，其中 0 项已下线", nil
	}
	logger.Debug("开始下线巡检", zap.Int("localLibraries", len(libs)), zap.Int("checkItems", len(req)))
	results, err := s.icsLiteClient.CheckDocsOffline(ctx, req)
	if err != nil {
		logger.Error("下线巡检批量查询失败", zap.Int("checkItems", len(req)), zap.Error(err))
		return "", err
	}
	offlineCount := 0
	var errs []string
	for _, r := range results {
		if matchedLibs, ok := libsByDocID[r.DocID]; ok {
			for _, lib := range matchedLibs {
				if uErr := s.repo.UpdateLocalLibraryOfflineOnly(lib.ID, r.IsOffline); uErr != nil {
					logger.Warn("下线巡检更新本地库下线状态失败",
						zap.String("localId", lib.ID),
						zap.String("docId", r.DocID),
						zap.Bool("offline", r.IsOffline),
						zap.Error(uErr),
					)
					errs = append(errs, fmt.Sprintf("update %s: %v", lib.ID, uErr))
					continue
				}
				if r.IsOffline {
					offlineCount++
				}
			}
		}
	}
	summary := fmt.Sprintf("已检查 %d 项，其中 %d 项已下线", len(results), offlineCount)
	if len(errs) > 0 {
		return summary, fmt.Errorf("下线巡检写库存在 %d 项异常: %s", len(errs), strings.Join(errs, "; "))
	}
	return summary, nil
}

// RunFavoriteCheck 巡检收藏文档更新：使用 lang=all 拉取并按格式、语言、LibID 与在线可升级属性筛选最高候选版本
func (s *Scheduler) RunFavoriteCheck(ctx context.Context) (string, error) {
	if s.repo == nil || s.icsLiteClient == nil {
		logger.Debug("收藏巡检跳过：依赖未初始化")
		return "跳过（依赖未初始化）", nil
	}
	favs, err := s.repo.GetAllFavorites()
	if err != nil {
		logger.Error("收藏巡检读取收藏列表失败", zap.Error(err))
		return "", err
	}
	logger.Debug("开始收藏巡检", zap.Int("favorites", len(favs)))
	updated := 0
	var errs []string
	for _, fav := range favs {
		if ctx.Err() != nil {
			logger.Debug("收藏巡检被取消", zap.Error(ctx.Err()))
			errs = append(errs, ctx.Err().Error())
			break
		}
		if !fav.AutoUpdate || fav.ProductName == "" {
			continue
		}
		items, fErr := s.icsLiteClient.FetchDocInfos(ctx, fav.ProductName, "", "all", "all")
		if fErr != nil {
			logger.Warn("收藏巡检拉取在线文档信息失败",
				zap.String("nid", fav.NID),
				zap.String("productName", fav.ProductName),
				zap.Error(fErr),
			)
			errs = append(errs, fmt.Sprintf("%s(%s): %v", fav.ProductName, fav.NID, fErr))
			continue
		}
		cur := version.DocVersionInfo{
			LibName:        fav.DocName,
			LibID:          fav.LibID,
			ProductVersion: fav.ProductVersion,
			LibVersion:     fav.LibVersion,
			IssueDate:      fav.IssueDate,
		}
		favFormat := ""
		if strings.EqualFold(fav.LibType, "HWICS") || strings.EqualFold(fav.LibType, "ICS") {
			favFormat = "HWICS"
		} else if strings.EqualFold(fav.LibType, "HDX") {
			favFormat = "HDX"
		}

		var bestItem *crawler.ICSLiteLibInfo
		var bestCand version.DocVersionInfo
		for idx := range items {
			item := items[idx]
			// 精确语言匹配（对齐 FavoritesUpdateHelper / SeriesLibUtils）
			if !strings.EqualFold(strings.TrimSpace(fav.Lang), strings.TrimSpace(item.Lang)) {
				continue
			}
			itemFmt := inferOnlineItemFormat(item)
			if favFormat != "" && itemFmt != favFormat {
				continue
			}
			// 精确 LibID 匹配；两者均无 LibID 时退回 LibName 匹配
			favLibID := strings.TrimSpace(fav.LibID)
			itemLibID := strings.TrimSpace(item.LibID)
			if favLibID != "" || itemLibID != "" {
				if favLibID != itemLibID {
					continue
				}
			} else if !strings.EqualFold(strings.TrimSpace(fav.DocName), strings.TrimSpace(item.LibName)) {
				continue
			}
			// 对齐 FavoriteFilterChain：过滤在线不可升级候选（HWICS upgradeType 0/3，HDX autoUpdateToMe 空或 0）
			if itemFmt == "HWICS" {
				ut := strings.TrimSpace(string(item.UpgradeType))
				if ut == "" {
					ut = "1"
				}
				if ut == "0" || ut == "3" {
					continue
				}
			} else {
				toMe := strings.TrimSpace(item.AutoUpdateToMe)
				if toMe == "" || toMe == "0" {
					continue
				}
			}
			cand := version.DocVersionInfo{
				LibName:        item.LibName,
				LibID:          item.LibID,
				ProductVersion: item.ProductVersion,
				LibVersion:     item.LibVersion,
				IssueDate:      item.IssueDate,
			}
			if version.CompareDocVersion(cand, cur) > 0 {
				if bestItem == nil || version.CompareDocVersion(cand, bestCand) > 0 {
					copyItem := item
					bestItem = &copyItem
					bestCand = cand
				}
			}
		}
		if bestItem != nil {
			latestVer := strings.TrimSpace(bestItem.ProductVersion + " " + bestItem.LibVersion)
			if uErr := s.repo.UpdateFavoriteLatestStatus(fav.NID, true, latestVer, bestItem.DocDownloadURL, strings.TrimSpace(bestItem.OnlineURL)); uErr != nil {
				logger.Warn("收藏巡检更新新版标记失败",
					zap.String("nid", fav.NID),
					zap.String("latestVersion", latestVer),
					zap.Error(uErr),
				)
				errs = append(errs, fmt.Sprintf("update fav %s: %v", fav.NID, uErr))
				continue
			}
			updated++
		} else {
			// 拉取成功但无更新版本时，重置过期的新版标记（仅更新最新版本列，不覆写整行）
			if uErr := s.repo.UpdateFavoriteLatestStatus(fav.NID, false, "", "", ""); uErr != nil {
				logger.Warn("收藏巡检重置新版标记失败",
					zap.String("nid", fav.NID),
					zap.Error(uErr),
				)
				errs = append(errs, fmt.Sprintf("reset fav %s: %v", fav.NID, uErr))
			}
		}
	}
	summary := fmt.Sprintf("已巡检 %d 个收藏文档，%d 项发现新版", len(favs), updated)
	if len(errs) > 0 {
		return summary, fmt.Errorf("收藏巡检存在 %d 项异常: %s", len(errs), strings.Join(errs, "; "))
	}
	return summary, nil
}

// RunCertRenewCheck 检查 HOUP 客户端 mTLS 证书并在不足 30 天时自动续期
func (s *Scheduler) RunCertRenewCheck(ctx context.Context) (string, error) {
	s.mu.RLock()
	cm := s.houpCertMgr
	s.mu.RUnlock()
	if cm == nil {
		logger.Debug("HOUP 证书续期巡检跳过：证书管理器未初始化")
		return "跳过（HOUP 证书管理器未初始化）", nil
	}
	st := cm.GetStatus()
	if !st.HasCert {
		logger.Debug("HOUP 证书续期巡检跳过：当前未签发证书")
		return "当前未签发 HOUP 证书，跳过续期", nil
	}
	if !st.NeedsRenew {
		logger.Debug("HOUP 证书续期巡检完成：无需续期", zap.Time("notAfter", st.NotAfter))
		return fmt.Sprintf("HOUP 证书有效至 %s，无需续期", st.NotAfter.Format("2006-01-02")), nil
	}
	logger.Info("HOUP 证书即将过期，开始自动续期", zap.Time("notAfter", st.NotAfter))
	if err := cm.EnsureValidCert(ctx); err != nil {
		logger.Error("HOUP 证书自动续期失败", zap.Time("notAfter", st.NotAfter), zap.Error(err))
		return "", fmt.Errorf("HOUP 证书自动续期失败: %w", err)
	}
	stAfter := cm.GetStatus()
	return fmt.Sprintf("HOUP 证书已自动续期，新有效期至 %s", stAfter.NotAfter.Format("2006-01-02")), nil
}

func (s *Scheduler) RunBackupAndCRL(ctx context.Context) (string, error) {
	if s.repo == nil {
		logger.Debug("SQLite 热备跳过：仓储未初始化")
		return "跳过", nil
	}
	if err := os.MkdirAll(s.backupDir, 0755); err != nil {
		logger.Error("创建 SQLite 备份目录失败", zap.String("backupDir", s.backupDir), zap.Error(err))
		return "", err
	}
	backupFile := filepath.Join(s.backupDir, fmt.Sprintf("hwdocs_%s.db", time.Now().Format("20060102_150405")))
	logger.Debug("开始 SQLite 热备份", zap.String("backupFile", backupFile))
	if err := s.repo.BackupSQLite(backupFile); err != nil {
		logger.Error("SQLite 热备份失败", zap.String("backupFile", backupFile), zap.Error(err))
		return "", fmt.Errorf("SQLite 热备份失败: %w", err)
	}
	pruneOldBackups(s.backupDir, MaxKeepBackups)

	crlMsg := "CRL 未启用"
	if s.crlMgr != nil {
		if cnt, err := s.crlMgr.Update(ctx); err != nil {
			crlMsg = "CRL 更新失败: " + err.Error()
			logger.Warn("CRL 刷新失败", zap.Error(err))
		} else {
			crlMsg = fmt.Sprintf("CRL 已刷新 (%d 条吊销记录)", cnt)
			logger.Debug("CRL 刷新完成", zap.Int("revokedCount", cnt))
		}
	}
	return fmt.Sprintf("已热备至 %s；%s", filepath.Base(backupFile), crlMsg), nil
}

func pruneOldBackups(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.Warn("读取 SQLite 备份目录失败，跳过旧备份清理", zap.String("backupDir", dir), zap.Error(err))
		return
	}
	var dbFiles []os.DirEntry
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".db") {
			dbFiles = append(dbFiles, e)
		}
	}
	if len(dbFiles) <= keep {
		return
	}
	sort.Slice(dbFiles, func(i, j int) bool {
		return dbFiles[i].Name() > dbFiles[j].Name() // 新时间戳排前
	})
	for _, old := range dbFiles[keep:] {
		p := filepath.Join(dir, old.Name())
		if rmErr := os.Remove(p); rmErr != nil {
			logger.Warn("删除旧 SQLite 备份失败", zap.String("backupFile", p), zap.Error(rmErr))
		} else {
			logger.Debug("已清理旧 SQLite 备份", zap.String("backupFile", p))
		}
	}
}
