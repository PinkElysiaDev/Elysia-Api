package protocol

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRuntimeNativeSpecializationForCustomProtocol(t *testing.T) {
	// Author a completely custom DSL 3 protocol never seen at build time!
	customPkg := `{
		"schemaVersion": 5,
		"spec": {
			"id": "acme-custom-prompt",
			"name": "Acme Custom Prompt",
			"version": "1.0.0",
			"family": "acme",
			"wireVersion": "v1",
			"documents": {
				"req": {
					"schema": {
						"type": "object",
						"required": ["model_id", "prompt"],
						"allowUnknown": false,
						"properties": {
							"model_id": {"type": "string"},
							"prompt": {"type": "string"},
							"temp": {"type": "number"}
						}
					}
				},
				"resp": {
					"schema": {
						"type": "object",
						"required": ["resp_id", "model_id", "reply"],
						"allowUnknown": false,
						"properties": {
							"resp_id": {"type": "string"},
							"model_id": {"type": "string"},
							"reply": {"type": "string"}
						}
					}
				}
			},
			"operations": {
				"generate": {
					"kind": "generate",
					"method": "POST",
					"path": "/v1/acme/generate",
					"transport": "http_json",
					"request": "req",
					"response": "resp",
					"auth": {"location": "header", "name": "Authorization", "prefix": "Bearer "}
				}
			}
		},
		"mapping": {
			"coreVersion": 2,
			"dslVersion": 3,
			"native": {"preserve": true},
			"capabilities": {"text": true},
			"operations": {
				"generate": {"request": "encode_request", "response": "decode_response"}
			},
			"directions": {
				"decode_request": {
					"document": "req",
					"effects": [
						{"id": "model", "kind": "emit", "path": "/model", "target": "/model_id", "when": {"op": "exists", "source": {"op": "read", "path": "/model_id"}}}
					],
					"program": {
						"op": "object",
						"fields": {
							"schemaVersion": {"op": "literal", "value": 2},
							"model": {"op": "read", "path": "/model_id", "required": true},
							"content": {
								"op": "array",
								"items": [{
									"op": "object",
									"fields": {
										"kind": {"op": "literal", "value": "message"},
										"role": {"op": "literal", "value": "user"},
										"children": {
											"op": "array",
											"items": [{
												"op": "object",
												"fields": {
													"kind": {"op": "literal", "value": "text"},
													"payload": {"op": "read", "path": "/prompt", "required": true}
												}
											}]
										}
									}
								}]
							},
							"parameters": {
								"op": "object",
								"fields": {
									"temperature": {"op": "read", "path": "/temp"}
								}
							}
						}
					}
				},
				"encode_request": {
					"document": "req",
					"effects": [
						{"id": "model", "kind": "emit", "path": "/model", "target": "/model_id", "when": {"op": "exists", "source": {"op": "read", "path": "/model"}}}
					],
					"program": {
						"op": "object",
						"fields": {
							"model_id": {"op": "read", "path": "/model", "required": true},
							"prompt": {"op": "read", "path": "/content/0/children/0/payload", "required": true},
							"temp": {"op": "read", "path": "/parameters/temperature"}
						}
					}
				},
				"decode_response": {
					"document": "resp",
					"effects": [
						{"id": "model", "kind": "emit", "path": "/model", "target": "/model_id", "when": {"op": "exists", "source": {"op": "read", "path": "/model_id"}}}
					],
					"program": {
						"op": "object",
						"fields": {
							"schemaVersion": {"op": "literal", "value": 2},
							"id": {"op": "read", "path": "/resp_id", "required": true},
							"model": {"op": "read", "path": "/model_id", "required": true},
							"status": {"op": "literal", "value": "completed"},
							"content": {
								"op": "array",
								"items": [{
									"op": "object",
									"fields": {
										"kind": {"op": "literal", "value": "text"},
										"payload": {"op": "read", "path": "/reply", "required": true}
									}
								}]
							}
						}
					}
				},
				"encode_response": {
					"document": "resp",
					"effects": [
						{"id": "model", "kind": "emit", "path": "/model", "target": "/model_id", "when": {"op": "exists", "source": {"op": "read", "path": "/model"}}}
					],
					"program": {
						"op": "object",
						"fields": {
							"resp_id": {"op": "read", "path": "/id", "required": true},
							"model_id": {"op": "read", "path": "/model", "required": true},
							"reply": {"op": "read", "path": "/content/0/payload", "required": true}
						}
					}
				}
			},
			"samples": []
		}
	}`

	compiler, err := NewCompiler(DefaultLimits(), nil)
	if err != nil {
		t.Fatalf("NewCompiler: %v", err)
	}
	compiled, issues := compiler.CompilePackage([]byte(customPkg))
	if err := IssuesError(issues); err != nil {
		t.Fatalf("CompilePackage failed: %v", err)
	}
	if !compiled.HasNativeCodec() {
		t.Fatalf("expected runtime flat native specialization to attach to arbitrary custom protocol")
	}
	ir := compiled.InspectNativeIR()
	if !ir.Request.Supported || ir.Request.ModelKey != "model_id" || ir.Request.PromptKey != "prompt" {
		t.Fatalf("unexpected RequestIR: %+v", ir.Request)
	}
	if !ir.Response.Supported || ir.Response.ModelKey != "model_id" || ir.Response.TextKey != "reply" {
		t.Fatalf("unexpected ResponseIR: %+v", ir.Response)
	}

	// Verify byte-for-byte parity between runtime native specialization and declarative VM!
	ctx := context.Background()
	reqWire := `{"model_id":"client-alias","prompt":"hello custom world","temp":0.5}`
	reqVal, err := ParseValueText(reqWire)
	if err != nil {
		t.Fatal(err)
	}

	nativeReq, handled, err := compiled.nativeCodec.DecodeRequest(ctx, compiled, reqVal, EvaluationContext{})
	if err != nil || !handled {
		t.Fatalf("expected native request decode hit: handled=%v err=%v", handled, err)
	}
	vmReq, err := compiled.DecodeRequestValue(ctx, reqVal, EvaluationContext{disableNativeRegions: true})
	if err != nil {
		t.Fatalf("VM decode failed: %v", err)
	}
	nativeReq.Model = StringValue("upstream-model")
	vmReq.Model = StringValue("upstream-model")

	nativeEnc, handled, err := compiled.nativeCodec.EncodeRequest(ctx, compiled, nativeReq, EvaluationContext{})
	if err != nil || !handled {
		t.Fatalf("expected native O(1) splice request encode hit: handled=%v err=%v", handled, err)
	}
	vmEnc, err := compiled.EncodeRequestValue(ctx, vmReq, EvaluationContext{disableNativeRegions: true})
	if err != nil {
		t.Fatalf("VM encode failed: %v", err)
	}
	if !jsonEqual(t, nativeEnc.JSONString(), vmEnc.JSONString()) {
		t.Fatalf("request mismatch:\nnative: %s\nvm:     %s", nativeEnc.JSONString(), vmEnc.JSONString())
	}

	// Cross-protocol direct linear []byte encode (no Native/nativeProof).
	crossReq := *nativeReq
	crossReq.Native = nil
	crossReq.nativeProof = nil
	crossEnc, handled, err := compiled.nativeCodec.EncodeRequest(ctx, compiled, &crossReq, EvaluationContext{})
	if err != nil || !handled {
		t.Fatalf("expected cross-protocol native request encode hit: handled=%v err=%v", handled, err)
	}
	if !jsonEqual(t, crossEnc.JSONString(), vmEnc.JSONString()) {
		t.Fatalf("cross-protocol request mismatch:\nnative: %s\nvm:     %s", crossEnc.JSONString(), vmEnc.JSONString())
	}

	// Response roundtrip parity
	respWire := `{"model_id":"upstream-model","reply":"custom reply ok","resp_id":"r_123"}`
	respVal, err := ParseValueText(respWire)
	if err != nil {
		t.Fatal(err)
	}
	nativeResp, handled, err := compiled.nativeCodec.DecodeResponse(ctx, compiled, respVal, EvaluationContext{})
	if err != nil || !handled {
		t.Fatalf("expected native response decode hit: handled=%v err=%v", handled, err)
	}
	vmResp, err := compiled.DecodeResponseValue(ctx, respVal, EvaluationContext{disableNativeRegions: true})
	if err != nil {
		t.Fatalf("VM response decode failed: %v", err)
	}
	nativeResp.Model = StringValue("client-alias")
	vmResp.Model = StringValue("client-alias")

	nativeRespEnc, handled, err := compiled.nativeCodec.EncodeResponse(ctx, compiled, nativeResp, EvaluationContext{})
	if err != nil || !handled {
		t.Fatalf("expected native response encode hit: handled=%v err=%v", handled, err)
	}
	vmRespEnc, err := compiled.EncodeResponseValue(ctx, vmResp, EvaluationContext{disableNativeRegions: true})
	if err != nil {
		t.Fatalf("VM response encode failed: %v", err)
	}
	if !jsonEqual(t, nativeRespEnc.JSONString(), vmRespEnc.JSONString()) {
		t.Fatalf("response mismatch:\nnative: %s\nvm:     %s", nativeRespEnc.JSONString(), vmRespEnc.JSONString())
	}
}

