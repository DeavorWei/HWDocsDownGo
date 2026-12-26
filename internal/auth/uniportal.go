package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	UniportalLoginURLFmt = "https://uniportal.huawei.com/uniportal1/?wap=1&x_app_id=com.huawei.support.infocenter&lang=%s&redirect=https://consumer.huawei.com&v=%s&deviceId=%s"
	DefaultTokenURL      = "https://support.huawei.com/icsliteweb/api/oauth2/token"
	DefaultLogoutURL     = "https://support.huawei.com/icsliteweb/api/oauth2/cslogout"
	AppVersion           = "26.2603.3"
	ClientVersion        = "ICS Lite:26.2603.3"
	MTokenTTL            = 360 * 24 * time.Hour
	TokenTTL             = 25 * time.Minute
	nonceTTL             = 10 * time.Minute

	settingMToken    = "auth_mtoken"
	settingMTokenExp = "auth_mtoken_exp"
	settingSSOUUID   = "auth_sso_uuid"
	settingSSOCookie = "auth_sso_cookie"
	settingTokenExp  = "auth_token_exp"
	settingUserInfo  = "auth_user_info"
	settingDeviceID  = "auth_device_id"
)

var invalidMTokenCodes = map[string]bool{
	"IDC-03-00015": true,
	"IDC-03-00018": true,
	"IDC-03-00022": true,
	"IDC-03-00056": true,
}

// virtualInterfaceKeywords 用于识别不应优先参与设备标识计算的虚拟网卡名称
var virtualInterfaceKeywords = []string{
	"vethernet",
	"wsl",
	"hyper-v",
	"vmware",
	"virtualbox",
	"docker",
	"tailscale",
	"loopback",
	"teredo",
}

// UserInfo 登录用户脱敏展示信息
type UserInfo struct {
	UID      string `json:"uid"`
	UserName string `json:"userName"`
	Email    string `json:"email,omitempty"`
}

// AuthStatus 前端展示的登录状态（绝不包含原始 mtoken 或 cookie）
type AuthStatus struct {
	LoggedIn     bool      `json:"loggedIn"`
	HasMToken    bool      `json:"hasMToken"`
	HasSSOUUID   bool      `json:"hasSsoUuid"`
	UserName     string    `json:"userName,omitempty"`
	UID          string    `json:"uid,omitempty"`
	TokenExpiry  time.Time `json:"tokenExpiry,omitempty"`
	MTokenExp    time.Time `json:"mtokenExpiry,omitempty"`
	DeviceID     string    `json:"deviceId"`
	LoginPending bool      `json:"loginPending,omitempty"`
	LoginError   string    `json:"loginError,omitempty"`
	LoginURL     string    `json:"loginUrl"`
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

	// 内嵌浏览器登录窗口状态（loginAttempt 用于在取消/重开时忽略旧协程的收尾）
	loginPending bool
	loginError   string
	loginCancel  context.CancelFunc
	loginAttempt uint64

	// 默认指向真实内嵌浏览器实现，单元测试可替换
	loginBrowser func() (string, error)
	loginCapture func(ctx context.Context, browserPath, loginURL string) (string, error)
}

