package protocol

import (
	"compress/flate"
	"context"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/net/http/httpguts"
)

// --- package_compile.go ---

type compiledPackagePlan struct {
	verificationScopes   []compiledVerificationScope
	continuation         *compiledContinuation
	coreVersion          int
	dslVersion           int
	effects              map[Direction][]compiledSemanticEffect
	requestProjection    Value
	hasCacheProjection   bool
	hasFieldProjection   bool
	modelContracts       map[string]compiledWireContract
	modelClientContracts map[string]compiledWireContract
	tokenCounts          map[string]*compiledTokenCounting
	taskContracts        map[string]map[string]packageTaskContracts
	finalContracts       map[Direction]compiledWireContract
	modelPolicy          *compiledModelPolicy
	headerControls       *compiledHeaderControls
	conversionDefaults   []ConversionRule
	fieldObservations    map[string]compiledFieldObservation
}

type compiledSemanticEffect struct {
	id, kind, path, target, reason string
	corePointer, wirePointer       []string
	when                           *compiledOutputPlan
	whenCode                       runtimeExpression
	reasonProgram                  runtimeExpression
	layout                         *ProtocolAggregateLayout
	aggregateLayout                *compiledAggregateLayout
	valueMapping                   *ProtocolValueMapping
	valueUnmatched                 []string
	scope                          string
	regions                        ownerRegions
	severity                       Severity
	diagnostic                     *RejectDiagnostic
	defaultValue                   Value
	clearField                     func(*Request)
	conditionReferences            map[string]Expression
	constantFalse                  bool
	constantTrue                   bool
	eventGuard                     effectEventGuard
}

type effectEventGuardKind uint8

const (
	effectGuardNone effectEventGuardKind = iota
	effectGuardHasCollection
	effectGuardHasUsage
	effectGuardHasResponse
)

type effectEventGuard struct {
	kind effectEventGuardKind
}

func (guard effectEventGuard) isFalseOnEvent(event *Event) bool {
	switch guard.kind {
	case effectGuardHasCollection:
		return event.Collection == ""
	case effectGuardHasUsage:
		return event.Usage == nil && (event.Response == nil || event.Response.Usage == nil)
	case effectGuardHasResponse:
		return event.Response == nil
	default:
		return false
	}
}

func compileEffectEventGuard(plan *compiledOutputPlan) effectEventGuard {
	if plan == nil || plan.expression == nil {
		return effectEventGuard{}
	}
	expr := plan.expression
	switch expr.op {
	case "all":
		// VM all() is strict: only extract a short-circuit guard when every
		// sibling operand is statically error-free.
		for _, item := range plan.items {
			if !isPureBoolGuardExpression(item, true) {
				return effectEventGuard{}
			}
		}
		for _, item := range plan.items {
			if g := compileEffectEventGuard(item); g.kind != effectGuardNone {
				return g
			}
		}
	case "exists", "present":
		if isRootOrInputReadPath(plan.source, "collection") {
			return effectEventGuard{kind: effectGuardHasCollection}
		}
		if isRootOrInputReadPath(plan.source, "usage") {
			return effectEventGuard{kind: effectGuardHasUsage}
		}
		if isRootOrInputReadPath(plan.source, "response") {
			return effectEventGuard{kind: effectGuardHasResponse}
		}
	case "if":
		if plan.otherwise != nil && isWirePlanLiteralBool(plan.otherwise, false) && isPureBoolGuardExpression(plan.when, true) {
			return compileEffectEventGuard(plan.when)
		}
	case "any":
		// e.g. any(present(/usage), present(/response/usage))
		allUsage := len(plan.items) > 0
		for _, item := range plan.items {
			if item == nil || item.expression == nil || (item.expression.op != "exists" && item.expression.op != "present") ||
				(!isRootOrInputReadPath(item.source, "usage") && !isRootOrInputReadPath(item.source, "response", "usage")) {
				allUsage = false
				break
			}
		}
		if allUsage {
			return effectEventGuard{kind: effectGuardHasUsage}
		}
	}
	return effectEventGuard{}
}

// DecodeProtocolPackage parses and validates a package without activating it.
// Validation and executable compilation share the same contract compiler.
func DecodeProtocolPackage(raw []byte, limits Limits) (ProtocolPackage, error) {
	document, err := decodeProtocolPackage(raw, limits)
	if err != nil {
		return document, err
	}
	return document, document.Validate(limits)
}

// Validate checks package contracts and programs without granting execution or
// fidelity evidence. Some declared effects require a later runtime revision.
func (document ProtocolPackage) Validate(limits Limits) error {
	_, err := document.compileContract(limits)
	return err
}

// CompilePackage compiles a spec/mapping package without installed codec modules.
// Unsupported semantic effects are rejected instead of silently ignored.
func (compiler *Compiler) CompilePackage(raw []byte) (*Compiled, []ConversionIssue) {
	return compiler.compilePackageWithKey(raw, compiler.compilationKey(raw))
}

func (compiler *Compiler) compilePackageWithKey(raw []byte, key compilationKey) (*Compiled, []ConversionIssue) {
	return processCompilations.compile(key, func() (*Compiled, []ConversionIssue) {
		document, err := decodeProtocolPackage(raw, compiler.limits)
		if err != nil {
			return nil, definitionIssues(document.Spec.Identity(), "/", err)
		}
		return compiler.compilePackage(document)
	})
}

func (compiler *Compiler) compilePackageValue(value Value) (*Compiled, []ConversionIssue) {
	key := compiler.compilationKeyForDigest(hashValueChunks(value.raw))
	return processCompilations.compile(key, func() (*Compiled, []ConversionIssue) {
		document, err := decodeProtocolPackageValue(value, compiler.limits)
		if err != nil {
			return nil, definitionIssues(document.Spec.Identity(), "/", err)
		}
		return compiler.compilePackage(document)
	})
}

func (compiler *Compiler) compilePackage(document ProtocolPackage) (*Compiled, []ConversionIssue) {
	var issues []ConversionIssue
	compiled, err := document.compileContractBound(compiler.limits, nil, func(compiled *Compiled) {
		issues = compiler.finalizePackage(document, compiled)
	})
	if err != nil {
		return nil, definitionIssues(document.Spec.Identity(), "/", err)
	}
	if len(issues) != 0 {
		return nil, issues
	}
	return compiled, nil
}

func (compiler *Compiler) finalizePackage(document ProtocolPackage, compiled *Compiled) []ConversionIssue {
	for _, operation := range compiled.operations {
		if operation.Transport == WebSocket && !compiler.features[featureWebSocketTransport] {
			return definitionIssues(compiled.identity, "/spec/operations", fmt.Errorf("WebSocket transport is not installed"))
		}
	}
	if issues := compiler.checkPackagePrograms(document, compiled, "/mapping/directions"); len(issues) != 0 {
		return issues
	}
	compiled.nativeIR = analyzeNativeIR(compiled, document)
	if compiled.nativeCodec == nil {
		compiled.nativeCodec = compileRuntimeNativeCodec(compiled)
	}
	compiled.releaseDirectionPlans()
	for _, name := range sortedKeys(compiled.packagePlan.tokenCounts) {
		count := compiled.packagePlan.tokenCounts[name]
		request := count.request
		countDocument := document
		countDocument.Mapping.Directions = document.Mapping.Operations[name].CountTokens.Request
		if issues := compiler.checkPackagePrograms(countDocument, count.request, "/mapping/operations/"+escapePointer(name)+"/countTokens/request"); len(issues) != 0 {
			return issues
		}
		request.releaseDirectionPlans()
	}
	return nil
}

func (compiled *Compiled) releaseDirectionPlans() {
	for direction, mapping := range compiled.mappings {
		mapping.outputPlan = nil
		compiled.mappings[direction] = mapping
	}
	for _, effects := range compiled.packagePlan.effects {
		for index := range effects {
			effects[index].when = nil
			effects[index].layout = nil
		}
	}
}

func (compiler *Compiler) checkPackagePrograms(document ProtocolPackage, compiled *Compiled, pathPrefix string) []ConversionIssue {
	for _, direction := range sortedKeys(compiled.packagePlan.effects) {
		if isEventDirection(direction) && compiled.wireContracts[direction].packageStream == nil && !compiled.hasPackageSession() {
			return definitionIssues(compiled.identity, pathPrefix+"/"+string(direction), fmt.Errorf("event programs require an independent wire stream contract"))
		}
		mapping := compiled.mappings[direction]
		if document.Mapping.Native.Preserve && (direction == EncodeEvent || direction == EncodeUpstreamEvent) && mapping.outputPlan != nil && mapping.outputPlan.hasStreamWrites && !mapping.streamObserver.isBound() {
			return definitionIssues(compiled.identity, pathPrefix+"/"+string(direction)+"/observe", fmt.Errorf("native replay of stateful event programs requires an explicit observer"))
		}
		if compiled.mappings[direction].outputPlan == nil {
			return definitionIssues(compiled.identity, pathPrefix+"/"+string(direction)+"/program", fmt.Errorf("program requires a compiled output plan"))
		}
		for index, effect := range compiled.packagePlan.effects[direction] {
			if effect.kind != "emit" && effect.kind != "reject" && effect.kind != "warn" && effect.kind != "aggregate" && !isRequestProjectionScope(effect.scope) {
				path := fmt.Sprintf("%s/%s/effects/%d/kind", pathPrefix, direction, index)
				return definitionIssues(compiled.identity, path, fmt.Errorf("semantic effect %q is not executable in this runtime", effect.kind))
			}
			if effect.kind == "aggregate" {
				path := fmt.Sprintf("%s/%s/effects/%d", pathPrefix, direction, index)
				if effect.valueMapping != nil {
					if !provesHistoryValueMapping(compiled.mappings[direction].outputPlan.expression, direction, effect, compiler.limits.Nodes) {
						return definitionIssues(compiled.identity, path, fmt.Errorf("value mapping requires a provable whole-value partition or reconstruction"))
					}
					continue
				}
				if !provesPackageAggregate(compiled.mappings[direction].outputPlan.expression, direction, effect, compiler.limits.Nodes) {
					return definitionIssues(compiled.identity, path, fmt.Errorf("aggregate requires a provable object partition or reconstruction"))
				}
			}
			if effect.kind == "emit" {
				input, output := effect.corePointer, effect.wirePointer
				if isPackageDecodeDirection(direction) {
					input, output = output, input
				}
				program := compiled.mappings[direction].outputPlan.expression
				hasProof := provesPackageEmission(program, output, input)
				if !hasProof && !isPackageDecodeDirection(direction) {
					if effect.when == nil {
						schema := document.Spec.resolvedDocumentSchema(document.Mapping.Directions[direction].Document)
						hasProof = provesDeepMergeEmission(program, output, input, schema)
					} else {
						hasProof = provesGuardedDeepMergeEmission(program, output, input, effect.when.expression, compiler.limits.Nodes)
					}
				}
				if !hasProof {
					path := fmt.Sprintf("%s/%s/effects/%d", pathPrefix, direction, index)
					return definitionIssues(compiled.identity, path, fmt.Errorf("emit effect %q requires a provable read of its declared input field", effect.id))
				}
			}
		}
	}
	return nil
}

// Package returns an independent copy of the compiled spec/mapping document.
func (compiled *Compiled) Package() (ProtocolPackage, bool) {
	var document ProtocolPackage
	if compiled.definition == nil {
		return document, false
	}
	return document, compiled.definition.Decode(&document) == nil
}

func (compiled *Compiled) bindPackageIdentity(document ProtocolPackage) error {
	value, err := EncodeValue(document)
	if err != nil {
		return err
	}
	compiled.definition, err = archivePackage(value)
	if err != nil {
		return err
	}
	compiled.specName = document.Spec.Name
	for _, op := range compiled.operations {
		if strings.IndexByte(op.Path, '{') >= 0 {
			compiled.hasPathParams = true
		}
		if op.Kind == "status" || op.Kind == "result" || op.Kind == "cancel" {
			compiled.hasJobControl = true
		}
		if op.Kind == "session" && op.Transport == WebSocket {
			compiled.hasSessionOp = true
		}
	}
	compiled.hash = packageArchiveHash(value, CompilerVersion)
	compiled.nativeCodec = lookupNativeCodec(compiled.hash)
	scopeHashes := make([]string, 0, len(compiled.packagePlan.verificationScopes))
	for _, scope := range compiled.packagePlan.verificationScopes {
		scopeHashes = append(scopeHashes, scope.hash)
	}
	samples, err := EncodeValue(struct {
		CoreVersion             int                         `json:"coreVersion"`
		DSLVersion              int                         `json:"dslVersion"`
		Samples                 []Sample                    `json:"samples"`
		ModelSamples            []ModelSample               `json:"modelSamples,omitempty"`
		TokenCountSamples       []Sample                    `json:"tokenCountSamples,omitempty"`
		TaskSamples             []TaskSample                `json:"taskSamples,omitempty"`
		Agent                   *ProtocolAgentMapping       `json:"agent,omitempty"`
		SessionSamples          []SessionSample             `json:"sessionSamples,omitempty"`
		VerificationScopes      []ProtocolVerificationScope `json:"verificationScopes,omitempty"`
		VerificationScopeHashes []string                    `json:"verificationScopeHashes,omitempty"`
	}{document.Mapping.CoreVersion, document.Mapping.DSLVersion, document.Mapping.Samples, document.Mapping.ModelSamples, document.Mapping.TokenCountSamples, document.Mapping.TaskSamples, document.Mapping.Agent, document.Mapping.SessionSamples, document.Mapping.VerificationScopes, scopeHashes})
	if err != nil {
		return err
	}
	compiled.samplesHash = hashValue(samples)
	return nil
}

func packageRevisionIdentity(document ProtocolPackage, compilerVersion string) (Value, error) {
	return EncodeValue(struct {
		CompilerVersion string          `json:"compilerVersion"`
		Package         ProtocolPackage `json:"package"`
	}{compilerVersion, document})
}

func compileProtocolProgram(path string, mapping ProtocolDirectionMapping, direction Direction, wire, finalWire WireContractSpec, documentHashes map[string]string, outputNamespaces map[string]int, compiler *expressionCompiler, coreVersion, dslVersion int) (compiledMapping, []compiledSemanticEffect, error) {
	if err := validateNativeReplayMode(mapping, direction, path); err != nil {
		return compiledMapping{}, nil, err
	}
	isDecode := isPackageDecodeDirection(direction)
	if mapping.IsEventBatch && !isEventDecoder(direction) {
		return compiledMapping{}, nil, fmt.Errorf("%s/eventBatch: requires an event decoder", path)
	}
	if mapping.CanDeferEvents && (!mapping.IsEventBatch || len(mapping.State)+len(mapping.Indexes) == 0) {
		return compiledMapping{}, nil, fmt.Errorf("%s/deferEvents: requires an event batch with declared state", path)
	}
	if mapping.IsFrameBatch && direction != EncodeEvent && direction != EncodeUpstreamEvent {
		return compiledMapping{}, nil, fmt.Errorf("%s/frameBatch: requires an event encoder", path)
	}
	usesStreamPrimitive := false
	scope := expressionScope{canReadRuntime: true, canReadOutputStream: direction == EncodeEvent, outputNamespaces: outputNamespaces, canUseStreamPrimitives: isEventDirection(direction), streamPrimitiveUsed: &usesStreamPrimitive, trackerChannels: map[string]bool{}}
	if isDecode {
		scope.input = wire.Schema
	} else {
		scope.coreInput = packageCoreInputType(direction)
	}
	references := map[string]Expression{}
	compiler.mappingReferences = references
	defer func() { compiler.mappingReferences = nil }()
	failureObservation, err := compileFailureObservation(mapping.FailureObservation, direction, path, compiler)
	if err != nil {
		return compiledMapping{}, nil, err
	}
	var nativeWhen *compiledOutputPlan
	if mapping.NativeWhen != nil {
		if mapping.NativeReplay != "original_frame" {
			return compiledMapping{}, nil, fmt.Errorf("%s/nativeWhen: requires original_frame replay", path)
		}
		// Replay selection observes caller preferences, prior encoding and
		// committed output. It cannot change state or delivery facts.
		predicate, err := compiler.compilePlan(*mapping.NativeWhen, path+"/nativeWhen", expressionScope{input: wire.Schema, root: wire.Schema, isWireContract: true, canReadClientOutput: true, canReadEncodingState: true, canReadOutputStream: true}, 1)
		if err != nil {
			return compiledMapping{}, nil, err
		}
		if !isAssignable(predicate.expression.result, BooleanType) {
			return compiledMapping{}, nil, fmt.Errorf("%s/nativeWhen: requires a boolean frame predicate", path)
		}
		nativeWhen = predicate
	}
	var finalCheck runtimeExpression
	var finalCheckEmptyOK bool
	var finalCheckDefaultStorageCodecs []string
	var finalCheckOnlyStorage bool
	var finalCheckWireKeys []string
	if mapping.FinalCheck != nil {
		if direction != EncodeRequest {
			return compiledMapping{}, nil, fmt.Errorf("%s/finalCheck: requires request encoding", path)
		}
		check, err := compiler.compilePlan(*mapping.FinalCheck, path+"/finalCheck", expressionScope{input: finalWire.Schema, root: finalWire.Schema, isWireContract: true, canReadClientOutput: true}, 1)
		if err != nil {
			return compiledMapping{}, nil, err
		}
		if !isAssignable(check.expression.result, BooleanType) {
			return compiledMapping{}, nil, fmt.Errorf("%s/finalCheck: requires a boolean request predicate", path)
		}
		finalCheck, err = compiler.compileRuntimeExpression(check)
		if err != nil {
			return compiledMapping{}, nil, err
		}
		finalCheckWireKeys, finalCheckEmptyOK, finalCheckDefaultStorageCodecs, finalCheckOnlyStorage = analyzeFinalCheckEmptySkip(check, finalCheck, compiler.limits)
	}
	if direction == EncodeEvent && len(mapping.DeliveryRanges) != 0 && finalWire.Stream == nil {
		return compiledMapping{}, nil, fmt.Errorf("%s/deliveryRanges: requires a final wire stream contract", path)
	}
	deliveryRanges, err := compileDeliveryRanges(mapping.DeliveryRanges, direction, finalWire.Schema, path+"/deliveryRanges", compiler)
	if err != nil {
		return compiledMapping{}, nil, err
	}
	if len(mapping.SemanticRanges) != 0 && direction != EncodeResponse && (direction != EncodeEvent || !mapping.IsFrameBatch) {
		return compiledMapping{}, nil, fmt.Errorf("%s/semanticRanges: requires response or frame-batch event encoding", path)
	}
	semanticSchema := &semanticRangeEventSchema
	if direction == EncodeResponse {
		semanticSchema = &semanticRangeResponseSchema
	}
	semanticRanges, err := compileDeliveryRanges(mapping.SemanticRanges, direction, semanticSchema, path+"/semanticRanges", compiler)
	if err != nil {
		return compiledMapping{}, nil, err
	}
	indexes, err := compilePackageIndexes(mapping.Indexes, direction, path+"/indexes", compiler, &scope)
	if err != nil {
		return compiledMapping{}, nil, err
	}
	streamState, err := compilePackageState(mapping.State, indexes, direction, path+"/state", compiler, &scope)
	if err != nil {
		return compiledMapping{}, nil, err
	}
	if (nativeWhen != nil && nativeWhen.hasEncodingStateRead || direction == EncodeEvent && len(semanticRanges) != 0) && streamState == nil {
		streamState = &compiledPackageState{initial: []Value{}}
	}
	var finalizer *compiledOutputPlan
	if mapping.Finalize != nil {
		if !mapping.IsFrameBatch {
			return compiledMapping{}, nil, fmt.Errorf("%s/finalize: requires a frame-batch event encoder", path)
		}
		finalizerScope := scope
		finalizerScope.canRequireDisposition = direction == EncodeEvent
		finalizerScope.canWriteStreamIndexes = true
		finalizer, err = compiler.compilePlan(*mapping.Finalize, path+"/finalize", finalizerScope, 1)
		if err != nil {
			return compiledMapping{}, nil, err
		}
		if !isAssignable(finalizer.expression.result, ArrayType) || hasCurrentEventRead(finalizer) {
			return compiledMapping{}, nil, fmt.Errorf("%s/finalize: requires a frame array without current-event reads", path)
		}
		if err := checkExpressionOutput(finalizer.expression, &ValueSchema{Type: ArrayType, Items: wire.Schema}, compiler.limits); err != nil {
			return compiledMapping{}, nil, fmt.Errorf("%s/finalize: %w", path, err)
		}
		if streamState == nil {
			streamState = &compiledPackageState{initial: []Value{}}
		}
	}
	var observer *compiledOutputPlan
	if mapping.Observe != nil {
		if direction != EncodeEvent && direction != EncodeUpstreamEvent {
			return compiledMapping{}, nil, fmt.Errorf("%s/observe: requires an event encoder", path)
		}
		observerScope := scope
		observerScope.canRequireDisposition = direction == EncodeEvent
		observerScope.canWriteStreamIndexes, observerScope.canReadNativeFrame, observerScope.canReadNative = true, true, true
		observer, err = compiler.compilePlan(*mapping.Observe, path+"/observe", observerScope, 1)
		if err != nil {
			return compiledMapping{}, nil, err
		}
	}
	programScope := scope
	programScope.canRequireDisposition = direction == EncodeEvent
	programScope.canWriteStreamIndexes = true
	programScope.wireCapture = isDecode
	programScope.canSelectCarrier = direction == DecodeRequest
	programScope.canReadNative = !isDecode
	program, err := compiler.compile(mapping.Program, path+"/program", programScope, 1)
	if err != nil {
		return compiledMapping{}, nil, err
	}
	if usesStreamPrimitive && streamState == nil {
		streamState = &compiledPackageState{initial: []Value{}}
	}
	if mapping.IsEventBatch && !isAssignable(program.result, ArrayType) {
		return compiledMapping{}, nil, fmt.Errorf("%s/program: eventBatch requires an array output", path)
	}
	if mapping.IsFrameBatch && !isAssignable(program.result, ArrayType) {
		return compiledMapping{}, nil, fmt.Errorf("%s/program: frameBatch requires an array output", path)
	}
	if !isDecode {
		schema := wire.Schema
		if mapping.IsFrameBatch {
			schema = &ValueSchema{Type: ArrayType, Items: schema}
		}
		if err := checkExpressionOutput(program, schema, compiler.limits); err != nil {
			return compiledMapping{}, nil, fmt.Errorf("%s/program: %w", path, err)
		}
	}
	if len(mapping.Effects) == 0 && !isEventDirection(direction) || len(mapping.Effects) > compiler.limits.Mutations {
		return compiledMapping{}, nil, fmt.Errorf("%s/effects: requires a nonempty bounded effect list", path)
	}
	seen := map[string]bool{}
	effects := make([]compiledSemanticEffect, 0, len(mapping.Effects))
	for index, effect := range mapping.Effects {
		at := fmt.Sprintf("%s/effects/%d", path, index)
		if !definitionIdentifier.MatchString(effect.ID) || seen[effect.ID] {
			return compiledMapping{}, nil, fmt.Errorf("%s/id: expected a unique effect identifier", at)
		}
		seen[effect.ID] = true
		switch effect.Kind {
		case "emit", "aggregate", "reject", "warn":
		case "default", "drop":
			if isDecode {
				return compiledMapping{}, nil, fmt.Errorf("%s/kind: decode programs cannot default or drop input semantics", at)
			}
		default:
			return compiledMapping{}, nil, fmt.Errorf("%s/kind: unknown semantic effect %q", at, effect.Kind)
		}
		if effect.ReasonExpression != nil {
			if effect.Kind != "reject" && effect.Kind != "warn" {
				return compiledMapping{}, nil, fmt.Errorf("%s/reasonExpression: only reject and warn effects support reasonExpression", at)
			}
			if strings.TrimSpace(effect.Reason) != "" {
				return compiledMapping{}, nil, fmt.Errorf("%s/reasonExpression: cannot be combined with reason", at)
			}
			if isOwnerEffectScope(effect.Scope) || isRequestProjectionScope(effect.Scope) {
				return compiledMapping{}, nil, fmt.Errorf("%s/reasonExpression: scoped effects require a static reason", at)
			}
		} else if (effect.Kind == "default" || effect.Kind == "drop" || effect.Kind == "reject" || effect.Kind == "warn") && strings.TrimSpace(effect.Reason) == "" {
			return compiledMapping{}, nil, fmt.Errorf("%s/reason: semantic disposition requires a reason", at)
		}
		if err := validateSemanticEffectScope(direction, effect); err != nil {
			return compiledMapping{}, nil, fmt.Errorf("%s: %w", at, err)
		}
		entry := compiledSemanticEffect{id: effect.ID, kind: effect.Kind, path: effect.Path, target: effect.Target, reason: effect.Reason, scope: effect.Scope, severity: effect.Severity}
		entry.regions, err = compileOwnerRegions(direction, effect, at, compiler)
		if err != nil {
			return compiledMapping{}, nil, err
		}
		if effect.Diagnostic != nil {
			if effect.Diagnostic.Direction != "" || effect.Diagnostic.Path != "" {
				return compiledMapping{}, nil, fmt.Errorf("%s/diagnostic: direction and path overrides belong to wire assertions", at)
			}
			if err := validateDiagnosticClassification(effect.Diagnostic.Code, effect.Diagnostic.Stage, at+"/diagnostic"); err != nil {
				return compiledMapping{}, nil, err
			}
			diagnostic := *effect.Diagnostic
			entry.diagnostic = &diagnostic
		}
		entry.corePointer, err = parsePointer(effect.Path)
		if err != nil {
			return compiledMapping{}, nil, fmt.Errorf("%s/path: %w", at, err)
		}
		entry.wirePointer, err = parsePointer(effect.Target)
		if err != nil {
			return compiledMapping{}, nil, fmt.Errorf("%s/target: %w", at, err)
		}
		if effect.Scope == requestFieldScope {
			entry.defaultValue = effect.Default
		}
		if effect.Kind == "aggregate" {
			if effect.ValueMapping != nil {
				if effect.Layout != nil {
					return compiledMapping{}, nil, fmt.Errorf("%s: aggregate cannot combine object and value mappings", at)
				}
				if err := validateFiniteValueMapping(direction, effect.Path, effect.ValueMapping, compiler.limits); err != nil {
					return compiledMapping{}, nil, fmt.Errorf("%s/valueMapping: %w", at, err)
				}
				entry.valueMapping = effect.ValueMapping
				entry.valueUnmatched, _ = parsePointer(effect.ValueMapping.Unmatched)
			} else {
				entry.aggregateLayout, err = compilePackageAggregateLayout(direction, entry.corePointer, effect.Layout)
				if err != nil {
					return compiledMapping{}, nil, fmt.Errorf("%s/layout: %w", at, err)
				}
			}
			entry.layout = effect.Layout
		} else if effect.Layout != nil || effect.ValueMapping != nil {
			return compiledMapping{}, nil, fmt.Errorf("%s: only aggregate effects have an object or value mapping", at)
		}
		if effect.When != nil {
			conditionScope := scope
			if effect.Scope == metadataScope {
				conditionScope = expressionScope{coreInput: reflect.TypeFor[ResponseMetadata]()}
			}
			if effect.Scope == nodeScope {
				conditionScope = expressionScope{coreInput: reflect.TypeFor[Node]()}
			}
			if isRequestProjectionScope(effect.Scope) {
				conditionScope = expressionScope{}
				entry.conditionReferences = map[string]Expression{}
				compiler.mappingReferences = entry.conditionReferences
			}
			condition, err := compiler.compile(*effect.When, at+"/when", conditionScope, 1)
			compiler.mappingReferences = references
			for name, expression := range entry.conditionReferences {
				references[name] = expression
			}
			if err != nil {
				return compiledMapping{}, nil, err
			}
			if !isAssignable(condition.result, BooleanType) {
				return compiledMapping{}, nil, fmt.Errorf("%s/when: expected a boolean expression", at)
			}
			var hasPlan bool
			entry.when, hasPlan = compileOutputPlan(condition)
			if !hasPlan {
				return compiledMapping{}, nil, fmt.Errorf("%s/when: condition requires a compiled output plan", at)
			}
			if (isRequestProjectionScope(effect.Scope) || isOwnerEffectScope(effect.Scope)) && !localProjectionCondition(entry.when) {
				return compiledMapping{}, nil, fmt.Errorf("%s/when: scoped conditions may read only their local input or root", at)
			}
			entry.whenCode, err = compiler.compileRuntimeExpression(entry.when)
			if err != nil {
				return compiledMapping{}, nil, err
			}
			if condition.op == "literal" && !isOwnerEffectScope(effect.Scope) && !isRequestProjectionScope(effect.Scope) {
				entry.constantFalse = condition.value.raw == "false"
				entry.constantTrue = condition.value.raw == "true"
			} else if direction == EncodeEvent && !isOwnerEffectScope(effect.Scope) && !isRequestProjectionScope(effect.Scope) {
				entry.eventGuard = compileEffectEventGuard(entry.when)
			}
		}
		if effect.ReasonExpression != nil {
			reasonPlan, err := compiler.compilePlan(*effect.ReasonExpression, at+"/reasonExpression", scope, 1)
			if err != nil {
				return compiledMapping{}, nil, err
			}
			if !isAssignable(reasonPlan.expression.result, StringType) {
				return compiledMapping{}, nil, fmt.Errorf("%s/reasonExpression: expected a string expression", at)
			}
			entry.reasonProgram, err = compiler.compileRuntimeExpression(reasonPlan)
			if err != nil {
				return compiledMapping{}, nil, err
			}
		}
		effects = append(effects, entry)
	}
	identity, err := EncodeValue(struct {
		CompilerVersion string                   `json:"compilerVersion"`
		CoreVersion     int                      `json:"coreVersion"`
		DSLVersion      int                      `json:"dslVersion"`
		Direction       Direction                `json:"direction"`
		WireHash        string                   `json:"wireHash"`
		FinalWireHash   string                   `json:"finalWireHash,omitempty"`
		Mapping         ProtocolDirectionMapping `json:"mapping"`
		References      map[string]Expression    `json:"references"`
	}{CompilerVersion, coreVersion, dslVersion, direction, documentHashes[mapping.Document], documentHashes[mapping.FinalDocument], mapping, references})
	if err != nil {
		return compiledMapping{}, nil, err
	}
	plan, hasPlan := compileOutputPlan(program)
	if !hasPlan {
		return compiledMapping{}, nil, fmt.Errorf("%s/program: expression has no compiled execution plan", path)
	}
	var wireEmission *compiledWireEmission
	if !isPackageDecodeDirection(direction) {
		wireEmission = compileWireEmissionMode(plan, mapping.IsFrameBatch)
	}
	roots := []*compiledOutputPlan{plan}
	if streamState != nil {
		for _, slot := range streamState.slots {
			roots = append(roots, slot.update)
		}
	}
	instructions, err := lowerAdmittedExpressionRoots(roots, definitionLimits(compiler.limits))
	if err != nil {
		return compiledMapping{}, nil, err
	}
	rootProgram := bindRuntimeExpression(instructions.documentExecutable, 0)
	var runtimeReads runtimeReadMask
	if direction == DecodeRequest || direction == DecodeResponse {
		runtimeReads = rootProgram.runtimeReads()
		for _, effect := range effects {
			runtimeReads |= effect.whenCode.runtimeReads() | effect.reasonProgram.runtimeReads()
		}
	}
	nativePredicate, err := compiler.compileRuntimeExpression(nativeWhen)
	if err != nil {
		return compiledMapping{}, nil, err
	}
	nativeObserver, err := compiler.compileRuntimeExpression(observer)
	if err != nil {
		return compiledMapping{}, nil, err
	}
	streamFinalizer, err := compiler.compileRuntimeExpression(finalizer)
	if err != nil {
		return compiledMapping{}, nil, err
	}
	if streamState != nil {
		for index := range streamState.slots {
			streamState.slots[index].updateCode = bindRuntimeExpression(instructions.documentExecutable, index+1)
			streamState.slots[index].update = nil
		}
	}
	return compiledMapping{
		preservesDynamicNative: mapping.NativeReplay == "original_frame",
		hasNativeTarget:        plan.hasNativeTarget,
		hasNativeCapture:       plan.hasCapture,
		hasSourceCapture:       plan.hasSourceCapture,
		readsOutputStream:      plan.hasOutputStreamRead,
		executable:             instructions.documentExecutable,
		canReuseRequestOutput:  direction == EncodeRequest && !plan.hasStreamWrites && !plan.hasOutputStreamRead && !plan.hasEncodingStateRead && !slices.ContainsFunc(effects, func(effect compiledSemanticEffect) bool { return effect.kind == "warn" }),
		canReuseRequestDecode: direction == DecodeRequest && streamState == nil && !plan.hasStreamWrites && !plan.hasOutputStreamRead && !plan.hasEncodingStateRead &&
			!slices.ContainsFunc(effects, func(effect compiledSemanticEffect) bool { return effect.kind == "warn" }),
		requestRuntimeReads: runtimeReads,
		canReuseResponseReplay: (direction == DecodeResponse || direction == EncodeResponse) && streamState == nil &&
			!plan.hasStreamWrites && !plan.hasOutputStreamRead && !plan.hasEncodingStateRead &&
			!slices.ContainsFunc(effects, func(effect compiledSemanticEffect) bool { return effect.kind == "warn" }),
		readsResponseIntent:            direction == DecodeResponse && runtimeReads&(runtimeReadsClientOutput|runtimeReadsOther) != 0,
		nativeWhen:                     nativePredicate,
		finalCheck:                     finalCheck,
		finalCheckEmptyOK:              finalCheckEmptyOK,
		finalCheckDefaultStorageCodecs: finalCheckDefaultStorageCodecs,
		finalCheckOnlyStorage:          finalCheckOnlyStorage,
		finalCheckWireKeys:             finalCheckWireKeys,
		deliveryRanges:                 deliveryRanges,
		semanticRanges:                 semanticRanges,
		failureObservation:             failureObservation,
		outputPlan:                     plan, definitionHash: hashValue(identity), streamState: streamState, streamFinalizer: streamFinalizer, streamObserver: nativeObserver,
		wireEmission:      wireEmission,
		nativeRegions:     compileNativeRegions(direction, plan, instructions),
		isEventBatch:      mapping.IsEventBatch,
		canDeferEvents:    mapping.CanDeferEvents,
		frameBatch:        mapping.IsFrameBatch,
		hasCoreOutputPlan: isPackageDecodeDirection(direction),
		hasCoreInputPlan:  !isPackageDecodeDirection(direction),
	}, effects, nil
}

