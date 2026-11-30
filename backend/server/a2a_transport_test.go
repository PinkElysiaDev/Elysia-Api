package server

import (
	"bytes"
	"context"
	"iter"
	"net/http"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/elysia-api/backend/logging"
)

type panickingA2AHandler struct{ a2asrv.RequestHandler }

func (panickingA2AHandler) SendStreamingMessage(context.Context, *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) { panic("stream boom") }
}

// The request context only carries a logger at debug level, so the stream
// goroutine must report its panic through the default logger.
func TestA2AStreamPanicIsLoggedAtDefaultLevel(t *testing.T) {
	var logs bytes.Buffer
	previous := logging.Default()
	logger := logging.New(logging.Options{Level: "info", PersistLevel: "error", Format: "json"}, nil)
	logger.SetOutput(&logs)
	logging.SetDefault(logger)
	t.Cleanup(func() { logging.SetDefault(previous) })

	c, _ := adminProtocolContext(http.MethodPost, "/a2a", "")
	serveA2ARPC(t.Context(), c, panickingA2AHandler{}, a2av0.Version, []byte(`{"jsonrpc":"2.0","id":1,"method":"message/stream","params":{"message":{"role":"user","parts":[{"kind":"text","text":"hi"}]}}}`))
	if logged := logs.String(); !strings.Contains(logged, "A2A stream panic") || !strings.Contains(logged, "stream boom") {
		t.Fatalf("panic was not logged at the default level: %q", logged)
	}
	if wire := c.GetConn().(*testConnection).wire.String(); !strings.Contains(wire, `"code":-32603`) {
		t.Fatalf("client did not receive the internal error: %s", wire)
	}
}
