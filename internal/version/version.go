package version

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	reRCL        = regexp.MustCompile(`^(?i)R[a-zA-Z0-9]{3}C[a-zA-Z0-9]{2}L[a-zA-Z0-9]{5}.*$`)
	reVRC        = regexp.MustCompile(`^(?i)V[0-9]{3}R[0-9]{3}(C[0-9]{2}(&C[0-9]{2})*.*|[0-9a-bd-zA-BD-Z].*)?$`)
	reVRCC       = regexp.MustCompile(`^C\d{2}(&C\d{2})*$`)
	reDOT        = regexp.MustCompile(`^(?i)\d{1,4}\.\d{1,4}(\.[a-zA-Z0-9-]{1,14})?(\.[a-zA-Z0-9]{1,8})?$`)
	reLibDraft   = regexp.MustCompile(`^Draft [A-Z]$`)
	reLibDigital = regexp.MustCompile(`^([0-9][1-9]|[1-9][0-9])$`)
	// 对齐 ICSLite HdxLibUpgradeUtils.LIB_NAME_CONTAIN_GPI_PATTERN = Pattern.compile("(?=(GPI))", CASE_INSENSITIVE)
	reGPI = regexp.MustCompile(`(?i)GPI`)

	// 用于从文档标题中提取与剥离版本号
	reExtractVRC = regexp.MustCompile(`(?i)V\d{3}R\d{3}(?:C\d{2}(?:&C\d{2})*|[,&\s]*[CB]\d+)*(?:SP[HC]\d+)?`)
	reExtractRCL = regexp.MustCompile(`(?i)R[a-zA-Z0-9]{3}C[a-zA-Z0-9]{2}L[a-zA-Z0-9]{5}`)
	reExtractDOT = regexp.MustCompile(`(?i)\b\d{1,4}\.\d{1,4}(?:\.\d{1,4}|[A-Za-z]+\d*){0,2}\b`)

	reStripDocTypeParen = regexp.MustCompile(`(?i)\s*[\(（](?:hdx|chm|pdf|zip|多媒体)[\)）]`)
	reStripVersionTag   = regexp.MustCompile(`(?i)\s*(?:V\d{3}R\d{3}(?:C\d{2}(?:&C\d{2})*|[,&\s]*[CB]\d+)*(?:SP[HC]\d+)?|R[a-zA-Z0-9]{3}C[a-zA-Z0-9]{2}L[a-zA-Z0-9]{5})`)
	reStripDotVersion   = regexp.MustCompile(`(?i)\s+\d{1,4}\.\d{1,4}(?:\.[a-zA-Z0-9-]{1,14})?(?:\.[a-zA-Z0-9]{1,8})?(?:\s|$)`)
	reStripTrailingRev  = regexp.MustCompile(`\s+(?:Draft\s+[A-Z]|\d{2})$`)
)

// AutoUpdateLevel 对应 ICSLite HdxAutoUpdate 枚举（严格对齐 HdxAutoUpdate.java:11-14）
type AutoUpdateLevel struct {
	Level     string
	Weight    int
	VRCOffset int
	RCLOffset int
}

var (
	AutoUpdate0   = AutoUpdateLevel{Level: "0", Weight: 0, VRCOffset: -1, RCLOffset: -1}
	AutoUpdate1   = AutoUpdateLevel{Level: "1", Weight: 1, VRCOffset: -1, RCLOffset: -1}
	AutoUpdateV   = AutoUpdateLevel{Level: "V", Weight: 2, VRCOffset: 0, RCLOffset: -1}
	AutoUpdateR   = AutoUpdateLevel{Level: "R", Weight: 3, VRCOffset: 4, RCLOffset: 0}
	AutoUpdateC   = AutoUpdateLevel{Level: "C", Weight: 4, VRCOffset: 8, RCLOffset: 4}
	AutoUpdateL   = AutoUpdateLevel{Level: "L", Weight: 5, VRCOffset: -1, RCLOffset: 7}
	AutoUpdateP   = AutoUpdateLevel{Level: "P", Weight: 6, VRCOffset: -1, RCLOffset: -1}
	AutoUpdateALL = AutoUpdateLevel{Level: "ALL", Weight: 7, VRCOffset: -1, RCLOffset: -1}
)

