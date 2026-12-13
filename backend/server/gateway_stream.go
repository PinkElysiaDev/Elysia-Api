package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/elysia-api/backend/internal/eventstream"
	"github.com/elysia-api/backend/internal/routing"
	"github.com/elysia-api/backend/protocol"
	"github.com/hertz-contrib/websocket"
)

// --- gateway_stream.go ---

const gatewayStreamErrorTrailer = "X-Elysia-Stream-Error"

// gatewayStream owns the state for one upstream response. It never resubmits
// generation; source accounting and client projection have distinct replays.
type gatewayStream struct {
	server             *Server
	context            *app.RequestContext
	ctx                context.Context
	writer             network.ExtWriter
	writeFrame         func(protocol.Value) error
	record             *usageRecord
	plan               *gatewayResponsePlan
	candidate          gatewayCandidate
	limits             protocol.Limits
	options            protocol.EvaluationContext
	route              protocol.ConversionContext
	source             *protocolSourceStream
	collector          *protocol.ResponseCollector
	replay             *protocol.EventReplay
	finalValidation    *protocol.WireStreamValidation
	eventState         *protocol.ConversionEventState
	frameValidation    *protocol.WireValidationScope
	projectedBuf       [2]protocol.EventInvocation
	hasFlushed         bool
	terminalFailure    error
	deliveryFailure    error
	isFailureDelivered bool
}

func checkGatewayStreamDirections(ctx context.Context, view protocol.RegistryView, source, target *protocol.Compiled) error {
	if err := view.CheckDocumentRevision(ctx, source, protocol.DecodeEvent); err != nil {
		return err
	}
	if err := view.CheckDocumentRevision(ctx, target, protocol.EncodeEvent); err != nil {
		return err
	}
	if !source.Supports(protocol.DecodeEvent) {
		return gatewayIssue(source.Identity(), protocol.UnsupportedCapability, "/mapping/directions/decode_event", "source cannot decode stream events")
	}
	if !target.Supports(protocol.EncodeEvent) {
		return gatewayIssue(target.Identity(), protocol.UnsupportedCapability, "/mapping/directions/encode_event", "target cannot encode stream events")
	}
	return nil
}

func (s *Server) forwardGatewayStream(ctx context.Context, c *app.RequestContext, record *usageRecord, plan *gatewayResponsePlan, candidate gatewayCandidate, response *http.Response) error {
	if candidate.continuation != nil {
		defer candidate.continuation.binding.Release()
	}
	limits := plan.ingress.ResourceLimits()
	operationOptions, err := (protocol.EvaluationContext{Scope: candidate.scope}).WithOperation(record.RequestID, record.StartedAt.Unix())
	if err != nil {
		return err
	}
	options := operationOptions
	options.State, options.Diagnostics = protocol.NewEvaluationState(), &protocol.DiagnosticSink{}
	defer options.State.Release()
	options.ClientOutput = plan.clientOutput
	defer func() { record.appendConversionIssues(options.Diagnostics.Issues()) }()
	route := candidate.conversionContext(plan.ingress, true).WithOperation(operationOptions).WithOwnedInput()
	route.Delivery = protocol.NewDeliveryState()
	var collector *protocol.ResponseCollector
	if candidate.continuation != nil {
		candidate.continuation.sink = options.Diagnostics
		collector, err = protocol.NewResponseCollector(candidate.sourceEventTarget(), limits)
		if err != nil {
			return err
		}
		defer collector.Release()
		options = options.WithContinuation(candidate.continuation.binding)
		route = route.WithContinuation(candidate.continuation.binding, candidate.continuation.requireCarrier)
	}
	options = options.WithConversion(candidate.conversion, route)
	eventState := protocol.NewConversionEventState(candidate.conversion, route)
	defer eventState.Release()
	if options.ClientOutput == nil {
		options.ClientOutput = &protocol.ClientOutput{}
	}
	target := plan.ingress.Target(protocol.EncodeEvent, candidate.scope)
	replay, err := protocol.NewEventReplay(target, limits)
	if err != nil {
		return err
	}
	defer replay.Release()
	finalValidation, err := plan.ingress.NewWireStreamValidation(candidate.scope)
	if err != nil {
		return err
	}
	defer finalValidation.Release()
	sourceOptions := options
	if !protocol.CanPreserveNative(protocol.Provenance{Protocol: candidate.compiled.Identity(), Direction: protocol.DecodeEvent, Scope: candidate.scope}, target) {
		sourceOptions = sourceOptions.WithCrossProtocolStream()
	}
	options = options.WithOutputStream(finalValidation).WithClientModel(plan.clientModel)
	stream := &gatewayStream{server: s, context: c, ctx: ctx, record: record, plan: plan, candidate: candidate,
		limits: limits, options: options, route: route,
		collector: collector, replay: replay, eventState: eventState,
		finalValidation: finalValidation, frameValidation: protocol.NewWireValidationScope()}
	stream.source, err = newProtocolSourceStream(ctx, candidate, route, sourceOptions, record, stream.consumeSourceFrame)
	if err != nil {
		return err
	}
	if err := stream.bindBudget(); err != nil {
		stream.source.release()
		return err
	}
	c.Header("Content-Type", protocol.TransportContentType(plan.operation.Transport))
	c.Header("Cache-Control", "no-cache")
	c.Header("Trailer", gatewayStreamErrorTrailer)
	stream.writer = startStream(c)
	record.ResponseExecution = "vm"
	err = protocol.ReadFrames(ctx, response.Body, candidate.operation, candidate.compiled.ResourceLimits().BufferBytes, stream.source.Push)
	return stream.finish(err)
}

