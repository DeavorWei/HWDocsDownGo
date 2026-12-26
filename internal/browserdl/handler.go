package browserdl

import (
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

// TaskEnqueuer 抽象下载任务入队接口（解耦 browserdl 与 downloader 包）
type TaskEnqueuer interface {
	EnqueueBrowserTask(t TaskDTO) (string, error)
	HasDuplicateTask(fileName, downloadURL string) bool
}

// ConfigProvider 动态读取下载根目录与自定义白名单
type ConfigProvider struct {
	GetDefaultDir     func() string
	GetCustomOrigins  func() []string
	ChooseDir         func(initialDir string) (string, error)
	OnOpenDownloadTab func()
}

// wsClient 表示一条已建立的浏览器接管连接；每条连接串行写，避免 gorilla/websocket 并发写 panic。
type wsClient struct {
	conn       *websocket.Conn
	writeMu    sync.Mutex
	remoteAddr string
	origin     string
}

func (c *wsClient) writeText(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return c.conn.WriteMessage(websocket.TextMessage, payload)
}

// Handler 处理来自华为官网浏览器的 ICSLite 兼容 WebSocket 协议
type Handler struct {
	enqueuer TaskEnqueuer
	cfg      ConfigProvider
	upgrader websocket.Upgrader
	dirMu    sync.RWMutex
	lastDir  string

	connMu sync.Mutex
	conns  map[*wsClient]struct{}
}

// NewHandler 创建浏览器下载接管处理器
func NewHandler(enqueuer TaskEnqueuer, cfg ConfigProvider) *Handler {
	h := &Handler{
		enqueuer: enqueuer,
		cfg:      cfg,
		conns:    make(map[*wsClient]struct{}),
	}
	h.upgrader = websocket.Upgrader{
		ReadBufferSize:  8192,
		WriteBufferSize: 8192,
		CheckOrigin: func(r *http.Request) bool {
			var custom []string
			if h.cfg.GetCustomOrigins != nil {
				custom = h.cfg.GetCustomOrigins()
			}
			ok := IsAllowedOrigin(r.Header.Get("Origin"), custom)
			if !ok {
				logger.Warn("拒绝未授权 Origin 的浏览器接管 WS 连接",
					zap.String("origin", clipForLog(r.Header.Get("Origin"), 256)),
					zap.String("remoteAddr", r.RemoteAddr),
				)
			}
			return ok
		},
	}
	return h
}

func (h *Handler) addClient(c *wsClient) {
	h.connMu.Lock()
	if h.conns == nil {
		h.conns = make(map[*wsClient]struct{})
	}
	h.conns[c] = struct{}{}
	h.connMu.Unlock()
}

func (h *Handler) removeClient(c *wsClient) {
	h.connMu.Lock()
	delete(h.conns, c)
	h.connMu.Unlock()
}

// activeConnections 返回当前活跃的兼容 WS 连接数（供测试与诊断使用）。
func (h *Handler) activeConnections() int {
	h.connMu.Lock()
	defer h.connMu.Unlock()
	return len(h.conns)
}

// CloseAll 关闭并移除所有活跃的浏览器接管 WebSocket 连接（在 CompatServer.Stop 时调用）。
func (h *Handler) CloseAll() {
	h.connMu.Lock()
	clients := make([]*wsClient, 0, len(h.conns))
	for c := range h.conns {
		clients = append(clients, c)
	}
	h.conns = make(map[*wsClient]struct{})
	h.connMu.Unlock()

	for _, c := range clients {
		_ = c.conn.Close()
	}
}

// broadcastResponse 将响应序列化为标准线协议 JSON 并广播到所有活跃连接
// （包含发起本次请求的连接），对齐 ICSLite DlWebSocketHandler 的会话广播语义。
func (h *Handler) broadcastResponse(resp WSResponse) {
	payload, err := json.Marshal(resp)
	if err != nil {
		logger.Warn("序列化浏览器接管 WS 响应失败", zap.Error(err))
		return
	}
	h.connMu.Lock()
	clients := make([]*wsClient, 0, len(h.conns))
	for c := range h.conns {
		clients = append(clients, c)
	}
	h.connMu.Unlock()

	for _, c := range clients {
		if err := c.writeText(payload); err != nil {
			logger.Warn("浏览器接管 WS 广播写入失败，移除失效连接",
				zap.String("remoteAddr", c.remoteAddr),
				zap.String("origin", c.origin),
				zap.Int("payloadBytes", len(payload)),
				zap.Error(err),
			)
			h.removeClient(c)
			_ = c.conn.Close()
		}
	}
}

// ServeWS 处理单个 WebSocket 连接（1MB 读上限，写串行化，连接登记后参与全局广播）
func (h *Handler) ServeWS(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		logger.Warn("浏览器接管 WS 握手升级失败",
			zap.String("origin", clipForLog(r.Header.Get("Origin"), 256)),
			zap.String("remoteAddr", r.RemoteAddr),
			zap.Error(err),
		)
		return
	}
	conn.SetReadLimit(MaxWSMessageSize)
	origin := clipForLog(r.Header.Get("Origin"), 256)
	client := &wsClient{conn: conn, remoteAddr: r.RemoteAddr, origin: origin}
	h.addClient(client)
	logger.Info("浏览器下载接管 WS 已建立连接", zap.String("origin", origin), zap.String("remoteAddr", r.RemoteAddr))
	defer func() {
		h.removeClient(client)
		_ = conn.Close()
		logger.Debug("浏览器下载接管 WS 连接已关闭", zap.String("remoteAddr", r.RemoteAddr))
	}()

	for {
		_, msgBytes, err := conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
				logger.Warn("浏览器下载接管 WS 连接异常断开",
					zap.String("origin", origin),
					zap.String("remoteAddr", r.RemoteAddr),
					zap.Error(err),
				)
			} else {
				logger.Debug("浏览器下载接管 WS 读循环结束", zap.String("remoteAddr", r.RemoteAddr), zap.Error(err))
			}
			break
		}
		resp := h.DispatchMessage(msgBytes)
		h.broadcastResponse(resp)
	}
}