// NewUniportalAuth 创建 UniportalAuth 并从数据库恢复 DPAPI 加密凭据
func NewUniportalAuth(repo *store.Repository) *UniportalAuth {
	a := &UniportalAuth{
		repo: repo,
		httpClient: &http.Client{
			Timeout: 20 * time.Second,
		},
		tokenURL:     DefaultTokenURL,
		logoutURL:    DefaultLogoutURL,
		deviceID:     GetDeviceID(),
		nonces:       make(map[string]time.Time),
		loginBrowser: findLoginBrowser,
		loginCapture: captureLoginPayloadForBrowser,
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

func isVirtualInterfaceName(name string) bool {
	lower := strings.ToLower(name)
	for _, kw := range virtualInterfaceKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// GetDeviceID 获取本机稳定设备标识：汇总全部可用物理网卡 MAC（大写十六进制、无分隔符），
// 仅在不存在物理网卡时回退到虚拟网卡，仍无可用网卡时使用主机名 SHA-256。
func GetDeviceID() string {
	ifaces, err := net.Interfaces()
	if err == nil {
		var physicalMACs, virtualMACs []string
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagPointToPoint != 0 {
				continue
			}
			if len(iface.HardwareAddr) == 0 {
				continue
			}
			mac := strings.ToUpper(strings.ReplaceAll(iface.HardwareAddr.String(), ":", ""))
			if mac == "" {
				continue
			}
			if isVirtualInterfaceName(iface.Name) {
				virtualMACs = append(virtualMACs, mac)
			} else {
				physicalMACs = append(physicalMACs, mac)
			}
		}
		macs := physicalMACs
		if len(macs) == 0 {
			macs = virtualMACs
		}
		if len(macs) > 0 {
			joined := strings.Join(macs, "")
			if len(joined) > 128 {
				joined = joined[:120]
			}
			return joined
		}
	} else {
		logger.Debug("枚举本机网络接口失败，设备标识回退为主机名派生值", zap.Error(err))
	}
	host, _ := os.Hostname()
	sum := sha256.Sum256([]byte("hwdocsdown-device|" + host))
	return strings.ToUpper(hex.EncodeToString(sum[:8]))
}

// GetLocalIPv4 返回本机首个非回环 IPv4 地址，无可用地址时返回空字符串
func GetLocalIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, addr := range addrs {
		var ip net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil {
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil {
			continue
		}
		if ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsUnspecified() {
			continue
		}
		return ip4.String()
	}
	return ""
}

func buildLoginURL(lang, deviceID string) string {
	if lang != "en" {
		lang = "zh"
	}
	return fmt.Sprintf(UniportalLoginURLFmt, url.QueryEscape(lang), url.QueryEscape(ClientVersion), url.QueryEscape(deviceID))
}

// BuildLoginURL 构造官方 Uniportal 登录 URL
func (a *UniportalAuth) BuildLoginURL(lang string) string {
	a.mu.RLock()
	devID := a.deviceID
	a.mu.RUnlock()
	return buildLoginURL(lang, devID)
}

// NewLoginNonce 生成一次性 32 字节 hex nonce
func (a *UniportalAuth) NewLoginNonce() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		logger.Error("生成 Uniportal 登录 Nonce 随机数失败", zap.Error(err))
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
		logger.Warn("Uniportal 登录 Nonce 校验失败: 缺少 nonce")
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

// ErrInteractiveLoginPending 表示已有内嵌登录窗口正在运行
var ErrInteractiveLoginPending = errors.New("已有华为账号登录窗口正在进行，请先完成或关闭该窗口")

// IsInteractiveLoginPending 返回当前是否有进行中的内嵌登录窗口
func (a *UniportalAuth) IsInteractiveLoginPending() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.loginPending
}

// SetLoginError 记录登录提示/错误（供外部回退流程使用）
func (a *UniportalAuth) SetLoginError(msg string) {
	a.mu.Lock()
	a.loginError = strings.TrimSpace(msg)
	a.mu.Unlock()
}

// CancelInteractiveLogin 取消并关闭进行中的内嵌登录窗口，不改变已有登录态
func (a *UniportalAuth) CancelInteractiveLogin() {
	a.mu.Lock()
	cancel := a.loginCancel
	wasPending := a.loginPending
	if wasPending {
		a.loginAttempt++
		a.loginPending = false
		a.loginCancel = nil
		a.loginError = ""
	}
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if wasPending {
		logger.Info("已取消进行中的内嵌华为账号登录窗口")
	}
}

// StartInteractiveLogin 启动内嵌 Chromium 登录窗口，在后台等待 intoProgram 回调并自动交换 mtoken。
// 若系统没有 Edge/Chrome，返回 ErrNoLoginBrowser，调用方可回退到系统浏览器 + 手动粘贴 mtoken。
func (a *UniportalAuth) StartInteractiveLogin(loginURL, nonce string) error {
	if strings.TrimSpace(loginURL) == "" {
		return fmt.Errorf("登录地址不能为空")
	}
	if strings.TrimSpace(nonce) == "" {
		return fmt.Errorf("登录 Nonce 不能为空")
	}
	findBrowser := a.loginBrowser
	if findBrowser == nil {
		findBrowser = findLoginBrowser
	}
	browserPath, err := findBrowser()
	if err != nil {
		logger.Warn("未找到可用于内嵌登录的 Edge/Chrome 浏览器", zap.Error(err))
		return err
	}
	capture := a.loginCapture
	if capture == nil {
		capture = captureLoginPayloadForBrowser
	}

	a.mu.Lock()
	if a.loginPending {
		a.mu.Unlock()
		return ErrInteractiveLoginPending
	}
	a.loginAttempt++
	attempt := a.loginAttempt
	ctx, cancel := context.WithTimeout(context.Background(), nonceTTL)
	a.loginPending = true
	a.loginError = ""
	a.loginCancel = cancel
	a.mu.Unlock()

	logger.Debug("启动内嵌华为账号登录后台流程",
		zap.Uint64("attempt", attempt),
		zap.String("browserPath", browserPath),
		zap.Duration("timeout", nonceTTL),
	)
	logger.SafeGo(fmt.Sprintf("uniportal-interactive-login-%d", attempt), func() {
		a.runInteractiveLogin(ctx, attempt, browserPath, loginURL, nonce, capture)
	})
	return nil
}

func (a *UniportalAuth) runInteractiveLogin(
	ctx context.Context,
	attempt uint64,
	browserPath, loginURL, nonce string,
	capture func(context.Context, string, string) (string, error),
) {
	var loginErr error
	defer func() {
		a.mu.Lock()
		current := a.loginAttempt == attempt
		if current {
			a.loginPending = false
			a.loginCancel = nil
			if loginErr != nil {
				a.loginError = loginErr.Error()
			} else {
				a.loginError = ""
			}
		}
		a.mu.Unlock()
		if !current {
			return
		}
		if loginErr != nil {
			logger.Warn("华为账号窗口登录未完成", zap.Uint64("attempt", attempt), zap.String("error", loginErr.Error()))
		} else {
			logger.Info("华为账号窗口登录流程完成", zap.Uint64("attempt", attempt))
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			loginErr = fmt.Errorf("登录流程发生异常: %v", r)
			panic(r)
		}
	}()

	payload, err := capture(ctx, browserPath, loginURL)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			logger.Debug("内嵌登录窗口流程已取消", zap.Uint64("attempt", attempt))
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			loginErr = fmt.Errorf("登录超时，请重新打开登录窗口")
			return
		}
		loginErr = err
		return
	}
	logger.Debug("收到内嵌登录窗口回调载荷，开始校验登录 Nonce",
		zap.Uint64("attempt", attempt),
		zap.Int("payloadBytes", len(payload)),
	)
	if !a.VerifyAndConsumeNonce(nonce) {
		if a.GetStatus().LoggedIn {
			return
		}
		loginErr = fmt.Errorf("登录回调已失效，请重新打开登录窗口")
		return
	}
	if err := a.ExchangeMToken(ctx, payload); err != nil {
		loginErr = err
	}
}

