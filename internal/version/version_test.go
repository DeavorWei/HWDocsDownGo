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

	// 受限 R 级跨度校验：V300R024 vs V300R025 应在 offset 4 (Rxxx) 处拦截
	if _, err := CompareVRC("V300R024C00", "V300R025C00", AutoUpdateR.VRCOffset); err == nil {
		t.Fatalf("expected error when crossing R version with AutoUpdateR")
	}
}

func TestCompareRCL(t *testing.T) {
	a := "R001C10L00101"
	b := "R001C10L00102"
	cmp, err := CompareRCL(a, b, -1)
	if err != nil || cmp >= 0 {
		t.Fatalf("expected %s < %s, got cmp=%d err=%v", a, b, cmp, err)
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

func TestCanAutoUpgrade(t *testing.T) {
	// 正常同 R 级升级
	ok, err := CanAutoUpgrade(
		DocVersionInfo{LibName: "CE Docs", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "01", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
		DocVersionInfo{LibName: "CE Docs", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "02", AutoUpdateFromMe: "C", AutoUpdateToMe: "C"},
	)
	if err != nil || !ok {
		t.Fatalf("expected upgrade allowed, got ok=%v err=%v", ok, err)
	}

	// GPI 隔离校验
	ok, err = CanAutoUpgrade(
		DocVersionInfo{LibName: "CE Docs (GPI)", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "01"},
		DocVersionInfo{LibName: "CE Docs", LibID: "L1", ProductVersion: "V300R024C00", LibVersion: "02"},
	)
	if err == nil || ok {
		t.Fatalf("expected GPI mismatch error, got ok=%v err=%v", ok, err)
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
}