func jsonEqual(t *testing.T, a, b string) bool {
	t.Helper()
	var av, bv any
	if err := json.Unmarshal([]byte(a), &av); err != nil {
		t.Fatalf("invalid json a %q: %v", a, err)
	}
	if err := json.Unmarshal([]byte(b), &bv); err != nil {
		t.Fatalf("invalid json b %q: %v", b, err)
	}
	ab, _ := json.Marshal(av)
	bb, _ := json.Marshal(bv)
	return string(ab) == string(bb)
}

func compileEmbeddedPreset(t *testing.T, folder string) *Compiled {
	t.Helper()
	value, err := embeddedPresetPackage(folder)
	if err != nil {
		t.Fatal(err)
	}
	compiler, err := NewCompiler(DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	compiled, issues := compiler.Compile(value.Bytes())
	if err := IssuesError(issues); err != nil {
		t.Fatal(err)
	}
	return compiled
}

// relayToAnthropic relays raw source frames to the Anthropic target the way the
// gateway does and returns the emitted frames with the output validation and
// the encoder state left after delivery. mapping runs the declarative program
// for every frame instead of the native text delta hooks.
func relayToAnthropic(t *testing.T, source, target *Compiled, frames []string, mapping bool) ([]string, []NativeReceiptKind, *packageStreamValidation, *packageStreamState) {
	t.Helper()
	ctx := t.Context()
	conv, err := ResolveConversionForPair(target, source, DefaultConversionPolicy(target, source))
	if err != nil {
		t.Fatal(err)
	}
	base, err := (EvaluationContext{Scope: Scope{Model: "m"}}).WithOperation("parity", 1)
	if err != nil {
		t.Fatal(err)
	}
	base.State = NewEvaluationState()
	defer base.State.Release()
	base.Diagnostics = &DiagnosticSink{}
	base.ClientOutput = &ClientOutput{}
	route := (ConversionContext{Source: source.Identity(), Target: target.Identity(), Model: "m", Transport: SSE}).WithOperation(base).WithOwnedInput()
	options := base.WithConversion(conv, route)
	in, err := source.NewWireInputStreamValidation(options.Scope)
	if err != nil {
		t.Fatal(err)
	}
	out, err := target.NewWireStreamValidation(options.Scope)
	if err != nil {
		t.Fatal(err)
	}
	options = options.WithOutputStream(out)
	scope := NewWireValidationScope()
	var emitted []string
	var receipts []NativeReceiptKind
	// Mirror the gateway: a same-protocol relay keeps the native fingerprint of
	// each source frame, a cross-protocol one omits it.
	decodeOptions := options
	if !CanPreserveNative(Provenance{Protocol: source.Identity(), Direction: DecodeEvent, Scope: options.Scope}, Target{Protocol: target.Identity(), Direction: EncodeEvent}) {
		decodeOptions = decodeOptions.WithCrossProtocolStream()
	}
	for _, raw := range frames {
		value, err := ParseValueText(raw)
		if err != nil {
			t.Fatal(err)
		}
		frame, err := in.DecodeFrame(ctx, value, decodeOptions)
		if err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		frameRoute, err := conv.WithFrameUsage(route, frame.Events)
		if err != nil {
			t.Fatal(err)
		}
		var invocations []EventInvocation
		for _, event := range frame.Events {
			next, err := conv.Event(ctx, event, frameRoute, options.Diagnostics)
			if err != nil {
				t.Fatalf("convert %s: %v", raw, err)
			}
			invocations = append(invocations, EventInvocation{Event: next, ClientOutput: options.ClientOutput})
		}
		scope.Reset()
		encodeOptions := options.WithSharedWireValidationScope(scope)
		encodeOptions.disableNativeRegions = mapping
		encoded, err := target.EncodeProjectedEvents(ctx, frame, invocations, encodeOptions)
		if err != nil {
			t.Fatalf("encode %s: %v", raw, err)
		}
		receipts = append(receipts, scope.receipt.Kind)
		for _, outFrame := range encoded {
			emitted = append(emitted, outFrame.Value.JSONString())
			if err := out.ConsumeTransformed(ctx, outFrame.Value, outFrame.Value, encodeOptions); err != nil {
				t.Fatalf("consume %s: %v", outFrame.Value.JSONString(), err)
			}
			if err := out.CommitDelivery(); err != nil {
				t.Fatal(err)
			}
		}
	}
	return emitted, receipts, out.packageStream, base.State.packageStates[executionStateKey{compiled: target, direction: EncodeEvent}]
}

// The Anthropic text delta hooks must leave exactly what the mapping leaves:
// the same frame bytes, the same output validation and the same encoder state,
// for a same-protocol stream and for a cross-protocol one. The stream then
// goes on through the mapping, so a hook-moved state has to stay usable.
func TestAnthropicStreamTextDeltaMatchesMapping(t *testing.T) {
	target := compileEmbeddedPreset(t, "anthropic")
	// Plain ASCII, a non-ASCII letter, JSON escapes and an emoji outside the
	// BMP, all as they appear on the wire.
	deltas := []string{`Hello`, ` wörld`, `\n\"quoted\"`, ` 👋`}
	anthropic := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	}
	chat := []string{`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`}
	for _, delta := range deltas {
		anthropic = append(anthropic, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+delta+`"}}`)
		chat = append(chat, `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"`+delta+`"}}]}`)
	}
	chat = append(chat,
		`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`)
	anthropic = append(anthropic,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`,
		`{"type":"message_stop"}`)
	// Each pairing lists the source frames whose single event is a steady text
	// delta: the hooks must take exactly those and leave the rest to the mapping.
	for _, test := range []struct {
		name   string
		source *Compiled
		frames []string
		deltas []int
	}{
		{"anthropic to anthropic", target, anthropic, []int{2, 3, 4, 5}},
		// The first chat content chunk also opens the item, so the mapping keeps it.
		{"chat to anthropic", compileEmbeddedPreset(t, "openai-chat"), chat, []int{2, 3, 4}},
	} {
		t.Run(test.name, func(t *testing.T) {
			mapping, mappingReceipts, mappingOut, mappingState := relayToAnthropic(t, test.source, target, test.frames, true)
			native, nativeReceipts, nativeOut, nativeState := relayToAnthropic(t, test.source, target, test.frames, false)
			hooked := map[int]bool{}
			for _, index := range test.deltas {
				hooked[index] = true
			}
			for index := range test.frames {
				want := NativeReceiptNone
				if hooked[index] {
					want = NativeReceiptAnthropicTextDelta
				}
				if mappingReceipts[index] != NativeReceiptNone || nativeReceipts[index] != want {
					t.Fatalf("source frame %d: receipts mapping %v, native %v; want none and %v", index, mappingReceipts[index], nativeReceipts[index], want)
				}
			}
			if len(mapping) != len(native) {
				t.Fatalf("frames: mapping %d, native %d", len(mapping), len(native))
			}
			for index := range mapping {
				if mapping[index] != native[index] {
					t.Fatalf("frame %d: mapping %s, native %s", index, mapping[index], native[index])
				}
			}
			for _, state := range []struct {
				name    string
				mapping any
				native  any
			}{
				{"output validation", mappingOut, nativeOut},
				{"encoder state", mappingState, nativeState},
			} {
				mapping, native := reflect.ValueOf(state.mapping), reflect.ValueOf(state.native)
				if differences := stateDifferences(state.name, mapping.Elem(), native.Elem()); len(differences) != 0 {
					t.Fatalf("native stream hooks diverge from the mapping: %s", strings.Join(differences, "; "))
				}
			}
		})
	}
}

func TestAnthropicStreamThinkingAndToolDeltasMatchMapping(t *testing.T) {
	target := compileEmbeddedPreset(t, "anthropic")
	chatSource := compileEmbeddedPreset(t, "openai-chat")

	anthropicMixed := []string{
		`{"type":"message_start","message":{"id":"msg_mix","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 1"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":" -> \"step 2\""}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"Paris\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Done."}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":7}}`,
		`{"type":"message_stop"}`,
	}
	chatTools := []string{
		`{"id":"chatcmpl-t","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":""}}]}}]}`,
		`{"id":"chatcmpl-t","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`,
		`{"id":"chatcmpl-t","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\""}}]}}]}`,
		`{"id":"chatcmpl-t","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}}]}`,
		`{"id":"chatcmpl-t","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"chatcmpl-t","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
	}

	for _, tc := range []struct {
		name     string
		source   *Compiled
		frames   []string
		receipts map[int]NativeReceiptKind
	}{
		{
			name:   "anthropic_thinking_tool_text",
			source: target,
			frames: anthropicMixed,
			receipts: map[int]NativeReceiptKind{
				2:  NativeReceiptAnthropicThinkingDelta,
				3:  NativeReceiptAnthropicThinkingDelta,
				6:  NativeReceiptAnthropicToolInputDelta,
				7:  NativeReceiptAnthropicToolInputDelta,
				10: NativeReceiptAnthropicTextDelta,
			},
		},
		{
			// OpenAI Chat decodes each tool argument chunk into a two-event frame
			// (ItemSnapshot + ItemDelta). Native hooks must stay off while a
			// multi-event packageStreamTransaction is open and keep exact parity.
			name:     "chat_tool_to_anthropic",
			source:   chatSource,
			frames:   chatTools,
			receipts: map[int]NativeReceiptKind{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapping, mappingReceipts, mappingOut, mappingState := relayToAnthropic(t, tc.source, target, tc.frames, true)
			nativeFrames, nativeReceipts, nativeOut, nativeState := relayToAnthropic(t, tc.source, target, tc.frames, false)
			for index := range tc.frames {
				want := tc.receipts[index]
				if mappingReceipts[index] != NativeReceiptNone || nativeReceipts[index] != want {
					t.Fatalf("source frame %d: receipts mapping=%v native=%v, want none and %v", index, mappingReceipts[index], nativeReceipts[index], want)
				}
			}
			if len(mapping) != len(nativeFrames) {
				t.Fatalf("frames: mapping %d, native %d", len(mapping), len(nativeFrames))
			}
			for index := range mapping {
				if mapping[index] != nativeFrames[index] {
					t.Fatalf("frame %d: mapping %s, native %s", index, mapping[index], nativeFrames[index])
				}
			}
			for _, st := range []struct {
				name    string
				mapping any
				native  any
			}{
				{"output validation", mappingOut, nativeOut},
				{"encoder state", mappingState, nativeState},
			} {
				if diffs := stateDifferences(st.name, reflect.ValueOf(st.mapping).Elem(), reflect.ValueOf(st.native).Elem()); len(diffs) != 0 {
					t.Fatalf("native stream hooks diverge from mapping: %s", strings.Join(diffs, "; "))
				}
			}
		})
	}
}

// stateDifferences names the leaf paths where two stream states disagree, so a
// parity failure points at the field instead of dumping both states.
func stateDifferences(path string, a, b reflect.Value) []string {
	if !a.IsValid() || !b.IsValid() {
		if a.IsValid() != b.IsValid() {
			return []string{path}
		}
		return nil
	}
	if a.Type() != b.Type() {
		return []string{path + " (type)"}
	}
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() || a.Pointer() == b.Pointer() {
			if a.IsNil() != b.IsNil() {
				return []string{path}
			}
			return nil
		}
		return stateDifferences(path, a.Elem(), b.Elem())
	case reflect.Interface:
		if a.IsNil() || b.IsNil() {
			if a.IsNil() != b.IsNil() {
				return []string{path}
			}
			return nil
		}
		return stateDifferences(path, a.Elem(), b.Elem())
	case reflect.Struct:
		var differences []string
		for index := 0; index < a.NumField(); index++ {
			differences = append(differences, stateDifferences(path+"."+a.Type().Field(index).Name, a.Field(index), b.Field(index))...)
		}
		return differences
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			if a.Kind() == reflect.Slice && a.IsNil() != b.IsNil() {
				return []string{fmt.Sprintf("%s (nil %v vs %v)", path, a.IsNil(), b.IsNil())}
			}
			return []string{fmt.Sprintf("%s (len %d vs %d)", path, a.Len(), b.Len())}
		}
		var differences []string
		for index := 0; index < a.Len(); index++ {
			differences = append(differences, stateDifferences(fmt.Sprintf("%s[%d]", path, index), a.Index(index), b.Index(index))...)
		}
		return differences
	case reflect.Map:
		if a.Len() != b.Len() || a.IsNil() != b.IsNil() {
			return []string{fmt.Sprintf("%s (len %d vs %d)", path, a.Len(), b.Len())}
		}
		var differences []string
		for _, key := range a.MapKeys() {
			differences = append(differences, stateDifferences(path+"["+stateKey(key)+"]", a.MapIndex(key), b.MapIndex(key))...)
		}
		return differences
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		if a.Pointer() != b.Pointer() {
			return []string{path}
		}
	case reflect.String:
		if a.String() != b.String() {
			return []string{fmt.Sprintf("%s (%q vs %q)", path, a.String(), b.String())}
		}
	case reflect.Bool:
		if a.Bool() != b.Bool() {
			return []string{fmt.Sprintf("%s (%v vs %v)", path, a.Bool(), b.Bool())}
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if a.Int() != b.Int() {
			return []string{fmt.Sprintf("%s (%d vs %d)", path, a.Int(), b.Int())}
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if a.Uint() != b.Uint() {
			return []string{fmt.Sprintf("%s (%d vs %d)", path, a.Uint(), b.Uint())}
		}
	case reflect.Float32, reflect.Float64:
		if a.Float() != b.Float() {
			return []string{fmt.Sprintf("%s (%v vs %v)", path, a.Float(), b.Float())}
		}
	}
	return nil
}

func stateKey(key reflect.Value) string {
	switch key.Kind() {
	case reflect.String:
		return key.String()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(key.Int(), 10)
	}
	return "?"
}

func TestGenericFlatCodecRespectsWireAssertions(t *testing.T) {
	doc := textProtocolPackage(t)
	reqDoc := doc.Spec.Documents["request"]
	reqDoc.Assertions = []WireAssertion{
		{Path: "/prompt", Check: &Expression{Op: "equal", Items: []Expression{readExpression("input", ""), literalExpression("allowed")}}, Reason: "prompt must be allowed"},
	}
	doc.Spec.Documents["request"] = reqDoc
	respDoc := doc.Spec.Documents["provider-response"]
	respDoc.Assertions = []WireAssertion{
		{Path: "/reply", Check: &Expression{Op: "equal", Items: []Expression{readExpression("input", ""), literalExpression("ok")}}, Reason: "reply must be ok"},
	}
	doc.Spec.Documents["provider-response"] = respDoc
	compiled := compilePackageForTest(t, doc)

	if _, err := compiled.DecodeRequestValue(t.Context(), Value{raw: `{"model":"m","prompt":"forbidden"}`}, EvaluationContext{}); err == nil {
		t.Fatal("DecodeRequestValue bypassed wire assertion on generic flat protocol")
	}
	if _, err := compiled.DecodeRequestValue(t.Context(), Value{raw: `{"model":"m","prompt":"allowed"}`}, EvaluationContext{}); err != nil {
		t.Fatalf("DecodeRequestValue rejected valid input: %v", err)
	}
	if _, err := compiled.DecodeResponseValue(t.Context(), Value{raw: `{"reply":"bad"}`}, EvaluationContext{}); err == nil {
		t.Fatal("DecodeResponseValue bypassed wire assertion on generic flat protocol")
	}
	if _, err := compiled.DecodeResponseValue(t.Context(), Value{raw: `{"reply":"ok"}`}, EvaluationContext{}); err != nil {
		t.Fatalf("DecodeResponseValue rejected valid input: %v", err)
	}
}

func TestGenericFlatSpecializationSoundness(t *testing.T) {
	ctx := t.Context()

	t.Run("spec_document_enum_and_nullable_fall_back_to_vm", func(t *testing.T) {
		doc := textProtocolPackage(t)
		reqDoc := doc.Spec.Documents["request"]
		prop := reqDoc.Schema.Properties["prompt"]
		prop.Enum = []Value{StringValue("allowed")}
		reqDoc.Schema.Properties["prompt"] = prop
		doc.Spec.Documents["request"] = reqDoc
		compiled := compilePackageForTest(t, doc)
		if compiled.InspectNativeIR().Request.Supported {
			t.Fatal("enum property must disable generic flat RequestIR")
		}
		if _, err := compiled.DecodeRequestValue(ctx, Value{raw: `{"model":"m","prompt":"forbidden"}`}, EvaluationContext{}); err == nil {
			t.Fatal("enum violation was not rejected")
		}
	})

	t.Run("reject_effect_and_final_check_fall_back_to_vm", func(t *testing.T) {
		doc := textProtocolPackage(t)
		dec := doc.Mapping.Directions[DecodeRequest]
		dec.Effects = append(dec.Effects, ProtocolSemanticEffect{
			ID:     "deny-bad-prompt",
			Kind:   "reject",
			Path:   "/content",
			Reason: "blocked prompt",
			When:   &Expression{Op: "equal", Items: []Expression{readExpression("input", "/prompt"), literalExpression("blocked")}},
		})
		doc.Mapping.Directions[DecodeRequest] = dec
		compiled := compilePackageForTest(t, doc)
		if compiled.InspectNativeIR().Request.Supported {
			t.Fatal("reject effect must disable generic flat RequestIR")
		}
		if _, err := compiled.DecodeRequestValue(ctx, Value{raw: `{"model":"m","prompt":"blocked"}`}, EvaluationContext{}); err == nil || !strings.Contains(err.Error(), "blocked prompt") {
			t.Fatalf("err = %v, want blocked prompt", err)
		}
	})

	t.Run("asymmetric_encode_disables_flat_encode_and_splice", func(t *testing.T) {
		doc := textProtocolPackage(t)
		doc.Mapping.Native.Preserve = true
		reqDoc := doc.Spec.Documents["request"]
		reqDoc.Schema.Properties["tag"] = ValueSchema{Type: StringType}
		doc.Spec.Documents["request"] = reqDoc
		dec := doc.Mapping.Directions[DecodeRequest]
		dec.Effects = []ProtocolSemanticEffect{{
			ID: "model", Kind: "emit", Path: "/model", Target: "/model",
			When: expressionPointer(Expression{Op: "exists", Source: expressionPointer(readExpression("input", "/model"))}),
		}}
		doc.Mapping.Directions[DecodeRequest] = dec
		enc := doc.Mapping.Directions[EncodeRequest]
		enc.Effects = []ProtocolSemanticEffect{{
			ID: "model", Kind: "emit", Path: "/model", Target: "/model",
			When: expressionPointer(Expression{Op: "exists", Source: expressionPointer(readExpression("input", "/model"))}),
		}}
		enc.Program.Fields["tag"] = Expression{
			Op:        "if",
			When:      expressionPointer(Expression{Op: "present", Source: expressionPointer(readExpression("input", "/parameters/tag"))}),
			Then:      expressionPointer(readExpression("input", "/parameters/tag")),
			Otherwise: expressionPointer(literalExpression("default-tag")),
		}
		doc.Mapping.Directions[EncodeRequest] = enc
		compiled := compilePackageForTest(t, doc)
		ir := compiled.InspectNativeIR().Request
		if !ir.Supported || !ir.EncodeDisabled || ir.CanSpliceModel {
			t.Fatalf("asymmetric encode must keep flat decode but disable flat encode & splice: %+v", ir)
		}
		req, err := compiled.DecodeRequestValue(ctx, Value{raw: `{"model":"m","prompt":"hi"}`}, EvaluationContext{})
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		req.Native = nil
		out, err := compiled.EncodeRequestValue(ctx, req, EvaluationContext{})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if !strings.Contains(out.JSONString(), `"tag":"default-tag"`) {
			t.Fatalf("asymmetric encode field lost: %s", out.JSONString())
		}
	})

	t.Run("conditional_if_in_decode_disables_flat_ir", func(t *testing.T) {
		doc := textProtocolPackage(t)
		reqDoc := doc.Spec.Documents["request"]
		reqDoc.Schema.Properties["temp"] = ValueSchema{Type: NumberType}
		doc.Spec.Documents["request"] = reqDoc
		dec := doc.Mapping.Directions[DecodeRequest]
		dec.Effects = []ProtocolSemanticEffect{{
			ID: "model", Kind: "emit", Path: "/model", Target: "/model",
			When: expressionPointer(Expression{Op: "exists", Source: expressionPointer(readExpression("input", "/model"))}),
		}}
		dec.Program.Fields["parameters"] = Expression{
			Op: "object",
			Fields: map[string]Expression{
				"temperature": {
					Op:        "if",
					When:      expressionPointer(Expression{Op: "present", Source: expressionPointer(readExpression("input", "/temp"))}),
					Then:      expressionPointer(readExpression("input", "/temp")),
					Otherwise: expressionPointer(literalExpression(0.7)),
				},
			},
		}
		doc.Mapping.Directions[DecodeRequest] = dec
		compiled := compilePackageForTest(t, doc)
		if compiled.InspectNativeIR().Request.Supported {
			t.Fatal("conditional if read must not be unwrapped into flat RequestIR")
		}
		req, err := compiled.DecodeRequestValue(ctx, Value{raw: `{"model":"m","prompt":"hi"}`}, EvaluationContext{})
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if got := req.Parameters["temperature"].JSONString(); got != "0.7" {
			t.Fatalf("temperature default = %q, want 0.7", got)
		}
	})

	t.Run("preserve_unknown_native_extension_on_encode", func(t *testing.T) {
		doc := textProtocolPackage(t)
		doc.Mapping.Native.Preserve = true
		reqDoc := doc.Spec.Documents["request"]
		reqDoc.Schema.AllowUnknown = true
		doc.Spec.Documents["request"] = reqDoc
		compiled := compilePackageForTest(t, doc)

		req, err := compiled.DecodeRequestValue(ctx, Value{raw: `{"model":"m","prompt":"hi","vendor_ext":42}`}, EvaluationContext{})
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		req.Model = StringValue("m2")
		out, err := compiled.EncodeRequestValue(ctx, req, EvaluationContext{})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if !strings.Contains(out.JSONString(), `"vendor_ext":42`) {
			t.Fatalf("unknown native extension dropped: %s", out.JSONString())
		}
	})

	t.Run("missing_required_mapping_field_rejected", func(t *testing.T) {
		doc := textProtocolPackage(t)
		reqDoc := doc.Spec.Documents["request"]
		reqDoc.Schema.Properties["temp"] = ValueSchema{Type: NumberType}
		doc.Spec.Documents["request"] = reqDoc
		dec := doc.Mapping.Directions[DecodeRequest]
		dec.Program.Fields["parameters"] = Expression{
			Op: "object",
			Fields: map[string]Expression{
				"temperature": {Op: "read", Path: "/temp", Required: true},
			},
		}
		doc.Mapping.Directions[DecodeRequest] = dec
		enc := doc.Mapping.Directions[EncodeRequest]
		enc.Program.Fields["temp"] = readExpression("input", "/parameters/temperature")
		doc.Mapping.Directions[EncodeRequest] = enc
		compiled := compilePackageForTest(t, doc)

		if _, err := compiled.DecodeRequestValue(ctx, Value{raw: `{"model":"m","prompt":"hi"}`}, EvaluationContext{}); err == nil {
			t.Fatal("missing required mapped parameter was accepted")
		}
	})

	t.Run("appendQuotedJSONKey_escapes_special_characters", func(t *testing.T) {
		got := string(appendQuotedJSONKey(nil, `bad"key\name`))
		if got != `"bad\"key\\name"` {
			t.Fatalf("appendQuotedJSONKey = %s, want %q", got, `"bad\"key\\name"`)
		}
	})
}

