package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/coder/websocket"
)

// WebSocket 会话走真实回环：客户端帧按 alpha→beta 转换后到达上游，上游帧回放给客户端，
// 完成的响应连同用量单独记账。
func TestGatewayWebSocketSessionReplay(t *testing.T) {
	upstreamFrames := make(chan string, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			return
		}
		defer connection.CloseNow()
		upstreamFrames <- r.URL.RequestURI()
		_ = connection.Write(t.Context(), websocket.MessageText, []byte(`{"action":"session.started","session":"s"}`))
		for range 4 {
			_, payload, err := connection.Read(t.Context())
			if err != nil {
				upstreamFrames <- "read: " + err.Error()
				return
			}
			upstreamFrames <- string(payload)
		}
		for _, frame := range []string{
			`{"action":"response.started","response":"r2"}`,
			`{"action":"item.started","itemKey":"t","part":{"kind":"text","payload":"two"},"response":"r2"}`,
			`{"action":"usage.updated","counts":{"cacheRead":{"count":40,"origin":"observed"},"cacheCreation":{"count":0,"origin":"observed"}},"response":"r2"}`,
			`{"action":"response.finished","response":"r2"}`,
			`{"action":"session.close"}`,
		} {
			_ = connection.Write(t.Context(), websocket.MessageText, []byte(frame))
		}
		_ = connection.Close(websocket.StatusNormalClosure, "")
	}))
	t.Cleanup(upstream.Close)

	server, _ := newProtocolAdminTestServer(t)
	activateGatewayFixture(t, server, loadGatewayPackage(t, "testdata/sessions/session-alpha"))
	target := activateGatewayFixture(t, server, loadGatewayPackage(t, "testdata/sessions/session-beta"))
	setupGatewayModelWithCapabilities(t, server, target, upstream.URL, target.DeclaredCapabilities())
	server.startUsageWriter()
	t.Cleanup(server.stopUsageWriter)
	serving := startTestServer(server.engine)
	t.Cleanup(serving.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	connection, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(serving.URL, "http")+"/gateway/session-alpha/session?model=group", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer gateway-test-token"}}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.CloseNow()
	read := func() string {
		t.Helper()
		_, payload, err := connection.Read(ctx)
		if err != nil {
			t.Fatalf("client read: %v", err)
		}
		return string(payload)
	}
	if got := read(); got != `{"event":"session.started","session":"s"}` {
		t.Fatalf("first client frame = %s", got)
	}
	for _, frame := range []string{
		`{"event":"session.configure","settings":{}}`,
		`{"event":"input.append","part":{"kind":"text","payload":"please count"}}`,
		`{"event":"input.commit"}`,
		`{"event":"response.create"}`,
	} {
		if err := connection.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatalf("client write: %v", err)
		}
	}
	for _, want := range []string{
		`{"event":"response.started","response":"r2"}`,
		`{"event":"item.started","itemKey":"t","part":{"kind":"text","payload":"two"},"response":"r2"}`,
		`{"counts":{"cacheRead":{"count":40,"origin":"observed"},"cacheCreation":{"count":0,"origin":"observed"}},"event":"usage.updated","response":"r2"}`,
		`{"event":"response.finished","response":"r2"}`,
		`{"event":"session.close"}`,
	} {
		if got := read(); got != want {
			t.Fatalf("client frame = %s, want %s", got, want)
		}
	}
	for _, want := range []string{
		"/session?deployment=upstream-model",
		`{"action":"session.configure","settings":{"content":null,"schemaVersion":1,"source":{"family":"session-alpha","wireVersion":"1","definitionId":"session-alpha","revision":"1"}}}`,
		`{"action":"input.append","part":{"kind":"text","payload":"please count"}}`,
		`{"action":"input.commit"}`,
		`{"action":"response.create"}`,
	} {
		select {
		case got := <-upstreamFrames:
			if got != want {
				t.Fatalf("upstream saw %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("upstream did not receive %s", want)
		}
	}
	// 上游已正常关闭；网关等客户端也关闭后才结束会话并记账。
	_ = connection.Close(websocket.StatusNormalClosure, "")
	records := latestUsageRecords(t, server)
	if len(records) != 1 {
		t.Fatalf("usage records = %d, want 1: %+v", len(records), records)
	}
	record := records[0]
	if record.StatusCode != http.StatusOK || record.Error != "" || record.RelayMode != "protocol_v2_websocket" || record.GroupName != "group" || record.ModelName != "upstream-model" || record.SourceFormat != "session-alpha" || record.TargetFormat != "session-beta" || record.CacheHitTokens != 40 {
		t.Fatalf("usage record = %+v", record)
	}
	raw, _, err := server.store.GetUsageRecordJSON(t.Context(), record.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	var detail usageRecord
	if err := sonic.ConfigStd.Unmarshal(raw, &detail); err != nil || detail.RequestExecution != "vm" || detail.ResponseExecution != "vm" {
		t.Fatalf("execution path = %q/%q: %v", detail.RequestExecution, detail.ResponseExecution, err)
	}
}

type deadlineRecorder struct {
	network.Conn
	deadlines []time.Time
}

func (recorder *deadlineRecorder) SetDeadline(deadline time.Time) error {
	recorder.deadlines = append(recorder.deadlines, deadline)
	return nil
}

// 一次读超时会把连接的 deadline 置为过去；下一次操作必须先清掉它，
// 否则收尾的帧与关闭握手都会立即失败。已关闭的会话保留自己的 deadline。
func TestWebsocketSessionOperationStartsFromCleanDeadline(t *testing.T) {
	recorder := &deadlineRecorder{}
	session := &websocketSession{transport: recorder, closed: make(chan struct{})}
	live, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := session.arm(live); err != nil || len(recorder.deadlines) != 1 || !recorder.deadlines[0].IsZero() {
		t.Fatalf("a live operation must clear the deadline: err %v, deadlines %v", err, recorder.deadlines)
	}
	cancel()
	recorder.deadlines = nil
	if err := session.arm(live); err == nil || len(recorder.deadlines) != 1 {
		t.Fatalf("a cancelled operation must clear the deadline and report its context: err %v, deadlines %v", err, recorder.deadlines)
	}
	close(session.closed)
	recorder.deadlines = nil
	if err := session.arm(t.Context()); err != nil || len(recorder.deadlines) != 0 {
		t.Fatalf("a closed session must keep its deadline: err %v, deadlines %v", err, recorder.deadlines)
	}
}
