package browserdl

import (
	"context"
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

// Start 启动 51299 兼容监听服务
func (s *CompatServer) Start() error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc(CompatWSPath, s.handler.ServeWS)
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	srv := &http.Server{Handler: mux}
	s.srv = srv
	s.running = true
	s.mu.Unlock()

	logger.SafeGo("icslite-compat-ws-server", func() {
		logger.Info("ICSLite 浏览器下载接管兼容服务已启动", zap.String("addr", "ws://"+s.addr+CompatWSPath))
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			logger.Warn("ICSLite 兼容服务异常退出", zap.Error(err))
		}
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	})
	return nil
}

// Stop 优雅关闭 51299 兼容服务
func (s *CompatServer) Stop(ctx context.Context) error {
	s.mu.Lock()
	srv := s.srv
	s.srv = nil
	s.running = false
	s.mu.Unlock()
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
