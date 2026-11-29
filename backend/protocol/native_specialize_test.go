package protocol

import (
	"context"
	"encoding/json"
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
