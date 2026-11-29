package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

func gatewayStreamDefinition(t *testing.T, name string, transport protocol.Transport, field string) protocol.ProtocolPackage {
	t.Helper()
	definition := loadGatewayFixture(t, name)
	definition.Mapping.Capabilities[protocol.UsageCapability] = true
	for direction, mapping := range definition.Mapping.Directions {
		mapping.Capabilities = protocol.CapabilitySet{protocol.TextCapability: true}
		definition.Mapping.Directions[direction] = mapping
	}
	decode := protocol.Expression{Op: "merge", Policy: "last", Items: []protocol.Expression{
		{Op: "read", From: "input", Path: "/" + field, Required: true},
		{Op: "object", Fields: map[string]protocol.Expression{
			"schemaVersion": {Op: "literal", Value: mustProtocolValue(t, "2")},
			"type":          {Op: "read", Path: "/" + field + "/type", Required: true},
		}},
	}}
	fields := map[string]protocol.Expression{}
	for _, key := range []string{"type", "itemId", "item", "delta", "usage", "error"} {
		fields[key] = protocol.Expression{Op: "read", From: "input", Path: "/" + key}
	}
	encode := protocol.Expression{Op: "object", Fields: map[string]protocol.Expression{field: {Op: "object", Fields: fields}}}
	definition.Spec.Documents["event"] = gatewayEventContract(field)
	definition.Mapping.Directions[protocol.DecodeEvent] = protocol.ProtocolDirectionMapping{Document: "event", Program: decode, Effects: gatewayEventEffects(field)}
	definition.Mapping.Directions[protocol.EncodeEvent] = protocol.ProtocolDirectionMapping{Document: "event", Program: encode, Effects: gatewayEventEffects(field)}
	operation := definition.Spec.Operations["generate"]
	operation.Transport = transport
	operation.Response = "event"
	definition.Spec.Operations["generate"] = operation
	definition.Mapping.Operations["generate"] = protocol.ProtocolOperationMapping{Request: protocol.EncodeRequest, Response: protocol.DecodeEvent}
	wires, semantics := []protocol.Value{}, []protocol.Value{}
	for _, raw := range []string{
		`{"type":"item.started","itemId":"text","item":{"kind":"text","payload":""}}`,
		`{"type":"item.delta","itemId":"text","delta":"hello"}`,
		`{"type":"item.finished","itemId":"text","item":{"kind":"text","payload":"hello"}}`,
		`{"type":"response.finished"}`,
		`{"type":"usage.updated","usage":{"input":{"count":100,"origin":"observed"},"cacheRead":{"count":40,"origin":"observed"},"cacheCreation":{"count":0,"origin":"observed"}}}`,
	} {
		value, err := protocol.ParseValue([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		wire, _ := protocol.EncodeValue(protocol.Object{field: value})
		wires = append(wires, wire)
		object, _ := value.ReadObject()
		object["schemaVersion"], _ = protocol.EncodeValue(protocol.SemanticSchemaVersion)
		semantic, _ := protocol.EncodeValue(object)
		semantics = append(semantics, semantic)
	}
	wireValue, _ := protocol.EncodeValue(wires)
	semanticValue, _ := protocol.EncodeValue(semantics)
	definition.Mapping.Samples = append(definition.Mapping.Samples,
		protocol.Sample{ID: "events.decode", Direction: protocol.DecodeEvent, Capabilities: []protocol.Capability{protocol.TextCapability, protocol.UsageCapability}, Input: wireValue, Expected: semanticValue, Sequence: true},
		protocol.Sample{ID: "events.encode", Direction: protocol.EncodeEvent, Capabilities: []protocol.Capability{protocol.TextCapability, protocol.UsageCapability}, Input: semanticValue, Expected: wireValue, Sequence: true})
	return definition
}

func gatewayEventEffects(field string) []protocol.ProtocolSemanticEffect {
	return []protocol.ProtocolSemanticEffect{{ID: "event-type", Kind: "emit", Path: "/type", Target: "/" + field + "/type"}}
}

func gatewayEventContract(field string) protocol.WireContractSpec {
	prefix := "/" + field
	events := map[string]protocol.ProtocolStreamEventSpec{}
	for _, kind := range []string{"response.started", "item.started", "item.delta", "item.snapshot", "item.finished"} {
		events[kind] = protocol.ProtocolStreamEventSpec{{Action: "stream_start", Implicit: true}}
	}
	events["usage.updated"] = protocol.ProtocolStreamEventSpec{{Action: "observe", AfterTerminal: true}}
	events["response.finished"] = protocol.ProtocolStreamEventSpec{{Action: "stream_start", Implicit: true}, {Action: "stream_finish"}}
	events["operation.failed"] = protocol.ProtocolStreamEventSpec{{Action: "stream_start", Implicit: true}, {Action: "stream_fail", Error: prefix + "/error"}}
	return protocol.WireContractSpec{
		Schema: &protocol.ValueSchema{Type: protocol.ObjectType, Required: []string{field}, Properties: map[string]protocol.ValueSchema{
			field: {Type: protocol.ObjectType, Required: []string{"type"}, AllowUnknown: true, Properties: map[string]protocol.ValueSchema{"type": {Type: protocol.StringType}}},
		}},
		Stream: &protocol.ProtocolStreamSpec{Discriminator: prefix + "/type", ResponseID: prefix + "/responseId", OptionalResponseID: true,
			Lifecycle: protocol.ProtocolStreamLifecycleSpec{EOF: "require_terminal", OpenEntities: "reject"}, Events: events},
	}
}

func TestGatewaySSEAndNDJSONBridgeDrainsUsageAndPersists(t *testing.T) {
	t.Parallel()
	for _, ingressTransport := range []protocol.Transport{protocol.SSE, protocol.NDJSON} {
		t.Run(string(ingressTransport), func(t *testing.T) {
			server, _ := newProtocolAdminTestServer(t)
			upstreamTransport := protocol.SSE
			if ingressTransport == protocol.SSE {
				upstreamTransport = protocol.NDJSON
			}
			ingress := activateGatewayFixture(t, server, gatewayStreamDefinition(t, "text-alpha", ingressTransport, "clientEvent"))
			definition := gatewayStreamDefinition(t, "text-beta", upstreamTransport, "providerEvent")
			upstream := activateGatewayFixture(t, server, definition)
			provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", protocol.TransportContentType(upstreamTransport))
				if upstreamTransport == protocol.SSE {
					// Independent wire fixture: BOM, CR-only boundaries and control
					// frames must reach the real gateway's usage-tail drain path.
					fmt.Fprint(writer, "\xef\xbb\xbf: keepalive\r\rid: source-1\r\rretry: 200\r\r")
				}
				var frames []protocol.Value
				definition.Mapping.Samples[len(definition.Mapping.Samples)-2].Input.Decode(&frames)
				for _, frame := range frames {
					var err error
					if upstreamTransport == protocol.SSE {
						_, err = fmt.Fprintf(writer, "data: %s\r\r", frame.Bytes())
					} else {
						err = protocol.WriteFrame(writer, upstream.Operations()["generate"], frame)
					}
					if err != nil {
						t.Error(err)
					}
					writer.(http.Flusher).Flush()
				}
			}))
			defer provider.Close()
			setupGatewayModel(t, server, upstream, provider.URL)
			ctx := t.Context()
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/gateway/text-alpha/generate", strings.NewReader(`{"deployment":"group","turns":[{"actor":"user","segments":[{"text":"hello"}]}]}`))
			request.Header.Set("Authorization", "Bearer gateway-test-token")
			result := httptest.NewRecorder()
			serveTestHTTP(server.engine, result, request)
			if result.Code != 200 {
				t.Fatalf("stream: %d %s", result.Code, result.Body)
			}
			var sourceFrames []protocol.Value
			if err := definition.Mapping.Samples[len(definition.Mapping.Samples)-2].Input.Decode(&sourceFrames); err != nil {
				t.Fatal(err)
			}
			var expected strings.Builder
			for _, frame := range legacyStreamFusionFixture(t, upstream, ingress, sourceFrames) {
				if err := protocol.WriteFrame(&expected, ingress.Operations()["generate"], frame); err != nil {
					t.Fatal(err)
				}
			}
			if result.Body.String() != expected.String() {
				t.Fatalf("wire merge bytes: %s, want %s", result.Body, expected.String())
			}
			var events []protocol.Event
			err := protocol.ReadFrames(t.Context(), result.Body, ingress.Operations()["generate"], protocol.DefaultLimits().BufferBytes, func(frame protocol.Value, metadata protocol.Object) error {
				decoded, err := ingress.DecodeEvents(t.Context(), frame, protocol.EvaluationContext{Values: metadata})
				events = append(events, decoded...)
				return err
			})
			if err != nil || len(events) != 5 || events[4].Usage.CacheRead.Count != 40 || events[4].Usage.CacheCreation.Count != 0 {
				t.Fatalf("tail lost: %v %+v", err, events)
			}
			_, records, err := server.store.QueryUsageLogs(t.Context(), storage.UsageQuery{Limit: 10})
			if err != nil || len(records) != 1 {
				t.Fatalf("usage records: %v %+v", err, records)
			}
			raw, _, err := server.store.GetUsageRecordJSON(t.Context(), records[0].RequestID)
			if err != nil {
				t.Fatal(err)
			}
			var record usageRecord
			if err := sonic.ConfigStd.Unmarshal(raw, &record); err != nil {
				t.Fatal(err)
			}
			if record.ProtocolUsage.CacheRead.Count != 40 || record.UsageDetail.CacheCreationInputTokens == nil || *record.UsageDetail.CacheCreationInputTokens != 0 || record.IngressRevision != ingress.Hash() || record.UpstreamRevision != upstream.Hash() {
				t.Fatalf("persisted usage: %s", raw)
			}
		})
	}
}

