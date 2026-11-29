package server

import (
	"os"
	"testing"

	"github.com/elysia-api/backend/internal/outbound"
)

// TestMain permits loopback httptest upstreams during isolated server tests.
func TestMain(m *testing.M) {
	outbound.SetAllowPrivateDial(true)
	os.Exit(m.Run())
}
