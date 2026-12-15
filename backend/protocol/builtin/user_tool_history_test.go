package builtin_test

import (
	"encoding/json"
	"testing"

	p "github.com/elysia-api/backend/protocol"
)

func convertRequestForTest(t *testing.T, ingress, upstream *p.Compiled, raw []byte, mode string, disableRuleID string) ([]byte, []p.ConversionIssue, error) {
	t.Helper()
	ctx := t.Context()
	policy := p.DefaultConversionPolicy(ingress, upstream)
	policy.Mode = mode
	if disableRuleID != "" {
		found := false
		for i := range policy.Rules {
			if policy.Rules[i].ID == disableRuleID && policy.Rules[i].Phase == p.ConversionRequest {
				policy.Rules[i].Enabled = false
				found = true
			}
		}
		if !found {
			t.Fatalf("default policy did not contain request rule %q", disableRuleID)
		}
	}
	conv, err := p.ResolveConversionForPair(ingress, upstream, policy)
	if err != nil {
		t.Fatalf("ResolveConversionForPair: %v", err)
	}
	options, err := (p.EvaluationContext{}).WithOperation("user-tool-history-test", 1)
	if err != nil {
		t.Fatalf("WithOperation: %v", err)
	}
	decoded, err := ingress.DecodeRequest(ctx, raw, options)
	if err != nil {
		t.Fatalf("DecodeRequest: %v", err)
	}
	sink := &p.DiagnosticSink{}
	route := (p.ConversionContext{
		Source:    ingress.Identity(),
		Target:    upstream.Identity(),
		Operation: "generate",
		Transport: p.HTTPJSON,
	}).WithOperation(options)
	converted, err := conv.Request(ctx, decoded, route, sink)
	if err != nil {
		return nil, sink.Issues(), err
	}
	encoded, err := upstream.EncodeRequest(ctx, converted, options)
	if err != nil {
		return nil, sink.Issues(), err
	}
	return encoded, sink.Issues(), nil
}

func convertTokenCountRequestForTest(t *testing.T, ingress, upstream *p.Compiled, raw []byte) ([]byte, error) {
	t.Helper()
	ctx := t.Context()
	countTarget, ok := upstream.TokenCountRequestProtocol("count_tokens")
	if !ok || countTarget == nil {
		t.Fatalf("%s has no count_tokens request codec", upstream.Identity().DefinitionID)
	}
	policy := p.DefaultConversionPolicy(ingress, countTarget)
	conv, err := p.ResolveConversionForPair(ingress, countTarget, policy)
	if err != nil {
		t.Fatalf("ResolveConversionForPair(count): %v", err)
	}
	options, err := (p.EvaluationContext{}).WithOperation("user-tool-history-count-test", 1)
	if err != nil {
		t.Fatalf("WithOperation: %v", err)
	}
	decoded, err := ingress.DecodeRequest(ctx, raw, options)
	if err != nil {
		t.Fatalf("DecodeRequest: %v", err)
	}
	sink := &p.DiagnosticSink{}
	route := (p.ConversionContext{
		Source:    ingress.Identity(),
		Target:    countTarget.Identity(),
		Operation: "count_tokens",
		Transport: p.HTTPJSON,
	}).WithOperation(options)
	converted, err := conv.Request(ctx, decoded, route, sink)
	if err != nil {
		return nil, err
	}
	return countTarget.EncodeRequest(ctx, converted, options)
}