// ParseAutoUpdateLevel 解析自动升级级别字符串
func ParseAutoUpdateLevel(level string) (AutoUpdateLevel, error) {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "0":
		return AutoUpdate0, nil
	case "1":
		return AutoUpdate1, nil
	case "V":
		return AutoUpdateV, nil
	case "R":
		return AutoUpdateR, nil
	case "C":
		return AutoUpdateC, nil
	case "L":
		return AutoUpdateL, nil
	case "P":
		return AutoUpdateP, nil
	case "ALL":
		return AutoUpdateALL, nil
	default:
		return AutoUpdateLevel{}, fmt.Errorf("unknown autoUpdate level: %s", level)
	}
}

func maxWeightAutoUpdate(a, b AutoUpdateLevel) AutoUpdateLevel {
	if a.Weight >= b.Weight {
		return a
	}
	return b
}

// DocVersionInfo 参与三级复合比较与升级判定的文档版本元数据
type DocVersionInfo struct {
	Format           string // HDX | HWICS（空值默认按 HDX 处理）
	LibName          string
	LibID            string
	ProductName      string
	ProductVersion   string
	ProductVersionID string
	LibVersion       string
	Lang             string
	IssueDate        string
	PublishTime      string
	AutoUpdateFromMe string
	AutoUpdateToMe   string
	UpgradeType      string // HWICS 升级类型：0=禁止升级, 1=普通升级, 2=终态/里程碑包(截断), 3=全量升级
	DownloadURL      string
}

// IsVRC 判断是否为 VRC 版本号（如 V300R025C00、V200R021C00&C10、V200R005SPH019）
func IsVRC(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && reVRC.MatchString(s)
}

// IsRCL 判断是否为 RCL 版本号（运营商常用）
func IsRCL(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && reRCL.MatchString(s)
}

// IsDOT 判断是否为点分版本号（如 24.0.0、10.1.0SPC100）
func IsDOT(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && reDOT.MatchString(s)
}

// IsLibVersion 判断是否为合法文档库修订号（Draft A-Z 或 01-99）
func IsLibVersion(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	return reLibDraft.MatchString(s) || reLibDigital.MatchString(s)
}

// NormalizeVRC 归一化 VRC 版本号（对齐 ICSLite CommonLibUpgradeUtils.getRealVrcVersion）
func NormalizeVRC(ver string) string {
	ver = strings.TrimSpace(ver)
	if !IsVRC(ver) {
		return ""
	}
	upper := strings.ToUpper(ver)
	if len(upper) == 8 {
		return upper + "C00"
	}
	if strings.Contains(upper, "&") {
		return resolveOverlayVRC(upper)
	}
	if len(upper) < 11 {
		return upper[:8] + "C00" + upper[8:]
	}
	cVer := strings.TrimSpace(upper[8:11])
	if !reVRCC.MatchString(cVer) {
		return upper[:8] + "C00" + upper[8:]
	}
	return upper
}

func resolveOverlayVRC(upper string) string {
	sub := upper[8:]
	finalC := "C00"
	for idx := 3; idx <= len(sub); idx += 4 {
		chunk := strings.TrimSpace(sub[:idx])
		if !reVRCC.MatchString(chunk) {
			pos := 0
			if idx > 3 {
				pos = idx - 4
			}
			return upper[:8] + finalC + upper[8+pos:]
		}
		curC := chunk[len(chunk)-3:]
		finalC = maxVersionC(finalC, curC)
	}
	return upper[:8] + finalC
}

