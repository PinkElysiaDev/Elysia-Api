package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/internal/routing"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/storage"
	"github.com/hertz-contrib/websocket"
)

// --- gateway_protocol.go ---

type gatewayFailure struct {
	status int
	cause  error
}

// upstreamFailure holds an error body already encoded by the pinned ingress.
type upstreamFailure struct {
	cause error
	body  []byte
}

func (failure *upstreamFailure) Error() string { return failure.cause.Error() }
func (failure *upstreamFailure) Unwrap() error { return failure.cause }

func (failure *gatewayFailure) Error() string {
	return fmt.Sprintf("HTTP %d: %v", failure.status, failure.cause)
}
func (failure *gatewayFailure) Unwrap() error { return failure.cause }

func gatewayIssue(identity protocol.Identity, code protocol.IssueCode, path, reason string) *protocol.ConversionError {
	return &protocol.ConversionError{Issues: []protocol.ConversionIssue{{Code: code, Severity: protocol.SeverityError, Protocol: identity, Direction: protocol.EncodeRequest, Stage: "routing", Path: path, Reason: reason, Suggestion: "Correct the protocol/model binding or select a compatible model group."}}}
}

func (s *Server) gatewayProtocol(ctx context.Context, c *app.RequestContext) {
	selection, ok := s.requireIngress(c)
	if !ok {
		return
	}
	service, view, ingress := selection.service, selection.view, selection.compiled
	if s.serveTokenCounting(ctx, c, selection) {
		return
	}
	if s.serveGatewayJobControl(ctx, c, service, ingress) {
		return
	}
	path := selection.path
	if s.serveModelCatalog(ctx, c, ingress, path) {
		return
	}
	if operation, exists := gatewaySessionOperation(ingress, string(c.Method()), path); exists {
		handshake, err := readSessionHandshake(c, operation)
		if err != nil {
			s.writeIngressError(ctx, c, &builtin.GatewayError{Class: builtin.ErrorClassInvalidRequest, Message: err.Error()})
			return
		}
		s.serveGatewaySession(ctx, c, view, ingress, path, handshake.Bytes())
		return
	}
	defer s.releaseGatewayPreparation(c)
	body, ok := s.readGatewayRequest(ctx, c, ingress)
	if !ok {
		return
	}
	s.serveProtocolRequestText(ctx, c, view, ingress, path, body)
}

func (s *Server) serveProtocolRequestText(ctx context.Context, c *app.RequestContext, view protocol.RegistryView, ingress *protocol.Compiled, path string, body string) {
	var budgetOK bool
	ctx, budgetOK = s.pinProtocolRequest(ctx, c)
	if !budgetOK {
		return
	}
	if err := s.acquireGatewayPreparation(ctx, c, int64(len(body))); err != nil {
		s.rejectPreparation(ctx, c, ingress, err)
		return
	}
	defer s.releaseGatewayPreparation(c)
	start := time.Now()
	record := s.newUsageRecord(c, start, builtin.FormatType(ingress.Identity().Family))
	record.IncomingBody = record.sanitizeBodyText(body)
	record.IngressRevision, record.SourceEndpoint, record.SourceFormat = ingress.Hash(), string(c.Path()), ingress.Identity().DefinitionID
	record.RelayMode = "protocol_v2"
	installDownstreamCapture(c, record, downstreamCaptureLimit(s.usageLogConfig()))
	isTaskOwned := false
	defer func() {
		if !isTaskOwned {
			s.recordHTTPUsage(c, record)
		}
	}()
	plan, err := s.prepareGatewayPlan(ctx, c, view, ingress, path, body, record)
	if err != nil {
		s.failGateway(ctx, c, record, http.StatusBadRequest, err)
		return
	}
	defer plan.releasePreparation()
	if plan.candidates[0].operation.Kind == "submit" {
		s.releaseGatewayPreparation(c) // Task workers have their own lifetime/admission.
		isTaskOwned = s.submitGatewayJob(ctx, c, record, plan, plan.candidates[0])
		return
	}
	record.Stream = plan.operation.Transport != protocol.HTTPJSON
	estimate := s.estimateGatewayReservation(plan)
	if *s.config.GetUsageConfig().EstimateWhenMissing {
		record.Usage.Estimated, record.Usage.EstimatedTokens, record.UsageSource = true, estimate, "protocol_estimate"
	}
	release, err := s.limiter.Acquire(plan.group, estimate)
	if err != nil {
		s.failGateway(ctx, c, record, http.StatusTooManyRequests, err)
		return
	}
	defer release()
	defer func() {
		if record.ProtocolUsage != nil {
			usage := record.ProtocolUsage
			var total int64
			if usage.Total != nil {
				total = usage.Total.Count
			} else {
				if usage.Input != nil {
					total += usage.Input.Count
				}
				if usage.Output != nil {
					total += usage.Output.Count
				}
			}
			s.limiter.Adjust(plan.group.ID, int(total), usageDayKey(start))
		}
	}()
	attempts := routing.MaxAttempts(plan.group.MaxRetries, len(plan.candidates))
	var lastFailure error
	for index := range attempts {
		if err := ctx.Err(); err != nil {
			if lastFailure != nil {
				err = lastFailure
			}
			s.failGateway(ctx, c, record, statusClientClosedRequest, err)
			return
		}
		candidate := plan.takeCandidate(index, attempts)
		modelName := candidate.model.Name
		err := s.forwardGateway(ctx, c, record, plan, candidate)
		if err == nil {
			s.affinity.set(record.KeyHash, plan.group.ID, modelName)
			return
		}
		lastFailure = err
		if responseCommitted(c) {
			s.failGateway(ctx, c, record, http.StatusBadGateway, err)
			return
		}
		canRetry := canRetryGeneration(err)
		isLast := index+1 == attempts
		if !canRetry || isLast {
			s.failGateway(ctx, c, record, http.StatusBadGateway, err)
			return
		}
		s.appendRetryEvent(record, index, modelName, err.Error())
		if plan.group.RetryInterval > 0 && !waitForRetryOrCancel(ctx, plan.group.RetryInterval) {
			s.failGateway(ctx, c, record, statusClientClosedRequest, err)
			return
		}
	}
}

