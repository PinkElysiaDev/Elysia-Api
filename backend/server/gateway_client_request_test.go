package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

// A single-candidate group lets the conversion adopt the client's request object
// as soon as the request already carries the upstream stream parameter. The
// response alias and the usage structure diagnostic must still describe the
// request as the client sent it.
func TestGatewaySingleCandidateKeepsClientRequest(t *testing.T) {
	t.Parallel()
	chatReply := `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
	anthropicReply := `{"id":"msg_1","type":"message","role":"assistant","model":"upstream-model","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`
	geminiReply := `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`
	messages := `{"model":"group","max_tokens":100,"stream":false,"messages":[{"role":"user","content":"hi"}]}`
	tests := []struct {
		name, ingress, upstream, path, body, reply string
		wantBefore                                 []systemNodeStructure
	}{
		{"chat-to-chat", protocol.PresetChatCompletionsID, protocol.PresetChatCompletionsID, "/v1/chat/completions",
			`{"model":"group","stream":false,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`, chatReply,
			[]systemNodeStructure{{Path: "/content/0", Kind: protocol.MessageNode}, {Path: "/content/0/children/0", Kind: protocol.TextNode}}},
		{"messages-to-anthropic", protocol.PresetAnthropicID, protocol.PresetAnthropicID, "/v1/messages", messages, anthropicReply, []systemNodeStructure{}},
		{"messages-to-gemini", protocol.PresetAnthropicID, protocol.PresetGeminiID, "/v1/messages", messages, geminiReply, []systemNodeStructure{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, _ := newProtocolAdminTestServer(t)
			activateDiscoveryPresets(t, s)
			service, err := s.protocolService()
			if err != nil {
				t.Fatal(err)
			}
			upstream, _ := service.Pin(test.upstream)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, test.reply)
			}))
			defer provider.Close()
			setupGatewayModel(t, s, upstream, provider.URL)
			req := httptest.NewRequest(http.MethodPost, "/gateway/"+test.ingress+test.path, strings.NewReader(test.body))
			req.Header.Set("Authorization", "Bearer gateway-test-token")
			rec := httptest.NewRecorder()
			serveTestHTTP(s.engine, rec, req)
			if rec.Code != 200 {
				t.Fatalf("gateway: %d %s", rec.Code, rec.Body)
			}
			var response struct {
				Model string `json:"model"`
			}
			if err := sonic.ConfigStd.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Model != "group" {
				t.Fatalf("response model = %q, want the requested group", response.Model)
			}
			_, records, err := s.store.QueryUsageLogs(t.Context(), storage.UsageQuery{Limit: 10})
			if err != nil || len(records) != 1 {
				t.Fatalf("usage records: %v %+v", err, records)
			}
			raw, _, err := s.store.GetUsageRecordJSON(t.Context(), records[0].RequestID)
			if err != nil {
				t.Fatal(err)
			}
			var record usageRecord
			if err := sonic.ConfigStd.Unmarshal(raw, &record); err != nil {
				t.Fatal(err)
			}
			if record.SystemStructure == nil || !reflect.DeepEqual(record.SystemStructure.Before, test.wantBefore) {
				t.Fatalf("structure before = %+v, want %+v", record.SystemStructure, test.wantBefore)
			}
		})
	}
}

// A source with cache synthesis gets its breakpoints on the wire once. The
// attempt reuses the wire the preparation probe encoded, so the upstream body
// must be the synthesized request, intact and valid.
func TestGatewayCacheSynthesisReachesTheWire(t *testing.T) {
	t.Parallel()
	var upstreamBody []byte
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"upstream-model","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
	}))
	defer provider.Close()
	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	anthropic, _ := service.Pin(protocol.PresetAnthropicID)
	setupGatewayModel(t, s, anthropic, provider.URL)
	source := storage.ModelSource{ID: "gateway-source", Name: "gateway-source", BaseURL: provider.URL, Platform: "custom:" + protocol.PresetAnthropicID, Enabled: true, CacheSynthesis: true}
	if err := s.store.UpsertSource(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	body := `{"model":"group","max_tokens":100,"stream":false,"system":"be brief","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/gateway/"+protocol.PresetAnthropicID+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gateway-test-token")
	rec := httptest.NewRecorder()
	serveTestHTTP(s.engine, rec, req)
	if rec.Code != 200 {
		t.Fatalf("gateway: %d %s", rec.Code, rec.Body)
	}
	var sent struct {
		Model    string           `json:"model"`
		System   []map[string]any `json:"system"`
		Messages []map[string]any `json:"messages"`
	}
	if err := sonic.ConfigStd.Unmarshal(upstreamBody, &sent); err != nil {
		t.Fatalf("upstream body is not JSON: %v: %s", err, upstreamBody)
	}
	if sent.Model != "upstream-model" || len(sent.System) != 1 || sent.System[0]["text"] != "be brief" || len(sent.Messages) != 1 {
		t.Fatalf("synthesized request lost its content: %s", upstreamBody)
	}
	breakpoints := strings.Count(string(upstreamBody), `"cache_control"`)
	if breakpoints == 0 || breakpoints > 4 {
		t.Fatalf("cache breakpoints on the wire = %d, want between 1 and 4: %s", breakpoints, upstreamBody)
	}
	if sent.System[0]["cache_control"] == nil {
		t.Fatalf("the system block carries no breakpoint: %s", upstreamBody)
	}
}

// A counting operation compiles its own request programs under the same package
// hash as generation. Resolving both through the gateway conversion memo once
// mixed them up, so a counted request inherited generation's parameter defaults
// and the counting wire validation rejected it.
func TestGatewayCountTokensAfterGenerateKeepsItsOwnConversion(t *testing.T) {
	t.Parallel()
	var countBody []byte
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "count_tokens") {
			countBody, _ = io.ReadAll(r.Body)
			_, _ = io.WriteString(w, `{"input_tokens":123}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"upstream-model","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
	}))
	defer provider.Close()
	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	anthropic, _ := service.Pin(protocol.PresetAnthropicID)
	setupGatewayModel(t, s, anthropic, provider.URL)

	generate := httptest.NewRequest(http.MethodPost, "/gateway/"+protocol.PresetAnthropicID+"/v1/messages", strings.NewReader(`{"model":"group","max_tokens":100,"stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	generate.Header.Set("Authorization", "Bearer gateway-test-token")
	rec := httptest.NewRecorder()
	serveTestHTTP(s.engine, rec, generate)
	if rec.Code != 200 {
		t.Fatalf("generate: %d %s", rec.Code, rec.Body)
	}

	count := httptest.NewRequest(http.MethodPost, "/gateway/"+protocol.PresetAnthropicID+"/v1/messages/count_tokens", strings.NewReader(`{"model":"group","messages":[{"role":"user","content":"hi"}]}`))
	count.Header.Set("Authorization", "Bearer gateway-test-token")
	rec = httptest.NewRecorder()
	serveTestHTTP(s.engine, rec, count)
	if rec.Code != 200 {
		t.Fatalf("count_tokens: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(string(countBody), "max_tokens") {
		t.Fatalf("the counting wire carries a generation parameter: %s", countBody)
	}
}
