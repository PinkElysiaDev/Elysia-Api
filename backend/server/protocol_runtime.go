package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/elysia-api/backend/internal/routing"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/storage"
)

// --- protocol_runtime.go ---

func (s *Server) initializeProtocolRuntime(ctx context.Context) (err error) {
	s.protocolStartupMu.Lock()
	defer s.protocolStartupMu.Unlock()
	defer tightenSetupGC()()
	return s.loadProtocolRuntimeLocked(ctx)
}

// loadProtocolRuntime refreshes the compiled protocols and publishes them. The
// process start and the manual repair reload share it; compilation is memory
// hungry, so only the start may tighten the GC, never a reload that runs while
// the gateway serves requests.
func (s *Server) loadProtocolRuntime(ctx context.Context) (err error) {
	s.protocolStartupMu.Lock()
	defer s.protocolStartupMu.Unlock()
	return s.loadProtocolRuntimeLocked(ctx)
}

func (s *Server) loadProtocolRuntimeLocked(ctx context.Context) (err error) {
	var service *protocol.Service
	defer func() {
		if err != nil && (service == nil || checkRequiredPresets(service.View()) != nil) {
			s.protocolRuntimeReady.Store(false)
		}
		s.recordProtocolRuntimeFailure(err)
	}()
	started := time.Now()
	s.isProtocolRuntimeRequired.Store(true)
	service, err = s.loadProtocolService(false)
	if err != nil {
		return &protocolStartupError{Stage: "preset_recovery", Err: err}
	}
	compilation := service.NewCompilationSession()
	defer compilation.Close()
	if err := s.refreshProtocolCompilation(ctx, compilation, false); err != nil {
		// Presets stay committed and published for repair even when custom
		// binding refresh fails; this pass runs only on that failure path.
		if ctx.Err() == nil {
			_ = s.refreshAndPublishProtocols(ctx, service, true)
		}
		return &protocolStartupError{Stage: "preset_recovery", Err: err}
	}
	if err := compilation.ReloadAvailable(ctx, requiredPresetIDs...); err != nil {
		return &protocolStartupError{Stage: "runtime_verification", Err: err}
	}
	s.protocolRuntimeReady.Store(true)
	s.invalidateRouteCache()
	s.logProtocolRuntimeStage("runtime_verification", started)
	// tightenSetupGC's exit scavenge returns compilation's temporary graphs; no
	// second collection runs here, on management reloads or on requests.
	return nil
}

func (s *Server) logProtocolRuntimeStage(stage string, started time.Time) {
	view := s.protocolServiceInst.View()
	s.logEvent("info").Str("stage", stage).Str("compiler", protocol.CompilerVersion).
		Int("protocol_count", len(view.IDs())).Int("unavailable_count", len(view.Failures())).
		Int64("duration_ms", time.Since(started).Milliseconds()).Msg("protocol initialization stage completed")
}

func checkRequiredPresets(view protocol.RegistryView) error {
	for _, id := range requiredPresetIDs {
		if _, ok := view.Pin(id); !ok {
			return fmt.Errorf("preset %s runtime publication failed", id)
		}
	}
	return nil
}

func (s *Server) reloadProtocolRuntime(ctx context.Context) (err error) {
	s.protocolStartupMu.Lock()
	defer s.protocolStartupMu.Unlock()
	var service *protocol.Service
	defer func() {
		if err != nil && (service == nil || checkRequiredPresets(service.View()) != nil) {
			s.protocolRuntimeReady.Store(false)
		}
		s.recordProtocolRuntimeFailure(err)
	}()
	service, err = s.protocolService()
	if err != nil {
		return err
	}
	if err := s.refreshAndPublishProtocols(ctx, service, false); err != nil {
		return err
	}
	view := service.View()
	if err := checkRequiredPresets(view); err != nil {
		return err
	}
	if s.isProtocolRuntimeRequired.Load() {
		s.protocolRuntimeReady.Store(true)
	}
	s.invalidateRouteCache()
	return nil
}

