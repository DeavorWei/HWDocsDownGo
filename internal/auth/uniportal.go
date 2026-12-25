package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
)

const (
	UniportalLoginURLFmt = "https://uniportal.huawei.com/uniportal1/?wap=1&x_app_id=com.huawei.support.infocenter&lang=%s&redirect=https://consumer.huawei.com&v=26.2603.3&deviceId=%s"
	DefaultTokenURL      = "https://support.huawei.com/icsliteweb/api/oauth2/token"
	DefaultLogoutURL     = "https://support.huawei.com/icsliteweb/api/oauth2/cslogout"
	AppVersion           = "26.2603.3"
	MTokenTTL            = 360 * 24 * time.Hour
	TokenTTL             = 25 * time.Minute
	nonceTTL             = 10 * time.Minute

	settingMToken    = "auth_mtoken"
	settingMTokenExp = "auth_mtoken_exp"
	settingSSOUUID   = "auth_sso_uuid"
	settingSSOCookie = "auth_sso_cookie"
	settingTokenExp  = "auth_token_exp"
	settingUserInfo  = "auth_user_info"
)

var invalidMTokenCodes = map[string]bool{
	"IDC-03-00015": true,
	"IDC-03-00018": true,
	"IDC-03-00022": true,
	"IDC-03-00056": true,
}

// UserInfo 登录用户脱敏展示信息
type UserInfo struct {
	UID      string `json:"uid"`
	UserName string `json:"userName"`
	Email    string `json:"email,omitempty"`
}

// AuthStatus 前端展示的登录状态（绝不包含原始 mtoken 或 cookie）
type AuthStatus struct {
	LoggedIn    bool      `json:"loggedIn"`
	HasMToken   bool      `json:"hasMToken"`
	HasSSOUUID  bool      `json:"hasSsoUuid"`
	UserName    string    `json:"userName,omitempty"`
	UID         string    `json:"uid,omitempty"`
	TokenExpiry time.Time `json:"tokenExpiry,omitempty"`
	MTokenExp   time.Time `json:"mtokenExpiry,omitempty"`
	DeviceID    string    `json:"deviceId"`
	LoginURL    string    `json:"loginUrl"`
}

// UniportalAuth 对齐 ICSLite UniportalAuthorizationBusinessHandler
type UniportalAuth struct {
	repo       *store.Repository
	httpClient *http.Client
	tokenURL   string
	logoutURL  string

	mu          sync.RWMutex
	deviceID    string
	mtoken      string
	mtokenExp   time.Time
	ssoUUID     string
	ssoCookie   string
	tokenExp    time.Time
	userInfo    UserInfo
	nonces      map[string]time.Time
	refreshLock sync.Mutex
}

// NewUniportalAuth 创建 UniportalAuth 并从数据库恢复 DPAPI 加密凭据
func NewUniportalAuth(repo *store.Repository) *UniportalAuth {
	a := &UniportalAuth{
		repo: repo,
		httpClient: &http.Client{
			Timeout: 20 * time.Second,
		},
		tokenURL:  DefaultTokenURL,
		logoutURL: DefaultLogoutURL,
		deviceID:  GetDeviceID(),
		nonces:    make(map[string]time.Time),
	}
	a.loadFromRepo()
	return a
}

// SetEndpoints 供单元测试替换端点
func (a *UniportalAuth) SetEndpoints(tokenURL, logoutURL string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if tokenURL != "" {
		a.tokenURL = tokenURL
	}
	if logoutURL != "" {
		a.logoutURL = logoutURL
	}
}

// SetHTTPClient 供注入代理或测试客户端
func (a *UniportalAuth) SetHTTPClient(client *http.Client) {
	if client == nil {
		return
	}
	a.mu.Lock()
	a.httpClient = client
	a.mu.Unlock()
}

// GetDeviceID 获取本机稳定设备标识（首个可用网卡 MAC 或主机名 SHA-256）
func GetDeviceID() string {
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
				continue
			}
			if len(iface.HardwareAddr) > 0 {
				return strings.ToUpper(strings.ReplaceAll(iface.HardwareAddr.String(), ":", ""))
			}
		}
	}
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte("hwdocsdown-device|" + host))
	return strings.ToUpper(hex.EncodeToString(sum[:8]))
}

