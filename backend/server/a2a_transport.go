package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	legacy "github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/errordetails"
	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/elysia-api/backend/agent"
	"github.com/elysia-api/backend/logging"
	"github.com/elysia-api/backend/protocol"
)

// --- a2a_transport.go ---

func a2aVersion(ctx context.Context, c *app.RequestContext) (a2a.ProtocolVersion, bool) {
	switch strings.TrimSpace(string(c.GetHeader("A2A-Version"))) {
	case "", "0.3":
		return a2av0.Version, true
	case "1.0":
		return a2a.Version, true
	default:
		c.AbortWithStatusJSON(http.StatusBadRequest, utils.H{"error": "unsupported A2A-Version (supported: 0.3, 1.0)"})
		return "", false
	}
}

func (s *Server) handleA2A(ctx context.Context, c *app.RequestContext) {
	version, ok := a2aVersion(ctx, c)
	if !ok {
		return
	}
	body, err := protocol.ReadBoundedBody(requestBody(c), agentMaxBodyBytes)
	if err != nil {
		status := http.StatusBadRequest
		var limit *protocol.ResourceLimitError
		if errors.As(err, &limit) {
			status = http.StatusRequestEntityTooLarge
		}
		c.String(status, "%s", err)
		return
	}
	c.Header("X-Accel-Buffering", "no")
	serveA2ARPC(ctx, c, s.a2aService(), version, body)
}

type a2aRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type a2aRPCError struct {
	Code    int                   `json:"code"`
	Message string                `json:"message"`
	Data    []*errordetails.Typed `json:"data,omitempty"`
}
type a2aRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *a2aRPCError    `json:"error,omitempty"`
}

func a2aRPCResult(id json.RawMessage, result any, err error) a2aRPCResponse {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	response := a2aRPCResponse{JSONRPC: "2.0", ID: id, Result: result}
	if err == nil {
		if result == nil {
			response.Result = json.RawMessage("null")
		}
		return response
	}
	code := -32603
	for _, entry := range []struct {
		code int
		err  error
	}{
		{-32700, a2a.ErrParseError}, {-32600, a2a.ErrInvalidRequest}, {-32601, a2a.ErrMethodNotFound}, {-32602, a2a.ErrInvalidParams},
		{-32001, a2a.ErrTaskNotFound}, {-32002, a2a.ErrTaskNotCancelable}, {-32003, a2a.ErrPushNotificationNotSupported},
		{-32004, a2a.ErrUnsupportedOperation}, {-32005, a2a.ErrUnsupportedContentType}, {-32006, a2a.ErrInvalidAgentResponse},
		{-32007, a2a.ErrExtendedCardNotConfigured},
		{-32000, a2a.ErrServerError}, {-32008, a2a.ErrExtensionSupportRequired}, {-32009, a2a.ErrVersionNotSupported},
		{-31401, a2a.ErrUnauthenticated}, {-31403, a2a.ErrUnauthorized},
	} {
		if errors.Is(err, entry.err) {
			code = entry.code
			break
		}
	}
	response.Result, response.Error = nil, &a2aRPCError{Code: code, Message: err.Error()}
	var detail *a2a.Error
	hasReason := false
	if errors.As(err, &detail) {
		if len(detail.Details) > 0 {
			response.Error.Data = append(response.Error.Data, errordetails.NewFromStruct(detail.Details))
		}
		for _, value := range detail.TypedDetails {
			if value == nil {
				continue
			}
			hasReason = hasReason || value.TypeURL == errordetails.ErrorInfoType
			response.Error.Data = append(response.Error.Data, value)
		}
	}
	if !hasReason {
		response.Error.Data = append(response.Error.Data, errordetails.NewErrorInfo(a2a.ErrorReason(err), a2a.ProtocolDomain, nil))
	}
	return response
}

