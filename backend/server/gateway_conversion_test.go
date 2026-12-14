package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

// JSON fields are sorted: inspect frames rather than depend on order.
func TestGatewayGeminiClientStreamUsagePreferences(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, option string
		want         bool
		reject       bool
	}{{"true", `,"stream_options":{"include_usage":true}`, true, false}, {"false", `,"stream_options":{"include_usage":false}`, false, false}, {"missing", "", false, false}, {"null", `,"stream_options":null`, false, false}, {"unknown", `,"stream_options":{"include_usage":true,"future_flag":true}`, false, true}} {
		t.Run(test.name, func(t *testing.T) {
			s, _ := newProtocolAdminTestServer(t)
			activateDiscoveryPresets(t, s)
			service, _ := s.protocolService()
			upstream, _ := service.Pin(protocol.PresetGeminiID)
			calls := 0
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), "stream_options") {
					t.Error("client options reached Gemini", string(raw))
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hello","thoughtSignature":"test-signature"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`+"\n\n")
			}))
			defer provider.Close()
			setupGatewayModel(t, s, upstream, provider.URL)
			body := `{"model":"group","stream":true,"messages":[{"role":"user","content":"hi"}]` + test.option + "}"
			req := httptest.NewRequest(http.MethodPost, "/gateway/openai-chat-completions/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer gateway-test-token")
			rec := httptest.NewRecorder()
			serveTestHTTP(s.engine, rec, req)
			if test.reject {
				if rec.Code != 400 || calls != 0 || !strings.Contains(rec.Body.String(), "conversion_rejected at /parameters:") {
					t.Fatal("unknown stream option reached upstream", rec.Code, calls, rec.Body)
				}
				return
			}
			if rec.Code != 200 || calls != 1 || !strings.Contains(rec.Body.String(), "hello") || strings.Contains(rec.Body.String(), "conversion_rejected") {
				t.Fatal(rec.Code, calls, rec.Body)
			}
			hasUsage := false
			for _, line := range strings.Split(rec.Body.String(), "\n") {
				if !strings.HasPrefix(line, "data: {") {
					continue
				}
				var chunk struct {
					Choices []any           `json:"choices"`
					Usage   json.RawMessage `json:"usage"`
				}
				if sonic.ConfigStd.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk) == nil && len(chunk.Choices) == 0 && len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
					hasUsage = true
				}
			}
			if hasUsage != test.want {
				t.Fatal("usage preference ignored", test.want, rec.Body)
			}
		})
	}
}

func TestGatewayMessagesGeminiContinuationRoundTrip(t *testing.T) {
	t.Parallel()
	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	service, _ := s.protocolService()
	upstream, _ := service.Pin(protocol.PresetGeminiID)
	calls := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		if calls == 2 && !strings.Contains(string(raw), `"thoughtSignature":"test-signature"`) {
			t.Error("signature was not restored", string(raw))
		}
		if strings.Contains(string(raw), protocol.ContinuationPrefix) {
			t.Error("gateway envelope leaked upstream")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hello","thoughtSignature":"test-signature"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`)
	}))
	defer provider.Close()
	setupGatewayModel(t, s, upstream, provider.URL)
	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/gateway/anthropic-messages/v1/messages", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gateway-test-token")
		req.Header.Set("x-elysia-session-id", "session-one")
		rec := httptest.NewRecorder()
		serveTestHTTP(s.engine, rec, req)
		return rec
	}
	first := call(`{"model":"group","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
	if first.Code != 200 {
		t.Fatal(first.Code, first.Body)
	}
	var response struct {
		Content json.RawMessage `json:"content"`
	}
	if err := sonic.ConfigStd.Unmarshal(first.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(response.Content), protocol.ContinuationPrefix) {
		t.Fatal("missing carrier", first.Body)
	}
	second := call(`{"model":"group","max_tokens":100,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":` + string(response.Content) + `},{"role":"user","content":"continue"}]}`)
	if second.Code != 200 || calls != 2 {
		t.Fatal(second.Code, calls, second.Body)
	}
}

// The second request deliberately omits every carrier and reloads SQLite first.
// This proves recovery does not depend on a process-local map.
func TestGatewayContinuationPersistenceAndIsolation(t *testing.T) {
	t.Parallel()
	s, cfgPath := newProtocolAdminTestServer(t)
	s.store.Close()
	dbPath := filepath.Join(filepath.Dir(cfgPath), "encrypted.sqlite3")
	var err error
	s.store, err = storage.OpenWithKey(dbPath, s.config.GetDBEncryptionKey())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.store.Close()
	})
	activateDiscoveryPresets(t, s)
	service, _ := s.protocolService()
	upstream, _ := service.Pin(protocol.PresetGeminiID)
	requests := make(chan string, 8)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		requests <- string(raw)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"hello","thoughtSignature":"signed-text"}]},"finishReason":"STOP"}]}`)
	}))
	defer provider.Close()
	finished := make(chan struct{}, 1)
	s.engine.Use(func(ctx context.Context, request *app.RequestContext) {
		onHTTPComplete(request, func() { finished <- struct{}{} })
		request.Next(ctx)
	})
	setupGatewayModel(t, s, upstream, provider.URL)
	const ownerToken, otherToken = "gateway-test-token", "same-group-other-token"
	if err := s.store.UpsertAPIToken(t.Context(), storage.APIToken{Name: "other-owner", Token: otherToken, Enabled: true, AllowedGroups: []string{"group"}}); err != nil {
		t.Fatal(err)
	}
	gateway := startTestServer(s.engine)
	defer gateway.Close()
	gateway.Client().Timeout = 10 * time.Second
	call := func(token, session, body string, status int, wantSignature bool) []byte {
		t.Helper()
		before := calls.Load()
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, gateway.URL+"/gateway/anthropic-messages/v1/messages", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("x-elysia-session-id", session)
		r.Header.Set("Content-Type", "application/json")
		response, err := gateway.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		payload, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != status {
			t.Fatalf("HTTP %d, want %d: %s (%v)", response.StatusCode, status, payload, err)
		}
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("request did not settle before checking/reopening storage")
		}
		if status != http.StatusOK {
			if calls.Load() != before {
				t.Fatalf("denied request dialed provider: before=%d after=%d", before, calls.Load())
			}
			return payload
		}
		if calls.Load() != before+1 {
			t.Fatalf("successful request did not dial exactly once: before=%d after=%d", before, calls.Load())
		}
		select {
		case raw := <-requests:
			if strings.Contains(raw, `"thoughtSignature":"signed-text"`) != wantSignature || strings.Contains(raw, protocol.ContinuationPrefix) {
				t.Fatalf("wrong upstream restoration, want signature %t and no client carrier: %s", wantSignature, raw)
			}
		default:
			t.Fatal("provider request was not captured")
		}
		return payload
	}
	first := call(ownerToken, "stable", `{"model":"group","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`, http.StatusOK, false)
	stats, err := s.store.ContinuationStats(t.Context())
	if err != nil || stats["records"] != 1 {
		t.Fatal(stats, err)
	}
	if err = s.store.Close(); err != nil {
		t.Fatal(err)
	}
	s.store, err = storage.OpenWithKey(dbPath, s.config.GetDBEncryptionKey())
	if err != nil {
		t.Fatal(err)
	}
	body := `{"model":"group","max_tokens":100,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"hello"}]},{"role":"user","content":"continue"}]}`
	call(ownerToken, "stable", body, http.StatusOK, true)
	call(otherToken, "stable", body, http.StatusOK, false)
	call(ownerToken, "different-session", body, http.StatusOK, false)
	call(ownerToken, "stable", strings.Replace(body, `"text":"hello"`, `"text":"modified"`, 1), http.StatusOK, false)
	var response struct {
		Content json.RawMessage `json:"content"`
	}
	if err = sonic.ConfigStd.Unmarshal(first, &response); err != nil || !strings.Contains(string(response.Content), protocol.ContinuationPrefix) {
		t.Fatal(err)
	}
	bodyWithCarrier := strings.Replace(body, `[{"type":"text","text":"hello"}]`, string(response.Content), 1)
	call("invalid-token", "stable", bodyWithCarrier, http.StatusUnauthorized, false)
	for _, denial := range []struct{ token, session string }{{otherToken, "stable"}, {ownerToken, "another-session"}} {
		rejected := call(denial.token, denial.session, bodyWithCarrier, http.StatusBadRequest, false)
		if !strings.Contains(string(rejected), "continuation session, owner or upstream scope differs") {
			t.Fatalf("missing carrier ownership rejection: %s", rejected)
		}
	}
	call(ownerToken, "stable", bodyWithCarrier, http.StatusOK, true)
	t.Log("real HTTP: SQLite reopen, implicit and explicit same-owner restoration, foreign token/session isolation and unauthenticated pre-dial rejection")
}

