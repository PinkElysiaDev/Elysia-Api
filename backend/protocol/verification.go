package protocol

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

// --- verification.go ---

type verificationResult struct {
	output   Value
	semantic any
	frames   []*EventFrame
}

// Verify executes the revision's offline fixtures through the typed runtime,
// verifies reversible mappings, and requires evidence for declared features.
// It performs no network I/O and can never produce upstream verification.
func Verify(ctx context.Context, compiled *Compiled) VerificationReport {
	verifiedAt := time.Now().UTC()
	// The context-input inventory lives with verificationMemoEligible. Alternate
	// contexts execute normally instead of growing a per-revision memo map.
	if compiled.verification == nil || !verificationMemoEligible(ctx) {
		return verifyUncached(ctx, compiled, verifiedAt)
	}
	memo := compiled.verification
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if ctx.Err() != nil {
		return verifyUncached(ctx, compiled, verifiedAt)
	}
	if memo.report != nil {
		report := cloneVerificationReport(*memo.report)
		report.VerifiedAt = verifiedAt
		if ctx.Err() != nil {
			return verifyUncached(ctx, compiled, verifiedAt)
		}
		return report
	}
	report := verifyUncached(ctx, compiled, verifiedAt)
	if report.Passed && ctx.Err() == nil {
		evidence := cloneVerificationReport(report)
		evidence.VerifiedAt = time.Time{}
		memo.report = &evidence
	}
	return report
}

func verifyUncached(ctx context.Context, compiled *Compiled, verifiedAt time.Time) VerificationReport {
	report := VerificationReport{DefinitionHash: compiled.hash, CompilerVersion: CompilerVersion, SamplesHash: compiled.samplesHash, Kind: OfflineVerification, VerifiedAt: verifiedAt, Checks: []VerificationCheck{}, Issues: []ConversionIssue{}}
	coverage := map[Direction]CapabilitySet{}
	hasSample, hasSequence := map[Direction]bool{}, map[Direction]bool{}
	hasLifecycle := map[Direction]map[Capability]bool{}
	operationEvidence := map[string]bool{}
	for _, direction := range DirectionCatalog() {
		coverage[direction], hasLifecycle[direction] = CapabilitySet{}, map[Capability]bool{}
	}
	mappingPath, specPath := "", ""

	mappingPath, specPath = "/mapping", "/spec"

	samplesPath := mappingPath + "/samples"
	samples := compiled.verificationSamples()
	for index, sample := range samples {
		path := fmt.Sprintf("%s/%d", samplesPath, index)
		check := VerificationCheck{SampleID: sample.ID, Direction: sample.Direction}
		result, err := executeVerificationSample(ctx, compiled, sample)
		if err == nil && (sample.Direction == DecodeRequest || sample.Direction == EncodeRequest) {
			wire := sample.Input
			if sample.Direction == EncodeRequest {
				wire = result.output
			}
			for _, name := range sortedKeys(compiled.operations) {
				operation := compiled.operations[name]
				if operation.Kind != "generate" || (sample.Operation != "" && sample.Operation != name) {
					continue
				}
				if err = compiled.CheckOperationInput(ctx, name, wire.Bytes()); err != nil {
					break
				}
			}
		}
		if sample.ExpectedIssue != "" {
			check.Passed = hasIssueCode(err, sample.ExpectedIssue)
			if !check.Passed {
				report.Issues = append(report.Issues, verificationIssue(compiled, sample.Direction, path, VerificationMismatch, "sample did not produce its expected diagnostic", sample.ID))
			}
			report.Checks = append(report.Checks, check)
			continue
		}
		if err != nil {
			report.Issues = append(report.Issues, sampleIssues(compiled, sample, path, err)...)
			report.Checks = append(report.Checks, check)
			continue
		}
		expected, err := comparableExpected(compiled, sample)
		if err != nil {
			report.Issues = append(report.Issues, verificationIssue(compiled, sample.Direction, path+"/expected", InvalidInput, "invalid expected semantic contract: "+err.Error(), sample.ID))
			report.Checks = append(report.Checks, check)
			continue
		}
		if !equalValues(result.output, expected) {
			report.Issues = append(report.Issues, verificationIssue(compiled, sample.Direction, path+"/expected"+differencePath(expected, result.output), VerificationMismatch, "actual output differs from the expected fixture", sample.ID))
			report.Checks = append(report.Checks, check)
			continue
		}
		if err := verifyRoundTrip(ctx, compiled, sample, result); err != nil {
			report.Issues = append(report.Issues, sampleIssues(compiled, sample, path, err)...)
			report.Checks = append(report.Checks, check)
			continue
		}
		if sample.Direction == EncodeResponse {
			// A component can encode a partial envelope. Activation evidence must
			// also satisfy the explicitly declared final delivery contract.
			if _, hasFinalDocument := compiled.packagePlan.finalContracts[sample.Direction]; hasFinalDocument {
				if err := compiled.ValidateWireOutputContext(ctx, sample.Direction, result.output); err != nil {
					report.Issues = append(report.Issues, sampleIssues(compiled, sample, path, err)...)
					report.Checks = append(report.Checks, check)
					continue
				}
			}
		}
		evidence := observeCapabilities(result.semantic)
		if compiled.mappings[sample.Direction].capabilities[NativeExtensionsCapability] && compiled.native.Preserve &&
			!isEventDirection(sample.Direction) {
			if err := verifyNativeExtension(ctx, compiled, sample); err != nil {
				report.Issues = append(report.Issues, sampleIssues(compiled, sample, path, err)...)
			} else {
				evidence.observed[NativeExtensionsCapability] = true
			}
		}
		hasInvalidClaim := false
		for _, capability := range sample.Capabilities {
			if !evidence.observed[capability] {
				hasInvalidClaim = true
				report.Issues = append(report.Issues, verificationIssue(compiled, sample.Direction, path+"/capabilities", IncompleteCoverage, "claimed sample capability has no semantic witness: "+string(capability), sample.ID))
			}
		}
		if hasInvalidClaim {
			report.Checks = append(report.Checks, check)
			continue
		}
		for _, capability := range CapabilityCatalog() {
			if evidence.observed[capability] {
				coverage[sample.Direction][capability] = true
				check.Capabilities = append(check.Capabilities, capability)
			}
		}
		// The frame roundtrip above executes the pinned target encoder's native
		// preservation path. It is also positive output evidence for extensions;
		// fabricating a stand-alone semantic event cannot exercise compound frames.
		if isEventDecoder(sample.Direction) && compiled.native.Preserve && evidence.observed[NativeExtensionsCapability] && compiled.Supports(eventEncoder(sample.Direction)) {
			coverage[eventEncoder(sample.Direction)][NativeExtensionsCapability] = true
		}
		// Source receipts cannot be authored in an encode fixture. The completed
		// frame roundtrip is the corresponding target state-channel evidence.
		if isEventDecoder(sample.Direction) && evidence.observed[ControlStateCapability] && compiled.Supports(eventEncoder(sample.Direction)) {
			coverage[eventEncoder(sample.Direction)][ControlStateCapability] = true
		}
		hasSample[sample.Direction] = true
		if sample.Direction == DecodeRequest || sample.Direction == EncodeRequest {
			for name, operation := range compiled.operations {
				if operation.Kind == "generate" && (sample.Operation == "" || sample.Operation == name) {
					operationEvidence[name] = true
				}
			}
		}
		hasSequence[sample.Direction] = hasSequence[sample.Direction] || sample.Sequence
		hasLifecycle[sample.Direction][FunctionToolsCapability] = hasLifecycle[sample.Direction][FunctionToolsCapability] || evidence.hasFunctionLifecycle
		hasLifecycle[sample.Direction][FreeTextToolsCapability] = hasLifecycle[sample.Direction][FreeTextToolsCapability] || evidence.hasFreeTextLifecycle
		check.Passed = true
		report.Checks = append(report.Checks, check)
	}
	for _, name := range sortedKeys(compiled.operations) {
		if compiled.operations[name].Input != nil && !operationEvidence[name] {
			report.Issues = append(report.Issues, verificationIssue(compiled, DecodeRequest, specPath+"/operations/"+name+"/input", IncompleteCoverage, "operation input schema requires a passing request fixture", ""))
		}
	}
	hasTaskEvidence := verifyTaskSamples(ctx, compiled, &report)
	verifySessionSamples(ctx, compiled, &report, coverage, hasSample, hasSequence, hasLifecycle)
	verifyAgentSamples(ctx, compiled, &report, samples)
	verifyModelSamples(ctx, compiled, &report)
	countCapabilities := verifyTokenCountSamples(ctx, compiled, &report)
	for _, direction := range DirectionCatalog() {
		if !compiled.Supports(direction) {
			continue
		}
		path := mappingPath + "/directions/" + string(direction)
		capabilitiesPath := path + "/capabilities"

		capabilitiesPath = mappingPath + "/capabilities"

		if !hasSample[direction] {
			report.Issues = append(report.Issues, verificationIssue(compiled, direction, path, IncompleteCoverage, "implemented direction requires a passing positive fixture", ""))
		}
		if isEventDirection(direction) && !hasSequence[direction] {
			report.Issues = append(report.Issues, verificationIssue(compiled, direction, path, IncompleteCoverage, "event direction requires a complete sequence fixture with terminal validation", ""))
		}
		for _, capability := range CapabilityCatalog() {
			if !compiled.mappings[direction].capabilities[capability] || !capabilityApplies(capability, direction) {
				continue
			}
			if !coverage[direction][capability] {
				issue := verificationIssue(compiled, direction, capabilitiesPath, IncompleteCoverage, "declared capability lacks passing semantic evidence", "")
				issue.Capability = capability
				report.Issues = append(report.Issues, issue)
			}
			if (direction == DecodeRequest || direction == EncodeRequest || (isEventDirection(direction) && compiled.capabilities[SessionsCapability])) && (capability == FunctionToolsCapability || capability == FreeTextToolsCapability) && !hasLifecycle[direction][capability] {
				issue := verificationIssue(compiled, direction, capabilitiesPath, IncompleteCoverage, "tool support requires a definition, associated call and result in a complete history fixture", "")
				issue.Capability = capability
				report.Issues = append(report.Issues, issue)
			}
		}
	}
	for _, capability := range CapabilityCatalog() {
		if !compiled.capabilities[capability] {
			continue
		}
		isCovered := countCapabilities[capability] || capability == AsyncJobsCapability && hasTaskEvidence
		for _, direction := range DirectionCatalog() {
			isCovered = isCovered || coverage[direction][capability]
		}
		if isCovered {
			report.Covered = append(report.Covered, capability)
		} else {
			issue := verificationIssue(compiled, "", mappingPath+"/capabilities", IncompleteCoverage, "capability has no verified direction", "")
			issue.Capability = capability
			report.Issues = append(report.Issues, issue)
		}
	}
	report.Passed = IssuesError(report.Issues) == nil
	return report
}

func executeVerificationSample(ctx context.Context, compiled *Compiled, sample Sample) (verificationResult, error) {
	options := newVerificationContext(sample.Scope, sample.Context).WithDocumentInstructions()
	defer options.State.Release()
	var result verificationResult
	var err error
	switch sample.Direction {
	case DecodeRequest:
		result.semantic, err = decodeVerificationRequest(ctx, compiled, sample.Input, options)
	case EncodeRequest:
		request, failure := decodeRequestContract(sample.Input.Bytes(), compiled.CoreVersion())
		if failure != nil {
			return result, failure
		}
		result.semantic = request
		options.ClientOutput = request.ClientOutput
		result.output, err = compiled.EncodeRequestValue(ctx, request, options)
		if err == nil {
			err = compiled.ValidateRequestOutput(ctx, result.output, options)
		}
	case DecodeResponse:
		result.semantic, err = compiled.DecodeResponseValue(ctx, sample.Input, options)
	case EncodeResponse:
		var response Response
		if err := decodeContract(sample.Input.Bytes(), &response); err != nil {
			return result, err
		}
		result.semantic = &response
		result.output, err = compiled.EncodeResponseValue(ctx, &response, options)
	case DecodeEvent, EncodeEvent, DecodeClientEvent, EncodeUpstreamEvent:
		return executeEventFixture(ctx, compiled, sample)
	default:
		return result, fmt.Errorf("unsupported sample direction")
	}
	if err != nil {
		return result, err
	}
	if result.output.IsZero() {
		result.output, err = comparableSemantic(result.semantic)
	}
	return result, err
}

func decodeVerificationRequest(ctx context.Context, compiled *Compiled, wire Value, options EvaluationContext) (*Request, error) {
	return compiled.DecodeRequestValue(ctx, wire, options)
}

func executeEventFixture(ctx context.Context, compiled *Compiled, sample Sample) (verificationResult, error) {
	options := newVerificationContext(sample.Scope, sample.Context)
	defer options.State.Release()
	return executeEventFixtureWithState(ctx, compiled, sample, options)
}

func executeEventFixtureWithState(ctx context.Context, compiled *Compiled, sample Sample, options EvaluationContext) (verificationResult, error) {
	return executeEventFixtureStream(ctx, compiled, sample, options, nil)
}

