package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

func loadGatewayFixture(t *testing.T, name string) protocol.ProtocolPackage {
	t.Helper()
	document := protocol.ProtocolPackage{SchemaVersion: protocol.ProtocolPackageSchemaVersion}
	for _, source := range []struct {
		name   string
		target any
	}{{"spec", &document.Spec}, {"mapping", &document.Mapping}} {
		raw, err := os.ReadFile(filepath.Join("testdata", "protocols", name, source.name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := sonic.ConfigStd.Unmarshal(raw, source.target); err != nil {
			t.Fatal(err)
		}
	}
	return document
}

func activateGatewayFixture(t *testing.T, server *Server, document protocol.ProtocolPackage) *protocol.Compiled {
	t.Helper()
	return seedGatewayFixture(t, server, document, true)
}

// Preset batches publish once after all revisions have been persisted.
func seedGatewayFixture(t *testing.T, server *Server, document protocol.ProtocolPackage, reload bool) *protocol.Compiled {
	t.Helper()
	raw := fixturePackageValue(t, document)
	return seedGatewayProtocol(t, server, document.Spec.ID, raw.Bytes(), reload)
}

func seedGatewayProtocol(t *testing.T, server *Server, id string, raw []byte, reload bool, compilation ...*protocol.CompilationSession) *protocol.Compiled {
	t.Helper()
	service, err := server.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	expectedDraft, expectedActive := "", ""
	if draft, err := service.ReadDraft(t.Context(), id); err == nil {
		expectedDraft = draft.Hash
	}
	activations, err := server.store.ListProtocolActivations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, active := range activations {
		if active.ProtocolID == id {
			expectedActive = active.RevisionHash
		}
	}
	// Presets are installed by the runtime, never through user authoring APIs.
	// Tests seed them through the same verified repository boundary.
	if protocol.IsPresetProtocolID(id) {
		// An Agent fixture often asks for a preset already published by its
		// constructor. Reuse that store's verified revision, not a test registry.
		if active, ok := service.Pin(id); ok && active.Hash() == expectedActive {
			draft, draftErr := service.ReadDraft(t.Context(), id)
			value, valueErr := protocol.ParseValue(raw)
			report, reportErr := server.store.ReadProtocolReport(t.Context(), id, active.Hash())
			if draftErr == nil && valueErr == nil && reportErr == nil && draft.Hash == active.Hash() &&
				storage.EquivalentProtocolDefinition(draft.Definition, value) && protocol.IssuesError(protocol.CanActivate(active, report)) == nil {
				return active
			}
		}
		value, err := protocol.ParseValue(raw)
		if err != nil {
			t.Fatal(err)
		}
		var compiled *protocol.Compiled
		var issues []protocol.ConversionIssue
		if len(compilation) != 0 {
			compiled, issues = compilation[0].CompilePreset(id, value)
		} else {
			compiled, issues = service.Validate(raw)
		}
		if err := protocol.IssuesError(issues); err != nil {
			t.Fatal(err)
		}
		entry, _ := fixturePresetReports.LoadOrStore(compiled.Hash(), sync.OnceValue(func() protocol.VerificationReport {
			return protocol.Verify(context.Background(), compiled)
		}))
		report := entry.(func() protocol.VerificationReport)()
		if !report.Passed {
			t.Fatal(report.Issues)
		}
		if _, err := server.store.SaveProtocolDraft(t.Context(), protocol.Draft{ProtocolID: id, Hash: compiled.Hash(), Definition: value, UpdatedAt: time.Now().UTC()}, expectedDraft); err != nil {
			t.Fatal(err)
		}
		if err := server.store.SaveProtocolRevision(t.Context(), protocol.Revision{ProtocolID: id, Hash: compiled.Hash(), Definition: value, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if err := server.store.SaveProtocolReport(t.Context(), id, compiled.Hash(), report); err != nil {
			t.Fatal(err)
		}
		if _, err := server.store.SetProtocolActivation(t.Context(), id, compiled.Hash(), expectedActive); err != nil {
			t.Fatal(err)
		}
		if reload {
			if err := service.Reload(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		return compiled
	}
	draft, issues, err := service.SaveDraft(t.Context(), id, raw, expectedDraft)
	if err != nil || protocol.IssuesError(issues) != nil {
		t.Fatalf("draft: %v %v", err, issues)
	}
	revision, report, err := service.VerifyDraft(t.Context(), id, draft.Hash)
	if err != nil || !report.Passed {
		t.Fatalf("verify: %v %+v", err, report.Issues)
	}
	if _, err := service.Activate(t.Context(), id, revision.Hash, expectedActive); err != nil {
		t.Fatal(err)
	}
	compiled, _ := service.Pin(id)
	return compiled
}

// Cache only deterministic fixture proofs; startup, recovery and authoring tests
// continue to exercise the production verification paths against isolated stores.
var fixturePresetReports sync.Map

func setupGatewayModel(t *testing.T, server *Server, upstream *protocol.Compiled, url string) {
	t.Helper()
	setupGatewayModelWithCapabilities(t, server, upstream, url, upstream.DeclaredCapabilities())
}

func setupGatewayModelWithCapabilities(t *testing.T, server *Server, upstream *protocol.Compiled, url string, capabilities protocol.CapabilitySet) {
	t.Helper()
	source := storage.ModelSource{ID: "gateway-source", Name: "gateway-source", BaseURL: url, Platform: "custom:" + upstream.Identity().DefinitionID, Enabled: true}
	if err := server.store.UpsertSource(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	model := storage.Model{ID: "upstream-model", Name: "upstream-model", Available: true, Enabled: true}
	if err := server.store.ReplaceSourceModels(t.Context(), source, []storage.Model{model}); err != nil {
		t.Fatal(err)
	}
	if err := server.store.UpsertGroup(t.Context(), storage.ModelGroup{ID: "gateway-group", Name: "group", Enabled: true, Models: []string{"gateway-source:upstream-model"}, Strategy: "sequential"}); err != nil {
		t.Fatal(err)
	}
	if err := server.store.UpsertAPIToken(t.Context(), storage.APIToken{Name: "gateway-test", Token: "gateway-test-token", Enabled: true, AllowedGroups: []string{"group"}}); err != nil {
		t.Fatal(err)
	}
	transports := []protocol.Transport{}
	for _, operation := range upstream.Operations() {
		if operation.Kind == "generate" || operation.Kind == "session" || operation.Kind == "submit" {
			transports = append(transports, operation.Transport)
		}
	}
	binding := storage.ProtocolBinding{Kind: "source", SourceID: source.ID, Binding: protocol.Binding{ProtocolID: upstream.Identity().DefinitionID, RevisionHash: upstream.Hash(), Capabilities: capabilities, Transports: transports}}
	binding.Combinations = verifyFixtureBinding(t, server, binding)
	if err := server.store.SaveProtocolBinding(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	server.invalidateRouteCache()
	server.engine.Any("/gateway/:protocolId/*path", server.authMiddleware(), server.gatewayProtocol)
}

func gatewayTestRequest(server *Server, protocolID, body, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/gateway/"+protocolID+"/generate", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	serveTestHTTP(server.engine, response, request)
	return response
}

func TestGatewayStandaloneProtocolsBidirectionalHTTP(t *testing.T) {
	t.Parallel()
	for _, reverse := range []bool{false, true} {
		t.Run(map[bool]string{false: "alpha-to-beta", true: "beta-to-alpha"}[reverse], func(t *testing.T) {
			server, _ := newProtocolAdminTestServer(t)
			ingressName, upstreamName := "text-alpha", "text-beta"
			if reverse {
				ingressName, upstreamName = upstreamName, ingressName
			}
			definition := loadGatewayFixture(t, ingressName)
			decode := definition.Mapping.Directions[protocol.DecodeRequest]
			original := decode.Program
			decode.Program = protocol.Expression{Op: "choose", Source: &protocol.Expression{Op: "literal", Value: protocol.StringValue("selected")}, Cases: map[string]protocol.Expression{"selected": original}, Otherwise: &original}
			if reverse {
				choice := decode.Program
				withInput := protocol.Expression{Op: "with_input", Source: &protocol.Expression{Op: "read", From: "input"}, Body: &choice}
				decode.Program = protocol.Expression{Op: "if", When: &protocol.Expression{Op: "equal", Items: []protocol.Expression{
					{Op: "read", From: "input", Path: "/engine"}, {Op: "literal", Value: protocol.StringValue("declared-rejection")},
				}}, Then: &protocol.Expression{Op: "reject", Path: "/engine", Reason: "authored source rejection", Diagnostic: &protocol.RejectDiagnostic{Code: protocol.InvalidInput, Stage: "evaluate"}}, Otherwise: &withInput}
			}
			decode.Program = protocol.Expression{Op: "merge", Policy: "last", Items: []protocol.Expression{
				{Op: "literal", Value: mustProtocolValue(t, `{"schemaVersion":2}`)}, decode.Program,
			}}
			definition.Mapping.Directions[protocol.DecodeRequest] = decode
			ingress := activateGatewayFixture(t, server, definition)
			providerDefinition := loadGatewayFixture(t, upstreamName)
			encodeRequest := providerDefinition.Mapping.Directions[protocol.EncodeRequest]
			for name, field := range encodeRequest.Program.Fields {
				if field.Op == "map" && field.Source != nil && field.Source.Path == "/content" {
					field.Source = &protocol.Expression{Op: "concat", Items: []protocol.Expression{
						{Op: "literal", Value: mustProtocolValue(t, `[]`)}, *field.Source,
					}}
					encodeRequest.Program.Fields[name] = field
				}
			}
			providerDefinition.Mapping.Directions[protocol.EncodeRequest] = encodeRequest
			decodeResponse := providerDefinition.Mapping.Directions[protocol.DecodeResponse]
			decodeResponse.Program = protocol.Expression{Op: "merge", Policy: "last", Items: []protocol.Expression{
				{Op: "literal", Value: mustProtocolValue(t, `{"schemaVersion":2}`)}, decodeResponse.Program,
			}}
			providerDefinition.Mapping.Directions[protocol.DecodeResponse] = decodeResponse
			upstream := activateGatewayFixture(t, server, providerDefinition)
			var calls atomic.Int32
			outbound := make(chan []byte, 1)
			provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				body, _ := io.ReadAll(request.Body)
				select {
				case outbound <- body:
				default:
					t.Error("duplicate provider request")
				}
				semantic, err := upstream.DecodeRequest(request.Context(), body, protocol.EvaluationContext{})
				if err != nil {
					t.Errorf("upstream received invalid request: %v", err)
					writer.WriteHeader(400)
					return
				}
				if string(semantic.Model.Bytes()) != `"upstream-model"` || string(semantic.Content[0].Children[0].Payload.Bytes()) != `"hello"` {
					t.Errorf("upstream request: %s", body)
				}
				response := &protocol.Response{SchemaVersion: protocol.ProtocolCoreVersion, ID: protocol.StringValue("r1"), Content: []protocol.Node{{Kind: protocol.MessageNode, Role: protocol.StringValue("assistant"), Children: []protocol.Node{{Kind: protocol.TextNode, Payload: protocol.StringValue("world")}}}}}
				wire, err := upstream.EncodeResponse(request.Context(), response, protocol.EvaluationContext{})
				if err != nil {
					t.Errorf("response: %v", err)
				}
				writer.Header().Set("Content-Type", "application/json")
				writer.Write(wire)
			}))
			defer provider.Close()
			setupGatewayModel(t, server, upstream, provider.URL)
			input := &protocol.Request{SchemaVersion: protocol.ProtocolCoreVersion, Model: protocol.StringValue("group"), Content: []protocol.Node{{Kind: protocol.MessageNode, Role: protocol.StringValue("user"), Children: []protocol.Node{{Kind: protocol.TextNode, Payload: protocol.StringValue("hello")}}}}}
			body, err := ingress.EncodeRequest(t.Context(), input, protocol.EvaluationContext{})
			if err != nil {
				t.Fatal(err)
			}
			input.Model = protocol.StringValue("upstream-model")
			wantRequest, err := upstream.EncodeRequest(t.Context(), input, protocol.EvaluationContext{})
			if err != nil {
				t.Fatal(err)
			}
			ctx, trace := protocol.ObserveMaterialization(t.Context())
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/gateway/"+ingressName+"/generate", bytes.NewReader(body))
			request.Header.Set("Authorization", "Bearer gateway-test-token")
			result := httptest.NewRecorder()
			serveTestHTTP(server.engine, result, request)
			if result.Code != 200 {
				t.Fatalf("forward: %d %s", result.Code, result.Body)
			}
			if counts := trace.Counts(); counts[protocol.DecodeRequest] != 1 || counts[protocol.EncodeRequest] != 1 || counts[protocol.DecodeResponse] != 1 || counts[protocol.EncodeResponse] != 1 {
				t.Fatalf("unexpected typed VM request boundaries: %v", counts)
			}
			for _, direction := range []protocol.Direction{protocol.DecodeRequest, protocol.EncodeRequest, protocol.DecodeResponse, protocol.EncodeResponse} {
				if count := trace.DocumentExpressions()[direction]; count.Instructions == 0 || count.LegacyNodes != 0 {
					t.Fatalf("dynamic document producer %s did not execute the VM: %+v", direction, count)
				}
			}
			payload := awaitFusionUsage(t, server, result)
			if !strings.Contains(payload, `"requestExecution":"vm"`) || !strings.Contains(payload, `"responseExecution":"vm"`) {
				t.Fatal("missing custom wire-to-wire fusion receipts")
			}
			decoded, err := ingress.DecodeResponse(t.Context(), result.Body.Bytes(), protocol.EvaluationContext{})
			if err != nil || string(decoded.Content[0].Children[0].Payload.Bytes()) != `"world"` {
				t.Fatalf("response: %v %s", err, result.Body)
			}
			if calls.Load() != 1 {
				t.Fatalf("calls = %d", calls.Load())
			}
			if actual := <-outbound; !bytes.Equal(actual, wantRequest) {
				t.Fatalf("dynamic producer/concat changed provider bytes: got %s, want %s", actual, wantRequest)
			}
			denied := gatewayTestRequest(server, ingressName, string(body), "bad-token")
			if denied.Code != http.StatusUnauthorized || calls.Load() != 1 {
				t.Fatalf("auth: %d calls=%d", denied.Code, calls.Load())
			}
			input.Model = protocol.StringValue("forbidden")
			body, _ = ingress.EncodeRequest(t.Context(), input, protocol.EvaluationContext{})
			denied = gatewayTestRequest(server, ingressName, string(body), "gateway-test-token")
			if denied.Code != http.StatusForbidden || calls.Load() != 1 {
				t.Fatalf("group auth: %d %s", denied.Code, denied.Body)
			}
			if reverse {
				body = bytes.Replace(body, []byte(`"forbidden"`), []byte(`"declared-rejection"`), 1)
				ctx, trace := protocol.ObserveMaterialization(t.Context())
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/gateway/"+ingressName+"/generate", bytes.NewReader(body))
				request.Header.Set("Authorization", "Bearer gateway-test-token")
				denied := httptest.NewRecorder()
				serveTestHTTP(server.engine, denied, request)
				if denied.Code != http.StatusBadRequest || !strings.Contains(denied.Body.String(), "invalid_input at /engine: authored source rejection") || calls.Load() != 1 || trace.Counts()[protocol.DecodeRequest] != 1 || trace.Counts()[protocol.EncodeRequest] != 0 {
					t.Fatalf("authored reject was not terminal at VM decode: %d %s, calls=%d codecs=%v", denied.Code, denied.Body.String(), calls.Load(), trace.Counts())
				}
			}
		})
	}
}

func TestGatewayCustomSameWireRevisionsReconcileNative(t *testing.T) {
	server, _ := newProtocolAdminTestServer(t)
	definition := loadGatewayFixture(t, "text-alpha")
	ingress := activateGatewayFixture(t, server, definition)
	definition.Spec.ID, definition.Spec.Name, definition.Spec.Version = "text-alpha-compatible", "text-alpha-compatible", "2"
	upstream := activateGatewayFixture(t, server, definition)
	const providerResponse = `{"requestId":"r","answer":[{"actor":"assistant","segments":[{"text":"world"}]}],"vendor_response":{"precise":9007199254740993}}`
	outbound := make(chan string, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		select {
		case outbound <- string(body):
		default:
			t.Error("duplicate provider request")
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, providerResponse)
	}))
	defer provider.Close()
	setupGatewayModel(t, server, upstream, provider.URL)
	const input = `{"deployment":"group","turns":[{"actor":"user","segments":[{"text":"hello"}]}],"vendor_request":{"explicit":null,"precise":9007199254740993}}`
	scope := modelProtocolScope(config.ModelRef{SourceID: "gateway-source", ID: "upstream-model"})
	inputOptions := protocol.EvaluationContext{Values: protocol.Object{"path": protocol.StringValue("/generate")}}
	request, err := ingress.DecodeRequest(t.Context(), []byte(input), inputOptions)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := protocol.ResolveConversion(protocol.DefaultConversionPolicy(ingress, upstream))
	if err != nil {
		t.Fatal(err)
	}
	request.Parameters = protocol.Object{"stream": mustProtocolValue(t, "false")}
	route := protocol.ConversionContext{Source: ingress.Identity(), Target: upstream.Identity(), Scope: scope, Model: "upstream-model", Transport: protocol.HTTPJSON, Operation: "generate"}
	request, err = policy.Request(t.Context(), request, route, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Model = protocol.StringValue("upstream-model")
	options := protocol.EvaluationContext{Scope: scope, ClientOutput: request.ClientOutput}
	wantRequest, err := upstream.EncodeRequestValue(t.Context(), request, options)
	if err != nil {
		t.Fatal(err)
	}
	response, err := upstream.DecodeResponse(t.Context(), []byte(providerResponse), options)
	if err != nil {
		t.Fatal(err)
	}
	route.Source, route.Target, route.ResponseWire = route.Target, route.Source, true
	response, err = policy.Response(t.Context(), response, route, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantResponse, err := ingress.EncodeResponseValue(t.Context(), response, options)
	if err != nil {
		t.Fatal(err)
	}
	ctx, trace := protocol.ObserveMaterialization(t.Context())
	call := httptest.NewRequestWithContext(ctx, http.MethodPost, "/gateway/text-alpha/generate", strings.NewReader(input))
	call.Header.Set("Authorization", "Bearer gateway-test-token")
	result := httptest.NewRecorder()
	serveTestHTTP(server.engine, result, call)
	counts := trace.Counts()
	if result.Code != http.StatusOK || result.Body.String() != wantResponse.JSONString() || counts[protocol.DecodeRequest] != 2 || counts[protocol.EncodeRequest] != 1 || counts[protocol.DecodeResponse] != 1 || counts[protocol.EncodeResponse] != 1 || len(outbound) != 1 {
		t.Fatalf("compatible revision result: %d %s, want %s; codecs %v, provider calls %d", result.Code, result.Body.String(), wantResponse.JSONString(), trace.Counts(), len(outbound))
	}
	if actual := <-outbound; actual != wantRequest.JSONString() || !strings.Contains(actual, `"vendor_request"`) || !strings.Contains(result.Body.String(), `"vendor_response"`) {
		t.Fatalf("compatible revision request changed native wire: %s, want %s", actual, wantRequest.JSONString())
	}
	assertFusionUsage(t, server, result, true)
}

func TestGatewayCustomSameWireHTTPNativeModelPatch(t *testing.T) {
	server, _ := newProtocolAdminTestServer(t)
	definition := loadGatewayFixture(t, "text-alpha")
	decoder := definition.Mapping.Directions[protocol.DecodeResponse]
	decoder.Program.Fields["model"] = protocol.Expression{Op: "read", From: "input", Path: "/deployment"}
	definition.Mapping.Directions[protocol.DecodeResponse] = decoder
	upstreamDefinition := definition
	upstreamDefinition.Spec.ID, upstreamDefinition.Spec.Version = "text-alpha-provider", "2"
	upstream := activateGatewayFixture(t, server, upstreamDefinition)
	encoder := definition.Mapping.Directions[protocol.EncodeResponse]
	encoder.Program.Fields["deployment"] = protocol.Expression{Op: "read", From: "input", Path: "/model"}
	definition.Mapping.Directions[protocol.EncodeResponse] = encoder
	activateGatewayFixture(t, server, definition)
	const input = `{"vendor":{"nil":null,"n":9007199254740993},"turns":[{"actor":"user","segments":[{"text":"hello"}]}],"deployment":"group"}`
	const wantProvider = `{"deployment":"upstream-model","turns":[{"actor":"user","segments":[{"text":"hello"}]}],"vendor":{"nil":null,"n":9007199254740993}}`
	const providerResponse = `{"deployment":"upstream-model","requestId":"r","answer":[{"actor":"assistant","segments":[{"text":"world","extra":false}]}],"vendor":{"n":9007199254740993,"nil":null}}`
	const wantClient = `{"answer":[{"actor":"assistant","segments":[{"text":"world","extra":false}]}],"deployment":"group","requestId":"r","vendor":{"n":9007199254740993,"nil":null}}`
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(request.Body)
		if err != nil || request.Method != http.MethodPost || request.URL.Path != "/generate" || string(body) != wantProvider {
			t.Errorf("upstream received %s %s %q: %v", request.Method, request.URL.Path, body, err)
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, providerResponse)
	}))
	defer provider.Close()
	setupGatewayModel(t, server, upstream, provider.URL)
	gateway := startTestServer(server.engine)
	defer gateway.Close()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, gateway.URL+"/gateway/text-alpha/generate", strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer gateway-test-token")
	request.Header.Set("Content-Type", "application/json")
	gateway.Client().Timeout = 15 * time.Second
	response, err := gateway.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || string(body) != wantClient || calls.Load() != 1 {
		t.Fatalf("client received %d %q after %d provider calls: %v", response.StatusCode, body, calls.Load(), err)
	}
}

func TestGatewayInFlightRevisionAndStaleBinding(t *testing.T) {
	t.Parallel()
	server, _ := newProtocolAdminTestServer(t)
	definition := loadGatewayFixture(t, "text-alpha")
	old := activateGatewayFixture(t, server, definition)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
		case <-request.Context().Done():
			return
		}
		io.WriteString(writer, `{"requestId":"r","answer":[{"actor":"assistant","segments":[{"text":"old-version"}]}]}`)
	}))
	defer provider.Close()
	setupGatewayModel(t, server, old, provider.URL)
	gateway := startTestServer(server.engine)
	defer gateway.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const input = `{"deployment":"group","turns":[{"actor":"user","segments":[{"text":"hello"}]}]}`
	type reply struct {
		status int
		body   []byte
		err    error
	}
	call := func() reply {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway.URL+"/gateway/text-alpha/generate", strings.NewReader(input))
		if err != nil {
			return reply{err: err}
		}
		request.Header.Set("Authorization", "Bearer gateway-test-token")
		request.Header.Set("Content-Type", "application/json")
		response, err := gateway.Client().Do(request)
		if err != nil {
			return reply{err: err}
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		return reply{status: response.StatusCode, body: body, err: err}
	}
	gateway.Client().Timeout = 15 * time.Second
	result := make(chan reply, 1)
	go func() { result <- call() }()
	select {
	case <-entered:
	case response := <-result:
		t.Fatalf("request ended before reaching the provider: %d %s %v", response.status, response.body, response.err)
	case <-time.After(5 * time.Second):
		t.Fatal("gateway did not start the held provider call")
	}
	definition.Spec.Version = "2"
	if active := activateGatewayFixture(t, server, definition); active.Hash() == old.Hash() {
		t.Fatal("fixture did not replace the active revision")
	}
	close(release)
	response := <-result
	if response.err != nil || response.status != http.StatusOK || !bytes.Contains(response.body, []byte("old-version")) {
		t.Fatalf("in-flight changed: %d %s %v", response.status, response.body, response.err)
	}
	response = call()
	if response.err != nil || response.status != http.StatusBadRequest || !bytes.Contains(response.body, []byte(protocol.VerificationMismatch)) || calls.Load() != 1 {
		t.Fatalf("stale binding escaped: %d %s calls=%d err=%v", response.status, response.body, calls.Load(), response.err)
	}
}

