package builtin_test

import (
	"testing"

	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/protocol/codegen"
)

// A stale codec only loses the build-time fast path at runtime, so nothing else
// fails when the shipped packages change without a regeneration.
func TestNativeCodecsAreUpToDate(t *testing.T) {
	packages, err := builtin.Packages()
	if err != nil {
		t.Fatal(err)
	}
	stale, err := codegen.StaleCodecs(packages, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 0 {
		t.Fatalf("stale native codecs %v; regenerate with go generate ./protocol/builtin", stale)
	}
}
