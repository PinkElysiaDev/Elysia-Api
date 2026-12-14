package protocol

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// --- core_controls.go ---

var controlResourcesPool = sync.Pool{
	New: func() any { return new(controlEvaluationResources) },
}

type controlStepResult struct {
	hasChanges       bool
	hasWireChanges   bool
	changedReasoning bool
	shouldStop       bool
	shouldOmit       bool
}

func compileTypedControlSetter(root reflect.Type, path string) (func(any, JSONOutput, *valueReader) error, JSONType, error) {
	if root == reflect.TypeFor[Request]() {
		setter, kind, err := compileControlSetter(path)
		if err != nil {
			return nil, "", err
		}
		return func(document any, output JSONOutput, reader *valueReader) error {
			return setter(document.(*Request), output, reader)
		}, kind, nil
	}
	if root == reflect.TypeFor[Response]() && path == "/model" {
		return func(document any, output JSONOutput, reader *valueReader) error {
			return assignCoreValue(output, &document.(*Response).Model, reader)
		}, AnyType, nil
	}
	if root == reflect.TypeFor[Response]() && path == "/id" {
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlValue(output, &document.(*Response).ID, reader)
		}, AnyType, nil
	}
	if root == reflect.TypeFor[Response]() && path == "/usage" {
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlUsage(output, &document.(*Response).Usage, reader)
		}, ObjectType, nil
	}
	if root == reflect.TypeFor[Response]() {
		return compileResponseAttributeSetter(path)
	}
	if root == reflect.TypeFor[Event]() && path == "/usage" {
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlUsage(output, &document.(*Event).Usage, reader)
		}, ObjectType, nil
	}
	if root == reflect.TypeFor[Event]() && path == "/responseId" {
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlValue(output, &document.(*Event).ResponseID, reader)
		}, StringType, nil
	}
	if root == reflect.TypeFor[Event]() && path == "/collection" {
		return func(document any, output JSONOutput, _ *valueReader) error {
			if output.IsZero() {
				document.(*Event).Collection = ""
				return nil
			}
			text, err := readPlannedString(output)
			if err == nil {
				document.(*Event).Collection = text
			}
			return err
		}, StringType, nil
	}
	if root == reflect.TypeFor[Event]() {
		var selectField func(*Response) *Value
		switch path {
		case "/response/id":
			selectField = func(response *Response) *Value { return &response.ID }
		case "/response/model":
			selectField = func(response *Response) *Value { return &response.Model }
		default:
			return compileEventResponseAttributeSetter(path)
		}
		return func(document any, output JSONOutput, reader *valueReader) error {
			response := controlEventResponse(document)
			if response == nil {
				return &declaredRejectionError{diagnostic: RejectDiagnostic{Code: InvalidInput, Path: "/response"}, reason: "field update requires an existing response"}
			}
			return assignCoreValue(output, selectField(response), reader)
		}, StringType, nil
	}
	if root == reflect.TypeFor[ResponseMetadata]() {
		return compileMetadataControlSetter(path)
	}
	if root == reflect.TypeFor[Usage]() {
		return compileUsageControlSetter(path)
	}
	if root == reflect.TypeFor[Node]() {
		return compileNodeControlSetter(path)
	}
	if root == reflect.TypeFor[Tool]() {
		return compileToolControlSetter(path)
	}
	return nil, "", fmt.Errorf("control update does not support %s field %s", root.Name(), path)
}

type controlStepGuardKind uint8

const (
	ctrlGuardNone controlStepGuardKind = iota
	ctrlGuardReqReasoning
	ctrlGuardReqTools
	ctrlGuardReqCache
	ctrlGuardReqResources
	ctrlGuardReqToolChoice
	ctrlGuardReqOutputConstraint
	ctrlGuardReqNoMaxTokens
	ctrlGuardRespError
	ctrlGuardRespMetadata
	ctrlGuardRespUsage
	ctrlGuardEventTypeEq
	ctrlGuardEventItem
	ctrlGuardEventResponse
	ctrlGuardEventUsage
	ctrlGuardEventMetadata
	ctrlGuardEventError
	ctrlGuardNodeKindEq
	ctrlGuardNodeMetadata
	ctrlGuardNodeCache
	ctrlGuardNodeResources
	ctrlGuardNodeReasoningForm
)

type controlStepGuard struct {
	kind      controlStepGuardKind
	matchText string
}

func compileControlStepGuard(plan *compiledOutputPlan, root reflect.Type) controlStepGuard {
	if plan == nil || plan.expression == nil {
		return controlStepGuard{}
	}
	expr := plan.expression
	switch expr.op {
	case "all":
		// VM all() is strict: only extract a short-circuit guard when every
		// sibling operand is statically error-free.
		for _, item := range plan.items {
			if !isPureBoolGuardExpression(item, true) {
				return controlStepGuard{}
			}
		}
		for _, item := range plan.items {
			if g := compileControlStepGuard(item, root); g.kind != ctrlGuardNone {
				return g
			}
		}
	case "exists", "present":
		if root == reflect.TypeFor[Request]() {
			if isRootOrInputReadPath(plan.source, "reasoning") {
				return controlStepGuard{kind: ctrlGuardReqReasoning}
			}
			if isRootOrInputReadPath(plan.source, "tools") {
				return controlStepGuard{kind: ctrlGuardReqTools}
			}
			if isRootOrInputReadPath(plan.source, "cache") {
				return controlStepGuard{kind: ctrlGuardReqCache}
			}
			if isRootOrInputReadPath(plan.source, "resources") {
				return controlStepGuard{kind: ctrlGuardReqResources}
			}
			if isRootOrInputReadPath(plan.source, "toolChoice") {
				return controlStepGuard{kind: ctrlGuardReqToolChoice}
			}
			if isRootOrInputReadPath(plan.source, "parameters", "outputConstraint") {
				return controlStepGuard{kind: ctrlGuardReqOutputConstraint}
			}
		} else if root == reflect.TypeFor[Response]() {
			if isRootOrInputReadPath(plan.source, "error") {
				return controlStepGuard{kind: ctrlGuardRespError}
			}
			if isRootOrInputReadPath(plan.source, "metadata") {
				return controlStepGuard{kind: ctrlGuardRespMetadata}
			}
			if isRootOrInputReadPath(plan.source, "usage") {
				return controlStepGuard{kind: ctrlGuardRespUsage}
			}
		} else if root == reflect.TypeFor[Event]() {
			if isRootOrInputReadPath(plan.source, "item") {
				return controlStepGuard{kind: ctrlGuardEventItem}
			}
			if isRootOrInputReadPath(plan.source, "response") {
				return controlStepGuard{kind: ctrlGuardEventResponse}
			}
			if isRootOrInputReadPath(plan.source, "usage") {
				return controlStepGuard{kind: ctrlGuardEventUsage}
			}
			if isRootOrInputReadPath(plan.source, "metadata") {
				return controlStepGuard{kind: ctrlGuardEventMetadata}
			}
			if isRootOrInputReadPath(plan.source, "error") {
				return controlStepGuard{kind: ctrlGuardEventError}
			}
		} else if root == reflect.TypeFor[Node]() {
			if isRootOrInputReadPath(plan.source, "metadata") {
				return controlStepGuard{kind: ctrlGuardNodeMetadata}
			}
			if isRootOrInputReadPath(plan.source, "cache") {
				return controlStepGuard{kind: ctrlGuardNodeCache}
			}
			if isRootOrInputReadPath(plan.source, "resources") {
				return controlStepGuard{kind: ctrlGuardNodeResources}
			}
			if isRootOrInputReadPath(plan.source, "reasoningForm") {
				return controlStepGuard{kind: ctrlGuardNodeReasoningForm}
			}
		}
	case "not":
		if root == reflect.TypeFor[Request]() && plan.source != nil && plan.source.expression != nil &&
			(plan.source.expression.op == "exists" || plan.source.expression.op == "present") &&
			isRootOrInputReadPath(plan.source.source, "parameters", "max_output_tokens") {
			return controlStepGuard{kind: ctrlGuardReqNoMaxTokens}
		}
	case "equal":
		if len(plan.items) == 2 {
			left, right := plan.items[0], plan.items[1]
			if root == reflect.TypeFor[Event]() {
				if isRootOrInputReadPath(right, "type") {
					left, right = right, left
				}
				if isRootOrInputReadPath(left, "type") && right.expression != nil && right.expression.op == "literal" {
					if s, ok := NativeUnwrapPlainString(right.expression.value.raw); ok {
						return controlStepGuard{kind: ctrlGuardEventTypeEq, matchText: s}
					}
				}
			} else if root == reflect.TypeFor[Node]() {
				if isRootOrInputReadPath(right, "kind") {
					left, right = right, left
				}
				if isRootOrInputReadPath(left, "kind") && right.expression != nil && right.expression.op == "literal" {
					if s, ok := NativeUnwrapPlainString(right.expression.value.raw); ok {
						return controlStepGuard{kind: ctrlGuardNodeKindEq, matchText: s}
					}
				}
			}
		}
	}
	return controlStepGuard{}
}

func (guard controlStepGuard) isFalse(document any) bool {
	switch guard.kind {
	case ctrlGuardNone:
		return false
	case ctrlGuardReqReasoning:
		req, ok := document.(*Request)
		return ok && req.Reasoning == nil
	case ctrlGuardReqTools:
		req, ok := document.(*Request)
		return ok && len(req.Tools) == 0
	case ctrlGuardReqCache:
		req, ok := document.(*Request)
		return ok && len(req.Cache) == 0
	case ctrlGuardReqResources:
		req, ok := document.(*Request)
		return ok && len(req.Resources) == 0
	case ctrlGuardReqToolChoice:
		req, ok := document.(*Request)
		return ok && req.ToolChoice.IsZero()
	case ctrlGuardReqOutputConstraint:
		req, ok := document.(*Request)
		if !ok {
			return false
		}
		v, exists := req.Parameters["outputConstraint"]
		return !exists || v.IsZero()
	case ctrlGuardReqNoMaxTokens:
		req, ok := document.(*Request)
		if !ok {
			return false
		}
		v, exists := req.Parameters["max_output_tokens"]
		return exists && !v.IsZero() && !v.IsNull()
	case ctrlGuardRespError:
		resp, ok := document.(*Response)
		return ok && resp.Error.IsZero()
	case ctrlGuardRespMetadata:
		resp, ok := document.(*Response)
		return ok && len(resp.Metadata) == 0
	case ctrlGuardRespUsage:
		resp, ok := document.(*Response)
		return ok && resp.Usage == nil
	case ctrlGuardEventTypeEq:
		ev, ok := document.(*Event)
		return ok && string(ev.Type) != guard.matchText
	case ctrlGuardEventItem:
		ev, ok := document.(*Event)
		return ok && ev.Item == nil
	case ctrlGuardEventResponse:
		ev, ok := document.(*Event)
		return ok && ev.Response == nil
	case ctrlGuardEventUsage:
		ev, ok := document.(*Event)
		return ok && ev.Usage == nil
	case ctrlGuardEventMetadata:
		ev, ok := document.(*Event)
		return ok && len(ev.Metadata) == 0
	case ctrlGuardEventError:
		ev, ok := document.(*Event)
		return ok && ev.Error.IsZero()
	case ctrlGuardNodeKindEq:
		node, ok := document.(*Node)
		return ok && string(node.Kind) != guard.matchText
	case ctrlGuardNodeMetadata:
		node, ok := document.(*Node)
		return ok && len(node.Metadata) == 0
	case ctrlGuardNodeCache:
		node, ok := document.(*Node)
		return ok && len(node.Cache) == 0
	case ctrlGuardNodeResources:
		node, ok := document.(*Node)
		return ok && len(node.Resources) == 0
	case ctrlGuardNodeReasoningForm:
		node, ok := document.(*Node)
		return ok && node.ReasoningForm == ""
	}
	return false
}