func executeEventFixtureStream(ctx context.Context, compiled *Compiled, sample Sample, options EvaluationContext, consume func(*EventFrame) error) (result verificationResult, err error) {
	defer func() { err = resourceIssue(err, compiled.identity, sample.Direction, "verify.event") }()
	inputs := []Value{sample.Input}
	if sample.Sequence {
		var err error
		inputs, err = readArray(sample.Input)
		if err != nil {
			return verificationResult{}, err
		}
	}
	var wireValidation *WireStreamValidation
	if sample.Sequence {
		var err error
		wireValidation, err = compiled.newWireStreamValidation(sample.Direction, options.Scope)
		if err != nil {
			return verificationResult{}, err
		}
		defer wireValidation.Release()
		if !isEventDecoder(sample.Direction) {
			options = options.WithOutputStream(wireValidation)
		}
	}
	var replay *EventReplay
	if sample.Sequence {
		target := compiled.target(sample.Direction, options)
		target.Direction = EncodeEvent
		var err error
		replay, err = NewEventReplay(target, compiled.limits)
		if err != nil {
			return verificationResult{}, err
		}
		defer replay.Release()

		budget := options.State.retention.budget
		if budget == nil {
			budget = NewStreamBudget(compiled.limits)
		}
		if err := budget.Bind(options.State, wireValidation, replay); err != nil {
			return verificationResult{}, err
		}

	}
	var events []Event
	var outputs []Value
	var frames []*EventFrame
	buffered := 0
	for _, input := range inputs {
		batchStart := len(events)
		var decoded *EventFrame
		hasOutputFrames := false
		if isEventDecoder(sample.Direction) {
			validation := wireValidation
			if validation != nil && validation.packageStream == nil {
				validation = nil
			}
			frame, err := decodeVerificationFrame(ctx, compiled, sample.Direction, input, options, validation)
			if err != nil {
				return verificationResult{}, err
			}
			if consume == nil {
				frames = append(frames, frame)
			}
			decoded = frame
			batch := frame.Events
			encoded, err := EncodeValue(batch)
			if err != nil {
				return verificationResult{}, err
			}
			buffered += len(encoded.raw)
			events = append(events, batch...)
		} else {
			var event Event
			if err := decodeContract(input.Bytes(), &event); err != nil {
				return verificationResult{}, err
			}
			wire, err := compiled.encodeFrame(ctx, eventEncoder(sample.Direction), &EventFrame{Events: []Event{event}}, options)
			if err != nil {
				return verificationResult{}, err
			}
			buffered += len(input.raw)
			for _, frame := range wire {
				if wireValidation != nil {
					if err := wireValidation.Consume(ctx, frame); err != nil {
						return verificationResult{}, err
					}
				}
				buffered += len(frame.raw)
			}
			outputs = append(outputs, wire...)
			events = append(events, event)
			hasOutputFrames = len(wire) > 0
		}
		if buffered > compiled.limits.BufferBytes {
			return verificationResult{}, streamIssue(LimitExceeded, "/samples", "event fixture exceeds replay buffer limit")
		}
		if wireValidation != nil {
			if err := consumeVerificationEvents(replay, events[batchStart:]); err != nil {
				return verificationResult{}, err
			}
		}
		if consume != nil {
			if err := consume(decoded); err != nil {
				return verificationResult{}, err
			}
			clear(events)
			events = events[:0]
		}
		if hasOutputFrames && wireValidation != nil {
			// This fixture explicitly simulates successful delivery of a fully
			// validated output batch; Consume alone never records delivery.
			if err := wireValidation.CommitDelivery(); err != nil {
				return verificationResult{}, err
			}
		}
	}
	if sample.Sequence {
		if wireValidation == nil {
			if err := consumeVerificationEvents(replay, events); err != nil {
				return verificationResult{}, err
			}
		}
		if err := replay.Finish(); err != nil {
			return verificationResult{}, err
		}
	}
	if sample.Sequence && !isEventDecoder(sample.Direction) {
		tail, err := compiled.finishPackageEvents(ctx, eventEncoder(sample.Direction), options)
		if err != nil {
			return verificationResult{}, err
		}
		for _, frame := range tail {
			if wireValidation != nil {
				if err := wireValidation.Consume(ctx, frame); err != nil {
					return verificationResult{}, err
				}
			}
			buffered += len(frame.raw)
		}
		if buffered > compiled.limits.BufferBytes {
			return verificationResult{}, streamIssue(LimitExceeded, "/samples", "event fixture exceeds replay buffer limit")
		}
		if len(tail) > 0 && wireValidation != nil {
			if err := wireValidation.CommitDelivery(); err != nil {
				return verificationResult{}, err
			}
		}
		outputs = append(outputs, tail...)
	}
	if wireValidation != nil {
		if err := wireValidation.Finish(); err != nil {
			return verificationResult{}, err
		}
	}
	if consume != nil {
		return verificationResult{}, nil
	}
	result = verificationResult{semantic: events, frames: frames}
	if isEventDecoder(sample.Direction) {
		result.output, err = comparableSemantic(events)
	} else if sample.Sequence || compiled.mappings[sample.Direction].frameBatch {
		result.output, err = EncodeValue(outputs)
	} else {
		result.output = outputs[0]
	}
	return result, err
}

func comparableExpected(compiled *Compiled, sample Sample) (Value, error) {
	switch sample.Direction {
	case DecodeRequest:
		var request Request
		if err := decodeContract(sample.Expected.Bytes(), &request); err != nil {
			return Value{}, err
		}
		if err := checkExpectedCoreVersion(compiled, request.SchemaVersion); err != nil {
			return Value{}, err
		}
		return comparableSemantic(&request)
	case DecodeResponse:
		var response Response
		if err := decodeContract(sample.Expected.Bytes(), &response); err != nil {
			return Value{}, err
		}
		if err := checkExpectedCoreVersion(compiled, response.SchemaVersion); err != nil {
			return Value{}, err
		}
		return comparableSemantic(&response)
	case DecodeEvent, DecodeClientEvent:
		var events []Event
		if err := decodeContract(sample.Expected.Bytes(), &events); err != nil {
			return Value{}, err
		}
		for _, event := range events {
			if err := checkExpectedCoreVersion(compiled, event.SchemaVersion); err != nil {
				return Value{}, err
			}
			if event.Request != nil {
				if err := checkExpectedCoreVersion(compiled, event.Request.SchemaVersion); err != nil {
					return Value{}, err
				}
			}
			if event.Response != nil {
				if err := checkExpectedCoreVersion(compiled, event.Response.SchemaVersion); err != nil {
					return Value{}, err
				}
			}
		}
		return comparableSemantic(events)
	default:
		return sample.Expected, nil
	}
}

func checkExpectedCoreVersion(compiled *Compiled, version int) error {
	if version != compiled.CoreVersion() {
		return fmt.Errorf("unsupported semantic schemaVersion %d", version)
	}
	return nil
}

func capabilityApplies(capability Capability, direction Direction) bool {
	isRequest := direction == DecodeRequest || direction == EncodeRequest
	switch capability {
	case AsyncJobsCapability:
		return false // Task workflows have independent mapping fixtures.
	case UsageCapability:
		return !isRequest && direction != DecodeClientEvent && direction != EncodeUpstreamEvent
	case OutputConstraintsCapability, ReasoningHistoryRetentionCapability, CacheKeysCapability, CacheRetentionCapability, CacheResourcesCapability, CacheBreakpointsCapability, CacheOptionsCapability, CachePrewarmCapability:
		return isRequest
	case SessionsCapability, RealtimeMediaCapability:
		return isEventDirection(direction)
	default:
		return true
	}
}

func verificationIssue(compiled *Compiled, direction Direction, path string, code IssueCode, reason, evidence string) ConversionIssue {
	return ConversionIssue{Code: code, Severity: SeverityError, Protocol: compiled.identity, Direction: direction, Stage: "verify", Path: path, Reason: reason, Suggestion: "Correct the mapping or add representative assertions for the declared capability; do not remove required semantics to hide a failure.", Evidence: evidence}
}

func hasIssueCode(err error, expected IssueCode) bool {
	var conversion *ConversionError
	if !errors.As(err, &conversion) {
		return false
	}
	return slices.ContainsFunc(conversion.Issues, func(issue ConversionIssue) bool { return issue.Code == expected })
}

func sampleIssues(compiled *Compiled, sample Sample, path string, err error) []ConversionIssue {
	var conversion *ConversionError
	if errors.As(err, &conversion) {
		issues := append([]ConversionIssue(nil), conversion.Issues...)
		for index := range issues {
			issues[index].Evidence = sample.ID
		}
		return issues
	}
	return []ConversionIssue{verificationIssue(compiled, sample.Direction, path, VerificationMismatch, err.Error(), sample.ID)}
}

func differencePath(expected, actual Value) string {
	if equalValues(expected, actual) {
		return ""
	}
	if expected.IsObject() && actual.IsObject() {
		first, _ := expected.ReadObject()
		second, _ := actual.ReadObject()
		for _, key := range sortedKeys(first) {
			if !equalValues(first[key], second[key]) {
				return "/" + escapePointer(key) + differencePath(first[key], second[key])
			}
		}
		for _, key := range sortedKeys(second) {
			if _, exists := first[key]; !exists {
				return "/" + escapePointer(key)
			}
		}
	}
	if valueType(expected) == ArrayType && valueType(actual) == ArrayType {
		first, _ := readArray(expected)
		second, _ := readArray(actual)
		for index := 0; index < len(first) && index < len(second); index++ {
			if !equalValues(first[index], second[index]) {
				return fmt.Sprintf("/%d", index) + differencePath(first[index], second[index])
			}
		}
	}
	return ""
}

// --- verification_combination.go ---

type CombinationReport struct {
	RequestScope *VerificationScopeIdentity `json:"requestScope,omitempty"`
	// Transport limits this proof to one delivery contract; empty covers all
	// shared transports checked by the complete composition.
	Transport Transport `json:"transport,omitempty"`
	// VisibleReasoningOnly narrows this proof to ordinary visible thinking.
	// Summary/multipart cases remain in the full report, never positive coverage.
	VisibleReasoningOnly bool                `json:"visibleReasoningOnly,omitempty"`
	SourceSamplesHash    string              `json:"sourceSamplesHash"`
	TargetSamplesHash    string              `json:"targetSamplesHash"`
	ContextHash          string              `json:"contextHash,omitempty"`
	Fidelity             string              `json:"fidelity"`
	PolicyHash           string              `json:"policyHash,omitempty"`
	SourceHash           string              `json:"sourceHash"`
	TargetHash           string              `json:"targetHash"`
	CompilerVersion      string              `json:"compilerVersion"`
	Kind                 VerificationKind    `json:"kind"`
	Passed               bool                `json:"passed"`
	Checks               []VerificationCheck `json:"checks"`
	Issues               []ConversionIssue   `json:"issues"`
	Capabilities         CapabilitySet       `json:"capabilities,omitempty"`
	BindingHash          string              `json:"bindingHash,omitempty"`
	IsRestricted         bool                `json:"restricted,omitempty"`
}

// VerifyCombination replays ingress request and upstream response fixtures
// through both adapters. Incompatible capabilities produce explicit diagnostics.
// A partial adapter needs its own positive expected-wire fixtures; independent
// semantic roundtrip checks are added whenever its inverse direction exists.
func VerifyCombination(ctx context.Context, ingress, upstream *Compiled) CombinationReport {
	return verifyCombination(ctx, ingress, upstream, nil)
}

// VerifyBindingCombination verifies the explicitly restricted model contract.
// Samples outside that contract are reported as skipped; missing evidence for
// any promised capability still blocks the binding.
func VerifyBindingCombination(ctx context.Context, ingress, upstream *Compiled, capabilities CapabilitySet, policies ...*CompiledConversion) CombinationReport {
	if len(policies) > 0 {
		ctx = context.WithValue(ctx, conversionVerificationKey{}, policies[0])
	}
	return verifyCombination(ctx, ingress, upstream, capabilities)
}

func verifyCombination(ctx context.Context, ingress, upstream *Compiled, capabilities CapabilitySet) CombinationReport {
	report := CombinationReport{Fidelity: "preserved", SourceSamplesHash: ingress.SamplesHash(), TargetSamplesHash: upstream.SamplesHash(), SourceHash: ingress.hash, TargetHash: upstream.hash, CompilerVersion: CompilerVersion, Kind: OfflineVerification, Checks: []VerificationCheck{}, Issues: []ConversionIssue{}}
	report.VisibleReasoningOnly, _ = ctx.Value(visibleReasoningVerificationKey{}).(bool)
	report.Transport, _ = ctx.Value(combinationTransportKey{}).(Transport)
	report.IsRestricted = report.Transport != ""
	requestScope, hasRequestScope := ctx.Value(requestScopeVerificationKey{}).(compiledVerificationScope)
	if hasRequestScope {
		identity := upstream.scopeIdentity(requestScope)
		report.RequestScope, report.IsRestricted = &identity, true
	}
	conversion, _ := ctx.Value(conversionVerificationKey{}).(*CompiledConversion)
	if conversion == nil {
		conversion, _ = ResolveConversionForPair(ingress, upstream, DefaultConversionPolicy(ingress, upstream))
	}
	ctx = context.WithValue(ctx, conversionVerificationKey{}, conversion)
	sink := &DiagnosticSink{}
	ctx = context.WithValue(ctx, conversionVerificationDiagnostics{}, sink)
	report.ContextHash = conversion.ContextHash()

	report.PolicyHash = ConversionHash(conversion)
	if capabilities != nil {
		report.BindingHash = CapabilityContractHash(capabilities)
		report.Capabilities = CapabilitySet{}
		for capability, supported := range capabilities {
			report.Capabilities[capability] = supported
		}
	}
	hasSession := len(sessionOperations(ingress)) > 0 && len(sessionOperations(upstream)) > 0 && (capabilities == nil || capabilities[SessionsCapability])
	hasHTTP := hasHTTPGeneration(ingress) && hasHTTPGeneration(upstream)
	required := []struct {
		compiled  *Compiled
		direction Direction
	}{{ingress, DecodeRequest}, {upstream, EncodeRequest}}
	if hasHTTP {
		required = append(required, struct {
			compiled  *Compiled
			direction Direction
		}{ingress, EncodeResponse}, struct {
			compiled  *Compiled
			direction Direction
		}{upstream, DecodeResponse})
	}
	for _, binding := range required {
		if !binding.compiled.Supports(binding.direction) {
			report.Issues = append(report.Issues, verificationIssue(binding.compiled, binding.direction, "/directions", UnsupportedCapability, "composition requires this adapter direction", ""))
		}
	}
	if !hasHTTP && !hasSession {
		report.Issues = append(report.Issues, verificationIssue(ingress, "", "/operations", UnsupportedCapability, "protocols have no shared generation or session transport", ""))
	}
	if len(report.Issues) > 0 {
		return report
	}
	fixtures := sampleScopeFromContext(ctx, ingress, upstream)
	ingressSamples := fixtures.samples(ingress)
	for _, sample := range ingressSamples {
		if sample.Direction != DecodeRequest || sample.ExpectedIssue != "" {
			continue
		}
		check := VerificationCheck{SampleID: sample.ID, Direction: EncodeRequest}
		var isSkipped bool
		var observed []Capability
		preparedCapabilities, err := replayRequestCombination(ctx, ingress, upstream, sample, func(request *Request) bool {
			isSkipped, observed = inspectBindingSemantic(request, sample, capabilities, &report, EncodeRequest)
			return !isSkipped
		})
		if isSkipped {
			continue
		}
		if hasRequestScope {
			observed = preparedCapabilities
		}
		var outside *requestScopeMismatch
		if errors.As(err, &outside) {
			check.Skipped, check.Reason, check.Path = true, err.Error(), outside.path
			report.Checks = append(report.Checks, check)
			continue
		}
		if recordDeclaredRejection(conversion, err, check, &report) {
			continue
		}
		check.Passed = err == nil
		check.Capabilities = observed
		if err != nil {
			report.Issues = append(report.Issues, sampleIssues(upstream, sample, "/combination/request", err)...)
		}
		report.Checks = append(report.Checks, check)
	}
	var upstreamSamples []Sample
	if hasHTTP {
		upstreamSamples = fixtures.samples(upstream)
	}
	for _, sample := range upstreamSamples {
		if !hasHTTP || sample.Direction != DecodeResponse || sample.ExpectedIssue != "" {
			continue
		}
		check := VerificationCheck{SampleID: sample.ID, Direction: EncodeResponse}
		var isSkipped bool
		var observed []Capability
		err := replayResponseCombination(ctx, ingress, upstream, sample, capabilities, func(response *Response) bool {
			isSkipped, observed = inspectBindingSemantic(response, sample, capabilities, &report, EncodeResponse)
			return !isSkipped
		})
		if isSkipped {
			continue
		}
		if recordDeclaredRejection(conversion, err, check, &report) {
			continue
		}
		check.Passed = err == nil
		check.Capabilities = observed
		if err != nil {
			report.Issues = append(report.Issues, sampleIssues(ingress, sample, "/combination/response", err)...)
		}
		report.Checks = append(report.Checks, check)
	}
	if report.Transport != HTTPJSON && hasHTTP && ((len(sessionOperations(ingress)) == 0 && len(sessionOperations(upstream)) == 0) || (hasHTTPStream(upstream) && hasHTTPStream(ingress))) && upstream.Supports(DecodeEvent) && ingress.Supports(EncodeEvent) {
		hasSequence := false
		for _, sample := range upstreamSamples {
			if sample.Direction != DecodeEvent || !sample.Sequence || sample.ExpectedIssue != "" {
				continue
			}
			var isSkipped bool
			var observed []Capability
			err := verifyEventCombinationTyped(ctx, ingress, upstream, sample, capabilities, func(events []Event) bool {
				isSkipped, observed = inspectBindingSemantic(events, sample, capabilities, &report, EncodeEvent)
				return !isSkipped
			})
			if isSkipped {
				continue
			}
			if recordDeclaredRejection(conversion, err, VerificationCheck{SampleID: sample.ID, Direction: EncodeEvent}, &report) {
				continue
			}
			if err != nil && !hasSameWire(ingress, upstream) && slices.Contains(observed, NativeExtensionsCapability) && hasIssueCode(err, UnsupportedNative) {
				report.Checks = append(report.Checks, VerificationCheck{SampleID: sample.ID, Direction: EncodeEvent, Passed: true, Reason: "foreign native event extensions were explicitly rejected"})
				continue
			}
			report.Checks = append(report.Checks, VerificationCheck{SampleID: sample.ID, Direction: EncodeEvent, Passed: err == nil, Capabilities: observed})
			if err != nil {
				report.Issues = append(report.Issues, sampleIssues(ingress, sample, "/combination/events", err)...)
			} else {
				hasSequence = true
			}
		}
		if !hasSequence {
			report.Issues = append(report.Issues, verificationIssue(ingress, EncodeEvent, "/combination/events", IncompleteCoverage, "event composition requires a complete sequence fixture", ""))
		}
	}
	hasSessionEvidence := false
	if hasSession {
		hasSessionEvidence = verifySessionCombination(ctx, ingress, upstream, &report)
	}
	verifyTaskCombination(ctx, ingress, upstream, capabilities, &report)
	if capabilities == nil || capabilities[NativeExtensionsCapability] {
		verifyCombinationNative(ctx, ingress, upstream, ingressSamples, &report)
	}
	hasRequest, hasResponse := false, false
	for _, check := range report.Checks {
		hasRequest = hasRequest || (check.Passed && check.Direction == EncodeRequest)
		hasResponse = hasResponse || (check.Passed && check.Direction == EncodeResponse)
	}
	if !hasRequest || (hasHTTP && !hasResponse) || (hasSession && !hasSessionEvidence) {
		report.Issues = append(report.Issues, verificationIssue(ingress, "", "/combination", IncompleteCoverage, "composition requires passing request and response fixtures", ""))
	}
	for _, capability := range sortedKeys(capabilities) {
		if !capabilities[capability] {
			continue
		}
		if capability == NativeExtensionsCapability && !hasSameWire(ingress, upstream) {
			continue
		}
		hasEvidence := false
		for _, check := range report.Checks {
			if !check.Passed {
				continue
			}
			for _, observed := range check.Capabilities {
				hasEvidence = hasEvidence || observed == capability
			}
		}
		if !hasEvidence {
			report.Issues = append(report.Issues, verificationIssue(upstream, "", "/binding/capabilities/"+string(capability), IncompleteCoverage, "model binding has no successful paired fixture for this capability", ""))
		}
	}
	report.Issues = append(report.Issues, sink.Issues()...)
	if hasRequestScope {
		for _, capability := range requestScope.capabilities {
			hasEvidence := slices.ContainsFunc(report.Checks, func(check VerificationCheck) bool {
				return check.Direction == EncodeRequest && check.Passed && !check.Skipped && !check.Rejected && slices.Contains(check.Capabilities, capability)
			})
			if !hasEvidence {
				report.Issues = append(report.Issues, verificationIssue(upstream, EncodeRequest, "/mapping/verificationScopes/"+requestScope.id, IncompleteCoverage, "request scope has no passing request fixture for "+string(capability), ""))
			}
		}
	}
	report.Passed = IssuesError(report.Issues) == nil
	if !report.Passed {
		report.Fidelity = "rejected"
	} else {
		for _, issue := range sink.Issues() {
			if issue.Fidelity == "lossy_compatible" {
				report.Fidelity = "lossy_compatible"
			}
			if issue.Fidelity == "recoverable_wrapped" && report.Fidelity == "preserved" {
				report.Fidelity = "recoverable_wrapped"
			}
		}
	}
	return report
}

