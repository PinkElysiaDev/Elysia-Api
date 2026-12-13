package wire

import (
	"strings"
	"testing"
)

func TestScanStringStrictSWAR(t *testing.T) {
	longPlain := `"` + strings.Repeat("ABCDEFGH0123456789+/=", 256) + `"`
	end, plain, ok := ScanStringStrict(longPlain, 0)
	if !ok || !plain || end != len(longPlain) {
		t.Fatalf("long plain string: end=%d plain=%v ok=%v", end, plain, ok)
	}
	htmlStr := `"hello <world> & friends"`
	end, plain, ok = ScanStringStrict(htmlStr, 0)
	if !ok || plain || end != len(htmlStr) {
		t.Fatalf("html string must mark plain=false: end=%d plain=%v ok=%v", end, plain, ok)
	}
	badCtrl := "\"bad\x01ctrl\""
	if _, _, ok := ScanStringStrict(badCtrl, 0); ok {
		t.Fatal("control char must fail strict scan")
	}
}

func TestFastContainsJSONKeyAndSplice(t *testing.T) {
	big := `{"model":"old-model","data":"` + strings.Repeat("A", 1<<20) + `"}`
	if FastContainsJSONKey(big, "signature") {
		t.Fatal("unexpected signature match")
	}
	if !FastContainsJSONKey(big, "model") {
		t.Fatal("missing model key")
	}
	spliced := SpliceStringField(big, [2]int{9, 20}, `"new-model"`)
	if !strings.HasPrefix(spliced, `{"model":"new-model","data":"AAAA`) {
		t.Fatalf("unexpected splice prefix: %.40s", spliced)
	}
	if UTF16Length("hello😀") != 7 {
		t.Fatalf("UTF16Length(hello😀) = %d, want 7", UTF16Length("hello😀"))
	}
}

func TestUnwrapPlainStringRFC8259(t *testing.T) {
	validCases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: `""`, want: ""},
		{name: "short ascii", raw: `"gpt-4o"`, want: "gpt-4o"},
		{name: "32-byte boundary ascii", raw: `"` + strings.Repeat("a", 32) + `"`, want: strings.Repeat("a", 32)},
		{name: "long ascii with html chars", raw: `"` + strings.Repeat("x", 40) + `<tag>&end"`, want: strings.Repeat("x", 40) + "<tag>&end"},
		{name: "utf8 cjk and emoji", raw: `"你好世界😀"`, want: "你好世界😀"},
		{name: "long ascii plus utf8", raw: `"` + strings.Repeat("A", 35) + `你好"`, want: strings.Repeat("A", 35) + "你好"},
	}
	for _, tc := range validCases {
		got, ok := UnwrapPlainString(tc.raw)
		if !ok || got != tc.want {
			t.Fatalf("%s: UnwrapPlainString(%q) = (%q, %v), want (%q, true)", tc.name, tc.raw, got, ok, tc.want)
		}
	}

	// Reject every unescaped ASCII control character 0x00..0x1F at short and SWAR offsets.
	for ctrl := byte(0); ctrl < asciiControlBound; ctrl++ {
		for _, prefixLen := range []int{0, 3, 7, 8, 15, 31, 32, 33} {
			raw := `"` + strings.Repeat("a", prefixLen) + string([]byte{ctrl}) + `tail"`
			if got, ok := UnwrapPlainString(raw); ok {
				t.Fatalf("ctrl=0x%02x prefix=%d: unexpectedly accepted %q", ctrl, prefixLen, got)
			}
		}
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{name: "missing quotes", raw: `plain`},
		{name: "single quote", raw: `"`},
		{name: "embedded quote short", raw: `"a"b"`},
		{name: "embedded quote swar", raw: `"` + strings.Repeat("a", 33) + `"b"`},
		{name: "backslash escape", raw: `"line1\nline2"`},
		{name: "unicode escape", raw: `"\u0041"`},
		{name: "invalid utf8", raw: "\"bad\xffutf8\""},
		{name: "utf8 with control char", raw: "\"你好\n世界\""},
	}
	for _, tc := range invalidCases {
		if got, ok := UnwrapPlainString(tc.raw); ok {
			t.Fatalf("%s: UnwrapPlainString(%q) = (%q, true), want false", tc.name, tc.raw, got)
		}
	}
}