func serveA2ARPC(ctx context.Context, c *app.RequestContext, handler a2asrv.RequestHandler, version a2a.ProtocolVersion, body []byte) {
	var request a2aRPCRequest
	if err := json.Unmarshal(body, &request); err != nil {
		failure := a2a.ErrParseError
		if json.Valid(body) {
			failure = a2a.ErrInvalidRequest
		}
		c.JSON(200, a2aRPCResult(nil, nil, failure))
		return
	}
	var id any
	if json.Unmarshal(request.ID, &id) != nil {
		c.JSON(200, a2aRPCResult(nil, nil, a2a.ErrInvalidRequest))
		return
	}
	switch id.(type) {
	case string, float64, nil:
	default:
		c.JSON(200, a2aRPCResult(nil, nil, a2a.ErrInvalidRequest))
		return
	}
	if request.JSONRPC != "2.0" || request.Method == "" {
		c.JSON(200, a2aRPCResult(request.ID, nil, a2a.ErrInvalidRequest))
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	metadata := make(map[string][]string)
	c.Request.Header.VisitAll(func(key, value []byte) {
		name := string(key)
		metadata[name] = append(metadata[name], string(value))
	})
	// SDK interceptors and handlers obtain service parameters through its
	// documented transport extension point, never through a Hertz context.
	ctx, _ = a2asrv.NewCallContext(ctx, a2asrv.NewServiceParams(metadata))
	result, events, err := dispatchA2ARPC(ctx, handler, version, request.Method, request.Params)
	if events == nil {
		c.JSON(200, a2aRPCResult(request.ID, result, err))
		return
	}
	w := startSSE(c)
	streamCtx := ctx
	// Iterator execution may block waiting for an Agent event. A bounded handoff
	// permits heartbeats while keeping all network access on this goroutine.
	results := make(chan a2aRPCResponse)
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		defer close(results)
		defer func() {
			if recovered := recover(); recovered != nil {
				logging.Error().Interface("panic", recovered).Msg("A2A stream panic")
				select {
				case <-streamCtx.Done():
				case results <- a2aRPCResult(request.ID, nil, a2a.ErrInternalError):
				}
			}
		}()
		for event, err := range events {
			var value any
			if err == nil {
				if version == a2av0.Version {
					value, err = a2av0.FromV1Event(event)
				} else {
					value = a2a.StreamResponse{Event: event}
				}
			}
			select {
			case <-streamCtx.Done():
				return
			case results <- a2aRPCResult(request.ID, value, err):
			}
			if err != nil {
				return
			}
		}
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if w.WriteKeepAlive() != nil {
				return
			}
		case response, ok := <-results:
			if !ok {
				return
			}
			encoded, err := json.Marshal(response)
			if err != nil || w.WriteEvent("", "", encoded) != nil {
				return
			}
		}
	}
}

func decodeA2AParams[T any](raw json.RawMessage) (*T, error) {
	var value T
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &value) != nil {
		return nil, a2a.ErrInvalidParams
	}
	return &value, nil
}