// A declared policy refusal is negative evidence, never positive capability
// coverage. Structure, mapping, I/O and resource failures remain failures.
func recordDeclaredRejection(conversion *CompiledConversion, err error, check VerificationCheck, report *CombinationReport) bool {
	var failure *ConversionError
	if conversion == nil || !errors.As(err, &failure) || len(failure.Issues) == 0 {
		return false
	}
	for _, issue := range failure.Issues {
		allowed := false
		for _, rule := range conversion.Policy.Rules {
			if rule.Enabled && rule.ID == issue.RuleID && issue.Code == ConversionRejected && issue.PolicyHash == conversion.Hash {
				allowed = rule.Action == "core_controls" && issue.Fidelity == "rejected" && issue.Stage == "conversion."+string(rule.Phase)
			}
		}
		if !allowed {
			return false
		}
	}
	check.Rejected = true
	check.Reason = err.Error()
	report.Checks = append(report.Checks, check)
	return true
}

func inspectBindingSemantic(semantic any, sample Sample, allowed CapabilitySet, report *CombinationReport, direction Direction) (bool, []Capability) {
	observed := observeCapabilities(semantic).observed
	if report.VisibleReasoningOnly && !hasOnlyVisibleReasoning(semantic) {
		report.Checks = append(report.Checks, VerificationCheck{SampleID: sample.ID, Direction: direction, Skipped: true, Reason: "summary or multipart reasoning is outside this visible-thinking profile"})
		return true, nil
	}
	capabilities := []Capability{}
	for _, capability := range CapabilityCatalog() {
		if observed[capability] {
			capabilities = append(capabilities, capability)
		}
	}
	if allowed != nil && exceedsCapabilities(observed, allowed) {
		report.Checks = append(report.Checks, VerificationCheck{SampleID: sample.ID, Direction: direction, Skipped: true, Capabilities: capabilities, Reason: "sample exceeds the model binding's declared capabilities"})
		return true, nil
	}
	return false, capabilities
}

func verifyRequestCombination(ctx context.Context, ingress, upstream *Compiled, sample Sample) error {
	_, err := replayRequestCombination(ctx, ingress, upstream, sample, nil)
	return err
}

func newCombinationView(ingress, upstream *Compiled) RegistryView {
	view := RegistryView{snapshot: newRegistrySnapshot(map[string]*Compiled{
		ingress.identity.DefinitionID:  ingress,
		upstream.identity.DefinitionID: upstream,
	}, nil)}
	if ingress != upstream && ingress.identity.DefinitionID == upstream.identity.DefinitionID {
		view.verificationPeer = ingress
	}
	return view
}

func replayRequestCombination(ctx context.Context, ingress, upstream *Compiled, sample Sample, inspect func(*Request) bool) ([]Capability, error) {
	options := newVerificationContext(sample.Scope, sample.Context).WithDocumentInstructions()
	defer options.State.Release()
	original, err := ingress.DecodeRequestValue(ctx, sample.Input, options)
	if err != nil {
		return nil, err
	}
	if inspect != nil && !inspect(original) {
		return nil, nil
	}
	conversion, _ := ctx.Value(conversionVerificationKey{}).(*CompiledConversion)
	if conversion == nil {
		conversion, err = ResolveConversionForPair(ingress, upstream, DefaultConversionPolicy(ingress, upstream))
		if err != nil {
			return nil, err
		}
	}
	transport, _ := ctx.Value(combinationTransportKey{}).(Transport)
	if transport == "" && conversion.HasPhase(ConversionWire) && conversion.VerificationContext != nil {
		transport = conversion.VerificationContext.Transport
	}
	if transport == "" {
		transport = HTTPJSON
	}
	route := conversion.VerificationRoute(ingress.Identity(), upstream.Identity(), transport).WithOperation(options)
	route.Scope = options.Scope
	request, err := conversion.Request(ctx, original, route, verificationDiagnostics(ctx))
	if err != nil {
		return nil, err
	}
	options.ClientOutput = request.ClientOutput
	var capabilities []Capability
	if scope, hasScope := ctx.Value(requestScopeVerificationKey{}).(compiledVerificationScope); hasScope {
		if err := upstream.checkVerificationScope(ctx, request, scope); err != nil {
			return nil, err
		}
		for capability, isObserved := range observeCapabilities(request).observed {
			if isObserved {
				capabilities = append(capabilities, capability)
			}
		}
		slices.Sort(capabilities)
	}
	wire, err := upstream.EncodeRequestValue(ctx, request, options)
	if err != nil {
		return nil, err
	}
	beforeWire := wire
	wire, err = conversion.TransformWire(ctx, wire, route, verificationDiagnostics(ctx))
	if err != nil {
		return nil, err
	}
	if err := upstream.ValidateRequestOutput(ctx, wire, options); err != nil {
		return nil, err
	}
	for _, name := range sortedKeys(upstream.operations) {
		operation := upstream.operations[name]
		if operation.Kind == "generate" || operation.Kind == "submit" {
			if err := upstream.CheckOperationValueInput(ctx, name, wire); err != nil {
				return nil, err
			}
		}
	}
	if !upstream.Supports(DecodeRequest) {
		return capabilities, nil
	}
	decoded, err := upstream.DecodeRequestValue(ctx, wire, options)
	if err != nil {
		return nil, err
	}
	if beforeWire != wire {
		before, err := upstream.DecodeRequestValue(ctx, beforeWire, options)
		if err != nil {
			return nil, err
		}
		if before.Model != decoded.Model {
			var model string
			if before.Model.IsZero() || before.Model.IsNull() || before.Model.Decode(&model) != nil || !decoded.Model.IsString(model) {
				return nil, streamIssue(ResourceScopeMismatch, "/model", "request wire changed the authorized model")
			}
		}
		if scope, hasScope := ctx.Value(requestScopeVerificationKey{}).(compiledVerificationScope); hasScope {
			if err := upstream.checkVerificationScope(ctx, decoded, scope); err != nil {
				return nil, err
			}
		}
	}
	return capabilities, compareRoundTrip(upstream, sample, equivalentRequest(request), equivalentRequest(decoded))
}

func replayResponseCombination(ctx context.Context, ingress, upstream *Compiled, sample Sample, capabilities CapabilitySet, inspect func(*Response) bool) error {
	options := newVerificationContext(sample.Scope, sample.Context)
	defer options.State.Release()
	options.Diagnostics = verificationDiagnostics(ctx)
	source, err := upstream.DecodeResponseValue(ctx, sample.Input, options)
	if err != nil || inspect != nil && !inspect(source) {
		return err
	}
	conversion, _ := ctx.Value(conversionVerificationKey{}).(*CompiledConversion)
	if conversion == nil {
		conversion, err = ResolveConversionForPair(ingress, upstream, DefaultConversionPolicy(ingress, upstream))
		if err != nil {
			return err
		}
	}
	route := conversion.VerificationRoute(upstream.Identity(), ingress.Identity(), HTTPJSON).WithOperation(options)
	route.Scope = options.Scope
	if outbound := sample.Context["upstreamRequest"]; !outbound.IsZero() {
		route, err = route.WithRequestObservations(ingress, upstream, outbound)
		if err != nil {
			return err
		}
	}
	failed := CheckGenerationOutcome(source) != nil
	var evidence *continuationEvidence
	if failed {
		options.Values = Object{"httpStatus": coreInteger(502)}
	} else {
		if capabilities == nil {
			capabilities = upstream.Capabilities(DecodeResponse)
		}
		binding := Binding{ProtocolID: upstream.identity.DefinitionID, RevisionHash: upstream.hash, Capabilities: capabilities}
		if err := IssuesError(CheckModelResponse(source, upstream, binding, options.Scope)); err != nil {
			return err
		}
		route, err = route.WithObservedResponseFields(sample.Input.Bytes())
		if err != nil {
			return err
		}
		evidence, err = newContinuationEvidence(conversion, ingress, ConversionResponse, route)
		if err != nil {
			return err
		}
		if evidence != nil {
			defer evidence.binding.Release()
			if err := evidence.capture(ctx, source.Content); err != nil {
				return err
			}
			route = route.WithContinuation(evidence.binding, route.requireContinuation)
			options = options.WithContinuation(evidence.binding)
		}
	}
	expected, err := conversion.Response(ctx, source, route, options.Diagnostics)
	if err != nil {
		return err
	}
	before, err := ingress.EncodeResponseValue(ctx, expected, options)
	if err != nil {
		return err
	}
	route.ResponseWire = true
	wire, err := conversion.TransformWire(ctx, before, route, options.Diagnostics)
	if err != nil {
		return err
	}
	delivered := wire
	if evidence != nil {
		delivered, err = ingress.EncodeContinuationResponse(ctx, wire, options)
		if err != nil {
			return err
		}
	}
	if err := ingress.ValidateResponseOutput(ctx, before, delivered, options); err != nil {
		return route.AttributeResponseFailure(err, expected, delivered)
	}
	if evidence != nil {
		if err := evidence.binding.CommitDelivery(); err != nil {
			return err
		}
	}
	if !ingress.Supports(DecodeResponse) {
		return nil
	}
	decoded, err := ingress.DecodeResponseValue(ctx, wire, options)
	if err != nil {
		return err
	}
	return compareRoundTrip(ingress, sample, equivalentResponse(expected), equivalentResponse(decoded))
}

type conversionVerificationKey struct{}

func hasHTTPGeneration(compiled *Compiled) bool {
	for _, operation := range compiled.operations {
		if (operation.Kind == "generate" || operation.Kind == "submit") && operation.Transport != WebSocket {
			return true
		}
	}
	return false
}
func hasHTTPStream(compiled *Compiled) bool {
	for _, operation := range compiled.operations {
		if operation.Transport == SSE || operation.Transport == NDJSON {
			return true
		}
	}
	return false
}

type conversionVerificationDiagnostics struct{}

func verificationDiagnostics(ctx context.Context) *DiagnosticSink {
	sink, _ := ctx.Value(conversionVerificationDiagnostics{}).(*DiagnosticSink)
	return sink
}

// --- verification_context.go ---

const (
	verificationOperationID       = "verification-execution"
	verificationStartedAt   int64 = 1
)

var verificationOperation = operationMetadata{id: StringValue(verificationOperationID), startedAt: coreInteger(verificationStartedAt)}

// Offline execution uses explicit immutable synthetic facts. They remain the
// same through the fixture, target rendering and roundtrip, and cannot be
// supplied or replaced by a sample's context JSON.
func newVerificationContext(scope Scope, values Object) EvaluationContext {
	return EvaluationContext{Scope: scope, Values: values, State: NewEvaluationState(), operation: &verificationOperation}
}

// --- verification_event_pair.go ---