func maxVersionC(a, b string) string {
	for i := 1; i < 3; i++ {
		if b[i] > a[i] {
			return b
		}
		if b[i] < a[i] {
			return a
		}
	}
	return a
}

// PureVRC 返回归一化后的 11 位 VRC 主干（VxxxRxxxCxx）
func PureVRC(ver string) string {
	norm := NormalizeVRC(ver)
	if len(norm) < 11 {
		return ""
	}
	return norm[:11]
}

// CustomInfoFromRCL 提取 RCL 版本第 8~11 位客户定制码
func CustomInfoFromRCL(ver string) string {
	ver = strings.TrimSpace(ver)
	if !IsRCL(ver) || len(ver) < 11 {
		return ""
	}
	return ver[8:11]
}

// PureRCL 剥离客户定制码后拼接为 10 位纯 RCL 版本
func PureRCL(ver string) string {
	ver = strings.TrimSpace(ver)
	if !IsRCL(ver) || len(ver) < 13 {
		return ""
	}
	return ver[:8] + ver[11:13]
}

func commonCompareVersion(a, b string, maxOffset, compareLen int) (int, error) {
	if len(a) < compareLen || len(b) < compareLen {
		return 0, fmt.Errorf("version length shorter than %d: %s vs %s", compareLen, a, b)
	}
	for i := 0; i < compareLen; i++ {
		if maxOffset >= 0 && i <= maxOffset && a[i] != b[i] {
			return 0, fmt.Errorf("higher version segment differs within maxOffset=%d: %s vs %s", maxOffset, a, b)
		}
		if a[i] != b[i] {
			return int(a[i]) - int(b[i]), nil
		}
	}
	return 0, nil
}

// CompareVRC 比较两个 VRC 版本（a < b 返回负数，a == b 返回 0，a > b 返回正数）
func CompareVRC(a, b string, maxOffset int) (int, error) {
	if !IsVRC(a) || !IsVRC(b) {
		return 0, fmt.Errorf("invalid VRC version: %s vs %s", a, b)
	}
	normA := NormalizeVRC(a)
	normB := NormalizeVRC(b)
	if normA == "" || normB == "" {
		return 0, fmt.Errorf("failed to normalize VRC version: %s vs %s", a, b)
	}
	return commonCompareVersion(normA, normB, maxOffset, 11)
}

// CompareRCL 比较两个 RCL 版本（先校验客户定制码一致）
func CompareRCL(a, b string, maxOffset int) (int, error) {
	if !IsRCL(a) || !IsRCL(b) {
		return 0, fmt.Errorf("invalid RCL version: %s vs %s", a, b)
	}
	if CustomInfoFromRCL(a) != CustomInfoFromRCL(b) {
		return 0, fmt.Errorf("RCL customerInfos mismatch: %s vs %s", a, b)
	}
	pureA := strings.ToUpper(PureRCL(a))
	pureB := strings.ToUpper(PureRCL(b))
	return commonCompareVersion(pureA, pureB, maxOffset, 10)
}

// GetDotPureVersion 将点分版本归一化为 3 段格式
func GetDotPureVersion(ver string) string {
	ver = strings.TrimSpace(ver)
	if !IsDOT(ver) {
		return ""
	}
	dotCount := 0
	for i := 0; i < len(ver); i++ {
		if ver[i] == '.' {
			dotCount++
		}
		if dotCount == 2 && ver[i] == '-' {
			return ver[:i]
		}
		if dotCount == 3 {
			return ver[:i]
		}
	}
	if dotCount == 1 {
		return ver + ".0"
	}
	return ver
}

