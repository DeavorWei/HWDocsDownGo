package downloader

import (
	"context"
	"sync"
	"time"
)

// RateLimiter 全局令牌桶限速器（bytes/sec，0 表示不限速）
type RateLimiter struct {
	mu           sync.Mutex
	bytesPerSec  int64
	tokens       float64
	maxBurst     float64
	lastRefillAt time.Time
}

func NewRateLimiter(kbps int) *RateLimiter {
	rl := &RateLimiter{lastRefillAt: time.Now()}
	rl.SetLimitKBps(kbps)
	return rl
}

// SetLimitKBps 动态调整限速（KB/s，<=0 不限速）
func (rl *RateLimiter) SetLimitKBps(kbps int) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if kbps <= 0 {
		rl.bytesPerSec = 0
		rl.tokens = 0
		rl.maxBurst = 0
		return
	}
	rl.bytesPerSec = int64(kbps) * 1024
	rl.maxBurst = float64(rl.bytesPerSec)
	if rl.tokens > rl.maxBurst {
		rl.tokens = rl.maxBurst
	}
	if rl.tokens == 0 {
		rl.tokens = rl.maxBurst
	}
	rl.lastRefillAt = time.Now()
}

// Wait 消耗 n 字节令牌；限速时按需等待，响应 ctx 取消
func (rl *RateLimiter) Wait(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	for {
		rl.mu.Lock()
		rate := rl.bytesPerSec
		if rate <= 0 {
			rl.mu.Unlock()
			return nil
		}
		now := time.Now()
		elapsed := now.Sub(rl.lastRefillAt).Seconds()
		if elapsed > 0 {
			rl.tokens += elapsed * float64(rate)
			if rl.tokens > rl.maxBurst {
				rl.tokens = rl.maxBurst
			}
			rl.lastRefillAt = now
		}
		need := float64(n)
		if rl.tokens >= need {
			rl.tokens -= need
			rl.mu.Unlock()
			return nil
		}
		deficit := need - rl.tokens
		rl.tokens = 0
		waitDur := time.Duration(deficit / float64(rate) * float64(time.Second))
		rl.mu.Unlock()

		if waitDur < 5*time.Millisecond {
			waitDur = 5 * time.Millisecond
		}
		if waitDur > 500*time.Millisecond {
			waitDur = 500 * time.Millisecond
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// SpeedSmoother 20 点滑动窗口速率平滑器（对齐 ICSLite 速率估算算法）
type SpeedSmoother struct {
	mu      sync.Mutex
	samples []float64
	maxPts  int
	idx     int
	full    bool
}

func NewSpeedSmoother(windowSize int) *SpeedSmoother {
	if windowSize <= 0 {
		windowSize = 20
	}
	return &SpeedSmoother{
		samples: make([]float64, windowSize),
		maxPts:  windowSize,
	}
}

func (s *SpeedSmoother) Add(kbps float64) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if kbps < 0 {
		kbps = 0
	}
	s.samples[s.idx] = kbps
	s.idx = (s.idx + 1) % s.maxPts
	if s.idx == 0 {
		s.full = true
	}
	count := s.idx
	if s.full {
		count = s.maxPts
	}
	if count == 0 {
		return 0
	}
	var sum float64
	for i := 0; i < count; i++ {
		sum += s.samples[i]
	}
	return sum / float64(count)
}
