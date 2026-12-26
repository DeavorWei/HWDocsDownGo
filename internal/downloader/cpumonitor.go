package downloader

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

const (
	cpuThrottleHigh    = 70
	cpuThrottleLow     = 50
	cpuSampleWindowLen = 3
)

// CPUMonitor 系统 CPU 占用监控与退避器（对齐 ICSLite：1s 采样 3 次滑动平均，>70% 触发 1ms 协作让出，<50% 恢复）
type CPUMonitor struct {
	enabled   atomic.Bool
	throttled atomic.Bool
	lastPct   atomic.Int64 // 保存 percentage * 100
	startOnce sync.Once
	stopChan  chan struct{}
	stopOnce  sync.Once
}

func NewCPUMonitor(enabled bool) *CPUMonitor {
	m := &CPUMonitor{stopChan: make(chan struct{})}
	m.enabled.Store(enabled)
	return m
}

func (m *CPUMonitor) SetEnabled(enabled bool) {
	prev := m.enabled.Load()
	m.enabled.Store(enabled)
	if !enabled {
		m.throttled.Store(false)
	}
	if prev != enabled {
		logger.Info("CPU 退避保护开关已变更", zap.Bool("enabled", enabled))
	}
}

func (m *CPUMonitor) Start() {
	m.startOnce.Do(func() {
		logger.SafeGo("cpu-monitor", m.loop)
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
	timer := time.NewTimer(1 * time.Millisecond)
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

func (m *CPUMonitor) recordSample(pct float64, window *[cpuSampleWindowLen]float64, count *int, idx *int) {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	window[*idx] = pct
	*idx = (*idx + 1) % cpuSampleWindowLen
	if *count < cpuSampleWindowLen {
		*count++
	}
	var sum float64
	for i := 0; i < *count; i++ {
		sum += window[i]
	}
	avg := sum / float64(*count)
	m.lastPct.Store(int64(avg * 100))
	// 对齐 ICSLite CpuMonitorThread：每次采样均按当前窗口均值截断取整比较（严格 >70 限速，<50 恢复）
	avgInt := int(avg)
	if avgInt > cpuThrottleHigh {
		if m.throttled.CompareAndSwap(false, true) {
			logger.Info("CPU 占用过高，启用下载退避", zap.Float64("cpuPercent", avg), zap.Int("highThreshold", cpuThrottleHigh))
		}
	} else if avgInt < cpuThrottleLow {
		if m.throttled.CompareAndSwap(true, false) {
			logger.Info("CPU 占用回落，解除下载退避", zap.Float64("cpuPercent", avg), zap.Int("lowThreshold", cpuThrottleLow))
		}
	}
}

func (m *CPUMonitor) loop() {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	prevIdle, prevKernel, prevUser, ok := sampleCPUTimes()
	var window [cpuSampleWindowLen]float64
	var sampleCount, sampleIdx int
	var sampleWarnLogged bool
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
				if m.enabled.Load() && !sampleWarnLogged {
					sampleWarnLogged = true
					logger.Warn("CPU 时间采样不可用，CPU 退避保护无法生效")
				}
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
			m.recordSample(pct, &window, &sampleCount, &sampleIdx)
		}
	}
}