// DispatchMessage 解析并分发 ICSLite 兼容 WS RPC 消息（便于直接单元测试）。
// 收到的标准帧为 {"type":"...","message":"..."}，返回的 WSResponse 同样仅含 type/message。
func (h *Handler) DispatchMessage(raw []byte) WSResponse {
	var msg WSMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		logger.Warn("收到非法浏览器接管 WS JSON 报文", zap.Int("rawBytes", len(raw)), zap.Error(err))
		return WSResponse{Type: "Service", Message: "400"}
	}
	logger.Debug("处理浏览器接管 WS 消息", zap.String("type", clipForLog(msg.Type, 128)), zap.Int("rawBytes", len(raw)))

	switch msg.Type {
	case MsgSupportVersion, MsgSupportHOUPVersion, MsgSupportNCEEasyGetVer, MsgICSLiteCommonVersion:
		return WSResponse{Type: msg.Type, Message: CompatVersion}

	case MsgSupportDefaultDir:
		return WSResponse{Type: MsgSupportDefaultDir, Message: h.getCurrentDir()}

	case MsgSupportNewDir:
		// 对齐 NewDlDirMessageImpl：不创建任何目录，仅返回当前目录信息。
		return WSResponse{Type: MsgSupportDefaultDir, Message: h.newDirMessage()}

	case MsgSupportChooseDir:
		return WSResponse{Type: MsgSupportChooseDir, Message: h.chooseDir()}

	case MsgSupportRepeatTask:
		return WSResponse{Type: MsgSupportRepeatTask, Message: h.repeatTasksMessage(msg)}

	case MsgSupportDL, MsgICSLiteCommonDL:
		return WSResponse{Type: msg.Type, Message: h.downloadTasksMessage(msg)}

	default:
		logger.Warn("收到未知类型的浏览器接管 WS 消息，返回 404",
			zap.String("type", clipForLog(msg.Type, 128)),
			zap.Int("rawBytes", len(raw)),
		)
		return WSResponse{Type: "Service", Message: "404"}
	}
}

// newDirMessage 构造 LastNewDlDirMessage 对应的 JSON 字符串（对齐 ICSLite DownloadSettingDto 字符串字段契约）。
func (h *Handler) newDirMessage() string {
	payload := struct {
		Path               string   `json:"path"`
		Number             string   `json:"number"`
		Speed              string   `json:"speed"`
		SpeedType          string   `json:"speedType"`
		BackupDownloadDirs []string `json:"backupDownloadDirs"`
	}{
		Path:               h.getCurrentDir(),
		Number:             "5",
		Speed:              "",
		SpeedType:          "0",
		BackupDownloadDirs: []string{},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		logger.Warn("序列化浏览器接管新目录信息失败", zap.Error(err))
		return "{}"
	}
	return string(b)
}

