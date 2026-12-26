package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"go.uber.org/zap"

	"hwdocsdown/internal/auth"
	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
)

type Config struct {
	Port               int    `json:"port"`
	DownloadDir        string `json:"downloadDir"`
	MaxConcurrent      int    `json:"maxConcurrent"`
	FileThreads        int    `json:"fileThreads"`    // 单文件多线程数 1-32，默认 1
	CrawlerThreads     int    `json:"crawlerThreads"` // 爬虫并发线程数 1-32，默认 8
	RequestDelayMs     int    `json:"requestDelayMs"`
	CustomCookie       string `json:"customCookie"`
	AutoSyncCategories bool   `json:"autoSyncCategories"`
	LogLevel           string `json:"logLevel"` // debug | info | warn | error
	DBPath             string `json:"dbPath"`
	RateLimitKBps      int    `json:"rateLimitKbps"`     // 全局限速 KB/s，0 不限速
	EnableCPUThrottle  bool   `json:"enableCpuThrottle"` // CPU >70% 自动退避
	AutoExtractZip     bool   `json:"autoExtractZip"`    // 下载完成后自动解压
	RemainOriginZip    bool   `json:"remainOriginZip"`   // 解压后保留原始压缩包
	CompatICSLitePort  bool   `json:"compatIcsLitePort"` // 启用 127.0.0.1:51299 兼容监听
	CustomWSOrigins    string `json:"customWsOrigins"`   // 自定义浏览器接管 Origin（逗号/分号分隔）
	UseICSLiteEngine   bool   `json:"useIcsLiteEngine"`  // 爬虫中心优先使用 ICSLite 新引擎拉取文档包
}

var (
	GlobalConfig *Config
	configLock   sync.RWMutex
)

const dataRootDirName = "HWDDGoData"

