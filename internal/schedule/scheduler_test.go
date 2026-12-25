package schedule

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hwdocsdown/internal/store"
)

func TestSQLiteHotBackupAndRetention(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "main.db")
	backupDir := filepath.Join(tmp, "backups")
	db, err := store.InitDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	repo := store.NewRepository(db)
	_ = repo.SetSetting("k", "v")

	s := NewScheduler(repo, nil, nil, backupDir)
	msg, err := s.RunBackupAndCRL(context.Background())
	if err != nil || msg == "" {
		t.Fatalf("RunBackupAndCRL failed: %v", err)
	}

	// Verify retention keeps at most 5
	for i := 0; i < 7; i++ {
		name := filepath.Join(backupDir, time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC).Format("20060102_150405")+".db")
		_ = os.WriteFile(name, []byte("old"), 0644)
	}
	pruneOldBackups(backupDir, 5)
	entries, _ := os.ReadDir(backupDir)
	if len(entries) != 5 {
		t.Fatalf("expected 5 backups retained, got %d", len(entries))
	}
}
