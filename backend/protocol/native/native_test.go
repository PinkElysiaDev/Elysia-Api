package native

import "testing"

func TestRegistryHashPinning(t *testing.T) {
	var reg Registry[string]
	if _, ok := reg.Lookup(""); ok {
		t.Fatal("empty hash must not match")
	}
	reg.Register("abc123", "codec-a")
	if got, ok := reg.Lookup("abc123"); !ok || got != "codec-a" {
		t.Fatalf("lookup mismatch: got=%q ok=%v", got, ok)
	}
	if _, ok := reg.Lookup("different-hash"); ok {
		t.Fatal("unpinned hash must not match")
	}
}
