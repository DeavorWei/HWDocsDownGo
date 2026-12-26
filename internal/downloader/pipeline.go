package downloader

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"go.uber.org/zap"
	"golang.org/x/text/encoding/simplifiedchinese"

	"hwdocsdown/internal/logger"
	"hwdocsdown/internal/store"
)

const (
	// 对齐 ICSLite Zip 安全限制：单文件 2GiB、总解压 5GiB、最多 500,000 个条目
	MaxZipEntryBytes int64 = 2 << 30
	MaxZipTotalBytes int64 = 5 << 30
	MaxZipEntryCount       = 500000
	MaxCSVExportRows       = 10000
)

var (
	// 对齐 ICSLite DownloadSingleUtils.isZipFilePartNo：仅大写 H+数字 属于 Hp/Hc 派生分支，小写 h001 归属 x001/x002 分支
	rePartNoSW      = regexp.MustCompile(`^H\d+$`)
	rePartNoPGP     = regexp.MustCompile(`(?i)^Hp\d+$`)
	rePartNoCMS     = regexp.MustCompile(`(?i)^Hc\d+$`)
	rePartNoPair    = regexp.MustCompile(`(?i)(^|&)partNo=[^&]*`)
	reSaveTypeParam = regexp.MustCompile(`(?i)(^|&)saveType=[^&]*`)
)

func hasSignatureExtension(rawPath string) bool {
	low := strings.ToLower(strings.TrimSpace(rawPath))
	return strings.HasSuffix(low, ".p7s") || strings.HasSuffix(low, ".asc")
}

// StripSaveTypeParam 对齐 ICSLite DownloadManangeUtils.getRealUrl：剥离 URL 中的 saveType 查询参数并保持其余原始查询编码不变
func StripSaveTypeParam(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.RawQuery == "" {
		return trimmed
	}
	parts := strings.Split(u.RawQuery, "&")
	kept := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		k := seg
		if idx := strings.IndexByte(seg, '='); idx >= 0 {
			k = seg[:idx]
		}
		if strings.EqualFold(k, "saveType") {
			continue
		}
		kept = append(kept, seg)
	}
	u.RawQuery = strings.Join(kept, "&")
	return u.String()
}

// ClassifyDownloadSource 根据 partNo 与 URL 归类下载源（对齐 ICSLite DownloadSingleUtils / ProcessorChain）
func ClassifyDownloadSource(rawURL, partNo string) string {
	u, _ := url.Parse(strings.TrimSpace(rawURL))
	if partNo == "" && u != nil {
		partNo = strings.TrimSpace(u.Query().Get("partNo"))
	}
	p := strings.TrimSpace(partNo)
	host := ""
	urlPath := ""
	if u != nil {
		host = strings.ToLower(u.Hostname())
		urlPath = u.Path
	}

	switch {
	case strings.EqualFold(p, "x001") || rePartNoPGP.MatchString(p):
		return "pgp_sig"
	case strings.EqualFold(p, "x002") || rePartNoCMS.MatchString(p):
		return "cms_sig"
	case hasSignatureExtension(urlPath):
		// 对齐 ProcessorChain.java:43-47：指向 .p7s/.asc 签名文件的直链归类为 normal，不触发二次验签
		return "normal"
	case host == "download.houp.huawei.com" || host == "houp.huawei.com" || host == "s.houp.huawei.com":
		return "houp"
	case p == "3001" || p == "h001" || rePartNoSW.MatchString(p):
		return "sw"
	case p == "4001":
		return "hwics"
	case p == "6001":
		return "hdx"
	case p == "8001":
		return "main_html"
	case strings.Contains(strings.ToLower(rawURL), "actionflag=download"):
		return "doc"
	default:
		return "normal"
	}
}

