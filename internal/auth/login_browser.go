package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

// ErrNoLoginBrowser 表示系统未安装可用于内嵌登录窗口的 Edge/Chrome。
var ErrNoLoginBrowser = errors.New("未找到可用于内嵌登录的 Edge/Chrome 浏览器")

const (
	loginBridgeBindingName = "__hwdocsIntoProgram"
	loginBridgeUAKeyword   = "windowsprogram"
	loginStartupTimeout    = 20 * time.Second
)

// loginBridgeScript 在每个新文档创建时注入，模拟官方 ICSLite 桌面客户端的
// window.external.intoProgram(jsBridge) 回调接口，将 base64 JSON 载荷转发给 Go 侧。
const loginBridgeScript = `(function () {
  if (window.__hwdocsBridgeInstalled) { return; }
  window.__hwdocsBridgeInstalled = true;
  function deliver(payload) {
    var text = "";
    try {
      if (typeof payload === "string") { text = payload; }
      else if (payload !== null && payload !== undefined) { text = JSON.stringify(payload); }
    } catch (e) { text = String(payload); }
    try {
      if (typeof window.__hwdocsIntoProgram === "function") {
        window.__hwdocsIntoProgram(text);
        return;
      }
    } catch (e) {}
    try { window.__hwdocsCapturedPayload = text; } catch (e) {}
  }
  var bridge = { intoProgram: deliver };
  try {
    var ext = window.external;
    if (ext && (typeof ext === "object" || typeof ext === "function")) {
      try {
        Object.defineProperty(ext, "intoProgram", { configurable: true, writable: true, value: deliver });
      } catch (e) { ext.intoProgram = deliver; }
    }
  } catch (e) {}
  try {
    if (!window.external || typeof window.external.intoProgram !== "function") {
      Object.defineProperty(window, "external", { configurable: true, writable: true, value: bridge });
    }
  } catch (e) {
    try { window.external = bridge; } catch (e2) {}
  }
})();`

// findLoginBrowser 查找可用于内嵌登录的 Chromium 浏览器（优先 Edge，其次 Chrome）。
// 可通过环境变量 HWDOCS_LOGIN_BROWSER 指定浏览器可执行文件路径。
func findLoginBrowser() (string, error) {
	if override := strings.TrimSpace(os.Getenv("HWDOCS_LOGIN_BROWSER")); override != "" {
		if isExecutableFile(override) {
			return override, nil
		}
		if p, err := exec.LookPath(override); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("%w: HWDOCS_LOGIN_BROWSER=%s 不可用", ErrNoLoginBrowser, override)
	}

	var names, fixed []string
	switch runtime.GOOS {
	case "windows":
		names = []string{"msedge.exe", "chrome.exe"}
		fixed = windowsBrowserCandidates()
	case "darwin":
		names = []string{"microsoft-edge", "google-chrome", "chromium"}
		fixed = []string{
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		}
	default:
		names = []string{"microsoft-edge", "microsoft-edge-stable", "google-chrome", "google-chrome-stable", "chromium", "chromium-browser"}
	}
	for _, name := range names {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	for _, p := range fixed {
		if isExecutableFile(p) {
			return p, nil
		}
	}
	return "", ErrNoLoginBrowser
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		return false
	}
	return true
}

