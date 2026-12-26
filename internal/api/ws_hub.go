package api

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/gorilla/websocket"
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

// WSHub WebSocket 异步广播管理中心
type WSHub struct {
	clients   map[*WSClient]bool
	broadcast chan []byte
	mu        sync.RWMutex
}

// NewWSHub 初始化 WebSocket Hub
func NewWSHub() *WSHub {
	h := &WSHub{
		clients:   make(map[*WSClient]bool),
		broadcast: make(chan []byte, 1024),
	}
	go h.run()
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
			h.mu.Lock()
			for _, client := range slowClients {
				if _, ok := h.clients[client]; ok {
					delete(h.clients, client)
					client.closeSend()
				}
			}
			h.mu.Unlock()
		}
	}
}

// Broadcast 异步将事件广播给所有在线客户端
func (h *WSHub) Broadcast(data interface{}) {
	bytes, err := json.Marshal(data)
	if err != nil {
		return
	}
	select {
	case h.broadcast <- bytes:
	default:
		// 广播主队列满时丢弃，杜绝死锁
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
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-pingTicker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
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
			break
		}
	}
}