// CompareDOT 比较两个点分版本
func CompareDOT(a, b string) (int, error) {
	if !IsDOT(a) || !IsDOT(b) {
		return 0, fmt.Errorf("invalid DOT version: %s vs %s", a, b)
	}
	partsA := strings.Split(GetDotPureVersion(a), ".")
	partsB := strings.Split(GetDotPureVersion(b), ".")
	if len(partsA) < 3 || len(partsB) < 3 {
		return 0, fmt.Errorf("unexpected DOT parts: %s vs %s", a, b)
	}
	for i := 0; i < 2; i++ {
		na, errA := strconv.Atoi(partsA[i])
		nb, errB := strconv.Atoi(partsB[i])
		if errA != nil || errB != nil {
			return 0, fmt.Errorf("invalid DOT numeric segment: %s vs %s", a, b)
		}
		if na != nb {
			if na > nb {
				return 1, nil
			}
			return -1, nil
		}
	}
	return compareDotThirdSegment(partsA[2], partsB[2]), nil
}

func compareDotThirdSegment(a, b string) int {
	ua := strings.ToUpper(a)
	ub := strings.ToUpper(b)
	ia, ib := 0, 0
	for ia < len(ua) && ib < len(ub) {
		ca := rune(ua[ia])
		cb := rune(ub[ib])
		aDigit := unicode.IsDigit(ca)
		bDigit := unicode.IsDigit(cb)
		if (aDigit && unicode.IsLetter(cb)) || (unicode.IsLetter(ca) && bDigit) {
			return 0
		}
		if unicode.IsLetter(ca) {
			if ca != cb {
				return 0
			}
			ia++
			ib++
			continue
		}
		if aDigit && bDigit {
			na, lenA := readSeqInt(ua, ia)
			nb, lenB := readSeqInt(ub, ib)
			if na != nb {
				if na > nb {
					return 1
				}
				return -1
			}
			ia += lenA
			ib += lenB
			continue
		}
		ia++
		ib++
	}
	return 0
}

func readSeqInt(s string, start int) (int, int) {
	num := 0
	n := 0
	for start+n < len(s) && unicode.IsDigit(rune(s[start+n])) {
		num = num*10 + int(s[start+n]-'0')
		n++
	}
	return num, n
}

// CompareLibVersion 比较文档库修订号（Draft A-Z 与 01-99；空值视为 Draft A；数字版严格大于 Draft 版）
func CompareLibVersion(a, b string) (int, error) {
	va := strings.TrimSpace(a)
	vb := strings.TrimSpace(b)
	if va == "" {
		va = "Draft A"
	}
	if vb == "" {
		vb = "Draft A"
	}
	if !IsLibVersion(va) || !IsLibVersion(vb) {
		return 0, fmt.Errorf("invalid lib version: %s vs %s", va, vb)
	}
	aDraft := reLibDraft.MatchString(va)
	bDraft := reLibDraft.MatchString(vb)
	if aDraft && bDraft {
		return int(va[6]) - int(vb[6]), nil
	}
	if !aDraft && !bDraft {
		na, _ := strconv.Atoi(va)
		nb, _ := strconv.Atoi(vb)
		return na - nb, nil
	}
	if aDraft {
		return -1, nil
	}
	return 1, nil
}

// CompareProductVersion 自动按 VRC / RCL / DOT 分派比较两个产品版本号
func CompareProductVersion(a, b string) (int, error) {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	switch {
	case IsVRC(a) && IsVRC(b):
		return CompareVRC(a, b, -1)
	case IsRCL(a) && IsRCL(b):
		return CompareRCL(a, b, -1)
	case IsDOT(a) && IsDOT(b):
		return CompareDOT(a, b)
	default:
		return 0, fmt.Errorf("product versions not in matching VRC/RCL/DOT format: %s vs %s", a, b)
	}
}

// ExtractProductVersion 从文档标题或版本字符串中提取纯 VRC/RCL/DOT 版本号
func ExtractProductVersion(name string) string {
	if m := reExtractVRC.FindString(name); m != "" {
		return strings.TrimSpace(m)
	}
	if m := reExtractRCL.FindString(name); m != "" {
		return strings.TrimSpace(m)
	}
	if m := reExtractDOT.FindString(name); m != "" {
		return strings.TrimSpace(m)
	}
	return ""
}

