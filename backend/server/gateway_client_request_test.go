package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/config"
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

// A content-bearing request with continuation enabled must still let a
// single-candidate conversion adopt it in place. Holding on to the request's
// nodes for a later parent digest once switched every such request to the
// copying path, which cost the same-protocol scenes about 40% of their
// throughput. Recovery and cache synthesis keep reading the request, so they
// still get their own copy.
func TestGatewaySingleCandidateConversionOwnsRequest(t *testing.T) {
	t.Parallel()
	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	chatCompiled, _ := service.Pin(protocol.PresetChatCompletionsID)
	anthropicCompiled, _ := service.Pin(protocol.PresetAnthropicID)

	plan := &gatewayPlan{request: &protocol.Request{Content: []protocol.Node{{Kind: protocol.MessageNode}}}}
	plan.candidates = []gatewayCandidate{{
		compiled:     chatCompiled,
		continuation: &gatewayContinuation{settings: protocol.ContinuationSettings{ClientCarrier: true}},
	}}
	candidate := plan.candidates[0]
	candidate.continuation.takeParentDigest(plan.request.Content)
	if !ownsConversionInput(plan, candidate) {
		t.Fatal("a single-candidate conversion does not adopt a request that carries content and a client-carrier continuation")
	}
	plan.carriers = []string{"carrier"}
	if ownsConversionInput(plan, candidate) {
		t.Fatal("a conversion that restores continuation carriers must not adopt the request")
	}
	plan.carriers, candidate.compiled = nil, anthropicCompiled
	if ownsConversionInput(plan, candidate) {
		t.Fatal("a conversion whose target protocol synthesizes cache breakpoints must not adopt the request")
	}
	candidate.compiled = chatCompiled
	plan.candidates = append(plan.candidates, gatewayCandidate{})
	if ownsConversionInput(plan, candidate) {
		t.Fatal("one of several candidates must not adopt the request")
	}
}

