package builtin_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	p "github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
)

func mustCanonicalJSON(t *testing.T, raw []byte) string {
	t.Helper()
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid JSON %q: %v", string(raw), err)
	}
	normalized, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("canonicalize JSON: %v", err)
	}
	return string(normalized)
}

func errorSignature(err error) string {
	if err == nil {
		return ""
	}
	var limitErr *p.ResourceLimitError
	if errors.As(err, &limitErr) {
		return "resource_limit:" + limitErr.Metric
	}
	var convErr *p.ConversionError
	if errors.As(err, &convErr) && len(convErr.Issues) > 0 {
		return "conversion:" + string(convErr.Issues[0].Code)
	}
	return "error"
}

func assertErrorParity(t *testing.T, phase string, nativeErr, vmErr error) bool {
	t.Helper()
	if (nativeErr == nil) != (vmErr == nil) {
		t.Fatalf("%s error mismatch:\n  native err = %v\n  vm     err = %v", phase, nativeErr, vmErr)
	}
	if nativeErr == nil {
		return false
	}
	if nSig, vSig := errorSignature(nativeErr), errorSignature(vmErr); nSig != vSig {
		t.Fatalf("%s error class mismatch:\n  native (%s) = %v\n  vm     (%s) = %v", phase, nSig, nativeErr, vSig, vmErr)
	}
	return true
}

func canonicalRequestForParity(t *testing.T, req *p.Request) string {
	t.Helper()
	// Strip Source/Native/ClientOutput/internal spans when comparing semantic parity,
	// while preserving all semantic fields, roles, payloads, tools, parameters, and resources.
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	stripNonSemanticFields(obj)
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("re-marshal request: %v", err)
	}
	return string(out)
}

func canonicalResponseForParity(t *testing.T, resp *p.Response) string {
	t.Helper()
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	stripNonSemanticFields(obj)
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("re-marshal response: %v", err)
	}
	return string(out)
}

func stripNonSemanticFields(value any) {
	switch typed := value.(type) {
	case map[string]any:
		delete(typed, "native")
		delete(typed, "source")
		delete(typed, "clientOutput")
		for _, child := range typed {
			stripNonSemanticFields(child)
		}
	case []any:
		for _, child := range typed {
			stripNonSemanticFields(child)
		}
	}
}

func assertRequestParity(t *testing.T, ctx context.Context, compiled *p.Compiled, wireJSON string, decodeOpts, encodeOpts p.EvaluationContext, mutate func(*p.Request)) {
	t.Helper()
	vmOnly := compiled.CloneWithoutNativeCodec()

	nativeReq, nativeErr := compiled.DecodeRequest(ctx, []byte(wireJSON), decodeOpts)
	vmReq, vmErr := vmOnly.DecodeRequest(ctx, []byte(wireJSON), decodeOpts)
	if assertErrorParity(t, "DecodeRequest", nativeErr, vmErr) {
		return
	}
	if nCanon, vCanon := canonicalRequestForParity(t, nativeReq), canonicalRequestForParity(t, vmReq); nCanon != vCanon {
		t.Fatalf("DecodeRequest semantic mismatch:\n  native = %s\n  vm     = %s", nCanon, vCanon)
	}

	if mutate != nil {
		mutate(nativeReq)
		mutate(vmReq)
	}
	nativeWire, nativeEncErr := compiled.EncodeRequest(ctx, nativeReq, encodeOpts)
	vmWire, vmEncErr := vmOnly.EncodeRequest(ctx, vmReq, encodeOpts)
	if assertErrorParity(t, "EncodeRequest", nativeEncErr, vmEncErr) {
		return
	}
	if nWire, vWire := mustCanonicalJSON(t, nativeWire), mustCanonicalJSON(t, vmWire); nWire != vWire {
		t.Fatalf("EncodeRequest wire mismatch:\n  native = %s\n  vm     = %s", nWire, vWire)
	}
}