// chooseDir 执行浏览器“选择目录”交互；失败或取消时回退到当前默认目录（不改写全局默认下载目录，与 ICSLite 保持一致）。
func (h *Handler) chooseDir() string {
	initial := h.getCurrentDir()
	if h.cfg.ChooseDir == nil {
		return initial
	}
	chosen, err := h.cfg.ChooseDir(initial)
	if err != nil {
		logger.Warn("浏览器接管选择目录失败，回退当前目录", zap.Error(err))
		return initial
	}
	chosen = strings.TrimSpace(chosen)
	if chosen == "" {
		return initial
	}
	return chosen
}

// repeatTasksMessage 解析任务数组、按 URL 查重并为每个任务回填 repeated 标记。
func (h *Handler) repeatTasksMessage(msg WSMessage) string {
	tasks, _ := extractTasks(msg)
	if tasks == nil {
		tasks = []TaskDTO{}
	}
	out := make([]TaskDTO, len(tasks))
	for i, t := range tasks {
		t.Repeated = h.isDuplicateURL(t.DownloadURL)
		out[i] = t
	}
	b, err := json.Marshal(out)
	if err != nil {
		logger.Warn("序列化浏览器接管查重结果失败", zap.Error(err))
		return "[]"
	}
	return string(b)
}

// isDuplicateURL 仅按 URL 查重：trim 后同时匹配原始 URL 与 HTML 反转义后的 URL。
func (h *Handler) isDuplicateURL(rawURL string) bool {
	if h.enqueuer == nil {
		return false
	}
	raw := strings.TrimSpace(rawURL)
	unescaped := strings.TrimSpace(html.UnescapeString(rawURL))
	if raw != "" && h.enqueuer.HasDuplicateTask("", raw) {
		return true
	}
	if unescaped != "" && unescaped != raw && h.enqueuer.HasDuplicateTask("", unescaped) {
		return true
	}
	return false
}

// downloadTasksMessage 解析任务数组、规范化字段、校验来源并逐个入队。
func (h *Handler) downloadTasksMessage(msg WSMessage) string {
	start := time.Now()
	tasks, parseOK := extractTasks(msg)
	if !parseOK {
		logger.Warn("浏览器接管下载批次解析失败，任务未入队",
			zap.String("msgType", msg.Type),
			zap.Int("messageBytes", len(msg.Message)),
		)
		return "false"
	}
	baseDir := h.getRootDir()
	if h.enqueuer == nil && len(tasks) > 0 {
		logger.Error("浏览器下载接管任务入队器未初始化，本批次任务将被丢弃",
			zap.String("msgType", msg.Type),
			zap.Int("incoming", len(tasks)),
		)
	}
	enqueued := 0
	rejected := 0
	enqueueFailed := 0
	for _, t := range tasks {
		t.FileName = html.UnescapeString(t.FileName)
		t.DownloadURL = normalizeDownloadURL(t.DownloadURL)
		if !isAllowedOrPartNoDownloadURL(t.DownloadURL) {
			rejected++
			logger.Warn("拒绝浏览器接管下载任务：非华为白名单或 partNo 直链",
				zap.String("fileName", t.FileName), zap.String("downloadUrl", redactURLForLog(t.DownloadURL)))
			continue
		}
		safeSub, err := SanitizeOfferingDir(t.OfferingDir)
		if err != nil {
			rejected++
			logger.Warn("拒绝浏览器接管下载任务：非法 offeringDir",
				zap.String("fileName", t.FileName), zap.String("offeringDir", t.OfferingDir), zap.Error(err))
			continue
		}
		switch {
		case safeSub != "":
			t.DownloadDir = filepath.Join(baseDir, safeSub)
		case strings.TrimSpace(t.DownloadDir) == "":
			t.DownloadDir = baseDir
		default:
			t.DownloadDir = resolveDownloadDir(baseDir, t.DownloadDir)
		}
		if h.enqueuer == nil {
			continue
		}
		if _, err := h.enqueuer.EnqueueBrowserTask(t); err != nil {
			enqueueFailed++
			logger.Warn("浏览器接管下载任务入队失败",
				zap.String("fileName", t.FileName), zap.String("downloadUrl", redactURLForLog(t.DownloadURL)), zap.Error(err))
			continue
		}
		enqueued++
	}

	if msg.Type == MsgSupportDL && h.cfg.OnOpenDownloadTab != nil {
		h.cfg.OnOpenDownloadTab()
	}

	logger.Info("浏览器下载接管批次处理完成",
		zap.String("msgType", msg.Type),
		zap.Int("incoming", len(tasks)),
		zap.Int("enqueued", enqueued),
		zap.Int("rejected", rejected),
		zap.Int("enqueueFailed", enqueueFailed),
		zap.Int64("durationMs", time.Since(start).Milliseconds()),
	)
	if len(tasks) == 0 || enqueued > 0 {
		return "true"
	}
	return "false"
}

