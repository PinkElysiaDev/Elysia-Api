package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/agent"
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
// 默认会话不指定思考，请求体不带推理字段；显式档位落在上游请求里。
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
	// thinking 是接在模型字段后的设置片段：空串表示不指定思考（不发送该字段），否则显式开启并指定档位或显式关闭。
	// wantBody / rejectBody 是首次模型调用的请求体必须包含 / 不得包含的片段。
	chatCalls := [][]string{
		{openAIChunk("c1", toolCallDelta(0, "call_1", "elysia_cli", command), "", nil), openAIChunk("c1", map[string]any{}, "tool_calls", nil), openAIDone()},
		{openAIChunk("c2", map[string]any{"role": "assistant", "content": "one model"}, "", nil), openAIChunk("c2", map[string]any{}, "stop", map[string]any{"prompt_tokens": 5, "completion_tokens": 9, "total_tokens": 14}), openAIDone()},
	}
	anthropicCalls := [][]string{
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
	}
	geminiCalls := [][]string{
		{agentSSE("", map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "elysia_cli", "args": map[string]any{"command": "elysia model ls"}}}}}, "index": 0, "finishReason": "STOP"}}})},
		{agentSSE("", map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "one model"}}}, "index": 0, "finishReason": "STOP"}}, "usageMetadata": map[string]any{"promptTokenCount": 5, "candidatesTokenCount": 9, "totalTokenCount": 14}})},
	}
	responsesCalls := [][]string{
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
	}
	tests := []struct {
		name, protocol, thinking string
		wantBody, rejectBody     string
		calls                    [][]string
	}{
		{"chat-unset", protocol.PresetChatCompletionsID, "", "", "reasoning_effort", chatCalls},
		{"chat-on", protocol.PresetChatCompletionsID, `,"thinkingEnabled":true,"thinkingEffort":"medium"`, `"reasoning_effort":"medium"`, "", chatCalls},
		{"anthropic-unset", protocol.PresetAnthropicID, "", "", "thinking", anthropicCalls},
		{"anthropic-on", protocol.PresetAnthropicID, `,"thinkingEnabled":true,"thinkingEffort":"medium"`, "", "", anthropicCalls},
		{"gemini-unset", protocol.PresetGeminiID, "", "", "thinkingConfig", geminiCalls},
		{"gemini-on", protocol.PresetGeminiID, `,"thinkingEnabled":true,"thinkingEffort":"medium"`, `"thinkingLevel":"medium"`, "", geminiCalls},
		{"gemini-off", protocol.PresetGeminiID, `,"thinkingEnabled":false`, "", "thinkingConfig", geminiCalls},
		{"responses-unset", protocol.PresetResponsesID, "", "", `"reasoning":{`, responsesCalls},
		{"responses-on", protocol.PresetResponsesID, `,"thinkingEnabled":true,"thinkingEffort":"medium"`, "", "", responsesCalls},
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
			c, _ = agentContextWithID(http.MethodPatch, "/api/admin/agent/sessions/"+sessionID, sessionID, `{"settings":{"modelSourceId":"s1","modelName":"fake-model"`+test.thinking+`}}`)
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

// Agent 模型列表带上每个模型经协议模型策略解析出的思考能力；efforts 只列模型支持的档位。
func TestAgentModelsExposeThinkingCapabilities(t *testing.T) {
	s := newAgentIntegrationServer(t)
	var models []storage.Model
	for _, name := range []string{"gemini-2.5-flash", "gemini-3.1-pro", "mystery-model"} {
		models = append(models, storage.Model{ID: name, SourceID: "s1", Name: name, Platform: "custom:google-generate-content", Type: "llm", Enabled: true, Available: true, ToolsCapable: true, VisionCapable: true})
	}
	seedAgentSource(t, s, storage.ModelSource{ID: "s1", Name: "src", Platform: "custom:google-generate-content", Enabled: true}, models)
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := s.store.ListProtocolBindings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for index, test := range []struct{ model, want string }{
		{"gemini-2.5-flash", `{"kind":"budget","disable":true,"levels":[],"defaultMode":"auto","efforts":[]}`},
		{"gemini-3.1-pro", `{"kind":"level","disable":false,"levels":["low","medium","high"],"defaultEffort":"high","defaultMode":"enabled","efforts":["low","medium","high"]}`},
		{"mystery-model", `{"kind":"unknown","disable":false,"levels":[],"efforts":[]}`},
	} {
		status := checkAgentModel(t.Context(), service.View(), bindings, models[index])
		if !status.Available {
			t.Fatalf("%s is not available: %s %s", test.model, status.ReasonCode, status.Reason)
		}
		encoded, err := sonic.ConfigStd.Marshal(status.Reasoning)
		if err != nil || string(encoded) != test.want {
			t.Fatalf("%s reasoning = %s, want %s (%v)", test.model, encoded, test.want, err)
		}
	}
}

// 远程面新建会话继承最近会话的模型与思考设置。「关闭 + 空档位」在旧版也是
// 未设置时的缺省值，无法与显式关闭区分，继承时按未设置处理。
func TestRemoteAgentSessionInheritsThinkingSetting(t *testing.T) {
	on, off := true, false
	for _, test := range []struct {
		name, seedEffort, want, wantEffort string
		thinking                           *bool
	}{
		{name: "no-recent", want: "unset"},
		{name: "legacy-off", thinking: &off, want: "unset"},
		{name: "explicit-off", thinking: &off, seedEffort: "high", want: "off", wantEffort: "high"},
		{name: "on", thinking: &on, seedEffort: "low", want: "on", wantEffort: "low"},
		{name: "unset", want: "unset"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newAgentIntegrationServer(t)
			if test.name != "no-recent" {
				recent := agent.Settings{ModelSourceID: "s", ModelName: "m", ThinkingEnabled: test.thinking, ThinkingEffort: test.seedEffort}
				if _, err := s.store.CreateAgentSession(t.Context(), storage.AgentSessionUpsert{Mode: agent.ModeCreate, Settings: recent}); err != nil {
					t.Fatal(err)
				}
			}
			session, err := s.createRemoteAgentSession(t.Context(), "", agent.ModeCreate, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := thinkingLabel(session.Settings.ThinkingEnabled); got != test.want || session.Settings.ThinkingEffort != test.wantEffort {
				t.Fatalf("inherited thinking = %s %q, want %s %q", got, session.Settings.ThinkingEffort, test.want, test.wantEffort)
			}
		})
	}
}

// REST 远程面与 MCP、A2A 同一口径：未带设置的新会话继承最近会话；非法设置
// 得到 400；库里残留的 running 按引擎运行态对账；更新不存在的会话得到 404。
func TestRemoteRESTAgentSessionEndpoints(t *testing.T) {
	s := newAgentIntegrationServer(t)
	ctx := t.Context()
	recent, err := s.store.CreateAgentSession(ctx, storage.AgentSessionUpsert{Mode: agent.ModeCreate, Settings: agent.Settings{ModelSourceID: "s", ModelName: "m"}})
	if err != nil {
		t.Fatal(err)
	}

	c, rec := adminProtocolContext(http.MethodPost, "/api/agent/sessions", `{}`)
	s.remoteCreateAgentSession(ctx, c)
	flushTestResponse(c)
	settings := decodeAdminData(t, rec)["settings"].(map[string]any)
	if settings["modelSourceId"] != "s" || settings["modelName"] != "m" {
		t.Fatalf("REST session did not inherit the recent model: %v", settings)
	}

	c, rec = adminProtocolContext(http.MethodPost, "/api/agent/sessions", `{"settings":{"thinkingEffort":"bogus"}}`)
	s.remoteCreateAgentSession(ctx, c)
	flushTestResponse(c)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("an invalid effort created a session: status %d %s", rec.Code, rec.Body)
	}

	running := agent.StatusRunning
	if err := s.store.UpdateSessionState(ctx, recent.ID, agent.SessionStateUpdate{Status: &running}); err != nil {
		t.Fatal(err)
	}
	if _, total, err := s.listRemoteAgentSessions(ctx, remoteAgentListFilter{Status: agent.StatusRunning}); err != nil || total != 0 {
		t.Fatalf("a stale running session matched the running filter: total %d, err %v", total, err)
	}
	if session, _, err := s.getRemoteAgentSession(ctx, recent.ID); err != nil || session.Status != agent.StatusIdle {
		t.Fatalf("remote detail status = %q, err %v; want idle", session.Status, err)
	}

	c, rec = adminProtocolContext(http.MethodPatch, "/api/admin/agent/sessions/missing", `{}`)
	s.adminUpdateAgentSession(ctx, c)
	flushTestResponse(c)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("updating a missing session answered %d %s", rec.Code, rec.Body)
	}
}

func thinkingLabel(enabled *bool) string {
	switch {
	case enabled == nil:
		return "unset"
	case *enabled:
		return "on"
	}
	return "off"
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