func (s *Server) forwardGateway(ctx context.Context, c *app.RequestContext, record *usageRecord, plan *gatewayPlan, candidate gatewayCandidate) error {
	var responseOwnsContinuation bool
	defer func() {
		if candidate.continuation != nil && !responseOwnsContinuation {
			candidate.continuation.binding.Release()
		}
	}()
	// A retry reacquires preparation capacity; no lease spans provider I/O or
	// retry backoff. The initial attempt reuses the ingress/preflight lease.
	if err := s.acquireGatewayPreparation(ctx, c, int64(plan.bodyBytes)); err != nil {
		if preparationStatus(err) == http.StatusServiceUnavailable {
			c.Header("Retry-After", "1")
		}
		return &gatewayFailure{preparationStatus(err), err}
	}
	defer s.releaseGatewayPreparation(c)
	// Capture the current attempt variable, not a value copy retaining history.
	defer func() { candidate.releaseRequestEncoding() }()
	record.UpstreamHTTPStatus = 0
	record.TransportFailure = nil
	record.RequestExecution, record.ResponseExecution = "", ""
	defer s.protocolUses.acquire(candidate.binding.ProtocolID, candidate.compiled.Hash())()
	defer s.protocolUses.acquire(record.SourceFormat, record.IngressRevision)()
	prepareCandidateRecord(record, candidate, plan.clientStructure)
	if err := candidate.registry.CheckDocumentRevision(ctx, candidate.compiled, protocol.EncodeRequest); err != nil {
		return err
	}
	if err := candidate.registry.CheckDocumentRevision(ctx, plan.ingress, protocol.DecodeRequest); err != nil {
		return err
	}
	if err := s.validateOutbound(candidate.model.BaseURL); err != nil {
		return &gatewayFailure{http.StatusForbidden, fmt.Errorf("target base URL rejected: %w", err)}
	}
	encoding := candidate.encoding
	if encoding == nil || encoding.request == nil {
		return gatewayIssue(candidate.compiled.Identity(), protocol.InvalidInput, "/request", "missing authorized request preparation for the selected candidate")
	}
	options := encoding.options
	delivery := plan.responsePlan(options.ClientOutput)
	if candidate.operation.Transport != protocol.HTTPJSON {
		if err := checkGatewayStreamDirections(ctx, candidate.registry, candidate.compiled, plan.ingress); err != nil {
			return err
		}
	}
	if candidate.continuation != nil {
		candidate.continuation.sink = options.Diagnostics
	}
	defer func() { record.appendConversionIssues(options.Diagnostics.Issues()) }()
	if candidateSynthesizesCache(candidate) {
		capabilities := candidate.compiled.Capabilities(protocol.EncodeRequest)
		if precomputed := encoding.synthesized; precomputed != nil {
			// The probe already synthesized this request and encoded it. Its wire
			// is reused; the encode's diagnostics are replayed because the probe
			// ran without the record's sink. Synthesis runs again on the
			// synthesized request only for the warning it reports on an
			// over-full marker set; it places nothing a second time.
			encoding.request, encoding.value = precomputed.request, precomputed.wire
			if options.Diagnostics != nil {
				for _, issue := range precomputed.diagnostics.Issues() {
					options.Diagnostics.Add(issue)
				}
			}
		}
		protocol.SynthesizeCacheBreakpoints(encoding.request, capabilities, options)
	}
	if *s.config.GetUsageConfig().EstimateWhenMissing {
		record.Usage.Estimated, record.Usage.EstimatedTokens, record.UsageSource = true, s.estimateProtocolTokens(encoding.request), "protocol_estimate"
	}
	record.SystemStructure.Before = plan.clientStructure
	record.SystemStructure.After = systemStructure(encoding.request)
	wireValue := encoding.value
	if wireValue.IsZero() {
		var err error
		wireValue, err = candidate.compiled.EncodeRequestValue(ctx, encoding.request, options)
		if err != nil {
			return &gatewayFailure{http.StatusBadRequest, err}
		}
	}
	wireValue, err := candidate.finalizeRequestWire(ctx, wireValue, candidate.conversionContext(plan.ingress, false).WithOperation(options), options)
	if err != nil {
		return err
	}
	options = options.WithoutWireValidationScope()
	responseRoute, err := candidate.conversionContext(plan.ingress, true).WithRequestObservations(plan.ingress, candidate.compiled, wireValue)
	if err != nil {
		return err
	}
	setRecordModel(record, candidate.model, builtin.Platform("custom:"+candidate.binding.ProtocolID))
	record.UpstreamRevision, record.TargetEndpoint, record.TargetFormat = candidate.compiled.Hash(), candidate.operation.Path, candidate.binding.ProtocolID
	record.OutgoingBody = record.sanitizeBodyText(wireValue.JSONString())
	record.RequestExecution = "vm"
	candidate.releaseRequestEncoding()
	candidate.encoding = nil
	if candidate.finalAttempt {
		plan.releasePreparation()
	}
	s.releaseGatewayPreparation(c)
	response, err := s.protocolTransport.SendProtocolRequestText(ctx, candidate.model.BaseURL, candidate.model.APIKey, candidate.operation, wireValue.JSONString(), map[string]string{"model": candidate.model.Identifier()})
	if err != nil {
		return err
	}
	defer response.Body.Close()
	record.UpstreamHTTPStatus = response.StatusCode
	record.TargetEndpoint = response.Request.URL.EscapedPath()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		body, err := protocol.ReadBoundedBody(response.Body, candidate.compiled.ResourceLimits().BufferBytes)
		if err != nil {
			return &upstreamHTTPFailure{&gatewayFailure{response.StatusCode, attachFailureDiagnostics(protocol.CheckGenerationOutcome(fallbackHTTPFailure(response.StatusCode)), protocol.AnnotateResourceError(err, candidate.compiled.Identity(), protocol.DecodeResponse, "read.response"))}}
		}
		record.ProviderResponse = record.sanitizeBody(body)
		return mapGatewayHTTPFailure(ctx, record, response.StatusCode, body, plan.ingress, candidate, options)
	}
	// Successful provider headers close the retry lifetime even if later response
	// conversion fails. Stream/response consumers receive only delivery metadata.
	plan.releasePreparation()
	responseOwnsContinuation = true
	if candidate.operation.Transport != protocol.HTTPJSON {
		return s.forwardGatewayStream(ctx, c, record, delivery, candidate, response)
	}
	return s.forwardGatewayResponse(ctx, c, record, delivery, candidate, response, responseRoute, options)
}

func (s *Server) failGateway(ctx context.Context, c *app.RequestContext, record *usageRecord, status int, err error) {
	var failure *gatewayFailure
	if errors.As(err, &failure) {
		status = failure.status
	}
	if localStatus := localResourceStatus(record, err); localStatus != 0 {
		status = localStatus
	}
	record.StatusCode, record.Error, record.ErrorKind = status, err.Error(), ErrorKindUpstream
	recordFailureEvidence(record, err)
	if isPreparationFailure(err) && record.UpstreamHTTPStatus == 0 {
		record.ErrorKind = "preparation_overloaded"
	}
	class := generationFailureClass(err)
	var wireError *builtin.GatewayError
	if errors.As(err, &wireError) && class == "" {
		class = wireError.Class
	}
	if class != "" {
		record.ErrorKind = string(class)
		if failure == nil && status != statusClientClosedRequest {
			status, record.StatusCode = class.HTTPStatus(), class.HTTPStatus()
		}
	}
	if status == statusClientClosedRequest {
		record.ErrorKind = ErrorKindClientCanceled
	}
	classifyRequestInterruption(record, ctx, err)
	status = record.StatusCode
	if responseCommitted(c) {
		return
	}
	discardUncommittedStream(c)
	var upstream *upstreamFailure
	if status != statusClientClosedRequest && errors.As(err, &upstream) {
		c.Data(status, "application/json", upstream.body)
		return
	}
	if wireError == nil {
		wireError = &builtin.GatewayError{Class: builtin.ClassFromStatus(status), Message: err.Error()}
		if class != "" {
			wireError.Class = class
		}
	}
	local := *wireError
	local.Status = status
	if secondary := s.writeIngressError(ctx, c, &local); secondary != nil {
		var conversion *protocol.ConversionError
		if errors.As(secondary, &conversion) {
			record.appendConversionIssues(conversion.Issues)
		}
	}
}

// --- gateway_conversion_plan.go ---

type gatewayConversionPlans struct {
	mu      sync.Mutex
	current atomic.Pointer[gatewayConversionSnapshot]
}

type gatewayCandidateCacheKey struct {
	viewSeq    uint64
	sourceID   string
	modelID    string
	protocolID string
	baseURL    string
	apiKey     [16]byte
	transport  protocol.Transport
	kind       string
}

