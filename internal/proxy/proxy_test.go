package proxy

import (
	"net/http"
	"net/url"
	"path/filepath"
	"testing"

	"hwdocsdown/internal/store"
)

func TestProxyManagerModesAndPersistence(t *testing.T) {
	db, err := store.InitDB(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	repo := store.NewRepository(db)
	m := NewManager(repo)

	if err := m.Update(ModeManual, "http://127.0.0.1:8888", "alice", "secret", false); err != nil {
		t.Fatal(err)
	}
	cfg := m.GetConfig()
	if cfg.Mode != ModeManual || !cfg.HasPassword || cfg.Password != "" {
		t.Fatalf("expected password masked, got %+v", cfg)
	}

	target, _ := url.Parse("https://support.huawei.com/enterprise")
	pu, err := GlobalProxyFunc(&http.Request{URL: target})
	if err != nil || pu == nil || pu.Host != "127.0.0.1:8888" {
		t.Fatalf("unexpected proxy url: %v err=%v", pu, err)
	}
	if pu.User.Username() != "alice" {
		t.Fatalf("expected proxy user alice, got %v", pu.User)
	}

	// Localhost must bypass proxy
	localTarget, _ := url.Parse("http://127.0.0.1:8088/api/settings")
	puLocal, err := GlobalProxyFunc(&http.Request{URL: localTarget})
	if err != nil || puLocal != nil {
		t.Fatalf("expected localhost bypass, got %v err=%v", puLocal, err)
	}

	_ = m.Update(ModeNone, "", "", "", false)
	puNone, _ := GlobalProxyFunc(&http.Request{URL: target})
	if puNone != nil {
		t.Fatalf("expected ModeNone nil proxy, got %v", puNone)
	}
}
