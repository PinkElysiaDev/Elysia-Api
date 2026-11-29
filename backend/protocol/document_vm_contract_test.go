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
