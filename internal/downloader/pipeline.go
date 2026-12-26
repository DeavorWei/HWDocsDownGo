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

	"hwdocsdown/internal/store"
)

var (
	rePartNoSW   = regexp.MustCompile(`(?i)^H\d+$`)
	rePartNoPGP  = regexp.MustCompile(`(?i)^Hp\d+$`)
	rePartNoCMS  = regexp.MustCompile(`(?i)^Hc\d+$`)
)

// ClassifyDownloadSource 根据 partNo 与 URL 归类下载源（对齐 ICSLite DownloadSingleUtils）
func ClassifyDownloadSource(rawURL, partNo string) string {
	u, _ := url.Parse(strings.TrimSpace(rawURL))
	if partNo == "" && u != nil {
		partNo = strings.TrimSpace(u.Query().Get("partNo"))
	}
	p := strings.TrimSpace(partNo)
	host := ""
	if u != nil {
		host = strings.ToLower(u.Hostname())
	}

	switch {
	case strings.EqualFold(p, "x001") || rePartNoPGP.MatchString(p):
		return "pgp_sig"
	case strings.EqualFold(p, "x002") || rePartNoCMS.MatchString(p):
		return "cms_sig"
	case host == "download.houp.huawei.com" || host == "houp.huawei.com" || host == "s.houp.huawei.com":
		return "houp"
	case p == "3001" || rePartNoSW.MatchString(p):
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

// ExtractZipSafe 解压 ZIP/HDX/HWICS 前执行 4 倍磁盘空间预检与严格防 ZipSlip 路径校验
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
	}

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("打开压缩包失败: %w", err)
	}
	defer zr.Close()

	cleanTarget := filepath.Clean(targetDir)
	maxTotalBytes := fi.Size() * 20
	if maxTotalBytes < 512*1024*1024 {
		maxTotalBytes = 512 * 1024 * 1024
	}
	var extractedBytes int64
	for _, f := range zr.File {
		// 拒绝软链接条目
		if f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		destPath := filepath.Join(cleanTarget, filepath.FromSlash(f.Name))
		rel, rErr := filepath.Rel(cleanTarget, destPath)
		if rErr != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			return fmt.Errorf("检测到 ZipSlip 非法路径条目: %s", f.Name)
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
		remaining := maxTotalBytes - extractedBytes
		if remaining < 0 {
			return fmt.Errorf("解压体积超出安全上限（防 ZipBomb）: %d 字节", maxTotalBytes)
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
		n, copyErr := io.Copy(out, io.LimitReader(rc, remaining+1))
		closeOutErr := out.Close()
		_ = rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeOutErr != nil {
			return closeOutErr
		}
		extractedBytes += n
		if extractedBytes > maxTotalBytes {
			_ = os.Remove(destPath)
			return fmt.Errorf("解压体积超出安全上限（防 ZipBomb）: %d 字节", maxTotalBytes)
		}
	}
	return nil
}

func sanitizeCSVCell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	default:
		return s
	}
}

// ExportTasksCSV 导出任务列表为带 UTF-8 BOM 的 CSV（兼容 Excel 直接打开，防公式注入）
func ExportTasksCSV(tasks []store.DownloadTask) ([]byte, error) {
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
