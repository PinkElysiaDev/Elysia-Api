package server

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/elysia-api/backend/agent"
	"github.com/elysia-api/backend/logging"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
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

// message/send 同步跟到终态：两种协议版本都返回 completed 的任务快照，
// 回答在第一个制品（reply）的首个文本分片里。远程会话继承最近会话的模型设置，所以先备一个。
func TestA2AMessageSendCompletes(t *testing.T) {
	for _, test := range []struct {
		name, method, message, prefix string
		version                       a2a.ProtocolVersion
		completed                     string
	}{
		{"v0", "message/send", `"role":"user","messageId":"m-1"`, "", a2av0.Version, "completed"},
		{"v1", "SendMessage", `"role":"ROLE_USER","messageId":"m-1"`, "task.", a2a.Version, "TASK_STATE_COMPLETED"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newAgentIntegrationServer(t)
			fake := newFakeAgentModelServer(t, [][]string{{openAIChunk("c1", map[string]any{"role": "assistant", "content": "one model"}, "", nil), openAIChunk("c1", map[string]any{}, "stop", map[string]any{"prompt_tokens": 5, "completion_tokens": 9, "total_tokens": 14}), openAIDone()}})
			seedAgentModelPlatform(t, s, fake.URL, protocol.PresetChatCompletionsID)
			if _, err := s.store.CreateAgentSession(t.Context(), storage.AgentSessionUpsert{Mode: agent.ModeCreate, Settings: agent.Settings{ModelSourceID: "s1", ModelName: "fake-model"}}); err != nil {
				t.Fatal(err)
			}
			c, rec := adminProtocolContext(http.MethodPost, "/a2a", "")
			serveA2ARPC(t.Context(), c, s.a2aService(), test.version, []byte(`{"jsonrpc":"2.0","id":7,"method":"`+test.method+`","params":{"message":{`+test.message+`,"parts":[{"kind":"text","text":"有哪些模型"}]}}}`))
			flushTestResponse(c)
			var reply struct {
				Result map[string]any `json:"result"`
				Error  *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := sonic.ConfigStd.Unmarshal(rec.Body.Bytes(), &reply); err != nil || rec.Code != http.StatusOK || reply.Result == nil {
				t.Fatalf("reply %d %s: %v", rec.Code, rec.Body.String(), err)
			}
			if reply.Error != nil {
				t.Fatalf("message/send failed: %d %s", reply.Error.Code, reply.Error.Message)
			}
			for path, want := range map[string]string{
				test.prefix + "status.state":                   test.completed,
				test.prefix + "artifacts.0.artifactId":         "reply",
				test.prefix + "artifacts.0.parts.0.text":       "one model",
				test.prefix + "artifacts.0.parts.1.data.model": "fake-model",
			} {
				if got := jsonPath(t, reply.Result, path); got != want {
					t.Fatalf("%s = %q, want %q: %s", path, got, want, rec.Body.String())
				}
			}
			if fake.calls.Load() != 1 {
				t.Fatalf("model calls = %d, want 1", fake.calls.Load())
			}
		})
	}
}

// jsonPath 按点分路径取出 JSON 对象里的字符串。
func jsonPath(t *testing.T, value map[string]any, path string) string {
	t.Helper()
	var current any = value
	for _, part := range strings.Split(path, ".") {
		switch node := current.(type) {
		case map[string]any:
			current = node[part]
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(node) {
				t.Fatalf("path %q: no element %q", path, part)
			}
			current = node[index]
		default:
			t.Fatalf("path %q: unexpected node %T at %q", path, current, part)
		}
	}
	text, _ := current.(string)
	return text
}

// 浏览器 Origin 按解析后的主机名判断回环：字符串前缀会被
// http://localhost:80.evil.com 这类伪造利用。
func TestMCPOriginValidation(t *testing.T) {
	s := newAgentIntegrationServer(t)
	allowed := func(host, origin string) bool {
		c := app.NewContext(0)
		c.Request.SetHost(host)
		return s.mcpOriginAllowed(t.Context(), c, origin)
	}
	for _, test := range []struct {
		host   string
		origin string
		want   bool
	}{
		{"127.0.0.1:8080", "http://localhost:3000", true},
		{"127.0.0.1:8080", "http://localhost", true},
		{"127.0.0.1:8080", "http://127.0.0.1:5173", true},
		{"127.0.0.1:8080", "http://[::1]:5173", true},
		{"127.0.0.1:8080", "http://localhost:80.evil.com", false},
		{"127.0.0.1:8080", "http://localhost:80@evil.com", false},
		{"127.0.0.1:8080", "http://127.0.0.1:evil.com", false},
		{"127.0.0.1:8080", "https://evil.com", false},
		{"127.0.0.1:8080", "://", false},
		{"api.example.com", "https://api.example.com", true},
		{"api.example.com", "https://api.example.com.evil.com", false},
	} {
		if got := allowed(test.host, test.origin); got != test.want {
			t.Fatalf("mcpOriginAllowed(host %q, origin %q) = %v, want %v", test.host, test.origin, got, test.want)
		}
	}
}