func (a *UniportalAuth) loadFromRepo() {
	if a.repo == nil {
		return
	}
	if enc := a.repo.GetSetting(settingMToken, ""); enc != "" {
		if dec, err := DecryptSecret(enc); err == nil {
			a.mtoken = dec
		} else {
			logger.Warn("恢复本地 Uniportal mtoken 失败（解密失败），将视为未登录",
				zap.String("setting", settingMToken),
				zap.Int("ciphertextBytes", len(enc)),
				zap.Error(err),
			)
		}
	}
	if a.mtoken != "" {
		// 仅在存在 mtoken 时恢复绑定的 deviceId，避免网卡变化导致 mtoken 失效
		if dev := strings.TrimSpace(a.repo.GetSetting(settingDeviceID, "")); dev != "" {
			a.deviceID = dev
		}
	}
	if s := a.repo.GetSetting(settingMTokenExp, ""); s != "" {
		if unix, err := strconv.ParseInt(s, 10, 64); err == nil {
			a.mtokenExp = time.Unix(unix, 0)
		} else {
			logger.Warn("解析本地 Uniportal mtoken 过期时间失败，将忽略该过期时间",
				zap.String("setting", settingMTokenExp),
				zap.Error(err),
			)
		}
	}
	if enc := a.repo.GetSetting(settingSSOUUID, ""); enc != "" {
		if dec, err := DecryptSecret(enc); err == nil {
			a.ssoUUID = dec
		} else {
			logger.Warn("恢复本地 Uniportal SSO UUID 失败（解密失败），将视为未登录",
				zap.String("setting", settingSSOUUID),
				zap.Int("ciphertextBytes", len(enc)),
				zap.Error(err),
			)
		}
	}
	if enc := a.repo.GetSetting(settingSSOCookie, ""); enc != "" {
		if dec, err := DecryptSecret(enc); err == nil {
			a.ssoCookie = dec
		} else {
			logger.Warn("恢复本地 Uniportal SSO Cookie 失败（解密失败），将视为未登录",
				zap.String("setting", settingSSOCookie),
				zap.Int("ciphertextBytes", len(enc)),
				zap.Error(err),
			)
		}
	}
	if s := a.repo.GetSetting(settingTokenExp, ""); s != "" {
		if unix, err := strconv.ParseInt(s, 10, 64); err == nil {
			a.tokenExp = time.Unix(unix, 0)
		} else {
			logger.Warn("解析本地 Uniportal 短期令牌过期时间失败，将忽略该过期时间",
				zap.String("setting", settingTokenExp),
				zap.Error(err),
			)
		}
	}
	if raw := a.repo.GetSetting(settingUserInfo, ""); raw != "" {
		if err := json.Unmarshal([]byte(raw), &a.userInfo); err != nil {
			logger.Warn("解析本地 Uniportal 用户信息失败，将忽略该缓存",
				zap.Int("bytes", len(raw)),
				zap.Error(err),
			)
		}
	}
	logger.Debug("Uniportal 本地凭据恢复完成",
		zap.Bool("hasMToken", a.mtoken != ""),
		zap.Bool("hasSSOUUID", a.ssoUUID != ""),
		zap.Bool("hasSSOCookie", a.ssoCookie != ""),
		zap.Time("mtokenExp", a.mtokenExp),
		zap.Time("tokenExp", a.tokenExp),
		zap.String("deviceId", a.deviceID),
	)
}