func verifyEventCombinationTyped(ctx context.Context, ingress, upstream *Compiled, sample Sample, capabilities CapabilitySet, inspect func([]Event) bool) error {
	var expected []Event
	if err := decodeContract(sample.Expected.Bytes(), &expected); err != nil {
		return err
	}
	if inspect != nil {
		observed, err := executeEventFixture(ctx, upstream, sample)
		if err != nil {
			return err
		}
		if !inspect(observed.semantic.([]Event)) {
			return nil
		}
	}
	conversion, _ := ctx.Value(conversionVerificationKey{}).(*CompiledConversion)
	transport, _ := ctx.Value(combinationTransportKey{}).(Transport)
	if transport != SSE && transport != NDJSON {
		transport = SSE
		if conversion != nil && conversion.HasPhase(ConversionWire) && conversion.VerificationContext != nil && conversion.VerificationContext.Transport == NDJSON {
			transport = NDJSON
		}
	}
	options := newVerificationContext(sample.Scope, sample.Context).WithDocumentInstructions()
	defer options.State.Release()
	options.Diagnostics = &DiagnosticSink{}
	defer func() {
		for _, issue := range options.Diagnostics.Issues() {
			verificationDiagnostics(ctx).Add(issue)
		}
	}()
	yes := true
	options.ClientOutput = &ClientOutput{IncludeUsage: &yes}
	route := conversion.VerificationRoute(upstream.Identity(), ingress.Identity(), transport).WithOperation(options)
	route.Scope = sample.Scope
	if capabilities == nil {
		capabilities = upstream.Capabilities(DecodeEvent)
	}
	binding := Binding{ProtocolID: upstream.identity.DefinitionID, RevisionHash: upstream.hash, Capabilities: capabilities}
	sourceTarget := bindingTarget(upstream, binding, DecodeEvent, options.Scope)
	sourceTarget.Direction = EncodeEvent
	evidence, err := newContinuationEvidence(conversion, ingress, ConversionEvent, route)
	if err != nil {
		return err
	}
	var collector *ResponseCollector
	if evidence != nil {
		defer evidence.binding.Release()
		collector, err = NewResponseCollector(sourceTarget, upstream.limits)
		if err != nil {
			return err
		}
		defer collector.Release()
		route = route.WithContinuation(evidence.binding, route.requireContinuation)
		options = options.WithContinuation(evidence.binding)
	}
	sourceState := NewSourceEventState(conversion, route, upstream, options.Diagnostics)
	defer sourceState.Release()
	sourceWire, err := upstream.newWireStreamValidation(DecodeEvent, options.Scope)
	if err != nil {
		return err
	}
	defer sourceWire.Release()
	finalWire, err := ingress.NewWireStreamValidation(options.Scope)
	if err != nil {
		return err
	}
	defer finalWire.Release()
	sourceReplay, err := NewEventReplay(sourceTarget, upstream.limits)
	if err != nil {
		return err
	}
	defer sourceReplay.Release()
	targetReplay, err := NewEventReplay(ingress.target(EncodeEvent, options), ingress.limits)
	if err != nil {
		return err
	}
	defer targetReplay.Release()
	options = options.WithOutputStream(finalWire).WithConversion(conversion, route)
	route.Delivery = NewDeliveryState()
	events := NewConversionEventState(conversion, route)
	defer events.Release()
	options = options.WithConversion(conversion, route)
	budget := NewStreamBudget(ingress.limits)
	budget.constrain(upstream.limits)
	if err := budget.Bind(options.State, sourceState, sourceWire, sourceReplay, finalWire, targetReplay, events); err != nil {
		return err
	}
	if collector != nil {
		if err := budget.Bind(collector, evidence.binding); err != nil {
			return err
		}
	}
	var projected, readback []Event
	projectedBytes, readbackBytes := 0, 0
	sourceIndex, sourceBytes := 0, 0
	inspectSource := func(records []Event) error {
		for _, record := range records {
			size, err := measureSemanticValue(record, semanticLimits(upstream.limits))
			if err != nil {
				return err
			}
			sourceBytes += size.bytes
		}
		if sourceBytes > upstream.limits.BufferBytes {
			return resourceFailure("verification", "bytes", upstream.limits.BufferBytes, sourceBytes)
		}
		if len(records) > len(expected)-sourceIndex {
			return streamIssue(VerificationMismatch, "/samples", "paired decoder produced more events than the authored trace")
		}
		for _, record := range records {
			if err := compareRoundTrip(upstream, sample, expected[sourceIndex], record); err != nil {
				return err
			}
			sourceIndex++
		}
		return nil
	}
	observeProjection := func(records []Event) error {
		for _, record := range records {
			size, err := measureSemanticValue(record, semanticLimits(ingress.limits))
			if err != nil {
				return err
			}
			projectedBytes += size.bytes
			if projectedBytes > ingress.limits.BufferBytes {
				return streamIssue(LimitExceeded, "/samples", "event fixture exceeds replay buffer limit")
			}
			projected = append(projected, record)
		}
		return nil
	}
	readOptions := newVerificationContext(sample.Scope, sample.Context)
	defer readOptions.State.Release()
	var terminalFailure bool
	wireRoute := route
	wireRoute.ResponseWire = true
	emit := func(before Value, delivery EvaluationContext) error {
		after, err := conversion.TransformWire(ctx, before, wireRoute, options.Diagnostics)
		if err != nil {
			return err
		}
		originals, delivered := []Value{before}, []Value{after}
		if evidence != nil {
			prior, carriers, err := ingress.EncodeContinuationTransformedFrames(ctx, before, after, delivery)
			if err != nil {
				return err
			}
			if carriers != nil {
				originals, delivered = prior, carriers
			}
		}
		for index, value := range delivered {
			err = finalWire.ConsumeTransformed(ctx, originals[index], value, delivery)
			if err != nil {
				return err
			}
			if value.Len() > ingress.limits.BufferBytes {
				return resourceFailure("continuation", "bytes", ingress.limits.BufferBytes, value.Len())
			}
		}
		if err := options.continuation.CheckPendingDelivery(); err != nil {
			return err
		}
		if ingress.Supports(DecodeEvent) {
			frame, err := decodeVerificationFrame(ctx, ingress, DecodeEvent, after, readOptions, nil)
			if err != nil {
				return err
			}
			encoded, err := EncodeValue(frame.Events)
			if err != nil {
				return err
			}
			readbackBytes += encoded.Len()
			if readbackBytes > ingress.limits.BufferBytes {
				return streamIssue(LimitExceeded, "/samples", "event readback exceeds replay buffer limit")
			}
			readback = append(readback, frame.Events...)
		}
		if err := finalWire.CommitDelivery(); err != nil {
			return err
		}
		return options.continuation.CommitDelivery()
	}
	forward := func(frames []SourceFrame) error {
		for _, frame := range frames {
			sourceBytes += frame.Value.Len()
			frameOptions := options
			if frame.Metadata != nil {
				frameOptions.Values = frame.Metadata
			}
			decoded, err := sourceWire.DecodeFrame(ctx, frame.Value, frameOptions)
			if err != nil {
				return err
			}
			if err := inspectSource(decoded.Events); err != nil {
				return err
			}
			var sourceEvents []Event
			var indexes []int
			for index, event := range decoded.Events {
				if event.Type == OperationFailed || event.Type == OperationCancelled {
					terminalFailure = true
				} else if err := IssuesError(CheckModelEvent(event, upstream, binding, options.Scope)); err != nil {
					return err
				}
				accepted, err := decoded.ConsumeEvent(sourceReplay, index, event)
				if err != nil {
					return upstream.AnnotateSourceEventError(err)
				}
				if accepted {
					sourceEvents = append(sourceEvents, event)
					indexes = append(indexes, index)
				}
			}
			if len(sourceEvents) == 0 && len(decoded.Events) != 0 {
				continue
			}
			frameRoute, err := conversion.WithFrameUsage(route, sourceEvents)
			if err != nil {
				return err
			}
			var acceptedEvents []EventInvocation
			for ordinal, event := range sourceEvents {
				if collector != nil {
					if event.Type == OperationFailed || event.Type == OperationCancelled {
						collector.Release()
						collector = nil
					} else {
						if _, _, err := collector.Consume(event); err != nil {
							return err
						}
						if node, _, complete, err := collector.CompletedNode(event); err != nil {
							return err
						} else if complete {
							if err := evidence.capture(ctx, []Node{node}); err != nil {
								return err
							}
						}
						if event.Type == ResponseFinished {
							response, err := collector.Finish()
							if err != nil {
								return err
							}
							if err := evidence.capture(ctx, response.Content); err != nil {
								return err
							}
						}
						event, err = collector.BindContinuationEvent(event, evidence.binding)
						if err != nil {
							return err
						}
					}
				}
				queued, err := events.PushFrame(ctx, event, frameOptions, frameRoute)
				if err != nil {
					return err
				}
				for _, invocation := range queued {
					next, err := conversion.Event(ctx, invocation.Event, invocation.Route, options.Diagnostics)
					if err != nil {
						return err
					}
					replayFrame := decoded
					if events.Buffered || len(queued) != 1 {
						replayFrame = nil
					}
					accepted, err := replayFrame.ConsumeEvent(targetReplay, indexes[ordinal], next)
					if err != nil {
						if len(acceptedEvents) != 0 && !conversion.HasPhase(ConversionEvent) && !events.Buffered {
							if prefixErr := ingress.CheckProjectedEventPrefix(ctx, acceptedEvents, frameOptions); prefixErr != nil {
								return prefixErr
							}
						}
						return err
					}
					if accepted {
						invocation.Event = next
						acceptedEvents = append(acceptedEvents, invocation)
					}
				}
			}
			if len(acceptedEvents) == 0 && len(decoded.Events) != 0 {
				continue
			}
			semantic := make([]Event, len(acceptedEvents))
			for index, invocation := range acceptedEvents {
				semantic[index] = invocation.Event
			}
			if err := observeProjection(semantic); err != nil {
				return err
			}
			if events.Buffered {
				decoded = nil
			}
			options.Values = frameOptions.Values
			encoded, err := ingress.EncodeProjectedEvents(ctx, decoded, acceptedEvents, frameOptions)
			if err != nil {
				return err
			}
			for _, frame := range encoded {
				if err := emit(frame.Value, frame.DeliveryOptions(frameOptions)); err != nil {
					return err
				}
			}
		}
		return nil
	}
	frames, err := readArray(sample.Input)
	if err != nil {
		return err
	}
	for _, frame := range frames {
		batch, err := sourceState.Push(ctx, frame, nil)
		if err != nil {
			return err
		}
		if err := forward(batch); err != nil {
			return err
		}
	}
	if err := forward(sourceState.Finish(nil)); err != nil {
		return err
	}
	if sourceIndex != len(expected) {
		return streamIssue(VerificationMismatch, "/samples", "paired decoder did not complete the authored event trace")
	}
	if err := sourceWire.Finish(); err != nil {
		return err
	}
	if err := upstream.AnnotateSourceEventError(sourceReplay.Finish()); err != nil {
		return err
	}
	sourceState.Release()
	sourceReplay.Release()
	sourceWire.Release()
	for _, finish := range []func() error{events.Finish, targetReplay.Finish} {
		if err := finish(); err != nil {
			return err
		}
	}
	tail, err := ingress.FinishEvents(ctx, options)
	if err != nil {
		return err
	}
	for _, value := range tail {
		if err := emit(value, options); err != nil {
			return err
		}
	}
	if err := finalWire.Finish(); err != nil {
		return err
	}
	if err := options.continuation.Finish(); err != nil {
		return err
	}
	if !ingress.Supports(DecodeEvent) {
		return nil
	}
	if !terminalFailure {
		if err := ingress.finishInputEvents(ctx, DecodeEvent, readOptions); err != nil {
			return err
		}
	}
	if hasSameWire(ingress, upstream) && ingress.native.Preserve && upstream.native.Preserve && !events.Buffered {
		err = compareRoundTrip(ingress, sample, projected, readback)
	} else {
		err = compareProjectedEventSequence(ingress, sample, projected, readback, func(response *Response) error {
			return projectStreamVerification(ctx, ingress, conversion, route, options.Diagnostics.Issues(), response)
		})
	}
	if err != nil {
		return err
	}
	readbackReplay, err := NewEventReplay(ingress.target(EncodeEvent, options), ingress.limits)
	if err != nil {
		return err
	}
	defer readbackReplay.Release()
	if err := consumeVerificationEvents(readbackReplay, readback); err != nil {
		return err
	}
	return readbackReplay.Finish()
}

// --- verification_event_runtime.go ---

func decodeVerificationFrame(ctx context.Context, compiled *Compiled, direction Direction, wire Value, options EvaluationContext, validation *WireStreamValidation) (*EventFrame, error) {
	if validation != nil {
		return validation.decodeFrame(ctx, wire, options)
	}
	return compiled.decodeFrame(ctx, direction, wire, options)
}

// --- verification_events.go ---

func consumeVerificationEvents(replay *EventReplay, events []Event) error {
	for _, event := range events {
		if isSessionControl(event.Type) {
			return streamIssue(IncompleteCoverage, "/samples", "session events require an interleaved sessionSamples trace")
		}
		if _, err := replay.Consume(event); err != nil {
			return err
		}
	}
	return nil
}

// A stream may split one item delta into several frames, or put its usage in
// the terminal rather than a tail. Compare complete, independently validated
// generations instead of requiring identical provider framing.
func compareEventSequence(compiled *Compiled, sample Sample, expected, actual []Event) error {
	return compareProjectedEventSequence(compiled, sample, expected, actual, nil)
}

func compareProjectedEventSequence(compiled *Compiled, sample Sample, expected, actual []Event, project func(*Response) error) error {
	if !sample.Sequence {
		return compareRoundTrip(compiled, sample, expected, actual)
	}
	containers := hasMessageEvents(expected)
	before, err := collectVerificationSequence(compiled, sample, expected, containers, project)
	if err != nil {
		return err
	}
	after, err := collectVerificationSequence(compiled, sample, actual, containers, nil)
	if err != nil {
		return err
	}
	return compareRoundTrip(compiled, sample, before, after)
}

func collectVerificationSequence(compiled *Compiled, sample Sample, events []Event, containers bool, project func(*Response) error) (Value, error) {
	// Projected events carry receipts bound to the actual target mapping.
	target := compiled.target(EncodeEvent, EvaluationContext{Scope: sample.Scope})
	collector, err := NewResponseCollector(target, compiled.limits)
	if err != nil {
		return Value{}, err
	}
	defer collector.Release()
	var failure *Event
	for _, event := range events {
		if event.Type == OperationFailed || event.Type == OperationCancelled || failure != nil {
			if _, err := collector.replay.Consume(event); err != nil {
				return Value{}, err
			}
			if event.Type != UsageUpdated {
				copy := event
				failure = &copy
			}
			continue
		}
		if _, _, err := collector.Consume(event); err != nil {
			return Value{}, err
		}
	}
	response, err := collector.Finish()
	if err != nil {
		return Value{}, err
	}
	response.Usage = comparableWireUsage(response.Usage)
	if failure != nil {
		return EncodeValue(struct {
			Type  EventType `json:"type"`
			Error Value     `json:"error"`
			Usage *Usage    `json:"usage,omitempty"`
		}{failure.Type, failure.Error, response.Usage})
	}
	if project != nil {
		if err := project(response); err != nil {
			return Value{}, err
		}
	}
	// ResponseFinished already establishes completion even if a protocol has no
	// independent response status field. Item-local IDs are framing associations;
	// call IDs, order, resources and all payload attributes remain comparable.
	if response.Status.IsZero() {
		response.Status = StringValue("completed")
	}
	if containers {
		response.Content = collectedContainers(response.Content)
	} else {
		response.Content = comparableStreamOutput(response.Content)
	}
	return comparableSemantic(response)
}

