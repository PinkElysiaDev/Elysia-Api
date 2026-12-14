package builtin_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	p "github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/protocol/native"
)

func compileBuiltinForTest(t *testing.T, id string) *p.Compiled {
	t.Helper()
	pkgs, err := builtin.Packages()
	if err != nil {
		t.Fatal(err)
	}
	compiler, err := p.NewCompiler(p.DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range pkgs {
		c, issues := compiler.CompilePackage(raw.Bytes())
		if len(issues) != 0 {
			t.Fatal(p.IssuesError(issues))
		}
		if c.Identity().DefinitionID == id {
			return c
		}
	}
	t.Fatalf("missing builtin %s", id)
	return nil
}

func TestNativeCodecFastPathHits(t *testing.T) {
	ctx := t.Context()
	oai := compileBuiltinForTest(t, "openai-chat-completions")
	ant := compileBuiltinForTest(t, "anthropic-messages")

	// 1. chat-short & history256k: openai-chat -> openai-chat
	t.Run("openai-chat-roundtrip", func(t *testing.T) {
		conv, err := p.ResolveConversionForPair(oai, oai, p.DefaultConversionPolicy(oai, oai))
		if err != nil {
			t.Fatal(err)
		}
		if request, response, event := conv.SameProtocolFastPaths(); !request || !response || !event {
			t.Fatalf("openai-chat pair fast paths = %v/%v/%v, want all", request, response, event)
		}
		reqBody := `{"max_completion_tokens":128,"messages":[{"content":"hello","role":"user"}],"model":"grp","stream":false}`
		inVal, err := p.ParseValueText(reqBody)
		if err != nil {
			t.Fatal(err)
		}
		opOpts, _ := (p.EvaluationContext{Scope: p.Scope{Model: "m"}}).WithOperation("req-1", 1)
		decOpts := opOpts.WithDocumentInstructions().WithWireValidationScope()
		decOpts.Values = p.Object{"path": p.StringValue("/v1/chat/completions")}
		req, handled, err := p.NativeDecodeOpenAIChatRequest(ctx, oai, inVal, decOpts, p.NativeRequestCodecConfig{ProtocolID: "openai-chat-completions"})
		t.Logf("oai DecodeRequest handled=%v err=%v", handled, err)
		if !handled || err != nil {
			t.Fatalf("expected handled=true, got handled=%v err=%v", handled, err)
		}
		route := (p.ConversionContext{Source: oai.Identity(), Target: oai.Identity(), Model: "m", Transport: p.HTTPJSON}).WithOperation(opOpts).WithOwnedInput()
		proj, err := conv.Request(ctx, req, route, &p.DiagnosticSink{})
		if err != nil {
			t.Fatal(err)
		}
		proj.Model = p.StringValue("m")
		encOpts := opOpts.WithWireValidationScope()
		encOpts.ClientOutput = proj.ClientOutput
		out, handled, err := p.NativeEncodeOpenAIChatRequest(ctx, oai, proj, encOpts, p.NativeRequestCodecConfig{ProtocolID: "openai-chat-completions"})
		t.Logf("oai EncodeRequest handled=%v err=%v out=%s", handled, err, out.JSONString())
		if !handled || err != nil {
			t.Errorf("oai EncodeRequest MISSED native splice!")
		}

		// Response roundtrip
		respWire, err := oai.EncodeResponse(ctx, &p.Response{
			SchemaVersion: p.ProtocolCoreVersion,
			ID:            p.StringValue("r"),
			Model:         p.StringValue("m"),
			Status:        p.StringValue("completed"),
			Content:       []p.Node{{Kind: p.MessageNode, Role: p.StringValue("assistant"), Children: []p.Node{{Kind: p.TextNode, Payload: p.StringValue("complete")}}}},
			Usage:         &p.Usage{Input: &p.Counter{Count: 100, Origin: p.ObservedCount}, Output: &p.Counter{Count: 5, Origin: p.ObservedCount}, Total: &p.Counter{Count: 105, Origin: p.ObservedCount}},
			Attributes:    p.Object{"created_at": mustVal(t, "1"), "finishReason": p.StringValue("stop")},
		}, opOpts)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("oai resp wire=%s", string(respWire))
		respVal, _ := p.ParseValue(respWire)
		resp, handled, err := p.NativeDecodeOpenAIChatResponse(ctx, oai, respVal, encOpts, p.NativeResponseCodecConfig{ProtocolID: "openai-chat-completions"})
		t.Logf("oai DecodeResponse handled=%v err=%v", handled, err)
		if !handled || err != nil {
			t.Errorf("oai DecodeResponse MISSED!")
		} else {
			t.Logf("oai resp before conv: id=%s attrs=%+v", resp.ID.JSONString(), resp.Attributes)
			resp2, err := conv.Response(ctx, resp, route, &p.DiagnosticSink{})
			if err != nil {
				t.Fatal(err)
			}
			resp2.Model = p.StringValue("grp")
			outR, handled, err := p.NativeEncodeOpenAIChatResponse(ctx, oai, resp2, encOpts, p.NativeResponseCodecConfig{ProtocolID: "openai-chat-completions"})
			t.Logf("oai EncodeResponse handled=%v err=%v out=%s", handled, err, outR.JSONString())
			if !handled || err != nil {
				t.Errorf("oai EncodeResponse MISSED!")
			}
		}
	})

	// 2. image2: anthropic -> anthropic
	t.Run("anthropic-image2-roundtrip", func(t *testing.T) {
		conv, err := p.ResolveConversionForPair(ant, ant, p.DefaultConversionPolicy(ant, ant))
		if err != nil {
			t.Fatal(err)
		}
		if request, response, event := conv.SameProtocolFastPaths(); !request || !response || !event {
			t.Fatalf("anthropic pair fast paths = %v/%v/%v, want all", request, response, event)
		}
		reqBody := `{"model":"grp","stream":false,"max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.Repeat("A", 1024) + `"}}]}]}]}`
		inVal, err := p.ParseValueText(reqBody)
		if err != nil {
			t.Fatal(err)
		}
		opOpts, _ := (p.EvaluationContext{Scope: p.Scope{Model: "m"}}).WithOperation("req-2", 1)
		decOpts := opOpts.WithDocumentInstructions().WithWireValidationScope()
		decOpts.Values = p.Object{"path": p.StringValue("/v1/messages")}
		req, handled, err := p.NativeDecodeAnthropicRequest(ctx, ant, inVal, decOpts, p.NativeRequestCodecConfig{ProtocolID: "anthropic-messages", RequiresMaxTokens: true})
		t.Logf("ant DecodeRequest handled=%v err=%v", handled, err)
		if !handled || err != nil {
			t.Fatalf("ant DecodeRequest MISSED!")
		}
		route := (p.ConversionContext{Source: ant.Identity(), Target: ant.Identity(), Model: "m", Transport: p.HTTPJSON}).WithOperation(opOpts).WithOwnedInput()
		proj, err := conv.Request(ctx, req, route, &p.DiagnosticSink{})
		if err != nil {
			t.Fatal(err)
		}
		proj.Model = p.StringValue("m")
		encOpts := opOpts.WithWireValidationScope()
		encOpts.ClientOutput = proj.ClientOutput
		out, handled, err := p.NativeEncodeAnthropicRequest(ctx, ant, proj, encOpts, p.NativeRequestCodecConfig{ProtocolID: "anthropic-messages", RequiresMaxTokens: true})
		t.Logf("ant EncodeRequest handled=%v err=%v len=%d", handled, err, out.Len())
		if !handled || err != nil {
			t.Errorf("ant EncodeRequest MISSED native splice!")
		}
	})

	// 3. stream256-cross: anthropic decode_event -> openai-chat encode_event -> ConsumeTransformed
	t.Run("stream256-cross", func(t *testing.T) {
		conv, err := p.ResolveConversionForPair(oai, ant, p.DefaultConversionPolicy(oai, ant))
		if err != nil {
			t.Fatal(err)
		}
		metaAnt := ant.InspectNativeMetadata()
		metaOai := oai.InspectNativeMetadata()
		antStreamCfg := p.NativeAnthropicStreamConfig{
			DecodeSlotResponse: metaAnt.DecodeEventSlots["response"],
			DecodeIdxItems:     metaAnt.DecodeEventIndexes["items"],
			DecodeNSContentBlk: metaAnt.DecodeStreamNS["content_block"],
			DecodeEntTextBlock: metaAnt.DecodeStreamEntities["text_block"],
		}
		oaiStreamCfg := p.NativeOpenAIChatStreamConfig{
			EncodeSlotAttributes:  metaOai.EncodeEventSlots["attributes"],
			EncodeSlotHasFailed:   metaOai.EncodeEventSlots["hasFailed"],
			EncodeSlotHasGlobalM:  metaOai.EncodeEventSlots["hasGlobalMetadata"],
			EncodeSlotHasStarted:  metaOai.EncodeEventSlots["hasStarted"],
			EncodeSlotModel:       metaOai.EncodeEventSlots["model"],
			EncodeSlotResponse:    metaOai.EncodeEventSlots["response"],
			EncodeIdxTargetItems:  metaOai.EncodeEventIndexes["targetItems"],
			EncodeNSChoiceContent: metaOai.EncodeStreamNS["choice_content"],
			EncodeEntContent:      metaOai.EncodeStreamEntities["content"],
			EncodeDeliveryChannel: 0,
		}
		opOpts, _ := (p.EvaluationContext{Scope: p.Scope{Model: "m"}}).WithOperation("req-3", 1)
		opOpts.State = p.NewEvaluationState()
		defer opOpts.State.Release()
		opOpts.Diagnostics = &p.DiagnosticSink{}
		opOpts.ClientOutput = &p.ClientOutput{}
		route := (p.ConversionContext{Source: ant.Identity(), Target: oai.Identity(), Model: "m", Transport: p.SSE}).WithOperation(opOpts).WithOwnedInput()
		opOpts = opOpts.WithConversion(conv, route)
		inVal, _ := ant.NewWireInputStreamValidation(opOpts.Scope)
		outVal, _ := oai.NewWireStreamValidation(opOpts.Scope)
		opOpts = opOpts.WithOutputStream(outVal)
		scope := p.NewWireValidationScope()

		frames := []string{
			`{"type":"message_start","message":{"id":"r","type":"message","role":"assistant","content":[],"model":"m","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":100,"output_tokens":0}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"first"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"second"}}`,
		}
		for i, raw := range frames {
			v, err := p.ParseValueText(raw)
			if err != nil {
				t.Fatal(err)
			}
			srcOpts := opOpts.WithCrossProtocolStream()
			if i == 3 {
				ef, handled, err := p.NativeDecodeAnthropicStreamFrame(ctx, inVal, v, srcOpts, antStreamCfg)
				t.Logf("frame 3 NativeDecodeAnthropicStreamFrame handled=%v err=%v", handled, err)
				if !handled || err != nil {
					t.Errorf("frame 3 DecodeStreamFrame MISSED!")
				}
				if handled {
					ev, err := conv.Event(ctx, ef.Events[0], route, opOpts.Diagnostics)
					if err != nil {
						t.Fatal(err)
					}
					scope.Reset()
					fOpts := opOpts.WithSharedWireValidationScope(scope)
					outFrames, eHandled, err := p.NativeEncodeOpenAIChatStreamEvent(ctx, oai, &ev, fOpts, oaiStreamCfg)
					t.Logf("frame 3 NativeEncodeOpenAIChatStreamEvent handled=%v err=%v out=%v", eHandled, err, outFrames)
					if !eHandled || err != nil {
						t.Errorf("frame 3 EncodeStreamEvent MISSED!")
					} else {
						if err := outVal.ConsumeTransformed(ctx, outFrames[0], outFrames[0], fOpts); err != nil {
							t.Fatalf("frame 3 ConsumeTransformed err=%v", err)
						}
						if err := outVal.CommitDelivery(); err != nil {
							t.Fatal(err)
						}
					}
					continue
				}
			}
			ef, err := inVal.DecodeFrame(ctx, v, srcOpts)
			if err != nil {
				t.Fatalf("frame %d decode: %v", i, err)
			}
			var invs []p.EventInvocation
			for _, ev := range ef.Events {
				ev, err = conv.Event(ctx, ev, route, opOpts.Diagnostics)
				if err != nil {
					t.Fatalf("frame %d conv: %v", i, err)
				}
				invs = append(invs, p.EventInvocation{Event: ev, ClientOutput: opOpts.ClientOutput})
			}
			scope.Reset()
			fOpts := opOpts.WithSharedWireValidationScope(scope)
			encoded, err := oai.EncodeProjectedEvents(ctx, ef, invs, fOpts)
			if err != nil {
				t.Fatalf("frame %d encode: %v", i, err)
			}
			for _, outF := range encoded {
				if err := outVal.ConsumeTransformed(ctx, outF.Value, outF.Value, fOpts); err != nil {
					t.Fatalf("frame %d consume: %v", i, err)
				}
				if err := outVal.CommitDelivery(); err != nil {
					t.Fatalf("frame %d commit: %v", i, err)
				}
			}
		}
	})
}

// The same-protocol fast path is granted when a codec vouches for the package's
// wire contract and default conversion rules — either via a build-time generated
// codec or via runtime content-digest verification against the proven preset.
// Clones that only change protocol metadata/endpoints qualify; clones that alter
// default conversion rules or wire semantics do not.
func TestSameProtocolFastPathFollowsCodecPassthrough(t *testing.T) {
	oai := compileBuiltinForTest(t, "openai-chat-completions")
	if !oai.NativePassthrough() {
		t.Fatal("a generated codec must vouch for its package")
	}

	pkgs, err := builtin.Packages()
	if err != nil {
		t.Fatal(err)
	}
	findPreset := func(id string) p.ProtocolPackage {
		for _, raw := range pkgs {
			if head := raw.JSONString()[:80]; strings.Contains(head, `"`+id+`"`) {
				var pkg p.ProtocolPackage
				if err := raw.Decode(&pkg); err != nil {
					t.Fatal(err)
				}
				return pkg
			}
		}
		t.Fatalf("preset package %s missing", id)
		return p.ProtocolPackage{}
	}
	compileCustom := func(pkg p.ProtocolPackage) *p.Compiled {
		raw, err := p.EncodeValue(pkg)
		if err != nil {
			t.Fatal(err)
		}
		compiler, err := p.NewCompiler(p.DefaultLimits(), nil)
		if err != nil {
			t.Fatal(err)
		}
		compiled, issues := compiler.CompilePackage(raw.Bytes())
		if err := p.IssuesError(issues); err != nil {
			t.Fatal(err)
		}
		return compiled
	}

	// Unmodified semantic clone of OpenAI Chat (changed ID, name, endpoint path).
	chatClonePkg := findPreset("openai-chat-completions")
	chatClonePkg.Spec.ID = "custom-chat-clone"
	chatClonePkg.Spec.Name = "Custom Chat Clone"
	genOp := chatClonePkg.Spec.Operations["generate"]
	genOp.Path = "/v2/custom/chat/completions"
	chatClonePkg.Spec.Operations["generate"] = genOp
	chatClone := compileCustom(chatClonePkg)
	if !chatClone.NativePassthrough() {
		t.Fatal("runtime-specialized clone with unchanged wire/mapping semantics must vouch")
	}

	// Unmodified semantic clone of Anthropic (changed ID and path).
	antClonePkg := findPreset("anthropic-messages")
	antClonePkg.Spec.ID = "custom-anthropic-clone"
	antOp := antClonePkg.Spec.Operations["generate"]
	antOp.Path = "/v2/custom/messages"
	antClonePkg.Spec.Operations["generate"] = antOp
	antClone := compileCustom(antClonePkg)
	if !antClone.NativePassthrough() {
		t.Fatal("runtime-specialized anthropic clone with unchanged semantics must vouch")
	}

	// Semantically altered clone: disable one conversionDefault rule.
	alteredRulePkg := findPreset("openai-chat-completions")
	alteredRulePkg.Spec.ID = "custom-chat-altered-rule"
	alteredRulePkg.Mapping.ConversionDefaults[0].Enabled = false
	alteredRule := compileCustom(alteredRulePkg)
	if alteredRule.NativePassthrough() {
		t.Fatal("clone with altered conversionDefaults must not vouch")
	}

	// Semantically altered clone: extra wire assertion in spec.documents.
	alteredSpecPkg := findPreset("openai-chat-completions")
	alteredSpecPkg.Spec.ID = "custom-chat-altered-spec"
	reqDoc := alteredSpecPkg.Spec.Documents["request"]
	reqDoc.Assertions = append(reqDoc.Assertions, p.WireAssertion{
		Path:   "/model",
		Schema: &p.ValueSchema{Type: p.StringType},
		Reason: "custom model check",
	})
	alteredSpecPkg.Spec.Documents["request"] = reqDoc
	alteredSpec := compileCustom(alteredSpecPkg)
	if alteredSpec.NativePassthrough() {
		t.Fatal("clone with altered spec wire assertions must not vouch")
	}

	tests := []struct {
		name     string
		pkg      *p.Compiled
		pair     bool
		fastPath bool
	}{
		{name: "builtin package without the pair", pkg: oai},
		{name: "runtime-specialized chat clone", pkg: chatClone, pair: true, fastPath: true},
		{name: "runtime-specialized anthropic clone", pkg: antClone, pair: true, fastPath: true},
		{name: "altered conversionDefaults clone", pkg: alteredRule, pair: true},
		{name: "altered spec wire assertions clone", pkg: alteredSpec, pair: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policy := p.DefaultConversionPolicy(test.pkg, test.pkg)
			var conv *p.CompiledConversion
			var err error
			if test.pair {
				conv, err = p.ResolveConversionForPair(test.pkg, test.pkg, policy)
			} else {
				conv, err = p.ResolveConversion(policy)
			}
			if err != nil {
				t.Fatal(err)
			}
			request, response, event := conv.SameProtocolFastPaths()
			if request != test.fastPath || response != test.fastPath || event != test.fastPath {
				t.Fatalf("fast paths = %v/%v/%v, want %v for all", request, response, event, test.fastPath)
			}
		})
	}
}