func (s *Server) recordProtocolRuntimeFailure(err error) {
	if err == nil {
		s.protocolRuntimeFailure.Store(nil)
		s.protocolStartupFailure.Store(nil)
		return
	}
	message := err.Error()
	s.protocolRuntimeFailure.Store(&message)
	failure := &protocolStartupFailure{Stage: "runtime_publication", Code: "protocol_runtime_error", Message: message}
	var stage *protocolStartupError
	if errors.As(err, &stage) {
		failure.Stage = stage.Stage
	}
	var databaseError interface {
		error
		Code() int
	}
	if errors.As(err, &databaseError) {
		failure.Code = "storage_error"
		if databaseError.Code()&0xff == 1 {
			failure.Code = "storage_schema_error"
		}
	}
	var snapshot *storage.ProtocolSnapshotError
	if errors.As(err, &snapshot) {
		failure.Stage = "snapshot_" + snapshot.Stage
		failure.Code = "backup_" + snapshot.Stage + "_failed"
	}
	if errors.Is(err, protocol.ErrRevisionConflict) {
		failure.Code = "revision_conflict"
	}
	var conversion *protocol.ConversionError
	if errors.As(err, &conversion) {
		failure.Code = "protocol_verification_failed"
	}
	s.protocolStartupFailure.Store(failure)
}

type protocolStartupFailure struct {
	Stage   string `json:"stage"`
	Code    string `json:"code"`
	Message string `json:"message"`
}
type protocolStartupError struct {
	Stage string
	Err   error
}

func (e *protocolStartupError) Error() string {
	return fmt.Sprintf("protocol startup %s: %v", e.Stage, e.Err)
}
func (e *protocolStartupError) Unwrap() error { return e.Err }

func (s *Server) protocolRuntimeError() error {
	if s.isProtocolRuntimeRequired.Load() && !s.protocolRuntimeReady.Load() {
		return gatewayIssue(protocol.Identity{}, protocol.VerificationRequired, "/runtime", "protocol runtime verification requires repair; verify definitions and reload the registry")
	}
	return nil
}

// --- protocol_budget.go ---

func (s *Server) pinProtocolBudget(ctx context.Context) (context.Context, error) {
	limit := s.config.GetMaxBodyBytes()
	if limit <= 0 {
		limit = protocol.DefaultRequestBodyBytes
	}
	return protocol.WithRequestBodyLimit(ctx, limit)
}

func (s *Server) pinProtocolRequest(ctx context.Context, c *app.RequestContext) (context.Context, bool) {
	pinned, err := s.pinProtocolBudget(ctx)
	if err != nil {
		s.writeIngressError(ctx, c, &builtin.GatewayError{Class: builtin.ErrorClassServer, Message: err.Error()})
		return ctx, false
	}
	return pinned, true
}

// Preview envelopes contain semantic snapshots as well as wire input. Their
// envelope cap is separate; the contained definition and input are checked again.
func protocolPreviewPath(path string) bool {
	return strings.HasPrefix(path, "/api/admin/protocols/") && strings.HasSuffix(path, "/preview")
}

func (s *Server) readGatewayRequest(ctx context.Context, c *app.RequestContext, compiled *protocol.Compiled) (string, bool) {
	var budgetOK bool
	ctx, budgetOK = s.pinProtocolRequest(ctx, c)
	if !budgetOK {
		return "", false
	}
	var body string
	var err error
	if !c.Request.IsBodyStream() {
		limit := compiled.RequestLimits(ctx).BufferBytes
		raw := c.Request.Body()
		declared := int64(c.Request.Header.ContentLength())
		reservation := int64(limit)
		if declared >= 0 {
			reservation = min(reservation, max(1, declared))
		}
		if err = s.acquireGatewayPreparation(ctx, c, reservation); err != nil {
			err = &gatewayFailure{preparationStatus(err), err}
		} else if len(raw) > limit {
			err = &protocol.ResourceLimitError{Metric: "bytes", Limit: limit, Observed: len(raw)}
		} else if err = checkProtocolBodyLength(len(raw), declared); err == nil {
			return string(raw), true
		}
	} else {
		var reader io.Reader
		var limit int
		var declared int64
		reader, limit, declared, err = s.preparedProtocolBody(ctx, c, compiled)
		if err == nil {
			body, err = protocol.ReadBoundedBodyText(reader, limit, declared)
			if err == nil {
				err = checkProtocolBodyLength(len(body), declared)
			}
		}
		if err == nil {
			return body, true
		}
	}
	var preparation *gatewayFailure
	if errors.As(err, &preparation) {
		s.rejectPreparation(ctx, c, compiled, err)
		return "", false
	}
	s.releaseGatewayPreparation(c)
	err = protocol.AnnotateResourceError(err, compiled.Identity(), protocol.DecodeRequest, "read.request")
	record := s.initUsageRecord(ctx, c, time.Now(), nil, builtin.FormatType(compiled.Identity().Family))
	record.IngressRevision, record.SourceFormat = compiled.Hash(), compiled.Identity().DefinitionID
	record.RelayMode = "protocol_v2"
	installDownstreamCapture(c, record, downstreamCaptureLimit(s.usageLogConfig()))
	s.failGateway(ctx, c, record, http.StatusBadRequest, err)
	s.recordHTTPUsage(c, record)
	return "", false
}