func (stream *gatewayStream) bindBudget() error {
	budget := protocol.NewObservedStreamBudget(stream.ctx, stream.limits)
	if err := budget.Bind(stream.options.State, stream.source.state, stream.source.wireValidation, stream.source.replay, stream.finalValidation, stream.replay, stream.eventState); err != nil {
		return err
	}
	if stream.collector != nil {
		return budget.Bind(stream.collector, stream.candidate.continuation.binding)
	}
	return nil
}

func (stream *gatewayStream) emit(value protocol.Value) error {
	return stream.emitWithOptions(value, stream.options)
}

func (stream *gatewayStream) emitWithOptions(value protocol.Value, options protocol.EvaluationContext) error {
	if err := stream.ctx.Err(); err != nil {
		return err
	}
	if stream.deliveryFailure != nil {
		return stream.deliveryFailure
	}
	if stream.writeFrame == nil {
		var err error
		stream.writeFrame, err = protocol.NewObservedFrameWriter(stream.ctx, stream.writer, stream.plan.operation)
		if err != nil {
			return err
		}
	}
	if stream.record.FirstByteMs == 0 {
		stream.record.FirstByteMs = time.Since(stream.record.StartedAt).Milliseconds()
	}
	before := value
	value, err := stream.candidate.conversion.TransformWire(stream.ctx, value, stream.route, stream.options.Diagnostics)
	if err != nil {
		return err
	}
	var single [1]protocol.Value
	single[0] = value
	frames := single[:]
	var originals []protocol.Value
	continuation := stream.candidate.continuation
	options = options.WithDocumentInstructions()
	if continuation != nil {
		prior, inserted, err := stream.plan.ingress.EncodeContinuationTransformedFrames(stream.ctx, before, value, options)
		if err != nil {
			if continuation.binding.HasPending() {
				stream.discardPendingDelivery(err)
			}
			return err
		}
		if inserted != nil {
			frames = inserted
			originals = prior
		}
	}
	for index, frame := range frames {
		original := before
		if originals != nil {
			original = originals[index]
		}
		err := stream.finalValidation.ConsumeTransformed(stream.ctx, original, frame, options)
		if err == nil && frame.Len() > stream.limits.BufferBytes {
			err = protocol.IssuesError([]protocol.ConversionIssue{{Code: protocol.LimitExceeded, Severity: protocol.SeverityError, Stage: "continuation", Path: "/frame", Reason: "frame including continuation carriers exceeds target buffer limit"}})
		}
		if err != nil {
			if originals != nil {
				stream.discardPendingDelivery(err)
			}
			return err
		}
	}
	if originals != nil {
		if err := continuation.binding.CheckPendingDelivery(); err != nil {
			stream.discardPendingDelivery(err)
			return err
		}
	}
	for _, frame := range frames {
		if err := stream.writeFrame(frame); err != nil {
			return stream.abortDelivery(err, deliveryWrite)
		}
	}
	if len(frames) == 0 {
		return nil
	}
	if err := stream.writer.Flush(); err != nil {
		return stream.abortDelivery(err, deliveryFlush)
	}
	stream.hasFlushed = true
	if err := stream.finalValidation.CommitDelivery(); err != nil {
		stream.discardPendingDelivery(err)
		return err
	}
	if continuation != nil {
		if err := continuation.binding.CommitDelivery(); err != nil {
			stream.discardPendingDelivery(err)
			return err
		}
	}
	return nil
}