// NormalizeProductVersion 从 versionName 和 docName 中提取标准化纯版本号
func NormalizeProductVersion(versionName, docName string) string {
	v := strings.TrimSpace(versionName)
	if v != "" {
		if IsVRC(v) || IsRCL(v) || IsDOT(v) {
			return v
		}
		if ext := ExtractProductVersion(v); ext != "" {
			return ext
		}
	}
	if ext := ExtractProductVersion(docName); ext != "" {
		return ext
	}
	return v
}

// StripVersionAndFormat 计算文档同系列分组基准键（剥离格式括号、VRC/RCL/DOT 版本号与末尾修订号）
func StripVersionAndFormat(name, docType string) string {
	clean := reStripDocTypeParen.ReplaceAllString(name, "")
	clean = reStripVersionTag.ReplaceAllString(clean, "")
	clean = reStripDotVersion.ReplaceAllString(clean, " ")
	clean = strings.Join(strings.Fields(clean), " ")
	clean = reStripTrailingRev.ReplaceAllString(clean, "")
	return strings.TrimSpace(clean) + "::" + docType
}

// CompareTimeString 比较时间/日期字符串（支持 YYYY-MM-DD 与 YYYY-MM-DD HH:MM:SS 及 RFC3339）
func CompareTimeString(a, b string) int {
	return compareTimeString(a, b)
}

func compareTimeString(a, b string) int {
	ta, okA := parseFlexTime(a)
	tb, okB := parseFlexTime(b)
	if okA && okB {
		if ta.Equal(tb) {
			return 0
		}
		if ta.After(tb) {
			return 1
		}
		return -1
	}
	return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
}

func parseFlexTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006/01/02 15:04:05",
		"2006-01-02",
		"2006/01/02",
		"2006-1-2",
		"2006/1/2",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// CompareDocVersion 对文档执行三级复合比较：ProductVersion -> LibVersion -> IssueDate/PublishTime
// 返回 >0 表示 a 更新，<0 表示 b 更新，0 表示相同
func CompareDocVersion(a, b DocVersionInfo) int {
	if a.ProductVersion != "" && b.ProductVersion != "" {
		if cmp, err := CompareProductVersion(a.ProductVersion, b.ProductVersion); err == nil && cmp != 0 {
			return cmp
		}
	}
	if a.LibVersion != "" || b.LibVersion != "" {
		if cmp, err := CompareLibVersion(a.LibVersion, b.LibVersion); err == nil && cmp != 0 {
			return cmp
		}
	}
	dateA := a.IssueDate
	if dateA == "" {
		dateA = a.PublishTime
	}
	dateB := b.IssueDate
	if dateB == "" {
		dateB = b.PublishTime
	}
	return compareTimeString(dateA, dateB)
}

// compareSPC 对齐 HdxLibUpgradeUtils.compareSpcVersion：在原始 version 上定位 SPC 索引，再归一化 VRC 比对主干
func compareSPC(localVer, onlineVer string) (int, error) {
	lv := strings.TrimSpace(localVer)
	ov := strings.TrimSpace(onlineVer)
	if lv == "" || ov == "" {
		return 0, fmt.Errorf("empty version for SPC comparison")
	}
	spcIdx := strings.Index(strings.ToUpper(lv), "SPC")
	if spcIdx == -1 {
		spcIdx = len(lv)
	}
	normA, normB := lv, ov
	if IsVRC(lv) && IsVRC(ov) {
		normA = NormalizeVRC(lv)
		normB = NormalizeVRC(ov)
	}
	limit := spcIdx
	if len(normA) < limit {
		limit = len(normA)
	}
	if len(normB) < limit {
		limit = len(normB)
	}
	if limit == 0 {
		return 0, fmt.Errorf("empty normalized version before SPC: %s vs %s", localVer, onlineVer)
	}
	for i := 0; i < limit; i++ {
		if normA[i] != normB[i] {
			return 0, fmt.Errorf("main version before SPC differs: %s vs %s", localVer, onlineVer)
		}
	}
	return 0, nil
}

