package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"hwdocsdown/internal/store"
)

func TestUniportalExchangeAndInvalidate(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "auth.db")
	db, err := store.InitDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	repo := store.NewRepository(db)

	var respCode interface{} = 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": respCode,
				"data": map[string]interface{}{
					"ssouuid": "uuid-abc",
					"token": map[string]string{
						"uid":             "u100",
						"hwssotinter3":    "t3",
						"authmethod":      "pwd",
						"hwsso_uniportal": "up",
						"suid":            "s1",
					},
					"userinfo": map[string]string{
						"uid":      "u100",
						"userName": "Alice",
					},
				},
			})
		case "/logout":
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	a := NewUniportalAuth(repo)
	a.SetEndpoints(srv.URL+"/token", srv.URL+"/logout")

	nonce, err := a.NewLoginNonce()
	if err != nil {
		t.Fatal(err)
	}
	if !a.VerifyAndConsumeNonce(nonce) {
		t.Fatal("expected valid nonce to succeed once")
	}
	if a.VerifyAndConsumeNonce(nonce) {
		t.Fatal("expected nonce to be single-use")
	}

	if err := a.ExchangeMToken(context.Background(), "mt-secret-1"); err != nil {
		t.Fatalf("ExchangeMToken failed: %v", err)
	}
	if got := a.GetSSOUUID(); got != "uuid-abc" {
		t.Fatalf("unexpected ssouuid: %q", got)
	}
	if !strings.Contains(a.GetSSOCookie(), "hwssotinter3=t3") {
		t.Fatalf("unexpected cookie: %q", a.GetSSOCookie())
	}
	if st := a.GetStatus(); !st.LoggedIn || st.UserName != "Alice" {
		t.Fatalf("unexpected status: %+v", st)
	}

	// Simulate IDC-03-00018 invalidation
	respCode = "IDC-03-00018"
	if err := a.ExchangeMToken(context.Background(), "mt-expired"); err == nil {
		t.Fatal("expected invalidation error")
	}
	if a.GetSSOUUID() != "" || a.GetStatus().LoggedIn {
		t.Fatal("expected credentials cleared after IDC-03-00018")
	}
}