func (stream *gatewayStream) consumeSourceFrame(decoded *protocol.EventFrame, accepted []int, metadata protocol.Object) error {
	stream.options.Values = metadata
	sourceEvents := decoded.Events
	if len(accepted) != len(sourceEvents) {
		filtered := make([]protocol.Event, 0, len(accepted))
		for _, index := range accepted {
			filtered = append(filtered, sourceEvents[index])
		}
		sourceEvents = filtered
	}
	route, err := stream.candidate.conversion.WithFrameUsage(stream.route, sourceEvents)
	if err != nil {
		return err
	}
	projected := stream.projectedBuf[:0]
	for ordinal, event := range sourceEvents {
		event, err = stream.captureContinuation(event)
		if err != nil {
			return err
		}
		queued, err := stream.eventState.PushFrame(stream.ctx, event, stream.options, route)
		if err != nil {
			return err
		}
		for _, invocation := range queued {
			next, err := stream.candidate.conversion.Event(stream.ctx, invocation.Event, invocation.Route, stream.options.Diagnostics)
			if err != nil {
				return err
			}
			if shouldApplyClientModelAlias(next.Response, stream.plan.clientModel) {
				aliased := *next.Response
				aliased.Model = stream.plan.clientModel
				next.Response = &aliased
			}
			replayFrame := decoded
			if stream.eventState.Buffered || len(queued) != 1 {
				replayFrame = nil
			}
			keep, err := replayFrame.ConsumeEvent(stream.replay, accepted[ordinal], next)
			if err != nil {
				if len(projected) != 0 && !stream.candidate.conversion.HasPhase(protocol.ConversionEvent) && !stream.eventState.Buffered {
					if prefixErr := stream.plan.ingress.CheckProjectedEventPrefix(stream.ctx, projected, stream.options); prefixErr != nil {
						return prefixErr
					}
				}
				return err
			}
			if keep {
				invocation.Event = next
				projected = append(projected, invocation)
			}
		}
	}
	if len(decoded.Events) != 0 && len(projected) == 0 {
		clear(projected)
		return nil
	}
	if stream.eventState.Buffered {
		decoded = nil
	}
	stream.frameValidation.Reset()
	frameOptions := stream.options.WithSharedWireValidationScope(stream.frameValidation)
	frames, err := stream.plan.ingress.EncodeProjectedEvents(stream.ctx, decoded, projected, frameOptions)
	clear(projected)
	if err != nil {
		return err
	}
	for _, frame := range frames {
		if err := stream.emitWithOptions(frame.Value, frame.DeliveryOptions(frameOptions)); err != nil {
			return err
		}
		stream.isFailureDelivered = stream.isFailureDelivered || frame.TerminalFailure
	}
	return nil
}

func (stream *gatewayStream) captureContinuation(event protocol.Event) (protocol.Event, error) {
	if stream.collector == nil {
		return event, nil
	}
	if event.Type == protocol.OperationFailed || event.Type == protocol.OperationCancelled {
		stream.collector.Release()
		stream.collector = nil
		return event, nil
	}
	if _, _, err := stream.collector.Consume(event); err != nil {
		return event, err
	}
	continuation := stream.candidate.continuation
	node, ordinal, complete, err := stream.collector.CompletedNode(event)
	if err != nil {
		return event, err
	}
	if complete {
		if err := stream.server.captureContinuationNode(stream.ctx, continuation, node, ordinal); err != nil {
			return event, err
		}
	}
	if event.Type == protocol.ResponseFinished {
		response, err := stream.collector.Finish()
		if err != nil {
			return event, err
		}
		if err := stream.server.captureContinuationResponse(stream.ctx, continuation, response); err != nil {
			return event, err
		}
	}
	return stream.collector.BindContinuationEvent(event, continuation.binding)
}

