package browserdl

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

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

// Handler 处理来自华为官网浏览器的 ICSLite 兼容 WebSocket 协议
type Handler struct {
	enqueuer TaskEnqueuer
	cfg      ConfigProvider
	upgrader websocket.Upgrader
	dirMu    sync.RWMutex
	lastDir  string
}

// NewHandler 创建浏览器下载接管处理器
func NewHandler(enqueuer TaskEnqueuer, cfg ConfigProvider) *Handler {
	h := &Handler{
		enqueuer: enqueuer,
		cfg:      cfg,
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
				logger.Warn("拒绝未授权 Origin 的浏览器接管 WS 连接", zap.String("origin", r.Header.Get("Origin")))
			}
			return ok
		},
	}
	return h
}

// ServeWS 处理单个 WebSocket 连接（1MB 读上限，写串行化）
func (h *Handler) ServeWS(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		logger.Warn("浏览器接管 WS 握手升级失败", zap.String("origin", r.Header.Get("Origin")), zap.Error(err))
		return
	}
	defer conn.Close()
	conn.SetReadLimit(MaxWSMessageSize)
	logger.Info("浏览器下载接管 WS 已建立连接", zap.String("origin", r.Header.Get("Origin")), zap.String("remoteAddr", r.RemoteAddr))
	defer logger.Debug("浏览器下载接管 WS 连接已关闭", zap.String("remoteAddr", r.RemoteAddr))

	var writeMu sync.Mutex
	sendJSON := func(resp WSResponse) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.WriteJSON(resp)
	}

	for {
		_, msgBytes, err := conn.ReadMessage()
		if err != nil {
			break
		}
		resp := h.DispatchMessage(msgBytes)
		sendJSON(resp)
	}
}

// DispatchMessage 解析并分发 10 种 ICSLite 兼容 WS RPC 消息（便于直接单元测试）
func (h *Handler) DispatchMessage(raw []byte) WSResponse {
	var msg WSMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		logger.Warn("收到非法浏览器接管 WS JSON 报文", zap.Error(err))
		return WSResponse{Code: 400, Message: "无效的 JSON 报文"}
	}
	logger.Debug("处理浏览器接管 WS 消息", zap.String("type", msg.Type), zap.Int("rawBytes", len(raw)))

	switch msg.Type {
	case MsgSupportVersion, MsgSupportHOUPVersion, MsgSupportNCEEasyGetVer, MsgICSLiteCommonVersion:
		return WSResponse{Type: msg.Type, Code: 0, Data: CompatVersion}

	case MsgSupportDefaultDir:
		dir := h.getCurrentDir()
		return WSResponse{Type: msg.Type, Code: 0, Data: dir}

	case MsgSupportNewDir:
		base := h.getRootDir()
		subRaw := msg.Dir
		if subRaw == "" {
			if s, ok := msg.Data.(string); ok {
				subRaw = s
			}
		}
		safeSub, err := SanitizeOfferingDir(subRaw)
		if err != nil {
			return WSResponse{Type: msg.Type, Code: 400, Message: err.Error()}
		}
		target := filepath.Join(base, safeSub)
		if err := os.MkdirAll(target, 0755); err != nil {
			return WSResponse{Type: msg.Type, Code: 500, Message: "创建目录失败: " + err.Error()}
		}
		h.setLastDir(target)
		return WSResponse{Type: msg.Type, Code: 0, Data: target}

	case MsgSupportChooseDir:
		initial := h.getCurrentDir()
		if h.cfg.ChooseDir == nil {
			return WSResponse{Type: msg.Type, Code: 0, Data: initial}
		}
		chosen, err := h.cfg.ChooseDir(initial)
		if err != nil {
			return WSResponse{Type: msg.Type, Code: 500, Message: err.Error()}
		}
		if chosen == "" {
			chosen = initial
		}
		h.setLastDir(chosen)
		return WSResponse{Type: msg.Type, Code: 0, Data: chosen}

	case MsgSupportRepeatTask:
		tasks := extractTasks(msg)
		var repeated []TaskDTO
		for _, t := range tasks {
			if h.enqueuer != nil && h.enqueuer.HasDuplicateTask(t.FileName, t.DownloadURL) {
				t.Repeated = true
				repeated = append(repeated, t)
			}
		}
		return WSResponse{Type: msg.Type, Code: 0, Data: repeated}

	case MsgSupportDL, MsgICSLiteCommonDL:
		tasks := extractTasks(msg)
		if len(tasks) == 0 {
			return WSResponse{Type: msg.Type, Code: 400, Message: "任务列表为空"}
		}
		baseDir := h.getRootDir()
		var accepted []string
		var rejected []string
		for _, t := range tasks {
			if !IsAllowedDownloadURL(t.DownloadURL) {
				rejected = append(rejected, fmt.Sprintf("拒绝非华为白名单域名直链: %s", t.FileName))
				continue
			}
			safeSub, err := SanitizeOfferingDir(t.OfferingDir)
			if err != nil {
				rejected = append(rejected, fmt.Sprintf("非法子目录 %s: %v", t.OfferingDir, err))
				continue
			}
			if safeSub != "" {
				t.DownloadDir = filepath.Join(baseDir, safeSub)
			} else if strings.TrimSpace(t.DownloadDir) == "" {
				t.DownloadDir = baseDir
			} else {
				// 安全收敛：浏览器指定的绝对下载目录若存在且在默认目录内才允许，否则落回默认目录
				cleanBase := filepath.Clean(baseDir)
				cleanTarget := filepath.Clean(t.DownloadDir)
				rel, rErr := filepath.Rel(cleanBase, cleanTarget)
				if rErr != nil || strings.HasPrefix(rel, "..") {
					t.DownloadDir = baseDir
				} else {
					t.DownloadDir = cleanTarget
				}
			}
			if h.enqueuer != nil {
				tid, err := h.enqueuer.EnqueueBrowserTask(t)
				if err != nil {
					rejected = append(rejected, err.Error())
					continue
				}
				accepted = append(accepted, tid)
			}
		}
		if msg.Type == MsgSupportDL && len(accepted) > 0 && h.cfg.OnOpenDownloadTab != nil {
			h.cfg.OnOpenDownloadTab()
		}
		logger.Info("浏览器下载接管批次入队完成",
			zap.String("msgType", msg.Type),
			zap.Int("accepted", len(accepted)),
			zap.Int("rejected", len(rejected)),
		)
		if len(rejected) > 0 {
			logger.Warn("浏览器下载接管部分任务被拒绝", zap.Strings("reasons", rejected))
		}
		return WSResponse{
			Type: msg.Type,
			Code: 0,
			Data: map[string]interface{}{
				"accepted": accepted,
				"rejected": rejected,
			},
		}

	default:
		return WSResponse{Type: msg.Type, Code: 404, Message: "不支持的消息类型: " + msg.Type}
	}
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

func extractTasks(msg WSMessage) []TaskDTO {
	if len(msg.Tasks) > 0 {
		return msg.Tasks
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
		if err := json.Unmarshal(b, &list); err == nil && len(list) > 0 {
			return list
		}
		var single TaskDTO
		if err := json.Unmarshal(b, &single); err == nil && (single.DownloadURL != "" || single.FileName != "") {
			return []TaskDTO{single}
		}
	}
	return nil
}