func normalizeDocFormat(f string) string {
	u := strings.ToUpper(strings.TrimSpace(f))
	if u == "HWICS" || u == "ICS" {
		return "HWICS"
	}
	return "HDX"
}

// CanAutoUpgrade 判断 online 是否是 local 的合规 HDX 自动升级目标（严格对齐 ICSLite HdxLibUpgradeUtils）
func CanAutoUpgrade(local, online DocVersionInfo) (bool, error) {
	// 0. 同格式校验（HDX 与 HWICS 不得跨格式互升）
	if normalizeDocFormat(local.Format) != normalizeDocFormat(online.Format) {
		return false, fmt.Errorf("format family mismatch: %q vs %q", local.Format, online.Format)
	}

	// 1. GPI 定制文档隔离校验（大小写不敏感匹配任意 GPI）
	if reGPI.MatchString(local.LibName) != reGPI.MatchString(online.LibName) {
		return false, fmt.Errorf("GPI customization mismatch: %q vs %q", local.LibName, online.LibName)
	}

	// 2. 拒绝空白或 "0" 的 autoUpdate 策略（绝不静默回退为 ALL）
	fromMe := strings.ToUpper(strings.TrimSpace(local.AutoUpdateFromMe))
	toMe := strings.ToUpper(strings.TrimSpace(online.AutoUpdateToMe))
	if fromMe == "" || toMe == "" || fromMe == "0" || toMe == "0" {
		return false, fmt.Errorf("autoUpdate disabled or missing: fromMe=%q toMe=%q", fromMe, toMe)
	}

	// 3. 对齐 HdxLibUpgradeUtils.prodVerOneIsAllButOtherNot：仅当本地为 ALL 而在线不是 ALL 时拒绝（允许本地非 ALL 升往在线 ALL）
	if fromMe == "ALL" && toMe != "ALL" {
		return false, fmt.Errorf("autoUpdate ALL mismatch: fromMe=%s toMe=%s", fromMe, toMe)
	}

	var prodCmp int
	if fromMe == "ALL" && toMe == "ALL" {
		// 对齐 HdxLibUpgradeUtils.java:105：双方均为 ALL 时返回 prodCmp = 0，由同 LibID + 更高 LibVersion 判定
		prodCmp = 0
	} else if fromMe == "1" && toMe == "1" {
		if _, err := compareSPC(local.ProductVersion, online.ProductVersion); err != nil {
			return false, err
		}
		prodCmp = 0
	} else {
		lvLocal, err := ParseAutoUpdateLevel(fromMe)
		if err != nil {
			return false, err
		}
		lvOnline, err := ParseAutoUpdateLevel(toMe)
		if err != nil {
			return false, err
		}
		maxLv := maxWeightAutoUpdate(lvLocal, lvOnline)
		switch {
		case IsVRC(local.ProductVersion) && IsVRC(online.ProductVersion):
			c, err := CompareVRC(local.ProductVersion, online.ProductVersion, maxLv.VRCOffset)
			if err != nil {
				return false, err
			}
			prodCmp = c
		case IsRCL(local.ProductVersion) && IsRCL(online.ProductVersion):
			c, err := CompareRCL(local.ProductVersion, online.ProductVersion, maxLv.RCLOffset)
			if err != nil {
				return false, err
			}
			prodCmp = c
		case IsDOT(local.ProductVersion) && IsDOT(online.ProductVersion):
			c, err := CompareDOT(local.ProductVersion, online.ProductVersion)
			if err != nil {
				return false, err
			}
			prodCmp = c
		default:
			return false, fmt.Errorf("incompatible product versions: %s vs %s", local.ProductVersion, online.ProductVersion)
		}
	}

	if prodCmp < 0 {
		return true, nil
	}
	if prodCmp == 0 {
		// 严格要求 LibID 一致（若任一方带 LibID 则必须相等），且不以 IssueDate 覆盖相等的合法 LibVersion
		localID := strings.TrimSpace(local.LibID)
		onlineID := strings.TrimSpace(online.LibID)
		if (localID != "" || onlineID != "") && localID != onlineID {
			return false, nil
		}
		libCmp, err := CompareLibVersion(local.LibVersion, online.LibVersion)
		if err != nil {
			return false, err
		}
		return libCmp < 0, nil
	}
	return false, nil
}