func comparableStreamOutput(nodes []Node) []Node {
	var output []Node
	for _, node := range nodes {
		node.Native = nil
		node.ID, node.Status = Value{}, Value{}
		node.Children = comparableStreamOutput(node.Children)
		if node.Kind == MessageNode && (node.Role.IsZero() || node.Role.IsString("assistant")) && len(node.Attributes) == 0 && len(node.Cache) == 0 && len(node.Resources) == 0 && node.Payload.IsZero() && node.Input == nil && node.Name.IsZero() && node.CallID.IsZero() {
			if len(node.Children) == 0 {
				output = append(output, node)
				continue
			}
			for _, child := range node.Children {
				child.Metadata = mergeNodeMetadata(child.Metadata, node.Metadata)
				output = append(output, child)
			}
		} else {
			output = append(output, node)
		}
	}
	return output
}

// --- verification_memo.go ---

type verificationMemo struct {
	mu     sync.Mutex
	report *VerificationReport
}

// Offline fixture execution reads requestBudgetKey via RequestBodyLimit
// (wire/request/mapping/native/phase limits) and documentMetricsKey via the
// document measurement/normalization helpers. The latter contains mutable
// execution-local facts, so even a default-sized metrics owner bypasses reuse.
// EvaluationContext values/scope/state/operation come from immutable fixtures or
// synthetic builders, not ctx. Combination/profile-only keys are unreachable.
// Cancellation and deadline expiry are observed through ctx.Err(), including
// after waiting for the memo and after cloning a hit. See the correction note
// for the full call-path inventory and the excluded context readers.
func verificationMemoEligible(ctx context.Context) bool {
	return RequestBodyLimit(ctx) == DefaultRequestBodyBytes && ctx.Value(documentMetricsKey{}) == nil && ctx.Err() == nil
}

func cloneVerificationReport(report VerificationReport) VerificationReport {
	report.Covered = slices.Clone(report.Covered)
	report.Issues = slices.Clone(report.Issues)
	report.Checks = slices.Clone(report.Checks)
	for index := range report.Checks {
		report.Checks[index].Capabilities = slices.Clone(report.Checks[index].Capabilities)
	}
	if report.Target != nil {
		target := *report.Target
		report.Target = &target
	}
	return report
}

// --- verification_native_combination.go ---

func verifyCombinationNative(ctx context.Context, ingress, upstream *Compiled, samples []Sample, report *CombinationReport) {
	if !ingress.native.Preserve || !upstream.native.Preserve || !ingress.capabilities[NativeExtensionsCapability] || !upstream.capabilities[NativeExtensionsCapability] {
		return
	}
	for _, sample := range samples {
		if sample.Direction != DecodeRequest || sample.ExpectedIssue != "" {
			continue
		}
		fields, err := sample.Input.ReadObject()
		if err != nil {
			return
		}
		probe, err := ParseValue([]byte(`{"null":null,"zero":0,"flag":false,"long":9007199254740993}`))
		if err != nil {
			return
		}
		fields[nativeProbeField] = probe
		sample.Input, err = EncodeValue(fields)
		if err != nil {
			return
		}
		err = verifyRequestCombination(ctx, ingress, upstream, sample)
		check := VerificationCheck{SampleID: "native-extension-boundary", Direction: EncodeRequest}
		if hasSameWire(ingress, upstream) {
			check.Passed = err == nil
			check.Capabilities = []Capability{NativeExtensionsCapability}
		} else {
			var conversion *ConversionError
			if errors.As(err, &conversion) {
				for _, issue := range conversion.Issues {
					check.Passed = check.Passed || issue.Code == UnsupportedNative || issue.Code == UnsupportedCapability
				}
			}
			check.Reason = "foreign native extension must produce an explicit conversion diagnostic"
		}
		if !check.Passed {
			report.Issues = append(report.Issues, verificationIssue(upstream, EncodeRequest, "/combination/native", VerificationMismatch, "native extension boundary did not preserve same-wire data or reject foreign data", sample.ID))
		}
		report.Checks = append(report.Checks, check)
		return
	}
}

func hasSameWire(left, right *Compiled) bool {
	return left.identity.Family == right.identity.Family && left.identity.WireVersion == right.identity.WireVersion
}

// --- verification_profiles.go ---

type combinationTransportKey struct{}

var capabilityContractHashCache sync.Map

// CapabilityContractHash binds paired evidence to the operator's complete model
// contract, including explicit false entries. A narrower profile cannot prove
// that an edited parent contract was verified.
func CapabilityContractHash(capabilities CapabilitySet) string {
	if len(capabilities) == 0 {
		if h, ok := capabilityContractHashCache.Load(""); ok {
			return h.(string)
		}
		value, _ := EncodeValue(capabilities)
		h := hashValue(value)
		capabilityContractHashCache.Store("", h)
		return h
	}
	var keysBuf [32]string
	keys := keysBuf[:0]
	for k := range capabilities {
		keys = append(keys, string(k))
	}
	slices.Sort(keys)
	var sb strings.Builder
	sb.Grow(len(keys) * 20)
	for _, k := range keys {
		sb.WriteString(k)
		if capabilities[Capability(k)] {
			sb.WriteString(":1;")
		} else {
			sb.WriteString(":0;")
		}
	}
	cacheKey := sb.String()
	if h, ok := capabilityContractHashCache.Load(cacheKey); ok {
		return h.(string)
	}
	value, _ := EncodeValue(capabilities)
	h := hashValue(value)
	capabilityContractHashCache.Store(cacheKey, h)
	return h
}

// VerifyBindingProfiles retains the complete contract's diagnostics and derives
// independently verified subsets for ordinary HTTP generation. It never changes
// the definition, fixtures or input. Runtime selects one entire passing request
// profile; evidence from separate profiles cannot be combined. The original
// upstream response is checked against the full model contract before conversion,
// then against the target's expression capabilities. Stateful sessions and jobs
// require their complete flow contract.
func VerifyBindingProfiles(ctx context.Context, ingress, upstream *Compiled, capabilities CapabilitySet, policies ...*CompiledConversion) []CombinationReport {
	ctx = context.WithValue(ctx, combinationSampleScopeKey{}, newCombinationSampleScope(ingress, upstream))
	if len(policies) == 0 && ctx.Value(conversionVerificationKey{}) == nil {
		if conv, err := ResolveConversionForPair(ingress, upstream, DefaultConversionPolicy(ingress, upstream)); err == nil && conv != nil {
			ctx = context.WithValue(ctx, conversionVerificationKey{}, conv)
		}
	}
	reports := verifyBindingProfiles(ctx, ingress, upstream, capabilities, policies...)
	hasPassing := false
	for _, report := range reports {
		hasPassing = hasPassing || report.Passed
	}
	if !canProfileHTTP(ingress) || !canProfileHTTP(upstream) {
		return reports
	}
	if !hasPassing && hasJSONGeneration(ingress) && hasJSONGeneration(upstream) {
		jsonContext := context.WithValue(ctx, combinationTransportKey{}, HTTPJSON)
		reports = append(reports, verifyBindingProfiles(jsonContext, ingress, upstream, capabilities, policies...)...)
	}
	for _, scope := range upstream.packagePlan.verificationScopes {
		if !supportsScopeCapabilities(capabilities, scope) || !supportsScopeCapabilities(ingress.capabilities, scope) {
			continue
		}
		for _, transport := range scope.transports {
			if !hasGenerationTransport(ingress, transport) {
				continue
			}
			scopeContext := context.WithValue(ctx, requestScopeVerificationKey{}, scope)
			scopeContext = context.WithValue(scopeContext, combinationTransportKey{}, transport)
			reports = append(reports, verifyBindingProfiles(scopeContext, ingress, upstream, capabilities, policies...)...)
		}
	}
	return reports
}

func verifyBindingProfiles(ctx context.Context, ingress, upstream *Compiled, capabilities CapabilitySet, policies ...*CompiledConversion) []CombinationReport {
	full := VerifyBindingCombination(ctx, ingress, upstream, capabilities, policies...)
	reports := []CombinationReport{full}
	if full.Passed || !canProfileHTTP(ingress) || !canProfileHTTP(upstream) {
		return reports
	}
	base := CapabilitySet{}
	for _, capability := range []Capability{TextCapability, UsageCapability} {
		if capabilities[capability] && ingress.capabilities[capability] && upstream.capabilities[capability] {
			base[capability] = true
		}
	}
	if scope, hasScope := ctx.Value(requestScopeVerificationKey{}).(compiledVerificationScope); hasScope {
		for _, capability := range scope.capabilities {
			base[capability] = true
		}
	}
	verify := func(contract CapabilitySet) CombinationReport {
		report := VerifyBindingCombination(ctx, ingress, upstream, contract, policies...)
		if !report.Passed && contract[ReasoningCapability] {
			limited := VerifyBindingCombination(context.WithValue(ctx, visibleReasoningVerificationKey{}, true), ingress, upstream, contract, policies...)
			if limited.Passed {
				report = limited
			}
		}
		report.BindingHash, report.IsRestricted = full.BindingHash, true
		return report
	}
	baseline := verify(base)
	if !baseline.Passed {
		return reports
	}
	profiles := []CombinationReport{baseline}
	combined := copyCapabilities(base)
	seen := map[string]bool{CapabilityContractHash(base): true}
	for _, check := range full.Checks {
		contract := copyCapabilities(base)
		isShared := true
		for _, capability := range check.Capabilities {
			if !capabilities[capability] || !ingress.capabilities[capability] || !upstream.capabilities[capability] || (capability == NativeExtensionsCapability && !hasSameWire(ingress, upstream)) {
				isShared = false
				break
			}
			contract[capability] = true
		}
		hash := CapabilityContractHash(contract)
		if !isShared || seen[hash] {
			continue
		}
		seen[hash] = true
		report := verify(contract)
		if report.Passed {
			profiles = append(profiles, report)
			for capability := range contract {
				combined[capability] = true
			}
		}
	}
	if len(profiles) == 1 {
		return append(reports, baseline)
	}
	if len(profiles) == 2 {
		return append(reports, profiles[1])
	}
	union := verify(combined)
	if union.Passed {
		return append(reports, union)
	}
	// Passing separate capabilities does not establish that their interactions
	// are supported. Keep the failed union and the narrower independent proofs.
	reports = append(reports, union)
	return append(reports, profiles...)
}

func hasJSONGeneration(compiled *Compiled) bool {
	for _, operation := range compiled.operations {
		if operation.Kind == "generate" && operation.Transport == HTTPJSON {
			return true
		}
	}
	return false
}

func canProfileHTTP(compiled *Compiled) bool {
	hasGeneration := false
	for _, operation := range compiled.operations {
		if operation.Kind == "models" || operation.Kind == "count_tokens" {
			continue
		}
		if operation.Kind != "generate" || operation.Transport == WebSocket {
			return false
		}
		hasGeneration = true
	}
	return hasGeneration
}

func copyCapabilities(source CapabilitySet) CapabilitySet {
	copy := make(CapabilitySet, len(source))
	for capability, supported := range source {
		copy[capability] = supported
	}
	return copy
}

// --- verification_reasoning_profile.go ---

type visibleReasoningVerificationKey struct{}

// CheckCombinationRequest applies value-dependent proof boundaries in addition
// to the full model capability and provenance checks. It does not project data.
func CheckCombinationRequest(request *Request, report CombinationReport, target Identity) []ConversionIssue {
	if request == nil {
		return nil
	}
	return checkCombinationContent(slices.Values(request.Content), report, target)
}

func checkCombinationContent(content iter.Seq[Node], report CombinationReport, target Identity) []ConversionIssue {
	if !report.VisibleReasoningOnly {
		return nil
	}
	path := nonVisibleReasoningRegionPath(content, "/content")
	if path == "" {
		return nil
	}
	return []ConversionIssue{{Code: UnsupportedCapability, Severity: SeverityError, Protocol: target, Direction: EncodeRequest,
		Stage: "binding", Path: path, Capability: ReasoningCapability,
		Reason: "verified profile supports visible thinking only; summary or multipart reasoning requires independent conversion evidence"}}
}

func nonVisibleReasoningPath(nodes []Node, base string) string {
	return nonVisibleReasoningRegionPath(slices.Values(nodes), base)
}

func nonVisibleReasoningRegionPath(nodes iter.Seq[Node], base string) string {
	index := 0
	for node := range nodes {
		at := fmt.Sprintf("%s/%d", base, index)
		index++
		n := CanonicalReasoning(node)
		if n.Kind == ReasoningNode && (n.ReasoningForm != "" || len(n.Children) != 0 || n.ReasoningContent != nil) {
			return at + "/reasoningForm"
		}
		if path := nonVisibleReasoningPath(n.Children, at+"/children"); path != "" {
			return path
		}
	}
	return ""
}

func hasOnlyVisibleReasoning(value any) bool {
	switch v := value.(type) {
	case *Request:
		return nonVisibleReasoningPath(v.Content, "/content") == ""
	case *Response:
		return nonVisibleReasoningPath(v.Content, "/content") == ""
	case []Event:
		for _, event := range v {
			if event.Request != nil && !hasOnlyVisibleReasoning(event.Request) {
				return false
			}
			if event.Response != nil && !hasOnlyVisibleReasoning(event.Response) {
				return false
			}
			if event.Item != nil {
				n := *event.Item
				// An empty start has not yet chosen summary or visible content.
				if event.Type == ItemStarted && n.Kind == ReasoningNode && len(n.Children) == 0 && len(n.ReasoningContent) == 0 && n.Payload.IsZero() {
					continue
				}
				if nonVisibleReasoningPath([]Node{n}, "/item") != "" {
					return false
				}
			}
		}
	}
	return true
}

// --- verification_roundtrip.go ---

func verifyRoundTrip(ctx context.Context, compiled *Compiled, sample Sample, result verificationResult) error {
	options := newVerificationContext(sample.Scope, sample.Context).WithDocumentInstructions()
	defer options.State.Release()
	var semantic any
	var wire Value
	var err error
	switch sample.Direction {
	case DecodeRequest:
		if !compiled.Supports(EncodeRequest) {
			return nil
		}
		wire, err = compiled.EncodeRequestValue(ctx, result.semantic.(*Request), options)
		if err != nil {
			return err
		}
		semantic, err = decodeVerificationRequest(ctx, compiled, wire, options)
		if err != nil {
			return err
		}
	case EncodeRequest:
		if !compiled.Supports(DecodeRequest) {
			return nil
		}
		semantic, err = decodeVerificationRequest(ctx, compiled, result.output, options)
		if err != nil {
			return err
		}
	case DecodeResponse:
		if !compiled.Supports(EncodeResponse) {
			return nil
		}
		wire, err = compiled.EncodeResponseValue(ctx, result.semantic.(*Response), options)
		if err != nil {
			return err
		}
		semantic, err = compiled.DecodeResponseValue(ctx, wire, options)
		if err != nil {
			return err
		}
	case EncodeResponse:
		if !compiled.Supports(DecodeResponse) {
			return nil
		}
		semantic, err = compiled.DecodeResponseValue(ctx, result.output, options)
		if err != nil {
			return err
		}
	case DecodeEvent, EncodeEvent, DecodeClientEvent, EncodeUpstreamEvent:
		return verifyEventRoundTrip(ctx, compiled, sample, result)
	}
	if !wire.IsZero() && compiled.native.Preserve && !equalValues(sample.Input, wire) {
		return IssuesError([]ConversionIssue{verificationIssue(compiled, sample.Direction, "/native"+differencePath(sample.Input, wire), VerificationMismatch, "same-wire roundtrip changed native fields", sample.ID)})
	}
	return compareRoundTrip(compiled, sample, result.semantic, semantic)
}

