package version

import "testing"

func TestNormalizeAndCompareVRC(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"V300R024", "V300R024C00"},
		{"V200R021C00&C10", "V200R021C10"},
		{"V200R021C20&C10", "V200R021C20"},
		{"V200R005SPH019", "V200R005C00SPH019"},
		{"v300r025c00spc100", "V300R025C00SPC100"},
	}
	for _, tc := range cases {
		got := NormalizeVRC(tc.in)
		if got != tc.want {
			t.Errorf("NormalizeVRC(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	cmp, err := CompareVRC("V300R024C00", "V300R025C00", -1)
	if err != nil || cmp >= 0 {
		t.Fatalf("expected V300R024C00 < V300R025C00, got cmp=%d err=%v", cmp, err)
	}

	cmp, err = CompareVRC("V200R021C00&C10", "V200R021C10", -1)
	if err != nil || cmp != 0 {
		t.Fatalf("expected overlay version equal to C10, got cmp=%d err=%v", cmp, err)
	}

	// 验证对齐 HdxAutoUpdate.java:11-14 的偏移量：V(0,-1), R(4,0), C(8,4), L(-1,7)
	// AutoUpdateR (vrcOffset=4): 允许 R 段变化 (index 5..7)，但拦截 V 段变化 (index 1..3)
	if cmp, err := CompareVRC("V300R024C00", "V300R025C00", AutoUpdateR.VRCOffset); err != nil || cmp >= 0 {
		t.Fatalf("AutoUpdateR must allow R-level bump (V300R024 -> V300R025), got cmp=%d err=%v", cmp, err)
	}
	if _, err := CompareVRC("V200R024C00", "V300R024C00", AutoUpdateR.VRCOffset); err == nil {
		t.Fatalf("AutoUpdateR must reject V-level bump (V200 -> V300)")
	}
	// AutoUpdateC (vrcOffset=8): 允许 C 段变化 (index 9..10)，但拦截 R 段变化 (index 5..7)
	if cmp, err := CompareVRC("V300R024C00", "V300R024C10", AutoUpdateC.VRCOffset); err != nil || cmp >= 0 {
		t.Fatalf("AutoUpdateC must allow C-level bump (C00 -> C10), got cmp=%d err=%v", cmp, err)
	}
	if _, err := CompareVRC("V300R024C00", "V300R025C00", AutoUpdateC.VRCOffset); err == nil {
		t.Fatalf("AutoUpdateC must reject R-level bump (R024 -> R025)")
	}
	// AutoUpdateV (vrcOffset=0): 允许 V/R/C 变化
	if cmp, err := CompareVRC("V200R024C00", "V300R025C00", AutoUpdateV.VRCOffset); err != nil || cmp >= 0 {
		t.Fatalf("AutoUpdateV must allow V-level bump, got cmp=%d err=%v", cmp, err)
	}
}

func TestCompareRCL(t *testing.T) {
	a := "R001C10L00101"
	b := "R001C10L00102"
	cmp, err := CompareRCL(a, b, -1)
	if err != nil || cmp >= 0 {
		t.Fatalf("expected %s < %s, got cmp=%d err=%v", a, b, cmp, err)
	}
	// AutoUpdateL (rclOffset=7): 允许 L 后两位变化 (index 8..9)，拦截 C 段变化 (index 5..6)
	if cmp, err := CompareRCL("R001C10L00101", "R001C10L00102", AutoUpdateL.RCLOffset); err != nil || cmp >= 0 {
		t.Fatalf("AutoUpdateL must allow L-level bump, got cmp=%d err=%v", cmp, err)
	}
	if _, err := CompareRCL("R001C10L00101", "R001C20L00101", AutoUpdateL.RCLOffset); err == nil {
		t.Fatalf("AutoUpdateL must reject C-level bump")
	}

	// 客户定制码不一致必须报错
	if _, err := CompareRCL("R001C10L00101", "R001C10L99902", -1); err == nil {
		t.Fatalf("expected customerInfos mismatch error")
	}
}

func TestCompareDOT(t *testing.T) {
	cmp, err := CompareDOT("24.0", "24.0.1")
	if err != nil || cmp >= 0 {
		t.Fatalf("expected 24.0 < 24.0.1, got cmp=%d err=%v", cmp, err)
	}
	cmp, err = CompareDOT("10.1.0SPC90", "10.1.0SPC100")
	if err != nil || cmp >= 0 {
		t.Fatalf("expected 10.1.0SPC90 < 10.1.0SPC100, got cmp=%d err=%v", cmp, err)
	}
	// 前导零不等长数字后继续比较后缀（如 01SPC2 vs 1SPC10）
	cmp, err = CompareDOT("10.1.01SPC2", "10.1.1SPC10")
	if err != nil || cmp >= 0 {
		t.Fatalf("expected 10.1.01SPC2 < 10.1.1SPC10, got cmp=%d err=%v", cmp, err)
	}
}

func TestCompareLibVersion(t *testing.T) {
	cmp, err := CompareLibVersion("", "Draft B")
	if err != nil || cmp >= 0 {
		t.Fatalf("expected empty(Draft A) < Draft B, got %d %v", cmp, err)
	}
	cmp, err = CompareLibVersion("Draft Z", "01")
	if err != nil || cmp >= 0 {
		t.Fatalf("expected Draft Z < 01, got %d %v", cmp, err)
	}
	cmp, err = CompareLibVersion("02", "10")
	if err != nil || cmp >= 0 {
		t.Fatalf("expected 02 < 10, got %d %v", cmp, err)
	}
}

func TestCanAutoUpgradeStrictContracts(t *testing.T) {
	// 1. 正常同 C 级升级
	ok, err := CanAutoUpgrade(
		DocVersionInfo{LibName: "CE Docs", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "01", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
		DocVersionInfo{LibName: "CE Docs", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "02", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
	)
	if err != nil || !ok {
		t.Fatalf("expected upgrade allowed, got ok=%v err=%v", ok, err)
	}

	// 2. 空白或 "0" 必须拒绝（绝不回退为 ALL）
	for _, lvl := range []string{"", "0"} {
		if ok, err := CanAutoUpgrade(
			DocVersionInfo{LibName: "CE", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "01", AutoUpdateFromMe: lvl, AutoUpdateToMe: "C"},
			DocVersionInfo{LibName: "CE", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "02", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
		); err == nil || ok {
			t.Fatalf("expected level %q rejected, got ok=%v err=%v", lvl, ok, err)
		}
	}

	// 3. ALL/ALL 必须要求同 LibID 且更高 LibVersion，不可因不同 LibID 跨包误升
	ok, err = CanAutoUpgrade(
		DocVersionInfo{LibName: "CE", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "01", AutoUpdateFromMe: "ALL", AutoUpdateToMe: "ALL"},
		DocVersionInfo{LibName: "CE", LibID: "L1", ProductVersion: "V300R025C00", LibVersion: "02", AutoUpdateFromMe: "ALL", AutoUpdateToMe: "ALL"},
	)
	if err != nil || !ok {
		t.Fatalf("expected ALL/ALL same libId newer libVersion allowed, got ok=%v err=%v", ok, err)
	}
	ok, err = CanAutoUpgrade(
		DocVersionInfo{LibName: "CE", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "01", AutoUpdateFromMe: "ALL", AutoUpdateToMe: "ALL"},
		DocVersionInfo{LibName: "CE", LibID: "L2", ProductVersion: "V300R025C00", LibVersion: "02", AutoUpdateFromMe: "ALL", AutoUpdateToMe: "ALL"},
	)
	if ok {
		t.Fatalf("expected ALL/ALL with different libId rejected, got ok=%v err=%v", ok, err)
	}

	// 4. GPI 隔离校验（无需括号，大小写不敏感）
	ok, err = CanAutoUpgrade(
		DocVersionInfo{LibName: "CE Docs gpi Edition", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "01", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
		DocVersionInfo{LibName: "CE Docs", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "02", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
	)
	if err == nil || ok {
		t.Fatalf("expected case-insensitive GPI mismatch error, got ok=%v err=%v", ok, err)
	}

	// 5. 同产品版本 + 同修订号时，不以 IssueDate 盲目触发升级
	ok, err = CanAutoUpgrade(
		DocVersionInfo{LibName: "CE", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "02", IssueDate: "2026-01-01", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
		DocVersionInfo{LibName: "CE", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "02", IssueDate: "2026-06-01", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
	)
	if err != nil || ok {
		t.Fatalf("expected equal libVersion not upgraded by date alone, got ok=%v err=%v", ok, err)
	}

	// 6. HDX 与 HWICS 不得跨格式互升
	if ok, err := CanAutoUpgrade(
		DocVersionInfo{Format: "HDX", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "01", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
		DocVersionInfo{Format: "HWICS", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "02", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
	); err == nil || ok {
		t.Fatalf("expected cross-format upgrade rejected, got ok=%v err=%v", ok, err)
	}

	// 7. AutoUpdate 1/1 叠加 VRC（归一化后长度变短，如 V300R024C00&C10 -> V300R024C10）必须正常放行
	if ok, err := CanAutoUpgrade(
		DocVersionInfo{Format: "HDX", LibID: "L1", ProductVersion: "V300R024C00&C10", LibVersion: "01", AutoUpdateFromMe: "1", AutoUpdateToMe: "1"},
		DocVersionInfo{Format: "HDX", LibID: "L1", ProductVersion: "V300R024C10", LibVersion: "02", AutoUpdateFromMe: "1", AutoUpdateToMe: "1"},
	); err != nil || !ok {
		t.Fatalf("expected 1/1 overlay VRC upgrade allowed, got ok=%v err=%v", ok, err)
	}

	// 8. SelectBestUpgradeCandidate HDX ALL/ALL 模式：允许更高 LibVersion 但更低 ProductVersion 的同 LibID 候选，并按 LibVersion 选优
	allLocal := DocVersionInfo{Format: "HDX", LibID: "L1", ProductVersion: "V300R025C00", LibVersion: "01", AutoUpdateFromMe: "ALL", AutoUpdateToMe: "ALL"}
	allCands := []DocVersionInfo{
		{Format: "HDX", LibID: "L1", ProductVersion: "V300R026C00", LibVersion: "01", AutoUpdateFromMe: "ALL", AutoUpdateToMe: "ALL"},
		{Format: "HDX", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "02", AutoUpdateFromMe: "ALL", AutoUpdateToMe: "ALL"},
		{Format: "HDX", LibID: "L1", ProductVersion: "V300R023C00", LibVersion: "03", AutoUpdateFromMe: "ALL", AutoUpdateToMe: "ALL"},
	}
	bestAll, okAll := SelectBestUpgradeCandidate(allLocal, allCands)
	if !okAll || bestAll == nil || bestAll.LibVersion != "03" {
		t.Fatalf("expected ALL/ALL to select highest LibVersion 03 regardless of lower ProductVersion, got %+v ok=%v", bestAll, okAll)
	}

	// 9. 单向 ALL 约束：允许本地非 ALL 升往在线 ALL，拒绝本地 ALL 升往在线非 ALL
	if ok, err := CanAutoUpgrade(
		DocVersionInfo{Format: "HDX", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "01", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
		DocVersionInfo{Format: "HDX", LibID: "L1", ProductVersion: "V300R025C00", LibVersion: "02", AutoUpdateFromMe: "ALL", AutoUpdateToMe: "ALL"},
	); err != nil || !ok {
		t.Fatalf("expected local non-ALL -> online ALL allowed per Java HdxLibUpgradeUtils, got ok=%v err=%v", ok, err)
	}
	if ok, err := CanAutoUpgrade(
		DocVersionInfo{Format: "HDX", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "01", AutoUpdateFromMe: "ALL", AutoUpdateToMe: "ALL"},
		DocVersionInfo{Format: "HDX", LibID: "L1", ProductVersion: "V300R025C00", LibVersion: "02", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
	); err == nil || ok {
		t.Fatalf("expected local ALL -> online non-ALL rejected, got ok=%v err=%v", ok, err)
	}
}

func TestHWICSUpgradeAndMilestoneTruncation(t *testing.T) {
	// UpgradeType=0 与本地 UpgradeType=2（已达终态）均禁止继续升级
	localDisabled := DocVersionInfo{Format: "HWICS", ProductName: "CE16800", LibID: "ICS1", Lang: "zh", ProductVersion: "24.0.0", LibVersion: "01", UpgradeType: "0"}
	cand1 := DocVersionInfo{Format: "HWICS", ProductName: "CE16800", LibID: "ICS1", Lang: "zh", ProductVersion: "24.0.1", LibVersion: "02", UpgradeType: "1"}
	if ok, err := CanHWICSUpgrade(localDisabled, cand1); err == nil || ok {
		t.Fatalf("expected HWICS local upgradeType=0 rejected, got ok=%v err=%v", ok, err)
	}
	localFinal := DocVersionInfo{Format: "HWICS", ProductName: "CE16800", LibID: "ICS1", Lang: "zh", ProductVersion: "24.0.0", LibVersion: "01", UpgradeType: "2"}
	if ok, err := CanHWICSUpgrade(localFinal, cand1); err == nil || ok {
		t.Fatalf("expected HWICS local upgradeType=2 rejected, got ok=%v err=%v", ok, err)
	}

	// 在线 UpgradeType=0 或 3 必须被拒绝；在线空白映射为 "1" 放行
	localNormal := DocVersionInfo{Format: "HWICS", ProductName: "CE16800", LibID: "ICS1", Lang: "zh", ProductVersion: "24.0.0", LibVersion: "01", UpgradeType: "1"}
	for _, badUT := range []string{"0", "3"} {
		badCand := cand1
		badCand.UpgradeType = badUT
		if ok, err := CanHWICSUpgrade(localNormal, badCand); err == nil || ok {
			t.Fatalf("expected HWICS online upgradeType=%s rejected, got ok=%v err=%v", badUT, ok, err)
		}
	}
	blankUTCand := cand1
	blankUTCand.UpgradeType = ""
	if ok, err := CanHWICSUpgrade(localNormal, blankUTCand); err != nil || !ok {
		t.Fatalf("expected blank online upgradeType mapped to 1 and allowed, got ok=%v err=%v", ok, err)
	}

	// 跨版本族（DOT vs VRC）、跨 ProductName、非法本地 LibVersion 必须拒绝
	vrcCand := cand1
	vrcCand.ProductVersion = "V300R024C00"
	if ok, err := CanHWICSUpgrade(localNormal, vrcCand); err == nil || ok {
		t.Fatalf("expected DOT->VRC cross-family HWICS upgrade rejected, got ok=%v err=%v", ok, err)
	}
	otherProdCand := cand1
	otherProdCand.ProductName = "CE6800"
	if ok, _ := CanHWICSUpgrade(localNormal, otherProdCand); ok {
		t.Fatal("expected different ProductName HWICS upgrade rejected")
	}
	badLocalVer := localNormal
	badLocalVer.LibVersion = "INVALID"
	if ok, err := CanHWICSUpgrade(badLocalVer, cand1); err == nil || ok {
		t.Fatalf("expected invalid local LibVersion rejected, got ok=%v err=%v", ok, err)
	}

	// OTHER 版本族按 LibVersion -> IssueDate 比较
	otherLocal := DocVersionInfo{Format: "HWICS", ProductName: "CustomApp", LibID: "ICS2", Lang: "zh", ProductVersion: "Beta-Z", LibVersion: "01", IssueDate: "2026-01-01", UpgradeType: "1"}
	otherOnline := DocVersionInfo{Format: "HWICS", ProductName: "CustomApp", LibID: "ICS2", Lang: "zh", ProductVersion: "Alpha-A", LibVersion: "02", IssueDate: "2026-02-01", UpgradeType: "1"}
	if ok, err := CanHWICSUpgrade(otherLocal, otherOnline); err != nil || !ok {
		t.Fatalf("expected OTHER family HWICS compared by LibVersion/date, got ok=%v err=%v", ok, err)
	}

	// SelectBestUpgradeCandidate: 遇到 UpgradeType=2 终态里程碑包时截断，不跳过直接升至 25.0.0
	local := DocVersionInfo{Format: "HWICS", ProductName: "CE16800", LibID: "ICS1", Lang: "zh", ProductVersion: "24.0.0", LibVersion: "01", UpgradeType: "1"}
	candidates := []DocVersionInfo{
		{Format: "HWICS", ProductName: "CE16800", LibID: "ICS1", Lang: "zh", ProductVersion: "25.0.0", LibVersion: "01", UpgradeType: "1"},
		{Format: "HWICS", ProductName: "CE16800", LibID: "ICS1", Lang: "zh", ProductVersion: "24.2.0", LibVersion: "01", UpgradeType: "2"},
		{Format: "HWICS", ProductName: "CE16800", LibID: "ICS1", Lang: "zh", ProductVersion: "24.1.0", LibVersion: "01", UpgradeType: "1"},
	}
	best, ok := SelectBestUpgradeCandidate(local, candidates)
	if !ok || best == nil || best.ProductVersion != "24.2.0" {
		t.Fatalf("expected HWICS truncation at upgradeType=2 (24.2.0), got %+v ok=%v", best, ok)
	}

	// 无 type-2 截断时，必须选择最高版本 25.0.0（而非首个匹配）
	candidates[1].UpgradeType = "1"
	best2, ok2 := SelectBestUpgradeCandidate(local, candidates)
	if !ok2 || best2 == nil || best2.ProductVersion != "25.0.0" {
		t.Fatalf("expected highest HWICS candidate 25.0.0, got %+v ok=%v", best2, ok2)
	}
}

func TestStripAndExtract(t *testing.T) {
	key1 := StripVersionAndFormat("CloudEngine 5800 V300R024C00&C10 产品文档 (hdx)", "HDX")
	key2 := StripVersionAndFormat("CloudEngine 5800 V300R025C00 产品文档（HDX）", "HDX")
	if key1 != key2 {
		t.Fatalf("expected same base key, got %q vs %q", key1, key2)
	}
	if got := ExtractProductVersion("CloudEngine V300R024C00&C10 手册"); got != "V300R024C00&C10" {
		t.Fatalf("ExtractProductVersion got %q", got)
	}

	webKey := StripVersionAndFormat("iMaster NeoSight 24.0.0 产品文档 (标准版) 05(hdx)", "HDX")
	icsKey := StripVersionAndFormat("iMaster NeoSight 产品文档 (标准版)", "HDX")
	if webKey != icsKey {
		t.Fatalf("expected web and ics keys to match, got %q vs %q", webKey, icsKey)
	}

	if got := NormalizeProductVersion("S3700&S5700&S6700 V600R026C00", ""); got != "V600R026C00" {
		t.Fatalf("NormalizeProductVersion got %q, want V600R026C00", got)
	}
	cmp := CompareDocVersion(
		DocVersionInfo{ProductVersion: NormalizeProductVersion("S3700&S5700&S6700 V600R026C00", ""), IssueDate: "2026-12-09"},
		DocVersionInfo{ProductVersion: NormalizeProductVersion("S3700&S5700&S6700 V600R025C10", ""), IssueDate: "2026-12-10"},
	)
	if cmp <= 0 {
		t.Fatalf("expected V600R026C00 > V600R025C10 even with earlier date, got cmp=%d", cmp)
	}
}