var finalCheckDefaultStorageProbeCodecs = [...]string{"openai-chat", "anthropic"}

func analyzeFinalCheckEmptySkip(plan *compiledOutputPlan, check runtimeExpression, limits Limits) ([]string, bool, []string, bool) {
	if plan == nil || !check.isBound() {
		return nil, false, nil, false
	}
	seen := map[string]struct{}{}
	var keys []string
	ok := true
	onlyStorage := true
	var walk func(*compiledOutputPlan)
	walk = func(p *compiledOutputPlan) {
		if p == nil || !ok {
			return
		}
		if e := p.expression; e != nil && e.op == "read" {
			switch e.from {
			case "", "input", "root":
				if len(e.pointer) == 0 {
					ok = false
					return
				}
				k := e.pointer[0]
				if _, dup := seen[k]; !dup {
					seen[k] = struct{}{}
					keys = append(keys, k)
				}
			case "runtime":
				if len(e.pointer) < 2 || e.pointer[0] != "clientOutput" || e.pointer[1] != "responsesStorage" {
					onlyStorage = false
					ok = false
					return
				}
			case "context":
				ok = false
				return
			}
		}
		walk(p.source)
		walk(p.body)
		walk(p.when)
		walk(p.then)
		walk(p.otherwise)
		for _, item := range p.items {
			walk(item)
		}
		if p.collections != nil {
			for _, f := range p.collections.fields {
				walk(f.expression)
			}
			for _, c := range p.collections.cases {
				walk(c)
			}
		}
	}
	walk(plan)
	if !ok || len(keys) > 8 {
		return nil, false, nil, false
	}
	evalWith := func(co *ClientOutput) bool {
		empty := Value{raw: "{}"}
		opts := (EvaluationContext{}).withInputView(empty)
		view := opts.inputView
		state := evaluation{
			ctx:          context.Background(),
			input:        empty,
			root:         empty,
			inputView:    view,
			valueReader:  &view.borrowed,
			objectReader: view.objectReader(),
			runtime:      evaluationRuntime{isBound: true, clientOutput: co},
			budget:       &evaluationBudget{limits: limits, stepLimit: limits.Nodes},
		}
		val, err := check.evaluate(state)
		if err != nil {
			return false
		}
		valid, err := readBoolean(val)
		return err == nil && valid
	}
	if !evalWith(nil) {
		return nil, false, nil, false
	}
	var allowedCodecs []string
	if onlyStorage {
		for _, codec := range finalCheckDefaultStorageProbeCodecs {
			if evalWith(&ClientOutput{
				ResponsesStorage: &ResponsesStorageIntent{
					SourceCodec: codec,
					Requested:   false,
					Effective:   false,
				},
			}) {
				allowedCodecs = append(allowedCodecs, codec)
			}
		}
	}
	slices.Sort(keys)
	return keys, true, allowedCodecs, onlyStorage
}

func validateNativeReplayMode(mapping ProtocolDirectionMapping, direction Direction, path string) error {
	if mapping.NativeReplay == "" {
		return nil
	}
	if mapping.NativeReplay != "original_frame" || direction != EncodeEvent || !mapping.IsFrameBatch || mapping.Observe == nil {
		return fmt.Errorf("%s/nativeReplay: original_frame requires a frame-batch event encoder and a native observer", path)
	}
	return nil
}

func isPackageDecodeDirection(direction Direction) bool {
	return direction == DecodeRequest || direction == DecodeResponse || isEventDecoder(direction)
}

// An emit is a field copy, not an author-supplied claim that arbitrary code is
// lossless. Resolve constructors once so execution never compares large values.
func provesPackageEmission(program *compiledExpression, output, input []string) bool {
	if program == nil {
		return false
	}
	switch program.op {
	case "reject":
		// A branch that cannot return output cannot violate a successful emit.
		return true
	case "let":
		// Binding a local value does not replace the input observed by body
		// reads. The proof still refuses reads from the binding itself.
		return provesPackageEmission(program.body, output, input)
	case "with_input":
		selected := program.source
		if selected == nil || selected.op != "read" || selected.from != "input" || len(input) < len(selected.pointer) || !slices.Equal(input[:len(selected.pointer)], selected.pointer) {
			return false
		}
		return provesPackageEmission(program.body, output, input[len(selected.pointer):])
	case "read":
		return program.from == "input" && len(input) == len(program.pointer)+len(output) &&
			slices.Equal(input[:len(program.pointer)], program.pointer) && slices.Equal(input[len(program.pointer):], output)
	case "if":
		if program.when != nil && program.when.op == "literal" {
			if selected, err := readBoolean(program.when.value); err == nil {
				if selected {
					return provesPackageEmission(program.then, output, input)
				}
				return provesPackageEmission(program.otherwise, output, input)
			}
		}
		return provesPackageEmission(program.then, output, input) && provesPackageEmission(program.otherwise, output, input)
	case "choose":
		if !provesPackageEmission(program.otherwise, output, input) {
			return false
		}
		for _, branch := range program.cases {
			if !provesPackageEmission(branch, output, input) {
				return false
			}
		}
		return true
	case "merge":
		// Emit preflight establishes that the copied input exists. In a last
		// merge, the final operand's whole member cannot be overwritten later.
		return len(output) > 0 && program.policy == "last" && len(program.items) > 0 && provesPackageEmission(program.items[len(program.items)-1], output, input)
	}
	if len(output) == 0 {
		return false
	}
	switch program.op {
	case "object":
		return provesPackageEmission(program.fields[output[0]], output[1:], input)
	case "array":
		index, err := strconv.Atoi(output[0])
		if err != nil || index < 0 || index >= len(program.items) || strconv.Itoa(index) != output[0] {
			return false
		}
		for _, item := range program.items[:index] {
			if !alwaysPresentOutput(item) {
				return false
			}
		}
		return provesPackageEmission(program.items[index], output[1:], input)
	}
	return false
}

func alwaysPresentOutput(program *compiledExpression) bool {
	if program == nil {
		return false
	}
	switch program.op {
	case "object", "array", "literal", "reject":
		return true
	case "read":
		return program.isRequired
	case "if":
		return alwaysPresentOutput(program.then) && alwaysPresentOutput(program.otherwise)
	case "choose":
		if !alwaysPresentOutput(program.otherwise) {
			return false
		}
		for _, branch := range program.cases {
			if !alwaysPresentOutput(branch) {
				return false
			}
		}
		return true
	}
	return false
}

// --- package_agent.go ---

type ProtocolAgentMapping struct {
	ToolResults     InputKind             `json:"toolResults"`
	ThinkingEfforts []string              `json:"thinkingEfforts"`
	Parameters      Expression            `json:"parameters"`
	ClientOutput    map[string]Expression `json:"clientOutput,omitempty"`
	Samples         []AgentSample         `json:"samples"`
}

type compiledAgentOutputField struct {
	program runtimeExpression
	set     func(*ClientOutput, JSONOutput, *valueReader) error
}

func (compiled *Compiled) compilePackageAgent(configuration *ProtocolAgentMapping, expressions *expressionCompiler) error {
	if configuration == nil {
		return nil
	}
	if err := compiled.checkAgentRequirements(configuration.ToolResults); err != nil {
		return fmt.Errorf("/mapping/agent: %w", err)
	}
	plan, err := expressions.compilePlan(configuration.Parameters, "/mapping/agent/parameters", expressionScope{}, 1)
	if err != nil {
		return err
	}
	if err := checkExpressionOutput(plan.expression, &ValueSchema{Type: ObjectType, AllowUnknown: true}, compiled.limits); err != nil {
		return err
	}
	if err := checkAgentEvidence(configuration.ThinkingEfforts, configuration.Samples); err != nil {
		return fmt.Errorf("/mapping/agent: %w", err)
	}
	if len(configuration.ClientOutput) > 0 {
		for _, sample := range configuration.Samples {
			if sample.ExpectedClientOutput.IsZero() {
				return fmt.Errorf("/mapping/agent/samples/%s: client output policy requires an expectedClientOutput", sample.ID)
			}
		}
	}
	for _, name := range sortedKeys(configuration.ClientOutput) {
		path := "/mapping/agent/clientOutput/" + name
		setter, kind, err := compileAgentOutputSetter(name)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		field, err := expressions.compilePlan(configuration.ClientOutput[name], path, expressionScope{}, 1)
		if err != nil {
			return err
		}
		if !isAssignable(field.expression.result, kind) {
			return fmt.Errorf("%s: declaration has the wrong client output type", path)
		}
		program, err := expressions.compileRuntimeExpression(field)
		if err != nil {
			return err
		}
		compiled.agentClientOutput = append(compiled.agentClientOutput, compiledAgentOutputField{program: program, set: setter})
	}
	agentMapping, err := compileDocumentOperation(plan, "", expressions.limits)
	if err != nil {
		return err
	}
	compiled.agentMapping = &agentMapping
	compiled.agentEfforts, compiled.agentToolResults = slices.Clone(configuration.ThinkingEfforts), configuration.ToolResults
	return nil
}

// HasAgentPolicy reports whether this pinned revision supplies an Agent program.
// Activation evidence is checked by the registry, independently of this query.
func (compiled *Compiled) HasAgentPolicy() bool { return compiled.agentMapping != nil }

// AgentThinkingEfforts lists the thinking efforts this revision's Agent policy accepts.
func (compiled *Compiled) AgentThinkingEfforts() []string { return slices.Clone(compiled.agentEfforts) }

func compileAgentOutputSetter(name string) (func(*ClientOutput, JSONOutput, *valueReader) error, JSONType, error) {
	switch name {
	case "requireContinuationState":
		return func(output *ClientOutput, value JSONOutput, reader *valueReader) error {
			return writeCoreBool(value, &output.RequireContinuationState, reader)
		}, BooleanType, nil
	case "includeUsage":
		return func(output *ClientOutput, value JSONOutput, reader *valueReader) error {
			return writeCoreBoolPointer(value, &output.IncludeUsage, reader)
		}, BooleanType, nil
	case "rawStreamOptions":
		return func(output *ClientOutput, value JSONOutput, reader *valueReader) error {
			return assignCoreValue(value, &output.RawStreamOptions, reader)
		}, AnyType, nil
	case "responsesStorage":
		return func(output *ClientOutput, value JSONOutput, reader *valueReader) error {
			var storage *ResponsesStorageIntent
			if err := writeCoreResponsesStorageIntentPointer(value, &storage, reader); err != nil {
				return err
			}
			output.ResponsesStorage = storage
			return nil
		}, ObjectType, nil
	default:
		return nil, "", fmt.Errorf("agent policy cannot write this client output field")
	}
}

// --- package_aggregate.go ---

type compiledAggregateLayout struct {
	remainder string
	fields    []aggregateField
	labels    []aggregateLabel
	members   map[string]bool
	nextOwner []string
}

type aggregateField struct{ wire, core string }
type aggregateLabel struct {
	name  string
	value Value
}

func compilePackageAggregateLayout(direction Direction, core []string, layout *ProtocolAggregateLayout) (*compiledAggregateLayout, error) {
	if layout == nil || (direction != DecodeRequest && direction != EncodeRequest) || len(core) == 0 || core[0] == "schemaVersion" || isProtectedAggregateField(core[0]) {
		return nil, fmt.Errorf("aggregate requires a request semantic owner and an explicit layout")
	}
	owner := aggregateOwnerType(reflect.TypeFor[Request](), core)
	if owner == nil || owner.Kind() != reflect.Struct || owner == reflect.TypeFor[Value]() {
		return nil, fmt.Errorf("aggregate owner requires a declared core object")
	}
	compiled := &compiledAggregateLayout{remainder: layout.Remainder, members: make(map[string]bool)}
	if index, err := strconv.Atoi(core[len(core)-1]); err == nil {
		compiled.nextOwner = slices.Clone(core)
		compiled.nextOwner[len(core)-1] = strconv.Itoa(index + 1)
	}
	members := make(map[string]reflect.Type)
	for index := range owner.NumField() {
		field := owner.Field(index)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.IsExported() && name != "" && name != "-" {
			members[name] = field.Type
			compiled.members[name] = false
		}
	}
	if members[layout.Remainder] != reflect.TypeFor[Value]() {
		return nil, fmt.Errorf("aggregate remainder requires a core Value field")
	}
	compiled.members[layout.Remainder] = true
	seen := map[string]bool{layout.Remainder: true}
	for _, wire := range sortedKeys(layout.Fields) {
		member := layout.Fields[wire]
		if wire == "" || seen[member] || members[member] != reflect.TypeFor[Value]() {
			return nil, fmt.Errorf("aggregate fields require distinct declared Value members")
		}
		seen[member] = true
		compiled.members[member] = true
		compiled.fields = append(compiled.fields, aggregateField{wire: wire, core: member})
	}
	for _, name := range sortedKeys(layout.Labels) {
		label := layout.Labels[name]
		kind := members[name]
		if seen[name] || kind == nil || label.IsZero() || label.IsNull() || !slices.Contains([]reflect.Kind{reflect.String, reflect.Bool, reflect.Int, reflect.Int64}, kind.Kind()) {
			return nil, fmt.Errorf("aggregate labels require distinct declared scalar members")
		}
		if err := label.Decode(reflect.New(kind).Interface()); err != nil {
			return nil, fmt.Errorf("aggregate label conflicts with its core type: %w", err)
		}
		seen[name] = true
		compiled.members[name] = true
		compiled.labels = append(compiled.labels, aggregateLabel{name: name, value: label})
	}
	return compiled, nil
}

func aggregateOwnerType(root reflect.Type, pointer []string) reflect.Type {
	for _, key := range pointer {
		for root.Kind() == reflect.Pointer {
			root = root.Elem()
		}
		switch root.Kind() {
		case reflect.Slice:
			index, err := strconv.Atoi(key)
			if err != nil || index < 0 || strconv.Itoa(index) != key {
				return nil
			}
			root = root.Elem()
		case reflect.Struct:
			var selected reflect.Type
			for index := range root.NumField() {
				field := root.Field(index)
				name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				if field.IsExported() && name == key && !isProtectedAggregateField(name) {
					selected = field.Type
					break
				}
			}
			if selected == nil {
				return nil
			}
			root = selected
		default:
			return nil
		}
	}
	for root.Kind() == reflect.Pointer {
		root = root.Elem()
	}
	return root
}

func isProtectedAggregateField(name string) bool {
	switch name {
	case "source", "native", "resource", "resources", "clientOutput":
		return true
	}
	return false
}

func provesPackageAggregate(program *compiledExpression, direction Direction, effect compiledSemanticEffect, steps int) bool {
	input, output := effect.corePointer, effect.wirePointer
	if direction == DecodeRequest {
		input, output = output, input
	}
	if effect.when == nil || !aggregatePresence(effect.when.expression, "exists", input) {
		return false
	}
	proof := aggregateOutputProof{steps: steps}
	return proof.output(program, nil, output, input, direction, effect.layout, false)
}

// Presence follows from the effect precondition. Unrelated branches must each
// prove the same ownership; merges cannot contribute to an already owned field.
type aggregateOutputProof struct{ steps int }

func (proof *aggregateOutputProof) output(program *compiledExpression, scope *historyOwnerBinding, output, input []string, direction Direction, layout *ProtocolAggregateLayout, hasGuard bool) bool {
	if program == nil || proof.steps <= 0 {
		return false
	}
	proof.steps--
	if program.op == "let" {
		binding := historyOwnerBinding{slot: program.storageSlot, source: program.source, sourceScope: scope, parent: scope}
		return proof.output(program.body, &binding, output, input, direction, layout, hasGuard)
	}
	if program.op == "read" && program.from == "binding" {
		for binding := scope; binding != nil; binding = binding.parent {
			if binding.slot == program.storageSlot {
				return proof.output(binding.source, binding.sourceScope, append(slices.Clone(program.pointer), output...), input, direction, layout, hasGuard)
			}
		}
		return false
	}
	if program.op == "if" && aggregateKnownPresence(program.when, input) {
		return proof.output(program.then, scope, output, input, direction, layout, true)
	}
	if len(output) == 0 {
		if !hasGuard {
			return false
		}
		if direction == DecodeRequest {
			return provesObjectPartition(program, input, layout)
		}
		return provesObjectReconstruction(program, input, layout)
	}
	switch program.op {
	case "if":
		return proof.output(program.then, scope, output, input, direction, layout, hasGuard) &&
			proof.output(program.otherwise, scope, output, input, direction, layout, hasGuard)
	case "object":
		return proof.output(program.fields[output[0]], scope, output[1:], input, direction, layout, hasGuard)
	case "array":
		index, err := strconv.Atoi(output[0])
		if err != nil || index < 0 || index+1 != len(program.items) || strconv.Itoa(index) != output[0] {
			return false
		}
		for _, item := range program.items[:index] {
			if !alwaysPresentOutput(item) {
				return false
			}
		}
		return proof.output(program.items[index], scope, output[1:], input, direction, layout, hasGuard)
	case "concat":
		if output[0] != "0" || len(program.items) == 0 {
			return false
		}
		return proof.output(program.items[0], scope, output, input, direction, layout, hasGuard)
	case "merge", "merge_deep":
		if program.op == "merge" && program.policy != "reject" {
			return false
		}
		var owner *compiledExpression
		for _, item := range program.items {
			if proof.omitsKey(item, scope, output[0]) {
				continue
			}
			if owner != nil {
				return false
			}
			owner = item
		}
		return proof.output(owner, scope, output, input, direction, layout, hasGuard)
	}
	return false
}