func applyControlSteps(state evaluation, conversion *CompiledConversion, document any, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, steps []compiledControlStep, owner *coreControlOptions) (controlStepResult, error) {
	result := controlStepResult{}
	canGuard := state.documentTrace == nil && (state.budget == nil || state.budget.stepLimit-state.budget.steps >= 64)
	for _, step := range steps {
		if err := state.ctx.Err(); err != nil {
			return result, err
		}
		if step.whenCode.isBound() {
			if canGuard && step.whenGuard.kind != ctrlGuardNone && step.whenGuard.isFalse(document) {
				continue
			}
			isApplicable, err := step.whenCode.evalBoolWithRuntime(state.controlVM(), state)
			if err != nil {
				if te, ok := err.(evalBoolTypeError); ok {
					return result, te.err
				}
				return result, err
			}
			if !isApplicable {
				continue
			}
		}
		if diagnostic := step.diagnostic; diagnostic != nil {
			declaration := diagnostic.declaration
			if diagnostic.sourceCode.isBound() {
				location, err := diagnostic.sourceCode.evaluate(state)
				if err != nil {
					return result, err
				}
				declaration.Path, err = readString(location)
				if err != nil {
					return result, err
				}
				if _, err := parsePointer(declaration.Path); err != nil {
					return result, err
				}
			}
			message, err := diagnostic.reasonCode.evaluate(state)
			if err != nil {
				return result, err
			}
			reason, err := readString(message)
			if err != nil {
				return result, err
			}
			if err := conversion.controlDiagnostic(rule, route, declaration, reason, sink); err != nil {
				return result, err
			}
		}
		if step.shouldOmit {
			result.shouldOmit = true
			return result, nil
		}
		if step.each != nil {
			state.ensureControlBindings()
			changed, err := step.each.apply(state, conversion, document, route, rule, sink, owner)
			if err != nil {
				return result, err
			}
			result.hasChanges = result.hasChanges || changed
			result.hasWireChanges = result.hasWireChanges || changed
		}
		if step.layout != nil {
			state.ensureControlBindings()
			changed, err := step.layout.apply(state, conversion, document, route, rule, sink, owner)
			if err != nil {
				return result, err
			}
			result.hasChanges = result.hasChanges || changed
			result.hasWireChanges = result.hasWireChanges || changed
		}
		if step.auxiliary != nil {
			options := auxiliaryConversionOptions{CoreVersion: owner.CoreVersion, Target: owner.Target, EncoderHash: owner.MappingHash, DecoderHash: owner.DecoderHash, PreserveNative: owner.PreserveNative, Disposition: *step.auxiliary}
			changed, err := conversion.applyAuxiliaryDisposition(document.(*Event), route, rule, sink, options)
			if err != nil {
				return result, err
			}
			result.hasChanges = result.hasChanges || changed
			result.hasWireChanges = result.hasWireChanges || changed
		}
		values := make([]JSONOutput, len(step.updates))
		for index, update := range step.updates {
			value, err := update.code.build(state)
			if err != nil {
				return result, err
			}
			values[index] = value.output
		}
		for index, update := range step.updates {
			changed := true
			if req, ok := document.(*Request); ok {
				switch {
				case update.changesReasoning && req.Reasoning == nil && values[index].IsZero():
					changed = false
				case len(update.path) == 2 && update.path[0] == "parameters":
					paramName := update.path[1]
					oldVal, existed := req.Parameters[paramName]
					if err := update.set(document, values[index], state.valueReader); err != nil {
						return result, err
					}
					newVal, exists := req.Parameters[paramName]
					changed = existed != exists || (exists && oldVal != newVal)
					goto recordUpdate
				case len(update.path) == 1 && update.path[0] == "outputLimitDefault":
					oldDefault := req.OutputLimitDefault
					if err := update.set(document, values[index], state.valueReader); err != nil {
						return result, err
					}
					changed = req.OutputLimitDefault != oldDefault
					goto recordUpdate
				}
			}
			if !changed {
				continue
			}
			if err := update.set(document, values[index], state.valueReader); err != nil {
				return result, err
			}
		recordUpdate:
			if !changed {
				continue
			}
			result.hasChanges = true
			if !update.changesStorageOnly {
				result.hasWireChanges = true
			}
			result.changedReasoning = result.changedReasoning || update.changesReasoning
		}
		if step.shouldStop {
			result.shouldStop = true
			break
		}
	}
	return result, nil
}

func (conversion *CompiledConversion) controlDiagnostic(rule ConversionRule, route ConversionContext, diagnostic controlDiagnosticInfo, reason string, sink *DiagnosticSink) error {
	if diagnostic.Kind == "invalid" {
		return IssuesError([]ConversionIssue{{Code: diagnostic.Code, Severity: SeverityError, Direction: diagnostic.Direction, Stage: diagnostic.Stage, Path: diagnostic.Path, Reason: reason, Suggestion: diagnostic.Suggestion}})
	}
	issue := ConversionIssue{Code: ConversionDegraded, Severity: SeverityWarning, Fidelity: "lossy_compatible",
		Protocol: route.Target, Direction: controlDirection(rule.Phase, false), Stage: "conversion." + string(rule.Phase),
		Path: diagnostic.Path, Reason: reason, RuleID: rule.ID, PolicyHash: conversion.Hash,
		PolicyRevision: conversion.RuleRevisions[rule.ID], Evidence: conversion.Origins[rule.ID]}
	if diagnostic.Attribution == "source" {
		issue.Protocol, issue.Direction = route.Source, controlDirection(rule.Phase, true)
	}
	if diagnostic.Kind == "normalize" {
		issue.Code, issue.Severity, issue.Fidelity = ConversionNormalized, SeverityInfo, "preserved"
	} else if diagnostic.Kind == "reject" || conversion.Policy.Mode == "strict" {
		issue.Code, issue.Severity, issue.Fidelity = ConversionRejected, SeverityError, "rejected"
		failure := IssuesError([]ConversionIssue{issue})
		if rule.Phase == ConversionRequest {
			return candidateFailure(failure)
		}
		return failure
	}
	sink.Add(issue)
	return nil
}

func controlDirection(phase ConversionPhase, isSource bool) Direction {
	switch phase {
	case ConversionSourceEvent:
		return DecodeEvent
	case ConversionRequest:
		if isSource {
			return DecodeRequest
		}
		return EncodeRequest
	case ConversionResponse:
		if isSource {
			return DecodeResponse
		}
		return EncodeResponse
	case ConversionEvent:
		if isSource {
			return DecodeEvent
		}
		return EncodeEvent
	default:
		return ""
	}
}

func (conversion *CompiledConversion) applyCoreControls(ctx context.Context, document any, route ConversionContext, rule ConversionRule, sink *DiagnosticSink) (bool, bool, error) {
	return conversion.applySelectedCoreControlsTracked(ctx, document, route, rule, sink, false)
}

func (conversion *CompiledConversion) applySelectedCoreControls(ctx context.Context, document any, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, isCollection bool) (bool, error) {
	changed, _, err := conversion.applySelectedCoreControlsTracked(ctx, document, route, rule, sink, isCollection)
	return changed, err
}

func (conversion *CompiledConversion) applySelectedCoreControlsTracked(ctx context.Context, document any, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, isCollection bool) (bool, bool, error) {
	options, err := readConversionOptionPtr[coreControlOptions](conversion, rule)
	if err != nil {
		return false, false, err
	}
	if options.Phase != rule.Phase || options.Target != route.Target && !(isCollection && options.Collection && route.Target == route.Source) {
		return false, false, streamIssue(InvalidInput, "/conversionDefaults", "core controls do not match the pinned target and phase")
	}
	switch current := document.(type) {
	case *Request:
		if current.SchemaVersion != options.CoreVersion {
			return false, false, streamIssue(InvalidInput, "/schemaVersion", "core controls require their declared core version")
		}
	case *Response:
		if current.SchemaVersion != options.CoreVersion {
			return false, false, streamIssue(InvalidInput, "/schemaVersion", "core controls require their declared core version")
		}
	case *Event:
		if current.SchemaVersion != options.CoreVersion {
			return false, false, streamIssue(InvalidInput, "/schemaVersion", "core controls require their declared core version")
		}
	default:
		return false, false, fmt.Errorf("core controls require their compiled core document")
	}
	limits := conversion.phaseLimits(ctx, rule.Phase)
	ownerLimits := options.Limits
	if rule.Phase == ConversionRequest {
		ownerLimits = requestLimits(ctx, ownerLimits, options.ExplicitLimits)
	}
	limits = intersectControlLimits(limits, semanticLimits(ownerLimits))
	resources := controlResourcesPool.Get().(*controlEvaluationResources)
	savedBindings := resources.bindings
	*resources = controlEvaluationResources{
		budget:       evaluationBudget{limits: limits, stepLimit: min(conversion.limits.Nodes, options.Limits.Nodes)},
		bindingSlots: options.bindingSlots,
		transport:    route.Transport,
		model:        route.Model,
		isSameWire:   route.Source.Family == route.Target.Family && route.Source.WireVersion == route.Target.WireVersion,
		observations: route.fieldObservations,
	}
	if cap(savedBindings) >= options.bindingSlots && options.bindingSlots != 0 {
		resources.bindings = savedBindings[:options.bindingSlots]
	}
	defer func() {
		if resources.vmRT != nil {
			vmRuntimePool.Put(resources.vmRT)
			resources.vmRT = nil
		}
		if len(resources.bindings) != 0 {
			clear(resources.bindings)
		}
		saved := resources.bindings[:0]
		*resources = controlEvaluationResources{bindings: saved}
		controlResourcesPool.Put(resources)
	}()
	state := evaluation{ctx: ctx, coreDocument: document, control: resources,
		runtime: evaluationRuntime{isBound: true, operation: route.operation}, useCoreSlots: true}
	if owner := documentMetricsOwner(ctx); owner != nil {
		owner.mu.Lock()
		state.cache = owner.cloneFactsCache(limits)
		owner.mu.Unlock()
		state.coreReader.cache = state.cache
	}
	state.coreRequest, _ = document.(*Request)
	if options.FrameUsage {
		state.runtime.hasFrameUsage = route.frameUsage != nil
		state.runtime.frameUsage = route.selectedFrameUsage
	}
	result, err := applyControlSteps(state, conversion, document, route, rule, sink, options.steps, options)
	if err != nil {
		var classified interface {
			issue(Identity, Direction) ConversionIssue
		}
		if errors.As(err, &classified) {
			issue := classified.issue(route.Target, controlDirection(rule.Phase, false))
			issue.Stage = "conversion." + string(rule.Phase)
			issue.RuleID, issue.PolicyHash, issue.PolicyRevision, issue.Evidence = rule.ID, conversion.Hash, conversion.RuleRevisions[rule.ID], conversion.Origins[rule.ID]
			err = &ConversionError{Cause: err, Issues: []ConversionIssue{issue}}
			if rule.Phase == ConversionRequest && issue.Code == ConversionRejected {
				err = candidateFailure(err)
			}
		}
	}
	return result.hasChanges, result.hasWireChanges, err
}

