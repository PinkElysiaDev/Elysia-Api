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