func (stream *gatewayStream) emitLateFailure(cause error) error {
	return emitEncodedFailure(stream.context, func(failure protocol.Value) ([]protocol.Value, error) {
		return stream.plan.ingress.EncodeFrames(stream.ctx, protocol.Event{
			SchemaVersion: protocol.ProtocolCoreVersion, Type: protocol.OperationFailed, Error: failure,
		}, stream.options)
	}, stream.emit, cause)
}

func (stream *gatewayStream) abortDelivery(err error, phase string) error {
	stream.discardPendingDelivery(wrapDownstreamError(err, phase))
	return stream.deliveryFailure
}

func (stream *gatewayStream) discardPendingDelivery(err error) {
	stream.deliveryFailure = err
	stream.finalValidation.AbortDelivery()
	if continuation := stream.candidate.continuation; continuation != nil {
		continuation.binding.AbortDelivery()
	}
}

func (stream *gatewayStream) finish(err error) error {
	err = stream.source.Finish(err)
	stream.terminalFailure = stream.source.terminalFailure
	if err == nil {
		err = stream.eventState.Finish()
	}
	if err == nil {
		err = stream.replay.Finish()
	}
	if err == nil {
		var frames []protocol.Value
		frames, err = stream.plan.ingress.FinishEvents(stream.ctx, stream.options)
		if err == nil {
			for _, frame := range frames {
				if writeErr := stream.emit(frame); writeErr != nil {
					err = writeErr
					break
				}
			}
		}
	}
	if err == nil {
		err = stream.finalValidation.Finish()
	}
	if err == nil && stream.candidate.continuation != nil {
		err = stream.candidate.continuation.binding.Finish()
	}
	if err != nil {
		err = errors.Join(stream.terminalFailure, err)
		var deliveryFailure *downstreamWriteError
		if stream.ctx.Err() != nil || errors.As(err, &deliveryFailure) {
			// The delivery owner will record this failure. A closed/cancelled
			// stream cannot consume another projected terminal event.
			return err
		}
		if stream.deliveryFailure != nil && responseCommitted(stream.context) {
			stream.context.Response.Header.Trailer().Set(gatewayStreamErrorTrailer, "protocol_stream_error")
			return err
		}
		if stream.isFailureDelivered {
			// A provider failure already ended the client's event lifecycle.
			// Reject an invalid tail without replacing the original cause or
			// attempting a second terminal. Both errors remain inspectable.
			stream.context.Response.Header.Trailer().Set(gatewayStreamErrorTrailer, "protocol_stream_error")
			return err
		}
		if writeErr := stream.emitLateFailure(err); writeErr != nil {
			return writeErr
		}
		return err
	}
	if stream.terminalFailure != nil {
		// The provider's error has already been delivered and validated. Keep
		// usage tails, record a failed call, and never append a second error or
		// a synthetic success marker to that native/projected terminal.
		stream.context.Response.Header.Trailer().Set(gatewayStreamErrorTrailer, "protocol_stream_error")
		return stream.terminalFailure
	}
	if stream.plan.operation.Framing != nil && len(stream.plan.operation.Framing.Done) > 0 {
		// Done lists accepted alternatives; output uses the first canonical marker.
		marker := stream.plan.operation.Framing.Done[0]
		if stream.plan.operation.Transport == protocol.SSE {
			if err := eventstream.Write(stream.writer, "", marker); err != nil {
				return stream.abortDelivery(err, deliveryWrite)
			}
		} else if _, err := fmt.Fprintln(stream.writer, marker); err != nil {
			return stream.abortDelivery(err, deliveryWrite)
		}
	} else if stream.hasFlushed {
		return nil
	}
	if err := stream.writer.Flush(); err != nil {
		return stream.abortDelivery(err, deliveryFlush)
	}
	return nil
}

