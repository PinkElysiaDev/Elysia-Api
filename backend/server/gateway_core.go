package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/logging"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/storage"
)

// --- gateway_encoding.go ---

type gatewayRequestEncoding struct {
	value   protocol.Value
	request *protocol.Request
	options protocol.EvaluationContext
	// synthesized holds the wire the preparation probe produced for this
	// request with its cache breakpoints synthesized. Encoding a synthesized
	// request costs hundreds of microseconds, so the attempt reuses that wire
	// instead of encoding the same request a second time.
	synthesized *gatewaySynthesizedRequest
}

type gatewaySynthesizedRequest struct {
	request     *protocol.Request
	wire        protocol.Value
	diagnostics *protocol.DiagnosticSink
}

func (candidate gatewayCandidate) releaseRequestEncoding() {
	if candidate.encoding != nil {
		*candidate.encoding = gatewayRequestEncoding{}
	}
}

// --- gateway_failure.go ---

type upstreamHTTPFailure struct{ *gatewayFailure }

// failureDiagnostics keeps secondary failures inspectable without including an
// unrecognized provider body or decoder internals in the public error message.
type failureDiagnostics struct{ primary, secondary error }

func (failure *failureDiagnostics) Error() string { return failure.primary.Error() }
func (failure *failureDiagnostics) Unwrap() []error {
	return []error{failure.primary, failure.secondary}
}

func attachFailureDiagnostics(primary, secondary error) error {
	if secondary == nil {
		return primary
	}
	return &failureDiagnostics{primary, secondary}
}

// decodeUpstreamHTTPFailure gives authored mappings first refusal. An HTTP
// rejection remains a failure even if its body is outside the declared wire.
func decodeUpstreamHTTPFailure(ctx context.Context, status int, body []byte, compiled *protocol.Compiled, options protocol.EvaluationContext) (*protocol.Response, error) {
	response, err := compiled.DecodeHTTPFailure(ctx, status, body, options)
	if err == nil {
		return response, nil
	}
	response = fallbackHTTPFailure(status)
	return response, err
}

func fallbackHTTPFailure(status int) *protocol.Response {
	return &protocol.Response{SchemaVersion: protocol.ProtocolCoreVersion, Error: fallbackHTTPFailurePayload(status)}
}

func fallbackHTTPFailurePayload(status int) protocol.Value {
	message := fmt.Sprintf("上游请求失败（HTTP %d）", status)
	payload, _ := protocol.EncodeValue(protocol.Object{"category": protocol.StringValue(string(builtin.ClassFromStatus(status))), "message": protocol.StringValue(message)})
	return payload
}

func generationFailureClass(err error) builtin.ErrorClass {
	var failure *protocol.GenerationFailure
	if !errors.As(err, &failure) {
		return ""
	}
	fields, parseErr := failure.Payload.ReadObject()
	if parseErr != nil {
		return ""
	}
	var class builtin.ErrorClass
	if fields["category"].Decode(&class) != nil {
		return ""
	}
	switch class {
	case builtin.ErrorClassInvalidRequest, builtin.ErrorClassAuthentication, builtin.ErrorClassPermission, builtin.ErrorClassModelNotFound, builtin.ErrorClassRateLimit, builtin.ErrorClassOverloaded, builtin.ErrorClassUpstream, builtin.ErrorClassServer:
		return class
	default:
		return ""
	}
}

func (failure *upstreamHTTPFailure) Unwrap() error { return failure.gatewayFailure }

func canRetryGeneration(err error) bool {
	var failure *upstreamHTTPFailure
	return errors.As(err, &failure) && isRetryableGenerationStatus(failure.status)
}

// mapGatewayHTTPFailure preserves the actual HTTP status and runs the declared
// response directions. An invalid failure mapping retains its diagnostics.
func mapGatewayHTTPFailure(ctx context.Context, record *usageRecord, status int, body []byte, ingress *protocol.Compiled, candidate gatewayCandidate, options protocol.EvaluationContext) error {
	response, err := decodeUpstreamHTTPFailure(ctx, status, body, candidate.compiled, options)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	updateRecordProtocolUsage(record, response.Usage)
	failure := projectGatewayFailure(ctx, record, status, response, ingress, candidate, options)
	failure.cause = attachFailureDiagnostics(failure.cause, err)
	return &upstreamHTTPFailure{failure}
}

func projectGatewayFailure(ctx context.Context, record *usageRecord, status int, response *protocol.Response, ingress *protocol.Compiled, candidate gatewayCandidate, options protocol.EvaluationContext) *gatewayFailure {
	original := protocol.CheckGenerationOutcome(response)
	route := gatewayFailureRoute(ingress, candidate, options)
	semantic, err := candidate.conversion.Response(ctx, response, route, options.Diagnostics)
	if err != nil {
		return &gatewayFailure{status, errors.Join(original, err)}
	}
	statusValue, _ := protocol.EncodeValue(status)
	options.Values = maps.Clone(options.Values)
	if options.Values == nil {
		options.Values = protocol.Object{}
	}
	options.Values["httpStatus"] = statusValue
	before, err := ingress.EncodeResponseValue(ctx, semantic, options)
	var wire protocol.Value
	if err == nil {
		route.ResponseWire = true
		wire, err = candidate.conversion.TransformWire(ctx, before, route, options.Diagnostics)
	}
	if err == nil {
		err = ingress.ValidateResponseOutput(ctx, before, wire, options)
	}
	if err != nil {
		var conversion *protocol.ConversionError
		if record != nil && errors.As(err, &conversion) {
			record.appendConversionIssues(conversion.Issues)
		}
		logging.Warn().Err(err).Int("status", status).Str("ingress", ingress.Identity().DefinitionID).Msg("gateway error conversion fell back to client error envelope")
		return &gatewayFailure{status, errors.Join(original, fallbackClientGatewayError(status, semantic.Error))}
	}
	if record != nil {
		record.ResponseExecution = "vm"
	}
	return &gatewayFailure{status, &upstreamFailure{cause: original, body: wire.Bytes()}}
}

func fallbackClientGatewayError(status int, errorPayload protocol.Value) *builtin.GatewayError {
	fields, _ := errorPayload.ReadObject()
	var message, code, param, category string
	_ = fields["message"].Decode(&message)
	_ = fields["code"].Decode(&code)
	_ = fields["param"].Decode(&param)
	_ = fields["category"].Decode(&category)
	if message == "" {
		message = http.StatusText(status)
		if message == "" {
			message = "upstream request failed"
		}
	}
	class := builtin.ClassFromStatus(status)
	if category != "" {
		class = builtin.ErrorClass(category).OrDefault()
	}
	return &builtin.GatewayError{
		Status:  status,
		Class:   class,
		Message: message,
		Code:    code,
		Param:   param,
	}
}

func gatewayFailureRoute(ingress *protocol.Compiled, candidate gatewayCandidate, options protocol.EvaluationContext) protocol.ConversionContext {
	route := candidate.conversionContext(ingress, true).WithOperation(options)
	if candidate.continuation != nil && candidate.continuation.phase != protocol.ConversionResponse {
		// An HTTP failure has no event delivery receipt; response recovery must
		// not authenticate it with the stream's different output mapping.
		route = route.WithContinuation(nil, candidate.continuation.requireCarrier)
	}
	return route
}