func (a *UniportalAuth) persistLocked() {
	if a.repo == nil {
		return
	}
	setSetting := func(k, v string) {
		if err := a.repo.SetSetting(k, v); err != nil {
			logger.Error("持久化 Uniportal 设置失败", zap.String("setting", k), zap.Error(err))
		}
	}
	setEnc := func(k, v string) {
		if v == "" {
			setSetting(k, "")
			return
		}
		enc, err := EncryptSecret(v)
		if err != nil {
			logger.Error("Uniportal 凭据加密失败，保留原有持久化值", zap.String("setting", k), zap.Error(err))
			return
		}
		setSetting(k, enc)
	}
	setEnc(settingMToken, a.mtoken)
	setEnc(settingSSOUUID, a.ssoUUID)
	setEnc(settingSSOCookie, a.ssoCookie)
	setSetting(settingDeviceID, a.deviceID)
	if !a.mtokenExp.IsZero() {
		setSetting(settingMTokenExp, strconv.FormatInt(a.mtokenExp.Unix(), 10))
	} else {
		setSetting(settingMTokenExp, "")
	}
	if !a.tokenExp.IsZero() {
		setSetting(settingTokenExp, strconv.FormatInt(a.tokenExp.Unix(), 10))
	} else {
		setSetting(settingTokenExp, "")
	}
	if b, err := json.Marshal(a.userInfo); err == nil {
		setSetting(settingUserInfo, string(b))
	} else {
		logger.Warn("序列化 Uniportal 用户信息失败，未更新持久化值", zap.Error(err))
	}
}

// refreshOnDemand 在读取方发现短期凭据缺失/过期时按需触发一次续期。
// RefreshIfNeeded 内部以 refreshLock 串行化并执行双重检查，故并发调用方会等待在途续期完成而非读到过期凭据。
func (a *UniportalAuth) refreshOnDemand() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := a.RefreshIfNeeded(ctx); err != nil {
		logger.Warn("Uniportal 短期令牌按需续期失败", zap.Error(err))
	}
}

// GetSSOUUID 实现 crawler.AuthProvider
func (a *UniportalAuth) GetSSOUUID() string {
	a.mu.RLock()
	uuid := a.ssoUUID
	expired := !a.tokenExp.IsZero() && time.Now().After(a.tokenExp)
	mtoken := a.mtoken
	mtokenExp := a.mtokenExp
	a.mu.RUnlock()

	if (uuid == "" || expired) && mtoken != "" && (mtokenExp.IsZero() || time.Now().Before(mtokenExp)) {
		logger.Debug("Uniportal SSO UUID 缺失或短期令牌已过期，触发按需续期",
			zap.Bool("missingUuid", uuid == ""),
			zap.Bool("tokenExpired", expired),
		)
		a.refreshOnDemand()
		a.mu.RLock()
		uuid = a.ssoUUID
		expired = !a.tokenExp.IsZero() && time.Now().After(a.tokenExp)
		a.mu.RUnlock()
	}
	if uuid == "" || expired {
		return ""
	}
	return uuid
}

