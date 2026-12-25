package downloader

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const (
	cpuThrottleHigh = 70.0
	cpuThrottleLow  = 50.0
)

// CPUMonitor 系统 CPU 占用监控与退避器（>70% 触发退避，<50% 恢复）
type CPUMonitor struct {
	enabled    atomic.Bool
	throttled  atomic.Bool
	lastPct    atomic.Int64 // 保存 percentage * 100
	startOnce  sync.Once
	stopChan   chan struct{}
	stopOnce   sync.Once
}

func NewCPUMonitor(enabled bool) *CPUMonitor {
	m := &CPUMonitor{stopChan: make(chan struct{})}
	m.enabled.Store(enabled)
	return m
}

func (m *CPUMonitor) SetEnabled(enabled bool) {
	m.enabled.Store(enabled)
	if !enabled {
		m.throttled.Store(false)
	}
}

func (m *CPUMonitor) Start() {
	m.startOnce.Do(func() {
		go m.loop()
	})
}

func (m *CPUMonitor) Stop() {
	m.stopOnce.Do(func() {
		close(m.stopChan)
	})
}

func (m *CPUMonitor) IsThrottled() bool {
	return m.enabled.Load() && m.throttled.Load()
}

func (m *CPUMonitor) WaitIfThrottled(ctx context.Context) error {
	if !m.IsThrottled() {
		return nil
	}
	timer := time.NewTimer(80 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (m *CPUMonitor) CurrentUsage() float64 {
	return float64(m.lastPct.Load()) / 100.0
}

func (m *CPUMonitor) loop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	prevIdle, prevKernel, prevUser, ok := sampleCPUTimes()
	for {
		select {
		case <-m.stopChan:
			return
		case <-ticker.C:
			if !m.enabled.Load() {
				continue
			}
			idle, kernel, user, okNow := sampleCPUTimes()
			if !ok || !okNow {
				prevIdle, prevKernel, prevUser, ok = idle, kernel, user, okNow
				continue
			}
			dIdle := idle - prevIdle
			dTotal := (kernel - prevKernel) + (user - prevUser)
			prevIdle, prevKernel, prevUser = idle, kernel, user
			if dTotal == 0 {
				continue
			}
			pct := float64(dTotal-dIdle) / float64(dTotal) * 100.0
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
			m.lastPct.Store(int64(pct * 100))
			if pct >= cpuThrottleHigh {
				m.throttled.Store(true)
			} else if pct <= cpuThrottleLow {
				m.throttled.Store(false)
			}
		}
	}
}