// --- gateway_lifetime.go ---

type gatewayResponsePlan struct {
	ingress      *protocol.Compiled
	operation    protocol.Operation
	clientModel  protocol.Value
	clientOutput *protocol.ClientOutput
}

func (plan *gatewayPlan) responsePlan(output *protocol.ClientOutput) *gatewayResponsePlan {
	return &gatewayResponsePlan{ingress: plan.ingress, operation: plan.operation, clientModel: plan.clientModel, clientOutput: output}
}

func (plan *gatewayPlan) clientOutput() *protocol.ClientOutput {
	return plan.request.ClientOutput
}

// takeCandidate transfers one attempt out of the retry owner. The caller must
// retain only its name after dispatch; the remaining candidates stay available
// until retry is impossible or a successful upstream status has been received.
func (plan *gatewayPlan) takeCandidate(index, attempts int) gatewayCandidate {
	candidate := plan.candidates[index]
	plan.candidates[index] = gatewayCandidate{}
	candidate.finalAttempt = index+1 == attempts
	return candidate
}

func (plan *gatewayPlan) releasePreparation() {
	for index := range plan.candidates {
		if continuation := plan.candidates[index].continuation; continuation != nil {
			continuation.binding.Release()
		}
		plan.candidates[index].releaseRequestEncoding()
		plan.candidates[index] = gatewayCandidate{}
	}
	plan.candidates = nil
	plan.request = nil
	plan.carriers = nil
}

// --- gateway_model.go ---

func shouldApplyClientModelAlias(response *protocol.Response, alias protocol.Value) bool {
	if response == nil || alias.IsZero() {
		return false
	}
	var current, target string
	return response.Model.Decode(&current) == nil && current != "" &&
		alias.Decode(&target) == nil && target != "" && current != target
}

func applyClientModelAlias(response *protocol.Response, alias protocol.Value) {
	if shouldApplyClientModelAlias(response, alias) {
		response.Model = alias
	}
}

// --- gateway_public.go ---

func (s *Server) serveVersionedPublicIngress(ctx context.Context, c *app.RequestContext) {
	selection, ok := s.requireIngress(c)
	if !ok {
		return
	}
	view, ingress := selection.view, selection.compiled
	if s.serveTokenCounting(ctx, c, selection) {
		return
	}
	if ingress.Identity().DefinitionID == protocol.PresetResponsesID {
		configuration := s.config.GetResponsesConfig()
		if configuration.Enabled != nil && !*configuration.Enabled {
			s.writeIngressError(ctx, c, &builtin.GatewayError{Class: builtin.ErrorClassModelNotFound, Status: http.StatusNotFound, Message: "Responses API is disabled"})
			return
		}
	}
	defer s.releaseGatewayPreparation(c)
	body, ok := s.readGatewayRequest(ctx, c, ingress)
	if !ok {
		return
	}
	path := string(c.Path())
	s.serveProtocolRequestText(ctx, c, view, ingress, path, body)
}

// --- gateway_request.go ---

var (
	gatewayStreamTrueVal  = func() protocol.Value { v, _ := protocol.ParseValueText("true"); return v }()
	gatewayStreamFalseVal = func() protocol.Value { v, _ := protocol.ParseValueText("false"); return v }()
)

func (s *Server) prepareGatewayRequest(ctx context.Context, c *app.RequestContext, view protocol.RegistryView, conversions *gatewayConversionSnapshot, plan *gatewayPlan, path string, body string, input protocol.Value, decodeOptions, operationOptions protocol.EvaluationContext, record *usageRecord) error {
	request, resolvedInput, err := s.decodeGatewayRequest(ctx, c, view, conversions, plan, path, plan.ingress, body, input, decodeOptions, record)
	if err != nil {
		return err
	}
	if err := plan.ingress.CheckScopedOperationValueInput(ctx, plan.operationName, resolvedInput, decodeOptions); err != nil {
		return err
	}
	plan.request = request
	plan.clientStructure = systemStructure(request)
	if request != nil {
		plan.clientModel = request.Model
	}
	prepared := make([]gatewayCandidate, 0, len(plan.candidates))
	committed := false
	defer func() {
		if !committed {
			plan.request = nil
			for _, candidate := range prepared {
				if candidate.continuation != nil {
					candidate.continuation.binding.Release()
				}
			}
		}
	}()
	var diagnostics []protocol.ConversionIssue
	var rejected []protocol.ConversionIssue
	var history continuationHistory
	for _, candidate := range plan.candidates {
		candidate, issues, err := s.prepareGatewayCandidate(ctx, c, view, conversions, plan, candidate, operationOptions, &history)
		var failure *protocol.ConversionError
		if errors.As(err, &failure) && failure.CandidateOnly {
			diagnostics = protocol.AppendDiagnostics(diagnostics, issues...)
			diagnostics = protocol.AppendDiagnostics(diagnostics, failure.Issues...)
			rejected = append(rejected, failure.Issues...)
			continue
		}
		if err != nil {
			if ctx.Err() == nil {
				diagnostics = protocol.AppendDiagnostics(diagnostics, issues...)
				record.appendConversionIssues(diagnostics)
			}
			return err
		}
		if len(prepared) != 0 || candidateSynthesizesCache(candidate) || candidate.operation.Kind == "submit" {
			candidate.encoding.value = protocol.Value{}
			candidate.encoding.options = candidate.encoding.options.WithoutWireValidationScope()
			candidate.encoding.options.Diagnostics = &protocol.DiagnosticSink{}
		}
		prepared = append(prepared, candidate)
		diagnostics = protocol.AppendDiagnostics(diagnostics, issues...)
	}
	if len(prepared) == 0 {
		record.appendConversionIssues(diagnostics)
		if err := protocol.IssuesError(rejected); err != nil {
			return err
		}
		return gatewayIssue(plan.ingress.Identity(), protocol.VerificationRequired, "/binding", "no model has a verified protocol binding for this transport")
	}
	plan.candidates = prepared
	record.appendConversionIssues(diagnostics)
	committed = true
	return nil
}

func (s *Server) decodeGatewayRequest(ctx context.Context, c *app.RequestContext, view protocol.RegistryView, conversions *gatewayConversionSnapshot, plan *gatewayPlan, path string, decoder *protocol.Compiled, body string, input protocol.Value, options protocol.EvaluationContext, record *usageRecord) (*protocol.Request, protocol.Value, error) {
	if err := view.CheckDocumentRevision(ctx, decoder, protocol.DecodeRequest); err != nil {
		return nil, protocol.Value{}, err
	}
	options = options.WithReadOnlyScopeResolver()
	options.ResolveRequestScope = func(request *protocol.Request) (protocol.Scope, error) {
		if err := s.bindGatewayRoute(ctx, c, conversions.bindings, plan, path, request.Model, request.Parameters["stream"], record); err != nil {
			return protocol.Scope{}, err
		}
		if err := s.collectGatewayCandidates(view, conversions, plan, record); err != nil {
			return protocol.Scope{}, err
		}
		return gatewayRequestScope(plan, protocol.HasScopedResources(request))
	}
	if input.IsZero() {
		return decoder.DecodeRequestText(ctx, body, options)
	}
	req, err := decoder.DecodeRequestValue(ctx, input, options)
	return req, input, err
}