// The parent sealed into a continuation is the digest of the request as the
// client sent it. The conversion that produced the answer may have adopted and
// rewritten that request in place, so the digest has to be taken before it runs.
func TestGatewayContinuationParentIsTheClientHistory(t *testing.T) {
	t.Parallel()
	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	upstream, _ := service.Pin(protocol.PresetGeminiID)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello","thoughtSignature":"signed-text"}]},"finishReason":"STOP"}]}`)
	}))
	defer provider.Close()
	setupGatewayModel(t, s, upstream, provider.URL)
	const body = `{"model":"group","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/gateway/"+protocol.PresetAnthropicID+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gateway-test-token")
	rec := httptest.NewRecorder()
	serveTestHTTP(s.engine, rec, req)
	if rec.Code != 200 {
		t.Fatalf("gateway: %d %s", rec.Code, rec.Body)
	}
	start := strings.Index(rec.Body.String(), protocol.ContinuationPrefix)
	if start < 0 {
		t.Fatalf("the answer carries no continuation: %s", rec.Body)
	}
	token := rec.Body.String()[start:]
	if end := strings.IndexByte(token, '"'); end > 0 {
		token = token[:end]
	}
	sealed, err := s.getContinuationCodec().Open(token, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	ingress, _ := service.Pin(protocol.PresetAnthropicID)
	options := protocol.EvaluationContext{}
	options.ResolveRequestScope = func(*protocol.Request) (protocol.Scope, error) { return protocol.Scope{}, nil }
	sent, _, err := ingress.DecodeRequestText(t.Context(), body, options)
	if err != nil {
		t.Fatal(err)
	}
	want := (&gatewayContinuation{codec: s.getContinuationCodec()}).historyDigestNodes(slices.Values(sent.Content))
	if sealed.Parent == "" || sealed.Parent != want {
		t.Fatalf("continuation parent = %q, want the digest of the request as the client sent it (%q)", sealed.Parent, want)
	}
}

// Any target protocol declaring cache.breakpoints gets structural cache
// breakpoints synthesized automatically on the wire once. The attempt reuses
// the wire the preparation probe encoded, so the upstream body must be the
// synthesized request, intact and valid.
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

func TestGatewayStreamingKeepsClientModelAlias(t *testing.T) {
	t.Parallel()
	const (
		clientAlias   = "group"
		upstreamModel = "upstream-model"
	)

	sseBody := map[string][]string{
		protocol.PresetChatCompletionsID: {
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"upstream-model","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"upstream-model","choices":[{"index":0,"delta":{"content":"hello "},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"upstream-model","choices":[{"index":0,"delta":{"content":"world"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"upstream-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		},
		protocol.PresetAnthropicID: {
			`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"upstream-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"output_tokens":0}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello "}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"world"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		},
		protocol.PresetResponsesID: {
			`{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","status":"in_progress","model":"upstream-model","output":[]}}`,
			`{"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_1","object":"response","status":"in_progress","model":"upstream-model","output":[]}}`,
			`{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}}`,
			`{"type":"response.content_part.added","sequence_number":3,"item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`,
			`{"type":"response.output_text.delta","sequence_number":4,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"hello world"}`,
			`{"type":"response.output_text.done","sequence_number":5,"item_id":"msg_1","output_index":0,"content_index":0,"text":"hello world"}`,
			`{"type":"response.content_part.done","sequence_number":6,"item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"hello world"}}`,
			`{"type":"response.output_item.done","sequence_number":7,"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello world"}]}}`,
			`{"type":"response.completed","sequence_number":8,"response":{"id":"resp_1","object":"response","status":"completed","model":"upstream-model","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello world"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`,
		},
		protocol.PresetGeminiID: {
			`{"responseId":"gem_1","modelVersion":"upstream-model","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hello "}]}}]}`,
			`{"responseId":"gem_1","modelVersion":"upstream-model","candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"world"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}`,
		},
	}

	type streamCase struct {
		name        string
		ingressID   string
		upstreamID  string
		path        string
		requestBody string
	}
	cases := []streamCase{
		{
			name:        "chat_same_protocol",
			ingressID:   protocol.PresetChatCompletionsID,
			upstreamID:  protocol.PresetChatCompletionsID,
			path:        "/gateway/" + protocol.PresetChatCompletionsID + "/v1/chat/completions",
			requestBody: `{"model":"group","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name:        "chat_from_anthropic",
			ingressID:   protocol.PresetChatCompletionsID,
			upstreamID:  protocol.PresetAnthropicID,
			path:        "/gateway/" + protocol.PresetChatCompletionsID + "/v1/chat/completions",
			requestBody: `{"model":"group","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name:        "anthropic_same_protocol",
			ingressID:   protocol.PresetAnthropicID,
			upstreamID:  protocol.PresetAnthropicID,
			path:        "/gateway/" + protocol.PresetAnthropicID + "/v1/messages",
			requestBody: `{"model":"group","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name:        "anthropic_from_responses",
			ingressID:   protocol.PresetAnthropicID,
			upstreamID:  protocol.PresetResponsesID,
			path:        "/gateway/" + protocol.PresetAnthropicID + "/v1/messages",
			requestBody: `{"model":"group","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name:        "responses_same_protocol",
			ingressID:   protocol.PresetResponsesID,
			upstreamID:  protocol.PresetResponsesID,
			path:        "/gateway/" + protocol.PresetResponsesID + "/v1/responses",
			requestBody: `{"model":"group","stream":true,"input":"hi"}`,
		},
		{
			name:        "responses_from_chat",
			ingressID:   protocol.PresetResponsesID,
			upstreamID:  protocol.PresetChatCompletionsID,
			path:        "/gateway/" + protocol.PresetResponsesID + "/v1/responses",
			requestBody: `{"model":"group","stream":true,"input":"hi"}`,
		},
		{
			name:        "gemini_same_protocol",
			ingressID:   protocol.PresetGeminiID,
			upstreamID:  protocol.PresetGeminiID,
			path:        "/gateway/" + protocol.PresetGeminiID + "/v1beta/models/group:streamGenerateContent?alt=sse",
			requestBody: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
		{
			name:        "gemini_from_chat",
			ingressID:   protocol.PresetGeminiID,
			upstreamID:  protocol.PresetChatCompletionsID,
			path:        "/gateway/" + protocol.PresetGeminiID + "/v1beta/models/group:streamGenerateContent?alt=sse",
			requestBody: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, frame := range sseBody[tc.upstreamID] {
					_, _ = io.WriteString(w, "data: "+frame+"\n\n")
				}
				if tc.upstreamID == protocol.PresetChatCompletionsID {
					_, _ = io.WriteString(w, "data: [DONE]\n\n")
				}
			}))
			defer provider.Close()

			s, _ := newProtocolAdminTestServer(t)
			activateDiscoveryPresets(t, s)
			service, err := s.protocolService()
			if err != nil {
				t.Fatal(err)
			}
			upstream, ok := service.Pin(tc.upstreamID)
			if !ok {
				t.Fatalf("missing upstream preset %s", tc.upstreamID)
			}
			setupGatewayModel(t, s, upstream, provider.URL)

			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.requestBody))
			req.Header.Set("Authorization", "Bearer gateway-test-token")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			serveTestHTTP(s.engine, rec, req)
			if rec.Code != http.StatusOK || rec.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
				t.Fatalf("HTTP %d trailer=%q body=%s", rec.Code, rec.Result().Trailer.Get(gatewayStreamErrorTrailer), rec.Body.String())
			}

			body := rec.Body.String()
			if strings.Contains(body, upstreamModel) {
				t.Fatalf("stream leaked upstream model %q instead of client alias %q:\n%s", upstreamModel, clientAlias, body)
			}
			frames := parseSSEDataFrames(body)
			if len(frames) == 0 {
				t.Fatalf("expected SSE frames, got empty body: %s", body)
			}
			seenAlias := false
			for _, frame := range frames {
				var obj map[string]any
				if err := sonic.ConfigStd.Unmarshal([]byte(frame), &obj); err != nil {
					t.Fatalf("invalid JSON SSE frame %q: %v", frame, err)
				}
				for _, key := range []string{"model", "modelVersion"} {
					if v, ok := obj[key].(string); ok && v != "" {
						if v != clientAlias {
							t.Fatalf("frame %s=%q, want %q: %s", key, v, clientAlias, frame)
						}
						seenAlias = true
					}
				}
				for _, envKey := range []string{"response", "message"} {
					if nested, ok := obj[envKey].(map[string]any); ok {
						if v, ok := nested["model"].(string); ok && v != "" {
							if v != clientAlias {
								t.Fatalf("frame %s.model=%q, want %q: %s", envKey, v, clientAlias, frame)
							}
							seenAlias = true
						}
					}
				}
			}
			if !seenAlias {
				t.Fatalf("expected at least one SSE frame reporting client model alias %q:\n%s", clientAlias, body)
			}
		})
	}
}