// readPreparedProtocolBody shares bounded input and preparation ownership without
// committing a generation usage record for auxiliary operations.
func (s *Server) readPreparedProtocolBody(ctx context.Context, c *app.RequestContext, compiled *protocol.Compiled) ([]byte, error) {
	reader, limit, declared, err := s.preparedProtocolBody(ctx, c, compiled)
	if err != nil {
		return nil, err
	}
	body, err := protocol.ReadBoundedBodyWithSize(reader, limit, declared)
	if err == nil {
		err = checkProtocolBodyLength(len(body), declared)
	}
	return body, err
}

func (s *Server) preparedProtocolBody(ctx context.Context, c *app.RequestContext, compiled *protocol.Compiled) (io.Reader, int, int64, error) {
	limit := compiled.RequestLimits(ctx).BufferBytes
	declared := int64(c.Request.Header.ContentLength())
	reservation := int64(limit)
	if declared >= 0 {
		reservation = min(reservation, max(1, declared))
	}
	if err := s.acquireGatewayPreparation(ctx, c, reservation); err != nil {
		return nil, 0, 0, &gatewayFailure{preparationStatus(err), err}
	}
	// A declared length is not trusted: read at most one extra byte and reject
	// mismatches rather than extending a reservation while holding other slots.
	// Unknown/chunked input reserves the full pinned request limit up front.
	reader := io.Reader(requestBody(c))
	if declared >= 0 && declared < int64(limit) {
		reader = io.LimitReader(reader, declared+1)
	}
	return reader, limit, declared, nil
}

func checkProtocolBodyLength(size int, declared int64) error {
	if declared >= 0 && int64(size) != declared {
		return fmt.Errorf("request body length differs from Content-Length")
	}
	return nil
}

// localResourceStatus only classifies pre-send failures; observed HTTP and
// provider failures keep their primary status and cancellation wins upstream.
func localResourceStatus(record *usageRecord, err error) int {
	if record.UpstreamHTTPStatus != 0 || generationFailureClass(err) != "" {
		return 0
	}
	var resource *protocol.ResourceLimitError
	hasResource := errors.As(err, &resource)
	var conversion *protocol.ConversionError
	if errors.As(err, &conversion) {
		for _, issue := range conversion.Issues {
			if issue.Stage == "read.request" && hasResource && resource.Metric == "bytes" {
				return http.StatusRequestEntityTooLarge
			}
			if issue.Code == protocol.LimitExceeded && (issue.Direction == protocol.DecodeRequest || issue.Direction == protocol.EncodeRequest) {
				return http.StatusBadRequest
			}
		}
	}
	if hasResource {
		return http.StatusBadRequest
	}
	return 0
}

// --- protocol_generation.go ---

var generationRetryDelays = [...]time.Duration{time.Second, 3 * time.Second}

