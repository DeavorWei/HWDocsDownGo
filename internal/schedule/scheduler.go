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

// Scheduler 后台定时巡检调度器（6h 升级检查 / 12h 下线检查 / 6h 收藏更新 / 24h SQLite 热备 + CRL 刷新）
type Scheduler struct {
	repo          *store.Repository
	icsLiteClient *crawler.ICSLiteClient
	crlMgr        *verify.CRLManager
	backupDir     string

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
			"upgrade_check":   {Name: "upgrade_check", Interval: "6h"},
			"offline_check":   {Name: "offline_check", Interval: "12h"},
			"favorite_check":  {Name: "favorite_check", Interval: "6h"},
			"backup_and_crl":  {Name: "backup_and_crl", Interval: "24h"},
		},
	}
}

func (s *Scheduler) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel

	s.spawnJob(ctx, "upgrade_check", 6*time.Hour, s.RunUpgradeCheck)
	s.spawnJob(ctx, "offline_check", 12*time.Hour, s.RunOfflineCheck)
	s.spawnJob(ctx, "favorite_check", 6*time.Hour, s.RunFavoriteCheck)
	s.spawnJob(ctx, "backup_and_crl", 24*time.Hour, s.RunBackupAndCRL)
}

func (s *Scheduler) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
}

func (s *Scheduler) spawnJob(ctx context.Context, name string, interval time.Duration, fn func(context.Context) (string, error)) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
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
	}()
}

func (s *Scheduler) execAndRecord(ctx context.Context, name string, fn func(context.Context) (string, error)) (string, error) {
	msg, err := fn(ctx)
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
		logger.Warn("定时任务执行异常", zap.String("job", name), zap.Error(err))
	} else {
		st.LastError = ""
		logger.Info("定时任务执行完成", zap.String("job", name), zap.String("msg", msg))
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
	case "backup_and_crl":
		return s.execAndRecord(ctx, name, s.RunBackupAndCRL)
	default:
		return "", fmt.Errorf("未知的定时任务: %s", name)
	}
}

func (s *Scheduler) RunUpgradeCheck(ctx context.Context) (string, error) {
	if s.repo == nil || s.icsLiteClient == nil {
		return "跳过（依赖未初始化）", nil
	}
	libs, err := s.repo.GetAllLocalLibraries()
	if err != nil {
		return "", err
	}
	checked, upgraded := 0, 0
	for _, lib := range libs {
		if ctx.Err() != nil {
			break
		}
		if lib.ProductName == "" || lib.LibID == "" {
			continue
		}
		checked++
		onlineItems, fErr := s.icsLiteClient.FetchDocInfos(ctx, lib.ProductName, "", lib.Lang, "all")
		if fErr != nil || len(onlineItems) == 0 {
			continue
		}
		cur := version.DocVersionInfo{
			LibName:          lib.LibName,
			LibID:            lib.LibID,
			ProductVersion:   lib.ProductVersion,
			LibVersion:       lib.LibVersion,
			IssueDate:        lib.IssueDate,
			AutoUpdateFromMe: lib.AutoUpdateFromMe,
			AutoUpdateToMe:   lib.AutoUpdateToMe,
		}
		for _, item := range onlineItems {
			cand := version.DocVersionInfo{
				LibName:          item.LibName,
				LibID:            item.LibID,
				ProductVersion:   item.ProductVersion,
				LibVersion:       item.LibVersion,
				IssueDate:        item.IssueDate,
				AutoUpdateFromMe: item.AutoUpdateFromMe,
				AutoUpdateToMe:   item.AutoUpdateToMe,
			}
			if ok, _ := version.CanAutoUpgrade(cur, cand); ok {
				if version.CompareDocVersion(cand, cur) > 0 {
					_ = s.repo.UpdateLocalLibraryUpgradeStatus(lib.ID, true, item.ProductVersion+" "+item.LibVersion, item.DocDownloadURL, lib.IsOffline)
					upgraded++
					break
				}
			}
		}
	}
	return fmt.Sprintf("已巡检 %d 个本地文档库，发现 %d 项可升级", checked, upgraded), nil
}

