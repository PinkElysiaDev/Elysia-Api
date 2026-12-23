package builtin_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	p "github.com/elysia-api/backend/protocol"
)

const (
	testModeCompatible = "compatible"
	testModeStrict     = "strict"
	opGenerate         = "generate"
	opCountTokens      = "count_tokens"

	ruleToolResults         = "tool-results"
	ruleToolChoiceValidated = "tool-choice-validated"

	reasonInvalidThinkingLevel      = "invalid thinking level"
	reasonInvalidToolConfig         = "toolConfig must be an object"
	reasonInvalidFunctionConfig     = "functionCallingConfig must be an object"
	reasonInvalidAllowedNames       = "allowedFunctionNames must be an array of strings"
	reasonInvalidFunctionCalling    = "invalid function calling mode"
	reasonConflictingParameterForms = "parameters and parametersJsonSchema cannot coexist"

	testProviderGoogle   = "google"
	testAccountID        = "test-account"
	testModelGemini25    = "gemini-2.5-pro"
	testModelGPT5        = "gpt-5"
	testModelClaudeOpus4 = "claude-opus-4-6"

	testOperationID = "user-tool-history-test"
	testStartedAt   = 1
)

type requestConversionTestOptions struct {
	mode          string
	disableRuleID string
	scope         p.Scope
	model         string
	operationName string
}

func compactJSONForTest(t *testing.T, payloadJSON []byte) string {
	t.Helper()
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, payloadJSON); err != nil {
		t.Fatalf("compact JSON %q: %v", string(payloadJSON), err)
	}
	return compacted.String()
}

func convertRequestForTest(t *testing.T, ingress, upstream *p.Compiled, requestJSON []byte, mode string, disableRuleID string) ([]byte, []p.ConversionIssue, error) {
	t.Helper()
	return convertRequestWithOptionsForTest(t, ingress, upstream, requestJSON, requestConversionTestOptions{
		mode:          mode,
		disableRuleID: disableRuleID,
	})
}

func convertRequestWithOptionsForTest(t *testing.T, ingress, upstream *p.Compiled, requestJSON []byte, opts requestConversionTestOptions) ([]byte, []p.ConversionIssue, error) {
	t.Helper()
	ctx := t.Context()
	operationName := opts.operationName
	if operationName == "" {
		operationName = opGenerate
	}
	target := upstream
	if operationName == opCountTokens {
		countTarget, ok := upstream.TokenCountRequestProtocol(opCountTokens)
		if !ok || countTarget == nil {
			t.Fatalf("%s has no %s request codec", upstream.Identity().DefinitionID, opCountTokens)
		}
		target = countTarget
	}
	policy := p.DefaultConversionPolicy(ingress, target)
	if opts.mode != "" {
		policy.Mode = opts.mode
	}
	if opts.disableRuleID != "" {
		isFound := false
		for i := range policy.Rules {
			if policy.Rules[i].ID == opts.disableRuleID && policy.Rules[i].Phase == p.ConversionRequest {
				policy.Rules[i].Enabled = false
				isFound = true
			}
		}
		if !isFound {
			t.Fatalf("default policy did not contain request rule %q", opts.disableRuleID)
		}
	}
	conv, err := p.ResolveConversionForPair(ingress, target, policy)
	if err != nil {
		t.Fatalf("ResolveConversionForPair(%s): %v", operationName, err)
	}
	scope := opts.scope
	if opts.model != "" && scope.Model == "" {
		scope.Model = opts.model
	}
	evalOptions, err := (p.EvaluationContext{Scope: scope}).WithOperation(testOperationID, testStartedAt)
	if err != nil {
		t.Fatalf("WithOperation: %v", err)
	}
	decoded, err := ingress.DecodeRequest(ctx, requestJSON, evalOptions)
	if err != nil {
		t.Fatalf("DecodeRequest: %v", err)
	}
	if opts.model != "" {
		decoded.Model = p.StringValue(opts.model)
	}
	sink := &p.DiagnosticSink{}
	route := (p.ConversionContext{
		Source:    ingress.Identity(),
		Target:    target.Identity(),
		Model:     opts.model,
		Operation: operationName,
		Transport: p.HTTPJSON,
	}).WithOperation(evalOptions)
	converted, err := conv.Request(ctx, decoded, route, sink)
	if err != nil {
		return nil, sink.Issues(), err
	}
	encoded, err := target.EncodeRequest(ctx, converted, evalOptions)
	if err != nil {
		return nil, sink.Issues(), err
	}
	return encoded, sink.Issues(), nil
}

func convertTokenCountRequestForTest(t *testing.T, ingress, upstream *p.Compiled, requestJSON []byte) ([]byte, error) {
	t.Helper()
	encoded, _, err := convertRequestWithOptionsForTest(t, ingress, upstream, requestJSON, requestConversionTestOptions{
		operationName: opCountTokens,
	})
	return encoded, err
}

