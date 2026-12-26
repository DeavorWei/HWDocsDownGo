package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/api"
	"hwdocsdown/internal/auth"
	"hwdocsdown/internal/browserdl"
	"hwdocsdown/internal/config"
	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/downloader"
	"hwdocsdown/internal/houp"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/proxy"
	"hwdocsdown/internal/reader"
	"hwdocsdown/internal/scanner"
	"hwdocsdown/internal/schedule"
	"hwdocsdown/internal/store"
	"hwdocsdown/internal/verify"
	"hwdocsdown/web"
)

type browserTaskAdapter struct {
	dm *downloader.DownloadManager
}

func (a browserTaskAdapter) EnqueueBrowserTask(t browserdl.TaskDTO) (string, error) {
	task, err := a.dm.AddDirectURLTask(t.FileName, t.DownloadURL, t.DownloadDir, t.TaskType)
	if err != nil {
		return "", err
	}
	return task.ID, nil
}

func (a browserTaskAdapter) HasDuplicateTask(fileName, downloadURL string) bool {
	return a.dm.HasDuplicateTask(fileName, downloadURL)
}

func main() {
	defaultDataRoot := config.ResolveDataRootDir()
	defaultDBPath := filepath.Join(defaultDataRoot, "hwdocs.db")
	defaultLogDir := filepath.Join(defaultDataRoot, "logs")
	port := flag.Int("port", 8088, "HTTP Server 监听端口")
	dbPath := flag.String("db", defaultDBPath, "SQLite 数据库路径")
	logDir := flag.String("log", defaultLogDir, "日志保存目录")
	debug := flag.Bool("debug", false, "是否开启 Debug 调试日志")
	noBrowser := flag.Bool("no-browser", false, "启动后不自动打开浏览器")
	dlStart := flag.Bool("dl-start", false, "静默拉起模式（供浏览器 HWToolICSLite:// 协议调用）")
	flag.Parse()

	if strings.TrimSpace(*dbPath) == "" {
		*dbPath = defaultDBPath
	}
	if strings.TrimSpace(*logDir) == "" {
		*logDir = defaultLogDir
	}

	// 兼容官方 ICSLite 拉起方式：位置参数 ICSLiteDlStart 或 HWToolICSLite://...
	// 官方注册表命令不使用 --dl-start，故在此统一识别。
	for _, arg := range flag.Args() {
		lower := strings.ToLower(strings.TrimSpace(arg))
		if lower == "icslitedlstart" || strings.HasPrefix(lower, "hwtoolicslite:") {
			*dlStart = true
			break
		}
	}

	if *dlStart {
		*noBrowser = true
		// 仅当已有实例真正在监听 51299 兼容端口时才静默退出，确保浏览器 WS 推送不会被吞掉
		if conn, err := net.DialTimeout("tcp", browserdl.CompatDefaultAddr, 300*time.Millisecond); err == nil {
			_ = conn.Close()
			return
		}
	}

	// 1. 初始化 Zap 高性能日志记录器 (启动转储 log.log 为 日期+时间.log，默认级别 info)
	_, err := logger.InitLogger(*logDir, *debug, "info")
	if err != nil {
		fmt.Printf("初始化日志系统失败: %v\n", err)
		os.Exit(1)
	}

	logger.Info("==========================================================")
	logger.Info("     华为产品文档下载管理器 - HWDocsDownGo 正在启动...     ")
	logger.Info("==========================================================")
	logger.Info("运行时环境信息",
		zap.String("goVersion", runtime.Version()),
		zap.String("os", runtime.GOOS),
		zap.String("arch", runtime.GOARCH),
		zap.Int("numCPU", runtime.NumCPU()),
		zap.Int("pid", os.Getpid()),
	)
	logger.Debug("命令行参数配置",
		zap.Int("port", *port),
		zap.String("dbPath", *dbPath),
		zap.String("logDir", *logDir),
		zap.Bool("debug", *debug),
		zap.Bool("noBrowser", *noBrowser),
	)

	// 2. 初始化纯 Go SQLite 数据库
	db, err := store.InitDB(*dbPath)
	if err != nil {
		logger.Error("初始化数据库失败", zap.String("dbPath", *dbPath), zap.Error(err))
		os.Exit(1)
	}
	logger.Debug("数据库初始化完成", zap.String("dbPath", *dbPath))
	repo := store.NewRepository(db)

	// 3. 初始化全局系统配置并同步日志级别
	cfg := config.InitConfig(repo)
	if *port != 8088 {
		cfg.Port = *port
	}
	if !*debug && cfg.LogLevel != "" {
		logger.SetLevel(cfg.LogLevel)
	}
	logger.Info("系统配置加载完成",
		zap.String("downloadDir", cfg.DownloadDir),
		zap.Int("maxConcurrent", cfg.MaxConcurrent),
		zap.Int("fileThreads", cfg.FileThreads),
		zap.Int("crawlerThreads", cfg.CrawlerThreads),
		zap.String("logLevel", cfg.LogLevel),
		zap.Bool("autoSyncCategories", cfg.AutoSyncCategories),
	)

	// 4. 初始化代理、认证、HOUP、验签、爬虫、下载与浏览器接管模块
	appCtx, appCancel := context.WithCancel(context.Background())
	proxyMgr := proxy.NewManager(repo)

	uniportalAuth := auth.NewUniportalAuth(repo)
	uniportalAuth.SetHTTPClient(&http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{Proxy: proxy.GlobalProxyFunc},
	})
	uniportalAuth.StartAutoRefresher(appCtx)

	httpClient := crawler.NewHttpClient()
	httpClient.SetProxyFunc(proxy.GlobalProxyFunc)
	httpClient.SetAuthProvider(uniportalAuth)
	catCrawler := crawler.NewCategoryCrawler(httpClient, repo)
	docCrawler := crawler.NewDocCrawler(httpClient, repo)
	icsLiteClient := crawler.NewICSLiteClient(httpClient, repo)
	crawlerEngine := crawler.NewCrawlerEngine(catCrawler, docCrawler, repo)
	crawlerEngine.SetICSLiteClient(icsLiteClient)

	houpCertMgr := houp.NewCertManager(repo, uniportalAuth.GetStatus().DeviceID)
	houpCertMgr.SetAuthProvider(uniportalAuth)
	houpCertMgr.SetHTTPClient(&http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{Proxy: proxy.GlobalProxyFunc},
	})
	houpClient := houp.NewClient(houpCertMgr, uniportalAuth)

	dataRootDir := filepath.Dir(cfg.DBPath)
	verifier := verify.NewVerifier(filepath.Join(dataRootDir, "verify"))
	readerMgr := reader.NewReaderManager(repo)
	scheduler := schedule.NewScheduler(repo, icsLiteClient, verifier.CRL, filepath.Join(dataRootDir, "backups"))
	scheduler.SetHOUPCertManager(houpCertMgr)
	scheduler.Start(appCtx)

	downManager := downloader.NewDownloadManager(repo, docCrawler)
	downManager.SetAuthProvider(uniportalAuth)
	downManager.SetVerifier(verifier)
	downManager.SetTLSConfigProvider(func(host string) *tls.Config {
		if strings.Contains(host, "houp.huawei.com") {
			return houpCertMgr.GetTLSConfig()
		}
		return nil
	})
	localScanner := scanner.NewLocalScanner(repo)
	downManager.SetOnExtractComplete(func(dir string) {
		logger.SafeGo("post-extract-scan", func() {
			scanRoot := config.GetConfig().DownloadDir
			if scanRoot == "" {
				scanRoot = dir
			}
			if _, err := localScanner.ScanDirectory(scanRoot); err != nil {
				logger.Error("解压完成后扫描本地目录失败", zap.String("scanRoot", scanRoot), zap.Error(err))
			}
		})
	})

	// 5. 初始化 HTTP 服务与嵌入式 Web UI
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)

	handler := api.NewServerHandler(repo, catCrawler, docCrawler, crawlerEngine, downManager, localScanner, quit)
	handler.SetICSLiteClient(icsLiteClient)

	browserHandler := browserdl.NewHandler(browserTaskAdapter{dm: downManager}, browserdl.ConfigProvider{
		GetDefaultDir: func() string { return config.GetConfig().DownloadDir },
		GetCustomOrigins: func() []string {
			return config.SplitCustomWSOrigins(config.GetConfig().CustomWSOrigins)
		},
		OnOpenDownloadTab: func() {
			handler.BroadcastSwitchTab("downloads")
		},
	})
	compatServer := browserdl.NewCompatServer(browserdl.CompatDefaultAddr, browserHandler)
	if cfg.CompatICSLitePort || *dlStart {
		logger.Info("启用 ICSLite 兼容监听", zap.String("addr", browserdl.CompatDefaultAddr))
		if err := compatServer.Start(); err != nil {
			logger.Warn("启动 ICSLite 51299 兼容服务失败（可能端口已被占用）", zap.Error(err))
		}
	}
	offlineQueue := browserdl.NewOfflineQueueClient(httpClient)
	handler.SetPhase2Components(uniportalAuth, browserHandler, compatServer, offlineQueue)
	handler.SetPhase3Components(proxyMgr, houpCertMgr, houpClient, verifier, scheduler, readerMgr)

	staticFS := web.GetStaticFS()
	router := api.SetupRouter(handler, staticFS)

	// 6. 自动在后台同步产品大类、二级产品线与产品型号 (首次启动或设置开关开启时)
	cats, _ := repo.GetAllCategories()
	if cfg.AutoSyncCategories || len(cats) == 0 {
		logger.SafeGo("auto-sync-categories", func() {
			time.Sleep(500 * time.Millisecond)
			logger.Info("正在后台自动同步产品大类、二级产品线与型号数据...")
			if err := catCrawler.SyncAllCategoriesAndProducts(func(st crawler.CategorySyncStatus) {
				handler.BroadcastCategorySyncProgress(st)
			}, func(st crawler.CategorySyncStatus) {
				handler.BroadcastCategorySyncFinished(st)
			}); err != nil {
				logger.Error("后台自动同步产品大类与型号失败", zap.Error(err))
			}
		})
	}

	// 7. 自动扫描本地下载目录并打标已下载文档
	if cfg.DownloadDir != "" {
		logger.SafeGo("auto-scan-download-dir", func() {
			time.Sleep(1 * time.Second)
			logger.Info("自动扫描本地下载目录", zap.String("downloadDir", cfg.DownloadDir))
			if _, err := localScanner.ScanDirectory(cfg.DownloadDir); err != nil {
				logger.Error("自动扫描本地下载目录失败", zap.String("downloadDir", cfg.DownloadDir), zap.Error(err))
			}
		})
	}

	serverAddr := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	srv := &http.Server{
		Addr:    serverAddr,
		Handler: router,
	}

	// 8. 异步启动 Web 服务
	logger.SafeGo("http-server-serve", func() {
		logger.Info("Web GUI 管理服务已启动", zap.String("url", "http://"+serverAddr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("HTTP 服务启动失败", zap.Error(err))
			os.Exit(1)
		}
	})

	// 9. 自动在 Windows 默认浏览器打开
	if !*noBrowser {
		logger.SafeGo("open-browser", func() {
			time.Sleep(800 * time.Millisecond)
			openBrowser(fmt.Sprintf("http://%s", serverAddr))
		})
	}

	// 10. 统一优雅退出信号监听与资源释放
	sig := <-quit

	logger.Info("📢 收到停机指令，正在优雅关闭服务...", zap.String("signal", sig.String()))

	// 10.1 停止接收新 HTTP 请求并关闭现有连接 (5s 超时)
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("HTTP 服务关闭超时", zap.Error(err))
	}

	// 10.1b 停止 51299 兼容服务、调度器与后台认证续期
	if err := compatServer.Stop(shutdownCtx); err != nil {
		logger.Warn("关闭 ICSLite 兼容服务失败", zap.Error(err))
	}
	appCancel()
	scheduler.Stop()

	// 10.2 停止爬虫任务（保留暂停断点，便于下次启动继续）
	crawlerEngine.StopForShutdown()

	// 10.3 终止所有下载任务并落盘
	downManager.StopAll()

	// 10.3b 释放离线阅读 ZIP 句柄池
	readerMgr.CloseAll()

	// 10.4 关闭 SQLite 连接
	if sqlDB, err := db.DB(); err == nil {
		if closeErr := sqlDB.Close(); closeErr != nil {
			logger.Warn("关闭 SQLite 数据库连接失败", zap.Error(closeErr))
		} else {
			logger.Info("SQLite 数据库连接已安全关闭")
		}
	}

	logger.Info("==========================================================")
	logger.Info("     华为产品文档下载管理器 - HWDocsDownGo 已安全退出     ")
	logger.Info("==========================================================")
	_ = logger.Sync()
}

func openBrowser(url string) {
	var err error
	switch runtime.GOOS {
	case "windows":
		err = exec.Command("cmd", "/c", "start", url).Start()
	case "darwin":
		err = exec.Command("open", url).Start()
	default:
		err = exec.Command("xdg-open", url).Start()
	}
	if err != nil {
		logger.Warn("自动打开浏览器失败，请手动访问", zap.String("url", url), zap.Error(err))
	}
}