// --- core_control_error.go ---

func compileErrorControlSetter(path string) (func(any, JSONOutput, *valueReader) error, JSONType, error) {
	if path == "" {
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlObject(output, document.(*Object), reader)
		}, ObjectType, nil
	}
	var name string
	switch path {
	case "/message", "/code", "/param", "/details", "/providerType":
		name = path[1:]
	default:
		pointer, err := parsePointer(path)
		if err != nil || len(pointer) != 1 || !strings.HasPrefix(pointer[0], "wire:") {
			return nil, "", fmt.Errorf("error controls cannot update %s", path)
		}
		name = pointer[0]
	}
	kind := AnyType
	if name == "message" {
		kind = StringType
	}
	return func(document any, output JSONOutput, reader *valueReader) error {
		if name == "message" {
			if _, err := readPlannedString(output); err != nil {
				return err
			}
		}
		return setControlObjectField(document.(*Object), name, output, reader)
	}, kind, nil
}

func (each *compiledControlEach) applyErrors(state evaluation, conversion *CompiledConversion, document any, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	visit := func(value *Value, path string) (bool, error) {
		return each.applyErrorValue(state, conversion, value, path, route, rule, sink, owner)
	}
	switch current := document.(type) {
	case *Response:
		return visit(&current.Error, "/error")
	case *Event:
		hasChanges, err := visit(&current.Error, "/error")
		if err == nil && current.Response != nil {
			var hasResponseChanges bool
			hasResponseChanges, err = visit(&current.Response.Error, "/response/error")
			hasChanges = hasChanges || hasResponseChanges
		}
		return hasChanges, err
	default:
		panic("compiled error selector received a different core type")
	}
}

func (each *compiledControlEach) applyErrorValue(state evaluation, conversion *CompiledConversion, value *Value, path string, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	if value.IsZero() || value.IsNull() {
		return false, nil
	}
	if err := state.advance(); err != nil {
		return false, err
	}
	fields, err := value.ReadObject()
	if err != nil {
		return false, streamIssue(InvalidInput, path, "error controls require an object")
	}
	local := each.local(state, path, func(pointer []string) (JSONOutput, error) { return readCoreObject(fields, pointer, nil) })
	result, err := applyControlSteps(local, conversion, &fields, route, rule, sink, each.steps, owner)
	if err != nil || !result.hasChanges {
		return false, err
	}
	*value, err = EncodeValue(fields)
	return true, err
}

// --- core_control_group.go ---

func (plan *compiledContentLayout) groupRuns(state evaluation, conversion *CompiledConversion, content *[]Node, native **Native, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	input := *content
	var output []Node
	start := -1
	flush := func(end int) error {
		if start < 0 {
			return nil
		}
		first := &input[start]
		if end == start+1 && first.Kind == MessageNode {
			if output != nil {
				output = append(output, *first)
			}
			start = -1
			return nil
		}
		if output == nil {
			output = make([]Node, start, len(input))
			copy(output, input[:start])
		}
		count := 0
		for index := start; index < end; index++ {
			if input[index].Kind == MessageNode {
				if !equalValues(input[index].Role, plan.role) || !isPlainContentContainer(input[index]) {
					return streamIssue(UnsupportedCapability, "/content/"+strconv.Itoa(index), "grouping requires a plain container with the declared role")
				}
				count += len(input[index].Children)
			} else {
				count++
			}
		}
		group := Node{Kind: MessageNode, Role: plan.role, Children: make([]Node, 0, count)}
		for index := start; index < end; index++ {
			node := &input[index]
			local := plan.local(state, node, index, true)
			if _, err := applyControlSteps(local, conversion, node, route, rule, sink, plan.steps, owner); err != nil {
				return err
			}
			if node.Kind == MessageNode {
				group.Children = append(group.Children, node.Children...)
			} else {
				group.Children = append(group.Children, *node)
			}
		}
		output = append(output, group)
		start = -1
		return nil
	}
	for index := range input {
		if err := state.advance(); err != nil {
			return false, err
		}
		node := &input[index]
		value, err := plan.whenCode.evaluate(plan.local(state, node, index, false))
		if err != nil {
			return false, err
		}
		isSelected, err := readBoolean(value)
		if err != nil {
			return false, err
		}
		if isSelected {
			if start < 0 {
				start = index
			}
			continue
		}
		if err := flush(index); err != nil {
			return false, err
		}
		if output != nil {
			output = append(output, *node)
		}
	}
	if err := flush(len(input)); err != nil {
		return false, err
	}
	if output == nil {
		return false, nil
	}
	*content, *native = output, nil
	return true, nil
}

// --- core_control_layout.go ---

type ProtocolContentLayout struct {
	Operation    string                `json:"operation" jsonschema:"enum=stable_partition,enum=combine_children,enum=group_runs,enum=merge_text,enum=unfold_children,enum=detach_children,enum=wrap_nodes"`
	Path         string                `json:"path" jsonschema:"enum=/content,enum=/content/*/children"`
	Role         string                `json:"role,omitempty"`
	When         Expression            `json:"when"`
	PathBinding  string                `json:"pathBinding,omitempty"`
	MovedBinding string                `json:"movedBinding,omitempty"`
	Steps        []ProtocolControlStep `json:"steps,omitempty"`
	Text         *ProtocolTextLayout   `json:"text,omitempty"`
	ChildWhen    *Expression           `json:"childWhen,omitempty"`
	Wrapper      *ProtocolNodeWrapper  `json:"wrapper,omitempty"`
}

type compiledContentLayout struct {
	operation           string
	path                string
	role                Value
	whenCode            runtimeExpression
	steps               []compiledControlStep
	pathSlot, movedSlot int
	bindingSlots        int
	text                *compiledTextLayout
	childWhenCode       runtimeExpression
	wrapper             *compiledNodeWrapper
}

func compileContentLayout(declaration ProtocolContentLayout, compiler *expressionCompiler, path string, outer controlCompileScope, count *int) (*compiledContentLayout, error) {
	if declaration.Operation == "merge_text" {
		return compileTextLayout(declaration, compiler, path, outer, count)
	}
	if declaration.Text != nil {
		return nil, fmt.Errorf("%s/text: only merge_text accepts text options", path)
	}
	canSelectChildren := declaration.Operation == "stable_partition" && declaration.Path == "/content/*/children"
	if !slices.Contains([]string{"stable_partition", "combine_children", "group_runs", "unfold_children", "detach_children", "wrap_nodes"}, declaration.Operation) || declaration.Path != "/content" && !canSelectChildren || outer.whole != reflect.TypeFor[Request]() && outer.whole != reflect.TypeFor[Response]() {
		return nil, fmt.Errorf("%s: content layout requires request or complete response content", path)
	}
	if (declaration.Operation == "group_runs" || declaration.Operation == "wrap_nodes") != (declaration.Role != "") {
		return nil, fmt.Errorf("%s/role: grouping or wrapping nodes requires a container role", path)
	}
	if (declaration.Operation == "wrap_nodes") != (declaration.Wrapper != nil) {
		return nil, fmt.Errorf("%s/wrapper: only wrap_nodes requires a wrapper declaration", path)
	}
	if declaration.Wrapper != nil && len(declaration.Steps) != 0 {
		return nil, fmt.Errorf("%s/steps: wrapping preserves the selected node without additional controls", path)
	}
	isChildLayout := declaration.Operation == "unfold_children" || declaration.Operation == "detach_children"
	if isChildLayout != (declaration.ChildWhen != nil) {
		return nil, fmt.Errorf("%s/childWhen: unfolding or detaching children requires a child selector", path)
	}
	local := controlCompileScope{whole: outer.whole, isLayout: true, expression: outer.expression}
	local.expression.coreRoot, local.expression.coreInput = outer.whole, reflect.TypeFor[Node]()
	local.expression.hasInputScope = true
	plan := &compiledContentLayout{operation: declaration.Operation, path: declaration.Path, pathSlot: -1, movedSlot: -1}
	if declaration.Role != "" {
		plan.role = StringValue(declaration.Role)
	}
	if err := bindLayoutVariables(&local.expression, path, []layoutBinding{
		{declaration.PathBinding, StringType, &plan.pathSlot}, {declaration.MovedBinding, BooleanType, &plan.movedSlot},
	}); err != nil {
		return nil, err
	}
	if declaration.Operation == "combine_children" || declaration.Operation == "group_runs" || isChildLayout {
		if len(declaration.Steps) == 0 || declaration.Steps[0].When != nil || declaration.Steps[0].Diagnostic == nil || (declaration.Steps[0].Diagnostic.Kind != "degrade" && declaration.Steps[0].Diagnostic.Kind != "reject") {
			return nil, fmt.Errorf("%s/steps: container layout requires an unconditional boundary-loss diagnostic first", path)
		}
		for _, step := range declaration.Steps {
			if len(step.Set) != 0 {
				return nil, fmt.Errorf("%s/steps: container layout cannot also change container fields", path)
			}
		}
	}
	when, err := compiler.compilePlan(declaration.When, path+"/when", local.expression, 1)
	if err != nil {
		return nil, err
	}
	if !isAssignable(when.expression.result, BooleanType) {
		return nil, fmt.Errorf("%s/when: layout selection must produce a boolean", path)
	}
	plan.whenCode, err = compiler.compileRuntimeExpression(when)
	if err != nil {
		return nil, err
	}
	plan.steps, err = compileScopedControlSteps(declaration.Steps, compiler, path+"/steps", false, local, count)
	if err != nil {
		return nil, err
	}
	plan.bindingSlots = max(local.expression.bindingDepth, plan.whenCode.bindingSlots(), controlBindingSlots(plan.steps))
	if declaration.Wrapper != nil {
		plan.wrapper, err = compileNodeWrapper(*declaration.Wrapper, compiler, path+"/wrapper", local.expression)
		if err != nil {
			return nil, err
		}
		plan.bindingSlots = max(plan.bindingSlots, plan.wrapper.idCode.bindingSlots(), plan.wrapper.statusCode.bindingSlots())
	}
	if declaration.ChildWhen != nil {
		childWhen, err := compiler.compilePlan(*declaration.ChildWhen, path+"/childWhen", local.expression, 1)
		if err != nil {
			return nil, err
		}
		if !isAssignable(childWhen.expression.result, BooleanType) {
			return nil, fmt.Errorf("%s/childWhen: child selection must produce a boolean", path)
		}
		plan.childWhenCode, err = compiler.compileRuntimeExpression(childWhen)
		if err != nil {
			return nil, err
		}
		plan.bindingSlots = max(plan.bindingSlots, plan.childWhenCode.bindingSlots())
	}
	return plan, err
}