func TestGatewayParallelGeminiToolSignatures(t *testing.T) {
	t.Parallel()
	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	service, _ := s.protocolService()
	upstream, _ := service.Pin(protocol.PresetGeminiID)
	ingress, _ := service.Pin(protocol.PresetAnthropicID)
	const firstArguments = `{"key":"a","n":9007199254740993}`
	calls := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		if calls == 2 {
			for _, expected := range []string{`"functionResponse"`, `answer-a`, `answer-b`} {
				if !strings.Contains(string(raw), expected) {
					t.Errorf("missing %s in %s", expected, raw)
				}
			}
			checkGatewayGeminiToolHistory(t, raw, firstArguments)
		}
		if calls == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, frame := range []string{
				`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call-a","name":"lookup","args":` + firstArguments + `}}]}}]}`,
				`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call-a","name":"lookup"},"thoughtSignature":"signature-a"},{"functionCall":{"id":"call-b","name":"lookup","args":{"key":"b"}},"thoughtSignature":"signature-b"}]}}]}`,
				`{"candidates":[{"finishReason":"STOP"}]}`,
			} {
				_, _ = io.WriteString(w, "data: "+frame+"\n\n")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call-a","name":"lookup","args":{"key":"a"}},"thoughtSignature":"signature-a"},{"functionCall":{"id":"call-b","name":"lookup","args":{"key":"b"}},"thoughtSignature":"signature-b"}]},"finishReason":"STOP"}]}`)
	}))
	defer provider.Close()
	setupGatewayModel(t, s, upstream, provider.URL)
	isToolsCapable := true
	if _, err := s.store.UpdateModel(t.Context(), "upstream-model", "gateway-source", storage.ModelPatch{ToolsCapable: &isToolsCapable}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpsertGroup(t.Context(), storage.ModelGroup{ID: "gateway-group", Name: "group", Enabled: true, ToolsCapable: true, Models: []string{"gateway-source:upstream-model"}, Strategy: "sequential"}); err != nil {
		t.Fatal(err)
	}
	s.invalidateRouteCache()
	call := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/gateway/anthropic-messages/v1/messages", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer gateway-test-token")
		r.Header.Set("x-elysia-session-id", "tools")
		rec := httptest.NewRecorder()
		serveTestHTTP(s.engine, rec, r)
		if rec.Code != 200 || rec.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
			t.Fatalf("HTTP %d: %s", rec.Code, rec.Body)
		}
		return rec
	}
	first := call(`{"model":"group","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if !strings.Contains(first.Body.String(), protocol.ContinuationPrefix) || !strings.Contains(first.Body.String(), `"type":"message_stop"`) {
		t.Fatal("tool stream did not deliver its continuation and terminal", first.Body)
	}
	scope := protocol.Scope{Provider: "fixture", Account: "fixture", Model: "group"}
	response := collectPackageGatewayReply(t, ingress, first, true, scope)
	wire, err := ingress.EncodeResponse(t.Context(), response, protocol.EvaluationContext{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Content json.RawMessage `json:"content"`
	}
	if err := sonic.ConfigStd.Unmarshal(wire, &result); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(result.Content), protocol.ContinuationPrefix) || !strings.Contains(string(result.Content), `9007199254740993`) {
		t.Fatal("collected tool history lost the carrier or exact arguments", string(result.Content))
	}
	call(`{"model":"group","max_tokens":100,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":` + string(result.Content) + `},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-a","content":"answer-a"},{"type":"tool_result","tool_use_id":"call-b","content":"answer-b"}]}]}`)
	if calls != 2 {
		t.Fatal(calls)
	}
}

func checkGatewayGeminiToolHistory(t *testing.T, raw []byte, firstArguments string) {
	t.Helper()
	var request struct {
		Contents []struct {
			Parts []struct {
				FunctionCall *struct {
					ID, Name string
					Args     json.RawMessage
				}
				ThoughtSignature string
			}
		}
	}
	if err := sonic.ConfigStd.Unmarshal(raw, &request); err != nil {
		t.Error(err)
		return
	}
	observed := 0
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			call := part.FunctionCall
			if call == nil {
				continue
			}
			arguments, signature := firstArguments, "signature-a"
			if observed == 1 {
				arguments, signature = `{"key":"b"}`, "signature-b"
			}
			expectedID := fmt.Sprintf("call-%c", 'a'+observed)
			actual, err := protocol.ParseValue(call.Args)
			expected, _ := protocol.ParseValue([]byte(arguments))
			if err != nil || actual != expected || call.ID != expectedID || call.Name != "lookup" || part.ThoughtSignature != signature {
				t.Errorf("recovered tool signature changed its input or association: %s", raw)
			}
			observed++
		}
	}
	if observed != 2 {
		t.Errorf("recovered history has %d tool calls: %s", observed, raw)
	}
}

func TestGatewayStrictLateGeminiSignature(t *testing.T) {
	for _, shouldEditDelta := range []bool{false, true} {
		t.Run(fmt.Sprintf("edited=%v", shouldEditDelta), func(t *testing.T) {
			testGatewayStrictLateGeminiSignature(t, shouldEditDelta)
		})
	}
}

func testGatewayStrictLateGeminiSignature(t *testing.T, shouldEditDelta bool) {
	t.Parallel()
	s, cfgPath := newProtocolAdminTestServer(t)
	s.store.Close()
	var err error
	s.store, err = storage.OpenWithKey(filepath.Join(filepath.Dir(cfgPath), "strict.db"), s.config.GetDBEncryptionKey())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.store.Close()
	})
	upstream := defaultGatewayPackages(t, s)["google-generate-content"]
	service, _ := s.protocolService()
	calls := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		first := "hel"
		if shouldEditDelta {
			first = "proof-input-prefix"
		}
		for _, frame := range []string{
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"` + first + `"}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":0}}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"lo"}]}}]}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"late-signature"}]}}]}`,
			`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2}}`,
		} {
			io.WriteString(w, "data: "+frame+"\n\n")
		}
	}))
	defer provider.Close()
	setupGatewayModel(t, s, upstream, provider.URL)
	bindings, _ := s.store.ListProtocolBindings(t.Context())
	bindings[0].Conversion = &protocol.ConversionSelection{Overrides: &protocol.ConversionPolicy{SchemaVersion: protocol.ConversionPolicySchemaVersion, ID: "strict", Name: "strict", Mode: "strict", Rules: []protocol.ConversionRule{}}}
	if shouldEditDelta {
		// Strict mode rejects the edit itself; compatible mode reaches the later
		// signature boundary and must still reject an invalid recovery proof.
		bindings[0].Conversion.Overrides.Mode = "compatible"
		present := true
		var expression protocol.Expression
		if err := mustProtocolValue(t, `{"op":"if","when":{"op":"equal","items":[{"op":"read","from":"input","path":"/delta"},{"op":"literal","value":"proof-input-prefix"}]},"then":{"op":"merge","policy":"last","items":[{"op":"read","from":"input","path":""},{"op":"object","fields":{"delta":{"op":"literal","value":"modified"}}}]},"otherwise":{"op":"read","from":"input","path":""}}`).Decode(&expression); err != nil {
			t.Fatal(err)
		}
		bindings[0].Conversion.Overrides.Rules = []protocol.ConversionRule{{ID: "edit-visible-delta", Order: 1, Enabled: true, Phase: protocol.ConversionEvent,
			Match: protocol.ConversionMatch{Path: "/delta", Present: &present}, Action: "transform", Expression: &expression}}
	}
	verified, err := s.verifyConversionBindings(t.Context(), service.View(), nil, bindings)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.store.SaveProtocolBinding(t.Context(), verified[0]); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/gateway/anthropic-messages/v1/messages", strings.NewReader(`{"model":"group","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer gateway-test-token")
	r.Header.Set("x-elysia-session-id", "strict-session")
	rec := httptest.NewRecorder()
	serveTestHTTP(s.engine, rec, r)
	if calls != 1 {
		t.Fatal("continuation handling changed generation count", calls, rec.Code, rec.Body.String())
	}
	if shouldEditDelta {
		if rec.Result().Trailer.Get(gatewayStreamErrorTrailer) == "" || !strings.Contains(rec.Body.String(), "/continuation") || strings.Contains(rec.Body.String(), protocol.ContinuationPrefix) {
			t.Fatal("modified text retained the source continuation proof", rec.Code, rec.Body.String())
		}
		return
	}
	if rec.Code != 200 || rec.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" || !strings.Contains(rec.Body.String(), protocol.ContinuationPrefix) || !strings.Contains(rec.Body.String(), `"type":"message_stop"`) {
		t.Fatal(rec.Code, rec.Body)
	}
}