func (s *Scheduler) RunOfflineCheck(ctx context.Context) (string, error) {
	if s.repo == nil || s.icsLiteClient == nil {
		return "跳过（依赖未初始化）", nil
	}
	libs, err := s.repo.GetAllLocalLibraries()
	if err != nil {
		return "", err
	}
	var req []crawler.OfflineCheckItem
	libByID := make(map[string]store.LocalLibrary)
	for _, lib := range libs {
		if lib.LibID == "" {
			continue
		}
		resType := "hdx"
		if strings.EqualFold(lib.Format, "HWICS") {
			resType = "ics"
		}
		req = append(req, crawler.OfflineCheckItem{
			DocID:     lib.ID,
			LibID:     lib.LibID,
			LibVer:    lib.LibVersion,
			IssueDate: lib.IssueDate,
			ResType:   resType,
			Lang:      lib.Lang,
		})
		libByID[lib.ID] = lib
	}
	results, err := s.icsLiteClient.CheckDocsOffline(ctx, req)
	if err != nil {
		return "", err
	}
	offlineCount := 0
	for _, r := range results {
		if lib, ok := libByID[r.DocID]; ok {
			_ = s.repo.UpdateLocalLibraryUpgradeStatus(lib.ID, lib.HasUpgrade, lib.LatestOnlineVersion, lib.LatestDownloadURL, r.IsOffline)
			if r.IsOffline {
				offlineCount++
			}
		}
	}
	return fmt.Sprintf("已检查 %d 项，其中 %d 项已下线", len(results), offlineCount), nil
}

func (s *Scheduler) RunFavoriteCheck(ctx context.Context) (string, error) {
	if s.repo == nil || s.icsLiteClient == nil {
		return "跳过（依赖未初始化）", nil
	}
	favs, err := s.repo.GetAllFavorites()
	if err != nil {
		return "", err
	}
	updated := 0
	for _, fav := range favs {
		if ctx.Err() != nil {
			break
		}
		if !fav.AutoUpdate || fav.ProductName == "" {
			continue
		}
		items, fErr := s.icsLiteClient.FetchDocInfos(ctx, fav.ProductName, "", fav.Lang, "all")
		if fErr != nil {
			continue
		}
		cur := version.DocVersionInfo{LibName: fav.DocName, LibID: fav.LibID, ProductVersion: fav.ProductVersion, LibVersion: fav.LibVersion}
		for _, item := range items {
			if item.LibID != "" && fav.LibID != "" && item.LibID != fav.LibID {
				continue
			}
			cand := version.DocVersionInfo{LibName: item.LibName, LibID: item.LibID, ProductVersion: item.ProductVersion, LibVersion: item.LibVersion, IssueDate: item.IssueDate}
			if version.CompareDocVersion(cand, cur) > 0 {
				fav.HasNewVersion = true
				fav.LatestVersion = strings.TrimSpace(item.ProductVersion + " " + item.LibVersion)
				fav.DownloadURL = item.DocDownloadURL
				fav.UpdatedAt = time.Now()
				_ = s.repo.AddFavorite(&fav)
				updated++
				break
			}
		}
	}
	return fmt.Sprintf("已巡检 %d 个收藏文档，%d 项发现新版", len(favs), updated), nil
}

func (s *Scheduler) RunBackupAndCRL(ctx context.Context) (string, error) {
	if s.repo == nil {
		return "跳过", nil
	}
	if err := os.MkdirAll(s.backupDir, 0755); err != nil {
		return "", err
	}
	backupFile := filepath.Join(s.backupDir, fmt.Sprintf("hwdocs_%s.db", time.Now().Format("20060102_150405")))
	if err := s.repo.BackupSQLite(backupFile); err != nil {
		return "", fmt.Errorf("SQLite 热备份失败: %w", err)
	}
	pruneOldBackups(s.backupDir, MaxKeepBackups)

	crlMsg := "CRL 未启用"
	if s.crlMgr != nil {
		if cnt, err := s.crlMgr.Update(ctx); err != nil {
			crlMsg = "CRL 更新失败: " + err.Error()
		} else {
			crlMsg = fmt.Sprintf("CRL 已刷新 (%d 条吊销记录)", cnt)
		}
	}
	return fmt.Sprintf("已热备至 %s；%s", filepath.Base(backupFile), crlMsg), nil
}

func pruneOldBackups(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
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
		_ = os.Remove(filepath.Join(dir, old.Name()))
	}
}
