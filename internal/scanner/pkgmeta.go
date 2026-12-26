package scanner

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hwdocsdown/internal/store"
)

const maxProfileXMLBytes = 2 * 1024 * 1024 // 2MB 上限防 Zip/XML 炸弹

// LocalPackageMeta 从 .hdx / .hwics 压缩包内 profile.xml 解析出的标准化元数据
type LocalPackageMeta struct {
	Format           string // HDX | HWICS
	LibID            string
	LibName          string
	LibVersion       string
	LibType          string // HDX: 0=base 1=mend 2=extend
	BaseLibID        string
	BaseLibVersion   string
	ProjectID        string
	ProductID        string
	ProductName      string
	ProductVersion   string
	ProductVersionID string
	IssueDate        string
	Lang             string
	CustomerName     string
	HomePage         string
	AutoUpdateToMe   string
	AutoUpdateFromMe string
	UpgradeType      string
	HDXFlag          string
}

type hdxProfileXML struct {
	XMLName          xml.Name `xml:"profile"`
	LibID            string   `xml:"libId"`
	LibVersion       string   `xml:"libVersion"`
	LibName          string   `xml:"libName"`
	ProductType      string   `xml:"productType"`
	ProductVersion   string   `xml:"productVersion"`
	IssueDate        string   `xml:"issueDate"`
	Language         string   `xml:"language"`
	LibType          string   `xml:"libType"`
	BaseLibVersion   string   `xml:"baseLibVersion"`
	HomePage         string   `xml:"homePage"`
	CustomerName     string   `xml:"customerName"`
	AutoUpdateFromMe string   `xml:"autoUpdateFromMe"`
	AutoUpdateToMe   string   `xml:"autoUpdateToMe"`
	Target           struct {
		LibID      string `xml:"libId"`
		LibVersion string `xml:"libVersion"`
	} `xml:"target"`
}

type hwicsProfileXML struct {
	XMLName            xml.Name `xml:"profile"`
	ProductID          string   `xml:"productid"`
	ProductName        string   `xml:"productname"`
	ProductVersionID   string   `xml:"productversionid"`
	ProductVersion     string   `xml:"productversion"`
	ProjectID          string   `xml:"projectid"`
	ResourceLibName    string   `xml:"resourcelibname"`
	Language           string   `xml:"language"`
	ResourceLibVersion string   `xml:"resourcelibversion"`
	IssueDate          string   `xml:"issuedate"`
	LibID              string   `xml:"libid"`
	UpgradeType        string   `xml:"upgradetype"`
	HDX                string   `xml:"hdx"`
}

// ParseLocalPackageMeta 读取 .hdx / .hwics 包内 profile.xml，无需解压整包
func ParseLocalPackageMeta(filePath string) (*LocalPackageMeta, error) {
	ext := strings.ToLower(filepath.Ext(filePath))
	if ext != ".hdx" && ext != ".hwics" {
		return nil, fmt.Errorf("不支持的文档包格式: %s", ext)
	}

	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return nil, fmt.Errorf("打开文档包 ZIP 失败: %w", err)
	}
	defer zr.Close()

	if ext == ".hdx" {
		return parseHDXZip(&zr.Reader)
	}
	return parseHWICSZip(&zr.Reader)
}

func readZipEntryLimited(zr *zip.Reader, wantPaths ...string) ([]byte, error) {
	for _, want := range wantPaths {
		wantNorm := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(want, "\\", "/"), "/"))
		for _, f := range zr.File {
			nameNorm := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(f.Name, "\\", "/"), "/"))
			if nameNorm == wantNorm {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				data, readErr := io.ReadAll(io.LimitReader(rc, maxProfileXMLBytes+1))
				_ = rc.Close()
				if readErr != nil {
					return nil, readErr
				}
				if len(data) > maxProfileXMLBytes {
					return nil, fmt.Errorf("profile.xml 超出 %d 字节安全上限", maxProfileXMLBytes)
				}
				return data, nil
			}
		}
	}
	return nil, fmt.Errorf("未在文档包中找到元数据文件: %v", wantPaths)
}