// normalizeDownloadURL 将浏览器省略协议的 //host/path 补全为 https://host/path。
func normalizeDownloadURL(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if strings.HasPrefix(u, "//") {
		return "https:" + u
	}
	return u
}

// isAllowedPartNoHost 仅允许华为官方下载/支撑/CDN 主机使用 partNo 直链，阻断任意华为内网主机 SSRF。
func isAllowedPartNoHost(host string) bool {
	if allowedDownloadHosts[host] {
		return true
	}
	for _, suffix := range []string{".huawei.com", ".huawei.cn", ".huawei.ru"} {
		if !strings.HasSuffix(host, suffix) {
			continue
		}
		prefix := strings.TrimSuffix(host, suffix)
		if prefix == "download" || strings.HasPrefix(prefix, "download-") || strings.HasPrefix(prefix, "download.") ||
			prefix == "support" || prefix == "info.support" || prefix == "houp" || strings.HasSuffix(prefix, ".houp") {
			return true
		}
	}
	return false
}

// isAllowedOrPartNoDownloadURL 判断是否为受信任的华为 HTTPS 下载直链，或在华为官方下载域下携带 partNo 的 HTTPS 直链。
func isAllowedOrPartNoDownloadURL(rawURL string) bool {
	if IsAllowedDownloadURL(rawURL) {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	return isAllowedPartNoHost(host) && hasPartNoQuery(rawURL)
}

// hasPartNoQuery 判断 URL 是否携带非空的 partNo 查询参数。
func hasPartNoQuery(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "https" {
		return false
	}
	for k, values := range u.Query() {
		if !strings.EqualFold(k, "partNo") {
			continue
		}
		for _, v := range values {
			if strings.TrimSpace(v) != "" {
				return true
			}
		}
	}
	return false
}

// resolveDownloadDir 仅允许浏览器指定的目录位于默认下载根目录内，否则回退默认根目录。
func resolveDownloadDir(baseDir, requested string) string {
	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(requested)
	rel, err := filepath.Rel(cleanBase, cleanTarget)
	if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return baseDir
	}
	return cleanTarget
}

func (h *Handler) getRootDir() string {
	if h.cfg.GetDefaultDir != nil {
		if d := strings.TrimSpace(h.cfg.GetDefaultDir()); d != "" {
			return d
		}
	}
	return "HWDDGoData/Downloads"
}

func (h *Handler) getCurrentDir() string {
	h.dirMu.RLock()
	last := h.lastDir
	h.dirMu.RUnlock()
	if last != "" {
		return last
	}
	return h.getRootDir()
}

func (h *Handler) setLastDir(d string) {
	h.dirMu.Lock()
	h.lastDir = d
	h.dirMu.Unlock()
}

// extractTasks 从消息中解析任务数组：标准协议取 message 中的 JSON 数组；
// 仅当 message 为空时才回退到旧版 tasks/data/payload 字段。
func extractTasks(msg WSMessage) ([]TaskDTO, bool) {
	if msg.Message != "" {
		var tasks []TaskDTO
		if err := json.Unmarshal([]byte(msg.Message), &tasks); err != nil {
			logger.Warn("解析浏览器接管任务数组失败",
				zap.String("type", clipForLog(msg.Type, 128)),
				zap.Int("messageBytes", len(msg.Message)),
				zap.Error(err),
			)
			return nil, false
		}
		if tasks == nil {
			return []TaskDTO{}, true
		}
		return tasks, true
	}
	if len(msg.Tasks) > 0 {
		return msg.Tasks, true
	}
	for _, candidate := range []interface{}{msg.Data, msg.Payload} {
		if candidate == nil {
			continue
		}
		b, err := json.Marshal(candidate)
		if err != nil {
			continue
		}
		var list []TaskDTO
		if err := json.Unmarshal(b, &list); err == nil {
			if list == nil {
				list = []TaskDTO{}
			}
			return list, true
		}
		var single TaskDTO
		if err := json.Unmarshal(b, &single); err == nil && (single.DownloadURL != "" || single.FileName != "") {
			return []TaskDTO{single}, true
		}
	}
	if msg.Data != nil || msg.Payload != nil {
		logger.Debug("旧版浏览器接管任务载荷无法解析为任务列表，已按空批次处理",
			zap.String("type", clipForLog(msg.Type, 128)),
		)
	}
	return []TaskDTO{}, true
}