// The binding depends on the SDK's transport-independent interface, never on
// the application's task store, engine or concrete service implementation.
func dispatchA2ARPC(ctx context.Context, h a2asrv.RequestHandler, version a2a.ProtocolVersion, method string, raw json.RawMessage) (any, iter.Seq2[a2a.Event, error], error) {
	old := version == a2av0.Version
	if old {
		switch method {
		case "message/send", "message/stream":
			params, err := decodeA2AParams[legacy.MessageSendParams](raw)
			if err != nil {
				return nil, nil, err
			}
			req, err := a2av0.ToV1SendMessageRequest(params)
			if err != nil {
				return nil, nil, a2a.ErrInvalidParams
			}
			if method == "message/stream" {
				return nil, h.SendStreamingMessage(ctx, req), nil
			}
			result, err := h.SendMessage(ctx, req)
			if err != nil {
				return nil, nil, err
			}
			out, err := a2av0.FromV1Event(result)
			return out, nil, err
		case "tasks/get":
			params, err := decodeA2AParams[legacy.TaskQueryParams](raw)
			if err != nil {
				return nil, nil, err
			}
			result, err := h.GetTask(ctx, a2av0.ToV1GetTaskRequest(params))
			if err != nil {
				return nil, nil, err
			}
			return a2av0.FromV1Task(result), nil, nil
		case "tasks/cancel", "tasks/resubscribe":
			params, err := decodeA2AParams[legacy.TaskIDParams](raw)
			if err != nil {
				return nil, nil, err
			}
			if method == "tasks/resubscribe" {
				return nil, h.SubscribeToTask(ctx, a2av0.ToV1SubscribeToTaskRequest(params)), nil
			}
			result, err := h.CancelTask(ctx, a2av0.ToV1CancelTaskRequest(params))
			if err != nil {
				return nil, nil, err
			}
			return a2av0.FromV1Task(result), nil, nil
		case "tasks/pushNotificationConfig/get":
			req, err := decodeA2AParams[legacy.GetTaskPushConfigParams](raw)
			if err != nil {
				return nil, nil, err
			}
			result, err := h.GetTaskPushConfig(ctx, a2av0.ToV1GetTaskPushConfigRequest(req))
			if err != nil {
				return nil, nil, err
			}
			return a2av0.FromV1PushConfig(result), nil, nil
		case "tasks/pushNotificationConfig/set":
			req, err := decodeA2AParams[legacy.TaskPushConfig](raw)
			if err != nil {
				return nil, nil, err
			}
			result, err := h.CreateTaskPushConfig(ctx, a2av0.ToV1PushConfig(req))
			if err != nil {
				return nil, nil, err
			}
			return a2av0.FromV1PushConfig(result), nil, nil
		case "tasks/pushNotificationConfig/list":
			req, err := decodeA2AParams[legacy.ListTaskPushConfigParams](raw)
			if err != nil {
				return nil, nil, err
			}
			result, err := h.ListTaskPushConfigs(ctx, a2av0.ToV1ListTaskPushConfigRequest(req))
			if err != nil {
				return nil, nil, err
			}
			return a2av0.FromV1PushConfigs(result.Configs), nil, nil
		case "tasks/pushNotificationConfig/delete":
			req, err := decodeA2AParams[legacy.DeleteTaskPushConfigParams](raw)
			if err != nil {
				return nil, nil, err
			}
			return nil, nil, h.DeleteTaskPushConfig(ctx, a2av0.ToV1DeleteTaskPushConfigRequest(req))
		case "agent/getAuthenticatedExtendedCard":
			result, err := h.GetExtendedAgentCard(ctx, &a2a.GetExtendedAgentCardRequest{})
			if err != nil {
				return nil, nil, err
			}
			return a2av0.FromV1AgentCard(result), nil, nil
		default:
			return nil, nil, a2a.ErrMethodNotFound
		}
	}
	switch method {
	case "SendMessage", "SendStreamingMessage":
		req, err := decodeA2AParams[a2a.SendMessageRequest](raw)
		if err != nil {
			return nil, nil, err
		}
		if method == "SendStreamingMessage" {
			return nil, h.SendStreamingMessage(ctx, req), nil
		}
		result, err := h.SendMessage(ctx, req)
		if err != nil {
			return nil, nil, err
		}
		return a2a.StreamResponse{Event: result}, nil, nil
	case "GetTask":
		req, err := decodeA2AParams[a2a.GetTaskRequest](raw)
		if err != nil {
			return nil, nil, err
		}
		result, err := h.GetTask(ctx, req)
		return result, nil, err
	case "ListTasks":
		req, err := decodeA2AParams[a2a.ListTasksRequest](raw)
		if err != nil {
			return nil, nil, err
		}
		result, err := h.ListTasks(ctx, req)
		return result, nil, err
	case "CancelTask":
		req, err := decodeA2AParams[a2a.CancelTaskRequest](raw)
		if err != nil {
			return nil, nil, err
		}
		result, err := h.CancelTask(ctx, req)
		return result, nil, err
	case "SubscribeToTask":
		req, err := decodeA2AParams[a2a.SubscribeToTaskRequest](raw)
		if err != nil {
			return nil, nil, err
		}
		return nil, h.SubscribeToTask(ctx, req), nil
	case "GetTaskPushNotificationConfig":
		req, err := decodeA2AParams[a2a.GetTaskPushConfigRequest](raw)
		if err != nil {
			return nil, nil, err
		}
		result, err := h.GetTaskPushConfig(ctx, req)
		return result, nil, err
	case "CreateTaskPushNotificationConfig":
		req, err := decodeA2AParams[a2a.PushConfig](raw)
		if err != nil {
			return nil, nil, err
		}
		result, err := h.CreateTaskPushConfig(ctx, req)
		return result, nil, err
	case "ListTaskPushNotificationConfigs":
		req, err := decodeA2AParams[a2a.ListTaskPushConfigRequest](raw)
		if err != nil {
			return nil, nil, err
		}
		result, err := h.ListTaskPushConfigs(ctx, req)
		return result, nil, err
	case "DeleteTaskPushNotificationConfig":
		req, err := decodeA2AParams[a2a.DeleteTaskPushConfigRequest](raw)
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, h.DeleteTaskPushConfig(ctx, req)
	case "GetExtendedAgentCard":
		result, err := h.GetExtendedAgentCard(ctx, &a2a.GetExtendedAgentCardRequest{})
		return result, nil, err
	default:
		return nil, nil, a2a.ErrMethodNotFound
	}
}

