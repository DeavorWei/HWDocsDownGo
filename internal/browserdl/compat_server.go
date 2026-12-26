package browserdl

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

// CompatServer 监听 127.0.0.1:51299 兼容官方 ICSLite 浏览器拉起 WebSocket 端点
type CompatServer struct {
	addr    string
	handler *Handler
	mu      sync.Mutex
	srv     *http.Server
	running bool
	bound   string // 实际监听地址（addr 为 127.0.0.1:0 时便于测试获取端口）
}

func NewCompatServer(addr string, handler *Handler) *CompatServer {
	if addr == "" {
		addr = CompatDefaultAddr
	}
	return &CompatServer{
		addr:    addr,
		handler: handler,
	}
}

// Addr 返回当前实际监听地址；未启动时返回配置地址。
func (s *CompatServer) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bound != "" {
		return s.bound
	}
	return s.addr
}

// Start 启动 51299 兼容监听服务
func (s *CompatServer) Start() error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	if s.handler == nil {
		s.mu.Unlock()
		return fmt.Errorf("兼容服务处理器未初始化")
	}
	mux := http.NewServeMux()
	mux.HandleFunc(CompatWSPath, s.handler.ServeWS)
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	srv := &http.Server{Handler: mux}
	bound := ln.Addr().String()
	s.srv = srv
	s.running = true
	s.bound = bound
	s.mu.Unlock()

	logger.SafeGo("icslite-compat-ws-server", func() {
		logger.Info("ICSLite 浏览器下载接管兼容服务已启动", zap.String("addr", "ws://"+bound+CompatWSPath))
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Warn("ICSLite 兼容服务异常退出", zap.Error(err))
		}
		s.mu.Lock()
		// 仅清理本次启动对应的服务实例，避免 Stop 后立即 Start 时
		// 旧 Serve 协程把新实例的状态误置为未运行。
		if s.srv == srv {
			s.srv = nil
			s.running = false
			s.bound = ""
		}
		s.mu.Unlock()
	})
	return nil
}

// Stop 优雅关闭 51299 兼容服务并断开全部已劫持的 WebSocket 连接
func (s *CompatServer) Stop(ctx context.Context) error {
	s.mu.Lock()
	srv := s.srv
	h := s.handler
	s.srv = nil
	s.running = false
	s.bound = ""
	s.mu.Unlock()
	if h != nil {
		h.CloseAll()
	}
	if srv == nil {
		return nil
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
	}
	return srv.Shutdown(ctx)
}

func (s *CompatServer) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}