func windowsBrowserCandidates() []string {
	roots := []string{
		os.Getenv("ProgramFiles"),
		os.Getenv("ProgramFiles(x86)"),
		os.Getenv("ProgramW6432"),
		os.Getenv("LocalAppData"),
	}
	rels := []string{
		filepath.Join("Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join("Google", "Chrome", "Application", "chrome.exe"),
	}
	var out []string
	for _, rel := range rels {
		for _, root := range roots {
			if root == "" {
				continue
			}
			out = append(out, filepath.Join(root, rel))
		}
	}
	return out
}

// captureLoginPayloadForBrowser 使用已解析的浏览器路径启动内嵌登录窗口并等待 intoProgram 回调。
func captureLoginPayloadForBrowser(ctx context.Context, browserPath, loginURL string) (string, error) {
	return captureLoginPayloadWithBrowser(ctx, browserPath, loginURL, nil)
}

// captureLoginPayloadWithBrowser 启动专用无痕临时配置的 Chromium 应用窗口：
// 1. 通过 --remote-debugging-port=0 + 临时 user-data-dir 连接 CDP；
// 2. 先注入 window.external.intoProgram 桥与 windowsprogram UA，再导航到官方登录页；
// 3. 等待页面调用 intoProgram(base64Json) 并返回原始载荷。
func captureLoginPayloadWithBrowser(ctx context.Context, browserPath, loginURL string, extraArgs []string) (string, error) {
	if strings.TrimSpace(browserPath) == "" {
		return "", ErrNoLoginBrowser
	}
	if _, err := url.ParseRequestURI(strings.TrimSpace(loginURL)); err != nil {
		return "", fmt.Errorf("登录地址无效: %w", err)
	}

	profileDir, err := os.MkdirTemp("", "hwdocs-login-")
	if err != nil {
		return "", fmt.Errorf("创建登录窗口临时目录失败: %w", err)
	}

	args := []string{
		"--remote-debugging-port=0",
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-sync",
		"--disable-translate",
		"--disable-background-mode",
		"--disable-popup-blocking",
		"--window-size=560,840",
		"--app=about:blank",
	}
	args = append(args, extraArgs...)

	start := time.Now()
	logger.Debug("启动内嵌登录浏览器进程",
		zap.String("browserPath", browserPath),
		zap.Int("extraArgs", len(extraArgs)),
	)
	cmd := exec.Command(browserPath, args...)
	if err := cmd.Start(); err != nil {
		logger.Error("启动内嵌登录浏览器进程失败", zap.String("browserPath", browserPath), zap.Error(err))
		_ = os.RemoveAll(profileDir)
		return "", fmt.Errorf("启动登录窗口失败: %w", err)
	}
	procDone := make(chan struct{})
	var browserClosing atomic.Bool
	logger.SafeGo(fmt.Sprintf("login-browser-wait-%d", cmd.Process.Pid), func() {
		defer close(procDone)
		waitErr := cmd.Wait()
		if waitErr != nil && !browserClosing.Load() {
			logger.Warn("内嵌登录浏览器进程异常退出",
				zap.String("browserPath", browserPath),
				zap.Error(waitErr),
			)
		}
	})

	var cdp *cdpClient
	closed := false
	closeBrowser := func() {
		if closed {
			return
		}
		closed = true
		browserClosing.Store(true)
		if cdp != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
			_, _ = cdp.call(closeCtx, "Browser.close", nil)
			cancel()
			cdp.close()
		}
		select {
		case <-procDone:
		case <-time.After(1500 * time.Millisecond):
			killLoginBrowserProcess(cmd)
			select {
			case <-procDone:
			case <-time.After(2 * time.Second):
				logger.Warn("登录浏览器进程在强制结束后仍未退出", zap.Int("pid", cmd.Process.Pid))
			}
		}
	}
	defer func() {
		closeBrowser()
		removeLoginProfileDir(profileDir)
	}()

	port, err := waitForDevToolsPort(ctx, profileDir, procDone, loginStartupTimeout)
	if err != nil {
		return "", err
	}
	targetWS, err := waitForPageTargetWS(ctx, port, procDone, loginStartupTimeout)
	if err != nil {
		return "", err
	}

	bindingCh := make(chan string, 8)
	cdp, err = dialCDP(ctx, targetWS, func(method string, params json.RawMessage) {
		if method != "Runtime.bindingCalled" {
			return
		}
		var evt struct {
			Name    string `json:"name"`
			Payload string `json:"payload"`
		}
		if json.Unmarshal(params, &evt) != nil {
			return
		}
		if evt.Name != loginBridgeBindingName || strings.TrimSpace(evt.Payload) == "" {
			return
		}
		select {
		case bindingCh <- evt.Payload:
			logger.Debug("收到内嵌登录窗口 intoProgram 回调", zap.Int("payloadBytes", len(evt.Payload)))
		default:
			logger.Warn("内嵌登录窗口回调通道已满，丢弃一条 intoProgram 回调", zap.Int("payloadBytes", len(evt.Payload)))
		}
	})
	if err != nil {
		return "", fmt.Errorf("连接登录窗口调试通道失败: %w", err)
	}

	for _, step := range []struct {
		method string
		params interface{}
	}{
		{"Runtime.enable", nil},
		{"Page.enable", nil},
		{"Network.enable", nil},
		{"Runtime.addBinding", map[string]interface{}{"name": loginBridgeBindingName}},
	} {
		if _, err := cdp.call(ctx, step.method, step.params); err != nil {
			return "", fmt.Errorf("初始化登录窗口失败（%s）: %w", step.method, err)
		}
	}

	userAgent := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/151.0.0.0 Safari/537.36"
	if res, err := cdp.call(ctx, "Runtime.evaluate", map[string]interface{}{
		"expression":    "navigator.userAgent",
		"returnByValue": true,
	}); err == nil {
		var eval struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		if json.Unmarshal(res, &eval) == nil && strings.TrimSpace(eval.Result.Value) != "" {
			userAgent = strings.TrimSpace(eval.Result.Value)
		}
	}
	if !strings.Contains(userAgent, loginBridgeUAKeyword) {
		userAgent += " " + loginBridgeUAKeyword
	}
	if _, err := cdp.call(ctx, "Network.setUserAgentOverride", map[string]interface{}{
		"userAgent": userAgent,
	}); err != nil {
		return "", fmt.Errorf("设置登录窗口 User-Agent 失败: %w", err)
	}
	if _, err := cdp.call(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]interface{}{
		"source": loginBridgeScript,
	}); err != nil {
		return "", fmt.Errorf("注入登录回调桥失败: %w", err)
	}

	navRes, err := cdp.call(ctx, "Page.navigate", map[string]interface{}{"url": strings.TrimSpace(loginURL)})
	if err != nil {
		return "", fmt.Errorf("打开登录页失败: %w", err)
	}
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	if json.Unmarshal(navRes, &nav) == nil && nav.ErrorText != "" {
		return "", fmt.Errorf("打开登录页失败: %s", nav.ErrorText)
	}
	logger.Info("内嵌华为账号登录窗口已打开，等待 intoProgram 回调",
		zap.Int("port", port),
		zap.Duration("startupElapsed", time.Since(start)),
	)

	for {
		select {
		case payload := <-bindingCh:
			if strings.TrimSpace(payload) != "" {
				return payload, nil
			}
		case <-ctx.Done():
			return "", ctx.Err()
		case <-procDone:
			select {
			case payload := <-bindingCh:
				if strings.TrimSpace(payload) != "" {
					return payload, nil
				}
			case <-time.After(150 * time.Millisecond):
			}
			return "", errors.New("登录窗口已关闭，未收到登录结果")
		case <-cdp.done():
			select {
			case payload := <-bindingCh:
				if strings.TrimSpace(payload) != "" {
					return payload, nil
				}
			case <-time.After(150 * time.Millisecond):
			}
			return "", errors.New("登录窗口连接已关闭，未收到登录结果")
		}
	}
}