func replaceRawQueryPartNo(rawURL, newPartNo string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	rawQ := u.RawQuery
	if rePartNoPair.MatchString(rawQ) {
		rawQ = rePartNoPair.ReplaceAllStringFunc(rawQ, func(m string) string {
			if strings.HasPrefix(m, "&") {
				return "&partNo=" + newPartNo
			}
			return "partNo=" + newPartNo
		})
	} else if rawQ == "" {
		rawQ = "partNo=" + newPartNo
	} else {
		rawQ = rawQ + "&partNo=" + newPartNo
	}
	u.RawQuery = rawQ
	return u.String()
}

// DeriveSignatureURLs 对齐 ICSLite VerifyFileDownloadThread.getDownloadUrlByPath 派生 .asc (PGP) 与 .p7s (CMS) 签名下载直链
func DeriveSignatureURLs(rawURL string) (pgpURL, cmsURL string) {
	trimmed := StripSaveTypeParam(rawURL)
	if trimmed == "" {
		return "", ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", ""
	}
	// 避免对已带 .p7s/.asc 扩展名的签名文件 URL 再次派生签名 URL
	if hasSignatureExtension(u.Path) {
		return "", ""
	}
	host := strings.ToLower(u.Hostname())
	partNo := strings.TrimSpace(u.Query().Get("partNo"))

	// 旧版/直链 HOUP 文件（无 partNo 参数）：在路径末尾拼接 .asc / .p7s（保留其余查询参数）
	if (host == "download.houp.huawei.com" || host == "houp.huawei.com" || host == "s.houp.huawei.com") && partNo == "" {
		uPGP := *u
		uPGP.Path = u.Path + ".asc"
		uCMS := *u
		uCMS.Path = u.Path + ".p7s"
		return uPGP.String(), uCMS.String()
	}
	if partNo == "" {
		return "", ""
	}
	// 避免对签名文件自身再次派生签名 URL
	if strings.EqualFold(partNo, "x001") || strings.EqualFold(partNo, "x002") || rePartNoPGP.MatchString(partNo) || rePartNoCMS.MatchString(partNo) {
		return "", ""
	}

	var pgpPartNo, cmsPartNo string
	switch {
	case partNo == "3001" || partNo == "h001":
		// 对齐 VerifyFileDownloadThread.java:129-147：3001 与小写 h001 均派生 x001/x002
		pgpPartNo = "x001"
		cmsPartNo = "x002"
	case rePartNoSW.MatchString(partNo):
		suffix := partNo[1:]
		pgpPartNo = "Hp" + suffix
		cmsPartNo = "Hc" + suffix
	default:
		if len(partNo) >= 2 {
			pgpPartNo = string(partNo[0]) + "x" + partNo[1:]
		}
		cmsPartNo = "x002"
	}

	if pgpPartNo != "" {
		pgpURL = replaceRawQueryPartNo(trimmed, pgpPartNo)
	}
	if cmsPartNo != "" {
		cmsURL = replaceRawQueryPartNo(trimmed, cmsPartNo)
	}
	return pgpURL, cmsURL
}

// BuildHOUPFallbackURL 当 HOUP 节点发生 IO 错误时，回退至官网 download.huawei.com（保留原始 Query 字符串不重新编码）
func BuildHOUPFallbackURL(rawURL string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if host != "download.houp.huawei.com" {
		return "", false
	}
	rawQuery := u.RawQuery
	if u.Query().Get("actionFlag") == "" {
		if rawQuery == "" {
			rawQuery = "actionFlag=download"
		} else {
			rawQuery = rawQuery + "&actionFlag=download"
		}
	}
	return "https://download.huawei.com/dl/download.do?" + rawQuery, true
}

func isPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// decodeZipEntryName 根据 ZIP GPBF UTF-8 标志位 (Flags & 0x800) 与 NonUTF8 标志解码文件名：
// 未置 UTF-8 标志位的非 ASCII 条目优先按 GBK 解码（避免 0xC2 0x80 等碰巧合法 UTF-8 的 GBK 字节被误判）。
func decodeZipEntryName(f *zip.File) string {
	raw := f.Name
	if raw == "" || isPureASCII(raw) {
		return raw
	}
	utf8FlagSet := (f.Flags&0x800) != 0 && !f.NonUTF8
	if utf8FlagSet {
		return raw
	}
	if out, err := simplifiedchinese.GBK.NewDecoder().Bytes([]byte(raw)); err == nil && len(out) > 0 {
		return string(out)
	}
	if out, err := simplifiedchinese.GB18030.NewDecoder().Bytes([]byte(raw)); err == nil && len(out) > 0 {
		return string(out)
	}
	return raw
}