const nativeProbeField = "__elysia_native_verification__"

func verifyNativeExtension(ctx context.Context, compiled *Compiled, sample Sample) error {
	if sample.Direction == EncodeRequest || sample.Direction == EncodeResponse {
		result, err := executeVerificationSample(ctx, compiled, sample)
		if err != nil {
			return err
		}
		sample.Input = result.output
		if sample.Direction == EncodeRequest {
			sample.Direction = DecodeRequest
		} else {
			sample.Direction = DecodeResponse
		}
	}
	input, err := sample.Input.ReadObject()
	if err != nil {
		return err
	}
	probe, err := ParseValue([]byte(`{"null":null,"false":false,"zero":0,"long":900719925474099312345,"array":[{},[],null,false]}`))
	if err != nil {
		return err
	}
	if _, exists := input[nativeProbeField]; exists {
		return IssuesError([]ConversionIssue{verificationIssue(compiled, sample.Direction, "/native", InvalidInput, "fixture collides with the engine's native extension probe field", sample.ID)})
	}
	input[nativeProbeField] = probe
	sample.Input, err = EncodeValue(input)
	if err != nil {
		return err
	}
	result, err := executeVerificationSample(ctx, compiled, sample)
	if err != nil {
		return err
	}
	var native *Native
	switch semantic := result.semantic.(type) {
	case *Request:
		native = semantic.Native
	case *Response:
		native = semantic.Native
	}
	if native == nil || !equalValues(native.Value, sample.Input) {
		return IssuesError([]ConversionIssue{verificationIssue(compiled, sample.Direction, "/native", VerificationMismatch, "native extension was not preserved by the decoder", sample.ID)})
	}
	return verifyRoundTrip(ctx, compiled, sample, result)
}

func verifyEventRoundTrip(ctx context.Context, compiled *Compiled, sample Sample, result verificationResult) error {
	if !compiled.Supports(eventDecoder(sample.Direction)) || !compiled.Supports(eventEncoder(sample.Direction)) {
		return nil
	}
	options := newVerificationContext(sample.Scope, sample.Context)
	defer options.State.Release()
	var frames []Value
	if isEventDecoder(sample.Direction) {
		var validation *WireStreamValidation
		if sample.Sequence {
			var err error
			validation, err = compiled.newWireStreamValidation(eventEncoder(sample.Direction), options.Scope)
			if err != nil {
				return err
			}
			defer validation.Release()
			options = options.WithOutputStream(validation)
		}
		consume := func(batch []Value) error {
			if validation != nil {
				for _, frame := range batch {
					if err := validation.Consume(ctx, frame); err != nil {
						return err
					}
				}
				if len(batch) != 0 && eventEncoder(sample.Direction) == EncodeEvent {
					if err := validation.CommitDelivery(); err != nil {
						return err
					}
				}
			}
			frames = append(frames, batch...)
			return nil
		}
		for _, frame := range result.frames {
			encoded, err := compiled.encodeFrame(ctx, eventEncoder(sample.Direction), frame, options)
			if err != nil {
				return err
			}
			if err := consume(encoded); err != nil {
				return err
			}
		}
		if sample.Sequence {
			tail, err := compiled.finishPackageEvents(ctx, eventEncoder(sample.Direction), options)
			if err != nil {
				return err
			}
			if err := consume(tail); err != nil {
				return err
			}
			if err := validation.Finish(); err != nil {
				return err
			}
		}
		if compiled.native.Preserve {
			var preserved Value
			if sample.Sequence {
				var err error
				preserved, err = EncodeValue(frames)
				if err != nil {
					return err
				}
			} else if len(frames) == 1 {
				preserved = frames[0]
			}
			if !equalValues(sample.Input, preserved) {
				return IssuesError([]ConversionIssue{verificationIssue(compiled, sample.Direction, "/native", VerificationMismatch, "same-wire event roundtrip changed frame values or count", sample.ID)})
			}
		}
	} else if sample.Sequence || compiled.mappings[sample.Direction].frameBatch {
		var err error
		frames, err = readArray(result.output)
		if err != nil {
			return err
		}
	} else {
		frames = []Value{result.output}
	}
	events := []Event{}
	for _, frame := range frames {
		decoded, err := decodeVerificationFrame(ctx, compiled, eventDecoder(sample.Direction), frame, options, nil)
		if err != nil {
			return err
		}
		events = append(events, decoded.Events...)
	}
	if sample.Sequence {
		if err := compiled.finishInputEvents(ctx, eventDecoder(sample.Direction), options); err != nil {
			return err
		}
	}
	if compiled.native.Preserve && isEventDecoder(sample.Direction) {
		return compareRoundTrip(compiled, sample, result.semantic, events)
	}
	return compareEventSequence(compiled, sample, result.semantic.([]Event), events)
}

func compareRoundTrip(compiled *Compiled, sample Sample, expected, actual any) error {
	before, err := comparableSemantic(expected)
	if err != nil {
		return err
	}
	after, err := comparableSemantic(actual)
	if err != nil {
		return err
	}
	if equalValues(before, after) {
		return nil
	}
	issue := verificationIssue(compiled, sample.Direction, "/roundtrip"+differencePath(before, after), VerificationMismatch, "roundtrip lost or changed semantic content", sample.ID)
	return IssuesError([]ConversionIssue{issue})
}

// CanActivate requires a current, passing offline report. Online evidence is
// deliberately unable to satisfy the offline activation prerequisite.
func CanActivate(compiled *Compiled, report VerificationReport) []ConversionIssue {
	if report.Kind == OfflineVerification && report.Passed && len(report.Checks) > 0 && IssuesError(report.Issues) == nil && report.IsCurrent(compiled.hash, CompilerVersion, compiled.samplesHash) {
		return nil
	}
	issues := []ConversionIssue{verificationIssue(compiled, "", "/verification", VerificationRequired, "activation requires passing offline evidence bound to this definition, compiler and sample set", "")}
	if report.IsCurrent(compiled.hash, CompilerVersion, compiled.samplesHash) {
		issues = append(issues, report.Issues...)
	}
	return issues
}

// --- verification_samples.go ---

type combinationSampleScopeKey struct{}

type combinationSampleScope struct {
	first, second               *Compiled
	firstSamples, secondSamples func() []Sample
}

func newCombinationSampleScope(first, second *Compiled) combinationSampleScope {
	return combinationSampleScope{first, second, sync.OnceValue(first.verificationSamples), sync.OnceValue(second.verificationSamples)}
}

func (scope combinationSampleScope) samples(compiled *Compiled) []Sample {
	switch compiled {
	case scope.first:
		return scope.firstSamples()
	case scope.second:
		return scope.secondSamples()
	default:
		return compiled.verificationSamples()
	}
}

func sampleScopeFromContext(ctx context.Context, first, second *Compiled) combinationSampleScope {
	if scope, ok := ctx.Value(combinationSampleScopeKey{}).(combinationSampleScope); ok {
		return scope
	}
	return newCombinationSampleScope(first, second)
}

// Compilation already validates the immutable definition. Borrow its selected
// fixture bytes only during decoding; returned maps, slices and Values are owned.
func readVerificationSamples[T any](compiled *Compiled, set verificationSampleSet) []T {
	if compiled.definition == nil {
		return nil
	}
	value := compiled.definition.samples[set]
	var samples []T
	if !value.IsZero() {
		_ = value.Decode(&samples)
	}
	return samples
}

func (compiled *Compiled) verificationSamples() []Sample {
	return readVerificationSamples[Sample](compiled, ordinarySamples)
}

func (compiled *Compiled) verificationModelSamples() []ModelSample {
	return readVerificationSamples[ModelSample](compiled, modelSamples)
}

func (compiled *Compiled) verificationTaskSamples() []TaskSample {
	return readVerificationSamples[TaskSample](compiled, taskSamples)
}

func (compiled *Compiled) verificationAgentSamples() []AgentSample {
	return readVerificationSamples[AgentSample](compiled, agentSamples)
}

func (compiled *Compiled) verificationSessionSamples() []SessionSample {
	return readVerificationSamples[SessionSample](compiled, sessionSamples)
}

func (compiled *Compiled) verificationTokenCountSamples() []Sample {
	return readVerificationSamples[Sample](compiled, tokenCountSamples)
}

func (compiled *Compiled) sessionSamplesPath() string {
	return "/mapping/sessionSamples"
}

// --- verification_scope.go ---

type ProtocolVerificationScope struct {
	ID           string               `json:"id"`
	Direction    Direction            `json:"direction"`
	Capabilities []Capability         `json:"capabilities"`
	Transports   []Transport          `json:"transports"`
	Checks       []ProtocolScopeCheck `json:"checks"`
}

// ProtocolScopeCheck excludes a request when its read-only node predicate is true.
type ProtocolScopeCheck struct {
	ID     string     `json:"id"`
	Scope  string     `json:"scope"`
	Path   string     `json:"path"`
	When   Expression `json:"when"`
	Reason string     `json:"reason"`
}

// VerificationScopeIdentity binds a report to its target-owned request boundary.
type VerificationScopeIdentity struct {
	ID            string    `json:"id"`
	Hash          string    `json:"hash"`
	OwnerRevision string    `json:"ownerRevision"`
	Boundary      Direction `json:"boundary"`
}

type compiledVerificationScope struct {
	id           string
	hash         string
	capabilities []Capability
	transports   []Transport
	checks       []compiledScopeCheck
}

type compiledScopeCheck struct {
	path, reason string
	when         runtimeExpression
}

type requestScopeVerificationKey struct{}

type requestScopeMismatch struct {
	identity VerificationScopeIdentity
	path     string
	reason   string
}

func (mismatch *requestScopeMismatch) Error() string {
	return fmt.Sprintf("request is outside verified scope %q at %s: %s", mismatch.identity.ID, mismatch.path, mismatch.reason)
}

func (compiled *Compiled) compileVerificationScopes(declarations []ProtocolVerificationScope, expressions *expressionCompiler) error {
	seen := make(map[string]bool, len(declarations))
	for index, declaration := range declarations {
		path := fmt.Sprintf("/mapping/verificationScopes/%d", index)
		if !definitionIdentifier.MatchString(declaration.ID) || seen[declaration.ID] {
			return fmt.Errorf("%s/id: requires a unique scope identifier", path)
		}
		seen[declaration.ID] = true
		if declaration.Direction != EncodeRequest || !compiled.Supports(EncodeRequest) || !canProfileHTTP(compiled) {
			return fmt.Errorf("%s/direction: scopes require an HTTP generation encode_request mapping", path)
		}
		if len(declaration.Capabilities) == 0 || len(declaration.Transports) == 0 || len(declaration.Checks) == 0 {
			return fmt.Errorf("%s: capabilities, transports and checks must be nonempty", path)
		}
		if len(declaration.Checks) > compiled.limits.Nodes || len(declarations) > compiled.limits.Nodes {
			return fmt.Errorf("%s: verification scope exceeds node limit", path)
		}
		for index, capability := range declaration.Capabilities {
			if !compiled.capabilities[capability] || slices.Contains(declaration.Capabilities[:index], capability) {
				return fmt.Errorf("%s/capabilities: requires unique declared capabilities", path)
			}
		}
		for index, transport := range declaration.Transports {
			if transport != HTTPJSON && transport != SSE && transport != NDJSON || slices.Contains(declaration.Transports[:index], transport) || !hasGenerationTransport(compiled, transport) {
				return fmt.Errorf("%s/transports: requires unique generation transports", path)
			}
		}
		scope, err := compileVerificationScope(declaration, expressions, path)
		if err != nil {
			return err
		}
		compiled.packagePlan.verificationScopes = append(compiled.packagePlan.verificationScopes, scope)
	}
	return nil
}

func hasGenerationTransport(compiled *Compiled, transport Transport) bool {
	for _, operation := range compiled.operations {
		if operation.Kind == "generate" && operation.Transport == transport {
			return true
		}
	}
	return false
}

func compileVerificationScope(declaration ProtocolVerificationScope, expressions *expressionCompiler, path string) (compiledVerificationScope, error) {
	scope := compiledVerificationScope{id: declaration.ID, capabilities: slices.Clone(declaration.Capabilities), transports: slices.Clone(declaration.Transports)}
	parentReferences := expressions.mappingReferences
	references := map[string]Expression{}
	expressions.mappingReferences = references
	defer func() { expressions.mappingReferences = parentReferences }()
	seen := make(map[string]bool, len(declaration.Checks))
	for index, check := range declaration.Checks {
		at := fmt.Sprintf("%s/checks/%d", path, index)
		if !definitionIdentifier.MatchString(check.ID) || seen[check.ID] || check.Scope != nodeScope || strings.TrimSpace(check.Reason) == "" {
			return scope, fmt.Errorf("%s: requires a unique check id, node scope and reason", at)
		}
		seen[check.ID] = true
		if _, err := parsePointer(check.Path); err != nil {
			return scope, fmt.Errorf("%s/path: %w", at, err)
		}
		plan, err := expressions.compilePlan(check.When, at+"/when", expressionScope{coreInput: reflect.TypeFor[Node]()}, 1)
		if err != nil {
			return scope, err
		}
		if !isAssignable(plan.expression.result, BooleanType) {
			return scope, fmt.Errorf("%s/when: scope condition must produce a boolean", at)
		}
		if err := checkScopeExpression(plan.expression, map[*compiledExpression]bool{}); err != nil {
			return scope, err
		}
		program, err := expressions.compileRuntimeExpression(plan)
		if err != nil {
			return scope, err
		}
		scope.checks = append(scope.checks, compiledScopeCheck{check.Path, check.Reason, program})
	}
	identity, err := EncodeValue(struct {
		CoreVersion int                       `json:"coreVersion"`
		Scope       ProtocolVerificationScope `json:"scope"`
		Expressions map[string]Expression     `json:"expressions"`
	}{ProtocolCoreVersion, declaration, references})
	if err != nil {
		return scope, err
	}
	scope.hash = hashValue(identity)
	return scope, nil
}

// Scope predicates cannot inspect provenance or change input scope. An ancestor
// read would expose hidden owners too, so reads select explicit semantic fields.
func checkScopeExpression(expression *compiledExpression, seen map[*compiledExpression]bool) error {
	if expression == nil || seen[expression] {
		return nil
	}
	seen[expression] = true
	switch expression.op {
	case "read":
		if (expression.from != "input" && expression.from != "root") || len(expression.pointer) == 0 || !slices.Contains([]string{"kind", "role", "payload", "status", "reasoningForm"}, expression.pointer[0]) {
			return fmt.Errorf("%s: scope reads require explicit neutral node fields", expression.path)
		}
	case "literal", "if", "choose", "enum", "exists", "present", "type", "is_integer", "is_integral", "not", "equal", "equal_text", "all", "any", "length", "has_prefix", "contains", "has_control", "matches_charset":
	default:
		return fmt.Errorf("%s: operation %q is not a read-only scope predicate", expression.path, expression.op)
	}
	for _, child := range []*compiledExpression{expression.source, expression.body, expression.when, expression.then, expression.otherwise} {
		if err := checkScopeExpression(child, seen); err != nil {
			return err
		}
	}
	for _, child := range expression.items {
		if err := checkScopeExpression(child, seen); err != nil {
			return err
		}
	}
	for _, name := range sortedKeys(expression.cases) {
		if err := checkScopeExpression(expression.cases[name], seen); err != nil {
			return err
		}
	}
	return nil
}