type layoutBinding struct {
	name string
	kind JSONType
	slot *int
}

func bindLayoutVariables(scope *expressionScope, path string, bindings []layoutBinding) error {
	scope.bindings = maps.Clone(scope.bindings)
	if scope.bindings == nil {
		scope.bindings = make(map[string]expressionBinding)
	}
	for _, binding := range bindings {
		if binding.name == "" {
			continue
		}
		if !definitionIdentifier.MatchString(binding.name) {
			return fmt.Errorf("%s: layout bindings require identifiers", path)
		}
		if _, exists := scope.bindings[binding.name]; exists {
			return fmt.Errorf("%s: layout binding %s is already declared", path, binding.name)
		}
		*binding.slot = scope.bindingDepth
		scope.bindingDepth++
		scope.bindings[binding.name] = expressionBinding{slot: *binding.slot, result: binding.kind}
	}
	return nil
}

func (plan *compiledContentLayout) apply(state evaluation, conversion *CompiledConversion, document any, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	var content *[]Node
	var native **Native
	switch current := document.(type) {
	case *Request:
		content, native = &current.Content, &current.Native
	case *Response:
		content, native = &current.Content, &current.Native
	default:
		panic("compiled content layout received a different core type")
	}
	if plan.text != nil {
		return plan.mergeText(state, conversion, content, native, route, rule, sink, owner)
	}
	if plan.operation == "group_runs" {
		return plan.groupRuns(state, conversion, content, native, route, rule, sink, owner)
	}
	if plan.wrapper != nil {
		return plan.wrapNodes(state, content, native)
	}
	if plan.operation == "unfold_children" || plan.operation == "detach_children" {
		return plan.relocateChildren(state, conversion, content, native, route, rule, sink, owner)
	}
	if plan.path == "/content/*/children" {
		hasChanges := false
		for index := range *content {
			node := &(*content)[index]
			if node.Kind != MessageNode {
				continue
			}
			path := "/content/" + strconv.Itoa(index) + "/children"
			changed, err := plan.applyNodes(state, conversion, &node.Children, &node.Native, path, route, rule, sink, owner)
			if err != nil {
				return false, err
			}
			hasChanges = hasChanges || changed
		}
		if hasChanges {
			*native = nil
		}
		return hasChanges, nil
	}
	return plan.applyNodes(state, conversion, content, native, "/content", route, rule, sink, owner)
}

func (plan *compiledContentLayout) applyNodes(state evaluation, conversion *CompiledConversion, content *[]Node, native **Native, path string, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	input := *content
	var selected []bool
	var combined []Node
	firstSelected := -1
	firstUnselected, selectedCount := -1, 0
	hasChanges := false
	rt := vmRuntimePool.Get().(*vmRuntime)
	defer vmRuntimePool.Put(rt)
	for index := range input {
		if err := state.advance(); err != nil {
			return false, err
		}
		node := &input[index]
		isMoved := index != selectedCount
		var location string
		if plan.pathSlot >= 0 {
			location = path + "/" + strconv.Itoa(index)
		}
		local := plan.localPath(state, node, location, isMoved)
		isSelected, err := plan.whenCode.evalBoolWithRuntime(rt, local)
		if err != nil {
			if te, ok := err.(evalBoolTypeError); ok {
				return false, te.err
			}
			return false, err
		}
		if !isSelected {
			if firstUnselected < 0 {
				firstUnselected = index
			}
			continue
		}
		if location == "" {
			location = path + "/" + strconv.Itoa(index)
		}
		if plan.operation == "combine_children" {
			if !isPlainContentContainer(*node) {
				return false, streamIssue(UnsupportedCapability, location, "combining children requires an explicit representation of container fields")
			}
			if firstSelected < 0 {
				firstSelected = index
			} else {
				if index != firstSelected+selectedCount {
					return false, streamIssue(UnsupportedCapability, location, "combining children cannot cross an unselected root")
				}
				if node.Kind != input[firstSelected].Kind || !equalValues(node.Role, input[firstSelected].Role) {
					return false, streamIssue(UnsupportedCapability, location, "combining children requires equal container kind and role")
				}
				if selected == nil {
					selected = make([]bool, len(input))
					combined = slices.Clone(input[firstSelected].Children)
				}
				selected[index] = true
				combined = append(combined, node.Children...)
			}
		}
		selectedCount++
		if plan.operation == "combine_children" && selectedCount == 1 {
			continue
		}
		result, err := applyControlSteps(local, conversion, node, route, rule, sink, plan.steps, owner)
		if err != nil {
			return false, err
		}
		if result.hasChanges {
			node.Native = nil
			hasChanges = true
		}
		if plan.operation == "stable_partition" && firstUnselected >= 0 {
			if selected == nil {
				selected = make([]bool, len(input))
			}
			selected[index] = true
		}
	}
	if selected != nil {
		if plan.operation == "stable_partition" {
			*content = partitionContent(input, selected, firstUnselected)
		} else {
			input[firstSelected].Children, input[firstSelected].Native = combined, nil
			output := make([]Node, 0, len(input)-selectedCount+1)
			for index := range input {
				if !selected[index] {
					output = append(output, input[index])
				}
			}
			*content = output
		}
		hasChanges = true
	}
	if hasChanges {
		*native = nil
	}
	return hasChanges, nil
}

func (plan *compiledContentLayout) local(state evaluation, node *Node, index int, isMoved bool) evaluation {
	return plan.localPath(state, node, "/content/"+strconv.Itoa(index), isMoved)
}

func (plan *compiledContentLayout) localPath(state evaluation, node *Node, path string, isMoved bool) evaluation {
	state.input, state.objectReader = Value{}, nil
	state.inputReader = nil
	state.coreInput = node
	state.useCoreSlots = true
	if plan.pathSlot >= 0 {
		state.bindings[plan.pathSlot] = JSONLeaf(StringValue(path))
	}
	if plan.movedSlot >= 0 {
		state.bindings[plan.movedSlot] = JSONLeaf(coreBoolean(isMoved))
	}
	return state
}

func isPlainContentContainer(node Node) bool {
	return node.ID.IsZero() && node.CallID.IsZero() && node.Name.IsZero() && node.Status.IsZero() &&
		node.Payload.IsZero() && node.Input == nil && node.ReasoningForm == "" && node.ReasoningContent == nil &&
		len(node.Metadata) == 0 && len(node.Cache) == 0 && len(node.Resources) == 0 && len(node.Attributes) == 0
}

func partitionContent(input []Node, selected []bool, start int) []Node {
	output := make([]Node, len(input))
	copy(output, input[:start])
	position := start
	for _, isSelected := range []bool{true, false} {
		for index := start; index < len(input); index++ {
			if selected[index] == isSelected {
				output[position] = input[index]
				position++
			}
		}
	}
	return output
}

// --- core_control_node.go ---

func compileNodeControlSetter(path string) (func(any, JSONOutput, *valueReader) error, JSONType, error) {
	if path == "/attributes" {
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlObject(output, &document.(*Node).Attributes, reader)
		}, ObjectType, nil
	}
	if path == "/reasoningForm" {
		return func(document any, output JSONOutput, _ *valueReader) error {
			if output.IsZero() {
				document.(*Node).ReasoningForm = ""
				return nil
			}
			text, err := readPlannedString(output)
			if err == nil {
				document.(*Node).ReasoningForm = ReasoningForm(text)
			}
			return err
		}, StringType, nil
	}
	if path == "/children" {
		return func(document any, output JSONOutput, _ *valueReader) error {
			if !output.IsZero() {
				return fmt.Errorf("node children control supports only omission")
			}
			document.(*Node).Children = nil
			return nil
		}, AnyType, nil
	}
	if path == "/reasoningContent" {
		return func(document any, output JSONOutput, _ *valueReader) error {
			if !output.IsZero() {
				return fmt.Errorf("node reasoningContent control supports only omission")
			}
			document.(*Node).ReasoningContent = nil
			return nil
		}, AnyType, nil
	}
	var selectField func(*Node) *Value
	switch path {
	case "/id":
		selectField = func(node *Node) *Value { return &node.ID }
	case "/status":
		selectField = func(node *Node) *Value { return &node.Status }
	case "/payload":
		selectField = func(node *Node) *Value { return &node.Payload }
	default:
		return nil, "", fmt.Errorf("node controls can update only id, status, payload, attributes, reasoningForm, children or reasoningContent")
	}
	return func(document any, output JSONOutput, reader *valueReader) error {
		return replaceControlValue(output, selectField(document.(*Node)), reader)
	}, AnyType, nil
}

func compileResponseAttributeSetter(path string) (func(any, JSONOutput, *valueReader) error, JSONType, error) {
	if path == "/attributes" {
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlObject(output, &document.(*Response).Attributes, reader)
		}, ObjectType, nil
	}
	pointer, err := parsePointer(path)
	if err != nil {
		return nil, "", err
	}
	if len(pointer) != 2 || pointer[0] != "attributes" {
		return nil, "", fmt.Errorf("response controls can update id, model, usage or one attribute")
	}
	name := pointer[1]
	return func(document any, output JSONOutput, reader *valueReader) error {
		return setResponseAttribute(document.(*Response), name, output, reader)
	}, AnyType, nil
}

