package builtin_test

import (
	"encoding/json"
	"testing"

	p "github.com/elysia-api/backend/protocol"
)

func convertChatResponseForTest(t *testing.T, ingress, upstream *p.Compiled, raw []byte, mode string) ([]byte, []p.ConversionIssue, error) {
	t.Helper()
	ctx := t.Context()
	policy := p.DefaultConversionPolicy(ingress, upstream)
	policy.Mode = mode
	conv, err := p.ResolveConversionForPair(ingress, upstream, policy)
	if err != nil {
		t.Fatalf("ResolveConversionForPair: %v", err)
	}
	options, err := (p.EvaluationContext{}).WithOperation("chat-choice-unfold-test", 1)
	if err != nil {
		t.Fatalf("WithOperation: %v", err)
	}
	decoded, err := upstream.DecodeResponse(ctx, raw, options)
	if err != nil {
		t.Fatalf("DecodeResponse: %v", err)
	}
	sink := &p.DiagnosticSink{}
	route := (p.ConversionContext{
		Source:    upstream.Identity(),
		Target:    ingress.Identity(),
		Operation: "generate",
		Transport: p.HTTPJSON,
	}).WithOperation(options)
	converted, err := conv.Response(ctx, decoded, route, sink)
	if err != nil {
		return nil, sink.Issues(), err
	}
	encoded, err := ingress.EncodeResponse(ctx, converted, options)
	if err != nil {
		return nil, sink.Issues(), err
	}
	return encoded, sink.Issues(), nil
}

func hasIssueRule(issues []p.ConversionIssue, ruleID string) bool {
	for _, issue := range issues {
		if issue.RuleID == ruleID {
			return true
		}
	}
	return false
}

func TestChatNullLogprobsDecodedAsAbsentAndUnfoldedForResponses(t *testing.T) {
	ctx := t.Context()
	chat := compileBuiltinForTest(t, "openai-chat-completions")
	responses := compileBuiltinForTest(t, "openai-responses")

	chatNullLogprobsToolCalls := []byte(`{
		"id":"chatcmpl_ds_1",
		"object":"chat.completion",
		"created":1797337576,
		"model":"deepseek-flash",
		"choices":[{
			"index":0,
			"logprobs":null,
			"finish_reason":"tool_calls",
			"message":{
				"role":"assistant",
				"content":"",
				"reasoning_content":"",
				"tool_calls":[
					{"index":0,"id":"call_1","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":7}"}},
					{"index":1,"id":"call_2","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":8}"}}
				]
			}
		}],
		"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}
	}`)

	decoded, err := chat.DecodeResponse(ctx, chatNullLogprobsToolCalls, p.EvaluationContext{})
	if err != nil {
		t.Fatalf("DecodeResponse: %v", err)
	}
	if len(decoded.Content) != 1 {
		t.Fatalf("decoded content len = %d, want 1", len(decoded.Content))
	}
	if len(decoded.Content[0].Attributes) != 0 {
		t.Fatalf("null logprobs polluted message attributes: %+v", decoded.Content[0].Attributes)
	}

	encoded, issues, err := convertChatResponseForTest(t, responses, chat, chatNullLogprobsToolCalls, "compatible")
	if err != nil {
		t.Fatalf("chat -> responses compatible failed: %v", err)
	}
	if hasIssueRule(issues, "response-foreign-attributes") {
		t.Fatalf("null logprobs should not trigger response-foreign-attributes: %+v", issues)
	}
	var wire struct {
		Output []struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
			Name   string `json:"name"`
		} `json:"output"`
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatalf("unmarshal encoded responses output: %v", err)
	}
	if len(wire.Output) != 2 || wire.Output[0].Type != "function_call" || wire.Output[0].CallID != "call_1" || wire.Output[1].CallID != "call_2" {
		t.Fatalf("unexpected responses output: %s", string(encoded))
	}

	// Non-null unmappable logprobs must still be preserved in choiceExtensions.
	chatUnknownLogprobs := []byte(`{
		"id":"chatcmpl_lp_custom",
		"object":"chat.completion",
		"created":1797337576,
		"model":"m",
		"choices":[{
			"index":0,
			"logprobs":{"custom_score":1},
			"finish_reason":"stop",
			"message":{"role":"assistant","content":"ok"}
		}]
	}`)
	decodedCustom, err := chat.DecodeResponse(ctx, chatUnknownLogprobs, p.EvaluationContext{})
	if err != nil {
		t.Fatalf("DecodeResponse custom logprobs: %v", err)
	}
	if decodedCustom.Content[0].Attributes["choiceExtensions"].IsZero() {
		t.Fatalf("expected non-null unmappable logprobs to remain in choiceExtensions, got %+v", decodedCustom.Content[0].Attributes)
	}
}