// candidateSynthesizesCache reports whether the selected upstream protocol
// declares explicit cache.breakpoints and therefore receives automatic
// structural cache breakpoint synthesis before encoding. Non-breakpoint
// protocols skip the synthesis path completely so they keep zero-copy
// single-candidate forwarding.
func candidateSynthesizesCache(candidate gatewayCandidate) bool {
	return candidate.compiled != nil &&
		candidate.compiled.Capabilities(protocol.EncodeRequest)[protocol.CacheBreakpointsCapability]
}

// ownsConversionInput reports whether a single-candidate conversion may adopt the
// client's request in place. That skips the engine's semantic re-check and
// normalized copy of the request, which is what keeps same-protocol forwarding
// cheap. Everything read back afterwards is snapshotted before the conversion:
// the client's model and structure on the plan, the continuation parent digest
// on the candidate.
func ownsConversionInput(plan *gatewayPlan, candidate gatewayCandidate) bool {
	return len(plan.candidates) == 1 && !candidate.continuation.needsRecovery(plan.carriers) && !candidateSynthesizesCache(candidate)
}

func (s *Server) prepareGatewayCandidate(ctx context.Context, c *app.RequestContext, view protocol.RegistryView, conversions *gatewayConversionSnapshot, plan *gatewayPlan, candidate gatewayCandidate, operationOptions protocol.EvaluationContext, history *continuationHistory) (_ gatewayCandidate, _ []protocol.ConversionIssue, err error) {
	if plan.operation.Transport == protocol.WebSocket {
		if err := protocol.CheckSessionCompatibility(plan.operation, candidate.operation); err != nil {
			var failure *protocol.ConversionError
			if errors.As(err, &failure) {
				return gatewayCandidate{}, nil, &protocol.ConversionError{Issues: failure.Issues, CandidateOnly: true}
			}
			return gatewayCandidate{}, nil, err
		}
	}
	if err := view.CheckDocumentRevision(ctx, candidate.compiled, protocol.EncodeRequest); err != nil {
		return gatewayCandidate{}, nil, err
	}
	constrained := constrainGatewayCapabilities(candidate.binding, candidate.model, plan.group, conversions.bindings)
	candidate.conversion, err = conversions.resolve(plan.ingress, candidate.compiled, candidate.model, candidate.operationName, candidate.operation.Transport)
	if err != nil {
		return gatewayCandidate{}, nil, err
	}
	if err := s.loadProviderConversionEvidence(ctx, candidate.conversion, candidate.model, candidate.compiled); err != nil {
		return gatewayCandidate{}, nil, err
	}
	sink := &protocol.DiagnosticSink{}
	candidate.continuation, err = s.newGatewayContinuation(extractGatewayAccessToken(c, s.pinIngress(c)), plan, candidate, operationOptions, sink)
	if err != nil {
		return gatewayCandidate{}, nil, err
	}
	if candidate.continuation != nil {
		defer func() {
			if err != nil {
				candidate.continuation.binding.Release()
			}
		}()
	}
	restored := plan.request
	if candidate.continuation.needsRecovery(plan.carriers) {
		restored = restored.Clone()
		if err := s.restoreGatewayContinuation(ctx, candidate.continuation, restored, plan.carriers, history); err != nil {
			return gatewayCandidate{}, nil, err
		}
	} else if plan.operation.Transport != protocol.WebSocket && plan.request != nil {
		candidate.continuation.takeParentDigestWithHistory(plan.request.Content, history)
	}
	route := candidate.conversionContext(plan.ingress, false).WithOperation(operationOptions)
	if ownsConversionInput(plan, candidate) {
		route = route.WithOwnedInput()
	}
	if plan.operation.Transport != protocol.WebSocket {
		streamValue := gatewayStreamFalseVal
		if plan.operation.Transport != protocol.HTTPJSON {
			streamValue = gatewayStreamTrueVal
		}
		if existing, ok := restored.Parameters["stream"]; !ok || existing != streamValue {
			input := *restored
			input.Parameters = make(protocol.Object, len(restored.Parameters)+1)
			for key, value := range restored.Parameters {
				input.Parameters[key] = value
			}
			input.Parameters["stream"] = streamValue
			restored = &input
		}
	}
	projected, err := candidate.conversion.Request(ctx, restored, route, sink)
	if err != nil {
		return gatewayCandidate{}, sink.Issues(), err
	}
	if issues := protocol.CheckRoute(projected, candidate.compiled, constrained, candidate.scope, candidate.operation.Transport); len(issues) != 0 {
		return gatewayCandidate{}, sink.Issues(), &protocol.ConversionError{Issues: issues, CandidateOnly: true}
	}
	options := operationOptions
	options.Scope, options.InterleavedThinking = candidate.scope, candidate.operation.IsInterleavedThinking
	options.ClientOutput, options.Diagnostics = projected.ClientOutput, &protocol.DiagnosticSink{}
	matched, err := matchGatewayCombinationChecked(ctx, plan.ingress, candidate, projected, constrained, conversions)
	projected.Model = protocol.StringValue(candidate.model.Identifier())
	if err != nil {
		var failure *protocol.ConversionError
		if errors.As(err, &failure) {
			issues := failure.Issues
			if len(issues) != 0 && issues[0].Code == protocol.UnsupportedCapability && issues[0].Stage == "check" {
				probe := options
				probe.Diagnostics = nil
				_, encodeErr := candidate.compiled.EncodeRequestValue(ctx, projected, probe)
				if ctx.Err() != nil {
					return gatewayCandidate{}, sink.Issues(), ctx.Err()
				}
				issues = gatewayMappingRejection(candidate.compiled.Identity(), issues, encodeErr)
			}
			return gatewayCandidate{}, sink.Issues(), &protocol.ConversionError{Issues: issues, CandidateOnly: true}
		}
		return gatewayCandidate{}, sink.Issues(), err
	}
	options = options.WithWireValidationScope()
	encoded, err := candidate.compiled.EncodeRequestValue(ctx, projected, options)
	if err != nil {
		if ctx.Err() == nil {
			var failure *protocol.ConversionError
			if errors.As(err, &failure) {
				return gatewayCandidate{}, sink.Issues(), &protocol.ConversionError{Issues: failure.Issues, CandidateOnly: true}
			}
		}
		return gatewayCandidate{}, sink.Issues(), err
	}
	if err := candidate.compiled.CheckScopedOperationValueInput(ctx, candidate.operationName, encoded, options); err != nil {
		if ctx.Err() == nil {
			var failure *protocol.ConversionError
			if errors.As(err, &failure) {
				return gatewayCandidate{}, sink.Issues(), &protocol.ConversionError{Issues: failure.Issues, CandidateOnly: true}
			}
		}
		return gatewayCandidate{}, sink.Issues(), err
	}
	var synthesized *gatewaySynthesizedRequest
	if candidateSynthesizesCache(candidate) && candidate.operation.Kind == "generate" {
		probeOptions := options
		probeSink := &protocol.DiagnosticSink{}
		probeOptions.Diagnostics = probeSink
		staged := projected.Clone()
		protocol.SynthesizeCacheBreakpoints(staged, candidate.compiled.Capabilities(protocol.EncodeRequest), probeOptions)
		wire, err := candidate.compiled.EncodeRequestValue(ctx, staged, probeOptions)
		if err == nil {
			err = candidate.compiled.CheckOperationValueInput(ctx, candidate.operationName, wire)
		}
		if err != nil {
			if ctx.Err() != nil {
				return gatewayCandidate{}, nil, ctx.Err()
			}
			// The preflight verified the unsynthesized request. Cache synthesis
			// remains an attempt-time edit, with its own conversion diagnostic.
			encoded = protocol.Value{}
		} else {
			synthesized = &gatewaySynthesizedRequest{request: staged, wire: wire, diagnostics: probeSink}
		}
	}
	candidate.binding, candidate.routeBinding = constrained, matched
	candidate.encoding = &gatewayRequestEncoding{value: encoded, options: options, request: projected, synthesized: synthesized}
	return candidate, sink.Issues(), nil
}