func assertResponseParity(t *testing.T, ctx context.Context, compiled *p.Compiled, wireJSON string, decodeOpts, encodeOpts p.EvaluationContext, mutate func(*p.Response)) {
	t.Helper()
	vmOnly := compiled.CloneWithoutNativeCodec()

	nativeResp, nativeErr := compiled.DecodeResponse(ctx, []byte(wireJSON), decodeOpts)
	vmResp, vmErr := vmOnly.DecodeResponse(ctx, []byte(wireJSON), decodeOpts)
	if assertErrorParity(t, "DecodeResponse", nativeErr, vmErr) {
		return
	}
	if nCanon, vCanon := canonicalResponseForParity(t, nativeResp), canonicalResponseForParity(t, vmResp); nCanon != vCanon {
		t.Fatalf("DecodeResponse semantic mismatch:\n  native = %s\n  vm     = %s", nCanon, vCanon)
	}

	if mutate != nil {
		mutate(nativeResp)
		mutate(vmResp)
	}
	nativeWire, nativeEncErr := compiled.EncodeResponse(ctx, nativeResp, encodeOpts)
	vmWire, vmEncErr := vmOnly.EncodeResponse(ctx, vmResp, encodeOpts)
	if assertErrorParity(t, "EncodeResponse", nativeEncErr, vmEncErr) {
		return
	}
	if nWire, vWire := mustCanonicalJSON(t, nativeWire), mustCanonicalJSON(t, vmWire); nWire != vWire {
		t.Fatalf("EncodeResponse wire mismatch:\n  native = %s\n  vm     = %s", nWire, vWire)
	}
}

func assertStreamParity(t *testing.T, ctx context.Context, compiled *p.Compiled, frames []string, opts p.EvaluationContext) {
	t.Helper()
	vmOnly := compiled.CloneWithoutNativeCodec()
	nativeOpts := opts
	nativeOpts.State = p.NewEvaluationState()
	defer nativeOpts.State.Release()
	vmOpts := opts
	vmOpts.State = p.NewEvaluationState()
	defer vmOpts.State.Release()

	for idx, frame := range frames {
		val, err := p.ParseValueText(frame)
		if err != nil {
			t.Fatalf("frame[%d] parse: %v", idx, err)
		}
		nFrame, nErr := compiled.DecodeFrame(ctx, val, nativeOpts)
		vFrame, vErr := vmOnly.DecodeFrame(ctx, val, vmOpts)
		if assertErrorParity(t, "DecodeFrame", nErr, vErr) {
			return
		}
		if len(nFrame.Events) != len(vFrame.Events) {
			t.Fatalf("frame[%d] event count mismatch: native=%d vm=%d", idx, len(nFrame.Events), len(vFrame.Events))
		}
		nWire, nEncErr := compiled.EncodeFrame(ctx, nFrame, nativeOpts)
		vWire, vEncErr := vmOnly.EncodeFrame(ctx, vFrame, vmOpts)
		if assertErrorParity(t, "EncodeFrame", nEncErr, vEncErr) {
			return
		}
		if len(nWire) != len(vWire) {
			t.Fatalf("frame[%d] wire count mismatch: native=%d vm=%d", idx, len(nWire), len(vWire))
		}
		for wIdx := range nWire {
			if nc, vc := mustCanonicalJSON(t, nWire[wIdx].Bytes()), mustCanonicalJSON(t, vWire[wIdx].Bytes()); nc != vc {
				t.Fatalf("frame[%d] wire[%d] mismatch:\n  native = %s\n  vm     = %s", idx, wIdx, nc, vc)
			}
		}
	}
}

func loadPresetDocument(t *testing.T, id string) p.ProtocolPackage {
	t.Helper()
	pkgs, err := builtin.Packages()
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range pkgs {
		var doc p.ProtocolPackage
		if err := raw.Decode(&doc); err != nil {
			t.Fatal(err)
		}
		if doc.Spec.ID == id {
			return doc
		}
	}
	t.Fatalf("preset %q not found", id)
	return p.ProtocolPackage{}
}