func hwicsVersionFamily(prodVer string) string {
	v := strings.TrimSpace(prodVer)
	if v == "" {
		return ""
	}
	switch {
	case IsVRC(v):
		return "VRC"
	case IsDOT(v):
		return "DOT"
	default:
		return "OTHER"
	}
}

func compareLibVersionAndDate(a, b DocVersionInfo) int {
	if a.LibVersion != "" || b.LibVersion != "" {
		if cmp, err := CompareLibVersion(a.LibVersion, b.LibVersion); err == nil && cmp != 0 {
			return cmp
		}
	}
	dateA := a.IssueDate
	if dateA == "" {
		dateA = a.PublishTime
	}
	dateB := b.IssueDate
	if dateB == "" {
		dateB = b.PublishTime
	}
	return compareTimeString(dateA, dateB)
}

// CanHWICSUpgrade 判断 online 是否是 local 的合规 HWICS 升级目标
// 严格对齐 SeriesLibUtils.serialIcsString、LocalIcsLibFilter、OnlineHwicsNoUpgradeAttributeFilter 与 OnlineQueryConverter
func CanHWICSUpgrade(local, online DocVersionInfo) (bool, error) {
	if normalizeDocFormat(local.Format) != "HWICS" || normalizeDocFormat(online.Format) != "HWICS" {
		return false, fmt.Errorf("not HWICS format pair: %q vs %q", local.Format, online.Format)
	}
	// 本地 UpgradeType == "0"（禁升）或 "2"（已达终态里程碑，LocalIcsLibFilter.addVersionList 排除）不可再升级
	localUT := strings.TrimSpace(local.UpgradeType)
	if localUT == "0" || localUT == "2" {
		return false, fmt.Errorf("local HWICS upgradeType=%s disables auto-upgrade", localUT)
	}
	// 在线 UpgradeType 空白按 OnlineQueryConverter 映射为 "1"；"0" 与 "3" 按 OnlineHwicsNoUpgradeAttributeFilter 拒绝
	onlineUT := strings.TrimSpace(online.UpgradeType)
	if onlineUT == "" {
		onlineUT = "1"
	}
	if onlineUT == "0" || onlineUT == "3" {
		return false, fmt.Errorf("online HWICS upgradeType=%s cannot be auto-upgraded", onlineUT)
	}
	// 校验本地与在线 LibVersion 合法性（对齐 SeriesLibUtils.serialIcsString）
	if strings.TrimSpace(local.LibVersion) != "" && !IsLibVersion(local.LibVersion) {
		return false, fmt.Errorf("invalid HWICS local libVersion: %q", local.LibVersion)
	}
	if strings.TrimSpace(online.LibVersion) != "" && !IsLibVersion(online.LibVersion) {
		return false, fmt.Errorf("invalid HWICS online libVersion: %q", online.LibVersion)
	}
	// 同系列校验（对齐 SeriesLibUtils.fetchGroupKey：ProductName + LibID/LibName + Lang）
	localProd := strings.TrimSpace(local.ProductName)
	onlineProd := strings.TrimSpace(online.ProductName)
	if (localProd != "" || onlineProd != "") && !strings.EqualFold(localProd, onlineProd) {
		return false, nil
	}
	localID := strings.TrimSpace(local.LibID)
	onlineID := strings.TrimSpace(online.LibID)
	if localID != "" || onlineID != "" {
		if localID != onlineID {
			return false, nil
		}
	} else if !strings.EqualFold(strings.TrimSpace(local.LibName), strings.TrimSpace(online.LibName)) {
		return false, nil
	}
	localLang := strings.TrimSpace(local.Lang)
	onlineLang := strings.TrimSpace(online.Lang)
	if (localLang != "" || onlineLang != "") && !strings.EqualFold(localLang, onlineLang) {
		return false, nil
	}

	// 版本族必须非空且一致（VRC / DOT / OTHER，对齐 VersionUtils.isOtherIcsVersion 拒绝空白版本号）
	localFam := hwicsVersionFamily(local.ProductVersion)
	onlineFam := hwicsVersionFamily(online.ProductVersion)
	if localFam == "" || onlineFam == "" {
		return false, fmt.Errorf("empty HWICS productVersion: local=%q online=%q", local.ProductVersion, online.ProductVersion)
	}
	if localFam != onlineFam {
		return false, fmt.Errorf("HWICS productVersion family mismatch: %s(%s) vs %s(%s)", local.ProductVersion, localFam, online.ProductVersion, onlineFam)
	}
	if localFam == "OTHER" {
		return compareLibVersionAndDate(online, local) > 0, nil
	}
	return CompareDocVersion(online, local) > 0, nil
}

