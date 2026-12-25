package crawler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsRetryableHTTPStatus(t *testing.T) {
	cases := []struct {
		code int
		body string
		want bool
	}{
		{http.StatusBadRequest, `{"code":10001,"msg":"BINDING_ERROR"}`, false},
		{http.StatusUnauthorized, `unauthorized`, false},
		{http.StatusForbidden, `forbidden`, false},
		{http.StatusNotFound, `not found`, false},
		{http.StatusForbidden, `ACCESS_RATE_API_USER_OVERHEAD_CODE`, true},
		{http.StatusRequestTimeout, ``, true},
		{http.StatusTooManyRequests, `too many requests`, true},
		{http.StatusInternalServerError, ``, true},
		{http.StatusBadGateway, ``, true},
		{http.StatusServiceUnavailable, ``, true},
		{http.StatusGatewayTimeout, ``, true},
	}
	for _, tc := range cases {
		if got := isRetryableHTTPStatus(tc.code, tc.body); got != tc.want {
			t.Errorf("isRetryableHTTPStatus(%d, %q) = %v, want %v", tc.code, tc.body, got, tc.want)
		}
	}
}

func TestHttpClient_NonRetryable4xxDoesNotRetryOrAffectLimiter(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":10001,"msg":"BINDING_ERROR"}`))
	}))
	defer ts.Close()

	hc := NewHttpClient()
	limiter := NewAdaptiveRateLimiter(8)
	hc.SetLimiter(limiter)

	start := time.Now()
	_, err := hc.DoRequest(context.Background(), http.MethodGet, ts.URL, nil, "")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error for 400 response, got nil")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 request attempt for non-retryable 400, got %d", hits.Load())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected fast failure without backoff, took %v", elapsed)
	}
	if limiter.GetLimit() != 8 {
		t.Fatalf("expected limiter concurrency to remain 8, got %d", limiter.GetLimit())
	}
	waitStart := time.Now()
	if err := limiter.WaitCooldown(context.Background()); err != nil {
		t.Fatalf("WaitCooldown failed: %v", err)
	}
	if time.Since(waitStart) > 50*time.Millisecond {
		t.Fatalf("expected no global cooldown after non-retryable 400, waited %v", time.Since(waitStart))
	}
}

func TestHttpClient_Retryable5xxRecoversOnRetry(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("temporary unavailable"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer ts.Close()

	hc := NewHttpClient()
	hc.SetLimiter(nil)

	body, err := hc.DoRequest(context.Background(), http.MethodGet, ts.URL, nil, "")
	if err != nil {
		t.Fatalf("expected retry to recover, got err: %v", err)
	}
	if string(body) != "ok" || hits.Load() != 2 {
		t.Fatalf("expected body=\"ok\" and 2 attempts, got body=%q hits=%d", string(body), hits.Load())
	}
}

func TestHttpClient_CanceledContextDoesNotPenalizeLimiter(t *testing.T) {
	started := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer ts.Close()

	hc := NewHttpClient()
	limiter := NewAdaptiveRateLimiter(8)
	hc.SetLimiter(limiter)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()

	_, err := hc.DoRequest(ctx, http.MethodGet, ts.URL, nil, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if limiter.GetLimit() != 8 {
		t.Fatalf("expected canceled request not to penalize limiter, got limit=%d", limiter.GetLimit())
	}
}