func TestProviderSignatureProbeRequiresAcceptedScopedEvidence(t *testing.T) {
	t.Parallel()
	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	service, _ := s.protocolService()
	upstream, _ := service.Pin(protocol.PresetGeminiID)
	ingress, _ := service.Pin(protocol.PresetAnthropicID)
	var accept atomic.Bool
	var calls atomic.Int32
	var wantKey atomic.Value
	wantKey.Store("")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("x-goog-api-key") != wantKey.Load().(string) {
			t.Error("probe used wrong account")
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"thoughtSignature":"probe-only-value"`) {
			t.Error("configured probe value missing", string(body))
		}
		if !accept.Load() {
			w.WriteHeader(400)
			return
		}
		io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}]}`)
	}))
	defer provider.Close()
	setupGatewayModel(t, s, upstream, provider.URL)
	yes := true
	if _, err := s.store.UpdateModel(t.Context(), "upstream-model", "gateway-source", storage.ModelPatch{ToolsCapable: &yes}); err != nil {
		t.Fatal(err)
	}
	policy := protocol.ConversionPolicy{SchemaVersion: protocol.ConversionPolicySchemaVersion, ID: "probe-policy", Name: "probe", Mode: "compatible", Rules: []protocol.ConversionRule{{ID: "configured-fallback", Order: 900, Enabled: true, Phase: protocol.ConversionRequest, Match: protocol.ConversionMatch{TargetFamily: "gemini", NodeKind: protocol.ToolCallNode}, Action: "provider_signature", Value: protocol.StringValue("probe-only-value")}}}
	draft, err := s.store.SaveConversionDraft(t.Context(), policy, "")
	if err != nil {
		t.Fatal(err)
	}
	call := func() *httptest.ResponseRecorder {
		c, rec := adminProtocolContext("POST", "/probe-signature", fmt.Sprintf(`{"hash":%q,"ruleId":"configured-fallback","ingressId":"anthropic-messages","sourceId":"gateway-source","modelId":"upstream-model"}`, draft.Hash))
		c.Set("requestID", "signature-probe-fixture")
		addTestParam(c, "policyId", policy.ID)
		ctx, trace := protocol.ObserveMaterialization(contextForTest(c))
		s.adminConversionSignatureProbe(ctx, c)
		flushTestResponse(c)
		calls, vm := trace.Counts(), trace.DocumentExpressions()
		for _, direction := range []protocol.Direction{protocol.EncodeRequest, protocol.DecodeResponse} {
			if direction == protocol.DecodeResponse && !accept.Load() {
				if calls[direction] != 0 {
					t.Fatalf("refused signature was decoded as a success response: %v", calls)
				}
				continue
			}
			if count := vm[direction]; calls[direction] != 1 || count.Instructions == 0 || count.LegacyNodes != 0 {
				t.Fatalf("signature probe did not execute the typed VM once in %s: calls=%v instructions=%+v", direction, calls, count)
			}
		}
		return rec
	}
	if rec := call(); rec.Code != 400 {
		t.Fatal(rec.Code, rec.Body)
	}
	models, _ := s.store.ListModels(t.Context())
	ref := modelReference(models[0])
	scope, _ := s.providerEvidenceScope(ref)
	conversion, err := protocol.ResolveConversion(protocol.DefaultConversionPolicy(ingress, upstream), policy)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := s.store.ConversionProviderEvidence(t.Context(), conversion.Hash, scope, upstream.Hash(), time.Now().Unix())
	if err != nil || len(proof) != 0 {
		t.Fatal(proof, err)
	}
	accept.Store(true)
	if rec := call(); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body)
	}
	if calls.Load() != 2 {
		t.Fatal(calls.Load())
	}
	proof, err = s.store.ConversionProviderEvidence(t.Context(), conversion.Hash, scope, upstream.Hash(), time.Now().Unix())
	if err != nil || !proof["configured-fallback"] {
		t.Fatal(proof, err)
	}
	proof, err = s.store.ConversionProviderEvidence(t.Context(), conversion.Hash, "different-account", upstream.Hash(), time.Now().Unix())
	if err != nil || len(proof) > 0 {
		t.Fatal(proof, err)
	}
	keys := []storage.SourceAPIKey{{Value: "first-test-key"}, {Value: "second-test-key"}, {Value: "disabled-test-key", Disabled: true}}
	if err := s.store.UpdateSourceAPIKeys(t.Context(), "gateway-source", keys); err != nil {
		t.Fatal(err)
	}
	keyCall := func(index int) *httptest.ResponseRecorder {
		c, rec := adminProtocolContext("POST", "/probe-signature", fmt.Sprintf(`{"hash":%q,"ruleId":"configured-fallback","ingressId":"anthropic-messages","sourceId":"gateway-source","modelId":"upstream-model","keyIndex":%d}`, draft.Hash, index))
		c.Set("requestID", "signature-key-probe-fixture")
		addTestParam(c, "policyId", policy.ID)
		s.adminConversionSignatureProbe(contextForTest(c), c)
		flushTestResponse(c)
		return rec
	}
	for _, index := range []int{-1, 2, 3} {
		if rec := keyCall(index); rec.Code != 400 {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("invalid key selection reached upstream")
	}
	wantKey.Store(keys[1].Value)
	if rec := keyCall(1); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body)
	}
	for i, key := range keys[:2] {
		ref.APIKey = key.Value
		scope, _ := s.providerEvidenceScope(ref)
		proof, err := s.store.ConversionProviderEvidence(t.Context(), conversion.Hash, scope, upstream.Hash(), time.Now().Unix())
		if err != nil || proof["configured-fallback"] != (i == 1) {
			t.Fatal("probe proof escaped selected account", i, proof, err)
		}
	}
}

// 启动期为每个 入口协议 × 模型 × 操作 解析一次转换策略；层内容相同的解析共用同一个编译结果，
// 层不同的解析各得其果。
func TestGatewayConversionMemoSharesEqualLayers(t *testing.T) {
	s := newAgentIntegrationServer(t)
	seedAgentModelPlatform(t, s, "http://127.0.0.1:9", protocol.PresetChatCompletionsID)
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	policies, bindings, _, err := s.store.ConversionSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	chat, _ := service.View().Pin(protocol.PresetChatCompletionsID)
	anthropic, _ := service.View().Pin(protocol.PresetAnthropicID)
	resolve := func(model config.ModelRef, upstream *protocol.Compiled) *protocol.CompiledConversion {
		conversion, err := resolveGatewayConversion(policies, bindings, chat, upstream, model, "generate", protocol.SSE)
		if err != nil {
			t.Fatal(err)
		}
		return conversion
	}
	first := resolve(config.ModelRef{ID: "a", Name: "model-a", SourceID: "s1"}, anthropic)
	second := resolve(config.ModelRef{ID: "b", Name: "model-b", SourceID: "s1"}, anthropic)
	if second == first {
		t.Fatal("resolveGatewayConversion must return isolated ForExecution shells, not aliased mutable pointers")
	}
	if second.Hash != first.Hash || len(first.Policy.Rules) == 0 || &second.Policy.Rules[0] != &first.Policy.Rules[0] {
		t.Fatal("models of one source compiled the same conversion twice instead of sharing backing plans")
	}
	if other := resolve(config.ModelRef{ID: "a", Name: "model-a", SourceID: "s1"}, chat); other.Hash == first.Hash {
		t.Fatal("different policy layers shared one conversion")
	}
}

func TestGatewayConversionMemoIsolatesProviderEvidence(t *testing.T) {
	s := newAgentIntegrationServer(t)
	seedAgentModelPlatform(t, s, "http://127.0.0.1:9", protocol.PresetChatCompletionsID)
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	policies, bindings, _, err := s.store.ConversionSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	chat, _ := service.View().Pin(protocol.PresetChatCompletionsID)
	anthropic, _ := service.View().Pin(protocol.PresetAnthropicID)

	const workers = 16
	errs := make(chan error, workers)
	for i := range workers {
		go func(idx int) {
			model := config.ModelRef{ID: fmt.Sprintf("m-%d", idx), Name: fmt.Sprintf("model-%d", idx), SourceID: "s1"}
			conv, err := resolveGatewayConversion(policies, bindings, chat, anthropic, model, "generate", protocol.SSE)
			if err != nil {
				errs <- err
				return
			}
			if conv.VerifiedProviderRules != nil {
				errs <- fmt.Errorf("worker %d observed leaked VerifiedProviderRules: %+v", idx, conv.VerifiedProviderRules)
				return
			}
			conv.VerifiedProviderRules = map[string]bool{fmt.Sprintf("rule-%d", idx): true}
			errs <- nil
		}(i)
	}
	for range workers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

func parseSSEDataFrames(body string) []string {
	var frames []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		frames = append(frames, payload)
	}
	return frames
}

func enableGatewayTestModelTools(t *testing.T, s *Server) {
	t.Helper()
	yes := true
	updated, err := s.store.UpdateModel(t.Context(), "upstream-model", "gateway-source", storage.ModelPatch{ToolsCapable: &yes})
	if err != nil || !updated {
		t.Fatalf("failed to enable tools on test model: updated=%v err=%v", updated, err)
	}
	if err := s.store.UpsertGroup(t.Context(), storage.ModelGroup{
		ID:           "gateway-group",
		Name:         "group",
		Enabled:      true,
		Models:       []string{"gateway-source:upstream-model"},
		Strategy:     "sequential",
		ToolsCapable: true,
	}); err != nil {
		t.Fatal(err)
	}
	s.invalidateRouteCache()
}