// Candidate and context entries are keyed per registry publication. Cap them so
// a conversion generation that outlives many publications stays bounded.
const (
	gatewayCandidateCacheCapacity   = 1024
	gatewayContextHashCacheCapacity = 1024
)

// credentialDigest keeps raw provider keys out of long-lived cache keys.
func credentialDigest(secret string) [16]byte {
	sum := sha256.Sum256([]byte(secret))
	var digest [16]byte
	copy(digest[:], sum[:16])
	return digest
}

type cachedGatewayCandidate struct {
	candidate gatewayCandidate
	err       *protocol.ConversionError
}

type gatewayContextHashKey struct {
	sourceHash, targetHash, policyHash string
	model, operation                   string
	transport                          protocol.Transport
	interleaved                        bool
	reasoning                          *protocol.ReasoningCapabilities
}

type gatewayConversionSnapshot struct {
	generation        int64
	policies          []storage.ConversionPolicyRecord
	bindings          []storage.ProtocolBinding
	mu                sync.Mutex
	plans             map[gatewayConversionKey]*protocol.CompiledConversion
	readPlans         atomic.Pointer[map[gatewayConversionKey]*protocol.CompiledConversion]
	candidates        map[gatewayCandidateCacheKey]cachedGatewayCandidate
	readCandidates    atomic.Pointer[map[gatewayCandidateCacheKey]cachedGatewayCandidate]
	contextHashes     map[gatewayContextHashKey]string
	readContextHashes atomic.Pointer[map[gatewayContextHashKey]string]
}

type gatewayConversionKey struct {
	sourceHash, targetHash              string
	sourceID, modelID, model, operation string
	transport                           protocol.Transport
}