func compileEventResponseAttributeSetter(path string) (func(any, JSONOutput, *valueReader) error, JSONType, error) {
	if path == "/response/attributes" {
		return func(document any, output JSONOutput, reader *valueReader) error {
			response := controlEventResponse(document)
			if response == nil {
				return &declaredRejectionError{diagnostic: RejectDiagnostic{Code: InvalidInput, Path: "/response"}, reason: "attribute update requires an existing response"}
			}
			return replaceControlObject(output, &response.Attributes, reader)
		}, ObjectType, nil
	}
	pointer, err := parsePointer(path)
	if err != nil {
		return nil, "", err
	}
	if len(pointer) != 3 || pointer[0] != "response" || pointer[1] != "attributes" {
		return nil, "", fmt.Errorf("event controls can update usage or one response attribute")
	}
	name := pointer[2]
	return func(document any, output JSONOutput, reader *valueReader) error {
		response := controlEventResponse(document)
		if response == nil {
			return &declaredRejectionError{diagnostic: RejectDiagnostic{Code: InvalidInput, Path: "/response"}, reason: "attribute update requires an existing response"}
		}
		return setResponseAttribute(response, name, output, reader)
	}, AnyType, nil
}

func controlEventResponse(document any) *Response {
	return document.(*Event).Response
}

func setResponseAttribute(response *Response, name string, output JSONOutput, reader *valueReader) error {
	return setControlObjectField(&response.Attributes, name, output, reader)
}

func replaceControlObject(output JSONOutput, target *Object, reader *valueReader) error {
	if output.IsZero() {
		*target = nil
		return nil
	}
	fields, err := plannedObjectFields(output)
	if err != nil {
		return err
	}
	if len(fields) == 0 {
		*target = nil
		return nil
	}
	next := make(Object, len(fields))
	for _, field := range fields {
		var value Value
		if err := assignCoreValue(field.value, &value, reader); err != nil {
			return err
		}
		next[field.key] = value
	}
	*target = next
	return nil
}

func setControlObjectField(target *Object, name string, output JSONOutput, reader *valueReader) error {
	if output.IsZero() {
		delete(*target, name)
		return nil
	}
	var value Value
	if err := assignCoreValue(output, &value, reader); err != nil {
		return err
	}
	if *target == nil {
		*target = Object{}
	}
	(*target)[name] = value
	return nil
}

func (each *compiledControlEach) applyNodes(state evaluation, conversion *CompiledConversion, document any, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	hasChanges := false
	err := visitControlNodesPath(state, document, func(node *Node, path diagnosticPath) error {
		changed, err := each.applyNode(state, conversion, node, path, route, rule, sink, owner)
		hasChanges = hasChanges || changed
		return err
	})
	return hasChanges, err
}

func (each *compiledControlEach) applyNode(state evaluation, conversion *CompiledConversion, node *Node, path diagnosticPath, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	if each.selection == "tool_result" && node.Kind != ToolResultNode {
		return false, nil
	}
	location := ""
	if each.pathSlot >= 0 {
		location = path.String()
	}
	local := each.local(state, location, func(pointer []string) (JSONOutput, error) { return readCoreNode(*node, pointer, nil) })
	local.coreInput = node
	local.hasScopedInput = false
	result, err := applyControlSteps(local, conversion, node, route, rule, sink, each.steps, owner)
	return result.hasChanges, err
}

func compileToolResultControlSetter(path string) (func(any, JSONOutput, *valueReader) error, JSONType, error) {
	switch path {
	case "/payload":
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlValue(output, &document.(*Node).Payload, reader)
		}, AnyType, nil
	case "/status":
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlValue(output, &document.(*Node).Status, reader)
		}, AnyType, nil
	case "/children":
		return func(document any, _ JSONOutput, _ *valueReader) error {
			document.(*Node).Children = nil
			return nil
		}, AnyType, nil
	case "/childrenPrefix":
		return func(document any, output JSONOutput, _ *valueReader) error {
			text, err := readPlannedString(output)
			if err != nil {
				return err
			}
			node := document.(*Node)
			node.Children = append([]Node{{Kind: TextNode, Payload: StringValue(text)}}, node.Children...)
			return nil
		}, StringType, nil
	default:
		return nil, "", fmt.Errorf("tool result controls can update only payload, status or content children")
	}
}

func visitControlNodes(state evaluation, document any, visit func(*Node, string) error) error {
	return visitControlNodesPath(state, document, func(node *Node, path diagnosticPath) error { return visit(node, path.String()) })
}

func visitControlNodesPath(state evaluation, document any, visit func(*Node, diagnosticPath) error) error {
	var buffer [256]byte
	root := diagnosticPath(buffer[:0])
	switch current := document.(type) {
	case *Request:
		return visitControlNodeSlicePath(&state, current.Content, root.suffix("/content"), visit)
	case *Response:
		return visitControlNodeSlicePath(&state, current.Content, root.suffix("/content"), visit)
	case *Event:
		if current.Item != nil {
			if err := visitControlNodePath(&state, current.Item, root.suffix("/item"), visit); err != nil {
				return err
			}
		}
		if current.Response != nil {
			if err := visitControlNodeSlicePath(&state, current.Response.Content, root.suffix("/response/content"), visit); err != nil {
				return err
			}
		}
		if current.Request != nil {
			return visitControlNodeSlicePath(&state, current.Request.Content, root.suffix("/request/content"), visit)
		}
		return nil
	default:
		panic("compiled node selector received a different core type")
	}
}

func visitControlNodeSlice(state evaluation, nodes []Node, path string, visit func(*Node, string) error) error {
	var buffer [256]byte
	return visitControlNodeSlicePath(&state, nodes, append(diagnosticPath(buffer[:0]), path...), func(node *Node, path diagnosticPath) error { return visit(node, path.String()) })
}

func visitControlNode(state evaluation, node *Node, path string, visit func(*Node, string) error) error {
	var buffer [256]byte
	return visitControlNodePath(&state, node, append(diagnosticPath(buffer[:0]), path...), func(node *Node, path diagnosticPath) error { return visit(node, path.String()) })
}

func visitControlNodeSlicePath(state *evaluation, nodes []Node, path diagnosticPath, visit func(*Node, diagnosticPath) error) error {
	for index := range nodes {
		if err := visitControlNodePath(state, &nodes[index], path.index(index), visit); err != nil {
			return err
		}
	}
	return nil
}

func visitControlNodePath(state *evaluation, node *Node, path diagnosticPath, visit func(*Node, diagnosticPath) error) error {
	if err := state.advance(); err != nil {
		return err
	}
	if err := visit(node, path); err != nil {
		return err
	}
	if err := visitControlNodeSlicePath(state, node.Children, path.suffix("/children"), visit); err != nil {
		return err
	}
	return visitControlNodeSlicePath(state, node.ReasoningContent, path.suffix("/reasoningContent"), visit)
}

// --- core_control_select.go ---

type controlCompileScope struct {
	expression                          expressionScope
	whole                               reflect.Type
	canSelect, canUseAuxiliary, canOmit bool
	isToolResult                        bool
	isError                             bool
	isLayout                            bool
}

type compiledControlEach struct {
	selection string
	pathSlot  int
	steps     []compiledControlStep
}

func (scope controlCompileScope) compileSetter(root reflect.Type, path string) (func(any, JSONOutput, *valueReader) error, JSONType, error) {
	if scope.isToolResult {
		return compileToolResultControlSetter(path)
	}
	if scope.isError {
		return compileErrorControlSetter(path)
	}
	if scope.isLayout {
		if path != "/role" {
			return nil, "", fmt.Errorf("layout controls can update only the selected role")
		}
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlValue(output, &document.(*Node).Role, reader)
		}, StringType, nil
	}
	return compileTypedControlSetter(root, path)
}

func validateControlStepForm(step ProtocolControlStep, scope controlCompileScope, path string) error {
	if _, hasPayload := step.Set["/payload"]; hasPayload && scope.expression.coreInput == reflect.TypeFor[Node]() && !scope.isToolResult {
		if step.Diagnostic == nil || step.Diagnostic.Kind != "normalize" && step.Diagnostic.Kind != "degrade" {
			return fmt.Errorf("%s/set: node payload changes require an explicit normalization or loss diagnostic", path)
		}
	}
	if step.Layout != nil && (!scope.canSelect || step.Each != nil || step.Auxiliary != nil || step.Omit || len(step.Set) != 0 || step.Diagnostic != nil) {
		return fmt.Errorf("%s/layout: requires a standalone complete-document layout", path)
	}
	if step.Each != nil && (!scope.canSelect || step.Auxiliary != nil || step.Omit || len(step.Set) != 0 || step.Diagnostic != nil) {
		return fmt.Errorf("%s/each: selection requires a complete core document and its own local steps", path)
	}
	if step.Auxiliary != nil {
		if !scope.canUseAuxiliary || step.Omit || len(step.Set) != 0 || step.Diagnostic != nil {
			return fmt.Errorf("%s/auxiliary: requires a standalone event disposition", path)
		}
		if step.Auxiliary.Disposition != "omit" || step.Auxiliary.Reason == "" {
			return fmt.Errorf("%s/auxiliary: requires an explicit omission reason", path)
		}
		if _, err := parsePointer(step.Auxiliary.Path); err != nil {
			return locateMappingError(path+"/auxiliary/path", err)
		}
	}
	if step.Omit && (!scope.canOmit || len(step.Set) != 0 || step.Diagnostic == nil || step.Diagnostic.Kind != "normalize" && step.Diagnostic.Kind != "degrade") {
		return fmt.Errorf("%s/omit: only a selected metadata entry with an explicit normalization or loss diagnostic may be omitted", path)
	}
	return nil
}

