package builtin_test

import (
	"context"
	"strings"
	"testing"

	p "github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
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

// The same-protocol fast path is granted by a codec generated for the exact
// package, never by the protocol's ID: a runtime-specialized codec shares the
// kernel but cannot vouch for the package's default rules.
func TestSameProtocolFastPathFollowsCodecPassthrough(t *testing.T) {
	oai := compileBuiltinForTest(t, "openai-chat-completions")
	if !oai.NativePassthrough() {
		t.Fatal("a generated codec must vouch for its package")
	}

	pkgs, err := builtin.Packages()
	if err != nil {
		t.Fatal(err)
	}
	var clone []byte
	for _, raw := range pkgs {
		if head := raw.JSONString()[:80]; strings.Contains(head, `"openai-chat-completions"`) {
			clone = []byte(strings.ReplaceAll(raw.JSONString(), "openai-chat-completions", "custom-chat-clone"))
		}
	}
	if len(clone) == 0 {
		t.Fatal("openai-chat-completions package missing")
	}
	// A different limit set keeps the process-wide compilation cache from
	// handing back the first graph when the clone is compiled a second time.
	odd := p.DefaultLimits()
	odd.BufferBytes++
	runtimeCompiler, err := p.NewCompiler(odd, nil)
	if err != nil {
		t.Fatal(err)
	}
	runtimeClone, issues := runtimeCompiler.CompilePackage(clone)
	if err := p.IssuesError(issues); err != nil {
		t.Fatal(err)
	}
	if runtimeClone.NativePassthrough() {
		t.Fatal("a codec specialized at runtime must not vouch for default rules")
	}

	// What a generator emits for the clone: the kernel plus the voucher, under
	// any protocol ID.
	p.RegisterNativeCodec(&p.NativeProtocolCodec{
		PackageHash:             runtimeClone.Hash(),
		ProtocolID:              "custom-chat-clone",
		ContinuationMarker:      "elysia_continuation",
		SameProtocolPassthrough: true,
		DecodeRequest: func(ctx context.Context, compiled *p.Compiled, input p.Value, options p.EvaluationContext) (*p.Request, bool, error) {
			return p.NativeDecodeOpenAIChatRequest(ctx, compiled, input, options, p.NativeRequestCodecConfig{ProtocolID: "custom-chat-clone"})
		},
	})
	compiler, err := p.NewCompiler(p.DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	generatedClone, issues := compiler.CompilePackage(clone)
	if err := p.IssuesError(issues); err != nil {
		t.Fatal(err)
	}
	if generatedClone.Hash() != runtimeClone.Hash() || !generatedClone.NativePassthrough() {
		t.Fatal("the clone's generated codec must vouch for it")
	}

	tests := []struct {
		name     string
		pkg      *p.Compiled
		pair     bool
		fastPath bool
	}{
		{name: "builtin package without the pair", pkg: oai},
		{name: "runtime-specialized clone", pkg: runtimeClone, pair: true},
		{name: "clone with a generated codec", pkg: generatedClone, pair: true, fastPath: true},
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