func buildGeminiFunctionResponseRequest(responseJSON string) []byte {
	return []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "call"}]},
			{"role": "model", "parts": [{"functionCall": {"id": "c1", "name": "f", "args": {}}}]},
			{"role": "user", "parts": [{"functionResponse": {"id": "c1", "name": "f", "response": ` + responseJSON + `}}]}
		],
		"tools": [{"functionDeclarations": [{"name": "f", "parameters": {"type": "object", "properties": {}}}]}]
	}`)
}

func decodeGeminiFunctionResponseJSON(t *testing.T, encodedJSON []byte, contentIndex, partIndex int) json.RawMessage {
	t.Helper()
	var wire struct {
		Contents []struct {
			Parts []struct {
				FunctionResponse *struct {
					Response json.RawMessage `json:"response"`
				} `json:"functionResponse"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(encodedJSON, &wire); err != nil {
		t.Fatalf("unmarshal gemini wire: %v", err)
	}
	if contentIndex < 0 || contentIndex >= len(wire.Contents) {
		t.Fatalf("gemini contents index %d out of bounds (len=%d): %s", contentIndex, len(wire.Contents), string(encodedJSON))
	}
	parts := wire.Contents[contentIndex].Parts
	if partIndex < 0 || partIndex >= len(parts) || parts[partIndex].FunctionResponse == nil {
		t.Fatalf("gemini functionResponse missing at contents[%d].parts[%d]: %s", contentIndex, partIndex, string(encodedJSON))
	}
	return parts[partIndex].FunctionResponse.Response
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