func (compiled *Compiled) scopeIdentity(scope compiledVerificationScope) VerificationScopeIdentity {
	return VerificationScopeIdentity{ID: scope.id, Hash: scope.hash, OwnerRevision: compiled.hash, Boundary: EncodeRequest}
}

func (compiled *Compiled) checkVerificationScope(ctx context.Context, request *Request, scope compiledVerificationScope) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	inputLimits, _, workLimits := compiled.mappingLimits(ctx, EncodeRequest)
	if err := checkSemanticValue(request, inputLimits); err != nil {
		return err
	}
	return compiled.checkVerificationContent(ctx, request, scope, workLimits)
}

func (compiled *Compiled) checkVerificationContent(ctx context.Context, request *Request, scope compiledVerificationScope, workLimits Limits) error {
	state := evaluation{ctx: ctx, valueReader: &valueReader{}, budget: &evaluationBudget{limits: workLimits, stepLimit: compiled.limits.Nodes}}
	return compiled.checkVerificationOwnerNodes(state, request, scope)
}

func (compiled *Compiled) checkVerificationOwnerNodes(state evaluation, request *Request, scope compiledVerificationScope) error {
	state.observeDocument(state.ctx, EncodeRequest)
	check := func(node *Node, path string) error {
		read := func(pointer []string) (JSONOutput, error) { return readCoreNode(*node, pointer, nil) }
		local := state
		local.inputReader, local.rootReader = read, read
		for _, check := range scope.checks {
			condition, err := check.when.evaluate(local)
			if err != nil {
				return err
			}
			isOutside, err := readBoolean(condition)
			if err != nil {
				return fmt.Errorf("scope %q condition must produce a boolean: %w", scope.id, err)
			}
			if isOutside {
				return &requestScopeMismatch{compiled.scopeIdentity(scope), path + check.path, check.reason}
			}
		}
		return nil
	}
	return visitControlNodes(state, request, check)
}

// CheckRequestScope checks the complete prepared request against pinned evidence.
// Evaluation failures remain errors; they never mean that a fixture was excluded.
func (compiled *Compiled) CheckRequestScope(ctx context.Context, request *Request, identity *VerificationScopeIdentity, transport Transport) error {
	return compiled.checkRequestScope(ctx, identity, transport, func(scope compiledVerificationScope) error {
		return compiled.checkVerificationScope(ctx, request, scope)
	})
}

func (compiled *Compiled) checkRequestScope(ctx context.Context, identity *VerificationScopeIdentity, transport Transport, check func(compiledVerificationScope) error) error {
	if identity == nil {
		return nil
	}
	for _, scope := range compiled.packagePlan.verificationScopes {
		if compiled.scopeIdentity(scope) != *identity || !slices.Contains(scope.transports, transport) {
			continue
		}
		err := check(scope)
		var outside *requestScopeMismatch
		if errors.As(err, &outside) {
			return &ConversionError{Issues: []ConversionIssue{{Code: UnsupportedCapability, Severity: SeverityError, Protocol: compiled.identity, Direction: EncodeRequest, Stage: "binding", Path: outside.path, Reason: outside.Error()}}}
		}
		return err
	}
	return &ConversionError{Issues: []ConversionIssue{{Code: VerificationRequired, Severity: SeverityError, Protocol: compiled.identity, Direction: EncodeRequest, Stage: "binding", Path: "/binding/combinations", Reason: "request scope evidence does not match the pinned target revision and transport"}}}
}

func supportsScopeCapabilities(capabilities CapabilitySet, scope compiledVerificationScope) bool {
	return !slices.ContainsFunc(scope.capabilities, func(capability Capability) bool { return !capabilities[capability] })
}

// HasRequestScopeEvidence requires the original full report and every applicable
// range's replay. Failed reports are current evidence, not permission.
func (compiled *Compiled) HasRequestScopeEvidence(ingress *Compiled, capabilities CapabilitySet, reports []CombinationReport) bool {
	contractHash := CapabilityContractHash(capabilities)
	isCurrent := func(report CombinationReport) bool {
		return report.SourceHash == ingress.hash && report.TargetHash == compiled.hash && report.CompilerVersion == CompilerVersion && report.SourceSamplesHash == ingress.samplesHash && report.TargetSamplesHash == compiled.samplesHash && report.BindingHash == contractHash && report.Kind == OfflineVerification
	}
	if !slices.ContainsFunc(reports, func(report CombinationReport) bool {
		return isCurrent(report) && report.RequestScope == nil && !report.IsRestricted && !report.VisibleReasoningOnly && report.Transport == "" && CapabilityContractHash(report.Capabilities) == contractHash
	}) {
		return false
	}
	for _, scope := range compiled.packagePlan.verificationScopes {
		if !supportsScopeCapabilities(capabilities, scope) || !supportsScopeCapabilities(ingress.capabilities, scope) {
			continue
		}
		identity := compiled.scopeIdentity(scope)
		for _, transport := range scope.transports {
			if !hasGenerationTransport(ingress, transport) {
				continue
			}
			if !slices.ContainsFunc(reports, func(report CombinationReport) bool {
				return isCurrent(report) && report.RequestScope != nil && *report.RequestScope == identity && report.Transport == transport
			}) {
				return false
			}
		}
	}
	return true
}

// --- verification_session.go ---

type sessionEvidence struct {
	source   *Compiled
	checks   []VerificationCheck
	coverage map[Direction]CapabilitySet
	events   []Event
	trace    []sessionTraceFrame
}

type sessionTraceFrame struct {
	direction    Direction
	frame        *EventFrame
	wire         []Value
	expectedWire []Value
}

func executeSessionSample(ctx context.Context, compiled *Compiled, sample SessionSample) (sessionEvidence, error) {
	result := sessionEvidence{source: compiled, coverage: map[Direction]CapabilitySet{}}
	options := newVerificationContext(sample.Scope, sample.Context)
	defer options.State.Release()
	operation := compiled.operations[sample.Operation]
	replay, err := NewSessionReplay(sessionLaneTarget(compiled, ClientEvent, options), sessionLaneTarget(compiled, UpstreamEvent, options), compiled.limits, SessionPolicy{Model: sample.Model, CanGenerateAutomatically: operation.Session.CanGenerateAutomatically})
	if err != nil {
		return result, err
	}
	defer replay.Release()

	if err := NewStreamBudget(compiled.limits).Bind(options.State, replay); err != nil {
		return result, err
	}

	buffered := 0
	for index, step := range sample.Steps {
		fixture := Sample{ID: fmt.Sprintf("%s/steps/%d", sample.ID, index), Direction: step.Direction, Input: step.Input, Expected: step.Expected, Context: sample.Context, Scope: sample.Scope}
		value, err := executeEventFixtureWithState(ctx, compiled, fixture, options)
		if err != nil {
			return result, err
		}
		expected, err := comparableExpected(compiled, fixture)
		if err != nil {
			return result, err
		}
		if !equalValues(expected, value.output) {
			return result, IssuesError([]ConversionIssue{verificationIssue(compiled, step.Direction, fmt.Sprintf("%s/%s/steps/%d/expected", compiled.sessionSamplesPath(), sample.ID, index)+differencePath(expected, value.output), VerificationMismatch, "session step differs from its expected output", fixture.ID)})
		}
		if err := verifyEventRoundTrip(ctx, compiled, fixture, value); err != nil {
			return result, err
		}
		events := value.semantic.([]Event)
		for _, event := range events {
			if _, err := replay.Consume(eventOrigin(step.Direction), event); err != nil {
				return result, err
			}
		}
		frames := value.frames
		if len(frames) == 0 {
			frames = []*EventFrame{{Events: events}}
		}
		wires := []Value{step.Input}
		var expectedWire []Value
		if !isEventDecoder(step.Direction) {
			wires = []Value{value.output}
			expectedWire = []Value{step.Expected}
			if compiled.mappings[step.Direction].frameBatch {
				wires, err = readArray(value.output)
				if err != nil {
					return result, err
				}
				expectedWire, err = readArray(step.Expected)
				if err != nil {
					return result, err
				}
			}
		}
		for _, frame := range frames {
			result.trace = append(result.trace, sessionTraceFrame{direction: step.Direction, frame: frame, wire: wires, expectedWire: expectedWire})
		}
		encoded, err := EncodeValue(events)
		if err != nil {
			return result, err
		}
		buffered += len(encoded.raw) + len(value.output.raw)
		if buffered > compiled.limits.BufferBytes {
			return result, streamIssue(LimitExceeded, compiled.sessionSamplesPath(), "session replay exceeds its aggregate buffer limit")
		}
		result.events = append(result.events, events...)
		if result.coverage[step.Direction] == nil {
			result.coverage[step.Direction] = CapabilitySet{}
		}
		check := VerificationCheck{SampleID: fixture.ID, Direction: step.Direction, Passed: true}
		observed := observeCapabilities(events).observed
		for _, capability := range CapabilityCatalog() {
			if observed[capability] {
				result.coverage[step.Direction][capability] = true
				check.Capabilities = append(check.Capabilities, capability)
			}
		}
		result.checks = append(result.checks, check)
	}
	return result, errors.Join(replay.Finish(), compiled.finishInputEvents(ctx, DecodeClientEvent, options), compiled.finishInputEvents(ctx, DecodeEvent, options))
}

func eventOrigin(direction Direction) EventOrigin {
	if direction == DecodeClientEvent || direction == EncodeUpstreamEvent {
		return ClientEvent
	}
	return UpstreamEvent
}

func sessionLaneTarget(compiled *Compiled, origin EventOrigin, options EvaluationContext) Target {
	directions := []Direction{DecodeEvent, EncodeEvent}
	if origin == ClientEvent {
		directions = []Direction{DecodeClientEvent, EncodeUpstreamEvent}
	}
	target := compiled.target(directions[1], options)
	target.Capabilities = CapabilitySet{}
	for _, direction := range directions {
		for capability, supported := range compiled.Capabilities(direction) {
			target.Capabilities[capability] = target.Capabilities[capability] || supported
		}
	}
	return target
}

func verifySessionSamples(ctx context.Context, compiled *Compiled, report *VerificationReport, coverage map[Direction]CapabilitySet, hasSample, hasSequence map[Direction]bool, hasLifecycle map[Direction]map[Capability]bool) {
	hasOperation := map[string]bool{}
	for index, sample := range compiled.verificationSessionSamples() {
		evidence, err := executeSessionSample(ctx, compiled, sample)
		path := fmt.Sprintf("%s/%d", compiled.sessionSamplesPath(), index)
		check := VerificationCheck{SampleID: sample.ID, Passed: err == nil}
		if sample.ExpectedIssue != "" {
			check.Passed = hasIssueCode(err, sample.ExpectedIssue)
			report.Checks = append(report.Checks, check)
			if !check.Passed {
				report.Issues = append(report.Issues, verificationIssue(compiled, "", path, VerificationMismatch, "session sample did not produce its expected diagnostic", sample.ID))
			}
			continue
		}
		if err != nil {
			report.Checks = append(report.Checks, check)
			report.Issues = append(report.Issues, sampleIssues(compiled, Sample{ID: sample.ID}, path, err)...)
			continue
		}
		report.Checks = append(report.Checks, evidence.checks...)
		hasOperation[sample.Operation] = true
		lifecycle := observeSessionLifecycle(evidence.events)
		for direction, observed := range evidence.coverage {
			hasSample[direction], hasSequence[direction] = true, true
			for capability, supported := range observed {
				coverage[direction][capability] = coverage[direction][capability] || supported
			}
			for capability, supported := range lifecycle {
				hasLifecycle[direction][capability] = hasLifecycle[direction][capability] || supported
			}
		}
	}
	for name, operation := range compiled.operations {
		if operation.Transport == WebSocket && !hasOperation[name] {
			report.Issues = append(report.Issues, verificationIssue(compiled, "", "/operations/"+name, IncompleteCoverage, "session operation requires a passing interleaved session sample", ""))
		}
	}
}

func observeSessionLifecycle(events []Event) CapabilitySet {
	definitions := map[string]ToolKind{}
	calls := map[string]InputKind{}
	covered := CapabilitySet{}
	for _, event := range events {
		if event.Request != nil {
			for _, tool := range event.Request.Tools {
				definitions[tool.Name.raw] = tool.Kind
			}
		}
		if event.Item == nil {
			continue
		}
		item := event.Item
		if item.Kind == ToolCallNode && item.Input != nil {
			kind := definitions[item.Name.raw]
			if (kind == FunctionTool && item.Input.Kind == JSONInput) || (kind == FreeTextTool && item.Input.Kind == TextInput) {
				calls[item.CallID.raw] = item.Input.Kind
			}
		}
		if event.Type == ToolResultSubmitted {
			switch calls[item.CallID.raw] {
			case JSONInput:
				covered[FunctionToolsCapability] = true
			case TextInput:
				covered[FreeTextToolsCapability] = true
			}
		}
	}
	return covered
}

// --- verification_session_combination.go ---

func sessionOperations(compiled *Compiled) map[string]Operation {
	operations := map[string]Operation{}
	for name, operation := range compiled.operations {
		if operation.Transport == WebSocket {
			operations[name] = operation
		}
	}
	return operations
}

type sessionCombinationFixture struct {
	sample   SessionSample
	evidence sessionEvidence
}