func aggregateKnownPresence(condition *compiledExpression, input []string) bool {
	if aggregatePresence(condition, "exists", input) {
		return true
	}
	if condition != nil && condition.op == "any" {
		for _, item := range condition.items {
			if aggregatePresence(item, "exists", input) {
				return true
			}
		}
	}
	return false
}

func (proof *aggregateOutputProof) omitsKey(program *compiledExpression, scope *historyOwnerBinding, key string) bool {
	if program == nil || proof.steps <= 0 {
		return false
	}
	proof.steps--
	switch program.op {
	case "object":
		_, exists := program.fields[key]
		return !exists
	case "project":
		isListed := slices.Contains(program.keys, key)
		return (program.policy == "exclude" && isListed) || (program.policy == "include" && !isListed)
	case "if":
		return proof.omitsKey(program.then, scope, key) && proof.omitsKey(program.otherwise, scope, key)
	case "let":
		binding := historyOwnerBinding{slot: program.storageSlot, source: program.source, sourceScope: scope, parent: scope}
		return proof.omitsKey(program.body, &binding, key)
	case "read":
		if program.from == "binding" {
			for binding := scope; binding != nil; binding = binding.parent {
				if binding.slot == program.storageSlot && len(program.pointer) == 0 {
					return proof.omitsKey(binding.source, binding.sourceScope, key)
				}
			}
		}
	}
	return false
}

func provesObjectPartition(program *compiledExpression, input []string, layout *ProtocolAggregateLayout) bool {
	if program.op != "if" || !aggregatePresence(program.when, "present", input) ||
		!aggregateLabels(program.then, layout, len(layout.Fields)) || !aggregateLabels(program.otherwise, layout, 0) {
		return false
	}
	if !aggregateRead(program.otherwise.fields[layout.Remainder], input) {
		return false
	}
	remainder := program.then.fields[layout.Remainder]
	if remainder == nil || remainder.op != "project" || remainder.policy != "exclude" ||
		!aggregateRead(remainder.source, input) || !slices.Equal(remainder.keys, sortedKeys(layout.Fields)) {
		return false
	}
	for wire, core := range layout.Fields {
		field := program.then.fields[core]
		if !aggregateRead(field, aggregateMember(input, wire)) || field.isRequired {
			return false
		}
	}
	return true
}

func aggregateLabels(program *compiledExpression, layout *ProtocolAggregateLayout, parts int) bool {
	if program == nil || program.op != "object" || len(program.fields) != len(layout.Labels)+parts+1 {
		return false
	}
	for name, value := range layout.Labels {
		field := program.fields[name]
		if field == nil || field.op != "literal" || !equalValues(field.value, value) {
			return false
		}
	}
	return true
}

func provesObjectReconstruction(program *compiledExpression, input []string, layout *ProtocolAggregateLayout) bool {
	remainder := aggregateMember(input, layout.Remainder)
	if program.op != "if" || !aggregateNullTest(program.when, remainder) || !aggregateRead(program.then, remainder) {
		return false
	}
	merge := program.otherwise
	if merge == nil || merge.op != "merge" || merge.policy != "reject" || len(merge.items) != 2 || !aggregateRead(merge.items[0], remainder) {
		return false
	}
	parts := merge.items[1]
	if parts.op != "object" || len(parts.fields) != len(layout.Fields) {
		return false
	}
	for wire, core := range layout.Fields {
		field := parts.fields[wire]
		if !aggregateRead(field, aggregateMember(input, core)) || field.isRequired {
			return false
		}
	}
	return true
}

func aggregateRead(program *compiledExpression, input []string) bool {
	return program != nil && program.op == "read" && program.from == "input" && slices.Equal(program.pointer, input)
}

func aggregatePresence(program *compiledExpression, operation string, input []string) bool {
	return program != nil && program.op == operation && aggregateRead(program.source, input) && !program.source.isRequired
}

func aggregateNullTest(program *compiledExpression, input []string) bool {
	if program == nil || program.op != "equal" || len(program.items) != 2 {
		return false
	}
	left, right := program.items[0], program.items[1]
	return aggregateRead(left, input) && right.op == "literal" && right.value.IsNull()
}

func aggregateMember(owner []string, member string) []string {
	return append(append([]string(nil), owner...), member)
}

func checkPackageAggregateInput(state evaluation, output JSONOutput, effect compiledSemanticEffect) error {
	layout := effect.aggregateLayout
	if layout.nextOwner != nil {
		value, err := state.readPackageInput(layout.nextOwner)
		if err != nil {
			return err
		}
		if !value.IsZero() {
			return fmt.Errorf("aggregate owner leaves an additional array member without a representation")
		}
	}
	fields, err := coreObjectFields(output)
	if err != nil {
		return err
	}
	reader := coreOutputReader(output, state.valueReader)
	for _, label := range layout.labels {
		value, err := readOutputPointer(output, []string{label.name}, reader)
		if err != nil {
			return err
		}
		if value.IsZero() || value.node != nil || !equalValues(value.value, label.value) {
			return fmt.Errorf("aggregate label %s differs from its declared variant", label.name)
		}
	}
	for _, field := range fields {
		name := field.key
		isMapped, isDeclared := layout.members[name]
		if !isDeclared {
			return fmt.Errorf("aggregate member %s is not a declared core field", name)
		}
		if isMapped {
			continue
		}
		if field.value.IsZero() || coreOutputIsNull(field.value) {
			continue
		}
		return fmt.Errorf("aggregate member %s has no declared representation", name)
	}
	remainder, err := readOutputPointer(output, []string{layout.remainder}, reader)
	if err != nil {
		return err
	}
	if remainder.IsZero() {
		return fmt.Errorf("aggregate remainder must be present")
	}
	if coreOutputIsNull(remainder) {
		for _, field := range layout.fields {
			value, err := readOutputPointer(output, []string{field.core}, reader)
			if err != nil {
				return err
			}
			if !value.IsZero() {
				return fmt.Errorf("null aggregate remainder cannot carry projected members")
			}
		}
		return nil
	}
	if plannedJSONType(remainder) != "object" {
		return fmt.Errorf("aggregate remainder requires an object or null")
	}
	for _, field := range layout.fields {
		value, err := readOutputPointer(remainder, []string{field.wire}, reader)
		if err != nil {
			return err
		}
		if !value.IsZero() {
			return fmt.Errorf("aggregate remainder repeats projected member %s", field.wire)
		}
	}
	return nil
}

// --- package_archive.go ---

type verificationSampleSet uint8

const (
	ordinarySamples verificationSampleSet = iota
	modelSamples
	taskSamples
	agentSamples
	sessionSamples
	tokenCountSamples
	verificationSampleSetCount
)

type packageArchive struct {
	content    string
	length     int
	compressed bool
	samples    [verificationSampleSetCount]Value
}

func archivePackage(value Value) (*packageArchive, error) {
	archive := &packageArchive{content: value.raw, length: value.Len()}
	mapping, err := scanObjectMember(value, "mapping")
	if err != nil {
		return nil, err
	}
	if mapping.IsObject() {
		for index, name := range [...]string{"samples", "modelSamples", "taskSamples", "samples", "sessionSamples", "tokenCountSamples"} {
			source := mapping
			if verificationSampleSet(index) == agentSamples {
				source, err = scanObjectMember(mapping, "agent")
				if err != nil {
					return nil, err
				}
				if !source.IsObject() {
					continue
				}
			}
			selected, err := scanObjectMember(source, name)
			if err != nil {
				return nil, err
			}
			archive.samples[index] = Value{raw: strings.Clone(selected.raw)}
		}
	}
	if value.Len() >= 4096 {
		var packed strings.Builder
		writer, err := flate.NewWriter(&packed, flate.BestSpeed)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(writer, value.raw); err != nil {
			return nil, err
		}
		if err := writer.Close(); err != nil {
			return nil, err
		}
		if packed.Len() < value.Len() {
			archive.content, archive.compressed = strings.Clone(packed.String()), true
		}
	}
	return archive, nil
}

func (archive *packageArchive) Len() int { return archive.length }

func (archive *packageArchive) Bytes() []byte {
	if !archive.compressed {
		return []byte(archive.content)
	}
	reader := flate.NewReader(strings.NewReader(archive.content))
	defer reader.Close()
	data := make([]byte, archive.length)
	if _, err := io.ReadFull(reader, data); err != nil {
		panic(err)
	}
	return data
}

func (archive *packageArchive) Decode(target any) error {
	if !archive.compressed {
		return (Value{raw: archive.content}).Decode(target)
	}
	return (Value{raw: string(archive.Bytes())}).Decode(target)
}

// --- package_cache_projection.go ---

const cacheIntentScope = "cache_intents"

func validateCacheDisposition(direction Direction, effect ProtocolSemanticEffect) error {
	if effect.Kind != "drop" && effect.Kind != "default" {
		if effect.Scope != "" || !effect.Default.IsZero() || effect.Severity != "" {
			return fmt.Errorf("scope, default and severity require a cache disposition")
		}
		return nil
	}
	if direction != EncodeRequest || effect.Scope != cacheIntentScope {
		return fmt.Errorf("semantic effect %q is not executable without encode_request scope cache_intents", effect.Kind)
	}
	if effect.Path != "" || effect.Target != "" || effect.Layout != nil || effect.ValueMapping != nil || effect.When == nil || strings.TrimSpace(effect.Reason) == "" {
		return fmt.Errorf("cache disposition requires a local when and reason, without path, target or layout")
	}
	if effect.Kind == "default" {
		if !effect.Default.IsNull() || effect.Severity != "" {
			return fmt.Errorf("cache default supports only explicit null without an authored severity")
		}
	} else if !effect.Default.IsZero() || (effect.Severity != SeverityInfo && effect.Severity != SeverityWarning) {
		return fmt.Errorf("cache drop requires severity info or warning and no default")
	}
	return nil
}

func emptyCacheDefault(intent CacheIntent) bool {
	return (intent.Kind == "key" || intent.Kind == "retention" || intent.Kind == "breakpoint") && intent.Value.IsNull() && intent.TTL.IsZero() && intent.Resource == nil
}

func hasRequestCacheIntents(request *Request) bool {
	if len(request.Cache) != 0 {
		return true
	}
	for _, tool := range request.Tools {
		if len(tool.Cache) != 0 {
			return true
		}
	}
	var hasNodes func([]Node) bool
	hasNodes = func(nodes []Node) bool {
		for _, node := range nodes {
			if len(node.Cache) != 0 || hasNodes(node.Children) || hasNodes(node.ReasoningContent) {
				return true
			}
		}
		return false
	}
	return hasNodes(request.Content)
}

func matchCacheDisposition(ctx context.Context, intent CacheIntent, effect compiledSemanticEffect, budget *evaluationBudget) (bool, error) {
	if effect.kind == "default" && !emptyCacheDefault(intent) {
		return false, nil
	}
	read := func(pointer []string) (JSONOutput, error) { return readCoreCacheIntent(intent, pointer, nil) }
	condition, err := effect.whenCode.evaluate(evaluation{ctx: ctx, inputReader: read, rootReader: read, budget: budget})
	if err != nil {
		return false, err
	}
	return readBoolean(condition)
}

// Encoding verifies that the selected conversion policy disposed of unsupported
// intent. It never repeats the projection behind a disabled or overridden rule.
func (compiled *Compiled) checkCacheDispositions(state evaluation, limits Limits, options EvaluationContext) error {
	request := state.coreRequest
	if request == nil {
		var err error
		request, err = decodeCoreRequestOutput(JSONLeaf(state.input))
		if err != nil {
			return err
		}
		if err := validateRequestHints(request); err != nil {
			return err
		}
	}
	// Rule values are editable. The target's native policy is the authority for
	// replay, including after a conversion rule has already removed the intent.
	if compiled.native.Preserve && request.Native != nil && CanPreserveNative(request.Native.Source, compiled.target(EncodeRequest, options)) {
		replay := options.requestReplay
		if replay == nil {
			replay = newRequestReplay(compiled, options)
		}
		prepared, err := replay.load(state.ctx, request.Native)
		if err != nil {
			return err
		}
		if err := compiled.checkCacheDispositionRegions(state.ctx, prepared.baseline, nil, limits, func(string) error {
			return streamIssue(UnsupportedNative, "/native", "original cache intent has no proven deletion contract for same-wire native replay")
		}); err != nil {
			return err
		}
	}
	return compiled.checkCacheDispositionRegions(state.ctx, request, nil, limits, func(path string) error {
		return streamIssue(UnsupportedCapability, path, "cache intent requires the selected request-projection policy before encoding")
	})
}

func (compiled *Compiled) checkCacheDispositionRegions(ctx context.Context, request *Request, content requestCacheRegions, limits Limits, reject func(string) error) error {
	if content == nil && !hasRequestCacheIntents(request) {
		return nil
	}
	budget := &evaluationBudget{limits: limits, stepLimit: limits.Nodes}
	return walkRequestCaches(request, content, func(intents *[]CacheIntent, at diagnosticPath) error {
		for index, intent := range *intents {
			for _, effect := range compiled.packagePlan.effects[EncodeRequest] {
				if effect.scope != cacheIntentScope {
					continue
				}
				isMatch, err := matchCacheDisposition(ctx, intent, effect, budget)
				if err != nil {
					return err
				}
				if isMatch {
					return reject(at.index(index).String())
				}
			}
		}
		return nil
	})
}

// --- package_conversion_defaults.go ---

type ProtocolConversionDefault struct {
	// Use binds a declared request program instead of local control steps.
	Use               string                        `json:"use,omitempty" jsonschema:"enum=request_projection,enum=model_policy"`
	Recovery          *ProtocolRecoveryDisposition  `json:"recovery,omitempty"`
	StreamDisposition *ProtocolStreamDisposition    `json:"streamDisposition,omitempty"`
	Prelude           *ProtocolEventPrelude         `json:"prelude,omitempty"`
	SourcePrelude     *ProtocolSourcePrelude        `json:"sourcePrelude,omitempty"`
	ID                string                        `json:"id"`
	Order             int                           `json:"order"`
	Enabled           bool                          `json:"enabled"`
	Phase             ConversionPhase               `json:"phase"`
	Match             ConversionMatch               `json:"match,omitempty"`
	Steps             []ProtocolControlStep         `json:"steps,omitempty"`
	Auxiliary         *ProtocolAuxiliaryDisposition `json:"auxiliary,omitempty"`
	Control           *ProtocolControlDisposition   `json:"control,omitempty"`
	Collection        bool                          `json:"collection,omitempty"`
	FrameUsage        bool                          `json:"frameUsage,omitempty"`
}

type coreControlOptions struct {
	CoreVersion    int                   `json:"coreVersion"`
	Target         Identity              `json:"target"`
	MappingHash    string                `json:"mappingHash"`
	DecoderHash    string                `json:"decoderHash,omitempty"`
	PreserveNative bool                  `json:"preserveNative,omitempty"`
	FrameUsage     bool                  `json:"frameUsage,omitempty"`
	Limits         Limits                `json:"limits"`
	ExplicitLimits bool                  `json:"explicitLimits"`
	Phase          ConversionPhase       `json:"phase"`
	Steps          []ProtocolControlStep `json:"steps"`
	Expressions    map[string]Expression `json:"expressions,omitempty"`
	Collection     bool                  `json:"collection,omitempty"`
	steps          []compiledControlStep
	bindingSlots   int
	hasContext     bool
}

type preparedConversionOption struct {
	declarationHash string
	phase           ConversionPhase
	limits          Limits
	option          conversionOption
}

func (compiled *Compiled) compileConversionDefaults(mapping ProtocolMapping, compiler *expressionCompiler) error {
	if len(mapping.ConversionDefaults) > compiler.limits.Mutations {
		return fmt.Errorf("/mapping/conversionDefaults: exceeds rule limit")
	}
	seen, orders := map[string]bool{}, map[string]bool{}
	for index, declaration := range mapping.ConversionDefaults {
		path := fmt.Sprintf("/mapping/conversionDefaults/%d", index)
		if !definitionIdentifier.MatchString(declaration.ID) || seen[declaration.ID] {
			return fmt.Errorf("%s/id: invalid or duplicate rule identity", path)
		}
		seen[declaration.ID] = true
		order := fmt.Sprintf("%s:%d", declaration.Phase, declaration.Order)
		if declaration.Enabled && orders[order] {
			return fmt.Errorf("%s/order: ambiguous rule order", path)
		}
		orders[order] = declaration.Enabled || orders[order]
		if declaration.SourcePrelude != nil {
			rule, err := compiled.compileSourcePrelude(declaration, compiler)
			if err != nil {
				return locateMappingError(path, err)
			}
			compiled.packagePlan.conversionDefaults = append(compiled.packagePlan.conversionDefaults, rule)
			continue
		}
		if declaration.Prelude != nil {
			rule, err := compiled.compileEventPrelude(declaration, compiler)
			if err != nil {
				return locateMappingError(path, err)
			}
			compiled.packagePlan.conversionDefaults = append(compiled.packagePlan.conversionDefaults, rule)
			continue
		}
		if declaration.StreamDisposition != nil {
			continue
		}
		if declaration.Use != "" {
			rule, err := compiled.bindConversionDefault(declaration)
			if err != nil {
				return locateMappingError(path, err)
			}
			compiled.packagePlan.conversionDefaults = append(compiled.packagePlan.conversionDefaults, rule)
			continue
		}
		if declaration.Recovery != nil {
			rule, err := compiled.compileRecoveryDefault(declaration, compiler)
			if err != nil {
				return locateMappingError(path, err)
			}
			compiled.packagePlan.conversionDefaults = append(compiled.packagePlan.conversionDefaults, rule)
			continue
		}
		if declaration.FrameUsage && declaration.Phase != ConversionEvent {
			return fmt.Errorf("%s/frameUsage: requires event controls", path)
		}
		if declaration.Control != nil {
			if declaration.FrameUsage {
				return fmt.Errorf("%s/frameUsage: control dispositions do not consume usage", path)
			}
			rule, err := compiled.compileControlDefault(declaration)
			if err != nil {
				return locateMappingError(path, err)
			}
			compiled.packagePlan.conversionDefaults = append(compiled.packagePlan.conversionDefaults, rule)
			continue
		}
		if declaration.Auxiliary != nil {
			if declaration.Steps != nil || declaration.Collection {
				return fmt.Errorf("%s/auxiliary: shorthand cannot also declare steps or collection", path)
			}
			declaration.Steps = []ProtocolControlStep{{Auxiliary: declaration.Auxiliary}}
		}
		root, err := coreControlRoot(declaration.Phase)
		if err != nil {
			return locateMappingError(path+"/phase", err)
		}
		direction := controlDirection(declaration.Phase, false)
		program, exists := compiled.mappings[direction]
		if !exists || declaration.Match.NodeKind != "" || declaration.Collection && declaration.Phase != ConversionResponse {
			return fmt.Errorf("%s: requires an implemented target direction and whole-document controls", path)
		}
		references := map[string]Expression{}
		previous := compiler.mappingReferences
		compiler.mappingReferences = references
		steps, err := compileConversionControlSteps(declaration.Steps, compiler, path+"/steps", root, declaration.FrameUsage)
		compiler.mappingReferences = previous
		if err != nil {
			return err
		}
		if len(steps) == 0 {
			return fmt.Errorf("%s/steps: requires a control step", path)
		}
		if controlsUseAuxiliary(steps) && compiled.mappings[DecodeEvent].definitionHash == "" {
			return fmt.Errorf("%s: auxiliary disposition requires paired event mappings", path)
		}
		options := coreControlOptions{CoreVersion: compiled.CoreVersion(), Target: compiled.identity, MappingHash: program.definitionHash, DecoderHash: compiled.mappings[eventDecoder(direction)].definitionHash, PreserveNative: compiled.native.Preserve, FrameUsage: declaration.FrameUsage, Limits: compiler.limits, ExplicitLimits: compiled.explicitLimits,
			Phase: declaration.Phase, Steps: declaration.Steps, Expressions: references, Collection: declaration.Collection,
			steps: steps, bindingSlots: controlBindingSlots(steps), hasContext: controlsReadContext(steps)}
		value, err := EncodeValue(options)
		if err != nil {
			return err
		}
		rule := ConversionRule{ID: declaration.ID, Order: declaration.Order, Enabled: declaration.Enabled, Phase: declaration.Phase, Match: declaration.Match, Action: "core_controls", Value: value}
		if err := validateCoreControlRule(rule); err != nil {
			return locateMappingError(path, err)
		}
		fingerprint, err := conversionRuleFingerprint(rule)
		if err != nil {
			return err
		}
		options.Steps, options.Expressions = nil, nil
		rule.preparedOption = &preparedConversionOption{declarationHash: fingerprint, phase: rule.Phase, limits: compiler.limits, option: conversionOption{raw: value, value: &options}}
		compiled.packagePlan.conversionDefaults = append(compiled.packagePlan.conversionDefaults, rule)
	}
	// Resolve companion response rules after all local declarations are compiled.
	for index, declaration := range mapping.ConversionDefaults {
		if declaration.StreamDisposition == nil {
			continue
		}
		rule, err := compiled.compileStreamDisposition(declaration)
		if err != nil {
			return locateMappingError(fmt.Sprintf("/mapping/conversionDefaults/%d", index), err)
		}
		compiled.packagePlan.conversionDefaults = append(compiled.packagePlan.conversionDefaults, rule)
	}
	return compiled.compileFieldObservations(mapping.FieldObservations)
}

func (compiled *Compiled) bindConversionDefault(declaration ProtocolConversionDefault) (ConversionRule, error) {
	rule := ConversionRule{ID: declaration.ID, Order: declaration.Order, Enabled: declaration.Enabled, Phase: declaration.Phase}
	if declaration.Phase != ConversionRequest || declaration.Match != (ConversionMatch{}) || declaration.Steps != nil || declaration.Recovery != nil || declaration.Auxiliary != nil || declaration.Control != nil || declaration.Collection || declaration.FrameUsage {
		return rule, fmt.Errorf("use requires a standalone request rule")
	}
	switch declaration.Use {
	case "request_projection":
		if compiled.packagePlan.requestProjection.IsZero() {
			return rule, fmt.Errorf("request_projection requires declared request dispositions")
		}
		rule.Action, rule.Value = "request_projection", compiled.packagePlan.requestProjection
	case "model_policy":
		model := compiled.packagePlan.modelPolicy
		if model == nil || model.conversion.IsZero() {
			return rule, fmt.Errorf("model_policy requires declared target model steps")
		}
		rule.Action, rule.Value = "model_controls", model.conversion
	default:
		return rule, fmt.Errorf("unknown conversion program %q", declaration.Use)
	}
	return rule, nil
}

func coreControlRoot(phase ConversionPhase) (reflect.Type, error) {
	switch phase {
	case ConversionRequest:
		return reflect.TypeFor[Request](), nil
	case ConversionResponse:
		return reflect.TypeFor[Response](), nil
	case ConversionEvent:
		return reflect.TypeFor[Event](), nil
	default:
		return nil, fmt.Errorf("core controls require request, response or event phase")
	}
}

func validateCoreControlRule(rule ConversionRule) error {
	if rule.Value.IsZero() || rule.Expression != nil || rule.Path != "" || rule.Match.NodeKind != "" {
		return fmt.Errorf("core_controls requires a complete declaration and a whole-document match")
	}
	return nil
}

func compileCoreControlOption(rule ConversionRule, limits Limits) (conversionOption, error) {
	if prepared := rule.preparedOption; prepared != nil && prepared.phase == rule.Phase && prepared.limits == limits && prepared.option.raw == rule.Value {
		fingerprint, err := conversionRuleFingerprint(rule)
		if err != nil {
			return conversionOption{}, err
		}
		if fingerprint == prepared.declarationHash {
			return prepared.option, nil
		}
	}
	var options coreControlOptions
	if err := decodeContract(rule.Value.Bytes(), &options); err != nil {
		return conversionOption{}, err
	}
	if options.CoreVersion != ProtocolCoreVersion || options.Target.DefinitionID == "" || options.MappingHash == "" || options.Phase != rule.Phase || len(options.Steps) == 0 || options.Collection && options.Phase != ConversionResponse {
		return conversionOption{}, fmt.Errorf("core controls require a pinned target, matching phase and nonempty steps")
	}
	if options.FrameUsage && options.Phase != ConversionEvent {
		return conversionOption{}, fmt.Errorf("frame usage requires event controls")
	}
	if err := options.Limits.Validate(); err != nil {
		return conversionOption{}, err
	}
	root, err := coreControlRoot(options.Phase)
	if err != nil {
		return conversionOption{}, err
	}
	compiler := newExpressionCompiler(intersectControlLimits(limits, options.Limits), options.Expressions)
	options.steps, err = compileConversionControlSteps(options.Steps, compiler, "/rules/"+rule.ID+"/value/steps", root, options.FrameUsage)
	if err != nil {
		return conversionOption{}, err
	}
	if controlsUseAuxiliary(options.steps) && options.DecoderHash == "" {
		return conversionOption{}, fmt.Errorf("auxiliary disposition requires a pinned decoder mapping")
	}
	for name := range options.Expressions {
		if !compiler.used[name] {
			return conversionOption{}, fmt.Errorf("core control expression %q is unreachable", name)
		}
	}
	options.bindingSlots = controlBindingSlots(options.steps)
	options.hasContext = controlsReadContext(options.steps)
	compiler.releaseGraph()
	options.Steps, options.Expressions = nil, nil
	return conversionOption{raw: rule.Value, value: &options}, nil
}