func emitEncodedFailure(c *app.RequestContext, encode func(protocol.Value) ([]protocol.Value, error), emit func(protocol.Value) error, cause error) error {
	if !responseCommitted(c) {
		return nil
	}
	c.Response.Header.Trailer().Set(gatewayStreamErrorTrailer, "protocol_stream_error")
	errorValue, encodeErr := protocol.EncodeValue(map[string]string{"category": "upstream", "message": cause.Error()})
	if encodeErr != nil {
		return fmt.Errorf("%w; downstream error frame: %v", cause, encodeErr)
	}
	frames, encodeErr := encode(errorValue)
	if encodeErr != nil {
		return fmt.Errorf("%w; downstream error frame: %v", cause, encodeErr)
	}
	for _, frame := range frames {
		if writeErr := emit(frame); writeErr != nil {
			return fmt.Errorf("%w; downstream error frame: %v", cause, writeErr)
		}
	}
	return nil
}

// --- gateway_usage.go ---

const estimatedFileBlockBytes = 1024

func (s *Server) estimateProtocolTokens(request *protocol.Request) int {
	return s.estimateProtocolInputTokens(request) + s.estimateProtocolOutputTokens(request.Parameters["max_output_tokens"])
}

func (s *Server) estimateProtocolOutputTokens(limit protocol.Value) int {
	output := s.config.GetUsageConfig().DefaultOutputTokenEstimate
	var budget int
	if !limit.IsZero() && limit.Decode(&budget) == nil && budget > 0 {
		output = budget
	}
	return output
}

func (s *Server) estimateProtocolInputTokens(request *protocol.Request) int {
	return s.estimateProtocolContentTokens(slices.Values(request.Content), slices.Values(request.Tools))
}

func (s *Server) estimateProtocolContentTokens(nodes iter.Seq[protocol.Node], tools iter.Seq[protocol.Tool]) int {
	settings := s.config.GetUsageConfig()
	textChars, mediaTokens := 0, 0
	var visit func(iter.Seq[protocol.Node])
	visit = func(nodes iter.Seq[protocol.Node]) {
		for node := range nodes {
			switch node.Kind {
			case protocol.ImageNode, protocol.AudioNode, protocol.VideoNode:
				mediaTokens += settings.ImageInputTokenEstimate
			case protocol.DocumentNode:
				fileKB := 1
				if payload, err := node.Payload.ReadObject(); err == nil {
					var content string
					if value := payload["data"]; !value.IsZero() && value.Decode(&content) == nil {
						fileKB = max(1, (len(content)+estimatedFileBlockBytes-1)/estimatedFileBlockBytes)
					}
				}
				mediaTokens += fileKB * settings.FileInputTokenEstimatePerKB
			default:
				// Structured tool-result children are the same content as Payload.
				if len(node.Children) == 0 {
					textChars += estimateValueChars(node.Payload)
				}
			}
			textChars += estimateValueChars(node.Name)
			if node.Input != nil {
				textChars += estimateValueChars(node.Input.Value)
			}
			visit(slices.Values(node.Children))
			visit(slices.Values(node.ReasoningContent))
		}
	}
	visit(nodes)
	for tool := range tools {
		textChars += estimateValueChars(tool.Name) + estimateValueChars(tool.Description) + estimateValueChars(tool.InputSchema)
	}
	return (textChars+settings.CharsPerToken-1)/settings.CharsPerToken + mediaTokens
}

func estimateValueChars(value protocol.Value) int {
	if value.IsZero() || value.IsNull() {
		return 0
	}
	var text string
	if value.Decode(&text) == nil {
		return utf8.RuneCountInString(text)
	}
	return utf8.RuneCount(value.Bytes())
}

// appendConversionIssues merges request diagnostics into the record, keeping
// exact repeats quiet without hiding distinct stages, rules or failures.
func (record *usageRecord) appendConversionIssues(issues []protocol.ConversionIssue) {
	record.ConversionIssues = protocol.AppendDiagnostics(record.ConversionIssues, issues...)
}