// isRetryableGenerationStatus only handles explicit HTTP failures before any
// stream output. Transport errors have uncertain submission status and stop.
func isRetryableGenerationStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusInternalServerError || status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// collectProtocolGeneration is the bounded consumer used by Agent and live
// probes. It shares codecs, contract checks and stream replay with the gateway.
func (s *Server) collectProtocolGeneration(ctx context.Context, candidate gatewayCandidate, request *protocol.Request, record *usageRecord, onText func(protocol.NodeKind, string)) (*protocol.Response, error) {
	ctx, budgetErr := s.pinProtocolBudget(ctx)
	if budgetErr != nil {
		return nil, budgetErr
	}
	defer s.protocolUses.acquire(candidate.binding.ProtocolID, candidate.compiled.Hash())()
	for attempt := 0; ; attempt++ {
		options, err := generationOperationContext(record)
		if err != nil {
			return nil, err
		}
		result, err := s.collectProtocolGenerationAttempt(ctx, candidate, request, record, onText, options)
		if err == nil || ctx.Err() != nil || attempt == len(generationRetryDelays) || !canRetryGeneration(err) {
			return result, err
		}
		timer := time.NewTimer(generationRetryDelays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		if record != nil {
			s.appendRetryEvent(record, attempt+1, candidate.model.Name, err.Error())
			record.ProviderResponse = usageBody{}
		}
	}
}

// Bind a real generation attempt before any preparation that executes Mapping.
func generationOperationContext(record *usageRecord) (protocol.EvaluationContext, error) {
	if record != nil {
		return (protocol.EvaluationContext{}).WithOperation(record.RequestID, record.StartedAt.Unix())
	}
	started := time.Now()
	return (protocol.EvaluationContext{}).WithOperation(usageRequestID(started), started.Unix())
}

type generationRequestContractError struct{ cause error }

func (failure *generationRequestContractError) Error() string { return failure.cause.Error() }
func (failure *generationRequestContractError) Unwrap() error { return failure.cause }

func (s *Server) collectProtocolGenerationAttempt(ctx context.Context, candidate gatewayCandidate, request *protocol.Request, record *usageRecord, onText func(protocol.NodeKind, string), options protocol.EvaluationContext) (*protocol.Response, error) {
	if record != nil {
		record.UpstreamHTTPStatus = 0
		record.TransportFailure = nil
	}
	limits := candidate.compiled.ResourceLimits()
	pinned, present := candidate.compiled.Operation(candidate.operationName)
	if candidate.operation.Transport != protocol.HTTPJSON || present && pinned.Transport != protocol.HTTPJSON {
		if !present || !reflect.DeepEqual(pinned, candidate.operation) {
			return nil, fmt.Errorf("generation stream operation does not match the pinned revision")
		}
		candidate.operation = pinned
	}
	if err := protocol.IssuesError(protocol.CheckRoute(request, candidate.compiled, candidate.binding, candidate.scope, candidate.operation.Transport)); err != nil {
		return nil, &generationRequestContractError{err}
	}
	if candidate.operation.Kind != "generate" || candidate.operation.Transport == protocol.WebSocket {
		return nil, fmt.Errorf("generation collection requires an HTTP JSON, SSE or NDJSON generate operation")
	}
	if err := s.validateOutbound(candidate.model.BaseURL); err != nil {
		return nil, err
	}
	if record != nil {
		s.estimateGatewayAttempt(record, request)
	}
	options.InterleavedThinking, options.Scope = candidate.operation.IsInterleavedThinking, candidate.scope
	options.State, options.Diagnostics = protocol.NewEvaluationState(), &protocol.DiagnosticSink{}
	options.ClientOutput = request.ClientOutput
	options = options.WithDocumentInstructions()
	route := candidate.conversionContext(candidate.compiled, true).WithOperation(options)
	options = options.WithConversion(candidate.conversion, route)
	defer options.State.Release()
	defer func() {
		if record != nil {
			record.appendConversionIssues(options.Diagnostics.Issues())
		}
	}()
	wire, err := candidate.compiled.EncodeRequestValue(ctx, request, options)
	if err != nil {
		return nil, &generationRequestContractError{err}
	}
	wire, err = candidate.finalizeRequestWire(ctx, wire, candidate.conversionContext(candidate.compiled, false).WithOperation(options), options)
	if err != nil {
		return nil, &generationRequestContractError{err}
	}
	if record != nil {
		record.OutgoingBody = record.sanitizeBodyText(wire.JSONString())
		record.RequestExecution = "vm"
	}
	var collector *protocol.ResponseCollector
	var source *protocolSourceStream
	if candidate.operation.Transport != protocol.HTTPJSON {
		collector, err = protocol.NewResponseCollector(candidate.sourceEventTarget(), limits)
		if err != nil {
			return nil, err
		}
		defer collector.Release()
		source, err = newProtocolSourceStream(ctx, candidate, route, options, record, func(frame *protocol.EventFrame, accepted []int, metadata protocol.Object) error {
			frameOptions := options
			frameOptions.Values = metadata
			for _, index := range accepted {
				event := frame.Events[index]
				if err := candidate.compiled.ValidateEventReferences(ctx, event, frameOptions); err != nil {
					return err
				}
				kind, delta, err := collector.Consume(event)
				if err != nil {
					return err
				}
				if delta != "" && onText != nil {
					onText(kind, delta)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		defer func() {
			if source != nil {
				source.release()
			}
		}()
		budget := protocol.NewObservedStreamBudget(ctx, limits)
		if err := budget.Bind(options.State, source.state, source.wireValidation, source.replay, collector); err != nil {
			return nil, err
		}
	}
	body := wire.Bytes()
	outboundBody := body
	response, err := s.protocolTransport.SendProtocolRequest(ctx, candidate.model.BaseURL, candidate.model.APIKey, candidate.operation, body, map[string]string{"model": candidate.model.Identifier()})
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if record != nil {
		record.StatusCode = response.StatusCode
		record.UpstreamHTTPStatus = response.StatusCode
		record.ResponseExecution = "vm"
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, err := protocol.ReadBoundedBody(response.Body, limits.BufferBytes)
		if err != nil {
			return nil, &upstreamHTTPFailure{&gatewayFailure{response.StatusCode, attachFailureDiagnostics(protocol.CheckGenerationOutcome(fallbackHTTPFailure(response.StatusCode)), protocol.AnnotateResourceError(err, candidate.compiled.Identity(), protocol.DecodeResponse, "read.response"))}}
		}
		if record != nil {
			record.ProviderResponse = record.sanitizeBody(body)
		}
		result, secondary := decodeUpstreamHTTPFailure(ctx, response.StatusCode, body, candidate.compiled, options)
		if record != nil {
			updateRecordProtocolUsage(record, result.Usage)
			var conversion *protocol.ConversionError
			if errors.As(secondary, &conversion) {
				record.appendConversionIssues(conversion.Issues)
			}
		}
		return result, &upstreamHTTPFailure{&gatewayFailure{response.StatusCode, attachFailureDiagnostics(protocol.CheckGenerationOutcome(result), secondary)}}
	}
	if candidate.operation.Transport == protocol.HTTPJSON {
		body, err := protocol.ReadBoundedBody(response.Body, limits.BufferBytes)
		if err != nil {
			return nil, protocol.AnnotateResourceError(err, candidate.compiled.Identity(), protocol.DecodeResponse, "read.response")
		}
		if record != nil {
			record.ProviderResponse = record.sanitizeBody(body)
		}
		result, err := candidate.compiled.DecodeResponse(ctx, body, options)
		if err != nil {
			return nil, err
		}
		if record != nil {
			updateRecordProtocolUsage(record, result.Usage)
		}
		route, err := candidate.conversionContext(candidate.compiled, true).WithOperation(options).WithResponseObservations(candidate.compiled, candidate.compiled, outboundBody, body)
		if err != nil {
			return nil, err
		}
		result, err = candidate.conversion.ProjectCollectedResponse(ctx, result, route, options.Diagnostics)
		if err != nil {
			return nil, err
		}
		if err := candidate.compiled.ValidateResponseReferences(ctx, result); err != nil {
			return nil, err
		}
		return result, errors.Join(protocol.CheckGenerationOutcome(result), protocol.IssuesError(protocol.CheckModelResponse(result, candidate.compiled, candidate.binding, candidate.scope)))
	}
	err = protocol.ReadFrames(ctx, response.Body, candidate.operation, limits.BufferBytes, source.Push)
	err = source.Finish(err)
	if err != nil && source.terminalFailure != nil {
		err = errors.Join(source.terminalFailure, err)
	}
	source = nil
	if err == nil {
		var result *protocol.Response
		result, err = collector.Finish()
		if err == nil {
			return result, nil
		}
	}
	partial, snapshotErr := collector.Partial()
	return partial, errors.Join(err, snapshotErr)
}

// --- protocol_source_stream.go ---

type protocolSourceStream struct {
	ctx             context.Context
	candidate       gatewayCandidate
	record          *usageRecord
	options         protocol.EvaluationContext
	state           *protocol.SourceEventState
	wireValidation  *protocol.WireStreamValidation
	replay          *protocol.EventReplay
	consume         func(*protocol.EventFrame, []int, protocol.Object) error
	terminalFailure error
}

func (candidate gatewayCandidate) sourceEventTarget() protocol.Target {
	target := candidate.compiled.TargetWithCapabilities(protocol.DecodeEvent, candidate.scope, candidate.binding.Capabilities)
	target.Direction = protocol.EncodeEvent
	return target
}

func newProtocolSourceStream(ctx context.Context, candidate gatewayCandidate, route protocol.ConversionContext, options protocol.EvaluationContext, record *usageRecord, consume func(*protocol.EventFrame, []int, protocol.Object) error) (*protocolSourceStream, error) {
	wireValidation, err := candidate.compiled.NewWireInputStreamValidation(candidate.scope)
	if err != nil {
		return nil, err
	}
	replay, err := protocol.NewEventReplay(candidate.sourceEventTarget(), candidate.compiled.ResourceLimits())
	if err != nil {
		wireValidation.Release()
		return nil, err
	}
	state := protocol.NewSourceEventState(candidate.conversion, route, candidate.compiled, options.Diagnostics)
	return &protocolSourceStream{ctx: ctx, candidate: candidate, record: record, options: options, consume: consume, state: state, replay: replay, wireValidation: wireValidation}, nil
}

func (source *protocolSourceStream) Push(value protocol.Value, metadata protocol.Object) error {
	if source.record != nil && source.record.bodyOpts.maxBytes > 0 {
		source.record.appendStreamEvent(value.JSONString())
	}
	frames, err := source.state.Push(source.ctx, value, metadata)
	if err != nil {
		return err
	}
	return source.consumeFrames(frames)
}

func (source *protocolSourceStream) consumeFrames(frames []protocol.SourceFrame) error {
	for _, frame := range frames {
		if err := source.consumeFrame(frame); err != nil {
			return err
		}
	}
	return nil
}

func (source *protocolSourceStream) consumeFrame(frame protocol.SourceFrame) error {
	source.options.Values = frame.Metadata
	decoded, err := source.wireValidation.DecodeFrame(source.ctx, frame.Value, source.options)
	if err != nil {
		return err
	}
	for _, event := range decoded.Events {
		if event.Type == protocol.OperationFailed || event.Type == protocol.OperationCancelled {
			status := "failed"
			if event.Type == protocol.OperationCancelled {
				status = "cancelled"
			}
			source.terminalFailure = &protocol.GenerationFailure{Payload: event.Error, Status: protocol.StringValue(status)}
			continue
		}
		if event.Response != nil {
			if err := protocol.CheckGenerationOutcome(event.Response); err != nil {
				source.terminalFailure = err
				return err
			}
		}
		if err := protocol.IssuesError(protocol.CheckModelEvent(event, source.candidate.compiled, source.candidate.binding, source.candidate.scope)); err != nil {
			return err
		}
	}
	var scratch [8]int
	accepted := scratch[:0]
	for index, event := range decoded.Events {
		keep, err := decoded.ConsumeEvent(source.replay, index, event)
		if err != nil {
			return source.candidate.compiled.AnnotateSourceEventError(err)
		}
		if keep {
			accepted = append(accepted, index)
			if source.record != nil && (event.Usage != nil || event.Response != nil && event.Response.Usage != nil) {
				updateRecordProtocolUsage(source.record, source.replay.Usage())
			}
		}
	}
	if len(accepted) == 0 && len(decoded.Events) != 0 {
		return nil
	}
	return source.consume(decoded, accepted, frame.Metadata)
}

func (source *protocolSourceStream) Finish(readErr error) error {
	defer source.release()
	if readErr == nil {
		readErr = source.ctx.Err()
	}
	frames := source.state.Finish(readErr)
	if readErr != nil {
		return protocol.AnnotateResourceError(readErr, source.candidate.compiled.Identity(), protocol.DecodeEvent, "read.event")
	}
	if err := source.consumeFrames(frames); err != nil {
		return err
	}
	if err := source.wireValidation.Finish(); err != nil {
		return err
	}
	return source.candidate.compiled.AnnotateSourceEventError(source.replay.Finish())
}

func (source *protocolSourceStream) release() {
	source.state.Release()
	source.replay.Release()
	source.wireValidation.Release()
}

// --- protocol_token_count.go ---

func (s *Server) serveTokenCounting(ctx context.Context, c *app.RequestContext, selection *ingressSelection) bool {
	var name string
	var operation protocol.Operation
	var parameters map[string]string
	for candidate, route := range selection.compiled.OperationRoutes() {
		if route.Kind != "count_tokens" || route.Method != string(c.Method()) {
			continue
		}
		values, matches := protocol.MatchOperationPath(route.Path, selection.path)
		if !matches {
			continue
		}
		if name != "" {
			s.writeTokenCountError(ctx, c, http.StatusBadRequest, gatewayIssue(selection.compiled.Identity(), protocol.InvalidDefinition, "/operations", "client path selects multiple token counting operations"))
			return true
		}
		name, parameters = candidate, values
		operation, _ = selection.compiled.Operation(candidate)
	}
	if name == "" {
		return false
	}
	var ok bool
	ctx, ok = s.pinProtocolRequest(ctx, c)
	if !ok {
		return true
	}
	defer s.releaseGatewayPreparation(c)
	body, err := s.readPreparedProtocolBody(ctx, c, selection.compiled)
	if err != nil {
		s.writeTokenCountError(ctx, c, http.StatusBadRequest, protocol.AnnotateResourceError(err, selection.compiled.Identity(), protocol.DecodeRequest, "read.request"))
		return true
	}
	// Route preparation only needs request identity and affinity. This transient
	// record owns no body capture, usage estimate, token debit or persisted log.
	started := time.Now()
	record := &usageRecord{StartedAt: started, RequestID: usageRequestID(started), KeyHash: c.GetString("elysiaKeyHash")}
	plan := &gatewayPlan{ingress: selection.compiled, operation: operation, operationName: name, bodyBytes: len(body)}
	defer plan.releasePreparation()
	conversions, err := s.prepareTokenCountPlan(ctx, c, selection, plan, parameters, body, record)
	if err != nil {
		s.writeTokenCountError(ctx, c, http.StatusBadRequest, err)
		return true
	}
	release, err := s.limiter.Acquire(plan.group, 0)
	if err != nil {
		s.writeTokenCountError(ctx, c, http.StatusTooManyRequests, err)
		return true
	}
	defer release()
	defer s.protocolUses.acquire(selection.compiled.Identity().DefinitionID, selection.compiled.Hash())()
	maxAttempts := routing.MaxAttempts(plan.group.MaxRetries, len(plan.candidates))
	attempts := 0
	var issues []protocol.ConversionIssue
	var lastFailure error
	for _, candidate := range plan.candidates {
		if err := s.acquireGatewayPreparation(ctx, c, int64(plan.bodyBytes)); err != nil {
			s.writeTokenCountError(ctx, c, preparationStatus(err), err)
			return true
		}
		wire, err := s.prepareTokenCountCandidate(ctx, plan, conversions, &candidate, record)
		if err != nil {
			var failure *protocol.ConversionError
			if ctx.Err() == nil && errors.As(err, &failure) {
				issues = append(issues, failure.Issues...)
				continue
			}
			s.writeTokenCountError(ctx, c, http.StatusBadRequest, err)
			return true
		}
		s.releaseGatewayPreparation(c)
		attempts++
		result, err := s.forwardTokenCount(ctx, plan, conversions, candidate, wire)
		if err == nil {
			s.affinity.set(record.KeyHash, plan.group.ID, candidate.model.Name)
			c.Data(http.StatusOK, contentTypeJSON, result.Bytes())
			return true
		}
		lastFailure = err
		if !canRetryGeneration(err) || attempts == maxAttempts {
			s.writeTokenCountError(ctx, c, http.StatusBadGateway, err)
			return true
		}
		if !waitForRetryOrCancel(ctx, plan.group.RetryInterval) {
			s.writeTokenCountError(ctx, c, statusClientClosedRequest, ctx.Err())
			return true
		}
	}
	if lastFailure != nil {
		s.writeTokenCountError(ctx, c, http.StatusBadGateway, lastFailure)
	} else {
		s.writeTokenCountError(ctx, c, http.StatusBadRequest, protocol.IssuesError(issues))
	}
	return true
}

func (s *Server) prepareTokenCountPlan(ctx context.Context, c *app.RequestContext, selection *ingressSelection, plan *gatewayPlan, parameters map[string]string, body []byte, record *usageRecord) (*gatewayConversionSnapshot, error) {
	conversions, err := s.pinGatewayConversions(ctx)
	if err != nil {
		return nil, err
	}
	decoder, exists := plan.ingress.TokenCountRequestProtocol(plan.operationName)
	if !exists {
		return nil, gatewayIssue(plan.ingress.Identity(), protocol.InvalidDefinition, "/operations", "count operation has no request mapping")
	}
	options, err := (protocol.EvaluationContext{Values: protocol.Object{"path": protocol.StringValue(selection.path)}}).WithOperation(record.RequestID, record.StartedAt.Unix())
	if err != nil {
		return nil, err
	}
	for name, value := range parameters {
		options.Values[name] = protocol.StringValue(value)
	}
	input, err := protocol.ParseObservedValue(ctx, protocol.DecodeRequest, body)
	if err != nil {
		return nil, err
	}
	plan.request, _, err = s.decodeGatewayRequest(ctx, c, selection.view, conversions, plan, selection.path, decoder, "", input, options, record)
	if err == nil {
		err = plan.ingress.CheckOperationValueInput(ctx, plan.operationName, input)
	}
	return conversions, err
}

func (s *Server) prepareTokenCountCandidate(ctx context.Context, plan *gatewayPlan, conversions *gatewayConversionSnapshot, candidate *gatewayCandidate, record *usageRecord) (protocol.Value, error) {
	decoder, _ := plan.ingress.TokenCountRequestProtocol(plan.operationName)
	encoder, exists := candidate.compiled.TokenCountRequestProtocol(candidate.operationName)
	if !exists {
		return protocol.Value{}, gatewayIssue(candidate.compiled.Identity(), protocol.InvalidDefinition, "/operations", "count operation has no request mapping")
	}
	candidate.binding = constrainGatewayCapabilities(candidate.binding, candidate.model, plan.group, conversions.bindings)
	var err error
	candidate.conversion, err = conversions.resolve(decoder, encoder, candidate.model, candidate.operationName, protocol.HTTPJSON)
	if err != nil {
		return protocol.Value{}, err
	}
	if err := s.loadProviderConversionEvidence(ctx, candidate.conversion, candidate.model, candidate.compiled); err != nil {
		return protocol.Value{}, err
	}
	options, err := (protocol.EvaluationContext{Scope: candidate.scope}).WithOperation(record.RequestID, record.StartedAt.Unix())
	if err != nil {
		return protocol.Value{}, err
	}
	return candidate.prepareCountWire(ctx, plan, encoder, options)
}

func (candidate *gatewayCandidate) prepareCountWire(ctx context.Context, plan *gatewayPlan, encoder *protocol.Compiled, options protocol.EvaluationContext) (protocol.Value, error) {
	if err := candidate.registry.CheckDocumentRevision(ctx, encoder, protocol.EncodeRequest); err != nil {
		return protocol.Value{}, err
	}
	route := candidate.conversionContext(plan.ingress, false).WithOperation(options)
	projected, err := candidate.conversion.Request(ctx, plan.request, route, options.Diagnostics)
	if err != nil {
		return protocol.Value{}, err
	}
	options.ClientOutput = projected.ClientOutput
	projected.Model = protocol.StringValue(candidate.model.Identifier())
	if err := protocol.IssuesError(protocol.CheckTokenCountRequest(projected, candidate.compiled, candidate.operationName, candidate.binding, candidate.scope)); err != nil {
		return protocol.Value{}, err
	}
	wire, err := encoder.EncodeRequestValue(ctx, projected, options)
	if err != nil {
		return protocol.Value{}, err
	}
	return candidate.finalizeRequestWire(ctx, wire, route, options)
}

func (s *Server) forwardTokenCount(ctx context.Context, plan *gatewayPlan, conversions *gatewayConversionSnapshot, candidate gatewayCandidate, wire protocol.Value) (protocol.Value, error) {
	defer s.protocolUses.acquire(candidate.compiled.Identity().DefinitionID, candidate.compiled.Hash())()
	if err := s.validateOutbound(candidate.model.BaseURL); err != nil {
		return protocol.Value{}, &gatewayFailure{http.StatusForbidden, fmt.Errorf("target base URL rejected: %w", err)}
	}
	response, err := s.protocolTransport.SendProtocolRequest(ctx, candidate.model.BaseURL, candidate.model.APIKey, candidate.operation, wire.Bytes(), map[string]string{"model": candidate.model.Identifier()})
	if err != nil {
		return protocol.Value{}, err
	}
	defer response.Body.Close()
	body, err := protocol.ReadBoundedBody(response.Body, candidate.compiled.ResourceLimits().BufferBytes)
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		if err != nil {
			return protocol.Value{}, &upstreamHTTPFailure{&gatewayFailure{response.StatusCode, attachFailureDiagnostics(protocol.CheckGenerationOutcome(fallbackHTTPFailure(response.StatusCode)), err)}}
		}
		failureCandidate := candidate
		if conversions != nil {
			if responseConversion, convErr := conversions.resolve(plan.ingress, candidate.compiled, candidate.model, "generate", protocol.HTTPJSON); convErr == nil {
				failureCandidate.conversion = responseConversion
			}
		}
		return protocol.Value{}, mapGatewayHTTPFailure(ctx, &usageRecord{}, response.StatusCode, body, plan.ingress, failureCandidate, protocol.EvaluationContext{})
	}
	if err != nil {
		return protocol.Value{}, err
	}
	input, err := protocol.ParseValue(body)
	if err != nil {
		return protocol.Value{}, err
	}
	count, err := candidate.compiled.DecodeTokenCount(ctx, candidate.operationName, input)
	if err != nil {
		return protocol.Value{}, err
	}
	output, err := plan.ingress.EncodeTokenCount(ctx, plan.operationName, count)
	if err != nil {
		return protocol.Value{}, &gatewayFailure{http.StatusInternalServerError, err}
	}
	return output, nil
}

func (s *Server) writeTokenCountError(ctx context.Context, c *app.RequestContext, status int, err error) {
	var failure *gatewayFailure
	if errors.As(err, &failure) {
		status = failure.status
	}
	if ctx.Err() != nil {
		status, err = statusClientClosedRequest, ctx.Err()
	}
	var upstream *upstreamFailure
	if errors.As(err, &upstream) {
		c.Data(status, contentTypeJSON, upstream.body)
		return
	}
	var wireError *builtin.GatewayError
	if errors.As(err, &wireError) {
		local := *wireError
		local.Status = status
		s.writeIngressError(ctx, c, &local)
		return
	}
	s.writeIngressError(ctx, c, &builtin.GatewayError{Class: builtin.ClassFromStatus(status), Status: status, Message: err.Error()})
}