func gatewayMappingRejection(target protocol.Identity, issues []protocol.ConversionIssue, encodeErr error) []protocol.ConversionIssue {
	var failure *protocol.ConversionError
	if !errors.As(encodeErr, &failure) || len(failure.Issues) == 0 {
		return issues
	}
	issue := failure.Issues[0]
	if issue.Protocol != target || issue.Direction != protocol.EncodeRequest || issue.Severity != protocol.SeverityError || issue.Stage != "evaluate" ||
		(issue.Code != protocol.UnsupportedCapability && issue.Code != protocol.ConversionRejected) {
		return issues
	}
	if issue.Path == issues[0].Path || strings.HasPrefix(issue.Path, issues[0].Path+"/") {
		return append([]protocol.ConversionIssue{issue}, issues...)
	}
	return issues
}

// --- gateway_request_metadata.go ---

var continuationSessionHeaders = [...]string{
	"x-elysia-session-id",
	"x-claude-code-session-id",
	"claude-code-session-id",
	"x-session-id",
	"session_id",
}

func continuationSessionText(c *app.RequestContext, raw string) string {
	for _, name := range continuationSessionHeaders {
		if b := c.Request.Header.Peek(name); len(b) > 0 {
			if value := strings.TrimSpace(string(b)); value != "" && len(value) <= 512 {
				return value
			}
		}
	}
	if !protocol.FastContainsJSONKey(raw, "metadata") {
		return ""
	}
	v, err := protocol.ParseValueText(raw)
	if err != nil {
		return ""
	}
	return continuationSession(c, v)
}

func continuationSession(c *app.RequestContext, v protocol.Value) string {
	for _, name := range continuationSessionHeaders {
		if raw := c.Request.Header.Peek(name); len(raw) > 0 {
			if value := strings.TrimSpace(string(raw)); value != "" && len(value) <= 512 {
				return value
			}
		}
	}
	if !protocol.FastContainsJSONKey(v.JSONString(), "metadata") {
		return ""
	}
	reader := (protocol.EvaluationContext{}).WithValueReader(v)
	fields, _ := reader.ReadObject(v)
	metadata, _ := reader.ReadObject(fields["metadata"])
	var session string
	if metadata["session_id"].Decode(&session) == nil && session != "" && len(session) <= 512 {
		return session
	}
	var user string
	if metadata["user_id"].Decode(&user) == nil {
		if i := strings.LastIndex(user, "_session_"); i >= 0 {
			session = user[i+9:]
			if session != "" && len(session) <= 512 {
				return session
			}
		}
	}
	return ""
}

// --- gateway_request_wire.go ---

func (candidate gatewayCandidate) finalizeRequestWire(ctx context.Context, wire protocol.Value, route protocol.ConversionContext, options protocol.EvaluationContext) (protocol.Value, error) {
	requestProtocol := candidate.compiled
	isTokenCount := candidate.operation.Kind == "count_tokens"
	hasWireRules := candidate.conversion.HasPhase(protocol.ConversionWire)
	if isTokenCount {
		var exists bool
		requestProtocol, exists = candidate.compiled.TokenCountRequestProtocol(candidate.operationName)
		if !exists {
			return protocol.Value{}, &gatewayFailure{http.StatusBadRequest, protocol.IssuesError(protocol.CheckTokenCountBinding(candidate.binding, candidate.compiled, candidate.operationName))}
		}
	}
	if candidate.registry.PublicationSequence() != 0 {
		if err := candidate.registry.CheckDocumentRevision(ctx, requestProtocol, protocol.EncodeRequest); err != nil {
			return protocol.Value{}, err
		}
	}
	before := wire
	if hasWireRules {
		var err error
		wire, err = candidate.conversion.TransformWire(ctx, wire, route, options.Diagnostics)
		if err != nil {
			return protocol.Value{}, &gatewayFailure{http.StatusBadRequest, err}
		}
	}
	if hasWireRules || isTokenCount {
		decoded, err := requestProtocol.DecodeRequestValue(ctx, wire, options)
		if err != nil {
			return protocol.Value{}, &gatewayFailure{http.StatusBadRequest, err}
		}
		var issues []protocol.ConversionIssue
		if isTokenCount {
			if !decoded.Model.IsString(candidate.model.Identifier()) {
				return protocol.Value{}, &gatewayFailure{http.StatusBadRequest, gatewayIssue(candidate.compiled.Identity(), protocol.ResourceScopeMismatch, "/model", "counting wire changed the authorized model")}
			}
			issues = protocol.CheckTokenCountRequest(decoded, candidate.compiled, candidate.operationName, candidate.binding, candidate.scope)
		} else {
			issues = protocol.CheckRoute(decoded, candidate.compiled, candidate.binding, candidate.scope, candidate.operation.Transport)
		}
		if err := protocol.IssuesError(issues); err != nil {
			return protocol.Value{}, &gatewayFailure{http.StatusBadRequest, err}
		}
		if !isTokenCount && before != wire {
			original, err := requestProtocol.DecodeRequestValue(ctx, before, options)
			if err != nil {
				return protocol.Value{}, &gatewayFailure{http.StatusBadRequest, err}
			}
			if err := candidate.checkWireModel(original.Model, decoded.Model); err != nil {
				return protocol.Value{}, err
			}
			if err := requestProtocol.CheckRequestWireContinuations(ctx, before, wire, options); err != nil {
				return protocol.Value{}, &gatewayFailure{http.StatusBadRequest, err}
			}
		}
	}
	if err := requestProtocol.ValidateRequestOutput(ctx, wire, options); err != nil {
		return protocol.Value{}, err
	}
	if err := candidate.compiled.CheckScopedOperationValueInput(ctx, candidate.operationName, wire, options); err != nil {
		return protocol.Value{}, &gatewayFailure{http.StatusBadRequest, err}
	}
	return wire, nil
}

