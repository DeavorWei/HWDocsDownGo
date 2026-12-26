package store

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/glebarez/sqlite"
	"go.uber.org/zap"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"hwdocsdown/internal/logger"
)

var DB *gorm.DB

// InitDB 初始化纯 Go SQLite 数据库
func InitDB(dbPath string) (*gorm.DB, error) {
	start := time.Now()
	logger.Info("开始初始化 SQLite 数据库", zap.String("dbPath", dbPath))
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		logger.Error("初始化 SQLite 数据库失败: 创建数据库目录失败",
			zap.String("dbPath", dbPath), zap.String("dir", dir), zap.Error(err))
		return nil, fmt.Errorf("创建数据库目录失败: %w", err)
	}

	// 配置 DSN 启用 WAL 模式与 10000ms 忙等待超时，解决并发写锁冲突
	dsn := fmt.Sprintf("%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)", dbPath)

	// 将 GORM 日志设为 Silent，彻底屏蔽超长 Slow SQL 刷屏
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		logger.Error("初始化 SQLite 数据库失败: 打开数据库失败", zap.String("dbPath", dbPath), zap.Error(err))
		return nil, fmt.Errorf("打开 SQLite 数据库失败: %w", err)
	}

	// 限制连接池：SQLite 单文件写入机制下设置单写连接池，防止写锁并发争用
	sqlDB, err := db.DB()
	if err == nil {
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
	} else {
		logger.Warn("初始化 SQLite 数据库: 获取底层连接失败，跳过连接池限制", zap.String("dbPath", dbPath), zap.Error(err))
	}

	// 自动迁移所有模型
	err = db.AutoMigrate(
		&Category{},
		&ProductLine{},
		&Product{},
		&SubModel{},
		&Version{},
		&Document{},
		&DownloadTask{},
		&LocalLibrary{},
		&Certificate{},
		&FavoriteDoc{},
		&OfflineQueueItem{},
		&Setting{},
	)
	if err != nil {
		logger.Error("初始化 SQLite 数据库失败: 表结构迁移失败", zap.String("dbPath", dbPath), zap.Error(err))
		return nil, fmt.Errorf("数据库表迁移失败: %w", err)
	}

	DB = db
	logger.Info("SQLite 数据库初始化与表迁移成功", zap.String("dbPath", dbPath), zap.Duration("elapsed", time.Since(start)))
	return db, nil
}