func TestGeminiIngressResponsesEncryptedReasoningJSONAndSSE(t *testing.T) {
	t.Parallel()
	const (
		jsonEncrypted = "enc_gemini_json_v1"
		sseEncrypted  = "enc_gemini_sse_v1"
		turn1ReqBody  = `{"contents":[{"role":"user","parts":[{"text":"Check weather in Tokyo"}]}],"tools":[{"functionDeclarations":[{"name":"get_weather","description":"Get weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}]}`
	)
	for _, isStream := range []bool{false, true} {
		mode := "json"
		if isStream {
			mode = "sse"
		}
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s, _ := newProtocolAdminTestServer(t)
			activateDiscoveryPresets(t, s)
			service, err := s.protocolService()
			if err != nil {
				t.Fatal(err)
			}
			upstream, ok := service.Pin(protocol.PresetResponsesID)
			if !ok {
				t.Fatal("missing openai-responses preset")
			}
			encryptedToken := jsonEncrypted
			if isStream {
				encryptedToken = sseEncrypted
			}
			var calls atomic.Int32
			var capturedTurn2Req string
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), protocol.ContinuationPrefix) {
					t.Errorf("gateway continuation carrier leaked upstream on call %d: %s", call, string(raw))
				}
				if call == 2 {
					capturedTurn2Req = string(raw)
				}
				if isStream {
					w.Header().Set("Content-Type", "text/event-stream")
					if call == 1 {
						frames := []string{
							`{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","status":"in_progress","model":"upstream-model","output":[]}}`,
							`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
							`{"type":"response.content_part.added","sequence_number":2,"item_id":"rs_1","output_index":0,"content_index":0,"part":{"type":"reasoning_text","text":""}}`,
							`{"type":"response.reasoning_text.delta","sequence_number":3,"item_id":"rs_1","output_index":0,"content_index":0,"delta":"checking Tokyo weather"}`,
							`{"type":"response.reasoning_text.done","sequence_number":4,"item_id":"rs_1","output_index":0,"content_index":0,"text":"checking Tokyo weather"}`,
							`{"type":"response.content_part.done","sequence_number":5,"item_id":"rs_1","output_index":0,"content_index":0,"part":{"type":"reasoning_text","text":"checking Tokyo weather"}}`,
							fmt.Sprintf(`{"type":"response.output_item.done","sequence_number":6,"output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"checking Tokyo weather"}],"encrypted_content":%q}}`, encryptedToken),
							`{"type":"response.output_item.added","sequence_number":7,"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"","status":"in_progress"}}`,
							`{"type":"response.function_call_arguments.delta","sequence_number":8,"item_id":"fc_1","output_index":1,"delta":"{\"city\":\"Tokyo\"}"}`,
							`{"type":"response.function_call_arguments.done","sequence_number":9,"item_id":"fc_1","output_index":1,"arguments":"{\"city\":\"Tokyo\"}"}`,
							`{"type":"response.output_item.done","sequence_number":10,"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Tokyo\"}","status":"completed"}}`,
							fmt.Sprintf(`{"type":"response.completed","sequence_number":11,"response":{"id":"resp_1","object":"response","status":"completed","model":"upstream-model","output":[{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"checking Tokyo weather"}],"encrypted_content":%q},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Tokyo\"}","status":"completed"}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`, encryptedToken),
						}
						for _, frame := range frames {
							_, _ = io.WriteString(w, "data: "+frame+"\n\n")
						}
						return
					}
					frames := []string{
						`{"type":"response.created","sequence_number":0,"response":{"id":"resp_2","object":"response","status":"in_progress","model":"upstream-model","output":[]}}`,
						`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_2","role":"assistant","status":"in_progress","content":[]}}`,
						`{"type":"response.content_part.added","sequence_number":2,"item_id":"msg_2","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`,
						`{"type":"response.output_text.delta","sequence_number":3,"item_id":"msg_2","output_index":0,"content_index":0,"delta":"Sunny 22C"}`,
						`{"type":"response.output_text.done","sequence_number":4,"item_id":"msg_2","output_index":0,"content_index":0,"text":"Sunny 22C"}`,
						`{"type":"response.content_part.done","sequence_number":5,"item_id":"msg_2","output_index":0,"content_index":0,"part":{"type":"output_text","text":"Sunny 22C"}}`,
						`{"type":"response.output_item.done","sequence_number":6,"output_index":0,"item":{"type":"message","id":"msg_2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Sunny 22C"}]}}`,
						`{"type":"response.completed","sequence_number":7,"response":{"id":"resp_2","object":"response","status":"completed","model":"upstream-model","output":[{"type":"message","id":"msg_2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Sunny 22C"}]}],"usage":{"input_tokens":12,"output_tokens":4,"total_tokens":16}}}`,
					}
					for _, frame := range frames {
						_, _ = io.WriteString(w, "data: "+frame+"\n\n")
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if call == 1 {
					_, _ = io.WriteString(w, fmt.Sprintf(`{"id":"resp_1","object":"response","status":"completed","model":"upstream-model","output":[{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"checking Tokyo weather"}],"encrypted_content":%q},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Tokyo\"}","status":"completed"}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`, encryptedToken))
					return
				}
				_, _ = io.WriteString(w, `{"id":"resp_2","object":"response","status":"completed","model":"upstream-model","output":[{"type":"message","id":"msg_2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Sunny 22C"}]}],"usage":{"input_tokens":12,"output_tokens":4,"total_tokens":16}}`)
			}))
			defer provider.Close()
			setupGatewayModel(t, s, upstream, provider.URL)
			enableGatewayTestModelTools(t, s)

			endpoint := "/gateway/google-generate-content/v1beta/models/group:generateContent"
			if isStream {
				endpoint = "/gateway/google-generate-content/v1beta/models/group:streamGenerateContent?alt=sse"
			}
			callGateway := func(body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer gateway-test-token")
				req.Header.Set("Content-Type", "application/json")
				// Deliberately omit x-elysia-session-id to assert stateless client-carrier recovery.
				rec := httptest.NewRecorder()
				serveTestHTTP(s.engine, rec, req)
				return rec
			}

			first := callGateway(turn1ReqBody)
			if first.Code != http.StatusOK {
				t.Fatalf("turn 1 HTTP %d: %s", first.Code, first.Body.String())
			}

			type geminiCandidate struct {
				Content struct {
					Role  string            `json:"role"`
					Parts []json.RawMessage `json:"parts"`
				} `json:"content"`
			}
			type geminiResponse struct {
				Candidates []geminiCandidate `json:"candidates"`
			}

			var collectedParts []json.RawMessage
			if isStream {
				frames := parseSSEDataFrames(first.Body.String())
				if len(frames) == 0 {
					t.Fatalf("expected SSE frames, got: %s", first.Body.String())
				}
				type geminiPart struct {
					Text             *string          `json:"text,omitempty"`
					Thought          bool             `json:"thought,omitempty"`
					ThoughtSignature string           `json:"thoughtSignature,omitempty"`
					FunctionCall     *json.RawMessage `json:"functionCall,omitempty"`
				}
				var merged []geminiPart
				for _, frame := range frames {
					var chunk geminiResponse
					if err := sonic.ConfigStd.Unmarshal([]byte(frame), &chunk); err != nil {
						t.Fatalf("invalid SSE JSON frame %q: %v", frame, err)
					}
					if len(chunk.Candidates) == 0 {
						continue
					}
					for _, rawPart := range chunk.Candidates[0].Content.Parts {
						var part geminiPart
						if err := sonic.ConfigStd.Unmarshal(rawPart, &part); err != nil {
							t.Fatal(err)
						}
						// Gemini SSE clients merge consecutive text/thought deltas without signatures into one part.
						if part.Text != nil && part.ThoughtSignature == "" && part.FunctionCall == nil && len(merged) > 0 {
							last := &merged[len(merged)-1]
							if last.Text != nil && last.Thought == part.Thought && last.ThoughtSignature == "" && last.FunctionCall == nil {
								combined := *last.Text + *part.Text
								last.Text = &combined
								continue
							}
						}
						merged = append(merged, part)
					}
				}
				for _, part := range merged {
					rawPart, err := sonic.ConfigStd.Marshal(part)
					if err != nil {
						t.Fatal(err)
					}
					collectedParts = append(collectedParts, rawPart)
				}
			} else {
				var resp geminiResponse
				if err := sonic.ConfigStd.Unmarshal(first.Body.Bytes(), &resp); err != nil {
					t.Fatalf("invalid JSON response %q: %v", first.Body.String(), err)
				}
				if len(resp.Candidates) == 0 {
					t.Fatalf("expected candidate in response: %s", first.Body.String())
				}
				collectedParts = resp.Candidates[0].Content.Parts
			}

			partsRaw, err := sonic.ConfigStd.Marshal(collectedParts)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(partsRaw), protocol.ContinuationPrefix) {
				t.Fatalf("expected Gemini thoughtSignature continuation carrier in parts, got: %s", string(partsRaw))
			}

			turn2Body := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":"Check weather in Tokyo"}]},{"role":"model","parts":%s},{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"get_weather","response":{"temp":"22C"}}}]}],"tools":[{"functionDeclarations":[{"name":"get_weather","description":"Get weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}]}`, string(partsRaw))
			second := callGateway(turn2Body)
			if second.Code != http.StatusOK {
				t.Fatalf("turn 2 HTTP %d: %s", second.Code, second.Body.String())
			}
			if calls.Load() != 2 {
				t.Fatalf("expected 2 upstream calls, got %d", calls.Load())
			}
			if !strings.Contains(capturedTurn2Req, fmt.Sprintf(`"encrypted_content":%q`, encryptedToken)) {
				t.Fatalf("expected restored encrypted_content %q in upstream turn 2 request, got: %s", encryptedToken, capturedTurn2Req)
			}
		})
	}
}

func TestAnthropicIngressResponsesEmptyEncryptedReasoningToolRoundtrip(t *testing.T) {
	t.Parallel()
	const (
		jsonEncrypted = "enc_empty_reasoning_json_v1"
		sseEncrypted  = "enc_empty_reasoning_sse_v1"
	)
	for _, isStream := range []bool{false, true} {
		mode := "json"
		if isStream {
			mode = "sse"
		}
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s, _ := newProtocolAdminTestServer(t)
			activateDiscoveryPresets(t, s)
			service, err := s.protocolService()
			if err != nil {
				t.Fatal(err)
			}
			upstream, ok := service.Pin(protocol.PresetResponsesID)
			if !ok {
				t.Fatal("missing openai-responses preset")
			}
			ingress, ok := service.Pin(protocol.PresetAnthropicID)
			if !ok {
				t.Fatal("missing anthropic preset")
			}
			encryptedToken := jsonEncrypted
			if isStream {
				encryptedToken = sseEncrypted
			}
			var calls atomic.Int32
			var capturedTurn2Req string
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), protocol.ContinuationPrefix) {
					t.Errorf("gateway continuation carrier leaked upstream on call %d: %s", call, string(raw))
				}
				if call == 2 {
					capturedTurn2Req = string(raw)
				}
				if isStream {
					w.Header().Set("Content-Type", "text/event-stream")
					if call == 1 {
						frames := []string{
							`{"type":"response.created","sequence_number":0,"response":{"id":"resp_e1","object":"response","status":"in_progress","model":"upstream-model","output":[]}}`,
							`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"reasoning","id":"rs_e1","summary":[],"content":[]}}`,
							fmt.Sprintf(`{"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"type":"reasoning","id":"rs_e1","summary":[],"content":[],"encrypted_content":%q}}`, encryptedToken),
							`{"type":"response.output_item.added","sequence_number":3,"output_index":1,"item":{"type":"function_call","id":"fc_e1","call_id":"call_e1","name":"get_weather","arguments":"","status":"in_progress"}}`,
							`{"type":"response.function_call_arguments.delta","sequence_number":4,"item_id":"fc_e1","output_index":1,"delta":"{\"city\":\"Kyoto\"}"}`,
							`{"type":"response.function_call_arguments.done","sequence_number":5,"item_id":"fc_e1","output_index":1,"arguments":"{\"city\":\"Kyoto\"}"}`,
							`{"type":"response.output_item.done","sequence_number":6,"output_index":1,"item":{"type":"function_call","id":"fc_e1","call_id":"call_e1","name":"get_weather","arguments":"{\"city\":\"Kyoto\"}","status":"completed"}}`,
							fmt.Sprintf(`{"type":"response.completed","sequence_number":7,"response":{"id":"resp_e1","object":"response","status":"completed","model":"upstream-model","output":[{"type":"reasoning","id":"rs_e1","summary":[],"content":[],"encrypted_content":%q},{"type":"function_call","id":"fc_e1","call_id":"call_e1","name":"get_weather","arguments":"{\"city\":\"Kyoto\"}","status":"completed"}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`, encryptedToken),
						}
						for _, frame := range frames {
							_, _ = io.WriteString(w, "data: "+frame+"\n\n")
						}
						return
					}
					frames := []string{
						`{"type":"response.created","sequence_number":0,"response":{"id":"resp_e2","object":"response","status":"in_progress","model":"upstream-model","output":[]}}`,
						`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_e2","role":"assistant","status":"in_progress","content":[]}}`,
						`{"type":"response.content_part.added","sequence_number":2,"item_id":"msg_e2","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`,
						`{"type":"response.output_text.delta","sequence_number":3,"item_id":"msg_e2","output_index":0,"content_index":0,"delta":"Cloudy 18C"}`,
						`{"type":"response.output_text.done","sequence_number":4,"item_id":"msg_e2","output_index":0,"content_index":0,"text":"Cloudy 18C"}`,
						`{"type":"response.content_part.done","sequence_number":5,"item_id":"msg_e2","output_index":0,"content_index":0,"part":{"type":"output_text","text":"Cloudy 18C"}}`,
						`{"type":"response.output_item.done","sequence_number":6,"output_index":0,"item":{"type":"message","id":"msg_e2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Cloudy 18C"}]}}`,
						`{"type":"response.completed","sequence_number":7,"response":{"id":"resp_e2","object":"response","status":"completed","model":"upstream-model","output":[{"type":"message","id":"msg_e2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Cloudy 18C"}]}],"usage":{"input_tokens":12,"output_tokens":4,"total_tokens":16}}}`,
					}
					for _, frame := range frames {
						_, _ = io.WriteString(w, "data: "+frame+"\n\n")
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if call == 1 {
					_, _ = io.WriteString(w, fmt.Sprintf(`{"id":"resp_e1","object":"response","status":"completed","model":"upstream-model","output":[{"type":"reasoning","id":"rs_e1","summary":[],"content":[],"encrypted_content":%q},{"type":"function_call","id":"fc_e1","call_id":"call_e1","name":"get_weather","arguments":"{\"city\":\"Kyoto\"}","status":"completed"}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`, encryptedToken))
					return
				}
				_, _ = io.WriteString(w, `{"id":"resp_e2","object":"response","status":"completed","model":"upstream-model","output":[{"type":"message","id":"msg_e2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Cloudy 18C"}]}],"usage":{"input_tokens":12,"output_tokens":4,"total_tokens":16}}`)
			}))
			defer provider.Close()
			setupGatewayModel(t, s, upstream, provider.URL)
			enableGatewayTestModelTools(t, s)

			callAnthropic := func(body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/gateway/anthropic-messages/v1/messages", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer gateway-test-token")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				serveTestHTTP(s.engine, rec, req)
				return rec
			}

			turn1Body := fmt.Sprintf(`{"model":"group","max_tokens":128,"stream":%t,"tools":[{"name":"get_weather","description":"Get weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],"messages":[{"role":"user","content":"Weather in Kyoto?"}]}`, isStream)
			first := callAnthropic(turn1Body)
			if first.Code != http.StatusOK || first.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
				t.Fatalf("turn 1 failed: HTTP %d trailer=%q body=%s", first.Code, first.Result().Trailer.Get(gatewayStreamErrorTrailer), first.Body.String())
			}

			var assistantContent json.RawMessage
			if isStream {
				scope := protocol.Scope{Provider: "fixture", Account: "fixture", Model: "group"}
				response := collectPackageGatewayReply(t, ingress, first, true, scope)
				wire, err := ingress.EncodeResponse(t.Context(), response, protocol.EvaluationContext{Scope: scope})
				if err != nil {
					t.Fatal(err)
				}
				var decoded struct {
					Content json.RawMessage `json:"content"`
				}
				if err := sonic.ConfigStd.Unmarshal(wire, &decoded); err != nil {
					t.Fatal(err)
				}
				assistantContent = decoded.Content
			} else {
				var decoded struct {
					Content []struct {
						Type      string `json:"type"`
						Signature string `json:"signature"`
					} `json:"content"`
					RawContent json.RawMessage
				}
				var rawResp struct {
					Content json.RawMessage `json:"content"`
				}
				if err := sonic.ConfigStd.Unmarshal(first.Body.Bytes(), &rawResp); err != nil {
					t.Fatal(err)
				}
				if err := sonic.ConfigStd.Unmarshal(rawResp.Content, &decoded.Content); err != nil {
					t.Fatal(err)
				}
				carrierIdx, toolUseIdx := -1, -1
				for i, block := range decoded.Content {
					if block.Type == "thinking" && strings.HasPrefix(block.Signature, protocol.ContinuationPrefix) && carrierIdx == -1 {
						carrierIdx = i
					}
					if block.Type == "tool_use" && toolUseIdx == -1 {
						toolUseIdx = i
					}
				}
				if carrierIdx == -1 || toolUseIdx == -1 || carrierIdx > toolUseIdx {
					t.Fatalf("expected thinking carrier before tool_use in JSON response, got carrierIdx=%d toolUseIdx=%d content=%s", carrierIdx, toolUseIdx, string(rawResp.Content))
				}
				assistantContent = rawResp.Content
			}

			if !strings.Contains(string(assistantContent), protocol.ContinuationPrefix) {
				t.Fatalf("expected continuation carrier in assistant content: %s", string(assistantContent))
			}

			turn2Body := fmt.Sprintf(`{"model":"group","max_tokens":128,"stream":%t,"tools":[{"name":"get_weather","description":"Get weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],"messages":[{"role":"user","content":"Weather in Kyoto?"},{"role":"assistant","content":%s},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_e1","content":"18C cloudy"}]}]}`, isStream, string(assistantContent))
			second := callAnthropic(turn2Body)
			if second.Code != http.StatusOK || second.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
				t.Fatalf("turn 2 failed: HTTP %d trailer=%q body=%s", second.Code, second.Result().Trailer.Get(gatewayStreamErrorTrailer), second.Body.String())
			}
			if calls.Load() != 2 {
				t.Fatalf("expected 2 upstream calls, got %d", calls.Load())
			}
			if !strings.Contains(capturedTurn2Req, fmt.Sprintf(`"encrypted_content":%q`, encryptedToken)) {
				t.Fatalf("expected restored encrypted_content %q in upstream turn 2 request, got: %s", encryptedToken, capturedTurn2Req)
			}
		})
	}
}