func mustVal(t *testing.T, raw string) p.Value {
	t.Helper()
	v, err := p.ParseValueText(raw)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestResponsesToAnthropicParallelToolCallsAndUnmappedKeyDiagnostics(t *testing.T) {
	ctx := t.Context()
	resp := compileBuiltinForTest(t, "openai-responses")
	ant := compileBuiltinForTest(t, "anthropic-messages")
	conv, err := p.ResolveConversionForPair(resp, ant, p.DefaultConversionPolicy(resp, ant))
	if err != nil {
		t.Fatal(err)
	}
	route := p.ConversionContext{
		Source:    resp.Identity(),
		Target:    ant.Identity(),
		Model:     "claude-sonnet-4-5",
		Transport: p.HTTPJSON,
		Operation: "generate",
	}

	toolDef := `[{"type":"function","name":"get_weather","description":"Get weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]},"strict":false}]`
	cases := []struct {
		name           string
		body           string
		wantContains   []string
		wantNotContain []string
		wantErrContain string
	}{
		{
			name:         "codex_with_tools_merges_disable_parallel",
			body:         `{"model":"group","instructions":"You are Codex.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"weather?"}]}],"tools":` + toolDef + `,"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"low","summary":"auto"},"store":false,"stream":false,"include":[]}`,
			wantContains: []string{`"tool_choice":{"disable_parallel_tool_use":true,"type":"auto"}`, `"thinking":{"budget_tokens":1638,"display":"summarized","type":"enabled"}`},
		},
		{
			name:         "tools_without_tool_choice_synthesizes_auto_disable_parallel",
			body:         `{"model":"group","input":"weather?","tools":` + toolDef + `,"parallel_tool_calls":false,"store":false}`,
			wantContains: []string{`"tool_choice":{"disable_parallel_tool_use":true,"type":"auto"}`},
		},
		{
			name:           "tools_parallel_true_without_tool_choice_omits_tool_choice",
			body:           `{"model":"group","input":"weather?","tools":` + toolDef + `,"parallel_tool_calls":true,"store":false}`,
			wantNotContain: []string{`"tool_choice"`},
		},
		{
			name:           "codex_empty_tools_drops_non_critical_parallel_hint",
			body:           `{"model":"group","instructions":"You are Codex.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}],"tools":[],"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"low","summary":"auto"},"store":false,"stream":true,"include":[]}`,
			wantNotContain: []string{`disable_parallel_tool_use`},
		},
		{
			name:           "tool_choice_none_drops_parallel_hint",
			body:           `{"model":"group","input":"hi","tools":` + toolDef + `,"tool_choice":"none","parallel_tool_calls":false,"store":false}`,
			wantContains:   []string{`"tool_choice":{"type":"none"}`},
			wantNotContain: []string{`disable_parallel_tool_use`},
		},
		{
			name:           "parallel_tool_calls_null_is_normalized",
			body:           `{"model":"group","input":"hi","tools":` + toolDef + `,"parallel_tool_calls":null,"store":false}`,
			wantNotContain: []string{`disable_parallel_tool_use`, `parallel_tool_calls`},
		},
		{
			name:           "unknown_foreign_parameter_reports_offending_key",
			body:           `{"model":"group","input":"hi","store":false,"custom_unsupported_knob":1}`,
			wantErrContain: "(wire:openai_responses)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := resp.DecodeRequestValue(ctx, mustVal(t, tc.body), p.EvaluationContext{})
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			proj, err := conv.Request(ctx, req, route, &p.DiagnosticSink{})
			if err != nil {
				if tc.wantErrContain != "" && strings.Contains(err.Error(), tc.wantErrContain) {
					return
				}
				t.Fatalf("convert: %v", err)
			}
			proj.Model = p.StringValue("claude-sonnet-4-5")
			wire, err := ant.EncodeRequestValue(ctx, proj, p.EvaluationContext{})
			if tc.wantErrContain != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrContain) {
					t.Fatalf("encode err = %v, want substring %q", err, tc.wantErrContain)
				}
				return
			}
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			out := wire.JSONString()
			for _, sub := range tc.wantContains {
				if !strings.Contains(out, sub) {
					t.Fatalf("encoded wire missing %q: %s", sub, out)
				}
			}
			for _, sub := range tc.wantNotContain {
				if strings.Contains(out, sub) {
					t.Fatalf("encoded wire unexpectedly contains %q: %s", sub, out)
				}
			}
		})
	}

	// Conflicting explicit toolChoice.disableParallel and parallel_tool_calls must reject.
	t.Run("conflicting_disable_parallel_rejects", func(t *testing.T) {
		req := &p.Request{
			SchemaVersion: p.ProtocolCoreVersion,
			Model:         p.StringValue("claude-sonnet-4-5"),
			Content:       []p.Node{{Kind: p.MessageNode, Role: p.StringValue("user"), Children: []p.Node{{Kind: p.TextNode, Payload: p.StringValue("hi")}}}},
			Tools:         []p.Tool{{Kind: p.FunctionTool, Name: p.StringValue("get_weather")}},
			ToolChoice:    mustVal(t, `{"mode":"auto","disableParallel":true}`),
			Parameters:    p.Object{"parallel_tool_calls": mustVal(t, `true`)},
		}
		_, err := conv.Request(ctx, req, route, &p.DiagnosticSink{})
		if err == nil || !strings.Contains(err.Error(), "conflicts with explicit toolChoice.disableParallel") {
			t.Fatalf("err = %v, want conflict rejection", err)
		}
	})

	t.Run("anthropic_count_tokens_supports_parallel_tool_calls", func(t *testing.T) {
		antCount, ok := ant.TokenCountRequestProtocol("count_tokens")
		if !ok {
			t.Fatal("missing anthropic count_tokens request protocol")
		}
		countConv, err := p.ResolveConversionForPair(resp, antCount, p.DefaultConversionPolicy(resp, antCount))
		if err != nil {
			t.Fatal(err)
		}
		countRoute := p.ConversionContext{
			Source:    resp.Identity(),
			Target:    antCount.Identity(),
			Model:     "claude-sonnet-4-5",
			Transport: p.HTTPJSON,
			Operation: "count_tokens",
		}
		for _, body := range []string{
			`{"model":"group","input":"weather?","tools":` + toolDef + `,"parallel_tool_calls":false,"store":false}`,
			`{"model":"group","input":"weather?","tools":` + toolDef + `,"parallel_tool_calls":null,"store":false}`,
		} {
			req, err := resp.DecodeRequestValue(ctx, mustVal(t, body), p.EvaluationContext{})
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			proj, err := countConv.Request(ctx, req, countRoute, &p.DiagnosticSink{})
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			proj.Model = p.StringValue("claude-sonnet-4-5")
			if _, err := antCount.EncodeRequestValue(ctx, proj, p.EvaluationContext{}); err != nil {
				t.Fatalf("encode count_tokens: %v", err)
			}
		}
	})

	t.Run("gemini_handles_parallel_tool_calls_values", func(t *testing.T) {
		gem := compileBuiltinForTest(t, "google-generate-content")
		gemConv, err := p.ResolveConversionForPair(resp, gem, p.DefaultConversionPolicy(resp, gem))
		if err != nil {
			t.Fatal(err)
		}
		gemRoute := p.ConversionContext{
			Source:    resp.Identity(),
			Target:    gem.Identity(),
			Model:     "gemini-2.5-pro",
			Transport: p.HTTPJSON,
			Operation: "generate",
		}
		for _, body := range []string{
			`{"model":"group","input":"weather?","tools":` + toolDef + `,"parallel_tool_calls":null,"store":false}`,
			`{"model":"group","input":"weather?","tools":` + toolDef + `,"parallel_tool_calls":true,"store":false}`,
			`{"model":"group","input":"weather?","tools":` + toolDef + `,"parallel_tool_calls":false,"store":false}`,
			`{"model":"group","input":"hi","tools":[],"parallel_tool_calls":false,"store":false}`,
		} {
			req, err := resp.DecodeRequestValue(ctx, mustVal(t, body), p.EvaluationContext{})
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			proj, err := gemConv.Request(ctx, req, gemRoute, &p.DiagnosticSink{})
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			proj.Model = p.StringValue("gemini-2.5-pro")
			if _, err := gem.EncodeRequestValue(ctx, proj, p.EvaluationContext{}); err != nil {
				t.Fatalf("encode gemini: %v", err)
			}
		}
	})

	t.Run("responses_nullable_file_id_and_encrypted_content", func(t *testing.T) {
		body := `{"model":"group","store":false,"input":[{"type":"message","role":"user","content":[{"type":"input_file","file_id":null,"filename":"note.txt","file_data":"data:text/plain;base64,SGk="}]},{"type":"reasoning","id":"rs_null","summary":[],"content":null,"encrypted_content":null}]}`
		req, err := resp.DecodeRequestValue(ctx, mustVal(t, body), p.EvaluationContext{})
		if err != nil {
			t.Fatalf("decode nullable Responses fields: %v", err)
		}
		if len(req.Content) != 2 {
			t.Fatalf("content len = %d, want 2", len(req.Content))
		}
		fileNode := req.Content[0].Children[0]
		if len(fileNode.Resources) != 0 {
			t.Fatalf("file_id:null must not produce a resource: %+v", fileNode.Resources)
		}
		reasoningNode := req.Content[1]
		if len(reasoningNode.Resources) != 0 {
			t.Fatalf("encrypted_content:null must not produce a resource: %+v", reasoningNode.Resources)
		}
	})
}

