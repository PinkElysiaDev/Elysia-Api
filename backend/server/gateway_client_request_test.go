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