func compileControlEach(declaration ProtocolControlEach, compiler *expressionCompiler, path string, outer controlCompileScope, count *int) (*compiledControlEach, error) {
	if len(declaration.Steps) == 0 {
		return nil, fmt.Errorf("%s/steps: requires local control steps", path)
	}
	var local reflect.Type
	switch declaration.Select {
	case "metadata":
		local = reflect.TypeFor[ResponseMetadata]()
	case "node", "tool_result":
		local = reflect.TypeFor[Node]()
	case "tool":
		if outer.whole != reflect.TypeFor[Request]() {
			return nil, fmt.Errorf("%s/select: only requests declare tools", path)
		}
		local = reflect.TypeFor[Tool]()
	case "usage":
		if outer.whole == reflect.TypeFor[Request]() {
			return nil, fmt.Errorf("%s/select: requests have no usage owner", path)
		}
		local = reflect.TypeFor[Usage]()
	case "error":
		if outer.whole == reflect.TypeFor[Request]() {
			return nil, fmt.Errorf("%s/select: requests have no error owner", path)
		}
		local = reflect.TypeFor[Object]()
	default:
		return nil, fmt.Errorf("%s/select: expected node, tool, tool_result, metadata, usage or error", path)
	}
	child := controlCompileScope{whole: outer.whole, expression: outer.expression, canOmit: declaration.Select == "metadata"}
	child.isToolResult = declaration.Select == "tool_result"
	child.isError = declaration.Select == "error"
	child.expression.coreRoot, child.expression.coreInput, child.expression.hasInputScope = outer.whole, local, true
	compiled := &compiledControlEach{selection: declaration.Select, pathSlot: -1}
	if declaration.PathBinding != "" {
		if !definitionIdentifier.MatchString(declaration.PathBinding) {
			return nil, fmt.Errorf("%s/pathBinding: expected a binding identifier", path)
		}
		child.expression.bindings = maps.Clone(outer.expression.bindings)
		if child.expression.bindings == nil {
			child.expression.bindings = make(map[string]expressionBinding)
		}
		compiled.pathSlot = child.expression.bindingDepth
		child.expression.bindingDepth++
		child.expression.bindings[declaration.PathBinding] = expressionBinding{slot: compiled.pathSlot, result: StringType}
	}
	var err error
	compiled.steps, err = compileScopedControlSteps(declaration.Steps, compiler, path+"/steps", false, child, count)
	return compiled, err
}

func (each *compiledControlEach) apply(state evaluation, conversion *CompiledConversion, document any, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	if each.selection == "error" {
		return each.applyErrors(state, conversion, document, route, rule, sink, owner)
	}
	if each.selection == "usage" {
		return each.applyUsage(state, conversion, document, route, rule, sink, owner)
	}
	if each.selection == "node" || each.selection == "tool_result" {
		return each.applyNodes(state, conversion, document, route, rule, sink, owner)
	}
	if each.selection == "tool" {
		return each.applyTools(state, conversion, document.(*Request), route, rule, sink, owner)
	}
	changed := false
	err := visitControlMetadata(state, document, func(items *[]ResponseMetadata, path string) error {
		modified, err := each.applyMetadata(state, conversion, items, path, route, rule, sink, owner)
		changed = changed || modified
		return err
	})
	return changed, err
}

func (each *compiledControlEach) applyMetadata(state evaluation, conversion *CompiledConversion, items *[]ResponseMetadata, path string, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	changed := false
	input := *items
	kept := input[:0]
	for index := range input {
		if err := state.advance(); err != nil {
			return changed, err
		}
		metadata := &input[index]
		location := path + "/" + strconv.Itoa(index)
		if err := validateCoreMetadataValue(*metadata, location); err != nil {
			return changed, err
		}
		local := each.local(state, location, func(pointer []string) (JSONOutput, error) { return readCoreResponseMetadata(*metadata, pointer, nil) })
		local.coreInput = metadata
		local.hasScopedInput = false
		result, err := applyControlSteps(local, conversion, metadata, route, rule, sink, each.steps, owner)
		if err != nil {
			return changed, err
		}
		changed = changed || result.hasChanges || result.shouldOmit
		if !result.shouldOmit {
			kept = append(kept, *metadata)
		}
	}
	clear(input[len(kept):])
	*items = kept
	return changed, nil
}

func (each *compiledControlEach) local(state evaluation, path string, reader func([]string) (JSONOutput, error)) evaluation {
	state.input, state.inputReader = Value{}, reader
	state.coreInput = nil
	state.hasScopedInput = true
	state.objectReader = nil
	if each.pathSlot >= 0 {
		state.bindings[each.pathSlot] = JSONLeaf(StringValue(path))
	}
	return state
}

func (each *compiledControlEach) applyUsage(state evaluation, conversion *CompiledConversion, document any, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	changed := false
	visit := func(usage *Usage, path string) error {
		if usage == nil {
			return nil
		}
		if err := state.advance(); err != nil {
			return err
		}
		check := capabilityCheck{target: Target{Protocol: route.Source, Direction: controlDirection(rule.Phase, true), Capabilities: CapabilitySet{UsageCapability: true}}, limits: state.budget.limits}
		check.usage(usage, path)
		if err := IssuesError(check.issues); err != nil {
			return err
		}
		local := each.local(state, path, func(pointer []string) (JSONOutput, error) { return readCoreUsage(*usage, pointer, nil) })
		result, err := applyControlSteps(local, conversion, usage, route, rule, sink, each.steps, owner)
		changed = changed || result.hasChanges
		return err
	}
	var err error
	switch current := document.(type) {
	case *Response:
		err = visit(current.Usage, "/usage")
	case *Event:
		err = visit(current.Usage, "/usage")
		if err == nil && current.Response != nil {
			err = visit(current.Response.Usage, "/response/usage")
		}
	default:
		panic("compiled usage selector received a different core type")
	}
	return changed, err
}

func visitControlMetadata(state evaluation, document any, visit func(*[]ResponseMetadata, string) error) error {
	nodeMetadata := func(node *Node, path string) error {
		return visit(&node.Metadata, path+"/metadata")
	}
	response := func(value *Response, path string) error {
		if err := visit(&value.Metadata, path+"/metadata"); err != nil {
			return err
		}
		return visitControlNodeSlice(state, value.Content, path+"/content", nodeMetadata)
	}
	switch current := document.(type) {
	case *Request:
		return visitControlNodeSlice(state, current.Content, "/content", nodeMetadata)
	case *Response:
		return response(current, "")
	case *Event:
		if err := visit(&current.Metadata, "/metadata"); err != nil {
			return err
		}
		if current.Item != nil {
			if err := visitControlNode(state, current.Item, "/item", nodeMetadata); err != nil {
				return err
			}
		}
		if current.Response != nil {
			if err := response(current.Response, "/response"); err != nil {
				return err
			}
		}
		if current.Request != nil {
			return visitControlNodeSlice(state, current.Request.Content, "/request/content", nodeMetadata)
		}
		return nil
	}
	panic("compiled metadata selector received a different core type")
}

// --- core_control_setters.go ---

func replaceControlValue(output JSONOutput, target *Value, reader *valueReader) error {
	if output.IsZero() {
		*target = Value{}
		return nil
	}
	return assignCoreValue(output, target, reader)
}

func compileMetadataControlSetter(path string) (func(any, JSONOutput, *valueReader) error, JSONType, error) {
	if path == "/value" {
		return func(document any, output JSONOutput, reader *valueReader) error {
			if output.IsZero() {
				return fmt.Errorf("metadata values must remain present; omit the entry explicitly")
			}
			return assignCoreValue(output, &document.(*ResponseMetadata).Value, reader)
		}, AnyType, nil
	}
	var selectField func(*ResponseMetadata) *string
	switch path {
	case "/codec":
		selectField = func(value *ResponseMetadata) *string { return &value.Codec }
	case "/location":
		selectField = func(value *ResponseMetadata) *string { return &value.Location }
	case "/name":
		selectField = func(value *ResponseMetadata) *string { return &value.Name }
	case "/update":
		selectField = func(value *ResponseMetadata) *string { return &value.Update }
	default:
		return nil, "", fmt.Errorf("metadata controls cannot write %s", path)
	}
	return func(document any, output JSONOutput, _ *valueReader) error {
		value := document.(*ResponseMetadata)
		if path == "/update" && output.IsZero() {
			value.Update = ""
			return nil
		}
		text, err := readPlannedString(output)
		if err == nil {
			*selectField(value) = text
		}
		return err
	}, StringType, nil
}

func compileUsageControlSetter(path string) (func(any, JSONOutput, *valueReader) error, JSONType, error) {
	pointer, err := parsePointer(path)
	if err != nil {
		return nil, "", err
	}
	if len(pointer) == 2 && pointer[0] == "details" {
		name := pointer[1]
		return func(document any, output JSONOutput, reader *valueReader) error {
			usage := document.(*Usage)
			if output.IsZero() {
				delete(usage.Details, name)
				return nil
			}
			var counter Counter
			if err := writeCoreCounter(output, &counter, reader); err != nil {
				return err
			}
			if usage.Details == nil {
				usage.Details = make(map[string]Counter)
			}
			usage.Details[name] = counter
			return nil
		}, ObjectType, nil
	}
	var selectValue func(*Usage) *Value
	switch path {
	case "/attribution":
		selectValue = func(usage *Usage) *Value { return &usage.Attribution }
	case "/cacheBilling":
		selectValue = func(usage *Usage) *Value { return &usage.CacheBilling }
	case "/executionSpeed":
		selectValue = func(usage *Usage) *Value { return &usage.ExecutionSpeed }
	case "/executions":
		selectValue = func(usage *Usage) *Value { return &usage.Executions }
	}
	if selectValue != nil {
		return func(document any, output JSONOutput, reader *valueReader) error {
			return replaceControlValue(output, selectValue(document.(*Usage)), reader)
		}, AnyType, nil
	}
	var selectField func(*Usage) **Counter
	switch path {
	case "/input":
		selectField = func(value *Usage) **Counter { return &value.Input }
	case "/output":
		selectField = func(value *Usage) **Counter { return &value.Output }
	case "/total":
		selectField = func(value *Usage) **Counter { return &value.Total }
	case "/cacheRead":
		selectField = func(value *Usage) **Counter { return &value.CacheRead }
	case "/cacheCreation":
		selectField = func(value *Usage) **Counter { return &value.CacheCreation }
	default:
		return nil, "", fmt.Errorf("usage controls cannot write %s", path)
	}
	return func(document any, output JSONOutput, reader *valueReader) error {
		var counter *Counter
		if !output.IsZero() {
			if err := writeCoreCounterPointer(output, &counter, reader); err != nil {
				return err
			}
		}
		*selectField(document.(*Usage)) = counter
		return nil
	}, ObjectType, nil
}

func replaceControlUsage(output JSONOutput, target **Usage, reader *valueReader) error {
	var usage *Usage
	if !output.IsZero() {
		if err := writeCoreUsagePointer(output, &usage, reader); err != nil {
			return err
		}
	}
	*target = usage
	return nil
}

// --- core_control_text.go ---

type textLayoutPart struct {
	index  int
	text   string
	length int
}

