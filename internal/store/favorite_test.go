package store

import (
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestFavoriteMaxLimitAndExtendedFields(t *testing.T) {
	db, err := InitDB(filepath.Join(t.TempDir(), "fav.db"))
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	repo := NewRepository(db)

	for i := 0; i < MaxFavoriteDocs-1; i++ {
		err := repo.AddFavorite(&FavoriteDoc{
			NID:             fmt.Sprintf("FAV_%03d", i),
			DocName:         "Doc",
			LibType:         "HDX",
			ProjectID:       "PROJ1",
			IssueDate:       "2026-01-01",
			FavoriteV:       "1",
			BrowseURL:       "https://support.huawei.com/doc",
			LatestBrowseURL: "https://support.huawei.com/doc/v2",
			RelativePath:    "resources/index.html",
		})
		if err != nil {
			t.Fatalf("AddFavorite #%d failed: %v", i, err)
		}
	}

	// 在 199 条边界上并发发起 8 次新增，严格仅允许 1 条成功（总量恒为 200）
	var okCount atomic.Int32
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if err := repo.AddFavorite(&FavoriteDoc{
				NID:     fmt.Sprintf("FAV_RACE_%d", idx),
				DocName: "Race Doc",
			}); err == nil {
				okCount.Add(1)
			}
		}(g)
	}
	wg.Wait()
	if okCount.Load() != 1 {
		t.Fatalf("expected exactly 1 concurrent insert to succeed at 199/200 cap, got %d", okCount.Load())
	}

	allFavs, err := repo.GetAllFavorites()
	if err != nil || len(allFavs) != MaxFavoriteDocs {
		t.Fatalf("expected exactly %d favorites, got %d (err=%v)", MaxFavoriteDocs, len(allFavs), err)
	}
	foundLatestURL := false
	for _, f := range allFavs {
		if f.NID == "FAV_000" && f.LatestBrowseURL == "https://support.huawei.com/doc/v2" {
			foundLatestURL = true
			break
		}
	}
	if !foundLatestURL {
		t.Fatal("expected LatestBrowseURL persisted and round-tripped")
	}

	if !repo.HasFavorite("FAV_000") {
		t.Fatal("expected HasFavorite(FAV_000) == true")
	}

	// 更新已有收藏不应触发上限错误
	if err := repo.AddFavorite(&FavoriteDoc{NID: "FAV_000", DocName: "Updated"}); err != nil {
		t.Fatalf("updating existing favorite at cap should succeed: %v", err)
	}

	// 新增第 201 条必须被上限拦截
	if err := repo.AddFavorite(&FavoriteDoc{NID: "FAV_OVERFLOW", DocName: "Too Many"}); err == nil {
		t.Fatal("expected 201st favorite rejected by 200 cap")
	}
}