func compileDocumentForParity(t *testing.T, doc p.ProtocolPackage) *p.Compiled {
	t.Helper()
	compiler, err := p.NewCompiler(p.DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := p.EncodeValue(doc)
	if err != nil {
		t.Fatal(err)
	}
	compiled, issues := compiler.CompilePackage(encoded.Bytes())
	if err := p.IssuesError(issues); err != nil {
		t.Fatalf("compile %s: %v", doc.Spec.ID, err)
	}
	return compiled
}

func compileCustomFlatProtocol(t *testing.T) *p.Compiled {
	t.Helper()
	raw := `{
		"schemaVersion": 5,
		"spec": {
			"id": "parity-flat-custom",
			"name": "Parity Flat Custom",
			"version": "1.0.0",
			"family": "parity-flat",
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
					"path": "/v1/parity/flat",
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
	compiler, err := p.NewCompiler(p.DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	compiled, issues := compiler.CompilePackage([]byte(raw))
	if err := p.IssuesError(issues); err != nil {
		t.Fatalf("compile custom flat protocol: %v", err)
	}
	return compiled
}

func TestNativeVsVMDifferentialParity(t *testing.T) {
	ctx := t.Context()
	opOpts, err := (p.EvaluationContext{Scope: p.Scope{Model: "m1"}}).WithOperation("parity-op", 1)
	if err != nil {
		t.Fatal(err)
	}
	baseOpts := opOpts.WithWireValidationScope()

	chat := compileBuiltinForTest(t, p.PresetChatCompletionsID)
	anthropic := compileBuiltinForTest(t, p.PresetAnthropicID)
	responses := compileBuiltinForTest(t, p.PresetResponsesID)
	gemini := compileBuiltinForTest(t, p.PresetGeminiID)

	t.Run("all_presets_valid_multiturn_and_tools", func(t *testing.T) {
		cases := []struct {
			name     string
			compiled *p.Compiled
			reqJSON  string
			respJSON string
		}{
			{
				name:     "openai-chat",
				compiled: chat,
				reqJSON:  `{"model":"m1","stream":false,"messages":[{"role":"system","content":"rules"},{"role":"user","content":"hello"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"lookup","arguments":"{\"n\":9007199254740993}"}}]},{"role":"tool","tool_call_id":"c1","content":"found"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`,
				respJSON: `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`,
			},
			{
				name:     "anthropic",
				compiled: anthropic,
				reqJSON:  `{"model":"m1","max_tokens":128,"stream":false,"system":"rules","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig-1"},{"type":"tool_use","id":"c1","name":"lookup","input":{"n":9007199254740993}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"found"}]}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`,
				respJSON: `{"id":"msg-1","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":3}}`,
			},
			{
				name:     "responses",
				compiled: responses,
				reqJSON:  `{"model":"m1","stream":false,"input":[{"role":"user","content":"hello"},{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"enc-1"},{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{\"n\":1}"},{"type":"function_call_output","call_id":"c1","output":"found"}]}`,
				respJSON: `{"id":"resp-1","object":"response","created_at":1,"status":"completed","model":"m1","output":[{"type":"message","id":"m-1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"done","annotations":[]}]}],"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14}}`,
			},
			{
				name:     "gemini",
				compiled: gemini,
				reqJSON:  `{"systemInstruction":{"parts":[{"text":"rules"}]},"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"thinking","thought":true,"thoughtSignature":"sig-g"},{"functionCall":{"id":"c1","name":"lookup","args":{"n":1}}}]},{"role":"user","parts":[{"functionResponse":{"id":"c1","name":"lookup","response":{"result":"found"}}}]}]}`,
				respJSON: `{"responseId":"g-1","modelVersion":"m1","candidates":[{"content":{"role":"model","parts":[{"text":"done","thoughtSignature":"sig-out"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				assertRequestParity(t, ctx, tc.compiled, tc.reqJSON, baseOpts, baseOpts, nil)
				assertRequestParity(t, ctx, tc.compiled, tc.reqJSON, baseOpts, baseOpts, func(req *p.Request) {
					req.Model = p.StringValue("aliased-model")
				})
				assertResponseParity(t, ctx, tc.compiled, tc.respJSON, baseOpts, baseOpts, nil)
				assertResponseParity(t, ctx, tc.compiled, tc.respJSON, baseOpts, baseOpts, func(resp *p.Response) {
					resp.Model = p.StringValue("aliased-model")
				})
			})
		}
	})

	t.Run("control_chars_and_malformed_json", func(t *testing.T) {
		badPayloads := []struct {
			name     string
			compiled *p.Compiled
			reqJSON  string
		}{
			{"chat_control_char", chat, "{\"model\":\"m1\",\"messages\":[{\"role\":\"user\",\"content\":\"bad\x01char\"}]}"},
			{"anthropic_control_char", anthropic, "{\"model\":\"m1\",\"max_tokens\":10,\"messages\":[{\"role\":\"user\",\"content\":\"bad\x07char\"}]}"},
			{"chat_raw_newline", chat, "{\"model\":\"m1\",\"messages\":[{\"role\":\"user\",\"content\":\"line1\nline2\"}]}"},
		}
		for _, tc := range badPayloads {
			t.Run(tc.name, func(t *testing.T) {
				assertRequestParity(t, ctx, tc.compiled, tc.reqJSON, baseOpts, baseOpts, nil)
			})
		}
	})

	t.Run("contract_edges_stop_reason_developer_usage_and_scope", func(t *testing.T) {
		// Anthropic refusal & null stop_reason, missing usage, developer role.
		assertResponseParity(t, ctx, anthropic,
			`{"id":"msg-ref","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"no"}],"stop_reason":"refusal","usage":{"input_tokens":5,"output_tokens":2}}`,
			baseOpts, baseOpts, nil)
		assertResponseParity(t, ctx, anthropic,
			`{"id":"msg-null","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"ok"}],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":2}}`,
			baseOpts, baseOpts, nil)
		assertResponseParity(t, ctx, anthropic,
			`{"id":"msg-nousage","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`,
			baseOpts, baseOpts, nil)
		assertRequestParity(t, ctx, anthropic,
			`{"model":"m1","max_tokens":10,"messages":[{"role":"developer","content":"dev"}]}`,
			baseOpts, baseOpts, nil)

		// DefaultIncludeUsage with stream=true and omitted vs explicit stream_options.
		assertRequestParity(t, ctx, chat,
			`{"model":"m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
			baseOpts, baseOpts, nil)
		assertRequestParity(t, ctx, chat,
			`{"model":"m1","stream":true,"stream_options":{"include_usage":false},"messages":[{"role":"user","content":"hi"}]}`,
			baseOpts, baseOpts, nil)

		// Cross-scope encode replay must match VM (no bypass across different scopes).
		otherScopeOpts := baseOpts
		otherScopeOpts.Scope = p.Scope{Model: "different-model"}
		assertRequestParity(t, ctx, chat,
			`{"model":"m1","stream":false,"messages":[{"role":"user","content":"hi"}]}`,
			baseOpts, otherScopeOpts, nil)

		// Unicode-escaped continuation carrier text in finalCheck/extraction.
		assertRequestParity(t, ctx, anthropic,
			`{"model":"m1","max_tokens":32,"messages":[{"role":"user","content":"hello \u0065lysia-continuation"}]}`,
			baseOpts, baseOpts, nil)
	})

	t.Run("resource_limit_boundaries", func(t *testing.T) {
		tightNodes := p.DefaultLimits()
		tightNodes.Nodes = 8
		assertRequestParity(t, ctx, chat.CloneWithLimits(tightNodes),
			`{"model":"m1","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"}]}`,
			baseOpts, baseOpts, nil)
		assertResponseParity(t, ctx, anthropic.CloneWithLimits(tightNodes),
			`{"id":"msg-lim","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			baseOpts, baseOpts, nil)
	})

	t.Run("streaming_deltas_and_ranges", func(t *testing.T) {
		chatFrames := []string{
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1,"model":"m1","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1,"model":"m1","choices":[{"index":0,"delta":{"content":"hello "},"finish_reason":null}]}`,
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1,"model":"m1","choices":[{"index":0,"delta":{"content":"world"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-s1","object":"chat.completion.chunk","created":1,"model":"m1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`,
		}
		assertStreamParity(t, ctx, chat, chatFrames, baseOpts)

		anthropicFrames := []string{
			`{"type":"message_start","message":{"id":"msg-s1","type":"message","role":"assistant","model":"m1","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":4,"output_tokens":0}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello "}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"world"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		}
		assertStreamParity(t, ctx, anthropic, anthropicFrames, baseOpts)
	})

	t.Run("unmodified_and_modified_clones", func(t *testing.T) {
		// Unmodified clone with a distinct protocol ID.
		unmodifiedDoc := loadPresetDocument(t, p.PresetChatCompletionsID)
		unmodifiedDoc.Spec.ID = "chat-clone-unmodified"
		unmodified := compileDocumentForParity(t, unmodifiedDoc)
		assertRequestParity(t, ctx, unmodified,
			`{"model":"m1","stream":false,"messages":[{"role":"user","content":"clone check"}]}`,
			baseOpts, baseOpts, nil)

		// Modified clone adding an extra request reject effect forbidding model == "forbidden".
		modifiedDoc := loadPresetDocument(t, p.PresetChatCompletionsID)
		modifiedDoc.Spec.ID = "chat-clone-modified"
		var extraEffect p.ProtocolSemanticEffect
		if err := mustVal(t, `{"id":"forbid-model","kind":"reject","path":"/model","when":{"op":"equal","items":[{"op":"read","path":"/model"},{"op":"literal","value":"forbidden"}]},"reason":"forbidden model"}`).Decode(&extraEffect); err != nil {
			t.Fatal(err)
		}
		decodeDir := modifiedDoc.Mapping.Directions[p.DecodeRequest]
		decodeDir.Effects = append(decodeDir.Effects, extraEffect)
		modifiedDoc.Mapping.Directions[p.DecodeRequest] = decodeDir
		modified := compileDocumentForParity(t, modifiedDoc)
		assertRequestParity(t, ctx, modified,
			`{"model":"forbidden","stream":false,"messages":[{"role":"user","content":"hi"}]}`,
			baseOpts, baseOpts, nil)
		assertRequestParity(t, ctx, modified,
			`{"model":"allowed","stream":false,"messages":[{"role":"user","content":"hi"}]}`,
			baseOpts, baseOpts, nil)
	})

	t.Run("tool_linkage_errors", func(t *testing.T) {
		assertRequestParity(t, ctx, chat,
			`{"model":"m1","messages":[{"role":"user","content":"hi"},{"role":"tool","tool_call_id":"orphan-id","content":"result"}]}`,
			baseOpts, baseOpts, nil)
		assertRequestParity(t, ctx, anthropic,
			`{"model":"m1","max_tokens":32,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"missing-call","content":"ok"}]}]}`,
			baseOpts, baseOpts, nil)
		assertRequestParity(t, ctx, chat,
			`{"model":"m1","messages":[{"role":"user","content":"hi"},{"role":"assistant","tool_calls":[{"id":"dup","type":"function","function":{"name":"a","arguments":"{}"}},{"id":"dup","type":"function","function":{"name":"b","arguments":"{}"}}]}]}`,
			baseOpts, baseOpts, nil)
	})

	t.Run("custom_flat_protocol", func(t *testing.T) {
		flat := compileCustomFlatProtocol(t)
		if !flat.HasNativeCodec() {
			t.Fatal("expected custom flat protocol to attach runtime native codec")
		}
		assertRequestParity(t, ctx, flat, `{"model_id":"flat-1","prompt":"hello flat","temp":0.5}`, baseOpts, baseOpts, nil)
		assertRequestParity(t, ctx, flat, "{\"model_id\":\"flat-1\",\"prompt\":\"bad\x01ctrl\"}", baseOpts, baseOpts, nil)
		assertResponseParity(t, ctx, flat, `{"resp_id":"f-1","model_id":"flat-1","reply":"ok"}`, baseOpts, baseOpts, nil)

		tight := p.DefaultLimits()
		tight.Nodes = 2
		assertRequestParity(t, ctx, flat.CloneWithLimits(tight), `{"model_id":"flat-1","prompt":"too many nodes"}`, baseOpts, baseOpts, nil)
	})

	// Ensure reflect stays meaningful: check CloneWithoutNativeCodec clears codec without mutating original.
	if !chat.HasNativeCodec() || chat.CloneWithoutNativeCodec().HasNativeCodec() {
		t.Fatalf("CloneWithoutNativeCodec did not isolate nativeCodec (orig=%v clone=%v)", chat.HasNativeCodec(), chat.CloneWithoutNativeCodec().HasNativeCodec())
	}
	if !reflect.DeepEqual(chat.Identity(), chat.CloneWithoutNativeCodec().Identity()) {
		t.Fatal("CloneWithoutNativeCodec altered Identity")
	}
}