// BuildLoginURL 构造官方 Uniportal 登录 URL
func (a *UniportalAuth) BuildLoginURL(lang string) string {
	if lang != "en" {
		lang = "zh"
	}
	a.mu.RLock()
	devID := a.deviceID
	a.mu.RUnlock()
	return fmt.Sprintf(UniportalLoginURLFmt, url.QueryEscape(lang), url.QueryEscape(devID))
}

// NewLoginNonce 生成一次性 32 字节 hex nonce
func (a *UniportalAuth) NewLoginNonce() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	nonce := hex.EncodeToString(buf)
	a.mu.Lock()
	now := time.Now()
	for k, exp := range a.nonces {
		if now.After(exp) {
			delete(a.nonces, k)
		}
	}
	a.nonces[nonce] = now.Add(nonceTTL)
	a.mu.Unlock()
	return nonce, nil
}

// VerifyAndConsumeNonce 校验并一次性消费 nonce
func (a *UniportalAuth) VerifyAndConsumeNonce(nonce string) bool {
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.nonces[nonce]
	if !ok {
		logger.Warn("Uniportal 登录 Nonce 校验失败: 不存在或已被消费")
		return false
	}
	delete(a.nonces, nonce)
	valid := time.Now().Before(exp)
	if !valid {
		logger.Warn("Uniportal 登录 Nonce 已过期")
	}
	return valid
}

func (a *UniportalAuth) loadFromRepo() {
	if a.repo == nil {
		return
	}
	if enc := a.repo.GetSetting(settingMToken, ""); enc != "" {
		if dec, err := DecryptSecret(enc); err == nil {
			a.mtoken = dec
		}
	}
	if s := a.repo.GetSetting(settingMTokenExp, ""); s != "" {
		if unix, err := strconv.ParseInt(s, 10, 64); err == nil {
			a.mtokenExp = time.Unix(unix, 0)
		}
	}
	if enc := a.repo.GetSetting(settingSSOUUID, ""); enc != "" {
		if dec, err := DecryptSecret(enc); err == nil {
			a.ssoUUID = dec
		}
	}
	if enc := a.repo.GetSetting(settingSSOCookie, ""); enc != "" {
		if dec, err := DecryptSecret(enc); err == nil {
			a.ssoCookie = dec
		}
	}
	if s := a.repo.GetSetting(settingTokenExp, ""); s != "" {
		if unix, err := strconv.ParseInt(s, 10, 64); err == nil {
			a.tokenExp = time.Unix(unix, 0)
		}
	}
	if raw := a.repo.GetSetting(settingUserInfo, ""); raw != "" {
		_ = json.Unmarshal([]byte(raw), &a.userInfo)
	}
}

func (a *UniportalAuth) persistLocked() {
	if a.repo == nil {
		return
	}
	setEnc := func(k, v string) {
		if v == "" {
			a.repo.SetSetting(k, "")
			return
		}
		if enc, err := EncryptSecret(v); err == nil {
			a.repo.SetSetting(k, enc)
		}
	}
	setEnc(settingMToken, a.mtoken)
	setEnc(settingSSOUUID, a.ssoUUID)
	setEnc(settingSSOCookie, a.ssoCookie)
	if !a.mtokenExp.IsZero() {
		a.repo.SetSetting(settingMTokenExp, strconv.FormatInt(a.mtokenExp.Unix(), 10))
	} else {
		a.repo.SetSetting(settingMTokenExp, "")
	}
	if !a.tokenExp.IsZero() {
		a.repo.SetSetting(settingTokenExp, strconv.FormatInt(a.tokenExp.Unix(), 10))
	} else {
		a.repo.SetSetting(settingTokenExp, "")
	}
	if b, err := json.Marshal(a.userInfo); err == nil {
		a.repo.SetSetting(settingUserInfo, string(b))
	}
}

// GetSSOUUID 实现 crawler.AuthProvider
func (a *UniportalAuth) GetSSOUUID() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.ssoUUID == "" || (!a.tokenExp.IsZero() && time.Now().After(a.tokenExp)) {
		return ""
	}
	return a.ssoUUID
}

// GetSSOCookie 实现 crawler.AuthProvider
func (a *UniportalAuth) GetSSOCookie() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.ssoCookie == "" || (!a.tokenExp.IsZero() && time.Now().After(a.tokenExp)) {
		return ""
	}
	return a.ssoCookie
}

