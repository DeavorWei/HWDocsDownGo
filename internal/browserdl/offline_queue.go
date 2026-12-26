package browserdl

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/logger"
)

const (
	offlineQueueBaseURL   = "https://support.huawei.com"
	offlineQueueCountPath = "/icsliteweb/api/offlinedownload/list/count"
	offlineQueueListPath  = "/icsliteweb/api/offlinedownload/list"

	offlineQueueCodeError = -1
	offlineQueueCodeEmpty = -3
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

// IsAllowedOfflineDownloadURL 校验云端离线队列中的下载直链仅限华为主域/子域 HTTPS 链接：
// .huawei.com、.huawei.cn、.huawei.ru。
func IsAllowedOfflineDownloadURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	if u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return false
	}
	for _, suffix := range []string{"huawei.com", "huawei.cn", "huawei.ru"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

// decodeOfflineQueueCode 解析信封中的 code（严格要求显式非空数字或数字字符串）。
func decodeOfflineQueueCode(raw interface{}) (int, error) {
	switch v := raw.(type) {
	case nil:
		return 0, fmt.Errorf("离线队列响应缺少有效的 code 字段")
	case float64:
		return int(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("无效的离线队列响应 code: %v", raw)
		}
		return int(n), nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0, fmt.Errorf("离线队列响应 code 为空")
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("无效的离线队列响应 code: %q", s)
		}
		return n, nil
	default:
		return 0, fmt.Errorf("无效的离线队列响应 code 类型: %T", raw)
	}
}

// validateOfflineQueueCode 统一处理信封 code：-1 视为错误，-3 视为空结果。
func validateOfflineQueueCode(raw interface{}) (empty bool, err error) {
	code, err := decodeOfflineQueueCode(raw)
	if err != nil {
		return false, err
	}
	switch code {
	case offlineQueueCodeError:
		return false, fmt.Errorf("云端离线队列接口返回错误码 %d", code)
	case offlineQueueCodeEmpty:
		return true, nil
	default:
		return false, nil
	}
}

// FetchCount 获取云端待拉取的离线下载任务数量
func (c *OfflineQueueClient) FetchCount(ctx context.Context) (int, error) {
	fullURL := c.baseURL + offlineQueueCountPath
	body, err := c.httpClient.DoRequestWithHeaders(ctx, "GET", fullURL, nil, "https://support.huawei.com/", map[string]string{
		"User-Agent": crawler.BuildICSLiteUserAgent("zh", "enterprise"),
	})
	if err != nil {
		logger.Warn("获取云端离线队列数量失败：请求异常",
			zap.String("url", redactURLForLog(fullURL)),
			zap.Error(err),
		)
		return 0, fmt.Errorf("获取云端离线队列数量失败: %w", err)
	}
	var env struct {
		Code interface{}     `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		logger.Warn("解析云端离线队列数量响应失败",
			zap.String("url", redactURLForLog(fullURL)),
			zap.Int("bodyBytes", len(body)),
			zap.Error(err),
		)
		return 0, fmt.Errorf("解析离线队列数量失败: %w", err)
	}
	if empty, err := validateOfflineQueueCode(env.Code); err != nil {
		logger.Warn("云端离线队列数量接口返回业务错误",
			zap.String("url", redactURLForLog(fullURL)),
			zap.String("error", err.Error()),
		)
		return 0, fmt.Errorf("获取云端离线队列数量失败: %w", err)
	} else if empty {
		return 0, nil
	}
	var data interface{}
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			logger.Warn("解析云端离线队列数量 data 字段失败",
				zap.String("url", redactURLForLog(fullURL)),
				zap.Int("dataBytes", len(env.Data)),
				zap.Error(err),
			)
			return 0, fmt.Errorf("解析离线队列数量失败: %w", err)
		}
	}
	switch v := data.(type) {
	case float64:
		logger.Debug("获取云端离线队列数量完成", zap.Int("count", int(v)))
		return int(v), nil
	case string:
		n, convErr := strconv.Atoi(strings.TrimSpace(v))
		if convErr != nil {
			logger.Warn("云端离线队列数量字段不是有效整数",
				zap.String("url", redactURLForLog(fullURL)),
				zap.Error(convErr),
			)
		}
		logger.Debug("获取云端离线队列数量完成", zap.Int("count", n))
		return n, nil
	default:
		logger.Debug("获取云端离线队列数量完成", zap.Int("count", 0))
		return 0, nil
	}
}

// FetchList 拉取云端离线下载任务明细列表（对齐 ICSLite：size <= 0 直接返回空列表，上限 1500）
func (c *OfflineQueueClient) FetchList(ctx context.Context, size int) ([]TaskDTO, error) {
	if size <= 0 {
		return []TaskDTO{}, nil
	}
	if size > 1500 {
		size = 1500
	}
	fullURL := fmt.Sprintf("%s%s?size=%d", c.baseURL, offlineQueueListPath, size)
	body, err := c.httpClient.DoRequestWithHeaders(ctx, "GET", fullURL, nil, "https://support.huawei.com/", map[string]string{
		"User-Agent": crawler.BuildICSLiteUserAgent("zh", "enterprise"),
	})
	if err != nil {
		logger.Warn("获取云端离线队列列表失败：请求异常",
			zap.String("url", redactURLForLog(fullURL)),
			zap.Int("size", size),
			zap.Error(err),
		)
		return nil, fmt.Errorf("获取云端离线队列列表失败: %w", err)
	}
	var env struct {
		Code interface{}     `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		logger.Warn("解析云端离线队列列表响应失败",
			zap.String("url", redactURLForLog(fullURL)),
			zap.Int("bodyBytes", len(body)),
			zap.Error(err),
		)
		return nil, fmt.Errorf("解析离线队列列表失败: %w", err)
	}
	if empty, err := validateOfflineQueueCode(env.Code); err != nil {
		logger.Warn("云端离线队列列表接口返回业务错误",
			zap.String("url", redactURLForLog(fullURL)),
			zap.Int("size", size),
			zap.String("error", err.Error()),
		)
		return nil, fmt.Errorf("获取云端离线队列列表失败: %w", err)
	} else if empty {
		return []TaskDTO{}, nil
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return []TaskDTO{}, nil
	}
	var list []TaskDTO
	if err := json.Unmarshal(env.Data, &list); err != nil {
		logger.Warn("解析云端离线队列列表 data 字段失败",
			zap.String("url", redactURLForLog(fullURL)),
			zap.Int("size", size),
			zap.Int("dataBytes", len(env.Data)),
			zap.Error(err),
		)
		return nil, fmt.Errorf("解析离线队列列表失败: %w", err)
	}
	if list == nil {
		return []TaskDTO{}, nil
	}
	logger.Debug("获取云端离线队列列表完成", zap.Int("requested", size), zap.Int("returned", len(list)))
	return list, nil
}