func TestStreamNativeReplaySyncAndGuards(t *testing.T) {
	ctx := t.Context()
	oai := compileEmbeddedPreset(t, "openai-chat")
	ant := compileEmbeddedPreset(t, "anthropic")

	t.Run("openai_chat_same_protocol_replay_keeps_encoder_state_and_ranges_in_sync", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			opening string
			deltas  []int
		}{
			{
				name:    "nonempty_opening",
				opening: `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}]}`,
				deltas:  []int{1, 2, 3},
			},
			{
				name:    "empty_opening",
				opening: `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
				// First non-empty delta initializes posTracker spans via VM; subsequent deltas hit native receipt.
				deltas: []int{2, 3},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				frames := []string{
					tc.opening,
					`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":" there"},"finish_reason":null}]}`,
					`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":" world"},"finish_reason":null}]}`,
					`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"!"},"finish_reason":null}]}`,
					`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				}
				mappingFrames, mappingReceipts, mappingOut, mappingState := relayToAnthropic(t, oai, oai, frames, true)
				nativeFrames, nativeReceipts, nativeOut, nativeState := relayToAnthropic(t, oai, oai, frames, false)
				if !slices.Equal(mappingFrames, nativeFrames) {
					t.Fatalf("frames diverged:\nmapping=%v\nnative=%v", mappingFrames, nativeFrames)
				}
				hooked := map[int]bool{}
				for _, idx := range tc.deltas {
					hooked[idx] = true
				}
				for idx := range frames {
					want := NativeReceiptNone
					if hooked[idx] {
						want = NativeReceiptOpenAIChatTextDelta
					}
					if mappingReceipts[idx] != NativeReceiptNone || nativeReceipts[idx] != want {
						t.Fatalf("frame %d: receipts mapping=%v native=%v, want none/%v", idx, mappingReceipts[idx], nativeReceipts[idx], want)
					}
				}
				for _, pair := range []struct {
					name    string
					mapping any
					native  any
				}{
					{"output validation", mappingOut, nativeOut},
					{"encoder state", mappingState, nativeState},
				} {
					mVal, nVal := reflect.ValueOf(pair.mapping), reflect.ValueOf(pair.native)
					if diffs := stateDifferences(pair.name, mVal.Elem(), nVal.Elem()); len(diffs) != 0 {
						t.Fatalf("native stream replay diverged from mapping: %s", strings.Join(diffs, "; "))
					}
				}
			})
		}
	})

	t.Run("clean_delta_mutation_and_pointer_aliasing_detected", func(t *testing.T) {
		idx := 0
		orig := Event{
			SchemaVersion: ProtocolCoreVersion,
			Type:          ItemDelta,
			ResponseID:    StringValue("r1"),
			ParentID:      StringValue("choice:0"),
			ItemID:        StringValue("text"),
			Index:         &idx,
			Delta:         StringValue("hi"),
		}
		snap := cloneCleanDeltaEvent(orig)
		if !isUnmodifiedCleanDelta(snap, orig) {
			t.Fatal("cloned identical event must match")
		}
		// Mutating original Index pointer in-place must NOT mutate the snapshot.
		*orig.Index = 7
		if isUnmodifiedCleanDelta(snap, orig) {
			t.Fatal("mutating *Index must invalidate clean-delta equality")
		}
		*orig.Index = 0
		for _, tc := range []struct {
			name   string
			mutate func(*Event)
		}{
			{"error", func(e *Event) { e.Error = Value{raw: `{"message":"boom"}`} }},
			{"call_id", func(e *Event) { e.CallID = StringValue("call_1") }},
			{"control", func(e *Event) { e.Control = &ControlState{} }},
			{"collection", func(e *Event) { e.Collection = "extra" }},
		} {
			cur := cloneCleanDeltaEvent(orig)
			tc.mutate(&cur)
			if isUnmodifiedCleanDelta(snap, cur) {
				t.Fatalf("mutating %s must invalidate clean-delta equality", tc.name)
			}
		}
	})

	t.Run("openai_chat_nativeWhen_gates_replay_before_stream_start", func(t *testing.T) {
		// Decode two OpenAI Chat chunks into an input stream, then attempt to replay
		// chunk 1 directly onto a brand-new output stream (runtime /stream/started == false).
		// nativeWhen must block replay so the encoder emits role:"assistant" instead of raw chunk 1.
		opOpts, err := (EvaluationContext{Scope: Scope{Model: "m"}}).WithOperation("req-nw", 1)
		if err != nil {
			t.Fatal(err)
		}
		opOpts.State = NewEvaluationState()
		defer opOpts.State.Release()
		in, err := oai.NewWireInputStreamValidation(opOpts.Scope)
		if err != nil {
			t.Fatal(err)
		}
		openChunk, _ := ParseValueText(`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"A"},"finish_reason":null}]}`)
		if _, err := in.DecodeFrame(ctx, openChunk, opOpts); err != nil {
			t.Fatal(err)
		}
		deltaChunk, _ := ParseValueText(`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"B"},"finish_reason":null}]}`)
		frame, err := in.DecodeFrame(ctx, deltaChunk, opOpts)
		if err != nil {
			t.Fatal(err)
		}
		// Fresh output stream that has never started!
		out, err := oai.NewWireStreamValidation(opOpts.Scope)
		if err != nil {
			t.Fatal(err)
		}
		encOpts := opOpts.WithOutputStream(out)
		encOpts.State = NewEvaluationState()
		defer encOpts.State.Release()
		allow, err := evaluateNativeWhen(ctx, oai, EncodeEvent, frame, encOpts)
		if err != nil {
			t.Fatalf("evaluateNativeWhen err: %v", err)
		}
		if allow {
			t.Fatal("openai-chat nativeWhen must reject replaying a delta chunk when output stream has not started")
		}
	})

	t.Run("anthropic_unbound_index_falls_back_to_vm", func(t *testing.T) {
		meta := ant.InspectNativeMetadata()
		cfg := NativeAnthropicStreamConfig{
			EncodeSlotHasFailed:        meta.EncodeEventSlots["hasFailed"],
			EncodeSlotTerminal:         meta.EncodeEventSlots["terminal"],
			EncodeSlotMessageContainer: meta.EncodeEventSlots["messageContainer"],
			EncodeSlotResponse:         meta.EncodeEventSlots["response"],
			EncodeIdxItems:             meta.EncodeEventIndexes["items"],
			EncodeNSContentBlk:         meta.EncodeStreamNS["content_block"],
			EncodeEntTextBlock:         meta.EncodeStreamEntities["text_block"],
			EncodeEntThinkingBlock:     meta.EncodeStreamEntities["thinking_block"],
			EncodeEntToolUseBlock:      meta.EncodeStreamEntities["tool_use_block"],
		}
		opOpts, err := (EvaluationContext{Scope: Scope{Model: "m"}}).WithOperation("req-ub", 1)
		if err != nil {
			t.Fatal(err)
		}
		opOpts.State = NewEvaluationState()
		defer opOpts.State.Release()
		// Open message + text item via VM without binding index:5.
		for _, ev := range []Event{
			{SchemaVersion: ProtocolCoreVersion, Type: ResponseStarted, ResponseID: StringValue("msg_1")},
			{SchemaVersion: ProtocolCoreVersion, Type: ItemStarted, ResponseID: StringValue("msg_1"), ItemID: StringValue("item:0"), Item: &Node{Kind: TextNode}},
		} {
			if _, err := ant.EncodeFrames(ctx, ev, opOpts); err != nil {
				t.Fatalf("setup encode %s: %v", ev.Type, err)
			}
		}
		unboundIdx := 5
		delta := Event{
			SchemaVersion: ProtocolCoreVersion,
			Type:          ItemDelta,
			ResponseID:    StringValue("msg_1"),
			ItemID:        StringValue("item:0"),
			Index:         &unboundIdx,
			Delta:         StringValue("hi"),
		}
		if _, handled, err := NativeEncodeAnthropicStreamEvent(ctx, ant, &delta, opOpts, cfg); err != nil || handled {
			t.Fatalf("unbound index: handled=%v err=%v, want false/nil", handled, err)
		}
	})
}

func TestFinalCheckMarkerAndCheckRouteFastPathGaps(t *testing.T) {
	ctx := t.Context()

	t.Run("final_check_not_bypassed_by_unicode_escaped_key_or_unprobed_storage_codec", func(t *testing.T) {
		doc := textProtocolPackage(t)
		reqDoc := doc.Spec.Documents["request"]
		reqDoc.Schema.AllowUnknown = true
		reqDoc.Schema.Properties["store"] = ValueSchema{Type: BooleanType}
		doc.Spec.Documents["request"] = reqDoc
		enc := doc.Mapping.Directions[EncodeRequest]
		enc.FinalCheck = &Expression{
			Op: "all",
			Items: []Expression{
				{Op: "not", Source: expressionPointer(Expression{Op: "exists", Source: expressionPointer(readExpression("input", "/store"))})},
				{Op: "not", Source: expressionPointer(Expression{
					Op: "equal",
					Items: []Expression{
						readExpression("runtime", "/clientOutput/responsesStorage/sourceCodec"),
						literalExpression("custom-codec"),
					},
				})},
			},
		}
		doc.Mapping.Directions[EncodeRequest] = enc
		compiled := compilePackageForTest(t, doc)

		scope := NewWireValidationScope()
		opts := EvaluationContext{}.WithSharedWireValidationScope(scope)
		limits := compiled.RequestLimits(ctx)

		// Pre-stamp root+spec proof as a native splicer would, then pass a unicode-escaped "\u0073tore" key.
		escapedWire := Value{raw: `{"model":"m","prompt":"hi","\u0073tore":true}`}
		stampNativeWireProof(ctx, compiled, EncodeRequest, "generate", escapedWire, limits, opts)
		if err := compiled.ValidateRequestOutput(ctx, escapedWire, opts); err == nil {
			t.Fatal("unicode-escaped key bypassed finalCheck")
		}

		// Clean wire with unprobed SourceCodec ("custom-codec") must NOT skip finalCheck.
		cleanWire := Value{raw: `{"model":"m","prompt":"hi"}`}
		scope.Reset()
		stampNativeWireProof(ctx, compiled, EncodeRequest, "generate", cleanWire, limits, opts)
		unprobedOpts := opts
		unprobedOpts.ClientOutput = &ClientOutput{
			ResponsesStorage: &ResponsesStorageIntent{SourceCodec: "custom-codec"},
		}
		if err := compiled.ValidateRequestOutput(ctx, cleanWire, unprobedOpts); err == nil {
			t.Fatal("unprobed responsesStorage.sourceCodec bypassed finalCheck")
		}

		// Non-empty Raw on a probed codec must NOT skip finalCheck when finalCheck inspects storage.
		scope.Reset()
		stampNativeWireProof(ctx, compiled, EncodeRequest, "generate", cleanWire, limits, opts)
		probedOpts := opts
		probedOpts.ClientOutput = &ClientOutput{
			ResponsesStorage: &ResponsesStorageIntent{SourceCodec: "openai-chat"},
		}
		if err := compiled.ValidateRequestOutput(ctx, cleanWire, probedOpts); err != nil {
			t.Fatalf("clean wire with probed codec failed unexpectedly: %v", err)
		}
	})

	t.Run("extract_continuation_marker_rejects_multi_and_unknown_carriers", func(t *testing.T) {
		gem := compileEmbeddedPreset(t, "google-generate-content")
		if got := extractContinuationMarker(gem); got != "thoughtSignature" {
			t.Fatalf("gemini marker = %q, want thoughtSignature", got)
		}

		// Custom protocol checking TWO known carrier keys must return "".
		doc := textProtocolPackage(t)
		doc.Mapping.Continuation = &ProtocolContinuationMapping{
			Extract: &Expression{
				Op: "if",
				When: expressionPointer(Expression{
					Op: "any",
					Items: []Expression{
						{Op: "exists", Source: expressionPointer(readExpression("input", "/signature"))},
						{Op: "exists", Source: expressionPointer(readExpression("input", "/encrypted_content"))},
					},
				}),
				Then:      expressionPointer(literalExpression([]any{})),
				Otherwise: expressionPointer(literalExpression([]any{})),
			},
		}
		multi := compilePackageForTest(t, doc)
		if got := extractContinuationMarker(multi); got != "" {
			t.Fatalf("multi-carrier marker = %q, want empty", got)
		}

		// Custom protocol referencing an unknown carrier key alongside signature must return "".
		doc2 := textProtocolPackage(t)
		doc2.Mapping.Continuation = &ProtocolContinuationMapping{
			Extract: &Expression{
				Op: "if",
				When: expressionPointer(Expression{
					Op: "any",
					Items: []Expression{
						{Op: "exists", Source: expressionPointer(readExpression("input", "/signature"))},
						{Op: "exists", Source: expressionPointer(readExpression("input", "/custom_carrier"))},
					},
				}),
				Then:      expressionPointer(literalExpression([]any{})),
				Otherwise: expressionPointer(literalExpression([]any{})),
			},
		}
		unknownKey := compilePackageForTest(t, doc2)
		if got := extractContinuationMarker(unknownKey); got != "" {
			t.Fatalf("unknown-key carrier marker = %q, want empty", got)
		}
	})

	t.Run("check_route_and_check_model_response_fast_path_enforce_all_invariants", func(t *testing.T) {
		oai := compileEmbeddedPreset(t, "openai-chat")
		rawReq := Value{raw: `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`}
		req, err := oai.DecodeRequestValue(ctx, rawReq, EvaluationContext{})
		if err != nil {
			t.Fatal(err)
		}
		validBinding := Binding{
			ProtocolID:   oai.Identity().DefinitionID,
			RevisionHash: oai.Hash(),
			Transports:   []Transport{HTTPJSON},
			Capabilities: CapabilitySet{TextCapability: true, UsageCapability: true},
		}
		if issues := CheckRoute(req, oai, validBinding, Scope{}, HTTPJSON); len(issues) != 0 {
			t.Fatalf("valid route rejected: %v", issues)
		}

		// 1. Unknown capability in binding must be caught by CheckBinding.
		badBinding := validBinding
		badBinding.Capabilities = CapabilitySet{TextCapability: true, Capability("nonexistent.cap"): true}
		if issues := CheckRoute(req, oai, badBinding, Scope{}, HTTPJSON); len(issues) == 0 {
			t.Fatal("CheckRoute fast path skipped CheckBinding unknown capability")
		}

		// 2. outputConstraint requires OutputConstraintsCapability.
		reqOC := cloneRequestSemantic(req)
		reqOC.nativeProof = req.nativeProof
		reqOC.Parameters = Object{"outputConstraint": Value{raw: `{"kind":"json_object"}`}}
		if issues := CheckRoute(reqOC, oai, validBinding, Scope{}, HTTPJSON); len(issues) == 0 {
			t.Fatal("CheckRoute fast path skipped outputConstraint capability check")
		}

		// 3. Empty MessageNode.Role must be rejected.
		reqEmptyRole := cloneRequestSemantic(req)
		reqEmptyRole.nativeProof = req.nativeProof
		reqEmptyRole.Content[0].Role = StringValue("")
		if issues := CheckRoute(reqEmptyRole, oai, validBinding, Scope{}, HTTPJSON); len(issues) == 0 {
			t.Fatal("CheckRoute fast path accepted empty MessageNode.Role")
		}

		// 4. Tight compiled.limits.Nodes must reject 2-node request (1 message + 1 text).
		tightOai := *oai
		tightOai.limits.Nodes = 1
		if issues := CheckRoute(req, &tightOai, validBinding, Scope{}, HTTPJSON); len(issues) == 0 {
			t.Fatal("CheckRoute fast path ignored compiled.limits.Nodes")
		}

		// 5. CheckModelResponse fast path must reject negative usage count & tight limits.
		rawResp := Value{raw: `{"id":"c1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`}
		resp, err := oai.DecodeResponseValue(ctx, rawResp, EvaluationContext{})
		if err != nil {
			t.Fatal(err)
		}
		if issues := CheckModelResponse(resp, oai, validBinding, Scope{}); len(issues) != 0 {
			t.Fatalf("valid model response rejected: %v", issues)
		}
		respNeg := *resp
		negIn := Counter{Count: -1, Origin: ObservedCount}
		respNeg.Usage = &Usage{Input: &negIn}
		if issues := CheckModelResponse(&respNeg, oai, validBinding, Scope{}); len(issues) == 0 {
			t.Fatal("CheckModelResponse fast path accepted negative usage count")
		}
		if issues := CheckModelResponse(resp, &tightOai, validBinding, Scope{}); len(issues) == 0 {
			t.Fatal("CheckModelResponse fast path ignored compiled.limits.Nodes")
		}
	})
}
