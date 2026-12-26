package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hwdocsdown/internal/store"
)

type capturedRequest struct {
	Method      string
	Path        string
	ContentType string
	UserAgent   string
	Cookies     []string
	Headers     http.Header
	Body        map[string]interface{}
	RawBody     string
}

type testTokenServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	requests []capturedRequest
}

func newTestTokenServer(t *testing.T, respond func(n int, req capturedRequest, w http.ResponseWriter)) *testTokenServer {
	t.Helper()
	ts := &testTokenServer{}
	ts.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]interface{}
		_ = json.Unmarshal(raw, &body)
		req := capturedRequest{
			Method:      r.Method,
			Path:        r.URL.Path,
			ContentType: r.Header.Get("Content-Type"),
			UserAgent:   r.Header.Get("User-Agent"),
			Cookies:     append([]string(nil), r.Header.Values("Cookie")...),
			Headers:     r.Header.Clone(),
			Body:        body,
			RawBody:     string(raw),
		}
		ts.mu.Lock()
		n := len(ts.requests)
		ts.requests = append(ts.requests, req)
		ts.mu.Unlock()
		respond(n, req, w)
	}))
	t.Cleanup(ts.srv.Close)
	return ts
}

func (ts *testTokenServer) requestCount() int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return len(ts.requests)
}

func (ts *testTokenServer) requestAt(i int) capturedRequest {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.requests[i]
}