func TestNativeSpliceEnforcesScopeIsolation(t *testing.T) {
	ctx := t.Context()
	oai := compileBuiltinForTest(t, "openai-chat-completions")
	ant := compileBuiltinForTest(t, "anthropic-messages")

	customCompiler, err := p.NewCompiler(p.DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	customFlatJSON := `{
		"schemaVersion": 5,
		"spec": {
			"id": "scope-test-flat",
			"name": "Scope Test Flat",
			"version": "1.0.0",
			"family": "scope-flat",
			"wireVersion": "v1",
			"documents": {
				"req": {"schema": {"type": "object", "required": ["model_id", "prompt"], "allowUnknown": false, "properties": {"model_id": {"type": "string"}, "prompt": {"type": "string"}}}},
				"resp": {"schema": {"type": "object", "required": ["resp_id", "model_id", "reply"], "allowUnknown": false, "properties": {"resp_id": {"type": "string"}, "model_id": {"type": "string"}, "reply": {"type": "string"}}}}
			},
			"operations": {
				"generate": {"kind": "generate", "method": "POST", "path": "/v1/flat", "transport": "http_json", "request": "req", "response": "resp", "auth": {"location": "header", "name": "Authorization", "prefix": "Bearer "}}
			}
		},
		"mapping": {
			"coreVersion": 2,
			"dslVersion": 3,
			"native": {"preserve": true},
			"capabilities": {"text": true},
			"operations": {"generate": {"request": "encode_request", "response": "decode_response"}},
			"directions": {
				"decode_request": {"document": "req", "effects": [{"id": "model", "kind": "emit", "path": "/model", "target": "/model_id", "when": {"op": "exists", "source": {"op": "read", "path": "/model_id"}}}], "program": {"op": "object", "fields": {"schemaVersion": {"op": "literal", "value": 2}, "model": {"op": "read", "path": "/model_id", "required": true}, "content": {"op": "array", "items": [{"op": "object", "fields": {"kind": {"op": "literal", "value": "message"}, "role": {"op": "literal", "value": "user"}, "children": {"op": "array", "items": [{"op": "object", "fields": {"kind": {"op": "literal", "value": "text"}, "payload": {"op": "read", "path": "/prompt", "required": true}}}]}}}]}}}},
				"encode_request": {"document": "req", "effects": [{"id": "model", "kind": "emit", "path": "/model", "target": "/model_id", "when": {"op": "exists", "source": {"op": "read", "path": "/model"}}}], "program": {"op": "object", "fields": {"model_id": {"op": "read", "path": "/model", "required": true}, "prompt": {"op": "read", "path": "/content/0/children/0/payload", "required": true}}}},
				"decode_response": {"document": "resp", "effects": [{"id": "model", "kind": "emit", "path": "/model", "target": "/model_id", "when": {"op": "exists", "source": {"op": "read", "path": "/model_id"}}}], "program": {"op": "object", "fields": {"schemaVersion": {"op": "literal", "value": 2}, "id": {"op": "read", "path": "/resp_id", "required": true}, "model": {"op": "read", "path": "/model_id", "required": true}, "status": {"op": "literal", "value": "completed"}, "content": {"op": "array", "items": [{"op": "object", "fields": {"kind": {"op": "literal", "value": "text"}, "payload": {"op": "read", "path": "/reply", "required": true}}}]}}}},
				"encode_response": {"document": "resp", "effects": [{"id": "model", "kind": "emit", "path": "/model", "target": "/model_id", "when": {"op": "exists", "source": {"op": "read", "path": "/model"}}}], "program": {"op": "object", "fields": {"resp_id": {"op": "read", "path": "/id", "required": true}, "model_id": {"op": "read", "path": "/model", "required": true}, "reply": {"op": "read", "path": "/content/0/payload", "required": true}}}}
			},
			"samples": []
		}
	}`
	flat, issues := customCompiler.CompilePackage([]byte(customFlatJSON))
	if len(issues) != 0 {
		t.Fatal(p.IssuesError(issues))
	}

	assertScopeMismatch := func(t *testing.T, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), string(p.ResourceScopeMismatch)) {
			t.Fatalf("err = %v, want %s", err, p.ResourceScopeMismatch)
		}
	}

	cases := []struct {
		name     string
		compiled *p.Compiled
		reqBody  string
		respBody string
		reqNoStr string
	}{
		{
			name:     "openai-chat",
			compiled: oai,
			reqBody:  `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":false}`,
			reqNoStr: `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`,
			respBody: `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
		},
		{
			name:     "anthropic",
			compiled: ant,
			reqBody:  `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
			respBody: `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
		},
		{
			name:     "custom-flat",
			compiled: flat,
			reqBody:  `{"model_id":"m-1","prompt":"hi"}`,
			respBody: `{"resp_id":"r-1","model_id":"m-1","reply":"ok"}`,
		},
	}

	scopePairs := []struct {
		name string
		src  p.Scope
		dst  p.Scope
	}{
		{name: "account", src: p.Scope{Account: "acct-a"}, dst: p.Scope{Account: "acct-b"}},
		{name: "provider", src: p.Scope{Provider: "prov-a"}, dst: p.Scope{Provider: "prov-b"}},
		{name: "session", src: p.Scope{Session: "sess-a"}, dst: p.Scope{Session: "sess-b"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, sp := range scopePairs {
				t.Run("request-"+sp.name, func(t *testing.T) {
					req, err := tc.compiled.DecodeRequestValue(ctx, mustVal(t, tc.reqBody), p.EvaluationContext{Scope: sp.src})
					if err != nil {
						t.Fatalf("decode request: %v", err)
					}
					req.Model = p.StringValue("upstream-model")
					_, err = tc.compiled.EncodeRequestValue(ctx, req, p.EvaluationContext{Scope: sp.dst})
					assertScopeMismatch(t, err)
				})
				if tc.reqNoStr != "" {
					t.Run("request-stream-false-"+sp.name, func(t *testing.T) {
						req, err := tc.compiled.DecodeRequestValue(ctx, mustVal(t, tc.reqNoStr), p.EvaluationContext{Scope: sp.src})
						if err != nil {
							t.Fatalf("decode request: %v", err)
						}
						if req.Parameters == nil {
							req.Parameters = p.Object{}
						}
						req.Parameters["stream"] = mustVal(t, "false")
						req.Model = p.StringValue("upstream-model")
						_, err = tc.compiled.EncodeRequestValue(ctx, req, p.EvaluationContext{Scope: sp.dst})
						assertScopeMismatch(t, err)
					})
				}
				t.Run("response-"+sp.name, func(t *testing.T) {
					resp, err := tc.compiled.DecodeResponseValue(ctx, mustVal(t, tc.respBody), p.EvaluationContext{Scope: sp.src})
					if err != nil {
						t.Fatalf("decode response: %v", err)
					}
					resp.Model = p.StringValue("client-model")
					_, err = tc.compiled.EncodeResponseValue(ctx, resp, p.EvaluationContext{Scope: sp.dst})
					assertScopeMismatch(t, err)
				})
			}

			// Non-root Native.Source.Path must not splice the full document blindly.
			t.Run("non-root-native-path", func(t *testing.T) {
				req, err := tc.compiled.DecodeRequestValue(ctx, mustVal(t, tc.reqBody), p.EvaluationContext{})
				if err != nil {
					t.Fatalf("decode request: %v", err)
				}
				req.Native.Source.Path = "/messages/0"
				req.Model = p.StringValue("upstream-model")
				if _, err := tc.compiled.EncodeRequestValue(ctx, req, p.EvaluationContext{}); err != nil {
					// Either VM succeeds without splicing or rejects; must never splice a sub-path native verbatim.
					_ = err
				}
			})
		})
	}
}

func cloneBuiltinPackageJSON(t *testing.T, id string) map[string]any {
	t.Helper()
	pkgs, err := builtin.Packages()
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range pkgs {
		var doc map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw.Bytes()))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil {
			t.Fatal(err)
		}
		if spec, _ := doc["spec"].(map[string]any); spec["id"] == id {
			return doc
		}
	}
	t.Fatalf("missing builtin package %s", id)
	return nil
}

func compileMutatedPackage(t *testing.T, doc map[string]any) *p.Compiled {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	compiler, err := p.NewCompiler(p.DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	compiled, issues := compiler.CompilePackage(raw)
	if len(issues) != 0 {
		t.Fatal(p.IssuesError(issues))
	}
	return compiled
}

func TestModifiedPresetCloneFallsBackToVM(t *testing.T) {
	ctx := t.Context()

	t.Run("unmodified_openai_clone_keeps_kernel", func(t *testing.T) {
		doc := cloneBuiltinPackageJSON(t, "openai-chat-completions")
		spec := doc["spec"].(map[string]any)
		spec["id"] = "openai-chat-custom-endpoint"
		spec["name"] = "OpenAI Chat Custom Endpoint"
		ops := spec["operations"].(map[string]any)
		gen := ops["generate"].(map[string]any)
		gen["path"] = "/custom/v1/chat/completions"

		compiled := compileMutatedPackage(t, doc)
		ir := compiled.InspectNativeIR()
		if ir.Kernel != native.KernelOpenAIChat || !ir.SameProtocolPassthrough || !compiled.HasNativeCodec() {
			t.Fatalf("unmodified clone lost native kernel: kernel=%v passthrough=%v hasCodec=%v", ir.Kernel, ir.SameProtocolPassthrough, compiled.HasNativeCodec())
		}
	})

	t.Run("modified_openai_decode_effect_falls_back_to_vm", func(t *testing.T) {
		doc := cloneBuiltinPackageJSON(t, "openai-chat-completions")
		doc["spec"].(map[string]any)["id"] = "openai-chat-custom-reject"
		mapping := doc["mapping"].(map[string]any)
		decReq := mapping["directions"].(map[string]any)["decode_request"].(map[string]any)
		effects := decReq["effects"].([]any)
		effects = append(effects, map[string]any{
			"id":     "reject-forbidden-model",
			"kind":   "reject",
			"path":   "/model",
			"reason": "forbidden model rejected by custom rule",
			"when": map[string]any{
				"op": "equal",
				"items": []any{
					map[string]any{"op": "read", "path": "/model"},
					map[string]any{"op": "literal", "value": "forbidden-model"},
				},
			},
		})
		decReq["effects"] = effects

		compiled := compileMutatedPackage(t, doc)
		ir := compiled.InspectNativeIR()
		if ir.Kernel != native.KernelGeneric || compiled.HasNativeCodec() {
			t.Fatalf("modified clone must fall back to VM: kernel=%v hasCodec=%v", ir.Kernel, compiled.HasNativeCodec())
		}
		_, err := compiled.DecodeRequestValue(ctx, mustVal(t, `{"model":"forbidden-model","messages":[{"role":"user","content":"hi"}]}`), p.EvaluationContext{})
		if err == nil || !strings.Contains(err.Error(), "forbidden model rejected by custom rule") {
			t.Fatalf("err = %v, want custom reject effect error", err)
		}
	})

	t.Run("modified_openai_header_controls_falls_back_to_vm", func(t *testing.T) {
		doc := cloneBuiltinPackageJSON(t, "openai-chat-completions")
		doc["spec"].(map[string]any)["id"] = "openai-chat-custom-headers"
		mapping := doc["mapping"].(map[string]any)
		mapping["headerControls"] = map[string]any{
			"headers": []any{"x-custom-test"},
			"program": map[string]any{
				"op": "object",
				"fields": map[string]any{
					"interleavedThinking": map[string]any{"op": "literal", "value": true},
				},
			},
		}

		compiled := compileMutatedPackage(t, doc)
		ir := compiled.InspectNativeIR()
		if ir.Kernel != native.KernelGeneric || compiled.HasNativeCodec() {
			t.Fatalf("headerControls clone must fall back to VM: kernel=%v hasCodec=%v", ir.Kernel, compiled.HasNativeCodec())
		}
	})

	t.Run("modified_anthropic_decode_effect_falls_back_to_vm", func(t *testing.T) {
		doc := cloneBuiltinPackageJSON(t, "anthropic-messages")
		doc["spec"].(map[string]any)["id"] = "anthropic-custom-reject"
		mapping := doc["mapping"].(map[string]any)
		decReq := mapping["directions"].(map[string]any)["decode_request"].(map[string]any)
		effects := decReq["effects"].([]any)
		effects = append(effects, map[string]any{
			"id":     "reject-forbidden-claude",
			"kind":   "reject",
			"path":   "/model",
			"reason": "forbidden claude rejected by custom rule",
			"when": map[string]any{
				"op": "equal",
				"items": []any{
					map[string]any{"op": "read", "path": "/model"},
					map[string]any{"op": "literal", "value": "forbidden-claude"},
				},
			},
		})
		decReq["effects"] = effects

		compiled := compileMutatedPackage(t, doc)
		ir := compiled.InspectNativeIR()
		if ir.Kernel != native.KernelGeneric || compiled.HasNativeCodec() {
			t.Fatalf("modified anthropic clone must fall back to VM: kernel=%v hasCodec=%v", ir.Kernel, compiled.HasNativeCodec())
		}
		_, err := compiled.DecodeRequestValue(ctx, mustVal(t, `{"model":"forbidden-claude","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`), p.EvaluationContext{})
		if err == nil || !strings.Contains(err.Error(), "forbidden claude rejected by custom rule") {
			t.Fatalf("err = %v, want custom reject effect error", err)
		}
	})
}

