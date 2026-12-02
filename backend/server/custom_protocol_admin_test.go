package server

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/logging"
	"github.com/elysia-api/backend/relay"
	"github.com/elysia-api/backend/storage"
)

// newProtocolAdminTestServer constructs isolated configuration and protocol storage.
func newProtocolAdminTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"host":"127.0.0.1","port":8765}`), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	store, err := storage.Open(filepath.Join(dir, "test.sqlite3"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() {
		store.Close()
	})
	s := &Server{config: cfg, engine: newTestEngine(t), protocolTransport: relay.NewProtocolTransport(10 * time.Second), affinity: newAffinityCache(), store: store, skipOutboundValidation: true}
	t.Cleanup(s.closeCaches)
	return s, cfgPath
}

func adminProtocolContext(method, target, body string) (*app.RequestContext, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c := newTestContext(rec)
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	setTestRequest(c, req)
	c.Set("requestID", usageRequestID(time.Now()))
	return c, rec
}

func decodeAdminData(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var envelope struct {
		OK    bool           `json:"ok"`
		Data  map[string]any `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := sonic.ConfigStd.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	if !envelope.OK {
		t.Fatalf("expected ok response, got error %+v (status %d)", envelope.Error, rec.Code)
	}
	return envelope.Data
}

func TestSystemLogWrite(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	s.logger = logging.New(s.config.GetLoggingOptions(), logging.NewWriter(s.store.LogStore.WriteSystemLogBatch))
	s.logSystemEvent("info", "server started", map[string]any{"version": "test", "port": 8765})
	if err := s.logger.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	total, logs, err := s.store.QuerySystemLogs(t.Context(), 10, 0, "")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if total != 1 || len(logs) != 1 || logs[0].Level != "info" || logs[0].Message != "server started" {
		t.Fatalf("unexpected logs: %+v total=%d", logs, total)
	}
	if !strings.Contains(logs[0].Fields, `"version":"test"`) {
		t.Fatalf("fields must persist: %s", logs[0].Fields)
	}
	// store 为 nil 时静默不 panic。
	bare := &Server{}
	bare.logSystemEvent("info", "no store", nil)
}

// 协议修订的在途计数器归零即删，不再随进程寿命累积；同一计数器上的并发
// 获取由复核看到。
func TestProtocolRevisionUsesDropIdleCounters(t *testing.T) {
	uses := &protocolRevisionUses{}
	uses.acquire("p", "h")()
	if len(uses.counts) != 0 {
		t.Fatalf("an idle revision kept its counter: %v", uses.counts)
	}
	first, second := uses.acquire("p", "h"), uses.acquire("p", "h")
	first()
	if len(uses.counts) != 1 || uses.counts["p/h"].Load() != 1 {
		t.Fatalf("a revision still in use lost its counter: %v", uses.counts)
	}
	second()
	if len(uses.counts) != 0 {
		t.Fatalf("an idle revision kept its counter: %v", uses.counts)
	}
}