func updateRecordProtocolUsage(record *usageRecord, usage *protocol.Usage) {
	if usage == nil {
		return
	}
	record.ProtocolUsage = protocol.MergeUsage(record.ProtocolUsage, usage)
	usage = record.ProtocolUsage
	count := func(counter *protocol.Counter) *int {
		if counter == nil {
			return nil
		}
		value := int(counter.Count)
		return &value
	}
	record.Usage.InputTokens, record.Usage.OutputTokens, record.Usage.TotalTokens, record.Usage.CacheHitTokens = count(usage.Input), count(usage.Output), count(usage.Total), count(usage.CacheRead)
	record.Usage.CacheCreationTokens = count(usage.CacheCreation)
	// Tool counters alone provide no observed model token count.
	if usage.Input != nil || usage.Output != nil || usage.Total != nil || usage.CacheRead != nil || usage.CacheCreation != nil {
		record.Usage.Estimated, record.UsageSource = false, "protocol_observed"
	}
	record.UsageDetail.InputTokens, record.UsageDetail.OutputTokens, record.UsageDetail.TotalTokens = count(usage.Input), count(usage.Output), count(usage.Total)
	record.UsageDetail.CachedInputTokens, record.UsageDetail.CacheCreationInputTokens = count(usage.CacheRead), count(usage.CacheCreation)
	for _, entry := range []struct {
		name   string
		target **int
	}{
		{"output.reasoning_tokens", &record.UsageDetail.ReasoningTokens},
		{"input.text_tokens", &record.UsageDetail.TextInputTokens},
		{"output.text_tokens", &record.UsageDetail.TextOutputTokens},
		{"input.image_tokens", &record.UsageDetail.ImageInputTokens},
		{"output.image_tokens", &record.UsageDetail.ImageOutputTokens},
		{"input.audio_tokens", &record.UsageDetail.AudioInputTokens},
		{"output.audio_tokens", &record.UsageDetail.AudioOutputTokens},
		{"toolUsePromptTokenCount", &record.UsageDetail.ToolUseTokens},
	} {
		if detail, exists := usage.Details[entry.name]; exists {
			*entry.target = count(&detail)
		}
	}
	for name, target := range map[string]*int{
		"tools.web_search_calls":       &record.BuiltinToolUsage.WebSearchCalls,
		"tools.file_search_calls":      &record.BuiltinToolUsage.FileSearchCalls,
		"tools.image_generation_calls": &record.BuiltinToolUsage.ImageGenerationCalls,
		"tools.code_interpreter_calls": &record.BuiltinToolUsage.CodeInterpreterCalls,
		"tools.computer_use_calls":     &record.BuiltinToolUsage.ComputerUseCalls,
	} {
		if counter, exists := usage.Details[name]; exists {
			*target = int(counter.Count)
		}
	}
	// A total derived from observed input/output remains available to the UI;
	// ProtocolUsage retains its inferred origin independently of token estimates.
}

func (s *Server) estimateGatewayReservation(plan *gatewayPlan) int {
	estimate := 0
	for _, candidate := range plan.candidates[:routing.MaxAttempts(plan.group.MaxRetries, len(plan.candidates))] {
		if candidate.encoding != nil && candidate.encoding.request != nil {
			estimate = max(estimate, s.estimateProtocolTokens(candidate.encoding.request))
			continue
		}
		request := candidate.prepared
		if request == nil {
			request = plan.request
		}
		estimate = max(estimate, s.estimateProtocolTokens(request))
	}
	return estimate
}

func (s *Server) estimateGatewayAttempt(record *usageRecord, request *protocol.Request) {
	if *s.config.GetUsageConfig().EstimateWhenMissing {
		record.Usage.Estimated, record.Usage.EstimatedTokens, record.UsageSource = true, s.estimateProtocolTokens(request), "protocol_estimate"
	}
}

// --- gateway_websocket.go ---

// websocketControlTimeout bounds a ping whose caller set no deadline.
const websocketControlTimeout = 10 * time.Second

type websocketSession struct {
	conn          *websocket.Conn
	transport     network.Conn
	pingID        atomic.Uint64
	mu            sync.Mutex
	pongs         map[string]chan struct{}
	closeTimeout  time.Duration
	peerClosed    chan struct{}
	closed        chan struct{}
	peerCloseOnce sync.Once
	closeOnce     sync.Once
}