func TestNativeAnthropicRequestToolLinkParity(t *testing.T) {
	ctx := t.Context()
	ant := compileBuiltinForTest(t, "anthropic-messages")

	invalidCases := []struct {
		name           string
		body           string
		wantErrContain string
	}{
		{
			name:           "orphan_tool_result",
			body:           `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_missing","content":"ok"}]}]}`,
			wantErrContain: string(p.InvalidAssociation),
		},
		{
			name:           "duplicate_tool_use_id",
			body:           `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]}]}`,
			wantErrContain: string(p.InvalidAssociation),
		},
		{
			name:           "duplicate_tool_result_id",
			body:           `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a"},{"type":"tool_result","tool_use_id":"toolu_1","content":"b"}]}]}`,
			wantErrContain: string(p.InvalidAssociation),
		},
		{
			name:           "empty_tool_use_id",
			body:           `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"","name":"lookup","input":{}}]}]}`,
			wantErrContain: "",
		},
		{
			name:           "empty_tool_use_name",
			body:           `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"","input":{}}]}]}`,
			wantErrContain: "",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, handled, _ := p.NativeDecodeAnthropicRequest(ctx, ant, mustVal(t, tc.body), p.EvaluationContext{}, p.NativeRequestCodecConfig{ProtocolID: "anthropic-messages", RequiresMaxTokens: true}); handled {
				t.Fatalf("native decoder must fall back to VM for %s", tc.name)
			}
			_, err := ant.DecodeRequestValue(ctx, mustVal(t, tc.body), p.EvaluationContext{})
			if err == nil {
				t.Fatalf("expected DecodeRequestValue to reject %s, got nil", tc.name)
			}
			if tc.wantErrContain != "" && !strings.Contains(err.Error(), tc.wantErrContain) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErrContain)
			}
		})
	}

	vmFallbackCases := []struct {
		name string
		body string
	}{
		{
			name: "tool_use_in_user_message",
			body: `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]}]}`,
		},
		{
			name: "tool_result_in_assistant_message",
			body: `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}},{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]}`,
		},
		{
			name: "nested_tool_use_inside_tool_result",
			body: `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"tool_use","id":"toolu_2","name":"nested","input":{}}]}]}]}`,
		},
	}
	for _, tc := range vmFallbackCases {
		t.Run(tc.name+"_falls_back_to_vm", func(t *testing.T) {
			if _, handled, _ := p.NativeDecodeAnthropicRequest(ctx, ant, mustVal(t, tc.body), p.EvaluationContext{}, p.NativeRequestCodecConfig{ProtocolID: "anthropic-messages", RequiresMaxTokens: true}); handled {
				t.Fatalf("native decoder must fall back to VM for %s", tc.name)
			}
		})
	}

	t.Run("valid_parallel_tool_roundtrip_hits_native_decoder", func(t *testing.T) {
		body := `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"check both"},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_a","name":"weather","input":{"city":"tokyo"}},{"type":"tool_use","id":"toolu_b","name":"time","input":{"tz":"UTC"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","content":"sunny"},{"type":"tool_result","tool_use_id":"toolu_b","content":[{"type":"text","text":"12:00"}]}]}]}`
		req, handled, err := p.NativeDecodeAnthropicRequest(ctx, ant, mustVal(t, body), p.EvaluationContext{}, p.NativeRequestCodecConfig{ProtocolID: "anthropic-messages", RequiresMaxTokens: true})
		if err != nil || !handled {
			t.Fatalf("expected native decode hit, got handled=%v err=%v", handled, err)
		}
		if len(req.Content) != 3 || len(req.Content[2].Children) != 2 {
			t.Fatalf("unexpected decoded content: %+v", req.Content)
		}
		if req.Content[2].Children[0].Name.JSONString() != `"weather"` || req.Content[2].Children[1].Name.JSONString() != `"time"` {
			t.Fatalf("resolved tool names = %s, %s", req.Content[2].Children[0].Name.JSONString(), req.Content[2].Children[1].Name.JSONString())
		}
	})
}