// ResolveDataRootDir 解析应用数据根目录 HWDDGoData。
//
// 规则：
//  1. 当前工作目录下已存在 ./HWDDGoData 时直接使用（开发/测试/便携运行）；
//  2. 可执行文件位于临时目录或 go-build 目录时使用 ./HWDDGoData（go run/go test）；
//  3. 其余情况使用 <exeDir>/HWDDGoData，避免通过浏览器 HWToolICSLite:// 协议
//     拉起时工作目录被 Chrome/Edge 改成其他路径而找不到数据目录。
func ResolveDataRootDir() string {
	cwdRoot := filepath.Join(".", dataRootDirName)
	if _, err := os.Stat(cwdRoot); err == nil {
		return cwdRoot
	}
	exePath, err := os.Executable()
	if err != nil {
		logger.Warn("无法获取可执行文件路径，回退到当前工作目录的数据目录", zap.Error(err))
		return cwdRoot
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	exeDir := filepath.Dir(exePath)
	if isTempOrGoBuildDir(exeDir) {
		return cwdRoot
	}
	return filepath.Join(exeDir, dataRootDirName)
}

// isTempOrGoBuildDir 判断目录是否位于系统临时目录或 go-build 构建目录。
func isTempOrGoBuildDir(dir string) bool {
	lower := strings.ToLower(filepath.Clean(dir))
	if strings.Contains(lower, "go-build") {
		return true
	}
	tempDir := strings.ToLower(filepath.Clean(os.TempDir()))
	if tempDir != "" && tempDir != "." {
		if lower == tempDir || strings.HasPrefix(lower, tempDir+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// InitConfig 初始化全局配置
func InitConfig(repo *store.Repository) Config {
	configLock.Lock()
	defer configLock.Unlock()

	// 数据根目录为 HWDDGoData（基于可执行文件位置解析，兼容协议拉起时的任意 CWD）
	dataRootDir := ResolveDataRootDir()
	defaultDownloadDir := filepath.Join(dataRootDir, "Downloads")
	if abs, err := filepath.Abs(defaultDownloadDir); err == nil {
		defaultDownloadDir = abs
	}
	if err := os.MkdirAll(defaultDownloadDir, 0755); err != nil {
		logger.Warn("创建默认下载目录失败", zap.String("downloadDir", defaultDownloadDir), zap.Error(err))
	}

	dbPath := filepath.Join(dataRootDir, "hwdocs.db")
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}

	logLevel := repo.GetSetting("log_level", "info")
	if logLevel == "" {
		logLevel = "info"
	}

	rawCookie := repo.GetSetting("custom_cookie", "")
	if dec, err := auth.DecryptSecret(rawCookie); err == nil {
		rawCookie = dec
	} else if rawCookie != "" {
		logger.Warn("解密已保存的 custom_cookie 失败，按原值加载，请重新保存 Cookie", zap.Error(err))
	}

	cfg := &Config{
		Port:               8088,
		DownloadDir:        defaultDownloadDir, // 锁死为固定默认目录，禁止任意修改
		MaxConcurrent:      getIntSetting(repo, "max_concurrent", 5),
		FileThreads:        getIntSetting(repo, "file_threads", 1),
		CrawlerThreads:     getIntSetting(repo, "crawler_threads", 8),
		RequestDelayMs:     getNonNegIntSetting(repo, "request_delay_ms", 500),
		CustomCookie:       rawCookie,
		AutoSyncCategories: getBoolSetting(repo, "auto_sync_categories", true),
		LogLevel:           logLevel,
		DBPath:             dbPath,
		RateLimitKBps:      getNonNegIntSetting(repo, "rate_limit_kbps", 0),
		EnableCPUThrottle:  getBoolSetting(repo, "enable_cpu_throttle", true),
		AutoExtractZip:     getBoolSetting(repo, "auto_extract_zip", false),
		RemainOriginZip:    getBoolSetting(repo, "remain_origin_zip", true),
		CompatICSLitePort:  getBoolSetting(repo, "compat_icslite_port", true),
		CustomWSOrigins:    repo.GetSetting("custom_ws_origins", ""),
		UseICSLiteEngine:   getBoolSetting(repo, "crawler_use_icslite_engine", true),
	}

	GlobalConfig = cfg
	logger.Debug("系统配置初始化完成",
		zap.String("dataRootDir", dataRootDir),
		zap.String("downloadDir", cfg.DownloadDir),
		zap.String("dbPath", cfg.DBPath),
		zap.String("logLevel", cfg.LogLevel),
		zap.Bool("hasCustomCookie", strings.TrimSpace(cfg.CustomCookie) != ""),
		zap.Bool("autoSyncCategories", cfg.AutoSyncCategories),
	)
	return *cfg
}

func getIntSetting(repo *store.Repository, key string, defaultVal int) int {
	str := repo.GetSetting(key, "")
	if str == "" {
		return defaultVal
	}
	if v, err := strconv.Atoi(str); err == nil && v > 0 {
		return v
	}
	logger.Warn("系统配置项不是有效正整数，回退为默认值",
		zap.String("key", key), zap.String("value", str), zap.Int("default", defaultVal))
	return defaultVal
}

func getNonNegIntSetting(repo *store.Repository, key string, defaultVal int) int {
	str := repo.GetSetting(key, "")
	if str == "" {
		return defaultVal
	}
	if v, err := strconv.Atoi(str); err == nil && v >= 0 {
		return v
	}
	logger.Warn("系统配置项不是有效非负整数，回退为默认值",
		zap.String("key", key), zap.String("value", str), zap.Int("default", defaultVal))
	return defaultVal
}

func getBoolSetting(repo *store.Repository, key string, defaultVal bool) bool {
	str := repo.GetSetting(key, "")
	if str == "" {
		return defaultVal
	}
	switch str {
	case "1", "true":
		return true
	case "0", "false":
		return false
	default:
		logger.Warn("系统配置项不是有效布尔值，按 false 处理",
			zap.String("key", key), zap.String("value", str), zap.Bool("default", defaultVal))
		return false
	}
}

// persistSetting 持久化单个配置项并记录失败上下文；配置读取失败/写库失败是排查配置不生效的关键线索。
func persistSetting(repo *store.Repository, key, value string) {
	if repo == nil {
		logger.Warn("持久化配置时仓储为空，已跳过", zap.String("key", key))
		return
	}
	if err := repo.SetSetting(key, value); err != nil {
		logger.Error("持久化系统配置项失败", zap.String("key", key), zap.Error(err))
	}
}

// GetConfig 获取当前系统配置的快照副本 (值拷贝，杜绝多协程并发读写 Data Race)
func GetConfig() Config {
	configLock.RLock()
	defer configLock.RUnlock()
	if GlobalConfig == nil {
		return Config{}
	}
	return *GlobalConfig
}

// UpdateConfig 更新系统运行时配置 (下载目录已锁死，不开放修改)
func UpdateConfig(repo *store.Repository, maxConcurrent, delayMs int, cookie string, autoSync bool, logLevel string, fileThreads, crawlerThreads int) {
	configLock.Lock()
	defer configLock.Unlock()

	if GlobalConfig == nil {
		logger.Warn("系统配置尚未初始化，忽略配置更新请求")
		return
	}

	if maxConcurrent > 0 {
		GlobalConfig.MaxConcurrent = maxConcurrent
		persistSetting(repo, "max_concurrent", strconv.Itoa(maxConcurrent))
	}
	if fileThreads >= 1 && fileThreads <= 32 {
		GlobalConfig.FileThreads = fileThreads
		persistSetting(repo, "file_threads", strconv.Itoa(fileThreads))
	}
	if crawlerThreads >= 1 && crawlerThreads <= 32 {
		GlobalConfig.CrawlerThreads = crawlerThreads
		persistSetting(repo, "crawler_threads", strconv.Itoa(crawlerThreads))
	}
	if delayMs >= 0 {
		GlobalConfig.RequestDelayMs = delayMs
		persistSetting(repo, "request_delay_ms", strconv.Itoa(delayMs))
	}
	GlobalConfig.CustomCookie = cookie
	if cookie == "" {
		persistSetting(repo, "custom_cookie", "")
	} else if enc, err := auth.EncryptSecret(cookie); err == nil {
		persistSetting(repo, "custom_cookie", enc)
	} else {
		logger.Error("加密 custom_cookie 失败，拒绝明文落盘并保留原有持久化值", zap.Error(err))
	}

	GlobalConfig.AutoSyncCategories = autoSync
	if autoSync {
		persistSetting(repo, "auto_sync_categories", "true")
	} else {
		persistSetting(repo, "auto_sync_categories", "false")
	}

	if logLevel != "" {
		GlobalConfig.LogLevel = strings.ToLower(logLevel)
		persistSetting(repo, "log_level", GlobalConfig.LogLevel)
		logger.SetLevel(GlobalConfig.LogLevel)
	}
	logger.Info("系统基础配置已更新并持久化",
		zap.Int("maxConcurrent", GlobalConfig.MaxConcurrent),
		zap.Int("fileThreads", GlobalConfig.FileThreads),
		zap.Int("crawlerThreads", GlobalConfig.CrawlerThreads),
		zap.Int("requestDelayMs", GlobalConfig.RequestDelayMs),
		zap.Bool("hasCustomCookie", strings.TrimSpace(cookie) != ""),
		zap.Int("customCookieLen", len(strings.TrimSpace(cookie))),
		zap.Bool("autoSyncCategories", autoSync),
		zap.String("logLevel", GlobalConfig.LogLevel),
	)
}

// UpdateExtendedSettings 更新 Phase 2 扩展配置（限速、CPU退避、自动解压、浏览器接管）
func UpdateExtendedSettings(repo *store.Repository, rateLimitKBps int, enableCPUThrottle, autoExtractZip, remainOriginZip, compatICSLitePort bool, customWSOrigins string) {
	configLock.Lock()
	defer configLock.Unlock()

	if GlobalConfig == nil {
		logger.Warn("系统配置尚未初始化，忽略扩展配置更新请求")
		return
	}
	if rateLimitKBps < 0 {
		rateLimitKBps = 0
	}
	GlobalConfig.RateLimitKBps = rateLimitKBps
	persistSetting(repo, "rate_limit_kbps", strconv.Itoa(rateLimitKBps))

	GlobalConfig.EnableCPUThrottle = enableCPUThrottle
	persistSetting(repo, "enable_cpu_throttle", strconv.FormatBool(enableCPUThrottle))

	GlobalConfig.AutoExtractZip = autoExtractZip
	persistSetting(repo, "auto_extract_zip", strconv.FormatBool(autoExtractZip))

	GlobalConfig.RemainOriginZip = remainOriginZip
	persistSetting(repo, "remain_origin_zip", strconv.FormatBool(remainOriginZip))

	GlobalConfig.CompatICSLitePort = compatICSLitePort
	persistSetting(repo, "compat_icslite_port", strconv.FormatBool(compatICSLitePort))

	GlobalConfig.CustomWSOrigins = strings.TrimSpace(customWSOrigins)
	persistSetting(repo, "custom_ws_origins", GlobalConfig.CustomWSOrigins)
	logger.Info("系统扩展配置已更新并持久化",
		zap.Int("rateLimitKbps", rateLimitKBps),
		zap.Bool("enableCpuThrottle", enableCPUThrottle),
		zap.Bool("autoExtractZip", autoExtractZip),
		zap.Bool("remainOriginZip", remainOriginZip),
		zap.Bool("compatIcsLitePort", compatICSLitePort),
		zap.String("customWsOrigins", GlobalConfig.CustomWSOrigins),
	)
}

// SetUseICSLiteEngine 切换并持久化爬虫中心“优先使用 ICSLite 新引擎”开关
func SetUseICSLiteEngine(repo *store.Repository, enabled bool) {
	configLock.Lock()
	defer configLock.Unlock()

	if GlobalConfig != nil {
		GlobalConfig.UseICSLiteEngine = enabled
	}
	if repo != nil {
		persistSetting(repo, "crawler_use_icslite_engine", strconv.FormatBool(enabled))
	}
	logger.Info("爬虫引擎开关已更新", zap.Bool("useICSLiteEngine", enabled))
}

// SplitCustomWSOrigins 解析逗号或分号分隔的自定义 WS Origin 主机列表
func SplitCustomWSOrigins(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	raw = strings.ReplaceAll(raw, ";", ",")
	parts := strings.Split(raw, ",")
	var out []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}