func controlsUseAuxiliary(steps []compiledControlStep) bool {
	for _, step := range steps {
		if step.auxiliary != nil {
			return true
		}
	}
	return false
}

func intersectControlLimits(left, right Limits) Limits {
	return Limits{Depth: min(left.Depth, right.Depth), Nodes: min(left.Nodes, right.Nodes), Mutations: min(left.Mutations, right.Mutations), StateItems: min(left.StateItems, right.StateItems), BufferBytes: min(left.BufferBytes, right.BufferBytes)}
}

func controlsReadContext(steps []compiledControlStep) bool {
	reads := func(expression runtimeExpression) bool { return expression.reads("context") }
	for _, step := range steps {
		if step.layout != nil && (reads(step.layout.whenCode) || reads(step.layout.childWhenCode) || controlsReadContext(step.layout.steps)) {
			return true
		}
		if step.layout != nil && step.layout.wrapper != nil && (reads(step.layout.wrapper.idCode) || reads(step.layout.wrapper.statusCode)) {
			return true
		}
		if step.layout != nil && step.layout.text != nil {
			text := step.layout.text
			if reads(text.messageWhenCode) || reads(text.measureCode) {
				return true
			}
			for _, program := range text.metadata {
				if reads(program.valueCode) || reads(program.referencesCode) {
					return true
				}
			}
		}
		if step.each != nil && controlsReadContext(step.each.steps) {
			return true
		}
		if reads(step.whenCode) || step.diagnostic != nil && (reads(step.diagnostic.reasonCode) || reads(step.diagnostic.sourceCode)) {
			return true
		}
		for _, update := range step.updates {
			if reads(update.code) {
				return true
			}
		}
	}
	return false
}

func conversionRuleFingerprint(rule ConversionRule) (string, error) {
	value, err := EncodeValue(rule)
	if err != nil {
		return "", err
	}
	return hashValue(value), nil
}

func (compiled *Compiled) defaultConversionRules(phase ConversionPhase) []ConversionRule {
	if compiled == nil {
		return nil
	}
	var rules []ConversionRule
	for _, rule := range compiled.packagePlan.conversionDefaults {
		if rule.Phase == phase {
			rules = append(rules, rule)
		}
	}
	return rules
}

func (compiled *Compiled) defaultRequestConversionRules(source *Compiled) []ConversionRule {
	rules := compiled.defaultConversionRules(ConversionRequest)
	if source == nil || source.packagePlan.modelPolicy == nil || source.packagePlan.modelPolicy.normalization == nil {
		return rules
	}
	for index := range rules {
		if rules[index].Action == "model_controls" {
			options := compiled.packagePlan.modelPolicy.options
			options.Source = source.packagePlan.modelPolicy.normalization
			rules[index].Value, _ = EncodeValue(options)
		}
	}
	return rules
}

// --- package_final_document.go ---

func (compiled *Compiled) bindFinalDocument(direction Direction, mapping ProtocolDirectionMapping, documents map[string]compiledWireContract) error {
	if mapping.FinalDocument == "" {
		return nil
	}
	path := "/mapping/directions/" + string(direction) + "/finalDocument"
	if direction != EncodeRequest && direction != EncodeResponse && direction != EncodeEvent {
		return fmt.Errorf("%s: requires request, response or event encoding", path)
	}
	contract, exists := documents[mapping.FinalDocument]
	if !exists {
		return fmt.Errorf("%s: requires a declared wire document", path)
	}
	if (contract.packageStream != nil) != (direction == EncodeEvent) {
		return fmt.Errorf("%s: document lifecycle must match the encoding direction", path)
	}
	if compiled.packagePlan.finalContracts == nil {
		compiled.packagePlan.finalContracts = make(map[Direction]compiledWireContract)
	}
	compiled.packagePlan.finalContracts[direction] = contract
	return nil
}

func (compiled *Compiled) selectFinalWireContract(direction Direction) compiledWireContract {

	if contract, exists := compiled.packagePlan.finalContracts[direction]; exists {
		return contract
	}

	return compiled.wireContracts[direction]
}

// --- package_header_controls.go ---

const headerControlsPath = "/mapping/headerControls"

// ProtocolHeaderControls maps explicitly selected comma-separated header tokens
// into core request controls. Header names are lowercase; token values retain case.
type ProtocolHeaderControls struct {
	Headers []string   `json:"headers"`
	Program Expression `json:"program"`
}

// RequestHeaderControls carries semantic intent decoded from request headers.
type RequestHeaderControls struct {
	IsInterleavedThinking bool `json:"interleavedThinking"`
}

type compiledHeaderControls struct {
	headers []string
	program runtimeExpression
}

func (compiled *Compiled) compileHeaderControls(declaration *ProtocolHeaderControls, compiler *expressionCompiler) error {
	if declaration == nil {
		return nil
	}
	if len(declaration.Headers) == 0 || len(declaration.Headers) > compiled.limits.StateItems {
		return fmt.Errorf("%s/headers: requires a bounded, nonempty header selection", headerControlsPath)
	}
	input := &ValueSchema{Type: ObjectType, Properties: map[string]ValueSchema{}}
	for _, name := range declaration.Headers {
		if _, exists := input.Properties[name]; exists || name != strings.ToLower(name) || !httpguts.ValidHeaderFieldName(name) {
			return fmt.Errorf("%s/headers: requires unique lowercase HTTP header names", headerControlsPath)
		}
		input.Properties[name] = ValueSchema{Type: ArrayType, Items: &ValueSchema{Type: StringType}}
	}
	program, err := compiler.compilePlan(declaration.Program, headerControlsPath+"/program", expressionScope{input: input, root: input}, 1)
	if err != nil {
		return err
	}
	if !isAssignable(program.expression.result, ObjectType) {
		return fmt.Errorf("%s/program: requires a request header controls object", headerControlsPath)
	}
	executable, err := compiler.compileRuntimeExpression(program)
	if err != nil {
		return err
	}
	compiled.packagePlan.headerControls = &compiledHeaderControls{headers: append([]string(nil), declaration.Headers...), program: executable}
	for _, name := range sortedKeys(compiled.operations) {
		operation := compiled.operations[name]
		headers := map[string][]string{}
		for _, key := range sortedKeys(operation.Headers) {
			lower := strings.ToLower(key)
			headers[lower] = append(headers[lower], operation.Headers[key])
		}
		controls, err := compiled.ResolveHeaderControls(context.Background(), func(name string) string { return strings.Join(headers[name], ",") })
		if err != nil {
			return fmt.Errorf("/spec/operations/%s/headers: %w", escapePointer(name), err)
		}
		operation.IsInterleavedThinking = controls.IsInterleavedThinking
		compiled.operations[name] = operation
	}
	return nil
}

// ResolveHeaderControls reads only Mapping.headerControls.headers through get.
// The host supplies actual received headers; context JSON cannot replace them.
func (compiled *Compiled) ResolveHeaderControls(ctx context.Context, get func(string) string) (RequestHeaderControls, error) {
	if err := ctx.Err(); err != nil {
		return RequestHeaderControls{}, err
	}
	controls := compiled.packagePlan.headerControls
	if controls == nil {
		return RequestHeaderControls{}, nil
	}
	headers := make(map[string][]string, len(controls.headers))
	bytes := 0
	for _, name := range controls.headers {
		value := get(name)
		bytes += len(name) + len(value)
		if bytes > compiled.limits.BufferBytes {
			return RequestHeaderControls{}, resourceFailure("header_controls", "bytes", compiled.limits.BufferBytes, bytes)
		}
		tokens := []string{}
		for _, token := range strings.Split(value, ",") {
			if token = strings.TrimSpace(token); token != "" {
				tokens = append(tokens, token)
			}
		}
		headers[name] = tokens
	}
	input, err := EncodeValue(headers)
	if err != nil {
		return RequestHeaderControls{}, err
	}
	if err := checkResourceValue(input, compiled.limits, "header_controls"); err != nil {
		return RequestHeaderControls{}, err
	}
	state := evaluation{ctx: ctx, input: input, root: input, budget: &evaluationBudget{limits: compiled.limits, stepLimit: compiled.limits.Nodes}}
	state.observeDocument(ctx, DecodeRequest)
	output, err := controls.program.evaluate(state)
	if err != nil {
		return RequestHeaderControls{}, locateMappingError(headerControlsPath, err)
	}
	fields, err := output.ReadObject()
	if err != nil || len(fields) != 1 {
		return RequestHeaderControls{}, fmt.Errorf("%s/program: requires only interleavedThinking", headerControlsPath)
	}
	isInterleaved, err := readBoolean(fields["interleavedThinking"])
	if err != nil {
		return RequestHeaderControls{}, fmt.Errorf("%s/program/interleavedThinking: %w", headerControlsPath, err)
	}
	return RequestHeaderControls{IsInterleavedThinking: isInterleaved}, nil
}

// --- package_history_mapping.go ---

type ProtocolValueMapping struct {
	Value     Value   `json:"value"`
	Variants  []Value `json:"variants"`
	Unmatched string  `json:"unmatched"`
}

func validateFiniteValueMapping(direction Direction, path string, mapping *ProtocolValueMapping, limits Limits) error {
	if mapping == nil || (direction != DecodeRequest && direction != EncodeRequest) || mapping.Value.IsZero() {
		return fmt.Errorf("finite value mappings require a request field and a present core value")
	}
	pointer, err := parsePointer(path)
	if err != nil {
		return err
	}
	kind := mappedRequestFieldType(pointer)
	if kind == nil {
		return fmt.Errorf("finite value mapping requires an explicit semantic field")
	}
	if kind != reflect.TypeFor[Value]() {
		if mapping.Value.IsNull() {
			return fmt.Errorf("finite value mapping cannot assign null to a scalar core field")
		}
		if err := mapping.Value.Decode(reflect.New(kind).Interface()); err != nil {
			return fmt.Errorf("finite value mapping conflicts with its core field type: %w", err)
		}
	}
	if len(mapping.Variants) == 0 || len(mapping.Variants) > limits.Mutations || !strings.HasPrefix(mapping.Unmatched, "/parameters/") {
		return fmt.Errorf("value mapping requires bounded wire variants and an unmatched parameter path")
	}
	unmatched, err := parsePointer(mapping.Unmatched)
	if err != nil {
		return err
	}
	if slices.Equal(pointer, unmatched) {
		return fmt.Errorf("canonical field and unmatched wire value require separate owners")
	}
	for index, value := range mapping.Variants {
		if value.IsZero() {
			return fmt.Errorf("value mapping cannot recognize an absent wire value")
		}
		for _, earlier := range mapping.Variants[:index] {
			if equalValues(earlier, value) {
				return fmt.Errorf("value mapping has duplicate wire variants")
			}
		}
	}
	return nil
}

func mappedRequestFieldType(pointer []string) reflect.Type {
	if len(pointer) == 0 || slices.Contains([]string{"schemaVersion", "source", "native", "resources", "clientOutput"}, pointer[0]) {
		return nil
	}
	kind := reflect.TypeFor[Request]()
	for _, key := range pointer {
		for kind.Kind() == reflect.Pointer {
			kind = kind.Elem()
		}
		if kind == reflect.TypeFor[Object]() {
			kind = reflect.TypeFor[Value]()
			continue
		}
		if kind.Kind() != reflect.Struct || kind == reflect.TypeFor[Value]() {
			return nil
		}
		var fieldType reflect.Type
		for index := range kind.NumField() {
			field := kind.Field(index)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if field.IsExported() && name == key {
				fieldType = field.Type
				break
			}
		}
		if fieldType == nil {
			return nil
		}
		kind = fieldType
	}
	if kind == reflect.TypeFor[Value]() || slices.Contains([]reflect.Kind{reflect.String, reflect.Bool, reflect.Int, reflect.Int64}, kind.Kind()) {
		return kind
	}
	return nil
}

func provesHistoryValueMapping(program *compiledExpression, direction Direction, effect compiledSemanticEffect, steps int) bool {
	mapping := effect.valueMapping
	if program == nil || mapping == nil || effect.when == nil {
		return false
	}
	if program.op != "if" || (direction == EncodeRequest && !aggregatePresence(program.when, "exists", effect.corePointer)) {
		return provesLocalHistoryOwner(program, direction, effect, steps)
	}
	unknown, _ := parsePointer(mapping.Unmatched)
	if direction == DecodeRequest {
		return aggregatePresence(effect.when.expression, "exists", effect.wirePointer) &&
			provesWholeValueVariants(program.when, effect.wirePointer, mapping.Variants) &&
			provesLiteralField(program.then, effect.corePointer, mapping.Value) &&
			provesAbsentField(program.otherwise, effect.corePointer) &&
			provesAbsentField(program.then, unknown) &&
			provesCopiedField(program.otherwise, unknown, effect.wirePointer)
	}
	if !aggregatePresence(effect.when.expression, "exists", effect.corePointer) || !provesCopiedField(program.otherwise, effect.wirePointer, unknown) {
		return false
	}
	for _, variant := range mapping.Variants {
		if provesLiteralField(program.then, effect.wirePointer, variant) {
			return true
		}
	}
	return false
}