func TestCachedCandidateNilSafeAndScrubsCredentials(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	view := service.View()
	model := config.ModelRef{
		ID:       "gpt-4o",
		Name:     "gpt-4o",
		SourceID: "src-1",
		Platform: "openai",
		BaseURL:  "https://example.invalid/v1",
		APIKey:   "sk-live-secret-should-not-stay-cached",
	}

	// Nil snapshot must not panic; without bindings it reports a binding conversion error.
	var nilSnapshot *gatewayConversionSnapshot
	_, convErr := nilSnapshot.cachedCandidate(view, model, protocol.HTTPJSON, "generate")
	if convErr == nil {
		t.Fatal("nil snapshot cachedCandidate unexpectedly succeeded without bindings")
	}

	compiled, ok := view.Pin(protocol.PresetChatCompletionsID)
	if !ok {
		t.Fatal("expected chat completions preset in view")
	}
	binding := storage.ProtocolBinding{
		Kind:     "source",
		SourceID: model.SourceID,
		Binding: protocol.Binding{
			ProtocolID:   protocol.PresetChatCompletionsID,
			RevisionHash: compiled.Hash(),
			Capabilities: compiled.DeclaredCapabilities(),
			Transports:   []protocol.Transport{protocol.HTTPJSON},
		},
	}
	snapshot := &gatewayConversionSnapshot{
		bindings:   []storage.ProtocolBinding{binding},
		candidates: map[gatewayCandidateCacheKey]cachedGatewayCandidate{},
	}
	cand, convErr := snapshot.cachedCandidate(view, model, protocol.HTTPJSON, "generate")
	if convErr != nil {
		t.Fatalf("cachedCandidate failed: %v", convErr)
	}
	if cand.model.APIKey != model.APIKey {
		t.Fatalf("returned candidate APIKey = %q, want %q", cand.model.APIKey, model.APIKey)
	}
	if len(snapshot.candidates) != 1 {
		t.Fatalf("snapshot.candidates len = %d, want 1", len(snapshot.candidates))
	}
	for _, entry := range snapshot.candidates {
		if entry.candidate.model.APIKey != "" {
			t.Fatalf("cached candidate retained plaintext APIKey %q", entry.candidate.model.APIKey)
		}
		if entry.candidate.registry.PublicationSequence() != 0 {
			t.Fatalf("cached candidate retained RegistryView sequence %d", entry.candidate.registry.PublicationSequence())
		}
	}
	// Cache hit must still restore the caller's live APIKey and view.
	cachedHit, convErr := snapshot.cachedCandidate(view, model, protocol.HTTPJSON, "generate")
	if convErr != nil || cachedHit.model.APIKey != model.APIKey || cachedHit.registry.PublicationSequence() != view.PublicationSequence() {
		t.Fatalf("cache hit = %+v err=%v", cachedHit.model.APIKey, convErr)
	}

	// Short token hash cache clears on route invalidation and cache close.
	_ = shortTokenHash("sk-ephemeral-token")
	s.invalidateRouteCache()
	shortTokenHashMu.RLock()
	remaining := len(shortTokenHashCache)
	shortTokenHashMu.RUnlock()
	if remaining != 0 {
		t.Fatalf("shortTokenHashCache still has %d entries after invalidateRouteCache", remaining)
	}
}