func TestGeminiToolResultPayloadsAndStatusPreservation(t *testing.T) {
	gemini := compileBuiltinForTest(t, p.PresetGeminiID)
	chat := compileBuiltinForTest(t, p.PresetChatCompletionsID)
	anthropic := compileBuiltinForTest(t, p.PresetAnthropicID)

	geminiScope := p.Scope{Provider: testProviderGoogle, Account: testAccountID, Model: testModelGemini25}
	multiToolResultRequest := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "inspect workspace"}]},
			{"role": "model", "parts": [
				{"thoughtSignature": "sig-bash-1", "functionCall": {"id": "call_bash", "name": "bash", "args": {"command": "ls"}}},
				{"thoughtSignature": "sig-read-2", "functionCall": {"id": "call_read", "name": "read", "args": {"path": "README.md"}}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"id": "call_bash", "name": "bash", "response": {"output": "README.md\n"}}},
				{"functionResponse": {"id": "call_read", "name": "read", "response": {"output": "# Elysia"}}}
			]}
		],
		"tools": [{
			"functionDeclarations": [
				{"name": "bash", "description": "run command", "parameters": {"type": "object", "properties": {"command": {"type": "string"}}}},
				{"name": "read", "description": "read file", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}}
			]
		}]
	}`)

	t.Run("multi_tool_output_preserved_gemini_to_gemini", func(t *testing.T) {
		encoded, issues, err := convertRequestWithOptionsForTest(t, gemini, gemini, multiToolResultRequest, requestConversionTestOptions{
			mode:  testModeCompatible,
			scope: geminiScope,
		})
		if err != nil {
			t.Fatalf("gemini -> gemini failed: %v", err)
		}
		if hasIssueRule(issues, ruleToolResults) {
			t.Fatalf("unexpected %s degradation for native output envelope: %+v", ruleToolResults, issues)
		}
		var wire struct {
			Contents []struct {
				Parts []struct {
					ThoughtSignature string `json:"thoughtSignature"`
					FunctionResponse *struct {
						ID       string         `json:"id"`
						Response map[string]any `json:"response"`
					} `json:"functionResponse"`
				} `json:"parts"`
			} `json:"contents"`
		}
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatalf("unmarshal gemini wire: %v", err)
		}
		if len(wire.Contents) != 3 || len(wire.Contents[2].Parts) != 2 {
			t.Fatalf("unexpected gemini contents: %s", string(encoded))
		}
		if wire.Contents[1].Parts[0].ThoughtSignature != "sig-bash-1" || wire.Contents[1].Parts[1].ThoughtSignature != "sig-read-2" {
			t.Fatalf("thoughtSignature lost: %s", string(encoded))
		}
		first := wire.Contents[2].Parts[0].FunctionResponse
		second := wire.Contents[2].Parts[1].FunctionResponse
		if first == nil || first.Response["output"] != "README.md\n" || first.Response["result"] != nil {
			t.Fatalf("first functionResponse mutated: %+v", first)
		}
		if second == nil || second.Response["output"] != "# Elysia" || second.Response["result"] != nil {
			t.Fatalf("second functionResponse mutated: %+v", second)
		}
	})

	t.Run("multi_tool_output_cross_protocol", func(t *testing.T) {
		for _, targetCase := range []struct {
			name   string
			target *p.Compiled
		}{
			{name: "chat", target: chat},
			{name: "anthropic", target: anthropic},
		} {
			t.Run(targetCase.name, func(t *testing.T) {
				targetEncoded, _, err := convertRequestWithOptionsForTest(t, gemini, targetCase.target, multiToolResultRequest, requestConversionTestOptions{
					mode:  testModeCompatible,
					scope: geminiScope,
				})
				if err != nil {
					t.Fatalf("gemini -> %s failed: %v", targetCase.name, err)
				}
				if !json.Valid(targetEncoded) {
					t.Fatalf("invalid %s wire JSON: %s", targetCase.name, string(targetEncoded))
				}
			})
		}
	})

	t.Run("scalar_and_array_output_encoded_without_pointer_error", func(t *testing.T) {
		for _, scalarCase := range []struct {
			name         string
			responseJSON string
		}{
			{name: "number", responseJSON: `{"output":42}`},
			{name: "bool", responseJSON: `{"output":true}`},
			{name: "null", responseJSON: `{"output":null}`},
			{name: "array", responseJSON: `{"output":[1,2]}`},
		} {
			t.Run(scalarCase.name, func(t *testing.T) {
				requestJSON := buildGeminiFunctionResponseRequest(scalarCase.responseJSON)
				encoded, issues, err := convertRequestForTest(t, gemini, gemini, requestJSON, testModeCompatible, "")
				if err != nil {
					t.Fatalf("gemini -> gemini (%s) failed: %v", scalarCase.name, err)
				}
				if hasIssueRule(issues, ruleToolResults) {
					t.Fatalf("unexpected %s degradation for %s: %+v", ruleToolResults, scalarCase.name, issues)
				}
				got := compactJSONForTest(t, decodeGeminiFunctionResponseJSON(t, encoded, 2, 0))
				if got != scalarCase.responseJSON {
					t.Fatalf("response = %s, want %s", got, scalarCase.responseJSON)
				}
			})
		}
	})

	t.Run("error_string_not_double_wrapped", func(t *testing.T) {
		geminiEncoded, geminiIssues, err := convertRequestForTest(t, gemini, gemini, buildGeminiFunctionResponseRequest(`{"error":"boom"}`), testModeCompatible, "")
		if err != nil {
			t.Fatalf("gemini error -> gemini failed: %v", err)
		}
		if hasIssueRule(geminiIssues, ruleToolResults) {
			t.Fatalf("unexpected %s degradation for gemini error: %+v", ruleToolResults, geminiIssues)
		}
		if got := compactJSONForTest(t, decodeGeminiFunctionResponseJSON(t, geminiEncoded, 2, 0)); got != `{"error":"boom"}` {
			t.Fatalf("gemini error response = %s, want {\"error\":\"boom\"}", got)
		}

		anthropicErrorRequest := []byte(`{
			"model": "claude-sonnet-4-5",
			"max_tokens": 256,
			"messages": [
				{"role": "user", "content": "call"},
				{"role": "assistant", "content": [{"type": "tool_use", "id": "c1", "name": "f", "input": {}}]},
				{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "c1", "is_error": true, "content": "boom"}]}
			],
			"tools": [{"name": "f", "input_schema": {"type": "object", "properties": {}}}]
		}`)
		anthropicEncoded, anthropicIssues, err := convertRequestForTest(t, anthropic, gemini, anthropicErrorRequest, testModeCompatible, "")
		if err != nil {
			t.Fatalf("anthropic is_error -> gemini failed: %v", err)
		}
		if hasIssueRule(anthropicIssues, ruleToolResults) {
			t.Fatalf("unexpected %s degradation for anthropic is_error: %+v", ruleToolResults, anthropicIssues)
		}
		if got := compactJSONForTest(t, decodeGeminiFunctionResponseJSON(t, anthropicEncoded, 2, 0)); got != `{"error":"boom"}` {
			t.Fatalf("anthropic error response = %s, want {\"error\":\"boom\"}", got)
		}
	})

	t.Run("plain_string_without_status_still_wraps_with_degradation", func(t *testing.T) {
		chatPlainRequest := []byte(`{
			"model": "m",
			"max_completion_tokens": 256,
			"messages": [
				{"role": "user", "content": "call"},
				{"role": "assistant", "content": null, "tool_calls": [{"id": "c1", "type": "function", "function": {"name": "f", "arguments": "{}"}}]},
				{"role": "tool", "tool_call_id": "c1", "content": "plain text"}
			],
			"tools": [{"type": "function", "function": {"name": "f", "parameters": {"type": "object", "properties": {}}}}]
		}`)
		encoded, issues, err := convertRequestForTest(t, chat, gemini, chatPlainRequest, testModeCompatible, "")
		if err != nil {
			t.Fatalf("chat plain string -> gemini failed: %v", err)
		}
		if !hasIssueRule(issues, ruleToolResults) {
			t.Fatalf("expected %s degradation for plain string without status, got %+v", ruleToolResults, issues)
		}
		if got := compactJSONForTest(t, decodeGeminiFunctionResponseJSON(t, encoded, 2, 0)); got != `{"result":"plain text"}` {
			t.Fatalf("plain string response = %s, want {\"result\":\"plain text\"}", got)
		}
	})
}

func buildGeminiThinkingRequest(thinkingConfigJSON string) []byte {
	return []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
		"generationConfig": {"thinkingConfig": ` + thinkingConfigJSON + `}
	}`)
}

