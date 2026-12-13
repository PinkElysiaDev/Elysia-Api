package protocol

import (
	"errors"
	"strings"
	"testing"
)

// 包声明的三个限额在恰好达到时通过、少一个单位时以精确的观测值拒绝；
// 包级的字节限额经 DecodeRequest 解码时以 mapping_input 域报告。
func TestProtocolResourceLimitBoundaries(t *testing.T) {
	// 92 字节、22 个 JSON 记号（含键名与闭括号）、最深 5 层。
	const raw = `{"m":"x","h":[{"kind":"message","speaker":"user","parts":[{"kind":"text","payload":"hi"}]}]}`
	value, err := ParseValue([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		limits Limits
		want   *ResourceLimitError
	}{
		{"bytes at the limit", Limits{BufferBytes: 92, Nodes: 100, Depth: 10}, nil},
		{"bytes one under", Limits{BufferBytes: 91, Nodes: 100, Depth: 10}, &ResourceLimitError{Domain: "wire", Metric: "bytes", Limit: 91, Observed: 92, Path: "/"}},
		{"nodes at the limit", Limits{BufferBytes: 100, Nodes: 22, Depth: 10}, nil},
		{"nodes one under", Limits{BufferBytes: 100, Nodes: 21, Depth: 10}, &ResourceLimitError{Domain: "wire", Metric: "nodes", Limit: 21, Observed: 22, Path: "/"}},
		{"depth at the limit", Limits{BufferBytes: 100, Nodes: 100, Depth: 5}, nil},
		{"depth one under", Limits{BufferBytes: 100, Nodes: 100, Depth: 4}, &ResourceLimitError{Domain: "wire", Metric: "depth", Limit: 4, Observed: 5, Path: "/"}},
	} {
		err := checkValueLimits(value, test.limits)
		var failure *ResourceLimitError
		if errors.As(err, &failure) != (test.want != nil) || test.want != nil && *failure != *test.want {
			t.Fatalf("%s: got %v (%+v), want %v", test.name, err, failure, test.want)
		}
	}

	for _, test := range []struct {
		name   string
		bytes  int
		wantOK bool
	}{
		{"at the limit", 92, true},
		{"one under", 91, false},
	} {
		definition := testDefinition("limits", "m", "h", "f", "r")
		limits := DefaultLimits()
		limits.BufferBytes, limits.Nodes, limits.Depth = test.bytes, 100, 10
		definition.Mapping.Limits = &limits
		_, err := compileTestDefinition(t, definition).DecodeRequest(t.Context(), []byte(raw), EvaluationContext{})
		var failure *ResourceLimitError
		if test.wantOK {
			if err != nil {
				t.Fatalf("DecodeRequest under the limit: %v", err)
			}
			continue
		}
		if want := (ResourceLimitError{Domain: "mapping_input", Metric: "bytes", Limit: 91, Observed: 92, Path: "/"}); !errors.As(err, &failure) || *failure != want {
			t.Fatalf("DecodeRequest one byte under: %v (%+v), want %v", err, failure, &want)
		}
	}
}

// 协议包源码有自己的节点预算：120,000 个记号的包按默认限额可以解析，超过
// 250,000 仍以精确的观测值拒绝；显式传入限额的调用方按自己的限额。
func TestPackageSourceNodeBudget(t *testing.T) {
	own := DefaultLimits()
	own.BufferBytes++
	for _, test := range []struct {
		name   string
		ones   int
		limits Limits
		want   *ResourceLimitError
	}{
		{"between the runtime and package budgets", 120000, DefaultLimits(), nil},
		{"over the package budget", 250000, DefaultLimits(), &ResourceLimitError{Domain: "wire", Metric: "nodes", Limit: PackageSourceMaxNodes, Observed: PackageSourceMaxNodes + 1, Path: "/"}},
		{"caller's own limits", 120000, own, &ResourceLimitError{Domain: "wire", Metric: "nodes", Limit: 100000, Observed: 100001, Path: "/"}},
	} {
		pad := strings.Repeat("1,", test.ones-1) + "1"
		jsource := `{"schemaVersion":5,"spec":{"id":"budget","pad":[` + pad + `]},"mapping":{}}`
		_, err := decodeProtocolPackage([]byte(jsource), test.limits)
		var failure *ResourceLimitError
		if errors.As(err, &failure) != (test.want != nil) || test.want != nil && *failure != *test.want {
			t.Fatalf("%s: decodeProtocolPackage got %v (%+v), want %v", test.name, err, failure, test.want)
		}
		spec, specErr := ParseValueText(`{"id":"budget","pad":[` + pad + `]}`)
		if specErr != nil {
			t.Fatal(specErr)
		}
		mapping, _ := ParseValueText(`{}`)
		err = checkProtocolSourceLimits(spec, mapping, test.limits)
		if errors.As(err, &failure) != (test.want != nil) || test.want != nil && *failure != *test.want {
			t.Fatalf("%s: checkProtocolSourceLimits got %v (%+v), want %v", test.name, err, failure, test.want)
		}
	}
}

// measureExactJSONTokens returns the exact (nodes, maxDepth) observed by valueTokenMeter.
func measureExactJSONTokens(t *testing.T, raw string) (int, int) {
	t.Helper()
	meter := valueTokenMeter{limits: Limits{BufferBytes: len(raw) + 16, Nodes: 1_000_000, Depth: 1_000}, domain: "wire"}
	if err := meter.scan(raw); err != nil {
		t.Fatalf("meter.scan failed: %v", err)
	}
	return meter.nodes, meter.maxDepth
}

func compilePresetWithLimits(t *testing.T, base map[string]*Compiled, folder string, limits Limits) *Compiled {
	t.Helper()
	compiled, ok := base[folder]
	if !ok {
		raw, err := embeddedPresetPackage(folder)
		if err != nil {
			t.Fatalf("embeddedPresetPackage(%s): %v", folder, err)
		}
		compiler, err := NewCompiler(DefaultLimits(), nil)
		if err != nil {
			t.Fatalf("NewCompiler: %v", err)
		}
		var issues []ConversionIssue
		compiled, issues = compiler.CompilePackage(raw.Bytes())
		if err := IssuesError(issues); err != nil {
			t.Fatalf("CompilePackage(%s): %v", folder, err)
		}
		base[folder] = compiled
	}
	clone := *compiled
	clone.limits = limits
	return &clone
}

func TestNativeMeteringMatchesValueTokenMeter(t *testing.T) {
	ctx := t.Context()
	presetCache := map[string]*Compiled{}

	t.Run("wire_scan_value_strict_matches_valueTokenMeter", func(t *testing.T) {
		samples := []string{
			`{"a":1,"b":{},"c":[],"d":[{"e":[1,2,3]}]}`,
			`{"m":"x","h":[{"kind":"message","speaker":"user","parts":[{"kind":"text","payload":"hi"}]}]}`,
		}
		for _, raw := range samples {
			wantNodes, wantDepth := measureExactJSONTokens(t, raw)
			nodes := 0
			end, ok := nativeScanValueStrict(raw, 0, 0, Limits{Nodes: wantNodes, Depth: wantDepth}, &nodes)
			if !ok || end != len(raw) || nodes != wantNodes {
				t.Fatalf("exact limit (%d nodes, %d depth) failed: ok=%v end=%d nodes=%d", wantNodes, wantDepth, ok, end, nodes)
			}
			nodes = 0
			if _, ok := nativeScanValueStrict(raw, 0, 0, Limits{Nodes: wantNodes - 1, Depth: wantDepth}, &nodes); ok {
				t.Fatalf("expected nodes-1 (%d) rejection for %s", wantNodes-1, raw)
			}
			nodes = 0
			if _, ok := nativeScanValueStrict(raw, 0, 0, Limits{Nodes: wantNodes, Depth: wantDepth - 1}, &nodes); ok {
				t.Fatalf("expected depth-1 (%d) rejection for %s", wantDepth-1, raw)
			}
		}
	})

	type codecCase struct {
		name   string
		folder string
		raw    string
		call   func(c *Compiled, v Value) (bool, error)
	}
	cases := []codecCase{
		{
			name:   "openai_chat_request_stream_options_and_tools",
			folder: "openai-chat",
			raw:    `{"model":"gpt-4o","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}]}`,
			call: func(c *Compiled, v Value) (bool, error) {
				_, handled, err := NativeDecodeOpenAIChatRequest(ctx, c, v, EvaluationContext{}, NativeRequestCodecConfig{ProtocolID: "openai-chat-completions"})
				return handled, err
			},
		},
		{
			name:   "openai_chat_response",
			folder: "openai-chat",
			raw:    `{"id":"c1","object":"chat.completion","created":1,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
			call: func(c *Compiled, v Value) (bool, error) {
				_, handled, err := NativeDecodeOpenAIChatResponse(ctx, c, v, EvaluationContext{}, NativeResponseCodecConfig{ProtocolID: "openai-chat-completions"})
				return handled, err
			},
		},
		{
			name:   "anthropic_request_with_image_source",
			folder: "anthropic",
			raw:    `{"model":"claude-3-5-sonnet-20241022","max_tokens":64,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`,
			call: func(c *Compiled, v Value) (bool, error) {
				_, handled, err := NativeDecodeAnthropicRequest(ctx, c, v, EvaluationContext{}, NativeRequestCodecConfig{ProtocolID: "anthropic-messages", RequiresMaxTokens: true})
				return handled, err
			},
		},
		{
			name:   "anthropic_response",
			folder: "anthropic",
			raw:    `{"id":"m1","type":"message","role":"assistant","model":"claude-3-5-sonnet-20241022","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":5}}`,
			call: func(c *Compiled, v Value) (bool, error) {
				_, handled, err := NativeDecodeAnthropicResponse(ctx, c, v, EvaluationContext{}, NativeResponseCodecConfig{ProtocolID: "anthropic-messages"})
				return handled, err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantNodes, wantDepth := measureExactJSONTokens(t, tc.raw)
			v, err := ParseValueText(tc.raw)
			if err != nil {
				t.Fatal(err)
			}

			baseLimits := DefaultLimits()
			baseLimits.BufferBytes = max(baseLimits.BufferBytes, len(tc.raw)+64)

			// At exact limit: native codec handles cleanly.
			exact := baseLimits
			exact.Nodes, exact.Depth = wantNodes, wantDepth
			cExact := compilePresetWithLimits(t, presetCache, tc.folder, exact)
			if handled, err := tc.call(cExact, v); err != nil || !handled {
				t.Fatalf("at exact limit (nodes=%d, depth=%d): handled=%v err=%v, want true/nil", wantNodes, wantDepth, handled, err)
			}

			// Nodes one under: native codec must decline so VM reports exact ResourceLimitError.
			underNodes := baseLimits
			underNodes.Nodes, underNodes.Depth = wantNodes-1, wantDepth
			cUnderNodes := compilePresetWithLimits(t, presetCache, tc.folder, underNodes)
			if handled, err := tc.call(cUnderNodes, v); err != nil || handled {
				t.Fatalf("at nodes-1 (%d): handled=%v err=%v, want false/nil", wantNodes-1, handled, err)
			}

			// Depth one under: native codec must decline so VM reports exact ResourceLimitError.
			underDepth := baseLimits
			underDepth.Nodes, underDepth.Depth = wantNodes, wantDepth-1
			cUnderDepth := compilePresetWithLimits(t, presetCache, tc.folder, underDepth)
			if handled, err := tc.call(cUnderDepth, v); err != nil || handled {
				t.Fatalf("at depth-1 (%d): handled=%v err=%v, want false/nil", wantDepth-1, handled, err)
			}
		})
	}

	t.Run("stream_false_splice_checks_injected_nodes_limit", func(t *testing.T) {
		raw := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
		origNodes, origDepth := measureExactJSONTokens(t, raw)
		v, err := ParseValueText(raw)
		if err != nil {
			t.Fatal(err)
		}

		// Limits allow original request, plus 1 (still 1 short of injectedStreamNodes=2).
		tight := DefaultLimits()
		tight.Nodes = origNodes + injectedStreamNodes - 1
		tight.Depth = origDepth
		cTight := compilePresetWithLimits(t, presetCache, "openai-chat", tight)
		req, handled, err := NativeDecodeOpenAIChatRequest(ctx, cTight, v, EvaluationContext{}, NativeRequestCodecConfig{ProtocolID: "openai-chat-completions"})
		if err != nil || !handled {
			t.Fatalf("decode exact: handled=%v err=%v", handled, err)
		}
		if req.Parameters == nil {
			req.Parameters = Object{}
		}
		req.Parameters["stream"] = Value{raw: "false"}
		if _, _, canSplice := nativeCanSpliceRequestWithStreamFalse(req, cTight, cTight.wireLimits(ctx, EncodeRequest), EvaluationContext{}); canSplice {
			t.Fatalf("expected stream=false splice to decline when origNodes(%d)+%d > limits.Nodes(%d)", origNodes, injectedStreamNodes, tight.Nodes)
		}

		// With +injectedStreamNodes headroom, splice succeeds.
		roomy := tight
		roomy.Nodes = origNodes + injectedStreamNodes
		cRoomy := compilePresetWithLimits(t, presetCache, "openai-chat", roomy)
		req2, handled, err := NativeDecodeOpenAIChatRequest(ctx, cRoomy, v, EvaluationContext{}, NativeRequestCodecConfig{ProtocolID: "openai-chat-completions"})
		if err != nil || !handled {
			t.Fatalf("decode roomy: handled=%v err=%v", handled, err)
		}
		if req2.Parameters == nil {
			req2.Parameters = Object{}
		}
		req2.Parameters["stream"] = Value{raw: "false"}
		if _, _, canSplice := nativeCanSpliceRequestWithStreamFalse(req2, cRoomy, cRoomy.wireLimits(ctx, EncodeRequest), EvaluationContext{}); !canSplice {
			t.Fatalf("expected stream=false splice to succeed at exact node budget %d", roomy.Nodes)
		}
	})
}