// GetSSOCookie 实现 crawler.AuthProvider
func (a *UniportalAuth) GetSSOCookie() string {
	a.mu.RLock()
	cookie := a.ssoCookie
	expired := !a.tokenExp.IsZero() && time.Now().After(a.tokenExp)
	mtoken := a.mtoken
	mtokenExp := a.mtokenExp
	a.mu.RUnlock()

	if (cookie == "" || expired) && mtoken != "" && (mtokenExp.IsZero() || time.Now().Before(mtokenExp)) {
		logger.Debug("Uniportal SSO Cookie 缺失或短期令牌已过期，触发按需续期",
			zap.Bool("missingCookie", cookie == ""),
			zap.Bool("tokenExpired", expired),
		)
		a.refreshOnDemand()
		a.mu.RLock()
		cookie = a.ssoCookie
		expired = !a.tokenExp.IsZero() && time.Now().After(a.tokenExp)
		a.mu.RUnlock()
	}
	if cookie == "" || expired {
		return ""
	}
	return cookie
}

// GetStatus 返回脱敏登录状态（LoggedIn 严格以短期有效 SSO 凭据为准，mtoken-only 状态由 HasMToken 单独表达）
func (a *UniportalAuth) GetStatus() AuthStatus {
	a.mu.RLock()
	defer a.mu.RUnlock()
	now := time.Now()
	tokenValid := a.ssoCookie != "" && (a.tokenExp.IsZero() || now.Before(a.tokenExp))
	mtokenValid := a.mtoken != "" && (a.mtokenExp.IsZero() || now.Before(a.mtokenExp))
	return AuthStatus{
		LoggedIn:     tokenValid,
		HasMToken:    mtokenValid,
		HasSSOUUID:   a.ssoUUID != "" && tokenValid,
		UserName:     a.userInfo.UserName,
		UID:          a.userInfo.UID,
		TokenExpiry:  a.tokenExp,
		MTokenExp:    a.mtokenExp,
		DeviceID:     a.deviceID,
		LoginURL:     buildLoginURL("zh", a.deviceID),
		LoginPending: a.loginPending,
		LoginError:   a.loginError,
	}
}

type tokenUserInfoDTO struct {
	UID            string `json:"uid"`
	UUID           string `json:"uuid"`
	TenantPublicID string `json:"tenantPublicId"`
	DisplayNameCn  string `json:"displayNameCn"`
	DisplayNameEn  string `json:"displayNameEn"`
	Email          string `json:"email"`
}