// ExtractZipSafe 解压 ZIP/HDX/HWICS：支持 GBK 条目名解码、防 ZipSlip 路径穿越与 ICSLite 安全上限（2GiB/文件、5GiB/总计、500k 条目）
func ExtractZipSafe(zipPath, targetDir string) error {
	fi, err := os.Stat(zipPath)
	if err != nil {
		return fmt.Errorf("待解压文件不存在: %w", err)
	}
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		return fmt.Errorf("创建解压目录失败: %w", err)
	}
	if freeBytes, dErr := GetDiskFreeBytes(targetDir); dErr == nil && freeBytes > 0 {
		need := uint64(fi.Size()) * 4
		if freeBytes < need {
			return fmt.Errorf("磁盘剩余空间不足（需至少 %d MB，当前可用 %d MB）", need/(1024*1024), freeBytes/(1024*1024))
		}
	} else if dErr != nil {
		logger.Debug("获取解压目标磁盘可用空间失败，跳过解压前空间预检", zap.String("targetDir", targetDir), zap.Error(dErr))
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("打开压缩包失败: %w", err)
	}
	defer zr.Close()

	if len(zr.File) > MaxZipEntryCount {
		return fmt.Errorf("压缩包条目数超出安全上限 (%d > %d)", len(zr.File), MaxZipEntryCount)
	}

	cleanTarget := filepath.Clean(targetDir)
	var extractedBytes int64
	for _, f := range zr.File {
		if f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		entryName := decodeZipEntryName(f)
		destPath := filepath.Join(cleanTarget, filepath.FromSlash(entryName))
		rel, rErr := filepath.Rel(cleanTarget, destPath)
		if rErr != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			return fmt.Errorf("检测到 ZipSlip 非法路径条目: %s", entryName)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(destPath, 0755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
			return err
		}
		remaining := MaxZipTotalBytes - extractedBytes
		if remaining <= 0 {
			return fmt.Errorf("解压总体积超出安全上限（防 ZipBomb: %d 字节）", MaxZipTotalBytes)
		}
		limit := MaxZipEntryBytes
		if remaining < limit {
			limit = remaining
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			_ = rc.Close()
			return err
		}
		n, copyErr := io.Copy(out, io.LimitReader(rc, limit+1))
		closeOutErr := out.Close()
		_ = rc.Close()
		if copyErr != nil {
			_ = os.Remove(destPath)
			return copyErr
		}
		if closeOutErr != nil {
			_ = os.Remove(destPath)
			return closeOutErr
		}
		if n > MaxZipEntryBytes {
			_ = os.Remove(destPath)
			return fmt.Errorf("单文件解压体积超出安全上限（2GiB）: %s", entryName)
		}
		extractedBytes += n
		if extractedBytes > MaxZipTotalBytes {
			_ = os.Remove(destPath)
			return fmt.Errorf("解压总体积超出安全上限（5GiB）")
		}
	}
	return nil
}