func TestGatewayBrokenStreamReportsErrorAndNeverRetries(t *testing.T) {
	t.Parallel()
	server, _ := newProtocolAdminTestServer(t)
	definition := gatewayStreamDefinition(t, "text-alpha", protocol.SSE, "event")
	compiled := activateGatewayFixture(t, server, definition)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "data: {\"event\":{\"type\":\"item.started\",\"itemId\":\"x\",\"item\":{\"kind\":\"text\",\"payload\":\"\"}}}\n\n")
		writer.(http.Flusher).Flush()
	}))
	defer provider.Close()
	setupGatewayModel(t, server, compiled, provider.URL)
	result := gatewayTestRequest(server, "text-alpha", `{"deployment":"group","turns":[{"actor":"user","segments":[{"text":"hello"}]}]}`, "gateway-test-token")
	if calls.Load() != 1 || strings.Count(result.Body.String(), `"type":"operation.failed"`) != 1 || strings.Contains(result.Body.String(), "response.finished") || result.Result().Trailer.Get(gatewayStreamErrorTrailer) != "protocol_stream_error" {
		t.Fatalf("broken stream: calls=%d trailer=%v body=%s", calls.Load(), result.Result().Trailer, result.Body)
	}
	t.Log("one provider attempt, one failure terminal, no success terminal, protocol_stream_error trailer")
}

