package protocol

import (
	"maps"
	"strings"
	"testing"
)

func compilePackageForTest(t *testing.T, document ProtocolPackage) *Compiled {
	t.Helper()
	compiler, err := NewCompiler(DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	value, err := EncodeValue(document)
	if err != nil {
		t.Fatal(err)
	}
	compiled, issues := compiler.CompilePackage(value.Bytes())
	if err := IssuesError(issues); err != nil {
		t.Fatal(err)
	}
	return compiled
}

func TestVMRequestAndErrorAllowIngressOnlyMapping(t *testing.T) {
	original := loadVMPreset(t, "openai-chat")
	ingress := *original
	ingress.mappings = maps.Clone(original.mappings)
	delete(ingress.mappings, EncodeRequest)
	delete(ingress.mappings, DecodeResponse)
	upstream := loadVMPreset(t, "anthropic")
	ctx := t.Context()
	input := Value{raw: `{"model":"alias","max_tokens":32,"messages":[{"role":"user","content":"ingress only"}]}`}
	options, _, err := ingress.ExtractContinuations(ctx, input, EvaluationContext{})
	if err != nil {
		t.Fatal(err)
	}
	request, err := ingress.DecodeRequestValue(ctx, input, options)
	if err != nil || request == nil {
		t.Fatalf("input admission requires an unrelated encoder: %v", err)
	}
	if _, err := ingress.EncodeRequestValue(ctx, request, options); err == nil {
		t.Fatalf("decode-only ingress unexpectedly encoded: %v", err)
	}
	conversion, err := ResolveConversion(DefaultConversionPolicy(&ingress, upstream))
	if err != nil {
		t.Fatal(err)
	}
	route := ConversionContext{Source: ingress.identity, Target: upstream.identity, Model: "upstream", Transport: HTTPJSON, Operation: "generate"}
	projected, err := conversion.Request(ctx, request, route, nil)
	if err != nil {
		t.Fatal(err)
	}
	projected.Model = StringValue("upstream")
	if _, err := upstream.EncodeRequestValue(ctx, projected, EvaluationContext{ClientOutput: projected.ClientOutput}); err != nil {
		t.Fatalf("missing opposite ingress direction prevented conversion: %v", err)
	}
	failure := Value{raw: `{"category":"authentication","message":"denied"}`}
	options = EvaluationContext{Values: Object{"httpStatus": coreInteger(401)}}
	got, err := ingress.EncodeResponseValue(ctx, &Response{SchemaVersion: ProtocolCoreVersion, Error: failure}, options)
	if err != nil || !strings.Contains(got.raw, `"message":"denied"`) {
		t.Fatalf("local envelope requires an unrelated decoder: %s (%v)", got.raw, err)
	}
}

func TestVMPostWireCarrierProof(t *testing.T) {
	compiled := compilePackageForTest(t, continuationTestPackage(t))
	ctx := t.Context()
	options := EvaluationContext{}
	withCarrier := fixtureValue(t, map[string]string{"model": "m", "prompt": "hi", "carrier": ContinuationPrefix + "existing"})
	withoutCarrier := fixtureValue(t, map[string]string{"model": "m", "prompt": "hi"})
	foreignCarrier := fixtureValue(t, map[string]string{"model": "m", "prompt": "hi", "carrier": ContinuationPrefix + "replacement"})
	editedOrdinary := fixtureValue(t, map[string]string{"model": "m", "prompt": "edited", "carrier": ContinuationPrefix + "existing"})
	for _, test := range []struct {
		name          string
		before, after Value
		allowed       bool
	}{
		{"unchanged", withCarrier, editedOrdinary, true},
		{"introduced", withoutCarrier, withCarrier, false},
		{"deleted", withCarrier, withoutCarrier, false},
		{"replaced", withCarrier, foreignCarrier, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := compiled.CheckRequestWireContinuations(ctx, test.before, test.after, options)
			if (err == nil) != test.allowed {
				t.Fatalf("carrier proof has incorrect disposition: %v", err)
			}
		})
	}
}