func TestChatIngressAnthropicSSEEmptyThinkingContinuationRoundtrip(t *testing.T) {
	t.Parallel()
	const (
		emptyThinkingSig = "sig_claude_empty_thinking_v1"
		turn1ReqBody     = `{"model":"group","stream":true,"stream_options":{"include_usage":true},"reasoning_effort":"low","messages":[{"role":"user","content":"Call audit_echo twice"}],"tools":[{"type":"function","function":{"name":"audit_echo","description":"Echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}}]}`
	)
	s, _ := newProtocolAdminTestServer(t)
	activateDiscoveryPresets(t, s)
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	upstream, ok := service.Pin(protocol.PresetAnthropicID)
	if !ok {
		t.Fatal("missing anthropic preset")
	}

	var calls atomic.Int32
	var capturedTurn2Req string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), protocol.ContinuationPrefix) {
			t.Errorf("continuation carrier leaked upstream on call %d: %s", call, string(raw))
		}
		if call == 2 {
			capturedTurn2Req = string(raw)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if call == 1 {
			frames := []string{
				`{"type":"message_start","message":{"id":"msg_empty_think_1","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
				fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":%q}}`, emptyThinkingSig),
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_7","name":"audit_echo","input":{}}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"value\":7}"}}`,
				`{"type":"content_block_stop","index":1}`,
				`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_8","name":"audit_echo","input":{}}}`,
				`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"value\":8}"}}`,
				`{"type":"content_block_stop","index":2}`,
				`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":30}}`,
				`{"type":"message_stop"}`,
			}
			for _, f := range frames {
				_, _ = io.WriteString(w, "data: "+f+"\n\n")
			}
			return
		}
		frames := []string{
			`{"type":"message_start","message":{"id":"msg_empty_think_2","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":20,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":4}}`,
			`{"type":"message_stop"}`,
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, "data: "+f+"\n\n")
		}
	}))
	defer provider.Close()
	setupGatewayModel(t, s, upstream, provider.URL)
	enableGatewayTestModelTools(t, s)

	callChat := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/gateway/openai-chat-completions/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer gateway-test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		serveTestHTTP(s.engine, rec, req)
		return rec
	}

	first := callChat(turn1ReqBody)
	if first.Code != http.StatusOK || first.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
		t.Fatalf("turn 1 failed: HTTP %d trailer=%q body=%s", first.Code, first.Result().Trailer.Get(gatewayStreamErrorTrailer), first.Body.String())
	}
	var carriers []string
	for _, frame := range parseSSEDataFrames(first.Body.String()) {
		var chunk struct {
			Choices []struct {
				Delta struct {
					Continuation []string `json:"elysia_continuation"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := sonic.ConfigStd.Unmarshal([]byte(frame), &chunk); err != nil {
			t.Fatal(err)
		}
		if len(chunk.Choices) > 0 && len(chunk.Choices[0].Delta.Continuation) > 0 {
			carriers = append(carriers, chunk.Choices[0].Delta.Continuation...)
		}
	}
	if len(carriers) == 0 {
		t.Fatalf("expected elysia_continuation carrier in chat SSE response: %s", first.Body.String())
	}
	carriersJSON, err := sonic.ConfigStd.Marshal(carriers)
	if err != nil {
		t.Fatal(err)
	}

	turn2Body := fmt.Sprintf(`{"model":"group","stream":true,"stream_options":{"include_usage":true},"reasoning_effort":"low","messages":[{"role":"user","content":"Call audit_echo twice"},{"role":"assistant","content":"","elysia_continuation":%s,"tool_calls":[{"id":"toolu_7","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":7}"}},{"id":"toolu_8","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":8}"}}]},{"role":"tool","tool_call_id":"toolu_7","content":"{\"value\":7}"},{"role":"tool","tool_call_id":"toolu_8","content":"{\"value\":8}"}],"tools":[{"type":"function","function":{"name":"audit_echo","description":"Echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}}]}`, string(carriersJSON))
	second := callChat(turn2Body)
	if second.Code != http.StatusOK || second.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
		t.Fatalf("turn 2 failed: HTTP %d trailer=%q body=%s", second.Code, second.Result().Trailer.Get(gatewayStreamErrorTrailer), second.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 upstream calls, got %d", calls.Load())
	}
	if !strings.Contains(capturedTurn2Req, fmt.Sprintf(`"signature":%q`, emptyThinkingSig)) {
		t.Fatalf("expected restored thinking signature %q in upstream turn 2 request, got: %s", emptyThinkingSig, capturedTurn2Req)
	}
	sigIdx := strings.Index(capturedTurn2Req, fmt.Sprintf(`"signature":%q`, emptyThinkingSig))
	toolIdx := strings.Index(capturedTurn2Req, `"toolu_7"`)
	if sigIdx == -1 || toolIdx == -1 || sigIdx > toolIdx {
		t.Fatalf("expected restored thinking block before tool_use in upstream request: %s", capturedTurn2Req)
	}
}

func TestGeminiIngressAnthropicSSEFoldedSignatureAndEmptyThinking(t *testing.T) {
	t.Parallel()
	const turn1ReqBody = `{"contents":[{"role":"user","parts":[{"text":"Call audit_echo"}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingBudget":1024}},"tools":[{"functionDeclarations":[{"name":"audit_echo","description":"Echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}]}]}`

	for _, tc := range []struct {
		name         string
		thinkingText string
		signature    string
		mergeThought bool
	}{
		{name: "nonempty_thinking_folded_onto_functionCall", thinkingText: "planning tool call", signature: "sig_gemini_folded_v1", mergeThought: true},
		{name: "unmerged_thought_chunks_folded_onto_functionCall", thinkingText: "part one of thinking|part two of thinking", signature: "sig_gemini_split_v1", mergeThought: false},
		{name: "empty_thinking_folded_onto_functionCall", thinkingText: "", signature: "sig_gemini_empty_v1", mergeThought: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _ := newProtocolAdminTestServer(t)
			activateDiscoveryPresets(t, s)
			service, err := s.protocolService()
			if err != nil {
				t.Fatal(err)
			}
			upstream, ok := service.Pin(protocol.PresetAnthropicID)
			if !ok {
				t.Fatal("missing anthropic preset")
			}

			var calls atomic.Int32
			var capturedTurn2Req string
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), protocol.ContinuationPrefix) {
					t.Errorf("continuation carrier leaked upstream on call %d: %s", call, string(raw))
				}
				if call == 2 {
					capturedTurn2Req = string(raw)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if call == 1 {
					frames := []string{
						`{"type":"message_start","message":{"id":"msg_gem_1","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}`,
						`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
					}
					if tc.thinkingText != "" {
						for _, chunk := range strings.Split(tc.thinkingText, "|") {
							frames = append(frames, fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":%q}}`, chunk))
						}
					}
					frames = append(frames,
						fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":%q}}`, tc.signature),
						`{"type":"content_block_stop","index":0}`,
						`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_g1","name":"audit_echo","input":{}}}`,
						`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"value\":7}"}}`,
						`{"type":"content_block_stop","index":1}`,
						`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":20}}`,
						`{"type":"message_stop"}`,
					)
					for _, f := range frames {
						_, _ = io.WriteString(w, "data: "+f+"\n\n")
					}
					return
				}
				frames := []string{
					`{"type":"message_start","message":{"id":"msg_gem_2","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":20,"output_tokens":1}}}`,
					`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
					`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"all done"}}`,
					`{"type":"content_block_stop","index":0}`,
					`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`,
					`{"type":"message_stop"}`,
				}
				for _, f := range frames {
					_, _ = io.WriteString(w, "data: "+f+"\n\n")
				}
			}))
			defer provider.Close()
			setupGatewayModel(t, s, upstream, provider.URL)
			enableGatewayTestModelTools(t, s)

			callGemini := func(body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/gateway/google-generate-content/v1beta/models/group:streamGenerateContent?alt=sse", strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer gateway-test-token")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				serveTestHTTP(s.engine, rec, req)
				return rec
			}

			first := callGemini(turn1ReqBody)
			if first.Code != http.StatusOK || first.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
				t.Fatalf("turn 1 failed: HTTP %d trailer=%q body=%s", first.Code, first.Result().Trailer.Get(gatewayStreamErrorTrailer), first.Body.String())
			}

			// Aggregate Gemini SSE parts the exact way protocol-audit / Gemini clients fold
			// trailing empty-text thoughtSignature parts onto the preceding part.
			type geminiPart struct {
				Text             *string          `json:"text,omitempty"`
				Thought          *bool            `json:"thought,omitempty"`
				ThoughtSignature string           `json:"thoughtSignature,omitempty"`
				FunctionCall     *json.RawMessage `json:"functionCall,omitempty"`
			}
			var assembled []geminiPart
			for _, frame := range parseSSEDataFrames(first.Body.String()) {
				var chunk struct {
					Candidates []struct {
						Content struct {
							Parts []geminiPart `json:"parts"`
						} `json:"content"`
					} `json:"candidates"`
				}
				if err := sonic.ConfigStd.Unmarshal([]byte(frame), &chunk); err != nil {
					t.Fatal(err)
				}
				if len(chunk.Candidates) == 0 {
					continue
				}
				for _, part := range chunk.Candidates[0].Content.Parts {
					isEmptyText := part.Text == nil || *part.Text == ""
					if part.FunctionCall == nil && isEmptyText && part.ThoughtSignature != "" {
						if len(assembled) == 0 {
							t.Fatalf("carrier arrived with no preceding part: %s", frame)
						}
						prev := &assembled[len(assembled)-1]
						if part.Thought != nil && (prev.Thought == nil || *part.Thought != *prev.Thought) {
							t.Fatalf("carrier thought=%v disagrees with previous part thought=%v", *part.Thought, prev.Thought)
						}
						prev.ThoughtSignature = part.ThoughtSignature
						continue
					}
					if part.FunctionCall == nil && isEmptyText && part.ThoughtSignature == "" {
						continue
					}
					if tc.mergeThought && part.Text != nil && part.FunctionCall == nil && len(assembled) > 0 {
						prev := &assembled[len(assembled)-1]
						prevThought := prev.Thought != nil && *prev.Thought
						curThought := part.Thought != nil && *part.Thought
						if prev.Text != nil && prev.FunctionCall == nil && prev.ThoughtSignature == "" && prevThought == curThought {
							combined := *prev.Text + *part.Text
							prev.Text = &combined
							continue
						}
					}
					assembled = append(assembled, part)
				}
			}
			partsJSON, err := sonic.ConfigStd.Marshal(assembled)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(partsJSON), protocol.ContinuationPrefix) {
				t.Fatalf("expected folded continuation carrier in assembled Gemini parts: %s", string(partsJSON))
			}

			turn2Body := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":"Call audit_echo"}]},{"role":"model","parts":%s},{"role":"user","parts":[{"functionResponse":{"id":"toolu_g1","name":"audit_echo","response":{"value":7}}}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingBudget":1024}},"tools":[{"functionDeclarations":[{"name":"audit_echo","description":"Echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}]}]}`, string(partsJSON))
			second := callGemini(turn2Body)
			if second.Code != http.StatusOK || second.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
				t.Fatalf("turn 2 failed: HTTP %d trailer=%q body=%s", second.Code, second.Result().Trailer.Get(gatewayStreamErrorTrailer), second.Body.String())
			}
			if calls.Load() != 2 {
				t.Fatalf("expected 2 upstream calls, got %d", calls.Load())
			}
			if !strings.Contains(capturedTurn2Req, fmt.Sprintf(`"signature":%q`, tc.signature)) {
				t.Fatalf("expected restored signature %q in upstream turn 2 request, got: %s", tc.signature, capturedTurn2Req)
			}
			if !strings.Contains(capturedTurn2Req, `"toolu_g1"`) {
				t.Fatalf("expected functionCall preserved after stripping folded thoughtSignature carrier, got: %s", capturedTurn2Req)
			}
		})
	}
}

