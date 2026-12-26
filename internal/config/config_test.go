package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hwdocsdown/internal/store"
)

func newConfigTestRepo(t *testing.T) *store.Repository {
	t.Helper()
	origDB := store.DB
	origCfg := GlobalConfig
	t.Cleanup(func() {
		store.DB = origDB
		configLock.Lock()
		GlobalConfig = origCfg
		configLock.Unlock()
	})
	db, err := store.InitDB(filepath.Join(t.TempDir(), "cfg.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return store.NewRepository(db)
}

func TestInitGetAndUpdateConfigPersistenceAndEncryptedCookie(t *testing.T) {
	// 切换到临时目录，确保 InitConfig 不污染主仓库目录
	tmpWD := t.TempDir()
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpWD); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWD) }()

	// 未初始化前 GetConfig 返回零值
	configLock.Lock()
	GlobalConfig = nil
	configLock.Unlock()
	if zero := GetConfig(); zero.Port != 0 {
		t.Fatalf("expected zero config before init, got %+v", zero)
	}

	repo := newConfigTestRepo(t)
	cfg := InitConfig(repo)
	if cfg.Port != 8088 || cfg.MaxConcurrent != 5 || cfg.FileThreads != 1 || cfg.CrawlerThreads != 8 || !cfg.UseICSLiteEngine || !cfg.EnableCPUThrottle || !cfg.RemainOriginZip || !cfg.CompatICSLitePort {
		t.Fatalf("unexpected default config: %+v", cfg)
	}

	// 验证 GetConfig 返回值拷贝而非共享指针
	snap := GetConfig()
	snap.MaxConcurrent = 99
	if GetConfig().MaxConcurrent != 5 {
		t.Fatal("GetConfig snapshot mutation leaked into GlobalConfig")
	}

	// 更新基础配置与加密 Cookie
	secretCookie := "HWSESSION=super-secret-value-12345"
	UpdateConfig(repo, 9, 250, secretCookie, false, "DEBUG", 4, 12)
	got := GetConfig()
	if got.MaxConcurrent != 9 || got.RequestDelayMs != 250 || got.CustomCookie != secretCookie || got.AutoSyncCategories || got.LogLevel != "debug" || got.FileThreads != 4 || got.CrawlerThreads != 12 {
		t.Fatalf("unexpected updated config: %+v", got)
	}

	// 数据库中持久化值绝不可为明文 Cookie
	rawStored := repo.GetSetting("custom_cookie", "")
	if rawStored == "" || rawStored == secretCookie || strings.Contains(rawStored, "super-secret-value") {
		t.Fatalf("custom_cookie must be encrypted at rest, got %q", rawStored)
	}

	// 重新 InitConfig 必须能正确解密还原 Cookie 与所有配置项
	reloaded := InitConfig(repo)
	if reloaded.CustomCookie != secretCookie || reloaded.MaxConcurrent != 9 || reloaded.FileThreads != 4 || reloaded.CrawlerThreads != 12 || reloaded.LogLevel != "debug" || reloaded.AutoSyncCategories {
		t.Fatalf("reloaded config mismatch: %+v", reloaded)
	}

	// 清空 Cookie 必须同步清空数据库值；越界线程数（0 / 99）保持原值不变
	UpdateConfig(repo, 0, -1, "", true, "", 0, 99)
	afterClear := GetConfig()
	if afterClear.CustomCookie != "" || repo.GetSetting("custom_cookie", "x") != "" {
		t.Fatal("clearing custom_cookie failed")
	}
	if afterClear.MaxConcurrent != 9 || afterClear.FileThreads != 4 || afterClear.CrawlerThreads != 12 || afterClear.RequestDelayMs != 250 || !afterClear.AutoSyncCategories {
		t.Fatalf("out-of-range updates should preserve previous valid values: %+v", afterClear)
	}
}

func TestUpdateExtendedSettingsAndEngineToggle(t *testing.T) {
	tmpWD := t.TempDir()
	oldWD, _ := os.Getwd()
	_ = os.Chdir(tmpWD)
	defer func() { _ = os.Chdir(oldWD) }()

	repo := newConfigTestRepo(t)
	InitConfig(repo)

	// 负限速自动归零
	UpdateExtendedSettings(repo, -100, false, true, false, false, "  corp.local ; dev.huawei.com ")
	got := GetConfig()
	if got.RateLimitKBps != 0 || got.EnableCPUThrottle || !got.AutoExtractZip || got.RemainOriginZip || got.CompatICSLitePort || got.CustomWSOrigins != "corp.local ; dev.huawei.com" {
		t.Fatalf("unexpected extended settings: %+v", got)
	}

	UpdateExtendedSettings(repo, 2048, true, true, true, true, "a.local,b.local")
	reloaded := InitConfig(repo)
	if reloaded.RateLimitKBps != 2048 || !reloaded.EnableCPUThrottle || !reloaded.AutoExtractZip || !reloaded.RemainOriginZip || !reloaded.CompatICSLitePort {
		t.Fatalf("reloaded extended settings mismatch: %+v", reloaded)
	}

	SetUseICSLiteEngine(repo, false)
	if GetConfig().UseICSLiteEngine {
		t.Fatal("expected UseICSLiteEngine=false")
	}
	reloaded2 := InitConfig(repo)
	if reloaded2.UseICSLiteEngine {
		t.Fatal("expected reloaded UseICSLiteEngine=false")
	}
}

func TestSplitCustomWSOriginsAndResolveDataRootDir(t *testing.T) {
	if got := SplitCustomWSOrigins("   "); got != nil {
		t.Fatalf("expected nil for blank origins, got %v", got)
	}
	got := SplitCustomWSOrigins(" a.corp.local ; b.corp.local, , c.huawei.com ")
	if len(got) != 3 || got[0] != "a.corp.local" || got[1] != "b.corp.local" || got[2] != "c.huawei.com" {
		t.Fatalf("unexpected SplitCustomWSOrigins result: %v", got)
	}

	if !isTempOrGoBuildDir(filepath.Join(os.TempDir(), "sub")) {
		t.Fatal("expected TempDir subdir detected as temp/go-build dir")
	}
	if !isTempOrGoBuildDir(`C:\Users\dev\AppData\Local\Temp\go-build12345\b001`) {
		t.Fatal("expected go-build path detected")
	}
	if isTempOrGoBuildDir(`D:\Apps\HWDocsDownGo`) {
		t.Fatal("regular install path should NOT be classified as temp/go-build")
	}

	// 当前工作目录已存在 ./HWDDGoData 时优先返回 ./HWDDGoData
	tmpWD := t.TempDir()
	oldWD, _ := os.Getwd()
	_ = os.Chdir(tmpWD)
	defer func() { _ = os.Chdir(oldWD) }()
	_ = os.MkdirAll(filepath.Join(tmpWD, dataRootDirName), 0755)
	if root := ResolveDataRootDir(); filepath.Clean(root) != dataRootDirName {
		t.Fatalf("expected %q when CWD contains HWDDGoData, got %q", dataRootDirName, root)
	}
}