func parseHDXZip(zr *zip.Reader) (*LocalPackageMeta, error) {
	data, err := readZipEntryLimited(zr, "profile.xml")
	if err != nil {
		return nil, err
	}
	var p hdxProfileXML
	if err := xml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("解析 HDX profile.xml 失败: %w", err)
	}
	meta := &LocalPackageMeta{
		Format:           "HDX",
		LibID:            strings.TrimSpace(p.LibID),
		LibName:          strings.TrimSpace(p.LibName),
		LibVersion:       strings.TrimSpace(p.LibVersion),
		LibType:          strings.TrimSpace(p.LibType),
		BaseLibID:        strings.TrimSpace(p.Target.LibID),
		BaseLibVersion:   strings.TrimSpace(p.BaseLibVersion),
		ProductName:      strings.TrimSpace(p.ProductType),
		ProductVersion:   strings.TrimSpace(p.ProductVersion),
		IssueDate:        strings.TrimSpace(p.IssueDate),
		Lang:             strings.TrimSpace(p.Language),
		CustomerName:     strings.TrimSpace(p.CustomerName),
		HomePage:         strings.TrimSpace(p.HomePage),
		AutoUpdateFromMe: strings.TrimSpace(p.AutoUpdateFromMe),
		AutoUpdateToMe:   strings.TrimSpace(p.AutoUpdateToMe),
	}
	if meta.AutoUpdateFromMe == "" {
		meta.AutoUpdateFromMe = "1"
	}
	if meta.AutoUpdateToMe == "" {
		meta.AutoUpdateToMe = "1"
	}
	if meta.BaseLibID == "" {
		meta.BaseLibID = meta.LibID
	}
	if meta.BaseLibVersion == "" && p.Target.LibVersion != "" {
		meta.BaseLibVersion = strings.TrimSpace(p.Target.LibVersion)
	}
	if meta.LibType == "1" && meta.BaseLibVersion == "" && len(meta.LibVersion) > 2 {
		meta.BaseLibVersion = meta.LibVersion[:2]
	}
	return meta, nil
}

func parseHWICSZip(zr *zip.Reader) (*LocalPackageMeta, error) {
	data, err := readZipEntryLimited(zr, "resources/infocenter_service/profile.xml", "profile.xml")
	if err != nil {
		return nil, err
	}
	var p hwicsProfileXML
	if err := xml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("解析 HWICS profile.xml 失败: %w", err)
	}
	return &LocalPackageMeta{
		Format:         "HWICS",
		LibID:          strings.TrimSpace(p.LibID),
		LibName:        strings.TrimSpace(p.ResourceLibName),
		LibVersion:     strings.TrimSpace(p.ResourceLibVersion),
		ProjectID:      strings.TrimSpace(p.ProjectID),
		ProductID:        strings.TrimSpace(p.ProductID),
		ProductName:      strings.TrimSpace(p.ProductName),
		ProductVersion:   strings.TrimSpace(p.ProductVersion),
		ProductVersionID: strings.TrimSpace(p.ProductVersionID),
		IssueDate:        strings.TrimSpace(p.IssueDate),
		Lang:           strings.TrimSpace(p.Language),
		UpgradeType:    strings.TrimSpace(p.UpgradeType),
		HDXFlag:        strings.TrimSpace(p.HDX),
	}, nil
}

// LocalLibraryID 生成基于绝对路径规范化的稳定主键 ID
func LocalLibraryID(filePath string) string {
	clean := strings.ToLower(filepath.Clean(filePath))
	sum := sha256.Sum256([]byte(clean))
	return "LIB_" + strings.ToUpper(hex.EncodeToString(sum[:8]))
}

// ToStoreLibrary 将解析元数据转化为 store.LocalLibrary 实体
func (m *LocalPackageMeta) ToStoreLibrary(filePath string, fi os.FileInfo, matchedNID string) store.LocalLibrary {
	now := time.Now()
	var size, modTime int64
	fileName := filepath.Base(filePath)
	if fi != nil {
		size = fi.Size()
		modTime = fi.ModTime().Unix()
		fileName = fi.Name()
	}
	return store.LocalLibrary{
		ID:               LocalLibraryID(filePath),
		FilePath:         filepath.Clean(filePath),
		FileName:         fileName,
		FileSize:         size,
		ModTime:          modTime,
		Format:           m.Format,
		LibID:            m.LibID,
		LibName:          m.LibName,
		LibVersion:       m.LibVersion,
		LibType:          m.LibType,
		ProjectID:        m.ProjectID,
		ProductName:      m.ProductName,
		ProductVersion:   m.ProductVersion,
		ProductVersionID: m.ProductVersionID,
		UpgradeType:      m.UpgradeType,
		IssueDate:        m.IssueDate,
		Lang:             m.Lang,
		CustomerName:     m.CustomerName,
		HomePage:         m.HomePage,
		AutoUpdateToMe:   m.AutoUpdateToMe,
		AutoUpdateFromMe: m.AutoUpdateFromMe,
		MatchedNID:       matchedNID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
}