func TestGatewayCanceledRequestDoesNotReachUpstream(t *testing.T) {
	t.Parallel()
	server, _ := newProtocolAdminTestServer(t)
	compiled := activateGatewayFixture(t, server, loadGatewayFixture(t, "text-alpha"))
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer provider.Close()
	setupGatewayModel(t, server, compiled, provider.URL)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	request := httptest.NewRequest(http.MethodPost, "/gateway/text-alpha/generate", strings.NewReader(`{}`)).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer gateway-test-token")
	result := httptest.NewRecorder()
	serveTestHTTP(server.engine, result, request)
	// The caller supplied no disconnect observation; admission still stops
	// before reading or forwarding the request.
	if result.Code != http.StatusServiceUnavailable || calls.Load() != 0 {
		t.Fatalf("cancel: %d calls=%d", result.Code, calls.Load())
	}
}

func awaitFusionUsage(t *testing.T, server *Server, response *httptest.ResponseRecorder) string {
	t.Helper()
	requestID := response.Header().Get("X-Elysia-Request-Id")
	var result string
	waitUntil(t, 3*time.Second, 5*time.Millisecond, func() bool {
		payload, ok, err := server.store.LogStore.GetUsageRecordJSON(t.Context(), requestID)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			result = string(payload)
			return true
		}
		return false
	}, func() {
		t.Fatal("gateway did not persist request execution evidence")
	})
	return result
}

func assertFusionUsage(t *testing.T, server *Server, response *httptest.ResponseRecorder, want bool) {
	t.Helper()
	if got := strings.Contains(awaitFusionUsage(t, server, response), `"requestExecution":"vm"`); got != want {
		t.Fatalf("production execution marker: got %v want %v", got, want)
	}
}