func (s *Server) pinGatewayConversions(ctx context.Context) (*gatewayConversionSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cache := &s.conversionPlans
	if snapshot := cache.current.Load(); snapshot != nil && snapshot.generation == s.store.CachedConversionGeneration() {
		return snapshot, nil
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if snapshot := cache.current.Load(); snapshot != nil && snapshot.generation == s.store.CachedConversionGeneration() {
		return snapshot, nil
	}
	policies, bindings, generation, err := s.store.ConversionSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	snapshot := &gatewayConversionSnapshot{
		generation:    generation,
		policies:      policies,
		bindings:      bindings,
		plans:         map[gatewayConversionKey]*protocol.CompiledConversion{},
		candidates:    map[gatewayCandidateCacheKey]cachedGatewayCandidate{},
		contextHashes: map[gatewayContextHashKey]string{},
	}
	snapshot.readPlans.Store(&snapshot.plans)
	snapshot.readCandidates.Store(&snapshot.candidates)
	snapshot.readContextHashes.Store(&snapshot.contextHashes)
	cache.current.Store(snapshot)
	return snapshot, nil
}

func (snapshot *gatewayConversionSnapshot) cachedCandidate(view protocol.RegistryView, model config.ModelRef, transport protocol.Transport, kind string) (gatewayCandidate, *protocol.ConversionError) {
	if snapshot == nil {
		return makeGatewayCandidate(view, nil, model, transport, kind)
	}
	if view.PublicationSequence() == 0 {
		return makeGatewayCandidate(view, snapshot.bindings, model, transport, kind)
	}
	protocolID := model.ProtocolID
	if protocolID == "" {
		protocolID, _ = storage.ProtocolIDFromPlatform(model.Platform)
	}
	key := gatewayCandidateCacheKey{
		viewSeq:    view.PublicationSequence(),
		sourceID:   model.SourceID,
		modelID:    model.ID,
		protocolID: protocolID,
		baseURL:    model.BaseURL,
		apiKey:     credentialDigest(model.APIKey),
		transport:  transport,
		kind:       kind,
	}
	if current := snapshot.readCandidates.Load(); current != nil {
		if entry, ok := (*current)[key]; ok {
			if entry.err != nil {
				return entry.candidate, entry.err
			}
			cand := entry.candidate
			cand.model = model
			cand.registry = view
			return cand, nil
		}
	}
	cand, err := makeGatewayCandidate(view, snapshot.bindings, model, transport, kind)
	if err == nil {
		cand.bindingContractHash = protocol.CapabilityContractHash(cand.binding.Capabilities)
	}
	snapshot.mu.Lock()
	if existing, ok := snapshot.candidates[key]; ok {
		snapshot.mu.Unlock()
		if existing.err != nil {
			return existing.candidate, existing.err
		}
		c := existing.candidate
		c.model = model
		c.registry = view
		return c, nil
	}
	next := make(map[gatewayCandidateCacheKey]cachedGatewayCandidate, len(snapshot.candidates)+1)
	if len(snapshot.candidates) < gatewayCandidateCacheCapacity {
		for k, v := range snapshot.candidates {
			next[k] = v
		}
	}
	scrubbed := cand
	scrubbed.model.APIKey = ""
	scrubbed.registry = protocol.RegistryView{}
	next[key] = cachedGatewayCandidate{candidate: scrubbed, err: err}
	snapshot.candidates = next
	snapshot.readCandidates.Store(&next)
	snapshot.mu.Unlock()
	return cand, err
}

func (snapshot *gatewayConversionSnapshot) cachedContextHash(ingress *protocol.Compiled, candidate gatewayCandidate) string {
	if candidate.conversion == nil || !candidate.conversion.ContextDependent() {
		return ""
	}
	if snapshot == nil {
		return candidate.conversion.WithVerificationContext(candidate.conversionContext(ingress, false)).ContextHash()
	}
	key := gatewayContextHashKey{
		sourceHash:  ingress.Hash(),
		targetHash:  candidate.compiled.Hash(),
		policyHash:  candidate.conversion.Hash,
		model:       candidate.model.Identifier(),
		operation:   candidate.operationName,
		transport:   candidate.operation.Transport,
		interleaved: candidate.operation.IsInterleavedThinking,
		reasoning:   candidate.binding.Reasoning,
	}
	if current := snapshot.readContextHashes.Load(); current != nil {
		if h, ok := (*current)[key]; ok {
			return h
		}
	}
	h := candidate.conversion.WithVerificationContext(candidate.conversionContext(ingress, false)).ContextHash()
	snapshot.mu.Lock()
	if existing, ok := snapshot.contextHashes[key]; ok {
		snapshot.mu.Unlock()
		return existing
	}
	next := make(map[gatewayContextHashKey]string, len(snapshot.contextHashes)+1)
	if len(snapshot.contextHashes) < gatewayContextHashCacheCapacity {
		for k, v := range snapshot.contextHashes {
			next[k] = v
		}
	}
	next[key] = h
	snapshot.contextHashes = next
	snapshot.readContextHashes.Store(&next)
	snapshot.mu.Unlock()
	return h
}

const gatewayConversionPlanCacheCapacity = 256

func (snapshot *gatewayConversionSnapshot) resolve(ingress, upstream *protocol.Compiled, model config.ModelRef, operation string, transport protocol.Transport) (*protocol.CompiledConversion, error) {
	key := gatewayConversionKey{ingress.ExecutionHash(), upstream.ExecutionHash(), model.SourceID, model.ID, model.Identifier(), operation, transport}
	if current := snapshot.readPlans.Load(); current != nil {
		if compiled := (*current)[key]; compiled != nil {
			return compiled.ForExecution(), nil
		}
	}
	snapshot.mu.Lock()
	defer snapshot.mu.Unlock()
	current := snapshot.plans
	compiled := current[key]
	if compiled == nil {
		var err error
		compiled, err = resolveGatewayConversion(snapshot.policies, snapshot.bindings, ingress, upstream, model, operation, transport)
		if err != nil {
			return nil, err
		}
		// Bound revisions/model identifiers retained within a generation, including
		// protocol reloads that do not change the conversion generation.
		nextSize := len(current) + 1
		if len(current) >= gatewayConversionPlanCacheCapacity {
			nextSize = 1
		}
		next := make(map[gatewayConversionKey]*protocol.CompiledConversion, nextSize)
		if len(current) < gatewayConversionPlanCacheCapacity {
			for k, v := range current {
				next[k] = v
			}
		}
		next[key] = compiled
		snapshot.plans = next
		snapshot.readPlans.Store(&next)
	}
	return compiled.ForExecution(), nil
}

// --- gateway_job.go ---

func (s *Server) submitGatewayJob(ctx context.Context, c *app.RequestContext, record *usageRecord, plan *gatewayPlan, candidate gatewayCandidate) bool {
	if candidate.encoding == nil || candidate.encoding.request == nil {
		s.failGateway(ctx, c, record, http.StatusBadRequest, fmt.Errorf("missing authorized request preparation for task submission"))
		return false
	}
	if !candidate.binding.Capabilities[protocol.AsyncJobsCapability] {
		s.failGateway(ctx, c, record, 400, fmt.Errorf("model binding excludes asynchronous tasks"))
		return false
	}
	if plan.operation.Kind != "submit" && candidate.binding.Wait == nil {
		s.failGateway(ctx, c, record, 400, fmt.Errorf("synchronous bridging requires an explicit wait policy"))
		return false
	}
	if plan.operation.Task != nil && plan.operation.Task.Cancel != "" && candidate.operation.Task.Cancel == "" {
		s.failGateway(ctx, c, record, 400, fmt.Errorf("upstream does not support the ingress cancellation contract"))
		return false
	}
	ingressOperation := ""
	for name, operation := range plan.ingress.Operations() {
		if operation.Kind == plan.operation.Kind && operation.Path == plan.operation.Path && operation.Method == plan.operation.Method {
			ingressOperation = name
		}
	}
	job := protocol.GenerationJob{
		Task:      protocol.Task{ID: record.RequestID, SettlementID: record.RequestID, Protocol: candidate.compiled.Identity(), ModelSourceID: candidate.model.SourceID, CanCancel: candidate.operation.Task.Cancel != ""},
		OwnerHash: record.KeyHash, GroupID: plan.group.ID, GroupName: plan.group.Name, IngressID: plan.ingress.Identity().DefinitionID, IngressRevision: plan.ingress.Hash(), IngressOperation: ingressOperation,
		UpstreamRevision: candidate.compiled.Hash(), SourceAccount: candidate.scope.Account, SourceBaseHash: jobBaseHash(candidate.model.BaseURL), ModelID: candidate.model.ID, Model: candidate.model.Name, Operation: candidate.operationName, Binding: candidate.binding,
	}
	job.DeduplicationHash = protocol.JobDeduplicationHash(job.OwnerHash, job.IngressID, string(c.GetHeader("Idempotency-Key")), job.Task.ID)
	coordinator, err := s.generationJobs()
	if err != nil {
		s.failGateway(ctx, c, record, 503, err)
		return false
	}
	estimatedTokens := s.estimateProtocolTokens(candidate.encoding.request)
	release, err := s.limiter.Acquire(plan.group, estimatedTokens)
	if err != nil {
		s.failGateway(ctx, c, record, 429, err)
		return false
	}
	defer release()
	if *s.config.GetUsageConfig().EstimateWhenMissing {
		record.Usage.Estimated, record.Usage.EstimatedTokens, record.UsageSource = true, estimatedTokens, "protocol_estimate"
	}
	executor := gatewayJobExecutor{s}
	job, _, err = coordinator.SubmitPrepared(ctx, job, candidate.encoding.request, func(ctx context.Context, reserved protocol.GenerationJob) (protocol.JobUpdate, error) {
		record.RequestExecution = "vm"
		return executor.submitPrepared(ctx, reserved, plan.ingress, candidate)
	})
	if errors.Is(err, protocol.ErrIdempotencyConflict) {
		s.failGateway(ctx, c, record, 409, err)
		return false
	}
	if job.Revision == 0 {
		s.failGateway(ctx, c, record, 502, err)
		return false
	}
	if err := s.startGatewayJobs(); err != nil {
		s.failGateway(ctx, c, record, http.StatusServiceUnavailable, err)
		return true
	}
	c.Header("Location", "/gateway/"+job.IngressID+"/_jobs/"+job.Task.ID)
	if plan.operation.Kind == "submit" {
		s.writeGatewayJobReceipt(ctx, c, plan.ingress, job, "submit", http.StatusAccepted)
		return true
	}
	if job.Phase == protocol.JobUncertain {
		s.failGateway(ctx, c, record, http.StatusBadGateway, fmt.Errorf("generation submission outcome is uncertain; inspect its Location and do not resubmit"))
		return true
	}
	s.waitGatewayJob(ctx, c, coordinator, plan.ingress, job, *candidate.binding.Wait, record)
	return true
}

func (s *Server) waitGatewayJob(ctx context.Context, c *app.RequestContext, coordinator *protocol.JobCoordinator, ingress *protocol.Compiled, job protocol.GenerationJob, policy protocol.JobWait, record *usageRecord) {
	waitCtx, stop := context.WithTimeout(ctx, time.Duration(policy.TimeoutMillis)*time.Millisecond)
	defer stop()
	ticker := time.NewTicker(gatewayJobWaitInterval)
	defer ticker.Stop()
	finishWait := func() {
		if policy.OnTimeout == "cancel" {
			deadline, cancel := context.WithTimeout(context.WithoutCancel(ctx), protocol.DefaultJobCommitTimeout)
			_, err := coordinator.RequestCancel(deadline, job.Task.ID, job.OwnerHash)
			cancel()
			if err != nil {
				s.failGateway(ctx, c, record, http.StatusBadGateway, err)
				return
			}
		}
		s.failGateway(ctx, c, record, http.StatusGatewayTimeout, fmt.Errorf("generation wait ended; task %s follows the declared %s policy", job.Task.ID, policy.OnTimeout))
	}
	for {
		if job.Phase == protocol.JobTerminal {
			s.writeGatewayJobResult(ctx, c, ingress, job)
			return
		}
		select {
		case <-waitCtx.Done():
			finishWait()
			return
		case <-ticker.C:
			nextJob, err := coordinator.Read(waitCtx, job.Task.ID, job.OwnerHash)
			if err != nil {
				if waitCtx.Err() != nil {
					// A read can outlive the wait budget. Apply the same policy as
					// the timer branch, using the last valid task/owner identity.
					finishWait()
				} else {
					s.failGateway(ctx, c, record, http.StatusBadGateway, err)
				}
				return
			}
			job = nextJob
		}
	}
}

func (s *Server) serveGatewayJobControl(ctx context.Context, c *app.RequestContext, service *protocol.Service, active *protocol.Compiled) bool {
	path := "/" + strings.TrimPrefix(c.Param("path"), "/")
	id, purpose := "", ""
	isReserved := strings.HasPrefix(path, reservedJobsPathPrefix)
	if isReserved {
		parts := strings.Split(strings.TrimPrefix(path, reservedJobsPathPrefix), "/")
		if len(parts) == 1 && string(c.Method()) == http.MethodGet {
			id, purpose = parts[0], "status"
		}
		if len(parts) == 1 && string(c.Method()) == http.MethodDelete {
			id, purpose = parts[0], "cancel"
		}
		if len(parts) == 2 && parts[1] == "result" && string(c.Method()) == http.MethodGet {
			id, purpose = parts[0], "result"
		}
	} else if active.HasJobControlOperations() {
		method := string(c.Method())
		for _, operation := range active.OperationRoutes() {
			if operation.Kind != "status" && operation.Kind != "result" && operation.Kind != "cancel" {
				continue
			}
			if operation.Method == method {
				if parameters, matched := protocol.MatchOperationPath(operation.Path, path); matched {
					id, purpose = parameters["taskId"], operation.Kind
				}
			}
		}
	}
	if id == "" {
		if isReserved {
			respondFail(ctx, c, 404, "task_not_found", "unknown task path")
			return true
		}
		return false
	}
	coordinator, err := s.generationJobs()
	if err != nil {
		respondProtocolError(ctx, c, err)
		return true
	}
	job, err := coordinator.Read(ctx, id, c.GetString("elysiaKeyHash"))
	if err != nil || job.IngressID != active.Identity().DefinitionID {
		respondFail(ctx, c, 404, "task_not_found", "generation job not found")
		return true
	}
	canAccessGroup := false
	for _, group := range s.getGroups(ctx) {
		if group.ID == job.GroupID && s.tokenAllowsGroup(ctx, c, group.Name) {
			canAccessGroup = true
			break
		}
	}
	if !canAccessGroup {
		respondFail(ctx, c, 403, "forbidden", "API key is not allowed to access this job's model group")
		return true
	}
	ingress, err := service.LoadRevision(ctx, job.IngressID, job.IngressRevision)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return true
	}
	if !isReserved {
		flow := ingress.Operations()[job.IngressOperation].Task
		if flow == nil {
			respondFail(ctx, c, 404, "task_not_found", "job has no native control operation")
			return true
		}
		name := map[string]string{"status": flow.Status, "result": flow.Result, "cancel": flow.Cancel}[purpose]
		operation := ingress.Operations()[name]
		if _, matched := protocol.MatchOperationPath(operation.Path, path); !matched || operation.Method != string(c.Method()) {
			respondFail(ctx, c, 409, "task_revision_mismatch", "use the job Location endpoint for its pinned revision")
			return true
		}
	}
	if purpose == "cancel" {
		job, err = coordinator.RequestCancel(ctx, job.Task.ID, job.OwnerHash)
		if err != nil {
			respondProtocolError(ctx, c, err)
			return true
		}
	}
	if purpose == "result" {
		s.writeGatewayJobResult(ctx, c, ingress, job)
	} else {
		s.writeGatewayJobReceipt(ctx, c, ingress, job, purpose, http.StatusOK)
	}
	return true
}