func TestCrossProtocolResponsesSummaryContinuationRoundtrip(t *testing.T) {
	t.Parallel()
	const (
		encryptedSecret = "enc_summary_secret_token"
		part1Text       = "**Plan**"
		part2Text       = "**Call tool**"
		joinedSummary   = "**Plan**\n\n**Call tool**"
		callID          = "call_sum_1"
	)

	newResponsesSummaryProvider := func(t *testing.T, calls *atomic.Int32, turn2Req *string) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			call := calls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), protocol.ContinuationPrefix) {
				t.Errorf("continuation carrier leaked upstream on call %d: %s", call, string(raw))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if call == 1 {
				frames := []string{
					`{"type":"response.created","sequence_number":0,"response":{"id":"resp_sum_rt_1","object":"response","status":"in_progress","output":[]}}`,
					`{"type":"codex.response.metadata","sequence_number":1}`,
					`{"type":"response.in_progress","sequence_number":2,"response":{"id":"resp_sum_rt_1","object":"response","status":"in_progress","model":"upstream-model","created_at":1797233645,"output":[]}}`,
					fmt.Sprintf(`{"type":"response.output_item.added","sequence_number":3,"output_index":0,"item":{"type":"reasoning","id":"rs_sum_1","summary":[],"content":[],"encrypted_content":%q}}`, encryptedSecret),
					`{"type":"response.reasoning_summary_part.added","sequence_number":4,"output_index":0,"summary_index":0,"item_id":"rs_sum_1","part":{"type":"summary_text","text":""}}`,
					fmt.Sprintf(`{"type":"response.reasoning_summary_text.delta","sequence_number":5,"output_index":0,"summary_index":0,"item_id":"rs_sum_1","delta":%q}`, part1Text),
					fmt.Sprintf(`{"type":"response.reasoning_summary_text.done","sequence_number":6,"output_index":0,"summary_index":0,"item_id":"rs_sum_1","text":%q}`, part1Text),
					fmt.Sprintf(`{"type":"response.reasoning_summary_part.done","sequence_number":7,"output_index":0,"summary_index":0,"item_id":"rs_sum_1","part":{"type":"summary_text","text":%q}}`, part1Text),
					`{"type":"response.reasoning_summary_part.added","sequence_number":8,"output_index":0,"summary_index":1,"item_id":"rs_sum_1","part":{"type":"summary_text","text":""}}`,
					fmt.Sprintf(`{"type":"response.reasoning_summary_text.delta","sequence_number":9,"output_index":0,"summary_index":1,"item_id":"rs_sum_1","delta":%q}`, part2Text),
					fmt.Sprintf(`{"type":"response.reasoning_summary_text.done","sequence_number":10,"output_index":0,"summary_index":1,"item_id":"rs_sum_1","text":%q}`, part2Text),
					fmt.Sprintf(`{"type":"response.reasoning_summary_part.done","sequence_number":11,"output_index":0,"summary_index":1,"item_id":"rs_sum_1","part":{"type":"summary_text","text":%q}}`, part2Text),
					fmt.Sprintf(`{"type":"response.output_item.done","sequence_number":12,"output_index":0,"item":{"type":"reasoning","id":"rs_sum_1","summary":[{"type":"summary_text","text":%q},{"type":"summary_text","text":%q}],"content":[],"encrypted_content":%q}}`, part1Text, part2Text, encryptedSecret),
					fmt.Sprintf(`{"type":"response.output_item.added","sequence_number":13,"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":%q,"name":"audit_echo","arguments":"","status":"in_progress"}}`, callID),
					`{"type":"response.function_call_arguments.delta","sequence_number":14,"output_index":1,"item_id":"fc_1","delta":"{\"value\":7}"}`,
					`{"type":"response.function_call_arguments.done","sequence_number":15,"output_index":1,"item_id":"fc_1","arguments":"{\"value\":7}"}`,
					fmt.Sprintf(`{"type":"response.output_item.done","sequence_number":16,"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":%q,"name":"audit_echo","arguments":"{\"value\":7}","status":"completed"}}`, callID),
					fmt.Sprintf(`{"type":"response.completed","sequence_number":17,"response":{"id":"resp_sum_rt_1","object":"response","status":"completed","model":"upstream-model","created_at":1797233645,"output":[{"type":"reasoning","id":"rs_sum_1","summary":[{"type":"summary_text","text":%q},{"type":"summary_text","text":%q}],"content":[],"encrypted_content":%q},{"type":"function_call","id":"fc_1","call_id":%q,"name":"audit_echo","arguments":"{\"value\":7}","status":"completed"}],"usage":{"input_tokens":10,"output_tokens":8,"total_tokens":18}}}`, part1Text, part2Text, encryptedSecret, callID),
				}
				for _, f := range frames {
					_, _ = io.WriteString(w, "data: "+f+"\n\n")
				}
				return
			}
			*turn2Req = string(raw)
			frames := []string{
				`{"type":"response.created","sequence_number":0,"response":{"id":"resp_sum_rt_2","object":"response","status":"in_progress","model":"upstream-model","created_at":1797233650,"output":[]}}`,
				`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_2","role":"assistant","status":"in_progress","content":[]}}`,
				`{"type":"response.content_part.added","sequence_number":2,"output_index":0,"content_index":0,"item_id":"msg_2","part":{"type":"output_text","text":""}}`,
				`{"type":"response.output_text.delta","sequence_number":3,"output_index":0,"content_index":0,"item_id":"msg_2","delta":"all done"}`,
				`{"type":"response.output_text.done","sequence_number":4,"output_index":0,"content_index":0,"item_id":"msg_2","text":"all done"}`,
				`{"type":"response.content_part.done","sequence_number":5,"output_index":0,"content_index":0,"item_id":"msg_2","part":{"type":"output_text","text":"all done"}}`,
				`{"type":"response.output_item.done","sequence_number":6,"output_index":0,"item":{"type":"message","id":"msg_2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"all done"}]}}`,
				`{"type":"response.completed","sequence_number":7,"response":{"id":"resp_sum_rt_2","object":"response","status":"completed","model":"upstream-model","created_at":1797233650,"output":[{"type":"message","id":"msg_2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"all done"}]}],"usage":{"input_tokens":20,"output_tokens":3,"total_tokens":23}}}`,
			}
			for _, f := range frames {
				_, _ = io.WriteString(w, "data: "+f+"\n\n")
			}
		}))
	}

	assertRestoredResponsesSummary := func(t *testing.T, turn2Req string) {
		t.Helper()
		for _, want := range []string{
			fmt.Sprintf(`"encrypted_content":%q`, encryptedSecret),
			fmt.Sprintf(`"text":%q`, part1Text),
			fmt.Sprintf(`"text":%q`, part2Text),
			`"type":"summary_text"`,
		} {
			if !strings.Contains(turn2Req, want) {
				t.Fatalf("expected restored Responses summary token %s in turn 2 upstream request, got:\n%s", want, turn2Req)
			}
		}
	}

	t.Run("anthropic_ingress_and_tamper_rejection", func(t *testing.T) {
		s, _ := newProtocolAdminTestServer(t)
		activateDiscoveryPresets(t, s)
		service, _ := s.protocolService()
		upstream, _ := service.Pin(protocol.PresetResponsesID)

		var calls atomic.Int32
		var turn2Req string
		provider := newResponsesSummaryProvider(t, &calls, &turn2Req)
		defer provider.Close()
		setupGatewayModel(t, s, upstream, provider.URL)
		enableGatewayTestModelTools(t, s)

		callAnthropic := func(body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/gateway/anthropic-messages/v1/messages", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer gateway-test-token")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			serveTestHTTP(s.engine, rec, req)
			return rec
		}

		first := callAnthropic(`{"model":"group","max_tokens":1024,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"Call audit_echo"}],"tools":[{"name":"audit_echo","description":"Echo","input_schema":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}]}`)
		if first.Code != http.StatusOK || first.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
			t.Fatalf("turn 1 failed: HTTP %d trailer=%q body=%s", first.Code, first.Result().Trailer.Get(gatewayStreamErrorTrailer), first.Body.String())
		}
		var thinking strings.Builder
		var carrier string
		for _, frame := range parseSSEDataFrames(first.Body.String()) {
			var ev struct {
				ContentBlock struct {
					Type      string `json:"type"`
					Signature string `json:"signature"`
				} `json:"content_block"`
				Delta struct {
					Type      string `json:"type"`
					Thinking  string `json:"thinking"`
					Signature string `json:"signature"`
				} `json:"delta"`
			}
			_ = sonic.ConfigStd.Unmarshal([]byte(frame), &ev)
			if ev.Delta.Type == "thinking_delta" {
				thinking.WriteString(ev.Delta.Thinking)
			}
			if strings.HasPrefix(ev.ContentBlock.Signature, protocol.ContinuationPrefix) {
				carrier = ev.ContentBlock.Signature
			}
			if ev.Delta.Type == "signature_delta" && strings.HasPrefix(ev.Delta.Signature, protocol.ContinuationPrefix) {
				carrier = ev.Delta.Signature
			}
		}
		if thinking.String() != joinedSummary {
			t.Fatalf("expected projected thinking %q, got %q", joinedSummary, thinking.String())
		}
		if carrier == "" {
			t.Fatalf("expected continuation carrier in Anthropic signature_delta, body:\n%s", first.Body.String())
		}

		// Tampered thinking must be rejected cleanly before reaching upstream.
		tamperedBody := fmt.Sprintf(`{"model":"group","max_tokens":1024,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"Call audit_echo"},{"role":"assistant","content":[{"type":"thinking","thinking":"**Tampered**","signature":""},{"type":"tool_use","id":%q,"name":"audit_echo","input":{"value":7}},{"type":"thinking","thinking":"","signature":%q}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"{\"value\":7}"}]}],"tools":[{"name":"audit_echo","description":"Echo","input_schema":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}]}`, callID, carrier, callID)
		tampered := callAnthropic(tamperedBody)
		if tampered.Code == http.StatusOK || calls.Load() != 1 {
			t.Fatalf("expected tampered thinking to be rejected pre-dial, got HTTP %d calls=%d body=%s", tampered.Code, calls.Load(), tampered.Body.String())
		}

		turn2Body := fmt.Sprintf(`{"model":"group","max_tokens":1024,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"Call audit_echo"},{"role":"assistant","content":[{"type":"thinking","thinking":%q,"signature":""},{"type":"tool_use","id":%q,"name":"audit_echo","input":{"value":7}},{"type":"thinking","thinking":"","signature":%q}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"{\"value\":7}"}]}],"tools":[{"name":"audit_echo","description":"Echo","input_schema":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}]}`, thinking.String(), callID, carrier, callID)
		second := callAnthropic(turn2Body)
		if second.Code != http.StatusOK || second.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
			t.Fatalf("turn 2 failed: HTTP %d trailer=%q body=%s", second.Code, second.Result().Trailer.Get(gatewayStreamErrorTrailer), second.Body.String())
		}
		assertRestoredResponsesSummary(t, turn2Req)
	})

	t.Run("gemini_ingress_unmerged_chunks_roundtrip", func(t *testing.T) {
		s, _ := newProtocolAdminTestServer(t)
		activateDiscoveryPresets(t, s)
		service, _ := s.protocolService()
		upstream, _ := service.Pin(protocol.PresetResponsesID)

		var calls atomic.Int32
		var turn2Req string
		provider := newResponsesSummaryProvider(t, &calls, &turn2Req)
		defer provider.Close()
		setupGatewayModel(t, s, upstream, provider.URL)
		enableGatewayTestModelTools(t, s)

		callGemini := func(body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/gateway/google-generate-content/v1beta/models/group:streamGenerateContent?alt=sse", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer gateway-test-token")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			serveTestHTTP(s.engine, rec, req)
			return rec
		}

		first := callGemini(`{"contents":[{"role":"user","parts":[{"text":"Call audit_echo"}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingBudget":1024}},"tools":[{"functionDeclarations":[{"name":"audit_echo","description":"Echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}]}]}`)
		if first.Code != http.StatusOK || first.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
			t.Fatalf("turn 1 failed: HTTP %d trailer=%q body=%s", first.Code, first.Result().Trailer.Get(gatewayStreamErrorTrailer), first.Body.String())
		}
		type geminiPart struct {
			Text             *string          `json:"text,omitempty"`
			Thought          *bool            `json:"thought,omitempty"`
			ThoughtSignature string           `json:"thoughtSignature,omitempty"`
			FunctionCall     *json.RawMessage `json:"functionCall,omitempty"`
		}
		var assembled []geminiPart
		for _, frame := range parseSSEDataFrames(first.Body.String()) {
			var chunk struct {
				Candidates []struct {
					Content struct {
						Parts []geminiPart `json:"parts"`
					} `json:"content"`
				} `json:"candidates"`
			}
			if err := sonic.ConfigStd.Unmarshal([]byte(frame), &chunk); err != nil {
				t.Fatal(err)
			}
			if len(chunk.Candidates) == 0 {
				continue
			}
			for _, part := range chunk.Candidates[0].Content.Parts {
				isEmptyText := part.Text == nil || *part.Text == ""
				if part.FunctionCall == nil && isEmptyText && part.ThoughtSignature != "" {
					assembled[len(assembled)-1].ThoughtSignature = part.ThoughtSignature
					continue
				}
				if part.FunctionCall == nil && isEmptyText && part.ThoughtSignature == "" {
					continue
				}
				assembled = append(assembled, part)
			}
		}
		partsJSON, err := sonic.ConfigStd.Marshal(assembled)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(partsJSON), protocol.ContinuationPrefix) {
			t.Fatalf("expected continuation carrier in Gemini parts: %s", string(partsJSON))
		}
		turn2Body := fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":"Call audit_echo"}]},{"role":"model","parts":%s},{"role":"user","parts":[{"functionResponse":{"id":%q,"name":"audit_echo","response":{"value":7}}}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingBudget":1024}},"tools":[{"functionDeclarations":[{"name":"audit_echo","description":"Echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}]}]}`, string(partsJSON), callID)
		second := callGemini(turn2Body)
		if second.Code != http.StatusOK || second.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
			t.Fatalf("turn 2 failed: HTTP %d trailer=%q body=%s", second.Code, second.Result().Trailer.Get(gatewayStreamErrorTrailer), second.Body.String())
		}
		assertRestoredResponsesSummary(t, turn2Req)
	})

	t.Run("chat_ingress_roundtrip", func(t *testing.T) {
		s, _ := newProtocolAdminTestServer(t)
		activateDiscoveryPresets(t, s)
		service, _ := s.protocolService()
		upstream, _ := service.Pin(protocol.PresetResponsesID)

		var calls atomic.Int32
		var turn2Req string
		provider := newResponsesSummaryProvider(t, &calls, &turn2Req)
		defer provider.Close()
		setupGatewayModel(t, s, upstream, provider.URL)
		enableGatewayTestModelTools(t, s)

		callChat := func(body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/gateway/openai-chat-completions/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer gateway-test-token")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			serveTestHTTP(s.engine, rec, req)
			return rec
		}

		first := callChat(`{"model":"group","stream":true,"reasoning_effort":"low","messages":[{"role":"user","content":"Call audit_echo"}],"tools":[{"type":"function","function":{"name":"audit_echo","description":"Echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}}]}`)
		if first.Code != http.StatusOK || first.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
			t.Fatalf("turn 1 failed: HTTP %d trailer=%q body=%s", first.Code, first.Result().Trailer.Get(gatewayStreamErrorTrailer), first.Body.String())
		}
		var reasoning strings.Builder
		var carriers []string
		for _, frame := range parseSSEDataFrames(first.Body.String()) {
			if frame == "[DONE]" {
				continue
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						ReasoningContent   string   `json:"reasoning_content"`
						ElysiaContinuation []string `json:"elysia_continuation"`
					} `json:"delta"`
				} `json:"choices"`
			}
			_ = sonic.ConfigStd.Unmarshal([]byte(frame), &chunk)
			if len(chunk.Choices) > 0 {
				reasoning.WriteString(chunk.Choices[0].Delta.ReasoningContent)
				carriers = append(carriers, chunk.Choices[0].Delta.ElysiaContinuation...)
			}
		}
		if reasoning.String() != joinedSummary {
			t.Fatalf("expected Chat reasoning_content %q, got %q", joinedSummary, reasoning.String())
		}
		if len(carriers) == 0 || !strings.HasPrefix(carriers[0], protocol.ContinuationPrefix) {
			t.Fatalf("expected elysia_continuation carrier in Chat SSE, body:\n%s", first.Body.String())
		}
		carriersJSON, _ := sonic.ConfigStd.Marshal(carriers)
		turn2Body := fmt.Sprintf(`{"model":"group","stream":true,"reasoning_effort":"low","messages":[{"role":"user","content":"Call audit_echo"},{"role":"assistant","content":null,"reasoning_content":%q,"elysia_continuation":%s,"tool_calls":[{"id":%q,"type":"function","function":{"name":"audit_echo","arguments":"{\"value\":7}"}}]},{"role":"tool","tool_call_id":%q,"content":"{\"value\":7}"}],"tools":[{"type":"function","function":{"name":"audit_echo","description":"Echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}}]}`, reasoning.String(), string(carriersJSON), callID, callID)
		second := callChat(turn2Body)
		if second.Code != http.StatusOK || second.Result().Trailer.Get(gatewayStreamErrorTrailer) != "" {
			t.Fatalf("turn 2 failed: HTTP %d trailer=%q body=%s", second.Code, second.Result().Trailer.Get(gatewayStreamErrorTrailer), second.Body.String())
		}
		assertRestoredResponsesSummary(t, turn2Req)
	})
}
