package downloader

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"go.uber.org/zap"

	"hwdocsdown/internal/logger"
)

// DefaultChunkSize 对齐 ICSLite 100MB 分片断点续传粒度
const DefaultChunkSize int64 = 100 * 1024 * 1024

// ChunkInfo 单个分片的起始、结束与已落盘偏移量
type ChunkInfo struct {
	Index      int   `json:"index"`
	Start      int64 `json:"start"`
	End        int64 `json:"end"`
	Downloaded int64 `json:"downloaded"`
	Done       bool  `json:"done"`
}

// ChunkState 分片续传状态（持久化至 <tempPath>.info）
type ChunkState struct {
	URL        string      `json:"url"`
	TotalBytes int64       `json:"totalBytes"`
	ChunkSize  int64       `json:"chunkSize"`
	SHA256     string      `json:"sha256,omitempty"`
	Chunks     []ChunkInfo `json:"chunks"`
	mu         sync.Mutex
	saveMu     sync.Mutex
}

// ChunkInfoPath 返回临时文件对应的 .info 状态文件路径
func ChunkInfoPath(tempPath string) string {
	return tempPath + ".info"
}

// BuildChunkPlan 按分片大小构建分片计划
func BuildChunkPlan(urlStr string, totalBytes, chunkSize int64) *ChunkState {
	if chunkSize <= 0 {
		chunkSize = DefaultChunkSize
	}
	if totalBytes <= 0 {
		return &ChunkState{URL: urlStr, TotalBytes: totalBytes, ChunkSize: chunkSize}
	}
	var chunks []ChunkInfo
	idx := 0
	for start := int64(0); start < totalBytes; start += chunkSize {
		end := start + chunkSize - 1
		if end >= totalBytes {
			end = totalBytes - 1
		}
		chunks = append(chunks, ChunkInfo{
			Index: idx,
			Start: start,
			End:   end,
		})
		idx++
	}
	return &ChunkState{
		URL:        urlStr,
		TotalBytes: totalBytes,
		ChunkSize:  chunkSize,
		Chunks:     chunks,
	}
}

// LoadChunkState 读取已有 .info 分片状态；若临时文件不存在、体积不符或 URL/总大小不匹配返回 nil
func LoadChunkState(tempPath, urlStr string, totalBytes int64) *ChunkState {
	fi, err := os.Stat(tempPath)
	if err != nil || fi.IsDir() || fi.Size() != totalBytes {
		if err != nil {
			logger.Debug("未找到可续传的下载临时文件，放弃断点续传", zap.String("tempPath", tempPath), zap.String("reason", err.Error()))
		} else {
			logger.Debug("下载临时文件状态不满足续传条件，放弃断点续传",
				zap.String("tempPath", tempPath),
				zap.Bool("isDir", fi.IsDir()),
				zap.Int64("actualSize", fi.Size()),
				zap.Int64("expectedSize", totalBytes),
			)
		}
		return nil
	}
	data, err := os.ReadFile(ChunkInfoPath(tempPath))
	if err != nil {
		logger.Debug("读取分片续传状态文件失败，放弃断点续传", zap.String("infoPath", ChunkInfoPath(tempPath)), zap.Error(err))
		return nil
	}
	var st ChunkState
	if err := json.Unmarshal(data, &st); err != nil {
		logger.Debug("分片续传状态文件解析失败，放弃断点续传", zap.String("infoPath", ChunkInfoPath(tempPath)), zap.Error(err))
		return nil
	}
	if st.TotalBytes != totalBytes || (st.URL != "" && urlStr != "" && st.URL != urlStr) || len(st.Chunks) == 0 {
		logger.Debug("分片续传状态与当前下载不匹配，放弃断点续传",
			zap.String("infoPath", ChunkInfoPath(tempPath)),
			zap.Int64("stateTotalBytes", st.TotalBytes),
			zap.Int64("expectedTotalBytes", totalBytes),
			zap.Int("stateChunks", len(st.Chunks)),
			zap.Bool("urlMatches", st.URL == "" || urlStr == "" || st.URL == urlStr),
		)
		return nil
	}
	for i := range st.Chunks {
		ch := &st.Chunks[i]
		expectedLen := ch.End - ch.Start + 1
		if ch.Start < 0 || ch.End < ch.Start || ch.End >= totalBytes || ch.Downloaded < 0 || ch.Downloaded > expectedLen {
			logger.Debug("分片续传状态包含非法分片信息，放弃断点续传",
				zap.String("infoPath", ChunkInfoPath(tempPath)),
				zap.Int("chunkIndex", i),
				zap.Int64("start", ch.Start),
				zap.Int64("end", ch.End),
				zap.Int64("downloaded", ch.Downloaded),
			)
			return nil
		}
		if ch.Done && ch.Downloaded < expectedLen {
			ch.Done = false
		}
	}
	return &st
}

// UpdateChunkProgress 线程安全更新单个分片进度
func (s *ChunkState) UpdateChunkProgress(idx int, downloaded int64, done bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if idx < 0 || idx >= len(s.Chunks) {
		return
	}
	s.Chunks[idx].Downloaded = downloaded
	s.Chunks[idx].Done = done
}

// TotalDownloaded 汇总已落盘总字节数
func (s *ChunkState) TotalDownloaded() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sum int64
	for _, c := range s.Chunks {
		sum += c.Downloaded
	}
	return sum
}

// AllChunksComplete 检查所有分片均已完整落盘
func (s *ChunkState) AllChunksComplete() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.Chunks) == 0 {
		return false
	}
	for _, c := range s.Chunks {
		expected := c.End - c.Start + 1
		if !c.Done || c.Downloaded != expected {
			return false
		}
	}
	return true
}

// SaveAtomic 串行化并原子写入 .info.tmp 后 Rename 为 .info，避免并发分片落盘与 2s 定时器竞争同一临时文件
func (s *ChunkState) SaveAtomic(tempPath string) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	data, err := json.Marshal(s)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	infoPath := ChunkInfoPath(tempPath)
	tmpInfo := infoPath + ".tmp"
	if err := os.MkdirAll(filepath.Dir(infoPath), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(tmpInfo, data, 0644); err != nil {
		return fmt.Errorf("写入分片状态临时文件失败: %w", err)
	}
	if err := os.Rename(tmpInfo, infoPath); err != nil {
		_ = os.Remove(tmpInfo)
		return fmt.Errorf("原子替换分片状态文件失败: %w", err)
	}
	return nil
}

// RemoveChunkState 清理 .info 和 .info.tmp
func RemoveChunkState(tempPath string) {
	infoPath := ChunkInfoPath(tempPath)
	for _, p := range []string{infoPath, infoPath + ".tmp"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			logger.Warn("清理分片续传状态文件失败", zap.String("path", p), zap.Error(err))
		}
	}
}