// --- a2a_agent.go ---

type a2aIncomingMessage struct {
	MessageID string
	TaskID    a2a.TaskID
	ContextID string
	Text      string
	Decision  *agentApprovalDecision
}

type agentApprovalDecision struct {
	Approved *bool  `json:"approved"`
	Answer   string `json:"answer"`
	Note     string `json:"note"`
	APIKey   string `json:"apiKey"`
	BaseURL  string `json:"baseUrl"`
}

// The SDK parses the wire union. This adapter only interprets gateway-specific
// approval data, preserving the difference between missing approved and false.
func parseA2AMessage(message *a2a.Message) (a2aIncomingMessage, error) {
	out := a2aIncomingMessage{MessageID: message.ID, TaskID: message.TaskID, ContextID: message.ContextID}
	var texts []string
	for _, part := range message.Parts {
		if part == nil {
			return out, a2a.ErrInvalidParams
		}
		switch content := part.Content.(type) {
		case a2a.Text:
			if strings.TrimSpace(string(content)) != "" {
				texts = append(texts, string(content))
			}
		case a2a.Data:
			encoded, err := sonic.ConfigStd.Marshal(content.Value)
			if err != nil {
				return out, a2a.ErrInvalidParams
			}
			var decision agentApprovalDecision
			if err := sonic.ConfigStd.Unmarshal(encoded, &decision); err != nil {
				return out, a2a.NewError(a2a.ErrInvalidParams, "invalid approval data")
			}
			out.Decision = &decision
		default:
			return out, a2a.ErrUnsupportedContentType
		}
	}
	out.Text = strings.Join(texts, "\n")
	return out, nil
}

func a2aResumeDecision(session *agent.Session, message a2aIncomingMessage) (agent.ApprovalDecision, error) {
	decision := agent.ApprovalDecision{Note: strings.TrimSpace(message.Text)}
	if data := message.Decision; data != nil {
		if data.Approved != nil {
			decision.Approved = *data.Approved
		}
		decision.Answer, decision.APIKey, decision.BaseURL = data.Answer, data.APIKey, data.BaseURL
		if data.Note != "" {
			decision.Note = data.Note
		}
	}
	if session.PendingAction != nil && session.PendingAction.Kind == agent.PendingKindQuestion {
		if decision.Answer == "" {
			decision.Answer = strings.TrimSpace(message.Text)
		}
		if decision.Answer == "" {
			return decision, fmt.Errorf("提问型任务需要文本作答（或 data part 的 answer 字段）")
		}
		return decision, nil
	}
	if message.Decision == nil || message.Decision.Approved == nil {
		return decision, fmt.Errorf("审批/方案确认必须在 data part 显式携带 {\"approved\": true|false}")
	}
	return decision, nil
}

// The engine owns detached turn lifetime. A disconnected SDK stream stops its
// subscription; this watcher keeps collecting so GetTask/reconnection work.
func (h *a2aService) watch(entry *a2aTaskEntry, events <-chan agent.Event) {
	defer close(entry.roundDone)
	entry.setStatus(a2a.TaskStateWorking, "")
	outcome := collectRemoteTurn(entry.contextID, events, func(event agent.Event) {
		switch event.Type {
		case agent.EventStatus:
			entry.setStatus(a2a.TaskStateWorking, event.Text)
		case agent.EventToolCall:
			entry.setStatus(a2a.TaskStateWorking, fmt.Sprintf("调用工具 %s", event.Name))
		case agent.EventToolResult:
			state := "完成"
			if event.Result != nil && !event.Result.OK {
				state = "失败"
			}
			entry.setStatus(a2a.TaskStateWorking, fmt.Sprintf("工具 %s %s", event.Name, state))
		case agent.EventPlanUpdated:
			entry.setStatus(a2a.TaskStateWorking, "工作方案已更新")
		}
	})
	switch {
	case outcome.Error != "":
		entry.setStatus(a2a.TaskStateFailed, outcome.Error)
	case outcome.Pending != nil:
		entry.setStatus(a2a.TaskStateInputRequired, a2aPendingSummary(outcome.Pending))
	default:
		if outcome.Reply != "" {
			entry.append(&a2a.TaskArtifactUpdateEvent{TaskID: entry.id, ContextID: entry.contextID, LastChunk: true,
				Artifact: &a2a.Artifact{ID: "reply", Name: "assistant-reply", Parts: a2a.ContentParts{
					a2a.NewTextPart(outcome.Reply),
					a2a.NewDataPart(map[string]any{"rounds": outcome.Rounds, "model": outcome.Model, "durationMs": outcome.DurationMs}),
				}}})
		}
		entry.setStatus(a2a.TaskStateCompleted, "")
	}
}