func (ts *testTokenServer) lastRequest() capturedRequest {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.requests) == 0 {
		return capturedRequest{}
	}
	return ts.requests[len(ts.requests)-1]
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newTestAuth(t *testing.T) (*UniportalAuth, *store.Repository) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "auth.db")
	db, err := store.InitDB(dbPath)
	if err != nil {
		t.Fatalf("InitDB failed: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	repo := store.NewRepository(db)
	return NewUniportalAuth(repo), repo
}

func setAuthDeviceID(a *UniportalAuth, id string) {
	a.mu.Lock()
	a.deviceID = id
	a.mu.Unlock()
}

// goldenTokenResponse 返回与真实华为 ICSLite 26.2603.3 OAuth2 接口一致的结构：
// data.ssouuid + data.token.token + data.token.userinfo
func goldenTokenResponse(ssouuid, hwssotinter3 string) map[string]interface{} {
	return map[string]interface{}{
		"code": 0,
		"msg":  "success",
		"data": map[string]interface{}{
			"ssouuid": ssouuid,
			"token": map[string]interface{}{
				"token": map[string]interface{}{
					"uid":             "u100",
					"hwssotinter3":    hwssotinter3,
					"authmethod":      "pwd",
					"hwsso_uniportal": "up",
					"suid":            "suid-100",
				},
				"userinfo": map[string]interface{}{
					"uid":            "u100",
					"uuid":           "uu-100",
					"tenantPublicId": "tenant-100",
					"displayNameCn":  "张三",
					"displayNameEn":  "Zhang San",
				},
			},
		},
	}
}

func TestExchangeMTokenGoldenNestedSchema(t *testing.T) {
	a, repo := newTestAuth(t)
	setAuthDeviceID(a, "device-abc123")

	ts := newTestTokenServer(t, func(_ int, _ capturedRequest, w http.ResponseWriter) {
		writeJSON(w, goldenTokenResponse("uuid-abc", "t3-golden"))
	})
	a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")

	if err := a.ExchangeMToken(context.Background(), "mt-secret-1"); err != nil {
		t.Fatalf("ExchangeMToken failed: %v", err)
	}

	req := ts.lastRequest()
	if req.Method != http.MethodPost {
		t.Fatalf("expected POST, got %s", req.Method)
	}
	if req.ContentType != "application/json; charset=utf-8" {
		t.Fatalf("unexpected Content-Type: %q", req.ContentType)
	}
	if !strings.Contains(req.UserAgent, "ICS Lite / 26.2603.3") {
		t.Fatalf("unexpected User-Agent: %q", req.UserAgent)
	}
	if got := req.Body["mtoken"]; got != "mt-secret-1" {
		t.Fatalf("unexpected mtoken in body: %#v", got)
	}
	if got := req.Body["deviceId"]; got != "device-abc123" {
		t.Fatalf("unexpected deviceId in body: %#v", got)
	}
	if got := req.Body["version"]; got != ClientVersion {
		t.Fatalf("unexpected version in body: %#v", got)
	}
	if ClientVersion != "ICS Lite:26.2603.3" {
		t.Fatalf("unexpected ClientVersion constant: %q", ClientVersion)
	}
	if got, ok := req.Body["clientIp"].(string); !ok || got != GetLocalIPv4() {
		t.Fatalf("unexpected clientIp in body: %#v (want %q)", req.Body["clientIp"], GetLocalIPv4())
	}

	if got := a.GetSSOUUID(); got != "uuid-abc" {
		t.Fatalf("unexpected ssouuid: %q", got)
	}
	cookie := a.GetSSOCookie()
	for _, want := range []string{"uid=u100", "hwssotinter3=t3-golden", "authmethod=pwd", "hwsso_uniportal=up", "suid=suid-100"} {
		if !strings.Contains(cookie, want) {
			t.Fatalf("cookie %q missing %q", cookie, want)
		}
	}

	st := a.GetStatus()
	if !st.LoggedIn || !st.HasMToken || !st.HasSSOUUID {
		t.Fatalf("unexpected login status: %+v", st)
	}
	if st.UID != "u100" {
		t.Fatalf("unexpected uid: %q", st.UID)
	}
	if st.UserName != "张三" {
		t.Fatalf("expected displayNameCn preference, got %q", st.UserName)
	}
	if st.DeviceID != "device-abc123" {
		t.Fatalf("unexpected deviceId: %q", st.DeviceID)
	}
	if !strings.Contains(st.LoginURL, "v=ICS+Lite%3A26.2603.3") {
		t.Fatalf("login URL does not encode client version: %s", st.LoginURL)
	}

	if got := repo.GetSetting(settingDeviceID, ""); got != "device-abc123" {
		t.Fatalf("deviceId not persisted, got %q", got)
	}
	dec, err := DecryptSecret(repo.GetSetting(settingMToken, ""))
	if err != nil || dec != "mt-secret-1" {
		t.Fatalf("mtoken not persisted/encrypted correctly: dec=%q err=%v", dec, err)
	}
}

func TestExchangeMTokenUserInfoFallbacks(t *testing.T) {
	cases := []struct {
		name         string
		userInfo     map[string]interface{}
		token        map[string]interface{}
		wantUID      string
		wantUserName string
	}{
		{
			name:         "displayNameEn fallback",
			userInfo:     map[string]interface{}{"uid": "u-uid", "displayNameEn": "Alice En"},
			token:        map[string]interface{}{"uid": "u-token", "hwssotinter3": "t3"},
			wantUID:      "u-uid",
			wantUserName: "Alice En",
		},
		{
			name:         "userinfo uid fallback",
			userInfo:     map[string]interface{}{"uid": "u-uid"},
			token:        map[string]interface{}{"uid": "u-token", "hwssotinter3": "t3"},
			wantUID:      "u-uid",
			wantUserName: "u-uid",
		},
		{
			name:         "token uid fallback",
			userInfo:     map[string]interface{}{},
			token:        map[string]interface{}{"uid": "u-token", "hwssotinter3": "t3"},
			wantUID:      "u-token",
			wantUserName: "u-token",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestAuth(t)
			ts := newTestTokenServer(t, func(_ int, _ capturedRequest, w http.ResponseWriter) {
				writeJSON(w, map[string]interface{}{
					"code": 0,
					"msg":  "success",
					"data": map[string]interface{}{
						"ssouuid": "uuid-fallback",
						"token": map[string]interface{}{
							"token":    tc.token,
							"userinfo": tc.userInfo,
						},
					},
				})
			})
			a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")

			if err := a.ExchangeMToken(context.Background(), "mt-fallback"); err != nil {
				t.Fatalf("ExchangeMToken failed: %v", err)
			}
			st := a.GetStatus()
			if st.UID != tc.wantUID {
				t.Fatalf("UID=%q want %q", st.UID, tc.wantUID)
			}
			if st.UserName != tc.wantUserName {
				t.Fatalf("UserName=%q want %q", st.UserName, tc.wantUserName)
			}
		})
	}
}