func TestChatChoiceEnvelopeAttributesAcrossNonChatTargets(t *testing.T) {
	chat := compileBuiltinForTest(t, "openai-chat-completions")
	responses := compileBuiltinForTest(t, "openai-responses")
	anthropic := compileBuiltinForTest(t, "anthropic-messages")
	gemini := compileBuiltinForTest(t, "google-generate-content")

	t.Run("native_finish_reason_single_choice_unfolds_for_responses", func(t *testing.T) {
		raw := []byte(`{
			"id":"chatcmpl_or_1",
			"object":"chat.completion",
			"created":1797337576,
			"model":"m",
			"choices":[{
				"index":0,
				"finish_reason":"tool_calls",
				"native_finish_reason":"TOOL_CALLS",
				"message":{
					"role":"assistant",
					"content":null,
					"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":7}"}}]
				}
			}]
		}`)
		encoded, issues, err := convertChatResponseForTest(t, responses, chat, raw, "compatible")
		if err != nil {
			t.Fatalf("compatible failed: %v", err)
		}
		if !hasIssueRule(issues, "response-metadata") || !hasIssueRule(issues, "response-output-layout") {
			t.Fatalf("expected response-metadata and response-output-layout diagnostics, got %+v", issues)
		}
		var wire struct {
			Output []struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
			} `json:"output"`
		}
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatalf("unmarshal responses output: %v", err)
		}
		if len(wire.Output) != 1 || wire.Output[0].Type != "function_call" || wire.Output[0].CallID != "call_1" {
			t.Fatalf("unexpected responses output: %s", string(encoded))
		}
		if _, _, err := convertChatResponseForTest(t, responses, chat, raw, "strict"); err == nil {
			t.Fatalf("expected strict rejection for native_finish_reason")
		}
	})

	t.Run("provider_choice_extensions_degraded_in_compatible_and_rejected_in_strict", func(t *testing.T) {
		raw := []byte(`{
			"id":"chatcmpl_ext_1",
			"object":"chat.completion",
			"created":1797337576,
			"model":"m",
			"choices":[{
				"index":0,
				"finish_reason":"tool_calls",
				"content_filter_results":{"hate":{"filtered":false}},
				"message":{
					"role":"assistant",
					"content":null,
					"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":7}"}}]
				}
			}]
		}`)
		for _, ingress := range []*p.Compiled{responses, anthropic, gemini} {
			name := ingress.Identity().DefinitionID
			t.Run("compatible_"+name, func(t *testing.T) {
				_, issues, err := convertChatResponseForTest(t, ingress, chat, raw, "compatible")
				if err != nil {
					t.Fatalf("compatible %s failed: %v", name, err)
				}
				if !hasIssueRule(issues, "response-foreign-attributes") {
					t.Fatalf("expected response-foreign-attributes diagnostic for %s, got %+v", name, issues)
				}
			})
			t.Run("strict_"+name, func(t *testing.T) {
				if _, _, err := convertChatResponseForTest(t, ingress, chat, raw, "strict"); err == nil {
					t.Fatalf("expected strict rejection for choiceExtensions targeting %s", name)
				}
			})
		}
	})

	t.Run("multi_choice_and_non_primary_choice_rejected_when_unfolding_responses", func(t *testing.T) {
		multiChoice := []byte(`{
			"id":"chatcmpl_multi_1",
			"object":"chat.completion",
			"created":1797337576,
			"model":"m",
			"choices":[
				{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":7}"}}]}},
				{"index":1,"finish_reason":"stop","message":{"role":"assistant","content":"alt"}}
			]
		}`)
		if _, _, err := convertChatResponseForTest(t, responses, chat, multiChoice, "compatible"); err == nil {
			t.Fatalf("expected multi-choice unfolding to be rejected")
		}

		nonPrimaryChoice := []byte(`{
			"id":"chatcmpl_idx1",
			"object":"chat.completion",
			"created":1797337576,
			"model":"m",
			"choices":[
				{"index":1,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"audit_echo","arguments":"{\"value\":7}"}}]}}
			]
		}`)
		if _, _, err := convertChatResponseForTest(t, responses, chat, nonPrimaryChoice, "compatible"); err == nil {
			t.Fatalf("expected non-primary choiceIndex unfolding to be rejected")
		}
	})
}