func (plan *compiledContentLayout) mergeText(state evaluation, conversion *CompiledConversion, content *[]Node, native **Native, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	hasChanges := false
	for index := range *content {
		message := &(*content)[index]
		changed, err := plan.mergeTextMessage(state, conversion, message, index, route, rule, sink, owner)
		if err != nil {
			return false, err
		}
		if changed {
			hasChanges = true
		}
	}
	if hasChanges {
		*native = nil
	}
	return hasChanges, nil
}

func (plan *compiledContentLayout) mergeTextMessage(state evaluation, conversion *CompiledConversion, message *Node, index int, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	if message.Kind != MessageNode {
		return false, nil
	}
	path := "/content/" + strconv.Itoa(index)
	if plan.text.messageWhenCode.isBound() {
		value, err := plan.text.messageWhenCode.evaluate(plan.textLocal(state, message, path, 0, 0))
		if err != nil {
			return false, err
		}
		isSelected, err := readBoolean(value)
		if err != nil || !isSelected {
			return false, err
		}
	}
	children, changed, err := plan.mergeTextChildren(state, conversion, message.Children, path+"/children", route, rule, sink, owner)
	if err == nil && changed {
		message.Children, message.Native = children, nil
	}
	return changed, err
}

func (plan *compiledContentLayout) textLocal(state evaluation, node *Node, path string, offset, length int) evaluation {
	state.input, state.objectReader = Value{}, nil
	state.inputReader = nil
	state.coreInput = node
	state.useCoreSlots = true
	if plan.pathSlot >= 0 {
		state.bindings[plan.pathSlot] = JSONLeaf(StringValue(path))
	}
	if plan.text.offsetSlot >= 0 {
		state.bindings[plan.text.offsetSlot] = JSONLeaf(coreInteger(int64(offset)))
	}
	if plan.text.lengthSlot >= 0 {
		state.bindings[plan.text.lengthSlot] = JSONLeaf(coreInteger(int64(length)))
	}
	return state
}

func (plan *compiledContentLayout) mergeTextChildren(state evaluation, conversion *CompiledConversion, input []Node, path string, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) ([]Node, bool, error) {
	first := -1
	var parts []textLayoutPart
	rt := vmRuntimePool.Get().(*vmRuntime)
	defer vmRuntimePool.Put(rt)
	for index := range input {
		if err := state.advance(); err != nil {
			return nil, false, err
		}
		node := &input[index]
		var location string
		if plan.pathSlot >= 0 {
			location = path + "/" + strconv.Itoa(index)
		}
		local := plan.textLocal(state, node, location, 0, 0)
		isSelected, err := plan.whenCode.evalBoolWithRuntime(rt, local)
		if err != nil {
			if te, ok := err.(evalBoolTypeError); ok {
				return nil, false, te.err
			}
			return nil, false, err
		}
		if !isSelected {
			continue
		}
		if first < 0 {
			first = index
			continue
		}
		if !plan.text.shouldCross && index != first+max(1, len(parts)) {
			return nil, false, streamIssue(UnsupportedCapability, path+"/"+strconv.Itoa(index), "text merging cannot cross an unselected node")
		}
		if parts == nil {
			parts = append(parts, textLayoutPart{index: first})
		}
		parts = append(parts, textLayoutPart{index: index})
	}
	if len(parts) == 0 {
		return input, false, nil
	}
	bytes, err := plan.measureTextParts(state, input, parts, path)
	if err != nil {
		return nil, false, err
	}
	var payload strings.Builder
	payload.Grow(bytes)
	merged := input[first]
	merged.Metadata, merged.Native = nil, nil
	offset := 0
	for _, part := range parts {
		node := &input[part.index]
		local := plan.textLocal(state, node, path+"/"+strconv.Itoa(part.index), offset, part.length)
		if _, err := applyControlSteps(local, conversion, node, route, rule, sink, plan.steps, owner); err != nil {
			return nil, false, err
		}
		for metaIndex := range node.Metadata {
			metadata := node.Metadata[metaIndex]
			if err := state.advance(); err != nil {
				return nil, false, err
			}
			program, exists := plan.text.metadata[metadata.Name]
			if !exists {
				return nil, false, streamIssue(UnsupportedCapability, metadata.Path, "text metadata has no declared aggregation")
			}
			local.coreInput = &node.Metadata[metaIndex]
			projected, err := program.project(local, metadata)
			if err != nil {
				return nil, false, err
			}
			merged.Metadata = append(merged.Metadata, projected)
		}
		payload.WriteString(part.text)
		offset += part.length
	}
	merged.Payload = StringValue(payload.String())
	output := make([]Node, 0, len(input)-len(parts)+1)
	output = append(output, input[:first]...)
	output = append(output, merged)
	selected := 1
	for index := first + 1; index < len(input); index++ {
		if selected < len(parts) && index == parts[selected].index {
			selected++
			continue
		}
		output = append(output, input[index])
	}
	return output, true, nil
}

func (program compiledTextMetadata) project(state evaluation, metadata ResponseMetadata) (ResponseMetadata, error) {
	projected := metadata
	value, err := program.valueCode.evaluate(state)
	if err != nil {
		return ResponseMetadata{}, err
	}
	if value.IsZero() {
		return ResponseMetadata{}, streamIssue(UnsupportedCapability, metadata.Path, "text aggregation cannot silently omit metadata")
	}
	projected.Value = value
	if !program.referencesCode.isBound() {
		if !metadata.References.IsZero() {
			return ResponseMetadata{}, streamIssue(UnsupportedCapability, metadata.Path, "text references require an explicit aggregation")
		}
		return projected, nil
	}
	projected.References, err = program.referencesCode.evaluate(state)
	if err != nil {
		return ResponseMetadata{}, err
	}
	if !metadata.References.IsZero() && projected.References.IsZero() {
		return ResponseMetadata{}, streamIssue(UnsupportedCapability, metadata.Path, "text aggregation cannot silently omit references")
	}
	if err := validateCoreMetadataValue(projected, metadata.Path); err != nil {
		return ResponseMetadata{}, err
	}
	return projected, nil
}

func (plan *compiledContentLayout) measureTextParts(state evaluation, input []Node, parts []textLayoutPart, path string) (int, error) {
	bytes := 0
	kind := input[parts[0].index].Kind
	for index := range parts {
		part := &parts[index]
		node := &input[part.index]
		at := path + "/" + strconv.Itoa(part.index)
		if node.Kind != kind || kind != TextNode && kind != RefusalNode && kind != ReasoningNode || !isPlainTextLeaf(*node) {
			return 0, streamIssue(UnsupportedCapability, at, "text merging requires equally typed leaves with explicitly handled attached semantics")
		}
		var err error
		part.text, err = readComparisonText(JSONLeaf(node.Payload))
		if err != nil {
			return 0, err
		}
		if len(part.text) > state.budget.limits.BufferBytes-bytes {
			return 0, resourceFailure("text layout", "bytes", state.budget.limits.BufferBytes, bytes+len(part.text))
		}
		bytes += len(part.text)
		measurement, err := plan.text.measureCode.evaluate(plan.textLocal(state, node, at, 0, 0))
		if err != nil {
			return 0, err
		}
		if err := measurement.Decode(&part.length); err != nil || part.length < 0 || part.length > len(part.text)*2 {
			return 0, streamIssue(InvalidInput, at, "text measurement must be a bounded nonnegative length")
		}
	}
	return bytes, nil
}

func isPlainTextLeaf(node Node) bool {
	node.Payload, node.Metadata = Value{}, nil
	return isPlainContentContainer(node) && node.Role.IsZero() && len(node.Children) == 0
}

func utf16TextLength(text string) int {
	length := 0
	for _, character := range text {
		length++
		if character >= 0x10000 {
			length++
		}
	}
	return length
}

// --- core_control_text_compile.go ---

type ProtocolTextLayout struct {
	ShouldCross   bool                            `json:"across,omitempty"`
	Measure       Expression                      `json:"measure"`
	MessageWhen   *Expression                     `json:"messageWhen,omitempty"`
	OffsetBinding string                          `json:"offsetBinding,omitempty"`
	LengthBinding string                          `json:"lengthBinding,omitempty"`
	Metadata      map[string]ProtocolTextMetadata `json:"metadata,omitempty"`
}

// ProtocolTextMetadata projects a metadata payload and its canonical references
// into the merged text. References must be declared when the input carries them.
type ProtocolTextMetadata struct {
	Value      Expression  `json:"value"`
	References *Expression `json:"references,omitempty"`
}

type compiledTextMetadata struct {
	valueCode, referencesCode runtimeExpression
}

type compiledTextLayout struct {
	shouldCross                  bool
	messageWhenCode, measureCode runtimeExpression
	offsetSlot, lengthSlot       int
	metadata                     map[string]compiledTextMetadata
}