func (s *Server) writeGatewayJobReceipt(ctx context.Context, c *app.RequestContext, ingress *protocol.Compiled, job protocol.GenerationJob, purpose string, status int) {
	receipt := protocol.JobUpdate{UpstreamID: protocol.StringValue(job.Task.ID), Status: job.Task.Status, Usage: job.Usage, Error: job.ProviderError}
	var wire protocol.Value
	var err error
	if ingress.Operations()[job.IngressOperation].Kind == "submit" {
		options, bindErr := jobEvaluationContext(job, protocol.Scope{Provider: job.Task.ModelSourceID, Account: job.SourceAccount, Model: job.Model})
		if bindErr != nil {
			respondProtocolError(ctx, c, bindErr)
			return
		}
		wire, err = ingress.EncodeTaskReceipt(ctx, job.IngressOperation, purpose, receipt, options)
	} else {
		wire, err = protocol.EncodeValue(receipt)
	}
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	c.Header("Location", "/gateway/"+job.IngressID+"/_jobs/"+job.Task.ID)
	c.Data(status, "application/json", wire.Bytes())
}

func (s *Server) writeGatewayJobResult(ctx context.Context, c *app.RequestContext, ingress *protocol.Compiled, job protocol.GenerationJob) {
	if job.Phase != protocol.JobTerminal {
		s.writeGatewayJobReceipt(ctx, c, ingress, job, "result", http.StatusAccepted)
		return
	}
	if job.Task.Status != protocol.TaskCompleted {
		s.writeGatewayJobReceipt(ctx, c, ingress, job, "result", http.StatusConflict)
		return
	}
	response := *job.Task.Result
	applyClientModelAlias(&response, protocol.StringValue(job.GroupName))
	options, err := jobEvaluationContext(job, protocol.Scope{Provider: job.Task.ModelSourceID, Account: job.SourceAccount, Model: job.Model})
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	body, err := ingress.EncodeResponseValue(ctx, &response, options)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	c.Data(http.StatusOK, "application/json", body.Bytes())
}

// --- gateway_job_executor.go ---

type gatewayJobService struct {
	mu          sync.Mutex
	coordinator *protocol.JobCoordinator
	cancel      context.CancelFunc
	done        chan struct{}
	isStopped   bool
}

func (s *Server) generationJobs() (*protocol.JobCoordinator, error) {
	s.gatewayJobs.mu.Lock()
	defer s.gatewayJobs.mu.Unlock()
	if s.gatewayJobs.isStopped {
		return nil, fmt.Errorf("generation job service is stopping")
	}
	if s.gatewayJobs.coordinator == nil {
		if s.store == nil {
			return nil, fmt.Errorf("generation jobs require persistent storage")
		}
		coordinator, err := protocol.NewJobCoordinator(s.store, gatewayJobExecutor{s}, gatewayJobSettlements{s})
		if err != nil {
			return nil, err
		}
		s.gatewayJobs.coordinator = coordinator
	}
	return s.gatewayJobs.coordinator, nil
}

func (s *Server) startGatewayJobs() error {
	if s.store == nil {
		return nil
	}
	coordinator, err := s.generationJobs()
	if err != nil {
		return err
	}
	s.gatewayJobs.mu.Lock()
	defer s.gatewayJobs.mu.Unlock()
	if s.gatewayJobs.isStopped {
		return fmt.Errorf("generation jobs are stopping")
	}
	if s.gatewayJobs.cancel != nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.gatewayJobs.cancel, s.gatewayJobs.done = cancel, make(chan struct{})
	go func() {
		defer close(s.gatewayJobs.done)
		coordinator.Run(ctx, func(err error) {
			s.logEvent("error").Err(err).Str("event", "generation_job_failed").Msg("generation job worker failed")
		})
	}()
	return nil
}