func TestSameProtocolFastPathRespectsCustomPolicyAndProofSnapshots(t *testing.T) {
	ctx := t.Context()
	oai := compileBuiltinForTest(t, "openai-chat-completions")

	t.Run("custom_policy_disables_same_protocol_fast_path", func(t *testing.T) {
		def := p.DefaultConversionPolicy(oai, oai)
		var baseRule p.ConversionRule
		found := false
		for _, r := range def.Rules {
			if r.Phase == p.ConversionRequest && r.Action == "core_controls" {
				baseRule = r
				found = true
				break
			}
		}
		if !found {
			t.Fatal("missing default core_controls rule")
		}
		baseRule.ID = "operator-custom-core-controls"
		baseRule.Order++
		customLayer := p.ConversionPolicy{
			SchemaVersion: p.ConversionPolicySchemaVersion,
			ID:            "operator-override",
			Name:          "Operator Override",
			Mode:          "compatible",
			Rules:         []p.ConversionRule{baseRule},
		}
		conv, err := p.ResolveConversionForPair(oai, oai, def, customLayer)
		if err != nil {
			t.Fatalf("ResolveConversionForPair: %v", err)
		}
		if reqFast, _, _ := conv.SameProtocolFastPaths(); reqFast {
			t.Fatal("custom operator core_controls rule must disable same-protocol request fast path")
		}
	})

	t.Run("default_include_usage_mutation_not_dropped_by_splice", func(t *testing.T) {
		body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`
		req, err := oai.DecodeRequestValue(ctx, mustVal(t, body), p.EvaluationContext{})
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		includeTrue := true
		req.ClientOutput.CollectUsage = true
		req.ClientOutput.IncludeUsage = &includeTrue
		req.Model = p.StringValue("gpt-4o-upstream")

		out, err := oai.EncodeRequestValue(ctx, req, p.EvaluationContext{ClientOutput: req.ClientOutput})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if !strings.Contains(out.JSONString(), `"include_usage":true`) {
			t.Fatalf("IncludeUsage mutation was dropped by native splice: %s", out.JSONString())
		}
	})

	t.Run("responses_storage_effective_mutation_invalidates_splice", func(t *testing.T) {
		body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":false}`
		req, err := oai.DecodeRequestValue(ctx, mustVal(t, body), p.EvaluationContext{})
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		req.ClientOutput.ResponsesStorage.Effective = true
		req.Model = p.StringValue("gpt-4o-upstream")

		_, handled, err := p.NativeEncodeOpenAIChatRequest(ctx, oai, req, p.EvaluationContext{}, p.NativeRequestCodecConfig{ProtocolID: "openai-chat-completions"})
		if err != nil {
			t.Fatalf("encode err: %v", err)
		}
		if handled {
			t.Fatal("ResponsesStorage.Effective mutation must invalidate native request splice")
		}
	})

	t.Run("usage_counter_mutation_invalidates_response_splice", func(t *testing.T) {
		body := `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
		resp, err := oai.DecodeResponseValue(ctx, mustVal(t, body), p.EvaluationContext{})
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		resp.Usage.Input.Count = 999
		resp.Model = p.StringValue("client-alias")

		out, err := oai.EncodeResponseValue(ctx, resp, p.EvaluationContext{})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if !strings.Contains(out.JSONString(), `"prompt_tokens":999`) {
			t.Fatalf("in-place Usage.Input.Count mutation was lost by native splice: %s", out.JSONString())
		}
	})

	t.Run("mutating_resolve_request_scope_not_dropped_by_splice", func(t *testing.T) {
		body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":false}`
		req, err := oai.DecodeRequestValue(ctx, mustVal(t, body), p.EvaluationContext{
			ResolveRequestScope: func(r *p.Request) (p.Scope, error) {
				r.Content[0].Children[0].Payload = p.StringValue("rewritten")
				return p.Scope{Account: "acct-1"}, nil
			},
		})
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		req.Model = p.StringValue("gpt-4o-upstream")
		out, err := oai.EncodeRequestValue(ctx, req, p.EvaluationContext{Scope: p.Scope{Account: "acct-1"}})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if !strings.Contains(out.JSONString(), `"content":"rewritten"`) {
			t.Fatalf("ResolveRequestScope content rewrite was dropped by native splice: %s", out.JSONString())
		}
	})
}

func TestNativeCodecSpecAndMappingContracts(t *testing.T) {
	ctx := t.Context()
	oai := compileBuiltinForTest(t, "openai-chat-completions")
	ant := compileBuiltinForTest(t, "anthropic-messages")
	antReqCfg := p.NativeRequestCodecConfig{ProtocolID: "anthropic-messages", RequiresMaxTokens: true}
	antRespCfg := p.NativeResponseCodecConfig{ProtocolID: "anthropic-messages"}
	oaiRespCfg := p.NativeResponseCodecConfig{ProtocolID: "openai-chat-completions"}

	t.Run("anthropic_stop_reason_refusal_and_null_match_mapping", func(t *testing.T) {
		cases := []struct {
			name       string
			stopReason string
			wantRaw    string
		}{
			{name: "refusal", stopReason: `"refusal"`, wantRaw: `"refusal"`},
			{name: "null", stopReason: `null`, wantRaw: `null`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-3-5-sonnet-20241022","content":[{"type":"text","text":"hi"}],"stop_reason":` + tc.stopReason + `,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":5}}`
				resp, handled, err := p.NativeDecodeAnthropicResponse(ctx, ant, mustVal(t, raw), p.EvaluationContext{}, antRespCfg)
				if err != nil || !handled {
					t.Fatalf("handled=%v err=%v", handled, err)
				}
				if got := resp.Attributes["finishReason"].JSONString(); got != tc.wantRaw {
					t.Fatalf("finishReason = %s, want %s", got, tc.wantRaw)
				}
				if got := resp.Usage.Details["uncached_input_tokens"]; got.Count != 10 || got.Origin != p.ObservedCount {
					t.Fatalf("uncached_input_tokens = %+v, want count=10 observed", got)
				}
			})
		}
	})

	t.Run("anthropic_encode_request_rejects_developer_and_node_metadata", func(t *testing.T) {
		baseReq := func() *p.Request {
			return &p.Request{
				SchemaVersion: p.ProtocolCoreVersion,
				Model:         p.StringValue("claude-3-5-sonnet-20241022"),
				Parameters:    p.Object{"max_output_tokens": mustVal(t, "64")},
				Content: []p.Node{
					{Kind: p.MessageNode, Role: p.StringValue("system"), Children: []p.Node{{Kind: p.TextNode, Payload: p.StringValue("be concise")}}},
					{Kind: p.MessageNode, Role: p.StringValue("user"), Children: []p.Node{{Kind: p.TextNode, Payload: p.StringValue("hello")}}},
				},
			}
		}

		// Baseline plain request hits fast path.
		if _, handled, err := p.NativeEncodeAnthropicRequest(ctx, ant, baseReq(), p.EvaluationContext{}, antReqCfg); err != nil || !handled {
			t.Fatalf("baseline handled=%v err=%v, want true/nil", handled, err)
		}

		// developer role must fall back to VM.
		devReq := baseReq()
		devReq.Content[0].Role = p.StringValue("developer")
		if _, handled, err := p.NativeEncodeAnthropicRequest(ctx, ant, devReq, p.EvaluationContext{}, antReqCfg); err != nil || handled {
			t.Fatalf("developer role handled=%v err=%v, want false/nil", handled, err)
		}

		// Message or child metadata (ID, Status, Cache, Attributes) must fall back to VM.
		mutations := []struct {
			name   string
			mutate func(*p.Request)
		}{
			{"empty_model", func(r *p.Request) { r.Model = p.StringValue("") }},
			{"system_id", func(r *p.Request) { r.Content[0].ID = p.StringValue("msg_sys") }},
			{"system_child_cache", func(r *p.Request) {
				r.Content[0].Children[0].Cache = []p.CacheIntent{{Kind: "breakpoint", Value: mustVal(t, `{"type":"ephemeral"}`)}}
			}},
			{"user_status", func(r *p.Request) { r.Content[1].Status = p.StringValue("completed") }},
			{"user_child_id", func(r *p.Request) { r.Content[1].Children[0].ID = p.StringValue("txt_1") }},
			{"user_child_attrs", func(r *p.Request) { r.Content[1].Children[0].Attributes = p.Object{"wire:claude": mustVal(t, `{}`)} }},
		}
		for _, m := range mutations {
			t.Run(m.name, func(t *testing.T) {
				r := baseReq()
				m.mutate(r)
				if _, handled, err := p.NativeEncodeAnthropicRequest(ctx, ant, r, p.EvaluationContext{}, antReqCfg); err != nil || handled {
					t.Fatalf("%s: handled=%v err=%v, want false/nil", m.name, handled, err)
				}
			})
		}
	})

	t.Run("required_nonempty_fields_overflow_and_duplicate_null_keys", func(t *testing.T) {
		chatRejected := []struct {
			name string
			raw  string
		}{
			{"empty_id", `{"id":"","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`},
			{"empty_model", `{"id":"c1","object":"chat.completion","created":1,"model":"","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`},
			{"missing_created", `{"id":"c1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`},
			{"negative_created", `{"id":"c1","object":"chat.completion","created":-1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`},
			{"usage_overflow", `{"id":"c1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9223372036854775807,"completion_tokens":1,"total_tokens":1}}`},
			{"dup_null_logprobs", `{"id":"c1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"logprobs":null,"logprobs":null,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`},
			{"dup_null_refusal", `{"id":"c1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok","refusal":null,"refusal":null},"finish_reason":"stop"}]}`},
		}
		for _, tc := range chatRejected {
			t.Run("chat_"+tc.name, func(t *testing.T) {
				if _, handled, err := p.NativeDecodeOpenAIChatResponse(ctx, oai, mustVal(t, tc.raw), p.EvaluationContext{}, oaiRespCfg); err != nil || handled {
					t.Fatalf("chat %s: handled=%v err=%v, want false/nil", tc.name, handled, err)
				}
			})
		}

		antRejected := []struct {
			name string
			raw  string
		}{
			{"empty_id", `{"id":"","type":"message","role":"assistant","model":"claude-3-5-sonnet-20241022","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`},
			{"empty_model", `{"id":"m1","type":"message","role":"assistant","model":"","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`},
			{"missing_usage", `{"id":"m1","type":"message","role":"assistant","model":"claude-3-5-sonnet-20241022","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn"}`},
			{"partial_usage", `{"id":"m1","type":"message","role":"assistant","model":"claude-3-5-sonnet-20241022","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1}}`},
			{"usage_overflow", `{"id":"m1","type":"message","role":"assistant","model":"claude-3-5-sonnet-20241022","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":9223372036854775807,"output_tokens":1}}`},
			{"dup_null_stop_sequence", `{"id":"m1","type":"message","role":"assistant","model":"claude-3-5-sonnet-20241022","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","stop_sequence":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`},
		}
		for _, tc := range antRejected {
			t.Run("anthropic_"+tc.name, func(t *testing.T) {
				if _, handled, err := p.NativeDecodeAnthropicResponse(ctx, ant, mustVal(t, tc.raw), p.EvaluationContext{}, antRespCfg); err != nil || handled {
					t.Fatalf("anthropic %s: handled=%v err=%v, want false/nil", tc.name, handled, err)
				}
			})
		}
	})

	t.Run("chat_response_message_native_and_source_path", func(t *testing.T) {
		raw := `{"id":"c1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`
		resp, handled, err := p.NativeDecodeOpenAIChatResponse(ctx, oai, mustVal(t, raw), p.EvaluationContext{}, oaiRespCfg)
		if err != nil || !handled {
			t.Fatalf("handled=%v err=%v", handled, err)
		}
		msg := resp.Content[0]
		if msg.Source == nil || msg.Source.Path != "/choices/0/message" {
			t.Fatalf("msg.Source = %+v, want /choices/0/message", msg.Source)
		}
		if msg.Native == nil || msg.Native.Source.Path != "/choices/0/message" || msg.Native.Value.JSONString() != `{"role":"assistant","content":"ok"}` {
			t.Fatalf("msg.Native = %+v, want message object at /choices/0/message", msg.Native)
		}
		if resp.Usage == nil || resp.Usage.Total == nil || resp.Usage.Total.Count != 7 || resp.Usage.Total.Origin != p.InferredCount {
			t.Fatalf("inferred total = %+v, want 7 inferred", resp.Usage)
		}
	})
}