func TestGatewayStreamFinishFlushBoundaries(t *testing.T) {
	document := outputAwareStreamPackage(t)
	document.Mapping.Native.Preserve = false
	compiled := compileSourceStreamPackage(t, document)
	const opening = `{"responseId":"r","sequence":0,"type":"response.started"}` + "\n"
	const terminal = `{"responseId":"r","sequence":1,"type":"response.finished"}` + "\n"
	const providerFailure = `{"type":"operation.failed","responseId":"r","sequence":1,"error":{"message":"provider stopped"}}` + "\n"
	const done = "[DONE]\n"
	sourceOperation := protocol.Operation{Transport: protocol.NDJSON}
	candidate := gatewayCandidate{compiled: compiled, operation: sourceOperation, binding: protocol.Binding{Capabilities: compiled.DeclaredCapabilities()}}
	for _, scenario := range []struct {
		name, tail, wantError string
		hasDone               bool
		wantWritesAtFlush     []int
	}{
		{"no-done", terminal, "", false, []int{1, 2}},
		{"with-done", terminal, "", true, []int{1, 2, 3}},
		{"truncated", "", "terminal", true, []int{1, 2}},
		{"provider-failure-with-invalid-tail", providerFailure + "not-json\n", "invalid upstream event JSON", true, []int{1, 2}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			operation := sourceOperation
			if scenario.hasDone {
				operation.Framing = &protocol.Framing{Done: []string{"[DONE]", "[END]"}}
			}
			recorder := httptest.NewRecorder()
			request := newTestContext(recorder)
			setTestRequest(request, httptest.NewRequest(http.MethodPost, "/generate", nil))
			writer := &deliveryCommitWriter{ExtWriter: startStream(request)}
			request.Response.HijackWriter(writer)
			body := io.NopCloser(strings.NewReader(opening + scenario.tail))
			defer body.Close()
			err := (&Server{}).forwardGatewayStream(t.Context(), request, &usageRecord{RequestID: "stream-finish", StartedAt: time.Now()},
				&gatewayResponsePlan{ingress: compiled, operation: operation}, candidate, &http.Response{Body: body})
			flushTestResponse(request)
			if !slices.Equal(writer.writesAtFlush, scenario.wantWritesAtFlush) || writer.writes != len(scenario.wantWritesAtFlush) {
				t.Fatalf("writes=%d, writes at each flush=%v, want %v", writer.writes, writer.writesAtFlush, scenario.wantWritesAtFlush)
			}
			wire := recorder.Body.String()
			trailer := recorder.Result().Trailer.Get(gatewayStreamErrorTrailer)
			if scenario.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), scenario.wantError) || trailer != "protocol_stream_error" || strings.Count(wire, `"type":"operation.failed"`) != 1 || strings.Contains(wire, "response.finished") || strings.Contains(wire, done) {
					t.Fatalf("late failure changed: err=%v trailer=%q body=%q", err, trailer, wire)
				}
				if !responseCommitted(request) || canRetryGeneration(err) {
					t.Fatalf("late failure must remain committed and ineligible for generation retry: %v", err)
				}
				if strings.HasPrefix(scenario.tail, providerFailure) && (!strings.Contains(wire, "provider stopped") || !strings.Contains(err.Error(), "provider stopped")) {
					t.Fatalf("invalid tail replaced the provider failure: err=%v body=%q", err, wire)
				}
			} else {
				want := opening + terminal
				if scenario.hasDone {
					want += done
				}
				if err != nil || trailer != "" || wire != want {
					t.Fatalf("success framing changed: err=%v trailer=%q body=%q, want %q", err, trailer, wire, want)
				}
			}
			t.Logf("writes at each flush=%v, trailer=%q, body=%q", writer.writesAtFlush, trailer, wire)
		})
	}
}

