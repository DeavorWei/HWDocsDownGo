package api

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

// WSClient WebSocket 单客户端封装
type WSClient struct {
	hub       *WSHub
	conn      *websocket.Conn
	send      chan []byte
	closeOnce sync.Once
}

func (c *WSClient) closeSend() {
	c.closeOnce.Do(func() {
		close(c.send)
	})
}

// remoteAddr 返回客户端对端地址，用于日志定位连接
func (c *WSClient) remoteAddr() string {
	if c.conn == nil {
		return ""
	}
	return c.conn.RemoteAddr().String()
}

// WSHub WebSocket 异步广播管理中心
type WSHub struct {
	clients   map[*WSClient]bool
	broadcast chan []byte
	mu        sync.RWMutex
	dropped   atomic.Uint64 // 广播队列满导致的累计丢弃条数
}

// NewWSHub 初始化 WebSocket Hub
func NewWSHub() *WSHub {
	h := &WSHub{
		clients:   make(map[*WSClient]bool),
		broadcast: make(chan []byte, 1024),
	}
	logger.SafeGo("ws-hub-run", h.run)
	return h
}

func (h *WSHub) run() {
	for msg := range h.broadcast {
		var slowClients []*WSClient
		h.mu.RLock()
		for client := range h.clients {
			select {
			case client.send <- msg:
			default:
				slowClients = append(slowClients, client)
			}
		}
		h.mu.RUnlock()

		if len(slowClients) > 0 {
			removed := make([]*WSClient, 0, len(slowClients))
			h.mu.Lock()
			for _, client := range slowClients {
				if _, ok := h.clients[client]; ok {
					delete(h.clients, client)
					client.closeSend()
					removed = append(removed, client)
				}
			}
			h.mu.Unlock()
			for _, client := range removed {
				logger.Warn("WebSocket 客户端发送队列已满，判定为慢客户端并断开",
					zap.String("remoteAddr", client.remoteAddr()),
					zap.Int("pendingMessages", len(client.send)),
				)
			}
		}
	}
}

// eventTypeOf 尽力提取广播事件类型，仅用于日志定位
func eventTypeOf(data interface{}) string {
	if m, ok := data.(map[string]interface{}); ok {
		if t, ok := m["type"].(string); ok && t != "" {
			return t
		}
	}
	return fmt.Sprintf("%T", data)
}

// Broadcast 异步将事件广播给所有在线客户端
func (h *WSHub) Broadcast(data interface{}) {
	bytes, err := json.Marshal(data)
	if err != nil {
		logger.Error("WebSocket 广播消息序列化失败，消息已丢弃",
			zap.String("eventType", eventTypeOf(data)),
			errorField(err),
		)
		return
	}
	select {
	case h.broadcast <- bytes:
	default:
		// 广播主队列满时丢弃，杜绝死锁；按累计丢弃数抽样告警，避免刷屏
		dropped := h.dropped.Add(1)
		if dropped == 1 || dropped%100 == 0 {
			logger.Warn("WebSocket 广播队列已满，丢弃消息",
				zap.String("eventType", eventTypeOf(data)),
				zap.Uint64("droppedTotal", dropped),
				zap.Int("queueLen", len(h.broadcast)),
				zap.Int("queueCap", cap(h.broadcast)),
			)
		}
	}
}

// WritePump 独立的客户端写泵（确保每个连接串行写入并周期发送 Ping 保活，防止 60s 读超时误断空闲连接）
func (c *WSClient) WritePump() {
	pingTicker := time.NewTicker(30 * time.Second)
	defer func() {
		pingTicker.Stop()
		c.hub.mu.Lock()
		delete(c.hub.clients, c)
		c.hub.mu.Unlock()
		c.closeSend()
		_ = c.conn.Close()
	}()

	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if err := c.conn.WriteMessage(websocket.CloseMessage, []byte{}); err != nil {
					logger.Debug("WebSocket 发送关闭帧失败", zap.String("remoteAddr", c.remoteAddr()), errorField(err))
				}
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				logger.Warn("WebSocket 消息写入失败，断开客户端连接",
					zap.String("remoteAddr", c.remoteAddr()),
					zap.Int("messageBytes", len(msg)),
					zap.Int("pendingMessages", len(c.send)),
					errorField(err),
				)
				return
			}
		case <-pingTicker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				logger.Debug("WebSocket Ping 发送失败，断开客户端连接", zap.String("remoteAddr", c.remoteAddr()), errorField(err))
				return
			}
		}
	}
}

// ReadPump 独立的客户端读泵
func (c *WSClient) ReadPump() {
	defer func() {
		c.hub.mu.Lock()
		delete(c.hub.clients, c)
		c.hub.mu.Unlock()
		c.closeSend()
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(4096)
	_ = c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	for {
		_, _, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure, websocket.CloseNoStatusReceived) {
				logger.Warn("WebSocket 客户端连接异常断开", zap.String("remoteAddr", c.remoteAddr()), errorField(err))
			} else {
				logger.Info("WebSocket 客户端连接已断开", zap.String("remoteAddr", c.remoteAddr()), errorField(err))
			}
			break
		}
	}
}