func TestUserAndToolResultHistoryGrouping(t *testing.T) {
	chat := compileBuiltinForTest(t, "openai-chat-completions")
	responses := compileBuiltinForTest(t, "openai-responses")
	anthropic := compileBuiltinForTest(t, "anthropic-messages")
	gemini := compileBuiltinForTest(t, "google-generate-content")

	chatParallelTools := []byte(`{
		"model":"m",
		"max_completion_tokens":1024,
		"messages":[
			{"role":"user","content":"call twice"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_1","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":3}"}},
				{"id":"call_2","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":4}"}}
			]},
			{"role":"tool","tool_call_id":"call_1","content":"{\"value\":3}"},
			{"role":"tool","tool_call_id":"call_2","content":"{\"value\":4}"},
			{"role":"assistant","content":"got both"},
			{"role":"user","content":"done"}
		],
		"tools":[{"type":"function","function":{"name":"audit_echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}}}}}]
	}`)

	responsesParallelTools := []byte(`{
		"model":"m",
		"max_output_tokens":1024,
		"store":false,
		"input":[
			{"role":"user","content":"call twice"},
			{"type":"function_call","call_id":"call_1","name":"audit_echo","arguments":"{\"value\":3}"},
			{"type":"function_call","call_id":"call_2","name":"audit_echo","arguments":"{\"value\":4}"},
			{"type":"function_call_output","call_id":"call_1","output":"{\"value\":3}"},
			{"type":"function_call_output","call_id":"call_2","output":"{\"value\":4}"},
			{"role":"assistant","content":"got both"},
			{"role":"user","content":"done"}
		],
		"tools":[{"type":"function","name":"audit_echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}}}}]
	}`)

	t.Run("parallel_tool_results_grouped_for_anthropic", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			ingress *p.Compiled
			raw     []byte
		}{
			{"chat_to_anthropic", chat, chatParallelTools},
			{"responses_to_anthropic", responses, responsesParallelTools},
		} {
			t.Run(tc.name, func(t *testing.T) {
				encoded, issues, err := convertRequestForTest(t, tc.ingress, anthropic, tc.raw, "compatible", "")
				if err != nil {
					t.Fatalf("compatible conversion failed: %v", err)
				}
				if !hasIssueRule(issues, "tool-result-history") {
					t.Fatalf("expected tool-result-history diagnostic, got %+v", issues)
				}
				var wire struct {
					Messages []struct {
						Role    string `json:"role"`
						Content []struct {
							Type      string `json:"type"`
							ToolUseID string `json:"tool_use_id"`
						} `json:"content"`
					} `json:"messages"`
				}
				if err := json.Unmarshal(encoded, &wire); err != nil {
					t.Fatalf("unmarshal anthropic wire: %v", err)
				}
				if len(wire.Messages) != 5 {
					t.Fatalf("messages len = %d, want 5 (single grouped tool_result turn): %s", len(wire.Messages), string(encoded))
				}
				resultTurn := wire.Messages[2]
				if resultTurn.Role != "user" || len(resultTurn.Content) != 2 ||
					resultTurn.Content[0].Type != "tool_result" || resultTurn.Content[0].ToolUseID != "call_1" ||
					resultTurn.Content[1].Type != "tool_result" || resultTurn.Content[1].ToolUseID != "call_2" {
					t.Fatalf("unexpected tool_result turn: %+v", resultTurn)
				}

				if _, _, err := convertRequestForTest(t, tc.ingress, anthropic, tc.raw, "strict", ""); err == nil {
					t.Fatalf("expected strict mode to reject merging parallel tool_result roots")
				}
				if _, _, err := convertRequestForTest(t, tc.ingress, anthropic, tc.raw, "compatible", "tool-result-history"); err == nil {
					t.Fatalf("expected encode_request to reject ungrouped parallel tool_result roots when rule is disabled")
				}
			})
		}
	})

	t.Run("parallel_tool_results_grouped_for_gemini", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			ingress *p.Compiled
			raw     []byte
		}{
			{"chat_to_gemini", chat, chatParallelTools},
			{"responses_to_gemini", responses, responsesParallelTools},
		} {
			t.Run(tc.name, func(t *testing.T) {
				encoded, issues, err := convertRequestForTest(t, tc.ingress, gemini, tc.raw, "compatible", "")
				if err != nil {
					t.Fatalf("compatible conversion failed: %v", err)
				}
				if !hasIssueRule(issues, "tool-result-history") {
					t.Fatalf("expected tool-result-history diagnostic, got %+v", issues)
				}
				var wire struct {
					Contents []struct {
						Role  string `json:"role"`
						Parts []struct {
							FunctionResponse *struct {
								ID   string `json:"id"`
								Name string `json:"name"`
							} `json:"functionResponse"`
						} `json:"parts"`
					} `json:"contents"`
				}
				if err := json.Unmarshal(encoded, &wire); err != nil {
					t.Fatalf("unmarshal gemini wire: %v", err)
				}
				if len(wire.Contents) != 5 {
					t.Fatalf("contents len = %d, want 5 (single grouped functionResponse turn): %s", len(wire.Contents), string(encoded))
				}
				resultTurn := wire.Contents[2]
				if resultTurn.Role != "user" || len(resultTurn.Parts) != 2 ||
					resultTurn.Parts[0].FunctionResponse == nil || resultTurn.Parts[0].FunctionResponse.ID != "call_1" ||
					resultTurn.Parts[1].FunctionResponse == nil || resultTurn.Parts[1].FunctionResponse.ID != "call_2" {
					t.Fatalf("unexpected gemini functionResponse turn: %s", string(encoded))
				}

				if _, _, err := convertRequestForTest(t, tc.ingress, gemini, tc.raw, "strict", ""); err == nil {
					t.Fatalf("expected strict mode to reject merging parallel tool_result roots for gemini")
				}
				if _, _, err := convertRequestForTest(t, tc.ingress, gemini, tc.raw, "compatible", "tool-result-history"); err == nil {
					t.Fatalf("expected gemini encode_request to reject ungrouped parallel tool_result roots when rule is disabled")
				}
			})
		}
	})

	t.Run("tool_results_followed_by_user_message_merged_in_order", func(t *testing.T) {
		raw := []byte(`{
			"model":"m",
			"max_completion_tokens":1024,
			"messages":[
				{"role":"user","content":"call twice"},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":3}"}},
					{"id":"call_2","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":4}"}}
				]},
				{"role":"tool","tool_call_id":"call_1","content":"{\"value\":3}"},
				{"role":"tool","tool_call_id":"call_2","content":"{\"value\":4}"},
				{"role":"user","content":"summarize both"}
			],
			"tools":[{"type":"function","function":{"name":"audit_echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}}}}}]
		}`)
		encoded, _, err := convertRequestForTest(t, chat, anthropic, raw, "compatible", "")
		if err != nil {
			t.Fatalf("conversion failed: %v", err)
		}
		var wire struct {
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type      string `json:"type"`
					ToolUseID string `json:"tool_use_id"`
					Text      string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatalf("unmarshal anthropic wire: %v", err)
		}
		if len(wire.Messages) != 3 {
			t.Fatalf("messages len = %d, want 3: %s", len(wire.Messages), string(encoded))
		}
		turn := wire.Messages[2]
		if turn.Role != "user" || len(turn.Content) != 3 ||
			turn.Content[0].Type != "tool_result" || turn.Content[1].Type != "tool_result" ||
			turn.Content[2].Type != "text" || turn.Content[2].Text != "summarize both" {
			t.Fatalf("unexpected merged user/tool_result turn: %+v", turn)
		}
	})

	t.Run("adjacent_user_messages_grouped_cross_wire_and_preserved_same_wire", func(t *testing.T) {
		chatAdjacentUsers := []byte(`{
			"model":"m",
			"max_completion_tokens":512,
			"messages":[
				{"role":"user","content":"part 1"},
				{"role":"user","content":"part 2"}
			]
		}`)
		encoded, issues, err := convertRequestForTest(t, chat, anthropic, chatAdjacentUsers, "compatible", "")
		if err != nil {
			t.Fatalf("chat -> anthropic adjacent users failed: %v", err)
		}
		if !hasIssueRule(issues, "tool-result-history") {
			t.Fatalf("expected tool-result-history diagnostic, got %+v", issues)
		}
		var crossWire struct {
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(encoded, &crossWire); err != nil {
			t.Fatalf("unmarshal cross-wire: %v", err)
		}
		if len(crossWire.Messages) != 1 || len(crossWire.Messages[0].Content) != 2 {
			t.Fatalf("expected adjacent cross-wire user messages to merge into 1 message, got %s", string(encoded))
		}

		anthropicAdjacentUsers := []byte(`{
			"model":"m",
			"max_tokens":512,
			"messages":[
				{"role":"user","content":[{"type":"text","text":"part 1"}]},
				{"role":"user","content":[{"type":"text","text":"part 2"}]}
			]
		}`)
		sameEncoded, sameIssues, err := convertRequestForTest(t, anthropic, anthropic, anthropicAdjacentUsers, "compatible", "")
		if err != nil {
			t.Fatalf("anthropic -> anthropic adjacent users failed: %v", err)
		}
		if hasIssueRule(sameIssues, "tool-result-history") {
			t.Fatalf("same-wire anthropic adjacent users should not trigger tool-result-history: %+v", sameIssues)
		}
		var sameWire struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(sameEncoded, &sameWire); err != nil {
			t.Fatalf("unmarshal same-wire: %v", err)
		}
		if len(sameWire.Messages) != 2 {
			t.Fatalf("same-wire anthropic adjacent users should remain 2 messages, got %s", string(sameEncoded))
		}
	})

	t.Run("single_tool_result_preserves_one_to_one_boundary_in_strict_mode", func(t *testing.T) {
		chatSingleTool := []byte(`{
			"model":"m",
			"max_completion_tokens":512,
			"messages":[
				{"role":"user","content":"call once"},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":3}"}}
				]},
				{"role":"tool","tool_call_id":"call_1","content":"{\"value\":3}"},
				{"role":"assistant","content":"got it"},
				{"role":"user","content":"thanks"}
			],
			"tools":[{"type":"function","function":{"name":"audit_echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}}}}}]
		}`)
		// Anthropic accepts string tool results losslessly in strict mode;
		// verify single tool_result triggers no tool-result-history boundary degradation.
		if _, issues, err := convertRequestForTest(t, chat, anthropic, chatSingleTool, "strict", ""); err != nil {
			t.Fatalf("single tool_result strict chat -> anthropic failed: %v (issues=%+v)", err, issues)
		}
		if _, issues, err := convertRequestForTest(t, chat, gemini, chatSingleTool, "compatible", ""); err != nil {
			t.Fatalf("single tool_result compatible chat -> gemini failed: %v", err)
		} else if hasIssueRule(issues, "tool-result-history") {
			t.Fatalf("single tool_result should not trigger tool-result-history for gemini: %+v", issues)
		}
	})

	t.Run("count_tokens_groups_parallel_tool_results", func(t *testing.T) {
		chatCountParallelTools := []byte(`{
			"model":"m",
			"messages":[
				{"role":"user","content":"call twice"},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":3}"}},
					{"id":"call_2","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":4}"}}
				]},
				{"role":"tool","tool_call_id":"call_1","content":"{\"value\":3}"},
				{"role":"tool","tool_call_id":"call_2","content":"{\"value\":4}"},
				{"role":"assistant","content":"got both"},
				{"role":"user","content":"done"}
			],
			"tools":[{"type":"function","function":{"name":"audit_echo","parameters":{"type":"object","properties":{"value":{"type":"integer"}}}}}]
		}`)
		encoded, err := convertTokenCountRequestForTest(t, chat, anthropic, chatCountParallelTools)
		if err != nil {
			t.Fatalf("count_tokens chat -> anthropic failed: %v", err)
		}
		var wire struct {
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type      string `json:"type"`
					ToolUseID string `json:"tool_use_id"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatalf("unmarshal anthropic count_tokens: %v", err)
		}
		if len(wire.Messages) != 5 || len(wire.Messages[2].Content) != 2 {
			t.Fatalf("expected count_tokens parallel tool_result turn to group into 5 messages with 2 blocks, got %s", string(encoded))
		}

		gemEncoded, err := convertTokenCountRequestForTest(t, chat, gemini, chatCountParallelTools)
		if err != nil {
			t.Fatalf("count_tokens chat -> gemini failed: %v", err)
		}
		var gemWire struct {
			GenerateContentRequest struct {
				Contents []struct {
					Role  string            `json:"role"`
					Parts []json.RawMessage `json:"parts"`
				} `json:"contents"`
			} `json:"generateContentRequest"`
		}
		if err := json.Unmarshal(gemEncoded, &gemWire); err != nil {
			t.Fatalf("unmarshal gemini count_tokens: %v", err)
		}
		if len(gemWire.GenerateContentRequest.Contents) != 5 || len(gemWire.GenerateContentRequest.Contents[2].Parts) != 2 {
			t.Fatalf("expected gemini count_tokens parallel tool_result turn to group into 5 contents with 2 parts, got %s", string(gemEncoded))
		}
	})
}