func a2aPendingSummary(pending *agent.PendingAction) string {
	if pending == nil {
		return "等待输入"
	}
	switch pending.Kind {
	case agent.PendingKindQuestion:
		if pending.Question == nil {
			return "等待回答（问题详情缺失）"
		}
		summary := "等待回答：" + pending.Question.Question
		if len(pending.Question.Options) > 0 {
			labels := make([]string, 0, len(pending.Question.Options))
			for _, option := range pending.Question.Options {
				labels = append(labels, option.Label)
			}
			summary += "（选项：" + strings.Join(labels, " / ") + "）"
		}
		return summary
	case agent.PendingKindPlan:
		return fmt.Sprintf("等待方案确认（%d 步）：用 data part {\"approved\": true|false} 回复；拒绝可在文本里附修改意见", len(pending.Plan))
	default:
		names := make([]string, 0, len(pending.Calls))
		for _, call := range pending.Calls {
			names = append(names, call.Name)
		}
		summary := "等待审批"
		if pending.Reason != "" {
			summary += "：" + pending.Reason
		}
		if len(names) > 0 {
			summary += "（工具：" + strings.Join(names, "、") + "）"
		}
		return summary + "；用 data part {\"approved\": true|false} 回复"
	}
}

// --- a2a_card.go ---

func (s *Server) handleAgentCard(ctx context.Context, c *app.RequestContext) {
	version, ok := a2aVersion(ctx, c)
	if !ok {
		return
	}
	base := strings.TrimRight(s.publicBaseURL(ctx, c), "/")
	card := &a2a.AgentCard{
		Name: "Elysia API Gateway Agent", Version: "1.0.0",
		Description:       "Elysia API 网关内置智能体的远程运维面：通过任务驱动网关配置与诊断。",
		Capabilities:      a2a.AgentCapabilities{Streaming: true},
		DefaultInputModes: []string{"text/plain"}, DefaultOutputModes: []string{"text/plain", "application/json"},
		Provider: &a2a.AgentProvider{Org: "Elysia API", URL: base},
		SupportedInterfaces: []*a2a.AgentInterface{
			{URL: base + "/a2a", ProtocolBinding: a2a.TransportProtocolJSONRPC, ProtocolVersion: a2a.Version},
			{URL: base + "/a2a", ProtocolBinding: a2a.TransportProtocolJSONRPC, ProtocolVersion: a2av0.Version},
		},
		SecuritySchemes:      a2a.NamedSecuritySchemes{"bearerAuth": a2a.HTTPAuthSecurityScheme{Scheme: "bearer", Description: "网关签发的 API Key（需 agent 作用域）"}},
		SecurityRequirements: a2a.SecurityRequirementsOptions{{"bearerAuth": {}}},
		Skills: []a2a.AgentSkill{{ID: "elysia-gateway-ops", Name: "网关运维与远程配置",
			Description: "驱动 Elysia API 网关内置 AI 助手：配置模型源/模型组/API Key/自定义协议、拉取模型列表、查询用量与排障。等待审批时任务进入 input-required，用带 data part（approved/answer/note）的消息续发即可恢复。",
			Tags:        []string{"gateway", "configuration", "ops", "ai-agent"}, InputModes: []string{"text/plain"}, OutputModes: []string{"text/plain", "application/json"},
		}},
	}
	if version == a2av0.Version {
		producer := a2av0.NewStaticAgentCardProducer(card).(a2asrv.AgentCardJSONProducer)
		body, err := producer.CardJSON(ctx)
		if err != nil {
			c.String(500, "%s", err)
			return
		}
		c.Data(200, "application/json", body)
	} else {
		c.JSON(200, card)
	}
}

// --- a2a_tasks.go ---

const a2aRegistryLimit = 512