func waitForDevToolsPort(ctx context.Context, profileDir string, procDone <-chan struct{}, timeout time.Duration) (int, error) {
	portFile := filepath.Join(profileDir, "DevToolsActivePort")
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	lastState := ""
	for {
		if data, err := os.ReadFile(portFile); err == nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(lines) > 0 {
				if port, pErr := strconv.Atoi(strings.TrimSpace(lines[0])); pErr == nil && port > 0 && port <= 65535 {
					return port, nil
				} else if pErr != nil {
					lastState = "DevToolsActivePort 端口解析失败: " + pErr.Error()
				} else {
					lastState = "DevToolsActivePort 端口值无效: " + strings.TrimSpace(lines[0])
				}
			} else {
				lastState = "DevToolsActivePort 文件为空"
			}
		} else {
			lastState = "读取 DevToolsActivePort 失败: " + err.Error()
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-procDone:
			return 0, errors.New("登录窗口启动失败：浏览器提前退出")
		case <-timer.C:
			logger.Warn("等待登录浏览器调试端口超时",
				zap.Duration("timeout", timeout),
				zap.String("lastState", lastState),
			)
			return 0, errors.New("启动登录窗口超时")
		case <-ticker.C:
		}
	}
}

func waitForPageTargetWS(ctx context.Context, port int, procDone <-chan struct{}, timeout time.Duration) (string, error) {
	client := &http.Client{Timeout: 2 * time.Second}
	listURL := fmt.Sprintf("http://127.0.0.1:%d/json/list", port)
	deadline := time.Now().Add(timeout)
	lastErr := ""
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err == nil {
			resp, doErr := client.Do(req)
			if doErr == nil {
				var targets []struct {
					Type                 string `json:"type"`
					WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
				}
				decErr := json.NewDecoder(resp.Body).Decode(&targets)
				_ = resp.Body.Close()
				if decErr == nil {
					for _, t := range targets {
						if t.Type == "page" && t.WebSocketDebuggerURL != "" {
							return rewriteDevToolsWS(t.WebSocketDebuggerURL, port), nil
						}
					}
					lastErr = "调试目标列表中未找到 page 类型目标"
				} else {
					lastErr = "解析 /json/list 响应失败: " + decErr.Error()
				}
			} else {
				lastErr = "请求 /json/list 失败: " + doErr.Error()
			}
		} else {
			lastErr = err.Error()
		}
		if time.Now().After(deadline) {
			logger.Warn("等待登录浏览器页面调试目标超时",
				zap.Int("port", port),
				zap.Duration("timeout", timeout),
				zap.String("lastError", lastErr),
			)
			return "", errors.New("连接登录窗口超时")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-procDone:
			return "", errors.New("登录窗口启动失败：浏览器提前退出")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func rewriteDevToolsWS(raw string, port int) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	return u.String()
}

func killLoginBrowserProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	if runtime.GOOS == "windows" {
		kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
		if err := kill.Run(); err == nil {
			return
		}
	}
	_ = cmd.Process.Kill()
}