func TestExchangeMTokenRejectsMissingInnerToken(t *testing.T) {
	cases := []struct {
		name string
		data map[string]interface{}
	}{
		{
			name: "flat token without nested token object",
			data: map[string]interface{}{
				"ssouuid": "uuid-should-not-be-enough",
				"token": map[string]interface{}{
					"uid":             "u100",
					"hwssotinter3":    "t3",
					"authmethod":      "pwd",
					"hwsso_uniportal": "up",
					"suid":            "s1",
				},
				"userinfo": map[string]interface{}{"uid": "u100", "displayNameCn": "张三"},
			},
		},
		{
			name: "nested empty token object",
			data: map[string]interface{}{
				"ssouuid": "uuid-should-not-be-enough",
				"token": map[string]interface{}{
					"token":    map[string]interface{}{},
					"userinfo": map[string]interface{}{"uid": "u100", "displayNameCn": "张三"},
				},
			},
		},
		{
			name: "missing token object",
			data: map[string]interface{}{
				"ssouuid": "uuid-should-not-be-enough",
				"token": map[string]interface{}{
					"userinfo": map[string]interface{}{"uid": "u100", "displayNameCn": "张三"},
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestAuth(t)
			ts := newTestTokenServer(t, func(_ int, _ capturedRequest, w http.ResponseWriter) {
				writeJSON(w, map[string]interface{}{"code": 0, "msg": "success", "data": tc.data})
			})
			a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")

			if err := a.ExchangeMToken(context.Background(), "mt-invalid"); err == nil {
				t.Fatal("expected ExchangeMToken to reject response without inner token fields")
			}
			a.mu.RLock()
			cookie, uuid, tokenExpZero := a.ssoCookie, a.ssoUUID, a.tokenExp.IsZero()
			a.mu.RUnlock()
			if cookie != "" {
				t.Fatalf("expected empty ssoCookie, got %q", cookie)
			}
			if uuid != "" {
				t.Fatalf("expected empty ssoUUID, got %q", uuid)
			}
			if !tokenExpZero {
				t.Fatal("expected tokenExp to remain unset")
			}
			if st := a.GetStatus(); st.HasSSOUUID {
				t.Fatalf("must not report SSO UUID for rejected payload: %+v", st)
			}
		})
	}
}

func TestExchangeMTokenInvalidCodeClearsCredentials(t *testing.T) {
	cases := []struct {
		name string
		resp map[string]interface{}
	}{
		{
			name: "code -1 with msg IDC-03-00018",
			resp: map[string]interface{}{"code": -1, "msg": "IDC-03-00018"},
		},
		{
			name: "code -1 with message IDC-03-00056",
			resp: map[string]interface{}{"code": -1, "message": "IDC-03-00056"},
		},
		{
			name: "invalid code in string code field",
			resp: map[string]interface{}{"code": "IDC-03-00022", "msg": "failed"},
		},
		{
			name: "invalid code in msg even when code is 0",
			resp: map[string]interface{}{"code": 0, "msg": "IDC-03-00015"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, repo := newTestAuth(t)
			ts := newTestTokenServer(t, func(n int, _ capturedRequest, w http.ResponseWriter) {
				if n == 0 {
					writeJSON(w, goldenTokenResponse("uuid-valid", "t3-valid"))
					return
				}
				writeJSON(w, tc.resp)
			})
			a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")

			if err := a.ExchangeMToken(context.Background(), "mt-valid"); err != nil {
				t.Fatalf("initial ExchangeMToken failed: %v", err)
			}
			if a.GetSSOCookie() == "" || a.GetSSOUUID() == "" {
				t.Fatal("expected initial credentials to be established")
			}

			if err := a.ExchangeMToken(context.Background(), "mt-invalid"); err == nil {
				t.Fatal("expected invalidation error")
			}
			a.mu.RLock()
			mtoken, mtokenExpZero, ssoUUID, ssoCookie := a.mtoken, a.mtokenExp.IsZero(), a.ssoUUID, a.ssoCookie
			a.mu.RUnlock()
			if mtoken != "" || !mtokenExpZero || ssoUUID != "" || ssoCookie != "" {
				t.Fatalf("credentials not cleared: mtoken=%q ssoUUID=%q ssoCookie=%q mtokenExpZero=%v", mtoken, ssoUUID, ssoCookie, mtokenExpZero)
			}
			if st := a.GetStatus(); st.LoggedIn || st.HasMToken || st.HasSSOUUID {
				t.Fatalf("expected logged-out status after invalidation: %+v", st)
			}
			if got := repo.GetSetting(settingMToken, ""); got != "" {
				t.Fatalf("stored mtoken not cleared: %q", got)
			}
		})
	}
}

func TestExchangeMTokenBusinessErrorUsesMsgOrMessage(t *testing.T) {
	cases := []struct {
		name string
		resp map[string]interface{}
		want string
	}{
		{
			name: "msg field",
			resp: map[string]interface{}{"code": -1, "msg": "temporary failure"},
			want: "temporary failure",
		},
		{
			name: "message field",
			resp: map[string]interface{}{"code": 500, "message": "server busy"},
			want: "server busy",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestAuth(t)
			ts := newTestTokenServer(t, func(_ int, _ capturedRequest, w http.ResponseWriter) {
				writeJSON(w, tc.resp)
			})
			a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")

			err := a.ExchangeMToken(context.Background(), "mt-err")
			if err == nil {
				t.Fatal("expected business error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
			if ts.requestCount() != 1 {
				t.Fatalf("expected exactly 1 request, got %d", ts.requestCount())
			}
		})
	}
}

func TestExchangeMTokenPersistsMTokenBeforeRequest(t *testing.T) {
	a, repo := newTestAuth(t)
	setAuthDeviceID(a, "device-persist")

	// 模拟网络层失败：服务端直接断开连接，请求本身无法完成。
	ts := newTestTokenServer(t, func(_ int, _ capturedRequest, w http.ResponseWriter) {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")

	if err := a.ExchangeMToken(context.Background(), "mt-transient-failure"); err == nil {
		t.Fatal("expected network error")
	}

	a.mu.RLock()
	mtoken, mtokenExp := a.mtoken, a.mtokenExp
	a.mu.RUnlock()
	if mtoken != "mt-transient-failure" {
		t.Fatalf("mtoken must be persisted before the HTTP request, got %q", mtoken)
	}
	if mtokenExp.IsZero() || !mtokenExp.After(time.Now()) {
		t.Fatalf("mtokenExp must be set before the HTTP request, got %v", mtokenExp)
	}
	dec, err := DecryptSecret(repo.GetSetting(settingMToken, ""))
	if err != nil || dec != "mt-transient-failure" {
		t.Fatalf("mtoken was not persisted to repository: dec=%q err=%v", dec, err)
	}
	if got := repo.GetSetting(settingDeviceID, ""); got != "device-persist" {
		t.Fatalf("deviceId was not persisted: %q", got)
	}
}

func TestBuildLoginURLEncodesClientVersion(t *testing.T) {
	a, _ := newTestAuth(t)
	setAuthDeviceID(a, "device-xyz")

	loginURL := a.BuildLoginURL("en")
	parsed, err := url.Parse(loginURL)
	if err != nil {
		t.Fatalf("invalid login URL %q: %v", loginURL, err)
	}
	q := parsed.Query()
	if got := q.Get("v"); got != ClientVersion {
		t.Fatalf("unexpected v query: %q", got)
	}
	if ClientVersion != "ICS Lite:26.2603.3" {
		t.Fatalf("unexpected ClientVersion constant: %q", ClientVersion)
	}
	if got := q.Get("lang"); got != "en" {
		t.Fatalf("unexpected lang query: %q", got)
	}
	if got := q.Get("deviceId"); got != "device-xyz" {
		t.Fatalf("unexpected deviceId query: %q", got)
	}
	if !strings.Contains(loginURL, "v=ICS+Lite%3A26.2603.3") {
		t.Fatalf("expected URL-escaped client version in %s", loginURL)
	}

	if got, want := a.GetStatus().LoginURL, a.BuildLoginURL("zh"); got != want {
		t.Fatalf("status loginURL=%q want %q", got, want)
	}
	if !strings.Contains(a.GetStatus().LoginURL, "lang=zh") {
		t.Fatalf("status loginURL must default to zh: %s", a.GetStatus().LoginURL)
	}
	if !strings.Contains(a.GetStatus().LoginURL, "deviceId=device-xyz") {
		t.Fatalf("status loginURL missing deviceId: %s", a.GetStatus().LoginURL)
	}
}

func TestLogoutSendsJSONBodyWithoutCookie(t *testing.T) {
	a, _ := newTestAuth(t)
	setAuthDeviceID(a, "device-logout")

	ts := newTestTokenServer(t, func(_ int, req capturedRequest, w http.ResponseWriter) {
		if req.Path == "/logout" {
			w.WriteHeader(http.StatusOK)
			return
		}
		writeJSON(w, goldenTokenResponse("uuid-logout", "t3-logout"))
	})
	a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")

	if err := a.ExchangeMToken(context.Background(), "mt-logout"); err != nil {
		t.Fatalf("ExchangeMToken failed: %v", err)
	}
	if a.GetSSOCookie() == "" {
		t.Fatal("expected a valid SSO cookie before logout")
	}

	before := ts.requestCount()
	if err := a.Logout(context.Background()); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if got := ts.requestCount(); got != before+1 {
		t.Fatalf("expected exactly one logout request, got %d requests total", got)
	}

	req := ts.lastRequest()
	if req.Path != "/logout" {
		t.Fatalf("unexpected logout path: %q", req.Path)
	}
	if req.Method != http.MethodPost {
		t.Fatalf("expected POST logout, got %s", req.Method)
	}
	if req.ContentType != "application/json; charset=utf-8" {
		t.Fatalf("unexpected logout Content-Type: %q", req.ContentType)
	}
	if !strings.Contains(req.UserAgent, "ICS Lite / 26.2603.3") {
		t.Fatalf("unexpected logout User-Agent: %q", req.UserAgent)
	}
	if len(req.Cookies) != 0 {
		t.Fatalf("logout must not send Cookie header, got %v", req.Cookies)
	}
	if got := req.Headers.Get("Cookie"); got != "" {
		t.Fatalf("logout must not send Cookie header, got %q", got)
	}
	if got := req.Headers.Get("ssouuid"); got != "" {
		t.Fatalf("logout must not send ssouuid header, got %q", got)
	}
	if len(req.Body) != 5 {
		t.Fatalf("expected 5-field logout JSON body, got %d fields: %v", len(req.Body), req.Body)
	}
	want := map[string]string{
		"mtoken":   "mt-logout",
		"deviceId": "device-logout",
		"version":  ClientVersion,
		"ssouuid":  "uuid-logout",
	}
	for k, v := range want {
		if got := req.Body[k]; got != v {
			t.Fatalf("logout body field %q=%#v want %q", k, got, v)
		}
	}
	if got, ok := req.Body["clientIp"].(string); !ok || got != GetLocalIPv4() {
		t.Fatalf("unexpected logout clientIp: %#v", req.Body["clientIp"])
	}

	a.mu.RLock()
	mtoken, ssoCookie, ssoUUID := a.mtoken, a.ssoCookie, a.ssoUUID
	a.mu.RUnlock()
	if mtoken != "" || ssoCookie != "" || ssoUUID != "" {
		t.Fatalf("logout did not clear credentials: mtoken=%q cookie=%q uuid=%q", mtoken, ssoCookie, ssoUUID)
	}
	if st := a.GetStatus(); st.LoggedIn || st.HasMToken || st.HasSSOUUID {
		t.Fatalf("expected logged-out status after logout: %+v", st)
	}
	if got := a.GetStatus().DeviceID; got != GetDeviceID() {
		t.Fatalf("logout must reset deviceId to current machine id: got %q want %q", got, GetDeviceID())
	}
}

func TestLogoutClearsLocalCredentialsWhenMTokenInvalid(t *testing.T) {
	cases := []struct {
		name  string
		setup func(a *UniportalAuth)
	}{
		{
			name: "empty mtoken",
			setup: func(a *UniportalAuth) {
				a.mu.Lock()
				a.mtoken = ""
				a.mtokenExp = time.Time{}
				a.ssoCookie = "stale=1"
				a.ssoUUID = "stale-uuid"
				a.tokenExp = time.Now().Add(time.Hour)
				a.mu.Unlock()
			},
		},
		{
			name: "expired mtoken",
			setup: func(a *UniportalAuth) {
				a.mu.Lock()
				a.mtoken = "expired-mtoken"
				a.mtokenExp = time.Now().Add(-time.Hour)
				a.ssoCookie = "stale=1"
				a.ssoUUID = "stale-uuid"
				a.tokenExp = time.Now().Add(time.Hour)
				a.mu.Unlock()
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestAuth(t)
			ts := newTestTokenServer(t, func(_ int, _ capturedRequest, w http.ResponseWriter) {
				w.WriteHeader(http.StatusOK)
			})
			a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")
			tc.setup(a)

			if err := a.Logout(context.Background()); err != nil {
				t.Fatalf("Logout failed: %v", err)
			}
			if got := ts.requestCount(); got != 0 {
				t.Fatalf("logout must not call remote when mtoken is invalid, got %d requests", got)
			}
			a.mu.RLock()
			mtoken, ssoCookie, ssoUUID, tokenExpZero := a.mtoken, a.ssoCookie, a.ssoUUID, a.tokenExp.IsZero()
			a.mu.RUnlock()
			if mtoken != "" || ssoCookie != "" || ssoUUID != "" || !tokenExpZero {
				t.Fatalf("local credentials not cleared: mtoken=%q cookie=%q uuid=%q tokenExpZero=%v", mtoken, ssoCookie, ssoUUID, tokenExpZero)
			}
			if st := a.GetStatus(); st.LoggedIn {
				t.Fatalf("expected logged-out status: %+v", st)
			}
		})
	}
}

func TestReactiveRefreshOnExpiredTokenDoesNotExtendMTokenExp(t *testing.T) {
	cases := []struct {
		name    string
		get     func(a *UniportalAuth) string
		prepare func(a *UniportalAuth)
		want    string
	}{
		{
			name: "GetSSOCookie refreshes expired short token",
			get:  func(a *UniportalAuth) string { return a.GetSSOCookie() },
			prepare: func(a *UniportalAuth) {
				a.mu.Lock()
				a.tokenExp = time.Now().Add(-time.Minute)
				a.mu.Unlock()
			},
			want: "hwssotinter3=t3-refreshed",
		},
		{
			name: "GetSSOUUID refreshes expired short token",
			get:  func(a *UniportalAuth) string { return a.GetSSOUUID() },
			prepare: func(a *UniportalAuth) {
				a.mu.Lock()
				a.tokenExp = time.Now().Add(-time.Minute)
				a.mu.Unlock()
			},
			want: "uuid-refreshed",
		},
		{
			name: "GetSSOCookie refreshes missing cookie",
			get:  func(a *UniportalAuth) string { return a.GetSSOCookie() },
			prepare: func(a *UniportalAuth) {
				a.mu.Lock()
				a.ssoCookie = ""
				a.mu.Unlock()
			},
			want: "hwssotinter3=t3-refreshed",
		},
		{
			name: "GetSSOUUID refreshes missing ssouuid",
			get:  func(a *UniportalAuth) string { return a.GetSSOUUID() },
			prepare: func(a *UniportalAuth) {
				a.mu.Lock()
				a.ssoUUID = ""
				a.mu.Unlock()
			},
			want: "uuid-refreshed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestAuth(t)
			setAuthDeviceID(a, "device-reactive")
			ts := newTestTokenServer(t, func(n int, _ capturedRequest, w http.ResponseWriter) {
				if n == 0 {
					writeJSON(w, goldenTokenResponse("uuid-initial", "t3-initial"))
					return
				}
				writeJSON(w, goldenTokenResponse("uuid-refreshed", "t3-refreshed"))
			})
			a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")

			if err := a.ExchangeMToken(context.Background(), "mt-reactive"); err != nil {
				t.Fatalf("initial ExchangeMToken failed: %v", err)
			}
			a.mu.RLock()
			origExp := a.mtokenExp
			a.mu.RUnlock()

			tc.prepare(a)
			got := tc.get(a)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("reactive refresh result %q does not contain %q", got, tc.want)
			}
			if count := ts.requestCount(); count != 2 {
				t.Fatalf("expected initial exchange + one reactive refresh (2 requests), got %d", count)
			}

			refreshReq := ts.requestAt(1)
			if refreshReq.Body["mtoken"] != "mt-reactive" {
				t.Fatalf("refresh request mtoken=%#v want mt-reactive", refreshReq.Body["mtoken"])
			}
			if refreshReq.Body["version"] != ClientVersion {
				t.Fatalf("refresh request version=%#v want %q", refreshReq.Body["version"], ClientVersion)
			}
			if refreshReq.Body["deviceId"] != "device-reactive" {
				t.Fatalf("refresh request deviceId=%#v want device-reactive", refreshReq.Body["deviceId"])
			}

			a.mu.RLock()
			newExp := a.mtokenExp
			newMToken := a.mtoken
			a.mu.RUnlock()
			if !newExp.Equal(origExp) {
				t.Fatalf("reactive refresh must not extend mtokenExp: got %v want %v", newExp, origExp)
			}
			if newMToken != "mt-reactive" {
				t.Fatalf("reactive refresh changed mtoken: %q", newMToken)
			}
		})
	}
}

func TestParseIntoProgramPayload(t *testing.T) {
	mtokenPayload := base64.StdEncoding.EncodeToString([]byte(`{"mtoken":"mt-from-program"}`))
	got, err := ParseIntoProgramPayload(mtokenPayload)
	if err != nil || got != "mt-from-program" {
		t.Fatalf("ParseIntoProgramPayload(mtoken payload) = %q, %v", got, err)
	}

	rawPayload := base64.RawStdEncoding.EncodeToString([]byte(`{"mtoken":"mt-raw"}`))
	got, err = ParseIntoProgramPayload("  " + rawPayload + "\n")
	if err != nil || got != "mt-raw" {
		t.Fatalf("ParseIntoProgramPayload(raw payload) = %q, %v", got, err)
	}

	errPayload := base64.StdEncoding.EncodeToString([]byte(`{"errorMsg":"token denied by server"}`))
	got, err = ParseIntoProgramPayload(errPayload)
	if err == nil {
		t.Fatal("expected error for errorMsg payload")
	}
	if got != "" {
		t.Fatalf("expected empty mtoken for errorMsg payload, got %q", got)
	}
	if !strings.Contains(err.Error(), "token denied by server") {
		t.Fatalf("error %q does not contain errorMsg", err.Error())
	}

	got, err = ParseIntoProgramPayload("  mt-literal-value \n")
	if err != nil || got != "mt-literal-value" {
		t.Fatalf("ParseIntoProgramPayload(literal) = %q, %v", got, err)
	}

	if _, err := ParseIntoProgramPayload("   "); err == nil {
		t.Fatal("expected error for empty payload")
	}

	// 可被 Base64 解码但不含 mtoken/errorMsg 的载荷应原样视为明文 mtoken
	otherJSON := base64.StdEncoding.EncodeToString([]byte(`{"foo":"bar"}`))
	got, err = ParseIntoProgramPayload(otherJSON)
	if err != nil || got != otherJSON {
		t.Fatalf("ParseIntoProgramPayload(unrelated JSON) = %q, %v", got, err)
	}
}

func TestExchangeMTokenParsesProgramPayload(t *testing.T) {
	a, _ := newTestAuth(t)
	ts := newTestTokenServer(t, func(_ int, _ capturedRequest, w http.ResponseWriter) {
		writeJSON(w, goldenTokenResponse("uuid-prog", "t3-prog"))
	})
	a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")

	payload := base64.StdEncoding.EncodeToString([]byte(`{"mtoken":"mt-inside-program"}`))
	if err := a.ExchangeMToken(context.Background(), "  "+payload+" "); err != nil {
		t.Fatalf("ExchangeMToken(program payload) failed: %v", err)
	}
	if req := ts.lastRequest(); req.Body["mtoken"] != "mt-inside-program" {
		t.Fatalf("expected decoded mtoken in request body, got %#v", req.Body["mtoken"])
	}
	a.mu.RLock()
	mtoken := a.mtoken
	a.mu.RUnlock()
	if mtoken != "mt-inside-program" {
		t.Fatalf("expected decoded mtoken to be stored, got %q", mtoken)
	}

	// errorMsg 载荷直接返回错误，不应发起任何网络请求
	a2, _ := newTestAuth(t)
	ts2 := newTestTokenServer(t, func(_ int, _ capturedRequest, w http.ResponseWriter) {
		t.Error("no HTTP request expected for errorMsg payload")
		w.WriteHeader(http.StatusOK)
	})
	a2.SetEndpoints(ts2.srv.URL+"/token", ts2.srv.URL+"/logout")
	errPayload := base64.StdEncoding.EncodeToString([]byte(`{"errorMsg":"授权被拒绝"}`))
	err := a2.ExchangeMToken(context.Background(), errPayload)
	if err == nil {
		t.Fatal("expected error for errorMsg payload")
	}
	if !strings.Contains(err.Error(), "授权被拒绝") {
		t.Fatalf("error %q does not contain errorMsg", err.Error())
	}
	if got := ts2.requestCount(); got != 0 {
		t.Fatalf("expected no HTTP request for errorMsg payload, got %d", got)
	}
}

func TestDeviceIDPersistedAndRestoredWithMToken(t *testing.T) {
	a, repo := newTestAuth(t)
	setAuthDeviceID(a, "device-stable-001")

	ts := newTestTokenServer(t, func(_ int, _ capturedRequest, w http.ResponseWriter) {
		writeJSON(w, goldenTokenResponse("uuid-device", "t3-device"))
	})
	a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")
	if err := a.ExchangeMToken(context.Background(), "mt-device"); err != nil {
		t.Fatalf("ExchangeMToken failed: %v", err)
	}

	if got := repo.GetSetting(settingDeviceID, ""); got != "device-stable-001" {
		t.Fatalf("deviceId not persisted: %q", got)
	}

	reloaded := NewUniportalAuth(repo)
	st := reloaded.GetStatus()
	if st.DeviceID != "device-stable-001" {
		t.Fatalf("deviceId not restored with mtoken: got %q", st.DeviceID)
	}
	if !st.HasMToken || !st.LoggedIn {
		t.Fatalf("expected restored mtoken to be valid: %+v", st)
	}
	if got := reloaded.BuildLoginURL("zh"); !strings.Contains(got, "deviceId=device-stable-001") {
		t.Fatalf("restored login URL missing deviceId: %s", got)
	}
}

func TestRefreshUsesRestoredDeviceID(t *testing.T) {
	a, repo := newTestAuth(t)
	setAuthDeviceID(a, "device-stored-777")
	ts := newTestTokenServer(t, func(n int, _ capturedRequest, w http.ResponseWriter) {
		if n == 0 {
			writeJSON(w, goldenTokenResponse("uuid-stored", "t3-stored"))
			return
		}
		writeJSON(w, goldenTokenResponse("uuid-stored-refreshed", "t3-stored-refreshed"))
	})
	a.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")
	if err := a.ExchangeMToken(context.Background(), "mt-stored"); err != nil {
		t.Fatalf("ExchangeMToken failed: %v", err)
	}

	// 模拟重启：reloaded 从仓库恢复 mtoken 与持久化 deviceID（即使当前网卡变化也不受影响）
	reloaded := NewUniportalAuth(repo)
	reloaded.SetEndpoints(ts.srv.URL+"/token", ts.srv.URL+"/logout")
	if got := reloaded.GetStatus().DeviceID; got != "device-stored-777" {
		t.Fatalf("unexpected restored deviceId: %q", got)
	}
	// 强制短期 token 过期触发刷新，请求必须携带持久化的 deviceID
	reloaded.mu.Lock()
	reloaded.tokenExp = time.Now().Add(-time.Minute)
	reloaded.mu.Unlock()
	if err := reloaded.RefreshIfNeeded(context.Background()); err != nil {
		t.Fatalf("RefreshIfNeeded failed: %v", err)
	}
	if got := ts.requestCount(); got != 2 {
		t.Fatalf("expected refresh request, got %d requests", got)
	}
	req := ts.requestAt(1)
	if req.Body["deviceId"] != "device-stored-777" {
		t.Fatalf("refresh used deviceId=%#v want device-stored-777", req.Body["deviceId"])
	}
	if req.Body["mtoken"] != "mt-stored" {
		t.Fatalf("refresh used mtoken=%#v want mt-stored", req.Body["mtoken"])
	}
}

func TestGetDeviceIDFormat(t *testing.T) {
	id := GetDeviceID()
	if id == "" {
		t.Fatal("GetDeviceID returned empty string")
	}
	if len(id) > 120 {
		t.Fatalf("deviceId longer than 120 chars: len=%d", len(id))
	}
	if strings.ToUpper(id) != id {
		t.Fatalf("deviceId must be uppercase hex, got %q", id)
	}
	for _, r := range id {
		if !strings.ContainsRune("0123456789ABCDEF", r) {
			t.Fatalf("deviceId contains non-hex rune %q in %q", r, id)
		}
	}
}

func TestGetLocalIPv4ReturnsNonLoopbackIPv4(t *testing.T) {
	ip := GetLocalIPv4()
	if ip == "" {
		return
	}
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() == nil {
		t.Fatalf("GetLocalIPv4 returned non-IPv4 value %q", ip)
	}
	if parsed.IsLoopback() {
		t.Fatalf("GetLocalIPv4 returned loopback address %q", ip)
	}
}