func newWebsocketSession(conn *websocket.Conn, transport network.Conn, config protocol.SessionConfig) *websocketSession {
	s := &websocketSession{conn: conn, transport: transport, pongs: make(map[string]chan struct{}), closeTimeout: time.Duration(config.CloseMillis) * time.Millisecond, peerClosed: make(chan struct{}), closed: make(chan struct{})}
	conn.SetReadLimit(int64(config.FrameBytes))
	conn.SetCloseHandler(func(code int, text string) error {
		// Match the native library's default acknowledgement behavior: a
		// previously sent close frame already satisfies our side of the handshake.
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(s.closeTimeout))
		s.peerCloseOnce.Do(func() { close(s.peerClosed) })
		return nil
	})
	conn.SetPongHandler(func(id string) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ch, ok := s.pongs[id]; ok {
			delete(s.pongs, id)
			close(ch)
		}
		return nil
	})
	return s
}

// arm clears the deadline an earlier cancelled operation left on the
// connection, so one idle timeout does not fail every later write such as the
// final frames and the close handshake. A closed session keeps its deadline.
func (s *websocketSession) arm(ctx context.Context) error {
	select {
	case <-s.closed:
	default:
		if err := s.transport.SetDeadline(time.Time{}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *websocketSession) Read(ctx context.Context) (protocol.SessionFrame, error) {
	if err := s.arm(ctx); err != nil {
		return protocol.SessionFrame{}, err
	}
	stop := context.AfterFunc(ctx, func() { _ = s.transport.SetDeadline(time.Now()) })
	defer stop()
	kind, payload, err := s.conn.ReadMessage()
	if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
		err = io.EOF
	}
	return protocol.SessionFrame{IsBinary: kind == websocket.BinaryMessage, Payload: payload}, err
}
func (s *websocketSession) Write(ctx context.Context, frame protocol.SessionFrame) error {
	if err := s.arm(ctx); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = s.transport.SetDeadline(time.Now()) })
	defer stop()
	kind := websocket.TextMessage
	if frame.IsBinary {
		kind = websocket.BinaryMessage
	}
	return s.conn.WriteMessage(kind, frame.Payload)
}
func (s *websocketSession) Ping(ctx context.Context) error {
	id := fmt.Sprint(s.pingID.Add(1))
	ch := make(chan struct{})
	s.mu.Lock()
	s.pongs[id] = ch
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.pongs, id); s.mu.Unlock() }()
	// A control write without a deadline could block on a full send buffer.
	deadline, _ := ctx.Deadline()
	if deadline.IsZero() {
		deadline = time.Now().Add(websocketControlTimeout)
	}
	if err := s.conn.WriteControl(websocket.PingMessage, []byte(id), deadline); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
		return nil
	}
}
func (s *websocketSession) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return s.transport.SetDeadline(time.Now())
}
func (s *websocketSession) FinishSession(failure error) error {
	code, message := websocket.CloseNormalClosure, ""
	if failure != nil {
		code, message = websocket.CloseInternalServerErr, "protocol_session_error"
	}
	select {
	case <-s.peerClosed:
		return nil
	default:
	}
	if err := s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, message), time.Now().Add(s.closeTimeout)); err != nil {
		return err
	}
	timer := time.NewTimer(s.closeTimeout)
	defer timer.Stop()
	select {
	case <-s.peerClosed:
		return nil
	case <-s.closed:
		return io.ErrClosedPipe
	case <-timer.C:
		return context.DeadlineExceeded
	}
}

func readSessionHandshake(c *app.RequestContext, operation protocol.Operation) (protocol.Value, error) {
	h := protocol.SessionHandshake{Query: map[string][]string{}, Headers: map[string][]string{}}
	for _, name := range operation.Session.QueryFields {
		for _, value := range c.URI().QueryArgs().PeekAll(name) {
			h.Query[name] = append(h.Query[name], string(value))
		}
	}
	for _, name := range operation.Session.HeaderFields {
		if values := c.Request.Header.GetAll(name); len(values) > 0 {
			h.Headers[name] = values
		}
	}
	return protocol.EncodeValue(h)
}