// SelectBestUpgradeCandidate 从候选列表中按 HDX/HWICS 规则筛选最优升级目标：
// - HDX ALL/ALL：仅由 CanAutoUpgrade 过滤并按 CompareLibVersion 选优（对齐 OnlineHdxVersionCompareFilter/HdxLibUpgradeUtils）；
// - HDX 其余模式：选择所有通过 CanAutoUpgrade 且严格更新的候选中版本最高者；
// - HWICS：按版本升序排列所有通过 CanHWICSUpgrade 的候选，遇到 UpgradeType=="2"（终态里程碑包）时截断，否则取最高者。
func SelectBestUpgradeCandidate(local DocVersionInfo, candidates []DocVersionInfo) (*DocVersionInfo, bool) {
	isHWICS := normalizeDocFormat(local.Format) == "HWICS"
	isHDXAllMode := !isHWICS && strings.EqualFold(strings.TrimSpace(local.AutoUpdateFromMe), "ALL")

	var eligible []DocVersionInfo
	for _, cand := range candidates {
		var ok bool
		if isHWICS {
			ok, _ = CanHWICSUpgrade(local, cand)
		} else if isHDXAllMode {
			ok, _ = CanAutoUpgrade(local, cand)
		} else {
			if okUp, _ := CanAutoUpgrade(local, cand); okUp && CompareDocVersion(cand, local) > 0 {
				ok = true
			}
		}
		if ok {
			eligible = append(eligible, cand)
		}
	}
	if len(eligible) == 0 {
		return nil, false
	}

	if isHDXAllMode {
		sort.SliceStable(eligible, func(i, j int) bool {
			if cmp, err := CompareLibVersion(eligible[i].LibVersion, eligible[j].LibVersion); err == nil && cmp != 0 {
				return cmp < 0
			}
			return CompareDocVersion(eligible[i], eligible[j]) < 0
		})
	} else if isHWICS && hwicsVersionFamily(local.ProductVersion) == "OTHER" {
		sort.SliceStable(eligible, func(i, j int) bool {
			return compareLibVersionAndDate(eligible[i], eligible[j]) < 0
		})
	} else {
		sort.SliceStable(eligible, func(i, j int) bool {
			return CompareDocVersion(eligible[i], eligible[j]) < 0
		})
	}

	if isHWICS {
		// 对齐 HWICS 终态包（upgradeType == "2"）截断语义：不可跳过终态包直接升往更高版本
		for i := range eligible {
			if strings.TrimSpace(eligible[i].UpgradeType) == "2" {
				best := eligible[i]
				return &best, true
			}
		}
	}
	best := eligible[len(eligible)-1]
	return &best, true
}