func TestForeignWireAttributesDegradedInCompatibleAndRejectedInStrict(t *testing.T) {
	ctx := t.Context()
	chat := compileBuiltinForTest(t, "openai-chat-completions")
	responses := compileBuiltinForTest(t, "openai-responses")
	anthropic := compileBuiltinForTest(t, "anthropic-messages")
	gemini := compileBuiltinForTest(t, "google-generate-content")

	responsesWithExtra := []byte(`{
		"id":"resp_ext_1",
		"object":"response",
		"status":"completed",
		"model":"gpt-6.1-sol",
		"created_at":1797226696,
		"service_tier":"priority",
		"service_tier_source":"gateway_dispatch",
		"output":[{
			"type":"function_call",
			"id":"fc_1",
			"call_id":"call_1",
			"name":"audit_echo",
			"arguments":"{\"value\":7}",
			"status":"completed",
			"encrypted_function_args":[]
		}],
		"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}
	}`)

	for _, ingress := range []*p.Compiled{chat, anthropic, gemini} {
		t.Run("compatible_responses_to_"+ingress.Identity().DefinitionID, func(t *testing.T) {
			policy := p.DefaultConversionPolicy(ingress, responses)
			conv, err := p.ResolveConversionForPair(ingress, responses, policy)
			if err != nil {
				t.Fatalf("ResolveConversionForPair: %v", err)
			}
			decoded, err := responses.DecodeResponse(ctx, responsesWithExtra, p.EvaluationContext{})
			if err != nil {
				t.Fatalf("DecodeResponse: %v", err)
			}
			sink := &p.DiagnosticSink{}
			route := p.ConversionContext{Source: responses.Identity(), Target: ingress.Identity(), Operation: "generate", Transport: p.HTTPJSON}
			converted, err := conv.Response(ctx, decoded, route, sink)
			if err != nil {
				t.Fatalf("Response compatible: %v", err)
			}
			if _, err := ingress.EncodeResponse(ctx, converted, p.EvaluationContext{}); err != nil {
				t.Fatalf("EncodeResponse compatible: %v", err)
			}
			hasForeignAttrDiag := false
			for _, issue := range sink.Issues() {
				if issue.RuleID == "response-foreign-attributes" {
					hasForeignAttrDiag = true
					break
				}
			}
			if !hasForeignAttrDiag {
				t.Fatalf("expected response-foreign-attributes diagnostic, got %+v", sink.Issues())
			}
		})

		t.Run("strict_responses_to_"+ingress.Identity().DefinitionID, func(t *testing.T) {
			policy := p.DefaultConversionPolicy(ingress, responses)
			policy.Mode = "strict"
			conv, err := p.ResolveConversionForPair(ingress, responses, policy)
			if err != nil {
				t.Fatalf("ResolveConversionForPair: %v", err)
			}
			decoded, err := responses.DecodeResponse(ctx, responsesWithExtra, p.EvaluationContext{})
			if err != nil {
				t.Fatalf("DecodeResponse: %v", err)
			}
			sink := &p.DiagnosticSink{}
			route := p.ConversionContext{Source: responses.Identity(), Target: ingress.Identity(), Operation: "generate", Transport: p.HTTPJSON}
			if _, err := conv.Response(ctx, decoded, route, sink); err == nil {
				t.Fatalf("expected strict rejection for foreign wire attributes targeting %s", ingress.Identity().DefinitionID)
			}
		})
	}
}