func provesWholeValueVariants(condition *compiledExpression, input []string, variants []Value) bool {
	if condition == nil {
		return false
	}
	comparisons := condition.items
	if condition.op == "equal" {
		comparisons = []*compiledExpression{condition}
	} else if condition.op != "any" {
		return false
	}
	if len(comparisons) != len(variants) {
		return false
	}
	matched := make([]bool, len(variants))
	for _, comparison := range comparisons {
		if comparison.op != "equal" || len(comparison.items) != 2 {
			return false
		}
		left, right := comparison.items[0], comparison.items[1]
		if left.op == "literal" {
			left, right = right, left
		}
		if !aggregateRead(left, input) || left.isRequired || right.op != "literal" {
			return false
		}
		found := false
		for index, variant := range variants {
			if !matched[index] && equalValues(right.value, variant) {
				matched[index], found = true, true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func provesLiteralField(program *compiledExpression, output []string, value Value) bool {
	if program == nil {
		return false
	}
	if len(output) == 0 {
		return program.op == "literal" && equalValues(program.value, value)
	}
	if program.op == "merge" && program.policy == "last" && len(program.items) > 0 {
		return provesLiteralField(program.items[len(program.items)-1], output, value)
	}
	return program.op == "object" && provesLiteralField(program.fields[output[0]], output[1:], value)
}

func provesAbsentField(program *compiledExpression, output []string) bool {
	if program == nil || program.op == "omit" {
		return true
	}
	if len(output) == 0 {
		return false
	}
	if program.op == "object" {
		return provesAbsentField(program.fields[output[0]], output[1:])
	}
	if program.op == "if" {
		return provesAbsentField(program.then, output) && provesAbsentField(program.otherwise, output)
	}
	if program.op == "merge" {
		for _, item := range program.items {
			if !provesAbsentField(item, output) {
				return false
			}
		}
		return true
	}
	return program.op == "project" && ((program.policy == "exclude" && slices.Contains(program.keys, output[0])) || (program.policy == "include" && !slices.Contains(program.keys, output[0])))
}

func provesCopiedField(program *compiledExpression, output, input []string) bool {
	if program == nil {
		return false
	}
	if program.op == "object" && len(output) > 0 {
		return provesCopiedField(program.fields[output[0]], output[1:], input)
	}
	if program.op == "merge" && program.policy == "last" && len(program.items) > 0 {
		for _, item := range program.items[:len(program.items)-1] {
			if !provesAbsentField(item, output) {
				return false
			}
		}
		return provesCopiedField(program.items[len(program.items)-1], output, input)
	}
	if program.op == "project" && len(output) > 0 {
		isIncluded := slices.Contains(program.keys, output[0])
		if (program.policy == "include" && !isIncluded) || (program.policy == "exclude" && isIncluded) {
			return false
		}
		return provesPackageEmission(program.source, output, input)
	}
	return provesPackageEmission(program, output, input)
}

func checkHistoryValueInput(state evaluation, effect compiledSemanticEffect, output JSONOutput) error {
	if output.node != nil || !equalValues(output.value, effect.valueMapping.Value) {
		return fmt.Errorf("core field differs from the declared representation")
	}
	unmatched, err := state.readPackageInput(effect.valueUnmatched)
	if err != nil {
		return err
	}
	if !unmatched.IsZero() {
		return fmt.Errorf("canonical core field conflicts with an unmatched wire value")
	}
	return nil
}

// --- package_history_owner.go ---

type historyOwnerGoal struct {
	isAbsent bool
	value    Value
	input    []string
}

type historyOwnerBinding struct {
	slot        int
	source      *compiledExpression
	sourceScope *historyOwnerBinding
	parent      *historyOwnerBinding
}

type historyOwnerProof struct {
	direction Direction
	effect    compiledSemanticEffect
	steps     int
}

// Local owners need only fixed paths and the declared whole-value partition.
// Bound alias expansion by the existing compiler budget, without runtime work.
func provesLocalHistoryOwner(program *compiledExpression, direction Direction, effect compiledSemanticEffect, steps int) bool {
	proof := historyOwnerProof{direction: direction, effect: effect, steps: steps}
	unmatched, _ := parsePointer(effect.valueMapping.Unmatched)
	absent := historyOwnerGoal{isAbsent: true}
	if direction == DecodeRequest {
		return aggregatePresence(effect.when.expression, "exists", effect.wirePointer) &&
			proof.field(program, nil, effect.corePointer, historyOwnerGoal{value: effect.valueMapping.Value}, true, true) &&
			proof.field(program, nil, effect.corePointer, absent, true, false) &&
			proof.field(program, nil, unmatched, absent, true, true) &&
			proof.field(program, nil, unmatched, historyOwnerGoal{input: effect.wirePointer}, true, false)
	}
	if !aggregatePresence(effect.when.expression, "exists", effect.corePointer) ||
		!proof.field(program, nil, effect.wirePointer, historyOwnerGoal{input: unmatched}, true, false) {
		return false
	}
	for _, variant := range effect.valueMapping.Variants {
		if proof.field(program, nil, effect.wirePointer, historyOwnerGoal{value: variant}, true, true) {
			return true
		}
	}
	return false
}

func (proof *historyOwnerProof) field(program *compiledExpression, scope *historyOwnerBinding, output []string, goal historyOwnerGoal, hasCase, isRecognized bool) bool {
	if proof.steps <= 0 {
		return false
	}
	proof.steps--
	if program == nil || program.op == "omit" {
		return goal.isAbsent
	}
	switch program.op {
	case "let":
		binding := historyOwnerBinding{slot: program.storageSlot, source: program.source, sourceScope: scope, parent: scope}
		return proof.field(program.body, &binding, output, goal, hasCase, isRecognized)
	case "read":
		if program.from == "binding" {
			for binding := scope; binding != nil; binding = binding.parent {
				if binding.slot == program.storageSlot {
					path := append(slices.Clone(program.pointer), output...)
					return proof.field(binding.source, binding.sourceScope, path, goal, hasCase, isRecognized)
				}
			}
			return false
		}
		return goal.input != nil && provesPackageEmission(program, output, goal.input)
	case "if":
		if hasCase && proof.isPartition(program.when) {
			branch := program.otherwise
			if isRecognized {
				branch = program.then
			}
			return proof.field(branch, scope, output, goal, hasCase, isRecognized)
		}
		if len(output) > 0 && omitsEmptyHistoryParent(program) {
			return proof.field(program.otherwise, scope, output, goal, hasCase, isRecognized)
		}
		return proof.field(program.then, scope, output, goal, hasCase, isRecognized) &&
			proof.field(program.otherwise, scope, output, goal, hasCase, isRecognized)
	}
	if len(output) == 0 {
		return !goal.value.IsZero() && program.op == "literal" && equalValues(program.value, goal.value)
	}
	switch program.op {
	case "literal":
		return goal.isAbsent && isEmptyHistoryObject(program)
	case "object":
		return proof.field(program.fields[output[0]], scope, output[1:], goal, hasCase, isRecognized)
	case "project":
		isListed := slices.Contains(program.keys, output[0])
		if (program.policy == "include" && !isListed) || (program.policy == "exclude" && isListed) {
			return goal.isAbsent
		}
		return proof.field(program.source, scope, output, goal, hasCase, isRecognized)
	case "merge", "merge_deep":
		return proof.mergedField(program, scope, output, goal, hasCase, isRecognized)
	}
	return false
}

func (proof *historyOwnerProof) isPartition(condition *compiledExpression) bool {
	if proof.direction == DecodeRequest {
		return provesWholeValueVariants(condition, proof.effect.wirePointer, proof.effect.valueMapping.Variants)
	}
	return aggregatePresence(condition, "exists", proof.effect.corePointer)
}

func (proof *historyOwnerProof) mergedField(program *compiledExpression, scope *historyOwnerBinding, output []string, goal historyOwnerGoal, hasCase, isRecognized bool) bool {
	if program.op == "merge" && program.policy != "reject" {
		return false
	}
	var owner *compiledExpression
	for _, item := range program.items {
		// Keep the entire owner exclusive; deep merges cannot add sibling fields.
		if proof.field(item, scope, output[:1], historyOwnerGoal{isAbsent: true}, false, false) {
			continue
		}
		if owner != nil {
			return false
		}
		owner = item
	}
	return proof.field(owner, scope, output, goal, hasCase, isRecognized)
}

func omitsEmptyHistoryParent(program *compiledExpression) bool {
	if program.when == nil || program.when.op != "equal" || len(program.when.items) != 2 ||
		program.then == nil || program.then.op != "omit" || program.otherwise == nil {
		return false
	}
	left, right := program.when.items[0], program.when.items[1]
	if isEmptyHistoryObject(left) {
		left, right = right, left
	}
	otherwise := program.otherwise
	return isEmptyHistoryObject(right) && left.op == "read" && left.from == "binding" && !left.isRequired &&
		otherwise.op == "read" && otherwise.from == "binding" && !otherwise.isRequired &&
		left.storageSlot == otherwise.storageSlot && slices.Equal(left.pointer, otherwise.pointer)
}

func isEmptyHistoryObject(program *compiledExpression) bool {
	return program != nil && ((program.op == "object" && len(program.fields) == 0) ||
		(program.op == "literal" && equalValues(program.value, Value{raw: "{}"})))
}

// --- package_merge_proof.go ---

func provesDeepMergeEmission(program *compiledExpression, output, input []string, schema *ValueSchema) bool {
	if program == nil || program.op != "merge_deep" {
		return false
	}
	leaf, err := schemaAtPointer(schema, output)
	if err != nil || leaf == nil || leaf.Type == AnyType || leaf.Type == ObjectType {
		return false
	}
	for _, operand := range program.items {
		if provesPackageEmission(operand, output, input) {
			return true
		}
	}
	return false
}

type mergeEmissionProof struct {
	steps    int
	input    []string
	absent   [][]string
	hasInput bool
}

// A conditional emit promises a copy only when its condition holds. Keep the
// whole top-level owner exclusive then, so even object-valued copies stay whole.
func provesGuardedDeepMergeEmission(program *compiledExpression, output, input []string, condition *compiledExpression, steps int) bool {
	if len(output) == 0 {
		return false
	}
	proof := mergeEmissionProof{steps: steps, input: input}
	if !proof.collect(condition) || !proof.hasInput {
		return false
	}
	return proof.emits(program, output)
}

func (proof *mergeEmissionProof) emits(program *compiledExpression, output []string) bool {
	if !proof.advance() || program == nil {
		return false
	}
	if provesPackageEmission(program, output, proof.input) {
		return true
	}
	if program.op == "if" {
		return proof.emits(program.then, output) && proof.emits(program.otherwise, output)
	}
	if program.op != "merge_deep" {
		return false
	}
	owner := -1
	for index, operand := range program.items {
		if !proof.advance() {
			return false
		}
		// Each operand's existing copy proof traverses its compiler-bounded AST
		// once; no aliases or conditional facts are added to that proof.
		if provesPackageEmission(operand, output, proof.input) {
			owner = index
			break
		}
	}
	if owner < 0 {
		return false
	}
	for index, operand := range program.items {
		if index != owner && !proof.omitsKey(operand, output[0]) {
			return false
		}
	}
	return true
}

func (proof *mergeEmissionProof) advance() bool {
	if proof.steps <= 0 {
		return false
	}
	proof.steps--
	return true
}

func (proof *mergeEmissionProof) collect(condition *compiledExpression) bool {
	if !proof.advance() || condition == nil {
		return false
	}
	if condition.op == "all" {
		for _, item := range condition.items {
			if !proof.collect(item) {
				return false
			}
		}
		return true
	}
	if aggregatePresence(condition, "exists", proof.input) {
		proof.hasInput = true
		return true
	}
	if condition.op != "not" || condition.source == nil || condition.source.op != "exists" {
		return false
	}
	read := condition.source.source
	if read == nil || read.op != "read" || read.from != "input" || read.isRequired {
		return false
	}
	// Do not accept a guard that directly contradicts its required source.
	if len(read.pointer) <= len(proof.input) && slices.Equal(read.pointer, proof.input[:len(read.pointer)]) {
		return false
	}
	proof.absent = append(proof.absent, read.pointer)
	return true
}

func (proof *mergeEmissionProof) omitsKey(program *compiledExpression, key string) bool {
	if !proof.advance() {
		return false
	}
	if program == nil {
		return false
	}
	switch program.op {
	case "object":
		_, hasKey := program.fields[key]
		return !hasKey
	case "project":
		if (program.policy == "exclude") == slices.Contains(program.keys, key) {
			return true
		}
		return proof.omitsKey(program.source, key)
	case "if":
		return proof.omitsKey(program.then, key) && proof.omitsKey(program.otherwise, key)
	case "read":
		if program.from != "input" || program.isRequired {
			return false
		}
		for _, path := range proof.absent {
			if !proof.advance() {
				return false
			}
			if len(path) == len(program.pointer)+1 && path[len(program.pointer)] == key && slices.Equal(path[:len(program.pointer)], program.pointer) {
				return true
			}
		}
	}
	return false
}

// --- package_migration.go ---

const legacyPackageSchemaVersion = 4
const legacyDSLVersion = 2

// PackageMigration verifies the exact input and output bytes. Revision hashes
// separately bind the canonical, compiled package and its offline evidence.
type PackageMigration struct {
	SourceDigest string `json:"sourceDigest"`
	TargetDigest string `json:"targetDigest"`
}

// LegacyRevisionMatches authenticates a retained schema 4 package against
// its historical content address without invoking a historical compiler.
func (compiler *Compiler) LegacyRevisionMatches(revision Revision, compilerVersions []string) bool {
	document, err := decodeProtocolPackage(revision.Definition.Bytes(), compiler.limits)
	if err != nil || document.SchemaVersion != legacyPackageSchemaVersion || document.Mapping.DSLVersion != legacyDSLVersion || document.Spec.ID != revision.ProtocolID {
		return false
	}
	for _, version := range compilerVersions {
		if version == "" || version == CompilerVersion {
			continue
		}
		identity, err := packageRevisionIdentity(document, version)
		if err == nil && hashValue(identity) == revision.Hash {
			return true
		}
	}
	return false
}

func (receipt PackageMigration) Verifies(source, target Value) bool {
	return !source.IsZero() && !target.IsZero() && receipt.SourceDigest == hashValue(source) && receipt.TargetDigest == hashValue(target)
}

type packageRegionMigration struct {
	expressions map[string]string
	regions     map[string][]string
}

func (migration *packageRegionMigration) expression(path, operation, kind string) error {
	if previous, exists := migration.expressions[path]; exists && previous != kind {
		if operation != "visit" {
			return fmt.Errorf("%s: shared expression has incompatible traversal regions", path)
		}
		kind = valueRegion
	}
	migration.expressions[path] = kind
	return nil
}

// MigratePackage rewrites schema 4 / DSL 2 only. It is pure, never uses a
// request or store, and runs the current compiler over its transformed result.
// No migration is attempted for current packages or unsupported version pairs.
func (compiler *Compiler) MigratePackage(value Value) (Value, *PackageMigration, error) {
	if value.Len() > compiler.limits.BufferBytes {
		return value, nil, nil
	}
	version, err := readValuePointer(value, []string{"schemaVersion"})
	if err != nil {
		return value, nil, nil
	}
	var schema int
	if version.Decode(&schema) != nil || schema != legacyPackageSchemaVersion {
		return value, nil, nil
	}
	document, err := decodeProtocolPackage(value.Bytes(), compiler.limits)
	if err != nil {
		return Value{}, nil, IssuesError(definitionIssues(document.Spec.Identity(), "/", err))
	}
	if document.Mapping.DSLVersion != legacyDSLVersion {
		return Value{}, nil, IssuesError(definitionIssues(document.Spec.Identity(), "/mapping/dslVersion", fmt.Errorf("schema 4 migration requires DSL 2")))
	}
	document.SchemaVersion, document.Mapping.DSLVersion = ProtocolPackageSchemaVersion, ProtocolDSLVersion
	migration := packageRegionMigration{expressions: map[string]string{}, regions: map[string][]string{}}
	if _, err := document.compileContractRegions(compiler.limits, &migration); err != nil {
		return Value{}, nil, IssuesError(definitionIssues(document.Spec.Identity(), "/", err))
	}
	edits := packageMigrationEdits{}
	edits.set("/schemaVersion", coreInteger(ProtocolPackageSchemaVersion))
	edits.set("/mapping/dslVersion", coreInteger(ProtocolDSLVersion))
	for path, kind := range migration.expressions {
		edits.set(path, StringValue(kind))
	}
	for path, regions := range migration.regions {
		encoded, err := EncodeValue(regions)
		if err != nil {
			return Value{}, nil, err
		}
		edits.set(path, encoded)
	}
	migrated, err := edits.apply(value)
	if err != nil {
		return Value{}, nil, IssuesError(definitionIssues(document.Spec.Identity(), "/", err))
	}
	if _, issues := compiler.compilePackageValue(migrated); IssuesError(issues) != nil {
		return Value{}, nil, IssuesError(issues)
	}
	return migrated, &PackageMigration{SourceDigest: hashValue(value), TargetDigest: hashValue(migrated)}, nil
}

type packageMigrationEdit struct {
	value    Value
	children packageMigrationEdits
}

type packageMigrationEdits map[string]*packageMigrationEdit

func (edits packageMigrationEdits) set(path string, value Value) {
	parts, _ := parsePointer(path)
	for index, part := range parts {
		if edits[part] == nil {
			edits[part] = &packageMigrationEdit{children: packageMigrationEdits{}}
		}
		if index == len(parts)-1 {
			edits[part].value = value
		}
		edits = edits[part].children
	}
}

func (edits packageMigrationEdits) apply(value Value) (Value, error) {
	raw := value.raw
	start := skipJSONSpace(raw, 0)
	if start == len(raw) || raw[start] != '{' && raw[start] != '[' {
		return Value{}, fmt.Errorf(": migration path must address an authored object or array")
	}
	isArray := raw[start] == '['
	endMarker := byte('}')
	if isArray {
		endMarker = ']'
	}
	seen := make(map[string]bool, len(edits))
	var output strings.Builder
	previous, count := 0, 0
	position := skipJSONSpace(raw, start+1)
	for raw[position] != endMarker {
		key := strconv.Itoa(count)
		if !isArray {
			keyEnd := jsonStringEnd(raw, position)
			var err error
			key, err = decodeObjectKey(raw[position:keyEnd])
			if err != nil {
				return Value{}, err
			}
			position = skipJSONSpace(raw, skipJSONSpace(raw, keyEnd)+1)
		}
		end := jsonValueEnd(raw, position)
		if edit := edits[key]; edit != nil {
			if seen[key] {
				return Value{}, fmt.Errorf("/%s: migration path is ambiguous", escapePointer(key))
			}
			seen[key] = true
			updated, err := edit.apply(Value{raw: raw[position:end]})
			if err != nil {
				return Value{}, prefixMigrationPath(escapePointer(key), err)
			}
			output.WriteString(raw[previous:position])
			output.WriteString(updated.raw)
			previous = end
		}
		count++
		position = skipJSONSpace(raw, end)
		if raw[position] == ',' {
			position = skipJSONSpace(raw, position+1)
		}
	}
	for _, key := range sortedKeys(edits) {
		if seen[key] {
			continue
		}
		if isArray {
			return Value{}, fmt.Errorf("/%s: migration path does not address an array member", key)
		}
		added, err := edits[key].apply(Value{})
		if err != nil {
			return Value{}, prefixMigrationPath(escapePointer(key), err)
		}
		output.WriteString(raw[previous:position])
		previous = position
		if count != 0 {
			output.WriteByte(',')
		}
		output.WriteString(StringValue(key).raw)
		output.WriteByte(':')
		output.WriteString(added.raw)
		count++
	}
	output.WriteString(raw[previous:])
	return Value{raw: output.String()}, nil
}

func (edit *packageMigrationEdit) apply(value Value) (Value, error) {
	if len(edit.children) != 0 {
		return edit.children.apply(value)
	}
	return edit.value, nil
}

func prefixMigrationPath(part string, err error) error {
	if strings.HasPrefix(err.Error(), "/") || strings.HasPrefix(err.Error(), ":") {
		return fmt.Errorf("/%s%w", part, err)
	}
	return fmt.Errorf("/%s: %w", part, err)
}

// --- package_model_controls.go ---

type ProtocolControlStep struct {
	When       *Expression                   `json:"when,omitempty"`
	Set        map[string]Expression         `json:"set,omitempty"`
	Diagnostic *ProtocolControlDiagnostic    `json:"diagnostic,omitempty"`
	Stop       bool                          `json:"stop,omitempty"`
	Each       *ProtocolControlEach          `json:"each,omitempty"`
	Auxiliary  *ProtocolAuxiliaryDisposition `json:"auxiliary,omitempty"`
	Omit       bool                          `json:"omit,omitempty"`
	Layout     *ProtocolContentLayout        `json:"layout,omitempty"`
}

// ProtocolControlEach selects typed tools, tool results, nodes, metadata, usage
// or error fields. Input is local; root remains the complete core document.
type ProtocolControlEach struct {
	Select      string                `json:"select" jsonschema:"enum=node,enum=tool,enum=tool_result,enum=metadata,enum=usage,enum=error"`
	PathBinding string                `json:"pathBinding,omitempty"`
	Steps       []ProtocolControlStep `json:"steps"`
}

// ProtocolControlDiagnostic declares the observable consequence of a control
// change. Dynamic messages read the same pre-update input as the step's values.
type ProtocolControlDiagnostic struct {
	Kind        string      `json:"kind"`
	Attribution string      `json:"attribution,omitempty"`
	Path        string      `json:"path,omitempty"`
	Source      *Expression `json:"source,omitempty"`
	Reason      Expression  `json:"reason"`
	Code        IssueCode   `json:"code,omitempty"`
	Direction   Direction   `json:"direction,omitempty"`
	Stage       string      `json:"stage,omitempty"`
	Suggestion  string      `json:"suggestion,omitempty"`
}

type compiledControlStep struct {
	whenCode   runtimeExpression
	whenGuard  controlStepGuard
	updates    []compiledControlUpdate
	diagnostic *compiledControlDiagnostic
	shouldStop bool
	shouldOmit bool
	each       *compiledControlEach
	auxiliary  *ProtocolAuxiliaryDisposition
	layout     *compiledContentLayout
}

type compiledControlUpdate struct {
	code               runtimeExpression
	set                func(any, JSONOutput, *valueReader) error
	path               []string
	changesReasoning   bool
	changesStorageOnly bool
}

type compiledControlDiagnostic struct {
	declaration            controlDiagnosticInfo
	reasonCode, sourceCode runtimeExpression
}

// Authored reason/source programs live in their compiled plans. Runtime
// diagnostics retain only the metadata used to report their result.
type controlDiagnosticInfo struct {
	Kind, Attribution, Path string
	Code                    IssueCode
	Direction               Direction
	Stage, Suggestion       string
}

type modelControlOptions struct {
	CoreVersion int                        `json:"coreVersion"`
	Target      Identity                   `json:"target"`
	Policy      ProtocolModelPolicy        `json:"policy"`
	Expressions map[string]Expression      `json:"expressions,omitempty"`
	Source      *modelNormalizationOptions `json:"source,omitempty"`
	plan        *compiledModelPolicy
}

type modelNormalizationOptions struct {
	Source       Identity              `json:"source"`
	Steps        []ProtocolControlStep `json:"steps"`
	Checks       []ProtocolControlStep `json:"checks,omitempty"`
	Expressions  map[string]Expression `json:"expressions,omitempty"`
	steps        []compiledControlStep
	checks       []compiledControlStep
	bindingSlots int
}

func (source *modelNormalizationOptions) compile(compiler *expressionCompiler) error {
	var err error
	source.steps, err = compileControlSteps(source.Steps, compiler, "/mapping/modelPolicy/normalize", false)
	if err != nil {
		return err
	}
	source.checks, err = compileControlSteps(source.Checks, compiler, "/mapping/modelPolicy/normalizeChecks", true)
	source.bindingSlots = controlBindingSlots(source.steps, source.checks)
	return err
}

func controlBindingSlots(sequences ...[]compiledControlStep) int {
	count := 0
	for _, sequence := range sequences {
		for _, step := range sequence {
			if step.layout != nil {
				count = max(count, step.layout.bindingSlots)
			}
			if step.each != nil {
				count = max(count, step.each.pathSlot+1, controlBindingSlots(step.each.steps))
			}
			count = max(count, step.whenCode.bindingSlots())
			if step.diagnostic != nil {
				count = max(count, step.diagnostic.reasonCode.bindingSlots(), step.diagnostic.sourceCode.bindingSlots())
			}
			for _, update := range step.updates {
				count = max(count, update.code.bindingSlots())
			}
		}
	}
	return count
}

type modelControlExecution struct {
	plan               *compiledModelPolicy
	context            Value
	contextReader      *planObjectReader
	bindings           []JSONOutput
	rule               ConversionRule
	limits             Limits
	hasChanges         bool
	changedReasoning   bool
	stoppedProjection  bool
	validatedReasoning reasoningValidationStamp
}

// Only core validity is reused here. Model, binding and operation constraints
// still run after authored rules, against this execution's fixed context.
type reasoningValidationStamp struct {
	fields        [6]immutableSpan
	hasReasoning  bool
	isInterleaved bool
}

func stampReasoningValidation(reasoning *ReasoningIntent) reasoningValidationStamp {
	if reasoning == nil {
		return reasoningValidationStamp{}
	}
	scope := ""
	if controlPresent(reasoning.Effort) {
		scope = reasoning.EffortScope
	}
	return reasoningValidationStamp{hasReasoning: true, isInterleaved: reasoning.Interleaved, fields: [6]immutableSpan{
		spanIdentity(reasoning.Mode), spanIdentity(reasoning.Effort.raw), spanIdentity(scope),
		spanIdentity(reasoning.Budget.raw), spanIdentity(reasoning.Summary.raw), spanIdentity(reasoning.HistoryRetention.raw),
	}}
}

func compileControlSteps(steps []ProtocolControlStep, compiler *expressionCompiler, path string, isCheck bool) ([]compiledControlStep, error) {
	scope := controlCompileScope{expression: expressionScope{coreInput: reflect.TypeFor[Request]()}, whole: reflect.TypeFor[Request]()}
	return compileScopedControlSteps(steps, compiler, path, isCheck, scope, new(int))
}

func compileConversionControlSteps(steps []ProtocolControlStep, compiler *expressionCompiler, path string, root reflect.Type, frameUsage bool) ([]compiledControlStep, error) {
	canReadOperation := root == reflect.TypeFor[Response]() || root == reflect.TypeFor[Event]()
	scope := controlCompileScope{expression: expressionScope{coreInput: root, canReadFrameUsage: frameUsage, canReadOperation: canReadOperation}, whole: root, canSelect: true, canUseAuxiliary: root == reflect.TypeFor[Event]()}
	return compileScopedControlSteps(steps, compiler, path, false, scope, new(int))
}

func compileScopedControlSteps(steps []ProtocolControlStep, compiler *expressionCompiler, path string, isCheck bool, context controlCompileScope, count *int) ([]compiledControlStep, error) {
	if len(steps) > compiler.limits.Mutations {
		return nil, fmt.Errorf("%s: control step count exceeds mutation limit", path)
	}
	result := make([]compiledControlStep, 0, len(steps))
	scope, root := context.expression, context.expression.coreInput
	for index, declaration := range steps {
		at := fmt.Sprintf("%s/%d", path, index)
		*count = *count + 1
		if *count > compiler.limits.Mutations {
			return nil, fmt.Errorf("%s: complete control program exceeds mutation limit", path)
		}
		if isCheck && (len(declaration.Set) != 0 || declaration.Each != nil || declaration.Auxiliary != nil || declaration.Omit || declaration.Layout != nil) || len(declaration.Set) == 0 && declaration.Diagnostic == nil && !declaration.Stop && declaration.Each == nil && declaration.Auxiliary == nil && !declaration.Omit && declaration.Layout == nil {
			return nil, fmt.Errorf("%s: checks cannot change fields and every step must have an effect", at)
		}
		step := compiledControlStep{shouldStop: declaration.Stop, shouldOmit: declaration.Omit}
		if err := validateControlStepForm(declaration, context, at); err != nil {
			return nil, err
		}
		if declaration.Each != nil {
			var err error
			step.each, err = compileControlEach(*declaration.Each, compiler, at+"/each", context, count)
			if err != nil {
				return nil, err
			}
		}
		if declaration.Layout != nil {
			var err error
			step.layout, err = compileContentLayout(*declaration.Layout, compiler, at+"/layout", context, count)
			if err != nil {
				return nil, err
			}
		}
		if declaration.Auxiliary != nil {
			copy := *declaration.Auxiliary
			step.auxiliary = &copy
		}
		if declaration.When != nil {
			condition, err := compiler.compilePlan(*declaration.When, at+"/when", scope, 1)
			if err != nil {
				return nil, err
			}
			if !isAssignable(condition.expression.result, BooleanType) {
				return nil, fmt.Errorf("%s/when: condition must produce a boolean", at)
			}
			step.whenCode, err = compiler.compileRuntimeExpression(condition)
			if err != nil {
				return nil, err
			}
			step.whenGuard = compileControlStepGuard(condition, root)
		}
		for _, key := range sortedKeys(declaration.Set) {
			if context.isToolResult && key == "/children" && declaration.Set[key].Op != "omit" {
				return nil, fmt.Errorf("%s/set/%s: tool result content may only be explicitly consumed", at, escapePointer(key))
			}
			setter, kind, err := context.compileSetter(root, key)
			if err != nil {
				return nil, fmt.Errorf("%s/set/%s: %w", at, escapePointer(key), err)
			}
			program, err := compiler.compilePlan(declaration.Set[key], at+"/set/"+escapePointer(key), scope, 1)
			if err != nil {
				return nil, err
			}
			if !isAssignable(program.expression.result, kind) && !(kind == ObjectType && program.expression.result == NullType) {
				return nil, fmt.Errorf("%s/set/%s: update has the wrong core field type", at, escapePointer(key))
			}
			code, err := compiler.compileRuntimeExpression(program)
			if err != nil {
				return nil, err
			}
			pointer, _ := parsePointer(key)
			step.updates = append(step.updates, compiledControlUpdate{
				code:               code,
				set:                setter,
				path:               pointer,
				changesReasoning:   key == "/reasoning",
				changesStorageOnly: key == "/clientOutput/responsesStorage/effective" || key == "/clientOutput/responsesStorage/effectiveUnknown",
			})
		}
		if diagnostic := declaration.Diagnostic; diagnostic != nil {
			if diagnostic.Attribution != "" && diagnostic.Attribution != "source" && diagnostic.Attribution != "target" {
				return nil, fmt.Errorf("%s/diagnostic/attribution: expected source or target", at)
			}
			if !slices.Contains([]string{"normalize", "degrade", "reject", "invalid"}, diagnostic.Kind) {
				return nil, fmt.Errorf("%s/diagnostic/kind: unsupported control diagnostic", at)
			}
			if diagnostic.Source != nil && diagnostic.Path != "" {
				return nil, fmt.Errorf("%s/diagnostic: source and path are mutually exclusive", at)
			}
			if _, err := parsePointer(diagnostic.Path); err != nil {
				return nil, fmt.Errorf("%s/diagnostic/path: %w", at, err)
			}
			if diagnostic.Kind == "invalid" {
				if diagnostic.Attribution != "" {
					return nil, fmt.Errorf("%s/diagnostic: invalid results use their explicit direction", at)
				}
				if !slices.Contains(DiagnosticCatalog(), diagnostic.Code) || diagnostic.Stage == "" || diagnostic.Direction != "" && !slices.Contains(DirectionCatalog(), diagnostic.Direction) {
					return nil, fmt.Errorf("%s/diagnostic: invalid result requires a declared code and stage", at)
				}
			} else if diagnostic.Code != "" || diagnostic.Direction != "" || diagnostic.Stage != "" || diagnostic.Suggestion != "" {
				return nil, fmt.Errorf("%s/diagnostic: only invalid results override error classification", at)
			}
			reason, err := compiler.compilePlan(diagnostic.Reason, at+"/diagnostic/reason", scope, 1)
			if err != nil {
				return nil, err
			}
			if !isAssignable(reason.expression.result, StringType) {
				return nil, fmt.Errorf("%s/diagnostic/reason: message must be a string", at)
			}
			step.diagnostic = &compiledControlDiagnostic{declaration: controlDiagnosticInfo{
				Kind: diagnostic.Kind, Attribution: diagnostic.Attribution, Path: diagnostic.Path,
				Code: diagnostic.Code, Direction: diagnostic.Direction, Stage: diagnostic.Stage, Suggestion: diagnostic.Suggestion}}
			step.diagnostic.reasonCode, err = compiler.compileRuntimeExpression(reason)
			if err != nil {
				return nil, err
			}
			if diagnostic.Source != nil {
				source, err := compiler.compilePlan(*diagnostic.Source, at+"/diagnostic/source", scope, 1)
				if err != nil {
					return nil, err
				}
				if !isAssignable(source.expression.result, StringType) {
					return nil, fmt.Errorf("%s/diagnostic/source: location must be a string pointer", at)
				}
				step.diagnostic.sourceCode, err = compiler.compileRuntimeExpression(source)
				if err != nil {
					return nil, err
				}
			}
		}
		result = append(result, step)
	}
	return result, nil
}

func compileControlSetter(path string) (func(*Request, JSONOutput, *valueReader) error, JSONType, error) {
	if path == "/clientOutput/responsesStorage/effective" || path == "/clientOutput/responsesStorage/effectiveUnknown" {
		return compileStorageControlSetter(path), BooleanType, nil
	}
	pointer, err := parsePointer(path)
	if err != nil {
		return nil, "", err
	}
	if len(pointer) == 2 && pointer[0] == "parameters" {
		name := pointer[1]
		return func(request *Request, output JSONOutput, reader *valueReader) error {
			if output.IsZero() {
				delete(request.Parameters, name)
				return nil
			}
			var value Value
			if err := assignCoreValue(output, &value, reader); err != nil {
				return err
			}
			if request.Parameters == nil {
				request.Parameters = Object{}
			}
			request.Parameters[name] = value
			return nil
		}, AnyType, nil
	}
	if path == "/outputLimitDefault" {
		return func(request *Request, output JSONOutput, reader *valueReader) error {
			value, err := readPlannedBoolean(output)
			if err == nil {
				request.OutputLimitDefault = value
			}
			return err
		}, BooleanType, nil
	}
	if path == "/reasoning" {
		return func(request *Request, output JSONOutput, reader *valueReader) error {
			request.Reasoning = nil
			if output.IsZero() {
				return nil
			}
			return writeCoreReasoningIntentPointer(output, &request.Reasoning, reader)
		}, ObjectType, nil
	}
	if path == "/toolChoice" {
		return func(request *Request, output JSONOutput, _ *valueReader) error {
			if output.IsZero() {
				request.ToolChoice = Value{}
				return nil
			}
			encoded, err := output.Encode(context.Background())
			if err != nil {
				return err
			}
			request.ToolChoice = encoded
			return nil
		}, ObjectType, nil
	}
	return nil, "", fmt.Errorf("request controls cannot write %s", path)
}

func compileStorageControlSetter(path string) func(*Request, JSONOutput, *valueReader) error {
	selectField := func(storage *ResponsesStorageIntent) *bool { return &storage.Effective }
	if path == "/clientOutput/responsesStorage/effectiveUnknown" {
		selectField = func(storage *ResponsesStorageIntent) *bool { return &storage.EffectiveUnknown }
	}
	return func(request *Request, output JSONOutput, _ *valueReader) error {
		if request.ClientOutput == nil || request.ClientOutput.ResponsesStorage == nil {
			return &declaredRejectionError{diagnostic: RejectDiagnostic{Code: InvalidInput, Path: "/clientOutput/responsesStorage"}, reason: "storage disposition requires an existing source intent"}
		}
		value, err := readPlannedBoolean(output)
		if err == nil {
			*selectField(request.ClientOutput.ResponsesStorage) = value
		}
		return err
	}
}

func compileModelControlOptions(raw Value, limits Limits) (conversionOption, error) {
	var options modelControlOptions
	if err := decodeContract(raw.Bytes(), &options); err != nil {
		return conversionOption{}, err
	}
	if options.CoreVersion != ProtocolCoreVersion || options.Target.DefinitionID == "" || len(options.Policy.Steps) == 0 {
		return conversionOption{}, fmt.Errorf("model controls require a core version, target and nonempty steps")
	}
	compiler := &expressionCompiler{limits: limits, references: options.Expressions, resolving: map[string]bool{}, used: map[string]bool{}}
	plan, err := compileModelPolicy(&options.Policy, compiler)
	if err != nil {
		return conversionOption{}, err
	}
	options.plan = plan
	if options.Source != nil {
		if options.Source.Source.DefinitionID == "" {
			return conversionOption{}, fmt.Errorf("model normalization requires its source identity")
		}
		sourceCompiler := &expressionCompiler{limits: limits, references: options.Source.Expressions, resolving: map[string]bool{}, used: map[string]bool{}}
		if err := options.Source.compile(sourceCompiler); err != nil {
			return conversionOption{}, err
		}
		sourceCompiler.releaseGraph()
		options.Source.Steps, options.Source.Checks, options.Source.Expressions = nil, nil, nil
	}
	compiler.releaseGraph()
	options.Policy, options.Expressions = ProtocolModelPolicy{}, nil
	return conversionOption{raw: raw, value: options}, nil
}

func (conversion *CompiledConversion) applyModelControls(ctx context.Context, request *Request, route ConversionContext, rule ConversionRule, sink *DiagnosticSink) (*modelControlExecution, error) {
	options, err := readConversionOption[modelControlOptions](conversion, rule)
	if err != nil {
		return nil, err
	}
	if options.Target != route.Target || request.SchemaVersion != options.CoreVersion {
		return nil, candidateFailure(streamIssue(InvalidInput, "/modelPolicy", "model controls do not match the selected target"))
	}
	bindings := options.plan.bindingSlots
	if options.Source != nil {
		bindings = max(bindings, options.Source.bindingSlots)
	}
	execution := &modelControlExecution{plan: options.plan, bindings: make([]JSONOutput, bindings), rule: rule, limits: conversion.phaseLimits(ctx, ConversionRequest)}
	if options.Source != nil {
		if options.Source.Source != route.Source {
			return nil, streamIssue(InvalidInput, "/modelPolicy/source", "model normalization does not match the selected source")
		}
		if err := execution.bindContext(request, route, nil); err != nil {
			return nil, err
		}
		if err := execution.apply(ctx, conversion, request, route, sink, options.Source.steps, false); err != nil {
			return nil, err
		}
	}
	if err := ValidateReasoningIntent(request.Reasoning); err != nil {
		return nil, err
	}
	if options.Source != nil && execution.changedReasoning {
		if err := execution.apply(ctx, conversion, request, route, sink, options.Source.checks, false); err != nil {
			return nil, err
		}
	}
	capability, err := options.plan.resolveReasoning(ctx, route.Model, route.Reasoning, conversion.limits)
	if err != nil {
		return nil, err
	}
	if err := execution.bindContext(request, route, &capability); err != nil {
		return nil, err
	}
	execution.changedReasoning = false
	if err := execution.apply(ctx, conversion, request, route, sink, options.plan.steps, true); err != nil {
		return nil, err
	}
	if execution.changedReasoning {
		if err := ValidateReasoningIntent(request.Reasoning); err != nil {
			return nil, candidateFailure(err)
		}
	}
	if !execution.stoppedProjection && request.Reasoning != nil {
		if err := execution.apply(ctx, conversion, request, route, sink, options.plan.renderChecks, false); err != nil {
			return nil, candidateFailure(err)
		}
	}
	execution.validatedReasoning = stampReasoningValidation(request.Reasoning)
	return execution, nil
}

func (execution *modelControlExecution) bindContext(request *Request, route ConversionContext, capability *ReasoningCapabilities) error {
	contextValue, err := EncodeValue(struct {
		Model               string                 `json:"model"`
		Capability          *ReasoningCapabilities `json:"capability,omitempty"`
		IsSameWire          bool                   `json:"isSameWire"`
		IsAgent             bool                   `json:"isAgent"`
		HasTools            bool                   `json:"hasTools"`
		InterleavedThinking bool                   `json:"interleavedThinking"`
	}{route.Model, capability, route.Source.Family == route.Target.Family && route.Source.WireVersion == route.Target.WireVersion, request.Source == AgentIdentity(), len(request.Tools) != 0, route.InterleavedThinking})
	if err != nil {
		return err
	}
	execution.context, execution.contextReader = contextValue, &planObjectReader{root: spanIdentity(contextValue.raw)}
	return nil
}

func (execution *modelControlExecution) validateFinalCore(request *Request) error {
	if stampReasoningValidation(request.Reasoning) == execution.validatedReasoning {
		return nil
	}
	return ValidateReasoningIntent(request.Reasoning)
}

func (execution *modelControlExecution) apply(ctx context.Context, conversion *CompiledConversion, request *Request, route ConversionContext, sink *DiagnosticSink, steps []compiledControlStep, isProjection bool) error {
	read := func(pointer []string) (JSONOutput, error) { return readCoreRequest(*request, pointer, nil) }
	reader := &valueReader{}
	state := evaluation{ctx: ctx, coreRequest: request, inputReader: read, rootReader: read, context: execution.context, valueReader: reader, objectReader: execution.contextReader, bindings: execution.bindings, budget: &evaluationBudget{limits: execution.limits, stepLimit: execution.limits.Nodes}}
	result, err := applyControlSteps(state, conversion, request, route, execution.rule, sink, steps, nil)
	execution.hasChanges = execution.hasChanges || result.hasChanges
	execution.changedReasoning = execution.changedReasoning || result.changedReasoning
	execution.stoppedProjection = execution.stoppedProjection || isProjection && result.shouldStop
	return err
}

// --- package_model_policy.go ---

type ProtocolModelPolicy struct {
	Reasoning Expression `json:"reasoning"`
	// Steps applies the target's ordered dispositions and field updates.
	Steps []ProtocolControlStep `json:"steps,omitempty"`
	// Checks rechecks target constraints after later user conversion rules.
	Checks []ProtocolControlStep `json:"checks,omitempty"`
	// RenderChecks guards target representation after core validity is known.
	RenderChecks []ProtocolControlStep `json:"renderChecks,omitempty"`
	// Normalize applies source-owned dispositions before target capability selection.
	Normalize []ProtocolControlStep `json:"normalize,omitempty"`
	// NormalizeChecks validates only intent produced by Normalize.
	NormalizeChecks []ProtocolControlStep `json:"normalizeChecks,omitempty"`
}

type compiledModelPolicy struct {
	reasoning     runtimeExpression
	profiles      map[Value]ReasoningCapabilities
	steps         []compiledControlStep
	checks        []compiledControlStep
	renderChecks  []compiledControlStep
	bindingSlots  int
	conversion    Value
	options       modelControlOptions
	normalization *modelNormalizationOptions
	resolvedCache sync.Map
}

func (compiled *Compiled) compileModelPolicy(policy *ProtocolModelPolicy, expressions *expressionCompiler) error {
	if policy == nil {
		return nil
	}
	references := map[string]Expression{}
	previous := expressions.mappingReferences
	expressions.mappingReferences = references
	defer func() { expressions.mappingReferences = previous }()
	model, err := compileModelPolicy(policy, expressions)
	if err != nil {
		return err
	}
	if len(policy.Steps) != 0 {
		model.options = modelControlOptions{CoreVersion: compiled.CoreVersion(), Target: compiled.identity, Policy: *policy, Expressions: references}
		model.options.Policy.Normalize, model.options.Policy.NormalizeChecks = nil, nil
		model.conversion, err = EncodeValue(model.options)
		if err != nil {
			return err
		}
	}
	if len(policy.Normalize) != 0 || len(policy.NormalizeChecks) != 0 {
		source := &modelNormalizationOptions{Source: compiled.identity, Steps: policy.Normalize, Checks: policy.NormalizeChecks, Expressions: map[string]Expression{}}
		expressions.mappingReferences = source.Expressions
		if err := source.compile(expressions); err != nil {
			return err
		}
		model.normalization = source
	}
	compiled.packagePlan.modelPolicy = model
	return nil
}

func compileModelPolicy(policy *ProtocolModelPolicy, expressions *expressionCompiler) (*compiledModelPolicy, error) {
	input := &ValueSchema{Type: StringType}
	plan, err := expressions.compilePlan(policy.Reasoning, "/mapping/modelPolicy/reasoning", expressionScope{input: input, root: input}, 1)
	if err != nil {
		return nil, err
	}
	code, err := expressions.compileRuntimeExpression(plan)
	if err != nil {
		return nil, err
	}
	model := &compiledModelPolicy{reasoning: code, profiles: map[Value]ReasoningCapabilities{}}
	if err := model.collectProfiles(plan); err != nil {
		return nil, err
	}
	model.steps, err = compileControlSteps(policy.Steps, expressions, "/mapping/modelPolicy/steps", false)
	if err == nil {
		model.checks, err = compileControlSteps(policy.Checks, expressions, "/mapping/modelPolicy/checks", true)
	}
	if err == nil {
		model.renderChecks, err = compileControlSteps(policy.RenderChecks, expressions, "/mapping/modelPolicy/renderChecks", true)
	}
	model.bindingSlots = controlBindingSlots(model.steps, model.checks, model.renderChecks)
	return model, err
}

func (model *compiledModelPolicy) collectProfiles(plan *compiledOutputPlan) error {
	if plan == nil {
		return fmt.Errorf("model reasoning policy requires an explicit result for every branch")
	}
	switch plan.expression.op {
	case "let":
		return model.collectProfiles(plan.body)
	case "if":
		if err := model.collectProfiles(plan.then); err != nil {
			return err
		}
		return model.collectProfiles(plan.otherwise)
	case "choose":
		for _, name := range sortedKeys(plan.collections.cases) {
			if err := model.collectProfiles(plan.collections.cases[name]); err != nil {
				return err
			}
		}
		return model.collectProfiles(plan.otherwise)
	case "literal":
		var capability ReasoningCapabilities
		if err := decodeContract(plan.expression.value.Bytes(), &capability); err != nil {
			return fmt.Errorf("%s: %w", plan.expression.path, err)
		}
		if err := capability.Validate(); err != nil {
			return fmt.Errorf("%s: %w", plan.expression.path, err)
		}
		model.profiles[plan.expression.value] = capability
		return nil
	default:
		return fmt.Errorf("%s: model policy results must select declared literal capability profiles", plan.expression.path)
	}
}

// ResolveModelReasoning evaluates the selected revision's model policy. An
// explicit binding replaces the inferred capability as a whole. Unconfigured
// packages remain unknown; family labels never select an installed codec.
func (compiled *Compiled) ResolveModelReasoning(ctx context.Context, model string, bound *ReasoningCapabilities) (ReasoningCapabilities, error) {
	if err := ctx.Err(); err != nil {
		return ReasoningCapabilities{}, err
	}
	policy := compiled.packagePlan.modelPolicy
	return policy.resolveReasoning(ctx, model, bound, compiled.limits)
}

func (policy *compiledModelPolicy) resolveReasoning(ctx context.Context, model string, bound *ReasoningCapabilities, limits Limits) (ReasoningCapabilities, error) {
	if bound != nil {
		if err := bound.Validate(); err != nil {
			return ReasoningCapabilities{}, err
		}
		return cloneReasoningCapability(*bound), nil
	}
	if policy == nil {
		return ReasoningCapabilities{Kind: "unknown"}, nil
	}
	if cached, ok := policy.resolvedCache.Load(model); ok {
		return cloneReasoningCapability(cached.(ReasoningCapabilities)), nil
	}
	input := StringValue(model)
	output, err := policy.reasoning.evaluate(evaluation{ctx: ctx, input: input, root: input, budget: &evaluationBudget{limits: limits, stepLimit: limits.Nodes}})
	if err != nil {
		return ReasoningCapabilities{}, err
	}
	resolved := policy.profiles[output]
	policy.resolvedCache.Store(model, resolved)
	return cloneReasoningCapability(resolved), nil
}

func cloneReasoningCapability(capability ReasoningCapabilities) ReasoningCapabilities {
	capability.Levels = slices.Clone(capability.Levels)
	capability.DisabledLevels = slices.Clone(capability.DisabledLevels)
	capability.BetweenToolsLevels = slices.Clone(capability.BetweenToolsLevels)
	return capability
}

// --- package_models.go ---

func (compiled *Compiled) compilePackageModelMappings(spec ProtocolSpec, mapping ProtocolMapping, wireSpec compiledProtocolSpec, expressions *expressionCompiler) error {
	for _, name := range sortedKeys(spec.Operations) {
		operation := spec.Operations[name]
		if operation.Kind != "models" {
			continue
		}
		binding := mapping.Operations[name]
		entry, err := compileOperationProgram(name, "decodeModels", operation.Response, *binding.DecodeModels,
			wireSpec.resolvedDocuments[operation.Response].Schema, &modelPageSchema, wireSpec, expressions)
		if err != nil {
			return err
		}
		if compiled.modelMappings == nil {
			compiled.modelMappings = map[string]compiledOperationProgram{}
			compiled.packagePlan.modelContracts = map[string]compiledWireContract{}
		}
		compiled.modelMappings[name] = entry
		compiled.packagePlan.modelContracts[name] = wireSpec.documents[operation.Response]
		if binding.EncodeModels != nil {
			document := operation.Models.ClientDocument
			entry, err := compileOperationProgram(name, "encodeModels", document, *binding.EncodeModels,
				&modelPageSchema, wireSpec.resolvedDocuments[document].Schema, wireSpec, expressions)
			if err != nil {
				return err
			}
			if compiled.modelEncoders == nil {
				compiled.modelEncoders = map[string]compiledOperationProgram{}
				compiled.packagePlan.modelClientContracts = map[string]compiledWireContract{}
			}
			compiled.modelEncoders[name] = entry
			compiled.packagePlan.modelClientContracts[name] = wireSpec.documents[document]
		}
	}
	if err := compiled.prepareModelEvidence(mapping.ModelSamples); err != nil {
		return fmt.Errorf("/mapping/modelSamples: %w", err)
	}
	return nil
}

func compileOperationProgram(operation, field, document string, program Expression, input, output *ValueSchema, wireSpec compiledProtocolSpec, expressions *expressionCompiler) (compiledOperationProgram, error) {
	path := "/mapping/operations/" + escapePointer(operation) + "/" + field
	references := map[string]Expression{}
	expressions.mappingReferences = references
	plan, err := expressions.compilePlan(program, path, expressionScope{input: input, root: input}, 1)
	expressions.mappingReferences = nil
	if err != nil {
		return compiledOperationProgram{}, err
	}
	if err := checkExpressionOutput(plan.expression, output, expressions.limits); err != nil {
		return compiledOperationProgram{}, fmt.Errorf("%s: %w", path, err)
	}
	identity, err := EncodeValue(struct {
		CompilerVersion string                `json:"compilerVersion"`
		Field           string                `json:"field"`
		Document        string                `json:"document"`
		WireHash        string                `json:"wireHash"`
		Program         Expression            `json:"program"`
		References      map[string]Expression `json:"references"`
	}{CompilerVersion, field, document, wireSpec.documentHashes[document], program, references})
	if err != nil {
		return compiledOperationProgram{}, err
	}
	return compileDocumentOperation(plan, hashValue(identity), expressions.limits)
}

// CanEncodeModelPage reports whether the operation declares a client catalog.
// Upstream discovery alone does not expose a local catalog endpoint.
func (compiled *Compiled) CanEncodeModelPage(operation string) bool {
	_, exists := compiled.modelEncoders[operation]
	return exists
}

// EncodeModelPage renders a host catalog with the pinned operation's Mapping
// and validates its final client document. It never calls a provider or codec.
func (compiled *Compiled) EncodeModelPage(ctx context.Context, operation string, page ModelPage) (Value, error) {
	mapping, exists := compiled.modelEncoders[operation]
	if !exists {
		return Value{}, operationMetadataError("/operations/"+escapePointer(operation), "operation has no declared client catalog encoder")
	}
	if err := compiled.validateModelPage(operation, page); err != nil {
		return Value{}, compiled.mappingError(EncodeResponse, err)
	}
	input, err := EncodeValue(page)
	if err != nil {
		return Value{}, err
	}
	path := "/mapping/operations/" + escapePointer(operation) + "/encodeModels"
	return compiled.executePackageOperationPlan(ctx, mapping, EncodeResponse, path, input, Value{raw: "null"}, compiledWireContract{}, compiled.packagePlan.modelClientContracts[operation], EvaluationContext{})
}

// A model page has its own output contract, not Request/Response schemaVersion
// or native replay. It still uses the shared wire validator and expression plan.
func (compiled *Compiled) executePackageModelMapping(ctx context.Context, operation string, mapping compiledOperationProgram, input Value) (Value, error) {
	path := "/mapping/operations/" + escapePointer(operation) + "/decodeModels"
	return compiled.executePackageOperationPlan(ctx, mapping, DecodeResponse, path, input, Value{raw: "null"}, compiled.packagePlan.modelContracts[operation], compiledWireContract{}, EvaluationContext{})
}

// --- package_operation.go ---

type compiledOperationProgram struct {
	program        runtimeExpression
	definitionHash string
}

func compileDocumentOperation(plan *compiledOutputPlan, hash string, limits Limits) (compiledOperationProgram, error) {
	program, err := compileRuntimeExpression(plan, limits)
	return compiledOperationProgram{program: program, definitionHash: hash}, err
}

// Auxiliary operation values have their own contracts, not core response
// schemaVersion or Native. A bound wire contract includes the whole-value budget.
func (compiled *Compiled) executePackageOperationPlan(ctx context.Context, mapping compiledOperationProgram, direction Direction, path string, input, contextValue Value, source, target compiledWireContract, options EvaluationContext) (Value, error) {
	fail := func(err error) (Value, error) {
		return Value{}, compiled.mappingError(direction, locateMappingError(path, err))
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if source.contextValidator != nil {
		if err := source.contextValidator.validate(ctx, direction, input, compiled.limits); err != nil {
			return Value{}, compiled.runtimeError(direction, err)
		}
	} else if err := checkResourceValue(input, compiled.limits, "mapping_input"); err != nil {
		return fail(err)
	}
	state := evaluation{ctx: ctx, input: input, root: input, context: contextValue, runtime: bindEvaluationRuntime(compiled, direction, options),
		valueReader: requestValueReader(input), objectReader: newPlanObjectReader(input, mapping.program.rootObjectReads()),
		budget: &evaluationBudget{limits: compiled.limits, stepLimit: compiled.limits.Nodes}}
	state.observeDocument(ctx, direction)
	output, err := mapping.program.evaluate(state)
	if err != nil {
		return fail(err)
	}
	if output.IsZero() {
		return fail(fmt.Errorf("mapping omitted its entire output"))
	}
	if target.contextValidator != nil {
		if err := target.contextValidator.validate(ctx, direction, output, compiled.limits); err != nil {
			return Value{}, compiled.runtimeError(direction, err)
		}
	} else if err := checkResourceValue(output, compiled.limits, "mapping_output"); err != nil {
		return fail(err)
	}
	return output, nil
}

// --- package_owner_effect.go ---

const (
	metadataScope = "metadata"
	nodeScope     = "node"
)

func isOwnerEffectScope(scope string) bool {
	return scope == metadataScope || scope == nodeScope
}

func validateOwnerEffect(direction Direction, effect ProtocolSemanticEffect) error {
	if isPackageDecodeDirection(direction) || effect.Kind != "reject" || effect.When == nil {
		return fmt.Errorf("owner scope requires an encode rejection with a local condition")
	}
	if effect.Scope == metadataScope && effect.Path != "" || effect.Target != "" || effect.Layout != nil || effect.ValueMapping != nil || !effect.Default.IsZero() || effect.Severity != "" {
		return fmt.Errorf("owner rejection cannot declare target, layout, default or severity; metadata selects its own diagnostic path")
	}
	return nil
}

func (state evaluation) readCoreDocument(direction Direction) (any, error) {
	input := JSONLeaf(state.input)
	switch direction {
	case EncodeRequest:
		return decodeCoreRequestOutputWithin(input, state.valueReader)
	case EncodeResponse:
		return decodeCoreResponseOutputWithin(input, state.valueReader)
	default:
		return decodeCoreEventOutputWithin(input, state.valueReader)
	}
}

// Each rejection observes every owner, including nested history and terminal
// snapshots. A disabled conversion rule cannot make encoding discard the field.
func (compiled *Compiled) checkOwnerEffect(direction Direction, state evaluation, effect compiledSemanticEffect, provenance *provenanceReadMemo) error {
	document := state.coreDocument
	if effect.scope == nodeScope {
		reader := coreReadContext{cache: state.cache, provenance: provenance}
		return visitOwnerRegions(state, document, effect.regions, func(node *Node, path string) error {
			read := func(pointer []string) (JSONOutput, error) { return reader.readNode(*node, pointer) }
			return compiled.checkSelectedOwner(direction, state, effect, read, path+effect.path)
		}, nil)
	}
	metadata := func(fields *[]ResponseMetadata, path string) error {
		for index, field := range *fields {
			read := func(pointer []string) (JSONOutput, error) {
				return readCoreResponseMetadata(field, pointer, state.cache)
			}
			location := field.Path
			if location == "" {
				location = path + "/" + strconv.Itoa(index)
			}
			if err := compiled.checkSelectedOwner(direction, state, effect, read, location); err != nil {
				return err
			}
		}
		return nil
	}
	return visitOwnerRegions(state, document, effect.regions, func(node *Node, path string) error {
		return metadata(&node.Metadata, path+"/metadata")
	}, metadata)
}

func (compiled *Compiled) formatOwnerRejection(direction Direction, effect compiledSemanticEffect, path string) error {
	failure := compiled.packageEffectError(direction, effect, effect.reason, nil)
	issue := &failure.Issues[0]
	issue.Path = path
	if diagnostic := effect.diagnostic; diagnostic != nil {
		issue.Code, issue.Stage, issue.Suggestion = diagnostic.Code, diagnostic.Stage, diagnostic.Suggestion
	}
	return failure
}

func (compiled *Compiled) checkSelectedOwnerFast(direction Direction, local *evaluation, effect compiledSemanticEffect, read func([]string) (JSONOutput, error), path string) error {
	local.inputReader = read
	local.rootReader = read
	condition, err := effect.evaluateConditionPlanned(local)
	if err != nil {
		return err
	}
	shouldReject, err := readPlannedBoolean(condition.output)
	if err != nil {
		return compiled.packageEffectError(direction, effect, "owner condition must produce a boolean", err)
	}
	if !shouldReject {
		return nil
	}
	return compiled.formatOwnerRejection(direction, effect, path)
}

func (compiled *Compiled) checkSelectedOwner(direction Direction, state evaluation, effect compiledSemanticEffect, read func([]string) (JSONOutput, error), path string) error {
	local := evaluation{ctx: state.ctx, inputReader: read, rootReader: read, budget: state.budget, valueReader: state.valueReader, useEffectInstructions: state.useEffectInstructions}
	if local.useEffectInstructions {
		local.observeDocument(local.ctx, direction)
	}
	return compiled.checkSelectedOwnerFast(direction, &local, effect, read, path)
}

// --- package_owner_regions.go ---

type ownerRegions uint8

const (
	ownerMetadata ownerRegions = 1 << iota
	ownerContent
	ownerItem
	ownerResponseMetadata
	ownerResponseContent
	ownerRequestContent
)

type ownerRegion struct {
	path string
	mask ownerRegions
}

func ownerRegionCatalog(direction Direction, scope string) []ownerRegion {
	content := ownerRegion{"/content", ownerContent}
	metadata := ownerRegion{"/metadata", ownerMetadata}
	switch direction {
	case EncodeRequest:
		return []ownerRegion{content}
	case EncodeResponse:
		if scope == metadataScope {
			return []ownerRegion{metadata, content}
		}
		return []ownerRegion{content}
	case EncodeEvent, EncodeUpstreamEvent:
		item := ownerRegion{"/item", ownerItem}
		responseContent := ownerRegion{"/response/content", ownerResponseContent}
		requestContent := ownerRegion{"/request/content", ownerRequestContent}
		if scope == metadataScope {
			return []ownerRegion{metadata, item, {"/response/metadata", ownerResponseMetadata}, responseContent, requestContent}
		}
		return []ownerRegion{item, responseContent, requestContent}
	}
	return nil
}

func compileOwnerRegions(direction Direction, effect ProtocolSemanticEffect, path string, compiler *expressionCompiler) (ownerRegions, error) {
	if !isOwnerEffectScope(effect.Scope) {
		if effect.Regions != nil {
			return 0, locateMappingError(path+"/regions", fmt.Errorf("%s/regions: regions require a node or metadata rejection", path))
		}
		return 0, nil
	}
	catalog := ownerRegionCatalog(direction, effect.Scope)
	regions := effect.Regions
	if regions == nil && (compiler.regionMigration != nil || !compiler.packageRegions) {
		for _, region := range catalog {
			regions = append(regions, region.path)
		}
		if compiler.regionMigration != nil {
			compiler.regionMigration.regions[path+"/regions"] = regions
		}
	}
	if len(regions) == 0 {
		return 0, locateMappingError(path+"/regions", fmt.Errorf("%s/regions: requires explicit Core2 owner regions", path))
	}
	var mask ownerRegions
	for index, name := range regions {
		for len(catalog) != 0 && catalog[0].path != name {
			catalog = catalog[1:]
		}
		if len(catalog) == 0 {
			location := fmt.Sprintf("%s/regions/%d", path, index)
			return 0, locateMappingError(location, fmt.Errorf("%s: %q is not an ordered, unique Core2 region for %s %s", location, name, direction, effect.Scope))
		}
		mask |= catalog[0].mask
		catalog = catalog[1:]
	}
	return mask, nil
}

func visitOwnerRegions(state evaluation, document any, mask ownerRegions, node func(*Node, string) error, metadata func(*[]ResponseMetadata, string) error) error {
	visitNodes := func(region ownerRegions, nodes []Node, path string) error {
		if mask&region == 0 {
			return nil
		}
		return visitControlNodeSlice(state, nodes, path, node)
	}
	visitMetadata := func(region ownerRegions, fields *[]ResponseMetadata, path string) error {
		if mask&region == 0 || metadata == nil {
			return nil
		}
		return metadata(fields, path)
	}
	switch current := document.(type) {
	case *Request:
		return visitNodes(ownerContent, current.Content, "/content")
	case *Response:
		if err := visitMetadata(ownerMetadata, &current.Metadata, "/metadata"); err != nil {
			return err
		}
		return visitNodes(ownerContent, current.Content, "/content")
	case *Event:
		if err := visitMetadata(ownerMetadata, &current.Metadata, "/metadata"); err != nil {
			return err
		}
		if current.Item != nil && mask&ownerItem != 0 {
			if err := visitControlNode(state, current.Item, "/item", node); err != nil {
				return err
			}
		}
		if current.Response != nil {
			if err := visitMetadata(ownerResponseMetadata, &current.Response.Metadata, "/response/metadata"); err != nil {
				return err
			}
			if err := visitNodes(ownerResponseContent, current.Response.Content, "/response/content"); err != nil {
				return err
			}
		}
		if current.Request != nil {
			return visitNodes(ownerRequestContent, current.Request.Content, "/request/content")
		}
		return nil
	}
	panic("compiled owner selector received a different core type")
}

// --- package_owner_walk.go ---

type ownerEffectVerdict struct {
	effect *compiledSemanticEffect
	budget evaluationBudget
	failed bool
}

func (compiled *Compiled) evaluateOwnerEffects(direction Direction, state evaluation, provenance *provenanceReadMemo) []ownerEffectVerdict {
	effects := compiled.packagePlan.effects[direction]
	count := 0
	for _, effect := range effects {
		if isOwnerEffectScope(effect.scope) {
			count++
		}
	}
	verdicts := make([]ownerEffectVerdict, 0, count)
	var nodeRegions, metadataRegions ownerRegions
	for index := range effects {
		effect := &effects[index]
		if isOwnerEffectScope(effect.scope) {
			budget := *state.budget
			budget.steps, budget.walkNodes = 0, 0
			budget.nextCancelCheck = 0
			verdicts = append(verdicts, ownerEffectVerdict{effect: effect, budget: budget})
			nodeRegions |= effect.regions
			if effect.scope == metadataScope {
				metadataRegions |= effect.regions
			}
		}
	}
	reader := coreReadContext{cache: state.cache, provenance: provenance}
	var selectedNode *Node
	var selectedMetadata ResponseMetadata
	readNode := func(pointer []string) (JSONOutput, error) { return reader.readNode(*selectedNode, pointer) }
	readMetadata := func(pointer []string) (JSONOutput, error) {
		return readCoreResponseMetadata(selectedMetadata, pointer, state.cache)
	}
	local := evaluation{ctx: state.ctx, valueReader: state.valueReader, cache: state.cache, coreReader: reader, useCoreSlots: true}
	rt := vmRuntimePool.Get().(*vmRuntime)
	defer vmRuntimePool.Put(rt)
	remaining := state.budget.stepLimit
	if remaining == 0 {
		remaining = state.budget.limits.Nodes
	}
	remaining -= state.budget.steps
	incomplete := false
	check := func(index int, read func([]string) (JSONOutput, error)) {
		verdict := &verdicts[index]
		if verdict.failed || incomplete {
			return
		}
		if remaining <= 0 {
			incomplete = true
			return
		}
		local.budget, local.inputReader, local.rootReader = &verdict.budget, read, read
		// Speculation itself shares the original remaining step allowance. It
		// cannot multiply the work budget by the number of owner effects.
		before := local.budget.steps
		local.budget.stepLimit = before + remaining
		reject, err := verdict.effect.whenCode.evalBoolWithRuntime(rt, local)
		remaining -= local.budget.steps - before
		if remaining < 0 {
			incomplete = true
		}
		verdict.failed = err != nil || reject
	}
	metadata := func(region ownerRegions, fields []ResponseMetadata) {
		if metadataRegions&region == 0 {
			return
		}
		for i := range fields {
			selectedMetadata = fields[i]
			local.coreDocument = &fields[i]
			for index := range verdicts {
				if verdicts[index].effect.scope == metadataScope && verdicts[index].effect.regions&region != 0 {
					check(index, readMetadata)
				}
			}
		}
	}
	var walk func(ownerRegions, []Node)
	var node func(ownerRegions, *Node)
	node = func(region ownerRegions, current *Node) {
		if incomplete || nodeRegions&region == 0 {
			return
		}
		selectedNode = current
		local.coreDocument = current
		for index := range verdicts {
			effect := verdicts[index].effect
			if verdicts[index].failed || effect.regions&region == 0 {
				continue
			}
			if remaining <= 0 {
				incomplete = true
				return
			}
			remaining--
			local.budget = &verdicts[index].budget
			local.budget.stepLimit = local.budget.steps + remaining + 1
			if err := local.advance(); err != nil {
				verdicts[index].failed = true
				continue
			}
			if effect.scope == nodeScope {
				check(index, readNode)
			}
		}
		metadata(region, current.Metadata)
		walk(region, current.Children)
		walk(region, current.ReasoningContent)
	}
	walk = func(region ownerRegions, nodes []Node) {
		if nodeRegions&region == 0 {
			return
		}
		for index := range nodes {
			if incomplete {
				return
			}
			node(region, &nodes[index])
		}
	}
	switch document := state.coreDocument.(type) {
	case *Request:
		walk(ownerContent, document.Content)
	case *Response:
		metadata(ownerMetadata, document.Metadata)
		walk(ownerContent, document.Content)
	case *Event:
		metadata(ownerMetadata, document.Metadata)
		if document.Item != nil {
			node(ownerItem, document.Item)
		}
		if document.Response != nil {
			metadata(ownerResponseMetadata, document.Response.Metadata)
			walk(ownerResponseContent, document.Response.Content)
		}
		if document.Request != nil {
			walk(ownerRequestContent, document.Request.Content)
		}
	default:
		panic("compiled owner selector received a different core type")
	}
	if incomplete {
		// No partial success is reusable. Declaration-major replay reports the
		// precise original failure instead of exposing a speculative limit.
		for index := range verdicts {
			verdicts[index].failed = true
		}
	}
	return verdicts
}

func (verdict ownerEffectVerdict) commit(state *evaluation) bool {
	budget := state.budget
	stepLimit := budget.stepLimit
	if stepLimit == 0 {
		stepLimit = budget.limits.Nodes
	}
	if verdict.failed || verdict.budget.steps > stepLimit-budget.steps || verdict.budget.walkNodes > budget.limits.Nodes-budget.walkNodes {
		return false
	}
	budget.steps += verdict.budget.steps
	budget.walkNodes += verdict.budget.walkNodes
	budget.hasReadOutputStream = budget.hasReadOutputStream || verdict.budget.hasReadOutputStream
	return true
}

// --- package_projection.go ---

func isRequestProjectionScope(scope string) bool {
	return scope == cacheIntentScope || scope == requestFieldScope
}

func validateSemanticEffectScope(direction Direction, effect ProtocolSemanticEffect) error {
	if effect.Kind == "warn" {
		if effect.Scope != "" || effect.Target != "" || effect.When == nil || effect.Diagnostic == nil || !effect.Default.IsZero() || effect.Severity != "" || effect.Layout != nil || effect.ValueMapping != nil {
			return fmt.Errorf("warning requires a condition and diagnostic, without scope, target, default, severity or layout")
		}
		return nil
	}
	if isOwnerEffectScope(effect.Scope) {
		return validateOwnerEffect(direction, effect)
	}
	if effect.Diagnostic != nil && (effect.Kind != "reject" || effect.Scope != "") {
		return fmt.Errorf("diagnostic requires an unscoped reject effect")
	}
	if effect.Scope == requestFieldScope {
		return validateRequestFieldDisposition(direction, effect)
	}
	return validateCacheDisposition(direction, effect)
}

type requestProjectionSpec struct {
	CoreVersion int                      `json:"coreVersion"`
	Target      Identity                 `json:"target"`
	MappingHash string                   `json:"mappingHash"`
	Native      bool                     `json:"native"`
	Effects     []ProtocolSemanticEffect `json:"effects"`
	Expressions map[string]Expression    `json:"expressions,omitempty"`
}

func localProjectionCondition(plan *compiledOutputPlan) bool {
	if plan == nil {
		return true
	}
	if plan.expression.op == "read" && plan.expression.from != "input" && plan.expression.from != "root" && plan.expression.from != "item" && plan.expression.from != "binding" {
		return false
	}
	for _, child := range []*compiledOutputPlan{plan.source, plan.body, plan.when, plan.then, plan.otherwise} {
		if !localProjectionCondition(child) {
			return false
		}
	}
	for _, child := range plan.items {
		if !localProjectionCondition(child) {
			return false
		}
	}
	fields, cases := plan.readCollections()
	for _, field := range fields {
		if !localProjectionCondition(field.expression) {
			return false
		}
	}
	for _, child := range cases {
		if !localProjectionCondition(child) {
			return false
		}
	}
	return true
}

func (compiled *Compiled) bindRequestProjection(document ProtocolPackage) error {
	spec := requestProjectionSpec{CoreVersion: compiled.CoreVersion(), Target: compiled.identity, MappingHash: compiled.mappings[EncodeRequest].definitionHash, Native: compiled.native.Preserve, Expressions: map[string]Expression{}}
	for index, effect := range compiled.packagePlan.effects[EncodeRequest] {
		if !isRequestProjectionScope(effect.scope) {
			continue
		}
		compiled.packagePlan.hasCacheProjection = compiled.packagePlan.hasCacheProjection || effect.scope == cacheIntentScope
		compiled.packagePlan.hasFieldProjection = compiled.packagePlan.hasFieldProjection || effect.scope == requestFieldScope
		spec.Effects = append(spec.Effects, document.Mapping.Directions[EncodeRequest].Effects[index])
		for name, expression := range effect.conditionReferences {
			spec.Expressions[name] = expression
		}
	}
	if len(spec.Effects) == 0 {
		return nil
	}
	value, err := EncodeValue(requestProjectionOptions{Core: &spec})
	compiled.packagePlan.requestProjection = value
	for index := range compiled.packagePlan.effects[EncodeRequest] {
		compiled.packagePlan.effects[EncodeRequest][index].conditionReferences = nil
	}
	return err
}

// --- package_regions.go ---

const (
	wireRegion   = "wire"
	coreRegion   = "core"
	schemaRegion = "schema"
	valueRegion  = "value"
	itemDomain   = "item"
)

// compiledRegion is immutable input to pair lowering. The source operand
// identifies the range; walk names its lexical kernel, not a runtime call.
type compiledRegion struct {
	kind         string
	walk         int
	depth, nodes int
	retainsWire  bool
}

type regionOrigin struct {
	kind  string
	walk  int
	path  string
	whole bool
	entry bool
}

type regionScope struct {
	input, root, item regionOrigin
	inputReads        regionalReads
	itemReads         regionalReads
	active            int
	kind              string
	rebased           bool
	nonlocalGuard     bool
}

type regionalReads struct {
	walk  int
	whole bool
}

func (reads *regionalReads) include(other regionalReads) {
	reads.whole = reads.whole || other.whole
	if reads.walk == 0 {
		reads.walk = other.walk
	} else if other.walk != 0 && reads.walk != other.walk {
		reads.walk = -1
	}
}

func (reads regionalReads) localTo(walk int) bool {
	return !reads.whole && (reads.walk == 0 || reads.walk == walk)
}

func (scope *regionScope) addGuard(expression *compiledExpression) {
	if scope.kind == coreRegion && !expression.regionReads.localTo(scope.active) {
		scope.nonlocalGuard = true
	}
}

func (expression *compiledExpression) collectRegionReads() {
	if expression.op == "read" {
		return
	}
	switch expression.op {
	case "recall", "index_values", "index_size", "forget", "resolve_item", "read_delivered_item",
		"track_tool", "track_text", "track_array", "track_position", "project_range",
		"buffer_text", "buffer_array", "resume_text", "resume_tool", "require_disposition", "is_carrier", "native_matches", "replay_native":
		expression.regionReads.walk = -1
	}
	for _, child := range []*compiledExpression{expression.source, expression.body, expression.when, expression.then, expression.otherwise} {
		if child != nil {
			expression.regionReads.include(child.regionReads)
		}
	}
	for _, children := range []map[string]*compiledExpression{expression.fields, expression.cases} {
		for _, child := range children {
			expression.regionReads.include(child.regionReads)
		}
	}
	for _, child := range expression.items {
		expression.regionReads.include(child.regionReads)
	}
}

func (scope expressionScope) currentRegion() regionOrigin {
	if scope.hasInputScope {
		return scope.regions.input
	}
	if scope.wireCapture || scope.isWireContract {
		return regionOrigin{kind: wireRegion, whole: true}
	}
	if scope.coreInput != nil {
		return regionOrigin{kind: coreRegion, whole: true}
	}
	return regionOrigin{whole: true}
}

func (scope expressionScope) readRegion(expression *compiledExpression, binding string) (regionOrigin, regionalReads) {
	var origin regionOrigin
	reads := regionalReads{walk: -1}
	switch expression.from {
	case "input":
		origin = scope.currentRegion()
		if scope.hasInputScope {
			reads = scope.regions.inputReads
		}
	case "root":
		origin = scope.currentRegion()
		if scope.hasInputScope {
			origin = scope.regions.root
		}
	case "item":
		origin = scope.regions.item
		reads = scope.regions.itemReads
	case "binding":
		origin, reads = scope.bindings[binding].origin, scope.bindings[binding].reads
	}
	for _, part := range expression.pointer {
		if origin.kind != "" {
			origin.path += "/" + escapePointer(part)
		}
		origin.whole = false
	}
	if origin.kind != "" || expression.from == "root" || expression.from == "input" && !scope.hasInputScope {
		reads = regionalReads{walk: -1, whole: origin.whole}
		if origin.kind == coreRegion && origin.walk != 0 {
			reads.walk = origin.walk
		}
	} else if origin.whole {
		reads.whole = true
	}
	return origin, reads
}

func (compiler *expressionCompiler) checkRegionalDeclaration(expression Expression, path string) error {
	switch expression.Op {
	case "visit":
		if expression.Domain != "" || expression.present.has("domain") {
			if expression.Domain != itemDomain || !compiler.packageRegions {
				return regionDeclarationError(path+"/domain", `visit domain must be "item" in a DSL 3 regional program`)
			}
		}
	case "reject":
		if expression.Scope == "" && !expression.present.has("scope") {
			if expression.Region != "" || expression.present.has("region") {
				return regionDeclarationError(path+"/region", `reject region requires scope "node"`)
			}
			return nil
		}
		if expression.Scope != nodeScope || !compiler.packageRegions {
			return regionDeclarationError(path+"/scope", `reject scope must be "node" in a DSL 3 regional program`)
		}
		inferRegion := compiler.regionMigration != nil && expression.Region == "" && !expression.present.has("region")
		if expression.Region != coreRegion && !inferRegion {
			return regionDeclarationError(path+"/region", `node rejection requires region "core"`)
		}
	}
	return nil
}

func regionDeclarationError(path, message string) error {
	return locateMappingError(path, fmt.Errorf("%s: %s", path, message))
}

func (compiler *expressionCompiler) bindExpressionRegion(compiled *compiledExpression, authored Expression, scope expressionScope, child *expressionScope) error {
	source := compiled.source
	switch compiled.op {
	case "choose", "enum":
		child.regions.addGuard(source)
	case "reject":
		if authored.Scope != nodeScope {
			return nil
		}
		kind, active := scope.regions.kind, scope.regions.active
		if kind != coreRegion || active == 0 {
			return regionDeclarationError(compiled.path+"/scope", `node rejection requires an enclosing proven Core2 node visit or walk`)
		}
		if scope.regions.nonlocalGuard {
			return regionDeclarationError(compiled.path+"/scope", `node rejection cannot be selected by reads outside its Core2 node region`)
		}
		if source != nil && !source.regionReads.localTo(active) {
			return regionSourceError(compiled, `node rejection diagnostic pointer cannot read outside its Core2 node region`)
		}
		return compiler.declareExpressionRegion(compiled, authored, kind, active)
	case "with_input":
		if !scope.hasInputScope {
			child.regions.root = scope.currentRegion()
		}
		child.regions.input = source.origin
		child.regions.inputReads = source.regionReads
		child.regions.rebased = scope.regions.active != 0
		if source.origin.kind == wireRegion && source.op != "read" {
			child.regions.input = regionOrigin{}
		}
	case "map", "flatmap", "filter", "group_runs":
		child.regions.addGuard(source)
		child.regions.item = regionOrigin{}
		child.regions.itemReads = source.regionReads
		origin, _ := selectedRegionOrigin(source)
		if compiled.op != "group_runs" && (source.op == "read" || origin.kind == coreRegion) {
			child.regions.item = origin
			child.regions.item.whole = false
			if child.regions.item.walk != 0 {
				child.regions.item.path += "/[]"
			}
		} else if source.op == "entries" && schemaEdge(source.source, scope.regions.active, "/schema/properties") {
			child.regions.item = regionOrigin{kind: schemaRegion, walk: scope.regions.active, entry: true}
		}
		if compiled.op == "filter" && origin.kind == coreRegion {
			compiled.origin = origin
		}
	case "capture_native", "capture_source":
		if source.op != "read" || source.origin.kind != wireRegion {
			return regionSourceError(compiled, "capture requires a fixed read with original wire provenance")
		}
		return compiler.declareExpressionRegion(compiled, authored, wireRegion, scope.regions.active)
	case "visit", "walk":
		origin, hasOrigin := selectedRegionOrigin(source)
		if source.regionReads.whole || hasOrigin && origin.whole {
			return regionSourceError(compiled, "traversal must not select the whole input document")
		}
		kind := origin.kind
		if kind == coreRegion {
			selectedType := source.coreType
			if compiled.op == "walk" {
				selectedType = coreArrayElement(selectedType)
			}
			if selectedType != reflect.TypeFor[Node]() {
				kind = ""
			}
		}
		if compiled.op == "walk" && isSchemaRegionSeed(source) {
			kind = schemaRegion
		}
		if compiled.op == "visit" && (kind == "" || authored.Region == valueRegion) {
			kind = valueRegion
		}
		if kind != wireRegion && kind != coreRegion && kind != schemaRegion && kind != valueRegion {
			return regionSourceError(compiled, "recursive traversal requires a fixed wire, Core2, or schema region")
		}
		compiler.nextRegion++
		child.regions.active, child.regions.kind = compiler.nextRegion, kind
		child.regions.rebased, child.regions.nonlocalGuard = false, false
		child.regions.item = regionOrigin{kind: kind, walk: compiler.nextRegion}
		child.regions.itemReads = source.regionReads
		if kind == valueRegion {
			child.regions.item = regionOrigin{}
		} else if kind == wireRegion && source.op != "read" {
			return regionSourceError(compiled, "wire traversal requires a fixed original wire read")
		}
		if err := compiler.declareExpressionRegion(compiled, authored, kind, compiler.nextRegion); err != nil {
			return err
		}
		if compiled.op == "visit" && authored.Domain == "" {
			path := compiled.path + "/domain"
			if compiler.regionMigration == nil {
				return regionDeclarationError(path, `visit requires domain "item"`)
			}
			compiler.regionMigration.expressions[path] = itemDomain
		}
	case "recur":
		kind, active := scope.regions.kind, scope.regions.active
		if scope.regions.rebased {
			return regionSourceError(compiled, "recur cannot re-enter its enclosing region with a rebound input")
		}
		if active == 0 || !provesRegionalDescent(source, kind, active) {
			return regionSourceError(compiled, "recur must select a strict child edge of its enclosing region")
		}
		return compiler.declareExpressionRegion(compiled, authored, kind, active)
	}
	return nil
}

func regionSourceError(expression *compiledExpression, message string) error {
	path := expression.path + "/source"
	return locateMappingError(path, fmt.Errorf("%s: %s", path, message))
}

func (compiler *expressionCompiler) declareExpressionRegion(expression *compiledExpression, authored Expression, kind string, walk int) error {
	path := expression.path + "/region"
	if compiler.regionMigration != nil && authored.Region == "" && !authored.present.has("region") {
		if err := compiler.regionMigration.expression(path, expression.op, kind); err != nil {
			return locateMappingError(path, err)
		}
	} else if authored.Region != kind {
		return locateMappingError(path, fmt.Errorf("%s: %s requires region %q for this source", path, expression.op, kind))
	}
	expression.region = &compiledRegion{kind: kind, walk: walk, depth: compiler.limits.Depth, nodes: compiler.limits.Nodes, retainsWire: expression.op == "capture_native"}
	return nil
}

func selectedRegionOrigin(expression *compiledExpression) (regionOrigin, bool) {
	if expression.op == "if" && emptyRegionArray(expression.otherwise) {
		return selectedRegionOrigin(expression.then)
	}
	return expression.origin, expression.origin.kind != ""
}

func emptyRegionArray(expression *compiledExpression) bool {
	return expression != nil && (expression.op == "literal" && compactValueString(expression.value.raw) == "[]" || expression.op == "array" && len(expression.items) == 0)
}

func isSchemaRegionSeed(expression *compiledExpression) bool {
	if expression.op != "array" || len(expression.items) != 1 {
		return false
	}
	seed := expression.items[0]
	return seed.op == "object" && len(seed.fields) == 2 && seed.fields["schema"] != nil && seed.fields["schema"].op == "read" && seed.fields["path"] != nil
}

func schemaEdge(expression *compiledExpression, walk int, path string) bool {
	if expression == nil || walk == 0 {
		return false
	}
	origin := expression.origin
	return origin.kind == schemaRegion && origin.walk == walk && origin.path == path && origin.entry == (path == "/value")
}

func childSchemaRecord(expression *compiledExpression, walk int, edge string) bool {
	return expression != nil && expression.op == "object" && len(expression.fields) == 2 &&
		expression.fields["path"] != nil && schemaEdge(expression.fields["schema"], walk, edge)
}

func provesRegionalDescent(source *compiledExpression, kind string, walk int) bool {
	if source == nil || kind == valueRegion {
		return false
	}
	if emptyRegionArray(source) {
		return true
	}
	if kind == wireRegion && source.op != "read" {
		return false
	}
	switch source.op {
	case "if":
		return provesRegionalDescent(source.then, kind, walk) && provesRegionalDescent(source.otherwise, kind, walk)
	case "choose":
		if !provesRegionalDescent(source.otherwise, kind, walk) {
			return false
		}
		for _, branch := range source.cases {
			if !provesRegionalDescent(branch, kind, walk) {
				return false
			}
		}
		return true
	}
	if kind == schemaRegion {
		switch source.op {
		case "array":
			return len(source.items) == 1 && childSchemaRecord(source.items[0], walk, "/schema/items")
		case "map":
			return source.source.op == "entries" && schemaEdge(source.source.source, walk, "/schema/properties") && childSchemaRecord(source.body, walk, "/value")
		}
		return false
	}
	origin := source.origin
	if source.op != "read" || origin.kind != kind || origin.walk != walk {
		return false
	}
	if kind == coreRegion {
		return origin.path == "/children" || origin.path == "/reasoningContent"
	}
	return kind == wireRegion && strings.HasPrefix(origin.path, "/")
}

// --- package_request_field.go ---

func compileRequestFieldClear(path string) (func(*Request), error) {
	pointer, err := parsePointer(path)
	if err != nil {
		return nil, err
	}
	if len(pointer) == 2 && pointer[0] == "parameters" {
		name := pointer[1]
		return func(request *Request) { delete(request.Parameters, name) }, nil
	}
	if len(pointer) != 2 || pointer[0] != "reasoning" || !slices.Contains([]string{"effort", "budget", "summary", "historyRetention"}, pointer[1]) {
		return nil, fmt.Errorf("request_field requires a parameter or reasoning Value leaf")
	}
	var selectField func(*ReasoningIntent) *Value
	switch pointer[1] {
	case "effort":
		selectField = func(intent *ReasoningIntent) *Value { return &intent.Effort }
	case "budget":
		selectField = func(intent *ReasoningIntent) *Value { return &intent.Budget }
	case "summary":
		selectField = func(intent *ReasoningIntent) *Value { return &intent.Summary }
	case "historyRetention":
		selectField = func(intent *ReasoningIntent) *Value { return &intent.HistoryRetention }
	}
	return func(request *Request) {
		*selectField(request.Reasoning) = Value{}
		if pointer[1] == "effort" {
			request.Reasoning.EffortScope = ""
		}
		if *request.Reasoning == (ReasoningIntent{}) {
			request.Reasoning = nil
		}
	}, nil
}

// --- package_session.go ---

type ProtocolSessionSpec struct {
	SessionConfig
	ClientEvent string `json:"clientEvent"`
	ServerEvent string `json:"serverEvent"`
}

func (compiled *Compiled) bindPackageSession(spec ProtocolOperationSpec, binding ProtocolOperationMapping, directions map[Direction]ProtocolDirectionMapping) error {
	if spec.Request == "" || spec.Response != "" || binding.Response != "" || (binding.Request != DecodeRequest && binding.Request != EncodeRequest) {
		return fmt.Errorf("session requires a handshake request mapping; frame lanes belong to session documents")
	}
	if !compiled.Supports(binding.Request) {
		return fmt.Errorf("session handshake mapping is not implemented")
	}
	canIngress := compiled.Supports(DecodeRequest) && compiled.Supports(DecodeClientEvent) && compiled.Supports(EncodeEvent)
	canUpstream := compiled.Supports(EncodeRequest) && compiled.Supports(EncodeUpstreamEvent) && compiled.Supports(DecodeEvent)
	operation := Operation{Session: &spec.Session.SessionConfig}
	if err := checkSessionAdapters(operation, compiled.capabilities, canIngress, canUpstream); err != nil {
		return err
	}
	for _, lane := range []struct {
		document   string
		directions []Direction
	}{
		{spec.Request, []Direction{DecodeRequest, EncodeRequest}},
		{spec.Session.ClientEvent, []Direction{DecodeClientEvent, EncodeUpstreamEvent}},
		{spec.Session.ServerEvent, []Direction{DecodeEvent, EncodeEvent}},
	} {
		for _, direction := range lane.directions {
			entry, exists := directions[direction]
			if !exists {
				continue
			}
			if lane.document == "" || entry.Document != lane.document || compiled.wireContracts[direction].packageStream != nil {
				return fmt.Errorf("session %s must bind its declared lane document, without a single-response stream contract", direction)
			}
		}
	}
	return nil
}

func (compiled *Compiled) hasPackageSession() bool {
	for _, operation := range compiled.operations {
		if operation.Transport == WebSocket {
			return true
		}
	}
	return false
}

// --- package_sources.go ---

func (compiler *Compiler) CompileSources(specRaw, mappingRaw []byte) (*Compiled, []ConversionIssue) {
	// Join without normalizing either source. The cache shares exactly the same
	// byte identity as the embedded package loader, not a typed JSON re-encoding.
	prefix := `{"schemaVersion":` + strconv.Itoa(ProtocolPackageSchemaVersion) + `,"spec":`
	if err := compiler.limits.Validate(); err != nil {
		return nil, definitionIssues(Identity{}, "/", err)
	}
	// ParseValue validates syntax only; it does not build a parsed tree. Check
	// boundaries even on a cache hit: the same joined bytes must not authorize
	// an invalid split at an embedded ,"mapping": token.
	spec, err := parseProtocolSource(specRaw, compiler.limits)
	if err != nil {
		return nil, definitionIssues(Identity{}, "/spec", err)
	}
	mapping, err := parseProtocolSource(mappingRaw, compiler.limits)
	if err != nil {
		return nil, definitionIssues(Identity{}, "/mapping", err)
	}
	size := len(prefix) + len(specRaw) + len(`,"mapping":`) + len(mappingRaw) + 1
	if size > compiler.limits.BufferBytes {
		return nil, definitionIssues(Identity{}, "/", fmt.Errorf("protocol package exceeds buffer limit"))
	}
	raw := make([]byte, 0, size)
	raw = append(raw, prefix...)
	raw = append(raw, specRaw...)
	raw = append(raw, `,"mapping":`...)
	raw = append(raw, mappingRaw...)
	raw = append(raw, '}')
	return processCompilations.compile(compiler.compilationKey(raw), func() (*Compiled, []ConversionIssue) {
		document := ProtocolPackage{SchemaVersion: ProtocolPackageSchemaVersion}
		if err := checkProtocolSourceLimits(spec, mapping, compiler.limits); err != nil {
			return nil, definitionIssues(document.Spec.Identity(), "/", err)
		}
		// One typed decode for the whole package, after raw token metering has
		// preserved duplicate fields, authored whitespace, and extra nesting.
		if err := decodeContract(raw, &document); err != nil {
			rejected := definitionIssues(document.Spec.Identity(), "/", err)
			return nil, sourceCompilationIssues(rejected, sourceDecodeIssues(specRaw, mappingRaw))
		}
		return compiler.compilePackage(document)
	})
}

func sourceCompilationIssues(rejected, attributed []ConversionIssue) []ConversionIssue {
	if IssuesError(attributed) != nil {
		return attributed
	}
	// Diagnostic refinement is never authority to accept a rejected package.
	return rejected
}

// This cold diagnostic-only fallback preserves the established independent
// source path, identity and codec message. It can never authorize compilation.
func sourceDecodeIssues(specRaw, mappingRaw []byte) []ConversionIssue {
	var document ProtocolPackage
	if err := decodeContract(specRaw, &document.Spec); err != nil {
		return definitionIssues(document.Spec.Identity(), "/spec", err)
	}
	if err := decodeContract(mappingRaw, &document.Mapping); err != nil {
		return definitionIssues(document.Spec.Identity(), "/mapping", err)
	}
	return nil
}

func parseProtocolSource(raw []byte, limits Limits) (Value, error) {
	if len(raw) > limits.BufferBytes {
		return Value{}, fmt.Errorf("protocol source exceeds buffer limit")
	}
	return ParseValue(raw)
}

func checkProtocolSourceLimits(spec, mapping Value, limits Limits) error {
	limits = definitionLimits(limits)
	// Count the authored bytes and tokens, including duplicate keys and the
	// package's extra nesting, before typed encoding can normalize them away.
	parts := [...]string{`{"schemaVersion":` + strconv.Itoa(ProtocolPackageSchemaVersion) + `,"spec":`, spec.raw, `,"mapping":`, mapping.raw, `}`}
	bytes := 0
	for _, part := range parts {
		bytes += len(part)
	}
	if bytes > limits.BufferBytes {
		return fmt.Errorf("protocol package exceeds buffer limit")
	}
	meter := valueTokenMeter{limits: limits, domain: "wire"}
	for _, part := range parts {
		if err := meter.scan(part); err != nil {
			return err
		}
	}
	return nil
}

// --- package_spec.go ---

type ProtocolSpec struct {
	ID          string                           `json:"id"`
	Name        string                           `json:"name"`
	Version     string                           `json:"version"`
	Family      string                           `json:"family"`
	WireVersion string                           `json:"wireVersion"`
	Documents   map[string]WireContractSpec      `json:"documents"`
	Expressions map[string]Expression            `json:"expressions,omitempty"`
	Constraints map[string][]WireAssertion       `json:"constraints,omitempty"`
	Operations  map[string]ProtocolOperationSpec `json:"operations"`
}

// ProtocolOperationSpec binds transport metadata to named wire documents.
// Request and Response identify documents, not executable mapping programs.
type ProtocolOperationSpec struct {
	Kind      string                      `json:"kind"`
	Method    string                      `json:"method"`
	Path      string                      `json:"path"`
	Transport Transport                   `json:"transport"`
	Request   string                      `json:"request,omitempty"`
	Response  string                      `json:"response,omitempty"`
	Headers   map[string]string           `json:"headers,omitempty"`
	Query     map[string]string           `json:"query,omitempty"`
	Auth      Credential                  `json:"auth"`
	Framing   *Framing                    `json:"framing,omitempty"`
	Input     *ValueSchema                `json:"input,omitempty"`
	Models    *ProtocolModelDiscoverySpec `json:"models,omitempty"`
	Task      *ProtocolTaskFlowSpec       `json:"task,omitempty"`
	Session   *ProtocolSessionSpec        `json:"session,omitempty"`
}

// ProtocolModelDiscoverySpec declares discovery pagination and an optional
// client catalog document. Neither field contains executable mappings.
type ProtocolModelDiscoverySpec struct {
	CursorParameter string `json:"cursorParameter,omitempty"`
	ClientDocument  string `json:"clientDocument,omitempty"`
}

// ProtocolOperationMapping selects core adapters for an existing wire operation.
type ProtocolOperationMapping struct {
	Request      Direction                  `json:"request,omitempty"`
	Response     Direction                  `json:"response,omitempty"`
	DecodeModels *Expression                `json:"decodeModels,omitempty"`
	EncodeModels *Expression                `json:"encodeModels,omitempty"`
	Task         *ProtocolTaskMapping       `json:"task,omitempty"`
	CountTokens  *ProtocolTokenCountMapping `json:"countTokens,omitempty"`
}

// ProtocolTaskFlowSpec links fixed wire operations, never executable mappings.
type ProtocolTaskFlowSpec struct {
	Status            string `json:"status"`
	Result            string `json:"result"`
	Cancel            string `json:"cancel,omitempty"`
	IdempotencyHeader string `json:"idempotencyHeader,omitempty"`
}

// ProtocolTaskMapping maps provider updates, client receipts and control input.
type ProtocolTaskMapping struct {
	Decode  Expression `json:"decode"`
	Encode  Expression `json:"encode"`
	Control Expression `json:"control"`
}

type compiledProtocolSpec struct {
	documents         map[string]compiledWireContract
	resolvedDocuments map[string]WireContractSpec
	documentHashes    map[string]string
	operations        map[string]Operation
	operationSchemas  map[string]*wireSchemaPlan
}

// Identity returns the authored wire identity; content hashes bind its execution.
func (spec ProtocolSpec) Identity() Identity {
	return Identity{DefinitionID: spec.ID, Revision: spec.Version, Family: spec.Family, WireVersion: spec.WireVersion}
}

func (spec ProtocolSpec) compile(limits Limits, schemas map[string]*wireSchemaPlan) (compiledProtocolSpec, error) {
	return spec.compileRegions(limits, schemas, nil)
}

func (spec ProtocolSpec) compileRegions(limits Limits, schemas map[string]*wireSchemaPlan, migration *packageRegionMigration) (compiledProtocolSpec, error) {
	if !definitionIdentifier.MatchString(spec.ID) || strings.TrimSpace(spec.Version) == "" || strings.TrimSpace(spec.Family) == "" || strings.TrimSpace(spec.WireVersion) == "" {
		return compiledProtocolSpec{}, fmt.Errorf("/spec: id, version, family and wireVersion are required")
	}
	if len(spec.Documents) == 0 || len(spec.Operations) == 0 {
		return compiledProtocolSpec{}, fmt.Errorf("/spec: requires named documents and operations")
	}
	compiled := compiledProtocolSpec{
		documents:         make(map[string]compiledWireContract, len(spec.Documents)),
		resolvedDocuments: make(map[string]WireContractSpec, len(spec.Documents)),
		documentHashes:    make(map[string]string, len(spec.Documents)),
		operations:        make(map[string]Operation, len(spec.Operations)),
		operationSchemas:  make(map[string]*wireSchemaPlan, len(spec.Operations)),
	}
	expressions := newExpressionCompiler(limits, spec.Expressions)
	expressions.packageRegions, expressions.regionMigration = true, migration
	expressions.schemaPlans = schemas
	expressions.constraints = newWireConstraintCompiler(spec.Constraints)
	documentCompiler := protocolDocumentCompiler{spec: spec, compiled: &compiled, expressions: expressions, visiting: map[string]bool{}, depths: map[string]int{}}
	for _, name := range sortedKeys(spec.Documents) {
		if err := documentCompiler.compile(name, 1); err != nil {
			return compiledProtocolSpec{}, err
		}
	}
	for _, name := range sortedKeys(spec.Expressions) {
		if !expressions.used[name] {
			return compiledProtocolSpec{}, fmt.Errorf("/spec/expressions/%s: unreachable expression", escapePointer(name))
		}
	}
	for _, name := range sortedKeys(spec.Constraints) {
		if !expressions.constraints.used[name] {
			return compiledProtocolSpec{}, fmt.Errorf("/spec/constraints/%s: unreachable constraint", escapePointer(name))
		}
	}
	for _, name := range sortedKeys(spec.Operations) {
		wire := spec.Operations[name]
		operation, err := wire.compile(name, compiled.documents, limits)
		if err != nil {
			return compiledProtocolSpec{}, err
		}
		schema, err := expressions.compileWireSchemaPlan(wire.Input)
		if err != nil {
			return compiledProtocolSpec{}, err
		}
		compiled.operations[name], compiled.operationSchemas[name] = operation, schema
	}
	expressions.releaseGraph()
	return compiled, nil
}

func (wire ProtocolOperationSpec) compile(name string, documents map[string]compiledWireContract, limits Limits) (Operation, error) {
	path := "/spec/operations/" + escapePointer(name)
	if !slices.Contains(OperationKindCatalog(), wire.Kind) {
		return Operation{}, fmt.Errorf("%s: unsupported operation kind", path)
	}
	operation := Operation{Kind: wire.Kind, Method: wire.Method, Path: wire.Path, Transport: wire.Transport,
		Headers: wire.Headers, Query: wire.Query, Auth: wire.Auth, Framing: wire.Framing, Input: wire.Input}
	if wire.Session != nil {
		configuration := wire.Session.SessionConfig
		operation.Session = &configuration
	}
	if err := checkSessionTransport(operation, limits); err != nil {
		return Operation{}, fmt.Errorf("%s/session: %w", path, err)
	}
	if wire.Task != nil {
		if wire.Kind != "submit" {
			return Operation{}, fmt.Errorf("%s/task: flow requires a submit operation", path)
		}
		operation.Task = &TaskFlow{Status: wire.Task.Status, Result: wire.Task.Result, Cancel: wire.Task.Cancel, IdempotencyHeader: wire.Task.IdempotencyHeader}
	}
	if wire.Kind == "models" {
		if wire.Models == nil || wire.Method != "GET" || wire.Transport != HTTPJSON || wire.Request != "" || wire.Response == "" {
			return Operation{}, fmt.Errorf("%s: model discovery requires GET HTTP JSON, a response document and explicit models configuration", path)
		}
		operation.Models = &ModelDiscovery{CursorParameter: wire.Models.CursorParameter}
		if document := wire.Models.ClientDocument; document != "" {
			contract, exists := documents[document]
			if !exists || contract.packageStream != nil {
				return Operation{}, fmt.Errorf("%s/models/clientDocument: requires a declared JSON document", path)
			}
		}
		if err := checkModelCursor(operation); err != nil {
			return Operation{}, fmt.Errorf("%s/models: %w", path, err)
		}
	} else if wire.Models != nil {
		return Operation{}, fmt.Errorf("%s/models: requires models operation kind", path)
	}
	if err := checkOperationEndpoint(name, operation, limits); err != nil {
		return Operation{}, fmt.Errorf("%s: %w", path, err)
	}
	if wire.Kind == "count_tokens" && (wire.Method != "POST" || wire.Transport != HTTPJSON || wire.Request == "" || wire.Response == "" || wire.Input != nil) {
		return Operation{}, fmt.Errorf("%s: token counting requires POST HTTP JSON and independent request/response documents", path)
	}
	if err := checkOperationFraming(name, operation); err != nil {
		return Operation{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := checkOperationHeaders(name, operation); err != nil {
		return Operation{}, fmt.Errorf("%s: %w", path, err)
	}
	for _, reference := range []struct{ field, document string }{{"request", wire.Request}, {"response", wire.Response}} {
		if reference.document == "" {
			continue
		}
		contract, exists := documents[reference.document]
		if !exists {
			return Operation{}, fmt.Errorf("%s/%s: requires a declared wire document", path, reference.field)
		}
		isStream := reference.field == "response" && (wire.Transport == SSE || wire.Transport == NDJSON)
		if (contract.packageStream != nil) != isStream {
			return Operation{}, fmt.Errorf("%s/%s: document lifecycle does not match the operation transport", path, reference.field)
		}
	}
	return operation, nil
}

func (compiled *Compiled) bindPackageOperations(spec ProtocolSpec, mapping ProtocolMapping) error {
	for _, name := range sortedKeys(mapping.Operations) {
		if _, exists := spec.Operations[name]; !exists {
			return fmt.Errorf("/mapping/operations/%s: missing spec operation", escapePointer(name))
		}
	}
	for _, name := range sortedKeys(spec.Operations) {
		path := "/mapping/operations/" + escapePointer(name)
		binding, exists := mapping.Operations[name]
		if !exists {
			return fmt.Errorf("%s: operation mapping is required", path)
		}
		wire, operation := spec.Operations[name], compiled.operations[name]
		if operation.Kind == "count_tokens" {
			if binding.CountTokens == nil || binding.Request != "" || binding.Response != "" || binding.DecodeModels != nil || binding.EncodeModels != nil || binding.Task != nil {
				return fmt.Errorf("%s: token counting requires its own mapping programs", path)
			}
			continue
		}
		if binding.CountTokens != nil {
			return fmt.Errorf("%s/countTokens: requires count_tokens operation kind", path)
		}
		if operation.Kind == "submit" || operation.Kind == "status" || operation.Kind == "result" || operation.Kind == "cancel" {
			if binding.DecodeModels != nil || binding.EncodeModels != nil || binding.Request != "" || binding.Response != "" || (operation.Kind == "submit") != (binding.Task != nil) {
				return fmt.Errorf("%s: task operations use their flow's declared programs", path)
			}
			continue
		}
		if binding.Task != nil {
			return fmt.Errorf("%s/task: requires a submit operation", path)
		}
		if operation.Kind == "models" {
			if binding.DecodeModels == nil || binding.Request != "" || binding.Response != "" {
				return fmt.Errorf("%s: models require decodeModels and no generation binding", path)
			}
			if (binding.EncodeModels != nil) != (wire.Models.ClientDocument != "") {
				return fmt.Errorf("%s/encodeModels: requires both a clientDocument and its encoder", path)
			}
			continue
		}
		if binding.DecodeModels != nil || binding.EncodeModels != nil {
			return fmt.Errorf("%s: catalog programs require models operation kind", path)
		}
		if operation.Transport == WebSocket {
			if err := compiled.bindPackageSession(wire, binding, mapping.Directions); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			operation.Request = binding.Request
			compiled.operations[name] = operation
			continue
		}
		if (operation.Transport == SSE || operation.Transport == NDJSON) && binding.Response == "" {
			return fmt.Errorf("%s/response: streaming operations require an event mapping", path)
		}
		for _, reference := range []struct {
			field, document string
			direction       Direction
		}{{"request", wire.Request, binding.Request}, {"response", wire.Response, binding.Response}} {
			if reference.direction == "" && reference.document == "" {
				continue
			}
			entry, exists := mapping.Directions[reference.direction]
			if !exists || reference.document == "" || entry.Document != reference.document {
				return fmt.Errorf("%s/%s: mapping must reference the operation's wire document", path, reference.field)
			}
			isRequest := reference.direction == DecodeRequest || reference.direction == EncodeRequest
			if (reference.field == "request") != isRequest {
				return fmt.Errorf("%s/%s: mapping direction does not match the operation boundary", path, reference.field)
			}
			if reference.field == "response" {
				isStream := operation.Transport == SSE || operation.Transport == NDJSON
				if isEventDirection(reference.direction) != isStream {
					return fmt.Errorf("%s/response: mapping direction does not match the operation transport", path)
				}
			}
		}
		operation.Request, operation.Response = binding.Request, binding.Response
		compiled.operations[name] = operation
	}
	return nil
}

// --- package_spec_documents.go ---

type protocolDocumentCompiler struct {
	spec        ProtocolSpec
	compiled    *compiledProtocolSpec
	expressions *expressionCompiler
	visiting    map[string]bool
	depths      map[string]int
}

func (compiler *protocolDocumentCompiler) compile(name string, depth int) error {
	path := "/spec/documents/" + escapePointer(name)
	if _, exists := compiler.compiled.documents[name]; exists {
		if depth+compiler.depths[name]-1 > compiler.expressions.limits.Depth {
			return fmt.Errorf("%s/base: document reuse exceeds the depth limit", path)
		}
		return nil
	}
	document := compiler.spec.Documents[name]
	if !definitionIdentifier.MatchString(name) {
		return fmt.Errorf("%s: invalid document name", path)
	}
	if compiler.visiting[name] {
		return fmt.Errorf("%s/base: document reuse contains a cycle", path)
	}
	if depth > compiler.expressions.limits.Depth {
		return fmt.Errorf("%s/base: document reuse exceeds the depth limit", path)
	}
	compiler.visiting[name] = true
	defer delete(compiler.visiting, name)
	if document.Base != "" {
		if document.Schema != nil || document.Stream != nil {
			return fmt.Errorf("%s/base: a reused document may only append assertions", path)
		}
		if _, exists := compiler.spec.Documents[document.Base]; !exists {
			return fmt.Errorf("%s/base: requires a declared wire document", path)
		}
		if err := compiler.compile(document.Base, depth+1); err != nil {
			return err
		}
	}

	references := map[string]Expression{}
	constraints := map[string][]WireAssertion{}
	compiler.expressions.mappingReferences = references
	compiler.expressions.constraints.references = constraints
	contract, resolved, err := compiler.compileContract(document, path)
	compiler.expressions.mappingReferences = nil
	compiler.expressions.constraints.references = nil
	if err != nil {
		return err
	}
	identity, err := EncodeValue(struct {
		Document    WireContractSpec           `json:"document"`
		BaseHash    string                     `json:"baseHash,omitempty"`
		References  map[string]Expression      `json:"references"`
		Constraints map[string][]WireAssertion `json:"constraints,omitempty"`
	}{document, compiler.compiled.documentHashes[document.Base], references, constraints})
	if err != nil {
		return err
	}
	compiler.compiled.documents[name] = contract
	compiler.compiled.resolvedDocuments[name] = resolved
	compiler.compiled.documentHashes[name] = hashValue(identity)
	compiler.depths[name] = 1 + compiler.depths[document.Base]
	return nil
}

func (compiler *protocolDocumentCompiler) compileContract(document WireContractSpec, path string) (compiledWireContract, WireContractSpec, error) {
	if document.Base == "" {
		contract, err := compiler.expressions.compileWireContractSpec(document, path)
		return contract, document, err
	}
	contract := compiler.compiled.documents[document.Base]
	resolved := compiler.compiled.resolvedDocuments[document.Base]
	if len(document.Assertions) == 0 {
		return contract, resolved, nil
	}
	assertions, err := compileWireAssertions(document.Assertions, path+"/assertions", resolved.Schema, resolved.Schema, compiler.expressions, 1)
	if err != nil {
		return compiledWireContract{}, WireContractSpec{}, err
	}
	// Every Spec document has this validator; module validators never enter this compiler.
	base := contract.validator.(*specWireValidator)
	validator := &specWireValidator{schema: base.schema, limits: base.limits,
		assertions: append(slices.Clone(base.assertions), assertions...)}
	validator.projection = compileWireAssertionProjection(validator.assertions)
	contract.validator, contract.contextValidator = validator, validator
	resolved.Assertions = append(slices.Clone(resolved.Assertions), document.Assertions...)
	return contract, resolved, nil
}

// resolvedDocumentSchema follows a chain already checked by compileContract.
// Only compilation proofs use the authored descriptions; requests use plans.
func (spec ProtocolSpec) resolvedDocumentSchema(name string) *ValueSchema {
	document := spec.Documents[name]
	for document.Base != "" {
		document = spec.Documents[document.Base]
	}
	return document.Schema
}

// --- package_task.go ---

type packageTaskContracts struct {
	request, response compiledWireContract
}

type packageTaskOperationIdentity struct {
	Operation    ProtocolOperationSpec `json:"operation"`
	RequestHash  string                `json:"requestHash,omitempty"`
	ResponseHash string                `json:"responseHash"`
}

func (compiled *Compiled) compilePackageTaskMappings(spec ProtocolSpec, mapping ProtocolMapping, wireSpec compiledProtocolSpec, expressions *expressionCompiler) error {
	hasAdapters := compiled.Supports(DecodeRequest) && compiled.Supports(EncodeRequest) && compiled.Supports(DecodeResponse) && compiled.Supports(EncodeResponse)
	linked := map[string]bool{}
	for _, name := range sortedKeys(spec.Operations) {
		operation := compiled.operations[name]
		if operation.Kind != "submit" {
			continue
		}
		if err := checkTaskFlow(operation, compiled.operations, mapping.Capabilities, hasAdapters); err != nil {
			return fmt.Errorf("/spec/operations/%s/task: %w", name, err)
		}
		if compiled.taskMappings == nil {
			compiled.taskMappings = map[string]map[string]compiledOperationProgram{}
			compiled.packagePlan.taskContracts = map[string]map[string]packageTaskContracts{}
		}
		contracts := map[string]packageTaskContracts{}
		operations := map[string]packageTaskOperationIdentity{}
		for _, reference := range []struct{ purpose, operation string }{{"submit", name}, {"status", operation.Task.Status}, {"result", operation.Task.Result}, {"cancel", operation.Task.Cancel}} {
			if reference.operation == "" {
				continue
			}
			wire := spec.Operations[reference.operation]
			if wire.Response == "" {
				return fmt.Errorf("/spec/operations/%s/response: task operations require a response document", reference.operation)
			}
			contracts[reference.purpose] = packageTaskContracts{request: wireSpec.documents[wire.Request], response: wireSpec.documents[wire.Response]}
			operations[reference.purpose] = packageTaskOperationIdentity{Operation: wire, RequestHash: wireSpec.documentHashes[wire.Request], ResponseHash: wireSpec.documentHashes[wire.Response]}
			linked[reference.operation] = true
		}
		compiled.packagePlan.taskContracts[name] = contracts
		compiled.taskMappings[name] = map[string]compiledOperationProgram{}
		programs := mapping.Operations[name].Task
		for _, item := range []struct {
			kind    string
			program Expression
		}{{"decode", programs.Decode}, {"encode", programs.Encode}, {"control", programs.Control}} {
			path := "/mapping/operations/" + name + "/task/" + item.kind
			references := map[string]Expression{}
			expressions.mappingReferences = references
			plan, err := expressions.compilePlan(item.program, path, expressionScope{canReadOperation: true}, 1)
			expressions.mappingReferences = nil
			if err != nil {
				return err
			}
			identity, err := EncodeValue(struct {
				CompilerVersion string                                  `json:"compilerVersion"`
				CoreVersion     int                                     `json:"coreVersion"`
				DSLVersion      int                                     `json:"dslVersion"`
				Kind            string                                  `json:"kind"`
				Operations      map[string]packageTaskOperationIdentity `json:"operations"`
				Program         Expression                              `json:"program"`
				References      map[string]Expression                   `json:"references"`
			}{CompilerVersion, mapping.CoreVersion, mapping.DSLVersion, item.kind, operations, item.program, references})
			if err != nil {
				return err
			}
			program, err := compileDocumentOperation(plan, hashValue(identity), expressions.limits)
			if err != nil {
				return err
			}
			compiled.taskMappings[name][item.kind] = program
		}
	}
	for name, operation := range compiled.operations {
		if (operation.Kind == "status" || operation.Kind == "result" || operation.Kind == "cancel") && !linked[name] {
			return fmt.Errorf("/spec/operations/%s: task control operation has no declared submit flow", name)
		}
	}
	return compiled.checkTaskSamples(mapping.TaskSamples)
}

func (compiled *Compiled) executePackageTask(ctx context.Context, operation, kind, purpose string, mapping compiledOperationProgram, input Value, options EvaluationContext) (Value, error) {
	contracts, exists := compiled.packagePlan.taskContracts[operation][purpose]
	if !exists {
		return Value{}, fmt.Errorf("task purpose has no declared operation")
	}
	path := "/mapping/operations/" + operation + "/task/" + kind
	direction := EncodeResponse
	var source, target compiledWireContract
	if kind == "decode" {
		direction, source = DecodeResponse, contracts.response
	} else if kind == "encode" {
		target = contracts.response
	}
	contextValue, err := EncodeValue(options.Values)
	if err != nil {
		return Value{}, err
	}
	output, err := compiled.executePackageOperationPlan(ctx, mapping, direction, path, input, contextValue, source, target, options)
	if err != nil || kind != "control" || contracts.request.contextValidator == nil {
		return output, err
	}
	// The control program returns a transport envelope. Only its body is a wire
	// document; query/auth merging stays in the existing task transport.
	body, err := readValuePointerWithObjectReader(output, []string{"body"}, requestValueReader(output), nil)
	if err != nil {
		return Value{}, err
	}
	if err := contracts.request.contextValidator.validate(ctx, EncodeRequest, body, compiled.limits); err != nil {
		return Value{}, compiled.runtimeError(EncodeRequest, err)
	}
	return output, nil
}