// GetStatus 返回脱敏登录状态
func (a *UniportalAuth) GetStatus() AuthStatus {
	a.mu.RLock()
	defer a.mu.RUnlock()
	now := time.Now()
	tokenValid := a.ssoCookie != "" && (a.tokenExp.IsZero() || now.Before(a.tokenExp))
	mtokenValid := a.mtoken != "" && (a.mtokenExp.IsZero() || now.Before(a.mtokenExp))
	return AuthStatus{
		LoggedIn:    tokenValid || mtokenValid,
		HasMToken:   mtokenValid,
		HasSSOUUID:  a.ssoUUID != "" && tokenValid,
		UserName:    a.userInfo.UserName,
		UID:         a.userInfo.UID,
		TokenExpiry: a.tokenExp,
		MTokenExp:   a.mtokenExp,
		DeviceID:    a.deviceID,
		LoginURL:    fmt.Sprintf(UniportalLoginURLFmt, "zh", url.QueryEscape(a.deviceID)),
	}
}

type tokenExchangeResp struct {
	Code    interface{} `json:"code"`
	Message string      `json:"message"`
	Data    struct {
		SSOUUID string `json:"ssouuid"`
		Token   struct {
			UID            string `json:"uid"`
			Hwssotinter3   string `json:"hwssotinter3"`
			AuthMethod     string `json:"authmethod"`
			HwssoUniportal string `json:"hwsso_uniportal"`
			SUID           string `json:"suid"`
		} `json:"token"`
		UserInfo struct {
			UID      string `json:"uid"`
			UserName string `json:"userName"`
			Account  string `json:"account"`
			Email    string `json:"email"`
		} `json:"userinfo"`
	} `json:"data"`
}

func formatCode(v interface{}) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		return strconv.FormatInt(int64(t), 10)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	}
}