func verifySessionCombination(ctx context.Context, ingress, upstream *Compiled, report *CombinationReport) bool {
	clients, servers := sessionOperations(ingress), sessionOperations(upstream)
	if len(clients) == 0 || len(servers) == 0 {
		return false
	}
	for _, entry := range []struct {
		compiled   *Compiled
		directions []Direction
	}{{ingress, []Direction{DecodeClientEvent, EncodeEvent}}, {upstream, []Direction{EncodeUpstreamEvent, DecodeEvent}}} {
		for _, direction := range entry.directions {
			if !entry.compiled.Supports(direction) {
				report.Issues = append(report.Issues, verificationIssue(entry.compiled, direction, "/combination/session", UnsupportedCapability, "session combination requires this direction", ""))
				return false
			}
		}
	}
	hasEvidence := false
	for _, clientName := range sortedKeys(clients) {
		client := clients[clientName]
		for _, serverName := range sortedKeys(servers) {
			server := servers[serverName]
			if err := CheckSessionCompatibility(client, server); err != nil {
				report.Issues = append(report.Issues, sampleIssues(ingress, Sample{ID: clientName + "/" + serverName}, "/combination/session", err)...)
				continue
			}
			needsPeer := !ingress.Supports(EncodeUpstreamEvent) || !ingress.Supports(DecodeEvent) || !upstream.Supports(EncodeEvent) || !upstream.Supports(DecodeClientEvent)
			for _, pair := range []struct {
				source, peer             *Compiled
				operation, peerOperation string
			}{{ingress, upstream, clientName, serverName}, {upstream, ingress, serverName, clientName}} {
				hasTrace := false
				for _, sample := range pair.source.verificationSessionSamples() {
					if sample.Operation != pair.operation || sample.ExpectedIssue != "" {
						continue
					}
					evidence, err := executeSessionSample(ctx, pair.source, sample)
					if err != nil {
						report.Issues = append(report.Issues, sampleIssues(pair.source, Sample{ID: sample.ID}, "/combination/session", err)...)
						continue
					}
					if report.Capabilities != nil && exceedsCapabilities(observeCapabilities(evidence.events).observed, report.Capabilities) {
						report.Checks = append(report.Checks, VerificationCheck{SampleID: sample.ID, Skipped: true, Reason: "session trace exceeds the binding capabilities"})
						continue
					}
					var peer *sessionEvidence
					if needsPeer {
						peer, err = matchSessionPeer(ctx, sessionCombinationFixture{sample, evidence}, pair.peer, pair.peerOperation, report.Capabilities)
					}
					if err == nil {
						err = replaySessionCombination(ctx, ingress, upstream, client, server, sample, evidence, peer, report.Capabilities)
					}
					if err != nil {
						report.Issues = append(report.Issues, sampleIssues(pair.source, Sample{ID: sample.ID}, "/combination/session", err)...)
					} else {
						hasTrace = true
						hasEvidence = true
					}
					for _, direction := range sortedKeys(evidence.coverage) {
						capabilities := evidence.coverage[direction]
						check := VerificationCheck{SampleID: sample.ID, Direction: eventEncoder(direction), Passed: err == nil}
						for _, capability := range CapabilityCatalog() {
							if capabilities[capability] {
								check.Capabilities = append(check.Capabilities, capability)
							}
						}
						report.Checks = append(report.Checks, check)
					}
				}
				if !hasTrace {
					report.Issues = append(report.Issues, verificationIssue(pair.source, "", "/combination/session", IncompleteCoverage, "each session endpoint requires a passing trace through the other endpoint", pair.operation))
				}
			}
		}
	}
	return hasEvidence
}

func matchSessionPeer(ctx context.Context, fixture sessionCombinationFixture, compiled *Compiled, operation string, capabilities CapabilitySet) (*sessionEvidence, error) {
	for _, sample := range compiled.verificationSessionSamples() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if sample.Operation != operation || sample.ExpectedIssue != "" || fixture.sample.Scope != sample.Scope ||
			!equalValues(fixture.sample.Model, sample.Model) || len(fixture.sample.Steps) != len(sample.Steps) {
			continue
		}
		candidate, err := executeSessionSample(ctx, compiled, sample)
		if err != nil || len(fixture.evidence.trace) != len(candidate.trace) ||
			capabilities != nil && exceedsCapabilities(observeCapabilities(candidate.events).observed, capabilities) {
			continue
		}
		matched := true
		for index, entry := range fixture.evidence.trace {
			peer := candidate.trace[index]
			if eventOrigin(entry.direction) != eventOrigin(peer.direction) {
				matched = false
				break
			}
			left, err := comparableSemantic(entry.frame.Events)
			if err != nil {
				return nil, err
			}
			right, err := comparableSemantic(peer.frame.Events)
			if err != nil {
				return nil, err
			}
			if !equalValues(left, right) {
				matched = false
				break
			}
		}
		if matched {
			return &candidate, nil
		}
	}
	return nil, nil
}

func replaySessionCombination(ctx context.Context, ingress, upstream *Compiled, client, server Operation, sample SessionSample, evidence sessionEvidence, peer *sessionEvidence, capabilities CapabilitySet) error {
	scope := sample.Scope
	if scope.Model == "" && !sample.Model.IsZero() {
		if err := sample.Model.Decode(&scope.Model); err != nil {
			return err
		}
	}
	options := newVerificationContext(scope, sample.Context)
	defer options.State.Release()
	fixture := newVerificationContext(scope, sample.Context)
	defer fixture.State.Release()
	readback := newVerificationContext(scope, sample.Context)
	defer readback.State.Release()
	if capabilities == nil {
		capabilities = upstream.capabilities
	}
	binding := Binding{ProtocolID: upstream.identity.DefinitionID, RevisionHash: upstream.hash, Capabilities: capabilities, Transports: []Transport{WebSocket}}
	adapter, err := newCombinationView(ingress, upstream).NewSessionAdapter(ctx, ingress, upstream, client, server, binding, options, sample.Model)
	if err != nil {
		return err
	}
	defer adapter.Release()
	limits := intersectControlLimits(ingress.limits, upstream.limits)
	if err := NewStreamBudget(limits).Bind(fixture.State, readback.State); err != nil {
		return err
	}
	for index, entry := range evidence.trace {
		origin := eventOrigin(entry.direction)
		source, target, direction := upstream, ingress, EncodeEvent
		if origin == ClientEvent {
			source, target, direction = ingress, upstream, EncodeUpstreamEvent
		}
		wire := entry.wire
		if evidence.source != source {
			if peer != nil && peer.source == source {
				wire = peer.trace[index].wire
			} else if source.Supports(direction) {
				wire, err = source.encodeFrame(ctx, direction, entry.frame, fixture)
				if err != nil {
					return err
				}
			} else {
				return streamIssue(IncompleteCoverage, fmt.Sprintf("/combination/session/%s/steps/%d", sample.ID, index), "the opposite endpoint cannot render fixture input for this session lane")
			}
		}
		var decoded []Event
		var output []Value
		decode := eventDecoder(direction)
		for _, value := range wire {
			frames, err := adapter.Convert(ctx, origin, SessionFrame{Payload: value.Bytes()})
			if err != nil {
				return err
			}
			for _, frame := range frames {
				value, err := ParseValue(frame.Payload)
				if err != nil {
					return err
				}
				output = append(output, value)
				if !target.Supports(decode) {
					continue
				}
				observed, err := decodeVerificationFrame(ctx, target, decode, value, readback, nil)
				if err != nil {
					return err
				}
				decoded = append(decoded, observed.Events...)
			}
		}
		if !target.Supports(decode) {
			var expected []Value
			if evidence.source == target {
				expected = entry.expectedWire
			} else if peer != nil && peer.source == target {
				expected = peer.trace[index].expectedWire
			}
			if expected == nil {
				return streamIssue(IncompleteCoverage, fmt.Sprintf("/combination/session/%s/steps/%d", sample.ID, index), "the receiving endpoint needs a matching authored wire assertion when it cannot read back its encoder output")
			}
			if len(expected) != len(output) {
				return streamIssue(VerificationMismatch, fmt.Sprintf("/combination/session/%s/steps/%d", sample.ID, index), "translated session frame count differs from the authored expectation")
			}
			for frame := range expected {
				if !equalValues(output[frame], expected[frame]) {
					return streamIssue(VerificationMismatch, fmt.Sprintf("/combination/session/%s/steps/%d", sample.ID, index), "translated session wire differs from the authored expectation")
				}
			}
			continue
		}
		if err := compareRoundTrip(target, Sample{ID: sample.ID, Direction: direction}, entry.frame.Events, decoded); err != nil {
			return err
		}
	}
	return errors.Join(adapter.Finish(), upstream.finishInputEvents(ctx, DecodeClientEvent, readback), ingress.finishInputEvents(ctx, DecodeEvent, readback))
}

func exceedsCapabilities(observed, allowed CapabilitySet) bool {
	for capability, supported := range observed {
		if supported && !allowed[capability] {
			return true
		}
	}
	return false
}

// --- verification_stream_disposition.go ---

func projectStreamVerification(ctx context.Context, compiled *Compiled, conversion *CompiledConversion, route ConversionContext, issues []ConversionIssue, response *Response) error {
	companions := map[string]string{}
	for _, issue := range issues {
		if conversion == nil || issue.Code != ConversionDegraded || issue.Direction != EncodeEvent || issue.Protocol != compiled.identity || issue.PolicyHash != conversion.Hash {
			continue
		}
		if _, exists := conversion.streamDispositions[issue.RuleID]; !exists {
			continue
		}
		options := conversion.options[issue.RuleID].value.(streamDispositionOptions)
		if options.Disposition.ResponseRule != "" {
			companions[options.Disposition.ResponseRule] = options.ResponseRuleHash
		}
	}
	if len(companions) == 0 {
		return nil
	}
	for _, rule := range conversion.Policy.Rules {
		fingerprint, selected := companions[rule.ID]
		if !selected {
			continue
		}
		actual, err := conversionRuleFingerprint(rule)
		if err != nil {
			return err
		}
		if !rule.Enabled || actual != fingerprint || !rule.Match.matchesRoute(route) {
			return streamIssue(ConversionRejected, "/streamDisposition/responseRule", "stream comparison requires the enabled, pinned companion response rule")
		}
		if _, _, err := conversion.applyCoreControls(ctx, response, route, rule, nil); err != nil {
			return err
		}
		delete(companions, rule.ID)
	}
	if len(companions) != 0 {
		return streamIssue(ConversionRejected, "/streamDisposition/responseRule", "stream comparison companion response rule is missing")
	}
	_, err := measureSemanticValue(response, semanticLimits(compiled.limits))
	return err
}

// --- verification_task.go ---

func executeTaskSample(ctx context.Context, compiled *Compiled, sample TaskSample) (Value, error) {
	options := newVerificationContext(Scope{}, nil)
	defer options.State.Release()
	switch sample.Kind {
	case "decode":
		update, err := compiled.DecodeTaskUpdate(ctx, sample.Operation, sample.Purpose, sample.Input, options)
		if err != nil {
			return Value{}, err
		}
		return EncodeValue(update)
	case "encode":
		var receipt JobUpdate
		if err := decodeContract(sample.Input.Bytes(), &receipt); err != nil {
			return Value{}, err
		}
		return compiled.EncodeTaskReceipt(ctx, sample.Operation, sample.Purpose, receipt, options)
	case "control":
		var input struct {
			ID string `json:"id"`
		}
		if err := decodeContract(sample.Input.Bytes(), &input); err != nil {
			return Value{}, err
		}
		control, err := compiled.EncodeTaskControl(ctx, sample.Operation, sample.Purpose, input.ID, options)
		if err != nil {
			return Value{}, err
		}
		return EncodeValue(control)
	default:
		return Value{}, fmt.Errorf("invalid task sample kind")
	}
}

func verifyTaskSamples(ctx context.Context, compiled *Compiled, report *VerificationReport) bool {
	if len(compiled.taskMappings) == 0 {
		return false
	}
	options := newVerificationContext(Scope{}, nil)
	defer options.State.Release()
	coverage := map[string]map[string]bool{}
	samplePath, operationPath := "/taskSamples/", "/operations/"

	samplePath, operationPath = "/mapping/taskSamples/", "/mapping/operations/"

	for name := range compiled.taskMappings {
		coverage[name] = map[string]bool{}
	}
	for _, sample := range compiled.verificationTaskSamples() {
		output, err := executeTaskSample(ctx, compiled, sample)
		if err == nil && !equalValues(output, sample.Expected) {
			err = fmt.Errorf("task sample differs from expected output")
		}
		// Encoding a local ID/state must remain decodable. This prevents a
		// constant receipt from passing fixtures while hiding the actual job ID.
		if err == nil && sample.Kind == "encode" {
			decoded, issues := compiled.ConvertTask(ctx, sample.Operation, "decode", sample.Purpose, output, options)
			if issues != nil {
				err = issues
			} else if !equalValues(decoded, sample.Input) {
				err = fmt.Errorf("task receipt roundtrip loses identity, state or counters")
			}
		}
		check := VerificationCheck{SampleID: sample.ID, Passed: err == nil}
		if err != nil {
			report.Issues = append(report.Issues, verificationIssue(compiled, "", samplePath+sample.ID, VerificationMismatch, err.Error(), sample.ID))
		} else {
			check.Capabilities = []Capability{AsyncJobsCapability}
			key := sample.Kind + "/" + sample.Purpose
			coverage[sample.Operation][key] = true
			if sample.Kind == "decode" || sample.Kind == "encode" {
				state := output
				if sample.Kind == "encode" {
					state = sample.Input
				}
				var update JobUpdate
				if err := state.Decode(&update); err != nil {
					return false
				}
				coverage[sample.Operation][sample.Kind+"/state/"+string(update.Status)] = true
			}
		}
		report.Checks = append(report.Checks, check)
	}
	isComplete := len(coverage) > 0
	for name, covered := range coverage {
		required := []string{"decode/submit", "decode/status", "control/status", "control/result"}
		for _, state := range []TaskStatus{TaskQueued, TaskRunning, TaskCompleted, TaskFailed} {
			required = append(required, "decode/state/"+string(state))
		}
		for _, state := range []TaskStatus{TaskSubmitting, TaskUncertain, TaskQueued, TaskRunning, TaskCompleted, TaskFailed, TaskCancelled} {
			required = append(required, "encode/state/"+string(state))
		}
		if compiled.operations[name].Task.Cancel != "" {
			required = append(required, "decode/cancel", "decode/state/cancelled", "control/cancel")
		}
		for _, key := range required {
			if !covered[key] {
				isComplete = false
				report.Issues = append(report.Issues, verificationIssue(compiled, "", operationPath+name+"/task", IncompleteCoverage, "task flow lacks passing evidence for "+key, ""))
			}
		}
	}
	return isComplete
}

// --- verification_task_combination.go ---

func verifyTaskCombination(ctx context.Context, ingress, upstream *Compiled, capabilities CapabilitySet, report *CombinationReport) {
	if len(upstream.taskMappings) == 0 || (capabilities != nil && !capabilities[AsyncJobsCapability]) {
		return
	}
	proof := VerificationReport{}
	if !verifyTaskSamples(ctx, upstream, &proof) || len(proof.Issues) > 0 {
		report.Issues = append(report.Issues, proof.Issues...)
		return
	}
	options := newVerificationContext(Scope{}, nil)
	defer options.State.Release()
	for _, sample := range upstream.verificationTaskSamples() {
		if sample.Kind != "decode" {
			continue
		}
		update, err := upstream.DecodeTaskUpdate(ctx, sample.Operation, sample.Purpose, sample.Input, options)
		if err != nil {
			continue
		} // Own-flow proof already reports decoding errors.
		isPassed := true
		for name := range ingress.taskMappings {
			wire, err := ingress.EncodeTaskReceipt(ctx, name, sample.Purpose, update, options)
			if err == nil {
				var decoded JobUpdate
				decoded, err = ingress.DecodeTaskUpdate(ctx, name, sample.Purpose, wire, options)
				if err == nil {
					before, _ := EncodeValue(update)
					after, _ := EncodeValue(decoded)
					if !equalValues(before, after) {
						err = fmt.Errorf("paired task receipt loses identity, state or usage")
					}
				}
			}
			if err != nil {
				isPassed = false
				report.Issues = append(report.Issues, verificationIssue(ingress, "", "/combination/tasks", VerificationMismatch, err.Error(), sample.ID))
			}
		}
		report.Checks = append(report.Checks, VerificationCheck{SampleID: sample.ID, Passed: isPassed, Capabilities: []Capability{AsyncJobsCapability}})
	}
}
