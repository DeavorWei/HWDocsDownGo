package houp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func rCtx() context.Context {
	return context.Background()
}

func TestConvertToPBIIDAndClient(t *testing.T) {
	if got := ConvertToPBIID("12345", "1"); got != "PBI2-12345" {
		t.Fatalf("expected PBI2-12345, got %s", got)
	}
	if got := ConvertToPBIID("12345", "0"); got != "PBI1-12345" {
		t.Fatalf("expected PBI1-12345, got %s", got)
	}
	if got := ConvertToPBIID("PBI2-999", "0"); got != "PBI2-999" {
		t.Fatalf("expected PBI2-999 unchanged, got %s", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("lang") != "zh" {
			t.Errorf("expected lang=zh header")
		}
		_, _ = w.Write([]byte(`{"data":["CloudEngine"]}`))
	}))
	defer srv.Close()

	c := NewClient(nil, nil)
	c.SetBaseURLs(srv.URL, srv.URL+"/softver")
	res, err := c.Suggest(context.Background(), "Cloud")
	if err != nil || len(res) == 0 {
		t.Fatalf("Suggest failed: %v %s", err, string(res))
	}
}