// ExtractZipExpectFile 对齐 ICSLite unZipForExpectFile：按 PlacePath 仅定向解压目标文档包文件到目标目录
func ExtractZipExpectFile(zipPath, targetDir, expectPath string) (string, error) {
	want := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(expectPath), "\\", "/"), "/")
	if want == "" {
		return "", fmt.Errorf("expectPath 不能为空")
	}
	fi, err := os.Stat(zipPath)
	if err != nil {
		return "", fmt.Errorf("待解压文件不存在: %w", err)
	}
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		return "", fmt.Errorf("创建目标目录失败: %w", err)
	}
	// 对齐 ICSLite unMatchDiskFree：解压前先校验目标磁盘可用空间 >= 4x 压缩包体积
	if freeBytes, dErr := GetDiskFreeBytes(targetDir); dErr == nil && freeBytes > 0 {
		need := uint64(fi.Size()) * 4
		if freeBytes < need {
			return "", fmt.Errorf("磁盘剩余空间不足（需至少 %d MB，当前可用 %d MB）", need/(1024*1024), freeBytes/(1024*1024))
		}
	} else if dErr != nil {
		logger.Debug("获取定向解压目标磁盘可用空间失败，跳过解压前空间预检", zap.String("targetDir", targetDir), zap.Error(dErr))
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", fmt.Errorf("打开压缩包失败: %w", err)
	}
	defer zr.Close()

	var matched *zip.File
	var matchedName string
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		entryName := strings.TrimPrefix(strings.ReplaceAll(decodeZipEntryName(f), "\\", "/"), "/")
		if entryName == want {
			matched = f
			matchedName = entryName
			break
		}
	}
	if matched == nil {
		return "", fmt.Errorf("压缩包中未找到目标文件 %s", expectPath)
	}

	safeName := sanitizeFileName(filepath.Base(filepath.FromSlash(matchedName)))
	cleanTarget := filepath.Clean(targetDir)
	destPath := filepath.Join(cleanTarget, safeName)
	rel, rErr := filepath.Rel(cleanTarget, destPath)
	if rErr != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("检测到非法定向解压路径: %s", matchedName)
	}

	rc, err := matched.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()

	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return "", err
	}
	n, copyErr := io.Copy(out, io.LimitReader(rc, MaxZipEntryBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return "", copyErr
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return "", closeErr
	}
	if n > MaxZipEntryBytes {
		_ = os.Remove(destPath)
		return "", fmt.Errorf("定向解压文件体积超出 2GiB 安全上限: %s", matchedName)
	}
	return destPath, nil
}

func isCSVDangerousLeader(r rune) bool {
	switch r {
	case '=', '+', '-', '@', '\t', '\r', '\n', '＝', '＋', '－', '＠':
		return true
	default:
		return false
	}
}

func sanitizeCSVCell(s string) string {
	if s == "" {
		return s
	}
	for _, r := range s {
		if isCSVDangerousLeader(r) {
			return "'" + s
		}
		break
	}
	trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
	for _, r := range trimmed {
		if isCSVDangerousLeader(r) {
			return "'" + s
		}
		break
	}
	return s
}

// ExportTasksCSV 导出任务列表为带 UTF-8 BOM 的 CSV（兼容 Excel 直接打开，防公式注入，上限 10,000 行）
func ExportTasksCSV(tasks []store.DownloadTask) ([]byte, error) {
	if len(tasks) > MaxCSVExportRows {
		tasks = tasks[:MaxCSVExportRows]
	}
	var buf bytes.Buffer
	// UTF-8 BOM
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"任务ID", "文档NID", "文档名称", "格式", "文件名", "状态", "进度(%)", "已下载字节", "总字节", "错误码", "校验状态", "SHA256", "保存路径", "更新时间"})
	for _, t := range tasks {
		_ = w.Write([]string{
			sanitizeCSVCell(t.ID),
			sanitizeCSVCell(t.DocNID),
			sanitizeCSVCell(t.DocName),
			sanitizeCSVCell(t.DocType),
			sanitizeCSVCell(t.FileName),
			TaskStatus(t.Status).String(),
			fmt.Sprintf("%.1f", t.Progress),
			strconv.FormatInt(t.DownloadedBytes, 10),
			strconv.FormatInt(t.TotalBytes, 10),
			sanitizeCSVCell(t.ErrorCode),
			sanitizeCSVCell(t.VerifyStatus),
			sanitizeCSVCell(t.SHA256),
			sanitizeCSVCell(t.SavePath),
			t.UpdatedAt.Format("2006-01-02 15:04:05"),
		})
	}
	w.Flush()
	return buf.Bytes(), w.Error()
}
