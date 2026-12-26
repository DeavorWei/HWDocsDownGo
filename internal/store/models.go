package store

import (
	"time"
)

// Category 一级产品大类（如：企业网络、数字能源、数据存储等）
type Category struct {
	ID        string        `gorm:"primaryKey;column:id" json:"id"`
	Name      string        `gorm:"column:name;index" json:"name"`
	NameURL   string        `gorm:"column:name_url" json:"nameUrl"`
	Lines     []ProductLine `gorm:"foreignKey:CategoryID" json:"lines,omitempty"`
	CreatedAt time.Time     `json:"createdAt"`
	UpdatedAt time.Time     `json:"updatedAt"`
}

// ProductLine 二级产品线（如：交换机、路由器、WLAN等）
type ProductLine struct {
	ID           string    `gorm:"primaryKey;column:id" json:"id"`
	CategoryID   string    `gorm:"column:category_id;index" json:"categoryId"`
	CategoryName string    `gorm:"column:category_name" json:"categoryName"`
	Name         string    `gorm:"column:name;index" json:"name"`
	NameURL      string    `gorm:"column:name_url" json:"nameUrl"`
	ProID        string    `gorm:"column:pro_id" json:"proId"`
	Products     []Product `gorm:"foreignKey:ProductLineID" json:"products,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// Product 产品系列/具体产品（如：CloudEngine 58&68&78&88&98, CloudEngine S16700 等，支持同一解决方案挂载多个产品线）
type Product struct {
	ID            string     `gorm:"primaryKey;column:id" json:"id"`
	ProductLineID string     `gorm:"primaryKey;column:product_line_id;index" json:"productLineId"`
	Name          string     `gorm:"column:name;index" json:"name"`
	NameURL       string     `gorm:"column:name_url" json:"nameUrl"`
	NaviGroup     string     `gorm:"column:navi_group" json:"naviGroup"`
	SubModels     []SubModel `gorm:"foreignKey:ProductID;references:ID" json:"subModels,omitempty"`
	Versions      []Version  `gorm:"foreignKey:ProductID;references:ID" json:"versions,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

// SubModel 细分子型号（如：CE8875-24BQ8DQ, CE6881 等）
type SubModel struct {
	ID        string    `gorm:"primaryKey;column:id" json:"id"`
	ProductID string    `gorm:"column:product_id;index" json:"productId"`
	Name      string    `gorm:"column:name;index" json:"name"`
	Tag       string    `gorm:"column:tag;index" json:"tag"`
	PbiTids   string    `gorm:"column:pbi_tids" json:"pbiTids"` // 逗号分隔
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Version 大版本（如：V200R025, V300R024 等）
type Version struct {
	ID        string    `gorm:"primaryKey;column:id" json:"id"` // 组合主键 "ProductID_RawID"
	ProductID string    `gorm:"column:product_id;index" json:"productId"`
	RawID     string    `gorm:"column:raw_id;index" json:"rawId"`
	Name      string    `gorm:"column:name;index" json:"name"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Document 产品文档（HDX / CHM / PDF / ZIP / 多媒体 等）
type Document struct {
	NID             string    `gorm:"primaryKey;column:nid" json:"nid"`
	ProductID       string    `gorm:"column:product_id;index" json:"productId"`
	ProductName     string    `gorm:"column:product_name;index" json:"productName"`
	ProductLineName string    `gorm:"column:product_line_name;index" json:"productLineName"`
	CategoryName    string    `gorm:"column:category_name" json:"categoryName"`
	VersionID       string    `gorm:"column:version_id;index" json:"versionId"`
	VersionName     string    `gorm:"column:version_name" json:"versionName"`
	SubModelID      string    `gorm:"column:sub_model_id;index" json:"subModelId"`
	SubModelName    string    `gorm:"column:sub_model_name" json:"subModelName"`
	Name            string    `gorm:"column:name;index" json:"name"`
	DocType          string    `gorm:"column:doc_type;index" json:"docType"`                         // HDX | CHM | PDF | ZIP | 多媒体 | OTHER
	DocCategory      string    `gorm:"column:doc_category;index" json:"docCategory"`                 // 资料分类/标签：产品文档包 | 资料书架 | 方案概述 | 特性描述 | 配置指南 等
	DocCategoryGroup string    `gorm:"column:doc_category_group;index" json:"docCategoryGroup"`     // 顶级资料分类：文档合集 | 了解产品 | 了解方案 | 参考指南 等
	FileName         string    `gorm:"column:file_name" json:"fileName"`
	FileSizeBytes   int64     `gorm:"column:file_size_bytes" json:"fileSizeBytes"`
	FileSizeStr     string    `gorm:"column:file_size_str" json:"fileSizeStr"`
	DownloadURL     string    `gorm:"column:download_url" json:"downloadUrl"`
	PartNo          string    `gorm:"column:part_no" json:"partNo"`
	LibID            string    `gorm:"column:lib_id;index" json:"libId"`
	LibVersion       string    `gorm:"column:lib_version" json:"libVersion"`
	ProjectID        string    `gorm:"column:project_id;index" json:"projectId"`
	PlacePath        string    `gorm:"column:place_path" json:"placePath"`
	BrowseURL        string    `gorm:"column:browse_url" json:"browseUrl"`
	DomainType       string    `gorm:"column:domain_type;index" json:"domainType"`
	Lang             string    `gorm:"column:lang;index" json:"lang"`
	AutoUpdateToMe   string    `gorm:"column:auto_update_to_me" json:"autoUpdateToMe"`
	AutoUpdateFromMe string    `gorm:"column:auto_update_from_me" json:"autoUpdateFromMe"`
	SourceChannel    string    `gorm:"column:source_channel;index" json:"sourceChannel"`
	IsOffline        bool      `gorm:"column:is_offline;default:false;index" json:"isOffline"`
	OnlineSHA256     string    `gorm:"column:online_sha256" json:"onlineSha256"`
	PublishDate      string    `gorm:"column:publish_date;index" json:"publishDate"`
	PublishTime     string    `gorm:"column:publish_time" json:"publishTime"`
	LastUpdateTime  string    `gorm:"column:last_update_time" json:"lastUpdateTime"`
	IsNewVersion          bool      `gorm:"column:is_new_version;index" json:"isNewVersion"`
	HasLocalOlderVersion  bool      `gorm:"-" json:"hasLocalOlderVersion"`                  // 本地已存在该手册的旧版且当前这篇为新版 (仅此时前端展示新版本标签)
	IsCurrentBranchLatest bool      `gorm:"-" json:"isCurrentBranchLatest,omitempty"`       // 当前产品版本分支内是否已是最新修订（如 25.3.0 分支最新，但存在 26.1.0 更高产品版本）
	LatestVersionHint     string    `gorm:"-" json:"latestVersionHint,omitempty"`           // 当当前文档非最新时，给出更高版本摘要提示（版本、修订号与发布日期）
	LatestVersionNID      string    `gorm:"-" json:"latestVersionNid,omitempty"`            // 对应最新版本的文档 NID
	IsDownloaded          int       `gorm:"column:is_downloaded;default:0;index" json:"isDownloaded"` // 0: 未下载, 1: 已下载
	LocalPath       string    `gorm:"column:local_path" json:"localPath"`
	CrawlTime       time.Time `gorm:"column:crawl_time" json:"crawlTime"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// DownloadTask 下载任务表
type DownloadTask struct {
	ID              string    `gorm:"primaryKey;column:id" json:"id"`
	DocNID          string    `gorm:"column:doc_nid;index" json:"docNid"`
	DocName         string    `gorm:"column:doc_name" json:"docName"`
	DocType         string    `gorm:"column:doc_type" json:"docType"`
	FileName        string    `gorm:"column:file_name" json:"fileName"`
	SavePath        string    `gorm:"column:save_path" json:"savePath"`
	DownloadURL     string    `gorm:"column:download_url" json:"downloadUrl"`
	TotalBytes      int64     `gorm:"column:total_bytes" json:"totalBytes"`
	DownloadedBytes int64     `gorm:"column:downloaded_bytes" json:"downloadedBytes"`
	Status          int       `gorm:"column:status;index" json:"status"` // 0:排队中, 1:下载中, 2:已完成, 3:失败, 4:已暂停
	Progress        float64   `gorm:"column:progress" json:"progress"`
	SpeedKBps       float64   `gorm:"column:speed_kbps" json:"speedKbps"`
	ErrorMsg        string     `gorm:"column:error_msg" json:"errorMsg"`
	ErrorCode       string     `gorm:"column:error_code" json:"errorCode"`
	RedirectURL     string     `gorm:"column:redirect_url" json:"redirectUrl"`
	SHA256          string     `gorm:"column:sha256" json:"sha256"`
	VerifyStatus    string     `gorm:"column:verify_status" json:"verifyStatus"` // "" | verifying | verified | failed
	SourceType      string     `gorm:"column:source_type" json:"sourceType"`     // doc | sw | houp | sw_doc | normal | otherDoc
	PlacePath       string     `gorm:"column:place_path" json:"placePath"`
	UnzipPath       string     `gorm:"column:unzip_path" json:"unzipPath"`
	DownloadDir     string     `gorm:"column:download_dir" json:"downloadDir"`
	DeletedAtSoft   *time.Time `gorm:"column:deleted_at_soft;index" json:"deletedAtSoft,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

// LocalLibrary 本地扫描解析出的 .hdx / .hwics 文档库元数据档案
type LocalLibrary struct {
	ID                  string    `gorm:"primaryKey;column:id" json:"id"`
	FilePath            string    `gorm:"column:file_path;uniqueIndex" json:"filePath"`
	FileName            string    `gorm:"column:file_name" json:"fileName"`
	FileSize            int64     `gorm:"column:file_size" json:"fileSize"`
	ModTime             int64     `gorm:"column:mod_time" json:"modTime"`
	Format              string    `gorm:"column:format;index" json:"format"` // HDX | HWICS
	LibID               string    `gorm:"column:lib_id;index" json:"libId"`
	LibName             string    `gorm:"column:lib_name;index" json:"libName"`
	LibVersion          string    `gorm:"column:lib_version" json:"libVersion"`
	LibType             string    `gorm:"column:lib_type" json:"libType"`
	ProjectID           string    `gorm:"column:project_id;index" json:"projectId"`
	ProductName         string    `gorm:"column:product_name;index" json:"productName"`
	ProductVersion      string    `gorm:"column:product_version" json:"productVersion"`
	ProductVersionID    string    `gorm:"column:product_version_id" json:"productVersionId"`
	UpgradeType         string    `gorm:"column:upgrade_type" json:"upgradeType"`
	IssueDate           string    `gorm:"column:issue_date" json:"issueDate"`
	Lang                string    `gorm:"column:lang;index" json:"lang"`
	CustomerName        string    `gorm:"column:customer_name" json:"customerName"`
	HomePage            string    `gorm:"column:home_page" json:"homePage"`
	AutoUpdateToMe      string    `gorm:"column:auto_update_to_me" json:"autoUpdateToMe"`
	AutoUpdateFromMe    string    `gorm:"column:auto_update_from_me" json:"autoUpdateFromMe"`
	MatchedNID          string    `gorm:"column:matched_nid;index" json:"matchedNid"`
	HasUpgrade          bool      `gorm:"column:has_upgrade;default:false;index" json:"hasUpgrade"`
	LatestOnlineVersion string    `gorm:"column:latest_online_version" json:"latestOnlineVersion"`
	LatestDownloadURL   string    `gorm:"column:latest_download_url" json:"latestDownloadUrl"`
	IsOffline           bool      `gorm:"column:is_offline;default:false;index" json:"isOffline"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

// Certificate HOUP 客户端 mTLS 证书档案（私钥 PEM 经 DPAPI/AES 加密落盘）
type Certificate struct {
	ID            string    `gorm:"primaryKey;column:id" json:"id"`
	DeviceID      string    `gorm:"column:device_id;index" json:"deviceId"`
	CertPEM       string    `gorm:"column:cert_pem" json:"-"`
	KeyPEMEnc     string    `gorm:"column:key_pem_enc" json:"-"`
	Subject       string    `gorm:"column:subject" json:"subject"`
	NotBefore     time.Time `gorm:"column:not_before" json:"notBefore"`
	NotAfter      time.Time `gorm:"column:not_after" json:"notAfter"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// FavoriteDoc 收藏文档与自动更新订阅（对齐 ICSLite Favorite 字段）
type FavoriteDoc struct {
	NID            string    `gorm:"primaryKey;column:nid" json:"nid"`
	DocName        string    `gorm:"column:doc_name" json:"docName"`
	ProductName    string    `gorm:"column:product_name;index" json:"productName"`
	ProductVersion string    `gorm:"column:product_version" json:"productVersion"`
	LibID          string    `gorm:"column:lib_id;index" json:"libId"`
	LibVersion     string    `gorm:"column:lib_version" json:"libVersion"`
	LibType        string    `gorm:"column:lib_type" json:"libType"`
	ProjectID      string    `gorm:"column:project_id" json:"projectId"`
	IssueDate      string    `gorm:"column:issue_date" json:"issueDate"`
	FavoriteV      string    `gorm:"column:favorite_v" json:"favoriteV"`
	BrowseURL      string    `gorm:"column:browse_url" json:"browseUrl"`
	RelativePath   string    `gorm:"column:relative_path" json:"relativePath"`
	Lang           string    `gorm:"column:lang" json:"lang"`
	DownloadURL    string    `gorm:"column:download_url" json:"downloadUrl"`
	AutoUpdate      bool      `gorm:"column:auto_update;default:true" json:"autoUpdate"`
	HasNewVersion   bool      `gorm:"column:has_new_version;default:false" json:"hasNewVersion"`
	LatestVersion   string    `gorm:"column:latest_version" json:"latestVersion"`
	LatestBrowseURL string    `gorm:"column:latest_browse_url" json:"latestBrowseUrl"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// OfflineQueueItem 云端离线下载队列本地暂存条目（对齐 ICSLite 离线队列拉取→审阅选择→入队/删除流程）
type OfflineQueueItem struct {
	ID          string    `gorm:"primaryKey;column:id" json:"id"`
	FileName    string    `gorm:"column:file_name" json:"fileName"`
	DownloadURL string    `gorm:"column:download_url;index" json:"downloadUrl"`
	TaskType    string    `gorm:"column:task_type" json:"taskType"`
	OfferingDir string    `gorm:"column:offering_dir" json:"offeringDir"`
	Repeated    bool      `gorm:"column:repeated;default:false" json:"repeated"`
	Status      string    `gorm:"column:status;default:'staged';index" json:"status"` // staged
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// Setting 系统配置表
type Setting struct {
	Key       string    `gorm:"primaryKey;column:key" json:"key"`
	Value     string    `gorm:"column:value" json:"value"`
	UpdatedAt time.Time `json:"updatedAt"`
}