func removeLoginProfileDir(dir string) {
	var lastErr error
	for i := 0; i < 10; i++ {
		if err := os.RemoveAll(dir); err == nil {
			return
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	logger.Warn("清理登录窗口临时目录失败", zap.String("dir", dir), zap.Error(lastErr))
}

type cdpCallResult struct {
	result json.RawMessage
	err    error
}

type cdpClient struct {
	conn      *websocket.Conn
	writeMu   sync.Mutex
	mu        sync.Mutex
	nextID    int
	pending   map[int]chan cdpCallResult
	doneCh    chan struct{}
	closeOnce sync.Once
	onEvent   func(method string, params json.RawMessage)
}

func dialCDP(ctx context.Context, wsURL string, onEvent func(method string, params json.RawMessage)) (*cdpClient, error) {
	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = 10 * time.Second
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(8 << 20)
	c := &cdpClient{
		conn:    conn,
		pending: make(map[int]chan cdpCallResult),
		doneCh:  make(chan struct{}),
		onEvent: onEvent,
	}
	logger.SafeGo("login-cdp-read-loop", c.readLoop)
	return c, nil
}

func (c *cdpClient) done() <-chan struct{} {
	return c.doneCh
}

func (c *cdpClient) readLoop() {
	defer c.shutdown()
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			select {
			case <-c.doneCh:
			default:
				logger.Warn("登录窗口 CDP 连接读取失败", zap.Error(err))
			}
			return
		}
		var msg struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ch != nil {
				if msg.Error != nil {
					ch <- cdpCallResult{err: fmt.Errorf("CDP 错误 %d: %s", msg.Error.Code, msg.Error.Message)}
				} else {
					ch <- cdpCallResult{result: msg.Result}
				}
			}
			continue
		}
		if msg.Method != "" && c.onEvent != nil {
			c.onEvent(msg.Method, msg.Params)
		}
	}
}

func (c *cdpClient) call(ctx context.Context, method string, params interface{}) (json.RawMessage, error) {
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		rawParams = b
	}

	ch := make(chan cdpCallResult, 1)
	c.mu.Lock()
	select {
	case <-c.doneCh:
		c.mu.Unlock()
		return nil, errors.New("登录窗口连接已关闭")
	default:
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()

	msg := map[string]interface{}{"id": id, "method": method}
	if len(rawParams) > 0 {
		msg["params"] = rawParams
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		c.removePending(id)
		return nil, err
	}
	c.writeMu.Lock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err = c.conn.WriteMessage(websocket.TextMessage, payload)
	c.writeMu.Unlock()
	if err != nil {
		c.removePending(id)
		return nil, err
	}

	select {
	case res := <-ch:
		return res.result, res.err
	case <-c.doneCh:
		return nil, errors.New("登录窗口连接已关闭")
	case <-ctx.Done():
		c.removePending(id)
		return nil, ctx.Err()
	}
}

func (c *cdpClient) removePending(id int) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *cdpClient) close() {
	c.shutdown()
}

func (c *cdpClient) shutdown() {
	c.closeOnce.Do(func() {
		close(c.doneCh)
		c.mu.Lock()
		for id, ch := range c.pending {
			delete(c.pending, id)
			select {
			case ch <- cdpCallResult{err: errors.New("登录窗口连接已关闭")}:
			default:
			}
		}
		c.mu.Unlock()
		_ = c.conn.Close()
	})
}