func TestGeminiThinkingLevelCaseAndUnspecified(t *testing.T) {
	gemini := compileBuiltinForTest(t, p.PresetGeminiID)
	chat := compileBuiltinForTest(t, p.PresetChatCompletionsID)
	responses := compileBuiltinForTest(t, p.PresetResponsesID)
	anthropic := compileBuiltinForTest(t, p.PresetAnthropicID)

	t.Run("uppercase_levels_preserved_gemini_to_gemini", func(t *testing.T) {
		for _, wireLevel := range []string{"MINIMAL", "LOW", "MEDIUM", "HIGH"} {
			t.Run(wireLevel, func(t *testing.T) {
				requestJSON := buildGeminiThinkingRequest(`{"thinkingLevel":"` + wireLevel + `"}`)
				geminiEncoded, _, err := convertRequestForTest(t, gemini, gemini, requestJSON, testModeCompatible, "")
				if err != nil {
					t.Fatalf("gemini -> gemini (%s) failed: %v", wireLevel, err)
				}
				var wire struct {
					GenerationConfig struct {
						ThinkingConfig struct {
							ThinkingLevel string `json:"thinkingLevel"`
						} `json:"thinkingConfig"`
					} `json:"generationConfig"`
				}
				if err := json.Unmarshal(geminiEncoded, &wire); err != nil {
					t.Fatalf("unmarshal gemini wire: %v", err)
				}
				if wire.GenerationConfig.ThinkingConfig.ThinkingLevel != wireLevel {
					t.Fatalf("gemini thinkingLevel = %q, want %q", wire.GenerationConfig.ThinkingConfig.ThinkingLevel, wireLevel)
				}
			})
		}
	})

	t.Run("uppercase_high_maps_lowercase_cross_protocol", func(t *testing.T) {
		requestJSON := buildGeminiThinkingRequest(`{"thinkingLevel":"HIGH"}`)

		chatEncoded, chatIssues, err := convertRequestWithOptionsForTest(t, gemini, chat, requestJSON, requestConversionTestOptions{
			mode:  testModeCompatible,
			model: testModelGPT5,
		})
		if err != nil {
			t.Fatalf("gemini -> chat failed: %v", err)
		}
		var chatWire struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		if err := json.Unmarshal(chatEncoded, &chatWire); err != nil {
			t.Fatalf("unmarshal chat wire: %v", err)
		}
		if chatWire.ReasoningEffort != "high" {
			t.Fatalf("chat reasoning_effort = %q, want high (wire: %s, issues: %+v)", chatWire.ReasoningEffort, string(chatEncoded), chatIssues)
		}

		responsesEncoded, _, err := convertRequestWithOptionsForTest(t, gemini, responses, requestJSON, requestConversionTestOptions{
			mode:  testModeCompatible,
			model: testModelGPT5,
		})
		if err != nil {
			t.Fatalf("gemini -> responses failed: %v", err)
		}
		var responsesWire struct {
			Reasoning struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		if err := json.Unmarshal(responsesEncoded, &responsesWire); err != nil {
			t.Fatalf("unmarshal responses wire: %v", err)
		}
		if responsesWire.Reasoning.Effort != "high" {
			t.Fatalf("responses reasoning.effort = %q, want high (wire: %s)", responsesWire.Reasoning.Effort, string(responsesEncoded))
		}

		anthropicEncoded, _, err := convertRequestWithOptionsForTest(t, gemini, anthropic, requestJSON, requestConversionTestOptions{
			mode:  testModeCompatible,
			model: testModelClaudeOpus4,
		})
		if err != nil {
			t.Fatalf("gemini -> anthropic failed: %v", err)
		}
		if !json.Valid(anthropicEncoded) {
			t.Fatalf("invalid anthropic wire: %s", string(anthropicEncoded))
		}
	})

	t.Run("unspecified_treated_as_unset_and_allows_thinkingBudget", func(t *testing.T) {
		evalOptions, err := (p.EvaluationContext{}).WithOperation(testOperationID, testStartedAt)
		if err != nil {
			t.Fatalf("WithOperation: %v", err)
		}
		for _, levelCase := range []struct {
			name              string
			thinkingConfig    string
			isReasoningNil    bool
			hasExpectedBudget bool
			expectedBudget    string
		}{
			{name: "alone", thinkingConfig: `{"thinkingLevel":"THINKING_LEVEL_UNSPECIFIED"}`, isReasoningNil: true},
			{name: "lowercase_alone", thinkingConfig: `{"thinkingLevel":"thinking_level_unspecified"}`, isReasoningNil: true},
			{name: "with_include_thoughts", thinkingConfig: `{"thinkingLevel":"THINKING_LEVEL_UNSPECIFIED","includeThoughts":true}`},
			{name: "with_thinking_budget", thinkingConfig: `{"thinkingLevel":"THINKING_LEVEL_UNSPECIFIED","thinkingBudget":1024}`, hasExpectedBudget: true, expectedBudget: "1024"},
		} {
			t.Run(levelCase.name, func(t *testing.T) {
				decoded, err := gemini.DecodeRequest(t.Context(), buildGeminiThinkingRequest(levelCase.thinkingConfig), evalOptions)
				if err != nil {
					t.Fatalf("DecodeRequest(%s) failed: %v", levelCase.thinkingConfig, err)
				}
				if levelCase.isReasoningNil {
					if decoded.Reasoning != nil {
						t.Fatalf("Reasoning = %+v, want nil", decoded.Reasoning)
					}
					return
				}
				if decoded.Reasoning == nil {
					t.Fatalf("Reasoning = nil, want non-nil")
				}
				if decoded.Reasoning.Effort != (p.Value{}) {
					t.Fatalf("Reasoning.Effort = %+v, want zero", decoded.Reasoning.Effort)
				}
				if levelCase.hasExpectedBudget && (decoded.Reasoning.Budget.IsZero() || decoded.Reasoning.Budget.JSONString() != levelCase.expectedBudget) {
					t.Fatalf("Reasoning.Budget = %v, want %s", decoded.Reasoning.Budget, levelCase.expectedBudget)
				}
			})
		}
	})

	t.Run("invalid_level_still_rejected", func(t *testing.T) {
		evalOptions, err := (p.EvaluationContext{}).WithOperation(testOperationID, testStartedAt)
		if err != nil {
			t.Fatalf("WithOperation: %v", err)
		}
		_, err = gemini.DecodeRequest(t.Context(), buildGeminiThinkingRequest(`{"thinkingLevel":"ULTRA"}`), evalOptions)
		if err == nil || !strings.Contains(err.Error(), reasonInvalidThinkingLevel) {
			t.Fatalf("DecodeRequest(ULTRA) err = %v, want containing %q", err, reasonInvalidThinkingLevel)
		}
	})
}

func decodeFirstGeminiFunctionDeclaration(t *testing.T, encodedJSON []byte) map[string]json.RawMessage {
	t.Helper()
	var wire struct {
		Tools []struct {
			FunctionDeclarations []map[string]json.RawMessage `json:"functionDeclarations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(encodedJSON, &wire); err != nil {
		t.Fatalf("unmarshal gemini tools: %v", err)
	}
	if len(wire.Tools) == 0 || len(wire.Tools[0].FunctionDeclarations) == 0 {
		t.Fatalf("gemini tools missing functionDeclarations[0]: %s", string(encodedJSON))
	}
	return wire.Tools[0].FunctionDeclarations[0]
}

func TestGeminiValidatedToolConfigAndParametersJsonSchema(t *testing.T) {
	gemini := compileBuiltinForTest(t, p.PresetGeminiID)
	chat := compileBuiltinForTest(t, p.PresetChatCompletionsID)
	responses := compileBuiltinForTest(t, p.PresetResponsesID)
	anthropic := compileBuiltinForTest(t, p.PresetAnthropicID)

	validatedToolConfigRequest := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "run check"}]}],
		"generationConfig": {"thinkingConfig": {"thinkingLevel": "HIGH"}},
		"toolConfig": {"functionCallingConfig": {"mode": "VALIDATED"}},
		"tools": [{
			"functionDeclarations": [{
				"name": "bash",
				"description": "Execute shell command",
				"parametersJsonSchema": {
					"type": "object",
					"additionalProperties": false,
					"properties": {
						"command": {"type": "string"},
						"timeout": {"anyOf": [{"type": "number"}, {"type": "null"}]}
					},
					"required": ["command"]
				}
			}]
		}]
	}`)

	t.Run("gemini_to_gemini_preserves_high_validated_and_json_schema", func(t *testing.T) {
		geminiEncoded, issues, err := convertRequestForTest(t, gemini, gemini, validatedToolConfigRequest, testModeCompatible, "")
		if err != nil {
			t.Fatalf("gemini -> gemini failed: %v", err)
		}
		if hasIssueRule(issues, ruleToolChoiceValidated) {
			t.Fatalf("unexpected %s issue on native gemini -> gemini: %+v", ruleToolChoiceValidated, issues)
		}
		var wire struct {
			GenerationConfig struct {
				ThinkingConfig struct {
					ThinkingLevel string `json:"thinkingLevel"`
				} `json:"thinkingConfig"`
			} `json:"generationConfig"`
			ToolConfig struct {
				FunctionCallingConfig struct {
					Mode string `json:"mode"`
				} `json:"functionCallingConfig"`
			} `json:"toolConfig"`
		}
		if err := json.Unmarshal(geminiEncoded, &wire); err != nil {
			t.Fatalf("unmarshal gemini wire: %v", err)
		}
		if wire.GenerationConfig.ThinkingConfig.ThinkingLevel != "HIGH" {
			t.Fatalf("thinkingLevel = %q, want HIGH", wire.GenerationConfig.ThinkingConfig.ThinkingLevel)
		}
		if wire.ToolConfig.FunctionCallingConfig.Mode != "VALIDATED" {
			t.Fatalf("toolConfig mode = %q, want VALIDATED", wire.ToolConfig.FunctionCallingConfig.Mode)
		}
		decl := decodeFirstGeminiFunctionDeclaration(t, geminiEncoded)
		if _, hasLegacyParameters := decl["parameters"]; hasLegacyParameters {
			t.Fatalf("expected parameters omitted when parametersJsonSchema is set: %s", string(geminiEncoded))
		}
		if _, hasParametersJSONSchema := decl["parametersJsonSchema"]; !hasParametersJSONSchema {
			t.Fatalf("expected parametersJsonSchema preserved: %s", string(geminiEncoded))
		}
	})

	t.Run("cross_protocol_compatible_degrades_and_strict_rejects", func(t *testing.T) {
		for _, targetCase := range []struct {
			name     string
			target   *p.Compiled
			model    string
			verifyFn func(t *testing.T, encodedJSON []byte)
		}{
			{
				name:   "openai_chat",
				target: chat,
				model:  testModelGPT5,
				verifyFn: func(t *testing.T, encodedJSON []byte) {
					var wire struct {
						ReasoningEffort string `json:"reasoning_effort"`
						ToolChoice      string `json:"tool_choice"`
						Tools           []struct {
							Function struct {
								Parameters json.RawMessage `json:"parameters"`
							} `json:"function"`
						} `json:"tools"`
					}
					if err := json.Unmarshal(encodedJSON, &wire); err != nil {
						t.Fatalf("unmarshal chat wire: %v", err)
					}
					if wire.ReasoningEffort != "high" || wire.ToolChoice != "auto" || len(wire.Tools) != 1 || len(wire.Tools[0].Function.Parameters) == 0 {
						t.Fatalf("unexpected chat wire: %s", string(encodedJSON))
					}
				},
			},
			{
				name:   "openai_responses",
				target: responses,
				model:  testModelGPT5,
				verifyFn: func(t *testing.T, encodedJSON []byte) {
					var wire struct {
						Reasoning struct {
							Effort string `json:"effort"`
						} `json:"reasoning"`
						ToolChoice string `json:"tool_choice"`
						Tools      []struct {
							Parameters json.RawMessage `json:"parameters"`
						} `json:"tools"`
					}
					if err := json.Unmarshal(encodedJSON, &wire); err != nil {
						t.Fatalf("unmarshal responses wire: %v", err)
					}
					if wire.Reasoning.Effort != "high" || wire.ToolChoice != "auto" || len(wire.Tools) != 1 || len(wire.Tools[0].Parameters) == 0 {
						t.Fatalf("unexpected responses wire: %s", string(encodedJSON))
					}
				},
			},
			{
				name:   "anthropic",
				target: anthropic,
				model:  testModelClaudeOpus4,
				verifyFn: func(t *testing.T, encodedJSON []byte) {
					var wire struct {
						ToolChoice struct {
							Type string `json:"type"`
						} `json:"tool_choice"`
						Tools []struct {
							InputSchema json.RawMessage `json:"input_schema"`
						} `json:"tools"`
					}
					if err := json.Unmarshal(encodedJSON, &wire); err != nil {
						t.Fatalf("unmarshal anthropic wire: %v", err)
					}
					if wire.ToolChoice.Type != "auto" || len(wire.Tools) != 1 || len(wire.Tools[0].InputSchema) == 0 {
						t.Fatalf("unexpected anthropic wire: %s", string(encodedJSON))
					}
				},
			},
		} {
			t.Run(targetCase.name, func(t *testing.T) {
				encoded, issues, err := convertRequestWithOptionsForTest(t, gemini, targetCase.target, validatedToolConfigRequest, requestConversionTestOptions{
					mode:  testModeCompatible,
					model: targetCase.model,
				})
				if err != nil {
					t.Fatalf("gemini -> %s (compatible) failed: %v", targetCase.name, err)
				}
				if !hasIssueRule(issues, ruleToolChoiceValidated) {
					t.Fatalf("expected %s degradation for gemini -> %s, got %+v", ruleToolChoiceValidated, targetCase.name, issues)
				}
				targetCase.verifyFn(t, encoded)

				if _, _, err := convertRequestWithOptionsForTest(t, gemini, targetCase.target, validatedToolConfigRequest, requestConversionTestOptions{
					mode:  testModeStrict,
					model: targetCase.model,
				}); err == nil {
					t.Fatalf("expected strict mode to reject VALIDATED degradation for %s", targetCase.name)
				}
			})
		}
	})

	t.Run("anthropic_encode_tool_choice_fails_closed_when_rule_disabled", func(t *testing.T) {
		if _, _, err := convertRequestWithOptionsForTest(t, gemini, anthropic, validatedToolConfigRequest, requestConversionTestOptions{
			mode:          testModeCompatible,
			model:         testModelClaudeOpus4,
			disableRuleID: ruleToolChoiceValidated,
		}); err == nil {
			t.Fatalf("expected anthropic encode-tool-choice to fail closed when %s is disabled", ruleToolChoiceValidated)
		}
	})

	t.Run("partial_tool_config_omitted_and_unspecified_modes", func(t *testing.T) {
		evalOptions, err := (p.EvaluationContext{}).WithOperation(testOperationID, testStartedAt)
		if err != nil {
			t.Fatalf("WithOperation: %v", err)
		}
		for _, emptyCase := range []struct {
			name        string
			requestJSON string
		}{
			{name: "empty_tool_config", requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{}}`},
			{name: "empty_function_calling_config", requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"functionCallingConfig":{}}}`},
			{name: "null_mode", requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"functionCallingConfig":{"mode":null}}}`},
			{name: "mode_unspecified", requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"functionCallingConfig":{"mode":"MODE_UNSPECIFIED"}}}`},
		} {
			t.Run(emptyCase.name, func(t *testing.T) {
				decoded, err := gemini.DecodeRequest(t.Context(), []byte(emptyCase.requestJSON), evalOptions)
				if err != nil || !decoded.ToolChoice.IsZero() {
					t.Fatalf("%s: choice=%+v err=%v, want zero choice and nil err", emptyCase.name, decoded.ToolChoice, err)
				}
			})
		}

		for _, autoNamesCase := range []struct {
			name        string
			requestJSON string
		}{
			{name: "omitted_mode_with_allowed_names", requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"functionCallingConfig":{"allowedFunctionNames":["read"]}}}`},
			{name: "mode_unspecified_with_allowed_names", requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"functionCallingConfig":{"mode":"MODE_UNSPECIFIED","allowedFunctionNames":["read"]}}}`},
		} {
			t.Run(autoNamesCase.name, func(t *testing.T) {
				decoded, err := gemini.DecodeRequest(t.Context(), []byte(autoNamesCase.requestJSON), evalOptions)
				if err != nil {
					t.Fatalf("%s DecodeRequest err=%v", autoNamesCase.name, err)
				}
				var decodedChoice struct {
					Mode  string   `json:"mode"`
					Names []string `json:"names"`
				}
				if err := decoded.ToolChoice.Decode(&decodedChoice); err != nil {
					t.Fatalf("%s decode choice err=%v (raw=%s)", autoNamesCase.name, err, decoded.ToolChoice.JSONString())
				}
				if decodedChoice.Mode != "auto" || len(decodedChoice.Names) != 1 || decodedChoice.Names[0] != "read" {
					t.Fatalf("%s: choice=%+v, want auto with [read]", autoNamesCase.name, decodedChoice)
				}
			})
		}
	})

	t.Run("malformed_tool_config_and_conflicting_schemas_rejected", func(t *testing.T) {
		evalOptions, err := (p.EvaluationContext{}).WithOperation(testOperationID, testStartedAt)
		if err != nil {
			t.Fatalf("WithOperation: %v", err)
		}
		for _, invalidCase := range []struct {
			name        string
			requestJSON string
			wantReason  string
		}{
			{
				name:        "non_object_tool_config",
				requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":"bad"}`,
				wantReason:  reasonInvalidToolConfig,
			},
			{
				name:        "non_object_function_calling_config",
				requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"functionCallingConfig":"bad"}}`,
				wantReason:  reasonInvalidFunctionConfig,
			},
			{
				name:        "non_array_allowed_function_names",
				requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"functionCallingConfig":{"allowedFunctionNames":"read"}}}`,
				wantReason:  reasonInvalidAllowedNames,
			},
			{
				name:        "invalid_mode",
				requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"functionCallingConfig":{"mode":"BOGUS"}}}`,
				wantReason:  reasonInvalidFunctionCalling,
			},
			{
				name:        "both_parameters_and_parameters_json_schema",
				requestJSON: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"object"},"parametersJsonSchema":{"type":"object"}}]}]}`,
				wantReason:  reasonConflictingParameterForms,
			},
		} {
			t.Run(invalidCase.name, func(t *testing.T) {
				if _, err := gemini.DecodeRequest(t.Context(), []byte(invalidCase.requestJSON), evalOptions); err == nil || !strings.Contains(err.Error(), invalidCase.wantReason) {
					t.Fatalf("%s err = %v, want containing %q", invalidCase.name, err, invalidCase.wantReason)
				}
			})
		}
	})

	t.Run("parameter_schema_dialect_selection", func(t *testing.T) {
		simpleJSONSchemaRequest := []byte(`{
			"contents":[{"role":"user","parts":[{"text":"hi"}]}],
			"tools":[{"functionDeclarations":[{"name":"f","parametersJsonSchema":{"type":"object","properties":{"a":{"type":"string"}}}}]}]
		}`)
		geminiEncoded, _, err := convertRequestForTest(t, gemini, gemini, simpleJSONSchemaRequest, testModeCompatible, "")
		if err != nil {
			t.Fatalf("simple parametersJsonSchema gemini -> gemini failed: %v", err)
		}
		if _, hasParametersJSONSchema := decodeFirstGeminiFunctionDeclaration(t, geminiEncoded)["parametersJsonSchema"]; !hasParametersJSONSchema {
			t.Fatalf("expected simple parametersJsonSchema preserved on gemini -> gemini: %s", string(geminiEncoded))
		}

		for _, dialectCase := range []struct {
			name                    string
			ingress                 *p.Compiled
			requestJSON             string
			shouldUseJSONSchemaName bool
		}{
			{
				name:                    "chat_additional_properties_and_anyof",
				ingress:                 chat,
				requestJSON:             `{"model":"m","max_completion_tokens":256,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","additionalProperties":false,"properties":{"x":{"anyOf":[{"type":"number"},{"type":"null"}]}}}}}]}`,
				shouldUseJSONSchemaName: true,
			},
			{
				name:                    "chat_typeless_properties_with_anyof",
				ingress:                 chat,
				requestJSON:             `{"model":"m","max_completion_tokens":256,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"properties":{"x":{"anyOf":[{"type":"string"},{"type":"null"}]}}}}}]}`,
				shouldUseJSONSchemaName: true,
			},
			{
				name:                    "chat_tuple_items_array",
				ingress:                 chat,
				requestJSON:             `{"model":"m","max_completion_tokens":256,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"array","items":[{"type":"string"}]}}}]}`,
				shouldUseJSONSchemaName: true,
			},
			{
				name:                    "anthropic_type_union_and_additional_properties",
				ingress:                 anthropic,
				requestJSON:             `{"model":"claude-opus-4-6","max_tokens":256,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"f","input_schema":{"type":"object","additionalProperties":false,"properties":{"x":{"type":["number","null"]}}}}]}`,
				shouldUseJSONSchemaName: true,
			},
			{
				name:                    "chat_simple_openapi_subset",
				ingress:                 chat,
				requestJSON:             `{"model":"m","max_completion_tokens":256,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"x":{"type":"string"}}}}}]}`,
				shouldUseJSONSchemaName: false,
			},
		} {
			t.Run(dialectCase.name, func(t *testing.T) {
				encoded, _, err := convertRequestForTest(t, dialectCase.ingress, gemini, []byte(dialectCase.requestJSON), testModeCompatible, "")
				if err != nil {
					t.Fatalf("%s failed: %v", dialectCase.name, err)
				}
				decl := decodeFirstGeminiFunctionDeclaration(t, encoded)
				_, hasParametersJSONSchema := decl["parametersJsonSchema"]
				_, hasLegacyParameters := decl["parameters"]
				if dialectCase.shouldUseJSONSchemaName && (!hasParametersJSONSchema || hasLegacyParameters) {
					t.Fatalf("%s: expected parametersJsonSchema only, got %s", dialectCase.name, string(encoded))
				}
				if !dialectCase.shouldUseJSONSchemaName && (!hasLegacyParameters || hasParametersJSONSchema) {
					t.Fatalf("%s: expected legacy parameters only, got %s", dialectCase.name, string(encoded))
				}
			})
		}
	})

	t.Run("gemini_count_tokens_accepts_high_validated_and_parameters_json_schema", func(t *testing.T) {
		countProtocol, ok := gemini.TokenCountRequestProtocol(opCountTokens)
		if !ok || countProtocol == nil {
			t.Fatalf("%s has no %s request codec", gemini.Identity().DefinitionID, opCountTokens)
		}
		countBody := bytes.Replace(validatedToolConfigRequest, []byte(`{`), []byte(`{"model":"models/`+testModelGemini25+`",`), 1)
		countRequestJSON := append(append([]byte(`{"generateContentRequest":`), countBody...), '}')
		countEncoded, _, err := convertRequestWithOptionsForTest(t, countProtocol, gemini, countRequestJSON, requestConversionTestOptions{
			mode:          testModeCompatible,
			model:         testModelGemini25,
			operationName: opCountTokens,
		})
		if err != nil {
			t.Fatalf("gemini count_tokens failed: %v", err)
		}
		var wire struct {
			GenerateContentRequest struct {
				GenerationConfig struct {
					ThinkingConfig struct {
						ThinkingLevel string `json:"thinkingLevel"`
					} `json:"thinkingConfig"`
				} `json:"generationConfig"`
				ToolConfig struct {
					FunctionCallingConfig struct {
						Mode string `json:"mode"`
					} `json:"functionCallingConfig"`
				} `json:"toolConfig"`
				Tools []struct {
					FunctionDeclarations []map[string]json.RawMessage `json:"functionDeclarations"`
				} `json:"tools"`
			} `json:"generateContentRequest"`
		}
		if err := json.Unmarshal(countEncoded, &wire); err != nil {
			t.Fatalf("unmarshal gemini count_tokens wire: %v", err)
		}
		req := wire.GenerateContentRequest
		if req.GenerationConfig.ThinkingConfig.ThinkingLevel != "HIGH" || req.ToolConfig.FunctionCallingConfig.Mode != "VALIDATED" {
			t.Fatalf("unexpected count_tokens wire: %s", string(countEncoded))
		}
		if len(req.Tools) == 0 || len(req.Tools[0].FunctionDeclarations) == 0 {
			t.Fatalf("missing count_tokens tools: %s", string(countEncoded))
		}
		if _, hasParametersJSONSchema := req.Tools[0].FunctionDeclarations[0]["parametersJsonSchema"]; !hasParametersJSONSchema {
			t.Fatalf("expected parametersJsonSchema in count_tokens: %s", string(countEncoded))
		}
	})
}