// tokenExchangeResp 对齐真实华为 OAuth2 token 响应：
// {"code":0,"msg":"success","data":{"ssouuid":"...","token":{"token":{...},"userinfo":{...}}}}
type tokenExchangeResp struct {
	Code    interface{} `json:"code"`
	Msg     string      `json:"msg"`
	Message string      `json:"message"`
	Data    struct {
		SSOUUID string `json:"ssouuid"`
		Token   struct {
			Token struct {
				UID            string `json:"uid"`
				Hwssotinter3   string `json:"hwssotinter3"`
				AuthMethod     string `json:"authmethod"`
				HwssoUniportal string `json:"hwsso_uniportal"`
				SUID           string `json:"suid"`
			} `json:"token"`
			UserInfo *tokenUserInfoDTO `json:"userinfo"`
		} `json:"token"`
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

// ParseIntoProgramPayload 解析 ICSLite 程序回调载荷：
// 若为 Base64 编码的 JSON 且包含 mtoken/errorMsg，则返回其中的 mtoken 或错误；
// 否则将输入视为用户手工录入的明文 mtoken 原样返回。
func ParseIntoProgramPayload(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("mtoken 不能为空")
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		decoded, err := enc.DecodeString(trimmed)
		if err != nil || len(decoded) == 0 {
			continue
		}
		var payload struct {
			MToken   string `json:"mtoken"`
			ErrorMsg string `json:"errorMsg"`
		}
		if err := json.Unmarshal(decoded, &payload); err != nil {
			continue
		}
		hasMToken := payload.MToken != "" || bytes.Contains(decoded, []byte(`"mtoken"`))
		hasError := payload.ErrorMsg != "" || bytes.Contains(decoded, []byte(`"errorMsg"`))
		if !hasMToken && !hasError {
			continue
		}
		// 对齐 ICSLite intoProgram：只要存在非空 mtoken 即优先采纳，仅在 mtoken 为空时按 errorMsg 报错
		if strings.TrimSpace(payload.MToken) != "" {
			return strings.TrimSpace(payload.MToken), nil
		}
		if hasError {
			if strings.TrimSpace(payload.ErrorMsg) != "" {
				return "", fmt.Errorf("%s", strings.TrimSpace(payload.ErrorMsg))
			}
			return "", fmt.Errorf("登录回调返回错误（errorMsg 为空）")
		}
		return "", fmt.Errorf("登录回调载荷中缺少 mtoken")
	}
	return trimmed, nil
}

func icsLiteUserAgent() string {
	return fmt.Sprintf("ICS Lite / %s;Windows 11;zh;enterprise;icslite_verify_version", AppVersion)
}

// ExchangeMToken 使用 Uniportal mtoken 交换 25min 有效期的 SSO Cookie 与 ssouuid。
// mtoken 可为手工录入明文，也可为 ICSLite 程序回调的 Base64 JSON 载荷。
func (a *UniportalAuth) ExchangeMToken(ctx context.Context, mtoken string) error {
	resolved, err := ParseIntoProgramPayload(mtoken)
	if err != nil {
		logger.Warn("解析 Uniportal mtoken/登录回调载荷失败",
			zap.Int("inputBytes", len(mtoken)),
			zap.Error(err),
		)
		return err
	}
	if resolved == "" {
		return fmt.Errorf("mtoken 不能为空")
	}
	// 与自动续期/按需续期串行化，避免并发交换互相覆盖短期凭据
	a.refreshLock.Lock()
	defer a.refreshLock.Unlock()
	return a.exchangeToken(ctx, resolved, false)
}

// exchangeToken 执行 mtoken -> SSO token 交换。
// isRefresh=false 为初次登录：在请求前即持久化 mtoken/mtokenExp/deviceID，
// 防止网络瞬时失败丢失 mtoken；isRefresh=true 为续期：绝不改写/延长 mtokenExp。
func (a *UniportalAuth) exchangeToken(ctx context.Context, mtoken string, isRefresh bool) error {
	mtoken = strings.TrimSpace(mtoken)
	if mtoken == "" {
		return fmt.Errorf("mtoken 不能为空")
	}

	if !isRefresh {
		now := time.Now()
		a.mu.Lock()
		if a.deviceID == "" {
			a.deviceID = GetDeviceID()
		}
		a.mtoken = mtoken
		a.mtokenExp = now.Add(MTokenTTL)
		a.persistLocked()
		a.mu.Unlock()
	}

	a.mu.RLock()
	tokenURL := a.tokenURL
	devID := a.deviceID
	client := a.httpClient
	a.mu.RUnlock()

	payload, err := json.Marshal(map[string]string{
		"mtoken":   mtoken,
		"deviceId": devID,
		"clientIp": GetLocalIPv4(),
		"version":  ClientVersion,
	})
	if err != nil {
		logger.Error("构造 Uniportal Token 请求体失败", zap.String("tokenUrl", tokenURL), zap.Error(err))
		return fmt.Errorf("构造 Token 请求体失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, bytes.NewReader(payload))
	if err != nil {
		logger.Error("构造 Uniportal Token 请求失败",
			zap.String("tokenUrl", tokenURL),
			zap.Bool("isRefresh", isRefresh),
			zap.Error(err),
		)
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", icsLiteUserAgent())

	logger.Debug("开始使用 mtoken 换取 Uniportal SSO Token",
		zap.String("tokenUrl", tokenURL),
		zap.String("deviceId", devID),
		zap.Bool("isRefresh", isRefresh),
	)
	start := time.Now()
	resp, err := client.Do(req)
	latency := time.Since(start)
	if err != nil {
		logger.Error("请求 Uniportal Token 交换接口失败",
			zap.String("tokenUrl", tokenURL),
			zap.Bool("isRefresh", isRefresh),
			zap.Duration("latency", latency),
			zap.Error(err),
		)
		return fmt.Errorf("换取 SSO Token 请求失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		logger.Error("读取 Uniportal Token 响应体失败",
			zap.String("tokenUrl", tokenURL),
			zap.Int("status", resp.StatusCode),
			zap.Bool("isRefresh", isRefresh),
			zap.Duration("latency", latency),
			zap.Error(err),
		)
		return fmt.Errorf("读取 Token 响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Warn("Uniportal Token 交换接口返回非 2xx 响应",
			zap.String("tokenUrl", tokenURL),
			zap.Int("status", resp.StatusCode),
			zap.Bool("isRefresh", isRefresh),
			zap.Int("bodyBytes", len(body)),
			zap.Duration("latency", latency),
		)
	}

	var parsed tokenExchangeResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		logger.Error("解析 Uniportal Token JSON 失败",
			zap.String("tokenUrl", tokenURL),
			zap.Int("status", resp.StatusCode),
			zap.Bool("isRefresh", isRefresh),
			zap.Int("bodyBytes", len(body)),
			zap.Duration("latency", latency),
			zap.Error(err),
		)
		return fmt.Errorf("解析 Token 响应失败 (HTTP %d): %w", resp.StatusCode, err)
	}

	codeStr := formatCode(parsed.Code)
	msg := strings.TrimSpace(parsed.Msg)
	message := strings.TrimSpace(parsed.Message)
	errorText := msg
	if errorText == "" {
		errorText = message
	}

	// mtoken 失效码可能出现在 code、msg 或 message 字段，命中后立即清空本地凭据
	invalidCode := ""
	for _, candidate := range []string{codeStr, msg, message} {
		if invalidMTokenCodes[candidate] {
			invalidCode = candidate
			break
		}
	}
	if invalidCode != "" {
		logger.Warn("Uniportal mtoken 已失效，清空本地凭据",
			zap.Int("status", resp.StatusCode),
			zap.String("code", codeStr),
			zap.String("msg", msg),
			zap.String("message", message),
			zap.Bool("isRefresh", isRefresh),
		)
		a.clearCredentials()
		return fmt.Errorf("登录态已失效 (%s)，请重新登录华为账号", invalidCode)
	}

	// code == -1 或任意非成功 code（空/"0"/"200"/"success"/"<nil>" 以外）均视为业务失败
	nonSuccess := codeStr != "" && codeStr != "0" && codeStr != "200" && strings.ToLower(codeStr) != "success" && codeStr != "<nil>"
	if nonSuccess {
		if errorText == "" {
			errorText = "unknown error"
		}
		logger.Warn("Uniportal Token 交换返回业务失败",
			zap.Int("status", resp.StatusCode),
			zap.String("code", codeStr),
			zap.String("msg", msg),
			zap.String("message", message),
			zap.Bool("isRefresh", isRefresh),
		)
		return fmt.Errorf("换取 Token 失败 (code=%s): %s", codeStr, errorText)
	}

	// 严格校验：必须存在至少一个真实 SSO Cookie 字段，绝不允许仅凭 ssouuid 判定登录成功
	t := parsed.Data.Token.Token
	var cookieParts []string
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
	if len(cookieParts) == 0 {
		logger.Warn("Uniportal Token 响应缺少 data.token.token 中的 SSO Cookie 字段，拒绝登录",
			zap.Int("status", resp.StatusCode),
			zap.String("code", codeStr),
			zap.Bool("hasSSOUUID", parsed.Data.SSOUUID != ""),
			zap.Bool("isRefresh", isRefresh),
		)
		return fmt.Errorf("Token 响应中未包含有效 SSO 凭据")
	}

	userInfo := parsed.Data.Token.UserInfo
	if userInfo == nil {
		logger.Warn("Uniportal Token 响应缺少 data.token.userinfo 对象，拒绝登录",
			zap.Int("status", resp.StatusCode),
			zap.String("code", codeStr),
			zap.Bool("isRefresh", isRefresh),
		)
		return fmt.Errorf("Token 响应中缺少 userinfo 用户信息")
	}
	uid := userInfo.UID
	if uid == "" {
		uid = t.UID
	}
	userName := userInfo.DisplayNameCn
	if userName == "" {
		userName = userInfo.DisplayNameEn
	}
	if userName == "" {
		userName = userInfo.UID
	}
	if userName == "" {
		userName = t.UID
	}

	now := time.Now()
	a.mu.Lock()
	// 续期场景保持既有 mtoken/mtokenExp 不变，仅刷新短期 SSO 凭据
	a.ssoUUID = parsed.Data.SSOUUID
	a.ssoCookie = strings.Join(cookieParts, "; ")
	a.tokenExp = now.Add(TokenTTL)
	a.loginError = ""
	a.userInfo = UserInfo{
		UID:      uid,
		UserName: userName,
		Email:    userInfo.Email,
	}
	a.persistLocked()
	a.mu.Unlock()

	logger.Info("Uniportal OAuth2 登录成功",
		zap.String("uid", uid),
		zap.Bool("hasSsoUuid", parsed.Data.SSOUUID != ""),
		zap.Bool("isRefresh", isRefresh),
	)
	return nil
}

// RefreshIfNeeded 当短期 token 临近过期（2 分钟内）或 SSO 字段缺失且 mtoken 有效时自动续期
func (a *UniportalAuth) RefreshIfNeeded(ctx context.Context) error {
	a.refreshLock.Lock()
	defer a.refreshLock.Unlock()

	a.mu.RLock()
	mtoken := a.mtoken
	mtokenExp := a.mtokenExp
	tokenExp := a.tokenExp
	ssoCookie := a.ssoCookie
	ssoUUID := a.ssoUUID
	a.mu.RUnlock()

	if mtoken == "" {
		return nil
	}
	now := time.Now()
	if !mtokenExp.IsZero() && now.After(mtokenExp) {
		a.clearCredentials()
		return fmt.Errorf("mtoken 已过期，请重新登录")
	}
	if ssoCookie != "" && ssoUUID != "" && !tokenExp.IsZero() && time.Until(tokenExp) > 2*time.Minute {
		return nil
	}
	return a.exchangeToken(ctx, mtoken, true)
}

// Logout 调用官网注销并清空本地加密凭据。
// mtoken 为空或已过期时仅清理本地凭据，不发起网络请求。
func (a *UniportalAuth) Logout(ctx context.Context) error {
	a.CancelInteractiveLogin()
	// 与登录/续期串行化，避免注销完成后在途续期又写回短期凭据
	a.refreshLock.Lock()
	defer a.refreshLock.Unlock()

	a.mu.RLock()
	logoutURL := a.logoutURL
	ssoUUID := a.ssoUUID
	mtoken := a.mtoken
	mtokenExp := a.mtokenExp
	devID := a.deviceID
	client := a.httpClient
	a.mu.RUnlock()

	now := time.Now()
	mtokenValid := mtoken != "" && (mtokenExp.IsZero() || now.Before(mtokenExp))
	if !mtokenValid {
		a.clearCredentials()
		logger.Info("Uniportal mtoken 为空或已过期，已清理本地凭据")
		return nil
	}

	payload, err := json.Marshal(map[string]string{
		"mtoken":   mtoken,
		"deviceId": devID,
		"clientIp": GetLocalIPv4(),
		"version":  ClientVersion,
		"ssouuid":  ssoUUID,
	})
	if err != nil {
		logger.Warn("构造 Uniportal 注销请求体失败", zap.Error(err))
	} else if req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, logoutURL, bytes.NewReader(payload)); reqErr != nil {
		logger.Warn("构造 Uniportal 注销请求失败", zap.String("logoutUrl", logoutURL), zap.Error(reqErr))
	} else {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("User-Agent", icsLiteUserAgent())
		// 注销请求绝不携带 Cookie/ssouuid 头部，凭据仅在 JSON body 中传递
		start := time.Now()
		resp, doErr := client.Do(req)
		latency := time.Since(start)
		if doErr != nil {
			logger.Warn("调用 Uniportal 注销接口失败",
				zap.String("logoutUrl", logoutURL),
				zap.Duration("latency", latency),
				zap.Error(doErr),
			)
		} else {
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				logger.Warn("Uniportal 注销接口返回非 2xx 响应",
					zap.String("logoutUrl", logoutURL),
					zap.Int("status", resp.StatusCode),
					zap.Duration("latency", latency),
				)
			} else {
				logger.Debug("Uniportal 注销接口调用成功",
					zap.Int("status", resp.StatusCode),
					zap.Duration("latency", latency),
				)
			}
			if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
				logger.Debug("读取 Uniportal 注销响应体失败", zap.Error(copyErr))
			}
			if closeErr := resp.Body.Close(); closeErr != nil {
				logger.Debug("关闭 Uniportal 注销响应体失败", zap.Error(closeErr))
			}
		}
	}

	a.clearCredentials()
	newDeviceID := GetDeviceID()
	a.mu.Lock()
	a.deviceID = newDeviceID
	a.persistLocked()
	a.mu.Unlock()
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
	a.loginError = ""
	a.persistLocked()
	a.mu.Unlock()
}

// StartAutoRefresher 启动后台自动续期协程
func (a *UniportalAuth) StartAutoRefresher(ctx context.Context) {
	logger.Info("Uniportal 自动续期后台循环已启动", zap.Duration("interval", 60*time.Second))
	logger.SafeGo("uniportal-auto-refresher", func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		defer logger.Info("Uniportal 自动续期后台循环已停止")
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
	})
}