func loadVMPreset(t *testing.T, folder string) *Compiled {
	t.Helper()
	compiler, err := NewCompiler(DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	result, issues := compiler.CompilePackage(readVerificationPackage(t, folder).definition.Bytes())
	if result == nil {
		t.Fatal(issues)
	}
	return result
}

func continuationTestPackage(t *testing.T) ProtocolPackage {
	document := textProtocolPackage(t)
	document.Mapping.Native.Preserve = true
	document.Spec.Documents["request"].Schema.Properties["carrier"] = ValueSchema{Type: StringType}
	document.Spec.Documents["client-response"].Schema.Properties["carrier"] = ValueSchema{Type: ArrayType, Items: &ValueSchema{Type: StringType}}
	selection := objectExpression(map[string]Expression{
		"token":  readExpression("input", "/carrier"),
		"source": {Op: "capture_source", Region: "wire", Source: expressionPointer(readExpression("input", "/carrier"))},
		"remove": {Op: "capture_source", Region: "wire", Source: expressionPointer(readExpression("input", "/carrier"))},
	})
	extract := Expression{Op: "if", When: expressionPointer(Expression{Op: "exists", Source: expressionPointer(readExpression("input", "/carrier"))}), Then: expressionPointer(Expression{Op: "array", Items: []Expression{selection}}), Otherwise: expressionPointer(literalExpression([]string{}))}
	tokens := Expression{Op: "map", Source: expressionPointer(readExpression("runtime", "/continuation/tokens")), Body: expressionPointer(readExpression("item", "/token"))}
	document.Mapping.Continuation = &ProtocolContinuationMapping{Extract: &extract, EncodeResponse: &ProtocolContinuationOutput{
		Program: objectExpression(map[string]Expression{"reply": readExpression("input", "/reply"), "carrier": tokens}),
		Emitted: readExpression("input", "/carrier"),
	}}
	document.Mapping.ConversionDefaults = []ProtocolConversionDefault{{ID: "response-signatures", Enabled: true, Order: 200, Phase: ConversionResponse, Recovery: &ProtocolRecoveryDisposition{Kinds: []string{"signature"}, OnUnavailable: "degrade"}}}
	return document
}

func textProtocolPackage(t *testing.T) ProtocolPackage {
	t.Helper()
	message := func(role, path string) Expression {
		return Expression{Op: "array", Items: []Expression{objectExpression(map[string]Expression{
			"kind": literalExpression("message"), "role": literalExpression(role),
			"children": {Op: "array", Items: []Expression{objectExpression(map[string]Expression{
				"kind": literalExpression("text"), "payload": readExpression("input", path),
			})}},
		})}}
	}
	request := ValueSchema{Type: ObjectType, Required: []string{"model", "prompt"}, Properties: map[string]ValueSchema{"model": {Type: StringType}, "prompt": {Type: StringType}}}
	response := ValueSchema{Type: ObjectType, Required: []string{"reply"}, Properties: map[string]ValueSchema{"reply": {Type: StringType}}}
	return ProtocolPackage{
		SchemaVersion: ProtocolPackageSchemaVersion,
		Spec: ProtocolSpec{ID: "declarative-text", Name: "Declarative text", Version: "1", Family: "declarative-text", WireVersion: "1",
			Operations: map[string]ProtocolOperationSpec{"generate": {Kind: "generate", Method: "POST", Path: "/generate", Transport: HTTPJSON, Request: "generation-request", Response: "provider-response", Auth: Credential{Location: "none"}}},
			Documents:  map[string]WireContractSpec{"request": {Schema: &request}, "generation-request": {Schema: &request}, "provider-response": {Schema: &response}, "client-response": {Schema: &response}},
		},
		Mapping: ProtocolMapping{CoreVersion: ProtocolCoreVersion, DSLVersion: ProtocolDSLVersion, Capabilities: CapabilitySet{TextCapability: true},
			Operations: map[string]ProtocolOperationMapping{"generate": {Request: EncodeRequest, Response: DecodeResponse}},
			Directions: map[Direction]ProtocolDirectionMapping{
				DecodeRequest:  {Document: "request", Program: objectExpression(map[string]Expression{"schemaVersion": literalExpression(ProtocolCoreVersion), "model": readExpression("input", "/model"), "content": message("user", "/prompt")}), Effects: []ProtocolSemanticEffect{{ID: "model", Kind: "emit", Path: "/model", Target: "/model"}, {ID: "prompt", Kind: "emit", Path: "/content/0/children/0/payload", Target: "/prompt"}}},
				EncodeRequest:  {Document: "generation-request", Program: objectExpression(map[string]Expression{"model": readExpression("input", "/model"), "prompt": readExpression("input", "/content/0/children/0/payload")}), Effects: []ProtocolSemanticEffect{{ID: "model", Kind: "emit", Path: "/model", Target: "/model"}, {ID: "prompt", Kind: "emit", Path: "/content/0/children/0/payload", Target: "/prompt"}}},
				DecodeResponse: {Document: "provider-response", Program: objectExpression(map[string]Expression{"schemaVersion": literalExpression(ProtocolCoreVersion), "status": literalExpression("completed"), "content": message("assistant", "/reply")}), Effects: []ProtocolSemanticEffect{{ID: "reply", Kind: "emit", Path: "/content/0/children/0/payload", Target: "/reply"}}},
				EncodeResponse: {Document: "client-response", Program: objectExpression(map[string]Expression{"reply": readExpression("input", "/content/0/children/0/payload")}), Effects: []ProtocolSemanticEffect{{ID: "reply", Kind: "emit", Path: "/content/0/children/0/payload", Target: "/reply"}}},
			},
		},
	}
}

func TestWireAssertionPlanGuardsMatchVM(t *testing.T) {
	doc := textProtocolPackage(t)
	reqSchema := doc.Spec.Documents["request"].Schema
	reqSchema.Properties["error"] = ValueSchema{Type: AnyType, Nullable: true}
	reqSchema.Properties["meta"] = ValueSchema{Type: AnyType, Nullable: true}
	reqSchema.Properties["items"] = ValueSchema{Type: AnyType, Nullable: true}
	doc.Spec.Expressions = map[string]Expression{
		"no-error":     {Op: "not", Source: expressionPointer(Expression{Op: "present", Source: expressionPointer(readExpression("input", "/error"))})},
		"items-is-arr": {Op: "equal", Items: []Expression{{Op: "type", Source: expressionPointer(readExpression("input", "/items"))}, literalExpression("array")}},
		"nested-tag":   {Op: "if", When: expressionPointer(Expression{Op: "present", Source: expressionPointer(readExpression("input", "/meta"))}), Then: expressionPointer(Expression{Op: "exists", Source: expressionPointer(readExpression("input", "/meta/tag"))}), Otherwise: expressionPointer(literalExpression(false))},
		"is-ok-prompt": {Op: "equal", Items: []Expression{readExpression("input", ""), literalExpression("ok")}},
	}
	doc.Spec.Constraints = map[string][]WireAssertion{
		"meta-group": {
			{Path: "/meta/tag", When: &Expression{Op: "ref", Ref: "nested-tag"}, Schema: &ValueSchema{Type: StringType}, Reason: "meta.tag must be a string"},
		},
	}
	reqDoc := doc.Spec.Documents["request"]
	reqDoc.Assertions = []WireAssertion{
		{Path: "/prompt", When: &Expression{Op: "ref", Ref: "no-error"}, Check: &Expression{Op: "ref", Ref: "is-ok-prompt"}, Reason: "prompt must be ok when no error"},
		{Path: "/items", When: &Expression{Op: "ref", Ref: "items-is-arr"}, Schema: &ValueSchema{Type: ArrayType, Items: &ValueSchema{Type: StringType}}, Reason: "items must be string array"},
		{Ref: "meta-group"},
	}
	doc.Spec.Documents["request"] = reqDoc
	compiled := compilePackageForTest(t, doc)
	validator := compiled.wireContracts[DecodeRequest].contextValidator.(*specWireValidator)
	if !validator.assertions[0].guard.exact || validator.assertions[0].checkGuard.kind != wireCheckGuardSelfEqualRaw {
		t.Fatalf("assertion[0] guards not extracted: guard=%+v checkGuard=%+v", validator.assertions[0].guard, validator.assertions[0].checkGuard)
	}
	if !validator.assertions[1].guard.exact || len(validator.assertions[1].guard.items) != 1 || validator.assertions[1].guard.items[0].kind != wireGuardType {
		t.Fatalf("assertion[1] type guard not extracted: %+v", validator.assertions[1].guard)
	}
	if len(validator.assertions[2].groupAnyKey) != 1 || validator.assertions[2].groupAnyKey[0] != "meta" {
		t.Fatalf("assertion[2] groupAnyKey = %v, want [meta]", validator.assertions[2].groupAnyKey)
	}
	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{name: "valid_no_error_ok", body: `{"model":"m","prompt":"ok"}`},
		{name: "valid_null_error_ok", body: `{"model":"m","prompt":"ok","error":null}`},
		{name: "reject_no_error_bad_prompt", body: `{"model":"m","prompt":"nope"}`, wantErr: true},
		{name: "skip_when_error_present", body: `{"model":"m","prompt":"nope","error":"boom"}`},
		{name: "valid_items_array", body: `{"model":"m","prompt":"ok","items":["a"]}`},
		{name: "reject_items_bad_elem", body: `{"model":"m","prompt":"ok","items":[1]}`, wantErr: true},
		{name: "skip_items_non_array", body: `{"model":"m","prompt":"ok","items":"text"}`},
		{name: "valid_meta_tag", body: `{"model":"m","prompt":"ok","meta":{"tag":"v1"}}`},
		{name: "reject_meta_bad_tag", body: `{"model":"m","prompt":"ok","meta":{"tag":123}}`, wantErr: true},
		{name: "scalar_meta_preserves_traversal_error", body: `{"model":"m","prompt":"ok","meta":"scalar"}`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validator.validate(t.Context(), DecodeRequest, Value{raw: tc.body}, DefaultLimits())
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestSemanticEffectReasonExpression(t *testing.T) {
	doc := textProtocolPackage(t)
	enc := doc.Mapping.Directions[EncodeRequest]
	enc.Effects = append(enc.Effects, ProtocolSemanticEffect{
		ID:   "reject-bad-param",
		Kind: "reject",
		Path: "/parameters",
		When: &Expression{Op: "exists", Source: expressionPointer(readExpression("input", "/parameters"))},
		ReasonExpression: &Expression{
			Op: "join",
			Items: []Expression{
				literalExpression("unmapped keys: "),
				{
					Op: "join",
					Source: expressionPointer(Expression{
						Op:     "map",
						Source: expressionPointer(Expression{Op: "keys", Source: expressionPointer(readExpression("input", "/parameters"))}),
						Body: expressionPointer(Expression{
							Op:   "if",
							When: expressionPointer(Expression{Op: "equal", Items: []Expression{{Op: "index"}, literalExpression(0)}}),
							Then: expressionPointer(readExpression("item", "")),
							Otherwise: expressionPointer(Expression{
								Op:    "join",
								Items: []Expression{literalExpression(", "), readExpression("item", "")},
							}),
						}),
					}),
				},
			},
		},
	})
	doc.Mapping.Directions[EncodeRequest] = enc
	compiled := compilePackageForTest(t, doc)
	req := &Request{
		SchemaVersion: ProtocolCoreVersion,
		Model:         StringValue("m"),
		Content:       []Node{{Kind: MessageNode, Role: StringValue("user"), Children: []Node{{Kind: TextNode, Payload: StringValue("hi")}}}},
		Parameters:    Object{"beta": Value{raw: "1"}, "alpha": Value{raw: "2"}},
	}
	_, err := compiled.EncodeRequestValue(t.Context(), req, EvaluationContext{})
	if err == nil || !strings.Contains(err.Error(), "unmapped keys: alpha, beta") {
		t.Fatalf("err = %v, want dynamic reason naming alpha, beta", err)
	}

	// Unconditional (when == nil) reject with reasonExpression (including runtime reads) must not panic.
	t.Run("unconditional_reject_with_runtime_reason", func(t *testing.T) {
		doc2 := textProtocolPackage(t)
		dec := doc2.Mapping.Directions[DecodeRequest]
		dec.Effects = append(dec.Effects, ProtocolSemanticEffect{
			ID:   "always-reject-model",
			Kind: "reject",
			Path: "/model",
			ReasonExpression: &Expression{
				Op: "join",
				Items: []Expression{
					literalExpression("blocked model="),
					readExpression("input", "/model"),
					literalExpression(" scope="),
					readExpression("runtime", "/scope/model"),
				},
			},
		})
		doc2.Mapping.Directions[DecodeRequest] = dec
		compiled2 := compilePackageForTest(t, doc2)
		_, err := compiled2.DecodeRequestValue(t.Context(), Value{raw: `{"model":"m1","prompt":"hi"}`}, EvaluationContext{
			Scope: Scope{Model: "scope-m"},
		})
		if err == nil || !strings.Contains(err.Error(), "blocked model=m1 scope=scope-m") {
			t.Fatalf("err = %v, want blocked model=m1 scope=scope-m", err)
		}
	})
}

func TestContinuationNodeDigestNormalizesEmptyReasoningPayload(t *testing.T) {
	t.Parallel()
	absent := Node{Kind: ReasoningNode}
	empty := Node{Kind: ReasoningNode, Payload: StringValue("")}
	nonEmpty := Node{Kind: ReasoningNode, Payload: StringValue("thinking")}
	nullPayload := Node{Kind: ReasoningNode, Payload: Value{raw: "null"}}

	if ContinuationNodeDigest(absent) != ContinuationNodeDigest(empty) {
		t.Fatal("absent and explicit empty-string reasoning payloads must share one continuation digest")
	}
	if !sameContinuationNode(&absent, &empty) {
		t.Fatal("sameContinuationNode must treat absent and explicit empty-string reasoning payloads as unchanged")
	}
	if ContinuationNodeDigest(absent) == ContinuationNodeDigest(nonEmpty) || sameContinuationNode(&absent, &nonEmpty) {
		t.Fatal("non-empty reasoning payload must remain distinct from empty reasoning")
	}
	if ContinuationNodeDigest(absent) == ContinuationNodeDigest(nullPayload) {
		t.Fatal("null reasoning payload must remain distinct from empty/absent reasoning")
	}

	textAbsent := Node{Kind: TextNode}
	textEmpty := Node{Kind: TextNode, Payload: StringValue("")}
	if ContinuationNodeDigest(textAbsent) == ContinuationNodeDigest(textEmpty) {
		t.Fatal("text nodes must not conflate absent and empty-string payloads")
	}
}

func TestWireGuardsPreserveStrictVMErrorSemantics(t *testing.T) {
	ctx := t.Context()

	compileWithAssertion := func(t *testing.T, when *Expression) *Compiled {
		t.Helper()
		doc := textProtocolPackage(t)
		reqDoc := doc.Spec.Documents["request"]
		reqDoc.Schema.AllowUnknown = true
		reqDoc.Assertions = append(reqDoc.Assertions, WireAssertion{
			Path:   "/model",
			Schema: &ValueSchema{Type: StringType},
			When:   when,
			Code:   InvalidInput,
			Reason: "guarded check failed",
		})
		doc.Spec.Documents["request"] = reqDoc
		return compilePackageForTest(t, doc)
	}

	t.Run("all_with_scalar_traversal_in_later_operand_errors_in_vm", func(t *testing.T) {
		compiled := compileWithAssertion(t, &Expression{
			Op: "all",
			Items: []Expression{
				{Op: "equal", Items: []Expression{readExpression("input", "/model"), literalExpression("special")}},
				{Op: "exists", Source: expressionPointer(readExpression("input", "/nested/leaf"))},
			},
		})
		// /model != "special", but /nested is a scalar string so strict VM all() must error on /nested/leaf.
		if _, err := compiled.DecodeRequestValue(ctx, Value{raw: `{"model":"other","prompt":"hi","nested":"scalar"}`}, EvaluationContext{}); err == nil {
			t.Fatal("wire guard short-circuited past scalar traversal error in second all() operand")
		}
	})

	t.Run("if_without_otherwise_errors_instead_of_false", func(t *testing.T) {
		compiled := compileWithAssertion(t, &Expression{
			Op:   "if",
			When: expressionPointer(Expression{Op: "exists", Source: expressionPointer(readExpression("input", "/flag"))}),
			Then: expressionPointer(literalExpression(true)),
		})
		if _, err := compiled.DecodeRequestValue(ctx, Value{raw: `{"model":"m","prompt":"hi"}`}, EvaluationContext{}); err == nil {
			t.Fatal("wire guard treated missing otherwise in if() as false instead of VM omit error")
		}
	})

	t.Run("required_read_in_when_errors_instead_of_skipping", func(t *testing.T) {
		reqRead := readExpression("input", "/mustExist")
		reqRead.Required = true
		compiled := compileWithAssertion(t, &Expression{
			Op:     "exists",
			Source: &reqRead,
		})
		if _, err := compiled.DecodeRequestValue(ctx, Value{raw: `{"model":"m","prompt":"hi"}`}, EvaluationContext{}); err == nil {
			t.Fatal("wire guard skipped required read error on missing key")
		}
	})

	t.Run("anthropic_model_policy_check10_and_stream_item_guarded", func(t *testing.T) {
		ant := compileEmbeddedPreset(t, "anthropic")
		// Enabled reasoning without max_output_tokens must not fail with "expected an integer".
		conv, err := ResolveConversionForPair(ant, ant, DefaultConversionPolicy(ant, ant))
		if err != nil {
			t.Fatal(err)
		}
		req := &Request{
			SchemaVersion: ProtocolCoreVersion,
			Model:         StringValue("claude-sonnet-4-5"),
			Reasoning:     &ReasoningIntent{Mode: "enabled", Budget: Value{raw: "2048"}},
			Content:       []Node{{Kind: MessageNode, Role: StringValue("user"), Children: []Node{{Kind: TextNode, Payload: StringValue("hi")}}}},
		}
		route := ConversionContext{Source: ant.Identity(), Target: ant.Identity(), Model: "claude-sonnet-4-5", Transport: HTTPJSON}
		if _, err := conv.Request(ctx, req, route, &DiagnosticSink{}); err != nil && strings.Contains(err.Error(), "expected an integer") {
			t.Fatalf("modelPolicy check[10] crashed with type error when max_output_tokens absent: %v", err)
		}

		// Index-only ItemDelta without itemId must not fail with "expected a string" in encode-stream-item.
		opOpts, err := (EvaluationContext{Scope: Scope{Model: "claude-sonnet-4-5"}}).WithOperation("req-idx", 1)
		if err != nil {
			t.Fatal(err)
		}
		opOpts.State = NewEvaluationState()
		defer opOpts.State.Release()
		idx0 := 0
		if _, err := ant.EncodeFrames(ctx, Event{SchemaVersion: ProtocolCoreVersion, Type: ResponseStarted, ResponseID: StringValue("msg_1")}, opOpts); err != nil {
			t.Fatalf("start: %v", err)
		}
		if _, err := ant.EncodeFrames(ctx, Event{SchemaVersion: ProtocolCoreVersion, Type: ItemStarted, ResponseID: StringValue("msg_1"), Index: &idx0, Item: &Node{Kind: TextNode}}, opOpts); err != nil {
			t.Fatalf("item start without itemId: %v", err)
		}
		if _, err := ant.EncodeFrames(ctx, Event{SchemaVersion: ProtocolCoreVersion, Type: ItemDelta, ResponseID: StringValue("msg_1"), Index: &idx0, Delta: StringValue("hello")}, opOpts); err != nil {
			t.Fatalf("item delta without itemId: %v", err)
		}
	})

	t.Run("openai_responses_attribution_guards_return_contract_error_on_wrong_types", func(t *testing.T) {
		resp := compileEmbeddedPreset(t, "openai-responses")
		badLedger := Value{raw: `{"id":"resp_1","object":"response","status":"completed","model":"gpt-4o","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2,"attribution":{"items":"not_an_object"}}}`}
		if _, err := resp.DecodeResponseValue(ctx, badLedger, EvaluationContext{}); err == nil {
			t.Fatal("expected contract rejection for non-object attribution.items")
		} else if strings.Contains(err.Error(), "entries requires an object") {
			t.Fatalf("unguarded all() leaked internal entries type error: %v", err)
		}
		badItem := Value{raw: `{"id":"resp_1","object":"response","status":"completed","model":"gpt-4o","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2,"attribution":{"items":{"k":{"input_tokens":1,"content":"not_an_array"}}}}}`}
		if _, err := resp.DecodeResponseValue(ctx, badItem, EvaluationContext{}); err == nil {
			t.Fatal("expected contract rejection for non-array attribution item content")
		} else if strings.Contains(err.Error(), "filter requires an array") {
			t.Fatalf("unguarded all() leaked internal filter type error: %v", err)
		}
	})
}