func compileTextLayout(declaration ProtocolContentLayout, compiler *expressionCompiler, path string, outer controlCompileScope, count *int) (*compiledContentLayout, error) {
	if declaration.Path != "/content/*/children" || declaration.Text == nil || declaration.ChildWhen != nil || declaration.Wrapper != nil || declaration.Role != "" || declaration.MovedBinding != "" || outer.whole != reflect.TypeFor[Request]() && outer.whole != reflect.TypeFor[Response]() {
		return nil, fmt.Errorf("%s: merge_text requires complete-document message children and text options", path)
	}
	if len(declaration.Steps) == 0 || declaration.Steps[0].When != nil || declaration.Steps[0].Diagnostic == nil || declaration.Steps[0].Diagnostic.Kind != "degrade" && declaration.Steps[0].Diagnostic.Kind != "reject" {
		return nil, fmt.Errorf("%s/steps: text merging requires an unconditional boundary-loss diagnostic first", path)
	}
	for _, step := range declaration.Steps {
		if len(step.Set) != 0 {
			return nil, fmt.Errorf("%s/steps: text merging cannot also change node fields", path)
		}
	}
	local := controlCompileScope{whole: outer.whole, expression: outer.expression}
	local.expression.coreRoot, local.expression.coreInput = outer.whole, reflect.TypeFor[Node]()
	local.expression.hasInputScope = true
	text := &compiledTextLayout{shouldCross: declaration.Text.ShouldCross, offsetSlot: -1, lengthSlot: -1, metadata: make(map[string]compiledTextMetadata, len(declaration.Text.Metadata))}
	plan := &compiledContentLayout{operation: declaration.Operation, pathSlot: -1, movedSlot: -1, text: text}
	if err := bindLayoutVariables(&local.expression, path, []layoutBinding{
		{declaration.PathBinding, StringType, &plan.pathSlot}, {declaration.Text.OffsetBinding, IntegerType, &text.offsetSlot}, {declaration.Text.LengthBinding, IntegerType, &text.lengthSlot},
	}); err != nil {
		return nil, err
	}
	selection := local.expression
	selection.bindings = maps.Clone(selection.bindings)
	delete(selection.bindings, declaration.Text.OffsetBinding)
	delete(selection.bindings, declaration.Text.LengthBinding)
	when, err := compiler.compilePlan(declaration.When, path+"/when", selection, 1)
	if err != nil {
		return nil, err
	}
	if !isAssignable(when.expression.result, BooleanType) {
		return nil, fmt.Errorf("%s/when: text selection must produce a boolean", path)
	}
	plan.whenCode, err = compiler.compileRuntimeExpression(when)
	if err != nil {
		return nil, err
	}
	plan.steps, err = compileScopedControlSteps(declaration.Steps, compiler, path+"/steps", false, local, count)
	if err != nil {
		return nil, err
	}
	plan.bindingSlots = max(local.expression.bindingDepth, plan.whenCode.bindingSlots(), controlBindingSlots(plan.steps))
	measure, err := compiler.compilePlan(declaration.Text.Measure, path+"/text/measure", selection, 1)
	if err != nil {
		return nil, err
	}
	if !isAssignable(measure.expression.result, IntegerType) {
		return nil, fmt.Errorf("%s/text/measure: text measurement must produce an integer", path)
	}
	text.measureCode, err = compiler.compileRuntimeExpression(measure)
	if err != nil {
		return nil, err
	}
	plan.bindingSlots = max(plan.bindingSlots, text.measureCode.bindingSlots())
	if declaration.Text.MessageWhen != nil {
		messageWhen, err := compiler.compilePlan(*declaration.Text.MessageWhen, path+"/text/messageWhen", selection, 1)
		if err != nil {
			return nil, err
		}
		if !isAssignable(messageWhen.expression.result, BooleanType) {
			return nil, fmt.Errorf("%s/text/messageWhen: message selection must produce a boolean", path)
		}
		text.messageWhenCode, err = compiler.compileRuntimeExpression(messageWhen)
		if err != nil {
			return nil, err
		}
		plan.bindingSlots = max(plan.bindingSlots, text.messageWhenCode.bindingSlots())
	}
	local.expression.coreInput = reflect.TypeFor[ResponseMetadata]()
	for _, name := range sortedKeys(declaration.Text.Metadata) {
		metadata := declaration.Text.Metadata[name]
		metadataPath := path + "/text/metadata/" + escapePointer(name)
		value, err := compiler.compilePlan(metadata.Value, metadataPath+"/value", local.expression, 1)
		if err != nil {
			return nil, err
		}
		program := compiledTextMetadata{}
		program.valueCode, err = compiler.compileRuntimeExpression(value)
		if err != nil {
			return nil, err
		}
		plan.bindingSlots = max(plan.bindingSlots, value.bindingSlots)
		if metadata.References != nil {
			references, err := compiler.compilePlan(*metadata.References, metadataPath+"/references", local.expression, 1)
			if err != nil {
				return nil, err
			}
			program.referencesCode, err = compiler.compileRuntimeExpression(references)
			if err != nil {
				return nil, err
			}
			plan.bindingSlots = max(plan.bindingSlots, program.referencesCode.bindingSlots())
		}
		text.metadata[name] = program
	}
	return plan, nil
}

// --- core_control_tools.go ---

func compileToolControlSetter(path string) (func(any, JSONOutput, *valueReader) error, JSONType, error) {
	pointer, err := parsePointer(path)
	if err != nil {
		return nil, "", err
	}
	if len(pointer) != 2 || pointer[0] != "options" {
		return nil, "", fmt.Errorf("tool controls can update only declared options")
	}
	name := pointer[1]
	switch name {
	case "strict", "strictDefault", "eager_input_streaming":
		return func(document any, output JSONOutput, reader *valueReader) error {
			return setControlObjectField(&document.(*Tool).Options, name, output, reader)
		}, AnyType, nil
	default:
		return nil, "", fmt.Errorf("tool controls cannot update option %s", name)
	}
}

func (each *compiledControlEach) applyTools(state evaluation, conversion *CompiledConversion, request *Request, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	hasChanges := false
	for index := range request.Tools {
		if err := state.advance(); err != nil {
			return hasChanges, err
		}
		tool := &request.Tools[index]
		local := each.local(state, "/tools/"+strconv.Itoa(index), func(pointer []string) (JSONOutput, error) { return readCoreTool(*tool, pointer, nil) })
		local.coreInput = tool
		local.hasScopedInput = false
		result, err := applyControlSteps(local, conversion, tool, route, rule, sink, each.steps, owner)
		if err != nil {
			return hasChanges, err
		}
		hasChanges = hasChanges || result.hasChanges
	}
	return hasChanges, nil
}

// --- core_control_unfold.go ---

func (plan *compiledContentLayout) relocateChildren(state evaluation, conversion *CompiledConversion, content *[]Node, native **Native, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) (bool, error) {
	var output []Node
	for index := range *content {
		node := &(*content)[index]
		selected, err := plan.selectRelocatedChildren(state, conversion, node, index, route, rule, sink, owner)
		if err != nil {
			return false, err
		}
		if len(selected) == 0 {
			if output != nil {
				output = append(output, *node)
			}
			continue
		}
		if output == nil {
			output = append(make([]Node, 0, len(*content)+len(selected)), (*content)[:index]...)
		}
		if plan.operation == "detach_children" {
			output = appendDetachedChildren(output, *node, selected)
		} else {
			output = appendUnfoldedChildren(output, *node, selected)
		}
	}
	if output == nil {
		return false, nil
	}
	*content, *native = output, nil
	return true, nil
}

func (plan *compiledContentLayout) selectRelocatedChildren(state evaluation, conversion *CompiledConversion, node *Node, index int, route ConversionContext, rule ConversionRule, sink *DiagnosticSink, owner *coreControlOptions) ([]int, error) {
	value, err := plan.whenCode.evaluate(plan.local(state, node, index, false))
	if err != nil {
		return nil, err
	}
	isSelected, err := readBoolean(value)
	if err != nil || !isSelected {
		return nil, err
	}
	var selected []int
	for child := range node.Children {
		if err := state.advance(); err != nil {
			return nil, err
		}
		value, err := plan.childWhenCode.evaluate(plan.local(state, &node.Children[child], index, true))
		if err != nil {
			return nil, err
		}
		isSelected, err := readBoolean(value)
		if err != nil {
			return nil, err
		}
		if isSelected {
			selected = append(selected, child)
		}
	}
	if len(selected) == 0 {
		return nil, nil
	}
	if node.Kind != MessageNode || plan.operation == "unfold_children" && !isPlainContentContainer(*node) {
		return nil, streamIssue(UnsupportedCapability, "/content/"+strconv.Itoa(index), "unfolding requires explicit handling of container semantics")
	}
	if _, err := applyControlSteps(plan.local(state, node, index, true), conversion, node, route, rule, sink, plan.steps, owner); err != nil {
		return nil, err
	}
	return selected, nil
}

func appendUnfoldedChildren(output []Node, node Node, selected []int) []Node {
	start := 0
	for _, child := range selected {
		if child > start {
			group := node
			group.Children, group.Native = node.Children[start:child:child], nil
			output = append(output, group)
		}
		output = append(output, node.Children[child])
		start = child + 1
	}
	if start < len(node.Children) {
		group := node
		group.Children, group.Native = node.Children[start:], nil
		output = append(output, group)
	}
	return output
}

func appendDetachedChildren(output []Node, node Node, selected []int) []Node {
	container := node
	container.Native, container.Children = nil, nil
	start := 0
	for _, child := range selected {
		container.Children = append(container.Children, node.Children[start:child]...)
		start = child + 1
	}
	container.Children = append(container.Children, node.Children[start:]...)
	output = append(output, container)
	for _, child := range selected {
		output = append(output, node.Children[child])
	}
	return output
}

// --- core_control_wrap.go ---

type ProtocolNodeWrapper struct {
	ID     Expression `json:"id"`
	Status Expression `json:"status"`
}

type compiledNodeWrapper struct {
	idCode, statusCode runtimeExpression
}

func compileNodeWrapper(declaration ProtocolNodeWrapper, compiler *expressionCompiler, path string, scope expressionScope) (*compiledNodeWrapper, error) {
	id, err := compiler.compilePlan(declaration.ID, path+"/id", scope, 1)
	if err != nil {
		return nil, err
	}
	status, err := compiler.compilePlan(declaration.Status, path+"/status", scope, 1)
	if err != nil {
		return nil, err
	}
	if !isAssignable(id.expression.result, StringType) || !isAssignable(status.expression.result, StringType) {
		return nil, fmt.Errorf("%s: wrapper identity and status must be strings", path)
	}
	idCode, err := compiler.compileRuntimeExpression(id)
	if err != nil {
		return nil, err
	}
	statusCode, err := compiler.compileRuntimeExpression(status)
	if err != nil {
		return nil, err
	}
	return &compiledNodeWrapper{idCode: idCode, statusCode: statusCode}, nil
}

func (plan *compiledContentLayout) wrapNodes(state evaluation, content *[]Node, native **Native) (bool, error) {
	var output []Node
	for index := range *content {
		node := &(*content)[index]
		wrapped, isSelected, err := plan.wrapNode(state, node, index)
		if err != nil {
			return false, err
		}
		if !isSelected {
			if output != nil {
				output = append(output, *node)
			}
			continue
		}
		if output == nil {
			output = append(make([]Node, 0, len(*content)), (*content)[:index]...)
		}
		output = append(output, wrapped)
	}
	if output == nil {
		return false, nil
	}
	*content, *native = output, nil
	return true, nil
}

func (plan *compiledContentLayout) wrapNode(state evaluation, node *Node, index int) (Node, bool, error) {
	local := plan.local(state, node, index, false)
	value, err := plan.whenCode.evaluate(local)
	if err != nil {
		return Node{}, false, err
	}
	selected, err := readBoolean(value)
	if err != nil || !selected {
		return Node{}, false, err
	}
	if node.Kind == MessageNode {
		return Node{}, false, streamIssue(UnsupportedCapability, "/content", "wrapping requires a leaf node")
	}
	id, err := plan.wrapper.idCode.evaluate(local)
	if err != nil {
		return Node{}, false, err
	}
	status, err := plan.wrapper.statusCode.evaluate(local)
	if err != nil {
		return Node{}, false, err
	}
	if !id.IsZero() && valueType(id) != StringType || !status.IsZero() && valueType(status) != StringType {
		return Node{}, false, streamIssue(InvalidInput, "/content", "wrapper identity and status must be strings")
	}
	return Node{Kind: MessageNode, Role: plan.role, ID: id, Status: status, Children: []Node{*node}}, true, nil
}