func TestA2ABeginCallerCancelDoesNotAbortPeer(t *testing.T) {
	s := newAgentIntegrationServer(t)
	fake := newFakeAgentModelServer(t, [][]string{{
		openAIChunk("c1", map[string]any{"role": "assistant", "content": "resumed ok"}, "", nil),
		openAIChunk("c1", map[string]any{}, "stop", map[string]any{"prompt_tokens": 3, "completion_tokens": 4, "total_tokens": 7}),
		openAIDone(),
	}})
	seedAgentModelPlatform(t, s, fake.URL, protocol.PresetChatCompletionsID)

	session, err := s.store.CreateAgentSession(t.Context(), storage.AgentSessionUpsert{
		Mode:     agent.ModeCreate,
		Settings: agent.Settings{ModelSourceID: "s1", ModelName: "fake-model"},
	})
	if err != nil {
		t.Fatal(err)
	}
	waiting := agent.StatusWaitingApproval
	pending := &agent.PendingAction{Kind: agent.PendingKindPlan, Reason: "review plan"}
	if err := s.store.UpdateSessionState(t.Context(), session.ID, agent.SessionStateUpdate{
		Status:        &waiting,
		PendingAction: pending,
	}); err != nil {
		t.Fatal(err)
	}

	svc := s.a2aService()
	taskID := a2a.TaskID(session.ID + ":1")
	entry := svc.register(taskID, session.ID, true)
	req := &a2a.SendMessageRequest{
		Message: &a2a.Message{
			ID:     "shared-resume-msg",
			TaskID: taskID,
			Role:   a2a.MessageRoleUser,
			Parts:  a2a.ContentParts{a2a.NewDataPart(map[string]any{"approved": true})},
		},
	}

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	type outcome struct {
		run a2aRun
		err error
	}
	res1 := make(chan outcome, 1)
	res2 := make(chan outcome, 1)
	go func() {
		r, err := svc.begin(ctx1, req)
		res1 <- outcome{r, err}
	}()
	// Wait until caller 1 enters resume() and acquires entry.execution before joining caller 2.
	waitUntil(t, 2*time.Second, 5*time.Millisecond, func() bool {
		if entry.execution.TryLock() {
			entry.execution.Unlock()
			return false
		}
		return true
	}, func() { t.Fatal("caller 1 did not acquire entry.execution") })
	go func() {
		r, err := svc.begin(t.Context(), req)
		res2 <- outcome{r, err}
	}()
	time.Sleep(20 * time.Millisecond)

	// Canceling caller 1 must unblock caller 1 with context.Canceled without aborting caller 2's flight.
	cancel1()
	select {
	case out1 := <-res1:
		if !errors.Is(out1.err, context.Canceled) {
			t.Fatalf("caller 1 err = %v, want context.Canceled", out1.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("caller 1 did not exit promptly after cancellation")
	}

	close(entry.roundDone)
	select {
	case out2 := <-res2:
		if out2.err != nil {
			t.Fatalf("peer caller failed after caller 1 canceled: %v", out2.err)
		}
		if out2.run.entry == nil || out2.run.entry.id != taskID {
			t.Fatalf("peer caller got unexpected run: %+v", out2.run)
		}
		// Wait for background watcher goroutine to finish before test cleanup closes storage.
		<-entry.roundDone
	case <-time.After(5 * time.Second):
		t.Fatal("peer caller timed out waiting for shared flight")
	}
}

func TestHertzLoggerIncludesRequestIDAtInfoLevel(t *testing.T) {
	var logs bytes.Buffer
	previous := logging.Default()
	logger := logging.New(logging.Options{Level: "info", PersistLevel: "error", Format: "json"}, nil)
	logger.SetOutput(&logs)
	logging.SetDefault(logger)
	t.Cleanup(func() { logging.SetDefault(previous) })

	hl := &hertzLogger{}
	ctx := context.WithValue(t.Context(), requestIDContextKey{}, "req-info-correlation-42")
	hl.CtxWarnf(ctx, "upstream connection reset")
	if got := logs.String(); !strings.Contains(got, `"request_id":"req-info-correlation-42"`) {
		t.Fatalf("expected request_id in info-level hertz log, got: %s", got)
	}
}

func TestAssetSinkCloneForRequestIsolatesPerResponse(t *testing.T) {
	parent := newAssetSink("parent-req")
	parent.byHash = map[string]int{"h1": 0}
	parent.memo = map[string]string{"m1": "p1"}
	parent.items = []mediaAsset{{Hash: "h1", Ext: "png"}}

	childA := parent.cloneForRequest("parent-req_a")
	childB := parent.cloneForRequest("parent-req_b")
	childA.byHash["h2"] = 1
	childA.memo["m2"] = "p2"
	childA.items = append(childA.items, mediaAsset{Hash: "h2", Ext: "png"})

	if childA.requestID != "parent-req_a" || childB.requestID != "parent-req_b" {
		t.Fatalf("child requestIDs = %q, %q", childA.requestID, childB.requestID)
	}
	if _, leaked := childB.byHash["h2"]; leaked {
		t.Fatal("childA mutation leaked into childB.byHash")
	}
	if _, leaked := childB.memo["m2"]; leaked {
		t.Fatal("childA mutation leaked into childB.memo")
	}
	if len(childB.items) != 1 || len(parent.items) != 1 {
		t.Fatalf("items mutated across sinks: parent=%d childB=%d", len(parent.items), len(childB.items))
	}
}