// Bounded, process-local mapping of gateway turns to SDK tasks. Published SDK
// events and their nested values are immutable; snapshots copy mutable slices.
type a2aTaskEntry struct {
	id                a2a.TaskID
	contextID         string
	registrationOrder uint64
	execution         sync.Mutex    // serializes approval resumption and cancellation
	roundDone         chan struct{} // guarded by execution once the entry is published
	mu                sync.Mutex
	task              a2a.Task
	events            []a2a.Event
	changed           chan struct{} // broadcast to every subscriber, not just one waiter
}

func (e *a2aTaskEntry) snapshot() *a2a.Task {
	e.mu.Lock()
	defer e.mu.Unlock()
	copy := e.task
	copy.Artifacts = slices.Clone(e.task.Artifacts)
	copy.History = slices.Clone(e.task.History)
	return &copy
}

func (e *a2aTaskEntry) append(event a2a.Event) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.task.Status.State.Terminal() {
		return false
	}
	switch event := event.(type) {
	case *a2a.TaskStatusUpdateEvent:
		e.task.Status = event.Status
	case *a2a.TaskArtifactUpdateEvent:
		e.task.Artifacts = append(e.task.Artifacts, event.Artifact)
	}
	e.events = append(e.events, event)
	close(e.changed)
	e.changed = make(chan struct{})
	return true
}

func (e *a2aTaskEntry) setStatus(state a2a.TaskState, text string) bool {
	info := a2a.TaskInfo{TaskID: e.id, ContextID: e.contextID}
	var message *a2a.Message
	if text != "" {
		message = a2a.NewMessageForTask(a2a.MessageRoleAgent, info, a2a.NewTextPart(text))
	}
	return e.append(a2a.NewStatusUpdateEvent(info, state, message))
}

func (e *a2aTaskEntry) follow(ctx context.Context, cursor int, stopOnInput bool) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		for {
			if err := ctx.Err(); err != nil {
				yield(nil, err)
				return
			}
			e.mu.Lock()
			events := slices.Clone(e.events[cursor:])
			state, changed := e.task.Status.State, e.changed
			e.mu.Unlock()
			for _, event := range events {
				cursor++
				if !yield(event, nil) {
					return
				}
				if update, ok := event.(*a2a.TaskStatusUpdateEvent); ok && stopOnInput && update.Status.State == a2a.TaskStateInputRequired {
					return
				}
			}
			if state.Terminal() {
				return
			}
			select {
			case <-ctx.Done():
				yield(nil, ctx.Err())
				return
			case <-changed:
			}
		}
	}
}

func (h *a2aService) find(id a2a.TaskID) *a2aTaskEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.tasks[id]
}

func (h *a2aService) register(id a2a.TaskID, contextID string, running bool) *a2aTaskEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	if entry := h.tasks[id]; entry != nil {
		return entry
	}
	if len(h.tasks) >= a2aRegistryLimit {
		var oldest *a2aTaskEntry
		var oldestTerminal bool
		for _, entry := range h.tasks {
			entry.mu.Lock()
			terminal := entry.task.Status.State.Terminal()
			entry.mu.Unlock()
			if oldest == nil || (terminal && !oldestTerminal) ||
				(terminal == oldestTerminal && entry.registrationOrder < oldest.registrationOrder) {
				oldest, oldestTerminal = entry, terminal
			}
		}
		delete(h.tasks, oldest.id)
		for id, run := range h.messages {
			if run.entry == oldest {
				delete(h.messages, id)
			}
		}
	}
	// Registration order is assigned under mu, independent of clock resolution
	// and adjustments. Reusing a task must not renew its place in the registry.
	h.nextTaskOrder++
	now := time.Now().UTC()
	entry := &a2aTaskEntry{id: id, contextID: contextID, registrationOrder: h.nextTaskOrder, changed: make(chan struct{}), roundDone: make(chan struct{}),
		task: a2a.Task{ID: id, ContextID: contextID, Status: a2a.TaskStatus{State: a2a.TaskStateWorking, Timestamp: &now}}}
	if !running {
		close(entry.roundDone)
	}
	h.tasks[id] = entry
	return entry
}

func (h *a2aService) supersede(contextID string, keep a2a.TaskID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, entry := range h.tasks {
		if id != keep && entry.contextID == contextID {
			entry.setStatus(a2a.TaskStateFailed, "已被同会话的新任务取代")
		}
	}
}