type deliveryCommitWriter struct {
	network.ExtWriter
	writeError    error
	flushError    error
	afterFlush    func()
	flushes       int
	writes        int
	failAt        int
	writesAtFlush []int
}

func (writer *deliveryCommitWriter) Write(body []byte) (int, error) {
	writer.writes++
	if writer.writeError != nil && (writer.failAt == 0 || writer.writes == writer.failAt) {
		return 0, writer.writeError
	}
	return writer.ExtWriter.Write(body)
}

func (writer *deliveryCommitWriter) WriteString(body string) (int, error) {
	return writer.Write([]byte(body))
}

func (writer *deliveryCommitWriter) Flush() error {
	writer.flushes++
	writer.writesAtFlush = append(writer.writesAtFlush, writer.writes)
	if writer.flushError != nil {
		return writer.flushError
	}
	if err := writer.ExtWriter.Flush(); err != nil {
		return err
	}
	if writer.afterFlush != nil {
		writer.afterFlush()
	}
	return nil
}

func TestGatewayOutputPositionCommitsAfterFlush(t *testing.T) {
	compiled := compileSourceStreamPackage(t, outputAwareStreamPackage(t))
	for _, ending := range []string{"complete", "write-failure", "flush-failure", "cancel-after-flush", "second-write-failure"} {
		t.Run(ending, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := newTestContext(httptest.NewRecorder())
			setTestRequest(c, httptest.NewRequest(http.MethodPost, "/generate", nil))
			writer := &deliveryCommitWriter{ExtWriter: startStream(c)}
			transportFailure := errors.New("synthetic output transport failure")
			switch ending {
			case "write-failure":
				writer.writeError = transportFailure
			case "flush-failure":
				writer.flushError = transportFailure
			case "cancel-after-flush":
				writer.afterFlush = cancel
			}
			defer flushTestResponse(c)
			validation, err := compiled.NewWireStreamValidation(protocol.Scope{})
			if err != nil {
				t.Fatal(err)
			}
			options := (protocol.EvaluationContext{State: protocol.NewEvaluationState()}).WithOutputStream(validation)
			defer options.State.Release()
			sourceOptions := protocol.EvaluationContext{State: protocol.NewEvaluationState()}
			defer sourceOptions.State.Release()
			present := true
			conversion, err := protocol.CompileConversion(protocol.ConversionPolicy{SchemaVersion: protocol.ConversionPolicySchemaVersion, ID: "final-sequence", Rules: []protocol.ConversionRule{{
				ID: "sequence", Enabled: true, Phase: protocol.ConversionWire, Match: protocol.ConversionMatch{Path: "/initial", Present: &present},
				Action: "set", Path: "/sequence", Value: mustProtocolValue(t, "41"),
			}}})
			if err != nil {
				t.Fatal(err)
			}
			stream := &gatewayStream{ctx: ctx, context: c, writer: writer, record: &usageRecord{FirstByteMs: 1},
				plan:      &gatewayResponsePlan{ingress: compiled, operation: protocol.Operation{Transport: protocol.SSE}},
				candidate: gatewayCandidate{conversion: conversion}, limits: compiled.ResourceLimits(), options: options, finalValidation: validation}
			raw := mustProtocolValue(t, `{"type":"response.started","responseId":"delivered-id","sequence":0,"initial":true}`)
			decoded, err := compiled.DecodeFrame(ctx, raw, sourceOptions)
			if err != nil {
				t.Fatal(err)
			}
			frames, err := compiled.EncodeConvertedFrame(ctx, decoded, decoded.Events, options)
			if err != nil || len(frames) != 1 || frames[0] != raw {
				t.Fatal("native source was not replayed exactly once", frames, err)
			}
			err = stream.emit(frames[0])
			hasDelivered := ending == "complete" || ending == "cancel-after-flush" || ending == "second-write-failure"
			if hasDelivered && err != nil || !hasDelivered && !errors.Is(err, transportFailure) {
				t.Fatal("output transport result changed", err)
			}
			if ending == "cancel-after-flush" && ctx.Err() != context.Canceled {
				t.Fatal("flush cancellation fixture did not cancel")
			}
			probe := protocol.Event{SchemaVersion: protocol.ProtocolCoreVersion, Type: protocol.OperationFailed, ResponseID: protocol.StringValue("probe"), Sequence: mustProtocolValue(t, "99"), Error: protocol.StringValue("probe")}
			observed, err := compiled.EncodeEvent(t.Context(), probe, options)
			if !hasDelivered {
				if err == nil || validation.CommitDelivery() == nil || validation.Consume(t.Context(), raw) == nil {
					t.Fatal("failed output retained a usable position or pending commit", observed, err)
				}
				writes, flushes := writer.writes, writer.flushes
				if err := stream.emit(raw); !errors.Is(err, transportFailure) || writer.writes != writes || writer.flushes != flushes {
					t.Fatal("failed output retried a write or replaced its cause", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			fields, _ := observed.ReadObject()
			var wasStarted bool
			if err := fields["was_started"].Decode(&wasStarted); err != nil || wasStarted != hasDelivered {
				t.Fatal("visible position advanced before a successful Flush", observed, err)
			}
			wantFlushes := 1
			if ending == "write-failure" {
				wantFlushes = 0
			}
			if writer.flushes != wantFlushes {
				t.Fatal("stream flush boundary changed", writer.flushes)
			}
			if ending == "second-write-failure" {
				probe.ResponseID, probe.Sequence = protocol.StringValue("delivered-id"), mustProtocolValue(t, "42")
				observed, err = compiled.EncodeEvent(ctx, probe, options)
				if err != nil {
					t.Fatal(err)
				}
				writer.writeError = transportFailure
				if err := stream.emit(observed); !errors.Is(err, transportFailure) || validation.CommitDelivery() == nil {
					t.Fatal("second output failure advanced delivery", err)
				}
				writes := writer.writes
				if err := stream.emit(observed); !errors.Is(err, transportFailure) || writer.writes != writes || writer.flushes != 1 {
					t.Fatal("failed second output was sent again", err, writer.flushes)
				}
				return
			}
			if ending != "complete" {
				return // An uncertain write/flush is not a reusable stream.
			}
			err = emitFailureEvent(ctx, c, stream.plan, options, func(wire protocol.Value) error {
				fields, _ := wire.ReadObject()
				if !fields["responseId"].IsString("delivered-id") || fields["sequence"].JSONString() != "42" {
					t.Fatal("local failure ignored the final edited wire position", wire)
				}
				return stream.emit(wire)
			}, errors.New("local failure"))
			if err != nil {
				t.Fatal("local failure did not pass final stream validation", err)
			}
			if err := validation.Finish(); err != nil || writer.flushes != 2 {
				t.Fatal("failure delivery did not terminate exactly once", err, writer.flushes)
			}
		})
	}
}

func TestGatewayCarrierBatchDelivery(t *testing.T) {
	document := outputAwareStreamPackage(t)
	document.Spec.Documents["client-event"].Stream.Events["carrier.tail"] = protocol.ProtocolStreamEventSpec{{Action: "observe", AfterTerminal: true}}
	var declaration protocol.ProtocolContinuationMapping
	if err := mustProtocolValue(t, `{"encode_event":{"when":{"op":"equal","items":[{"op":"read","path":"/type"},{"op":"literal","value":"response.finished"}]},"program":{"op":"array","items":[{"op":"merge","policy":"last","items":[{"op":"read"},{"op":"object","fields":{"carrier":{"op":"map","source":{"op":"read","from":"runtime","path":"/continuation/tokens"},"body":{"op":"read","from":"item","path":"/token"}}}}]},{"op":"object","fields":{"type":{"op":"literal","value":"carrier.tail"},"responseId":{"op":"read","path":"/responseId"},"sequence":{"op":"integer","operation":"add","items":[{"op":"read","path":"/sequence"},{"op":"literal","value":1}]}}}]},"emitted":{"op":"if","when":{"op":"exists","source":{"op":"read","path":"/carrier"}},"then":{"op":"read","path":"/carrier"},"otherwise":{"op":"literal","value":[]}}}}`).Decode(&declaration); err != nil {
		t.Fatal(err)
	}
	document.Mapping.Continuation = &declaration
	compiled := compileSourceStreamPackage(t, document)
	document.Spec.Documents["client-event"].Stream.Events["carrier.tail"] = protocol.ProtocolStreamEventSpec{{Action: "observe"}}
	rejectTail := compileSourceStreamPackage(t, document)
	document.Spec.Documents["client-event"].Stream.Events["carrier.tail"] = protocol.ProtocolStreamEventSpec{{Action: "observe", AfterTerminal: true}}
	declaration.EncodeEvent.Emitted = protocol.Expression{Op: "literal", Value: mustProtocolValue(t, `[]`)}
	unconfirmedTail := compileSourceStreamPackage(t, document)
	codec, err := protocol.NewContinuationCodec([]byte("local carrier batch fixture"))
	if err != nil {
		t.Fatal(err)
	}
	node := protocol.Node{Kind: protocol.TextNode, Payload: protocol.StringValue("fixture")}
	sealed, err := codec.SealState(protocol.ContinuationRecord{Version: 1, ID: "one", Protocol: compiled.Identity(), Node: node, Digest: protocol.ContinuationNodeDigest(node), ExpiresAt: time.Now().Add(time.Hour).Unix()}, 4096)
	if err != nil {
		t.Fatal(err)
	}
	for _, ending := range []string{"complete", "first-frame-write-failure", "second-frame-write-failure", "second-frame-validation-failure", "unconfirmed-carriers", "flush-failure", "cancel-after-flush"} {
		t.Run(ending, func(t *testing.T) {
			selected := compiled
			if ending == "second-frame-validation-failure" {
				selected = rejectTail
			} else if ending == "unconfirmed-carriers" {
				selected = unconfirmedTail
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := newTestContext(httptest.NewRecorder())
			setTestRequest(c, httptest.NewRequest(http.MethodPost, "/generate", nil))
			defer flushTestResponse(c)
			writer := &deliveryCommitWriter{ExtWriter: startStream(c)}
			binding, err := selected.BindContinuation(protocol.EncodeEvent, selected.Identity(), protocol.Scope{}, true)
			if err != nil {
				t.Fatal(err)
			}
			defer binding.Release()
			if err := binding.Append(sealed); err != nil {
				t.Fatal(err)
			}
			validation, err := selected.NewWireStreamValidation(protocol.Scope{})
			if err != nil {
				t.Fatal(err)
			}
			defer validation.Release()
			options := (protocol.EvaluationContext{}).WithOutputStream(validation).WithContinuation(binding)
			present := true
			conversion, err := protocol.CompileConversion(protocol.ConversionPolicy{SchemaVersion: protocol.ConversionPolicySchemaVersion, ID: "carrier-edit", Rules: []protocol.ConversionRule{{ID: "marker", Enabled: true, Phase: protocol.ConversionWire, Action: "set", Path: "/marker", Value: protocol.StringValue("after"), Match: protocol.ConversionMatch{Path: "/marker", Present: &present}}}})
			if err != nil {
				t.Fatal(err)
			}
			stream := &gatewayStream{ctx: ctx, context: c, writer: writer, record: &usageRecord{FirstByteMs: 1},
				plan:      &gatewayResponsePlan{ingress: selected, operation: protocol.Operation{Transport: protocol.NDJSON}},
				candidate: gatewayCandidate{conversion: conversion, continuation: &gatewayContinuation{binding: binding}},
				limits:    selected.ResourceLimits(), options: options, finalValidation: validation}
			if err := stream.emit(mustProtocolValue(t, `{"type":"response.started","responseId":"r","sequence":0}`)); err != nil {
				t.Fatal(err)
			}
			failure := errors.New("synthetic carrier batch failure")
			wantWrites := 3
			wantWritesAtFlush := []int{1, 3}
			flushCallbacks := 0
			switch ending {
			case "first-frame-write-failure":
				writer.writeError, writer.failAt = failure, writer.writes+1
				wantWrites, wantWritesAtFlush = 2, []int{1}
			case "second-frame-write-failure":
				writer.writeError, writer.failAt = failure, writer.writes+2
				wantWritesAtFlush = []int{1}
			case "second-frame-validation-failure", "unconfirmed-carriers":
				wantWrites, wantWritesAtFlush = 1, []int{1}
			case "flush-failure":
				writer.flushError = failure
			}
			writer.afterFlush = func() {
				flushCallbacks++
				if !binding.HasPending() || ctx.Err() != nil {
					t.Fatalf("flush callback must precede carrier commit and cancellation: pending=%t, context=%v", binding.HasPending(), ctx.Err())
				}
				if ending == "cancel-after-flush" {
					cancel()
				}
			}
			terminal := mustProtocolValue(t, `{"type":"response.finished","responseId":"r","sequence":1,"marker":"before"}`)
			err = stream.emit(terminal)
			if writer.writes != wantWrites || !slices.Equal(writer.writesAtFlush, wantWritesAtFlush) {
				t.Fatalf("carrier batch write/flush ordering changed: writes=%d, writes at each flush=%v; want %d and %v", writer.writes, writer.writesAtFlush, wantWrites, wantWritesAtFlush)
			}
			if ending == "complete" || ending == "cancel-after-flush" {
				if err != nil || binding.HasPending() || binding.Finish() != nil || validation.Finish() != nil || writer.writes != 3 || writer.flushes != 2 {
					t.Fatal("carrier batch did not commit exactly once", err, writer.writes, writer.flushes)
				}
				if flushCallbacks != 1 || (ctx.Err() == context.Canceled) != (ending == "cancel-after-flush") || validation.CommitDelivery() == nil {
					t.Fatalf("carrier commit left an unexpected callback, cancellation or pending delivery: callbacks=%d context=%v", flushCallbacks, ctx.Err())
				}
				t.Logf("writes=%d, writes at each flush=%v, successful batch flush callbacks=%d, canceled=%t, no pending commit", writer.writes, writer.writesAtFlush, flushCallbacks, ctx.Err() == context.Canceled)
				return
			}
			if ending == "second-frame-validation-failure" || ending == "unconfirmed-carriers" {
				if err == nil || stream.deliveryFailure != err || flushCallbacks != 0 || !binding.HasPending() || binding.CommitDelivery() == nil || validation.CommitDelivery() == nil {
					t.Fatalf("invalid carrier tail did not revoke the entire unsent batch: %v", err)
				}
				if ending == "unconfirmed-carriers" && !strings.Contains(err.Error(), "did not confirm every planned token") {
					t.Fatalf("unconfirmed carrier lost its delivery diagnostic: %v", err)
				}
				return
			}
			if !errors.Is(err, failure) || flushCallbacks != 0 || !binding.HasPending() || binding.CommitDelivery() == nil || validation.CommitDelivery() == nil {
				t.Fatal("partial batch acquired successful delivery", err)
			}
			writes, flushes := writer.writes, writer.flushes
			if err := stream.emit(terminal); !errors.Is(err, failure) || writer.writes != writes || writer.flushes != flushes {
				t.Fatal("failed carrier batch was retried", err)
			}
			t.Logf("writes=%d, writes at each flush attempt=%v, both commits rejected, same-frame re-emit performed no I/O", writer.writes, writer.writesAtFlush)
		})
	}
}

func legacyStreamFusionFixture(t *testing.T, source, target *protocol.Compiled, input []protocol.Value) []protocol.Value {
	t.Helper()
	conversion, err := protocol.ResolveConversion(protocol.DefaultConversionPolicy(target, source))
	if err != nil {
		t.Fatal(err)
	}
	options := protocol.EvaluationContext{State: protocol.NewEvaluationState()}
	defer options.State.Release()
	route := protocol.ConversionContext{Source: source.Identity(), Target: target.Identity(), Transport: protocol.SSE, ResponseWire: true}
	var result []protocol.Value
	for _, wire := range input {
		frame, err := source.DecodeFrame(t.Context(), wire, options)
		if err != nil {
			t.Fatal(err)
		}
		events := make([]protocol.Event, len(frame.Events))
		for index, event := range frame.Events {
			events[index], err = conversion.Event(t.Context(), event, route, nil)
			if err != nil {
				t.Fatal(err)
			}
		}
		frames, err := target.EncodeConvertedFrame(t.Context(), frame, events, options)
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, frames...)
	}
	return result
}
