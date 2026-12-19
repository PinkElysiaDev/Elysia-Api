package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/elysia-api/backend/storage"
)

func TestMultiProtocolGatewayNativeRoutingCacheIsolationAndFailover(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var failAnthropic atomic.Bool
	type recordedCall struct {
		path string
		auth string
	}
	callsCh := make(chan recordedCall, 16)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "" {
			auth = "x-api-key:" + r.Header.Get("x-api-key")
		}
		callsCh <- recordedCall{path: r.URL.Path, auth: auth}
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/anthropic/v1/messages":
			if failAnthropic.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"shared-model","content":[{"type":"text","text":"from-anthropic"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":3}}`))
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"id":"chatcmpl_1","object":"chat.completion","created":1700000000,"model":"shared-model","choices":[{"index":0,"message":{"role":"assistant","content":"from-chat"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`))
		case "/v1/responses":
			_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed","model":"shared-model","output":[{"id":"msg_r1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"from-responses","annotations":[]}]}],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	source := storage.ModelSource{
		ID:               "multi-gw",
		Name:             "Multi GW",
		BaseURL:          upstream.URL,
		Enabled:          true,
		AutoFetchModels:  false,
		KeyStrategy:      storage.KeyStrategyPriority,
		ProtocolStrategy: storage.ProtocolStrategyNativeFirst,
		Protocols: []storage.SourceProtocol{
			{Platform: "custom:openai-chat-completions"},
			{Platform: "custom:openai-responses"},
			{Platform: "custom:anthropic-messages", BaseURL: upstream.URL + "/anthropic"},
		},
		APIKeys: []storage.SourceAPIKey{
			{Value: "sk-openai", Protocols: []string{"custom:openai-chat-completions", "custom:openai-responses"}, AllowedModels: []string{"shared-model"}},
			{Value: "sk-claude", Protocols: []string{"custom:anthropic-messages"}, AllowedModels: []string{"shared-model", "claude-only"}},
		},
		ManualModels: []storage.Model{
			{ID: "shared-model", Name: "shared-model", Type: "llm", Available: true, Enabled: true},
			{ID: "claude-only", Name: "claude-only", Type: "llm", Available: true, Enabled: true},
		},
	}
	if err := s.validateSourceProtocol(&source); err != nil {
		t.Fatalf("validateSourceProtocol failed: %v", err)
	}
	if err := s.saveSourceChanges(ctx, storage.BoundSourceUpdate{Source: source, SyncManualModels: true, IsCreate: true}); err != nil {
		t.Fatalf("saveSourceChanges failed: %v", err)
	}
	if err := s.refreshModelProtocolEvidence(ctx); err != nil {
		t.Fatalf("refreshModelProtocolEvidence failed: %v", err)
	}
	if err := s.store.UpsertGroup(ctx, storage.ModelGroup{
		ID:         "grp-shared",
		Name:       "grp-shared",
		Enabled:    true,
		Models:     []string{"multi-gw:shared-model"},
		Strategy:   "sequential",
		MaxRetries: 2,
		Type:       "llm",
	}); err != nil {
		t.Fatalf("UpsertGroup shared: %v", err)
	}
	if err := s.store.UpsertGroup(ctx, storage.ModelGroup{
		ID:         "grp-claude",
		Name:       "grp-claude",
		Enabled:    true,
		Models:     []string{"multi-gw:claude-only"},
		Strategy:   "sequential",
		MaxRetries: 1,
		Type:       "llm",
	}); err != nil {
		t.Fatalf("UpsertGroup claude: %v", err)
	}
	if err := s.store.UpsertAPIToken(ctx, storage.APIToken{Name: "tok", Token: "gw-test-token", Enabled: true}); err != nil {
		t.Fatalf("UpsertAPIToken: %v", err)
	}
	s.invalidateRouteCache()
	s.engine.Any("/gateway/:protocolId/*path", s.authMiddleware(), s.gatewayProtocol)

	drainCall := func() recordedCall {
		t.Helper()
		select {
		case c := <-callsCh:
			return c
		default:
			t.Fatal("expected upstream call, got none")
			return recordedCall{}
		}
	}

	post := func(path string, headers map[string]string, payload map[string]any) (int, string) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		serveTestHTTP(s.engine, rec, req)
		return rec.Code, rec.Body.String()
	}

	// 1. OpenAI Chat ingress -> native /v1/chat/completions with sk-openai
	code, body := post("/gateway/openai-chat-completions/v1/chat/completions", map[string]string{"Authorization": "Bearer gw-test-token"}, map[string]any{
		"model":    "grp-shared",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if code != http.StatusOK || !strings.Contains(body, "from-chat") {
		t.Fatalf("chat ingress failed: code=%d body=%s", code, body)
	}
	if call := drainCall(); call.path != "/v1/chat/completions" || call.auth != "Bearer sk-openai" {
		t.Fatalf("unexpected chat upstream call: %+v", call)
	}

	// 2. OpenAI Responses ingress on the EXACT SAME BaseURL -> native /v1/responses (proves candidate cache isolation!)
	code, body = post("/gateway/openai-responses/v1/responses", map[string]string{"Authorization": "Bearer gw-test-token"}, map[string]any{
		"model": "grp-shared",
		"input": "hi",
	})
	if code != http.StatusOK || !strings.Contains(body, "from-responses") {
		t.Fatalf("responses ingress failed: code=%d body=%s", code, body)
	}
	if call := drainCall(); call.path != "/v1/responses" || call.auth != "Bearer sk-openai" {
		t.Fatalf("unexpected responses upstream call: %+v", call)
	}

	// 3. Anthropic ingress -> native /anthropic/v1/messages with sk-claude
	code, body = post("/gateway/anthropic-messages/v1/messages", map[string]string{"x-api-key": "gw-test-token", "anthropic-version": "2023-06-01"}, map[string]any{
		"model":      "grp-shared",
		"max_tokens": 32,
		"messages":   []map[string]any{{"role": "user", "content": "hi"}},
	})
	if code != http.StatusOK || !strings.Contains(body, "from-anthropic") {
		t.Fatalf("anthropic ingress failed: code=%d body=%s", code, body)
	}
	if call := drainCall(); call.path != "/anthropic/v1/messages" || call.auth != "x-api-key:sk-claude" {
		t.Fatalf("unexpected anthropic upstream call: %+v", call)
	}

	// 4. Cross-protocol failover: Anthropic returns 503 -> gateway seamlessly converts to /v1/chat/completions with sk-openai
	failAnthropic.Store(true)
	code, body = post("/gateway/anthropic-messages/v1/messages", map[string]string{"x-api-key": "gw-test-token", "anthropic-version": "2023-06-01"}, map[string]any{
		"model":      "grp-shared",
		"max_tokens": 32,
		"messages":   []map[string]any{{"role": "user", "content": "hi"}},
	})
	if code != http.StatusOK || !strings.Contains(body, "from-chat") {
		t.Fatalf("anthropic->chat failover failed: code=%d body=%s", code, body)
	}
	if c1 := drainCall(); c1.path != "/anthropic/v1/messages" {
		t.Fatalf("expected first attempt on anthropic, got %+v", c1)
	}
	if c2 := drainCall(); c2.path != "/v1/chat/completions" || c2.auth != "Bearer sk-openai" {
		t.Fatalf("expected failover attempt on openai-chat with sk-openai, got %+v", c2)
	}

	// 5. Key-driven protocol isolation: OpenAI Chat ingress for claude-only routes ONLY to Anthropic with sk-claude
	failAnthropic.Store(false)
	code, body = post("/gateway/openai-chat-completions/v1/chat/completions", map[string]string{"Authorization": "Bearer gw-test-token"}, map[string]any{
		"model":    "grp-claude",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if code != http.StatusOK || !strings.Contains(body, "from-anthropic") {
		t.Fatalf("claude-only cross-protocol conversion failed: code=%d body=%s", code, body)
	}
	if call := drainCall(); call.path != "/anthropic/v1/messages" || call.auth != "x-api-key:sk-claude" {
		t.Fatalf("claude-only must only hit anthropic with sk-claude, got %+v", call)
	}
}
