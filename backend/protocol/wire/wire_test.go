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
