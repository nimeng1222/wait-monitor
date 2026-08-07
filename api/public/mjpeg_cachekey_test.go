package public

import "testing"

// review-2026-07-26 P0-2：帧缓存 key 由 lang + tz_offset 拼成，两者都来自 query。
// 修复前它们的取值域是无限的，攻击者每次换一个值就能让 2 秒缓存永远 miss，
// 强制服务端反复渲染整帧 1280px JPEG——而该路由当时还没挂限流。

func TestNormalizeLangHasFiniteRange(t *testing.T) {
	zh := []string{"zh", "ZH", "zh-cn", "zh_CN", " zh ", "Zh-Cn"}
	for _, in := range zh {
		if got := normalizeLang(in); got != langKeyZH {
			t.Errorf("normalizeLang(%q) = %q, want %q", in, got, langKeyZH)
		}
	}

	// 任何其它输入都必须折叠到同一个值，否则 key 的取值域仍然无限。
	others := []string{"en", "EN", "", "fr", "x", "../..", "\x00", "zzzzzzzzzzzzzzzz"}
	for _, in := range others {
		if got := normalizeLang(in); got != langKeyEN {
			t.Errorf("normalizeLang(%q) = %q, want %q", in, got, langKeyEN)
		}
	}
}

func TestNormalizeTZOffsetClampsToRealWorldRange(t *testing.T) {
	for _, in := range []string{"", "abc", "999", "-999", "15", "-13", "1e9", " ", "8.5"} {
		if got := normalizeTZOffset(in); got != nil {
			t.Errorf("normalizeTZOffset(%q) = %d, want nil", in, *got)
		}
	}

	for _, tc := range []struct {
		in   string
		want int
	}{{"0", 0}, {"8", 8}, {"-12", -12}, {"14", 14}, {" 8 ", 8}, {"+8", 8}} {
		got := normalizeTZOffset(tc.in)
		if got == nil {
			t.Errorf("normalizeTZOffset(%q) = nil, want %d", tc.in, tc.want)
			continue
		}
		if *got != tc.want {
			t.Errorf("normalizeTZOffset(%q) = %d, want %d", tc.in, *got, tc.want)
		}
	}
}

// 归一化之后，帧缓存 key 的组合数必须是常数级的：
// 2 种语言 × (27 个合法偏移 + nil) × 2 种 fontReady 状态。
func TestCacheKeyDomainIsBounded(t *testing.T) {
	seen := map[string]struct{}{}
	// 用一批恶意输入模拟攻击者的探测。
	langs := []string{"en", "zh", "fr", "xx", "", "a", "b", "c", "d", "e"}
	offsets := []string{"", "0", "8", "-12", "14", "99", "100", "12345", "-4096", "abc"}

	for _, l := range langs {
		for _, o := range offsets {
			lang := normalizeLang(l)
			tz := normalizeTZOffset(o)
			tzKey := "none"
			if tz != nil {
				tzKey = string(rune('0' + (*tz+12)%10))
			}
			seen[lang+":"+tzKey] = struct{}{}
		}
	}

	// 100 种输入组合最多只能产生个位数的缓存 key。
	if len(seen) > 12 {
		t.Fatalf("cache key domain is not bounded: %d distinct keys from 100 inputs", len(seen))
	}
}

func TestGetLangPackUsesNormalizedLang(t *testing.T) {
	if getLangPack("ZH-CN").Server != langZH.Server {
		t.Error("getLangPack should resolve ZH-CN to the Chinese pack")
	}
	if getLangPack("whatever").Server != langEN.Server {
		t.Error("getLangPack should fall back to the English pack")
	}
}
