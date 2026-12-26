package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCaptureLoginPayloadWithHeadlessBrowser(t *testing.T) {
	browserPath, err := findLoginBrowser()
	if err != nil {
		t.Skipf("没有可用的 Chromium 浏览器: %v", err)
	}

	payload := base64.StdEncoding.EncodeToString([]byte(`{"mtoken":"bridge-mtoken-42"}`))
	var mu sync.Mutex
	var loginUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/login" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		loginUA = r.UserAgent()
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body><script>
setTimeout(function () {
  var payload = '` + payload + `';
  var uaOk = /windowsprogram/i.test(navigator.userAgent);
  if (window.external && typeof window.external.intoProgram === "function") {
    window.external.intoProgram(uaOk ? payload : "ua-missing");
  } else {
    document.title = "NO_BRIDGE";
  }
}, 150);
</script></body></html>`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	got, err := captureLoginPayloadWithBrowser(ctx, browserPath, srv.URL+"/login", []string{"--headless=new", "--disable-gpu", "--no-first-run"})
	if err != nil {
		t.Fatalf("capture failed: %v", err)
	}
	if got != payload {
		t.Fatalf("payload mismatch: got %q want %q", got, payload)
	}
	mtoken, err := ParseIntoProgramPayload(got)
	if err != nil || mtoken != "bridge-mtoken-42" {
		t.Fatalf("ParseIntoProgramPayload = %q, %v", mtoken, err)
	}
	mu.Lock()
	ua := loginUA
	mu.Unlock()
	if !strings.Contains(ua, loginBridgeUAKeyword) {
		t.Fatalf("UA 缺少 %q: %q", loginBridgeUAKeyword, ua)
	}
}

func TestStartInteractiveLoginFlow(t *testing.T) {
	ts := newTestTokenServer(t, func(n int, req capturedRequest, w http.ResponseWriter) {
		writeJSON(w, goldenTokenResponse("sso-uuid-window", "t3-window"))
	})
	a, _ := newTestAuth(t)
	a.SetEndpoints(ts.srv.URL, "")
	setAuthDeviceID(a, "DEV-WINDOW")

	payload := base64.StdEncoding.EncodeToString([]byte(`{"mtoken":"mtoken-window-1"}`))
	started := make(chan struct{})
	release := make(chan struct{})
	a.loginBrowser = func() (string, error) { return "stub-browser", nil }
	a.loginCapture = func(ctx context.Context, browserPath, loginURL string) (string, error) {
		if browserPath != "stub-browser" {
			t.Errorf("browserPath = %q, want stub-browser", browserPath)
		}
		if !strings.Contains(loginURL, "uniportal") {
			t.Errorf("loginURL = %q", loginURL)
		}
		close(started)
		select {
		case <-release:
			return payload, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	nonce, err := a.NewLoginNonce()
	if err != nil {
		t.Fatalf("NewLoginNonce: %v", err)
	}
	if err := a.StartInteractiveLogin(a.BuildLoginURL("zh"), nonce); err != nil {
		t.Fatalf("StartInteractiveLogin: %v", err)
	}
	<-started
	if st := a.GetStatus(); !st.LoginPending {
		t.Fatalf("expected loginPending=true, got %+v", st)
	}
	if err := a.StartInteractiveLogin(a.BuildLoginURL("zh"), "another"); !errors.Is(err, ErrInteractiveLoginPending) {
		t.Fatalf("expected ErrInteractiveLoginPending, got %v", err)
	}

	close(release)
	deadline := time.Now().Add(5 * time.Second)
	var st AuthStatus
	for {
		st = a.GetStatus()
		if !st.LoginPending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("interactive login did not finish: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !st.LoggedIn || st.LoginError != "" || st.UserName == "" {
		t.Fatalf("unexpected status after interactive login: %+v", st)
	}
	if ts.requestCount() != 1 {
		t.Fatalf("token exchange count = %d, want 1", ts.requestCount())
	}
	if got := ts.lastRequest().Body["mtoken"]; got != "mtoken-window-1" {
		t.Fatalf("exchanged mtoken = %v, want mtoken-window-1", got)
	}
}

func TestInteractiveLoginWindowClosedReportsError(t *testing.T) {
	a, _ := newTestAuth(t)
	a.loginBrowser = func() (string, error) { return "stub-browser", nil }
	started := make(chan struct{})
	a.loginCapture = func(ctx context.Context, browserPath, loginURL string) (string, error) {
		close(started)
		return "", errors.New("登录窗口已关闭，未收到登录结果")
	}
	nonce, err := a.NewLoginNonce()
	if err != nil {
		t.Fatalf("NewLoginNonce: %v", err)
	}
	if err := a.StartInteractiveLogin(a.BuildLoginURL("zh"), nonce); err != nil {
		t.Fatalf("StartInteractiveLogin: %v", err)
	}
	<-started
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := a.GetStatus()
		if !st.LoginPending {
			if st.LoggedIn {
				t.Fatalf("must not be logged in: %+v", st)
			}
			if !strings.Contains(st.LoginError, "登录窗口已关闭") {
				t.Fatalf("loginError = %q", st.LoginError)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending did not clear: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCancelInteractiveLogin(t *testing.T) {
	a, _ := newTestAuth(t)
	a.loginBrowser = func() (string, error) { return "stub-browser", nil }
	started := make(chan struct{})
	cancelled := make(chan struct{})
	a.loginCapture = func(ctx context.Context, browserPath, loginURL string) (string, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return "", ctx.Err()
	}
	nonce, err := a.NewLoginNonce()
	if err != nil {
		t.Fatalf("NewLoginNonce: %v", err)
	}
	if err := a.StartInteractiveLogin(a.BuildLoginURL("zh"), nonce); err != nil {
		t.Fatalf("StartInteractiveLogin: %v", err)
	}
	<-started
	a.CancelInteractiveLogin()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatalf("capture did not observe cancellation")
	}
	// 给收尾协程一点时间，确认取消后不残留 pending 或错误
	time.Sleep(50 * time.Millisecond)
	st := a.GetStatus()
	if st.LoginPending || st.LoginError != "" || st.LoggedIn {
		t.Fatalf("unexpected status after cancel: %+v", st)
	}
}

func TestStartInteractiveLoginWithoutBrowser(t *testing.T) {
	a, _ := newTestAuth(t)
	a.loginBrowser = func() (string, error) { return "", ErrNoLoginBrowser }
	nonce, err := a.NewLoginNonce()
	if err != nil {
		t.Fatalf("NewLoginNonce: %v", err)
	}
	err = a.StartInteractiveLogin(a.BuildLoginURL("zh"), nonce)
	if !errors.Is(err, ErrNoLoginBrowser) {
		t.Fatalf("expected ErrNoLoginBrowser, got %v", err)
	}
	if a.IsInteractiveLoginPending() {
		t.Fatalf("pending must stay false")
	}
}