// ExchangeMToken 使用 Uniportal mtoken 交换 25min 有效期的 SSO Cookie 与 ssouuid
func (a *UniportalAuth) ExchangeMToken(ctx context.Context, mtoken string) error {
	mtoken = strings.TrimSpace(mtoken)
	if mtoken == "" {
		return fmt.Errorf("mtoken 不能为空")
	}

	a.mu.RLock()
	tokenURL := a.tokenURL
	devID := a.deviceID
	client := a.httpClient
	a.mu.RUnlock()

	payload, _ := json.Marshal(map[string]string{
		"mtoken":   mtoken,
		"deviceId": devID,
		"clientIp": "",
		"version":  AppVersion,
	})
	req, err := http.NewRequestWithContext(ctx, "POST", tokenURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", fmt.Sprintf("ICS Lite / %s;Windows 11;zh;enterprise;icslite_verify_version", AppVersion))

	logger.Debug("开始使用 mtoken 换取 Uniportal SSO Token",
		zap.String("tokenUrl", tokenURL),
		zap.String("deviceId", devID),
	)
	start := time.Now()
	resp, err := client.Do(req)
	latency := time.Since(start)
	if err != nil {
		logger.Error("请求 Uniportal Token 交换接口失败", zap.Duration("latency", latency), zap.Error(err))
		return fmt.Errorf("换取 SSO Token 请求失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		logger.Error("读取 Uniportal Token 响应体失败", zap.Int("status", resp.StatusCode), zap.Error(err))
		return fmt.Errorf("读取 Token 响应失败: %w", err)
	}

	var parsed tokenExchangeResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		logger.Error("解析 Uniportal Token JSON 失败", zap.Int("status", resp.StatusCode), zap.Duration("latency", latency), zap.Error(err))
		return fmt.Errorf("解析 Token 响应失败 (HTTP %d): %w", resp.StatusCode, err)
	}

	codeStr := formatCode(parsed.Code)
	if invalidMTokenCodes[codeStr] {
		logger.Warn("Uniportal mtoken 已失效，清空本地凭据", zap.String("code", codeStr), zap.String("message", parsed.Message))
		a.clearCredentials()
		return fmt.Errorf("登录态已失效 (%s)，请重新登录华为账号", codeStr)
	}
	if codeStr != "" && codeStr != "0" && codeStr != "200" && strings.ToLower(codeStr) != "success" && codeStr != "<nil>" {
		logger.Warn("Uniportal Token 交换返回业务失败", zap.Int("status", resp.StatusCode), zap.String("code", codeStr), zap.String("message", parsed.Message))
		return fmt.Errorf("换取 Token 失败 (code=%s): %s", codeStr, parsed.Message)
	}

	var cookieParts []string
	t := parsed.Data.Token
	if t.UID != "" {
		cookieParts = append(cookieParts, "uid="+t.UID)
	}
	if t.Hwssotinter3 != "" {
		cookieParts = append(cookieParts, "hwssotinter3="+t.Hwssotinter3)
	}
	if t.AuthMethod != "" {
		cookieParts = append(cookieParts, "authmethod="+t.AuthMethod)
	}
	if t.HwssoUniportal != "" {
		cookieParts = append(cookieParts, "hwsso_uniportal="+t.HwssoUniportal)
	}
	if t.SUID != "" {
		cookieParts = append(cookieParts, "suid="+t.SUID)
	}
	if len(cookieParts) == 0 && parsed.Data.SSOUUID == "" {
		return fmt.Errorf("Token 响应中未包含有效 SSO 凭据")
	}

	now := time.Now()
	userName := parsed.Data.UserInfo.UserName
	if userName == "" {
		userName = parsed.Data.UserInfo.Account
	}
	uid := parsed.Data.UserInfo.UID
	if uid == "" {
		uid = t.UID
	}

	a.mu.Lock()
	a.mtoken = mtoken
	a.mtokenExp = now.Add(MTokenTTL)
	a.ssoUUID = parsed.Data.SSOUUID
	a.ssoCookie = strings.Join(cookieParts, "; ")
	a.tokenExp = now.Add(TokenTTL)
	a.userInfo = UserInfo{
		UID:      uid,
		UserName: userName,
		Email:    parsed.Data.UserInfo.Email,
	}
	a.persistLocked()
	a.mu.Unlock()

	logger.Info("Uniportal OAuth2 登录成功", zap.String("uid", uid), zap.Bool("hasSsoUuid", parsed.Data.SSOUUID != ""))
	return nil
}

// RefreshIfNeeded 当短期 token 临近过期（2 分钟内）且 mtoken 有效时自动续期
func (a *UniportalAuth) RefreshIfNeeded(ctx context.Context) error {
	a.refreshLock.Lock()
	defer a.refreshLock.Unlock()

	a.mu.RLock()
	mtoken := a.mtoken
	mtokenExp := a.mtokenExp
	tokenExp := a.tokenExp
	ssoCookie := a.ssoCookie
	a.mu.RUnlock()

	if mtoken == "" {
		return nil
	}
	now := time.Now()
	if !mtokenExp.IsZero() && now.After(mtokenExp) {
		a.clearCredentials()
		return fmt.Errorf("mtoken 已过期，请重新登录")
	}
	if ssoCookie != "" && !tokenExp.IsZero() && time.Until(tokenExp) > 2*time.Minute {
		return nil
	}
	return a.ExchangeMToken(ctx, mtoken)
}

// Logout 调用官网注销并清空本地加密凭据
func (a *UniportalAuth) Logout(ctx context.Context) error {
	a.mu.RLock()
	logoutURL := a.logoutURL
	ssoUUID := a.ssoUUID
	ssoCookie := a.ssoCookie
	client := a.httpClient
	a.mu.RUnlock()

	if ssoUUID != "" || ssoCookie != "" {
		req, err := http.NewRequestWithContext(ctx, "POST", logoutURL, nil)
		if err == nil {
			if ssoUUID != "" {
				req.Header.Set("ssouuid", ssoUUID)
			}
			if ssoCookie != "" {
				req.Header.Set("Cookie", ssoCookie)
			}
			if resp, doErr := client.Do(req); doErr == nil {
				_ = resp.Body.Close()
			}
		}
	}
	a.clearCredentials()
	logger.Info("Uniportal 已退出登录并清理本地凭据")
	return nil
}

func (a *UniportalAuth) clearCredentials() {
	a.mu.Lock()
	a.mtoken = ""
	a.mtokenExp = time.Time{}
	a.ssoUUID = ""
	a.ssoCookie = ""
	a.tokenExp = time.Time{}
	a.userInfo = UserInfo{}
	a.persistLocked()
	a.mu.Unlock()
}

// StartAutoRefresher 启动后台自动续期协程
func (a *UniportalAuth) StartAutoRefresher(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := a.RefreshIfNeeded(ctx); err != nil {
					logger.Warn("Uniportal 自动续期失败", zap.Error(err))
				}
			}
		}
	}()
}