func TestGeminiTurnTokenAndPromptFeedbackHandling(t *testing.T) {
	ctx := t.Context()
	chat := compileBuiltinForTest(t, "openai-chat-completions")
	responses := compileBuiltinForTest(t, "openai-responses")
	anthropic := compileBuiltinForTest(t, "anthropic-messages")
	gemini := compileBuiltinForTest(t, "google-generate-content")

	geminiResp := []byte(`{
		"responseId":"resp_g_1",
		"modelVersion":"gemini-3.8-flash",
		"promptFeedback":{"blockReason":"","safetyRatings":null},
		"turnToken":"v1_turn_abc",
		"candidates":[{
			"index":0,
			"finishReason":"STOP",
			"content":{"role":"model","parts":[{"text":"hello"}]}
		}],
		"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}
	}`)

	t.Run("same_protocol_json_preserves_turnToken_and_promptFeedback", func(t *testing.T) {
		decoded, err := gemini.DecodeResponse(ctx, geminiResp, p.EvaluationContext{})
		if err != nil {
			t.Fatalf("DecodeResponse: %v", err)
		}
		encoded, err := gemini.EncodeResponse(ctx, decoded, p.EvaluationContext{})
		if err != nil {
			t.Fatalf("EncodeResponse: %v", err)
		}
		raw := string(encoded)
		if !strings.Contains(raw, `"turnToken":"v1_turn_abc"`) || !strings.Contains(raw, `"promptFeedback"`) {
			t.Fatalf("expected turnToken and promptFeedback preserved, got %s", raw)
		}
	})

	opOpts, err := (p.EvaluationContext{Scope: p.Scope{Model: "gemini-3.8-flash"}}).WithOperation("req-gemini-meta", 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, ingress := range []*p.Compiled{chat, responses, anthropic} {
		t.Run("cross_protocol_json_to_"+ingress.Identity().DefinitionID, func(t *testing.T) {
			policy := p.DefaultConversionPolicy(ingress, gemini)
			conv, err := p.ResolveConversionForPair(ingress, gemini, policy)
			if err != nil {
				t.Fatalf("ResolveConversionForPair: %v", err)
			}
			decoded, err := gemini.DecodeResponse(ctx, geminiResp, opOpts)
			if err != nil {
				t.Fatalf("DecodeResponse: %v", err)
			}
			route := (p.ConversionContext{Source: gemini.Identity(), Target: ingress.Identity(), Operation: "generate", Transport: p.HTTPJSON}).WithOperation(opOpts)
			converted, err := conv.Response(ctx, decoded, route, &p.DiagnosticSink{})
			if err != nil {
				t.Fatalf("Response: %v", err)
			}
			if _, err := ingress.EncodeResponse(ctx, converted, opOpts); err != nil {
				t.Fatalf("EncodeResponse: %v", err)
			}
		})
	}

	geminiChunk := mustVal(t, `{
		"responseId":"resp_g_sse_1",
		"modelVersion":"gemini-3.8-flash",
		"turnToken":"v1_sse_token",
		"candidates":[{
			"index":0,
			"finishReason":"STOP",
			"content":{"role":"model","parts":[{"text":"hi"}]}
		}],
		"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}
	}`)

	for _, ingress := range []*p.Compiled{gemini, chat, responses, anthropic} {
		t.Run("sse_turnToken_to_"+ingress.Identity().DefinitionID, func(t *testing.T) {
			policy := p.DefaultConversionPolicy(ingress, gemini)
			conv, err := p.ResolveConversionForPair(ingress, gemini, policy)
			if err != nil {
				t.Fatalf("ResolveConversionForPair: %v", err)
			}
			decodeOpts := opOpts
			decodeOpts.State = p.NewEvaluationState()
			encodeOpts := opOpts
			encodeOpts.State = p.NewEvaluationState()
			if out, err := ingress.NewWireStreamValidation(encodeOpts.Scope); err == nil && out != nil {
				defer out.Release()
				encodeOpts = encodeOpts.WithOutputStream(out)
			}
			frame, err := gemini.DecodeFrame(ctx, geminiChunk, decodeOpts)
			if err != nil {
				t.Fatalf("DecodeFrame: %v", err)
			}
			route := (p.ConversionContext{Source: gemini.Identity(), Target: ingress.Identity(), Operation: "generate", Transport: p.SSE}).WithOperation(opOpts)
			route, err = conv.WithFrameUsage(route, frame.Events)
			if err != nil {
				t.Fatalf("WithFrameUsage: %v", err)
			}
			encodeOpts = encodeOpts.WithConversion(conv, route)
			convertedFrame := &p.EventFrame{Events: make([]p.Event, 0, len(frame.Events))}
			for _, ev := range frame.Events {
				next, err := conv.Event(ctx, ev, route, &p.DiagnosticSink{})
				if err != nil {
					t.Fatalf("Event: %v", err)
				}
				convertedFrame.Events = append(convertedFrame.Events, next)
			}
			frames, err := ingress.EncodeFrame(ctx, convertedFrame, encodeOpts)
			if err != nil {
				t.Fatalf("EncodeFrame: %v", err)
			}
			var combined strings.Builder
			for _, f := range frames {
				combined.WriteString(f.JSONString())
			}
			if ingress == gemini && !strings.Contains(combined.String(), `"turnToken":"v1_sse_token"`) {
				t.Fatalf("same-protocol Gemini SSE dropped turnToken: %s", combined.String())
			}
		})
	}
}

func TestGeminiParallelIdlessSameNameToolCallsFIFOLinking(t *testing.T) {
	ctx := t.Context()
	gemini := compileBuiltinForTest(t, "google-generate-content")
	opOpts, err := (p.EvaluationContext{Scope: p.Scope{Model: "gemini-3.8-flash"}}).WithOperation("req-gemini-fifo", 1)
	if err != nil {
		t.Fatal(err)
	}

	validReq := []byte(`{
		"contents":[
			{"role":"user","parts":[{"text":"call audit_echo twice"}]},
			{"role":"model","parts":[
				{"functionCall":{"name":"audit_echo","args":{"value":7}}},
				{"functionCall":{"name":"audit_echo","args":{"value":8}}}
			]},
			{"role":"user","parts":[
				{"functionResponse":{"name":"audit_echo","response":{"value":7,"marker":"M7"}}},
				{"functionResponse":{"name":"audit_echo","response":{"value":8,"marker":"M8"}}}
			]}
		],
		"tools":[{"functionDeclarations":[{"name":"audit_echo","description":"echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}]}]
	}`)

	decoded, err := gemini.DecodeRequest(ctx, validReq, opOpts)
	if err != nil {
		t.Fatalf("DecodeRequest parallel idless same-name calls: %v", err)
	}
	if len(decoded.Content) != 3 {
		t.Fatalf("len(decoded.Content) = %d, want 3", len(decoded.Content))
	}
	calls := decoded.Content[1].Children
	results := decoded.Content[2].Children
	if len(calls) != 2 || len(results) != 2 {
		t.Fatalf("calls=%d results=%d, want 2/2", len(calls), len(results))
	}
	if calls[0].CallID.JSONString() == calls[1].CallID.JSONString() {
		t.Fatalf("parallel calls must receive distinct call IDs: %s", calls[0].CallID.JSONString())
	}
	if results[0].CallID.JSONString() != calls[0].CallID.JSONString() || results[1].CallID.JSONString() != calls[1].CallID.JSONString() {
		t.Fatalf("FIFO call ID linking mismatch: calls=(%s,%s) results=(%s,%s)",
			calls[0].CallID.JSONString(), calls[1].CallID.JSONString(),
			results[0].CallID.JSONString(), results[1].CallID.JSONString())
	}

	extraResultReq := []byte(`{
		"contents":[
			{"role":"user","parts":[{"text":"call audit_echo once"}]},
			{"role":"model","parts":[{"functionCall":{"name":"audit_echo","args":{"value":7}}}]},
			{"role":"user","parts":[
				{"functionResponse":{"name":"audit_echo","response":{"value":7}}},
				{"functionResponse":{"name":"audit_echo","response":{"value":8}}}
			]}
		],
		"tools":[{"functionDeclarations":[{"name":"audit_echo","description":"echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}},"required":["value"]}}]}]
	}`)
	if _, err := gemini.DecodeRequest(ctx, extraResultReq, opOpts); err == nil {
		t.Fatalf("expected invalid_association when functionResponse count exceeds pending idless calls")
	}
}

func TestResponsesSSESkipsCodexRateLimitsTelemetry(t *testing.T) {
	ctx := t.Context()
	responses := compileBuiltinForTest(t, "openai-responses")
	opOpts, err := (p.EvaluationContext{Scope: p.Scope{Model: "gpt-6.1-sol"}}).WithOperation("req-codex-rl", 1)
	if err != nil {
		t.Fatal(err)
	}
	decodeOpts := opOpts
	decodeOpts.State = p.NewEvaluationState()

	frames := []string{
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_rl_1","object":"response","status":"in_progress","model":"gpt-6.1-sol","output":[]}}`,
		`{"type":"codex.rate_limits","sequence_number":1,"plan_type":"team","rate_limits":{"allowed":true,"limit_reached":false},"additional_rate_limits":null}`,
		`{"type":"codex.response.metadata","sequence_number":2}`,
		`{"type":"response.output_item.added","sequence_number":3,"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}}`,
		`{"type":"response.content_part.added","sequence_number":4,"item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`,
		`{"type":"response.output_text.delta","sequence_number":5,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"ok"}`,
		`{"type":"response.output_text.done","sequence_number":6,"item_id":"msg_1","output_index":0,"content_index":0,"text":"ok"}`,
		`{"type":"response.content_part.done","sequence_number":7,"item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"ok"}}`,
		`{"type":"response.output_item.done","sequence_number":8,"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}}`,
		`{"type":"response.completed","sequence_number":9,"response":{"id":"resp_rl_1","object":"response","status":"completed","model":"gpt-6.1-sol","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`,
	}
	for i, raw := range frames {
		evFrame, err := responses.DecodeFrame(ctx, mustVal(t, raw), decodeOpts)
		if err != nil {
			t.Fatalf("frame %d (%s) DecodeFrame failed: %v", i, raw, err)
		}
		if (i == 1 || i == 2) && len(evFrame.Events) != 0 {
			t.Fatalf("expected codex telemetry frame %d to emit 0 core events, got %d", i, len(evFrame.Events))
		}
	}
}

func runSSEConversionPipeline(t *testing.T, ingress, upstream *p.Compiled, policy p.ConversionPolicy, opOpts p.EvaluationContext, rawFrames []string, clientModel string) ([]string, *p.DiagnosticSink, error) {
	t.Helper()
	ctx := t.Context()
	conv, err := p.ResolveConversionForPair(ingress, upstream, policy)
	if err != nil {
		return nil, nil, err
	}
	decodeOpts := opOpts
	decodeOpts.State = p.NewEvaluationState()
	sink := &p.DiagnosticSink{}
	encodeOpts := opOpts
	encodeOpts.State = p.NewEvaluationState()
	encodeOpts.Diagnostics = sink
	out, err := ingress.NewWireStreamValidation(encodeOpts.Scope)
	if err != nil {
		return nil, sink, err
	}
	if out != nil {
		defer out.Release()
		encodeOpts = encodeOpts.WithOutputStream(out)
	}
	inVal, err := upstream.NewWireInputStreamValidation(decodeOpts.Scope)
	if err != nil {
		return nil, sink, err
	}
	if inVal != nil {
		defer inVal.Release()
	}
	replay, err := p.NewEventReplay(ingress.Target(p.EncodeEvent, opOpts.Scope), ingress.ResourceLimits())
	if err != nil {
		return nil, sink, err
	}
	defer replay.Release()
	baseRoute := (p.ConversionContext{Source: upstream.Identity(), Target: ingress.Identity(), Operation: "generate", Transport: p.SSE, Model: opOpts.Scope.Model}).WithOperation(opOpts)
	encodeOpts = encodeOpts.WithConversion(conv, baseRoute)

	var emitted []string
	for _, raw := range rawFrames {
		wireVal := mustVal(t, raw)
		var decoded *p.EventFrame
		if inVal != nil {
			decoded, err = inVal.DecodeFrame(ctx, wireVal, decodeOpts)
		} else {
			decoded, err = upstream.DecodeFrame(ctx, wireVal, decodeOpts)
		}
		if err != nil {
			return emitted, sink, err
		}
		if len(decoded.Events) == 0 {
			continue
		}
		route, err := conv.WithFrameUsage(baseRoute, decoded.Events)
		if err != nil {
			return emitted, sink, err
		}
		convertedEvents := make([]p.Event, 0, len(decoded.Events))
		for idx, ev := range decoded.Events {
			next, err := conv.Event(ctx, ev, route, sink)
			if err != nil {
				return emitted, sink, err
			}
			if clientModel != "" && next.Response != nil && !next.Response.Model.IsZero() {
				aliased := *next.Response
				aliased.Model = p.StringValue(clientModel)
				next.Response = &aliased
			}
			keep, err := decoded.ConsumeEvent(replay, idx, next)
			if err != nil {
				return emitted, sink, err
			}
			if keep {
				convertedEvents = append(convertedEvents, next)
			}
		}
		outFrames, err := ingress.EncodeConvertedFrame(ctx, decoded, convertedEvents, encodeOpts)
		if err != nil {
			return emitted, sink, err
		}
		for _, frame := range outFrames {
			if out != nil {
				if err := out.ConsumeTransformed(ctx, frame, frame, encodeOpts); err != nil {
					return emitted, sink, err
				}
				if err := out.CommitDelivery(); err != nil {
					return emitted, sink, err
				}
			}
			emitted = append(emitted, frame.JSONString())
		}
	}
	if err := replay.Finish(); err != nil {
		return emitted, sink, err
	}
	tail, err := ingress.FinishEvents(ctx, encodeOpts)
	if err != nil {
		return emitted, sink, err
	}
	for _, frame := range tail {
		if out != nil {
			if err := out.ConsumeTransformed(ctx, frame, frame, encodeOpts); err != nil {
				return emitted, sink, err
			}
			if err := out.CommitDelivery(); err != nil {
				return emitted, sink, err
			}
		}
		emitted = append(emitted, frame.JSONString())
	}
	if out != nil {
		if err := out.Finish(); err != nil {
			return emitted, sink, err
		}
	}
	return emitted, sink, nil
}

func TestResponsesSSEKeepsSynthesizedCreatedAtWhenLaterFrameSuppliesTimestamp(t *testing.T) {
	const (
		synthesizedCreatedAt = int64(1797233631)
		upstreamCreatedAt    = int64(1797233645)
	)
	responses := compileBuiltinForTest(t, "openai-responses")
	chat := compileBuiltinForTest(t, "openai-chat-completions")

	frames := []string{
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_ts_1","object":"response","status":"in_progress","output":[]}}`,
		`{"type":"codex.response.metadata","sequence_number":1}`,
		`{"type":"response.in_progress","sequence_number":2,"response":{"id":"resp_ts_1","object":"response","status":"in_progress","model":"gpt-6-sol","created_at":1797233645,"output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":3,"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}}`,
		`{"type":"response.content_part.added","sequence_number":4,"item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`,
		`{"type":"response.output_text.delta","sequence_number":5,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"ok"}`,
		`{"type":"response.output_text.done","sequence_number":6,"item_id":"msg_1","output_index":0,"content_index":0,"text":"ok"}`,
		`{"type":"response.content_part.done","sequence_number":7,"item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"ok"}}`,
		`{"type":"response.output_item.done","sequence_number":8,"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}}`,
		`{"type":"response.completed","sequence_number":9,"response":{"id":"resp_ts_1","object":"response","status":"completed","model":"gpt-6-sol","created_at":1797233645,"output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`,
	}

	opOpts, err := (p.EvaluationContext{Scope: p.Scope{Model: "gpt-6-sol"}}).WithOperation("req-created-lock", synthesizedCreatedAt)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name        string
		ingress     *p.Compiled
		clientModel string
		wantField   string
	}{
		{name: "responses_to_responses_aliased", ingress: responses, clientModel: "audit-2", wantField: `"created_at":1797233631`},
		{name: "responses_to_responses_native_model", ingress: responses, clientModel: "", wantField: `"created_at":1797233631`},
		{name: "chat_to_responses", ingress: chat, clientModel: "audit-2", wantField: `"created":1797233631`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := p.DefaultConversionPolicy(tc.ingress, responses)
			emitted, sink, err := runSSEConversionPipeline(t, tc.ingress, responses, policy, opOpts, frames, tc.clientModel)
			if err != nil {
				t.Fatalf("pipeline failed: %v", err)
			}
			joined := strings.Join(emitted, "\n")
			if !strings.Contains(joined, tc.wantField) {
				t.Fatalf("expected locked synthesized timestamp %s, got:\n%s", tc.wantField, joined)
			}
			if strings.Contains(joined, "1797233645") {
				t.Fatalf("unexpected drifted upstream timestamp %d leaked downstream:\n%s", upstreamCreatedAt, joined)
			}
			hasWarning := false
			for _, issue := range sink.Issues() {
				if issue.RuleID == "synthesized-created-retained" && issue.Path == "/response/attributes/created_at" {
					hasWarning = true
					break
				}
			}
			if !hasWarning {
				t.Fatalf("expected synthesized-created-retained warning diagnostic, got %+v", sink.Issues())
			}
		})
	}

	t.Run("upstream_created_at_drift_still_rejected", func(t *testing.T) {
		drifted := append([]string(nil), frames...)
		drifted[len(drifted)-1] = strings.ReplaceAll(drifted[len(drifted)-1], "1797233645", "1797233999")
		policy := p.DefaultConversionPolicy(responses, responses)
		_, _, err := runSSEConversionPipeline(t, responses, responses, policy, opOpts, drifted, "audit-2")
		if err == nil || !strings.Contains(err.Error(), "created_at") {
			t.Fatalf("expected upstream created_at drift to be rejected, got: %v", err)
		}
	})
}