func (jobs *gatewayJobService) stop() {
	jobs.mu.Lock()
	jobs.isStopped = true
	cancel, done := jobs.cancel, jobs.done
	jobs.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

type gatewayJobExecutor struct{ server *Server }

// Durable execution facts stay stable across polling, recovery and result reads.
func jobEvaluationContext(job protocol.GenerationJob, scope protocol.Scope) (protocol.EvaluationContext, error) {
	return (protocol.EvaluationContext{Scope: scope}).WithDocumentInstructions().WithOperation(job.Task.ID, job.CreatedAt.Unix())
}

func jobBaseHash(base string) string {
	sum := sha256.Sum256([]byte(base))
	return hex.EncodeToString(sum[:])
}

// Job recovery searches the already-pinned account; it never advances routing
// key rotation or silently chooses a different credential from the same source.
func jobAccountCandidates(models []config.ModelRef) []config.ModelRef {
	var candidates []config.ModelRef
	for _, model := range models {
		keys := model.APIKeys
		if len(keys) == 0 {
			keys = []string{model.APIKey}
		}
		for _, key := range keys {
			copy := model
			copy.APIKey = key
			candidates = append(candidates, copy)
		}
	}
	return candidates
}

func (executor gatewayJobExecutor) resolve(ctx context.Context, job protocol.GenerationJob) (*protocol.Compiled, config.ModelRef, error) {
	s := executor.server
	service, err := s.protocolService()
	if err != nil {
		return nil, config.ModelRef{}, err
	}
	compiled, err := service.LoadRevision(ctx, job.Task.Protocol.DefinitionID, job.UpstreamRevision)
	if err != nil {
		return nil, config.ModelRef{}, err
	}
	for _, group := range s.getGroups(ctx) {
		if group.ID != job.GroupID {
			continue
		}
		for _, model := range jobAccountCandidates(group.Models) {
			if model.ID != job.ModelID || model.Name != job.Model || model.SourceID != job.Task.ModelSourceID || modelProtocolScope(model).Account != job.SourceAccount || jobBaseHash(model.BaseURL) != job.SourceBaseHash {
				continue
			}
			if err := s.validateOutbound(model.BaseURL); err != nil {
				return nil, model, err
			}
			return compiled, model, nil
		}
	}
	return nil, config.ModelRef{}, fmt.Errorf("pinned job model/account is unavailable; job will not switch accounts")
}

func (executor gatewayJobExecutor) Submit(ctx context.Context, job protocol.GenerationJob, request *protocol.Request) (protocol.JobUpdate, error) {
	return executor.submit(ctx, job, func(ctx context.Context, compiled *protocol.Compiled, options protocol.EvaluationContext) ([]byte, error) {
		copy := *request
		copy.Model = protocol.StringValue(job.Model)
		wire, err := compiled.EncodeRequestValue(ctx, &copy, options)
		if err != nil {
			return nil, err
		}
		return wire.Bytes(), nil
	})
}

func (executor gatewayJobExecutor) submitPrepared(ctx context.Context, job protocol.GenerationJob, ingress *protocol.Compiled, candidate gatewayCandidate) (protocol.JobUpdate, error) {
	return executor.submit(ctx, job, func(ctx context.Context, compiled *protocol.Compiled, options protocol.EvaluationContext) ([]byte, error) {
		if compiled.Hash() != candidate.compiled.Hash() || compiled.Identity() != candidate.compiled.Identity() || options.Scope != candidate.scope {
			return nil, fmt.Errorf("prepared submission differs from its reserved revision or account")
		}
		options.ClientOutput = candidate.encoding.request.ClientOutput
		options.Diagnostics = candidate.encoding.options.Diagnostics
		wire, err := compiled.EncodeRequestValue(ctx, candidate.encoding.request, options)
		if err != nil {
			return nil, err
		}
		wire, err = candidate.finalizeRequestWire(ctx, wire, candidate.conversionContext(ingress, false).WithOperation(options), options)
		if err != nil {
			return nil, err
		}
		return wire.Bytes(), nil
	})
}

func (executor gatewayJobExecutor) submit(ctx context.Context, job protocol.GenerationJob, encode func(context.Context, *protocol.Compiled, protocol.EvaluationContext) ([]byte, error)) (protocol.JobUpdate, error) {
	compiled, model, err := executor.resolve(ctx, job)
	if err != nil {
		return protocol.JobUpdate{}, err
	}
	options, err := jobEvaluationContext(job, modelProtocolScope(model))
	if err != nil {
		return protocol.JobUpdate{}, err
	}
	body, err := encode(ctx, compiled, options)
	if err != nil {
		return protocol.JobUpdate{}, err
	}
	operation := compiled.Operations()[job.Operation]
	if header := operation.Task.IdempotencyHeader; header != "" {
		if operation.Headers == nil {
			operation.Headers = map[string]string{}
		}
		operation.Headers[header] = job.Task.ID
	}
	response, err := executor.send(ctx, model, operation, body, map[string]string{"model": model.Identifier()})
	if err != nil {
		return protocol.JobUpdate{}, err
	}
	return compiled.DecodeTaskUpdate(ctx, job.Operation, "submit", response, options)
}

func (executor gatewayJobExecutor) Poll(ctx context.Context, job protocol.GenerationJob) (protocol.JobUpdate, error) {
	return executor.update(ctx, job, "status")
}
func (executor gatewayJobExecutor) Cancel(ctx context.Context, job protocol.GenerationJob) (protocol.JobUpdate, error) {
	return executor.update(ctx, job, "cancel")
}

func (executor gatewayJobExecutor) update(ctx context.Context, job protocol.GenerationJob, purpose string) (protocol.JobUpdate, error) {
	compiled, body, model, err := executor.control(ctx, job, purpose)
	if err != nil {
		return protocol.JobUpdate{}, err
	}
	options, err := jobEvaluationContext(job, modelProtocolScope(model))
	if err != nil {
		return protocol.JobUpdate{}, err
	}
	return compiled.DecodeTaskUpdate(ctx, job.Operation, purpose, body, options)
}

func (executor gatewayJobExecutor) Result(ctx context.Context, job protocol.GenerationJob) (*protocol.Response, error) {
	compiled, body, model, err := executor.control(ctx, job, "result")
	if err != nil {
		return nil, err
	}
	options, err := jobEvaluationContext(job, modelProtocolScope(model))
	if err != nil {
		return nil, err
	}
	response, err := compiled.DecodeResponseValue(ctx, body, options)
	if err != nil {
		return nil, err
	}
	if err := protocol.IssuesError(protocol.CheckModelResponse(response, compiled, job.Binding, modelProtocolScope(model))); err != nil {
		return nil, err
	}
	return response, nil
}

func (executor gatewayJobExecutor) control(ctx context.Context, job protocol.GenerationJob, purpose string) (*protocol.Compiled, protocol.Value, config.ModelRef, error) {
	compiled, model, err := executor.resolve(ctx, job)
	if err != nil {
		return nil, protocol.Value{}, model, err
	}
	operations := compiled.Operations()
	flow := operations[job.Operation].Task
	if flow == nil {
		return nil, protocol.Value{}, model, fmt.Errorf("pinned task flow is unavailable")
	}
	name := map[string]string{"status": flow.Status, "result": flow.Result, "cancel": flow.Cancel}[purpose]
	operation, exists := operations[name]
	if !exists {
		return nil, protocol.Value{}, model, fmt.Errorf("task operation is unsupported")
	}
	var id string
	if err := job.Task.UpstreamID.Decode(&id); err != nil {
		return nil, protocol.Value{}, model, err
	}
	options, err := jobEvaluationContext(job, modelProtocolScope(model))
	if err != nil {
		return nil, protocol.Value{}, model, err
	}
	control, err := compiled.EncodeTaskControl(ctx, job.Operation, purpose, id, options)
	if err != nil {
		return nil, protocol.Value{}, model, err
	}
	operation, err = protocol.ApplyTaskControl(operation, control)
	if err != nil {
		return nil, protocol.Value{}, model, err
	}
	body, err := executor.send(ctx, model, operation, control.Body.Bytes(), map[string]string{"taskId": id, "model": model.Identifier()})
	return compiled, body, model, err
}

func (executor gatewayJobExecutor) send(ctx context.Context, model config.ModelRef, operation protocol.Operation, body []byte, parameters map[string]string) (protocol.Value, error) {
	done := executor.server.httpRequests.beginBackground()
	defer done()
	response, err := executor.server.protocolTransport.SendProtocolRequest(ctx, model.BaseURL, model.APIKey, operation, body, parameters)
	if err != nil {
		return protocol.Value{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return protocol.Value{}, fmt.Errorf("upstream task operation returned HTTP %d", response.StatusCode)
	}
	raw, err := protocol.ReadBoundedBody(response.Body, protocol.DefaultLimits().BufferBytes)
	if err != nil {
		return protocol.Value{}, err
	}
	return protocol.ParseValue(raw)
}

type gatewayJobSettlements struct{ server *Server }

func (writer gatewayJobSettlements) SettleJob(ctx context.Context, job protocol.GenerationJob) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	record := &usageRecord{RequestID: job.Task.SettlementID, StartedAt: job.CreatedAt, EndedAt: job.UpdatedAt, KeyHash: job.OwnerHash, GroupID: job.GroupID, GroupName: job.GroupName, RequestedModelGroup: job.GroupName, ModelName: job.Model, SourceID: job.Task.ModelSourceID, IngressRevision: job.IngressRevision, UpstreamRevision: job.UpstreamRevision, SourceFormat: job.IngressID, TargetFormat: job.Task.Protocol.DefinitionID, ProtocolResponseID: job.Task.ID, RelayMode: "protocol_v2_async", StatusCode: http.StatusOK, ConversionIssues: job.Issues}
	record.DurationMs = job.UpdatedAt.Sub(job.CreatedAt).Milliseconds()
	if job.Task.Status != protocol.TaskCompleted {
		record.StatusCode = http.StatusBadGateway
		record.Error = "generation task " + string(job.Task.Status)
	}
	updateRecordProtocolUsage(record, job.Usage)
	// This synchronous write is idempotent by SettlementID. Only after success
	// may the coordinator acknowledge its durable outbox entry.
	return writer.server.saveUsageRecordToStore(record)
}

const gatewayJobWaitInterval = 50 * time.Millisecond

// --- gateway_session.go ---

type gatewaySessionSet struct {
	mu        sync.Mutex
	workers   sync.WaitGroup
	active    map[uint64]context.CancelFunc
	next      uint64
	isStopped bool
}

func (sessions *gatewaySessionSet) begin(ctx context.Context) (context.Context, func(), error) {
	sessions.mu.Lock()
	defer sessions.mu.Unlock()
	if sessions.isStopped {
		return nil, nil, fmt.Errorf("gateway sessions are shutting down")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if sessions.active == nil {
		sessions.active = map[uint64]context.CancelFunc{}
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	sessions.next++
	id := sessions.next
	sessions.active[id] = cancel
	sessions.workers.Add(1)
	return ctx, func() {
		cancel()
		sessions.mu.Lock()
		delete(sessions.active, id)
		sessions.mu.Unlock()
		sessions.workers.Done()
	}, nil
}

func (sessions *gatewaySessionSet) stop() {
	sessions.mu.Lock()
	sessions.isStopped = true
	for _, cancel := range sessions.active {
		cancel()
	}
	sessions.mu.Unlock()
	sessions.workers.Wait()
}

func gatewaySessionOperation(compiled *protocol.Compiled, method, path string) (protocol.Operation, bool) {
	if !compiled.HasSessionOperations() {
		return protocol.Operation{}, false
	}
	for name, route := range compiled.OperationRoutes() {
		if route.Kind == "session" && route.Transport == protocol.WebSocket && route.Method == method {
			if _, isMatch := protocol.MatchOperationPath(route.Path, path); isMatch {
				return compiled.OperationReadOnly(name)
			}
		}
	}
	return protocol.Operation{}, false
}

func (s *Server) serveGatewaySession(ctx context.Context, c *app.RequestContext, view protocol.RegistryView, ingress *protocol.Compiled, path string, handshake []byte) {
	start := time.Now()
	record := s.initUsageRecord(ctx, c, start, handshake, builtin.FormatType(ingress.Identity().Family))
	record.IngressRevision, record.SourceEndpoint, record.SourceFormat = ingress.Hash(), string(c.Path()), ingress.Identity().DefinitionID
	record.Stream, record.RelayMode = true, "protocol_v2_websocket"
	var adapter *protocol.SessionAdapter
	var releaseSession func()
	var releases []func()
	transferred := false
	cleanup := sync.OnceFunc(func() {
		for _, release := range releases {
			release()
		}
		s.recordGatewaySession(record, adapter)
		if adapter != nil {
			adapter.Release()
		}
		if releaseSession != nil {
			releaseSession()
		}
	})
	defer func() {
		if !transferred {
			cleanup()
		}
	}()
	plan, err := s.prepareGatewayPlan(ctx, c, view, ingress, path, string(handshake), record)
	if err != nil {
		s.failGateway(ctx, c, record, http.StatusBadRequest, err)
		return
	}
	defer plan.releasePreparation()
	candidate := plan.candidates[0]
	clientOperation, err := pinnedGatewaySessionOperation(ctx, view, ingress, plan.operationName, plan.operation, protocol.DecodeClientEvent)
	if err != nil {
		s.failGateway(ctx, c, record, http.StatusBadRequest, err)
		return
	}
	upstreamOperation, err := pinnedGatewaySessionOperation(ctx, view, candidate.compiled, candidate.operationName, candidate.operation, protocol.DecodeEvent)
	if err != nil {
		s.failGateway(ctx, c, record, http.StatusBadRequest, err)
		return
	}
	plan.operation, candidate.operation = clientOperation, upstreamOperation
	releases = append(releases, s.protocolUses.acquire(candidate.binding.ProtocolID, candidate.compiled.Hash()), s.protocolUses.acquire(ingress.Identity().DefinitionID, ingress.Hash()))
	prepareCandidateRecord(record, candidate, plan.clientStructure)
	if err := s.validateOutbound(candidate.model.BaseURL); err != nil {
		s.failGateway(ctx, c, record, http.StatusForbidden, err)
		return
	}
	encoding := candidate.encoding
	if encoding == nil || encoding.request == nil || plan.request == nil {
		s.failGateway(ctx, c, record, http.StatusBadRequest, gatewayIssue(candidate.compiled.Identity(), protocol.InvalidInput, "/request", "missing authorized session handshake preparation"))
		return
	}
	sessionOptions := encoding.options
	releases = append(releases, func() { record.appendConversionIssues(sessionOptions.Diagnostics.Issues()) })
	clientModel := plan.responsePlan(nil).clientModel
	prepared := encoding.request
	tokens := s.estimateProtocolTokens(prepared)
	if candidateSynthesizesCache(candidate) {
		protocol.SynthesizeCacheBreakpoints(prepared, candidate.compiled.Capabilities(protocol.EncodeRequest), sessionOptions)
	}
	if *s.config.GetUsageConfig().EstimateWhenMissing {
		record.Usage.Estimated, record.Usage.EstimatedTokens, record.UsageSource = true, s.estimateProtocolTokens(prepared), "protocol_estimate"
	}
	record.SystemStructure.Before = plan.clientStructure
	record.SystemStructure.After = systemStructure(prepared)
	wire := encoding.value
	if candidateSynthesizesCache(candidate) || wire.IsZero() {
		wire, err = candidate.compiled.EncodeRequestValue(ctx, prepared, sessionOptions)
		if err != nil {
			s.failGateway(ctx, c, record, http.StatusBadRequest, err)
			return
		}
	}
	wire, err = candidate.finalizeRequestWire(ctx, wire, candidate.conversionContext(ingress, false).WithOperation(sessionOptions), sessionOptions)
	if err != nil {
		s.failGateway(ctx, c, record, http.StatusBadRequest, err)
		return
	}
	body := wire.Bytes()
	upstreamRequest, err := protocol.BuildSessionHandshake(ctx, candidate.model.BaseURL, candidate.model.APIKey, candidate.operation, body, map[string]string{"model": candidate.model.Identifier()})
	if err != nil {
		s.failGateway(ctx, c, record, http.StatusBadRequest, err)
		return
	}
	sessionOptions = sessionOptions.WithoutWireValidationScope()
	adapter, err = view.NewSessionAdapter(ctx, ingress, candidate.compiled, plan.operation, candidate.operation, candidate.binding, sessionOptions, clientModel)
	if err != nil {
		s.failGateway(ctx, c, record, http.StatusBadRequest, err)
		return
	}
	setRecordModel(record, candidate.model, builtin.Platform("custom:"+candidate.binding.ProtocolID))
	record.UpstreamRevision, record.TargetEndpoint, record.TargetFormat = candidate.compiled.Hash(), candidate.operation.Path, candidate.binding.ProtocolID
	record.OutgoingBody = record.sanitizeBody(body)
	plan.releasePreparation()
	candidate.encoding, candidate.prepared = nil, nil
	release, err := s.limiter.Acquire(plan.group, tokens)
	if err != nil {
		s.failGateway(ctx, c, record, http.StatusTooManyRequests, err)
		return
	}
	releases = append(releases, release)
	ctx, finish, err := s.gatewaySessions.begin(ctx)
	if err != nil {
		s.failGateway(ctx, c, record, http.StatusServiceUnavailable, err)
		return
	}
	releaseSession = finish
	connection := c.GetConn()
	stopConnection := context.AfterFunc(ctx, func() { _ = connection.SetDeadline(time.Now()) })
	releases = append(releases, func() { stopConnection() })
	upgrader := websocket.HertzUpgrader{HandshakeTimeout: time.Duration(plan.operation.Session.CloseMillis) * time.Millisecond}
	err = upgrader.Upgrade(c, func(conn *websocket.Conn) {
		defer cleanup()
		client := newWebsocketSession(conn, connection, *plan.operation.Session)
		defer client.Close()
		stopSession := context.AfterFunc(ctx, func() { _ = client.Close() })
		defer stopSession()
		s.runGatewaySession(ctx, record, adapter, plan, candidate, client, upstreamRequest)
	})
	if err != nil {
		record.StatusCode, record.Error = c.Response.StatusCode(), "client WebSocket handshake rejected"
		return
	}
	transferred = true
	// A failed upgrade write skips the hijack callback. The native completion
	// hook releases its admission and revision pins on that path as well.
	onHTTPComplete(c, cleanup)
}

func pinnedGatewaySessionOperation(ctx context.Context, view protocol.RegistryView, compiled *protocol.Compiled, name string, selected protocol.Operation, direction protocol.Direction) (protocol.Operation, error) {
	if err := view.CheckDocumentRevision(ctx, compiled, direction); err != nil {
		return protocol.Operation{}, err
	}
	operation, ok := compiled.Operation(name)
	if !ok || operation.Kind != "session" || operation.Transport != protocol.WebSocket || !reflect.DeepEqual(operation, selected) {
		return protocol.Operation{}, gatewayIssue(compiled.Identity(), protocol.VerificationMismatch, "/operation", "session operation differs from the pinned wire contract")
	}
	return operation, nil
}

func (s *Server) runGatewaySession(ctx context.Context, record *usageRecord, adapter *protocol.SessionAdapter, plan *gatewayPlan, candidate gatewayCandidate, client protocol.SessionConnection, upstreamRequest *http.Request) {
	deadline, stop := context.WithTimeout(ctx, time.Duration(candidate.operation.Session.CloseMillis)*time.Millisecond)
	upstream, err := s.protocolTransport.DialProtocolSession(deadline, upstreamRequest, *candidate.operation.Session)
	stop()
	if err != nil {
		record.StatusCode, record.Error = http.StatusBadGateway, err.Error()
		deadline, stop := context.WithTimeout(ctx, time.Duration(plan.operation.Session.CloseMillis)*time.Millisecond)
		defer stop()
		if frame, encodeErr := adapter.EncodeFailure(deadline, err); encodeErr == nil {
			_ = client.Write(deadline, frame)
		}
		return
	}
	record.RequestExecution = "vm"
	record.ResponseExecution = "vm"
	record.FirstByteMs = time.Since(record.StartedAt).Milliseconds()
	err = protocol.RunSession(ctx, client, upstream, *plan.operation.Session, *candidate.operation.Session, adapter)
	if err != nil {
		record.StatusCode, record.Error = http.StatusBadGateway, err.Error()
		if errors.Is(err, context.Canceled) {
			record.StatusCode, record.ErrorKind = statusClientClosedRequest, ErrorKindClientCanceled
		}
		var conversion *protocol.ConversionError
		if errors.As(err, &conversion) {
			record.appendConversionIssues(conversion.Issues)
		}
	} else if adapter.HasFailed() {
		record.StatusCode, record.Error = http.StatusBadGateway, "upstream session failed"
	} else {
		var hasDeliveredSuccess bool
		for _, response := range adapter.Responses() {
			if response.Terminal == protocol.ResponseFinished {
				if !response.TerminalDelivered {
					record.StatusCode, record.Error = http.StatusBadGateway, "response terminal was not delivered"
					return
				}
				hasDeliveredSuccess = true
			}
		}
		if hasDeliveredSuccess {
			s.affinity.set(record.KeyHash, plan.group.ID, candidate.model.Name)
		}
	}
}

func (s *Server) recordGatewaySession(record *usageRecord, adapter *protocol.SessionAdapter) {
	var responses []protocol.SessionResponse
	if adapter != nil {
		responses = adapter.Responses()
	}
	if len(responses) == 0 {
		s.recordUsage(record)
		return
	}
	for _, response := range responses {
		entry := *record
		digest := sha256.Sum256([]byte(record.RequestID + nulSeparator + response.ID))
		entry.RequestID = record.RequestID + "_" + hex.EncodeToString(digest[:8])
		entry.assets = record.assets.cloneForRequest(entry.RequestID)
		entry.ProtocolResponseID = response.ID
		entry.Usage, entry.UsageDetail = usageTokenUsage{}, usageDetail{}
		entry.ProtocolUsage = nil
		switch {
		case response.TerminalDelivered && response.Terminal == protocol.ResponseFinished:
			entry.StatusCode, entry.Error, entry.ErrorKind = http.StatusOK, "", ""
		case response.TerminalDelivered && response.Terminal == protocol.OperationCancelled:
			entry.StatusCode, entry.ErrorKind = statusClientClosedRequest, ErrorKindClientCanceled
			entry.Error = "response cancelled"
		case !response.TerminalDelivered && record.Error != "":
		default:
			entry.StatusCode, entry.Error, entry.ErrorKind = http.StatusBadGateway, "response ended without an acknowledged successful terminal", ""
		}
		updateRecordProtocolUsage(&entry, response.Usage)
		if response.Usage != nil {
			total := int64(0)
			if response.Usage.Total != nil {
				total = response.Usage.Total.Count
			} else {
				if response.Usage.Input != nil {
					total += response.Usage.Input.Count
				}
				if response.Usage.Output != nil {
					total += response.Usage.Output.Count
				}
			}
			s.limiter.Adjust(record.GroupID, int(total), usageDayKey(record.StartedAt))
		}
		s.recordUsage(&entry)
	}
}
