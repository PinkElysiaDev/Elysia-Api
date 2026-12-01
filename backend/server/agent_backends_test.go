package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// seedAgentModelPlatform 以 protocolID 为线协议注册假模型，并沿用默认的推理别名。
func seedAgentModelPlatform(t *testing.T, s *Server, baseURL, protocolID string) {
	t.Helper()
	source := storage.ModelSource{ID: "s1", Name: "src", BaseURL: baseURL, Platform: "custom:" + protocolID, Enabled: true}
	models := []storage.Model{{
		ID: "fake-model", SourceID: "s1", Name: "fake-model", BaseURL: baseURL,
		APIKey: "", Platform: source.Platform, Type: "llm", Enabled: true, Available: true, ToolsCapable: true, VisionCapable: true,
	}}
	seedAgentSource(t, s, source, models)
	seedAgentAliasReasoning(t, s, source.ID)
}

func agentSSE(event string, payload map[string]any) string {
	encoded, _ := sonic.ConfigStd.Marshal(payload)
	if event == "" {
		return "data: " + string(encoded) + "\n\n"
	}
	return "event: " + event + "\ndata: " + string(encoded) + "\n\n"
}

// 四个预置协议分别做后端：一轮流式工具调用 → elysia_cli → 终稿；两次模型调用各记一条用量。
// Gemini 另跑一行显式关闭思考：绑定为「档位型 + 允许关闭」时，映射的 "none" 标记必须能走到上游。
func TestAgentTurnAcrossPresetBackends(t *testing.T) {
	t.Parallel()
	const command = `{"command":"elysia model ls"}`
	anthropicMessage := func(content []any, stop any) map[string]any {
		return map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": "fake-model", "content": content, "stop_reason": stop, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 5, "output_tokens": 1}}
	}
	call := map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "elysia_cli", "arguments": command}
	message := map[string]any{"type": "message", "id": "msg_1", "status": "completed", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "one model", "annotations": []any{}}}}
	completed := func(status string, output []any) map[string]any {
		return map[string]any{"id": "resp_1", "object": "response", "created_at": 1, "status": status, "model": "fake-model", "output": output, "usage": map[string]any{"input_tokens": 5, "output_tokens": 9, "total_tokens": 14}}
	}
	// thinking 是会话设置里的思考字段：显式开启并指定档位，或显式关闭。
	// wantBody / rejectBody 是首次模型调用的请求体必须包含 / 不得包含的片段。
	geminiCalls := [][]string{
		{agentSSE("", map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "elysia_cli", "args": map[string]any{"command": "elysia model ls"}}}}}, "index": 0, "finishReason": "STOP"}}})},
		{agentSSE("", map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "one model"}}}, "index": 0, "finishReason": "STOP"}}, "usageMetadata": map[string]any{"promptTokenCount": 5, "candidatesTokenCount": 9, "totalTokenCount": 14}})},
	}
	tests := []struct {
		name, protocol, thinking string
		wantBody, rejectBody     string
		calls                    [][]string
	}{
		{"chat-on", protocol.PresetChatCompletionsID, `"thinkingEnabled":true,"thinkingEffort":"medium"`, "", "", [][]string{
			{openAIChunk("c1", toolCallDelta(0, "call_1", "elysia_cli", command), "", nil), openAIChunk("c1", map[string]any{}, "tool_calls", nil), openAIDone()},
			{openAIChunk("c2", map[string]any{"role": "assistant", "content": "one model"}, "", nil), openAIChunk("c2", map[string]any{}, "stop", map[string]any{"prompt_tokens": 5, "completion_tokens": 9, "total_tokens": 14}), openAIDone()},
		}},
		{"anthropic-on", protocol.PresetAnthropicID, `"thinkingEnabled":true,"thinkingEffort":"medium"`, "", "", [][]string{
			{agentSSE("message_start", map[string]any{"type": "message_start", "message": anthropicMessage([]any{}, nil)}),
				agentSSE("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": "elysia_cli", "input": map[string]any{}}}),
				agentSSE("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": command}}),
				agentSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
				agentSSE("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 9}}),
				agentSSE("message_stop", map[string]any{"type": "message_stop"})},
			{agentSSE("message_start", map[string]any{"type": "message_start", "message": anthropicMessage([]any{}, nil)}),
				agentSSE("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}),
				agentSSE("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "one model"}}),
				agentSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}),
				agentSSE("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 9}}),
				agentSSE("message_stop", map[string]any{"type": "message_stop"})},
		}},
		{"gemini-on", protocol.PresetGeminiID, `"thinkingEnabled":true,"thinkingEffort":"medium"`, `"thinkingLevel":"medium"`, "", geminiCalls},
		{"gemini-off", protocol.PresetGeminiID, `"thinkingEnabled":false`, "", `"thinkingConfig"`, geminiCalls},
		{"responses-on", protocol.PresetResponsesID, `"thinkingEnabled":true,"thinkingEffort":"medium"`, "", "", [][]string{
			{agentSSE("", map[string]any{"type": "response.created", "sequence_number": 0, "response": completed("in_progress", []any{})}),
				agentSSE("", map[string]any{"type": "response.output_item.added", "sequence_number": 1, "output_index": 0, "item": map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "elysia_cli", "arguments": "", "status": "in_progress"}}),
				agentSSE("", map[string]any{"type": "response.function_call_arguments.delta", "sequence_number": 2, "item_id": "fc_1", "output_index": 0, "delta": command}),
				agentSSE("", map[string]any{"type": "response.function_call_arguments.done", "sequence_number": 3, "item_id": "fc_1", "output_index": 0, "arguments": command}),
				agentSSE("", map[string]any{"type": "response.output_item.done", "sequence_number": 4, "output_index": 0, "item": call}),
				agentSSE("", map[string]any{"type": "response.completed", "sequence_number": 5, "response": completed("completed", []any{call})})},
			{agentSSE("", map[string]any{"type": "response.created", "sequence_number": 0, "response": completed("in_progress", []any{})}),
				agentSSE("", map[string]any{"type": "response.output_item.added", "sequence_number": 1, "output_index": 0, "item": map[string]any{"type": "message", "id": "msg_1", "status": "in_progress", "role": "assistant", "content": []any{}}}),
				agentSSE("", map[string]any{"type": "response.content_part.added", "sequence_number": 2, "item_id": "msg_1", "output_index": 0, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}}),
				agentSSE("", map[string]any{"type": "response.output_text.delta", "sequence_number": 3, "item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": "one model"}),
				agentSSE("", map[string]any{"type": "response.output_text.done", "sequence_number": 4, "item_id": "msg_1", "output_index": 0, "content_index": 0, "text": "one model"}),
				agentSSE("", map[string]any{"type": "response.content_part.done", "sequence_number": 5, "item_id": "msg_1", "output_index": 0, "content_index": 0, "part": message["content"].([]any)[0]}),
				agentSSE("", map[string]any{"type": "response.output_item.done", "sequence_number": 6, "output_index": 0, "item": message}),
				agentSSE("", map[string]any{"type": "response.completed", "sequence_number": 7, "response": completed("completed", []any{message})})},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newAgentIntegrationServer(t)
			fake := newFakeAgentModelServer(t, test.calls)
			seedAgentModelPlatform(t, s, fake.URL, test.protocol)
			c, rec := adminProtocolContext(http.MethodPost, "/api/admin/agent/sessions", `{"mode":"create"}`)
			s.adminCreateAgentSession(contextForTest(c), c)
			flushTestResponse(c)
			sessionID := decodeAdminData(t, rec)["id"].(string)
			c, _ = agentContextWithID(http.MethodPatch, "/api/admin/agent/sessions/"+sessionID, sessionID, `{"settings":{"modelSourceId":"s1","modelName":"fake-model",`+test.thinking+`}}`)
			s.adminUpdateAgentSession(contextForTest(c), c)
			flushTestResponse(c)
			c, rec = agentContextWithID(http.MethodPost, "/api/admin/agent/sessions/"+sessionID+"/messages", sessionID, `{"content":"有哪些模型"}`)
			s.adminSendAgentMessage(contextForTest(c), c)
			flushTestResponse(c)

			events := parseSSEEvents(t, rec.Body.String())
			var types []string
			for _, event := range events {
				types = append(types, event.Type)
			}
			sequence := strings.Join(types, " ")
			if errorText(events) != "" || !strings.Contains(sequence, "tool_call") || !strings.Contains(sequence, "tool_result") || len(types) == 0 || types[len(types)-1] != "turn_done" {
				t.Fatalf("unexpected turn events %q: %s", sequence, errorText(events))
			}
			if strings.HasPrefix(sequence, "tool_result") || strings.Index(sequence, "tool_call") > strings.Index(sequence, "tool_result") || hasAgentEvent(events, "approval_required") {
				t.Fatalf("read-only tool call was not executed in order: %q", sequence)
			}
			if !strings.Contains(rec.Body.String(), "one model") || fake.calls.Load() != 2 {
				t.Fatalf("final answer missing after %d model calls: %s", fake.calls.Load(), truncateForDisplay(rec.Body.String(), 600))
			}
			if len(fake.bodies) != 2 || !strings.Contains(fake.bodies[0], test.wantBody) || (test.rejectBody != "" && strings.Contains(fake.bodies[0], test.rejectBody)) {
				t.Fatalf("first model request %q must contain %q and not %q", truncateForDisplay(strings.Join(fake.bodies, "\n"), 600), test.wantBody, test.rejectBody)
			}
			_, records, err := s.store.QueryUsageLogs(t.Context(), storage.UsageQuery{Limit: 10})
			if err != nil || len(records) != 2 {
				t.Fatalf("usage records: %v %+v", err, records)
			}
			for _, item := range records {
				raw, _, err := s.store.GetUsageRecordJSON(t.Context(), item.RequestID)
				if err != nil {
					t.Fatal(err)
				}
				var record usageRecord
				if err := sonic.ConfigStd.Unmarshal(raw, &record); err != nil {
					t.Fatal(err)
				}
				if record.KeyName != "AI 助手" || record.RequestExecution != "vm" || record.ResponseExecution != "vm" {
					t.Fatalf("usage record %s: key=%q request=%q response=%q", item.RequestID, record.KeyName, record.RequestExecution, record.ResponseExecution)
				}
			}
		})
	}
}

// MCP 只暴露一个工具；它执行的是同一条命令语言。
func TestMCPCLIToolCall(t *testing.T) {
	s := newAgentIntegrationServer(t)
	seedAgentModelPlatform(t, s, "http://127.0.0.1:9", protocol.PresetChatCompletionsID)
	result, err := s.callMCPCLI(t.Context(), &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: agentToolCLI, Arguments: json.RawMessage(`{"command":"elysia model ls"}`)}})
	if err != nil || result.IsError || len(result.Content) != 1 {
		t.Fatalf("tools/call = %+v %v", result, err)
	}
	if text, ok := result.Content[0].(*mcp.TextContent); !ok || !strings.Contains(text.Text, "fake-model") {
		t.Fatalf("tools/call content does not list the model: %+v", result.Content[0])
	}
}
