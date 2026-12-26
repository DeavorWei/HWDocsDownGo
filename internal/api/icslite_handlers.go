package api

import (
	"strconv"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"hwdocsdown/internal/crawler"
	"hwdocsdown/internal/logger"
)

// GetICSLiteProdNames 获取全量产品名列表并支持最长公共子串模糊联想
func (h *ServerHandler) GetICSLiteProdNames(c *gin.Context) {
	if h.icsLiteClient == nil {
		fail(c, 500, "ICSLite 客户端未初始化")
		return
	}
	names, err := h.icsLiteClient.FetchProdNames(c.Request.Context())
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	q := c.Query("q")
	limit := 50
	if lStr := c.Query("limit"); lStr != "" {
		if v, err := strconv.Atoi(lStr); err == nil && v > 0 && v <= 500 {
			limit = v
		}
	}
	if q != "" {
		names = crawler.SuggestProdNames(q, names, limit)
	} else if len(names) > limit {
		names = names[:limit]
	}
	success(c, names)
}

// GetICSLiteProdVersions 获取指定产品的全部版本列表
func (h *ServerHandler) GetICSLiteProdVersions(c *gin.Context) {
	if h.icsLiteClient == nil {
		fail(c, 500, "ICSLite 客户端未初始化")
		return
	}
	productName := c.Query("productName")
	if productName == "" {
		fail(c, 400, "productName 不能为空")
		return
	}
	productVer := c.Query("productVer")
	vers, err := h.icsLiteClient.FetchProdVersions(c.Request.Context(), productName, productVer)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, vers)
}

// GetICSLiteDocs 查询 HDX/HWICS 文档包列表（可选 save=1 自动入库）
func (h *ServerHandler) GetICSLiteDocs(c *gin.Context) {
	if h.icsLiteClient == nil {
		fail(c, 500, "ICSLite 客户端未初始化")
		return
	}
	productName := c.Query("productName")
	if productName == "" {
		fail(c, 400, "productName 不能为空")
		return
	}
	productVer := c.Query("productVer")
	lang := c.DefaultQuery("lang", "all")
	domainType := c.DefaultQuery("domainType", "all")
	saveFlag := c.Query("save") == "1" || c.Query("save") == "true"
	logger.Info("API 执行 ICSLite 文档包直查",
		zap.String("productName", productName),
		zap.String("productVer", productVer),
		zap.String("lang", lang),
		zap.String("domainType", domainType),
		zap.Bool("save", saveFlag),
	)
	items, err := h.icsLiteClient.FetchDocInfos(c.Request.Context(), productName, productVer, lang, domainType)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	var savedDocs interface{}
	if saveFlag {
		docs, sErr := h.icsLiteClient.SaveLibInfosToRepo(items, domainType)
		if sErr != nil {
			fail(c, 500, "入库失败: "+sErr.Error())
			return
		}
		savedDocs = docs
		logger.Info("API ICSLite 直查结果已入库", zap.String("productName", productName), zap.Int("savedDocs", len(docs)))
	}
	success(c, gin.H{
		"items": items,
		"count": len(items),
		"docs":  savedDocs,
	})
}

// SearchICSLiteOfficeDocs 检索 PDF/Office/多媒体单文档
func (h *ServerHandler) SearchICSLiteOfficeDocs(c *gin.Context) {
	if h.icsLiteClient == nil {
		fail(c, 500, "ICSLite 客户端未初始化")
		return
	}
	var req crawler.OfficeQueryReq
	if err := c.ShouldBindJSON(&req); err != nil {
		failWithFields(c, 400, "参数格式错误", errorField(err))
		return
	}
	resp, err := h.icsLiteClient.FetchOfficeDocs(c.Request.Context(), req)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, resp)
}

// CheckICSLiteDocsOffline 批量检测文档下线状态
func (h *ServerHandler) CheckICSLiteDocsOffline(c *gin.Context) {
	if h.icsLiteClient == nil {
		fail(c, 500, "ICSLite 客户端未初始化")
		return
	}
	var items []crawler.OfflineCheckItem
	if err := c.ShouldBindJSON(&items); err != nil {
		failWithFields(c, 400, "参数格式错误", errorField(err))
		return
	}
	res, err := h.icsLiteClient.CheckDocsOffline(c.Request.Context(), items)
	if err != nil {
		fail(c, 502, err.Error())
		return
	}
	success(c, res)
}

// GetLocalLibraries 获取本地扫描解析出的 .hdx/.hwics 文档库列表
func (h *ServerHandler) GetLocalLibraries(c *gin.Context) {
	libs, err := h.repo.GetAllLocalLibraries()
	if err != nil {
		fail(c, 500, err.Error())
		return
	}
	success(c, libs)
}