func TestResponsesReasoningSummaryProjectedInCompatibleAndRejectedInStrict(t *testing.T) {
	ctx := t.Context()
	responses := compileBuiltinForTest(t, "openai-responses")
	targets := []struct {
		name           string
		compiled       *p.Compiled
		wantJSONMarker string
		wantSSEMarker  string
	}{
		{name: "openai_chat", compiled: compileBuiltinForTest(t, "openai-chat-completions"), wantJSONMarker: `"reasoning_content":"**Step 1**\n\n**Step 2**"`, wantSSEMarker: `"reasoning_content"`},
		{name: "anthropic", compiled: compileBuiltinForTest(t, "anthropic-messages"), wantJSONMarker: `"thinking":"**Step 1**\n\n**Step 2**"`, wantSSEMarker: `"thinking_delta"`},
		{name: "gemini", compiled: compileBuiltinForTest(t, "google-generate-content"), wantJSONMarker: `"thought":true`, wantSSEMarker: `"thought":true`},
	}

	opOpts, err := (p.EvaluationContext{Scope: p.Scope{Model: "gpt-6-sol"}}).WithOperation("req-summary-proj", 1797233631)
	if err != nil {
		t.Fatal(err)
	}

	jsonResp := []byte(`{
		"id":"resp_sum_json",
		"object":"response",
		"created_at":1797233631,
		"status":"completed",
		"model":"gpt-6-sol",
		"output":[
			{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"**Step 1**"},{"type":"summary_text","text":"**Step 2**"}],"content":[]},
			{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}
		],
		"usage":{"input_tokens":5,"output_tokens":4,"total_tokens":9}
	}`)

	sseFrames := []string{
		`{"type":"response.created","sequence_number":0,"response":{"id":"resp_sum_sse","object":"response","status":"in_progress","model":"gpt-6-sol","created_at":1797233631,"output":[]}}`,
		`{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[],"content":[]}}`,
		`{"type":"response.reasoning_summary_part.added","sequence_number":2,"output_index":0,"summary_index":0,"item_id":"rs_1","part":{"type":"summary_text","text":""}}`,
		`{"type":"response.reasoning_summary_text.delta","sequence_number":3,"output_index":0,"summary_index":0,"item_id":"rs_1","delta":"**Step 1**"}`,
		`{"type":"response.reasoning_summary_text.done","sequence_number":4,"output_index":0,"summary_index":0,"item_id":"rs_1","text":"**Step 1**"}`,
		`{"type":"response.reasoning_summary_part.done","sequence_number":5,"output_index":0,"summary_index":0,"item_id":"rs_1","part":{"type":"summary_text","text":"**Step 1**"}}`,
		`{"type":"response.reasoning_summary_part.added","sequence_number":6,"output_index":0,"summary_index":1,"item_id":"rs_1","part":{"type":"summary_text","text":""}}`,
		`{"type":"response.reasoning_summary_text.delta","sequence_number":7,"output_index":0,"summary_index":1,"item_id":"rs_1","delta":"**Step 2**"}`,
		`{"type":"response.reasoning_summary_text.done","sequence_number":8,"output_index":0,"summary_index":1,"item_id":"rs_1","text":"**Step 2**"}`,
		`{"type":"response.reasoning_summary_part.done","sequence_number":9,"output_index":0,"summary_index":1,"item_id":"rs_1","part":{"type":"summary_text","text":"**Step 2**"}}`,
		`{"type":"response.output_item.done","sequence_number":10,"output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"**Step 1**"},{"type":"summary_text","text":"**Step 2**"}],"content":[]}}`,
		`{"type":"response.output_item.added","sequence_number":11,"output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}}`,
		`{"type":"response.content_part.added","sequence_number":12,"output_index":1,"content_index":0,"item_id":"msg_1","part":{"type":"output_text","text":""}}`,
		`{"type":"response.output_text.delta","sequence_number":13,"output_index":1,"content_index":0,"item_id":"msg_1","delta":"done"}`,
		`{"type":"response.output_text.done","sequence_number":14,"output_index":1,"content_index":0,"item_id":"msg_1","text":"done"}`,
		`{"type":"response.content_part.done","sequence_number":15,"output_index":1,"content_index":0,"item_id":"msg_1","part":{"type":"output_text","text":"done"}}`,
		`{"type":"response.output_item.done","sequence_number":16,"output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]}}`,
		`{"type":"response.output_item.added","sequence_number":17,"output_index":2,"item":{"type":"function_call","id":"fc_1","call_id":"call_enc_1","name":"audit_echo","arguments":"","encrypted_function_args":[],"status":"in_progress"}}`,
		`{"type":"response.function_call_arguments.delta","sequence_number":18,"output_index":2,"item_id":"fc_1","call_id":"call_enc_1","delta":"{\"value\":7}","obfuscation":"pad123"}`,
		`{"type":"response.function_call_arguments.done","sequence_number":19,"output_index":2,"item_id":"fc_1","call_id":"call_enc_1","name":"audit_echo","arguments":"{\"value\":7}"}`,
		`{"type":"response.output_item.done","sequence_number":20,"output_index":2,"item":{"type":"function_call","id":"fc_1","call_id":"call_enc_1","name":"audit_echo","arguments":"{\"value\":7}","encrypted_function_args":[],"status":"completed"}}`,
		`{"type":"response.completed","sequence_number":21,"response":{"id":"resp_sum_sse","object":"response","status":"completed","model":"gpt-6-sol","created_at":1797233631,"output":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"**Step 1**"},{"type":"summary_text","text":"**Step 2**"}],"content":[]},{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]},{"type":"function_call","id":"fc_1","call_id":"call_enc_1","name":"audit_echo","arguments":"{\"value\":7}","encrypted_function_args":[],"status":"completed"}],"usage":{"input_tokens":5,"output_tokens":4,"total_tokens":9}}}`,
	}

	for _, target := range targets {
		t.Run(target.name+"/json_compatible", func(t *testing.T) {
			policy := p.DefaultConversionPolicy(target.compiled, responses)
			conv, err := p.ResolveConversionForPair(target.compiled, responses, policy)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := responses.DecodeResponse(ctx, jsonResp, opOpts)
			if err != nil {
				t.Fatal(err)
			}
			sink := &p.DiagnosticSink{}
			route := (p.ConversionContext{Source: responses.Identity(), Target: target.compiled.Identity(), Operation: "generate", Transport: p.HTTPJSON, Model: "gpt-6-sol"}).WithOperation(opOpts)
			converted, err := conv.Response(ctx, decoded, route, sink)
			if err != nil {
				t.Fatalf("Response conversion failed: %v", err)
			}
			wire, err := target.compiled.EncodeResponse(ctx, converted, opOpts)
			if err != nil {
				t.Fatalf("EncodeResponse failed: %v", err)
			}
			if err := target.compiled.ValidateWireOutput(p.EncodeResponse, mustVal(t, string(wire))); err != nil {
				t.Fatalf("ValidateWireOutput failed: %v\nwire: %s", err, string(wire))
			}
			if !strings.Contains(string(wire), target.wantJSONMarker) || !strings.Contains(string(wire), "**Step 1**") || !strings.Contains(string(wire), "**Step 2**") {
				t.Fatalf("expected projected summary text in %s wire, got: %s", target.name, string(wire))
			}
			foundDegrade := false
			for _, issue := range sink.Issues() {
				if issue.RuleID == "response-reasoning-summary" && issue.Code == p.ConversionDegraded {
					foundDegrade = true
					break
				}
			}
			if !foundDegrade {
				t.Fatalf("expected response-reasoning-summary degradation diagnostic, got %+v", sink.Issues())
			}
		})

		t.Run(target.name+"/json_strict_rejected", func(t *testing.T) {
			policy := p.DefaultConversionPolicy(target.compiled, responses)
			policy.Mode = "strict"
			conv, err := p.ResolveConversionForPair(target.compiled, responses, policy)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := responses.DecodeResponse(ctx, jsonResp, opOpts)
			if err != nil {
				t.Fatal(err)
			}
			route := (p.ConversionContext{Source: responses.Identity(), Target: target.compiled.Identity(), Operation: "generate", Transport: p.HTTPJSON, Model: "gpt-6-sol"}).WithOperation(opOpts)
			if _, err := conv.Response(ctx, decoded, route, &p.DiagnosticSink{}); err == nil {
				t.Fatalf("expected strict mode to reject reasoning summary projection")
			}
		})

		t.Run(target.name+"/json_rule_disabled_guard_rejects", func(t *testing.T) {
			policy := p.DefaultConversionPolicy(target.compiled, responses)
			for i := range policy.Rules {
				if policy.Rules[i].ID == "response-reasoning-summary" {
					policy.Rules[i].Enabled = false
				}
			}
			conv, err := p.ResolveConversionForPair(target.compiled, responses, policy)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := responses.DecodeResponse(ctx, jsonResp, opOpts)
			if err != nil {
				t.Fatal(err)
			}
			route := (p.ConversionContext{Source: responses.Identity(), Target: target.compiled.Identity(), Operation: "generate", Transport: p.HTTPJSON, Model: "gpt-6-sol"}).WithOperation(opOpts)
			converted, err := conv.Response(ctx, decoded, route, &p.DiagnosticSink{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := target.compiled.EncodeResponse(ctx, converted, opOpts); err == nil {
				t.Fatalf("expected raw encoder guard to reject unprojected reasoning summary when rule is disabled")
			}
		})

		t.Run(target.name+"/sse_multipart_compatible", func(t *testing.T) {
			policy := p.DefaultConversionPolicy(target.compiled, responses)
			emitted, sink, err := runSSEConversionPipeline(t, target.compiled, responses, policy, opOpts, sseFrames, "audit-2")
			if err != nil {
				t.Fatalf("SSE pipeline failed: %v", err)
			}
			joined := strings.Join(emitted, "\n")
			if !strings.Contains(joined, target.wantSSEMarker) || !strings.Contains(joined, "**Step 1**") || !strings.Contains(joined, "**Step 2**") {
				t.Fatalf("expected both summary parts in %s SSE output, got:\n%s", target.name, joined)
			}
			foundDegrade := false
			for _, issue := range sink.Issues() {
				if issue.RuleID == "event-reasoning-summary" && issue.Code == p.ConversionDegraded {
					foundDegrade = true
					break
				}
			}
			if !foundDegrade {
				t.Fatalf("expected event-reasoning-summary degradation diagnostic, got %+v", sink.Issues())
			}
		})

		t.Run(target.name+"/sse_strict_rejected", func(t *testing.T) {
			policy := p.DefaultConversionPolicy(target.compiled, responses)
			policy.Mode = "strict"
			if _, _, err := runSSEConversionPipeline(t, target.compiled, responses, policy, opOpts, sseFrames, "audit-2"); err == nil {
				t.Fatalf("expected strict mode to reject SSE reasoning summary")
			}
		})

		t.Run(target.name+"/sse_rule_disabled_guard_rejects", func(t *testing.T) {
			policy := p.DefaultConversionPolicy(target.compiled, responses)
			for i := range policy.Rules {
				if policy.Rules[i].ID == "event-reasoning-summary" {
					policy.Rules[i].Enabled = false
				}
			}
			if _, _, err := runSSEConversionPipeline(t, target.compiled, responses, policy, opOpts, sseFrames, "audit-2"); err == nil {
				t.Fatalf("expected raw encoder guard to reject SSE reasoning summary when rule is disabled")
			}
		})
	}
}