func (candidate gatewayCandidate) checkWireModel(before, after protocol.Value) error {
	var original, updated string
	if before == after || before.Decode(&original) == nil && after.Decode(&updated) == nil && !before.IsNull() && !after.IsNull() && original == updated {
		return nil
	}
	return &gatewayFailure{http.StatusBadRequest, gatewayIssue(candidate.compiled.Identity(), protocol.ResourceScopeMismatch, "/model", "request wire changed the authorized model")}
}

// --- gateway_response.go ---

func (s *Server) forwardGatewayResponse(ctx context.Context, c *app.RequestContext, record *usageRecord, plan *gatewayResponsePlan, candidate gatewayCandidate, response *http.Response, responseRoute protocol.ConversionContext, options protocol.EvaluationContext) error {
	isDeliveryPending := false
	if continuation := candidate.continuation; continuation != nil {
		defer func() {
			if !isDeliveryPending {
				continuation.binding.Release()
			}
		}()
	}
	body, err := protocol.ReadBoundedBodyText(response.Body, candidate.compiled.ResourceLimits().BufferBytes, response.ContentLength)
	if err != nil {
		return protocol.AnnotateResourceError(err, candidate.compiled.Identity(), protocol.DecodeResponse, "read.response")
	}
	record.ProviderResponse = record.sanitizeBodyText(body)
	options = options.WithNativeResponseReplay(candidate.compiled, plan.ingress, candidate.conversion, candidate.operation.Transport).WithWireValidationScope()
	semantic, sourceWire, err := candidate.compiled.DecodeResponseText(ctx, body, options)
	if err != nil {
		return err
	}
	updateRecordProtocolUsage(record, semantic.Usage)
	if protocol.CheckGenerationOutcome(semantic) != nil {
		return projectGatewayFailure(ctx, record, http.StatusBadGateway, semantic, plan.ingress, candidate, options)
	}
	if err := protocol.IssuesError(protocol.CheckModelResponse(semantic, candidate.compiled, candidate.binding, candidate.scope)); err != nil {
		return err
	}
	if err := s.captureContinuationResponse(ctx, candidate.continuation, semantic); err != nil {
		return err
	}
	route := responseRoute.WithOperation(options).WithOwnedInput()
	if candidate.continuation != nil {
		route = route.WithContinuation(candidate.continuation.binding, candidate.continuation.requireCarrier)
	}
	route, err = route.WithObservedResponseValue(sourceWire)
	if err != nil {
		return err
	}
	semantic, err = candidate.conversion.Response(ctx, semantic, route, options.Diagnostics)
	if err != nil {
		return err
	}
	applyClientModelAlias(semantic, plan.clientModel)
	before, err := plan.ingress.EncodeResponseValue(ctx, semantic, options.WithClientModel(plan.clientModel))
	if err != nil {
		return err
	}
	route.ResponseWire = true
	output, err := candidate.conversion.TransformWire(ctx, before, route, options.Diagnostics)
	if err != nil {
		return err
	}
	if candidate.continuation != nil {
		options = options.WithContinuation(candidate.continuation.binding).WithDocumentInstructions()
		output, err = plan.ingress.EncodeContinuationResponse(ctx, output, options)
		if err != nil {
			return err
		}
	}
	if err := plan.ingress.ValidateResponseOutput(ctx, before, output, options); err != nil {
		return route.AttributeResponseFailure(err, semantic, output)
	}
	if output.Len() > plan.ingress.ResourceLimits().BufferBytes {
		return protocol.IssuesError([]protocol.ConversionIssue{{Code: protocol.LimitExceeded, Severity: protocol.SeverityError, Stage: "continuation", Path: "/response", Reason: "response including continuation carriers exceeds target buffer limit"}})
	}
	if candidate.continuation != nil {
		if err := candidate.continuation.binding.CheckPendingDelivery(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	record.ResponseExecution = "vm"
	record.FirstByteMs = time.Since(record.StartedAt).Milliseconds()
	isDeliveryPending = scheduleGatewayContinuationDelivery(c, candidate.continuation)
	c.SetStatusCode(http.StatusOK)
	c.SetContentType("application/json")
	c.SetBodyString(output.JSONString())
	return nil
}

func scheduleGatewayContinuationDelivery(c *app.RequestContext, continuation *gatewayContinuation) bool {
	if continuation != nil && continuation.binding.HasPending() {
		binding := continuation.binding
		state := ensureHTTPDeliveryState(c)
		onHTTPComplete(c, func() {
			defer binding.Release()
			if state.result.Outcome == deliveryCompleted {
				// Validation has confirmed every planned carrier. Failure here is
				// an internal ownership violation, not a recoverable I/O outcome.
				if err := binding.CommitDelivery(); err != nil {
					panic(err)
				}
			}
		})
		return true
	}
	return false
}

// --- gateway_route.go ---

type gatewayCandidate struct {
	registry            protocol.RegistryView
	finalAttempt        bool
	encoding            *gatewayRequestEncoding
	conversion          *protocol.CompiledConversion
	routeBinding        protocol.Binding
	prepared            *protocol.Request
	continuation        *gatewayContinuation
	model               config.ModelRef
	compiled            *protocol.Compiled
	binding             protocol.Binding
	operation           protocol.Operation
	operationName       string
	scope               protocol.Scope
	combinations        []protocol.CombinationReport
	bindingContractHash string
}

type gatewayPlan struct {
	bodyBytes     int
	carriers      []string
	session       string
	group         *config.ModelGroupConfig
	request       *protocol.Request
	candidates    []gatewayCandidate
	ingress       *protocol.Compiled
	operation     protocol.Operation
	operationName string

	// clientModel and clientStructure describe the request as the client sent
	// it. A single-candidate conversion may rewrite plan.request in place.
	clientModel     protocol.Value
	clientStructure []systemNodeStructure
}

func (s *Server) prepareGatewayPlan(ctx context.Context, c *app.RequestContext, view protocol.RegistryView, ingress *protocol.Compiled, path string, body string, record *usageRecord) (*gatewayPlan, error) {
	if err := view.CheckDocumentRevision(ctx, ingress, protocol.DecodeRequest); err != nil {
		return nil, err
	}
	if !ingress.Supports(protocol.DecodeRequest) {
		return nil, gatewayIssue(ingress.Identity(), protocol.UnsupportedCapability, "/directions", "protocol is not a client ingress")
	}
	conversions, err := s.pinGatewayConversions(ctx)
	if err != nil {
		return nil, err
	}
	var input protocol.Value
	hasPossibleCarrier := ingress.HasPossibleContinuationCarrierText(body)
	if !ingress.HasNativeCodec() || hasPossibleCarrier {
		input, err = protocol.ParseObservedValueText(ctx, protocol.DecodeRequest, body)
		if err != nil {
			return nil, err
		}
	}
	ctx = protocol.WithDocumentMetrics(ctx, len(body))
	var session string
	if !input.IsZero() {
		session = continuationSession(c, input)
	} else {
		session = continuationSessionText(c, body)
	}
	plan := &gatewayPlan{ingress: ingress, session: session, bodyBytes: len(body)}
	operationOptions, err := (protocol.EvaluationContext{}).WithOperation(record.RequestID, record.StartedAt.Unix())
	if err != nil {
		return nil, err
	}
	options := operationOptions
	headerControls, err := ingress.ResolveHeaderControls(ctx, func(name string) string { return string(c.GetHeader(name)) })
	if err != nil {
		return nil, err
	}
	options.InterleavedThinking = headerControls.IsInterleavedThinking
	options.Values = protocol.Object{"path": protocol.StringValue(path)}
	if ingress.HasPathParams() {
		for _, operation := range ingress.OperationRoutes() {
			if parameters, matches := protocol.MatchOperationPath(operation.Path, path); matches {
				for name, value := range parameters {
					options.Values[name] = protocol.StringValue(value)
				}
			}
		}
	}
	decodeOptions := options.WithDocumentInstructions().WithWireValidationScope()
	if hasPossibleCarrier {
		decodeOptions, plan.carriers, err = ingress.ExtractContinuations(ctx, input, decodeOptions)
		if err != nil {
			return nil, err
		}
	}
	return plan, s.prepareGatewayRequest(ctx, c, view, conversions, plan, path, body, input, decodeOptions, operationOptions, record)
}

func makeGatewayCandidate(view protocol.RegistryView, bindings []storage.ProtocolBinding, model config.ModelRef, transport protocol.Transport, kind string) (gatewayCandidate, *protocol.ConversionError) {
	candidate := gatewayCandidate{model: model, registry: view}
	entry, exists := selectProtocolBinding(bindings, model)
	if !exists {
		return candidate, gatewayIssue(protocol.Identity{}, protocol.VerificationRequired, "/binding", "model has no protocol binding")
	}
	if entry.Unbound {
		return candidate, gatewayIssue(protocol.Identity{}, protocol.VerificationRequired, "/binding", "模型已取消协议绑定，请先选择协议")
	}
	binding := entry.Binding
	compiled, _ := view.Pin(binding.ProtocolID)
	if kind != "count_tokens" || compiled == nil {
		if issues := protocol.CheckBinding(binding, compiled); len(issues) > 0 {
			return candidate, &protocol.ConversionError{Issues: issues}
		}
	}
	if kind == "generate" && binding.Wait != nil {
		for name, operation := range compiled.OperationRoutes() {
			if name == binding.Operation && operation.Kind == "submit" {
				kind = "submit"
			}
		}
	}
	selectedOperation := binding.Operation
	if kind == "count_tokens" {
		selected, _ := compiled.OperationReadOnly(selectedOperation)
		if selected.Kind != kind {
			selectedOperation = ""
		}
	}
	for name, entry := range compiled.OperationRoutes() {
		isCompatibleStream := (transport == protocol.SSE || transport == protocol.NDJSON) && (entry.Transport == protocol.SSE || entry.Transport == protocol.NDJSON)
		if entry.Kind != kind || (entry.Transport != transport && !isCompatibleStream) || !slices.Contains(binding.Transports, entry.Transport) || (selectedOperation != "" && name != selectedOperation) {
			continue
		}
		if candidate.operationName != "" {
			return candidate, gatewayIssue(compiled.Identity(), protocol.InvalidDefinition, "/operations", "multiple matching upstream operations require an explicit selection")
		}
		candidate.operationName = name
	}
	if candidate.operationName == "" {
		return candidate, gatewayIssue(compiled.Identity(), protocol.UnsupportedCapability, "/operations", "upstream has no operation for the requested transport")
	}
	if kind == "count_tokens" {
		if issues := protocol.CheckTokenCountBinding(binding, compiled, candidate.operationName); len(issues) > 0 {
			return candidate, &protocol.ConversionError{Issues: issues}
		}
	}
	operation, _ := compiled.OperationReadOnly(candidate.operationName)
	candidate.binding, candidate.compiled, candidate.operation, candidate.scope = binding, compiled, operation, modelProtocolScope(model)
	candidate.combinations = entry.Combinations
	return candidate, nil
}

func (s *Server) verifyGatewayBinding(ctx context.Context, view protocol.RegistryView, binding storage.ProtocolBinding, excludedIDs ...string) ([]protocol.CombinationReport, error) {
	policies, bindings, _, err := s.store.ConversionSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	replaced := false
	for i, old := range bindings {
		if old.Key() == binding.Key() {
			bindings[i], replaced = binding, true
		}
	}
	if !replaced {
		bindings = append(bindings, binding)
	}
	definitions := conversionDefinitions{}
	for _, id := range view.IDs() {
		definitions[id], _ = view.Pin(id)
	}
	verified, err := s.verifyConversionBindings(ctx, definitions, policies, bindings, conversionBindingScope{changed: &binding})
	if err != nil {
		return nil, err
	}
	for _, item := range verified {
		if item.Key() == binding.Key() {
			reports := slices.DeleteFunc(slices.Clone(item.Combinations), func(report protocol.CombinationReport) bool {
				for _, id := range excludedIDs {
					if source := definitions[id]; source != nil && source.Hash() == report.SourceHash {
						return true
					}
				}
				return false
			})
			return reports, nil
		}
	}
	return nil, fmt.Errorf("binding disappeared during verification")
}

func hasPassingGatewayCombination(reports []protocol.CombinationReport) bool {
	for _, report := range reports {
		if report.Passed {
			return true
		}
	}
	return false
}

func matchGatewayCombination(ctx context.Context, ingress *protocol.Compiled, candidate gatewayCandidate, request *protocol.Request, constrained protocol.Binding) (protocol.Binding, error) {
	// The actual upstream contract is mandatory even when a compatibility
	// profile omits metadata restored by the authenticated recovery channel.
	if issues := protocol.CheckRoute(request, candidate.compiled, constrained, candidate.scope, candidate.operation.Transport); len(issues) > 0 {
		return protocol.Binding{}, &protocol.ConversionError{Issues: issues}
	}
	return matchGatewayCombinationChecked(ctx, ingress, candidate, request, constrained, nil)
}

func sameCapabilitySet(a, b protocol.CapabilitySet) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func matchGatewayCombinationChecked(ctx context.Context, ingress *protocol.Compiled, candidate gatewayCandidate, request *protocol.Request, constrained protocol.Binding, conversions *gatewayConversionSnapshot) (protocol.Binding, error) {
	profileRequest := request
	if candidate.continuation != nil && len(candidate.continuation.restored) > 0 {
		profileRequest = request.Clone()
		var strip func([]protocol.Node)
		strip = func(nodes []protocol.Node) {
			for i := range nodes {
				n := &nodes[i]
				if candidate.continuation.restored[protocol.ContinuationNodeDigest(*n)] {
					n.Resources = slices.DeleteFunc(n.Resources, func(r protocol.Resource) bool { return protocol.IsContinuationResource(r) })
				}
				strip(n.Children)
			}
		}
		strip(profileRequest.Content)
	}
	return matchGatewayCombinationEvidence(ingress, candidate, constrained, conversions, func(report protocol.CombinationReport) error {
		return candidate.compiled.CheckRequestScope(ctx, request, report.RequestScope, candidate.operation.Transport)
	}, func(report protocol.CombinationReport) []protocol.ConversionIssue {
		return protocol.CheckCombinationRequest(profileRequest, report, candidate.compiled.Identity())
	}, func(binding protocol.Binding) []protocol.ConversionIssue {
		if profileRequest == request && sameCapabilitySet(binding.Capabilities, constrained.Capabilities) {
			return nil
		}
		return protocol.CheckRoute(profileRequest, candidate.compiled, binding, candidate.scope, candidate.operation.Transport)
	})
}

func matchGatewayCombinationEvidence(ingress *protocol.Compiled, candidate gatewayCandidate, constrained protocol.Binding, conversions *gatewayConversionSnapshot, checkScope func(protocol.CombinationReport) error, checkProfile func(protocol.CombinationReport) []protocol.ConversionIssue, checkRoute func(protocol.Binding) []protocol.ConversionIssue) (protocol.Binding, error) {
	var verificationDiagnostics []protocol.ConversionIssue
	var scopeDiagnostics, profileDiagnostics, deliveryDiagnostics []protocol.ConversionIssue
	contractHash := candidate.bindingContractHash
	if contractHash == "" {
		contractHash = protocol.CapabilityContractHash(candidate.binding.Capabilities)
	}
	policyHash := protocol.ConversionHash(candidate.conversion)
	expectedContext := conversions.cachedContextHash(ingress, candidate)
	for _, report := range candidate.combinations {
		if report.Transport != "" && report.Transport != candidate.operation.Transport {
			continue
		}
		if report.SourceHash != ingress.Hash() || report.TargetHash != candidate.compiled.Hash() || report.CompilerVersion != protocol.CompilerVersion || report.Kind != protocol.OfflineVerification || report.BindingHash != contractHash || report.SourceSamplesHash != ingress.SamplesHash() || report.TargetSamplesHash != candidate.compiled.SamplesHash() {
			continue
		}
		if report.ContextHash != expectedContext || report.PolicyHash != policyHash {
			continue
		}
		var deliveryIssue *protocol.ConversionIssue
		if !report.Passed {
			verificationDiagnostics = append(verificationDiagnostics, report.Issues...)
			deliveryIssue = gatewayStreamDispositionIssue(ingress, candidate, constrained, report)
			if deliveryIssue == nil {
				continue
			}
		}
		if checkProfile != nil {
			if issues := checkProfile(report); len(issues) > 0 {
				if report.Passed {
					profileDiagnostics = append(profileDiagnostics, issues...)
				}
				continue
			}
		}
		matched := constrained
		sameCaps := true
		for capability, supported := range constrained.Capabilities {
			if supported && !report.Capabilities[capability] {
				sameCaps = false
				break
			}
		}
		if !sameCaps {
			matched.Capabilities = make(protocol.CapabilitySet, len(constrained.Capabilities))
			for capability, supported := range constrained.Capabilities {
				matched.Capabilities[capability] = supported && report.Capabilities[capability]
			}
		}
		if issues := checkRoute(matched); len(issues) > 0 {
			if report.Passed {
				profileDiagnostics = append(profileDiagnostics, issues...)
			}
			continue
		}
		if err := checkScope(report); err != nil {
			if deliveryIssue != nil {
				continue
			}
			var failure *protocol.ConversionError
			if !errors.As(err, &failure) {
				return protocol.Binding{}, err
			}
			scopeDiagnostics = append(scopeDiagnostics, failure.Issues...)
			continue
		}
		if deliveryIssue != nil {
			deliveryDiagnostics = append(deliveryDiagnostics, *deliveryIssue)
			continue
		}
		return matched, nil
	}
	requestDiagnostics := append(scopeDiagnostics, deliveryDiagnostics...)
	requestDiagnostics = append(requestDiagnostics, profileDiagnostics...)
	if len(requestDiagnostics) == 0 {
		reason := fmt.Sprintf("no passing paired offline verification for the current binding on transport %q; review the binding's verification diagnostics", candidate.operation.Transport)
		requestDiagnostics = gatewayIssue(candidate.compiled.Identity(), protocol.VerificationRequired, "/binding/combinations", reason).Issues
	}
	return protocol.Binding{}, &protocol.ConversionError{Issues: append(requestDiagnostics, verificationDiagnostics...)}
}

func gatewayStreamDispositionIssue(ingress *protocol.Compiled, candidate gatewayCandidate, constrained protocol.Binding, report protocol.CombinationReport) *protocol.ConversionIssue {
	if candidate.conversion == nil || candidate.operation.Kind != "generate" || candidate.operation.Transport == protocol.WebSocket || report.Transport == protocol.HTTPJSON ||
		!slices.ContainsFunc(constrained.Transports, func(transport protocol.Transport) bool {
			return transport == protocol.SSE || transport == protocol.NDJSON
		}) {
		return nil
	}
	for _, issue := range report.Issues {
		if issue.Severity != protocol.SeverityError || issue.Code != protocol.ConversionRejected || issue.Fidelity != "rejected" || issue.PolicyHash != report.PolicyHash ||
			issue.Protocol != ingress.Identity() || issue.Direction != protocol.EncodeEvent || issue.Stage != "conversion.event" || issue.Evidence == "" {
			continue
		}
		if !slices.ContainsFunc(candidate.conversion.Policy.Rules, func(rule protocol.ConversionRule) bool {
			return rule.ID == issue.RuleID && rule.Enabled && rule.Phase == protocol.ConversionEvent && rule.Action == "stream_disposition"
		}) {
			continue
		}
		if slices.ContainsFunc(report.Checks, func(check protocol.VerificationCheck) bool {
			return check.SampleID == issue.Evidence && check.Direction == protocol.EncodeEvent && !check.Passed && !check.Skipped && !check.Rejected &&
				!slices.ContainsFunc(check.Capabilities, func(capability protocol.Capability) bool {
					return !constrained.Capabilities[capability] || !report.Capabilities[capability]
				})
		}) {
			return &issue
		}
	}
	return nil
}

func (candidate gatewayCandidate) conversionContext(ingress *protocol.Compiled, response bool) protocol.ConversionContext {
	source, target := ingress.Identity(), candidate.compiled.Identity()
	if response {
		source, target = target, source
	}
	route := protocol.ConversionContext{ResponseWire: response, Reasoning: candidate.binding.Reasoning, InterleavedThinking: candidate.operation.IsInterleavedThinking, Scope: candidate.scope, Source: source, Target: target, Model: candidate.model.Identifier(), Operation: candidate.operationName, Transport: candidate.operation.Transport}
	if response && candidate.continuation != nil {
		return route.WithContinuation(candidate.continuation.binding, candidate.continuation.requireCarrier)
	}
	return route
}

func modelProtocolScope(model config.ModelRef) protocol.Scope {
	account := sha256.Sum256([]byte(model.SourceID + nulSeparator + model.APIKey))
	return protocol.Scope{Provider: model.SourceID, Account: hex.EncodeToString(account[:]), Model: model.Identifier()}
}

func constrainGatewayCapabilities(binding protocol.Binding, model config.ModelRef, group *config.ModelGroupConfig, bindings []storage.ProtocolBinding) protocol.Binding {
	toolsAllowed := model.ToolsCapable && (group.ToolsCapable == nil || *group.ToolsCapable)
	mediaAllowed := model.VisionCapable && (group.VisionCapable == nil || *group.VisionCapable)
	hasGroupOverride := false
	for _, entry := range bindings {
		if entry.Kind == "group" && entry.GroupID == group.ID {
			hasGroupOverride = true
			break
		}
	}
	if !hasGroupOverride && toolsAllowed && mediaAllowed {
		return binding
	}
	capabilities := make(protocol.CapabilitySet, len(binding.Capabilities))
	for capability, supported := range binding.Capabilities {
		capabilities[capability] = supported
	}
	if hasGroupOverride {
		for _, entry := range bindings {
			if entry.Kind != "group" || entry.GroupID != group.ID {
				continue
			}
			for capability := range capabilities {
				capabilities[capability] = capabilities[capability] && entry.Binding.Capabilities[capability]
			}
		}
	}
	if !toolsAllowed {
		for _, capability := range toolCapabilityFamily {
			capabilities[capability] = false
		}
	}
	if !mediaAllowed {
		for _, capability := range mediaCapabilityFamily {
			capabilities[capability] = false
		}
	}
	binding.Capabilities = capabilities
	return binding
}

func selectGatewayIngressOperation(compiled *protocol.Compiled, method, path string, stream protocol.Value) (string, protocol.Operation, error) {
	type choice struct {
		name   string
		stream bool
	}
	var choices []choice
	for name, operation := range compiled.OperationRoutes() {
		_, isMatch := protocol.MatchOperationPath(operation.Path, path)
		if operation.Method == method && isMatch && (operation.Kind == "generate" || operation.Kind == "session" || operation.Kind == "submit") {
			choices = append(choices, choice{name, operation.Transport != protocol.HTTPJSON})
		}
	}
	if len(choices) > 1 {
		var isStream bool
		if !stream.IsZero() {
			if err := stream.Decode(&isStream); err != nil {
				return "", protocol.Operation{}, err
			}
		}
		choices = slices.DeleteFunc(choices, func(candidate choice) bool { return candidate.stream != isStream })
	}
	if len(choices) != 1 {
		return "", protocol.Operation{}, gatewayIssue(compiled.Identity(), protocol.InvalidDefinition, "/operations", "client path/method does not select one generation operation")
	}
	name := choices[0].name
	operation, _ := compiled.OperationReadOnly(name)
	if operation.Transport == protocol.HTTPJSON && !compiled.Supports(protocol.EncodeResponse) {
		return "", protocol.Operation{}, gatewayIssue(compiled.Identity(), protocol.UnsupportedCapability, "/directions/encode_response", "HTTP ingress requires a response encoder")
	}
	if operation.Transport != protocol.HTTPJSON && !compiled.Supports(protocol.EncodeEvent) {
		return "", protocol.Operation{}, gatewayIssue(compiled.Identity(), protocol.UnsupportedCapability, "/directions/encode_event", "streaming ingress requires an event encoder")
	}
	return name, operation, nil
}

func gatewayRequestScope(plan *gatewayPlan, scoped bool) (protocol.Scope, error) {
	if !scoped {
		return protocol.Scope{}, nil
	}
	scope := plan.candidates[0].scope
	for _, candidate := range plan.candidates {
		if scope != candidate.scope {
			return protocol.Scope{}, gatewayIssue(plan.ingress.Identity(), protocol.ResourceScopeMismatch, "/resources", "resource provenance is ambiguous across model accounts; use a single scoped binding")
		}
	}
	return scope, nil
}

func (s *Server) bindGatewayRoute(ctx context.Context, c *app.RequestContext, bindings []storage.ProtocolBinding, plan *gatewayPlan, path string, model, stream protocol.Value, record *usageRecord) error {
	ingress := plan.ingress

	name, operation := plan.operationName, plan.operation
	if name == "" {
		var err error
		name, operation, err = selectGatewayIngressOperation(ingress, string(c.Method()), path, stream)
		if err != nil {
			return err
		}
	}
	plan.operation = operation
	plan.operationName = name
	record.Stream = operation.Transport != protocol.HTTPJSON
	var groupName string
	if err := model.Decode(&groupName); err != nil || strings.TrimSpace(groupName) == "" {
		return gatewayIssue(ingress.Identity(), protocol.InvalidInput, "/model", "request requires a model group")
	}
	record.RequestedModelGroup = groupName
	if !s.tokenAllowsGroup(ctx, c, groupName) {
		return &gatewayFailure{http.StatusForbidden, fmt.Errorf("API key is not allowed to access this model group")}
	}
	group, failure := s.validateModelGroup(ctx, groupName)
	if failure != nil {
		return &gatewayFailure{failure.Class.HTTPStatus(), failure}
	}
	plan.group = group
	setRecordGroup(record, group)
	for _, binding := range bindings {
		if binding.Kind != "group" || binding.GroupID != group.ID {
			continue
		}
		if binding.Unbound {
			return gatewayIssue(ingress.Identity(), protocol.UnsupportedCapability, "/binding", "model group is explicitly unbound; select a protocol before calling")
		}
		var issues []protocol.ConversionIssue
		if operation.Kind == "count_tokens" {
			issues = protocol.CheckTokenCountBinding(binding.Binding, ingress, name)
		} else {
			issues = protocol.CheckIngressBinding(binding.Binding, ingress)
		}
		if err := protocol.IssuesError(issues); err != nil {
			return err
		}
		if !slices.Contains(binding.Binding.Transports, operation.Transport) {
			return gatewayIssue(ingress.Identity(), protocol.UnsupportedCapability, "/binding/transports", "group binding disallows this client transport")
		}
	}
	return nil
}

func (s *Server) collectGatewayCandidates(view protocol.RegistryView, conversions *gatewayConversionSnapshot, plan *gatewayPlan, record *usageRecord) error {
	models := s.scheduler.Candidates(plan.group)
	if sticky := s.affinity.get(record.KeyHash, plan.group.ID); sticky != "" {
		models = applyAffinity(models, sticky)
	}
	var bindings []storage.ProtocolBinding
	if conversions != nil {
		bindings = conversions.bindings
	}
	models = s.scheduler.ExpandProtocolAndKeys(models, plan.ingress.Identity().DefinitionID, bindings)
	var diagnostics []protocol.ConversionIssue
	for _, model := range models {
		candidate, err := conversions.cachedCandidate(view, model, plan.operation.Transport, plan.operation.Kind)
		if err != nil {
			diagnostics = append(diagnostics, err.Issues...)
			continue
		}
		plan.candidates = append(plan.candidates, candidate)
	}
	if len(plan.candidates) == 0 {
		if len(diagnostics) > 0 {
			return protocol.IssuesError(diagnostics)
		}
		return gatewayIssue(plan.ingress.Identity(), protocol.VerificationRequired, "/binding", "no model has a verified protocol binding for this transport")
	}
	return nil
}
