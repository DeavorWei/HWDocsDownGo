package browserdl

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"hwdocsdown/internal/crawler"
)

const (
	offlineQueueBaseURL   = "https://support.huawei.com"
	offlineQueueCountPath = "/icsliteweb/api/offlinedownload/list/count"
	offlineQueueListPath  = "/icsliteweb/api/offlinedownload/list"
)

// OfflineQueueClient 拉取华为官网云端“离线下载队列”
type OfflineQueueClient struct {
	httpClient *crawler.HttpClient
	baseURL    string
}

func NewOfflineQueueClient(httpClient *crawler.HttpClient) *OfflineQueueClient {
	return &OfflineQueueClient{
		httpClient: httpClient,
		baseURL:    offlineQueueBaseURL,
	}
}

func (c *OfflineQueueClient) SetBaseURL(baseURL string) {
	c.baseURL = strings.TrimRight(baseURL, "/")
}

// FetchCount 获取云端待拉取的离线下载任务数量
func (c *OfflineQueueClient) FetchCount(ctx context.Context) (int, error) {
	body, err := c.httpClient.DoRequestWithHeaders(ctx, "GET", c.baseURL+offlineQueueCountPath, nil, "https://support.huawei.com/", map[string]string{
		"User-Agent": crawler.BuildICSLiteUserAgent("zh", "enterprise"),
	})
	if err != nil {
		return 0, fmt.Errorf("获取云端离线队列数量失败: %w", err)
	}
	var env struct {
		Code interface{} `json:"code"`
		Data interface{} `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return 0, fmt.Errorf("解析离线队列数量失败: %w", err)
	}
	switch v := env.Data.(type) {
	case float64:
		return int(v), nil
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(v))
		return n, nil
	default:
		return 0, nil
	}
}

// FetchList 拉取云端离线下载任务明细列表
func (c *OfflineQueueClient) FetchList(ctx context.Context, size int) ([]TaskDTO, error) {
	if size <= 0 {
		size = 50
	}
	fullURL := fmt.Sprintf("%s%s?size=%d", c.baseURL, offlineQueueListPath, size)
	body, err := c.httpClient.DoRequestWithHeaders(ctx, "GET", fullURL, nil, "https://support.huawei.com/", map[string]string{
		"User-Agent": crawler.BuildICSLiteUserAgent("zh", "enterprise"),
	})
	if err != nil {
		return nil, fmt.Errorf("获取云端离线队列列表失败: %w", err)
	}
	var env struct {
		Code interface{} `json:"code"`
		Data []TaskDTO   `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("解析离线队列列表失败: %w", err)
	}
	if env.Data == nil {
		return []TaskDTO{}, nil
	}
	return env.Data, nil
}
